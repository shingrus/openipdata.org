package geo

import (
	"compress/gzip"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// The query reads only the three network types, only a two-letter organization country, and
// only the US state of a US row; it never writes.
func TestOrgCitiesQuery(t *testing.T) {
	for _, part := range []string{
		"g.info_type IN ('Cable/DSL/ISP', 'NSP', 'Educational/Research')",
		"btrim(coalesce(g.org_city, '')) <> ''",
		"upper(btrim(coalesce(g.org_country, ''))) ~ '^[A-Z]{2}$'",
		"upper(btrim(g.org_country)) = 'US'",
		"~ '^[A-Z]{2}$'",
		"FROM public.asn_geo_pdb g",
		"ORDER BY g.asn",
	} {
		if !strings.Contains(orgCitiesQuery, part) {
			t.Errorf("orgCitiesQuery lacks %q:\n%s", part, orgCitiesQuery)
		}
	}
	for _, bad := range []string{"INSERT", "UPDATE", "ALTER", "DELETE", "CREATE"} {
		if strings.Contains(orgCitiesQuery, bad) {
			t.Errorf("orgCitiesQuery contains %s", bad)
		}
	}
}

func readGz(t *testing.T, path string) string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(gz)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestWriteOrgCitiesFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), orgCitiesFile)
	rows := []orgCityRow{{1, "US", "Dayton", "OH"}, {2, "DE", "Köln, Altstadt", ""}}
	if err := writeOrgCitiesFile(path, rows); err != nil {
		t.Fatal(err)
	}
	want := "asn,country,city,region\n1,US,Dayton,OH\n2,DE,\"Köln, Altstadt\",\n"
	if got := readGz(t, path); got != want {
		t.Errorf("file = %q", got)
	}
	if _, err := os.Stat(path + ".tmp"); !os.IsNotExist(err) {
		t.Error("the .tmp file is left")
	}
}

func TestDownloadOrgCities(t *testing.T) {
	good := []orgCityRow{{1, "US", "Dayton", "OH"}}
	cases := []struct {
		name string
		read func(context.Context) ([]orgCityRow, bool, error)
		want int
		file bool
	}{
		{"rows", func(context.Context) ([]orgCityRow, bool, error) { return good, true, nil }, 1, true},
		{"no org columns", func(context.Context) ([]orgCityRow, bool, error) { return nil, false, nil }, 0, false},
		{"no rows", func(context.Context) ([]orgCityRow, bool, error) { return nil, true, nil }, 0, false},
		{"postgres error", func(context.Context) ([]orgCityRow, bool, error) { return nil, false, errors.New("boom") }, 0, false},
	}
	for _, c := range cases {
		p := &Pipeline{DataDir: t.TempDir(), readOrgCities: c.read}
		if err := os.MkdirAll(p.dir(), 0o750); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(p.dir(), orgCitiesFile)
		os.WriteFile(path, []byte("an old copy"), 0o640) // never outlives a run
		var src Source
		if err := p.downloadOrgCities(context.Background(), &src); err != nil {
			t.Errorf("%s: error %v", c.name, err)
		}
		_, err := os.Stat(path)
		if (err == nil) != c.file || src.OrgCities != c.want {
			t.Errorf("%s: file %v, rows %d", c.name, err == nil, src.OrgCities)
		}
		// Never in the layers directory: every *.csv.gz there becomes a layer.
		if _, err := os.Stat(filepath.Join(p.layersDir(), orgCitiesFile)); err == nil {
			t.Errorf("%s: file in the layers directory", c.name)
		}
	}
}

// The flag is passed only with the ASN main fill and a readable, non-empty file.
func TestOrgCityArgs(t *testing.T) {
	p := &Pipeline{DataDir: t.TempDir()}
	os.MkdirAll(p.dir(), 0o750)
	path := filepath.Join(p.dir(), orgCitiesFile)
	check := func(asnMain bool, wantArgs []string, wantStatus string) {
		t.Helper()
		args, status := p.orgCityArgs(asnMain)
		if !reflect.DeepEqual(args, wantArgs) || status != wantStatus {
			t.Errorf("asn-main %v: %v %q, want %v %q", asnMain, args, status, wantArgs, wantStatus)
		}
	}
	check(true, nil, "skipped: no organization cities")
	writeGzip(t, path, "asn,country,city,region\n1,DE,Bonn,\n")
	check(false, nil, "skipped: no ASN prefixes")
	check(true, []string{"-org-cities", path}, "on")
	writeGzip(t, path, "asn,country,city,region\n") // no data row
	check(true, nil, "skipped: organization cities unreadable")
	writeGzip(t, path, "asn,country\n1,DE\n") // no city column
	check(true, nil, "skipped: organization cities unreadable")
	os.WriteFile(path, []byte("not gzip"), 0o640)
	check(true, nil, "skipped: organization cities unreadable")
}

func TestOrgCitySummary(t *testing.T) {
	line := "org-city: 20 rows, 18 placed, 2 skipped; 4096 addresses filled"
	if m := orgCitySummary.FindStringSubmatch("x\n" + line + "\ny\n"); m == nil || m[1] != "4096" {
		t.Errorf("no match: %v", m)
	}
	// The reasons line and a line that does not start the line are not the summary.
	for _, bad := range []string{"org-city: skipped: 1 bad rows, 0 bad ASNs, 0 bad countries, 0 without a city, 0 not placed", "x " + line} {
		if orgCitySummary.MatchString(bad) {
			t.Errorf("matched %q", bad)
		}
	}
}
