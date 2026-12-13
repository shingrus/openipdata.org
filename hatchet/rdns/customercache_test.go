package rdns

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/gob"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"
)

var customerNow = time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)

// trow builds a table row through customerRowOf, as the Postgres source does: pairs are host and
// name (an empty name is a host with no name), in the order given.
func trow(prefix, country string, at time.Time, pairs ...string) customerRow {
	var hosts []netip.Prefix
	var names []*string
	for i := 0; i < len(pairs); i += 2 {
		hosts = append(hosts, netip.PrefixFrom(netip.MustParseAddr(pairs[i]), 32))
		name := pairs[i+1]
		if name == "" {
			names = append(names, nil)
		} else {
			names = append(names, &name)
		}
	}
	return customerRowOf(prefix, country, hosts, names, at)
}

// fakeTable is customer_name_networks: it serves the pages the way the queries do (the full read by
// prefix, the incremental read by sampled_at and prefix) and counts what it gave out.
type fakeTable struct {
	now        time.Time
	rows       map[netip.Prefix]customerRow
	fullCalls  int
	sinceCalls int
	failFull   bool
	// failAfterPages, when above 0, makes the full read fail after that many pages (the pages before
	// are passed to add): the statement timeout of a slow database.
	failAfterPages int
	fullRowsServed int    // rows the full reads gave out
	lastAfter      string // the cursor of the last full read
	failSince      bool
	sinceSeen      time.Time // the last lower bound asked for
}

func newFakeTable(now time.Time, rows ...customerRow) *fakeTable {
	t := &fakeTable{now: now, rows: map[netip.Prefix]customerRow{}}
	t.put(rows...)
	return t
}

func (t *fakeTable) put(rows ...customerRow) {
	for _, r := range rows {
		t.rows[r.Net.Prefix] = r
	}
}

func (t *fakeTable) windowCutoff() time.Time { return t.now.AddDate(0, 0, -200) }

func (t *fakeTable) cutoff(context.Context) (time.Time, error) { return t.windowCutoff(), nil }

func (t *fakeTable) pages(rows []customerRow, add func([]customerRow)) {
	for len(rows) > 0 {
		n := min(customerPageRows, len(rows))
		add(rows[:n])
		rows = rows[n:]
	}
}

func (t *fakeTable) full(_ context.Context, cutoff time.Time, after string, add func([]customerRow)) error {
	t.fullCalls++
	t.lastAfter = after
	if t.failFull {
		return errors.New("read customer names: boom")
	}
	var rows []customerRow
	for _, r := range t.rows {
		if r.sampledAfter(cutoff) && (after == "" || prefixCmp(r.Net.Prefix, netip.MustParsePrefix(after)) > 0) {
			rows = append(rows, r)
		}
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Net.Prefix.Addr().Less(rows[j].Net.Prefix.Addr()) })
	pages := 0
	for len(rows) > 0 {
		if t.failAfterPages > 0 && pages == t.failAfterPages {
			return errors.New("read customer names: statement timeout")
		}
		n := min(customerPageRows, len(rows))
		t.fullRowsServed += n
		add(rows[:n])
		rows = rows[n:]
		pages++
	}
	return nil
}

func (t *fakeTable) since(_ context.Context, since time.Time, add func([]customerRow)) error {
	t.sinceCalls++
	t.sinceSeen = since
	if t.failSince {
		return errors.New("read customer names: boom")
	}
	var rows []customerRow
	for _, r := range t.rows {
		if r.sampledAfter(since) {
			rows = append(rows, r)
		}
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].SampledAt != rows[j].SampledAt {
			return rows[i].SampledAt < rows[j].SampledAt
		}
		return rows[i].Net.Prefix.Addr().Less(rows[j].Net.Prefix.Addr())
	})
	t.pages(rows, add)
	return nil
}

// expectedNets is what readCustomerNets gives for the table: every row of the window with a name, by
// prefix address.
func (t *fakeTable) expectedNets() []customerNet {
	var nets []customerNet
	for _, r := range t.rows {
		if r.sampledAfter(t.windowCutoff()) && len(r.Net.Names) > 0 {
			nets = append(nets, r.Net)
		}
	}
	sort.Slice(nets, func(i, j int) bool { return nets[i].Prefix.Addr().Less(nets[j].Prefix.Addr()) })
	return nets
}

// fullNets is a full read of the table through readCustomerFull.
func (t *fakeTable) fullNets(tb testing.TB) []customerNet {
	tb.Helper()
	c := newCustomerCache()
	if err := readCustomerFull(context.Background(), t, t.windowCutoff(), c); err != nil {
		tb.Fatal(err)
	}
	return c.nets()
}

func TestCustomerFileRoundTrip(t *testing.T) {
	c := newCustomerCache()
	at := customerNow.Add(-90 * time.Minute).Add(123456 * time.Microsecond)
	mergeAll(c, []customerRow{
		trow("30.0.2.0/24", "de", at, "30.0.2.9", "b.example.net", "30.0.2.1", "a.example.net", "30.0.2.5", ""),
		trow("30.0.1.0/24", " us ", at.Add(time.Minute), "30.0.1.1", "x.example.net"),
		trow("2001:db8:1::/48", "fr", at.Add(2*time.Minute), "2001:db8:1::5", "v6.example.net"),
	})
	c.FullReadAt = customerNow.Add(-24 * time.Hour)
	path := filepath.Join(t.TempDir(), "sub", customerCacheFile)
	if err := writeCustomerFile(path, c, customerNow); err != nil {
		t.Fatal(err)
	}
	got, err := readCustomerFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !got.ReadUntil.Equal(c.ReadUntil) || !got.FullReadAt.Equal(c.FullReadAt) {
		t.Fatalf("times: %v %v, want %v %v", got.ReadUntil, got.FullReadAt, c.ReadUntil, c.FullReadAt)
	}
	if !reflect.DeepEqual(got.Rows, c.Rows) {
		t.Fatalf("rows differ:\n got %+v\nwant %+v", got.Rows, c.Rows)
	}
	if !reflect.DeepEqual(got.nets(), c.nets()) {
		t.Fatal("nets differ")
	}
	if !got.ReadUntil.Equal(at.Add(2 * time.Minute)) {
		t.Fatalf("ReadUntil = %v", got.ReadUntil)
	}
	// Only the target and no temporary file stay.
	entries, _ := os.ReadDir(filepath.Dir(path))
	if len(entries) != 1 || entries[0].Name() != customerCacheFile {
		t.Fatalf("dir = %v", entries)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o640 {
		t.Fatalf("mode = %v", fi.Mode())
	}
}

func TestCustomerFileEmptyCache(t *testing.T) {
	path := filepath.Join(t.TempDir(), customerCacheFile)
	c := newCustomerCache()
	c.FullReadAt = customerNow
	if err := writeCustomerFile(path, c, customerNow); err != nil {
		t.Fatal(err)
	}
	got, err := readCustomerFile(path)
	if err != nil || len(got.Rows) != 0 || got.nets() != nil {
		t.Fatalf("empty: %v %+v", err, got)
	}
}

// encodeFile builds a file by hand, to make the wrong ones.
func encodeFile(t *testing.T, h customerFileHeader, rows []customerFileRow) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz, _ := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	enc := gob.NewEncoder(gz)
	if err := enc.Encode(h); err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if err := enc.Encode(r); err != nil {
			t.Fatal(err)
		}
	}
	gz.Close()
	return buf.Bytes()
}

