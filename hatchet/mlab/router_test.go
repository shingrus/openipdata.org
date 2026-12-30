package mlab

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

const routerBase = 0x890000 // 137.0.0.0/24 and up, public

func rc(i int) uint32 { return uint32(routerBase + i) }

// routerFixture builds pairs and evidence: strong[i] is the city of strong client i; behind[hop]
// lists (client index, traces) of the pairs.
type routerFixture struct {
	pairs  []pair
	ev     *routerEvidence
	counts map[uint32][2]byte
}

func newRouterFixture() *routerFixture {
	return &routerFixture{ev: newRouterEvidence(), counts: map[uint32][2]byte{}}
}

func (f *routerFixture) strong(i int, country, city string) *routerFixture {
	f.ev.add(rc(i), pl(country, city))
	return f
}

func (f *routerFixture) country(i int, cc string) *routerFixture {
	f.counts[rc(i)] = [2]byte{cc[0], cc[1]}
	return f
}

func (f *routerFixture) behind(hop string, traces uint32, clients ...int) *routerFixture {
	for _, i := range clients {
		f.pairs = append(f.pairs, makePair(rc(i), 0, ipv(hop), traces))
	}
	return f
}

func (f *routerFixture) run() ([]layerRow, routerStats) {
	sortPairs(f.pairs)
	return routerLayer(f.pairs, f.ev, f.counts)
}

func allDE(f *routerFixture, from, to int) {
	for i := from; i <= to; i++ {
		f.country(i, "DE")
	}
}

func TestRouterServesCity(t *testing.T) {
	f := newRouterFixture()
	for i := 0; i < 3; i++ {
		f.strong(i, "DE", "Berlin")
	}
	allDE(f, 0, 5)
	f.behind("1.1.1.1", 2, 0, 1, 2, 3, 4)
	rows, st := f.run()
	want := []layerRow{{rc(3), "DE", "Berlin", ""}, {rc(4), "DE", "Berlin", ""}}
	if !reflect.DeepEqual(rows, want) {
		t.Errorf("rows = %+v", rows)
	}
	if st != (routerStats{Routers: 1, Cities: 1, Located: 2}) {
		t.Errorf("stats = %+v", st)
	}
}

func TestRouterNeedsThreeAgreeingClients(t *testing.T) {
	// Two strong clients: no served city.
	f := newRouterFixture().strong(0, "DE", "Berlin").strong(1, "DE", "Berlin")
	allDE(f, 0, 3)
	f.behind("1.1.1.1", 1, 0, 1, 2)
	if rows, st := f.run(); len(rows) != 0 || st.Cities != 0 || st.Routers != 1 {
		t.Errorf("two strong: %+v %+v", rows, st)
	}
	// Three strong, one of them in another city: not all agree.
	g := newRouterFixture().strong(0, "DE", "Berlin").strong(1, "DE", "Berlin").strong(2, "DE", "Berlin").strong(3, "DE", "Munich")
	allDE(g, 0, 5)
	g.behind("1.1.1.1", 1, 0, 1, 2, 3, 4)
	if rows, st := g.run(); len(rows) != 0 || st.Cities != 0 {
		t.Errorf("one disagreeing: %+v %+v", rows, st)
	}
}

func TestRouterClientCap(t *testing.T) {
	build := func(total int) ([]layerRow, routerStats) {
		f := newRouterFixture()
		for i := 0; i < 3; i++ {
			f.strong(i, "DE", "Berlin")
		}
		var all []int
		for i := 0; i < total; i++ {
			all = append(all, i)
			f.country(i, "DE")
		}
		f.behind("1.1.1.1", 1, all...)
		return f.run()
	}
	rows, st := build(routerMaxClients)
	if len(rows) != routerMaxClients-3 || st.Cities != 1 || st.TooBig != 0 {
		t.Errorf("300: rows %d stats %+v", len(rows), st)
	}
	rows, st = build(routerMaxClients + 1)
	if len(rows) != 0 || st.Cities != 0 || st.TooBig != 1 {
		t.Errorf("301: rows %d stats %+v", len(rows), st)
	}
}

