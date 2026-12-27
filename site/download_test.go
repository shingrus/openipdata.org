package main

// Tests of /download and /llms.txt.

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http/httptest"
	"net/netip"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/oschwald/maxminddb-golang/v2"
)

func TestDownloadPage(t *testing.T) {
	s, _ := asnServer(t)
	w := get(s, "GET", "/download")
	body := w.Body.String()
	if w.Code != 200 || w.Header().Get("Cache-Control") != edgeCache || w.Header().Get("Content-Type") != "text/html; charset=utf-8" {
		t.Fatalf("%d %v", w.Code, w.Header())
	}
	t.Logf("rendered size: %d bytes", len(body))
	for _, want := range []string{
		"<title>" + downloadTitle + "</title>",
		`<meta name="description" content="` + downloadDesc + `">`,
		`<link rel="canonical" href="https://openipdata.org/download">`,
		"<h1>IP geolocation database download</h1>", "City level. CC0. No sign-up.",
		`<a href="https://github.com/shingrus/openipdata.org/releases/latest/download/openipdata-org-ip2geo.mmdb">openipdata-org-ip2geo.mmdb</a>`,
		`<a href="https://github.com/shingrus/openipdata.org/releases/latest/download/openipdata-org-ip2asn.mmdb">openipdata-org-ip2asn.mmdb</a>`,
		`<a href="https://github.com/shingrus/openipdata.org/releases/latest/download/asn-openipdata.sqlite3">asn-openipdata.sqlite3</a>`,
		"<h2>Use it</h2>", "<h2>Fields and licence</h2>",
		`<p class="note">Node.js and Python packages: <a href="https://www.npmjs.com/package/openipdata">npm</a> · <a href="https://pypi.org/project/openipdata/">PyPI</a></p>`,
		`<label for="ex-0">Prompt for a coding agent</label><label for="ex-1">Python</label><label for="ex-2">Node.js</label><label for="ex-3">Go</label>`,
		`<input type="radio" name="ex" id="ex-0" checked><input type="radio" name="ex" id="ex-1"><input type="radio" name="ex" id="ex-2"><input type="radio" name="ex" id="ex-3">`,
		`<tr><td class="mono">ip2geo</td><td>` + geoFields + `</td></tr>`, `<tr><td class="mono">ip2asn</td><td>` + asnFields + `</td></tr>`,
		"Rebuilt twice a day. Sources: " + sourcesList + ".",
		alsoLine("download"), `<a href="https://www.geonames.org/">GeoNames (CC BY 4.0)</a>`, `<a href="https://creativecommons.org/publicdomain/zero/1.0/">Licence: CC0 1.0</a>`,
		"country.iso_code, country.names.en, city.names.en, location.latitude, location.longitude, city_source", "GeoLite2-City layout", `value=""`,
		`<footer class="foot"><div><b>Data</b><a href="/download">Download</a><a href="/api">API</a><a href="/mcp">MCP</a><a href="/bulk-ip-lookup">Bulk lookup</a></div><div><b>Lists</b><a href="/ip-ranges-by-country">IP ranges</a><a href="/top-asn-by-ip-address">Networks</a><a href="/top-organizations-by-ip-address">Organizations</a><a href="/list-of-countries-by-ipv4-allocation">Countries</a></div><div><b>About</b><a href="/geolite2-alternative">vs GeoLite2</a><a href="/blog">Blog</a></div></footer>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	if strings.Contains(body, `content="noindex"`) {
		t.Error("noindex")
	}
	// Four copy buttons, hidden until panel.js runs; the script is on the page.
	if n := strings.Count(body, `<button class="cp" type="button" hidden`); n != 4 {
		t.Errorf("%d copy buttons", n)
	}
	if n := strings.Count(body, `<div class="tabs">`); n != 1 || strings.Count(body, `<div class="tp">`) != 4 {
		t.Errorf("%d tab groups, %d panes", n, strings.Count(body, `<div class="tp">`))
	}
	if !strings.Contains(body, panelJS[:40]) {
		t.Error("no panel.js")
	}
	// The fixtures have no real build time of the files: the table has the files' sizes or dashes only.
	if !regexp.MustCompile(`<td class="n">[0-9.]+ MB</td>`).MatchString(body) {
		t.Error("no size")
	}
	// Same policy as every page with panel.js; the data block needs no hash.
	if got, want := w.Header().Get("Content-Security-Policy"), s.pageCSP(false, false, true, false); got != want {
		t.Errorf("CSP %q, want %q", got, want)
	}
	if got := get(s, "GET", "/?203.0.113.9").Header().Get("Content-Security-Policy"); got == w.Header().Get("Content-Security-Policy") {
		t.Log("lookup page has the same policy (no panel script there)")
	}
	if w := get(s, "HEAD", "/download"); w.Code != 200 || w.Body.Len() != 0 {
		t.Errorf("HEAD %d %d", w.Code, w.Body.Len())
	}
	if w := get(s, "POST", "/download"); w.Code != 405 {
		t.Errorf("POST %d", w.Code)
	}
}

func TestDownloadJSONLD(t *testing.T) {
	s, _ := asnServer(t)
	body := get(s, "GET", "/download").Body.String()
	m := regexp.MustCompile(`(?s)<script type="application/ld\+json">(.*?)</script>`).FindStringSubmatch(body)
	if m == nil {
		t.Fatal("no JSON-LD")
	}
	var d struct {
		Context, Type, Name, URL, License string
		IsAccessibleForFree               bool
		DateModified                      string
		Creator                           struct{ Type, Name string }
		Distribution                      []struct {
			Type           string `json:"@type"`
			ContentURL     string `json:"contentUrl"`
			EncodingFormat string `json:"encodingFormat"`
		}
	}
	d.Context = ""
	raw := map[string]any{}
	if err := json.Unmarshal([]byte(m[1]), &raw); err != nil {
		t.Fatalf("not JSON: %v", err)
	}
	b, _ := json.Marshal(raw)
	json.Unmarshal(b, &d)
	if raw["@type"] != "Dataset" || raw["@context"] != "https://schema.org" || raw["license"] != cc0URL || raw["isAccessibleForFree"] != true || raw["url"] != "https://openipdata.org/download" {
		t.Errorf("fields %v", raw)
	}
	if len(d.Distribution) != 3 || !strings.HasSuffix(d.Distribution[0].ContentURL, "/openipdata-org-ip2geo.mmdb") || d.Distribution[2].EncodingFormat == "" {
		t.Errorf("distribution %+v", d.Distribution)
	}
	if strings.Count(body, "<script type=\"application/ld+json\">") != 1 || strings.Contains(m[1], "<") {
		t.Error("data block")
	}
	// A page without data blocks has none.
	if strings.Contains(get(s, "GET", "/ss").Body.String(), "ld+json") {
		t.Error("JSON-LD on the status page")
	}
}

func TestDownloadWithoutFiles(t *testing.T) {
	s, err := newServer("", "", "")
	if err != nil {
		t.Fatal(err)
	}
	w := get(s, "GET", "/download")
	body := w.Body.String()
	if w.Code != 200 {
		t.Fatalf("%d", w.Code)
	}
	if n := strings.Count(body, `<td class="n">—</td><td class="n">—</td>`); n != 3 {
		t.Errorf("%d dash rows", n)
	}
	var raw map[string]any
	m := regexp.MustCompile(`(?s)<script type="application/ld\+json">(.*?)</script>`).FindStringSubmatch(body)
	if m == nil || json.Unmarshal([]byte(m[1]), &raw) != nil {
		t.Fatal("JSON-LD")
	}
	if _, ok := raw["dateModified"]; ok {
		t.Error("made-up dateModified")
	}
}

func TestDownloadDateOfLoadedFile(t *testing.T) {
	s, err := newServer("testdata/stamped.mmdb", "", "")
	if err != nil {
		t.Fatal(err)
	}
	st := s.geo.status()
	if st.Built.IsZero() {
		t.Skip("fixture has no build time")
	}
	body := get(s, "GET", "/download").Body.String()
	if !strings.Contains(body, st.Built.UTC().Format("2 Jan 2006")) || !strings.Contains(body, `"dateModified":"`+st.Built.UTC().Format("2006-01-02")+`"`) {
		t.Errorf("no build date %v", st.Built)
	}
}

// The code blocks use the field names the builder writes; the Go example must
// read a real record with the reader this module uses.
func TestDownloadExamples(t *testing.T) {
	for _, f := range []string{"country.iso_code", "country.names.en", "city.names.en", "location.latitude", "location.longitude", "autonomous_system_number", "autonomous_system_organization"} {
		if !strings.Contains(promptText, f) {
			t.Errorf("field %s missing in the prompt", f)
		}
	}
	for _, f := range []string{"iso_code", "names", "en", "country", "city", "location", "latitude", "longitude"} {
		if !strings.Contains(goText, `maxminddb:"`+f+`"`) {
			t.Errorf("tag %s missing in the Go example", f)
		}
	}
	for _, line := range []string{"pip install openipdata", "openipdata.download()", `openipdata.lookup("8.8.8.8")`, "pip install geoip2", "import geoip2.database", "d = openipdata.default_dir()", `geoip2.database.Reader(d / "openipdata-org-ip2geo.mmdb")`, "g.city(", `geoip2.database.Reader(d / "openipdata-org-ip2asn.mmdb")`, "g.asn("} {
		if !strings.Contains(pythonText, line) {
			t.Errorf("python example lacks %q", line)
		}
	}
	for _, line := range []string{"npm i openipdata", `import { download, lookup } from "openipdata";`, "await download();", `await lookup("8.8.8.8")`, "r?.country?.iso_code"} {
		if !strings.Contains(nodeText, line) {
			t.Errorf("node example lacks %q", line)
		}
	}
	for _, line := range []string{"pip install openipdata", "npm i openipdata"} {
		if !strings.Contains(promptText, line) {
			t.Errorf("prompt lacks %q", line)
		}
	}
	// The struct of the Go example, as in goText.
	type Place struct {
		Country struct {
			ISO   string `maxminddb:"iso_code"`
			Names struct {
				EN string `maxminddb:"en"`
			} `maxminddb:"names"`
		} `maxminddb:"country"`
		City struct {
			Names struct {
				EN string `maxminddb:"en"`
			} `maxminddb:"names"`
		} `maxminddb:"city"`
		Location struct {
			Latitude  *float64 `maxminddb:"latitude"`
			Longitude *float64 `maxminddb:"longitude"`
		} `maxminddb:"location"`
	}
	db, err := maxminddb.Open("testdata/lookup-geo.mmdb")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var p Place
	if err := db.Lookup(netip.MustParseAddr("203.0.113.9")).Decode(&p); err != nil {
		t.Fatal(err)
	}
	if p.Country.ISO != "PT" || p.City.Names.EN != "Lisbon" || p.Location.Latitude == nil || p.Location.Longitude == nil {
		t.Errorf("record %+v", p)
	}
	for _, line := range []string{
		"db, err := maxminddb.Open(", "defer db.Close()", "db.Lookup(netip.MustParseAddr(", ".Decode(&p)", `"github.com/oschwald/maxminddb-golang/v2"`,
	} {
		if !strings.Contains(goText, line) {
			t.Errorf("example lacks %q", line)
		}
	}
	if !strings.Contains(promptText, "autonomous_system_organization") || !strings.Contains(promptText, "any field can be absent (often the city and the coordinates)") {
		t.Error("asn fields")
	}
}

// The files are never sold as a drop-in replacement for GeoLite2.
func TestNoDropInClaim(t *testing.T) {
	s, _ := asnServer(t)
	for _, target := range []string{"/download", "/llms.txt"} {
		if body := strings.ToLower(get(s, "GET", target).Body.String()); strings.Contains(body, "drop-in") || strings.Contains(body, "replacement") {
			t.Errorf("%s makes a drop-in claim", target)
		}
	}
	for _, text := range []string{promptText, pythonText, nodeText, goText} {
		if l := strings.ToLower(text); strings.Contains(l, "drop-in") || strings.Contains(l, "replacement") {
			t.Error("a drop-in claim in an example")
		}
	}
}

func TestLLMsTxt(t *testing.T) {
	s, _ := asnServer(t)
	w := get(s, "GET", "/llms.txt")
	body := w.Body.String()
	if w.Code != 200 || w.Header().Get("Content-Type") != "text/plain; charset=utf-8" || w.Header().Get("Cache-Control") != "public, max-age=3600" {
		t.Fatalf("%d %v", w.Code, w.Header())
	}
	for _, want := range []string{
		"# openipdata.org\n", "\n> ", "## Quick start (agents, LLMs)\n", "\ncurl -sL https://openipdata.org/json  ", "Fields: `ip`, `continent_code`,", "A field is absent when unknown.", "gives `{\"ip\" or \"input\", \"error\"}` instead",
		releaseBase + "openipdata-org-ip2geo.mmdb", releaseBase + "openipdata-org-ip2asn.mmdb", releaseBase + "asn-openipdata.sqlite3",
		"`pip install openipdata` ([PyPI](https://pypi.org/project/openipdata/))", "`npm i openipdata` ([npm](https://www.npmjs.com/package/openipdata))",
		geoFields, asnFields, "geoip2-golang does not open the files", "Any field can be absent (often the city and the coordinates).", "GeoNames (CC BY 4.0)", cc0URL,
		"https://openipdata.org/download", "https://openipdata.org/top-asn-by-ip-address", "https://openipdata.org/list-of-countries-by-ipv4-allocation",
		"https://openipdata.org/?<ip>", "https://openipdata.org/as<number>", "https://openipdata.org/prefix/<cidr>", "https://openipdata.org/api/as<number>",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("llms.txt lacks %q", want)
		}
	}
	if w := get(s, "POST", "/llms.txt"); w.Code != 405 {
		t.Errorf("POST %d", w.Code)
	}
	if w := get(s, "HEAD", "/llms.txt"); w.Code != 200 || w.Body.Len() != 0 {
		t.Errorf("HEAD %d %d", w.Code, w.Body.Len())
	}
}

