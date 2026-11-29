package risk

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"time"

	"openipdata.org/hatchet/download"
	"openipdata.org/hatchet/ipdata"
)

const (
	maxRelayLine  = 1024
	maxRelayLines = 2000000
	minRelayRows  = 10000 // fewer valid prefixes: not the file
)

// errNotRelayFile is returned for a file that is not Apple's list.
var errNotRelayFile = errors.New("not the iCloud Private Relay file")

// parseRelayPrefixes reads Apple's egress file as a stream: no header, the prefix is the first
// column, the other columns are ignored. A line over 1 KB, or a prefix that does not parse, is
// not masked, is not public or has a length outside IPv4 /16 to /32 and IPv6 /24 to /128, is bad.
// Each prefix is returned once, in file order. More than maxRelayLines lines, or fewer than
// minRelayRows valid prefixes, is errNotRelayFile.
func parseRelayPrefixes(r io.Reader) (prefixes []netip.Prefix, bad int, err error) {
	br := bufio.NewReaderSize(r, 4096)
	seen := map[netip.Prefix]bool{}
	for lines := 0; ; {
		line, tooLong, rerr := readLine(br)
		if rerr != nil && rerr != io.EOF {
			return nil, 0, rerr
		}
		if len(line) == 0 && !tooLong && rerr == io.EOF {
			break
		}
		lines++
		if lines > maxRelayLines {
			return nil, 0, errNotRelayFile
		}
		if tooLong {
			bad++
		} else if text := strings.TrimSpace(string(line)); text != "" {
			first, _, _ := strings.Cut(text, ",")
			p, ok := parseRelayPrefix(first)
			switch {
			case !ok:
				bad++
			case !seen[p]:
				seen[p] = true
				prefixes = append(prefixes, p)
			}
		}
		if rerr == io.EOF {
			break
		}
	}
	if len(prefixes) < minRelayRows {
		return nil, bad, errNotRelayFile
	}
	return prefixes, bad, nil
}

// readLine reads one line of at most maxRelayLine bytes. A longer line is read to its end and
// reported as tooLong with no content.
func readLine(br *bufio.Reader) (line []byte, tooLong bool, err error) {
	for {
		chunk, rerr := br.ReadSlice('\n')
		if tooLong || len(line)+len(chunk) > maxRelayLine {
			tooLong = true
			line = nil
		} else {
			line = append(line, chunk...)
		}
		if rerr == bufio.ErrBufferFull {
			continue
		}
		return line, tooLong, rerr
	}
}

func parseRelayPrefix(text string) (netip.Prefix, bool) {
	p, err := netip.ParsePrefix(strings.TrimSpace(text))
	if err != nil || p != p.Masked() || p.Addr().Is4In6() || !ipdata.PublicPrefix(p) {
		return netip.Prefix{}, false
	}
	lo, hi := 16, 32
	if p.Addr().Is6() {
		lo, hi = 24, 128
	}
	if p.Bits() < lo || p.Bits() > hi {
		return netip.Prefix{}, false
	}
	return p, true
}

// relayResult is what the relay source gave. Status is downloaded, cached, saved copy or skipped.
type relayResult struct {
	Prefixes []netip.Prefix
	Bad      int
	Status   string
}

// readRelay fetches and parses Apple's file. Any problem only skips the source (Status
// skipped, a warning); only cancellation and local file errors are returned.
func (p *Pipeline) readRelay(ctx context.Context) (relayResult, error) {
	skipped := relayResult{Status: "skipped"}
	path := p.relayPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return skipped, err
	}
	client := p.Client
	if client == nil {
		client = &http.Client{Timeout: 3 * time.Minute}
	}
	url := p.RelayURL
	if url == "" {
		url = relayURL
	}
	status, err := fetchWithin(ctx, download.Capped(client, maxRelayFile), url, path, p.now(), relayMaxAge, "relay", p.log)
	if err != nil {
		if ctx.Err() != nil {
			return skipped, ctx.Err()
		}
		var le *localError
		if errors.As(err, &le) {
			return skipped, err // a local file error fails the task
		}
		p.log("collect: relay: fetch failed and no recent saved copy: %v", err)
		return skipped, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return skipped, err
	}
	defer f.Close()
	prefixes, bad, err := parseRelayPrefixes(f)
	if errors.Is(err, errNotRelayFile) {
		p.log("collect: relay: the file is not the iCloud Private Relay list, removed")
		removeRelayCopy(path)
		return skipped, nil
	}
	if err != nil {
		if ctx.Err() != nil {
			return skipped, ctx.Err()
		}
		p.log("collect: relay: read failed: %v", err)
		return skipped, nil
	}
	return relayResult{Prefixes: prefixes, Bad: bad, Status: status}, nil
}

func removeRelayCopy(path string) {
	os.Remove(path)
	os.Remove(path + ".etag")
	os.Remove(path + ".checked")
}

// fetchWithin downloads like download.File and touches the .checked stamp; when the server
// fails, a copy that the server confirmed less than maxAge ago is used (status "saved copy").
func fetchWithin(ctx context.Context, client *http.Client, rawURL, path string, now time.Time, maxAge time.Duration, label string, logf func(string, ...any)) (string, error) {
	checked := path + ".checked"
	status, err := download.File(ctx, client, rawURL, path)
	if err == nil {
		if err := os.WriteFile(checked, nil, 0o640); err != nil {
			return "", &localError{err}
		}
		if err := os.Chtimes(checked, now, now); err != nil {
			return "", &localError{err}
		}
		return status, nil
	}
	if ctx.Err() != nil {
		return "", err
	}
	var de *download.LocalError
	if errors.As(err, &de) {
		return "", &localError{err} // our own disk: fail, no saved copy stands in
	}
	if _, statErr := os.Stat(path); statErr == nil {
		if info, statErr := os.Stat(checked); statErr == nil && now.Sub(info.ModTime()) < maxAge {
			logf("collect: %s: fetch failed, the saved copy stands in", label)
			return "saved copy", nil
		}
	}
	return "", err
}

// localError is a failure to write our own file, as opposed to a failed fetch.
type localError struct{ err error }

func (e *localError) Error() string { return e.err.Error() }
func (e *localError) Unwrap() error { return e.err }