func TestRouterOwnSlash24IsNoEvidenceAndNoVote(t *testing.T) {
	// Router 137.0.2.5 lies inside strong client 2: that pair is no evidence, so it has 2 strong clients.
	own := rc(2)<<8 | 5
	f := newRouterFixture().strong(0, "DE", "Berlin").strong(1, "DE", "Berlin").strong(2, "DE", "Berlin")
	allDE(f, 0, 4)
	for _, i := range []int{0, 1, 2, 3} {
		f.pairs = append(f.pairs, makePair(rc(i), 0, own, 1))
	}
	if rows, st := f.run(); len(rows) != 0 || st.Cities != 0 {
		t.Errorf("own hop as evidence: %+v %+v", rows, st)
	}
	// A weak client whose only served hop is inside its own /24 gets nothing.
	g := newRouterFixture()
	for i := 0; i < 3; i++ {
		g.strong(i, "DE", "Berlin")
	}
	allDE(g, 0, 4)
	g.behind("1.1.1.1", 1, 0, 1, 2)
	g.pairs = append(g.pairs, makePair(rc(4), 0, rc(4)<<8|9, 5))
	if rows, _ := g.run(); len(rows) != 0 {
		t.Errorf("own hop as vote: %+v ", rows)
	}
}

func TestRouterStrongClientGetsNoRow(t *testing.T) {
	f := newRouterFixture()
	for i := 0; i < 4; i++ {
		f.strong(i, "DE", "Berlin")
	}
	allDE(f, 0, 3)
	f.behind("1.1.1.1", 1, 0, 1, 2, 3)
	if rows, _ := f.run(); len(rows) != 0 {
		t.Errorf("rows = %+v", rows)
	}
}

func TestRouterTraceWeightAndTie(t *testing.T) {
	setup := func(wBerlin, wMunich uint32) *routerFixture {
		f := newRouterFixture()
		for i := 0; i < 3; i++ {
			f.strong(i, "DE", "Berlin")
		}
		for i := 3; i < 6; i++ {
			f.strong(i, "DE", "Munich")
		}
		allDE(f, 0, 6)
		f.behind("1.1.1.1", 1, 0, 1, 2)
		f.behind("1.1.1.2", 1, 3, 4, 5)
		f.pairs = append(f.pairs, makePair(rc(6), 0, ipv("1.1.1.1"), wBerlin), makePair(rc(6), 1, ipv("1.1.1.2"), wMunich))
		return f
	}
	rows, st := setup(5, 3).run()
	if len(rows) != 1 || rows[0].City != "Berlin" || st.Ties != 0 {
		t.Errorf("weighted: %+v %+v", rows, st)
	}
	rows, st = setup(3, 5).run()
	if len(rows) != 1 || rows[0].City != "Munich" {
		t.Errorf("weighted other way: %+v", rows)
	}
	rows, st = setup(4, 4).run()
	if len(rows) != 0 || st.Ties != 1 || st.Located != 0 {
		t.Errorf("tie: %+v %+v", rows, st)
	}
}

func TestRouterCountry(t *testing.T) {
	setup := func(clientCountry string) *routerFixture {
		f := newRouterFixture()
		for i := 0; i < 3; i++ {
			f.strong(i, "DE", "Berlin")
		}
		for i := 3; i < 6; i++ {
			f.strong(i, "FR", "Paris")
		}
		allDE(f, 0, 2)
		f.country(3, "FR").country(4, "FR").country(5, "FR")
		f.behind("1.1.1.1", 1, 0, 1, 2)
		f.behind("1.1.1.2", 1, 3, 4, 5)
		// Berlin 5 traces, Paris 2: the client is in FR.
		f.pairs = append(f.pairs, makePair(rc(6), 0, ipv("1.1.1.1"), 5), makePair(rc(6), 1, ipv("1.1.1.2"), 2))
		if clientCountry != "" {
			f.country(6, clientCountry)
		}
		return f
	}
	// Winner Berlin (DE), client in FR: no row, and NOT the second city Paris.
	rows, st := setup("FR").run()
	if len(rows) != 0 || st.OtherCountry != 1 {
		t.Errorf("other country: %+v %+v", rows, st)
	}
	// No country for the client: no row, counted.
	rows, st = setup("").run()
	if len(rows) != 0 || st.OtherCountry != 1 {
		t.Errorf("no country: %+v %+v", rows, st)
	}
	rows, st = setup("DE").run()
	if len(rows) != 1 || rows[0] != (layerRow{rc(6), "DE", "Berlin", ""}) || st.OtherCountry != 0 {
		t.Errorf("same country: %+v %+v", rows, st)
	}
}

