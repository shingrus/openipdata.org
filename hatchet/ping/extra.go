package ping

import (
	"bufio"
	"compress/gzip"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"openipdata.org/hatchet/download"
	"openipdata.org/hatchet/ipdata"
)

// Extra targets: besides the .1 of every hosting /24, the task pings a hand list of well-known
// anycast addresses and every IPv4 address of a TLD name server read from the public root zone.
const (
	rootZoneURL      = "https://www.internic.net/domain/root.zone.gz"
	rootZoneFile     = "root.zone.gz"
	rootZoneMaxGzip  = 8 << 20
	rootZoneMaxPlain = 32 << 20
	rootZoneMaxLine  = 4096
	minTLDServers    = 1000 // fewer addresses is not the root zone

	// Root zone statuses in the task output.
	zoneOK          = "ok"
	zoneNotModified = "not modified"
	zoneFailed      = "download failed"
	zoneSaved       = "download failed, saved copy"
	zoneDamaged     = "damaged"
	zoneTooFew      = "too few"
)

// anycastText is the hand list: one IPv4 address per line.
//
//go:embed anycast.txt
var anycastText string

// anycastList is the parsed hand list. A bad line stops the start.
var anycastList = mustParseAnycast(anycastText)

func mustParseAnycast(text string) []netip.Addr {
	list, err := parseAnycast(text)
	if err != nil {
		panic("ping: anycast.txt: " + err.Error())
	}
	return list
}

// parseAnycast reads the list (# comments and blank lines are ignored).
func parseAnycast(text string) ([]netip.Addr, error) {
	var out []netip.Addr
	for n, line := range strings.Split(text, "\n") {
		line, _, _ = strings.Cut(line, "#")
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		a, err := netip.ParseAddr(line)
		if err != nil || !a.Is4() {
			return nil, fmt.Errorf("line %d is not an IPv4 address", n+1)
		}
		out = append(out, a)
	}
	return out, nil
}

// zoneStats counts what the root zone parser skipped, by reason (counts only).
type zoneStats struct {
	BadLines    int // an NS or A line that is not 5 fields with class IN, or a line over the limit
	BadAddress  int // an A value that is not an IPv4 address
	NotPublic   int // an A address that is not public
	NameServers int // distinct NS target names
}

