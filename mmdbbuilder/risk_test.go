package main

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/oschwald/maxminddb-golang/v2"
)

func TestRiskScore(t *testing.T) {
	cases := []struct {
		flags   riskFlags
		score   int
		level   string
		reasons []string
	}{
		{0, 0, "", nil},
		{flagHosting, 25, "low", []string{"hosting"}},
		{flagRelay, 10, "low", []string{"relay"}},
		{flagTor, 40, "medium", []string{"tor"}},
		{flagTor | flagTorExit, 70, "high", []string{"tor"}},
		{flagTor | flagTorExit | flagHosting, 75, "high", []string{"tor", "hosting"}},
		{flagHosting | flagRelay, 30, "low", []string{"hosting", "relay"}},
		{flagTor | flagHosting, 45, "medium", []string{"tor", "hosting"}},
		{flagTor | flagTorExit | flagHosting | flagRelay, 80, "high", []string{"tor", "hosting", "relay"}},
		{flagVPN, 40, "medium", []string{"vpn"}},
		{flagAttacker, 60, "medium", []string{"attacker"}},
		{flagAttacker | flagHosting, 65, "medium", []string{"attacker", "hosting"}},
		{flagAttacker | flagTor | flagTorExit, 75, "high", []string{"tor", "attacker"}},
		{flagVPN | flagHosting, 45, "medium", []string{"vpn", "hosting"}},
		{flagVPN | flagTor, 45, "medium", []string{"tor", "vpn"}},
		{flagVPN | flagRelay | flagHosting, 50, "medium", []string{"vpn", "hosting", "relay"}},
	}
	for _, c := range cases {
		score, level, reasons := riskScore(c.flags, 0, 0, 0)
		if score != c.score || level != c.level || !reflect.DeepEqual(reasons, c.reasons) {
			t.Errorf("flags %b: got %d %q %v, want %d %q %v", c.flags, score, level, reasons, c.score, c.level, c.reasons)
		}
	}
}

func TestRiskScoreAttackerLists(t *testing.T) {
	cases := []struct {
		flags riskFlags
		lists uint16
		score int
		why   []string
	}{
		{flagAttacker, 3, 60, []string{"attacker"}},
		{flagAttacker, 4, 60, []string{"attacker"}},
		{flagAttacker, 5, 70, []string{"attacker"}},
		{flagAttacker, 9, 70, []string{"attacker"}},
		{flagAttacker | flagTor | flagTorExit, 5, 75, []string{"attacker", "tor"}},
		{flagAttacker | flagTor | flagTorExit, 4, 75, []string{"tor", "attacker"}},
	}
	for _, c := range cases {
		score, _, why := riskScore(c.flags, 0, c.lists, 0)
		if score != c.score || !reflect.DeepEqual(why, c.why) {
			t.Errorf("flags %b lists %d: got %d %v, want %d %v", c.flags, c.lists, score, why, c.score, c.why)
		}
	}
}

func TestRiskScoreCap(t *testing.T) {
	// Not reachable with today's reasons: the formula caps at 100.
	if got := min(weightBotnet+furtherReason*3, riskScoreLimit); got != 100 {
		t.Errorf("cap = %d", got)
	}
}

func writeRiskCSV(t *testing.T, dir, name string, lines []string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	if _, err := gz.Write([]byte(strings.Join(lines, "\n") + "\n")); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

type riskResult struct {
	Hosting bool     `maxminddb:"hosting"`
	Tor     bool     `maxminddb:"tor"`
	TorExit bool     `maxminddb:"tor_exit"`
	Relay   bool     `maxminddb:"relay"`
	Score   uint16   `maxminddb:"risk_score"`
	Level   string   `maxminddb:"risk_level"`
	Reasons []string `maxminddb:"risk_reasons"`
}

// lookupRisk returns the record and whether the address has one.
func lookupRisk(t *testing.T, r *maxminddb.Reader, ip string) (riskResult, bool) {
	t.Helper()
	res := r.Lookup(netip.MustParseAddr(ip))
	if !res.Found() {
		return riskResult{}, false
	}
	var rec riskResult
	if err := res.Decode(&rec); err != nil {
		t.Fatal(err)
	}
	return rec, true
}

var riskLines = []string{
	"prefix,kind,value",
	"8.8.0.0/16,network,hosting",
	"8.8.8.0/24,network,",
	"8.8.8.8/32,tor,exit",
	"8.8.9.9/32,tor,exit",
	"1.1.1.1/32,tor,",
	"1.1.0.0/16,relay,",
	"9.9.0.0/16,network,hosting",
	"9.9.5.0/24,relay,",
	"2606:4700::/32,network,hosting",
	"2606:4700:10::5/128,tor,exit",
}

func TestBuildRisk(t *testing.T) {
	dir := t.TempDir()
	in := writeRiskCSV(t, dir, "in.csv.gz", riskLines)
	out := filepath.Join(dir, "risk.mmdb")
	stats, err := buildRisk(in, out)
	if err != nil {
		t.Fatal(err)
	}
	if stats.unannounced < 100 || stats.unannounced > 400 {
		t.Errorf("unannounced blocks = %d", stats.unannounced)
	}
	want := riskStats{rows: 10, hosting: 3, tor: 4, exits: 3, relay: 2, unannounced: stats.unannounced}
	if stats != want {
		t.Errorf("stats = %+v, want %+v", stats, want)
	}
	r, err := maxminddb.Open(out)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if r.Metadata.DatabaseType != "OpenIPData-Risk" {
		t.Errorf("database type %q", r.Metadata.DatabaseType)
	}

	// Hosting prefix; a sibling of the cleared /24 keeps it.
	if rec, ok := lookupRisk(t, r, "8.8.4.4"); !ok || !rec.Hosting || rec.Score != 25 || rec.Level != "low" || !reflect.DeepEqual(rec.Reasons, []string{"hosting"}) || rec.Tor {
		t.Errorf("8.8.4.4: %+v %v", rec, ok)
	}
	// Non-hosting prefix nested in hosting: no record.
	if _, ok := lookupRisk(t, r, "8.8.8.100"); ok {
		t.Error("8.8.8.100 has a record")
	}
	// Tor exit inside the cleared /24: only tor.
	if rec, _ := lookupRisk(t, r, "8.8.8.8"); !rec.TorExit || rec.Hosting || rec.Score != 70 {
		t.Errorf("8.8.8.8: %+v", rec)
	}
	// Tor exit inside hosting.
	rec, ok := lookupRisk(t, r, "8.8.9.9")
	if !ok || rec.Score != 75 || !rec.Tor || !rec.TorExit || !rec.Hosting || rec.Level != "high" || !reflect.DeepEqual(rec.Reasons, []string{"tor", "hosting"}) {
		t.Errorf("8.8.9.9: %+v %v", rec, ok)
	}
	// Non-exit tor outside hosting, with a relay prefix around it.
	rec, _ = lookupRisk(t, r, "1.1.1.1")
	if rec.Score != 50 {
		t.Errorf("1.1.1.1 score %d", rec.Score)
	}
	if rec.TorExit || !rec.Tor || !rec.Relay || !reflect.DeepEqual(rec.Reasons, []string{"tor", "unannounced", "relay"}) {
		t.Errorf("1.1.1.1: %+v", rec)
	}
	// Relay overlapping hosting.
	if rec, _ := lookupRisk(t, r, "9.9.5.7"); !rec.Relay || !rec.Hosting || rec.Score != 30 {
		t.Errorf("9.9.5.7: %+v", rec)
	}
	if rec, _ := lookupRisk(t, r, "9.9.6.7"); rec.Relay || !rec.Hosting {
		t.Errorf("9.9.6.7: %+v", rec)
	}
	// IPv6.
	if rec, _ := lookupRisk(t, r, "2606:4700:10::5"); !rec.TorExit || !rec.Hosting || rec.Score != 75 {
		t.Errorf("v6 exit: %+v", rec)
	}
	if rec, _ := lookupRisk(t, r, "2606:4700:20::1"); !rec.Hosting || rec.Score != 25 {
		t.Errorf("v6 hosting: %+v", rec)
	}
	// No flag, no record.
	for _, ip := range []string{"10.1.1.1", "100.64.0.1", "2001:db8::1"} {
		if _, ok := lookupRisk(t, r, ip); ok {
			t.Errorf("%s has a record", ip)
		}
	}
	// Public space no row covers is unannounced.
	for _, ip := range []string{"7.7.7.7", "2a00::1"} {
		if rec, ok := lookupRisk(t, r, ip); !ok || rec.Score != 20 || rec.Level != "low" || !reflect.DeepEqual(rec.Reasons, []string{"unannounced"}) {
			t.Errorf("%s: %+v %v", ip, rec, ok)
		}
	}
	// A key that is not true is not written.
	var raw map[string]any
	if err := r.Lookup(netip.MustParseAddr("1.1.1.1")).Decode(&raw); err != nil {
		t.Fatal(err)
	}
	if _, has := raw["tor_exit"]; has {
		t.Error("tor_exit key written for a non-exit")
	}
	if _, has := raw["hosting"]; has {
		t.Error("hosting key written for a non-hosting address")
	}
}

func TestBuildRiskSkipsBadRows(t *testing.T) {
	dir := t.TempDir()
	in := writeRiskCSV(t, dir, "in.csv.gz", []string{
		"Prefix,Kind,Value",
		"8.8.0.0/16,network,hosting", // valid
		"8.8.0.0/16,network",         // wrong column count
		"not-a-prefix,network,hosting",
		"8.8.0.1/16,network,hosting", // host bits set
		"::ffff:8.8.0.0/112,network,hosting",
		"7.0.0.0/7,network,hosting",  // too broad
		"8.8.8.8/33,network,hosting", // does not parse
		"2606:4700::/15,network,hosting",
		"8.8.8.0/24,tor,exit",        // tor needs a single address
		"8.8.8.8/32,tor,bridge",      // unknown value
		"8.8.8.8/32,network,vpn",     // unknown value
		"8.0.0.0/8,relay,",           // too broad for relay
		"10.0.0.0/8,network,hosting", // private
		"127.0.0.1/32,tor,",
		"169.254.0.0/16,network,hosting",
		"224.0.0.0/8,network,hosting",
		"0.0.0.0/8,network,hosting",
		"100.64.0.0/10,network,hosting",
		"192.0.2.0/24,network,hosting",
		"198.51.100.0/24,network,hosting",
		"203.0.113.0/24,network,hosting",
		"2001:db8::/32,network,hosting",
		"fe80::/16,network,hosting",
		"::1/128,tor,",
		"8.8.8.0/24,botnet,x", // botnet needs a single address
		"8.8.8.8/32,,",
	})
	out := filepath.Join(dir, "risk.mmdb")
	defer func(v float64) { riskMaxBadShare = v }(riskMaxBadShare)
	riskMaxBadShare = 1 // this file is bad on purpose
	stats, err := buildRisk(in, out)
	if err != nil {
		t.Fatal(err)
	}
	if stats.rows != 1 || stats.skipped != 25 {
		t.Errorf("rows %d skipped %d, want 1 and 25", stats.rows, stats.skipped)
	}
}

func TestBuildRiskOrderDoesNotMatter(t *testing.T) {
	dir := t.TempDir()
	build := func(name string, lines []string) *maxminddb.Reader {
		out := filepath.Join(dir, name+".mmdb")
		if _, err := buildRisk(writeRiskCSV(t, dir, name+".csv.gz", lines), out); err != nil {
			t.Fatal(err)
		}
		r, err := maxminddb.Open(out)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { r.Close() })
		return r
	}
	shuffled := []string{riskLines[0]}
	for i := len(riskLines) - 1; i >= 1; i-- {
		shuffled = append(shuffled, riskLines[i])
	}
	a, b := build("a", riskLines), build("b", shuffled)
	for _, ip := range []string{"8.8.4.4", "8.8.8.100", "8.8.8.8", "8.8.9.9", "1.1.1.1", "1.1.2.2", "9.9.5.7", "9.9.6.7", "2606:4700:10::5", "2606:4700:20::1", "7.7.7.7"} {
		ra, oka := lookupRisk(t, a, ip)
		rb, okb := lookupRisk(t, b, ip)
		if oka != okb || !reflect.DeepEqual(ra, rb) {
			t.Errorf("%s: %+v %v vs %+v %v", ip, ra, oka, rb, okb)
		}
	}
}