func goodRows() []customerFileRow {
	return []customerFileRow{{Prefix: "30.0.1.0/24", Country: "US", IPs: []string{"30.0.1.1"}, PTRs: []string{"a.example.net"},
		SampledAt: customerNow.UnixMicro()}}
}

func goodHeader() customerFileHeader {
	return customerFileHeader{Magic: customerCacheMagic, Version: customerCacheVersion, Count: 1,
		ReadUntil: customerNow, FullReadAt: customerNow}
}

func TestCustomerFileUnusableFilesGiveNoCache(t *testing.T) {
	dir := t.TempDir()
	good := encodeFile(t, goodHeader(), goodRows())
	h := goodHeader()
	h.Version++
	wrongVersion := encodeFile(t, h, goodRows())
	h = goodHeader()
	h.Magic = "other"
	wrongMagic := encodeFile(t, h, goodRows())
	h = goodHeader()
	h.Count = 2 // the header says more rows than there are
	shortCount := encodeFile(t, h, goodRows())
	h = goodHeader()
	h.Count = 0 // a row after the count
	extraRow := encodeFile(t, h, goodRows())
	badIP := goodRows()
	badIP[0].IPs[0] = "not-an-ip"
	badRow := encodeFile(t, goodHeader(), badIP)
	badLen := goodRows()
	badLen[0].PTRs = nil
	lenRow := encodeFile(t, goodHeader(), badLen)
	var plain bytes.Buffer
	gob.NewEncoder(&plain).Encode(goodHeader())

	cases := map[string][]byte{
		"empty":             {},
		"garbage":           []byte("this is not a gzip stream at all, just some text"),
		"corrupt":           append(append([]byte{}, good[:len(good)/2]...), bytes.Repeat([]byte{0xAB}, len(good)/2)...),
		"truncated":         good[:len(good)-6],
		"truncated header":  good[:12],
		"not gzipped":       plain.Bytes(),
		"wrong version":     wrongVersion,
		"wrong magic":       wrongMagic,
		"fewer rows":        shortCount,
		"row after count":   extraRow,
		"bad address":       badRow,
		"bad host and name": lenRow,
	}
	// The good file reads.
	goodPath := filepath.Join(dir, "good")
	os.WriteFile(goodPath, good, 0o640)
	if c, err := readCustomerFile(goodPath); err != nil || len(c.Rows) != 1 {
		t.Fatalf("good file: %v", err)
	}
	for name, data := range cases {
		path := filepath.Join(dir, strings.ReplaceAll(name, " ", "_"))
		if err := os.WriteFile(path, data, 0o640); err != nil {
			t.Fatal(err)
		}
		c, err := readCustomerFile(path)
		if err == nil || c != nil || errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s: cache %v, err %v", name, c, err)
			continue
		}
		// Through the loader: a full read with its reason, never an error.
		table := newFakeTable(customerNow, trow("30.0.9.0/24", "US", customerNow.Add(-time.Hour), "30.0.9.1", "z.example.net"))
		nets, st, err := loadCustomerNets(context.Background(), table, path, customerNow, nil)
		if err != nil || !st.Full || st.FullReason != customerFullUnread || len(nets) != 1 || table.sinceCalls != 0 {
			t.Errorf("%s: loader: %v %+v n=%d", name, err, st, len(nets))
		}
		// The bad file was replaced by a good one.
		if c, err := readCustomerFile(path); err != nil || len(c.Rows) != 1 {
			t.Errorf("%s: file not replaced: %v", name, err)
		}
	}
	if _, err := readCustomerFile(filepath.Join(dir, "missing")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing: %v", err)
	}
}

func TestCustomerLoadMissingFileIsAFullRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), customerCacheFile)
	table := newFakeTable(customerNow, trow("30.0.1.0/24", "US", customerNow.Add(-time.Hour), "30.0.1.1", "a.example.net"))
	nets, st, err := loadCustomerNets(context.Background(), table, path, customerNow, nil)
	if err != nil || !st.Full || st.FullReason != customerFullNoFile || st.Read != 1 || len(nets) != 1 {
		t.Fatalf("%v %+v %v", err, st, nets)
	}
	if line := customerLogLine(len(nets), st); line != "locate: customer names: 1 /24s (full read: no saved file)" {
		t.Fatalf("log line %q", line)
	}
}

func TestCustomerIncrementalEqualsFullRead(t *testing.T) {
	old := customerPageRows
	defer func() { customerPageRows = old }()
	for _, page := range []int{1, 2, 3, 20000} {
		customerPageRows = page
		t.Run(fmt.Sprintf("page %d", page), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), customerCacheFile)
			day := 24 * time.Hour
			t0 := customerNow.Add(-2 * day)
			table := newFakeTable(customerNow.Add(-day),
				trow("30.0.1.0/24", "US", t0, "30.0.1.7", "g.example.net", "30.0.1.2", "b.example.net"),                // stays
				trow("30.0.2.0/24", "US", t0, "30.0.2.1", "old.example.net"),                                           // re-sampled with other names
				trow("30.0.3.0/24", "DE", t0, "30.0.3.1", "gone.example.net"),                                          // re-sampled with no name
				trow("30.0.4.0/24", "DE", customerNow.Add(-day).AddDate(0, 0, -199), "30.0.4.1", "ageing.example.net"), // falls out of the window
				trow("30.0.5.0/24", "DE", t0.Add(time.Minute), "30.0.5.1", ""),                                         // no name from the start
				trow("30.0.6.0/24", "FR", t0.Add(2*time.Minute), "30.0.6.1", "late.example.net"),                       // read twice (overlap)
			)
			if nets, st, err := loadCustomerNets(context.Background(), table, path, table.now, nil); err != nil || !st.Full ||
				!reflect.DeepEqual(nets, table.expectedNets()) || len(nets) != 5 {
				t.Fatalf("first read: %v %+v n=%d", err, st, len(nets))
			}

			// A day later: the table changed.
			table.now = customerNow
			table.put(
				trow("30.0.2.0/24", "US", customerNow.Add(-3*time.Hour), "30.0.2.9", "new-b.example.net", "30.0.2.3", "new-a.example.net"),
				trow("30.0.3.0/24", "DE", customerNow.Add(-2*time.Hour), "30.0.3.1", ""),
				trow("30.0.7.0/24", "GB", customerNow.Add(-time.Hour), "30.0.7.1", "fresh.example.net"),
				trow("30.0.0.0/24", "GB", customerNow.Add(-time.Hour), "30.0.0.1", "first.example.net"), // sorts before all
			)
			nets, st, err := loadCustomerNets(context.Background(), table, path, customerNow, nil)
			if err != nil || st.Full {
				t.Fatalf("second read: %v %+v", err, st)
			}
			if table.fullCalls != 1 || table.sinceCalls != 1 {
				t.Fatalf("calls: full %d since %d", table.fullCalls, table.sinceCalls)
			}
			// The incremental read began an hour before the newest row of the first read.
			if want := t0.Add(2 * time.Minute).Add(-customerOverlap); !table.sinceSeen.Equal(want) {
				t.Fatalf("read since %v, want %v", table.sinceSeen, want)
			}
			// The 4 changed rows, and the 3 unchanged ones of the overlap (the hour before t0+2m).
			if st.Read != 7 {
				t.Fatalf("read %d rows from the table", st.Read)
			}
			want := table.expectedNets()
			if !reflect.DeepEqual(nets, want) {
				t.Fatalf("incremental result differs:\n got %+v\nwant %+v", nets, want)
			}
			if !reflect.DeepEqual(nets, table.fullNets(t)) {
				t.Fatal("incremental result differs from a full read")
			}
			byPrefix := map[string]customerNet{}
			for _, n := range nets {
				byPrefix[n.Prefix.String()] = n
			}
			if _, ok := byPrefix["30.0.3.0/24"]; ok {
				t.Error("a /24 re-sampled with no name stays in the result")
			}
			if _, ok := byPrefix["30.0.4.0/24"]; ok {
				t.Error("a /24 out of the window stays in the result")
			}
			if n := byPrefix["30.0.2.0/24"]; len(n.Names) != 2 || n.Names[0].PTR != "new-a.example.net" {
				t.Errorf("re-sampled /24: %+v", n)
			}
			if n := byPrefix["30.0.6.0/24"]; len(n.Names) != 1 {
				t.Errorf("row read twice: %+v", n)
			}
			// The file has the same state: a third read with nothing new reads only the overlap.
			again, st, err := loadCustomerNets(context.Background(), table, path, customerNow.Add(time.Minute), nil)
			if err != nil || st.Full || !reflect.DeepEqual(again, want) {
				t.Fatalf("third read: %v %+v", err, st)
			}
			if st.Read != 2 { // the two rows sampled less than 2 hours ago (the hour before the newest)
				t.Fatalf("third read took %d rows", st.Read)
			}
		})
	}
}