func TestRouterSpellingAndOrderIndependence(t *testing.T) {
	spell := []string{"berlin", "Berlin", "Berlin", "BERLIN"}
	build := func(order []int) []layerRow {
		f := newRouterFixture()
		for _, i := range order {
			f.strong(i, "DE", spell[i])
		}
		allDE(f, 0, 4)
		f.behind("1.1.1.1", 1, 0, 1, 2, 3, 4)
		rows, _ := f.run()
		return rows
	}
	a := build([]int{0, 1, 2, 3})
	b := build([]int{3, 2, 1, 0})
	if !reflect.DeepEqual(a, b) || len(a) != 1 || a[0].City != "Berlin" {
		t.Errorf("a %+v b %+v", a, b)
	}
	// Equal counts: the smallest string ("BERLIN" < "Berlin" < "berlin").
	f := newRouterFixture().strong(0, "DE", "berlin").strong(1, "DE", "Berlin").strong(2, "DE", "BERLIN")
	allDE(f, 0, 3)
	f.behind("1.1.1.1", 1, 0, 1, 2, 3)
	if rows, _ := f.run(); len(rows) != 1 || rows[0].City != "BERLIN" {
		t.Errorf("tie spelling: %+v", rows)
	}
}

// readLookup keeps the strong client /24s: a valid country and city and an evidence source.
func TestReadLookupRouterEvidence(t *testing.T) {
	var in strings.Builder
	rowsIn := []struct{ ip, row string }{
		{"137.0.0.1", "DE\tBerlin\t70-geofeeds"},
		{"137.0.1.1", "DE\tBerlin\t35-speedtest-site"},
		{"137.0.2.1", "DE\tBerlin\t36-same-router"},
		{"137.0.3.1", "DE\tBerlin\t36-mlab"},
		{"137.0.4.1", "DE\tBerlin\t82-asn-likely"},
		{"137.0.5.1", "DE\t\t70-geofeeds"},
		{"137.0.6.1", "Germany\tBerlin\t70-geofeeds"},
		{"137.0.7.1", "DE\tBerlin\t30-pdb"},
		{"137.0.8.1", "DE\tMunich"},              // malformed: three fields
		{"137.0.9.7", "DE\tBerlin\t70-geofeeds"}, // not the .1
	}
	var clients []uint32
	for i := range rowsIn {
		clients = append(clients, rc(i))
		in.WriteString(rowsIn[i].ip + "\t" + rowsIn[i].row + "\n")
	}
	_, countries, ev, err := readLookup(strings.NewReader(in.String()), nil, clients)
	if err != nil {
		t.Fatal(err)
	}
	if len(ev.strong) != 2 || ev.strong[rc(0)] == 0 || ev.strong[rc(1)] == 0 {
		t.Errorf("strong = %v", ev.strong)
	}
	// 36-same-router, 36-mlab, a guess, an empty city, a bad country and a non-evidence source are weak.
	for _, i := range []int{2, 3, 4, 5, 6, 7, 8, 9} {
		if _, ok := ev.strong[rc(i)]; ok {
			t.Errorf("client %d is strong", i)
		}
	}
	if countries[rc(2)] != [2]byte{'D', 'E'} || len(countries) != 7 {
		t.Errorf("countries = %v", countries)
	}
}

