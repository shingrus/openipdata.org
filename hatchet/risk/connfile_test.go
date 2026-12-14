package risk

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"openipdata.org/hatchet/ipdata"
	"openipdata.org/hatchet/rdnsrules"
)

// oldConnAgg is a copy of the classification as it was before the saved file (maps per row, the
// whole table in one pass). The new code must give the same result for the same rows.
type oldConnAgg struct {
	nets    map[netip.Prefix]string
	pending map[netip.Prefix]map[string]int
	domains map[string]map[string]int
	bad     int
}

func oldMajority(counts map[string]int) string {
	total, best, bestN := 0, "", 0
	for k, n := range counts {
		total += n
		if n > bestN || (n == bestN && k < best) {
			best, bestN = k, n
		}
	}
	if bestN*2 > total {
		return best
	}
	return ""
}

func (a *oldConnAgg) add(prefixText string, names []string) {
	p, err := netip.ParsePrefix(prefixText)
	if err != nil || !p.Addr().Is4() || p.Bits() != 24 || p.Masked() != p || !ipdata.PublicV4(p.Addr()) {
		a.bad++
		return
	}
	total := map[string]int{}
	perDomain := map[string]map[string]int{}
	unkinded := map[string]int{}
	for _, n := range names {
		d := rdnsrules.RegisteredDomain(n)
		k := nameKind(n, d)
		if k == "" {
			if d != "" {
				unkinded[d]++
			}
			continue
		}
		total[k]++
		if d != "" {
			if perDomain[d] == nil {
				perDomain[d] = map[string]int{}
			}
			perDomain[d][k]++
		}
	}
	for d, c := range perDomain {
		if k := oldMajority(c); k != "" {
			if a.domains[d] == nil {
				a.domains[d] = map[string]int{}
			}
			a.domains[d][k]++
		}
	}
	kind := oldMajority(total)
	a.nets[p] = kind
	if kind == "" && len(unkinded) > 0 {
		a.pending[p] = unkinded
	}
}

func (a *oldConnAgg) finish() connResult {
	learned := map[string]string{}
	for d, c := range a.domains {
		total, best, bestN := 0, "", 0
		for k, n := range c {
			total += n
			if n > bestN || (n == bestN && k < best) {
				best, bestN = k, n
			}
		}
		if total >= connDomainMinNets && float64(bestN) >= connDomainMinShare*float64(total) {
			learned[d] = best
		}
	}
	res := connResult{kinds: map[string]int{}, domainsLearned: len(learned)}
	for p, kind := range a.nets {
		if kind != "" {
			res.byWords++
		} else if dom := a.pending[p]; len(dom) > 0 {
			votes := map[string]int{}
			for d, n := range dom {
				if k, ok := learned[d]; ok {
					votes[k] += n
				}
			}
			if kind = oldMajority(votes); kind != "" {
				res.byDomain++
			}
		}
		if kind == "" {
			continue
		}
		res.kinds[kind]++
		res.rows = append(res.rows, inputRow{prefix: p, kind: "connection", value: kind})
	}
	return res
}

// oldResult is the old read of a table's rows with sampled_at after the cutoff.
func oldResult(table map[string]connRow, cutoff time.Time) (connResult, int, bool) {
	a := &oldConnAgg{nets: map[netip.Prefix]string{}, pending: map[netip.Prefix]map[string]int{}, domains: map[string]map[string]int{}}
	n := 0
	for _, r := range table {
		if r.at > cutoff.UnixMicro() {
			n++
			a.add(r.prefix, r.names)
		}
	}
	return a.finish(), a.bad, n > 0
}

func sameResult(t *testing.T, label string, got connResult, gotBad int, want connResult, wantBad int) {
	t.Helper()
	g, w := slices.Clone(got.rows), slices.Clone(want.rows)
	cmp := func(a, b inputRow) int { return prefixCmp(a.prefix, b.prefix) }
	slices.SortFunc(g, cmp)
	slices.SortFunc(w, cmp)
	if !slices.Equal(g, w) || got.byWords != want.byWords || got.byDomain != want.byDomain ||
		got.domainsLearned != want.domainsLearned || !maps.Equal(got.kinds, want.kinds) || gotBad != wantBad {
		t.Errorf("%s: rows %d/%d byWords %d/%d byDomain %d/%d learned %d/%d kinds %v/%v bad %d/%d", label,
			len(got.rows), len(want.rows), got.byWords, want.byWords, got.byDomain, want.byDomain,
			got.domainsLearned, want.domainsLearned, got.kinds, want.kinds, gotBad, wantBad)
	}
}