func TestBuildRiskNoValidRowKeepsOutput(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "risk.mmdb")
	if err := os.WriteFile(out, []byte("previous database"), 0o644); err != nil {
		t.Fatal(err)
	}
	in := writeRiskCSV(t, dir, "in.csv.gz", []string{"prefix,kind,value", "10.0.0.0/8,network,hosting", "junk,tor,"})
	if _, err := buildRisk(in, out); err == nil {
		t.Fatal("no error for an input with no valid row")
	}
	if got, _ := os.ReadFile(out); string(got) != "previous database" {
		t.Errorf("output changed: %q", got)
	}
	bad := writeRiskCSV(t, dir, "bad.csv.gz", []string{"prefix,kind", "8.8.8.0/24,network"})
	if _, err := buildRisk(bad, out); err == nil {
		t.Fatal("no error for a missing column")
	}
}

type botnetResult struct {
	Botnet  bool     `maxminddb:"botnet"`
	Family  string   `maxminddb:"botnet_family"`
	Score   uint16   `maxminddb:"risk_score"`
	Level   string   `maxminddb:"risk_level"`
	Reasons []string `maxminddb:"risk_reasons"`
}

func buildBotnet(t *testing.T, lines []string) (*maxminddb.Reader, riskStats) {
	t.Helper()
	defer func(v float64) { riskMaxBadShare = v }(riskMaxBadShare)
	riskMaxBadShare = 1 // some of these files hold bad rows on purpose
	dir := t.TempDir()
	out := filepath.Join(dir, "risk.mmdb")
	stats, err := buildRisk(writeRiskCSV(t, dir, "in.csv.gz", append([]string{"prefix,kind,value"}, lines...)), out)
	if err != nil {
		t.Fatal(err)
	}
	r, err := maxminddb.Open(out)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	return r, stats
}

func lookupRaw(t *testing.T, r *maxminddb.Reader, ip string) map[string]any {
	t.Helper()
	var raw map[string]any
	if err := r.Lookup(netip.MustParseAddr(ip)).Decode(&raw); err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestBotnet(t *testing.T) {
	r, stats := buildBotnet(t, []string{
		"8.8.4.4/32,botnet,Mirai",
		"8.8.0.0/16,network,hosting",
		"8.8.5.5/32,botnet,Emotet",
		"1.1.1.1/32,botnet,",
		"1.1.1.2/32,botnet,bad<family>",
		"1.1.1.3/32,botnet,  Qakbot (v2)  ",
		"1.1.1.0/24,botnet,Wide",
	})
	if stats.rows != 6 || stats.botnet != 5 || stats.skipped != 1 {
		t.Errorf("stats %+v", stats)
	}
	// Botnet inside hosting: the cap holds.
	var rec botnetResult
	if err := r.Lookup(netip.MustParseAddr("8.8.4.4")).Decode(&rec); err != nil {
		t.Fatal(err)
	}
	if !rec.Botnet || rec.Family != "Mirai" || rec.Score != 100 || rec.Level != "high" || !reflect.DeepEqual(rec.Reasons, []string{"botnet", "hosting"}) {
		t.Errorf("8.8.4.4: %+v", rec)
	}
	// Hosting alone keeps no botnet key.
	if raw := lookupRaw(t, r, "8.8.9.9"); raw["botnet"] != nil || raw["botnet_family"] != nil {
		t.Errorf("8.8.9.9: %v", raw)
	}
	// Empty and bad family: used, no family key.
	for _, ip := range []string{"1.1.1.1", "1.1.1.2"} {
		raw := lookupRaw(t, r, ip)
		if _, has := raw["botnet_family"]; has || raw["botnet"] != true || raw["risk_score"] != uint64(100) && raw["risk_score"] != uint16(100) {
			t.Errorf("%s: %v", ip, raw)
		}
	}
	// Family is trimmed, case kept.
	if raw := lookupRaw(t, r, "1.1.1.3"); raw["botnet_family"] != "Qakbot (v2)" {
		t.Errorf("1.1.1.3: %v", raw)
	}
	if raw := lookupRaw(t, r, "1.1.1.9"); raw["botnet"] != nil {
		t.Error("wide botnet row was applied")
	}
}

func TestBotnetAlone(t *testing.T) {
	r, _ := buildBotnet(t, []string{"8.8.4.4/32,botnet,Mirai", "2606:4700::1/128,botnet,Mirai"})
	for _, ip := range []string{"8.8.4.4", "2606:4700::1"} {
		var rec botnetResult
		if err := r.Lookup(netip.MustParseAddr(ip)).Decode(&rec); err != nil {
			t.Fatal(err)
		}
		if !rec.Botnet || rec.Family != "Mirai" || rec.Score != 100 || rec.Level != "high" || !reflect.DeepEqual(rec.Reasons, []string{"botnet"}) {
			t.Errorf("%s: %+v", ip, rec)
		}
	}
}

func TestBotnetSmallestFamilyWins(t *testing.T) {
	lines := []string{"8.8.4.4/32,botnet,Mirai", "8.8.4.4/32,botnet,Emotet", "8.8.4.4/32,botnet,", "8.8.4.4/32,tor,exit"}
	rev := []string{lines[3], lines[2], lines[1], lines[0]}
	a, _ := buildBotnet(t, lines)
	b, _ := buildBotnet(t, rev)
	ra, rb := lookupRaw(t, a, "8.8.4.4"), lookupRaw(t, b, "8.8.4.4")
	if !reflect.DeepEqual(ra, rb) || ra["botnet_family"] != "Emotet" || ra["tor_exit"] != true {
		t.Errorf("%v vs %v", ra, rb)
	}
}

func TestRiskSummaryLine(t *testing.T) {
	got := riskSummary("out.mmdb", riskStats{rows: 9, hosting: 1, tor: 2, exits: 3, vpn: 10, relay: 4, botnet: 5, attacker: 11, abuse: 6, connection: 7, cloud: 9, bot: 12, scanner: 13, unannounced: 8, skipped: 6})
	want := "wrote out.mmdb (9 rows, 1 hosting prefixes, 2 tor addresses, 3 exits, 10 vpn prefixes, 4 relay prefixes, 5 botnet addresses, 11 attacker addresses, 6 abuse addresses, 7 connection prefixes, 9 cloud prefixes, 12 bot prefixes, 13 scanner prefixes, 8 unannounced seed blocks, 6 skipped)"
	if got != want {
		t.Errorf("got %q", got)
	}
}

// TestRiskNonPublicList pins the copy of hatchet/ipdata's list: the address just inside and
// just outside each edge that tripped the first version (192.0.1.0/24 is real address space).
func TestRiskNonPublicList(t *testing.T) {
	for text, want := range map[string]bool{
		"192.0.0.0/24":    false,
		"192.0.1.0/24":    true,
		"192.0.2.0/24":    false,
		"192.0.3.0/24":    true,
		"100.63.255.0/24": true,
		"100.64.0.0/24":   false,
		"100.128.0.0/24":  true,
		"198.17.0.0/24":   true,
		"198.18.0.0/24":   false,
		"198.20.0.0/24":   true,
		"8.8.8.0/24":      true,
		"2001::/32":       false,
		"2001:200::/32":   true,
		"2002::/16":       false,
		"2606:4700::/32":  true,
		"fc00::/7":        false,
		"100.0.0.0/8":     false, // holds 100.64.0.0/10
		"172.0.0.0/8":     false, // holds 172.16.0.0/12
		"100.0.0.0/16":    true,
		"2001::/16":       false, // holds 2001::/23
		"2000::/2":        false,
	} {
		if got := publicPrefix(netip.MustParsePrefix(text)); got != want {
			t.Errorf("publicPrefix(%s) = %v, want %v", text, got, want)
		}
	}
}

// TestWriteSiteRiskFixture writes site/testdata/lookup-risk.mmdb. It does nothing unless
// RISK_FIXTURE names the output path (see site/README.md). Documentation addresses are not
// public, so the check is switched off for it.
func TestWriteSiteRiskFixture(t *testing.T) {
	out := os.Getenv("RISK_FIXTURE")
	if out == "" {
		t.Skip("RISK_FIXTURE not set")
	}
	old := riskPublic
	riskPublic = func(netip.Prefix) bool { return true }
	defer func() { riskPublic = old }()
	dir := t.TempDir()
	in := writeRiskCSV(t, dir, "in.csv.gz", []string{
		"#network-types isp=64501", // AS64501 of the site's ASN fixture has the category business
		"prefix,kind,value",
		"203.0.113.0/24,network,hosting",
		"203.0.113.9/32,tor,exit",
		"203.0.113.10/32,botnet,Cobalt Strike",
		"203.0.113.12/32,tor,",
		"203.0.113.16/29,relay,",
		"203.0.113.128/25,network,",
		"203.0.113.128/25,connection,residential",
		"203.0.113.32/32,tor,",
		"203.0.113.32/32,connection,mobile",
		"203.0.113.64/26,network,",
		"203.0.113.64/26,connection,mobile",
		"203.0.113.70/32,tor,",
		"198.51.100.64/27,network,",
		"198.51.100.64/27,cloud,aws/eu-west-1",
		"198.51.100.96/27,cloud,cloudflare",
		"198.51.100.160/27,network,",
		"198.51.100.161/32,vpn,mullvad",
		"198.51.100.176/28,vpn,",
		"198.51.100.240/28,network,",
		"198.51.100.241/32,attacker,5",
		"198.51.100.128/28,network,",
		"198.51.100.128/28,bot,googlebot",
		"198.51.100.144/28,network,",
		"198.51.100.144/28,bot,chatgpt-user",
		"198.51.100.0/27,network,",
		"198.51.100.20/32,spam,3 2026-12-01",
		"198.51.100.208/28,network,hosting",
		"198.51.100.209/32,spam,12 2026-12-02",
		"198.18.7.0/24,network,",
		"198.18.7.1/32,attacker,5",
		"198.18.7.2/32,attacker,5",
		"198.18.7.3/32,attacker,5",
		"198.18.7.4/32,attacker,5",
		"198.18.7.5/32,attacker,5",
		"198.18.10.0/24,network,",
		"198.18.10.1/32,proxy,",
	})
	abs, err := filepath.Abs(out)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := buildRisk(in, abs); err != nil {
		t.Fatal(err)
	}
}

func TestConnection(t *testing.T) {
	r, stats := buildBotnet(t, []string{
		"8.8.8.0/24,network,hosting",
		"8.8.8.0/24,connection,mobile",
		"1.1.1.0/24,connection,residential",
		"9.9.9.0/24,connection,business",
		"9.9.9.9/32,tor,exit",
		"4.4.4.0/24,connection,education",
		"4.4.4.0/24,connection,Fancy",
		"4.4.5.0/24,connection,",
		"4.4.6.0/24,connection,mobile",
		"4.4.6.0/24,network,",
		"4.4.7.0/32,connection,mobile",
	})
	if stats.connectionOnHosting != 1 {
		t.Errorf("on hosting %d", stats.connectionOnHosting)
	}
	if stats.connection != 6 || stats.skipped != 2 {
		t.Errorf("stats %+v", stats)
	}
	// connection only: no score keys
	raw := lookupRaw(t, r, "1.1.1.7")
	if raw["connection"] != "residential" || raw["unannounced"] != true || raw["risk_score"] == nil {
		t.Errorf("connection and unannounced: %v", raw)
	}
	// hosting wins: a residential /24 inside a hosting prefix gets no connection
	raw = lookupRaw(t, r, "8.8.8.8")
	if raw["connection"] != nil || raw["hosting"] != true || raw["risk_score"] == nil {
		t.Errorf("hosting: %v", raw)
	}
	// connection then tor merge keeps both
	raw = lookupRaw(t, r, "9.9.9.9")
	if raw["connection"] != "business" || raw["tor_exit"] != true || raw["risk_score"] == nil {
		t.Errorf("tor: %v", raw)
	}
	if raw = lookupRaw(t, r, "9.9.9.10"); raw["connection"] != "business" || raw["tor"] != nil {
		t.Errorf("neighbour: %v", raw)
	}
	if raw = lookupRaw(t, r, "4.4.4.4"); raw["connection"] != "education" {
		t.Errorf("education: %v", raw)
	}
	// a non-hosting network row comes first and clears nothing of the connection row
	if raw = lookupRaw(t, r, "4.4.6.6"); raw["connection"] != "mobile" {
		t.Errorf("after network: %v", raw)
	}
	if raw = lookupRaw(t, r, "4.4.5.5"); raw["connection"] != nil || raw["unannounced"] != true {
		t.Errorf("empty value: %v", raw)
	}
}

// TestConnectionDeterministic guards the sort in buildRisk: the input order never matters, because
// the rows are sorted before they are inserted.
func TestConnectionDeterministic(t *testing.T) {
	lines := []string{"1.1.1.0/24,connection,residential", "2.2.2.0/24,connection,mobile", "2.2.2.2/32,tor,exit", "3.3.3.0/24,network,hosting", "3.3.3.0/25,connection,business"}
	rev := []string{lines[4], lines[3], lines[2], lines[1], lines[0]}
	a, _ := buildBotnet(t, lines)
	b, _ := buildBotnet(t, rev)
	for _, ip := range []string{"1.1.1.1", "2.2.2.1", "2.2.2.2", "3.3.3.1", "3.3.3.200", "4.4.4.4"} {
		if x, y := lookupRaw(t, a, ip), lookupRaw(t, b, ip); !reflect.DeepEqual(x, y) {
			t.Errorf("%s: %v vs %v", ip, x, y)
		}
	}
	if raw := lookupRaw(t, a, "3.3.3.1"); raw["connection"] != nil || raw["hosting"] != true {
		t.Errorf("3.3.3.1: %v", raw)
	}
}

func TestRiskInputCaps(t *testing.T) {
	good := func(n int) []string {
		l := []string{"prefix,kind,value"}
		for i := 0; i < n; i++ {
			l = append(l, fmt.Sprintf("8.8.%d.0/24,network,hosting", i))
		}
		return l
	}
	build := func(lines []string) error {
		dir := t.TempDir()
		_, err := buildRisk(writeRiskCSV(t, dir, "in.csv.gz", lines), filepath.Join(dir, "r.mmdb"))
		return err
	}
	// 2 bad of 20 rows is 10%: allowed; 3 bad is over
	if err := build(append(good(18), "bad,network,hosting", "bad2,network,hosting")); err != nil {
		t.Errorf("10%% bad: %v", err)
	}
	if err := build(append(good(17), "bad,network,hosting", "bad2,network,hosting", "bad3,network,hosting")); err == nil {
		t.Error("15% bad: no error")
	}
	// a quoted field that swallows many lines counts as all of them
	swallow := append(good(8), "\"8.8.99.0/24,network,hosting")
	swallow = append(swallow, good(3)[1:]...)
	if err := build(swallow); err == nil {
		t.Error("swallowed lines: no error")
	}
	defer func(r int, b int64) { riskMaxRows, riskMaxBytes = r, b }(riskMaxRows, riskMaxBytes)
	riskMaxRows = 5
	if err := build(good(6)); err == nil || !strings.Contains(err.Error(), "too many rows") {
		t.Errorf("row cap: %v", err)
	}
	riskMaxRows = 100
	riskMaxBytes = 50
	if err := build(good(6)); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Errorf("byte cap: %v", err)
	}
}

