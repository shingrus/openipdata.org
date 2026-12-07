package vpn

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/netip"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	gluetunBase     = "https://raw.githubusercontent.com/qdm12/gluetun-servers/main/pkg/servers/"
	ipvanishURL     = "https://configs.ipvanish.com/configs/configs.zip"
	gluetunMaxAge   = 400 * 24 * time.Hour // a server list older than this is stale
	gluetunMaxItems = 200000

	zipMaxEntries  = 10000
	zipMaxEntry    = 64 << 10
	zipMaxTotal    = 64 << 20
	minIPVHosts    = 1000 // fewer host names: not the IPVanish configs
	resolveWorkers = 16
)

// gluetunProviders are the files of the gluetun-servers repository we use (MIT, Quentin McGaw);
// the file name is the provider slug.
var gluetunProviders = []string{"cyberghost", "expressvpn", "fastestvpn", "privado", "privatevpn", "purevpn", "slickvpn", "torguard", "vpnsecure", "vyprvpn"}

// Kinds of source.
const (
	kindList     = iota // one address or CIDR per line (Joe12387, X4BNet)
	kindGluetun         // gluetun server list (JSON)
	kindIPVanish        // IPVanish's configs.zip: host names, resolved here
)

// Variables so tests can shorten them.
var (
	lookupTimeout = 5 * time.Second
	resolveBudget = 4 * time.Minute
)

var (
	errStale      = errors.New("server list is stale")
	errUnresolved = errors.New("fewer than half of the host names resolved")
)

// Resolver looks up IPv4 addresses; *net.Resolver is the real one.
type Resolver interface {
	LookupIP(ctx context.Context, network, host string) ([]net.IP, error)
}

// addrKeys turns address texts (no slash allowed) into the sorted, distinct rows of one provider,
// counting bad entries by reason. No valid address is errNotList.
func addrKeys(texts []string, provider string, bad map[string]int) ([]prefixKey, error) {
	seen := map[netip.Prefix]bool{}
	var out []prefixKey
	for _, t := range texts {
		t = strings.TrimSpace(t)
		if t == "" || strings.Contains(t, "/") {
			bad["unparsable"]++
			continue
		}
		p, reason := parsePrefix(t)
		switch {
		case reason != "":
			bad[reason]++
		case !seen[p]:
			seen[p] = true
			out = append(out, prefixKey{prefix: p, provider: provider})
		}
	}
	if len(out) == 0 {
		return nil, errNotList
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i].prefix, out[j].prefix
		if c := a.Addr().Compare(b.Addr()); c != 0 {
			return c < 0
		}
		return a.Bits() < b.Bits()
	})
	return out, nil
}

// parseGluetun reads a gluetun server list: {"timestamp":<unix>,"servers":[{"ips":[...]}]}.
// Every ips entry is a /32 or /128; other fields are ignored. A file older than gluetunMaxAge
// is errStale; not this shape, more than gluetunMaxItems servers or addresses, or no valid
// address is errNotList.
func parseGluetun(r io.Reader, provider string, now time.Time) ([]prefixKey, map[string]int, error) {
	bad := map[string]int{}
	var doc struct {
		Timestamp int64 `json:"timestamp"`
		Servers   []struct {
			IPs []string `json:"ips"`
		} `json:"servers"`
	}
	if err := json.NewDecoder(r).Decode(&doc); err != nil || len(doc.Servers) == 0 || len(doc.Servers) > gluetunMaxItems {
		return nil, bad, errNotList
	}
	var texts []string
	for _, s := range doc.Servers {
		if len(texts)+len(s.IPs) > gluetunMaxItems {
			return nil, bad, errNotList
		}
		texts = append(texts, s.IPs...)
	}
	if time.Unix(doc.Timestamp, 0).Before(now.Add(-gluetunMaxAge)) {
		return nil, bad, errStale
	}
	out, err := addrKeys(texts, provider, bad)
	return out, bad, err
}

var ipvanishHost = regexp.MustCompile(`^[a-z0-9-]{1,63}\.ipvanish\.com$`)

// parseIPVanishZip reads the host names of the `remote <host> <port>` lines of the .ovpn files
// of IPVanish's configs.zip, sorted and distinct. The archive is untrusted: at most zipMaxEntries
// entries, only names ending in .ovpn, at most zipMaxEntry bytes read from each (the declared
// size is not trusted), at most zipMaxTotal bytes in all. Too many entries or bytes, an unreadable
// archive or fewer than minIPVHosts names is errNotList.
func parseIPVanishZip(ra io.ReaderAt, size int64) ([]string, error) {
	zr, err := zip.NewReader(ra, size)
	if err != nil || len(zr.File) > zipMaxEntries {
		return nil, errNotList
	}
	hosts := map[string]bool{}
	total := 0
	for _, f := range zr.File {
		if !strings.HasSuffix(strings.ToLower(f.Name), ".ovpn") || f.FileInfo().IsDir() {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			continue
		}
		b, err := io.ReadAll(io.LimitReader(rc, zipMaxEntry))
		rc.Close()
		total += len(b)
		if total > zipMaxTotal {
			return nil, errNotList
		}
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(b), "\n") {
			fields := strings.Fields(line)
			if len(fields) < 3 || fields[0] != "remote" {
				continue
			}
			if h := strings.ToLower(fields[1]); ipvanishHost.MatchString(h) {
				hosts[h] = true
			}
		}
	}
	if len(hosts) < minIPVHosts {
		return nil, errNotList
	}
	out := make([]string, 0, len(hosts))
	for h := range hosts {
		out = append(out, h)
	}
	sort.Strings(out)
	return out, nil
}

// resolveHosts looks the hosts up (IPv4, resolveWorkers at a time, lookupTimeout each, the whole
// step within resolveBudget). A host not looked up in time is neither resolved nor failed. It
// returns the distinct address texts and counts; a host name is never logged.
func resolveHosts(ctx context.Context, res Resolver, hosts []string) (addrs []string, resolved, failed int) {
	ctx, cancel := context.WithTimeout(ctx, resolveBudget)
	defer cancel()
	var mu sync.Mutex
	seen := map[string]bool{}
	work := make(chan string)
	var wg sync.WaitGroup
	for i := 0; i < resolveWorkers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for h := range work {
				lctx, lcancel := context.WithTimeout(ctx, lookupTimeout)
				ips, err := res.LookupIP(lctx, "ip4", h)
				lcancel()
				mu.Lock()
				switch {
				case err != nil:
					failed++
				default:
					got := false
					for _, ip := range ips {
						if a, ok := netip.AddrFromSlice(ip.To4()); ok {
							got = true
							if s := a.String(); !seen[s] {
								seen[s] = true
								addrs = append(addrs, s)
							}
						}
					}
					if got {
						resolved++
					} else {
						failed++
					}
				}
				mu.Unlock()
			}
		}()
	}
feed:
	for _, h := range hosts {
		select {
		case work <- h:
		case <-ctx.Done():
			break feed
		}
	}
	close(work)
	wg.Wait()
	sort.Strings(addrs)
	return addrs, resolved, failed
}
