package honeypot

import (
	"encoding/json"
	"errors"
	"io"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"time"

	"openipdata.org/hatchet/ipdata"
)

var (
	errNotFeed = errors.New("not a honeypot feed")
	errTooMany = errors.New("too many entries")
)

// Row is one address of one feed.
type Row struct {
	Prefix    netip.Prefix // an IPv4 or IPv6 address (/32, /128) or an IPv6 /64
	Hits      int
	Paths     []string // sorted, distinct
	FirstSeen time.Time
	LastSeen  time.Time
}

// Result is a parsed feed.
type Result struct {
	Rows    []Row // one per address, sorted by address
	Entries int   // entries read
	Bad     int   // entries dropped
}

type rawEntry struct {
	IP        any   `json:"ip"`
	Hits      any   `json:"hits"`
	LastSeen  any   `json:"lastSeen"`
	FirstSeen any   `json:"firstSeen"`
	Paths     []any `json:"paths"`
}

// parseFeed reads a feed as a stream: {"counts":[...], ...} with other keys ignored. A bad
// entry is counted and dropped, never echoed; the same address twice is merged.
func parseFeed(r io.Reader, now time.Time) (*Result, error) {
	dec := json.NewDecoder(r)
	dec.UseNumber()
	res := &Result{}
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, notFeedOr(err)
	}
	merged := map[netip.Prefix]*Row{}
	found := false
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, notFeedOr(err)
		}
		key, _ := keyTok.(string)
		if key != "counts" || found {
			var skip json.RawMessage
			if err := dec.Decode(&skip); err != nil {
				return nil, notFeedOr(err)
			}
			continue
		}
		found = true
		if tok, err := dec.Token(); err != nil || tok != json.Delim('[') {
			return nil, notFeedOr(err)
		}
		for dec.More() {
			var e rawEntry
			if err := dec.Decode(&e); err != nil {
				var ute *json.UnmarshalTypeError
				if errors.As(err, &ute) {
					// the entry was read whole: only its shape is wrong
					res.Entries++
					if res.Entries > maxEntries {
						return res, errTooMany
					}
					res.Bad++
					continue
				}
				return nil, notFeedOr(err)
			}
			res.Entries++
			if res.Entries > maxEntries {
				return res, errTooMany
			}
			row, ok := checkEntry(e, now)
			if !ok {
				res.Bad++
				continue
			}
			if old := merged[row.Prefix]; old != nil {
				mergeRows(old, row)
			} else {
				merged[row.Prefix] = &row
			}
		}
		if _, err := dec.Token(); err != nil { // the closing bracket
			return nil, notFeedOr(err)
		}
	}
	if _, err := dec.Token(); err != nil { // the closing brace
		return nil, notFeedOr(err)
	}
	if !found {
		return nil, errNotFeed
	}
	for _, row := range merged {
		res.Rows = append(res.Rows, *row)
	}
	sort.Slice(res.Rows, func(i, j int) bool {
		return res.Rows[i].Prefix.Addr().Less(res.Rows[j].Prefix.Addr()) || res.Rows[i].Prefix.Addr() == res.Rows[j].Prefix.Addr() && res.Rows[i].Prefix.Bits() < res.Rows[j].Prefix.Bits()
	})
	return res, nil
}

// notFeedOr returns a read error as it is (a size limit or a network error) and any other
// error, a syntax error, as errNotFeed.
func notFeedOr(err error) error {
	if err == nil {
		return errNotFeed
	}
	var se *json.SyntaxError
	var ute *json.UnmarshalTypeError
	if errors.As(err, &se) || errors.As(err, &ute) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		return errNotFeed
	}
	return err
}

