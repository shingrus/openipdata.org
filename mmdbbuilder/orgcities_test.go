package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const orgHeader = "asn,country,city,region\n"

// orgIndex places Berlin and Bonn (DE) and Paris (FR); Atlantis is nowhere.
func orgIndex(t *testing.T, dir string) geoNames {
	t.Helper()
	path := writeFile(t, filepath.Join(dir, "cities1000.txt"),
		geoNamesLine("1", "Berlin", "", "52.52437", "13.41053", "DE", "3426354")+
			geoNamesLine("2", "Bonn", "", "50.73438", "7.09549", "DE", "313000")+
			geoNamesLine("3", "Paris", "", "48.85341", "2.3488", "FR", "2138551"))
	index, err := loadGeoNames(path)
	if err != nil {
		t.Fatal(err)
	}
	return index
}

// orgBuild builds with -asn-main and, when orgRows is not nil, -org-cities (the CSV body
// without the header).
func orgBuild(t *testing.T, dir, layerRows, asnRows string, orgRows *string, index geoNames, fallback bool) (string, []geoLayerStats) {
	t.Helper()
	defer func(old string) { orgCitiesFile = old }(orgCitiesFile)
	orgCitiesFile = ""
	if orgRows != nil {
		orgCitiesFile = writeFile(t, filepath.Join(dir, "org-cities.csv.gz"), orgHeader+*orgRows)
	}
	layer := writeFile(t, filepath.Join(dir, "layer.csv.gz"), "prefix,country,region,city,source\n"+layerRows)
	asn := writeFile(t, filepath.Join(dir, "asn-prefixes.csv.gz"), "asn,prefix\n"+asnRows)
	out := filepath.Join(dir, "out.mmdb")
	stats, err := buildGeoGuesses([]string{layer}, "", out, false, nil, nil, nil, index, asn, fallback, "", "")
	if err != nil {
		t.Fatal(err)
	}
	return out, stats
}

// AS100 and AS200 are mostly Berlin (rung 80 would give them Berlin), each with one cityless /24.
func orgLayer() (layer, asn string) {
	layer = rows24(0, 0, 90, "DE", "Berlin") + "10.0.150.0/24,DE,,,x\n" +
		rows24(1, 0, 90, "DE", "Berlin") + "10.1.150.0/24,DE,,,x\n" +
		rows24(2, 0, 3, "DE", "Berlin") + "10.2.150.0/24,DE,,,x\n"
	return layer, "100,10.0.0.0/16\n200,10.1.0.0/16\n300,10.2.0.0/16\n"
}

func TestOrgCityFillsCitylessPart(t *testing.T) {
	layer, asn := orgLayer()
	for _, fallback := range []bool{false, true} {
		dir := t.TempDir()
		org := "100,DE,Bonn,\n"
		out, stats := orgBuild(t, dir, layer, asn, &org, orgIndex(t, dir), fallback)
		checkCities(t, out, map[string]string{
			"10.0.150.9": "DE/Bonn/81-org-city",   // the organisation's city
			"10.0.5.9":   "DE/Berlin/layer",       // a city from a layer is never touched
			"10.1.150.9": "DE/Berlin/80-asn-main", // no org city: the old guess
			"10.1.5.9":   "DE/Berlin/layer",
		})
		s := statsOf(t, stats, orgCitySource)
		if s.note != "org-city: 1 rows, 1 placed, 0 skipped; 256 addresses filled" {
			t.Errorf("fallback=%v: note = %q", fallback, s.note)
		}
		if stats[0].name == orgCitySource {
			t.Errorf("rung 81 ran before the layers: %v", stats[0].name)
		}
		var names []string
		for _, st := range stats {
			names = append(names, st.name)
		}
		if got := strings.Join(names, " "); !strings.Contains(got, "81-org-city 80-asn-main") {
			t.Errorf("order = %s", got)
		}
	}
}

// With -fallback the org city also beats 82 and 84, which would otherwise guess the part.
func TestOrgCityBeatsFallbackRungs(t *testing.T) {
	layer, asn := orgLayer()
	dir := t.TempDir()
	org := "300,DE,Bonn,\n"
	out, _ := orgBuild(t, dir, layer, asn, &org, orgIndex(t, dir), true)
	checkCities(t, out, map[string]string{"10.2.150.9": "DE/Bonn/81-org-city"})
	out, _ = orgBuild(t, t.TempDir(), layer, asn, nil, orgIndex(t, dir), true)
	if got := lookupGeo(t, out, "10.2.150.9")["city_source"]; got == orgCitySource {
		t.Errorf("without the file: %v", got)
	}
}

func TestOrgCityOtherCountryIgnored(t *testing.T) {
	layer, asn := orgLayer()
	dir := t.TempDir()
	org := "100,FR,Paris,\n"
	out, stats := orgBuild(t, dir, layer, asn, &org, orgIndex(t, dir), false)
	checkCities(t, out, map[string]string{"10.0.150.9": "DE/Berlin/80-asn-main"})
	if s := statsOf(t, stats, orgCitySource); s.rows != 0 || !strings.Contains(s.note, "1 placed, 0 skipped; 0 addresses") {
		t.Errorf("stats = %+v", s)
	}
}

