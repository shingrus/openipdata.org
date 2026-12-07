package main

import (
	"net/netip"
	"reflect"
	"slices"
	"testing"
)

func TestRiskScannerScoring(t *testing.T) {
	r, stats := buildBotnet(t, []string{
		"8.0.0.0/8,network,",
		"9.0.0.0/8,network,hosting",
		"9.1.0.0/16,scanner,censys",            // scanner on hosting: hosting dropped
		"9.1.0.5/32,attacker,6",                // scanner + attacker: attacker dropped
		"9.1.0.6/32,botnet,Mirai",              // scanner + botnet: 100 + 5
		"9.1.0.7/32,abuse,3 2026-12-01 recent", // scanner + abuse: 80 + 5
		"9.1.0.8/32,tor,exit",                  // scanner + tor exit
		"9.1.0.9/32,spam,2 2026-12-01",
		"9.2.0.0/16,scanner,shodan",
		"9.2.0.1/32,bot,googlebot", // a known bot wins
		"9.2.0.1/32,attacker,4",
		"20.0.0.0/16,scanner,rapid7", // unannounced space
		"9.3.0.0/16,scanner,shodan",
		"9.3.0.0/16,scanner,censys", // the smaller slug wins
		"9.4.0.0/16,scanner,Bad Slug",
		"9.4.0.0/17,scanner," + "abcdefghijklmnopqrstuvwxyzabcdefg", // 33 bytes
		"2001:4860:4801::/48,scanner,driftnet",
		"9.5.0.0/7,scanner,censys", // too broad
	})
	if stats.scanner != 6 || stats.skipped != 3 {
		t.Errorf("stats %+v", stats)
	}
	type rec struct {
		Scanner string   `maxminddb:"scanner"`
		Score   int      `maxminddb:"risk_score"`
		Level   string   `maxminddb:"risk_level"`
		Reasons []string `maxminddb:"risk_reasons"`
		Hosting bool     `maxminddb:"hosting"`
		Unann   bool     `maxminddb:"unannounced"`
		Attack  bool     `maxminddb:"attacker"`
		Bot     string   `maxminddb:"known_bot"`
	}
	get := func(ip string) rec {
		t.Helper()
		var x rec
		if err := r.Lookup(netip.MustParseAddr(ip)).Decode(&x); err != nil {
			t.Fatal(err)
		}
		return x
	}
	if x := get("9.1.0.1"); x.Scanner != "censys" || x.Score != 15 || x.Level != "low" || !reflect.DeepEqual(x.Reasons, []string{"scanner"}) || x.Hosting {
		t.Errorf("scanner on hosting: %+v", x)
	}
	if x := get("9.1.0.5"); x.Scanner != "censys" || x.Score != 15 || x.Attack || x.Hosting || !reflect.DeepEqual(x.Reasons, []string{"scanner"}) {
		t.Errorf("scanner and attacker: %+v", x)
	}
	if x := get("9.1.0.6"); x.Score != 100 || !reflect.DeepEqual(x.Reasons, []string{"botnet", "scanner"}) || x.Scanner != "censys" {
		t.Errorf("scanner and botnet: %+v", x)
	}
	if x := get("9.1.0.7"); x.Score != 85 || x.Level != "high" || !reflect.DeepEqual(x.Reasons, []string{"abuse", "scanner"}) {
		t.Errorf("scanner and abuse: %+v", x)
	}
	if x := get("9.1.0.8"); x.Score != 75 || !reflect.DeepEqual(x.Reasons, []string{"tor", "scanner"}) {
		t.Errorf("scanner and tor: %+v", x)
	}
	if x := get("9.1.0.9"); x.Score != 45 || x.Level != "medium" || !reflect.DeepEqual(x.Reasons, []string{"spam", "scanner"}) {
		t.Errorf("scanner and spam: %+v", x)
	}
	// a known bot wins: no scanner key, the bot's attacker score is the usual one
	if x := get("9.2.0.1"); x.Bot != "googlebot" || x.Scanner != "" || !x.Attack || x.Score != 60 || !reflect.DeepEqual(x.Reasons, []string{"attacker"}) {
		t.Errorf("known bot: %+v", x)
	}
	if raw := lookupRaw(t, r, "9.2.0.2"); raw["scanner"] != "shodan" || raw["risk_score"] != uint64(15) {
		t.Errorf("shodan: %v", raw)
	}
	if x := get("20.0.1.1"); x.Scanner != "rapid7" || x.Unann || x.Score != 15 {
		t.Errorf("unannounced: %+v", x)
	}
	if x := get("9.3.0.1"); x.Scanner != "censys" {
		t.Errorf("smallest slug: %+v", x)
	}
	if x := get("9.4.0.1"); x.Scanner != "" {
		t.Errorf("bad slug: %+v", x)
	}
	if x := get("2001:4860:4801::1"); x.Scanner != "driftnet" || x.Score != 15 {
		t.Errorf("IPv6: %+v", x)
	}
	if x := get("9.9.9.9"); x.Scanner != "" || !x.Hosting {
		t.Errorf("neighbour: %+v", x)
	}
}

