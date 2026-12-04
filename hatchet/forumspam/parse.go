package forumspam

import (
	"bufio"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"time"

	"openipdata.org/hatchet/ipdata"
)

const (
	timeLayout = "2006-01-02 15:04:05" // UTC
	maxFuture  = 24 * time.Hour        // a last report time further ahead is bad
)

// Row is one reported address.
type Row struct {
	Addr     netip.Addr
	Reports  int
	LastSeen time.Time
}

// List is the parsed file.
type List struct {
	Rows    []Row // one per address, sorted by address
	Lines   int   // data lines read
	Clamped int   // report counts cut to maxReports
	// Bad counts lines by reason: line_too_long, bad_csv, fields, address, not_public, reports, time.
	Bad map[string]int
}

func unusable(why string) error { return fmt.Errorf("%w: %s", ErrUnusable, why) }

func (l *List) newest() time.Time {
	var t time.Time
	for _, r := range l.Rows {
		if r.LastSeen.After(t) {
			t = r.LastSeen
		}
	}
	return t
}

// readLine returns the next line without its end; long is true (and the rest of the line is
// skipped) for a line over maxLine.
func readLine(br *bufio.Reader) (line string, long bool, err error) {
	b, err := br.ReadSlice('\n')
	if errors.Is(err, bufio.ErrBufferFull) {
		for errors.Is(err, bufio.ErrBufferFull) {
			_, err = br.ReadSlice('\n')
		}
		if err != nil && err != io.EOF {
			return "", true, err
		}
		return "", true, nil
	}
	if err != nil && err != io.EOF {
		return "", false, err
	}
	if err == io.EOF && len(b) == 0 {
		return "", false, io.EOF
	}
	return strings.TrimRight(string(b), "\r\n"), false, nil
}

// parseList reads the file as an untrusted stream: no header, a line is
// "address","reports","last report time" (UTC). Bad lines are counted by reason, never echoed.
// A report count above maxReports is cut to it; a time more than maxFuture after now is bad. A
// repeated address keeps the larger count and the newer time. More than maxLines lines, or fewer
// than minAddrs valid addresses, is ErrUnusable.
func parseList(r io.Reader, now time.Time) (*List, error) {
	l := &List{Bad: map[string]int{}}
	br := bufio.NewReaderSize(r, maxLine)
	best := map[netip.Addr]*Row{}
	for {
		line, long, err := readLine(br)
		if err == io.EOF {
			break
		}
		if err != nil {
			return l, err
		}
		if !long && strings.TrimSpace(line) == "" {
			continue
		}
		l.Lines++
		if l.Lines > maxLines {
			return l, unusable("too many lines")
		}
		if long {
			l.Bad["line_too_long"]++
			continue
		}
		row, reason := l.parseRow(line, now)
		if reason != "" {
			l.Bad[reason]++
			continue
		}
		if cur := best[row.Addr]; cur == nil {
			best[row.Addr] = &row
		} else {
			cur.Reports = max(cur.Reports, row.Reports)
			if row.LastSeen.After(cur.LastSeen) {
				cur.LastSeen = row.LastSeen
			}
		}
	}
	if len(best) < minAddrs {
		return l, unusable("too few addresses")
	}
	l.Rows = make([]Row, 0, len(best))
	for _, row := range best {
		l.Rows = append(l.Rows, *row)
	}
	sort.Slice(l.Rows, func(i, j int) bool { return l.Rows[i].Addr.Less(l.Rows[j].Addr) })
	if len(l.Bad) == 0 {
		l.Bad = nil
	}
	return l, nil
}

// parseRow checks one line; the reason is empty when it is good.
func (l *List) parseRow(line string, now time.Time) (Row, string) {
	cr := csv.NewReader(strings.NewReader(line))
	cr.FieldsPerRecord, cr.LazyQuotes = -1, true
	rec, err := cr.Read()
	if err != nil {
		return Row{}, "bad_csv"
	}
	if len(rec) != 3 {
		return Row{}, "fields"
	}
	addr, err := netip.ParseAddr(strings.TrimSpace(rec[0]))
	if err != nil || addr.Zone() != "" {
		return Row{}, "address"
	}
	addr = addr.Unmap()
	if !ipdata.PublicAddr(addr) {
		return Row{}, "not_public"
	}
	n, err := strconv.Atoi(strings.TrimSpace(rec[1]))
	if err != nil || n < 1 {
		return Row{}, "reports"
	}
	if n > maxReports {
		n = maxReports
		l.Clamped++
	}
	last, err := time.ParseInLocation(timeLayout, strings.TrimSpace(rec[2]), time.UTC)
	if err != nil || last.After(now.Add(maxFuture)) {
		return Row{}, "time"
	}
	return Row{Addr: addr, Reports: n, LastSeen: last}, ""
}