// randomNames makes the names of one /24 from a mix of styles: a domain that is mostly words, one
// that is mostly without, education, mixed kinds, no domain, empty names.
func randomNames(rng *rand.Rand) []string {
	all := slices.Concat(connMobileWords, connResidentialWords, connBusinessWords)
	// the first three domains use one kind of words, so some are learned
	domains := []string{"att.net", "comcast.net", "carrier.net", "uni.edu", "ox.ac.uk", "mixed.net", "tiny.org", "x.co.uk", "plain.example", "home.pl"}
	one := func(d string) string {
		words := all
		switch d {
		case "att.net", "comcast.net":
			words = connResidentialWords
		case "carrier.net":
			words = connMobileWords
		}
		switch rng.Intn(8) {
		case 0, 1, 2:
			return fmt.Sprintf("%s-%d-%d.%s", words[rng.Intn(len(words))], rng.Intn(255), rng.Intn(255), d)
		case 3:
			return fmt.Sprintf("host%d.cs.%s", rng.Intn(255), d)
		case 4:
			return fmt.Sprintf("lightspeed-%d.%s", rng.Intn(255), d)
		case 5:
			return fmt.Sprintf("%d-%d.%s.%s", rng.Intn(255), rng.Intn(255), words[rng.Intn(len(words))], d)
		case 6:
			return []string{"", "localhost", "1.2.3.4", "x"}[rng.Intn(4)]
		}
		return fmt.Sprintf("a%d.%s", rng.Intn(99), d)
	}
	n := rng.Intn(5)
	names := make([]string, 0, n)
	switch rng.Intn(3) {
	case 0: // one domain, the one-kind ones
		d := domains[rng.Intn(3)]
		for i := 0; i < n; i++ {
			names = append(names, one(d))
		}
	default:
		for i := 0; i < n; i++ {
			names = append(names, one(domains[rng.Intn(len(domains))]))
		}
	}
	return names
}

var badPrefixes = []string{"10.0.1.0/24", "8.8.8.0/23", "2001:db8::/32", "8.8.8.0/25", "192.168.0.0/24", "127.0.0.0/24"}

// randomTable is a table of n rows with sampled_at between from and to.
func randomTable(rng *rand.Rand, n int, from, to time.Time) map[string]connRow {
	table := map[string]connRow{}
	for i := 0; i < n; i++ {
		prefix := fmt.Sprintf("%d.%d.%d.0/24", 20+i/65536, (i/256)%256, i%256)
		if i%97 == 0 {
			prefix = badPrefixes[(i/97)%len(badPrefixes)]
		}
		at := from.Add(time.Duration(rng.Int63n(int64(to.Sub(from))))).UnixMicro()
		table[prefix] = connRow{prefix: prefix, names: randomNames(rng), at: at}
	}
	return table
}

// fakeSource is a table in memory read in pages like Postgres.
type fakeSource struct {
	rows      map[string]connRow
	missing   bool
	existsErr error
	failPage  int   // the page (0 is the first of a read) that fails; -1 never
	failErr   error // the error of the failed page (default: a Postgres timeout)
	sinces    []time.Time
	served    int // rows handed out in total
	pagesOK   int // pages handed out in total
	afterPage func(page int)
}

var errTimeout = &pgconn.PgError{Code: "57014", Message: "canceling statement due to statement timeout, row 1.2.3.4 secretname"}

func newFake(rows map[string]connRow) *fakeSource { return &fakeSource{rows: rows, failPage: -1} }

func (f *fakeSource) exists(ctx context.Context) (bool, error) {
	return !f.missing, f.existsErr
}

func (f *fakeSource) since(ctx context.Context, since time.Time, add func([]connRow)) error {
	f.sinces = append(f.sinces, since)
	var list []connRow
	for _, r := range f.rows {
		if r.at > since.UnixMicro() {
			list = append(list, r)
		}
	}
	slices.SortFunc(list, func(a, b connRow) int {
		if a.at != b.at {
			return int(a.at - b.at)
		}
		return prefixCmp(netip.MustParsePrefix(a.prefix), netip.MustParsePrefix(b.prefix))
	})
	for page := 0; ; page++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if page == f.failPage {
			if f.failErr != nil {
				return f.failErr
			}
			return errTimeout
		}
		lo := min(page*connPageRows, len(list))
		hi := min(lo+connPageRows, len(list))
		rows := slices.Clone(list[lo:hi])
		add(rows)
		f.served += len(rows)
		f.pagesOK++
		if f.afterPage != nil {
			f.afterPage(page)
		}
		if len(rows) < connPageRows {
			return nil
		}
	}
}

type testLog struct {
	mu    sync.Mutex
	lines []string
}

func (l *testLog) log(format string, args ...any) {
	l.mu.Lock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
	l.mu.Unlock()
}

func (l *testLog) text() string { return strings.Join(l.lines, "\n") }

// smallPages makes pages of n rows, and empties the in-process cache for the test (and after it).
func smallPages(t *testing.T, n int) {
	resetCaches()
	t.Cleanup(resetCaches)
	old := connPageRows
	connPageRows = n
	t.Cleanup(func() { connPageRows = old })
}

func runConn(t *testing.T, ctx context.Context, src connSource, path string, now time.Time) (connOutcome, *testLog, error) {
	t.Helper()
	l := &testLog{}
	out, err := readConnectionCached(ctx, src, path, now, l.log)
	return out, l, err
}

