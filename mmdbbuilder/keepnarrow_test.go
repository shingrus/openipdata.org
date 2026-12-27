package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	knHeader = "prefix,country,region,city,source\n"
	knLow    = "30-pdb.csv.gz"
	knMid    = "35-mid.csv.gz"
	knHigh   = "36-mlab.csv.gz"
)

// knBuild builds the layers (an empty mid layer is left out) with the pairs, and returns the MMDB
// path and what the builder printed. Both of the pair have -same-country, as in production.
func knBuild(t *testing.T, low, mid, high string, pairs []keepNarrowPair) (string, string) {
	t.Helper()
	old := keepNarrowPairs
	keepNarrowPairs = pairs
	defer func() { keepNarrowPairs = old }()
	dir := t.TempDir()
	layers := []string{writeFile(t, filepath.Join(dir, knLow), knHeader+low)}
	if mid != "" {
		layers = append(layers, writeFile(t, filepath.Join(dir, knMid), knHeader+mid))
	}
	layers = append(layers, writeFile(t, filepath.Join(dir, knHigh), knHeader+high))
	out := filepath.Join(dir, "out.mmdb")
	stdout := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w
	printed := make(chan []byte)
	go func() { data, _ := io.ReadAll(r); printed <- data }()
	_, err := buildGeoNames(layers, "", out, false, map[string]bool{knLow: true, knHigh: true}, nil, nil, nil, nil, "", false, "", "", "", "", "")
	w.Close()
	os.Stdout = stdout
	data := <-printed
	if err != nil {
		t.Fatal(err)
	}
	return out, string(data)
}

// knCheck compares the city and its source at each address.
func knCheck(t *testing.T, name, out string, want map[string]string) {
	t.Helper()
	for ip, w := range want {
		got := "<none>"
		if m := lookupGeo(t, out, ip); m != nil {
			c, _ := m["city_name"].(string)
			s, _ := m["city_source"].(string)
			got = c + "/" + s
		}
		if got != w {
			t.Errorf("%s: %s: %s, want %s", name, ip, got, w)
		}
	}
}

func TestParseKeepNarrow(t *testing.T) {
	if p, err := parseKeepNarrow(""); p != nil || err != nil {
		t.Errorf("empty: %v %v", p, err)
	}
	p, err := parseKeepNarrow("a.csv.gz:b.csv.gz:20, c.csv.gz:d.csv.gz:32,e:f:1")
	if err != nil || len(p) != 3 || p[0] != (keepNarrowPair{"a.csv.gz", "b.csv.gz", 20}) || p[1].bits != 32 || p[2].bits != 1 {
		t.Errorf("good value: %v %v", p, err)
	}
	for _, bad := range []string{"a", "a:b", "a:b:", "a:b:0", "a:b:33", "a:b:x", "a:b:-1", ":b:20", "a::20", "a:a:20", "a:b:20:1", "a:b:20,", "a:b:20,c:d"} {
		if _, err := parseKeepNarrow(bad); err == nil {
			t.Errorf("%q: no error", bad)
		}
	}
}