func TestRiskScannerOrderDoesNotMatter(t *testing.T) {
	lines := []string{"8.0.0.0/8,network,", "9.0.0.0/8,network,hosting", "9.3.0.0/16,scanner,shodan", "9.3.0.0/16,scanner,censys", "9.3.5.0/24,scanner,rapid7", "9.3.5.9/32,attacker,5", "9.3.5.9/32,bot,applebot", "9.3.5.10/32,attacker,5", "9.3.5.10/32,botnet,Mirai"}
	rev := slices.Clone(lines)
	slices.Reverse(rev)
	a, _ := buildBotnet(t, lines)
	b, _ := buildBotnet(t, rev)
	for _, ip := range []string{"9.3.0.1", "9.3.5.1", "9.3.5.9", "9.3.5.10", "9.4.0.1"} {
		if x, y := lookupRaw(t, a, ip), lookupRaw(t, b, ip); !reflect.DeepEqual(x, y) {
			t.Errorf("%s: %v vs %v", ip, x, y)
		}
	}
	if raw := lookupRaw(t, a, "9.3.5.9"); raw["known_bot"] != "applebot" || raw["scanner"] != nil || raw["attacker"] != true {
		t.Errorf("9.3.5.9: %v", raw)
	}
	if raw := lookupRaw(t, a, "9.3.5.10"); raw["scanner"] != "censys" || raw["attacker"] != nil || raw["risk_score"] != uint64(100) {
		t.Errorf("9.3.5.10: %v", raw)
	}
}

// network_flagged does not count an attacker address that a scanner rule drops, but counts one
// that a known bot saves, and still counts a botnet or abuse address inside a scanner prefix.
func TestRiskScannerNetworkFlagged(t *testing.T) {
	lines := []string{"8.0.0.0/8,network,", "8.1.1.0/24,scanner,censys", "8.2.2.0/24,scanner,censys", "8.2.2.0/24,bot,googlebot", "8.3.3.0/24,scanner,censys"}
	for i := 1; i <= 5; i++ {
		lines = append(lines, "8.1.1."+string(rune('0'+i))+"/32,attacker,3", "8.2.2."+string(rune('0'+i))+"/32,attacker,3")
		lines = append(lines, "8.3.3."+string(rune('0'+i))+"/32,attacker,3")
	}
	lines = append(lines, "8.3.3.9/32,botnet,Mirai", "8.3.3.10/32,abuse,3 2026-12-01 recent", "8.3.3.11/32,botnet,Mirai", "8.3.3.12/32,botnet,Mirai", "8.3.3.13/32,botnet,Mirai")
	r, stats := buildBotnet(t, lines)
	// 8.1.1.0/24: five attackers, all dropped: no key; 8.2.2.0/24: a known bot wins, they count;
	// 8.3.3.0/24: the attackers are dropped, five botnet or abuse addresses count
	if raw := lookupRaw(t, r, "8.1.1.1"); raw["network_flagged"] != nil {
		t.Errorf("8.1.1.1: %v", raw)
	}
	if raw := lookupRaw(t, r, "8.2.2.200"); raw["network_flagged"] == nil {
		t.Errorf("8.2.2.200: %v", raw)
	}
	if raw := lookupRaw(t, r, "8.3.3.200"); raw["network_flagged"] == nil {
		t.Errorf("8.3.3.200: %v", raw)
	}
	if stats.near != 2 {
		t.Errorf("near %d", stats.near)
	}
}

func TestParseRiskRowScanner(t *testing.T) {
	for _, tc := range []struct {
		prefix, value string
		ok            bool
	}{
		{"162.142.125.0/24", "censys", true},
		{"162.142.125.0/24", "CENSYS", true},
		{"8.0.0.0/8", "a-1", true},
		{"9.0.0.0/7", "censys", false},
		{"2602:80d:1000::/48", "censys", true},
		{"2600::/16", "censys", false},
		{"2602::/24", "censys", true},
		{"162.142.125.1/24", "censys", false},
		{"10.0.0.0/16", "censys", false},
		{"162.142.125.0/24", "", false},
		{"162.142.125.0/24", "bad slug", false},
		{"162.142.125.0/24", "x.y", false},
	} {
		if _, ok := parseRiskRow(tc.prefix, "scanner", tc.value); ok != tc.ok {
			t.Errorf("%s %q: %v", tc.prefix, tc.value, ok)
		}
	}
}