func mustRun(t *testing.T, src connSource, path string, now time.Time) (connOutcome, *testLog) {
	t.Helper()
	out, l, err := runConn(t, context.Background(), src, path, now)
	if err != nil {
		t.Fatal(err)
	}
	return out, l
}

// TestConnEntriesEqualOldRead: the entries give the result of the old whole-table read.
func TestConnEntriesEqualOldRead(t *testing.T) {
	resetCaches()
	t.Cleanup(resetCaches)
	rng := rand.New(rand.NewSource(1))
	table := randomTable(rng, 6000, testNow.Add(-100*24*time.Hour), testNow)
	var rows []connRow
	for _, r := range table {
		rows = append(rows, r)
	}
	got, gotBad := resultOfRows(rows)
	want, wantBad, _ := oldResult(table, testNow.Add(-connWindow))
	sameResult(t, "6000 rows", got, gotBad, want, wantBad)
	if want.domainsLearned == 0 || want.byDomain == 0 || want.kinds["education"] == 0 || want.kinds["mobile"] == 0 || wantBad == 0 {
		t.Fatalf("the random table does not exercise the rules: learned %d byDomain %d kinds %v bad %d", want.domainsLearned, want.byDomain, want.kinds, wantBad)
	}
	// the order of the entries does not matter
	rng.Shuffle(len(rows), func(i, j int) { rows[i], rows[j] = rows[j], rows[i] })
	got, gotBad = resultOfRows(rows)
	sameResult(t, "shuffled", got, gotBad, want, wantBad)
}

// TestConnIncrementalEqualsFullRead runs the read many times over a changing table (new rows, rows
// sampled again, rows committed late within the overlap, expiry), through the file, and compares each
// result with the old whole-table read.
func TestConnIncrementalEqualsFullRead(t *testing.T) {
	smallPages(t, 500)
	rng := rand.New(rand.NewSource(2))
	now := testNow
	table := randomTable(rng, 3000, now.Add(-190*24*time.Hour), now.Add(-time.Hour))
	src := newFake(table)
	path := filepath.Join(t.TempDir(), connFileName)
	check := func(label string) connOutcome {
		t.Helper()
		out, _ := mustRun(t, src, path, now)
		want, wantBad, ok := oldResult(table, now.Add(-connWindow))
		if out.ok != ok || out.stale {
			t.Fatalf("%s: ok %v/%v stale %v", label, out.ok, ok, out.stale)
		}
		sameResult(t, label, out.res, out.bad, want, wantBad)
		return out
	}
	first := check("first read")
	if first.read != len(table) {
		t.Errorf("first read %d rows, table has %d", first.read, len(table))
	}
	for step := 1; step <= 8; step++ {
		now = now.Add(time.Duration(6+step*7) * time.Hour)
		if step == 6 {
			now = now.Add(50 * 24 * time.Hour) // rows leave the window
		}
		fresh := func(i int) time.Time { return now.Add(-time.Duration(rng.Intn(5*60)+1) * time.Minute) }
		// new /24s
		for i := 0; i < 150; i++ {
			prefix := fmt.Sprintf("%d.%d.%d.0/24", 100+step, i/256, i%256)
			table[prefix] = connRow{prefix: prefix, names: randomNames(rng), at: fresh(i).UnixMicro()}
		}
		// /24s sampled again, with other names
		n := 0
		for prefix := range table {
			if n++; n%25 == 0 {
				table[prefix] = connRow{prefix: prefix, names: randomNames(rng), at: fresh(n).UnixMicro()}
			}
		}
		// a row committed late, but within the overlap before the newest row already read
		late := fmt.Sprintf("%d.99.0.0/24", 100+step)
		table[late] = connRow{prefix: late, names: []string{"dsl-1.late.net"}, at: now.Add(-6*time.Hour - 30*time.Minute).UnixMicro()}
		out := check(fmt.Sprintf("step %d", step))
		if out.read == 0 || out.read > len(table)/2 && step < 6 {
			t.Errorf("step %d read %d rows of %d: not incremental", step, out.read, len(table))
		}
	}
	// the state of the file holds nothing older than the window and each prefix once
	st, err := readConnFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for i, e := range st.entries {
		if e.at <= now.Add(-connWindow).UnixMicro() || (i > 0 && prefixCmp(st.entries[i-1].prefix, e.prefix) >= 0) {
			t.Fatalf("entry %d: %+v", i, e)
		}
	}
}

