package main

import (
	"encoding/json"
	"net/http/httptest"
	"net/netip"
	"os"
	"reflect"
	"strings"
	"testing"
)

func jsonBody(t *testing.T, body string) map[string]any {
	t.Helper()
	if !strings.HasSuffix(body, "}\n") || strings.Count(body, "\n") != 1 {
		t.Errorf("not one object and a newline: %q", body)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatalf("%v: %q", err, body)
	}
	return m
}

func TestIPJSONLookup(t *testing.T) {
	s, _ := asnServer(t)
	s.public = func(a netip.Addr) bool { return !a.IsLoopback() && !a.IsPrivate() }
	w := get(s, "GET", "/json/203.0.113.9")
	if w.Code != 200 {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	h := w.Header()
	if h.Get("Content-Type") != "application/json; charset=utf-8" || h.Get("Access-Control-Allow-Origin") != "*" ||
		h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Cache-Control") != "public, max-age=300" {
		t.Errorf("headers %v", h)
	}
	m := jsonBody(t, w.Body.String())
	for k, want := range map[string]any{"ip": "203.0.113.9", "country_code": "PT", "country_name": "Portugal", "city_name": "Lisbon",
		"asn": float64(64500), "as_name": "EXAMPLE-NET", "org": "Example Net", "prefix": "203.0.113.0/24"} {
		if m[k] != want {
			t.Errorf("%s = %v, want %v", k, m[k], want)
		}
	}
	if _, ok := m["latitude"].(float64); !ok {
		t.Errorf("no latitude: %v", m)
	}
	if _, ok := m["longitude"].(float64); !ok {
		t.Errorf("no longitude: %v", m)
	}
	// HEAD: the same headers, no body.
	if w := get(s, "HEAD", "/json/203.0.113.9"); w.Code != 200 || w.Body.Len() != 0 || w.Header().Get("Content-Length") == "" {
		t.Errorf("HEAD: %d, %d bytes", w.Code, w.Body.Len())
	}
	if w := get(s, "POST", "/json/203.0.113.9"); w.Code != 405 {
		t.Errorf("POST: %d", w.Code)
	}
	// IPv6.
	if m := jsonBody(t, get(s, "GET", "/json/2001:db8::5").Body.String()); m["ip"] != "2001:db8::5" || m["city_name"] != "Lisbon" {
		t.Errorf("v6: %v", m)
	}
}

func TestIPJSONFieldsLeftOut(t *testing.T) {
	s := fixtureServer(t) // no ASN data: no handle, the MMDB text
	for target, gone := range map[string][]string{
		"/json/198.51.100.1": {"city_name", "latitude", "longitude", "asn", "as_name", "org", "prefix"}, // a country only
		"/json/192.0.2.1":    {"country_code", "country_name", "city_name", "latitude", "longitude", "asn", "as_name", "org", "prefix"},
	} {
		w := get(s, "GET", target)
		if w.Code != 200 {
			t.Fatalf("%s: %d", target, w.Code)
		}
		m := jsonBody(t, w.Body.String())
		for _, k := range gone {
			if _, ok := m[k]; ok {
				t.Errorf("%s: %s is there: %v", target, k, m)
			}
		}
		if m["ip"] == nil {
			t.Errorf("%s: no ip", target)
		}
	}
	// Without ASN data the new MMDB layout has no handle (as_name is left out), and the prefix is the MMDB network.
	m := jsonBody(t, get(s, "GET", "/json/203.0.113.9").Body.String())
	if m["asn"] != float64(64500) || m["prefix"] != "203.0.113.0/24" || m["as_name"] != nil || m["org"] != "Example Net" {
		t.Errorf("without ASN data: %v", m)
	}
}

