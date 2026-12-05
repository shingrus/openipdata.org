package main

import (
	"os"
	"path/filepath"
	"testing"
)

// TestWriteSiteAnycastFixture writes site/testdata/lookup-geo-anycast.mmdb: the rows of
// lookup-geo.mmdb plus 198.18.9.0/24 (PT, Lisbon) marked anycast through -anycast, then
// converted to the City layout. It does nothing unless ANYCAST_FIXTURE names the output
// path (see site/README.md).
func TestWriteSiteAnycastFixture(t *testing.T) {
	out := os.Getenv("ANYCAST_FIXTURE")
	if out == "" {
		t.Skip("ANYCAST_FIXTURE not set")
	}
	abs, err := filepath.Abs(out)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	lisbon := "2267057\tLisbon\tLisbon\tLisboa,Lisbonne\t38.71667\t-9.13333\tP\tPPLC\tPT\t\t14\t\t\t\t517802\t\t\tEurope/Lisbon\t2024-01-01\n"
	geonames := writeFile(t, filepath.Join(dir, "cities1000.txt"), lisbon+
		geoNamesLine("1", "London", "", "51.50853", "-0.12574", "GB", "8961989")+
		geoNamesLine("2", "Paris", "", "48.85341", "2.3488", "FR", "2138551")+
		geoNamesLine("3", "Frankfurt am Main", "", "50.11552", "8.68417", "DE", "650000")+
		geoNamesLine("4", "Tokyo", "", "35.6895", "139.69171", "JP", "8336599"))
	index, err := loadGeoNames(geonames)
	if err != nil {
		t.Fatal(err)
	}
	layer := writeFile(t, filepath.Join(dir, "90-fixture.csv.gz"), holderHeader+
		"203.0.113.0/24,PT,,Lisbon,fixture\n2001:db8::/32,PT,,Lisbon,fixture\n198.51.100.0/24,ES,,,fixture\n"+
		"198.18.0.0/25,PT,,Lisbon,fixture\n198.18.0.128/26,ES,,,fixture\n198.18.1.0/25,PT,,Lisbon,fixture\n198.18.1.128/25,PT,,Porto,fixture\n"+
		"198.18.9.0/24,PT,,Lisbon,fixture\n")
	defer func(old string) { anycastFile = old }(anycastFile)
	anycastFile = writeFile(t, filepath.Join(dir, "hosting-rtt.csv.gz"), anycastHeader+"198.18.9.0/24,30,,2,2,\n")
	flat := filepath.Join(dir, "flat.mmdb")
	if _, err := buildGeoNames([]string{layer}, "", flat, false, nil, nil, nil, index, nil, "", false, "", "", "", "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := convertMMDB(flat, abs, geonames); err != nil {
		t.Fatal(err)
	}
}