func TestUnannounced(t *testing.T) {
	r, stats := buildBotnet(t, []string{
		"8.0.0.0/8,network,",
		"9.0.0.0/8,network,hosting",
		"9.1.0.0/16,network,",
		"6.6.6.6/32,tor,",
		"6.6.7.0/24,relay,",
	})
	if stats.unannounced < 100 {
		t.Errorf("unannounced %d", stats.unannounced)
	}
	// no network row covers it
	if rec, ok := lookupRisk(t, r, "7.7.7.7"); !ok || rec.Score != 20 || rec.Level != "low" || !reflect.DeepEqual(rec.Reasons, []string{"unannounced"}) {
		t.Errorf("7.7.7.7: %+v %v", rec, ok)
	}
	// an empty-value network row has no record
	if _, ok := lookupRisk(t, r, "8.8.8.8"); ok {
		t.Error("announced non-hosting address has a record")
	}
	if _, ok := lookupRisk(t, r, "9.1.2.3"); ok {
		t.Error("cleared part of a hosting prefix has a record")
	}
	// hosting replaces unannounced
	if rec, _ := lookupRisk(t, r, "9.2.2.2"); !rec.Hosting || rec.Score != 25 || !reflect.DeepEqual(rec.Reasons, []string{"hosting"}) {
		t.Errorf("9.2.2.2: %+v", rec)
	}
	// a Tor relay in unannounced space has both reasons: 40 + 5
	if rec, _ := lookupRisk(t, r, "6.6.6.6"); !rec.Tor || rec.Score != 45 || rec.Level != "medium" || !reflect.DeepEqual(rec.Reasons, []string{"tor", "unannounced"}) {
		t.Errorf("6.6.6.6: %+v", rec)
	}
	if rec, _ := lookupRisk(t, r, "6.6.7.1"); !rec.Relay || rec.Score != 25 {
		t.Errorf("6.6.7.1: %+v", rec)
	}
	// reserved space never gets it
	for _, ip := range []string{"10.0.0.1", "100.64.1.1", "127.0.0.1", "224.0.0.1", "2001:db8::1", "fe80::1", "2002::1"} {
		if _, ok := lookupRisk(t, r, ip); ok {
			t.Errorf("%s has a record", ip)
		}
	}
	if rec, ok := lookupRisk(t, r, "2a00::1"); !ok || !reflect.DeepEqual(rec.Reasons, []string{"unannounced"}) {
		t.Errorf("2a00::1: %+v %v", rec, ok)
	}
	// connection merged into an unannounced part keeps both
	r2, _ := buildBotnet(t, []string{"8.0.0.0/8,network,", "5.5.5.0/24,connection,mobile"})
	if raw := lookupRaw(t, r2, "5.5.5.5"); raw["connection"] != "mobile" || raw["unannounced"] != true {
		t.Errorf("5.5.5.5: %v", raw)
	}
}

func TestUnannouncedNeedsNetworkRows(t *testing.T) {
	r, stats := buildBotnet(t, []string{"7.7.7.7/32,tor,", "5.5.5.0/24,connection,mobile"})
	if stats.unannounced != 0 {
		t.Errorf("unannounced %d", stats.unannounced)
	}
	if rec, _ := lookupRisk(t, r, "7.7.7.7"); !rec.Tor || !reflect.DeepEqual(rec.Reasons, []string{"tor"}) {
		t.Errorf("7.7.7.7: %+v", rec)
	}
	if raw := lookupRaw(t, r, "7.7.7.8"); len(raw) != 0 {
		t.Errorf("7.7.7.8: %v", raw)
	}
}

func TestUnannouncedBlocksAndDeterminism(t *testing.T) {
	v4 := publicBlocks(netip.MustParsePrefix("0.0.0.0/0"))
	v6 := publicBlocks(globalV6)
	for _, p := range append(append([]netip.Prefix{}, v4...), v6...) {
		if !publicPrefix(p) && p.Addr().Is4() {
			t.Errorf("%s is not public", p)
		}
		for _, n := range riskNonPublic {
			if n.Overlaps(p) {
				t.Errorf("%s overlaps %s", p, n)
			}
		}
	}
	if len(v4) == 0 || len(v6) == 0 || len(v4)+len(v6) > 400 {
		t.Errorf("blocks: %d v4, %d v6", len(v4), len(v6))
	}
	lines := []string{"8.0.0.0/8,network,", "9.0.0.0/8,network,hosting", "6.6.6.6/32,tor,exit", "2606:4700::/32,network,hosting", "3.3.3.0/24,connection,business"}
	rev := []string{lines[4], lines[3], lines[2], lines[1], lines[0]}
	a, _ := buildBotnet(t, lines)
	b, _ := buildBotnet(t, rev)
	for _, ip := range []string{"7.7.7.7", "8.8.8.8", "9.9.9.9", "6.6.6.6", "3.3.3.3", "2606:4700::1", "2a00::1", "10.0.0.1"} {
		if x, y := lookupRaw(t, a, ip), lookupRaw(t, b, ip); !reflect.DeepEqual(x, y) {
			t.Errorf("%s: %v vs %v", ip, x, y)
		}
	}
}

