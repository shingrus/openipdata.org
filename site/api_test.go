package main

// Tests of /api.

import (
	"encoding/json"
	"net/netip"
	"regexp"
	"strings"
	"testing"
)

func apiTestServer(t *testing.T) *server {
	s, _ := asnServer(t)
	s.apiEx = netip.MustParseAddr("203.0.113.9") // the fixtures hold documentation addresses
	return s
}

func TestAPIPage(t *testing.T) {
	s := apiTestServer(t)
	w := get(s, "GET", "/api")
	body := w.Body.String()
	if w.Code != 200 || w.Header().Get("Cache-Control") != edgeCache || w.Header().Get("Content-Type") != "text/html; charset=utf-8" {
		t.Fatalf("%d %v", w.Code, w.Header())
	}
	if len(apiDesc) >= 155 {
		t.Errorf("description is %d characters", len(apiDesc))
	}
	for _, want := range []string{
		"<title>" + apiTitle + "</title>",
		`<meta name="description" content="` + apiDesc + `">`,
		`<link rel="canonical" href="https://openipdata.org/api">`,
		"<h1>IP geolocation API</h1>", "<h2>Endpoints</h2>", "<h2>Example answer</h2>", "<h2>Fields</h2>", "<h2>Limits</h2>", "<h2>Code</h2>", "<h2>Free IP APIs compared</h2>", "<h2>Questions</h2>", "<h3>JavaScript</h3>", `<td><code>GET /json</code></td>`,
		"curl https://openipdata.org/json/203.0.113.9</pre>", "curl https://openipdata.org/json/1.1.1.1,203.0.113.9</pre>",
		"curl --data-binary @ips.txt https://openipdata.org/json</pre>",
		`<i>"country_code"</i>:`, `<td><code>risk_level</code></td>`,
		`For AI agents: <a href="/mcp">MCP server</a>. Offline: <a href="/download">download the databases</a>.`,
		`<a href="/api">API</a>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	if strings.Count(body, "<h1") != 1 || strings.Contains(body, `content="noindex"`) {
		t.Error("h1 count or noindex")
	}
	if n := strings.Count(body, `<button class="cp" type="button" hidden`); n != 6 {
		t.Errorf("%d copy buttons", n)
	}
	if got, want := w.Header().Get("Content-Security-Policy"), s.pageCSP(false, false, true, false); got != want {
		t.Errorf("CSP %q, want %q", got, want)
	}
	if w := get(s, "HEAD", "/api"); w.Code != 200 || w.Body.Len() != 0 {
		t.Errorf("HEAD %d %d", w.Code, w.Body.Len())
	}
	for _, m := range []string{"POST", "PUT", "DELETE"} {
		if w := get(s, m, "/api"); w.Code != 405 || w.Header().Get("Allow") != "GET, HEAD" {
			t.Errorf("%s %d %q", m, w.Code, w.Header().Get("Allow"))
		}
	}
	// ETag and 304.
	etag := w.Header().Get("ETag")
	if etag == "" {
		t.Fatal("no ETag")
	}
	if w2 := get(s, "GET", "/api", "If-None-Match", etag); w2.Code != 304 {
		t.Errorf("If-None-Match gives %d", w2.Code)
	}
	// /api/as<n> and its robots rule are not touched.
	if w := get(s, "GET", "/api/as64500"); w.Code != 200 || !strings.Contains(w.Header().Get("Content-Type"), "json") {
		t.Errorf("/api/as64500 %d", w.Code)
	}
}

func TestAPIPageLD(t *testing.T) {
	s := apiTestServer(t)
	body := get(s, "GET", "/api").Body.String()
	m := regexp.MustCompile(`(?s)<script type="application/ld\+json">(.*?)</script>`).FindStringSubmatch(body)
	if m == nil {
		t.Fatal("no JSON-LD")
	}
	var l ldWebAPI
	if err := json.Unmarshal([]byte(m[1]), &l); err != nil {
		t.Fatal(err)
	}
	if l.Type != "WebAPI" || l.URL != "https://openipdata.org/api" || l.Documentation != l.URL || !l.IsAccessibleForFree ||
		l.Offers.Price != "0" || l.Provider.Name != "openipdata.org" || l.Provider.URL != "https://openipdata.org/" || l.Description != apiDesc {
		t.Errorf("%+v", l)
	}
}

// Without data for the example address the answer block is left out and the
// page keeps the short cache.
func TestAPIPageWithoutExample(t *testing.T) {
	s := apiTestServer(t)
	s.apiEx = netip.MustParseAddr("8.8.8.8") // not in the fixtures
	w := get(s, "GET", "/api")
	if w.Code != 200 || w.Header().Get("Cache-Control") != asnCache || strings.Contains(w.Body.String(), "Example answer") {
		t.Errorf("%d %q", w.Code, w.Header().Get("Cache-Control"))
	}
}

// The page is kept while the example answer is the same and rendered again when it changes.
func TestAPIPageCache(t *testing.T) {
	s := apiTestServer(t)
	a, _, _ := s.apiPage()
	b, _, _ := s.apiPage()
	if a != b {
		t.Error("page rendered twice for the same key")
	}
	s.apiEx = netip.MustParseAddr("203.0.113.10")
	if c, _, _ := s.apiPage(); c == a {
		t.Error("page not rendered again after the example changed")
	}
}

func TestAPIFieldDocs(t *testing.T) {
	names := map[string]bool{}
	for _, f := range ipJSONFields {
		names[f] = true
		if strings.TrimSpace(apiFieldText[f]) == "" {
			t.Errorf("field %q has no description", f)
		}
	}
	for k := range apiFieldText {
		if !names[k] {
			t.Errorf("description for %q, which is no field", k)
		}
	}
	body := get(apiTestServer(t), "GET", "/api").Body.String()
	for _, f := range ipJSONFields {
		if !strings.Contains(body, `<td><code>`+f+`</code></td>`) {
			t.Errorf("page lacks field %q", f)
		}
	}
}

func TestAPILinksAndLlms(t *testing.T) {
	s := apiTestServer(t)
	if l := get(s, "GET", "/llms.txt").Body.String(); !strings.Contains(l, "(https://openipdata.org/api)") {
		t.Error("llms.txt lacks the /api line")
	}
	if b := get(s, "GET", "/download").Body.String(); !strings.Contains(b, `<a href="/api">JSON API</a>`) {
		t.Error("/download lacks the /api link")
	}
	if b := get(s, "GET", "/bulk-ip-lookup").Body.String(); !strings.Contains(b, `<a href="/api">API reference</a>`) {
		t.Error("/bulk-ip-lookup lacks the /api link")
	}
}