// The Go example is a complete program: every package it uses is imported and
// every import is used.
func TestGoExampleImports(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "example.go", goText, 0)
	if err != nil {
		t.Fatal(err)
	}
	imported := map[string]bool{}
	for _, im := range f.Imports {
		p := strings.Trim(im.Path.Value, `"`)
		name := path.Base(p)
		if p == "github.com/oschwald/maxminddb-golang/v2" {
			name = "maxminddb" // the package name differs from the last path element
		}
		imported[name] = false
	}
	ast.Inspect(f, func(n ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok {
			if id, ok := sel.X.(*ast.Ident); ok && id.Obj == nil { // not a local variable
				if _, isImport := imported[id.Name]; isImport {
					imported[id.Name] = true
				} else if id.Name == "fmt" || id.Name == "netip" || id.Name == "maxminddb" {
					t.Errorf("package %s is used but not imported", id.Name)
				}
			}
		}
		return true
	})
	for _, want := range []string{"fmt", "netip", "maxminddb"} {
		if used, ok := imported[want]; !ok || !used {
			t.Errorf("import %s: present %v, used %v", want, ok, used)
		}
	}
	for name, used := range imported {
		if !used {
			t.Errorf("import %s is not used", name)
		}
	}
}

func TestIPJSONFieldsMatchStruct(t *testing.T) {
	want := []string{"ip", "continent_code", "continent_name", "country_code", "country_name", "in_eu", "city_name", "city_source", "latitude", "longitude", "timezone", "asn", "as_name", "org", "prefix", "connection", "anycast", "cloud_provider", "cloud_region", "known_bot", "known_bot_kind", "scanner", "hosting", "unannounced", "abuse", "abuse_hits", "abuse_last_seen", "tor", "tor_exit", "relay", "vpn", "vpn_provider", "botnet", "botnet_family", "attacker", "attacker_lists", "spam", "spam_reports", "spam_last_seen", "proxy", "network_flagged", "risk_score", "risk_level", "risk_reasons", "risk_unknown_flags"}
	if strings.Join(ipJSONFields, ",") != strings.Join(want, ",") {
		t.Errorf("fields %v", ipJSONFields)
	}
	ef := jsonNames(errJSON{})
	if strings.Join(ef, ",") != "ip,input,error" {
		t.Errorf("error fields %v", ef)
	}
	// llms.txt names them in its error sentence, so a renamed tag fails here.
	s, _ := asnServer(t)
	llms := get(s, "GET", "/llms.txt").Body.String()
	for _, f := range ef {
		if !strings.Contains(llms, `"`+f+`"`) {
			t.Errorf("llms.txt error sentence lacks %q", f)
		}
	}
	// Every key the answer can have is in the list, nothing else.
	s.public = func(a netip.Addr) bool { return !a.IsLoopback() && !a.IsPrivate() }
	m := jsonBody(t, get(s, "GET", "/json/203.0.113.9").Body.String())
	for k := range m {
		if !slices.Contains(ipJSONFields, k) {
			t.Errorf("key %q not in the list", k)
		}
	}
}