func TestCloud(t *testing.T) {
	r, stats := buildBotnet(t, []string{
		"8.0.0.0/8,network,",
		"20.0.0.0/8,network,", "21.0.0.0/8,network,",
		"20.0.0.0/8,cloud,aws/us-east-1",
		"20.1.0.0/16,cloud,azure/westeurope",
		"20.1.2.0/24,cloud,google",
		"20.2.0.0/16,cloud,azure",
		"20.2.0.0/16,cloud,aws",
		"20.3.0.0/16,cloud,oracle/Bad Region",
		"20.4.0.0/16,cloud,nosuch",
		"20.5.0.0/16,cloud,aws/" + strings.Repeat("a", 49),
		"20.6.0.0/6,cloud,aws",
		"10.0.0.0/16,cloud,aws",
		"20.1.1.1/32,tor,",
		"20.7.0.0/16,connection,mobile",
		"20.7.0.0/16,cloud,fastly",
		"21.0.0.0/16,network,hosting",
		"21.0.0.0/16,cloud,cloudflare",
	})
	if stats.cloud != 7 || stats.skipped != 5 {
		t.Errorf("stats %+v", stats)
	}
	chk := func(ip, prov, region string) map[string]any {
		t.Helper()
		raw := lookupRaw(t, r, ip)
		p, _ := raw["cloud_provider"].(string)
		g, _ := raw["cloud_region"].(string)
		if p != prov || g != region {
			t.Errorf("%s: %v", ip, raw)
		}
		return raw
	}
	// cloud only: no score keys
	raw := chk("20.200.0.1", "aws", "us-east-1")
	if raw["risk_score"] != nil || raw["risk_level"] != nil || raw["risk_reasons"] != nil || raw["unannounced"] != nil {
		t.Errorf("cloud only: %v", raw)
	}
	// the most specific prefix wins
	chk("20.1.9.9", "azure", "westeurope")
	chk("20.1.2.9", "google", "")
	// the same prefix from two providers: the first in the list
	chk("20.2.0.1", "aws", "")
	// a bad row is skipped
	chk("20.3.0.1", "aws", "us-east-1")
	chk("20.4.0.1", "aws", "us-east-1")
	// flags and connection are kept
	raw = chk("20.1.1.1", "azure", "westeurope")
	if raw["tor"] != true || raw["risk_score"] == nil {
		t.Errorf("tor merge: %v", raw)
	}
	raw = chk("20.7.0.1", "fastly", "")
	if raw["connection"] != "mobile" {
		t.Errorf("connection: %v", raw)
	}
	// a cloud range over hosting keeps hosting and has the score
	raw = chk("21.0.0.5", "cloudflare", "")
	if raw["hosting"] != true || raw["risk_score"] == nil {
		t.Errorf("hosting: %v", raw)
	}
	// reserved space has none
	if raw := lookupRaw(t, r, "10.0.0.1"); len(raw) != 0 {
		t.Errorf("10.0.0.1: %v", raw)
	}
}

func TestCloudDeterministic(t *testing.T) {
	lines := []string{"8.0.0.0/8,network,", "20.0.0.0/8,network,", "21.0.0.0/8,network,", "20.0.0.0/8,cloud,aws/us-east-1", "20.1.0.0/16,cloud,azure/westeurope", "20.1.0.0/16,cloud,google/global", "20.1.0.0/16,cloud,oracle", "20.1.5.5/32,tor,exit", "2600:1f00::/24,cloud,aws/us-east-1", "20.9.0.0/16,connection,business"}
	rev := slices.Clone(lines)
	slices.Reverse(rev)
	a, _ := buildBotnet(t, lines)
	b, _ := buildBotnet(t, rev)
	for _, ip := range []string{"20.1.0.1", "20.1.5.5", "20.5.5.5", "2600:1f00::1", "20.9.0.1", "7.7.7.7"} {
		if x, y := lookupRaw(t, a, ip), lookupRaw(t, b, ip); !reflect.DeepEqual(x, y) {
			t.Errorf("%s: %v vs %v", ip, x, y)
		}
	}
	if raw := lookupRaw(t, a, "20.1.0.1"); raw["cloud_provider"] != "google" {
		t.Errorf("20.1.0.1: %v", raw)
	}
}

func TestCloudProviderOrder(t *testing.T) {
	if strings.Join(cloudProviderOrder, " ") != "aws google azure oracle cloudflare fastly linode digitalocean vultr huawei hostinger" {
		t.Errorf("order %v", cloudProviderOrder)
	}
}

type abuseResult struct {
	Abuse bool     `maxminddb:"abuse"`
	Hits  uint32   `maxminddb:"abuse_hits"`
	Last  string   `maxminddb:"abuse_last_seen"`
	Score int      `maxminddb:"risk_score"`
	Level string   `maxminddb:"risk_level"`
	Why   []string `maxminddb:"risk_reasons"`
}

func TestRiskAbuse(t *testing.T) {
	r, stats := buildBotnet(t, []string{
		"8.8.4.4/32,abuse,5 2026-11-20",
		"8.8.4.5/32,abuse,3 2026-11-21",
		"8.8.4.5/32,abuse,7 2026-11-19",
		"2606:4700::1/128,abuse,2 2026-11-22",
		"8.8.4.6/32,tor,exit",
		"8.8.4.6/32,abuse,4 2026-11-22",
		"8.8.4.7/32,abuse,0 2026-11-22",
		"8.8.4.8/32,abuse,5 2026-13-45",
		"8.8.4.9/32,abuse,5",
		"8.8.4.10/32,abuse,x 2026-11-22",
		"8.8.4.11/32,abuse,4294967295 2026-11-22",
		"8.8.4.0/24,abuse,5 2026-11-22",
		"2606:4700:1:2::/64,abuse,4 2026-11-20",
		"2606:4700:1:2::9/128,abuse,2 2026-11-25",
		"2606:4700:1:2::/48,abuse,4 2026-11-20",
		"2606:4700:1::/48,abuse,4 2026-11-20",
		"fd00:1:2:3::/64,abuse,4 2026-11-20",
	})
	if stats.abuse != 7 || stats.skipped != 9 {
		t.Fatalf("stats %+v", stats)
	}
	var rec abuseResult
	if err := r.Lookup(netip.MustParseAddr("8.8.4.4")).Decode(&rec); err != nil {
		t.Fatal(err)
	}
	if !rec.Abuse || rec.Hits != 5 || rec.Last != "2026-11-20" || rec.Score != 80 || rec.Level != "high" || !reflect.DeepEqual(rec.Why, []string{"abuse"}) {
		t.Errorf("abuse record: %+v", rec)
	}
	// two rows for one address: the higher hits and the later date
	if raw := lookupRaw(t, r, "8.8.4.5"); raw["abuse_hits"] != uint64(7) && raw["abuse_hits"] != uint32(7) || raw["abuse_last_seen"] != "2026-11-21" {
		t.Errorf("merged abuse: %v", raw)
	}
	// with a Tor exit: 80 + 5
	var both abuseResult
	if err := r.Lookup(netip.MustParseAddr("8.8.4.6")).Decode(&both); err != nil {
		t.Fatal(err)
	}
	if both.Score != 85 || !reflect.DeepEqual(both.Why, []string{"abuse", "tor"}) && !reflect.DeepEqual(both.Why, []string{"tor", "abuse"}) {
		t.Errorf("abuse + tor: %+v", both)
	}
	for _, ip := range []string{"8.8.4.7", "8.8.4.8", "8.8.4.9", "8.8.4.10", "8.8.4.12"} {
		if raw := lookupRaw(t, r, ip); raw["abuse"] != nil {
			t.Errorf("%s was flagged", ip)
		}
	}
	if raw := lookupRaw(t, r, "8.8.4.11"); raw["abuse_hits"] != nil {
		t.Error("4294967295 hits is over 4e9 and must be skipped")
	}
	// a /64 row and an address row inside it: the higher hits and the later date for the address
	if raw := lookupRaw(t, r, "2606:4700:1:2::9"); raw["abuse_hits"] != uint64(4) && raw["abuse_hits"] != uint32(4) || raw["abuse_last_seen"] != "2026-11-25" {
		t.Errorf("v6 merge: %v", raw)
	}
	if raw := lookupRaw(t, r, "2606:4700:1:2::8"); raw["abuse_last_seen"] != "2026-11-20" {
		t.Errorf("v6 /64: %v", raw)
	}
	if raw := lookupRaw(t, r, "2606:4700:1:3::1"); raw["abuse"] != nil {
		t.Errorf("outside the /64: %v", raw)
	}
	if raw := lookupRaw(t, r, "2606:4700::1"); raw["abuse"] != true {
		t.Errorf("ipv6: %v", raw)
	}
}

func TestRiskAbuseHeavyOld(t *testing.T) {
	r, _ := buildBotnet(t, []string{
		"8.8.4.4/32,abuse,999 2026-10-01 old",
		"8.8.4.5/32,abuse,1000 2026-10-01 old",
		"8.8.4.6/32,abuse,1000 2026-11-25",
		"2606:4700:1:2::/64,abuse,1000 2026-10-01 old",
		"2606:4700:1:2::9/128,abuse,5 2026-10-02 old",
	})
	for ip, want := range map[string]int{"8.8.4.4": 40, "8.8.4.5": 60, "8.8.4.6": 80, "2606:4700:1:2::8": 60, "2606:4700:1:2::9": 60} {
		var rec abuseResult
		if err := r.Lookup(netip.MustParseAddr(ip)).Decode(&rec); err != nil || rec.Score != want {
			t.Errorf("%s: %+v %v, want %d", ip, rec, err, want)
		}
	}
	if s, _, _ := riskScore(flagAbuse|flagAbuseOld|flagHosting, 1000, 0, 0); s != 65 {
		t.Errorf("heavy old + hosting = %d", s)
	}
}

func TestRiskAbuseDeterministic(t *testing.T) {
	lines := []string{"8.8.4.4/32,abuse,5 2026-11-20", "8.8.4.4/32,abuse,5 2026-11-22", "8.8.4.4/32,tor,"}
	ra, rb := lookupRaw(t, func() *maxminddb.Reader { r, _ := buildBotnet(t, lines); return r }(), "8.8.4.4"),
		lookupRaw(t, func() *maxminddb.Reader { r, _ := buildBotnet(t, []string{lines[2], lines[1], lines[0]}); return r }(), "8.8.4.4")
	if !reflect.DeepEqual(ra, rb) || ra["abuse_last_seen"] != "2026-11-22" {
		t.Errorf("not deterministic: %v %v", ra, rb)
	}
}

