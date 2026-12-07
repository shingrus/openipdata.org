package risk

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"openipdata.org/hatchet/download"
	"openipdata.org/hatchet/ipdata"
)

// Known scanners: the address lists of internet-wide research and attack-surface scanners
// (Censys, Shodan, Shadowserver, ...) in the OpenFilters/internet-scanners repository
// (Unlicense), fetched as one zip. The zip is untrusted. The builder keeps the slug, drops the
// attacker, hosting and unannounced reasons of the record and adds the reason `scanner`.

const (
	scannerURL        = "https://codeload.github.com/OpenFilters/internet-scanners/zip/refs/heads/main"
	maxScannerZip     = 4 << 20  // the real file is about 285 KB
	maxScannerEntries = 2000     // entries in the zip
	maxScannerEntry   = 1 << 20  // bytes read from one entry
	maxScannerTotal   = 32 << 20 // bytes read from all entries
	scannerMinNames   = 20       // fewer scanner names is not the file
	scannerMinV4Addrs = 5000     // fewer IPv4 addresses in all is not the file
)

// scannerLeftOut are the names of the repository that are aggressive search engines, unnamed or
// not scanners.
var scannerLeftOut = map[string]bool{"fofa": true, "hunter": true, "quake": true, "zoomeye": true, "strechoid": true, "ipinfo": true, "other": true}

var scannerSlug = regexp.MustCompile(`^[a-z0-9-]{1,32}$`)

var errNotScannerFile = errors.New("not the scanner file")

// scannerSet is what the zip gave: each prefix once, with the smaller slug when two names list it.
type scannerSet struct {
	slugOf  map[netip.Prefix]string
	names   map[string]bool // names with at least one valid prefix
	left    int             // files of the left-out names
	badName int             // files whose name is not a valid slug
	bad     int             // lines that were not valid prefixes
}

func (s *scannerSet) rows() []inputRow {
	rows := make([]inputRow, 0, len(s.slugOf))
	for p, slug := range s.slugOf {
		rows = append(rows, inputRow{prefix: p, kind: "scanner", value: slug})
	}
	sort.Slice(rows, func(i, j int) bool {
		if c := rows[i].prefix.Addr().Compare(rows[j].prefix.Addr()); c != 0 {
			return c < 0
		}
		return rows[i].prefix.Bits() < rows[j].prefix.Bits()
	})
	return rows
}

// add checks one line: a masked public prefix, IPv4 /8 to /32 or IPv6 /24 to /128, or a plain
// address (its own /32 or /128).
func (s *scannerSet) add(slug, text string) {
	var p netip.Prefix
	if !strings.Contains(text, "/") {
		a, err := netip.ParseAddr(text)
		if err != nil {
			s.bad++
			return
		}
		p = netip.PrefixFrom(a, a.BitLen())
	} else {
		var err error
		if p, err = netip.ParsePrefix(text); err != nil {
			s.bad++
			return
		}
	}
	lo := 8
	if p.Addr().Is6() {
		lo = 24
	}
	if p != p.Masked() || p.Addr().Is4In6() || p.Bits() < lo || !ipdata.PublicPrefix(p) {
		s.bad++
		return
	}
	s.names[slug] = true
	if old, ok := s.slugOf[p]; !ok || slug < old {
		s.slugOf[p] = slug
	}
}

// v4Addrs is the number of IPv4 addresses of the prefixes (a prefix inside another counts twice).
func (s *scannerSet) v4Addrs() int64 {
	var n int64
	for p := range s.slugOf {
		if p.Addr().Is4() {
			n += 1 << (32 - p.Bits())
		}
	}
	return n
}

// parseScannerZip reads the files `<top>/cidr/<name>_v4.txt` and `<top>/cidr/<name>_v6.txt`; every
// other entry is ignored. More than maxScannerEntries entries, an entry over maxScannerEntry
// bytes, more than maxScannerTotal bytes in all, a file that has fewer than scannerMinNames names
// or scannerMinV4Addrs IPv4 addresses is errNotScannerFile or the zip's error.
func parseScannerZip(data []byte) (*scannerSet, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, err
	}
	if len(zr.File) > maxScannerEntries {
		return nil, errNotScannerFile
	}
	s := &scannerSet{slugOf: map[netip.Prefix]string{}, names: map[string]bool{}}
	var total int64
	top := ""
	for _, f := range zr.File {
		parts := strings.Split(f.Name, "/")
		if len(parts) != 3 || parts[0] == "" || parts[1] != "cidr" || f.FileInfo().IsDir() {
			continue
		}
		if top == "" {
			top = parts[0]
		} else if parts[0] != top {
			continue
		}
		file := parts[2]
		var name string
		switch {
		case strings.HasSuffix(file, "_v4.txt"):
			name = strings.TrimSuffix(file, "_v4.txt")
		case strings.HasSuffix(file, "_v6.txt"):
			name = strings.TrimSuffix(file, "_v6.txt")
		default:
			continue
		}
		if scannerLeftOut[name] {
			s.left++
			continue
		}
		if !scannerSlug.MatchString(name) {
			s.badName++
			continue
		}
		if f.UncompressedSize64 > maxScannerEntry || total+int64(f.UncompressedSize64) > maxScannerTotal {
			return nil, errNotScannerFile
		}
		rc, err := f.Open()
		if err != nil {
			return nil, err
		}
		b, err := io.ReadAll(io.LimitReader(rc, maxScannerEntry+1))
		rc.Close()
		if err != nil {
			return nil, err
		}
		total += int64(len(b))
		if len(b) > maxScannerEntry || total > maxScannerTotal {
			return nil, errNotScannerFile
		}
		for _, line := range strings.Split(string(b), "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			s.add(name, line)
		}
	}
	if len(s.names) < scannerMinNames || s.v4Addrs() < scannerMinV4Addrs {
		return nil, errNotScannerFile
	}
	return s, nil
}