func TestIPJSONRedirectsAndErrors(t *testing.T) {
	s := fixtureServer(t)
	for _, c := range []struct {
		target, loc string
		code        int
		body        string
		cache       string
	}{
		{"/json/2001:DB8::5", "/json/2001:db8::5", 301, "", "public, max-age=300"},
		{"/json/::ffff:203.0.113.9", "/json/203.0.113.9", 301, "", "public, max-age=300"},
		{"/json/%32%30%33.0.113.9", "/json/203.0.113.9", 301, "", "public, max-age=300"},
		{"/json/%20203.0.113.9", "/json/203.0.113.9", 301, "", "public, max-age=300"},
		{"/json/nope", "", 400, `{"error":"not an IP address"}`, "no-store"},
		{"/json/1.2.3", "", 400, `{"error":"not an IP address"}`, "no-store"},
		{"/json/fe80::1%25eth0", "", 400, `{"error":"not an IP address"}`, "no-store"},
		{"/json/10.1.2.3", "", 400, `{"ip":"10.1.2.3","error":"not a public address"}`, "public, max-age=300"},
		{"/json/203.0.113.9/x", "", 404, `{"error":"not found"}`, "public, max-age=300"},
		{"/json/203.0.113.9/", "", 404, `{"error":"not found"}`, "public, max-age=300"},
		{"/json//", "", 404, `{"error":"not found"}`, "public, max-age=300"},
	} {
		w := get(s, "GET", c.target)
		if w.Code != c.code || w.Header().Get("Location") != c.loc || w.Header().Get("Cache-Control") != c.cache {
			t.Errorf("%s: %d %q %q", c.target, w.Code, w.Header().Get("Location"), w.Header().Get("Cache-Control"))
		}
		if c.body != "" {
			if w.Body.String() != c.body+"\n" || w.Header().Get("Content-Type") != "application/json; charset=utf-8" || w.Header().Get("Access-Control-Allow-Origin") != "*" {
				t.Errorf("%s: %q %v", c.target, w.Body, w.Header())
			}
		}
	}
	if w := get(s, "GET", "/jsonx"); w.Code != 404 || strings.Contains(w.Header().Get("Content-Type"), "json") {
		t.Errorf("/jsonx: %d", w.Code)
	}
}

func TestIPJSONOwnAddress(t *testing.T) {
	s := fixtureServer(t)
	for _, target := range []string{"/json", "/json/"} {
		w := fromPeer(s, target, "127.0.0.1:5000", "X-Real-IP", "203.0.113.9")
		if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Access-Control-Allow-Origin") != "*" {
			t.Errorf("%s: %d %v", target, w.Code, w.Header())
		}
		if m := jsonBody(t, w.Body.String()); m["ip"] != "203.0.113.9" || m["city_name"] != "Lisbon" {
			t.Errorf("%s: %v", target, m)
		}
	}
	// Unknown address (loopback peer, no header).
	w := fromPeer(s, "/json", "127.0.0.1:5000")
	if w.Code != 503 || w.Body.String() != `{"error":"unknown address"}`+"\n" || w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("unknown: %d %q %v", w.Code, w.Body, w.Header())
	}
	// A header from a direct peer is ignored: that peer is the visitor.
	if m := jsonBody(t, fromPeer(s, "/json", "198.51.100.1:5000", "X-Real-IP", "203.0.113.9").Body.String()); m["ip"] != "198.51.100.1" {
		t.Errorf("forged header: %v", m)
	}
	// Not public: the address and the error, never cached.
	w = fromPeer(s, "/json", "127.0.0.1:5000", "X-Real-IP", "10.1.2.3")
	if w.Code != 400 || w.Body.String() != `{"ip":"10.1.2.3","error":"not a public address"}`+"\n" || w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("not public: %d %q %v", w.Code, w.Body, w.Header())
	}
}

func TestRobotsAndLLMsMentionJSON(t *testing.T) {
	s := fixtureServer(t)
	if b := get(s, "GET", "/robots.txt").Body.String(); !strings.Contains(b, "Disallow: /json\n") {
		t.Errorf("robots.txt: %q", b)
	}
	b := get(s, "GET", "/llms.txt").Body.String()
	for _, x := range []string{"/json/8.8.8.8", "/<country>-asn-list"} {
		if !strings.Contains(b, x) {
			t.Errorf("llms.txt lacks %s", x)
		}
	}
}

