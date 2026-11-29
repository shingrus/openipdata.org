package threatfox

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

// familyDropped marks, inside parseRow only, a family that failed familyOK.
const familyDropped = "\x00dropped"

const timeLayout = "2006-01-02 15:04:05"

// Row is one botnet command-and-control address.
type Row struct {
	Addr       netip.Addr
	Malware    string // empty when unknown
	Confidence int
	FirstSeen  time.Time
	LastSeen   time.Time
}

// Result is the parsed export.
type Result struct {
	Rows       []Row // one per address, sorted by address
	Lines      int   // data lines read
	IPPortRows int   // ip:port rows of threat type botnet_cc, valid or not
	Bad        map[string]int
	// FamilyDropped counts rows used without their family because it did not pass familyOK.
	FamilyDropped int
}

// now is the clock of the future-time check; a test replaces it.
var now = time.Now

// maxFuture is how far after now a last_seen_utc may be.
const maxFuture = 24 * time.Hour

// familyOK is the builder's rule: 1 to 48 bytes of ASCII letters, digits, space and ._-+().
func familyOK(v string) bool {
	if len(v) == 0 || len(v) > 48 {
		return false
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte(" ._-+()", c) >= 0 {
			continue
		}
		return false
	}
	return true
}

func (r *Result) withFamily() int {
	n := 0
	for _, row := range r.Rows {
		if row.Malware != "" {
			n++
		}
	}
	return n
}

func (r *Result) newest() time.Time {
	var t time.Time
	for _, row := range r.Rows {
		if row.LastSeen.After(t) {
			t = row.LastSeen
		}
	}
	return t
}

func unusable(why string) error { return fmt.Errorf("%w: %s", ErrUnusable, why) }

type columns struct{ value, typ, threat, malware, first, last, conf, max int }