func TestKeepNarrow(t *testing.T) {
	pair := []keepNarrowPair{{knLow, knHigh, 20}}
	const lyon, hop = "Lyon/30-pdb", "Nice/36-mlab"
	row := func(prefix, city string) string { return prefix + ",FR,," + city + ",x\n" }

	// A higher /24 inside a lower row: kept out at /20 (the limit), written at /19.
	low := row("10.0.0.0/20", "Lyon") + row("10.1.0.0/19", "Lyon")
	high := row("10.0.5.0/24", "Nice") + row("10.1.5.0/24", "Nice")
	out, _ := knBuild(t, low, "", high, pair)
	knCheck(t, "inside", out, map[string]string{"10.0.5.1": lyon, "10.0.4.1": lyon, "10.1.5.1": hop, "10.1.4.1": lyon})
	out, _ = knBuild(t, low, "", high, nil)
	knCheck(t, "off", out, map[string]string{"10.0.5.1": hop, "10.1.5.1": hop})

	// A higher row broader than a narrow lower row: only the covered part is kept.
	out, _ = knBuild(t, row("10.0.64.0/22", "Lyon"), "", row("10.0.0.0/16", "Nice"), pair)
	knCheck(t, "broader", out, map[string]string{
		"10.0.0.0": hop, "10.0.63.255": hop, "10.0.64.0": lyon, "10.0.67.255": lyon, "10.0.68.0": hop, "10.0.255.255": hop, "10.1.0.0": "<none>",
	})

	// A lower row longer than /24: the higher /24 is written around it.
	out, _ = knBuild(t, row("10.0.0.64/26", "Lyon")+row("10.0.1.7/32", "Lyon"), "", row("10.0.0.0/24", "Nice")+row("10.0.1.0/24", "Nice"), pair)
	knCheck(t, "longer than /24", out, map[string]string{
		"10.0.0.63": hop, "10.0.0.64": lyon, "10.0.0.127": lyon, "10.0.0.128": hop, "10.0.1.6": hop, "10.0.1.7": lyon, "10.0.1.8": hop,
	})

	// A narrow row inside a broad one: only the narrow row's addresses are kept.
	out, _ = knBuild(t, row("10.0.0.0/16", "Lyon")+row("10.0.7.0/24", "Lille"), "", row("10.0.0.0/16", "Nice"), pair)
	knCheck(t, "narrow in broad", out, map[string]string{"10.0.6.1": hop, "10.0.7.1": "Lille/30-pdb", "10.0.8.1": hop})

	// A third layer between them wrote over part of the narrow row: there the higher row writes,
	// so one higher row sees several records.
	out, _ = knBuild(t, row("10.0.0.0/22", "Lyon"), row("10.0.1.0/24", "Metz"), row("10.0.0.0/22", "Nice"), pair)
	knCheck(t, "third layer", out, map[string]string{"10.0.0.1": lyon, "10.0.1.1": hop, "10.0.2.1": lyon, "10.0.3.1": lyon})

	// Nested narrow rows merge into the wider range, not up to the last one's end.
	out, _ = knBuild(t, row("10.0.0.0/20", "Lyon")+row("10.0.1.0/24", "Lille"), "", row("10.0.5.0/24", "Nice"), pair)
	knCheck(t, "nested", out, map[string]string{"10.0.5.1": lyon})

	// A repeated narrow prefix whose last row is kept out (-same-country) protects nothing,
	// whatever an earlier row of it said.
	out, _ = knBuild(t, row("10.3.0.0/16", "Lyon")+row("10.3.3.0/24", "Dijon")+"10.3.3.0/24,DE,,,x\n", "", row("10.3.3.0/24", "Nice"), pair)
	knCheck(t, "repeated, last kept out", out, map[string]string{"10.3.3.1": hop})

	// The narrow row need not have written the city: -same-country keeps the DE row out, and the
	// broad row's city under it is still protected.
	out, _ = knBuild(t, row("10.0.0.0/16", "Lyon")+"10.0.5.0/24,DE,,Bonn,x\n", "", row("10.0.5.0/24", "Nice")+row("10.0.6.0/24", "Nice"), pair)
	knCheck(t, "narrow row kept out", out, map[string]string{"10.0.5.1": lyon, "10.0.6.1": hop})

	// Repeated prefixes: the last lower row decides, and a repeated higher row is one row.
	// A lower row without a city protects nothing (the broad city around it is not from a narrow row).
	low = row("10.0.0.0/24", "Lyon") + row("10.0.0.0/24", "") + row("10.0.1.0/24", "") + row("10.0.1.0/24", "Lyon") +
		row("10.2.0.0/16", "Lyon") + row("10.2.3.0/24", "")
	high = row("10.0.0.0/24", "Nice") + row("10.0.1.0/24", "Caen") + row("10.0.1.0/24", "Nice") + row("10.2.3.0/24", "Nice")
	out, printed := knBuild(t, low, "", high, pair)
	knCheck(t, "repeated", out, map[string]string{"10.0.0.1": hop, "10.0.1.1": lyon, "10.2.3.1": hop})
	if want := "keep-narrow: 36-mlab.csv.gz rows kept out 1 of 3 for 30-pdb.csv.gz cities of /20 or longer\n"; !strings.Contains(printed, want) {
		t.Errorf("stdout %q, want the line %q", printed, want)
	}

	// Nor does a narrow lower row without a city that -same-country kept out of the broad city.
	out, _ = knBuild(t, row("10.3.0.0/16", "Lyon")+"10.3.3.0/24,DE,,,x\n", "", row("10.3.3.0/24", "Nice"), pair)
	knCheck(t, "narrow without a city", out, map[string]string{"10.3.3.1": hop, "10.3.4.1": lyon})

	// A higher row of another country with no city writes nothing over a kept city. A row that
	// -same-country keeps out anyway is not counted.
	out, printed = knBuild(t, row("10.0.0.0/24", "Lyon")+row("10.0.1.0/24", "Lyon"), "", "10.0.0.0/24,DE,,,x\n10.0.1.0/24,DE,,Bonn,x\n", pair)
	knCheck(t, "other country", out, map[string]string{"10.0.0.1": lyon, "10.0.1.1": lyon})
	if !strings.Contains(printed, "rows kept out 0 of 2 ") {
		t.Errorf("stdout %q", printed)
	}

	// IPv6 is untouched.
	out, printed = knBuild(t, row("2001:db8::/48", "Lyon")+row("10.0.0.0/24", "Lyon"), "", row("2001:db8::/48", "Nice")+row("10.0.0.0/24", "Nice"), pair)
	knCheck(t, "IPv6", out, map[string]string{"2001:db8::1": hop, "10.0.0.1": lyon})
	if !strings.Contains(printed, "rows kept out 1 of 1 ") {
		t.Errorf("IPv6 rows must not be counted: stdout %q", printed)
	}

	// Two pairs with the same higher layer, each with its own limit.
	two := []keepNarrowPair{{knLow, knHigh, 20}, {knMid, knHigh, 24}}
	out, _ = knBuild(t, row("10.0.0.0/22", "Lyon"), row("10.0.1.0/24", "Metz")+row("10.0.2.0/23", "Metz"), row("10.0.0.0/22", "Nice"), two)
	knCheck(t, "two pairs", out, map[string]string{"10.0.0.1": lyon, "10.0.1.1": "Metz/35-mid", "10.0.2.1": hop})
}