// Rows that share one sampled_at spread over pages and are all read.
func TestCustomerIncrementalManyRowsSameTime(t *testing.T) {
	old := customerPageRows
	customerPageRows = 7
	defer func() { customerPageRows = old }()
	path := filepath.Join(t.TempDir(), customerCacheFile)
	table := newFakeTable(customerNow.Add(-time.Hour))
	if _, _, err := loadCustomerNets(context.Background(), table, path, table.now, nil); err != nil {
		t.Fatal(err)
	}
	table.now = customerNow
	same := customerNow.Add(-10 * time.Minute)
	for i := 0; i < 50; i++ {
		table.put(trow(fmt.Sprintf("31.0.%d.0/24", 49-i), "US", same, fmt.Sprintf("31.0.%d.1", 49-i), "h.example.net"))
	}
	nets, st, err := loadCustomerNets(context.Background(), table, path, customerNow, nil)
	if err != nil || st.Full || st.Read != 50 || len(nets) != 50 || !reflect.DeepEqual(nets, table.expectedNets()) {
		t.Fatalf("%v %+v n=%d", err, st, len(nets))
	}
	for i := 1; i < len(nets); i++ {
		if !nets[i-1].Prefix.Addr().Less(nets[i].Prefix.Addr()) {
			t.Fatal("not in prefix order")
		}
	}
}

// The order of the result is the one of readCustomerNets: /24s by address, names by host address, only
// hosts with a name.
func TestCustomerNetsOrder(t *testing.T) {
	c := newCustomerCache()
	at := customerNow.Add(-time.Hour)
	mergeAll(c, []customerRow{
		trow("30.0.10.0/24", "US", at, "30.0.10.200", "z.example.net", "30.0.10.20", "y.example.net", "30.0.10.3", "x.example.net", "30.0.10.4", ""),
		trow("30.0.9.0/24", "US", at, "30.0.9.1", "a.example.net"),
		trow("9.255.0.0/24", "US", at, "9.255.0.1", "b.example.net"),
		trow("30.0.11.0/24", "US", at, "30.0.11.1", ""), // no name: not in the result
	})
	nets := c.nets()
	var order []string
	for _, n := range nets {
		order = append(order, n.Prefix.String())
	}
	if !reflect.DeepEqual(order, []string{"9.255.0.0/24", "30.0.9.0/24", "30.0.10.0/24"}) {
		t.Fatalf("prefix order %v", order)
	}
	var hosts []string
	for _, nm := range nets[2].Names {
		hosts = append(hosts, nm.IP.String())
	}
	if !reflect.DeepEqual(hosts, []string{"30.0.10.3", "30.0.10.20", "30.0.10.200"}) {
		t.Fatalf("host order %v", hosts)
	}
	if len(c.Rows) != 3 {
		t.Fatalf("rows %d", len(c.Rows))
	}
	// The order survives the file.
	path := filepath.Join(t.TempDir(), customerCacheFile)
	if err := writeCustomerFile(path, c, customerNow); err != nil {
		t.Fatal(err)
	}
	got, err := readCustomerFile(path)
	if err != nil || !reflect.DeepEqual(got.nets(), nets) {
		t.Fatalf("after the file: %v", err)
	}
}

func TestCustomerFullReadDue(t *testing.T) {
	cases := []struct {
		name   string
		full   time.Time
		due    bool
		reason string
	}{
		{"fresh", customerNow.Add(-time.Hour), false, ""},
		{"6 days", customerNow.Add(-6 * 24 * time.Hour), false, ""},
		{"just under 7 days", customerNow.Add(-customerFullReadEvery + time.Minute), false, ""},
		{"7 days", customerNow.Add(-customerFullReadEvery), true, customerFullOld},
		{"8 days", customerNow.Add(-8 * 24 * time.Hour), true, customerFullOld},
		{"in the future", customerNow.Add(time.Hour), true, customerFullFuture},
		{"never", time.Time{}, true, customerFullNoState},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), customerCacheFile)
			c := newCustomerCache()
			mergeAll(c, []customerRow{trow("30.0.1.0/24", "US", customerNow.Add(-2*time.Hour), "30.0.1.1", "a.example.net")})
			c.FullReadAt = tc.full
			if err := writeCustomerFile(path, c, customerNow); err != nil {
				t.Fatal(err)
			}
			table := newFakeTable(customerNow, trow("30.0.1.0/24", "US", customerNow.Add(-2*time.Hour), "30.0.1.1", "a.example.net"))
			_, st, err := loadCustomerNets(context.Background(), table, path, customerNow, nil)
			if err != nil || st.Full != tc.due || st.FullReason != tc.reason {
				t.Fatalf("%v %+v", err, st)
			}
			if tc.due != (table.fullCalls == 1) || tc.due == (table.sinceCalls == 1) {
				t.Fatalf("calls: full %d since %d", table.fullCalls, table.sinceCalls)
			}
			if got, _ := readCustomerFile(path); tc.due && !got.FullReadAt.Equal(customerNow) {
				t.Fatalf("FullReadAt after a full read = %v", got.FullReadAt)
			} else if !tc.due && !got.FullReadAt.Equal(tc.full) {
				t.Fatalf("FullReadAt moved by an incremental read: %v", got.FullReadAt)
			}
		})
	}
}