// TestConnOverlap: the next read starts one hour before the newest row read; a row committed later
// than that is missed (documented), and the file deleted reads everything again.
func TestConnOverlap(t *testing.T) {
	resetCaches()
	t.Cleanup(resetCaches)
	now := testNow
	table := map[string]connRow{
		"8.8.8.0/24": {prefix: "8.8.8.0/24", names: []string{"dsl-1.x.net"}, at: now.Add(-3 * time.Hour).UnixMicro()},
		"8.8.9.0/24": {prefix: "8.8.9.0/24", names: []string{"dsl-1.x.net"}, at: now.Add(-2 * time.Hour).UnixMicro()},
	}
	src := newFake(table)
	path := filepath.Join(t.TempDir(), connFileName)
	out, _ := mustRun(t, src, path, now)
	if !out.ok || len(out.res.rows) != 2 || !out.readUntil.Equal(now.Add(-2*time.Hour)) {
		t.Fatalf("%+v", out)
	}
	if !src.sinces[0].Equal(now.Add(-connWindow)) {
		t.Errorf("first read starts at %v", src.sinces[0])
	}
	// committed 30 minutes before the newest row: inside the overlap, found
	table["8.8.10.0/24"] = connRow{prefix: "8.8.10.0/24", names: []string{"lte-1.x.net"}, at: now.Add(-2*time.Hour - 30*time.Minute).UnixMicro()}
	// 90 minutes before the newest row: missed
	table["8.8.11.0/24"] = connRow{prefix: "8.8.11.0/24", names: []string{"lte-1.x.net"}, at: now.Add(-2*time.Hour - 90*time.Minute).UnixMicro()}
	now = now.Add(6 * time.Hour)
	out, _ = mustRun(t, src, path, now)
	// the newest row read was at testNow-2h: the second read starts one hour before it
	if !src.sinces[1].Equal(testNow.Add(-3 * time.Hour)) {
		t.Errorf("second read starts at %v", src.sinces[1])
	}
	if len(out.res.rows) != 3 || out.res.kinds["mobile"] != 1 {
		t.Errorf("late row: %+v", out.res)
	}
	// the file deleted: read from the start, the missed row is found
	os.Remove(path)
	now = now.Add(6 * time.Hour)
	out, _ = mustRun(t, src, path, now)
	if len(out.res.rows) != 4 || !src.sinces[2].Equal(now.Add(-connWindow)) {
		t.Errorf("after delete: %d rows, since %v", len(out.res.rows), src.sinces[2])
	}
}

// TestConnFutureRow: a row sampled in the future is kept (as the old read did) but ReadUntil is
// never later than now.
func TestConnFutureRow(t *testing.T) {
	resetCaches()
	t.Cleanup(resetCaches)
	now := testNow
	table := map[string]connRow{
		"8.8.8.0/24": {prefix: "8.8.8.0/24", names: []string{"dsl-1.x.net"}, at: now.Add(-time.Hour).UnixMicro()},
		"8.8.9.0/24": {prefix: "8.8.9.0/24", names: []string{"lte-1.x.net"}, at: now.Add(10 * time.Hour).UnixMicro()},
	}
	src := newFake(table)
	path := filepath.Join(t.TempDir(), connFileName)
	out, _ := mustRun(t, src, path, now)
	want, wantBad, _ := oldResult(table, now.Add(-connWindow))
	sameResult(t, "future", out.res, out.bad, want, wantBad)
	if !out.readUntil.Equal(now) {
		t.Errorf("ReadUntil %v, want now", out.readUntil)
	}
	// the next run reads the future row again from now - 1h and it stays one entry
	now = now.Add(6 * time.Hour)
	out, _ = mustRun(t, src, path, now)
	want, wantBad, _ = oldResult(table, now.Add(-connWindow))
	sameResult(t, "future again", out.res, out.bad, want, wantBad)
	if !src.sinces[1].Equal(testNow.Add(-time.Hour)) {
		t.Errorf("second read starts at %v", src.sinces[1])
	}
}

// TestConnFailureThenContinue: a read that fails after some pages saves them and the next run goes
// on; the result is the one of a clean read.
func TestConnFailureThenContinue(t *testing.T) {
	smallPages(t, 100)
	rng := rand.New(rand.NewSource(3))
	table := randomTable(rng, 1050, testNow.Add(-150*24*time.Hour), testNow.Add(-time.Hour))
	path := filepath.Join(t.TempDir(), connFileName)
	src := newFake(table)
	src.failPage = 4
	out, l := mustRun(t, src, path, testNow)
	if out.ok || out.stale || out.read != 400 {
		t.Fatalf("failed first read: %+v", out)
	}
	if !strings.Contains(l.text(), "57014") || strings.Contains(l.text(), "secretname") || strings.Contains(l.text(), "1.2.3.4") {
		t.Errorf("log %q", l.text())
	}
	st, err := readConnFile(path)
	if err != nil || st.complete || len(st.entries) != 400 || st.readUntil == 0 {
		t.Fatalf("saved progress: %v %+v", err, st)
	}
	// a second failure, further on, continues from the saved progress
	src.failPage = 3
	now := testNow.Add(time.Hour) // the same slot: the slot was never marked done
	out, _ = mustRun(t, src, path, now)
	if out.ok || out.read < 300 || out.read > 400 {
		t.Fatalf("second failed read: %+v", out)
	}
	st, _ = readConnFile(path)
	if len(st.entries) <= 600 {
		t.Errorf("progress did not grow: %d", len(st.entries))
	}
	src.failPage = -1
	out, _ = mustRun(t, src, path, now.Add(time.Hour))
	want, wantBad, _ := oldResult(table, now.Add(time.Hour-connWindow))
	if !out.ok || out.stale {
		t.Fatalf("continued read: %+v", out)
	}
	sameResult(t, "continued", out.res, out.bad, want, wantBad)
	if st, _ = readConnFile(path); !st.complete {
		t.Error("a read to the end is not marked complete")
	}
	// the slot is done now: the next run in it reads nothing
	served := src.served
	out, _ = mustRun(t, src, path, now.Add(2*time.Hour))
	if !out.cached || src.served != served {
		t.Errorf("same slot after success: cached %v", out.cached)
	}
}

