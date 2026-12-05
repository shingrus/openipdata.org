package main

import (
	"net/netip"
	"path/filepath"
	"strings"
	"testing"

	"github.com/maxmind/mmdbwriter/mmdbtype"
	"github.com/oschwald/maxminddb-golang/v2"
)

// ZZ/Ghost is a site column GeoNames cannot place: it must be ignored.
const anycastHeader = "prefix,GB/London,FR/Paris,DE/Frankfurt am Main,JP/Tokyo,ZZ/Ghost\n"

func anycastIndex(t *testing.T, dir string) geoNames {
	t.Helper()
	path := writeFile(t, filepath.Join(dir, "cities1000.txt"),
		geoNamesLine("1", "London", "", "51.50853", "-0.12574", "GB", "8961989")+
			geoNamesLine("2", "Paris", "", "48.85341", "2.3488", "FR", "2138551")+
			geoNamesLine("3", "Frankfurt am Main", "", "50.11552", "8.68417", "DE", "650000")+
			geoNamesLine("4", "Tokyo", "", "35.6895", "139.69171", "JP", "8336599"))
	index, err := loadGeoNames(path)
	if err != nil {
		t.Fatal(err)
	}
	return index
}

// Columns: London, Paris, Frankfurt, Tokyo, Ghost.
const anycastRows = "" +
	"10.3.1.0/24,30,,2,2,\n" + // Frankfurt and Tokyo in 2 ms: anycast
	"10.3.2.0/24,5,6,8,,\n" + // one place near three sites: not
	"10.3.3.0/24,60,,42,42.6,\n" + // Frankfurt-Tokyo is 9,350 km, 84.6 ms leave 890 km: under the margin
	"10.3.4.0/24,5,5,5,,1\n" + // only the unplaced Ghost column would make it anycast
	"10.3.5.0/24,30,,2,2,\n" // anycast, but no record

