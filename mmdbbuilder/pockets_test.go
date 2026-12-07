package main

import (
	"bytes"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSubtractPockets(t *testing.T) {
	num := func(s string) uint32 { return v4Num(netip.MustParseAddr(s)) }
	cases := []struct {
		name    string
		prefix  string
		pockets []string
		want    []string
	}{
		{"none inside", "198.51.100.0/22", nil, []string{"198.51.100.0/22"}},
		{"at the start", "198.51.100.0/22", []string{"198.51.100.0"}, []string{"198.51.101.0/24", "198.51.102.0/23"}},
		{"at the end", "198.51.100.0/22", []string{"198.51.103.0"}, []string{"198.51.100.0/23", "198.51.102.0/24"}},
		{"several", "198.51.100.0/22", []string{"198.51.101.0", "198.51.102.0"}, []string{"198.51.100.0/24", "198.51.103.0/24"}},
		{"all of a /22", "198.51.100.0/22", []string{"198.51.100.0", "198.51.101.0", "198.51.102.0", "198.51.103.0"}, nil},
		{"the /24 itself", "198.51.100.0/24", []string{"198.51.100.0"}, nil},
	}
	for _, c := range cases {
		var pockets []uint32
		for _, p := range c.pockets {
			pockets = append(pockets, num(p))
		}
		var got []string
		for _, p := range subtractPockets(netip.MustParsePrefix(c.prefix), pockets) {
			got = append(got, p.String())
		}
		if len(got) != len(c.want) {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
			continue
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Errorf("%s: got %v, want %v", c.name, got, c.want)
			}
		}
	}
}

func TestParsePockets(t *testing.T) {
	if p, err := parsePockets(""); p != nil || err != nil {
		t.Errorf("empty: %v %v", p, err)
	}
	p, err := parsePockets("a.csv.gz:b.csv.gz, c.csv.gz:d.csv.gz")
	if err != nil || len(p) != 2 || p[1] != (pocketPair{"c.csv.gz", "d.csv.gz"}) {
		t.Errorf("good value: %v %v", p, err)
	}
	for _, bad := range []string{"a", "a:", ":b", "a:a", "a:b:c", "a:b,", "a:b,c"} {
		if _, err := parsePockets(bad); err == nil {
			t.Errorf("%q: no error", bad)
		}
	}
}

