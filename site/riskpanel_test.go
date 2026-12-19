package main

import (
	"encoding/json"
	"log"
	"net/netip"
	"os"
	"sort"
	"strings"
	"testing"
	"time"
)

// riskServer is the lookup fixture with the risk fixture (testdata/lookup-risk.mmdb):
// 203.0.113.0/24 is hosting, .9 a Tor exit, .10 a botnet server (Cobalt Strike), .12 a
// Tor relay that is no exit, .16 to .23 Private Relay; 2001:db8::5 and 198.51.100.200 have no record.
func riskServer(t *testing.T) *server {
	t.Helper()
	s := fixtureServer(t)
	s.useRisk("testdata/lookup-risk.mmdb")
	if !s.risk.status().Loaded {
		t.Fatal("risk fixture not loaded")
	}
	return s
}

// jsonKeys returns the keys of the top-level object in order.
func jsonKeys(t *testing.T, body string) []string {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(body))
	if _, err := dec.Token(); err != nil {
		t.Fatal(err)
	}
	var keys []string
	for dec.More() {
		k, err := dec.Token()
		if err != nil {
			t.Fatal(err)
		}
		keys = append(keys, k.(string))
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			t.Fatal(err)
		}
	}
	return keys
}

func TestRiskJSON(t *testing.T) {
	s := riskServer(t)
	for _, c := range []struct {
		ip   string
		keys []string
		want string
	}{
		{"203.0.113.9", []string{"connection", "hosting", "tor", "tor_exit", "risk_score", "risk_level", "risk_reasons"}, `"risk_score":75,"risk_level":"high","risk_reasons":["tor","hosting"]`},
		{"203.0.113.10", []string{"connection", "hosting", "botnet", "botnet_family", "risk_score", "risk_level", "risk_reasons"}, `"botnet_family":"Cobalt Strike","risk_score":100,"risk_level":"high","risk_reasons":["botnet","hosting"]`},
		{"203.0.113.11", []string{"connection", "hosting", "risk_score", "risk_level", "risk_reasons"}, `"hosting":true,"risk_score":25,"risk_level":"low","risk_reasons":["hosting"]`},
		{"203.0.113.12", []string{"connection", "hosting", "tor", "risk_score", "risk_level", "risk_reasons"}, `"risk_score":45,"risk_level":"medium"`},
		{"203.0.113.18", []string{"connection", "hosting", "relay", "risk_score", "risk_level", "risk_reasons"}, `"relay":true,"risk_score":30,"risk_level":"low"`},
		{"198.51.100.161", []string{"vpn", "vpn_provider", "risk_score", "risk_level", "risk_reasons"}, `"vpn":true,"vpn_provider":"mullvad","risk_score":40,"risk_level":"medium","risk_reasons":["vpn"]`},
		{"198.51.100.180", []string{"vpn", "risk_score", "risk_level", "risk_reasons"}, `"vpn":true,"risk_score":40,"risk_level":"medium","risk_reasons":["vpn"]`},
		{"198.51.100.241", []string{"attacker", "attacker_lists", "risk_score", "risk_level", "risk_reasons"}, `"attacker":true,"attacker_lists":5,"risk_score":70,"risk_level":"high","risk_reasons":["attacker"]`},
		{"198.51.100.20", []string{"spam", "spam_reports", "spam_last_seen", "risk_score", "risk_level", "risk_reasons"}, `"spam":true,"spam_reports":3,"spam_last_seen":"2026-12-01","risk_score":40,"risk_level":"medium","risk_reasons":["spam"]`},
		{"198.51.100.209", []string{"hosting", "spam", "spam_reports", "spam_last_seen", "risk_score", "risk_level", "risk_reasons"}, `"hosting":true,"spam":true,"spam_reports":12,"spam_last_seen":"2026-12-02","risk_score":65,"risk_level":"medium","risk_reasons":["spam","hosting"]`},
		{"198.18.10.1", []string{"proxy", "risk_score", "risk_level", "risk_reasons"}, `"proxy":true,"risk_score":75,"risk_level":"high","risk_reasons":["proxy"]`},
		{"198.51.100.70", []string{"cloud_provider", "cloud_region", "risk_score", "risk_level"}, `"cloud_provider":"aws","cloud_region":"eu-west-1","risk_score":0,"risk_level":"none"`},
		{"198.51.100.100", []string{"cloud_provider", "risk_score", "risk_level"}, `"cloud_provider":"cloudflare","risk_score":0,"risk_level":"none"`},
		{"198.51.100.130", []string{"known_bot", "known_bot_kind", "risk_score", "risk_level"}, `"known_bot":"googlebot","known_bot_kind":"crawler","risk_score":0,"risk_level":"none"`},
		{"198.51.100.150", []string{"known_bot", "known_bot_kind", "risk_score", "risk_level"}, `"known_bot":"chatgpt-user","known_bot_kind":"user","risk_score":0,"risk_level":"none"`},
		{"2001:db8::5", []string{"risk_score", "risk_level"}, `"risk_score":0,"risk_level":"none"`}, // a network but no record
		{"198.51.100.200", []string{"risk_score", "risk_level"}, `"risk_score":0,"risk_level":"none"`},
	} {
		w := get(s, "GET", "/json/"+c.ip)
		if w.Code != 200 {
			t.Fatalf("%s: %d", c.ip, w.Code)
		}
		keys := jsonKeys(t, w.Body.String())
		// the risk keys come right after prefix, in this order
		i := -1
		for j, k := range keys {
			if k == "prefix" {
				i = j
			}
		}
		if i < 0 { // no network: the risk keys still come last
			i = len(keys) - len(c.keys) - 1
		}
		if got := keys[i+1:]; strings.Join(got, ",") != strings.Join(c.keys, ",") {
			t.Errorf("%s: keys after prefix %v, want %v", c.ip, got, c.keys)
		}
		if c.want != "" && !strings.Contains(w.Body.String(), c.want) {
			t.Errorf("%s: %s lacks %s", c.ip, w.Body.String(), c.want)
		}
	}
	// A list and a POST use the same lookup.
	w := get(s, "GET", "/json/203.0.113.9,198.51.100.200")
	if !strings.Contains(w.Body.String(), `"tor_exit":true`) || strings.Count(w.Body.String(), "risk_score") != 2 {
		t.Errorf("list: %s", w.Body.String())
	}
	// No risk file: risk_level "unknown" and no other risk key.
	nf := fixtureServer(t)
	if b := get(nf, "GET", "/json/203.0.113.9").Body.String(); !strings.Contains(b, `"risk_level":"unknown"`) || strings.Contains(b, "risk_score") || strings.Contains(b, "hosting") || strings.Contains(b, "tor") {
		t.Errorf("no file: %s", b)
	}
	// The key names are in the order of the struct, which llms.txt lists.
	want := "cloud_provider,cloud_region,known_bot,known_bot_kind,scanner,hosting,unannounced,abuse,abuse_hits,abuse_last_seen,tor,tor_exit,relay,vpn,vpn_provider,botnet,botnet_family,attacker,attacker_lists,spam,spam_reports,spam_last_seen,proxy,network_flagged,risk_score,risk_level,risk_reasons,risk_unknown_flags"
	if got := strings.Join(ipJSONFields[len(ipJSONFields)-28:], ","); got != want {
		t.Errorf("fields %s", got)
	}
}