func TestRiskSkippedMetadata(t *testing.T) {
	dir := t.TempDir()
	build := func(name string, lines ...string) (*maxminddb.Reader, error) {
		out := filepath.Join(dir, name+".mmdb")
		if _, err := buildRisk(writeRiskCSV(t, dir, name+".csv.gz", lines), out); err != nil {
			return nil, err
		}
		r, err := maxminddb.Open(out)
		if err == nil {
			t.Cleanup(func() { r.Close() })
		}
		return r, err
	}
	r, err := build("a", "#skipped tor,botnet,tor", "prefix,kind,value", "8.8.4.4/32,tor,")
	if err != nil {
		t.Fatal(err)
	}
	if r.Metadata.Description["skipped"] != "botnet,tor" || r.Metadata.Description["en"] == "" {
		t.Errorf("description %v", r.Metadata.Description)
	}
	if raw := lookupRaw(t, r, "8.8.4.4"); raw["tor"] != true {
		t.Errorf("rows after the line: %v", raw)
	}
	r2, err := build("b", "prefix,kind,value", "8.8.4.4/32,tor,")
	if err != nil {
		t.Fatal(err)
	}
	if _, has := r2.Metadata.Description["skipped"]; has {
		t.Errorf("description %v", r2.Metadata.Description)
	}
	for i, bad := range []string{"#skipped ", "#skipped Tor", "#skipped tor,", "#skipped a b", "#skipped 1"} {
		if _, err := build(fmt.Sprintf("bad%d", i), bad, "prefix,kind,value", "8.8.4.4/32,tor,"); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if l, err := parseSkipped(""); err != nil || len(l) != 0 {
		t.Errorf("empty: %v %v", l, err)
	}
}

// TestWriteSiteRiskSkippedFixture writes site/testdata/lookup-risk-skipped.mmdb (the input has the
// line "#skipped botnet,tor"). It does nothing unless RISK_FIXTURE_SKIPPED names the output path.
func TestWriteSiteRiskSkippedFixture(t *testing.T) {
	out := os.Getenv("RISK_FIXTURE_SKIPPED")
	if out == "" {
		t.Skip("RISK_FIXTURE_SKIPPED not set")
	}
	old := riskPublic
	riskPublic = func(netip.Prefix) bool { return true }
	defer func() { riskPublic = old }()
	dir := t.TempDir()
	in := writeRiskCSV(t, dir, "in.csv.gz", []string{
		"#skipped botnet,tor",
		"prefix,kind,value",
		"203.0.113.0/24,network,hosting",
		"203.0.113.16/29,relay,",
		"198.51.100.64/27,network,",
	})
	abs, err := filepath.Abs(out)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := buildRisk(in, abs); err != nil {
		t.Fatal(err)
	}
}

func TestRiskAbuseOld(t *testing.T) {
	r, stats := buildBotnet(t, []string{
		"8.8.4.4/32,abuse,5 2026-10-20 old",
		"8.8.4.5/32,abuse,9 2026-10-20 old",
		"8.8.4.5/32,abuse,2 2026-11-20 recent",
		"8.8.4.6/32,abuse,2 2026-11-20 recent",
		"8.8.4.6/32,abuse,9 2026-10-01 old",
		"8.8.4.7/32,abuse,3 2026-10-01 old",
		"8.8.4.7/32,abuse,7 2026-10-05 old",
		"8.8.4.8/32,abuse,3 2026-10-01 old",
		"8.8.4.8/32,tor,exit",
		"8.8.4.9/32,abuse,3 2026-10-01 later",
		"8.8.4.10/32,abuse,3 2026-10-01 recent",
	})
	if stats.abuse != 9 || stats.skipped != 1 {
		t.Fatalf("stats %+v", stats)
	}
	type res struct {
		Abuse bool     `maxminddb:"abuse"`
		Old   bool     `maxminddb:"abuse_old"`
		Hits  uint32   `maxminddb:"abuse_hits"`
		Last  string   `maxminddb:"abuse_last_seen"`
		Score int      `maxminddb:"risk_score"`
		Level string   `maxminddb:"risk_level"`
		Why   []string `maxminddb:"risk_reasons"`
	}
	get := func(ip string) res {
		var x res
		if err := r.Lookup(netip.MustParseAddr(ip)).Decode(&x); err != nil {
			t.Fatal(err)
		}
		return x
	}
	if x := get("8.8.4.4"); !x.Abuse || !x.Old || x.Score != 40 || x.Level != "medium" || x.Hits != 5 || !reflect.DeepEqual(x.Why, []string{"abuse"}) {
		t.Errorf("old: %+v", x)
	}
	// recent wins over old in either order, even with fewer hits and an earlier date
	for _, ip := range []string{"8.8.4.5", "8.8.4.6"} {
		if x := get(ip); x.Old || x.Score != 80 || x.Hits != 2 || x.Last != "2026-11-20" {
			t.Errorf("%s: %+v", ip, x)
		}
	}
	// two old rows: the higher hits and the later date
	if x := get("8.8.4.7"); !x.Old || x.Hits != 7 || x.Last != "2026-10-05" {
		t.Errorf("two old: %+v", x)
	}
	// old abuse (40) with a Tor exit (70): 70 + 5
	if x := get("8.8.4.8"); x.Score != 75 {
		t.Errorf("old + tor exit: %+v", x)
	}
	// no third field = recent
	if x := get("8.8.4.10"); x.Old || x.Score != 80 {
		t.Errorf("recent: %+v", x)
	}
	if raw := lookupRaw(t, r, "8.8.4.9"); raw["abuse"] != nil {
		t.Error("bad age word accepted")
	}
	if raw := lookupRaw(t, r, "8.8.4.5"); raw["abuse_old"] != nil {
		t.Errorf("recent record has abuse_old: %v", raw)
	}
}

func TestRiskVPN(t *testing.T) {
	r, stats := buildBotnet(t, []string{
		"8.8.4.4/32,vpn,mullvad",
		"8.8.4.5/32,vpn,",
		"8.8.4.6/32,vpn,Bad Slug!",
		"8.8.4.7/32,vpn,nordvpn",
		"8.8.4.7/32,vpn,",
		"8.8.4.7/32,vpn,ivpn",
		"8.9.0.0/20,vpn,pia",
		"8.8.16.0/11,vpn,",    // too broad
		"8.8.4.4/32,tor,exit", // merges with the vpn flag
		"8.8.32.0/20,network,hosting",
		"8.8.32.9/32,vpn,ovpn", // inside hosting
		"2606:4700::/32,vpn,surfshark",
		"2606::/16,vpn,",        // too broad
		"2606:4700::5/128,vpn,", // inside the /32: a known provider stays
	})
	if stats.vpn != 10 || stats.skipped != 2 {
		t.Fatalf("stats %+v", stats)
	}
	type rec struct {
		VPN      bool     `maxminddb:"vpn"`
		Provider string   `maxminddb:"vpn_provider"`
		Score    uint16   `maxminddb:"risk_score"`
		Level    string   `maxminddb:"risk_level"`
		Reasons  []string `maxminddb:"risk_reasons"`
	}
	get := func(ip string) rec {
		var x rec
		if err := r.Lookup(netip.MustParseAddr(ip)).Decode(&x); err != nil {
			t.Fatal(err)
		}
		return x
	}
	if x := get("8.8.4.4"); !x.VPN || x.Provider != "mullvad" || x.Score != 80 || !reflect.DeepEqual(x.Reasons, []string{"tor", "vpn", "unannounced"}) {
		// tor exit 70 + 5 for each further reason
		t.Errorf("8.8.4.4: %+v", x)
	}
	if x := get("8.8.4.5"); !x.VPN || x.Provider != "" || x.Score != 45 || x.Level != "medium" || !reflect.DeepEqual(x.Reasons, []string{"vpn", "unannounced"}) {
		t.Errorf("8.8.4.5: %+v", x)
	}
	if raw := lookupRaw(t, r, "8.8.4.5"); raw["vpn_provider"] != nil {
		t.Errorf("a range without a provider has a provider key: %v", raw)
	}
	// a bad slug is used without a provider
	if x := get("8.8.4.6"); !x.VPN || x.Provider != "" {
		t.Errorf("8.8.4.6: %+v", x)
	}
	// several providers on one address: a known one wins over none, then the smallest slug
	if x := get("8.8.4.7"); x.Provider != "ivpn" {
		t.Errorf("8.8.4.7: %+v", x)
	}
	if x := get("8.9.1.1"); !x.VPN || x.Provider != "pia" {
		t.Errorf("8.9.1.1: %+v", x)
	}
	if x := get("8.8.40.1"); x.VPN {
		t.Errorf("a prefix outside every row has the flag: %+v", x)
	}
	if x := get("8.8.32.9"); !x.VPN || x.Provider != "ovpn" || x.Score != 45 || !reflect.DeepEqual(x.Reasons, []string{"vpn", "hosting"}) {
		t.Errorf("8.8.32.9: %+v", x)
	}
	if x := get("2606:4700::5"); !x.VPN || x.Provider != "surfshark" {
		t.Errorf("2606:4700::5: %+v", x)
	}
	if raw := lookupRaw(t, r, "8.8.17.1"); raw != nil && raw["vpn"] != nil {
		t.Errorf("too broad row applied: %v", raw)
	}
}

func TestRiskVPNOrderDoesNotMatter(t *testing.T) {
	lines := []string{"8.8.4.7/32,vpn,nordvpn", "8.8.4.7/32,vpn,", "8.8.4.7/32,vpn,ivpn", "8.8.4.7/32,tor,"}
	rev := []string{lines[3], lines[2], lines[1], lines[0]}
	a, _ := buildBotnet(t, lines)
	b, _ := buildBotnet(t, rev)
	if ra, rb := lookupRaw(t, a, "8.8.4.7"), lookupRaw(t, b, "8.8.4.7"); !reflect.DeepEqual(ra, rb) || ra["vpn_provider"] != "ivpn" {
		t.Errorf("%v vs %v", ra, rb)
	}
}

func TestRiskVPNSkippedFlag(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "o.mmdb")
	if _, err := buildRisk(writeRiskCSV(t, dir, "i.csv.gz", []string{"#skipped vpn", "prefix,kind,value", "8.8.4.4/32,tor,"}), out); err != nil {
		t.Fatal(err)
	}
	r, err := maxminddb.Open(out)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if r.Metadata.Description["skipped"] != "vpn" {
		t.Errorf("description %v", r.Metadata.Description)
	}
}

func TestRiskFlagsMetadata(t *testing.T) {
	r, _ := buildBotnet(t, []string{"8.8.4.4/32,tor,"})
	if got := r.Metadata.Description["flags"]; got != "abuse,attacker,botnet,cloud,connection,hosting,known_bot,proxy,relay,scanner,spam,tor,unannounced,vpn" || !slices.IsSorted(riskKnownFlags) {
		t.Errorf("flags %q", got)
	}
}

func TestRiskAttacker(t *testing.T) {
	r, stats := buildBotnet(t, []string{
		"8.8.4.4/32,attacker,5",
		"8.8.4.5/32,attacker,3",
		"8.8.4.5/32,attacker,7", // the highest count wins
		"8.8.4.6/32,attacker,0",
		"8.8.4.7/32,attacker,x",
		"8.8.4.8/32,attacker,",
		"8.8.4.9/32,attacker,70000",
		"8.8.4.0/24,attacker,5",       // an address only
		"2606:4700::1/128,attacker,5", // IPv4 only
		"8.8.4.10/32,tor,exit",
		"8.8.4.10/32,attacker,4",
	})
	if stats.attacker != 4 || stats.skipped != 6 {
		t.Fatalf("stats %+v", stats)
	}
	type rec struct {
		Attacker bool     `maxminddb:"attacker"`
		Lists    uint16   `maxminddb:"attacker_lists"`
		Score    uint16   `maxminddb:"risk_score"`
		Level    string   `maxminddb:"risk_level"`
		Reasons  []string `maxminddb:"risk_reasons"`
	}
	get := func(ip string) rec {
		var x rec
		if err := r.Lookup(netip.MustParseAddr(ip)).Decode(&x); err != nil {
			t.Fatal(err)
		}
		return x
	}
	if x := get("8.8.4.4"); !x.Attacker || x.Lists != 5 || x.Score != 70 || x.Level != "high" || !reflect.DeepEqual(x.Reasons, []string{"attacker"}) {
		t.Errorf("8.8.4.4: %+v", x)
	}
	if x := get("8.8.4.5"); x.Lists != 7 {
		t.Errorf("8.8.4.5: %+v", x)
	}
	if x := get("8.8.4.10"); !x.Attacker || x.Score != 75 || x.Level != "high" || x.Lists != 4 {
		t.Errorf("8.8.4.10: %+v", x)
	}
	if raw := lookupRaw(t, r, "8.8.4.20"); raw["attacker"] != nil || raw["attacker_lists"] != nil {
		t.Errorf("8.8.4.20: %v", raw)
	}
}