// findColumns reads the header line (the last comment line before the data).
func findColumns(header string) (columns, error) {
	header = strings.TrimSpace(strings.TrimPrefix(header, "#"))
	cr := csv.NewReader(strings.NewReader(header))
	cr.TrimLeadingSpace, cr.FieldsPerRecord, cr.LazyQuotes = true, -1, true
	names, err := cr.Read()
	if err != nil {
		return columns{}, unusable("header does not parse")
	}
	idx := map[string]int{}
	for i, n := range names {
		idx[strings.ToLower(strings.TrimSpace(n))] = i
	}
	c := columns{-1, -1, -1, -1, -1, -1, -1, 0}
	for name, dst := range map[string]*int{"ioc_value": &c.value, "ioc_type": &c.typ, "threat_type": &c.threat,
		"malware_printable": &c.malware, "first_seen_utc": &c.first, "last_seen_utc": &c.last, "confidence_level": &c.conf} {
		i, ok := idx[name]
		if !ok {
			return columns{}, unusable("a column is missing")
		}
		*dst = i
		if i > c.max {
			c.max = i
		}
	}
	return c, nil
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

// parseCSV reads the export as an untrusted stream. Bad rows are counted by reason, never echoed.
func parseCSV(r io.Reader) (*Result, error) {
	res := &Result{Bad: map[string]int{}}
	br := bufio.NewReaderSize(r, maxLine)
	var header string
	var cols columns
	haveCols := false
	best := map[netip.Addr]*Row{}
	for {
		line, long, err := readLine(br)
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if !long && strings.HasPrefix(line, "#") {
			if !haveCols {
				header = line // the last comment line before the data
			}
			continue
		}
		if !long && strings.TrimSpace(line) == "" {
			continue
		}
		if !haveCols {
			if header == "" {
				return nil, unusable("no header line")
			}
			if cols, err = findColumns(header); err != nil {
				return nil, err
			}
			haveCols = true
		}
		res.Lines++
		if res.Lines > maxLines {
			return nil, unusable("too many lines")
		}
		if long {
			res.Bad["line_too_long"]++
			continue
		}
		cr := csv.NewReader(strings.NewReader(line))
		cr.TrimLeadingSpace, cr.FieldsPerRecord, cr.LazyQuotes = true, -1, true
		rec, err := cr.Read()
		if err != nil {
			res.Bad["bad_csv"]++
			continue
		}
		if len(rec) <= cols.max {
			res.Bad["bad_columns"]++
			continue
		}
		if strings.TrimSpace(rec[cols.typ]) != "ip:port" || strings.TrimSpace(rec[cols.threat]) != "botnet_cc" {
			continue
		}
		res.IPPortRows++
		row, reason := parseRow(rec, cols)
		if reason != "" {
			res.Bad[reason]++
			continue
		}
		if row.Malware == familyDropped {
			row.Malware = ""
			res.FamilyDropped++
		}
		add(best, row)
	}
	if !haveCols && res.Lines == 0 && header == "" {
		return nil, unusable("no header line")
	}
	if len(best) < minAddrs {
		return nil, unusable("too few addresses")
	}
	res.Rows = make([]Row, 0, len(best))
	for _, row := range best {
		res.Rows = append(res.Rows, *row)
	}
	sort.Slice(res.Rows, func(i, j int) bool { return res.Rows[i].Addr.Less(res.Rows[j].Addr) })
	if len(res.Bad) == 0 {
		res.Bad = nil
	}
	return res, nil
}

// parseRow checks one ip:port botnet_cc row; the reason is empty when it is good.
func parseRow(rec []string, c columns) (Row, string) {
	var row Row
	value := strings.TrimSpace(rec[c.value])
	i := strings.LastIndexByte(value, ':')
	if i <= 0 {
		return row, "bad_value"
	}
	host := strings.TrimSuffix(strings.TrimPrefix(value[:i], "["), "]")
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return row, "bad_value"
	}
	addr = addr.Unmap()
	if !ipdata.PublicAddr(addr) {
		return row, "not_public"
	}
	conf, err := strconv.Atoi(strings.TrimSpace(rec[c.conf]))
	if err != nil || conf < 0 || conf > 100 {
		return row, "bad_confidence"
	}
	var first, last time.Time
	if s := strings.TrimSpace(rec[c.first]); s != "" {
		if first, err = time.ParseInLocation(timeLayout, s, time.UTC); err != nil {
			return row, "bad_time"
		}
	}
	if s := strings.TrimSpace(rec[c.last]); s != "" {
		if last, err = time.ParseInLocation(timeLayout, s, time.UTC); err != nil {
			return row, "bad_time"
		}
	}
	seen := last
	if seen.IsZero() {
		seen = first
	}
	if seen.IsZero() {
		return row, "bad_time"
	}
	// neither the seen time actually used nor the first seen time may lie in the future
	if limit := now().Add(maxFuture); seen.After(limit) || first.After(limit) {
		return row, "bad_time"
	}
	if first.IsZero() || first.After(seen) {
		first = seen
	}
	family := strings.TrimSpace(rec[c.malware])
	if strings.EqualFold(family, "Unknown malware") || family == "" {
		family = ""
	} else if !familyOK(family) {
		family = familyDropped
	}
	return Row{Addr: addr, Malware: family, Confidence: conf, FirstSeen: first, LastSeen: seen}, ""
}

// add merges a row into the best row of its address: the newest seen time decides the family and
// the confidence (ties: higher confidence, then the smaller family by byte order); the first seen
// time is the oldest of all.
func add(best map[netip.Addr]*Row, row Row) {
	cur := best[row.Addr]
	if cur == nil {
		r := row
		best[row.Addr] = &r
		return
	}
	if row.FirstSeen.Before(cur.FirstSeen) {
		cur.FirstSeen = row.FirstSeen
	}
	wins := false
	switch {
	case row.LastSeen.After(cur.LastSeen):
		wins = true
	case row.LastSeen.Equal(cur.LastSeen):
		wins = row.Confidence > cur.Confidence || (row.Confidence == cur.Confidence && row.Malware < cur.Malware)
	}
	if wins {
		cur.Malware, cur.Confidence, cur.LastSeen = row.Malware, row.Confidence, row.LastSeen
	}
}