func TestRiskSpamNormAndRows(t *testing.T) {
	r := riskRecord{Spam: true, SpamReports: 12, SpamLastSeen: "2026-12-02"}
	r.norm()
	if !r.Spam || r.SpamReports != 12 || r.SpamLastSeen != "2026-12-02" {
		t.Errorf("good: %+v", r)
	}
	bad := riskRecord{Spam: true, SpamReports: 3, SpamLastSeen: "yesterday"}
	bad.norm()
	if bad.SpamLastSeen != "" || bad.SpamReports != 3 {
		t.Errorf("bad date: %+v", bad)
	}
	off := riskRecord{SpamReports: 3, SpamLastSeen: "2026-12-02"}
	off.norm()
	if off.SpamReports != 0 || off.SpamLastSeen != "" {
		t.Errorf("flag off: %+v", off)
	}
	// the JSON keeps no spam key for an address without the flag
	b, _ := json.Marshal(ipJSON{Tor: true})
	if strings.Contains(string(b), "spam") {
		t.Errorf("json: %s", b)
	}
	// the reason row: 1 time, N times, no count
	for rep, want := range map[uint32]string{0: "Reported for forum spam", 1: "Reported for forum spam 1 time", 1200: "Reported for forum spam 1,200 times"} {
		rows := riskWhyRows(riskRecord{Score: 40, Reasons: []string{"spam"}, Spam: true, SpamReports: rep}, "")
		if len(rows) != 1 || rows[0].Text != want {
			t.Errorf("%d: %+v", rep, rows)
		}
	}
	// the panel never names the source
	s := riskServer(t)
	if b := get(s, "GET", "/?198.51.100.20").Body.String(); strings.Contains(strings.ToLower(b), "stopforumspam") {
		t.Error("the page names the source")
	}
}

func TestRiskPanel(t *testing.T) {
	s := riskServer(t)
	lamps := func(on int) string {
		l := []string{"<i></i>", "<i></i>", "<i></i>"}
		l[on] = `<i class="on"></i>`
		return `<span class="tl" aria-hidden="true">` + strings.Join(l, "") + `</span>`
	}
	// pairs: the optional ones first (as given), then Tor, VPN, Botnet and Abuse.
	pairs := func(opt []string, tor, vpn, bot, abuse string) string {
		p := func(k, v string) string { return "<span>" + k + ` <b class="mono">` + v + "</b></span>" }
		var r string
		for i := 0; i < len(opt); i += 2 {
			r += p(opt[i], opt[i+1])
		}
		return `<div class="rp">` + r + p("Tor", tor) + p("VPN", vpn) + p("Botnet", bot) + p("Abuse", abuse) + "</div>"
	}
	none := []string(nil)
	li := func(pts, text, detail string) string {
		if detail != "" {
			detail = " <small>&middot; " + detail + "</small>"
		}
		return `<li><b class="mono">` + strings.ReplaceAll(pts, "+", "&#43;") + `</b><span>` + text + detail + `</span></li>`
	}
	only := func(kv ...string) string {
		var r string
		for i := 0; i < len(kv); i += 2 {
			r += "<span>" + kv[i] + ` <b class="mono">` + kv[i+1] + "</b></span>"
		}
		return `<div class="rp">` + r + "</div>"
	}
	for _, c := range []struct {
		ip, class string
		on        int
		score     string
		line      string
		why       string
		pairs     string
	}{
		{"203.0.113.9", "h", 0, `75`, "High risk", li("70", "Tor exit relay", "") + li("+5", "Hosting network", "Example Net"), only("VPN", "no", "Botnet", "no", "Abuse", "no")},
		{"203.0.113.10", "h", 0, `100`, "High risk", li("100", "Botnet control server", "Cobalt Strike") + li("+5", "Hosting network", "Example Net"), only("Tor", "no", "VPN", "no", "Abuse", "no")},
		{"203.0.113.12", "m", 1, `45`, "Medium risk", li("40", "Tor relay", "") + li("+5", "Hosting network", "Example Net"), only("VPN", "no", "Botnet", "no", "Abuse", "no")},
		{"203.0.113.11", "l", 2, `25`, "Low risk", li("25", "Hosting network", "Example Net"), only("Tor", "no", "VPN", "no", "Botnet", "no", "Abuse", "no")},
		{"203.0.113.18", "l", 2, `30`, "Low risk", li("25", "Hosting network", "Example Net") + li("+5", "Apple Private Relay", ""), only("Tor", "no", "VPN", "no", "Botnet", "no", "Abuse", "no")},
		{"198.51.100.200", "l", 2, `0`, "No risk found", "", pairs(none, "no", "no", "no", "no")},
		{"198.51.100.70", "l", 2, `0`, "No risk found", "", pairs([]string{"Cloud", "AWS \u00b7 eu-west-1"}, "no", "no", "no", "no")},
		{"198.51.100.100", "l", 2, `0`, "No risk found", "", pairs([]string{"Cloud", "Cloudflare"}, "no", "no", "no", "no")},
		{"198.51.100.130", "l", 2, `0`, "No risk found", "", pairs([]string{"Bot", "Googlebot"}, "no", "no", "no", "no")},
		{"198.51.100.150", "l", 2, `0`, "No risk found", "", pairs([]string{"Bot", "ChatGPT-User (user fetch)"}, "no", "no", "no", "no")},
		{"198.51.100.241", "h", 0, `70`, "High risk", li("70", "On 5 attacker blocklists", ""), only("Tor", "no", "VPN", "no", "Botnet", "no", "Abuse", "no")},
		{"198.51.100.20", "m", 1, `40`, "Medium risk", li("40", "Reported for forum spam 3 times", "last on 1 Dec"), only("Tor", "no", "VPN", "no", "Botnet", "no", "Abuse", "no")},
		{"198.51.100.209", "m", 1, `65`, "Medium risk", li("60", "Reported for forum spam 12 times", "last on 2 Dec") + li("+5", "Hosting network", ""), only("Tor", "no", "VPN", "no", "Botnet", "no", "Abuse", "no")},
		{"198.18.10.1", "h", 0, `75`, "High risk", li("75", "Open proxy", ""), only("Tor", "no", "VPN", "no", "Botnet", "no", "Abuse", "no")},
		{"198.51.100.161", "m", 1, `40`, "Medium risk", li("40", "VPN", "Mullvad"), only("Tor", "no", "Botnet", "no", "Abuse", "no")},
		{"198.51.100.180", "m", 1, `40`, "Medium risk", li("40", "VPN", ""), only("Tor", "no", "Botnet", "no", "Abuse", "no")},
	} {
		for name, b := range map[string]string{
			"lookup":  get(s, "GET", "/?"+c.ip).Body.String(),
			"visitor": fromPeer(s, "/", "127.0.0.1:1", "X-Real-IP", c.ip).Body.String(),
		} {
			body := `<span class="sp" aria-hidden="true"></span>
` + c.pairs
			if c.why != "" {
				body = `<ul class="rw">` + c.why + "</ul>\n" + c.pairs
			}
			want := `<section class="panel">
<div class="head"><h2>Risk</h2></div>
<div class="rk ` + c.class + `">
<div class="rh">` + lamps(c.on) + `<span class="sc mono">` + c.score + `<i>/100</i></span><span class="lv">` + c.line + `</span></div>
` + body + `
</div>
</section>`
			if !strings.Contains(b, want) {
				r := b[strings.Index(b, "<h2>Risk</h2>"):]
				t.Errorf("%s %s: band\n%s\nwant\n%s", name, c.ip, r[:strings.Index(r, "</section>")], want)
			}
			if r := b[strings.Index(b, "<h2>Risk</h2>"):]; strings.Contains(r[:strings.Index(r, "</section>")], "<dl>") {
				t.Errorf("%s %s: rows in the band", name, c.ip)
			}
			// after the connection panel, before the API panel
			if i, j := strings.Index(b, "<h2>Risk</h2>"), strings.Index(b, "<h2>API</h2>"); i < 0 || j < i {
				t.Errorf("%s %s: panel order", name, c.ip)
			}
			if !strings.Contains(b[:strings.Index(b, "<h2>Risk</h2>")], "<dl>") {
				t.Errorf("%s %s: Risk before the connection panel", name, c.ip)
			}
		}
	}
}