func TestCustomerReadUntilOnlyAdvances(t *testing.T) {
	c := newCustomerCache()
	at := customerNow.Add(-time.Hour)
	mergeAll(c, []customerRow{trow("30.0.1.0/24", "US", at, "30.0.1.1", "a.example.net")})
	if !c.ReadUntil.Equal(at) {
		t.Fatalf("ReadUntil = %v", c.ReadUntil)
	}
	// An older row (the overlap) and a row with no name or no prefix move nothing back.
	mergeAll(c, []customerRow{
		trow("30.0.2.0/24", "US", at.Add(-30*time.Minute), "30.0.2.1", "b.example.net"),
		trow("30.0.1.0/24", "US", at.Add(-time.Minute), "30.0.1.1", ""),
	})
	if !c.ReadUntil.Equal(at) {
		t.Fatalf("ReadUntil moved back: %v", c.ReadUntil)
	}
	// A newer row, also one with no name, moves it on; a row with an unreadable prefix too.
	mergeAll(c, []customerRow{trow("30.0.3.0/24", "US", at.Add(time.Minute), "30.0.3.1", "")})
	if !c.ReadUntil.Equal(at.Add(time.Minute)) {
		t.Fatalf("ReadUntil = %v", c.ReadUntil)
	}
	mergeAll(c, []customerRow{customerRowOf("garbage", "US", nil, nil, at.Add(time.Hour))})
	if !c.ReadUntil.Equal(at.Add(time.Hour)) || len(c.Rows) != 1 {
		t.Fatalf("ReadUntil = %v rows %d", c.ReadUntil, len(c.Rows))
	}
	// The incremental read starts an hour before it, and never before the cutoff.
	cut := customerNow.AddDate(0, 0, -200)
	if got := incrementalStart(at, cut); !got.Equal(at.Add(-customerOverlap)) {
		t.Fatalf("start %v", got)
	}
	if got := incrementalStart(time.Time{}, cut); !got.Equal(cut) {
		t.Fatalf("start with no ReadUntil %v", got)
	}
	if got := incrementalStart(cut.Add(time.Minute), cut); !got.Equal(cut) {
		t.Fatalf("start near the cutoff %v", got)
	}

	// Through the loader: ReadUntil in the file is the largest sampled_at read so far.
	path := filepath.Join(t.TempDir(), customerCacheFile)
	table := newFakeTable(customerNow, trow("30.0.1.0/24", "US", customerNow.Add(-3*time.Hour), "30.0.1.1", "a.example.net"))
	if _, _, err := loadCustomerNets(context.Background(), table, path, customerNow, nil); err != nil {
		t.Fatal(err)
	}
	check := func(want time.Time) {
		t.Helper()
		if got, err := readCustomerFile(path); err != nil || !got.ReadUntil.Equal(want) {
			t.Fatalf("saved ReadUntil %v (%v), want %v", got.ReadUntil, err, want)
		}
	}
	check(customerNow.Add(-3 * time.Hour))
	table.put(trow("30.0.2.0/24", "US", customerNow.Add(-time.Hour), "30.0.2.1", "b.example.net"))
	if _, _, err := loadCustomerNets(context.Background(), table, path, customerNow, nil); err != nil {
		t.Fatal(err)
	}
	check(customerNow.Add(-time.Hour))
	// Nothing new: the overlap rows come back and ReadUntil stays.
	if _, _, err := loadCustomerNets(context.Background(), table, path, customerNow, nil); err != nil {
		t.Fatal(err)
	}
	check(customerNow.Add(-time.Hour))
}

func TestCustomerPostgresErrorKeepsTheFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), customerCacheFile)
	table := newFakeTable(customerNow, trow("30.0.1.0/24", "US", customerNow.Add(-time.Hour), "30.0.1.1", "a.example.net"))
	if _, _, err := loadCustomerNets(context.Background(), table, path, customerNow, nil); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(path)
	table.failSince = true
	if nets, _, err := loadCustomerNets(context.Background(), table, path, customerNow, nil); err == nil || nets != nil {
		t.Fatalf("incremental failure: %v %v", nets, err)
	}
	if after, _ := os.ReadFile(path); !bytes.Equal(before, after) {
		t.Fatal("the file changed after a failed read")
	}
	// A failed full read saves nothing either.
	os.Remove(path)
	table.failFull = true
	if _, _, err := loadCustomerNets(context.Background(), table, path, customerNow, nil); err == nil {
		t.Fatal("full read failure not returned")
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("a file was saved after a failed read")
	}
}

// A file that cannot be written is logged and the result is still returned.
func TestCustomerWriteFailureIsLoggedNotFatal(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o640); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(blocker, customerCacheFile) // its dir is a file
	table := newFakeTable(customerNow, trow("30.0.1.0/24", "US", customerNow.Add(-time.Hour), "30.0.1.1", "a.example.net"))
	var logged []string
	nets, st, err := loadCustomerNets(context.Background(), table, path, customerNow, func(f string, a ...any) {
		logged = append(logged, fmt.Sprintf(f, a...))
	})
	if err != nil || len(nets) != 1 || !st.Full {
		t.Fatalf("%v %+v", err, st)
	}
	if len(logged) != 2 || logged[0] != "locate: customer names: full read starts from the beginning" ||
		!strings.Contains(logged[1], "could not save") || strings.Contains(logged[1], "example.net") {
		t.Fatalf("log: %v", logged)
	}
}

// Everything in the table is dropped or has no name any more: the result is nil, as for an empty table.
func TestCustomerAllRowsGone(t *testing.T) {
	path := filepath.Join(t.TempDir(), customerCacheFile)
	table := newFakeTable(customerNow.Add(-24*time.Hour), trow("30.0.1.0/24", "US", customerNow.Add(-30*time.Hour), "30.0.1.1", "a.example.net"))
	if nets, _, err := loadCustomerNets(context.Background(), table, path, table.now, nil); err != nil || len(nets) != 1 {
		t.Fatalf("%v %v", err, nets)
	}
	table.now = customerNow
	table.put(trow("30.0.1.0/24", "US", customerNow.Add(-time.Hour), "30.0.1.1", ""))
	nets, st, err := loadCustomerNets(context.Background(), table, path, customerNow, nil)
	if err != nil || st.Full || nets != nil {
		t.Fatalf("%v %+v %v", err, st, nets)
	}
}

func TestCustomerLogLine(t *testing.T) {
	if got := customerLogLine(1843696, customerReadStats{Read: 31250}); got !=
		"locate: customer names: 1843696 /24s (31250 read from Postgres, the others from the saved file)" {
		t.Fatalf("%q", got)
	}
	for _, why := range []string{customerFullNoFile, customerFullOld, customerFullUnread} {
		want := "locate: customer names: 5 /24s (full read: " + why + ")"
		if got := customerLogLine(5, customerReadStats{Full: true, FullReason: why, Read: 9}); got != want {
			t.Fatalf("%q", got)
		}
	}
}