func TestRiskAttackerOrderDoesNotMatter(t *testing.T) {
	lines := []string{"8.8.4.7/32,attacker,3", "8.8.4.7/32,attacker,9", "8.8.4.7/32,attacker,5", "8.8.4.7/32,tor,"}
	rev := []string{lines[3], lines[2], lines[1], lines[0]}
	a, _ := buildBotnet(t, lines)
	b, _ := buildBotnet(t, rev)
	if ra, rb := lookupRaw(t, a, "8.8.4.7"), lookupRaw(t, b, "8.8.4.7"); !reflect.DeepEqual(ra, rb) || ra["attacker_lists"] != uint64(9) && ra["attacker_lists"] != uint16(9) {
		t.Errorf("%v vs %v", ra, rb)
	}
}

func TestRiskScoreSpam(t *testing.T) {
	cases := []struct {
		flags   riskFlags
		lists   uint16
		reports uint32
		score   int
		why     []string
	}{
		{flagSpam, 0, 1, 40, []string{"spam"}},
		{flagSpam, 0, 9, 40, []string{"spam"}},
		{flagSpam, 0, 10, 60, []string{"spam"}},
		{flagSpam, 0, 1000000, 60, []string{"spam"}},
		{flagSpam | flagHosting, 0, 1, 45, []string{"spam", "hosting"}},
		{flagSpam | flagHosting, 0, 12, 65, []string{"spam", "hosting"}},
		// spam 60 and attacker 60 tie: the name decides, attacker first
		{flagSpam | flagAttacker, 3, 10, 65, []string{"attacker", "spam"}},
		{flagSpam | flagAttacker, 3, 9, 65, []string{"attacker", "spam"}},
		{flagSpam | flagTor | flagTorExit, 0, 10, 75, []string{"tor", "spam"}},
	}
	for _, c := range cases {
		score, _, why := riskScore(c.flags, 0, c.lists, c.reports)
		if score != c.score || !reflect.DeepEqual(why, c.why) {
			t.Errorf("flags %b lists %d reports %d: got %d %v, want %d %v", c.flags, c.lists, c.reports, score, why, c.score, c.why)
		}
	}
}

func TestRiskSpam(t *testing.T) {
	r, stats := buildBotnet(t, []string{
		"8.8.4.4/32,spam,3 2026-12-01",
		"8.8.4.5/32,spam,2 2026-11-20",
		"8.8.4.5/32,spam,12 2026-11-10", // the most reports win, the later date wins
		"8.8.4.5/32,spam,1 2026-12-02",
		"8.8.4.6/32,spam,0 2026-12-01",      // reports 0
		"8.8.4.7/32,spam,x 2026-12-01",      // not a number
		"8.8.4.8/32,spam,3",                 // no date
		"8.8.4.9/32,spam,3 2026-13-01",      // bad date
		"8.8.4.11/32,spam,3 2026-12-01 old", // no third field
		"8.8.4.12/32,spam,",
		"8.8.4.0/24,spam,3 2026-12-01",         // an address only
		"2606:4700::1/128,spam,3 2026-12-01",   // an IPv6 address is accepted
		"2606:4700:5:6::/64,spam,4 2026-12-02", // an IPv6 /64 is accepted
		"2606:4700:7::/48,spam,3 2026-12-01",   // an IPv6 /48 is too wide
		"8.8.4.10/32,attacker,3",
		"8.8.4.10/32,spam,10 2026-12-03",
	})
	if stats.spam != 7 || stats.skipped != 8 {
		t.Fatalf("stats %+v", stats)
	}
	type rec struct {
		Spam    bool     `maxminddb:"spam"`
		Reports uint32   `maxminddb:"spam_reports"`
		Last    string   `maxminddb:"spam_last_seen"`
		Score   uint16   `maxminddb:"risk_score"`
		Level   string   `maxminddb:"risk_level"`
		Reasons []string `maxminddb:"risk_reasons"`
	}
	get := func(ip string) rec {
		var x rec
		if err := r.Lookup(netip.MustParseAddr(ip)).Decode(&x); err != nil {
			t.Fatal(err)
		}
		return x
	}
	if x := get("8.8.4.4"); !x.Spam || x.Reports != 3 || x.Last != "2026-12-01" || x.Score != 40 || x.Level != "medium" || !reflect.DeepEqual(x.Reasons, []string{"spam"}) {
		t.Errorf("8.8.4.4: %+v", x)
	}
	if x := get("8.8.4.5"); x.Reports != 12 || x.Last != "2026-12-02" || x.Score != 60 {
		t.Errorf("8.8.4.5: %+v", x)
	}
	if x := get("8.8.4.10"); !x.Spam || x.Score != 65 || !reflect.DeepEqual(x.Reasons, []string{"attacker", "spam"}) {
		t.Errorf("8.8.4.10: %+v", x)
	}
	if x := get("2606:4700:5:6:1:2:3:4"); !x.Spam || x.Reports != 4 || x.Last != "2026-12-02" || x.Score != 40 || !reflect.DeepEqual(x.Reasons, []string{"spam"}) {
		t.Errorf("inside the /64: %+v", x)
	}
	for _, ip := range []string{"2606:4700:5:7::1", "2606:4700:7::1"} {
		if raw := lookupRaw(t, r, ip); raw["spam"] != nil {
			t.Errorf("%s was flagged: %v", ip, raw)
		}
	}
	if raw := lookupRaw(t, r, "8.8.4.20"); raw["spam"] != nil || raw["spam_reports"] != nil || raw["spam_last_seen"] != nil {
		t.Errorf("8.8.4.20: %v", raw)
	}
	// the flag is off on an address that has none: no stray reports or date
	if raw := lookupRaw(t, r, "8.8.4.10"); raw["abuse"] != nil || raw["abuse_hits"] != nil {
		t.Errorf("8.8.4.10: %v", raw)
	}
}

func TestRiskSpamOrderDoesNotMatter(t *testing.T) {
	lines := []string{"8.8.4.7/32,spam,3 2026-12-01", "8.8.4.7/32,spam,9 2026-11-01", "8.8.4.7/32,spam,5 2026-12-03", "8.8.4.7/32,tor,"}
	rev := []string{lines[3], lines[2], lines[1], lines[0]}
	a, _ := buildBotnet(t, lines)
	b, _ := buildBotnet(t, rev)
	ra, rb := lookupRaw(t, a, "8.8.4.7"), lookupRaw(t, b, "8.8.4.7")
	if !reflect.DeepEqual(ra, rb) || ra["spam_last_seen"] != "2026-12-03" {
		t.Errorf("%v vs %v", ra, rb)
	}
}

func TestRiskSpamSummaryLine(t *testing.T) {
	if got := spamSummary(riskStats{spam: 7}); got != "spam: 7 addresses" {
		t.Errorf("got %q", got)
	}
}

func TestRiskProxy(t *testing.T) {
	r, stats := buildBotnet(t, []string{
		"8.8.4.0/24,network,", // announced: no unannounced reason
		"8.8.4.4/32,proxy,",
		"8.8.4.5/32,proxy,whatever", // a value is ignored
		"8.8.4.5/32,proxy,",         // the same address twice is one record
		"8.8.4.0/24,proxy,",         // an address only
		"2606:4700::1/128,proxy,",   // IPv4 only
		"10.1.1.1/32,proxy,",        // not public
		"8.8.4.10/32,network,hosting",
		"8.8.4.10/32,proxy,",
		"8.8.4.11/32,tor,exit",
		"8.8.4.11/32,proxy,",
		"8.8.4.12/32,attacker,5",
		"8.8.4.12/32,proxy,",
		"8.8.4.13/32,spam,3 2026-12-01",
		"8.8.4.13/32,proxy,",
		"8.8.4.14/32,network,hosting",
		"8.8.4.14/32,bot,googlebot",
		"8.8.4.14/32,proxy,",
		"8.8.5.0/24,scanner,censys",
		"8.8.5.7/32,proxy,",
	})
	if stats.proxy != 9 || stats.skipped != 3 {
		t.Fatalf("stats %+v", stats)
	}
	type rec struct {
		Proxy   bool     `maxminddb:"proxy"`
		Hosting bool     `maxminddb:"hosting"`
		Score   uint16   `maxminddb:"risk_score"`
		Level   string   `maxminddb:"risk_level"`
		Reasons []string `maxminddb:"risk_reasons"`
	}
	get := func(ip string) rec {
		var x rec
		if err := r.Lookup(netip.MustParseAddr(ip)).Decode(&x); err != nil {
			t.Fatal(err)
		}
		return x
	}
	for ip, want := range map[string]rec{
		// an open proxy alone: 75, high
		"8.8.4.4": {Proxy: true, Score: 75, Level: "high", Reasons: []string{"proxy"}},
		"8.8.4.5": {Proxy: true, Score: 75, Level: "high", Reasons: []string{"proxy"}},
		// hosting is a further reason: +5
		"8.8.4.10": {Proxy: true, Hosting: true, Score: 80, Level: "high", Reasons: []string{"proxy", "hosting"}},
		// a Tor exit (70) is lighter than a proxy (75)
		"8.8.4.11": {Proxy: true, Score: 80, Level: "high", Reasons: []string{"proxy", "tor"}},
		// an attacker on 5 lists (70) is lighter too
		"8.8.4.12": {Proxy: true, Score: 80, Level: "high", Reasons: []string{"proxy", "attacker"}},
		"8.8.4.13": {Proxy: true, Score: 80, Level: "high", Reasons: []string{"proxy", "spam"}},
		// a known bot is not hosting risk, but a proxy flag counts as usual
		"8.8.4.14": {Proxy: true, Score: 75, Level: "high", Reasons: []string{"proxy"}},
		// a known scanner's prefix: the proxy counts as usual, the scanner reason is added
		"8.8.5.7": {Proxy: true, Score: 80, Level: "high", Reasons: []string{"proxy", "scanner"}},
	} {
		if got := get(ip); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: got %+v, want %+v", ip, got, want)
		}
	}
	for _, ip := range []string{"8.8.4.6", "8.8.4.20", "2606:4700::1", "10.1.1.1"} {
		if raw := lookupRaw(t, r, ip); raw["proxy"] != nil {
			t.Errorf("%s was flagged: %v", ip, raw)
		}
	}
}

