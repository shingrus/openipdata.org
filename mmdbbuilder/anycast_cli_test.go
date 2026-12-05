package main

import (
	"net/netip"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/maxmind/mmdbwriter/mmdbtype"
	"github.com/oschwald/maxminddb-golang/v2"
)

// The real flag parsing: the binary is built and run with -anycast, so a flag that is only in
// the usage text cannot pass.
func TestAnycastFlagCLI(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "mmdbbuilder")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	index := writeFile(t, filepath.Join(dir, "cities1000.txt"),
		geoNamesLine("1", "London", "", "51.50853", "-0.12574", "GB", "8961989")+
			geoNamesLine("2", "Paris", "", "48.85341", "2.3488", "FR", "2138551")+
			geoNamesLine("3", "Frankfurt am Main", "", "50.11552", "8.68417", "DE", "650000")+
			geoNamesLine("4", "Tokyo", "", "35.6895", "139.69171", "JP", "8336599"))
	layer := writeFile(t, filepath.Join(dir, "layer.csv.gz"), holderHeader+"10.3.1.0/24,DE,,Frankfurt am Main,x\n")
	ping := writeFile(t, filepath.Join(dir, "hosting-rtt.csv.gz"), anycastHeader+"10.3.1.0/24,30,,2,2,\n")
	out := filepath.Join(dir, "o.mmdb")
	stdout, err := exec.Command(bin, "geo", "-out", out, "-geonames", index, "-anycast", ping, layer).CombinedOutput()
	if err != nil {
		t.Fatalf("geo -anycast: %v\n%s", err, stdout)
	}
	if !strings.Contains(string(stdout), "anycast: 1 rows, 1 /24s anycast, 1 /24s marked, 0 without a record") {
		t.Errorf("output:\n%s", stdout)
	}
	r, err := maxminddb.Open(out)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if m := record(t, r, "10.3.1.9"); m["anycast"] != true {
		t.Errorf("record = %v", m)
	}
	// Without -geonames: refused.
	msg, err := exec.Command(bin, "geo", "-out", out, "-anycast", ping, layer).CombinedOutput()
	if err == nil || !strings.Contains(string(msg), "-anycast needs -geonames") {
		t.Errorf("without -geonames: %v\n%s", err, msg)
	}
}

func anycastInsertTree(t *testing.T, recs map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	tree, err := newWriter("test", "test")
	if err != nil {
		t.Fatal(err)
	}
	for p, city := range recs {
		rec := mmdbtype.Map{"country_code": mmdbtype.String("DE"), "city_name": mmdbtype.String(city)}
		if err := tree.Insert(ipNet(netip.MustParsePrefix(p)), rec); err != nil {
			t.Fatal(err)
		}
	}
	path := writeFile(t, filepath.Join(dir, "p.csv.gz"), anycastHeader+"10.3.1.0/24,30,,2,2,\n")
	counts, err := applyAnycast(tree, path, anycastIndex(t, dir))
	if err != nil {
		t.Fatal(err)
	}
	if counts.anycast != 1 || counts.marked != 1 {
		t.Errorf("counts = %+v", counts)
	}
	out := filepath.Join(dir, "o.mmdb")
	if err := writeAtomic(tree, out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestAnycastTwoHalves(t *testing.T) {
	out := anycastInsertTree(t, map[string]string{"10.3.1.0/25": "A", "10.3.1.128/25": "B"})
	r, err := maxminddb.Open(out)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	for ip, city := range map[string]string{"10.3.1.5": "A", "10.3.1.200": "B"} {
		if m := record(t, r, ip); m["anycast"] != true || m["city_name"] != city {
			t.Errorf("%s: %v", ip, m)
		}
	}
}

func TestAnycastInsideBroaderRecord(t *testing.T) {
	out := anycastInsertTree(t, map[string]string{"10.3.0.0/16": "Wide"})
	r, err := maxminddb.Open(out)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if m := record(t, r, "10.3.1.77"); m["anycast"] != true || m["city_name"] != "Wide" {
		t.Errorf("the /24: %v", m)
	}
	for _, ip := range []string{"10.3.0.9", "10.3.2.9", "10.3.255.9"} {
		if m := record(t, r, ip); m["anycast"] != nil || m["city_name"] != "Wide" || len(m) != 2 {
			t.Errorf("%s: %v", ip, m)
		}
	}
}