// mergeAll merges rows read from the table with no cutoff in the way.
func mergeAll(c *customerCache, rows []customerRow) { c.merge(rows, time.Time{}) }

func prefixesOf(c *customerCache) []string {
	var out []string
	for _, r := range c.Rows {
		out = append(out, r.Net.Prefix.String())
	}
	return out
}

func fileRow(prefix, ip string) customerFileRow {
	return customerFileRow{Prefix: prefix, Country: "US", IPs: []string{ip}, PTRs: []string{"a.example.net"}, SampledAt: customerNow.UnixMicro()}
}

// A file whose rows are not strictly increasing by prefix is not used (the file is always written
// sorted, so such a file is damaged).
func TestCustomerFileRowsOutOfOrderGiveNoCache(t *testing.T) {
	dir := t.TempDir()
	h := goodHeader()
	h.Count = 2
	cases := map[string][]customerFileRow{
		"sorted":    {fileRow("30.0.1.0/24", "30.0.1.1"), fileRow("30.0.2.0/24", "30.0.2.1")},
		"unsorted":  {fileRow("30.0.2.0/24", "30.0.2.1"), fileRow("30.0.1.0/24", "30.0.1.1")},
		"duplicate": {fileRow("30.0.1.0/24", "30.0.1.1"), fileRow("30.0.1.0/24", "30.0.1.2")},
	}
	for name, rows := range cases {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, encodeFile(t, h, rows), 0o640); err != nil {
			t.Fatal(err)
		}
		c, err := readCustomerFile(path)
		if name == "sorted" {
			if err != nil || len(c.Rows) != 2 {
				t.Fatalf("%s: %v", name, err)
			}
			continue
		}
		if err == nil || c != nil || errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s: cache %v, err %v", name, c, err)
		}
		table := newFakeTable(customerNow, trow("30.0.9.0/24", "US", customerNow.Add(-time.Hour), "30.0.9.1", "z.example.net"))
		nets, st, err := loadCustomerNets(context.Background(), table, path, customerNow, nil)
		if err != nil || !st.Full || st.FullReason != customerFullUnread || len(nets) != 1 {
			t.Errorf("%s: loader %v %+v", name, err, st)
		}
	}
}

// scrambledTable gives the full read in the wrong order: the pages come in reverse prefix order, and
// some prefixes come twice, an old version first and the table's row last.
type scrambledTable struct{ *fakeTable }

func (s scrambledTable) full(_ context.Context, cutoff time.Time, _ string, add func([]customerRow)) error {
	var rows []customerRow
	for _, r := range s.rows {
		if r.sampledAfter(cutoff) {
			rows = append(rows, r)
		}
	}
	sort.Slice(rows, func(i, j int) bool { return rows[j].Net.Prefix.Addr().Less(rows[i].Net.Prefix.Addr()) }) // reverse
	// An old version of the first and last prefixes, read before the real rows.
	var stream []customerRow
	for _, i := range []int{0, len(rows) - 1} {
		old := rows[i]
		old.Net.Names = []customerName{{IP: old.Net.Prefix.Addr().Next(), PTR: "stale.example.net"}}
		old.SampledAt--
		stream = append(stream, old)
	}
	stream = append(stream, rows...)
	// A later sample of one prefix that has no name: the prefix must go.
	if len(rows) > 2 {
		gone := rows[1]
		gone.Net.Names = nil
		stream = append(stream, gone)
	}
	for len(stream) > 0 {
		n := min(2, len(stream))
		add(stream[:n])
		stream = stream[n:]
	}
	return nil
}

func TestCustomerFullReadOutOfOrderPages(t *testing.T) {
	at := customerNow.Add(-time.Hour)
	table := newFakeTable(customerNow)
	for i := 0; i < 9; i++ {
		table.put(trow(fmt.Sprintf("30.0.%d.0/24", i*3), "US", at, fmt.Sprintf("30.0.%d.1", i*3), "a.example.net", fmt.Sprintf("30.0.%d.200", i*3), "b.example.net"))
	}
	table.put(trow("30.0.30.0/24", "US", at.AddDate(0, 0, -300), "30.0.30.1", "old.example.net")) // outside the window
	want := table.expectedNets()
	// The /24 that comes second in the reverse stream (21) is removed by its nameless copy.
	var wantLess []customerNet
	for _, n := range want {
		if n.Prefix.String() != "30.0.21.0/24" {
			wantLess = append(wantLess, n)
		}
	}
	c := newCustomerCache()
	if err := readCustomerFull(context.Background(), scrambledTable{table}, table.windowCutoff(), c); err != nil {
		t.Fatal(err)
	}
	got := c.takeNets()
	if !reflect.DeepEqual(got, wantLess) || c.Rows != nil {
		t.Fatalf("scrambled full read:\n got %d nets %v\nwant %d", len(got), got, len(wantLess))
	}
	// The same pages in order give the same result as the plain table.
	if plain := table.fullNets(t); !reflect.DeepEqual(plain, want) {
		t.Fatal("plain full read differs from the table")
	}
}