// A -first-country lower layer: a narrow row protects only the parts it was written to.
func TestKeepNarrowSplitRow(t *testing.T) {
	old := keepNarrowPairs
	keepNarrowPairs = []keepNarrowPair{{knLow, knHigh, 20}}
	defer func() { keepNarrowPairs = old }()
	dir := t.TempDir()
	layers := []string{
		writeFile(t, filepath.Join(dir, "10-rir.csv.gz"), knHeader+"10.0.0.0/21,FR,,,x\n10.0.8.0/21,DE,,,x\n"),
		writeFile(t, filepath.Join(dir, knLow), knHeader+"10.0.0.0/16,DE,,Bonn,x\n10.0.0.0/20,FR,,Lyon,x\n"),
		writeFile(t, filepath.Join(dir, knHigh), knHeader+"10.0.1.0/24,FR,,Nice,x\n10.0.9.0/24,DE,,Hamburg,x\n"),
	}
	out := filepath.Join(dir, "out.mmdb")
	if _, err := buildGeoNames(layers, "", out, false, nil, nil, map[string]bool{knLow: true}, nil, nil, "", false, "", "", "", "", ""); err != nil {
		t.Fatal(err)
	}
	knCheck(t, "split row", out, map[string]string{"10.0.1.1": "Lyon/30-pdb", "10.0.9.1": "Hamburg/36-mlab"})
}

// Without an active pair the file is the same as without the flag; a wrong order is an error.
func TestKeepNarrowOff(t *testing.T) {
	low, high := "10.0.0.0/24,FR,,Lyon,x\n", "10.0.0.0/16,FR,,Nice,x\n"
	data := func(pairs []keepNarrowPair) []byte {
		out, printed := knBuild(t, low, "", high, pairs)
		if strings.Contains(printed, "keep-narrow") {
			t.Errorf("printed %q", printed)
		}
		b, _ := os.ReadFile(out)
		// the build epoch is in the metadata: compare the data and tree only
		i := bytes.Index(b, []byte("\xab\xcd\xefMaxMind.com"))
		if i < 0 {
			t.Fatal("no metadata")
		}
		return b[:i]
	}
	if !bytes.Equal(data(nil), data([]keepNarrowPair{{knLow, "99-none.csv.gz", 20}, {"99-none.csv.gz", knHigh, 20}})) {
		t.Error("an absent layer changed the output")
	}
	old := keepNarrowPairs
	defer func() { keepNarrowPairs = old }()
	keepNarrowPairs = []keepNarrowPair{{knHigh, knLow, 20}}
	if _, err := activeKeepNarrow([]string{knLow, knHigh}); err == nil {
		t.Error("wrong order: no error")
	}
	dir := t.TempDir()
	a := writeFile(t, filepath.Join(dir, knLow), knHeader+low)
	b := writeFile(t, filepath.Join(dir, knHigh), knHeader+high)
	if _, err := buildGeoNames([]string{a, b}, "", filepath.Join(dir, "o.mmdb"), false, nil, nil, nil, nil, nil, "", false, "", "", "", "", ""); err == nil {
		t.Error("wrong order: the build went on")
	}
}
