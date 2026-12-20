package main

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/oschwald/maxminddb-golang/v2"
)

// A good "#network-types" line goes unchanged into the metadata under network_types, after the
// "#skipped" line or alone; without the line the key is absent.
func TestRiskNetworkTypesMetadata(t *testing.T) {
	dir := t.TempDir()
	build := func(name string, lines ...string) (*maxminddb.Reader, riskStats, error) {
		out := filepath.Join(dir, name+".mmdb")
		stats, err := buildRisk(writeRiskCSV(t, dir, name+".csv.gz", lines), out)
		if err != nil {
			return nil, stats, err
		}
		r, err := maxminddb.Open(out)
		if err == nil {
			t.Cleanup(func() { r.Close() })
		}
		return r, stats, err
	}
	const list = "gateway=13150,22616;hosting=7,100;isp=9"
	r, stats, err := build("a", "#skipped tor", "#network-types "+list, "prefix,kind,value", "8.8.4.4/32,tor,")
	if err != nil {
		t.Fatal(err)
	}
	if r.Metadata.Description["network_types"] != list || r.Metadata.Description["skipped"] != "tor" {
		t.Errorf("description %v", r.Metadata.Description)
	}
	if stats.typedNetworks != 5 || typedNetworksSummary(stats) != "network types: 5 networks" {
		t.Errorf("stats %+v", stats)
	}
	if raw := lookupRaw(t, r, "8.8.4.4"); raw["tor"] != true {
		t.Errorf("rows after the line: %v", raw)
	}
	r, _, err = build("b", "#network-types "+list, "prefix,kind,value", "8.8.4.4/32,tor,")
	if err != nil || r.Metadata.Description["network_types"] != list {
		t.Fatalf("alone: %v %v", err, r)
	}
	r, stats, err = build("c", "prefix,kind,value", "8.8.4.4/32,tor,")
	if err != nil {
		t.Fatal(err)
	}
	if _, has := r.Metadata.Description["network_types"]; has || stats.typedNetworks != 0 {
		t.Errorf("no line: %v %+v", r.Metadata.Description, stats)
	}
}

func TestRiskNetworkTypesRejected(t *testing.T) {
	var many []string
	for i := 1; i <= riskMaxTypedNetworks+1; i++ {
		many = append(many, strconv.Itoa(i))
	}
	atCap := "isp=" + strings.Join(many[:riskMaxTypedNetworks], ",")
	if _, n, err := parseNetworkTypes(atCap + "\n"); err != nil || n != riskMaxTypedNetworks {
		t.Errorf("at the cap: %d %v", n, err)
	}
	for i, bad := range []string{
		"",
		"isp=",
		"isp=1,",
		"=1",
		"nosuch=1",
		"ISP=1",
		"isp=1;isp=2",                    // a type twice
		"isp=1;hosting=2",                // not alphabetical
		"isp=2,1",                        // not ascending
		"isp=1,1",                        // a repeat
		"isp=1;business=1",               // out of order
		"business=1;isp=1",               // one ASN in two types
		"isp=01",                         // leading zero
		"isp=0",                          // below 1
		"isp=-1",                         // sign
		"isp=+1",                         // sign
		"isp=1 ",                         // a space
		" isp=1",                         // a space
		"isp=1, 2",                       // a space
		"isp=4294967296",                 // above 32 bits
		"isp=99999999999",                // too long
		"isp=1a",                         // not decimal
		"isp=1;;gateway=2",               // an empty part
		"isp=1;",                         // an empty part
		"isp",                            // no list
		"isp=1=2",                        // two equal signs
		"isp=1\r",                        // a carriage return
		"gateway=1;isp=2\nx=1",           // a second line inside
		"isp=" + strings.Join(many, ","), // above the cap
	} {
		if _, _, err := parseNetworkTypes(bad + "\n"); err == nil {
			t.Errorf("%d: %q accepted", i, bad)
		}
	}
	// no line break at the end
	if _, _, err := parseNetworkTypes("isp=1"); err == nil {
		t.Error("no line break accepted")
	}
	if _, n, err := parseNetworkTypes("isp=4294967295\n"); err != nil || n != 1 {
		t.Errorf("largest ASN: %d %v", n, err)
	}

	// in a whole file: any violation fails the build, and the error never has the content
	dir := t.TempDir()
	for i, lines := range [][]string{
		{"#network-types isp=2,1", "prefix,kind,value", "8.8.4.4/32,tor,"},
		{"#network-types ", "prefix,kind,value", "8.8.4.4/32,tor,"},
		{"#network-types isp=1", "#network-types isp=2", "prefix,kind,value", "8.8.4.4/32,tor,"},
		{"#network-types isp=1", "#skipped tor", "prefix,kind,value", "8.8.4.4/32,tor,"}, // wrong order
		{"#network-types isp=1;", "prefix,kind,value", "8.8.4.4/32,tor,"},
		{"#network-types isp=" + strings.Repeat("1", 400_100), "prefix,kind,value", "8.8.4.4/32,tor,"},
	} {
		_, err := buildRisk(writeRiskCSV(t, dir, fmt.Sprintf("bad%d.csv.gz", i), lines), filepath.Join(dir, fmt.Sprintf("bad%d.mmdb", i)))
		if err == nil {
			t.Errorf("file %d accepted", i)
		} else if strings.Contains(err.Error(), "isp=") {
			t.Errorf("file %d: the error echoes the line: %v", i, err)
		}
	}
}

// The line may be as long as riskMaxTypesLine allows (the reader's buffer is much smaller), and
// data rows after it are read as before.
func TestRiskNetworkTypesLongLine(t *testing.T) {
	var asns []string
	for i := 1; i <= riskMaxTypedNetworks; i++ {
		asns = append(asns, strconv.Itoa(4_000_000_000+i))
	}
	line := "#network-types isp=" + strings.Join(asns, ",")
	if len(line) <= 4096 || len(line) >= riskMaxTypesLine {
		t.Fatalf("line of %d bytes", len(line))
	}
	dir := t.TempDir()
	out := filepath.Join(dir, "o.mmdb")
	stats, err := buildRisk(writeRiskCSV(t, dir, "i.csv.gz", []string{line, "prefix,kind,value", "8.8.4.4/32,tor,"}), out)
	if err != nil || stats.typedNetworks != riskMaxTypedNetworks {
		t.Fatalf("%+v %v", stats, err)
	}
	r, err := maxminddb.Open(out)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if r.Metadata.Description["network_types"] != line[len("#network-types "):] {
		t.Error("the list changed")
	}
	if raw := lookupRaw(t, r, "8.8.4.4"); raw["tor"] != true {
		t.Errorf("row after the line: %v", raw)
	}
}