func TestIsCLI(t *testing.T) {
	for ua, want := range map[string]bool{
		"curl/8.7.1": true, "Wget/1.21": true, "HTTPie/3.2": true, "CURL/8": true,
		"Go-http-client/1.1": true, "Go-http-client/2.0": true, "python-requests/2.32.3": true, "Python-urllib/3.12": true,
		"python-httpx/0.27.0": true, "Python/3.12 aiohttp/3.9.5": true, "node": true,
		"node-fetch/1.0 (+https://github.com/bitinn/node-fetch)": true, "undici": true, "axios/1.7.2": true,
		"got (https://github.com/sindresorhus/got)": true, "Deno/1.45.0": true, "Bun/1.1.20": true,
		"Mozilla/5.0 Chrome/120.0 Safari/537.36 Edg/120.0": false, "Mozilla/5.0 (compatible; Googlebot/2.1)": false,
		"Mozilla/5.0 (Macintosh) AppleWebKit/605.1.15 Version/17 Safari/605.1.15": false,
		"Mozilla/5.0 Chrome/120.0 Safari/537.36":                                  false,
		"Mozilla/5.0 (X11; Linux) Gecko/20100101 Firefox/121.0":                   false,
		"": false, "libcurl-agent": false, "NodePing": false, "nodejs-monitor": false, "undici/6.0": true,
	} {
		r := httptest.NewRequest("GET", "/", nil)
		r.Header.Set("User-Agent", ua)
		if isCLI(r) != want {
			t.Errorf("isCLI(%q) = %v", ua, !want)
		}
	}
}

// The plain-HTTP client list of nginx is the list of isCLI.
func TestNginxClientList(t *testing.T) {
	b, err := os.ReadFile("../infra/site/nginx/openipdata.org.conf")
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range []string{" (" + strings.Join(cliPrefixes, "|") + ")\" 1;", " (" + strings.Join(cliExact, "|") + ")$\" 1;"} {
		if !strings.Contains(string(b), x) {
			t.Errorf("the nginx map lacks %s", x)
		}
	}
}

func TestCLIHome(t *testing.T) {
	s := fixtureServer(t)
	const curl, chrome = "curl/8.7.1", "Mozilla/5.0 Chrome/120.0 Safari/537.36"
	w := fromPeer(s, "/", "127.0.0.1:1", "X-Real-IP", "203.0.113.9", "User-Agent", curl)
	if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Vary") != "User-Agent" ||
		!strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain") || w.Body.String() != "203.0.113.9\n" {
		t.Fatalf("curl /: %d %v %q", w.Code, w.Header(), w.Body)
	}
	r := httptest.NewRequest("HEAD", "/", nil)
	r.RemoteAddr = "127.0.0.1:1"
	r.Header.Set("X-Real-IP", "203.0.113.9")
	r.Header.Set("User-Agent", curl)
	hw := httptest.NewRecorder()
	s.ServeHTTP(hw, r)
	if hw.Code != 200 || hw.Body.Len() != 0 {
		t.Errorf("HEAD: %d %q", hw.Code, hw.Body)
	}
	w = fromPeer(s, "/", "127.0.0.1:1", "X-Real-IP", "203.0.113.9", "User-Agent", chrome)
	if !strings.HasPrefix(w.Header().Get("Content-Type"), "text/html") || w.Header().Get("Vary") != "User-Agent" {
		t.Errorf("browser /: %v", w.Header())
	}
	// An address, in any spelling: the JSON of that address, not of the client.
	for _, u := range []string{"/?203.0.113.9", "/?q=203.0.113.9", "/?::ffff:203.0.113.9"} {
		w = fromPeer(s, u, "127.0.0.1:1", "X-Real-IP", "198.51.100.1", "User-Agent", curl)
		if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Vary") != "User-Agent" ||
			w.Body.String() != get(s, "GET", "/json/203.0.113.9").Body.String() {
			t.Errorf("curl %s: %d %v %s", u, w.Code, w.Header(), w.Body)
		}
	}
	w = fromPeer(s, "/?10.0.0.1", "127.0.0.1:1", "User-Agent", curl)
	if w.Code != 400 || jsonBody(t, w.Body.String())["error"] != "not a public address" {
		t.Errorf("private: %d %s", w.Code, w.Body)
	}
	// The browser's lookup page, and a query that is not an address, stay as they were.
	w = fromPeer(s, "/?203.0.113.9", "127.0.0.1:1", "User-Agent", chrome)
	if !strings.HasPrefix(w.Header().Get("Content-Type"), "text/html") || w.Header().Get("Vary") != "User-Agent" {
		t.Errorf("browser lookup: %v", w.Header())
	}
	w = fromPeer(s, "/?AS15169", "127.0.0.1:1", "User-Agent", curl)
	if w.Code != 302 || w.Header().Get("Location") != "/as15169" {
		t.Errorf("curl AS: %d %v", w.Code, w.Header())
	}
	w = fromPeer(s, "/", "127.0.0.1:1", "User-Agent", curl)
	if w.Code != 503 || w.Body.String() != "unknown\n" {
		t.Errorf("unknown: %d %s", w.Code, w.Body)
	}
}