func TestCustomerMergePass(t *testing.T) {
	cut := customerNow.AddDate(0, 0, -200)
	fresh := customerNow.Add(-24 * time.Hour)
	saved := func(spare int) *customerCache {
		c := newCustomerCache()
		mergeAll(c, []customerRow{
			trow("30.0.2.0/24", "US", fresh, "30.0.2.1", "keep2.example.net"),
			trow("30.0.4.0/24", "US", fresh, "30.0.4.1", "old4.example.net"),
			trow("30.0.6.0/24", "US", fresh, "30.0.6.1", "old6.example.net"),
			trow("30.0.8.0/24", "US", cut.Add(time.Hour), "30.0.8.1", "ageing8.example.net"),
			trow("30.0.10.0/24", "US", fresh, "30.0.10.1", "keep10.example.net"),
		})
		c.Rows = slices.Clip(c.Rows)            // no spare room: an insert must grow the slice
		c.Rows = slices.Grow(c.Rows, spare)[:5] // or plenty
		return c
	}
	newAt := customerNow.Add(-time.Minute)
	read := func() []customerRow {
		return []customerRow{
			trow("30.0.20.0/24", "DE", newAt, "30.0.20.1", "end.example.net"),                                  // insert at the end
			trow("30.0.0.0/24", "DE", newAt, "30.0.0.1", "start.example.net"),                                  // insert at the very start
			trow("30.0.5.0/24", "DE", newAt, "30.0.5.9", "mid-b.example.net", "30.0.5.2", "mid-a.example.net"), // insert in the middle
			trow("30.0.4.0/24", "DE", newAt, "30.0.4.7", "new4.example.net"),                                   // replace
			trow("30.0.6.0/24", "US", newAt, "30.0.6.1", ""),                                                   // remove (no name)
			trow("30.0.7.0/24", "US", newAt, "30.0.7.1", ""),                                                   // no name, not saved: nothing
			trow("30.0.5.0/24", "DE", newAt.Add(time.Second), "30.0.5.3", "mid-last.example.net"),              // read twice: the last wins
		}
	}
	// 30.0.8 is dropped by the cutoff, which moves on by a day.
	newCut := cut.Add(2 * time.Hour)
	for _, spare := range []int{0, 100} {
		c := saved(spare)
		c.merge(read(), newCut)
		want := []string{"30.0.0.0/24", "30.0.2.0/24", "30.0.4.0/24", "30.0.5.0/24", "30.0.10.0/24", "30.0.20.0/24"}
		if got := prefixesOf(c); !reflect.DeepEqual(got, want) {
			t.Fatalf("spare %d: prefixes %v, want %v", spare, got, want)
		}
		byPrefix := map[string]customerRow{}
		for _, r := range c.Rows {
			byPrefix[r.Net.Prefix.String()] = r
		}
		if r := byPrefix["30.0.4.0/24"]; r.Net.Names[0].PTR != "new4.example.net" || r.Net.Country != "DE" {
			t.Errorf("replace: %+v", r)
		}
		if r := byPrefix["30.0.5.0/24"]; len(r.Net.Names) != 1 || r.Net.Names[0].PTR != "mid-last.example.net" {
			t.Errorf("read twice: %+v", r)
		}
		if r := byPrefix["30.0.2.0/24"]; r.Net.Names[0].PTR != "keep2.example.net" {
			t.Errorf("kept row: %+v", r)
		}
		if !c.ReadUntil.Equal(newAt.Add(time.Second)) {
			t.Errorf("ReadUntil %v", c.ReadUntil)
		}
		if n := len(c.Rows); spare > 0 && cap(c.Rows) < n {
			t.Errorf("len %d cap %d", n, cap(c.Rows))
		}
		for i := 1; i < len(c.Rows); i++ {
			if prefixCmp(c.Rows[i-1].Net.Prefix, c.Rows[i].Net.Prefix) >= 0 {
				t.Fatal("rows not strictly increasing")
			}
		}
	}
	// Only replaces, removes and drops: no insert, nothing allocated for the rows.
	c := saved(0)
	before := &c.Rows[0]
	c.merge([]customerRow{trow("30.0.4.0/24", "DE", newAt, "30.0.4.7", "new4.example.net"), trow("30.0.6.0/24", "US", newAt, "30.0.6.1", "")}, newCut)
	if got := prefixesOf(c); !reflect.DeepEqual(got, []string{"30.0.2.0/24", "30.0.4.0/24", "30.0.10.0/24"}) {
		t.Fatalf("in place: %v", got)
	}
	if &c.Rows[0] != before {
		t.Error("the saved slice was copied although nothing was inserted")
	}
	// Nothing read and no old row: unchanged. An empty cache takes the rows as they come.
	d := saved(0)
	d.merge(nil, cut)
	if len(d.Rows) != 5 {
		t.Fatalf("nothing read: %d rows", len(d.Rows))
	}
	e := newCustomerCache()
	e.merge(read(), newCut)
	if got := prefixesOf(e); !reflect.DeepEqual(got, []string{"30.0.0.0/24", "30.0.4.0/24", "30.0.5.0/24", "30.0.20.0/24"}) {
		t.Fatalf("empty cache: %v", got)
	}
}

// A row sampled after the read started (while it ran) must not move ReadUntil past the start: the
// next incremental read then starts the overlap before the start and cannot skip a row that lies
// behind a page already read.
func TestCustomerReadUntilNotAfterTheReadStarted(t *testing.T) {
	tbl := newFakeTable(customerNow,
		trow("30.0.1.0/24", "US", customerNow.Add(-time.Hour), "30.0.1.1", "a.example.net"),
		trow("30.0.2.0/24", "US", customerNow.Add(20*time.Minute), "30.0.2.1", "b.example.net"))
	path := filepath.Join(t.TempDir(), customerCacheFile)
	for _, want := range []bool{true, false} {
		nets, st, err := loadCustomerNets(context.Background(), tbl, path, customerNow, nil)
		if err != nil || st.Full != want || len(nets) != 2 {
			t.Fatalf("full %v: %+v %d /24s %v", want, st, len(nets), err)
		}
		c, err := readCustomerFile(path)
		if err != nil || !c.ReadUntil.Equal(customerNow) {
			t.Fatalf("full %v: saved ReadUntil %v, want the start of the read %v (%v)", want, c.ReadUntil, customerNow, err)
		}
	}
}

// resumeTable has 10 /24s (30.0.10.0 to 30.0.28.0, every second one), all sampled 3 hours before customerNow.
func resumeTable() *fakeTable {
	tbl := newFakeTable(customerNow)
	for i := 0; i < 10; i++ {
		p := 10 + 2*i
		tbl.put(trow(fmt.Sprintf("30.0.%d.0/24", p), "US", customerNow.Add(-3*time.Hour), fmt.Sprintf("30.0.%d.1", p), fmt.Sprintf("old%d.example.net", p)))
	}
	return tbl
}

func withPageRows(t *testing.T, n int) {
	old := customerPageRows
	customerPageRows = n
	t.Cleanup(func() { customerPageRows = old })
}

func partialOf(path string) string { return filepath.Join(filepath.Dir(path), customerPartialFile) }

func exists(path string) bool { _, err := os.Stat(path); return err == nil }

type logLines []string

func (l *logLines) add(f string, a ...any) { *l = append(*l, fmt.Sprintf(f, a...)) }

