package main

import (
	"strconv"
	"strings"
	"testing"
)

func TestParseNetworkTypes(t *testing.T) {
	got := parseNetworkTypes("gateway=13150,22616;hosting=7,100;isp=9")
	if len(got) != 5 || got[13150] != "gateway" || got[22616] != "gateway" || got[7] != "hosting" || got[100] != "hosting" || got[9] != "isp" {
		t.Errorf("good list: %v", got)
	}
	if got := parseNetworkTypes("isp=4294967295"); got[4294967295] != "isp" {
		t.Errorf("largest ASN: %v", got)
	}
	var many []string
	for i := 1; i <= maxTypedNetworks+1; i++ {
		many = append(many, strconv.Itoa(i))
	}
	if got := parseNetworkTypes("isp=" + strings.Join(many[:maxTypedNetworks], ",")); len(got) != maxTypedNetworks {
		t.Errorf("at the cap: %d", len(got))
	}
	for _, bad := range []string{
		"", "isp=", "isp=1,", "=1", "nosuch=1", "ISP=1", "isp", "isp=1=2",
		"isp=1;isp=2", "isp=1;hosting=2", "business=1;isp=1", "isp=2,1", "isp=1,1",
		"isp=01", "isp=0", "isp=-1", "isp=+1", "isp=1 ", " isp=1", "isp=1, 2", "isp=1\n", "isp=1\r",
		"isp=4294967296", "isp=99999999999", "isp=1a", "isp=1;", "isp=1;;gateway=2",
		"gateway=1;isp=2;education=3", "isp=" + strings.Join(many, ","),
		"isp=" + strings.Repeat("1,", maxTypesBytes/2),
	} {
		if got := parseNetworkTypes(bad); len(got) != 0 {
			t.Errorf("%.40q accepted: %d networks", bad, len(got))
		}
	}
}

// The risk file's type wins over the hand table and the category; the hand table wins over the
// category; the labels are those the category gives.
func TestNetTypeOrder(t *testing.T) {
	for _, c := range []struct {
		asn            uint32
		category, risk string
		want           string
	}{
		{64500, "hosting", "isp", "ISP"},
		{64500, "isp", "business", "Business"},
		{64500, "business", "education", "Education research"},
		{64500, "business", "government", "Government admin"},
		{64500, "isp", "hosting", "Hosting"},
		{64500, "hosting", "gateway", "Company gateway"},
		{22616, "hosting", "isp", "ISP"},          // the risk file wins over the hand table
		{22616, "hosting", "", "Company gateway"}, // the hand table without a risk type
		{64500, "education_research", "", "Education research"},
		{64500, "government_admin", "", "Government admin"},
		{64500, "", "", ""},
		{64500, "isp", "nosuch", "ISP"}, // a type the site does not know is ignored
	} {
		if got := netType(c.asn, c.category, c.risk); got != c.want {
			t.Errorf("netType(%d, %q, %q) = %q, want %q", c.asn, c.category, c.risk, got, c.want)
		}
	}
	// the labels equal what words() gives for the matching category
	for typ, cat := range map[string]string{"isp": "isp", "business": "business", "education": "education_research", "government": "government_admin", "hosting": "hosting"} {
		if riskTypeLabel[typ] != words(cat) {
			t.Errorf("label of %s is %q, words(%q) is %q", typ, riskTypeLabel[typ], cat, words(cat))
		}
	}
}

// AS64501 has the category business in the ASN fixture and the type isp in the risk fixture
// (testdata/lookup-risk.mmdb, network_types): the network page, the MCP answer and the Network
// panel show ISP; a server with no risk file shows Business.
func TestNetworkPageShowsRiskType(t *testing.T) {
	s, _ := asnServer(t)
	s.useRisk("testdata/lookup-risk.mmdb")
	if got := s.risk.networkType(64501); got != "isp" {
		t.Fatalf("risk type of AS64501: %q", got)
	}
	if got := s.risk.networkType(64500); got != "" {
		t.Errorf("risk type of AS64500: %q", got)
	}
	if b := get(s, "GET", "/as64501").Body.String(); !strings.Contains(b, "<span>Type</span><b>ISP</b>") || strings.Contains(b, "<span>Type</span><b>Business</b>") {
		t.Errorf("network page of AS64501 lacks the risk type ISP")
	}
	if b := get(s, "GET", "/as64500").Body.String(); !strings.Contains(b, "<span>Type</span><b>ISP</b>") {
		t.Errorf("network page of AS64500 changed")
	}
	if sc := mcpCallTool(t, s, "lookup_asn", `{"asn":"64501"}`)["structuredContent"].(map[string]any); sc["type"] != "ISP" {
		t.Errorf("MCP type: %v", sc["type"])
	}

	var nilFile *mmdbFile
	if nilFile.networkType(1) != "" {
		t.Error("a nil file has a type")
	}
	plain, _ := asnServer(t)
	if b := get(plain, "GET", "/as64501").Body.String(); !strings.Contains(b, "<span>Type</span><b>Business</b>") {
		t.Errorf("without a risk file the category shows")
	}
}