func TestPostJSONPlainList(t *testing.T) {
	s, _ := asnServer(t)
	r := httptest.NewRequest("POST", "/json", strings.NewReader("1.1.1.1\n8.8.8.8\n"))
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	var arr []map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &arr); err != nil || w.Code != 200 || len(arr) != 2 {
		t.Errorf("%d %q", w.Code, w.Body)
	}
}

// TestLlmsRiskNumbers reads the weights, the further-reason step, the cap and the level
// bounds from ../mmdbbuilder/risk.go (a plain file read, like TestGuessSourcesMatchBuilder)
// and checks that llms.txt states the same numbers.
func TestLlmsRiskNumbers(t *testing.T) {
	b, err := os.ReadFile("../mmdbbuilder/risk.go")
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	num := func(re string) string {
		m := regexp.MustCompile(re).FindStringSubmatch(src)
		if m == nil {
			t.Fatalf("not found in risk.go: %s", re)
		}
		return m[1]
	}
	w := func(name string) string { return num(`(?m)^\s*` + name + `\s*=\s*(\d+)`) }
	medium := num(`case score >= (\d+):\s*\n\s*level = "medium"`)
	high := num(`case score >= (\d+):\s*\n\s*level = "high"`)
	medMax := fmt.Sprint(func() int { n, _ := strconv.Atoi(high); return n - 1 }())
	heavy, _ := strconv.Atoi(w("abuseHeavyHits"))
	manyLists, _ := strconv.Atoi(w("attackerManyLists"))
	l := get(fixtureServer(t), "GET", "/llms.txt").Body.String()
	for _, want := range []string{
		"botnet " + w("weightBotnet") + ", abuse " + w("weightAbuse") + " (" + w("weightAbuseOld") + " when only 30 to 90 days old, " + w("weightAbuseOldHeavy") + " with " + fmtInt(int64(heavy)) + "+ hits), open proxy " + w("weightProxy") + ", attacker " + w("weightAttacker") + " (" + w("weightAttackerMany") + " on " + fmtInt(int64(manyLists)) + " or more lists), Tor exit " + w("weightTorExit") + ", spam " + w("weightSpam") + " (" + w("weightSpamMany") + " with " + w("spamManyReports") + "+ reports), Tor relay " + w("weightTor") + ", VPN " + w("weightVPN") +
			", Private Relay " + w("weightRelay") + ", hosting " + w("weightHosting") + ", unannounced " + w("weightUnannounced") + ", known scanner " + w("weightScanner"),
		"OpenFilters internet-scanners (Unlicense)", "`scanner`",
		"`vpn_provider`", "Joe12387 (CC0)", "X4BNet (MIT)", "gluetun-servers (MIT)", "IPVanish's published configs", "`attacker_lists`", "`spam_reports`", "`spam_last_seen`", "`proxy`", "monosans, IPLocate, Databay, vakhov, mannfred", "StopForumSpam (its own Creative Commons based licence, non-commercial use, no resale: https://www.stopforumspam.com/license)", "ipsum by stamparm (Unlicense)", "C2IntelFeeds by drb-ra (CC BY-NC-SA 4.0)", "ViriBack C2 tracker",
		"plus " + w("furtherReason") + " for each further reason, at most " + w("riskScoreLimit"),
		"`low` (below " + medium + "), `medium` (" + medium + " to " + medMax + "), `high` (" + high + " and up)",
	} {
		if !strings.Contains(l, want) {
			t.Errorf("llms.txt lacks %q", want)
		}
	}
}