func (l logLines) has(sub string) bool {
	for _, s := range l {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// no line holds a prefix, an address or a name.
func (l logLines) clean(t *testing.T) {
	t.Helper()
	for _, s := range l {
		if strings.Contains(s, "30.0.") || strings.Contains(s, "example.net") {
			t.Errorf("log line with data: %q", s)
		}
	}
}

func TestCustomerFullReadContinuesAfterAFailure(t *testing.T) {
	withPageRows(t, 3)
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), customerCacheFile)
	tbl := resumeTable()
	var logs logLines

	// Attempt 1: two pages (6 /24s), then the statement timeout.
	tbl.failAfterPages = 2
	nets, st, err := loadCustomerNets(ctx, tbl, path, customerNow, logs.add)
	if err == nil || nets != nil || st.Read != 6 {
		t.Fatalf("attempt 1: %v %+v", err, st)
	}
	if exists(path) {
		t.Fatal("a main file after a failed full read")
	}
	part, h, err := readPartialFile(partialOf(path))
	if err != nil || len(part.Rows) != 6 || h.Cursor != "30.0.20.0/24" || !h.StartedAt.Equal(customerNow) {
		t.Fatalf("partial file: %v %+v", err, h)
	}
	if !logs.has("full read starts from the beginning") || !logs.has("the full read failed after 6 /24s") {
		t.Fatalf("log: %v", logs)
	}

	// Attempt 2, 10 minutes later: one more page, then it fails again. The file keeps the first start.
	tbl.failAfterPages, tbl.fullRowsServed = 1, 0
	if _, st, err = loadCustomerNets(ctx, tbl, path, customerNow.Add(10*time.Minute), logs.add); err == nil || st.Resumed != 6 {
		t.Fatalf("attempt 2: %v %+v", err, st)
	}
	if tbl.lastAfter != "30.0.20.0/24" || tbl.fullRowsServed != 3 {
		t.Fatalf("attempt 2 read after %q, %d rows", tbl.lastAfter, tbl.fullRowsServed)
	}
	part, h, err = readPartialFile(partialOf(path))
	if err != nil || len(part.Rows) != 9 || h.Cursor != "30.0.26.0/24" || !h.StartedAt.Equal(customerNow) {
		t.Fatalf("partial file after attempt 2: %v %+v", err, h)
	}

	// Between the attempts: a /24 is sampled again with other names (before the cursor), a new /24
	// appears before the cursor, and one after it.
	tbl.put(
		trow("30.0.12.0/24", "US", customerNow.Add(15*time.Minute), "30.0.12.1", "new12.example.net"),
		trow("30.0.5.0/24", "DE", customerNow.Add(20*time.Minute), "30.0.5.1", "five.example.net"),
		trow("30.0.40.0/24", "DE", customerNow.Add(25*time.Minute), "30.0.40.1", "forty.example.net"),
	)
	// Attempt 3 finishes: it reads only what comes after the cursor (the last old row and the new /24 at the end),
	// then the rows sampled since the first start.
	tbl.failAfterPages, tbl.fullRowsServed, tbl.sinceCalls = 0, 0, 0
	later := customerNow.Add(time.Hour)
	logs = nil
	nets, st, err = loadCustomerNets(ctx, tbl, path, later, logs.add)
	if err != nil || !st.Full || st.FullReason != customerFullNoFile || st.Resumed != 9 {
		t.Fatalf("attempt 3: %v %+v", err, st)
	}
	if tbl.lastAfter != "30.0.26.0/24" || tbl.fullRowsServed != 2 || tbl.sinceCalls != 1 {
		t.Fatalf("attempt 3 read after %q, %d rows, %d since reads", tbl.lastAfter, tbl.fullRowsServed, tbl.sinceCalls)
	}
	if want := customerNow.Add(-customerOverlap); !tbl.sinceSeen.Equal(want) {
		t.Fatalf("since %v, want %v (an hour before the first start)", tbl.sinceSeen, want)
	}
	// 2 rows after the cursor, and the 3 rows sampled again since the first start.
	if st.Read != 2+3 {
		t.Fatalf("read %d rows in this attempt", st.Read)
	}
	if want := tbl.expectedNets(); !reflect.DeepEqual(nets, want) {
		t.Fatalf("continued result differs from the table:\n got %d /24s\nwant %d", len(nets), len(want))
	}
	if !reflect.DeepEqual(nets, tbl.fullNets(t)) {
		t.Fatal("continued result differs from a plain full read")
	}
	var five, twelve bool
	for _, n := range nets {
		five = five || n.Prefix.String() == "30.0.5.0/24"
		twelve = twelve || (n.Prefix.String() == "30.0.12.0/24" && n.Names[0].PTR == "new12.example.net")
	}
	if !five || !twelve {
		t.Fatal("a row sampled again between the attempts is not current")
	}
	if exists(partialOf(path)) {
		t.Fatal("the partial file stays after the full read")
	}
	c, err := readCustomerFile(path)
	if err != nil || !c.FullReadAt.Equal(later) {
		t.Fatalf("main file: %v", err)
	}
	// Rows sampled after the first start are no news for the next incremental read.
	if c.ReadUntil.After(customerNow) {
		t.Fatalf("ReadUntil %v is after the first start %v", c.ReadUntil, customerNow)
	}
	if !logs.has("full read continues after 9 /24s of an earlier attempt") {
		t.Fatalf("log: %v", logs)
	}
	logs.clean(t)
	if got := customerLogLine(len(nets), st); got !=
		fmt.Sprintf("locate: customer names: %d /24s (full read: no saved file; continued after 9 /24s of an earlier attempt)", len(nets)) {
		t.Fatalf("%q", got)
	}
	// The next read is incremental.
	if _, st, err = loadCustomerNets(ctx, tbl, path, later.Add(time.Minute), nil); err != nil || st.Full {
		t.Fatalf("next read: %v %+v", err, st)
	}
}

func TestCustomerPartialFileNotUsable(t *testing.T) {
	withPageRows(t, 3)
	mk := func(startedAt time.Time, cursor string) func(path string) {
		return func(path string) {
			c := newCustomerCache()
			mergeAll(c, []customerRow{
				trow("30.0.2.0/24", "US", customerNow.Add(-time.Hour), "30.0.2.1", "stale2.example.net"),
				trow("30.0.4.0/24", "US", customerNow.Add(-time.Hour), "30.0.4.1", "stale4.example.net"),
			})
			if err := writeCustomerRows(path, c, customerFileHeader{Magic: customerPartialMagic, Cursor: cursor, StartedAt: startedAt}, customerNow); err != nil {
				t.Fatal(err)
			}
		}
	}
	cases := map[string]func(path string){
		"older than 24 hours": mk(customerNow.Add(-customerPartialMaxAge-time.Minute), "30.0.4.0/24"),
		"exactly 24 hours":    mk(customerNow.Add(-customerPartialMaxAge), "30.0.4.0/24"),
		"in the future":       mk(customerNow.Add(time.Minute), "30.0.4.0/24"),
		"no start":            mk(time.Time{}, "30.0.4.0/24"),
		"cursor not the last": mk(customerNow.Add(-time.Hour), "30.0.2.0/24"),
		"cursor empty":        mk(customerNow.Add(-time.Hour), ""),
		"garbage":             func(path string) { os.WriteFile(path, []byte("not a gzip stream"), 0o640) },
		"main file": func(path string) {
			c := newCustomerCache()
			mergeAll(c, []customerRow{trow("30.0.2.0/24", "US", customerNow.Add(-time.Hour), "30.0.2.1", "stale.example.net")})
			writeCustomerFile(path, c, customerNow)
		},
	}
	for name, make := range cases {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), customerCacheFile)
			make(partialOf(path))
			tbl := resumeTable()
			nets, st, err := loadCustomerNets(context.Background(), tbl, path, customerNow, nil)
			if err != nil || st.Resumed != 0 || tbl.lastAfter != "" || tbl.fullRowsServed != 10 {
				t.Fatalf("%v %+v after %q, %d rows", err, st, tbl.lastAfter, tbl.fullRowsServed)
			}
			if !reflect.DeepEqual(nets, tbl.expectedNets()) {
				t.Fatal("result holds rows of the unusable partial file")
			}
			if exists(partialOf(path)) {
				t.Fatal("the unusable partial file stays")
			}
		})
	}
	// A good one is used (the control of the cases above).
	path := filepath.Join(t.TempDir(), customerCacheFile)
	mk(customerNow.Add(-time.Hour), "30.0.4.0/24")(partialOf(path))
	tbl := resumeTable()
	if _, st, err := loadCustomerNets(context.Background(), tbl, path, customerNow, nil); err != nil || st.Resumed != 2 || tbl.lastAfter != "30.0.4.0/24" {
		t.Fatalf("control: %v %+v after %q", err, st, tbl.lastAfter)
	}
}