func TestRiskPairs(t *testing.T) {
	str := func(p []riskPair) string {
		var o []string
		for _, x := range p {
			v := x.K + "=" + x.V
			if x.Tick {
				v += "+tick"
			}
			o = append(o, v)
		}
		return strings.Join(o, "; ")
	}
	got := str(riskPairs(riskRecord{Hosting: true, Unannounced: true, Relay: true, TorExit: true, Tor: true, Botnet: true, CloudProvider: "aws", CloudRegion: "eu-west-1",
		Abuse: true, AbuseHits: 12, AbuseLastSeen: "2026-12-05"}, "ISP network", "Acme <b>", nil))
	want := "Connection=ISP network+tick; Cloud=AWS \u00b7 eu-west-1; Hosting=Acme <b>; Unannounced=yes; Private Relay=yes; Tor=exit relay; VPN=no; Botnet=yes; Abuse=12 hits \u00b7 last 5 Dec"
	if got != want {
		t.Errorf("\n%s\n%s", got, want)
	}
	if got := str(riskPairs(riskRecord{}, "", "", nil)); got != "Tor=no; VPN=no; Botnet=no; Abuse=no" {
		t.Errorf("empty: %s", got)
	}
	if got := str(riskPairs(riskRecord{Hosting: true, Tor: true, Botnet: true, BotnetFamily: "Qakbot", Abuse: true, AbuseHits: 1}, "", "", nil)); got != "Hosting=yes; Tor=relay; VPN=no; Botnet=Qakbot; Abuse=1 hit" {
		t.Errorf("%s", got)
	}
	if got := str(riskPairs(riskRecord{Abuse: true, AbuseLastSeen: "2026-12-05"}, "", "", nil)); got != "Tor=no; VPN=no; Botnet=no; Abuse=last 5 Dec" {
		t.Errorf("%s", got)
	}
}

// TestRiskBandTick: the Connection pair is the first and has the green tick.
func TestRiskBandTick(t *testing.T) {
	s := riskServer(t)
	p := s.riskPanelFor(netip.MustParseAddr("198.51.100.200"), "isp", "")
	if p == nil || len(p.Pairs) == 0 || p.Pairs[0].K != "Connection" || !p.Pairs[0].Tick || p.Pairs[0].V != "ISP network" {
		t.Fatalf("%+v", p)
	}
}

func TestRiskPanelAfterNetworkPanel(t *testing.T) {
	s, _ := asnServer(t)
	s.public = func(a netip.Addr) bool { return !a.IsLoopback() && !a.IsPrivate() }
	s.useRisk("testdata/lookup-risk.mmdb")
	b := get(s, "GET", "/?203.0.113.9").Body.String()
	n, r, a := strings.Index(b, "<h2>Network</h2>"), strings.Index(b, "<h2>Risk</h2>"), strings.Index(b, "<h2>API</h2>")
	if n < 0 || r < n || a < r {
		t.Errorf("order: network %d, risk %d, api %d", n, r, a)
	}
}

func TestNoRiskPanel(t *testing.T) {
	// No risk file: no panel and no style.
	nf := fixtureServer(t)
	for name, b := range map[string]string{
		"lookup":  get(nf, "GET", "/?203.0.113.9").Body.String(),
		"visitor": fromPeer(nf, "/", "127.0.0.1:1", "X-Real-IP", "203.0.113.9").Body.String(),
	} {
		if strings.Contains(b, "<h2>Risk</h2>") || strings.Contains(b, ".tl{") {
			t.Errorf("no file, %s: risk panel or style", name)
		}
	}
	// A missing file is not an error: the same.
	mf := fixtureServer(t)
	mf.useRisk("testdata/none.mmdb")
	if b := get(mf, "GET", "/?203.0.113.9").Body.String(); strings.Contains(b, "<h2>Risk</h2>") {
		t.Error("missing file: risk panel")
	}
	s := riskServer(t)
	for name, b := range map[string]string{
		"non-public":  get(s, "GET", "/?10.0.0.1").Body.String(),
		"bad query":   get(s, "GET", "/?1.2.3").Body.String(),
		"bulk":        post(s, "/bulk-ip-lookup", "ips=203.0.113.9+203.0.113.10").Body.String(),
		"download":    get(s, "GET", "/download").Body.String(),
		"status":      get(s, "GET", "/ss").Body.String(),
		"asn page":    get(s, "GET", "/as64500").Body.String(),
		"prefix page": get(s, "GET", "/prefix/203.0.113.0/24").Body.String(),
	} {
		if strings.Contains(b, "<h2>Risk</h2>") {
			t.Errorf("%s: has the Risk panel", name)
		}
	}
	// Not on a shared report.
	rs, m := shareServer(t)
	rs.useRisk("testdata/lookup-risk.mmdb")
	_ = m
	id := share(t, rs, "203.0.113.9", "")
	if b := get(rs, "GET", "/report/"+id).Body.String(); strings.Contains(b, "<h2>Risk</h2>") || strings.Contains(b, ".tl{") {
		t.Error("report has the Risk panel")
	}
}

