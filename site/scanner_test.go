package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestScannerNames(t *testing.T) {
	for slug, want := range map[string]string{"censys": "Censys", "paloaltonetworks": "Palo Alto Networks", "criminalip": "Criminal IP", "universities": "University research", "newscanner": "newscanner"} {
		if got := scannerName(slug); got != want {
			t.Errorf("%s: %q", slug, got)
		}
	}
}

func TestScannerNormAndRows(t *testing.T) {
	r := riskRecord{Scanner: "censys", Score: 15, Level: "low", Reasons: []string{"scanner"}}
	r.norm()
	if r.Scanner != "censys" || !r.flags() || !r.valid() {
		t.Errorf("good: %+v", r)
	}
	// a slug outside a-z, 0-9 and - is dropped
	for _, bad := range []string{"Censys", "a b", "<b>", strings.Repeat("a", 33)} {
		x := riskRecord{Scanner: bad}
		x.norm()
		if x.Scanner != "" {
			t.Errorf("%q kept", bad)
		}
	}
	// the reason row: the display name, or the slug as written; the points are the weight alone
	rows := riskWhyRows(riskRecord{Score: 15, Reasons: []string{"scanner"}, Scanner: "shodan"}, "")
	if len(rows) != 1 || rows[0].Text != "Known scanner" || rows[0].Detail != "Shodan" || rows[0].Pts != "15" {
		t.Errorf("shodan: %+v", rows)
	}
	rows = riskWhyRows(riskRecord{Score: 85, Reasons: []string{"abuse", "scanner"}, Scanner: "zzz-new", Abuse: true}, "")
	if len(rows) != 2 || rows[1].Text != "Known scanner" || rows[1].Detail != "zzz-new" || rows[1].Pts != "+5" || rows[0].Pts != "80" {
		t.Errorf("slug as written: %+v", rows)
	}
	// the pair, dropped by the reason row
	p := riskPairs(riskRecord{Scanner: "censys"}, "", "", nil)
	found := false
	for _, x := range p {
		if x.K == "Scanner" && x.V == "Censys" {
			found = true
		}
	}
	if !found || reasonPair["scanner"] != "Scanner" {
		t.Errorf("pairs %+v", p)
	}
}

func TestScannerJSONKey(t *testing.T) {
	b, _ := json.Marshal(ipJSON{KnownBot: "googlebot", KnownBotKind: "crawler", Scanner: "censys", Hosting: true})
	if !strings.Contains(string(b), `"known_bot_kind":"crawler","scanner":"censys","hosting":true`) {
		t.Errorf("json: %s", b)
	}
	b, _ = json.Marshal(ipJSON{Tor: true})
	if strings.Contains(string(b), "scanner") {
		t.Errorf("empty: %s", b)
	}
	if d := apiFieldText["scanner"]; d == "" || ipJSONDocs["scanner"] == "" {
		t.Error("no description in api.go or openapi.go")
	}
}