// The two kinds of file are never read as each other.
func TestCustomerMainAndPartialFilesAreDistinct(t *testing.T) {
	dir := t.TempDir()
	c := newCustomerCache()
	mergeAll(c, []customerRow{trow("30.0.2.0/24", "US", customerNow.Add(-time.Hour), "30.0.2.1", "a.example.net")})
	main, partial := filepath.Join(dir, "main"), filepath.Join(dir, "partial")
	if err := writeCustomerFile(main, c, customerNow); err != nil {
		t.Fatal(err)
	}
	if err := writeCustomerRows(partial, c, customerFileHeader{Magic: customerPartialMagic, Cursor: "30.0.2.0/24", StartedAt: customerNow}, customerNow); err != nil {
		t.Fatal(err)
	}
	if _, err := readCustomerFile(partial); err == nil || errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("partial file read as the main file: %v", err)
	}
	if _, _, err := readPartialFile(main); err == nil || errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("main file read as a partial file: %v", err)
	}
	if got, err := readCustomerFile(main); err != nil || len(got.Rows) != 1 {
		t.Fatalf("main file: %v", err)
	}
	if got, h, err := readPartialFile(partial); err != nil || len(got.Rows) != 1 || h.Cursor != "30.0.2.0/24" || !h.StartedAt.Equal(customerNow) {
		t.Fatalf("partial file: %v %+v", err, h)
	}
	// A partial file with no /24 with a name, or rows out of order, is not saved.
	empty, bad := newCustomerCache(), newCustomerCache()
	bad.Rows = []customerRow{trow("30.0.5.0/24", "US", customerNow, "30.0.5.1", "b.example.net"), trow("30.0.3.0/24", "US", customerNow, "30.0.3.1", "c.example.net")}
	for name, cc := range map[string]*customerCache{"empty": empty, "out of order": bad} {
		path := filepath.Join(dir, "none-"+strings.ReplaceAll(name, " ", "-"))
		savePartial(path, cc, customerNow, customerNow, func(string, ...any) {})
		if exists(path) {
			t.Errorf("%s: a partial file was saved", name)
		}
	}
}

func TestCustomerWeeklyFullReadFailureFallsBack(t *testing.T) {
	withPageRows(t, 2)
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), customerCacheFile)
	first := customerNow.AddDate(0, 0, -8)
	tbl := resumeTable()
	tbl.now = first
	for p := range tbl.rows {
		r := tbl.rows[p]
		r.SampledAt = first.Add(-2 * time.Hour).UnixMicro()
		tbl.rows[p] = r
	}
	if _, st, err := loadCustomerNets(ctx, tbl, path, first, nil); err != nil || !st.Full {
		t.Fatalf("first read: %v %+v", err, st)
	}
	tbl.now = customerNow
	tbl.put(
		trow("30.0.12.0/24", "US", customerNow.Add(-time.Hour), "30.0.12.1", "new12.example.net"),
		trow("30.0.50.0/24", "DE", customerNow.Add(-30*time.Minute), "30.0.50.1", "fifty.example.net"),
	)
	var logs logLines
	tbl.failAfterPages, tbl.sinceCalls = 1, 0
	nets, st, err := loadCustomerNets(ctx, tbl, path, customerNow, logs.add)
	if err != nil || st.Full || st.FullReason != "" {
		t.Fatalf("fallback: %v %+v", err, st)
	}
	if !reflect.DeepEqual(nets, tbl.expectedNets()) || tbl.sinceCalls != 1 {
		t.Fatalf("fallback result differs from the table (%d since reads)", tbl.sinceCalls)
	}
	if !logs.has("the full read failed, using the saved file") {
		t.Fatalf("log: %v", logs)
	}
	logs.clean(t)
	c, err := readCustomerFile(path)
	if err != nil || !c.FullReadAt.Equal(first) {
		t.Fatalf("FullReadAt after the fallback: %v %v, want %v", c.FullReadAt, err, first)
	}
	if part, h, err := readPartialFile(partialOf(path)); err != nil || len(part.Rows) != 2 || h.Cursor != "30.0.12.0/24" {
		t.Fatalf("partial file: %v %+v", err, h)
	}
	// The next rebuild tries the full read again and continues it.
	tbl.failAfterPages, tbl.fullRowsServed = 0, 0
	again := customerNow.Add(time.Minute)
	nets, st, err = loadCustomerNets(ctx, tbl, path, again, nil)
	if err != nil || !st.Full || st.Resumed != 2 || tbl.lastAfter != "30.0.12.0/24" {
		t.Fatalf("next rebuild: %v %+v after %q", err, st, tbl.lastAfter)
	}
	if !reflect.DeepEqual(nets, tbl.expectedNets()) {
		t.Fatal("continued weekly read differs from the table")
	}
	if c, err = readCustomerFile(path); err != nil || !c.FullReadAt.Equal(again) || exists(partialOf(path)) {
		t.Fatalf("after the continued read: %v %v", c.FullReadAt, err)
	}
	// Both the full read and the incremental read fail: the error is returned.
	tbl.failAfterPages, tbl.failSince = 1, true
	if _, _, err = loadCustomerNets(ctx, tbl, path, again.AddDate(0, 0, 8), nil); err == nil {
		t.Fatal("no error when both reads failed")
	}
}

func TestCustomerFullReadFailureWithoutAFile(t *testing.T) {
	withPageRows(t, 3)
	path := filepath.Join(t.TempDir(), customerCacheFile)
	tbl := resumeTable()
	tbl.failAfterPages = 1
	nets, _, err := loadCustomerNets(context.Background(), tbl, path, customerNow, nil)
	if err == nil || nets != nil {
		t.Fatalf("%v %v", nets, err)
	}
	if exists(path) || !exists(partialOf(path)) {
		t.Fatalf("files: main %v, partial %v", exists(path), exists(partialOf(path)))
	}
	// A failure before any page gives nothing to save.
	os.Remove(partialOf(path))
	tbl.failFull = true
	if _, _, err = loadCustomerNets(context.Background(), tbl, path, customerNow, nil); err == nil || exists(partialOf(path)) {
		t.Fatalf("%v, partial %v", err, exists(partialOf(path)))
	}
}

// A continued full read whose incremental read fails keeps the partial file, so the work is not lost.
func TestCustomerContinuedReadWhoseIncrementalReadFails(t *testing.T) {
	withPageRows(t, 3)
	path := filepath.Join(t.TempDir(), customerCacheFile)
	tbl := resumeTable()
	tbl.failAfterPages = 1
	loadCustomerNets(context.Background(), tbl, path, customerNow, nil)
	tbl.failAfterPages, tbl.failSince = 0, true
	if _, _, err := loadCustomerNets(context.Background(), tbl, path, customerNow.Add(time.Minute), nil); err == nil {
		t.Fatal("no error")
	}
	if exists(path) || !exists(partialOf(path)) {
		t.Fatalf("files: main %v, partial %v", exists(path), exists(partialOf(path)))
	}
}