// routerWorld is a pairs file of 1210 client /24s behind 5 routers (290 clients each, the last 50);
// the lookup answers the first 12 clients of each router with a 70-geofeeds Berlin and the others with no city.
func routerWorld(t *testing.T) *Pipeline {
	t.Helper()
	p := &Pipeline{DataDir: t.TempDir(), MMDBBuilder: "unused", R2: "unused"}
	noHubs(p)
	var pairs []pair
	hopC := ipv("1.1.1.3")
	os.MkdirAll(p.dir(), 0o750)
	for i := 0; i < 1210; i++ {
		c := uint32(0x890000 + i)
		hop := hopC + uint32(i/290) // routers 1.1.1.3, .4, ... with at most 290 clients each
		pairs = append(pairs, makePair(c, 0, hop, 5))
	}
	sortPairs(pairs)
	if _, err := writePairs(p.pairsPath(), pairs); err != nil {
		t.Fatal(err)
	}
	p.readNames = func(context.Context, []uint32) (map[uint32]string, error) { return nil, nil }
	p.loadDecoder = func(context.Context) (decodeFunc, error) { return nil, nil }
	p.lookup = func(_ context.Context, db, in, out string) error {
		data, err := os.ReadFile(in)
		if err != nil {
			t.Fatal(err)
		}
		var b strings.Builder
		for _, ip := range strings.Fields(string(data)) {
			if !strings.HasSuffix(ip, ".1") || strings.HasPrefix(ip, "1.1.1.") {
				continue
			}
			// The first 12 clients of every router group are strong; the rest have no city.
			n := ipv(ip)>>8 - 0x890000
			if n%290 < 12 {
				b.WriteString(ip + "\tDE\tBerlin\t70-geofeeds\n")
			} else {
				b.WriteString(ip + "\tDE\t\t\n")
			}
		}
		return os.WriteFile(out, []byte(b.String()), 0o640)
	}
	p.store = &fakeObjects{have: map[string]bool{mmdbKeyOf(time.Now()): true}}
	return p
}

