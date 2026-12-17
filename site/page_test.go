package main

import (
	"math"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestFmtPct(t *testing.T) {
	for _, c := range []struct {
		in   float64
		want string
		ok   bool
	}{
		{97.2, "97.2", true}, {61, "61.0", true}, {100, "100.0", true}, {0, "0.0", true},
		{30.54, "30.5", true}, {math.NaN(), "—", false}, {-0.1, "—", false}, {100.1, "—", false},
		{math.Inf(1), "—", false}, {math.Copysign(0, -1), "0.0", true},
	} {
		got, ok := fmtPct(c.in)
		if got != c.want || ok != c.ok {
			t.Errorf("fmtPct(%v) = %q, %v; want %q, %v", c.in, got, ok, c.want, c.ok)
		}
	}
}

func TestFmtInt(t *testing.T) {
	for in, want := range map[int64]string{0: "0", 999: "999", 1000: "1,000", 12480: "12,480", 1234567: "1,234,567"} {
		if got := fmtInt(in); got != want {
			t.Errorf("fmtInt(%d) = %q, want %q", in, got, want)
		}
	}
}

func TestParseStamp(t *testing.T) {
	epoch := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	full := `{"built_at":"2026-11-14T07:42:10Z","metrics":{"atlas_country_pct":97.2,"atlas_city_pct":30.5,"city_pct":61.0,"atlas_probes":12480,"x":"y"},"future":1}`
	s := parseStamp(full, epoch)
	if s.Country != 97.2 || s.City != 30.5 || s.Coverage != 61 || s.Probes != 12480 {
		t.Errorf("full stamp: %+v", s)
	}
	if want := time.Date(2026, 11, 14, 7, 42, 10, 0, time.UTC); !s.Built.Equal(want) {
		t.Errorf("built = %v", s.Built)
	}

	s = parseStamp(`{"built_at":"2026-11-14T07:42:10Z"}`, epoch)
	if !math.IsNaN(s.Country) || !math.IsNaN(s.City) || !math.IsNaN(s.Coverage) || s.Probes != -1 || s.Built.IsZero() {
		t.Errorf("missing metrics: %+v", s)
	}

	for _, raw := range []string{"", "not json", "[1,2]", `{"metrics":"x"}`, `{"metrics":{"city_pct":"61"}}`} {
		s = parseStamp(raw, time.Time{})
		if !math.IsNaN(s.Country) || !math.IsNaN(s.City) || !math.IsNaN(s.Coverage) || s.Probes != -1 || !s.Built.IsZero() {
			t.Errorf("garbage %q: %+v", raw, s)
		}
	}

	// no built_at, or an invalid one: the MMDB build epoch
	for _, raw := range []string{`{"metrics":{"city_pct":50}}`, `{"built_at":"yesterday"}`} {
		if s = parseStamp(raw, epoch); !s.Built.Equal(epoch) {
			t.Errorf("fallback %q: built = %v", raw, s.Built)
		}
	}

	// fractional or negative probes are not a device count
	for _, raw := range []string{`{"metrics":{"atlas_probes":1.5}}`, `{"metrics":{"atlas_probes":-3}}`} {
		if s = parseStamp(raw, time.Time{}); s.Probes != -1 {
			t.Errorf("%q: probes = %d", raw, s.Probes)
		}
	}
}

func TestMakeViewMissing(t *testing.T) {
	v := makeView(noScores())
	if v.Updated || v.Probes != "" {
		t.Errorf("view: %+v", v)
	}
	if z := makeView(scores{Country: 1, City: 1, Coverage: 1, Probes: 0}); z.Probes != "" {
		t.Errorf("probes 0 shown as %q", z.Probes)
	}
	for _, c := range v.Cards {
		if c.Num != "—" || c.Pct || c.Bar != "0%" {
			t.Errorf("card: %+v", c)
		}
	}
	if !strings.Contains(v.Cards[0].Label, "have a city") {
		t.Errorf("labels: %+v", v.Cards)
	}
}

func TestLightBlocksIdentical(t *testing.T) {
	a := regexp.MustCompile(`(?s)prefers-color-scheme: light\)\{\s*:root:not\(\[data-theme="dark"\]\)\{(.*?)\}`).FindStringSubmatch(styleCSS)
	b := regexp.MustCompile(`(?s):root\[data-theme="light"\]\{(.*?)\}`).FindStringSubmatch(styleCSS)
	if a == nil || b == nil {
		t.Fatal("light block not found")
	}
	if strings.Join(strings.Fields(a[1]), " ") != strings.Join(strings.Fields(b[1]), " ") {
		t.Errorf("light blocks differ:\n%s\n%s", a[1], b[1])
	}
}

// Each page carries the style of a part exactly when it has that part: the
// split of the style files (homeCSS, renderASN, the report page) must neither
// drop a rule a page needs nor send one it does not use.
func TestStylePartsFollowThePage(t *testing.T) {
	s := fixtureServer(t)
	// A mark may list alternatives split by "|": the part belongs to a page with any of them.
	parts := []struct{ mark, rule string }{
		{`<svg class="map"`, ".place svg.map{position:absolute"},
		{`class="cp"`, ".cp{"},
		{`<dd class="br"`, "dd.br{"},
		{`class="sh"|<dd class="br"`, ".sh,.hd{height:26px"}, // btn.css: the Share, Headers and Use my location buttons (the visitor's own page and the /fix page)
		{`class="acc"`, ".acc{"},
		{`<div class="cells">`, ".cells{display:grid"}, // the ASN pages (band and cells) and the Network panel of the home and lookup page
		{`class="apip"`, ".apip{"},
		{`<div class="place`, ".place{position:relative"},                                // place.css: a page with a place block
		{`<div class="w band">`, ".w.band .place{min-height:0"},                          // band.css: the name band of the network, organization and prefix pages (not in asn.css, which every ASN-type page carries)
		{`<div class="conn">`, ".conn{display:grid"},                                     // conn.css: the two halves (home, lookup, report panels)
		{`<div class="conn">|<form method="post" action="/fix">`, "dl div{display:grid"}, // rows.css: the label/value rows (the panels above and the /fix form; not the status page)
		{`<div class="bento">`, ".bento{display:grid"},                                   // bento.css: the tiles of the status page (and so not the tables of asn.css, nor the rows)
		{`<table class="tbl">`, ".tbl{width:100%"},                                       // asn.css: the tables of the ASN, ranking and search pages (not the status page)
		{`<div class="pf">`, ".pf{display:grid"},                                         // pf.css: the prefix lists
		{`class="tag"`, ".tag{"},                                                         // db.css: the heading of the visitor page
		{`class="dbp"`, ".dbp{"},                                                         // db.css: the Database panel
		{`class="pb"`, ".pb{"},                                                           // blog.css: a post page
		{`class="bl"`, ".bl{"},                                                           // blog.css: the list
		{`<div class="chart">`, ".pw svg{"},                                              // chart.css: the score history of the status page
		{`class="tl"`, ".tl{"},                                                           // risk.css: the Risk panel; tabs.css: the labels of a tab group
		{`class="tabs"`, ".tabs{position:relative"},                                      // tabs.css: /mcp, /api, /download
		{`<div class="cols">`, ".cols{display:grid"},                                     // apiref.css: the request and answer of /api
		{`class="ep"`, ".ep{padding"},                                                    // apiref.css: the endpoints of /api
		{`<p class="fx">`, ".place .fx{"},                                                // fixlink.css: the Wrong location? link of a home or lookup page (location reports on)
		{`class="bf"`, ".bf{padding"},                                                    // form.css: the bulk lookup page and the /fix page
	}
	rs := fixtureServer(t)
	rs.useRisk("testdata/lookup-risk.mmdb")
	fs, _, _ := fixServer(t, fxTok) // the location reports are on: the link and the /fix page
	as, _ := asnServer(t)           // the network, organization and prefix pages are real pages only with ASN data
	as.public = func(a netip.Addr) bool { return true }
	as.buildRanges()
	pages := map[string]string{
		"ranges":        get(as, "GET", "/portugal-ip-ranges").Body.String(),
		"ranges index":  get(as, "GET", "/ip-ranges-by-country").Body.String(),
		"visitor":       fromPeer(s, "/", "127.0.0.1:1", "X-Real-IP", "203.0.113.9").Body.String(),
		"unknown":       get(s, "GET", "/").Body.String(),
		"lookup":        get(s, "GET", "/?203.0.113.9").Body.String(),
		"lookup, none":  get(s, "GET", "/?198.51.100.200").Body.String(),
		"lookup, risk":  get(rs, "GET", "/?203.0.113.9").Body.String(),
		"bad query":     get(s, "GET", "/?1.2.3").Body.String(),
		"network":       get(as, "GET", "/as64500").Body.String(),
		"organization":  get(as, "GET", "/asn-example-net").Body.String(),
		"prefix":        get(as, "GET", "/prefix/203.0.113.0/24").Body.String(),
		"download":      get(s, "GET", "/download").Body.String(),
		"api":           get(s, "GET", "/api").Body.String(),
		"mcp":           get(s, "GET", "/mcp").Body.String(),
		"ranking":       get(as, "GET", "/top-asn-by-ip-address").Body.String(),
		"status":        get(as, "GET", "/ss").Body.String(),
		"status, hist":  get(historyServer(t), "GET", "/ss").Body.String(),
		"bulk":          get(s, "GET", "/bulk-ip-lookup").Body.String(),
		"compare":       get(s, "GET", "/geolite2-alternative").Body.String(),
		"compare, hist": get(historyServer(t), "GET", "/geolite2-alternative").Body.String(),
		"blog":          get(s, "GET", "/blog").Body.String(),
		"blog post":     get(s, "GET", "/blog/"+blogPosts[0].Slug).Body.String(),
		"fix link":      fxReq(fs, "GET", "/", "", "203.0.113.9").Body.String(),
		"fix lookup":    fxReq(fs, "GET", "/?203.0.113.9", "", "").Body.String(),
		"fix page":      fxReq(fs, "GET", "/fix", "", "203.0.113.9").Body.String(),
		"fix thanks":    fxReq(fs, "GET", "/fix?sent=1", "", "").Body.String(),
		"bulk results":  post(s, "/bulk-ip-lookup", "ips=203.0.113.9+203.0.113.10").Body.String(),
	}
	seen := map[string]bool{}
	for name, b := range pages {
		i, j := strings.Index(b, "<style>"), strings.Index(b, "</style>")
		if i < 0 || j < i {
			t.Fatalf("%s: no style", name)
		}
		css, body := b[i:j], b[j:]
		for _, p := range parts {
			has, styled := slices.ContainsFunc(strings.Split(p.mark, "|"), func(m string) bool { return strings.Contains(body, m) }), strings.Contains(css, p.rule)
			if has {
				seen[p.mark] = true
			}
			if has != styled {
				t.Errorf("%s: %s in the page: %v, %s in the style: %v", name, p.mark, has, p.rule, styled)
			}
		}
	}
	for _, p := range parts {
		if !seen[p.mark] {
			t.Errorf("no test page has %s", p.mark)
		}
	}
}

// The heading in the header and the Database panel are on the visitor's own page only.
func TestHomeHeadingAndDatabasePanel(t *testing.T) {
	s := fixtureServer(t)
	parts := []string{
		`<h1 class="tag">Free IP geolocation database</h1>`,
		`<h2>Database</h2>`,
		`<a class="r" href="/download">Download &rarr;</a>`,
		`Country, city, coordinates and network (ASN) of every IPv4 and IPv6 address. Free for any use, no sign-up, no key.`,
		`<div><span>Licence</span><b>CC0</b></div>`,
		`<div><span>Formats</span><b>MMDB, SQLite</b></div>`,
		`<div><span>Rebuilt twice a day</span><b>`,
		`<div><span>Covers</span><b>IPv4, IPv6</b></div>`,
	}
	for name, b := range map[string]string{
		"visitor": fromPeer(s, "/", "127.0.0.1:1", "X-Real-IP", "203.0.113.9").Body.String(),
		"unknown": get(s, "GET", "/").Body.String(),
	} {
		if n := strings.Count(b, "<h1"); n != 1 {
			t.Errorf("%s: %d h1", name, n)
		}
		for _, p := range parts {
			if !strings.Contains(b, p) {
				t.Errorf("%s: no %q", name, p)
			}
		}
		if strings.Index(b, parts[0]) > strings.Index(b, `<main>`) || strings.Index(b, parts[0]) < strings.Index(b, `<header class="top">`) || strings.Index(b, parts[0]) > strings.Index(b, `aria-label="GitHub"`) {
			t.Errorf("%s: heading not in the header after the logo", name)
		}
		if strings.Index(b, "<h2>Accuracy</h2>") > strings.Index(b, parts[1]) || strings.Index(b, parts[1]) < strings.LastIndex(b, "<section") {
			t.Errorf("%s: Database is not the last panel, after Accuracy", name)
		}
	}
	if b := fromPeer(s, "/", "127.0.0.1:1", "X-Real-IP", "203.0.113.9").Body.String(); !strings.Contains(b, "<h2>Lisbon</h2>") {
		t.Error("the place is not an h2 on the visitor page")
	}
	// The API panel head links the docs and the MCP page (2026-12-05); the Database head links /download.
	for name, b := range map[string]string{
		"visitor": fromPeer(s, "/", "127.0.0.1:1", "X-Real-IP", "203.0.113.9").Body.String(),
		"lookup":  get(s, "GET", "/?203.0.113.9").Body.String(),
	} {
		if !strings.Contains(b, `<div class="head"><h2>API</h2><span class="r"><a href="/api">Docs</a> · <a href="/mcp">MCP &rarr;</a></span></div>`) {
			t.Errorf("%s: API head lacks the docs and MCP links", name)
		}
	}
	if b := fromPeer(s, "/", "127.0.0.1:1", "X-Real-IP", "203.0.113.9").Body.String(); !strings.Contains(b, `<div class="head"><h2>Database</h2><a class="r" href="/download">Download &rarr;</a></div>`) {
		t.Error("the Database head lost its Download link")
	}
	// A known build time gives the age, an unknown one a dash.
	v := makeView(scores{Built: time.Now().Add(-5 * time.Hour)})
	if v.Rebuilt != "5 hours ago" {
		t.Errorf("Rebuilt = %q", v.Rebuilt)
	}
	if v := makeView(scores{}); v.Rebuilt != dash {
		t.Errorf("Rebuilt without a build time = %q", v.Rebuilt)
	}
	as, _ := asnServer(t)
	as.public = func(a netip.Addr) bool { return true }
	for name, b := range map[string]string{
		"lookup":   get(s, "GET", "/?203.0.113.9").Body.String(),
		"bad":      get(s, "GET", "/?1.2.3").Body.String(),
		"search":   get(as, "GET", "/?q=example").Body.String(),
		"network":  get(as, "GET", "/as64500").Body.String(),
		"bulk":     get(s, "GET", "/bulk-ip-lookup").Body.String(),
		"download": get(s, "GET", "/download").Body.String(),
		"status":   get(s, "GET", "/ss").Body.String(),
	} {
		for _, p := range []string{`class="tag"`, "<h2>Database</h2>", "Free for any use", "<span>Licence</span>"} {
			if strings.Contains(b, p) {
				t.Errorf("%s: has %q", name, p)
			}
		}
		if n := strings.Count(b, "<h1"); n > 1 {
			t.Errorf("%s: %d h1", name, n)
		}
	}
	if b := get(s, "GET", "/?203.0.113.9").Body.String(); !strings.Contains(b, "<h1>Lisbon</h1>") {
		t.Error("lookup page lost its h1")
	}
	if b := get(as, "GET", "/as64500").Body.String(); !strings.Contains(b, "<h1>") {
		t.Error("network page lost its h1")
	}
}