// TestConnFailureWithCompleteState: the saved state, read to the end before, stands in as stale; the
// slot is not marked done so the next run tries again.
func TestConnFailureWithCompleteState(t *testing.T) {
	smallPages(t, 50)
	rng := rand.New(rand.NewSource(4))
	now := testNow
	table := randomTable(rng, 400, now.Add(-100*24*time.Hour), now.Add(-time.Hour))
	path := filepath.Join(t.TempDir(), connFileName)
	src := newFake(table)
	good, _ := mustRun(t, src, path, now)
	if !good.ok || good.stale {
		t.Fatalf("%+v", good)
	}
	cachedKey := connCache.key

	// new rows; the read fails at once: the saved state's result, stale, nothing new
	now = now.Add(6 * time.Hour)
	for i := 0; i < 120; i++ {
		prefix := fmt.Sprintf("90.0.%d.0/24", i)
		table[prefix] = connRow{prefix: prefix, names: []string{"lte-1.new.net"}, at: now.Add(-time.Minute * time.Duration(i+1)).UnixMicro()}
	}
	src.failPage = 0
	// the in-process result of the old slot must not be what stands in
	out, l := mustRun(t, src, path, now)
	if !out.ok || !out.stale || out.read != 0 {
		t.Fatalf("%+v", out)
	}
	want, wantBad, _ := oldResult(table, now.Add(-connWindow))
	_ = want
	_ = wantBad
	if len(out.res.rows) != len(good.res.rows) || out.res.kinds["mobile"] != good.res.kinds["mobile"] {
		t.Errorf("stale result differs: %d rows, want %d", len(out.res.rows), len(good.res.rows))
	}
	if connCache.key != cachedKey {
		t.Errorf("a failed slot was marked done: %q", connCache.key)
	}
	if !strings.Contains(l.text(), "57014") {
		t.Errorf("log %q", l.text())
	}
	// it fails after two pages: those rows are in the stale result, saved
	src.failPage = 2
	out, _ = mustRun(t, src, path, now.Add(time.Hour))
	// 100 rows read, a few of them the old rows of the overlap hour
	if !out.ok || !out.stale || out.read != 100 || len(out.res.rows) < len(good.res.rows)+90 || len(out.res.rows) > len(good.res.rows)+100 {
		t.Fatalf("partial: ok %v stale %v read %d rows %d (was %d)", out.ok, out.stale, out.read, len(out.res.rows), len(good.res.rows))
	}
	// the database is back: the next run (same slot) reads the rest and is current
	src.failPage = -1
	out, _ = mustRun(t, src, path, now.Add(2*time.Hour))
	want, wantBad, _ = oldResult(table, now.Add(2*time.Hour-connWindow))
	if !out.ok || out.stale || out.cached {
		t.Fatalf("recovered: %+v", out)
	}
	sameResult(t, "recovered", out.res, out.bad, want, wantBad)
}

// TestConnFailureWithoutState: nothing saved and nothing in the process: the flag is skipped, never
// an error; with a result of an earlier slot in the process, that one stands in.
func TestConnFailureWithoutState(t *testing.T) {
	resetCaches()
	t.Cleanup(resetCaches)
	now := testNow
	table := map[string]connRow{"8.8.8.0/24": {prefix: "8.8.8.0/24", names: []string{"dsl-1.x.net"}, at: now.Add(-time.Hour).UnixMicro()}}
	path := filepath.Join(t.TempDir(), connFileName)
	src := newFake(table)
	src.failPage = 0
	out, _ := mustRun(t, src, path, now)
	if out.ok || out.stale {
		t.Fatalf("nothing: %+v", out)
	}
	if _, err := os.Stat(path); err == nil {
		t.Error("a read that got nothing wrote a file")
	}
	// the table fails to be found at all
	src.failPage, src.existsErr = -1, errTimeout
	if out, _ = mustRun(t, src, path, now); out.ok {
		t.Fatalf("exists failed: %+v", out)
	}
	src.existsErr = nil
	if out, _ = mustRun(t, src, path, now); !out.ok || out.stale || len(out.res.rows) != 1 {
		t.Fatalf("recovered: %+v", out)
	}
	// the file is lost, the process has the earlier slot's result
	os.Remove(path)
	now = now.Add(6 * time.Hour)
	src.failPage = 0
	out, _ = mustRun(t, src, path, now)
	if !out.ok || !out.stale || len(out.res.rows) != 1 || out.res.kinds["residential"] != 1 {
		t.Fatalf("earlier slot: %+v", out)
	}
	out.res.kinds["residential"] = 9 // the caller's changes must not reach the cache
	if connCache.res.kinds["residential"] != 1 {
		t.Error("the cache was changed through a stale result")
	}
	// the table is missing: not stale, skipped
	src.missing = true
	if out, _ = mustRun(t, src, path, now.Add(6*time.Hour)); out.ok || out.stale {
		t.Fatalf("missing: %+v", out)
	}
	// exists fails with a complete file: the file stands in
	src.missing, src.failPage = false, -1
	now = now.Add(12 * time.Hour)
	if out, _ = mustRun(t, src, path, now); !out.ok || out.stale {
		t.Fatalf("%+v", out)
	}
	src.existsErr = errTimeout
	out, _ = mustRun(t, src, path, now.Add(6*time.Hour))
	if !out.ok || !out.stale || len(out.res.rows) != 1 {
		t.Fatalf("exists failed with a file: %+v", out)
	}
}