func TestRiskProxyOrderDoesNotMatter(t *testing.T) {
	lines := []string{"8.8.4.7/32,proxy,", "8.8.4.7/32,tor,", "8.8.4.7/32,network,hosting"}
	rev := []string{lines[2], lines[1], lines[0]}
	a, _ := buildBotnet(t, lines)
	b, _ := buildBotnet(t, rev)
	if ra, rb := lookupRaw(t, a, "8.8.4.7"), lookupRaw(t, b, "8.8.4.7"); !reflect.DeepEqual(ra, rb) || ra["proxy"] != true {
		t.Errorf("%v vs %v", ra, rb)
	}
}

func TestRiskProxySummaryLine(t *testing.T) {
	if got := proxySummary(riskStats{proxy: 7}); got != "proxy: 7 addresses" {
		t.Errorf("got %q", got)
	}
}

func TestRiskScoreProxy(t *testing.T) {
	cases := []struct {
		flags riskFlags
		score int
		why   []string
	}{
		{flagProxy, weightProxy, []string{"proxy"}},
		{flagProxy | flagHosting, 80, []string{"proxy", "hosting"}},
		{flagProxy | flagTor | flagTorExit, 80, []string{"proxy", "tor"}},
		{flagProxy | flagBotnet, 105 - 5, []string{"botnet", "proxy"}},
	}
	for _, c := range cases {
		score, _, why := riskScore(c.flags, 0, 0, 0)
		if score != c.score || !reflect.DeepEqual(why, c.why) {
			t.Errorf("flags %b: got %d %v, want %d %v", c.flags, score, why, c.score, c.why)
		}
	}
}

func TestRiskBotTable(t *testing.T) {
	if strings.Join(riskBotOrder, " ") != "googlebot google-special google-fetcher bingbot gptbot oai-searchbot oai-adsbot chatgpt-user applebot perplexitybot perplexity-user duckduckbot claudebot ccbot ahrefsbot mojeekbot seznambot yahoo-crawler mistralai-index mistralai-user amazonbot amzn-user amzn-searchbot" {
		t.Errorf("order %v", riskBotOrder)
	}
	if len(riskBots) != len(riskBotOrder) {
		t.Errorf("%d kinds for %d slugs", len(riskBots), len(riskBotOrder))
	}
	users := 0
	for _, slug := range riskBotOrder {
		switch riskBots[slug] {
		case "crawler":
		case "user":
			users++
		default:
			t.Errorf("%s: kind %q", slug, riskBots[slug])
		}
	}
	if users != 5 || riskBots["google-fetcher"] != "user" || riskBots["chatgpt-user"] != "user" || riskBots["perplexity-user"] != "user" {
		t.Errorf("user kinds %d", users)
	}
}

func TestRiskBot(t *testing.T) {
	r, stats := buildBotnet(t, []string{
		"8.0.0.0/8,network,",
		"9.0.0.0/8,network,hosting",
		"66.249.64.0/24,bot,googlebot", // announced, no flag
		"9.1.0.0/16,bot,gptbot",        // hosting: no score
		"9.2.0.0/16,bot,applebot",      // hosting and attacker: the attacker score
		"9.2.0.7/32,attacker,5",
		"9.3.0.0/16,bot,chatgpt-user", // a crawler beats a user fetcher
		"9.3.0.0/16,bot,gptbot",
		"9.3.5.0/24,bot,ccbot", // the smallest slug of two crawlers
		"9.3.5.0/24,bot,bingbot",
		"9.4.0.0/16,bot,perplexity-user", // the smallest slug of two users
		"9.4.0.0/16,bot,google-fetcher",
		"9.5.0.0/16,bot,nosuchbot",          // bad
		"9.5.0.0/16,bot,",                   // bad
		"9.6.0.0/15,bot,googlebot",          // /15 is too broad for IPv4: bad
		"2001:4860:4801::/48,bot,googlebot", // IPv6, in the global space
		"9.7.0.0/16,bot,Googlebot",          // upper case is lower-cased: fine
		"9.8.0.1/32,bot,gptbot",             // a bot on a Tor exit keeps the Tor score
		"9.8.0.1/32,tor,exit",
		"20.0.0.0/16,bot,applebot", // unannounced space: the reason is dropped
	})
	if stats.bot != 13 || stats.skipped != 3 {
		t.Errorf("stats %+v", stats)
	}
	type rec struct {
		Bot     string   `maxminddb:"known_bot"`
		Kind    string   `maxminddb:"known_bot_kind"`
		Score   int      `maxminddb:"risk_score"`
		Level   string   `maxminddb:"risk_level"`
		Reasons []string `maxminddb:"risk_reasons"`
		Hosting bool     `maxminddb:"hosting"`
		Unann   bool     `maxminddb:"unannounced"`
		Attack  bool     `maxminddb:"attacker"`
	}
	get := func(ip string) rec {
		t.Helper()
		var x rec
		if err := r.Lookup(netip.MustParseAddr(ip)).Decode(&x); err != nil {
			t.Fatal(err)
		}
		return x
	}
	// a bot with no other reason: the keys, no score
	if x := get("66.249.64.9"); x.Bot != "googlebot" || x.Kind != "crawler" || x.Score != 0 || x.Level != "" || x.Reasons != nil {
		t.Errorf("googlebot: %+v", x)
	}
	if raw := lookupRaw(t, r, "66.249.64.9"); raw["risk_score"] != nil || raw["risk_level"] != nil || raw["risk_reasons"] != nil || raw["unannounced"] != nil || raw["hosting"] != nil {
		t.Errorf("googlebot raw: %v", raw)
	}
	// bot + hosting = no score, no hosting key
	if raw := lookupRaw(t, r, "9.1.2.3"); raw["known_bot"] != "gptbot" || raw["risk_score"] != nil || raw["hosting"] != nil {
		t.Errorf("bot on hosting: %v", raw)
	}
	// bot + attacker = the attacker score alone
	if x := get("9.2.0.7"); x.Bot != "applebot" || !x.Attack || x.Score != 70 || x.Level != "high" || !reflect.DeepEqual(x.Reasons, []string{"attacker"}) || x.Hosting {
		t.Errorf("bot and attacker: %+v", x)
	}
	if x := get("9.2.0.8"); x.Bot != "applebot" || x.Score != 0 {
		t.Errorf("neighbour: %+v", x)
	}
	// bot + tor exit = the Tor score
	if x := get("9.8.0.1"); x.Bot != "gptbot" || x.Score != 70 || !reflect.DeepEqual(x.Reasons, []string{"tor"}) {
		t.Errorf("bot and tor: %+v", x)
	}
	// a crawler beats a user fetcher; then the smallest slug
	if x := get("9.3.0.1"); x.Bot != "gptbot" || x.Kind != "crawler" {
		t.Errorf("crawler over user: %+v", x)
	}
	if x := get("9.3.5.5"); x.Bot != "bingbot" {
		t.Errorf("smallest crawler: %+v", x)
	}
	if x := get("9.4.0.1"); x.Bot != "google-fetcher" || x.Kind != "user" {
		t.Errorf("smallest user: %+v", x)
	}
	// bad rows are skipped, the upper case is read
	if x := get("9.5.0.1"); x.Bot != "" {
		t.Errorf("bad slug: %+v", x)
	}
	if x := get("9.6.0.1"); x.Bot != "" {
		t.Errorf("too broad: %+v", x)
	}
	if x := get("9.7.0.1"); x.Bot != "googlebot" {
		t.Errorf("upper case: %+v", x)
	}
	if x := get("2001:4860:4801::1"); x.Bot != "googlebot" {
		t.Errorf("IPv6: %+v", x)
	}
	// unannounced space: the bot drops the reason
	if x := get("20.0.1.1"); x.Bot != "applebot" || x.Unann || x.Score != 0 {
		t.Errorf("unannounced: %+v", x)
	}
	if x := get("21.1.1.1"); !x.Unann || x.Score != 20 || x.Bot != "" {
		t.Errorf("unannounced elsewhere: %+v", x)
	}
}

func TestRiskBotOrderDoesNotMatter(t *testing.T) {
	lines := []string{"8.0.0.0/8,network,", "9.0.0.0/8,network,hosting", "9.3.0.0/16,bot,chatgpt-user", "9.3.0.0/16,bot,gptbot", "9.3.5.0/24,bot,ccbot", "9.3.5.9/32,tor,", "9.3.0.0/16,connection,mobile", "9.3.5.9/32,bot,applebot"}
	rev := slices.Clone(lines)
	slices.Reverse(rev)
	a, _ := buildBotnet(t, lines)
	b, _ := buildBotnet(t, rev)
	for _, ip := range []string{"9.3.0.1", "9.3.5.1", "9.3.5.9", "9.4.0.1"} {
		if x, y := lookupRaw(t, a, ip), lookupRaw(t, b, ip); !reflect.DeepEqual(x, y) {
			t.Errorf("%s: %v vs %v", ip, x, y)
		}
	}
	if raw := lookupRaw(t, a, "9.3.5.9"); raw["known_bot"] != "applebot" || raw["tor"] != true || raw["risk_score"] == nil {
		t.Errorf("9.3.5.9: %v", raw)
	}
}

// TestSkippedKnownBot: every flag the collector can list as skipped is accepted (known_bot has
// an underscore); a name that is not in riskKnownFlags still fails the build.
func TestSkippedKnownBot(t *testing.T) {
	dir := t.TempDir()
	build := func(line string) (*maxminddb.Reader, error) {
		out := filepath.Join(dir, "k.mmdb")
		if _, err := buildRisk(writeRiskCSV(t, dir, "k.csv.gz", []string{line, "prefix,kind,value", "8.8.4.4/32,tor,"}), out); err != nil {
			return nil, err
		}
		r, err := maxminddb.Open(out)
		if err == nil {
			t.Cleanup(func() { r.Close() })
		}
		return r, err
	}
	r, err := build("#skipped abuse,attacker,botnet,connection,known_bot,relay,tor,vpn")
	if err != nil {
		t.Fatal(err)
	}
	if r.Metadata.Description["skipped"] != "abuse,attacker,botnet,connection,known_bot,relay,tor,vpn" {
		t.Errorf("description %v", r.Metadata.Description)
	}
	if _, err := build("#skipped known_bot,nosuchflag"); err == nil {
		t.Error("unknown flag accepted")
	}
}

