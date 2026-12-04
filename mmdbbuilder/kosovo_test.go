package main

import (
	"github.com/oschwald/maxminddb-golang/v2"
	"net/netip"
	"path/filepath"
	"testing"
)

func TestKosovoTable(t *testing.T) {
	if len(kosovoPrefixes) != 53 {
		t.Fatalf("%d prefixes, want 53", len(kosovoPrefixes))
	}
	total := 0
	for i, p := range kosovoPrefixes {
		if !p.Addr().Is4() || p != p.Masked() {
			t.Errorf("%s: not a masked IPv4 prefix", p)
		}
		total += 1 << (32 - p.Bits())
		for _, q := range kosovoPrefixes[:i] {
			if p.Overlaps(q) {
				t.Errorf("%s overlaps %s", p, q)
			}
		}
	}
	if total != 178624 {
		t.Errorf("%d addresses, want 178624", total)
	}
}

func TestKosovoRule(t *testing.T) {
	dir := t.TempDir()
	index, err := loadGeoNames(writeFile(t, filepath.Join(dir, "cities1000.txt"),
		geoNamesLine("1", "Pristina", "", "42.6629", "21.1655", "XK", "198000")+
			geoNamesLine("2", "Elbasan", "", "41.1125", "20.0822", "AL", "100000")))
	if err != nil {
		t.Fatal(err)
	}
	inside := kosovoPrefixes[0]
	a := inside.Addr().As4()
	a[3] = 9
	probe := netip.AddrFrom4(a).String()
	sub := netip.PrefixFrom(inside.Addr(), 24).String()
	if inside.Bits() > 24 {
		sub = inside.String()
	}
	broad := netip.PrefixFrom(inside.Addr(), 16).Masked().String()
	hdr := "prefix,country,region,city,source\n"
	other := "10.9.0.0/24,DE,,Berlin,x\n"
	cases := []struct {
		name  string
		file  string
		rows  string
		on    bool
		index geoNames
		want  string
		moved int
	}{
		{"AL city not in XK", "20-a.csv.gz", sub + ",AL,,Elbasan,x\n", true, index, "XK/<nil>/<nil>", 1},
		{"AL city in XK", "20-b.csv.gz", sub + ",AL,,Pristina,x\n", true, index, "XK/Pristina/20-b", 1},
		{"no geonames", "20-c.csv.gz", sub + ",AL,,Elbasan,x\n", true, nil, "XK/<nil>/<nil>", 1},
		{"broader row", "20-d.csv.gz", broad + ",AL,,Elbasan,x\n", true, index, "AL/Elbasan/20-d", 0},
		{"geofeeds layer", "70-geofeeds.csv.gz", sub + ",AL,,Elbasan,x\n", true, index, "AL/Elbasan/70-geofeeds", 0},
		{"non-AL row", "20-e.csv.gz", sub + ",DE,,Berlin,x\n", true, index, "DE/Berlin/20-e", 0},
		{"flag off", "20-f.csv.gz", sub + ",AL,,Elbasan,x\n", false, index, "AL/Elbasan/20-f", 0},
	}
	defer func(old bool) { kosovoOn = old }(kosovoOn)
	for _, c := range cases {
		kosovoOn = c.on
		layer := writeFile(t, filepath.Join(dir, c.file), hdr+c.rows+other)
		out := filepath.Join(dir, "out.mmdb")
		stats, err := buildGeoNames([]string{layer}, "", out, false, nil, nil, nil, c.index, nil, "", false, "", "", "", "", "")
		if err != nil {
			t.Fatal(c.name, err)
		}
		t.Log(c.name)
		if got := stats[0].kosovo; got != c.moved {
			t.Errorf("%s: %d rows moved, want %d", c.name, got, c.moved)
		}
		checkCities(t, out, map[string]string{probe: c.want})
	}
}

func TestKosovoCountryName(t *testing.T) {
	names, err := loadNames("")
	if err != nil {
		t.Fatal(err)
	}
	if names["XK"] != "Kosovo" {
		t.Fatalf("XK name = %q", names["XK"])
	}
	dir := t.TempDir()
	layer := writeFile(t, filepath.Join(dir, "20-a.csv.gz"), "prefix,country,region,city,source\n46.1.0.0/24,XK,,,x\n")
	out := filepath.Join(dir, "out.mmdb")
	if _, err := buildGeoNames([]string{layer}, "", out, false, nil, nil, nil, nil, nil, "", false, "", "", "", "", ""); err != nil {
		t.Fatal(err)
	}
	r, err := maxminddb.Open(out)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if got := record(t, r, "46.1.0.5")["country_name"]; got != "Kosovo" {
		t.Errorf("country_name = %v", got)
	}
}