// TestConnCancelled: a cancelled context saves the progress and is the one error.
func TestConnCancelled(t *testing.T) {
	smallPages(t, 10)
	rng := rand.New(rand.NewSource(5))
	table := randomTable(rng, 95, testNow.Add(-50*24*time.Hour), testNow.Add(-time.Hour))
	path := filepath.Join(t.TempDir(), connFileName)
	ctx, cancel := context.WithCancel(context.Background())
	src := newFake(table)
	src.afterPage = func(page int) {
		if page == 3 {
			cancel()
		}
	}
	_, _, err := runConn(t, ctx, src, path, testNow)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err %v", err)
	}
	st, rerr := readConnFile(path)
	if rerr != nil || st.complete || len(st.entries) != 40 {
		t.Fatalf("saved %v %+v", rerr, st)
	}
	// already cancelled before anything: no error from the table, only the context's
	if _, _, err = runConn(t, ctx, newFake(table), filepath.Join(t.TempDir(), connFileName), testNow); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled at start: %v", err)
	}
	// and the progress is used by the next run
	src = newFake(table)
	out, _ := mustRun(t, src, path, testNow.Add(time.Minute))
	want, wantBad, _ := oldResult(table, testNow.Add(time.Minute-connWindow))
	sameResult(t, "after cancel", out.res, out.bad, want, wantBad)
	if src.served >= len(table) {
		t.Errorf("served %d rows: the saved progress was not used", src.served)
	}
}

// TestConnBudget: a read that takes longer than connReadBudget ends like a failed one: no error, the
// progress is saved, the saved result stands in when there is one, and the next run goes on.
func TestConnBudget(t *testing.T) {
	resetCaches()
	t.Cleanup(resetCaches)
	smallPages(t, 10)
	old := connReadBudget
	t.Cleanup(func() { connReadBudget = old })
	connReadBudget = 50 * time.Millisecond
	rng := rand.New(rand.NewSource(6))
	table := randomTable(rng, 95, testNow.Add(-50*24*time.Hour), testNow.Add(-time.Hour))
	path := filepath.Join(t.TempDir(), connFileName)
	src := newFake(table)
	src.afterPage = func(page int) {
		if page == 3 {
			time.Sleep(2 * connReadBudget)
		}
	}
	out, log, err := runConn(t, context.Background(), src, path, testNow)
	if err != nil || out.ok || out.read != 40 {
		t.Fatalf("slow first read: err %v out ok %v read %d", err, out.ok, out.read)
	}
	if !strings.Contains(log.text(), "time budget used up") {
		t.Errorf("log: %s", log.text())
	}
	connReadBudget = old
	next := testNow.Add(time.Hour)
	out, _ = mustRun(t, newFake(table), path, next)
	want, wantBad, _ := oldResult(table, next.Add(-connWindow))
	sameResult(t, "after the budget", out.res, out.bad, want, wantBad)
	if out.stale || out.read >= len(table) {
		t.Errorf("stale %v read %d", out.stale, out.read)
	}
}