func TestLocateWritesBothLayers(t *testing.T) {
	p := routerWorld(t)
	p.minLayerRows = 1
	p.minRouterRows = 1
	// The main layer needs a city for some client: a rule decodes every hop name.
	p.readNames = func(_ context.Context, hops []uint32) (map[uint32]string, error) {
		m := map[uint32]string{}
		for _, h := range hops {
			m[h] = "x.ber.example.net"
		}
		return m, nil
	}
	p.loadDecoder = func(context.Context) (decodeFunc, error) {
		return func(string) (string, string, bool) { return "DE", "Berlin", true }, nil
	}
	lookups := 0
	inner := p.lookup
	p.lookup = func(ctx context.Context, db, in, out string) error { lookups++; return inner(ctx, db, in, out) }
	out, err := p.Locate(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if lookups != 1 {
		t.Errorf("%d lookup runs", lookups)
	}
	// 5 routers: 4 full groups of 290 and one of 50; the first 12 clients of each group are strong
	// (only those with n%290 < 12), so every router has 12 strong clients (the last: 12 of 50 too).
	wantRows := 1210 - 5*12
	if out.RouterLayer != "written" || out.RouterLocated != wantRows || out.Routers != 5 || out.RouterCities != 5 || out.RouterTooBig != 0 || out.RouterBytes == 0 {
		t.Errorf("output %+v", out)
	}
	data := readLayer(t, p.RouterLayerPath())
	if !strings.HasPrefix(data, "prefix,country,region,city,source\n137.0.12.0/24,DE,,Berlin,mlab-router\n") || strings.Count(data, "\n") != wantRows+1 {
		t.Errorf("router layer starts %q (%d lines)", data[:min(100, len(data))], strings.Count(data, "\n"))
	}
	if _, err := os.Stat(p.LayerPath()); err != nil {
		t.Error("no main layer")
	}
	for _, f := range []string{hopsInFile, hopsOutFile} {
		if _, err := os.Stat(filepath.Join(p.dir(), f)); err == nil {
			t.Errorf("%s left behind", f)
		}
	}
}

func TestLocateRouterSkipsNeverFailLocate(t *testing.T) {
	rules := func(p *Pipeline) {
		p.readNames = func(_ context.Context, hops []uint32) (map[uint32]string, error) {
			m := map[uint32]string{}
			for _, h := range hops {
				m[h] = "x.ber.example.net"
			}
			return m, nil
		}
		p.loadDecoder = func(context.Context) (decodeFunc, error) {
			return func(string) (string, string, bool) { return "DE", "Berlin", true }, nil
		}
	}
	// MMDB skipped: 36-mlab is written, an old router file is removed.
	p := routerWorld(t)
	rules(p)
	p.minLayerRows = 1
	p.store = &fakeObjects{have: map[string]bool{}}
	os.WriteFile(p.RouterLayerPath(), []byte("old"), 0o640)
	out, err := p.Locate(context.Background())
	if err != nil || out.RouterLayer != "skipped: no MMDB" || out.MMDB != "skipped" {
		t.Fatalf("no MMDB: %+v %v", out, err)
	}
	if _, err := os.Stat(p.RouterLayerPath()); err == nil {
		t.Error("the old router file stays")
	}
	if _, err := os.Stat(p.LayerPath()); err != nil {
		t.Error("36-mlab not written")
	}
	// Too few rows (the default minimum is 1000; this world has 1150 rows, so raise it).
	q := routerWorld(t)
	rules(q)
	q.minLayerRows = 1
	q.minRouterRows = 5000
	os.WriteFile(q.RouterLayerPath(), []byte("old"), 0o640)
	out, err = q.Locate(context.Background())
	if err != nil || out.RouterLayer != "skipped: too few rows" || out.RouterLocated != 1210-60 {
		t.Fatalf("too few: %+v %v", out, err)
	}
	if _, err := os.Stat(q.RouterLayerPath()); err == nil {
		t.Error("the old router file stays after too few rows")
	}
	// The default minimum is 1000 rows (1150 here): written.
	r := routerWorld(t)
	rules(r)
	r.minLayerRows = 1
	if out, err = r.Locate(context.Background()); err != nil || out.RouterLayer != "written" {
		t.Errorf("default minimum: %+v %v", out, err)
	}
	// A write error: a directory where the file goes. Locate still succeeds.
	w := routerWorld(t)
	rules(w)
	w.minLayerRows = 1
	os.MkdirAll(filepath.Join(w.RouterLayerPath(), "x"), 0o750)
	out, err = w.Locate(context.Background())
	if err != nil || out.RouterLayer != "failed" {
		t.Errorf("write error: %+v %v", out, err)
	}
}

// Two cities with the same NAME in different countries are two cities: the router is mixed.
func TestRouterSameNameOtherCountryIsMixed(t *testing.T) {
	f := newRouterFixture().strong(0, "FR", "Paris").strong(1, "US", "Paris").strong(2, "FR", "Paris")
	f.country(0, "FR").country(1, "US").country(2, "FR").country(3, "FR")
	f.behind("1.1.1.1", 1, 0, 1, 2, 3)
	rows, st := f.run()
	if len(rows) != 0 || st.Cities != 0 || st.Routers != 1 {
		t.Errorf("mixed router: %+v %+v", rows, st)
	}
}

// The result does not depend on the order of the hops of a client, nor on the order in which
// the evidence was added (pairs stay grouped by client /24).
func TestRouterOrderDoesNotMatter(t *testing.T) {
	build := func(reverseHops, reverseEvidence bool) ([]layerRow, routerStats) {
		f := newRouterFixture()
		idx := []int{0, 1, 2}
		if reverseEvidence {
			idx = []int{2, 1, 0}
		}
		for _, i := range idx {
			f.strong(i, "DE", "Berlin")
		}
		allDE(f, 0, 6)
		for _, h := range []string{"1.1.1.1", "2.2.2.2", "3.3.3.3"} {
			f.behind(h, 1, 0, 1, 2, 3, 4)
		}
		f.behind("2.2.2.2", 1, 5)
		f.behind("1.1.1.1", 1, 6)
		sortPairs(f.pairs) // by client, then hop
		if reverseHops {
			for i := 0; i < len(f.pairs); {
				j := i
				for j < len(f.pairs) && f.pairs[j].client() == f.pairs[i].client() {
					j++
				}
				slices.Reverse(f.pairs[i:j])
				i = j
			}
		}
		return routerLayer(f.pairs, f.ev, f.counts)
	}
	wantRows, wantSt := build(false, false)
	if len(wantRows) != 4 {
		t.Fatalf("baseline rows = %+v", wantRows)
	}
	for _, c := range [][2]bool{{true, false}, {false, true}, {true, true}} {
		rows, st := build(c[0], c[1])
		if !reflect.DeepEqual(rows, wantRows) || st != wantSt {
			t.Errorf("order %v: %+v %+v, want %+v %+v", c, rows, st, wantRows, wantSt)
		}
	}
}