func TestPockets(t *testing.T) {
	const hdr = "prefix,country,region,city,source\n"
	defer func(old []pocketPair) { pocketPairs = old }(pocketPairs)
	pair := []pocketPair{{"30-pdb.csv.gz", "37-whois-text.csv.gz"}}
	build := func(pdb, whois string, pairs []pocketPair) string {
		pocketPairs = pairs
		dir := t.TempDir()
		a := writeFile(t, filepath.Join(dir, "30-pdb.csv.gz"), hdr+pdb)
		b := writeFile(t, filepath.Join(dir, "37-whois-text.csv.gz"), hdr+whois)
		out := filepath.Join(dir, "out.mmdb")
		if _, err := buildGeoNames([]string{a, b}, "", out, false, nil, nil, nil, nil, nil, "", false, "", "", "", "", ""); err != nil {
			t.Fatal(err)
		}
		return out
	}
	city := func(out, ip string) string {
		m := lookupGeo(t, out, ip)
		if m == nil {
			return "<none>"
		}
		c, _ := m["city_name"].(string)
		s, _ := m["city_source"].(string)
		return c + "/" + s
	}
	pdb := "198.51.101.0/24,FR,,Lyon,x\n2001:db8::/24,FR,,Lyon,x\n"
	whois := "198.51.100.0/22,FR,,Paris,x\n2001::/16,FR,,Paris,x\n"

	out := build(pdb, whois, pair)
	for ip, want := range map[string]string{
		"198.51.101.5":   "Lyon/30-pdb",
		"198.51.100.5":   "Paris/37-whois-text",
		"198.51.102.5":   "Paris/37-whois-text",
		"198.51.103.250": "Paris/37-whois-text",
		"2001:db8::1":    "Paris/37-whois-text", // IPv6 is unchanged
	} {
		if got := city(out, ip); got != want {
			t.Errorf("%s: %s, want %s", ip, got, want)
		}
	}
	out = build(pdb, whois, nil)
	if got := city(out, "198.51.101.5"); got != "Paris/37-whois-text" {
		t.Errorf("without the flag: %s", got)
	}

	// A /24 row of the higher layer over the pocket still wins.
	out = build(pdb, whois+"198.51.101.0/24,FR,,Nice,x\n", pair)
	if got := city(out, "198.51.101.5"); got != "Nice/37-whois-text" {
		t.Errorf("/24 row over the pocket: %s", got)
	}

	// A pdb /24 with no city, or whose last row has none, is no pocket.
	out = build("198.51.101.0/24,FR,,,x\n", whois, pair)
	if got := city(out, "198.51.101.5"); got != "Paris/37-whois-text" {
		t.Errorf("no city: %s", got)
	}
	out = build("198.51.101.0/24,FR,,Lyon,x\n198.51.101.0/24,FR,,,x\n", whois, pair)
	if got := city(out, "198.51.101.5"); got != "Paris/37-whois-text" {
		t.Errorf("last row has no city: %s", got)
	}

	// A pair with an absent layer is ignored: the output equals the build without the flag.
	same := func(x, y string) bool {
		bx, _ := os.ReadFile(x)
		by, _ := os.ReadFile(y)
		// the build epoch is in the metadata: compare the data and tree, not the metadata
		i, j := bytes.Index(bx, []byte("\xab\xcd\xefMaxMind.com")), bytes.Index(by, []byte("\xab\xcd\xefMaxMind.com"))
		return i >= 0 && j >= 0 && bytes.Equal(bx[:i], by[:j])
	}
	absent := []pocketPair{{"30-pdb.csv.gz", "99-none.csv.gz"}}
	if !same(build(pdb, whois, absent), build(pdb, whois, nil)) {
		t.Error("an absent layer changed the output")
	}

	// The lower layer after the higher one is an error.
	pocketPairs = []pocketPair{{"37-whois-text.csv.gz", "30-pdb.csv.gz"}}
	dir := t.TempDir()
	a := writeFile(t, filepath.Join(dir, "30-pdb.csv.gz"), hdr+pdb)
	b := writeFile(t, filepath.Join(dir, "37-whois-text.csv.gz"), hdr+whois)
	if _, err := buildGeoNames([]string{a, b}, "", filepath.Join(dir, "o.mmdb"), false, nil, nil, nil, nil, nil, "", false, "", "", "", "", ""); err == nil {
		t.Error("wrong order: no error")
	}
}

// The summary line is what hatchet/geo parses (pocketsSummary): keep its words.
func TestPocketsLine(t *testing.T) {
	const hdr = "prefix,country,region,city,source\n"
	defer func(old []pocketPair) { pocketPairs = old }(pocketPairs)
	pocketPairs = []pocketPair{{"30-pdb.csv.gz", "37-whois-text.csv.gz"}}
	dir := t.TempDir()
	a := writeFile(t, filepath.Join(dir, "30-pdb.csv.gz"), hdr+"198.51.101.0/24,FR,,Lyon,x\n198.51.102.0/24,FR,,Nice,x\n203.0.113.0/24,FR,,Lille,x\n")
	b := writeFile(t, filepath.Join(dir, "37-whois-text.csv.gz"), hdr+"198.51.100.0/22,FR,,Paris,x\n198.51.100.0/23,FR,,Paris,x\n")
	old := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w
	_, err := buildGeoNames([]string{a, b}, "", filepath.Join(dir, "o.mmdb"), false, nil, nil, nil, nil, nil, "", false, "", "", "", "", "")
	w.Close()
	os.Stdout = old
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(r)
	// Both whois rows hold a pocket (the /22 two, the /23 one); 203.0.113.0/24 is in no row.
	if want := "pockets: 37-whois-text.csv.gz rows split 2 around 2 30-pdb.csv.gz /24s\n"; !strings.Contains(string(data), want) {
		t.Errorf("stdout %q, want the line %q", data, want)
	}
}