func fileBytes(t *testing.T, s *connState) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := encodeConnState(&b, s); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// TestConnUnusableFiles: a damaged, truncated or foreign file is no file: the read starts from the
// beginning and never fails.
func TestConnUnusableFiles(t *testing.T) {
	resetCaches()
	t.Cleanup(resetCaches)
	now := testNow
	table := map[string]connRow{
		"8.8.8.0/24": {prefix: "8.8.8.0/24", names: []string{"dsl-1.x.net"}, at: now.Add(-3 * time.Hour).UnixMicro()},
		"8.8.9.0/24": {prefix: "8.8.9.0/24", names: []string{"lte-1.x.net", "lte-2.y.net"}, at: now.Add(-2 * time.Hour).UnixMicro()},
	}
	var dom connDomains
	st := &connState{readUntil: now.Add(-time.Hour).UnixMicro(), complete: true, dom: dom}
	for _, r := range table {
		e, _ := connEntryOf(r.prefix, r.names, r.at, &st.dom)
		st.entries = append(st.entries, e)
	}
	slices.SortFunc(st.entries, entryCmp)
	good := fileBytes(t, st)
	if _, err := decodeConnState(bytes.NewReader(good)); err != nil {
		t.Fatalf("a good file: %v", err)
	}

	gz := func(f func(w io.Writer)) []byte {
		var b bytes.Buffer
		w := gzip.NewWriter(&b)
		f(w)
		w.Close()
		return b.Bytes()
	}
	// Files made with the layout of the code but one wrong thing.
	mutate := func(f func(s *connState)) []byte {
		c := &connState{readUntil: st.readUntil, complete: true, dom: connDomains{names: slices.Clone(st.dom.names)}, entries: slices.Clone(st.entries)}
		f(c)
		return fileBytes(t, c)
	}
	cases := map[string][]byte{
		"empty":     {},
		"garbage":   []byte("not a gzip file at all"),
		"truncated": good[:len(good)/2],
		"short":     good[:len(good)-6],
		"gzip but not gob": gz(func(w io.Writer) {
			w.Write([]byte("hello"))
		}),
		"a flipped byte": func() []byte { b := slices.Clone(good); b[len(b)/2] ^= 0xff; return b }(),
		"not increasing": mutate(func(s *connState) { s.entries[0], s.entries[1] = s.entries[1], s.entries[0] }),
		"same prefix":    mutate(func(s *connState) { s.entries[1] = s.entries[0] }),
		"marked bad":     mutate(func(s *connState) { s.entries[0].bad = true }),
		"not marked bad": mutate(func(s *connState) {
			s.entries = append(s.entries, connEntry{prefix: netip.MustParsePrefix("9.9.9.0/24"), bad: true})
		}),
	}
	for name, content := range cases {
		path := filepath.Join(t.TempDir(), connFileName)
		if err := os.WriteFile(path, content, 0o600); err != nil {
			t.Fatal(err)
		}
		src := newFake(table)
		out, l := mustRun(t, src, path, now)
		if !out.ok || out.stale || len(out.res.rows) != 2 || out.read != 2 || !src.sinces[0].Equal(now.Add(-connWindow)) {
			t.Errorf("%s: %+v since %v", name, out, src.sinces)
		}
		if !strings.Contains(l.text(), "cannot be used") {
			t.Errorf("%s: log %q", name, l.text())
		}
		// and the file is replaced by a good one
		if _, err := readConnFile(path); err != nil {
			t.Errorf("%s: the file was not replaced: %v", name, err)
		}
		resetCaches()
	}

	// A file made under another version or another word list is not used: nothing of it.
	wrongHeader := func(f func(h *connFileHeader)) []byte {
		var b bytes.Buffer
		bw := gzip.NewWriter(&b)
		enc := gob.NewEncoder(bw)
		h := connFileHeader{Magic: connFileMagic, Version: connFileVersion, Fingerprint: connFingerprint(), Count: 0, Domains: 0}
		f(&h)
		enc.Encode(h)
		enc.Encode([]string{})
		bw.Close()
		return b.Bytes()
	}
	if _, err := decodeConnState(bytes.NewReader(wrongHeader(func(h *connFileHeader) {}))); err != nil {
		t.Fatalf("an empty file with the right header: %v", err)
	}
	for name, f := range map[string]func(h *connFileHeader){
		"magic":       func(h *connFileHeader) { h.Magic = "other" },
		"version":     func(h *connFileHeader) { h.Version++ },
		"fingerprint": func(h *connFileHeader) { h.Fingerprint = "0123456789abcdef" },
		"count":       func(h *connFileHeader) { h.Count = 5 },
	} {
		if _, err := decodeConnState(bytes.NewReader(wrongHeader(f))); err == nil {
			t.Errorf("%s: the file was used", name)
		}
	}
}

// TestConnFingerprint: another word list is another fingerprint.
func TestConnFingerprint(t *testing.T) {
	a := connFingerprint()
	old := connBusinessWords
	connBusinessWords = append(slices.Clone(old), "extra")
	b := connFingerprint()
	connBusinessWords = old
	if a == b || a != connFingerprint() || len(a) != 16 {
		t.Errorf("fingerprints %q %q", a, b)
	}
}

