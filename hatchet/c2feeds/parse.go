package c2feeds

import (
	"bufio"
	"encoding/csv"
	"errors"
	"io"
	"net/netip"
	"sort"
	"strings"
	"time"

	"openipdata.org/hatchet/ipdata"
)

const (
	maxViriLine    = 2048 // a ViriBack row holds a URL
	maxC2Line      = 256
	maxLines       = 200000
	viriDateLayout = "02-01-2006"
	c2IntelCobalt  = "Possible Cobaltstrike C2 IP"
)

// errNotFeed is returned for a file that is not the feed: too many lines, a wrong header, or no
// valid row.
var errNotFeed = errors.New("not the feed")

// Row is one address of a feed: Seen is the feed's own date (never in the future) or the run time.
type Row struct {
	Source string
	Addr   netip.Addr
	Family string
	Seen   time.Time
}

// Feed is a parsed file. Each address is there once.
type Feed struct {
	Rows []Row
	// Bad counts lines by reason: too_long, fields, address, not_public, date.
	Bad map[string]int
}

// familyOK is the builder's family rule (mmdbbuilder botnetFamily): 1 to 48 bytes of ASCII
// letters, digits, space and . _ - + ( ). A family that fails is left out, the row is kept.
func familyOK(v string) string {
	v = strings.TrimSpace(v)
	if len(v) == 0 || len(v) > 48 {
		return ""
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte(" ._-+()", c) >= 0 {
			continue
		}
		return ""
	}
	return v
}

// lines reads a text stream line by line; a line over limit bytes is reported as tooLong with no
// content. fn gets each line; more than maxLines lines is errNotFeed.
func lines(r io.Reader, limit int, fn func(line string, tooLong bool)) error {
	br := bufio.NewReaderSize(r, 4096)
	for n := 0; ; {
		var line []byte
		tooLong := false
		var rerr error
		for {
			var chunk []byte
			chunk, rerr = br.ReadSlice('\n')
			if tooLong || len(line)+len(chunk) > limit {
				tooLong, line = true, nil
			} else {
				line = append(line, chunk...)
			}
			if rerr != bufio.ErrBufferFull {
				break
			}
		}
		if rerr != nil && rerr != io.EOF {
			return rerr
		}
		if len(line) == 0 && !tooLong && rerr == io.EOF {
			return nil
		}
		if n++; n > maxLines {
			return errNotFeed
		}
		fn(string(line), tooLong)
		if rerr == io.EOF {
			return nil
		}
	}
}

func parseAddr(text string) (netip.Addr, string) {
	a, err := netip.ParseAddr(strings.TrimSpace(text))
	if err != nil || a.Zone() != "" {
		return a, "address"
	}
	a = a.Unmap()
	if !ipdata.PublicAddr(a) {
		return a, "not_public"
	}
	return a, ""
}

// keep is the merge of rows of one address: the newest date wins and brings its family (a known
// family wins over none at the same date, then the smaller family).
type keeper map[netip.Addr]Row

func (k keeper) add(r Row) {
	old, ok := k[r.Addr]
	switch {
	case !ok, r.Seen.After(old.Seen):
		k[r.Addr] = r
	case r.Seen.Equal(old.Seen) && r.Family != "" && (old.Family == "" || r.Family < old.Family):
		k[r.Addr] = r
	}
}

func (k keeper) rows() []Row {
	out := make([]Row, 0, len(k))
	for _, r := range k {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Addr.Less(out[j].Addr) })
	return out
}

// splitCSV reads one CSV line (quoted fields may hold commas).
func splitCSV(line string) ([]string, error) {
	r := csv.NewReader(strings.NewReader(line))
	r.FieldsPerRecord = -1
	r.LazyQuotes = true
	return r.Read()
}

// parseViriBack reads the ViriBack dump: a CSV whose header names the columns Family, URL, IP and
// FirstSeen (found by name, any order, other columns ignored; a UTF-8 BOM is dropped) and one row
// per URL, the first-seen date as DD-MM-YYYY. The URL is never kept. A row needs as many fields as
// the header, a public address (IPv4 or IPv6) and a date; the date is the row's seen time (00:00
// UTC, never later than now). Per address the newest row wins with its family. A header without
// the four columns, too many lines or no valid row is errNotFeed.
func parseViriBack(r io.Reader, now time.Time) (*Feed, error) {
	feed := &Feed{Bad: map[string]int{}}
	k := keeper{}
	first, badHeader := true, false
	var family, ip, date, width int
	err := lines(r, maxViriLine, func(line string, tooLong bool) {
		if first {
			first = false
			rec, err := splitCSV(strings.TrimPrefix(strings.TrimSpace(line), "\ufeff"))
			if err != nil {
				badHeader = true
				return
			}
			family, ip, date = -1, -1, -1
			for i, name := range rec {
				switch strings.ToLower(strings.TrimSpace(name)) {
				case "family":
					family = i
				case "ip":
					ip = i
				case "firstseen":
					date = i
				}
			}
			width = len(rec)
			url := false
			for _, name := range rec {
				url = url || strings.EqualFold(strings.TrimSpace(name), "url")
			}
			badHeader = family < 0 || ip < 0 || date < 0 || !url
			return
		}
		text := strings.TrimSpace(line)
		switch {
		case tooLong:
			feed.Bad["too_long"]++
			return
		case text == "" || badHeader:
			return
		}
		rec, err := splitCSV(text)
		if err != nil || len(rec) != width {
			feed.Bad["fields"]++
			return
		}
		addr, reason := parseAddr(rec[ip])
		if reason != "" {
			feed.Bad[reason]++
			return
		}
		d, err := time.ParseInLocation(viriDateLayout, strings.TrimSpace(rec[date]), time.UTC)
		if err != nil {
			feed.Bad["date"]++
			return
		}
		if d.After(now) { // never in the future
			d = now
		}
		k.add(Row{Source: SourceViriBack, Addr: addr, Family: familyOK(rec[family]), Seen: d})
	})
	if err != nil {
		return nil, err
	}
	if badHeader {
		return nil, errNotFeed
	}
	feed.Rows = k.rows()
	if len(feed.Rows) == 0 {
		return nil, errNotFeed
	}
	return feed, nil
}

// parseC2Intel reads the C2IntelFeeds 30-day file: a CSV with the header "#ip,ioc" and rows
// "<address>,<ioc text>". The family is "Cobalt Strike" for the ioc "Possible Cobaltstrike C2 IP",
// else none. The file has no date: the seen time is now. A repeated address keeps a known family.
// A row needs a public address; no valid row is errNotFeed.
func parseC2Intel(r io.Reader, now time.Time) (*Feed, error) {
	feed := &Feed{Bad: map[string]int{}}
	k := keeper{}
	err := lines(r, maxC2Line, func(line string, tooLong bool) {
		text := strings.TrimSpace(line)
		switch {
		case tooLong:
			feed.Bad["too_long"]++
			return
		case text == "" || text[0] == '#':
			return
		}
		ipText, ioc, _ := strings.Cut(text, ",")
		addr, reason := parseAddr(ipText)
		if reason != "" {
			feed.Bad[reason]++
			return
		}
		family := ""
		if strings.TrimSpace(ioc) == c2IntelCobalt {
			family = "Cobalt Strike"
		}
		k.add(Row{Source: SourceC2Intel, Addr: addr, Family: family, Seen: now})
	})
	if err != nil {
		return nil, err
	}
	feed.Rows = k.rows()
	if len(feed.Rows) == 0 {
		return nil, errNotFeed
	}
	return feed, nil
}