func TestOrgCityUnplacedSkipped(t *testing.T) {
	layer, asn := orgLayer()
	dir := t.TempDir()
	org := "100,DE,Atlantis,\n"
	out, stats := orgBuild(t, dir, layer, asn, &org, orgIndex(t, dir), false)
	checkCities(t, out, map[string]string{"10.0.150.9": "DE/Berlin/80-asn-main"})
	s := statsOf(t, stats, orgCitySource)
	if !strings.HasPrefix(s.note, "org-city: 1 rows, 0 placed, 1 skipped; 0 addresses filled\n") ||
		!strings.Contains(s.note, "1 not placed") {
		t.Errorf("note = %q", s.note)
	}
	// Without GeoNames nothing is placed.
	org = "100,DE,Berlin,\n"
	_, stats = orgBuild(t, t.TempDir(), layer, asn, &org, nil, false)
	if s := statsOf(t, stats, orgCitySource); !strings.HasPrefix(s.note, "org-city: 1 rows, 0 placed, 1 skipped") {
		t.Errorf("no index: note = %q", s.note)
	}
}

func TestOrgCityRegion(t *testing.T) {
	// Portland exists in Oregon and in Maine; the state of the row says which.
	dir := t.TempDir()
	path := writeFile(t, filepath.Join(dir, "cities1000.txt"),
		geoNamesLine("1", "Portland", "", "45.52345", "-122.67621", "US", "652503")+
			geoNamesLine("2", "Boston", "", "42.35843", "-71.05977", "US", "645966"))
	index, err := loadGeoNames(path)
	if err != nil {
		t.Fatal(err)
	}
	layer := "10.0.0.0/24,US,,,x\n" + rows24(1, 0, 1, "US", "Boston")
	org := "100,US,Boston,MA\n"
	out, _ := orgBuild(t, dir, layer, "100,10.0.0.0/24\n", &org, index, false)
	checkCities(t, out, map[string]string{"10.0.0.9": "US/Boston/81-org-city"})
}

// Without the flag the output is what it was; a file that gives nothing changes nothing.
func TestOrgCityOffIsIdentical(t *testing.T) {
	layer, asn := orgLayer()
	for _, fallback := range []bool{false, true} {
		dirA, dirB := t.TempDir(), t.TempDir()
		outA, statsA := orgBuild(t, dirA, layer, asn, nil, orgIndex(t, dirA), fallback)
		for _, st := range statsA {
			if st.name == orgCitySource {
				t.Errorf("fallback=%v: rung 81 ran without the flag", fallback)
			}
		}
		none := "999,DE,Bonn,\n" // an ASN that has no address
		outB, _ := orgBuild(t, dirB, layer, asn, &none, orgIndex(t, dirB), fallback)
		bx, _ := os.ReadFile(outA)
		by, _ := os.ReadFile(outB)
		// the build epoch is in the metadata: compare the data and tree, not the metadata
		i, j := bytes.Index(bx, []byte("\xab\xcd\xefMaxMind.com")), bytes.Index(by, []byte("\xab\xcd\xefMaxMind.com"))
		if i < 0 || j < 0 || !bytes.Equal(bx[:i], by[:j]) {
			t.Errorf("fallback=%v: output differs", fallback)
		}
	}
}

func TestOrgCityNeedsASNMain(t *testing.T) {
	dir := t.TempDir()
	defer func(old string) { orgCitiesFile = old }(orgCitiesFile)
	orgCitiesFile = writeFile(t, filepath.Join(dir, "org-cities.csv.gz"), orgHeader+"100,DE,Bonn,\n")
	layer := writeFile(t, filepath.Join(dir, "layer.csv.gz"), "prefix,country,region,city,source\n10.0.0.0/24,DE,,,x\n")
	_, err := buildGeoGuesses([]string{layer}, "", filepath.Join(dir, "o.mmdb"), false, nil, nil, nil, nil, "", false, "", "")
	if err == nil || !strings.Contains(err.Error(), "ASN prefixes") {
		t.Errorf("error = %v", err)
	}
}