// scannerResult is what the source gave.
type scannerResult struct {
	Rows     []inputRow
	Names    int
	V4, V6   int
	Left     int // files of the left-out names
	BadNames int
	Bad      int
	Reason   string // why the source is left out (empty when it is used)
}

func (p *Pipeline) scannerPath() string {
	return filepath.Join(p.dir(), "downloads", "scanners.zip")
}

// readScanners fetches and parses the zip. A problem with it only leaves the source out (one
// warning); only cancellation and local file errors are returned. A file confirmed within 12
// hours is not fetched again. A failed fetch, or a file that is not usable or has fewer than
// half the prefixes of the saved copy, falls back to the saved copy while it was confirmed less
// than 3 days ago.
func (p *Pipeline) readScanners(ctx context.Context) (scannerResult, error) {
	var res scannerResult
	if p.ScannerURL == "-" {
		res.Reason = "off"
		return res, nil
	}
	if err := os.MkdirAll(filepath.Join(p.dir(), "downloads"), 0o750); err != nil {
		return res, err
	}
	set, reason, err := p.readScannerSet(ctx)
	if err != nil {
		return res, err
	}
	if set == nil {
		res.Reason = reason
		p.log("collect: scanners are left out: %s", reason)
		return res, nil
	}
	res.Rows = set.rows()
	res.Names, res.Left, res.BadNames, res.Bad = len(set.names), set.left, set.badName, set.bad
	for _, r := range res.Rows {
		if r.prefix.Addr().Is4() {
			res.V4++
		} else {
			res.V6++
		}
	}
	return res, nil
}

func (p *Pipeline) readScannerSet(ctx context.Context) (*scannerSet, string, error) {
	path := p.scannerPath()
	if p.fresh(path, botCheckEvery) {
		return p.parseScannerSaved(path)
	}
	old, _ := os.ReadFile(path)
	oldEtag, _ := os.ReadFile(path + ".etag")
	var oldTime, oldStamp time.Time
	if info, err := os.Stat(path); err == nil {
		oldTime = info.ModTime()
	}
	if info, err := os.Stat(path + ".checked"); err == nil {
		oldStamp = info.ModTime()
	}
	var oldN int
	if len(old) > 0 {
		if s, err := parseScannerZip(old); err == nil {
			oldN = len(s.slugOf)
		}
	}
	base := p.Client
	if base == nil {
		base = &http.Client{}
	}
	c := *base
	c.Timeout = botFetchTimeout
	client := download.Capped(&c, maxScannerZip)
	url := scannerURL
	if p.ScannerURL != "" {
		url = p.ScannerURL
	}
	fctx, cancel := context.WithTimeout(ctx, botFetchTimeout)
	defer cancel()
	status, err := fetchWithin(fctx, client, url, path, p.now(), botMaxAge, "scanners", p.log)
	if err != nil {
		if fatalCloud(ctx, err) {
			return nil, "", err
		}
		return nil, "fetch failed", nil
	}
	set, perr := p.readScannerFile(path)
	if perr != nil && !errors.Is(perr, errNotScannerFile) && !isZipError(perr) {
		return nil, "", perr // our own file could not be opened
	}
	if perr == nil && (oldN == 0 || len(set.slugOf)*2 >= oldN || p.now().Sub(oldStamp) >= botMaxAge) {
		return set, "", nil
	}
	// The new file is not usable (not the file, or too few prefixes).
	if status != download.Downloaded {
		removeRelayCopy(path)
		return nil, "not the file", nil
	}
	if oldN > 0 {
		if err := restoreBotCopy(path, old, oldEtag, oldTime, oldStamp); err != nil {
			return nil, "", &localError{err}
		}
		if p.now().Sub(oldStamp) < botMaxAge {
			p.log("collect: scanners: the new file is not usable, the saved copy stands in")
			return p.parseScannerSaved(path)
		}
		return nil, "not the file", nil
	}
	removeRelayCopy(path)
	return nil, "not the file", nil
}

func (p *Pipeline) parseScannerSaved(path string) (*scannerSet, string, error) {
	set, err := p.readScannerFile(path)
	switch {
	case err == nil:
		return set, "", nil
	case errors.Is(err, errNotScannerFile) || isZipError(err):
		removeRelayCopy(path)
		return nil, "not the file", nil
	}
	return nil, "", err
}

// readScannerFile reads and parses the saved zip (at most maxScannerZip bytes).
func (p *Pipeline) readScannerFile(path string) (*scannerSet, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxScannerZip+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxScannerZip {
		return nil, errNotScannerFile
	}
	return parseScannerZip(b)
}

// isZipError reports a damaged zip (a bad body, not a local failure).
func isZipError(err error) bool {
	return errors.Is(err, zip.ErrFormat) || errors.Is(err, zip.ErrChecksum) || errors.Is(err, zip.ErrAlgorithm) ||
		errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) || strings.HasPrefix(err.Error(), "flate:")
}
