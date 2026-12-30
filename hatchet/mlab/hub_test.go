package mlab

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

func pfx(s string, asn uint32) asnPrefix { return asnPrefix{netip.MustParsePrefix(s), asn} }

// noHubs gives p an ASN table in which no client of the test worlds has a network.
func noHubs(p *Pipeline) {
	p.minASNPrefixes = 1
	p.readPrefixes = func(context.Context) ([]asnPrefix, error) {
		return []asnPrefix{pfx("9.0.0.0/8", 1)}, nil
	}
}

func TestClientASNs(t *testing.T) {
	table, used := clientASNs([]asnPrefix{
		// Longest wins, in whatever order the ASNs come.
		pfx("20.1.2.0/24", 1),
		pfx("20.1.0.0/16", 2),
		pfx("20.0.0.0/8", 3),
		// One prefix from two ASNs: the later (higher) one.
		pfx("30.0.0.0/16", 4),
		pfx("30.0.0.0/16", 5),
		// Left out: broader than /8, longer than /24, IPv6.
		pfx("40.0.0.0/7", 6),
		pfx("50.0.0.0/25", 7),
		pfx("2001:db8::/16", 8),
	})
	if used != 5 {
		t.Errorf("used = %d", used)
	}
	for ip, want := range map[string]uint32{
		"20.1.2.1": 1, "20.1.3.1": 2, "20.2.0.1": 3, "30.0.255.1": 5, "30.1.0.1": 0,
		"40.0.0.1": 0, "41.0.0.1": 0, "50.0.0.1": 0,
	} {
		if got := table[ipv(ip)>>8]; got != want {
			t.Errorf("%s: ASN %d, want %d", ip, got, want)
		}
	}
}

func TestHubHops(t *testing.T) {
	const base = 0x140000 // client /24s from 20.0.0.0
	asns := make([]uint32, 1<<24)
	var pairs []pair
	city, noCity := map[uint32]place{}, map[uint32]place{}
	// add puts hop behind n clients from first, client i of network asn(i).
	add := func(hop, first uint32, n int, asn func(i int) uint32) {
		for i := range n {
			c := first + uint32(i)
			asns[c] = asn(i)
			pairs = append(pairs, makePair(c, 0, hop, 1))
		}
	}
	each := func(i int) uint32 { return uint32(i + 1) }
	h30, h31, hSame, hNoASN, hOwn30, hOnlyOwn, hBlind, hMMDB :=
		ipv("1.1.1.1"), ipv("1.1.1.2"), ipv("1.1.1.3"), ipv("1.1.1.4"), uint32((base+500)<<8|9), uint32((base+600)<<8|9), ipv("1.1.1.7"), ipv("1.1.1.8")
	add(h30, base, 30, each)
	add(h31, base+100, 31, each)
	add(hSame, base+200, 40, func(i int) uint32 { return uint32(i%30 + 1) })
	add(hNoASN, base+300, 40, func(i int) uint32 { return uint32(max(0, i-10+1)) }) // 10 without, 30 with
	add(hOwn30, base+400, 30, each)
	asns[base+500] = 31 // its own /24: the 31st network, not counted
	pairs = append(pairs, makePair(base+500, 0, hOwn30, 1))
	asns[base+600] = 1
	pairs = append(pairs, makePair(base+600, 0, hOnlyOwn, 1))
	add(hBlind, base+700, 31, each) // a hop with no city is not judged
	add(hMMDB, base+800, 31, each)
	for _, h := range []uint32{h30, h31, hSame, hNoASN, hOwn30, hOnlyOwn} {
		city[h] = pl("DE", "Berlin")
	}
	noCity[hMMDB] = pl("DE", "Berlin")
	sortPairs(pairs)
	got := hubHops(pairs, city, noCity, asns)
	want := map[uint32]bool{h30: false, h31: true, hSame: false, hNoASN: false, hOwn30: false, hMMDB: true}
	if !maps.Equal(got, want) {
		t.Errorf("hubs = %v, want %v", got, want)
	}
}

