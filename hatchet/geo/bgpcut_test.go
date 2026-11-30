package geo

import (
	"context"
	"encoding/csv"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func ipv4(s string) uint32 {
	b := netip.MustParseAddr(s).As4()
	return uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
}

func TestBGPCutDecide(t *testing.T) {
	pop := map[string]popEntry{
		"DE|berlin": {3000000, true},
		"DE|exact":  {bgpMinCityPop, true},
		"DE|under":  {bgpMinCityPop - 1, true},
	}
	ann := []asnPrefix{
		{1, netip.MustParsePrefix("10.0.0.0/8")}, // 2^24: cut
		{2, netip.MustParsePrefix("20.0.0.0/9")}, // 2^23 + 2^22: below
		{2, netip.MustParsePrefix("20.128.0.0/10")},
		{3, netip.MustParsePrefix("30.0.0.0/24")}, // shared prefix
		{4, netip.MustParsePrefix("30.0.0.0/24")},
		{5, netip.MustParsePrefix("40.0.0.0/9")}, // 2^23 + 2^23 = exactly 2^24
		{5, netip.MustParsePrefix("40.128.0.0/9")},
		{6, netip.MustParsePrefix("50.0.0.0/9")}, // 2^23+2^22+2^21+2^20: below
		{6, netip.MustParsePrefix("50.128.0.0/10")},
		{6, netip.MustParsePrefix("50.192.0.0/11")},
		{6, netip.MustParsePrefix("50.224.0.0/12")},
	}
	c := newBGPCut(pop, ann)
	for _, tc := range []struct {
		name, ip, cc, city string
		want               int
	}{
		{"big city small asn", "20.1.0.0", "DE", "Berlin", bgpKept},
		{"asn at 2^24", "10.1.0.0", "DE", "Berlin", bgpCutBigASN},
		{"asn just below", "50.1.0.0", "DE", "Berlin", bgpKept},
		{"asn sum exactly 2^24", "40.200.0.0", "DE", "Berlin", bgpCutBigASN},
		{"shared prefix keeps", "30.0.0.5", "DE", "Berlin", bgpKept},
		{"not announced keeps", "99.0.0.0", "DE", "Berlin", bgpKept},
		{"pop exactly 100000 kept", "20.1.0.0", "DE", " EXACT ", bgpKept},
		{"pop below cut", "20.1.0.0", "DE", "Under", bgpCutSmallCity},
		{"unknown city cut", "20.1.0.0", "DE", "Nowhere", bgpCutSmallCity},
		{"wrong country cut", "20.1.0.0", "FR", "Berlin", bgpCutSmallCity},
		{"both counts small city", "10.1.0.0", "DE", "Nowhere", bgpCutSmallCity},
	} {
		if got := c.decide(ipv4(tc.ip), tc.cc, tc.city); got != tc.want {
			t.Errorf("%s: decide = %d, want %d", tc.name, got, tc.want)
		}
	}
	if got := newBGPCut(nil, ann).decide(ipv4("20.1.0.0"), "DE", "Nowhere"); got != bgpKept {
		t.Errorf("no GeoNames: small city must be kept, got %d", got)
	}
	if got := newBGPCut(pop, nil).decide(ipv4("10.1.0.0"), "DE", "Berlin"); got != bgpKept {
		t.Errorf("no ASN prefixes: big ASN must be kept, got %d", got)
	}
	var none *bgpCut
	if none.decide(1, "DE", "x") != bgpKept {
		t.Error("nil cut must keep")
	}
}

func TestReadPopulations(t *testing.T) {
	line := func(id, name, ascii, alts, cc, pop string) string {
		f := make([]string, 19)
		f[0], f[1], f[2], f[3], f[8], f[14] = id, name, ascii, alts, cc, pop
		return strings.Join(f, "\t")
	}
	path := filepath.Join(t.TempDir(), "cities1000.txt")
	text := strings.Join([]string{
		line("1", "Springfield", "Springfield", "Springfeld,Big Town", "US", "50000"),
		line("2", "Springfield", "Springfield", "", "US", "120000"),
		line("3", "Smalltown", "Smalltown", "Big Town,Springfield", "US", "2000"),
		line("4", "Other", "Other", "Alt Only", "US", "7000"),
		line("5", "Another", "Another", "Alt Only", "US", "9000"),
		line("6", "York", "York", "New York", "US", "7864"),
		line("7", "New York City", "New York City", "New York", "US", "8000000"),
	}, "\n") + "\n"
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := readPopulations(path)
	if err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]int{
		"US|springfield": 120000,  // a primary beats an alternate; the larger primary wins
		"US|big town":    50000,   // the larger of the two alternates (50000 and 2000)
		"US|new york":    8000000, // a small place listed first must not win
		"US|springfeld":  50000,
		"US|alt only":    9000,
		"US|smalltown":   2000,
	} {
		if m[k].pop != want {
			t.Errorf("%s = %d, want %d", k, m[k].pop, want)
		}
	}
	if m["US|new york city"].pop != 8000000 {
		t.Error("primary name lost")
	}
	if !m["US|springfield"].primary || m["US|big town"].primary {
		t.Error("primary flags wrong")
	}
}

