package main

import (
	"os"
	"reflect"
	"regexp"
	"strconv"
	"testing"
)

// TestCompanyGatewaysMatchWorker keeps the site's copy of the gateway vendors'
// networks equal to the worker's table (hatchet/risk/networks.go).
func TestCompanyGatewaysMatchWorker(t *testing.T) {
	b, err := os.ReadFile("../hatchet/risk/networks.go")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?s)\nvar companyGateways = map\[int64\]bool\{(.*?)\n\}`).FindSubmatch(b)
	if m == nil {
		t.Fatal("companyGateways not found in the worker")
	}
	want := map[uint32]bool{}
	for _, v := range regexp.MustCompile(`(\d+):\s*true`).FindAllSubmatch(m[1], -1) {
		n, _ := strconv.ParseUint(string(v[1]), 10, 32)
		want[uint32(n)] = true
	}
	if len(want) == 0 || !reflect.DeepEqual(companyGateways, want) {
		t.Fatalf("site %v, worker %v", companyGateways, want)
	}
}

func TestConnOfNetwork(t *testing.T) {
	if got := connNames[connOfNetwork(22616, "hosting")]; got != "gateway" {
		t.Errorf("gateway vendor: got %q", got)
	}
	if got := connNames[connOfNetwork(64500, "hosting")]; got != "hosting" {
		t.Errorf("other network: got %q", got)
	}
	if got := netType(22616, "hosting", ""); got != "Company gateway" {
		t.Errorf("gateway vendor type: got %q", got)
	}
	if got := netType(64500, "education_research", ""); got != "Education research" {
		t.Errorf("other network type: got %q", got)
	}
}