func TestDropAtHub(t *testing.T) {
	hub, hub2, plain, unjudged, other := uint32(1), uint32(2), uint32(3), uint32(4), uint32(5)
	hubs := map[uint32]bool{hub: true, hub2: true, plain: false, other: false}
	const win, lose = 1, 2
	city := func(pr pair) uint32 {
		if pr.hop == other {
			return lose
		}
		return win
	}
	g := func(hopTraces ...uint32) []pair {
		var out []pair
		for i := 0; i < len(hopTraces); i += 2 {
			out = append(out, makePair(cl1, 0, hopTraces[i], hopTraces[i+1]))
		}
		return out
	}
	cases := []struct {
		name  string
		group []pair
		want  bool
	}{
		{"hub with a minority", g(hub, 4, other, 5), true},
		{"hub with exactly half", g(hub, 5, other, 5), false},
		{"hub with a majority", g(hub, 6, other, 5), false},
		{"no hub", g(plain, 4, other, 5), false},
		{"most winning traces on a hub", g(hub, 3, plain, 2, other, 9), true},
		{"half of the winning traces on a hub", g(hub, 3, plain, 3, other, 9), false},
		{"weight, not the number of hops", g(hub, 1, hub2, 1, plain, 5, other, 9), false},
		{"a hop not judged does not weigh in the median", g(hub, 2, plain, 1, unjudged, 9, other, 20), true},
		{"but its traces support the winner", g(hub, 2, plain, 1, unjudged, 9, other, 12), false},
		{"nothing judged", g(unjudged, 1, other, 9), false},
	}
	for _, c := range cases {
		if got := dropAtHub(c.group, hubs, city, win); got != c.want {
			t.Errorf("%s: %v", c.name, got)
		}
	}
}

// A dropped winner gives no row and no fall-through to the MMDB round; an MMDB round winner is
// dropped the same way.
func TestVoteHubDrop(t *testing.T) {
	hHub, hOther := ipv("1.1.1.1"), ipv("1.1.1.2")
	hubs := map[uint32]bool{hHub: true, hOther: false}
	pairs := votePairs(makePair(cl1, 0, hHub, 2), makePair(cl1, 1, hOther, 3))
	paris, lyon := pl("FR", "Paris"), pl("FR", "Lyon")
	rows, st := vote(pairs, map[uint32]place{hHub: paris}, map[uint32]place{hOther: lyon}, nil, nil, hubs)
	if len(rows) != 0 || st != (voteStats{Clients: 1, Hub: 1}) {
		t.Errorf("rule round: rows %+v stats %+v", rows, st)
	}
	rows, st = vote(pairs, nil, map[uint32]place{hHub: paris, hOther: lyon}, nil, nil, hubs)
	if len(rows) != 1 || rows[0].City != "Lyon" || st.Hub != 0 {
		t.Errorf("MMDB round, plain winner: rows %+v stats %+v", rows, st)
	}
	pairs = votePairs(makePair(cl1, 0, hHub, 3), makePair(cl1, 1, hOther, 2), makePair(cl1, 2, ipv("9.9.9.9"), 9))
	rows, st = vote(pairs, nil, map[uint32]place{hHub: paris, hOther: lyon}, nil, nil, hubs)
	if len(rows) != 0 || st != (voteStats{Clients: 1, Hub: 1}) {
		t.Errorf("MMDB round, hub winner: rows %+v stats %+v", rows, st)
	}
}

// hubWorld is locateWorld with the first n client /24s in n networks: hop A (the Berlin rule) has
// clients of n ASNs. The first 600 clients of the world have Berlin in a minority (5 of 17 traces).
func hubWorld(t *testing.T, n int) *Pipeline {
	t.Helper()
	p := locateWorld(t)
	p.store = &fakeObjects{have: map[string]bool{}}
	p.minLayerRows = 1
	p.readPrefixes = func(context.Context) ([]asnPrefix, error) {
		var list []asnPrefix
		for i := range n {
			list = append(list, pfx(fmt.Sprintf("137.0.%d.0/24", i), uint32(i+1)))
		}
		return list, nil
	}
	return p
}