// near counts the distinct flagged single addresses of a /24; information only.
func TestRiskNeighbours(t *testing.T) {
	r, stats := buildBotnet(t, []string{
		"8.0.0.0/8,network,",
		"9.0.0.0/8,network,hosting",
		// 4 flagged: no key anywhere in the /24
		"8.1.1.1/32,botnet,Mirai",
		"8.1.1.2/32,attacker,4",
		"8.1.1.3/32,abuse,hits=3;last=2026-11-20",
		"8.1.1.4/32,botnet,Mirai",
		// 5 flagged by three kinds; .5 has two flags and counts once
		"8.2.2.1/32,botnet,Mirai",
		"8.2.2.2/32,attacker,4",
		"8.2.2.3/32,attacker,3",
		"8.2.2.4/32,botnet,",
		"8.2.2.5/32,botnet,Emotet",
		"8.2.2.5/32,attacker,4",
		// a hosting /24 with 5 flagged
		"9.3.3.1/32,botnet,Mirai",
		"9.3.3.2/32,botnet,Mirai",
		"9.3.3.3/32,botnet,Mirai",
		"9.3.3.4/32,botnet,Mirai",
		"9.3.3.5/32,botnet,Mirai",
		// split by a connection row and a more specific network row
		"8.4.4.0/25,connection,residential",
		"8.4.4.200/29,network,hosting",
		"8.4.4.1/32,botnet,a",
		"8.4.4.2/32,botnet,a",
		"8.4.4.3/32,botnet,a",
		"8.4.4.4/32,botnet,a",
		"8.4.4.130/32,botnet,a",
		// a known bot: score 0 and the key
		"8.5.5.0/28,bot,googlebot",
		"8.5.5.100/32,botnet,a",
		"8.5.5.101/32,botnet,a",
		"8.5.5.102/32,botnet,a",
		"8.5.5.103/32,botnet,a",
		"8.5.5.104/32,botnet,a",
	})
	if stats.near != 4 {
		t.Errorf("near %d", stats.near)
	}
	for _, ip := range []string{"8.1.1.1", "8.1.1.9"} {
		if raw := lookupRaw(t, r, ip); raw["network_flagged"] != nil {
			t.Errorf("%s: key with 4 flagged: %v", ip, raw)
		}
	}
	get := func(ip string) map[string]any {
		raw := lookupRaw(t, r, ip)
		if v, ok := raw["network_flagged"].(uint64); ok {
			raw["network_flagged"] = int(v)
		}
		return raw
	}
	for _, ip := range []string{"8.2.2.1", "8.2.2.5", "8.2.2.200"} {
		if raw := get(ip); raw["network_flagged"] != 5 {
			t.Errorf("%s: %v", ip, raw)
		}
	}
	// an unflagged address of an announced, non-hosting network has a record with only the key
	if raw := get("8.2.2.200"); len(raw) != 1 {
		t.Errorf("only the key: %v", raw)
	}
	// the score and reasons of a flagged address are the same as without the key
	if raw := get("8.2.2.5"); raw["risk_score"] != uint64(100) || len(raw["risk_reasons"].([]any)) != 2 {
		t.Errorf("score: %v", raw)
	}
	// hosting /24: the unflagged address keeps hosting and its score
	if raw := get("9.3.3.200"); raw["network_flagged"] != 5 || raw["hosting"] != true || raw["risk_score"] == nil {
		t.Errorf("hosting: %v", raw)
	}
	// split /24: both halves and the hosting part carry the count
	for _, ip := range []string{"8.4.4.50", "8.4.4.130", "8.4.4.201", "8.4.4.250"} {
		if raw := get(ip); raw["network_flagged"] != 5 {
			t.Errorf("%s: %v", ip, raw)
		}
	}
	if raw := get("8.4.4.50"); raw["connection"] != "residential" {
		t.Errorf("connection kept: %v", raw)
	}
	if raw := get("8.4.4.201"); raw["hosting"] != true || raw["connection"] != nil {
		t.Errorf("hosting part: %v", raw)
	}
	// a known bot keeps score 0 and gets the key
	raw := get("8.5.5.3")
	if raw["known_bot"] != "googlebot" || raw["network_flagged"] != 5 || raw["risk_score"] != nil {
		t.Errorf("known bot: %v", raw)
	}
}

// With no address of a /24 flagged 5 times the file has no network_flagged key and the stats say 0.
func TestRiskNeighboursOnlyKey(t *testing.T) {
	// no network rows: no unannounced seed, so an unflagged address has a record with only the key
	r, stats := buildBotnet(t, []string{
		"7.7.7.1/32,attacker,3", "7.7.7.2/32,attacker,3", "7.7.7.3/32,attacker,3", "7.7.7.4/32,attacker,3", "7.7.7.5/32,attacker,3",
	})
	if stats.near != 1 {
		t.Fatalf("near %d", stats.near)
	}
	raw := lookupRaw(t, r, "7.7.7.99")
	if len(raw) != 1 || raw["network_flagged"] == nil {
		t.Errorf("only the key: %v", raw)
	}
	if raw := lookupRaw(t, r, "7.7.7.1"); raw["risk_score"] == nil || raw["attacker"] != true || raw["network_flagged"] == nil {
		t.Errorf("flagged: %v", raw)
	}
	// 4 flagged: no near line, no key
	r, stats = buildBotnet(t, []string{
		"7.7.7.1/32,attacker,3", "7.7.7.2/32,attacker,3", "7.7.7.3/32,attacker,3", "7.7.7.4/32,attacker,3", "7.7.7.4/32,botnet,x",
	})
	if stats.near != 0 {
		t.Errorf("near %d", stats.near)
	}
	if raw := lookupRaw(t, r, "7.7.7.4"); raw["network_flagged"] != nil {
		t.Errorf("key: %v", raw)
	}
}

// Without a /24 of 5 flagged addresses the file does not hold the key at all (so it is the file
// the builder wrote before the key existed, apart from the build epoch).
func TestRiskNeighboursAbsent(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "risk.mmdb")
	in := writeRiskCSV(t, dir, "in.csv.gz", []string{"prefix,kind,value", "8.0.0.0/8,network,", "8.1.1.1/32,botnet,a", "8.1.1.2/32,botnet,a", "8.1.1.3/32,botnet,a", "8.1.1.4/32,botnet,a", "8.1.1.4/32,attacker,3"})
	stats, err := buildRisk(in, out)
	if err != nil || stats.near != 0 {
		t.Fatal(err, stats)
	}
	b, _ := os.ReadFile(out)
	if bytes.Contains(b, []byte("network_flagged")) {
		t.Error("the key is in the file")
	}
}

// An Apple relay address inside a generic VPN range is the relay, not a VPN; a named
// provider keeps the flag.
func TestRiskRelayIsNotVPN(t *testing.T) {
	r, _ := buildBotnet(t, []string{
		"8.8.4.0/24,network,hosting",
		"8.8.4.0/24,vpn,",
		"8.8.4.0/28,relay,",
		"8.8.5.0/24,vpn,ivpn",
		"8.8.5.0/28,relay,",
	})
	a := lookupRaw(t, r, "8.8.4.1")
	if a["relay"] != true || a["vpn"] != nil || a["risk_score"] != uint64(30) || !reflect.DeepEqual(a["risk_reasons"], []any{"hosting", "relay"}) {
		t.Errorf("relay in a generic vpn range: %v", a)
	}
	if b := lookupRaw(t, r, "8.8.4.100"); b["vpn"] != true || b["relay"] != nil {
		t.Errorf("vpn outside the relay range: %v", b)
	}
	if c := lookupRaw(t, r, "8.8.5.1"); c["vpn"] != true || c["vpn_provider"] != "ivpn" || c["relay"] != true {
		t.Errorf("relay in a named provider's range: %v", c)
	}
}

// TestNetworkType: a network row with a type gives its addresses that connection; a /24
// connection row replaces it; hosting wins; the old values stay as they were.
func TestNetworkType(t *testing.T) {
	r, stats := buildBotnet(t, []string{
		"20.0.0.0/16,network,isp",
		"20.0.5.0/24,connection,mobile",
		"20.0.7.0/24,network,",
		"21.0.0.0/16,network,business",
		"21.0.0.9/32,tor,exit",
		"22.0.0.0/16,network,education",
		"23.0.0.0/16,network,government",
		"24.0.0.0/16,network,hosting",
		"24.0.1.0/24,connection,residential",
		"25.0.0.0/16,network,isp",
		"25.0.0.0/16,network,hosting", // the same network twice: hosting wins
		"26.0.0.0/16,network,",
		"2a00:1::/32,network,isp",
		"27.0.0.0/16,network,Fancy",  // bad value
		"27.0.0.0/16,network,mobile", // a connection value is not a network type
		"28.0.0.0/16,connection,isp", // a connection row has only the four /24 values
		"28.0.0.0/16,connection,government",
		"29.0.0.0/16,network,gateway",
		"29.0.5.0/24,connection,business",
	})
	if stats.networkTypes != 7 || stats.hosting != 2 || stats.skipped != 4 {
		t.Errorf("stats %+v", stats)
	}
	for ip, want := range map[string]string{"20.0.1.1": "isp", "21.0.1.1": "business", "22.0.1.1": "education", "23.0.1.1": "government", "29.0.1.1": "gateway", "2a00:1::5": "isp"} {
		raw := lookupRaw(t, r, ip)
		if raw["connection"] != want || raw["risk_score"] != nil || raw["unannounced"] != nil || raw["hosting"] != nil {
			t.Errorf("%s: %v, want only connection %s", ip, raw, want)
		}
	}
	if raw := lookupRaw(t, r, "20.0.5.5"); raw["connection"] != "mobile" {
		t.Errorf("a /24 connection row must replace the network type: %v", raw)
	}
	if raw := lookupRaw(t, r, "29.0.5.5"); raw["connection"] != "business" {
		t.Errorf("a /24 connection row must replace the gateway type: %v", raw)
	}
	if raw := lookupRaw(t, r, "20.0.7.7"); raw["connection"] != nil {
		t.Errorf("an empty network inside a typed one: %v", raw)
	}
	if raw := lookupRaw(t, r, "21.0.0.9"); raw["connection"] != "business" || raw["tor_exit"] != true || raw["risk_score"] == nil {
		t.Errorf("tor on a typed network: %v", raw)
	}
	for _, ip := range []string{"24.0.1.1", "25.0.9.9"} {
		if raw := lookupRaw(t, r, ip); raw["connection"] != nil || raw["hosting"] != true {
			t.Errorf("%s: hosting wins: %v", ip, raw)
		}
	}
	if raw := lookupRaw(t, r, "26.0.1.1"); raw["connection"] != nil || len(raw) != 0 {
		t.Errorf("empty network: %v", raw)
	}
	if got := networkTypesSummary(stats); got != "network types: 7 prefixes" {
		t.Errorf("summary %q", got)
	}
}

// TestNetworkTypeOrderDoesNotMatter: the rows are sorted before they are inserted.
func TestNetworkTypeOrderDoesNotMatter(t *testing.T) {
	lines := []string{"20.0.0.0/16,network,isp", "20.0.0.0/16,network,hosting", "20.0.5.0/24,connection,mobile", "21.0.0.0/16,network,business", "21.0.1.0/24,network,", "21.0.2.0/24,network,education"}
	rev := make([]string, len(lines))
	for i, l := range lines {
		rev[len(lines)-1-i] = l
	}
	a, _ := buildBotnet(t, lines)
	b, _ := buildBotnet(t, rev)
	for _, ip := range []string{"20.0.1.1", "20.0.5.5", "21.0.0.1", "21.0.1.1", "21.0.2.2"} {
		if x, y := lookupRaw(t, a, ip), lookupRaw(t, b, ip); !reflect.DeepEqual(x, y) {
			t.Errorf("%s: %v vs %v", ip, x, y)
		}
	}
}