func TestRiskStatusPanel(t *testing.T) {
	s := riskServer(t)
	b := get(s, "GET", "/ss").Body.String()
	if !strings.Contains(b, `<h2 class="mono">lookup-risk.mmdb</h2>`) {
		t.Errorf("status has no risk file panel")
	}
}

func TestRiskFileSwap(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/ip2risk.mmdb"
	s := fixtureServer(t)
	s.useRisk(path)
	if s.risk.status().Loaded || strings.Contains(get(s, "GET", "/?203.0.113.9").Body.String(), "<h2>Risk</h2>") {
		t.Fatal("loaded without a file")
	}
	copyFile(t, "testdata/lookup-risk.mmdb", path)
	s.check()
	if !strings.Contains(get(s, "GET", "/?203.0.113.9").Body.String(), "<h2>Risk</h2>") {
		t.Error("the file that appeared is not used")
	}
	// A broken file keeps the open one.
	// (written beside it and renamed, as the puller does: writing into the open
	// file would change the memory the reader maps)
	if err := os.WriteFile(path+".tmp", []byte("not a database"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(time.Hour)
	os.Chtimes(path, future, future)
	s.check()
	if !strings.Contains(get(s, "GET", "/?203.0.113.9").Body.String(), "<h2>Risk</h2>") {
		t.Error("a broken file removed the data")
	}
}

func TestRiskRecordIgnoredWhenUnusable(t *testing.T) {
	for _, r := range []riskRecord{{}, {Score: 0, Level: "low"}, {Score: 101, Level: "high"}, {Score: 50, Level: "bad"}} {
		if r.valid() {
			t.Errorf("%+v is valid", r)
		}
	}
}

// A file whose records do not decode into a usable risk record (here the geo
// fixture, whose records have no score or level) gives no panel and no risk
// keys: an unusable record is unknown, never "no risk".
func TestRiskUnusableRecordIsUnknown(t *testing.T) {
	s := fixtureServer(t)
	s.risk.wantType = "" // the type check would refuse this file; here the records are the point
	s.useRisk("testdata/lookup-geo.mmdb")
	if !s.risk.status().Loaded {
		t.Fatal("fixture not loaded")
	}
	var found netip.Addr
	for _, ip := range []string{"203.0.113.9", "203.0.113.5", "198.51.100.200"} {
		a := netip.MustParseAddr(ip)
		var rec riskRecord
		if _, st := s.risk.find(a, &rec); st == lookupHit {
			found = a
			if _, rs := s.riskCheck(a); rs != riskUnknown {
				t.Errorf("%s: state %d, want unknown", ip, rs)
			}
		}
	}
	if !found.IsValid() {
		t.Fatal("no address with a record in the fixture")
	}
	if b := get(s, "GET", "/json/"+found.String()).Body.String(); !strings.Contains(b, `"risk_level":"unknown"`) || strings.Contains(b, "risk_score") {
		t.Errorf("risk keys: %s", b)
	}
	if b := get(s, "GET", "/?"+found.String()).Body.String(); strings.Contains(b, "<h2>Risk</h2>") {
		t.Error("risk panel for an unusable record")
	}
}

func TestRiskCheckStates(t *testing.T) {
	s := riskServer(t)
	if _, st := s.riskCheck(netip.MustParseAddr("203.0.113.9")); st != riskFound {
		t.Errorf("record: %d", st)
	}
	if _, st := s.riskCheck(netip.MustParseAddr("198.51.100.200")); st != riskNone {
		t.Errorf("miss: %d", st)
	}
	if _, st := fixtureServer(t).riskCheck(netip.MustParseAddr("203.0.113.9")); st != riskUnknown {
		t.Errorf("no file: %d", st)
	}
}

func TestRiskDecideConnection(t *testing.T) {
	for _, c := range []struct {
		name string
		rec  riskRecord
		st   riskState
		conn string
	}{
		{"connection only", riskRecord{Connection: "residential"}, riskNone, "residential"},
		{"empty", riskRecord{}, riskUnknown, ""},
		{"reasons only", riskRecord{Reasons: []string{"tor"}, Connection: "mobile"}, riskUnknown, ""},
		{"unknown value only", riskRecord{Connection: "satellite"}, riskNone, ""},
		{"network type isp", riskRecord{Connection: "isp"}, riskNone, "isp"},
		{"network type government", riskRecord{Connection: "government"}, riskNone, "government"},
		{"network type gateway", riskRecord{Connection: "gateway"}, riskNone, "gateway"},
		{"network type with a flag", riskRecord{Tor: true, Score: 40, Level: "medium", Connection: "isp"}, riskFound, "isp"},
		{"flag, no score", riskRecord{Hosting: true, Connection: "mobile"}, riskUnknown, ""},
		{"bad score", riskRecord{Score: 150, Level: "high", Connection: "mobile"}, riskUnknown, ""},
		{"score only, no level", riskRecord{Score: 30, Connection: "mobile"}, riskUnknown, ""},
		{"hosting wins", riskRecord{Hosting: true, Score: 25, Level: "low", Connection: "residential"}, riskFound, ""},
		{"found", riskRecord{Hosting: true, Score: 25, Level: "low", Connection: "business"}, riskFound, ""},
		{"found, no hosting", riskRecord{Tor: true, Score: 40, Level: "medium", Connection: "business"}, riskFound, "business"},
	} {
		c.rec.norm()
		r, st := riskDecide(c.rec)
		if st != c.st || r.Connection != c.conn {
			t.Errorf("%s: got %v %q, want %v %q", c.name, st, r.Connection, c.st, c.conn)
		}
	}
	// an unknown value is dropped by norm: the record is then riskNone with no connection
	if c := connectionOf(riskRecord{Hosting: true, Connection: ""}, riskFound, "isp"); c != "hosting" {
		t.Errorf("hosting record under an isp network: %q", c)
	}
	if c := connectionOf(riskRecord{Connection: "mobile"}, riskNone, "isp"); c != "mobile" {
		t.Errorf("file value: %q", c)
	}
	// a hosting category cleared by the risk file (no hosting flag) is an isp; without a usable file the category stays
	if c := connectionOf(riskRecord{}, riskFound, "hosting"); c != "isp" {
		t.Errorf("cleared hosting category: %q", c)
	}
	// a network type of the new file wins over the category of the ASN (a business network made isp by many users)
	if c := connectionOf(riskRecord{Connection: "isp"}, riskNone, "business"); c != "isp" {
		t.Errorf("file type over the category: %q", c)
	}
	if c := connectionOf(riskRecord{Connection: "government"}, riskNone, "isp"); c != "government" {
		t.Errorf("file type over the category: %q", c)
	}
	if c := connectionOf(riskRecord{Connection: "gateway"}, riskNone, "hosting"); c != "gateway" {
		t.Errorf("gateway over the hosting category: %q", c)
	}
	if c := connectionOf(riskRecord{Connection: "isp"}, riskFound, "hosting"); c != "isp" {
		t.Errorf("hosting category cleared in the new file: %q", c)
	}
	// an old file has no value for the address: the category stays
	if c := connectionOf(riskRecord{}, riskNone, "business"); c != "business" {
		t.Errorf("old file keeps the category: %q", c)
	}
	if c := connectionOf(riskRecord{Connection: "residential"}, riskFound, "hosting"); c != "residential" {
		t.Errorf("cleared hosting category with a /24 value: %q", c)
	}
	if c := connectionOf(riskRecord{}, riskNone, "hosting"); c != "isp" {
		t.Errorf("address not in a loaded file: %q", c)
	}
	if c := connectionOf(riskRecord{KnownBot: "googlebot"}, riskFound, "hosting"); c != "hosting" {
		t.Errorf("known bot keeps the category: %q", c)
	}
	if c := connectionOf(riskRecord{Scanner: "censys"}, riskFound, "hosting"); c != "hosting" {
		t.Errorf("scanner keeps the category: %q", c)
	}
	if c := connectionOf(riskRecord{}, riskUnknown, "hosting"); c != "hosting" {
		t.Errorf("no usable file keeps the category: %q", c)
	}
	for k, v := range map[string]string{"residential": "Home connection", "mobile": "Mobile network", "business": "Business network", "education": "Education network", "isp": "ISP network", "government": "Government network", "gateway": "Company gateway"} {
		if connLabel[k] != v {
			t.Errorf("label %s = %q", k, connLabel[k])
		}
	}
	if connLabel["hosting"] != "" {
		t.Error("hosting has no row")
	}
}

func TestRiskFileWrongType(t *testing.T) {
	var buf strings.Builder
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)
	s := fixtureServer(t)
	s.useRisk("testdata/lookup-geo.mmdb") // a valid MMDB, but not a risk file
	if s.risk.status().Loaded {
		t.Fatal("wrong database_type was loaded")
	}
	if s.risk.sig == (fileSig{}) {
		t.Fatal("signature not saved on a refusal")
	}
	s.risk.lastErr = "" // a reopen would log again; the saved signature must stop it
	s.risk.reload()
	if n := strings.Count(buf.String(), "RISK_MMDB"); n != 1 {
		t.Errorf("log lines %d: %q", n, buf.String())
	}
	if s.riskPanelFor(netip.MustParseAddr("203.0.113.9"), "", "") != nil {
		t.Error("panel without a risk file")
	}
}

func TestUnannouncedAndHostingName(t *testing.T) {
	if !(&riskRecord{Unannounced: true}).flags() {
		t.Error("unannounced is a flag")
	}
	b, _ := json.Marshal(ipJSON{Hosting: true, Unannounced: true, Tor: true})
	if string(b) != `{"ip":"","hosting":true,"unannounced":true,"tor":true}` {
		t.Errorf("json %s", b)
	}
}

func TestCloudRecord(t *testing.T) {
	r := riskRecord{CloudProvider: "aws", CloudRegion: "eu-west-1"}
	r.norm()
	rec, st := riskDecide(r)
	if st != riskNone || rec.CloudProvider != "aws" || rec.CloudRegion != "eu-west-1" || rec.Score != 0 {
		t.Errorf("cloud only: %v %v", rec, st)
	}
	bad := riskRecord{CloudProvider: "acme", CloudRegion: "x"}
	bad.norm()
	if bad.CloudProvider != "" || bad.CloudRegion != "" {
		t.Errorf("unknown provider kept: %v", bad)
	}
	if _, st := riskDecide(bad); st != riskNone {
		t.Errorf("dropped cloud with key: %v", st)
	}
	if _, st := riskDecide(riskRecord{}); st != riskUnknown {
		t.Error("empty record must stay unknown")
	}
	nr := riskRecord{CloudProvider: "aws", CloudRegion: "Bad Region"}
	nr.norm()
	if nr.CloudProvider != "aws" || nr.CloudRegion != "" {
		t.Errorf("region pattern: %v", nr)
	}
	for k, v := range map[string]string{"linode": "Akamai (Linode)", "google": "Google Cloud", "azure": "Microsoft Azure"} {
		if cloudNames[k] != v {
			t.Errorf("%s: %s", k, cloudNames[k])
		}
	}
	b, _ := json.Marshal(ipJSON{Connection: "isp", CloudProvider: "aws", CloudRegion: "eu-west-1", Hosting: true})
	if string(b) != `{"ip":"","connection":"isp","cloud_provider":"aws","cloud_region":"eu-west-1","hosting":true}` {
		t.Errorf("json %s", b)
	}
}

// TestUnannouncedFromFixture reads the flag from the fixture file: the builder seeds
// it over public space no network row covers.
func TestUnannouncedFromFixture(t *testing.T) {
	s := riskServer(t)
	for _, ip := range []string{"8.8.8.8", "2001:4860::1"} {
		if b := get(s, "GET", "/json/"+ip).Body.String(); !strings.Contains(b, `"unannounced":true,"risk_score":20,"risk_level":"low","risk_reasons":["unannounced"]`) {
			t.Errorf("%s json: %s", ip, b)
		}
		p := s.riskPanelFor(netip.MustParseAddr(ip), "", "")
		if p == nil || p.Score != "20" || p.Class != "l" || len(p.Pairs) != 4 || p.Pairs[0].K != "Tor" || len(p.Why) != 1 {
			t.Errorf("%s panel: %+v", ip, p)
		}
		if b := get(s, "GET", "/?"+ip).Body.String(); !strings.Contains(b, `<span>Address space no network announces</span>`) {
			t.Errorf("%s page lacks the row", ip)
		}
	}
}

func TestAbuseRecord(t *testing.T) {
	r := riskRecord{Abuse: true, AbuseHits: 12, AbuseLastSeen: "2026-12-05"}
	r.norm()
	if !r.flags() {
		t.Error("abuse is a flag")
	}
	if p := riskPairs(r, "", "", nil); p[len(p)-1].K != "Abuse" || p[len(p)-1].V != "12 hits \u00b7 last 5 Dec" {
		t.Errorf("pairs %v", p)
	}
	bad := riskRecord{Abuse: true, AbuseHits: 3, AbuseLastSeen: "yesterday"}
	bad.norm()
	if bad.AbuseLastSeen != "" {
		t.Error("bad date kept")
	}
	b, _ := json.Marshal(ipJSON{Unannounced: true, Abuse: true, AbuseHits: 4, AbuseLastSeen: "2026-12-05", Tor: true})
	if string(b) != `{"ip":"","unannounced":true,"abuse":true,"abuse_hits":4,"abuse_last_seen":"2026-12-05","tor":true}` {
		t.Errorf("json %s", b)
	}
	b, _ = json.Marshal(ipJSON{Abuse: true, AbuseHits: 4, AbuseLastSeen: "2026-12-05", Tor: true})
	if string(b) != `{"ip":"","abuse":true,"abuse_hits":4,"abuse_last_seen":"2026-12-05","tor":true}` {
		t.Errorf("json old %s", b)
	}
	if o := (riskRecord{AbuseOld: true}); func() bool { o.norm(); return o.AbuseOld }() {
		t.Error("abuse_old kept without abuse")
	}
}

func TestParseSkipped(t *testing.T) {
	for in, want := range map[string]string{"": "", "botnet,tor": "botnet,tor", " tor , ,Bad,x y,abuse ": "abuse,tor", "a_b": "a_b"} {
		var got []string
		for k := range parseSkipped(in) {
			got = append(got, k)
		}
		sort.Strings(got)
		if strings.Join(got, ",") != want {
			t.Errorf("%q: %v", in, got)
		}
	}
}

// TestSkippedFlagsShowADash: a flag the build skipped is a dash, not "no"; a flag
// that is set still shows; /json is unchanged.
func TestSkippedFlagsShowADash(t *testing.T) {
	p := riskPairs(riskRecord{Botnet: true, BotnetFamily: "Qakbot"}, "", "", map[string]bool{"tor": true, "botnet": true, "abuse": true})
	var got []string
	for _, x := range p {
		got = append(got, x.K+"="+x.V)
	}
	if strings.Join(got, ";") != "Tor=\u2014;VPN=no;Botnet=Qakbot;Abuse=\u2014" {
		t.Errorf("%v", got)
	}
	s := riskServer(t)
	s.risk.mu.Lock()
	s.risk.skip = parseSkipped("botnet,tor")
	s.risk.mu.Unlock()
	b := get(s, "GET", "/?198.51.100.200").Body.String()
	for _, w := range []string{`<span>Tor <b class="mono">—</b></span>`, `<span>Botnet <b class="mono">—</b></span>`, `<span>Abuse <b class="mono">no</b></span>`} {
		if !strings.Contains(b, w) {
			t.Errorf("page lacks %s", w)
		}
	}
	if j := get(s, "GET", "/json/198.51.100.200").Body.String(); strings.Contains(j, `"tor":`) || strings.Contains(j, `"botnet":`) || !strings.Contains(j, `"risk_unknown_flags":["botnet","tor"]`) {
		t.Errorf("json %s", j)
	}
}

// TestSkippedFromFixtureFile opens the fixture whose metadata says skipped=botnet,tor
// through the real reload path.
func TestSkippedFromFixtureFile(t *testing.T) {
	s := fixtureServer(t)
	s.public = func(a netip.Addr) bool { return !a.IsLoopback() && !a.IsPrivate() }
	s.useRisk("testdata/lookup-risk-skipped.mmdb")
	if !s.risk.status().Loaded {
		t.Fatal("fixture not loaded")
	}
	sk := s.risk.skipped()
	// an old-style file (no "flags" key) knows only the flags before vpn: vpn is unknown too
	if len(sk) != 3 || !sk["botnet"] || !sk["tor"] || !sk["vpn"] {
		t.Fatalf("skip set %v", sk)
	}
	const ip = "198.51.100.200" // no Tor or botnet record
	b := get(s, "GET", "/?"+ip).Body.String()
	for _, w := range []string{`<span>Tor <b class="mono">—</b></span>`, `<span>Botnet <b class="mono">—</b></span>`, `<span>Abuse <b class="mono">no</b></span>`} {
		if !strings.Contains(b, w) {
			t.Errorf("page lacks %s", w)
		}
	}
	if j := get(s, "GET", "/json/"+ip).Body.String(); strings.Contains(j, `"tor":`) || strings.Contains(j, `"botnet":`) || !strings.Contains(j, `"risk_unknown_flags":["botnet","tor","vpn"]`) {
		t.Errorf("json %s", j)
	}
}

// TestVPNPair: the VPN pair is the provider's display name, Yes without one or for an unknown
// slug, no when not flagged, and a dash when the build skipped the flag.
func TestVPNPair(t *testing.T) {
	vpn := func(rec riskRecord, skipped map[string]bool) string {
		rec.norm()
		for _, x := range riskPairs(rec, "", "", skipped) {
			if x.K == "VPN" {
				return x.V
			}
		}
		return "missing"
	}
	for want, got := range map[string]string{
		"Mullvad":                 vpn(riskRecord{VPN: true, VPNProvider: "mullvad"}, nil),
		"Private Internet Access": vpn(riskRecord{VPN: true, VPNProvider: "pia"}, nil),
		"Proton VPN":              vpn(riskRecord{VPN: true, VPNProvider: "protonvpn"}, nil),
		"yes":                     vpn(riskRecord{VPN: true}, nil),
		"yes ":                    vpn(riskRecord{VPN: true, VPNProvider: "newvpn"}, nil) + " ",
		"no":                      vpn(riskRecord{}, nil),
		"\u2014":                  vpn(riskRecord{}, map[string]bool{"vpn": true}),
		"Surfshark":               vpn(riskRecord{VPN: true, VPNProvider: "surfshark"}, map[string]bool{"vpn": true}),
		"yes  ":                   vpn(riskRecord{VPN: true, VPNProvider: "<b>x</b>"}, nil) + "  ",
	} {
		if strings.TrimSpace(want) != strings.TrimSpace(got) {
			t.Errorf("want %q got %q", want, got)
		}
	}
	for _, n := range []string{"airvpn", "ivpn", "mullvad", "nordvpn", "ovpn", "pia", "protonvpn", "riseupvpn", "surfshark", "windscribe", "cyberghost", "expressvpn", "fastestvpn", "privado", "privatevpn", "purevpn", "slickvpn", "torguard", "vpnsecure", "vyprvpn", "ipvanish"} {
		if vpnNames[n] == "" {
			t.Errorf("no display name for %s", n)
		}
	}
}

// TestUnknownFlags: a band flag that is skipped or missing from the file's "flags" list is
// unknown (a dash); a file with no list knows only Tor, Botnet and Abuse.
func TestUnknownFlags(t *testing.T) {
	join := func(m map[string]bool) string {
		var l []string
		for k := range m {
			l = append(l, k)
		}
		sort.Strings(l)
		return strings.Join(l, ",")
	}
	for _, c := range []struct{ skipped, flags, want string }{
		{"", "", "vpn"},        // old file
		{"tor", "", "tor,vpn"}, // old file with a skipped flag
		{"", "abuse,botnet,cloud,connection,hosting,relay,tor,unannounced,vpn", ""}, // new file
		{"vpn", "abuse,botnet,tor,vpn", "vpn"},                                      // skipped in a new file
		{"", "abuse,botnet,tor", "vpn"},                                             // a list without vpn
		{"", "hosting", "abuse,botnet,tor,vpn"},                                     // a list with none of the band flags
	} {
		if got := join(withUnknownFlags(parseSkipped(c.skipped), c.flags)); got != c.want {
			t.Errorf("skipped %q flags %q: got %q, want %q", c.skipped, c.flags, got, c.want)
		}
	}
	// through the page: the regenerated fixtures say they know vpn, the old-style one does not
	s := riskServer(t)
	if sk := s.risk.skipped(); sk["vpn"] {
		t.Errorf("new fixture: %v", sk)
	}
	if b := get(s, "GET", "/?198.51.100.200").Body.String(); !strings.Contains(b, `<span>VPN <b class="mono">no</b></span>`) {
		t.Error("new file: no VPN no")
	}
	old := fixtureServer(t)
	old.useRisk("testdata/lookup-risk-skipped.mmdb")
	if b := get(old, "GET", "/?198.51.100.200").Body.String(); !strings.Contains(b, `<span>VPN <b class="mono">—</b></span>`) || strings.Contains(b, `<span>VPN <b class="mono">no</b></span>`) {
		t.Error("old file: VPN is not a dash")
	}
}

// TestAttackerPair: the Attacker pair exists only when flagged, after Private Relay and before Tor.
func TestAttackerPair(t *testing.T) {
	get := func(rec riskRecord) string {
		rec.norm()
		var l []string
		for _, x := range riskPairs(rec, "", "", nil) {
			l = append(l, x.K+"="+x.V)
		}
		return strings.Join(l, ";")
	}
	for want, got := range map[string]string{
		"Tor=no;VPN=no;Botnet=no;Abuse=no":                                       get(riskRecord{}),
		"Private Relay=yes;Attacker=on 3 lists;Tor=no;VPN=no;Botnet=no;Abuse=no": get(riskRecord{Relay: true, Attacker: true, AttackerLists: 3}),
		"Attacker=on 1 list;Tor=no;VPN=no;Botnet=no;Abuse=no":                    get(riskRecord{Attacker: true, AttackerLists: 1}),
		"Attacker=yes;Tor=no;VPN=no;Botnet=no;Abuse=no":                          get(riskRecord{Attacker: true}),
	} {
		if want != got {
			t.Errorf("want %q got %q", want, got)
		}
	}
	// never a dash or a no pair when the file knows no attacker flag
	if got := get(riskRecord{AttackerLists: 4}); strings.Contains(got, "Attacker") {
		t.Errorf("pair without the flag: %s", got)
	}
}

// TestBotNames pins the slugs and kinds: they are copies of mmdbbuilder riskBotOrder and riskBots.
func TestBotNames(t *testing.T) {
	var got []string
	for _, slug := range strings.Fields("googlebot google-special google-fetcher bingbot gptbot oai-searchbot oai-adsbot chatgpt-user applebot perplexitybot perplexity-user duckduckbot claudebot ccbot ahrefsbot mojeekbot seznambot yahoo-crawler mistralai-index mistralai-user amazonbot amzn-user amzn-searchbot") {
		b, ok := botNames[slug]
		if !ok || b.name == "" {
			t.Errorf("%s missing", slug)
		}
		got = append(got, slug+":"+b.kind)
	}
	if len(botNames) != 23 {
		t.Errorf("%d bots", len(botNames))
	}
	want := "googlebot:crawler google-special:crawler google-fetcher:user bingbot:crawler gptbot:crawler oai-searchbot:crawler oai-adsbot:crawler chatgpt-user:user applebot:crawler perplexitybot:crawler perplexity-user:user duckduckbot:crawler claudebot:crawler ccbot:crawler ahrefsbot:crawler mojeekbot:crawler seznambot:crawler yahoo-crawler:crawler mistralai-index:crawler mistralai-user:user amazonbot:crawler amzn-user:user amzn-searchbot:crawler"
	if strings.Join(got, " ") != want {
		t.Errorf("bots %v", got)
	}
}

func TestBotRecord(t *testing.T) {
	// a record with only a bot is "no risk found", carrying the bot (the table decides the kind)
	r := riskRecord{KnownBot: "google-fetcher", KnownBotKind: "crawler"}
	r.norm()
	rec, st := riskDecide(r)
	if st != riskNone || rec.KnownBot != "google-fetcher" || rec.KnownBotKind != "user" || rec.Score != 0 {
		t.Errorf("bot only: %+v %v", rec, st)
	}
	// an unknown slug is dropped; the record is still the "information only" kind of none
	bad := riskRecord{KnownBot: "evilbot", KnownBotKind: "crawler"}
	bad.norm()
	if rec, st := riskDecide(bad); st != riskNone || rec.KnownBot != "" || rec.KnownBotKind != "" {
		t.Errorf("unknown slug: %+v %v", rec, st)
	}
	// a bot with a usable score keeps the bot
	f := riskRecord{KnownBot: "gptbot", Attacker: true, Score: 60, Level: "medium", Reasons: []string{"attacker"}}
	f.norm()
	if rec, st := riskDecide(f); st != riskFound || rec.KnownBot != "gptbot" || rec.KnownBotKind != "crawler" {
		t.Errorf("bot and attacker: %+v %v", rec, st)
	}
	// a bot record with a flag but no score is unusable, as for every other key
	if _, st := riskDecide(riskRecord{KnownBot: "gptbot", Attacker: true}); st != riskUnknown {
		t.Errorf("flag without score: %v", st)
	}
}

// TestBotPair: the Bot pair is after Cloud and before Hosting, only when set; a user fetcher says so.
func TestBotPair(t *testing.T) {
	get := func(rec riskRecord) string {
		rec.norm()
		var l []string
		for _, x := range riskPairs(rec, "", "Acme", nil) {
			l = append(l, x.K+"="+x.V)
		}
		return strings.Join(l, ";")
	}
	const tail = ";Tor=no;VPN=no;Botnet=no;Abuse=no"
	for _, c := range []struct {
		rec  riskRecord
		want string
	}{
		{riskRecord{}, "Tor=no;VPN=no;Botnet=no;Abuse=no"},
		{riskRecord{KnownBot: "bingbot"}, "Bot=Bingbot" + tail},
		{riskRecord{KnownBot: "perplexity-user"}, "Bot=Perplexity-User (user fetch)" + tail},
		{riskRecord{KnownBot: "googlebot", CloudProvider: "aws", Hosting: true}, "Cloud=AWS;Bot=Googlebot;Hosting=Acme" + tail},
		{riskRecord{KnownBot: "nosuchbot"}, "Tor=no;VPN=no;Botnet=no;Abuse=no"},
		{riskRecord{KnownBot: "gptbot", Attacker: true}, "Bot=GPTBot;Attacker=yes" + tail},
	} {
		if got := get(c.rec); got != c.want {
			t.Errorf("%+v: got %q, want %q", c.rec, got, c.want)
		}
	}
}

// TestLlmsBots: llms.txt names the two keys, every slug, the score rule and the credit line.
func TestLlmsBots(t *testing.T) {
	s, _ := asnServer(t)
	llms := get(s, "GET", "/llms.txt").Body.String()
	for slug := range botNames {
		if !strings.Contains(llms, "`"+slug+"`") {
			t.Errorf("llms.txt lacks %s", slug)
		}
	}
	for _, want := range []string{"`known_bot`, `known_bot_kind`", "A known bot is not a risk", "`risk_score` is 0", "crawler ranges published by their operators (Google: CC BY 4.0)"} {
		if !strings.Contains(llms, want) {
			t.Errorf("llms.txt lacks %q", want)
		}
	}
}

func TestRiskWhyRows(t *testing.T) {
	str := func(r riskRecord) string {
		var o []string
		for _, w := range riskWhyRows(r, "Acme") {
			o = append(o, strings.TrimSpace(w.Pts+"|"+w.Text+"|"+w.Detail))
		}
		return strings.Join(o, "; ")
	}
	cases := []struct {
		r    riskRecord
		want string
	}{
		{riskRecord{Score: 85, Abuse: true, AbuseHits: 182848, AbuseLastSeen: "2026-10-15", AbuseOld: true, Hosting: true, Reasons: []string{"abuse", "hosting"}}, "80|Attacked our trap pages 182,848 times|last on 15 Oct, over 30 days ago; +5|Hosting network|Acme"},
		{riskRecord{Score: 60, Abuse: true, AbuseHits: 1, Reasons: []string{"abuse"}}, "60|Attacked our trap pages 1 time|"},
		{riskRecord{Score: 40, Abuse: true, AbuseOld: true, Reasons: []string{"abuse"}}, "40|Attacked our trap pages|over 30 days ago"},
		{riskRecord{Score: 70, Tor: true, TorExit: true, Reasons: []string{"tor"}}, "70|Tor exit relay|"},
		{riskRecord{Score: 45, VPN: true, VPNProvider: "mullvad", Hosting: true, Reasons: []string{"vpn", "hosting"}}, "40|VPN|Mullvad; +5|Hosting network|Acme"},
		{riskRecord{Score: 35, Unannounced: true, Relay: true, Reasons: []string{"relay", "unannounced"}}, "30|Apple Private Relay|; +5|Address space no network announces|"},
		{riskRecord{Score: 65, Attacker: true, AttackerLists: 10, Hosting: true, Reasons: []string{"attacker", "hosting"}}, "60|On 10 attacker blocklists|; +5|Hosting network|Acme"},
		{riskRecord{Score: 60, Attacker: true, AttackerLists: 1, Reasons: []string{"attacker"}}, "60|On 1 attacker blocklist|"},
		{riskRecord{Score: 100, Botnet: true, BotnetFamily: "Qakbot", Reasons: []string{"botnet"}}, "100|Botnet control server|Qakbot"},
		{riskRecord{Score: 100, Botnet: true, Hosting: true, Reasons: []string{"botnet", "hosting"}}, "100|Botnet control server|; +5|Hosting network|Acme"},
		{riskRecord{Score: 100, Abuse: true, Reasons: []string{"abuse", "tor", "relay", "hosting"}}, "|Attacked our trap pages|; |Tor relay|; |Apple Private Relay|; |Hosting network|Acme"},
		{riskRecord{Score: 100, Abuse: true, Reasons: []string{"abuse", "tor", "relay", "hosting", "vpn"}}, "80|Attacked our trap pages|; +5|Tor relay|; +5|Apple Private Relay|; +5|Hosting network|Acme; +5|VPN|"},
		{riskRecord{Score: 5, Reasons: []string{"hosting", "relay", "x_y"}}, "|Hosting network|Acme; |Apple Private Relay|; |x y|"},
		{riskRecord{Score: 90, clipped: true, Reasons: []string{"botnet"}}, "|Botnet control server|"},
	}
	for i, c := range cases {
		if got := str(c.r); got != c.want {
			t.Errorf("case %d: %q, want %q", i, got, c.want)
		}
	}
}

func TestRiskPanelWithReasons(t *testing.T) {
	s := riskServer(t)
	p := s.riskPanelFor(netip.MustParseAddr("203.0.113.5"), "isp", "Acme")
	if p == nil || len(p.Why) == 0 {
		t.Fatalf("%+v", p)
	}
	for _, x := range p.Pairs {
		if x.Tick || x.K == "Hosting" {
			t.Errorf("pair %+v stays", x)
		}
	}
}

func TestRiskNeighbours(t *testing.T) {
	s := riskServer(t)
	// a flagged address: the count before the score, the score as without the key
	b := get(s, "GET", "/json/198.18.7.3").Body.String()
	if !strings.Contains(b, `"attacker_lists":5,"network_flagged":5,"risk_score":70,"risk_level":"high"`) {
		t.Errorf("flagged: %s", b)
	}
	// an unflagged address: score 0, level none, and the key
	b = get(s, "GET", "/json/198.18.7.9").Body.String()
	if !strings.Contains(b, `"network_flagged":5,"risk_score":0,"risk_level":"none"`) {
		t.Errorf("unflagged: %s", b)
	}
	// a /24 without the key
	if b = get(s, "GET", "/json/198.51.100.200").Body.String(); strings.Contains(b, "network_flagged") {
		t.Errorf("no key: %s", b)
	}
	// the panel pair sits after Attacker and before Tor, with and without reasons
	for ip, reasons := range map[string]bool{"198.18.7.3": true, "198.18.7.9": false} {
		pg := get(s, "GET", "/?"+ip).Body.String()
		i, j := strings.Index(pg, "Neighbours"), strings.Index(pg, "<span>Tor ")
		if i < 0 || j < i || !strings.Contains(pg, `<span>Neighbours <b class="mono">5 of 256 flagged</b></span>`) {
			t.Errorf("%s panel: neighbours at %d, tor at %d", ip, i, j)
		}
		if reasons != strings.Contains(pg, `class="rw"`) {
			t.Errorf("%s reasons layout", ip)
		}
	}
	// values outside 5 to 256 are dropped
	for _, n := range []uint16{0, 4, 257} {
		r := riskRecord{NetworkFlagged: n}
		r.norm()
		if r.NetworkFlagged != 0 {
			t.Errorf("%d kept", n)
		}
	}
	if rec, st := riskDecide(riskRecord{NetworkFlagged: 9, hasConn: true}); st != riskNone || rec.NetworkFlagged != 9 {
		t.Errorf("only the key: %+v %v", rec, st)
	}
}