func TestLocateDropsHubWinners(t *testing.T) {
	p := hubWorld(t, 31)
	var logs []string
	p.Progress = func(m string) { logs = append(logs, m) }
	out, err := p.Locate(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if out.Clients != 1500 || out.HubDropped != 600 || out.Located != 900 || out.ByRule != 900 || out.NoCity != 0 || out.ClientsWithASN != 31 {
		t.Errorf("output %+v", out)
	}
	data := readLayer(t, p.LayerPath())
	if strings.Count(data, "\n") != 901 || strings.Contains(data, "137.0.0.0/24") || !strings.Contains(data, "137.2.88.0/24") {
		t.Errorf("layer of %d lines", strings.Count(data, "\n"))
	}
	if !strings.Contains(strings.Join(logs, "\n"), "600 dropped at hub routers, 31 /24s with an ASN") {
		t.Errorf("log %q", logs)
	}
	q := hubWorld(t, 30)
	if out, err = q.Locate(context.Background()); err != nil || out.HubDropped != 0 || out.Located != 1500 {
		t.Errorf("30 networks: %+v %v", out, err)
	}
}

func TestPrefixList(t *testing.T) {
	var l prefixList
	l.visit(1, nil, []string{"20.0.0.0/8", " 30.1.0.0/16 ", "bad", "", "40.0.0.0/33"})
	l.visit(2, nil, []string{"20.0.0.0/8"})
	want := []asnPrefix{pfx("20.0.0.0/8", 1), pfx("30.1.0.0/16", 1), pfx("20.0.0.0/8", 2)}
	if !slices.Equal(l.list, want) {
		t.Errorf("list = %v", l.list)
	}
	l.reset()
	if len(l.list) != 0 {
		t.Errorf("after reset: %v", l.list)
	}
	l.visit(3, nil, []string{"50.0.0.0/24"})
	if !slices.Equal(l.list, []asnPrefix{pfx("50.0.0.0/24", 3)}) {
		t.Errorf("list = %v", l.list)
	}
}

// The hub rule belongs to 36-mlab: the router layer is the same whether it drops rows or not.
func TestLocateHubRuleLeavesRouterLayer(t *testing.T) {
	run := func(hubs bool) (LocateOutput, []byte) {
		p := routerWorld(t)
		p.minLayerRows, p.minRouterRows = 1, 1
		// The first 600 clients also have a hop with no city that holds most sightings.
		pairs, err := readPairs(p.pairsPath())
		if err != nil {
			t.Fatal(err)
		}
		for i := range 600 {
			pairs = append(pairs, makePair(uint32(0x890000+i), 1, ipv("9.9.9.9"), 20))
		}
		sortPairs(pairs)
		if _, err := writePairs(p.pairsPath(), pairs); err != nil {
			t.Fatal(err)
		}
		p.readNames = func(_ context.Context, hops []uint32) (map[uint32]string, error) {
			m := map[uint32]string{}
			for _, h := range hops {
				if h != ipv("9.9.9.9") {
					m[h] = "x.ber.example.net"
				}
			}
			return m, nil
		}
		p.loadDecoder = func(context.Context) (decodeFunc, error) {
			return func(string) (string, string, bool) { return "DE", "Berlin", true }, nil
		}
		if hubs {
			p.readPrefixes = func(context.Context) ([]asnPrefix, error) {
				var list []asnPrefix
				for i := range 1210 {
					c := addrOf(uint32(0x890000+i) << 8)
					list = append(list, asnPrefix{netip.PrefixFrom(c, 24), uint32(i%40 + 1)})
				}
				return list, nil
			}
		}
		out, err := p.Locate(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(p.RouterLayerPath())
		if err != nil {
			t.Fatal(err)
		}
		return out, data
	}
	with, a := run(true)
	without, b := run(false)
	if with.HubDropped != 600 || without.HubDropped != 0 || with.Located != without.Located-600 {
		t.Fatalf("dropped %d / %d, located %d / %d", with.HubDropped, without.HubDropped, with.Located, without.Located)
	}
	if !bytes.Equal(a, b) {
		t.Error("36-same-router differs")
	}
}

func TestLocatePrefixProblemsKeepOldLayer(t *testing.T) {
	broken := errors.New("read announced prefixes: boom")
	cases := []struct {
		name      string
		set       func(p *Pipeline)
		permanent bool
		text      string
	}{
		{"read error", func(p *Pipeline) {
			p.readPrefixes = func(context.Context) ([]asnPrefix, error) { return nil, broken }
		}, false, "boom"},
		{"too few prefixes", func(p *Pipeline) { p.minASNPrefixes = 2 }, true, "only 1 announced"},
		{"the default minimum", func(p *Pipeline) { p.minASNPrefixes = 0 }, true, "fewer than 100000"},
		{"no database", func(p *Pipeline) { p.readPrefixes = nil }, false, "PGSQL is not set"},
	}
	for _, c := range cases {
		p := locateWorld(t)
		p.store = &fakeObjects{have: map[string]bool{mmdbKeyOf(time.Now()): true}}
		c.set(p)
		old := []byte("old layer")
		os.WriteFile(p.LayerPath(), old, 0o640)
		_, err := p.Locate(context.Background())
		if err == nil || errors.Is(err, ErrPermanent) != c.permanent || !strings.Contains(err.Error(), c.text) {
			t.Errorf("%s: error = %v", c.name, err)
		}
		if data, _ := os.ReadFile(p.LayerPath()); !bytes.Equal(data, old) {
			t.Errorf("%s: the old layer changed", c.name)
		}
	}
}