func mergeRows(dst *Row, src Row) {
	dst.Hits = min(dst.Hits+src.Hits, 2000000000)
	if src.FirstSeen.Before(dst.FirstSeen) {
		dst.FirstSeen = src.FirstSeen
	}
	if src.LastSeen.After(dst.LastSeen) {
		dst.LastSeen = src.LastSeen
	}
	seen := map[string]bool{}
	for _, p := range dst.Paths {
		seen[p] = true
	}
	for _, p := range src.Paths {
		if !seen[p] && len(dst.Paths) < maxPaths {
			dst.Paths = append(dst.Paths, p)
		}
	}
	sort.Strings(dst.Paths)
}

func checkEntry(e rawEntry, now time.Time) (Row, bool) {
	var row Row
	text, ok := e.IP.(string)
	if !ok {
		return row, false
	}
	prefix, ok := parseSubject(strings.TrimSpace(text))
	if !ok {
		return row, false
	}
	hits, ok := parseHits(e.Hits)
	if !ok {
		return row, false
	}
	last, ok := parseTime(e.LastSeen)
	if !ok || last.After(now.Add(maxFuture)) {
		return row, false
	}
	first := last
	if e.FirstSeen != nil {
		f, ok := parseTime(e.FirstSeen)
		if !ok {
			return row, false
		}
		if f.Before(last) {
			first = f
		}
	}
	if len(e.Paths) > maxPaths {
		return row, false
	}
	set := map[string]bool{}
	for _, v := range e.Paths {
		p, ok := v.(string)
		if !ok || !validPath(p) {
			return row, false
		}
		// Only kinds are kept and counted: a path is mapped to its kind, a string that maps to
		// none is dropped.
		if validKind(p) {
			set[p] = true
		} else if k := pathKind(p); k != "" {
			set[k] = true
		}
	}
	var paths []string
	for p := range set {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	return Row{Prefix: prefix, Hits: hits, Paths: paths, FirstSeen: first, LastSeen: last}, true
}

func validKind(p string) bool {
	if len(p) == 0 || len(p) > 16 {
		return false
	}
	for i := 0; i < len(p); i++ {
		if p[i] < 'a' || p[i] > 'z' {
			return false
		}
	}
	return true
}

// parseSubject reads an IPv4 address, an IPv6 address or an IPv6 /64 prefix (masked); the
// whole of it must be public. Any other prefix is bad.
func parseSubject(text string) (netip.Prefix, bool) {
	if strings.Contains(text, "/") {
		p, err := netip.ParsePrefix(text)
		if err != nil || !p.Addr().Is6() || p.Addr().Is4In6() || p.Addr().Zone() != "" || p.Bits() != 64 {
			return netip.Prefix{}, false
		}
		p = p.Masked()
		return p, ipdata.PublicPrefix(p)
	}
	addr, err := netip.ParseAddr(text)
	if err != nil || addr.Zone() != "" {
		return netip.Prefix{}, false
	}
	addr = addr.Unmap()
	if !ipdata.PublicAddr(addr) {
		return netip.Prefix{}, false
	}
	return netip.PrefixFrom(addr, addr.BitLen()), true
}

// parseHits reads an integer from 1 to maxHits, as a JSON number or a string of digits.
func parseHits(v any) (int, bool) {
	var text string
	switch t := v.(type) {
	case json.Number:
		text = t.String()
	case string:
		text = strings.TrimSpace(t)
	default:
		return 0, false
	}
	n, err := strconv.ParseInt(text, 10, 64)
	if err != nil || n < 1 || n > maxHits {
		return 0, false
	}
	return int(n), true
}

func parseTime(v any) (time.Time, bool) {
	text, ok := v.(string)
	if !ok {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339, text)
	if err != nil {
		return time.Time{}, false
	}
	return t.UTC(), true
}

// validPath is a trap path (at most 64 bytes of printable ASCII starting with a slash) or a trap
// kind name (1 to 16 lower-case letters, e.g. env, vcs, wordpress).
func validPath(p string) bool {
	if validKind(p) {
		return true
	}
	if len(p) == 0 || len(p) > maxPath || p[0] != '/' {
		return false
	}
	for i := 0; i < len(p); i++ {
		if p[i] < 0x20 || p[i] > 0x7e {
			return false
		}
	}
	return true
}