// TestConnFileHoldsNoName: no PTR name, label of one or host address is in the file; the registered
// domains are.
func TestConnFileHoldsNoName(t *testing.T) {
	resetCaches()
	t.Cleanup(resetCaches)
	now := testNow
	table := map[string]connRow{
		"8.8.8.0/24": {prefix: "8.8.8.0/24", at: now.Add(-time.Hour).UnixMicro(),
			names: []string{"zebra77-8-8-8-77.dyn.attnet.example", "quokka-8-8-8-78.lightspeed.attnet.example", "ostrich.cs.uni.edu"}},
		"8.8.9.0/24": {prefix: "8.8.9.0/24", at: now.Add(-time.Hour).UnixMicro(), names: []string{"narwhal-8-8-9-3.lightspeed.other.example"}},
	}
	path := filepath.Join(t.TempDir(), connFileName)
	if out, _ := mustRun(t, newFake(table), path, now); !out.ok {
		t.Fatalf("%+v", out)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"zebra", "quokka", "ostrich", "narwhal", "8-8-8-77", "8-8-9-3", "dyn.attnet", "lightspeed", "8.8.8.77", "8.8.9.3", "cs.uni"} {
		if bytes.Contains(raw, []byte(bad)) {
			t.Errorf("the file holds %q", bad)
		}
	}
	for _, want := range []string{"attnet.example", "uni.edu", "other.example", "8.8.8.0/24"} {
		if !bytes.Contains(raw, []byte(want)) {
			t.Errorf("the file lacks %q", want)
		}
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o640 {
		t.Errorf("mode %v", fi.Mode())
	}
}

// TestConnFileRoundTrip: what is written is what is read, and the domains no entry refers to any
// more are not written.
func TestConnFileRoundTrip(t *testing.T) {
	rng := rand.New(rand.NewSource(6))
	table := randomTable(rng, 800, testNow.Add(-100*24*time.Hour), testNow)
	st := &connState{}
	rd := &connReader{dom: &st.dom}
	for _, r := range table {
		rd.add([]connRow{r})
	}
	st.merge(rd.read, rd.newest, testNow.Add(-connWindow).UnixMicro(), testNow.UnixMicro())
	st.complete = true
	back, err := decodeConnState(bytes.NewReader(fileBytes(t, st)))
	if err != nil {
		t.Fatal(err)
	}
	a, ab := connResultOf(st.entries, len(st.dom.names))
	b, bb := connResultOf(back.entries, len(back.dom.names))
	sameResult(t, "round trip", b, bb, a, ab)
	if back.readUntil != st.readUntil || !back.complete || len(back.entries) != len(st.entries) {
		t.Errorf("header: %d %v %d", back.readUntil, back.complete, len(back.entries))
	}
	for i := range st.entries {
		x, y := st.entries[i], back.entries[i]
		if x.prefix != y.prefix || x.at != y.at || x.kind != y.kind || x.bad != y.bad || x.nDoms != y.nDoms || len(x.refs) != len(y.refs) {
			t.Fatalf("entry %d: %+v / %+v", i, x, y)
		}
		for k := range x.refs {
			if st.dom.names[x.refs[k].dom] != back.dom.names[y.refs[k].dom] || x.refs[k].v != y.refs[k].v {
				t.Fatalf("entry %d ref %d", i, k)
			}
		}
	}
	// a state without the heavy domains writes a smaller table
	st.entries = st.entries[:5]
	small, err := decodeConnState(bytes.NewReader(fileBytes(t, st)))
	if err != nil || len(small.dom.names) >= len(st.dom.names) {
		t.Errorf("domains %d of %d: %v", len(small.dom.names), len(st.dom.names), err)
	}
}

// TestConnMerge: a newer saved entry is not replaced by an older read one; expired entries go; a
// prefix twice in a read keeps the newest.
func TestConnMerge(t *testing.T) {
	e := func(p string, at int64, kind uint8) connEntry {
		return connEntry{prefix: netip.MustParsePrefix(p), at: at, kind: kind}
	}
	s := &connState{entries: []connEntry{e("8.8.1.0/24", 100, 1), e("8.8.2.0/24", 200, 1), e("8.8.4.0/24", 5, 1), e("8.8.6.0/24", 300, 1)}}
	s.merge([]connEntry{
		e("8.8.6.0/24", 250, 2),                          // older than the saved one: ignored
		e("8.8.2.0/24", 210, 2),                          // newer: replaces
		e("8.8.3.0/24", 400, 3), e("8.8.3.0/24", 410, 4), // twice: the newest
		e("8.8.0.0/24", 5, 3), // before the cutoff: not inserted
		e("8.8.9.0/24", 500, 2),
	}, 500, 10, 450)
	var got []string
	for _, x := range s.entries {
		got = append(got, fmt.Sprintf("%s/%d/%d", x.prefix.Addr(), x.at, x.kind))
	}
	want := "[8.8.1.0/100/1 8.8.2.0/210/2 8.8.3.0/410/4 8.8.6.0/300/1 8.8.9.0/500/2]"
	if fmt.Sprint(got) != want {
		t.Errorf("%v, want %s", got, want)
	}
	if s.readUntil != 450 {
		t.Errorf("readUntil %d: not capped at the time of the run", s.readUntil)
	}
	s.merge(nil, 0, 10, 1000)
	if s.readUntil != 450 {
		t.Errorf("readUntil moved back to %d", s.readUntil)
	}
}