func TestOrgCityFileErrors(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{"bad.csv.gz": "a,b\n1,2\n"} {
		path := writeFile(t, filepath.Join(dir, name), body)
		if _, err := readOrgCities(path, nil, nil); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if _, err := readOrgCities(filepath.Join(dir, "missing.csv.gz"), nil, nil); err == nil {
		t.Error("missing file: no error")
	}
}

// Bad rows are counted by reason and never echoed.
func TestOrgCityBadRows(t *testing.T) {
	dir := t.TempDir()
	index := orgIndex(t, dir)
	body := orgHeader +
		"100,DE,Bonn,\n" + // good
		"101,de, Berlin ,\n" + // good: trimmed, upper-cased country
		"abc,DE,Bonn,\n" + // bad ASN
		"0,DE,Bonn,\n" + // bad ASN
		"102,ZZ,Bonn,\n" + // bad country
		"103,DE,,\n" + // no city
		"104,DE,<b>Bonn</b>,\n" + // markup: no city
		"105,DE,Atlantis,\n" + // not placed
		"106\n" + // short row
		"107,DE,\"Bonn,\n" // broken quote
	path := writeFile(t, filepath.Join(dir, "org.csv.gz"), body)
	res, err := readOrgCities(path, index, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.cities) != 2 || res.cities[groupKey{101, "DE"}].city != "Berlin" {
		t.Errorf("cities = %v", res.cities)
	}
	if res.rows != 10 || res.badRow != 2 || res.badASN != 2 || res.badCountry != 1 || res.noCity != 2 || res.unplaced != 1 || res.skipped() != 8 {
		t.Errorf("counts = %+v", res)
	}
	if line := res.reasons(); strings.Contains(line, "Atlantis") || !strings.HasPrefix(line, "org-city: skipped: 2 bad rows, 2 bad ASNs, 1 bad countries, 2 without a city, 1 not placed") {
		t.Errorf("reasons = %q", line)
	}
}

// An org city only the full list places (and one the cleaner repairs) is placed like a holder
// city: applyCityPlacing adds the full-list names of the org file, the reader cleans the name.
func TestOrgCityFullListAndCleaner(t *testing.T) {
	dir := t.TempDir()
	index, folded := fullMainIndex(t, dir)
	cities := filepath.Join(dir, "cities1000.txt")
	full := writeFile(t, filepath.Join(dir, "allCountries.txt"),
		allLine("100", "Alpha", "", "10.0", "20.0", "P", "PPL", "GB", "10"))
	layer := writeFile(t, filepath.Join(dir, "10-main.csv.gz"), "prefix,country,region,city,source\n"+
		rows24(0, 0, 3, "GB", "Edinburgh")+"10.0.150.0/24,GB,,,x\n"+
		rows24(1, 0, 3, "GB", "Edinburgh")+"10.1.150.0/24,GB,,,x\n")
	asn := writeFile(t, filepath.Join(dir, "asn-prefixes.csv.gz"), "asn,prefix\n100,10.0.0.0/16\n200,10.1.0.0/16\n")
	org := writeFile(t, filepath.Join(dir, "org-cities.csv.gz"), orgHeader+
		"100,GB,Alpha,\n"+ // only the full list has it
		"200,GB,EDINBURGH (Scotland),\n") // the cleaner repairs it
	defer func(old string) { orgCitiesFile = old }(orgCitiesFile)
	orgCitiesFile = org
	cleaner := &cityCleaner{index: index, folded: folded}
	if res, err := readOrgCities(org, index, cleaner); err != nil || len(res.cities) != 1 || res.unplaced != 1 {
		t.Fatalf("before the full list: %+v, %v", res, err)
	}
	if _, fs, err := applyCityPlacing(index, folded, cities, []string{layer}, "", full); err != nil || fs.placed != 1 {
		t.Fatalf("full stats = %+v, %v", fs, err)
	}
	res, err := readOrgCities(org, index, cleaner)
	if err != nil || len(res.cities) != 2 || res.unplaced != 0 {
		t.Fatalf("after the full list: %+v, %v", res, err)
	}
	if res.cities[groupKey{200, "GB"}].city != "Edinburgh" {
		t.Errorf("cleaned = %v", res.cities)
	}
	out := filepath.Join(dir, "out.mmdb")
	if _, err := buildGeoNames([]string{layer}, "", out, false, nil, nil, nil, index, folded, asn, false, "", "", "", "", ""); err != nil {
		t.Fatal(err)
	}
	checkCities(t, out, map[string]string{"10.0.150.9": "GB/Alpha/81-org-city", "10.1.150.9": "GB/Edinburgh/81-org-city"})
}

// More rows than the cap: the rows read are kept, the build goes on, the reasons line says so;
// a parse error counts toward the cap.
func TestOrgCityRowCap(t *testing.T) {
	dir := t.TempDir()
	index := orgIndex(t, dir)
	defer func(old int) { orgMaxRows = old }(orgMaxRows)
	orgMaxRows = 3
	path := writeFile(t, filepath.Join(dir, "org.csv.gz"), orgHeader+
		"100,DE,Bonn,\n107,DE,\"Bonn,\n")
	res, err := readOrgCities(path, index, nil)
	if err != nil || res.capped || res.rows != 2 {
		t.Fatalf("below the cap: %+v, %v", res, err)
	}
	path = writeFile(t, filepath.Join(dir, "org2.csv.gz"), orgHeader+
		"100,DE,Bonn,\n101,DE,Berlin,\n"+"\"x\"y,DE,Bonn,\n"+"102,DE,Bonn,\n103,DE,Bonn,\n")
	res, err = readOrgCities(path, index, nil)
	if err != nil {
		t.Fatalf("the cap is not an error: %v", err)
	}
	if !res.capped || res.rows != 3 || len(res.cities) != 2 || res.badRow != 1 {
		t.Errorf("res = %+v", res)
	}
	if line := res.reasons(); !strings.HasSuffix(line, ", stopped at the row cap") {
		t.Errorf("reasons = %q", line)
	}
}