func TestBGPRowsWithCut(t *testing.T) {
	communities := "10.0.0.0/24,100:1\n10.0.1.0/24,100:1\n10.0.2.0/24,100:1\n10.0.9.0/24,100:1\n"
	feeds := feedRows("Berlin", "10.0.0.0/24", "10.0.1.0/24", "10.0.2.0/24")
	if all, _ := bgpLayerOf(t, communities, feeds); !strings.Contains(all, "10.0.9.0/24") {
		t.Fatalf("setup: no row without a cut: %q", all)
	}
	dir := t.TempDir()
	c, f := filepath.Join(dir, "c.csv.gz"), filepath.Join(dir, "f.csv.gz")
	writeGzip(t, c, bgpHeader+communities)
	writeGzip(t, f, feedHeader+feeds)
	run := func(cut *bgpCut) (string, bgpStats) {
		var st bgpStats
		out := layerRows(t, func(w *csv.Writer) error {
			var err error
			st, err = bgpRows(c, f, cut, w)
			return err
		})
		return out, st
	}
	if _, st := run(newBGPCut(map[string]popEntry{"DE|berlin": {1000, true}}, nil)); st.Rows != 0 || st.CutSmallCity != 4 {
		t.Errorf("small city: rows %d cut %d, want 0 and 4", st.Rows, st.CutSmallCity)
	}
	out, st := run(newBGPCut(map[string]popEntry{"DE|berlin": {1000000, true}},
		[]asnPrefix{{1, netip.MustParsePrefix("10.0.0.0/8")}}))
	if st.Rows != 0 || st.CutBigASN != 4 || strings.Contains(out, "10.0.9.0") {
		t.Errorf("big asn: rows %d cut %d out %q", st.Rows, st.CutBigASN, out)
	}
	out, st = run(newBGPCut(map[string]popEntry{"DE|berlin": {1000000, true}},
		[]asnPrefix{{1, netip.MustParsePrefix("10.0.0.0/16")}}))
	if st.Rows == 0 || st.CutSmallCity+st.CutBigASN != 0 || !strings.Contains(out, "10.0.9.0/24") {
		t.Errorf("kept: rows %d out %q", st.Rows, out)
	}
}

func TestLoadBGPCutStates(t *testing.T) {
	cities := func() string {
		f := make([]string, 19)
		f[0], f[1], f[2], f[8], f[14] = "1", "Berlin", "Berlin", "DE", "3500000"
		return strings.Join(f, "\t") + "\n"
	}()
	for _, tc := range []struct {
		name         string
		geonames, as bool
		want         string
	}{
		{"both", true, true, "on"},
		{"no geonames", false, true, "partial: no GeoNames"},
		{"no asn", true, false, "partial: no ASN prefixes"},
		{"neither", false, false, "off: no GeoNames or ASN prefixes"},
	} {
		p := &Pipeline{DataDir: t.TempDir()}
		if tc.geonames {
			if err := os.MkdirAll(p.evalDir(), 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(p.evalDir(), geonamesEntry), []byte(cities), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if tc.as {
			if err := os.MkdirAll(p.dir(), 0o750); err != nil {
				t.Fatal(err)
			}
			rows := []asnPrefix{{1, netip.MustParsePrefix("10.0.0.0/8")}}
			if err := writeAnnouncedFile(filepath.Join(p.dir(), asnPrefixesFile), rows); err != nil {
				t.Fatal(err)
			}
		}
		cut, got := p.loadBGPCut(context.Background(), nil, time.Time{}, "holdout")
		if got != tc.want {
			t.Errorf("%s: status %q, want %q", tc.name, got, tc.want)
		}
		if tc.want == "on" {
			if d := cut.decide(ipv4("10.1.0.0"), "DE", "Berlin"); d != bgpCutBigASN {
				t.Errorf("on: big ASN decide = %d", d)
			}
			if d := cut.decide(ipv4("99.1.0.0"), "DE", "Berlin"); d != bgpKept {
				t.Errorf("on: kept decide = %d", d)
			}
			if d := cut.decide(ipv4("99.1.0.0"), "DE", "Nowhere"); d != bgpCutSmallCity {
				t.Errorf("on: small city decide = %d", d)
			}
		}
	}
}