// parseRootZone reads the plain text of the root zone: whitespace-separated "owner ttl IN TYPE
// value". It returns the sorted, unique public IPv4 addresses of the names that are the target of
// an NS record. The text is untrusted: bad lines are counted, never echoed.
func parseRootZone(r io.Reader) ([]uint32, zoneStats, error) {
	var st zoneStats
	ns := map[string]struct{}{}
	a := map[string][]netip.Addr{}
	br := bufio.NewReaderSize(r, rootZoneMaxLine)
	for {
		line, err := readLine(br)
		if err == io.EOF {
			break
		}
		if errors.Is(err, errLineTooLong) {
			st.BadLines++
			continue
		}
		if err != nil {
			return nil, st, errors.New("the root zone is damaged or cut short")
		}
		f := strings.Fields(string(line))
		if len(f) == 0 || strings.HasPrefix(f[0], ";") {
			continue
		}
		if len(f) < 4 || (f[3] != "NS" && f[3] != "A") {
			continue // other record types (SOA, DS, RRSIG, NSEC, AAAA ...) are not needed
		}
		if len(f) != 5 || f[2] != "IN" {
			st.BadLines++
			continue
		}
		switch f[3] {
		case "NS":
			ns[strings.ToLower(f[4])] = struct{}{}
		case "A":
			addr, err := netip.ParseAddr(f[4])
			if err != nil || !addr.Is4() {
				st.BadAddress++
				continue
			}
			if !ipdata.PublicV4(addr) {
				st.NotPublic++
				continue
			}
			name := strings.ToLower(f[0])
			a[name] = append(a[name], addr)
		}
	}
	st.NameServers = len(ns)
	seen := map[uint32]struct{}{}
	var out []uint32
	for name := range ns {
		for _, addr := range a[name] {
			v := addrValue(addr)
			if _, ok := seen[v]; !ok {
				seen[v] = struct{}{}
				out = append(out, v)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out, st, nil
}

func addrValue(a netip.Addr) uint32 {
	b := a.As4()
	return uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
}

// readRootZone parses the saved gzip copy at path within the size caps.
func readRootZone(path string) ([]uint32, zoneStats, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, zoneStats{}, err
	}
	defer f.Close()
	gz, err := gzip.NewReader(bufio.NewReader(io.LimitReader(f, rootZoneMaxGzip)))
	if err != nil {
		return nil, zoneStats{}, errors.New("the root zone is not a valid gzip file")
	}
	defer gz.Close()
	lr := &io.LimitedReader{R: gz, N: rootZoneMaxPlain + 1}
	addrs, st, err := parseRootZone(lr)
	if err == nil && lr.N <= 0 {
		err = errors.New("the root zone is larger than the limit")
	}
	return addrs, st, err
}

// extraSource says where the extra targets come from. Tests replace it.
type extraSource struct {
	anycast []netip.Addr
	zoneURL string // empty: no root zone
	client  *http.Client
}

func (p *Pipeline) extraSource() extraSource {
	if p.extra != nil {
		return *p.extra
	}
	return extraSource{anycast: anycastList, zoneURL: rootZoneURL}
}

// tldServers downloads (conditionally; the saved copy sits next to the target list) and reads the
// root zone. It never fails the task: a problem gives no addresses and a fixed status.
func (p *Pipeline) tldServers(ctx context.Context, src extraSource) ([]uint32, string) {
	if src.zoneURL == "" {
		return nil, ""
	}
	path := filepath.Join(p.dir(), rootZoneFile)
	if err := os.MkdirAll(p.dir(), 0o750); err != nil {
		p.log("targets: root zone: cannot save the copy")
		return nil, zoneFailed
	}
	client := src.client
	if client == nil {
		client = &http.Client{Timeout: 2 * time.Minute}
	}
	status, err := download.File(ctx, download.Capped(client, rootZoneMaxGzip), src.zoneURL, path)
	if err != nil {
		var se *download.StatusError
		if errors.As(err, &se) {
			p.log("targets: root zone: download failed (HTTP %d)", se.Code)
		} else {
			p.log("targets: root zone: download failed")
		}
		// The copy of an earlier run is still good enough for ping targets.
		if addrs, _, rerr := readRootZone(path); rerr == nil && len(addrs) >= minTLDServers {
			p.log("targets: root zone: using the saved copy, %d addresses", len(addrs))
			return addrs, zoneSaved
		}
		return nil, zoneFailed
	}
	addrs, st, err := readRootZone(path)
	if err != nil {
		download.RemoveCopy(path)
		p.log("targets: root zone: damaged")
		return nil, zoneDamaged
	}
	if len(addrs) < minTLDServers {
		download.RemoveCopy(path)
		p.log("targets: root zone: too few addresses (%d)", len(addrs))
		return nil, zoneTooFew
	}
	p.log("targets: root zone: %d name servers, %d addresses, %d bad lines, %d bad addresses, %d not public",
		st.NameServers, len(addrs), st.BadLines, st.BadAddress, st.NotPublic)
	if status == download.Cached {
		return addrs, zoneNotModified
	}
	return addrs, zoneOK
}

// combineTargets is the full target list: the .1 of each hosting /24 in blocks (sorted) plus the
// extra addresses. An extra address in a /24 of the opt-out spans is left out and counted; an
// extra equal to an existing target or to another extra is not added twice.
func combineTargets(blocks []uint32, extra []uint32, exclude []span) (addrs []uint32, excluded, added int) {
	addrs = make([]uint32, 0, len(blocks)+len(extra))
	for _, b := range blocks {
		addrs = append(addrs, b<<8|1)
	}
	seen := map[uint32]struct{}{}
	for _, v := range extra {
		if inSpans(exclude, v>>8) {
			excluded++
			continue
		}
		if _, dup := seen[v]; dup {
			continue
		}
		seen[v] = struct{}{}
		if v&0xff == 1 {
			i := sort.Search(len(blocks), func(i int) bool { return blocks[i] >= v>>8 })
			if i < len(blocks) && blocks[i] == v>>8 {
				continue
			}
		}
		addrs = append(addrs, v)
		added++
	}
	return addrs, excluded, added
}