// The plain address for every client, on openipdata.org and on the v4 and v6 names.
func TestIPIsPlainForEveryClient(t *testing.T) {
	s := fillServer(t, u4, u6)
	for _, u := range []string{"http://openipdata.org/ip", "http://v4.openipdata.org/ip", "https://V6.OPENIPDATA.ORG:443/ip"} {
		for _, ua := range []string{"curl/8.7.1", "Mozilla/5.0 Chrome/120.0 Safari/537.36"} {
			w := fromPeer(s, u, "127.0.0.1:1", "X-Real-IP", "203.0.113.9", "User-Agent", ua)
			if w.Code != 200 || w.Body.String() != "203.0.113.9\n" {
				t.Errorf("%s %s: %d %q", u, ua, w.Code, w.Body)
			}
		}
	}
}

func TestIPJSONNewFields(t *testing.T) {
	nw := fixtureServer(t)
	m := jsonBody(t, get(nw, "GET", "/json/203.0.113.9").Body.String())
	if m["continent_code"] != "EU" || m["continent_name"] != "Europe" || m["in_eu"] != true || m["timezone"] != "Europe/Lisbon" {
		t.Errorf("new layout: %v", m)
	}
	// A country only (Spain, no city): in_eu is there, no city fields.
	m = jsonBody(t, get(nw, "GET", "/json/198.51.100.1").Body.String())
	if m["in_eu"] != true || m["city_source"] != nil || m["city_guess"] != nil || m["timezone"] != nil {
		t.Errorf("country only: %v", m)
	}
	// Nothing known: no in_eu.
	if m := jsonBody(t, get(nw, "GET", "/json/192.0.2.1").Body.String()); m["in_eu"] != nil || m["continent_code"] != nil {
		t.Errorf("unknown: %v", m)
	}
	// The old flat layout has no EU data: in_eu is left out, never false.
	fl, err := newServer("testdata/lookup-geo-flat.mmdb", "testdata/lookup-asn-flat.mmdb", "X-Real-IP")
	if err != nil {
		t.Fatal(err)
	}
	fl.public = nw.public
	m = jsonBody(t, get(fl, "GET", "/json/203.0.113.9").Body.String())
	if _, ok := m["in_eu"]; ok || m["city_name"] != "Lisbon" || m["continent_code"] != nil {
		t.Errorf("flat: %v", m)
	}
}

// TestIPJSONBinaryRisk: the answer has no city_guess (city_source stays), and with no risk
// file risk_level is "unknown" with no other risk key; a known risk has a level, and a
// risk file that skipped flags lists them, sorted.
func TestIPJSONBinaryRisk(t *testing.T) {
	s := fixtureServer(t)
	b := get(s, "GET", "/json/203.0.113.9").Body.String()
	m := jsonBody(t, b)
	if _, has := m["city_guess"]; has || m["city_source"] != "90-fixture" || m["risk_level"] != "unknown" {
		t.Errorf("no risk file: %s", b)
	}
	for _, k := range []string{"risk_score", "risk_reasons", "risk_unknown_flags"} {
		if _, has := m[k]; has {
			t.Errorf("%s without a risk file: %s", k, b)
		}
	}
	// An address that cannot be looked up keeps its error entry.
	if e := jsonBody(t, get(s, "GET", "/json/10.1.2.3").Body.String()); e["risk_level"] != nil || e["error"] == nil {
		t.Errorf("error entry: %v", e)
	}
	// A known risk: a level, and no flags list when the file skipped nothing.
	r := fixtureServer(t)
	r.public = func(a netip.Addr) bool { return !a.IsLoopback() && !a.IsPrivate() }
	r.useRisk("testdata/lookup-risk.mmdb")
	if m := jsonBody(t, get(r, "GET", "/json/203.0.113.9").Body.String()); m["risk_level"] != "high" || m["risk_unknown_flags"] != nil {
		t.Errorf("risk file: %v", m)
	}
	// A file that skipped flags: they are listed next to a known risk.
	r.useRisk("testdata/lookup-risk-skipped.mmdb")
	m = jsonBody(t, get(r, "GET", "/json/198.51.100.200").Body.String())
	if m["risk_level"] != "none" || !reflect.DeepEqual(m["risk_unknown_flags"], []any{"botnet", "tor", "vpn"}) {
		t.Errorf("skipped flags: %v", m)
	}
}
