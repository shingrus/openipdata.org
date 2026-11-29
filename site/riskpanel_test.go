package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net/netip"
	"os"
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
		{"203.0.113.18", []string{"connection", "hosting", "relay", "risk_score", "risk_level", "risk_reasons"}, `"relay":true,"risk_score":35,"risk_level":"low"`},
		{"198.51.100.70", []string{"cloud_provider", "cloud_region", "risk_score", "risk_level"}, `"cloud_provider":"aws","cloud_region":"eu-west-1","risk_score":0,"risk_level":"none"`},
		{"198.51.100.100", []string{"cloud_provider", "risk_score", "risk_level"}, `"cloud_provider":"cloudflare","risk_score":0,"risk_level":"none"`},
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
	// No risk file: no key.
	nf := fixtureServer(t)
	if b := get(nf, "GET", "/json/203.0.113.9").Body.String(); strings.Contains(b, "risk") || strings.Contains(b, "hosting") || strings.Contains(b, "tor") {
		t.Errorf("no file: %s", b)
	}
	// The key names are in the order of the struct, which llms.txt lists.
	want := "cloud_provider,cloud_region,hosting,unannounced,abuse,abuse_hits,abuse_last_seen,tor,tor_exit,relay,botnet,botnet_family,risk_score,risk_level,risk_reasons"
	if got := strings.Join(ipJSONFields[len(ipJSONFields)-15:], ","); got != want {
		t.Errorf("fields %s", got)
	}
}

func TestRiskPanel(t *testing.T) {
	s := riskServer(t)
	lamps := func(on int) string {
		l := []string{"<i></i>", "<i></i>", "<i></i>"}
		if on >= 0 {
			l[on] = `<i class="on"></i>`
		}
		return `<span class="tl" aria-hidden="true">` + strings.Join(l, "") + `</span>`
	}
	rows := func(kv ...string) string {
		if len(kv) == 0 {
			return ""
		}
		r := "<dl>\n"
		for i := 0; i < len(kv); i += 2 {
			r += "<div><dt>" + kv[i] + "</dt><dd>" + kv[i+1] + "</dd></div>\n"
		}
		return r + "</dl>"
	}
	for _, c := range []struct {
		ip, class string
		on        int
		score     string
		line      string
		rows      string
	}{
		{"203.0.113.9", "h", 0, `75<i>/100</i>`, "High risk", rows("Tor", "Exit relay", "Hosting", "Example Net")},
		{"203.0.113.10", "h", 0, `100<i>/100</i>`, "High risk", rows("Hosting", "Example Net", "Botnet", "Cobalt Strike")},
		{"203.0.113.12", "m", 1, `45<i>/100</i>`, "Medium risk", rows("Tor", "Relay", "Hosting", "Example Net")},
		{"203.0.113.11", "l", 2, `25<i>/100</i>`, "Low risk", rows("Hosting", "Example Net")},
		{"203.0.113.18", "l", 2, `35<i>/100</i>`, "Low risk", rows("Hosting", "Example Net", "Private Relay", "Yes")},
		{"198.51.100.200", "l", 2, `0<i>/100</i>`, "No risk found", rows()},
		{"198.51.100.70", "l", 2, `0<i>/100</i>`, "No risk found", rows("Cloud", "AWS \u00b7 eu-west-1")},
		{"198.51.100.100", "l", 2, `0<i>/100</i>`, "No risk found", rows("Cloud", "Cloudflare")},
	} {
		for name, b := range map[string]string{
			"lookup":  get(s, "GET", "/?"+c.ip).Body.String(),
			"visitor": fromPeer(s, "/", "127.0.0.1:1", "X-Real-IP", c.ip).Body.String(),
		} {
			cls := "rk " + c.class
			want := `<section class="panel">
<div class="head"><h2>Risk</h2></div>
<div class="` + cls + `">
` + lamps(c.on) + `
<div><span class="num">` + c.score
			if !strings.Contains(b, want) {
				t.Errorf("%s %s: no panel head with %q", name, c.ip, c.score)
				continue
			}
			if strings.Contains(b[strings.Index(b, "<h2>Risk</h2>"):], "<dd>—</dd>") && c.rows != "" {
				t.Errorf("%s %s: a dash row", name, c.ip)
			}
			if c.rows == "" {
				r := b[strings.Index(b, "<h2>Risk</h2>"):]
				r = r[:strings.Index(r, "</section>")]
				if strings.Contains(r, "<dl>") {
					t.Errorf("%s %s: rows in the no-record panel: %s", name, c.ip, r)
				}
			}
			for _, x := range []string{`<span class="lab">` + c.line + `</span>`, c.rows} {
				if !strings.Contains(b, x) {
					t.Errorf("%s %s lacks %s", name, c.ip, x)
				}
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
		"status":      get(s, "GET", "/status").Body.String(),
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
	b := get(s, "GET", "/status").Body.String()
	if !strings.Contains(b, "<h2>lookup-risk.mmdb</h2>") {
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
	if b := get(s, "GET", "/json/"+found.String()).Body.String(); strings.Contains(b, "risk") {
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
	for k, v := range map[string]string{"residential": "Home connection", "mobile": "Mobile network", "business": "Business network", "education": "Education network", "isp": "ISP network", "government": "Government network"} {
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
	rows := riskRows(riskRecord{Hosting: true, Unannounced: true, Botnet: true}, "Acme Cloud <b>")
	want := []kv{{K: "Hosting", V: "Acme Cloud <b>"}, {K: "Unannounced", V: "Yes"}, {K: "Botnet", V: "Yes"}}
	if fmt.Sprint(rows) != fmt.Sprint(want) {
		t.Errorf("rows %v", rows)
	}
	if r := riskRows(riskRecord{Hosting: true}, ""); len(r) != 1 || r[0].V != "Yes" {
		t.Errorf("unknown name: %v", r)
	}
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
		if p == nil || p.Score != "20" || p.Class != "l" || len(p.Rows) != 1 || p.Rows[0].K != "Unannounced" || p.Rows[0].V != "Yes" {
			t.Errorf("%s panel: %+v", ip, p)
		}
		if b := get(s, "GET", "/?"+ip).Body.String(); !strings.Contains(b, "<dt>Unannounced</dt><dd>Yes</dd>") {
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
	rows := riskRows(r, "")
	if len(rows) != 1 || rows[0].K != "Abuse" || rows[0].V != "Probed our traps \u00b7 12 hits \u00b7 last 5 Dec 2026" {
		t.Errorf("rows %v", rows)
	}
	one := riskRows(riskRecord{Abuse: true, AbuseHits: 1}, "")
	if one[0].V != "Probed our traps \u00b7 1 hit" {
		t.Errorf("one hit: %v", one)
	}
	bad := riskRecord{Abuse: true, AbuseHits: 3, AbuseLastSeen: "yesterday"}
	bad.norm()
	if bad.AbuseLastSeen != "" {
		t.Error("bad date kept")
	}
	// Order: after Unannounced, before Botnet.
	all := riskRows(riskRecord{Unannounced: true, Abuse: true, Botnet: true}, "")
	if len(all) != 3 || all[0].K != "Unannounced" || all[1].K != "Abuse" || all[2].K != "Botnet" {
		t.Errorf("order %v", all)
	}
	b, _ := json.Marshal(ipJSON{Unannounced: true, Abuse: true, AbuseHits: 4, AbuseLastSeen: "2026-12-05", Tor: true})
	if string(b) != `{"ip":"","unannounced":true,"abuse":true,"abuse_hits":4,"abuse_last_seen":"2026-12-05","tor":true}` {
		t.Errorf("json %s", b)
	}
}