func anycastTree(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	index := anycastIndex(t, dir)
	tree, err := newWriter("test", "test")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"10.3.1.0/24", "10.3.2.0/24", "10.3.3.0/24", "10.3.4.0/24"} {
		rec := mmdbtype.Map{"country_code": mmdbtype.String("DE"), "city_name": mmdbtype.String("Frankfurt am Main"),
			"city_source": mmdbtype.String("x"), "latitude": mmdbtype.Float64(50.1155), "longitude": mmdbtype.Float64(8.6842)}
		if err := tree.Insert(ipNet(netip.MustParsePrefix(p)), rec); err != nil {
			t.Fatal(err)
		}
	}
	path := writeFile(t, filepath.Join(dir, "p.csv.gz"), anycastHeader+anycastRows)
	counts, err := applyAnycast(tree, path, index)
	if err != nil {
		t.Fatal(err)
	}
	want := anycastCounts{rows: 5, anycast: 2, marked: 1, noRecord: 1, ignored: 1}
	if counts != want {
		t.Errorf("counts = %+v, want %+v", counts, want)
	}
	if got := counts.String(); got != "anycast: 5 rows, 2 /24s anycast, 1 /24s marked, 1 without a record" {
		t.Errorf("summary = %q", got)
	}
	out := filepath.Join(dir, "o.mmdb")
	if err := writeAtomic(tree, out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestAnycastMarksOnlyTheRule(t *testing.T) {
	r, err := maxminddb.Open(anycastTree(t))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	for ip, wantMark := range map[string]bool{"10.3.1.9": true, "10.3.2.9": false, "10.3.3.9": false, "10.3.4.9": false} {
		m := record(t, r, ip)
		_, has := m["anycast"]
		if has != wantMark || (has && m["anycast"] != true) {
			t.Errorf("%s: anycast = %v (present %v), want present %v", ip, m["anycast"], has, wantMark)
		}
		// Every other key is the record that was there.
		if m["country_code"] != "DE" || m["city_name"] != "Frankfurt am Main" || m["city_source"] != "x" ||
			m["latitude"] != 50.1155 || m["longitude"] != 8.6842 {
			t.Errorf("%s: record changed: %v", ip, m)
		}
		want := 5
		if wantMark {
			want = 6
		}
		if len(m) != want {
			t.Errorf("%s: keys = %v", ip, m)
		}
	}
	// The /24 with no record gets nothing.
	var m map[string]any
	if err := r.Lookup(netip.MustParseAddr("10.3.5.9")).Decode(&m); err != nil || m != nil {
		t.Errorf("no-record /24: %v %v", m, err)
	}
}

func TestIsAnycastMargin(t *testing.T) {
	dist := [][]float64{{0, 5000}, {5000, 0}}
	at := func(sum float64) bool {
		return isAnycast([]pingDisk{{site: 0, rtt: sum / 2}, {site: 1, rtt: sum / 2}}, dist)
	}
	if !at(40) { // 5000 - 4000 = 1000: on the margin
		t.Error("exactly the margin is not anycast")
	}
	if at(40.5) {
		t.Error("under the margin is anycast")
	}
}

// anycastBuild builds an MMDB from one layer; ping "" is no -anycast.
func anycastBuild(t *testing.T, dir, ping string) string {
	t.Helper()
	layer := writeFile(t, filepath.Join(dir, "layer.csv.gz"), holderHeader+"10.3.1.0/24,DE,,Frankfurt am Main,x\n10.3.2.0/24,GB,,London,x\n")
	defer func(old string) { anycastFile = old }(anycastFile)
	anycastFile = ""
	if ping != "" {
		anycastFile = writeFile(t, filepath.Join(dir, "hosting-rtt.csv.gz"), ping)
	}
	out := filepath.Join(dir, "out.mmdb")
	if _, err := buildGeoNames([]string{layer}, "", out, false, nil, nil, nil, anycastIndex(t, dir), nil, "", false, "", "", "", "", ""); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestAnycastOffIsIdentical(t *testing.T) {
	a := anycastBuild(t, t.TempDir(), "")
	// A file in which nothing is anycast changes no byte.
	b := anycastBuild(t, t.TempDir(), anycastHeader+"10.3.1.0/24,5,6,8,,\n10.3.2.0/24,5,6,8,,\n")
	if dump(t, a) != dump(t, b) {
		t.Errorf("outputs differ:\n%s\n%s", dump(t, a), dump(t, b))
	}
	c := dump(t, anycastBuild(t, t.TempDir(), anycastHeader+anycastRows))
	if strings.Count(c, "anycast:true") != 1 {
		t.Errorf("marked build:\n%s", c)
	}
	if strings.ReplaceAll(c, "anycast:true ", "") != dump(t, a) {
		t.Errorf("the mark changed more than its key:\n%s\n%s", dump(t, a), c)
	}
}

func TestAnycastNeedsGeoNames(t *testing.T) {
	dir := t.TempDir()
	layer := writeFile(t, filepath.Join(dir, "layer.csv.gz"), holderHeader+"10.3.1.0/24,DE,,Frankfurt am Main,x\n")
	defer func(old string) { anycastFile = old }(anycastFile)
	anycastFile = writeFile(t, filepath.Join(dir, "p.csv.gz"), anycastHeader+anycastRows)
	_, err := buildGeoNames([]string{layer}, "", filepath.Join(dir, "o.mmdb"), false, nil, nil, nil, nil, nil, "", false, "", "", "", "", "")
	if err == nil || !strings.Contains(err.Error(), "-anycast needs -geonames") {
		t.Errorf("err = %v", err)
	}
}

func TestConvertAnycast(t *testing.T) {
	countries, err := parseCountries(countriesTSV)
	if err != nil {
		t.Fatal(err)
	}
	conv := &converter{countries: countries, cache: map[convertKey]mmdbtype.Map{}}
	plain := conv.record(flatRecord{CountryCode: "DE", CountryName: "Germany"})
	if _, ok := plain["traits"]; ok {
		t.Errorf("traits written without anycast: %v", plain)
	}
	a := conv.record(flatRecord{CountryCode: "DE", CountryName: "Germany", Anycast: true})
	traits, _ := a["traits"].(mmdbtype.Map)
	if traits["is_anycast"] != mmdbtype.Bool(true) || len(traits) != 1 {
		t.Errorf("traits = %v", a["traits"])
	}
	b := conv.record(flatRecord{CountryCode: "DE", CountryName: "Germany", Anycast: true})
	if !a.Equal(b) {
		t.Error("the same key gave another map")
	}
	delete(a, "traits")
	if !a.Equal(plain) {
		t.Errorf("anycast changed another key: %v vs %v", a, plain)
	}
}
