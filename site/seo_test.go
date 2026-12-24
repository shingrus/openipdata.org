package main

// Tests of the SEO basics: titles, descriptions, canonical links, robots.txt
// and the sitemaps.

import (
	"encoding/xml"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func metaOf(body, name string) string {
	m := regexp.MustCompile(`<meta name="` + name + `" content="([^"]*)">`).FindStringSubmatch(body)
	if m == nil {
		return ""
	}
	return m[1]
}

func canonOf(body string) string {
	m := regexp.MustCompile(`<link rel="canonical" href="([^"]*)">`).FindStringSubmatch(body)
	if m == nil {
		return ""
	}
	return m[1]
}

func TestSEOHead(t *testing.T) {
	s, _ := asnServer(t)
	ps := prefixServer(t)
	for _, c := range []struct {
		srv                *server
		target, title      string
		desc, canon        string
		noDesc, noCanonURL bool
	}{
		{s, "/", homeTitle, homeDesc, "https://openipdata.org/", false, false},
		{s, "/as64500", "AS64500 Example Net: IP ranges and prefixes",
			"AS64500 Example Net is a network in Portugal announcing 2 IPv4 prefixes and 1 IPv6 prefix.", "https://openipdata.org/as64500", false, false},
		{s, "/asn-example-net", "Example Net: AS numbers and IP ranges | openipdata.org",
			"Example Net operates 2 networks (ASNs) with 768 IPv4 addresses. List of AS numbers, IP ranges and prefixes by country.", "https://openipdata.org/asn-example-net", false, false},
		{s, "/top-asn-by-ip-address", "Top ASN by IPv4 addresses: largest networks | openipdata.org",
			"The largest networks (ASNs) ranked by announced IPv4 addresses. Updated twice a day from BGP data, with the organization of each network.", "https://openipdata.org/top-asn-by-ip-address", false, false},
		{s, "/top-asn-by-ipv6", "Top ASN by IPv6 space (/64 networks) | openipdata.org", "The largest ASNs ranked by announced IPv6 space, counted in /64 networks. Updated twice a day, with the organization of each network.", "https://openipdata.org/top-asn-by-ipv6", false, false},
		{s, "/top-organizations-by-ip-address", "Top organizations by IPv4 addresses | openipdata.org", "The largest organizations ranked by IPv4 addresses announced across all their networks (ASNs). Updated twice a day.", "https://openipdata.org/top-organizations-by-ip-address", false, false},
		{s, "/list-of-countries-by-ipv4-allocation", "Countries by IPv4 allocation | openipdata.org", "Countries ranked by the IPv4 addresses announced by their networks, with the number of networks (ASNs) per country. Updated twice a day.", "https://openipdata.org/list-of-countries-by-ipv4-allocation", false, false},
		{ps, "/prefix/203.0.113.0/24", "203.0.113.0/24 Example Net AS64500",
			"203.0.113.0/24 is announced by AS64500 Example Net and located in Lisbon, Portugal.", "https://openipdata.org/prefix/203.0.113.0/24", false, false},
	} {
		body := get(c.srv, "GET", c.target).Body.String()
		if got := regexp.MustCompile(`<title>([^<]*)</title>`).FindStringSubmatch(body); got == nil || got[1] != c.title {
			t.Errorf("%s: title %q, want %q", c.target, got, c.title)
		}
		desc := metaOf(body, "description")
		if desc == "" || (c.desc != "" && desc != c.desc) || len([]rune(desc)) > 155 {
			t.Errorf("%s: description %q", c.target, desc)
		}
		if got := canonOf(body); got != c.canon {
			t.Errorf("%s: canonical %q, want %q", c.target, got, c.canon)
		}
	}
	// No description and no canonical link on pages that are not indexed.
	for _, c := range []struct {
		srv    *server
		target string
	}{
		{s, "/?2001:db8::1"}, {s, "/?1.2.3"}, {s, "/as64999"}, {s, "/asn-nope"}, {s, "/ss"},
		{ps, "/prefix/203.0.113.0/25"}, {ps, "/prefix/203.0.113.0/8"},
	} {
		w := get(c.srv, "GET", c.target)
		body := w.Body.String()
		if strings.Contains(body, `rel="canonical"`) || strings.Contains(body, `name="description"`) {
			t.Errorf("%s (%d): canonical or description on a page that is not indexed", c.target, w.Code)
		}
		if w.Code != 200 || c.target == "/ss" || strings.Contains(c.target, "/25") {
			if !strings.Contains(body, `<meta name="robots" content="noindex">`) && w.Code != 301 {
				t.Errorf("%s (%d): no noindex", c.target, w.Code)
			}
		}
	}
	// A canonical link is never on a noindex page.
	for _, target := range []string{"/", "/as64500", "/asn-example-net", "/top-asn-by-ip-address", "/prefix/203.0.113.0/25", "/?2001:db8::1", "/ss"} {
		srv := ps
		if target == "/asn-example-net" {
			srv = s // two networks here: a page, not the redirect of ps
		}
		body := get(srv, "GET", target).Body.String()
		if strings.Contains(body, `content="noindex"`) && strings.Contains(body, `rel="canonical"`) {
			t.Errorf("%s: noindex page with a canonical link", target)
		}
	}
}

func TestSEOSiteURL(t *testing.T) {
	s, _ := asnServer(t)
	s.origin = "http://127.0.0.1:9000"
	if body := get(s, "GET", "/").Body.String(); canonOf(body) != "http://127.0.0.1:9000/" {
		t.Errorf("home canonical %q", canonOf(body))
	}
	if body := get(s, "GET", "/as64500").Body.String(); canonOf(body) != "http://127.0.0.1:9000/as64500" {
		t.Errorf("network canonical %q", canonOf(body))
	}
	if body := get(s, "GET", "/robots.txt").Body.String(); !strings.Contains(body, "Sitemap: http://127.0.0.1:9000/sitemap.xml\n") {
		t.Errorf("robots %q", body)
	}
	for _, in := range []string{"https://openipdata.org/", "https://openipdata.org"} {
		if o, err := checkOrigin(in); err != nil || o != "https://openipdata.org" {
			t.Errorf("checkOrigin(%q) = %q, %v", in, o, err)
		}
	}
	for _, in := range []string{"openipdata.org", "http://example.org", "https://openipdata.org/x", "https://u@openipdata.org"} {
		if _, err := checkOrigin(in); err == nil {
			t.Errorf("checkOrigin(%q) accepted", in)
		}
	}
}

func TestCutWords(t *testing.T) {
	for _, c := range []struct {
		in   string
		max  int
		want string
	}{
		{"Short", 10, "Short"},
		{"Deutsche Telekom AG", 14, "Deutsche"},
		{"Deutsche Telekom AG", 15, "Deutsche"},
		{"Deutsche Telekom AG", 16, "Deutsche Telekom"},
		{"Verylongsinglewordname", 8, "Verylong"},
		{"  spaced   out  ", 20, "spaced out"},
		{"Ünïcödé Nëtwörk Ltd", 14, "Ünïcödé"},
	} {
		if got := cutWords(c.in, c.max); got != c.want {
			t.Errorf("cutWords(%q, %d) = %q, want %q", c.in, c.max, got, c.want)
		}
	}
	long := strings.Repeat("Very Long Organization Name ", 5)
	title, desc := orgMeta(long, 3, 10)
	if n := len([]rune(title)); n > titleLimit || !strings.HasPrefix(title, "Very Long Organization") { // the tail goes first, then the name is cut
		t.Errorf("org title %q (%d)", title, n)
	}
	if len([]rune(desc)) > 155 {
		t.Errorf("org description too long: %q", desc)
	}
	title, desc = networkMeta(4294967295, long, "United States of America", 1234567, 7654321, true)
	if n := len([]rune(title)); n > titleLimit || !strings.HasPrefix(title, "AS4294967295 Very Long") {
		t.Errorf("network title %q (%d)", title, n)
	}
	if len([]rune(desc)) > 155 {
		t.Errorf("network description too long (%d): %q", len(desc), desc)
	}
	if title, _ := prefixMeta("2001:db8:1234:5678:9abc:def0:1234:5678/128", 4294967295, "Example Net", ""); title != "2001:db8:1234:5678:9abc:def0:1234:5678/128 AS4294967295" {
		t.Errorf("no room for the name: %q", title)
	}
	if title, _ := prefixMeta("2001:db8:1234:5678:9abc:def0::/96", 4294967295, long, ""); len([]rune(title)) > titleLimit {
		t.Errorf("prefix title %q", title)
	}
}

func TestRobotsTxt(t *testing.T) {
	s, _ := asnServer(t)
	want := "User-agent: *\nDisallow: /api/\nDisallow: /resolver\nDisallow: /ip$\nDisallow: /json\nSitemap: https://openipdata.org/sitemap.xml\nSitemap: https://openipdata.org/sitemap-index.xml\n"
	w := get(s, "GET", "/robots.txt")
	if w.Code != 200 || w.Body.String() != want {
		t.Errorf("robots.txt: %d %q", w.Code, w.Body.String())
	}
	if h := w.Header(); h.Get("Content-Type") != "text/plain; charset=utf-8" || h.Get("Cache-Control") != "public, max-age=3600" {
		t.Errorf("headers %v", h)
	}
	if w := get(s, "HEAD", "/robots.txt"); w.Code != 200 || w.Body.Len() != 0 {
		t.Errorf("HEAD: %d, %d bytes", w.Code, w.Body.Len())
	}
	if w := get(s, "POST", "/robots.txt"); w.Code != 405 {
		t.Errorf("POST: %d", w.Code)
	}
	// /ss and /report/ pages stay open to crawlers but carry noindex.
	if body := get(s, "GET", "/ss").Body.String(); !strings.Contains(body, `<meta name="robots" content="noindex">`) {
		t.Error("/ss has no noindex")
	}
}

type urlset struct {
	URLs []string `xml:"url>loc"`
}

var lastmodRE = regexp.MustCompile(`^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ$`)

// sitemapMods returns the lastmod ("" when absent) of every url of a urlset.
func sitemapMods(t *testing.T, body string) map[string]string {
	t.Helper()
	var u struct {
		URLs []struct {
			Loc string `xml:"loc"`
			Mod string `xml:"lastmod"`
		} `xml:"url"`
	}
	parseXML(t, body, &u)
	m := map[string]string{}
	for _, x := range u.URLs {
		m[x.Loc] = x.Mod
	}
	return m
}

type sitemapIndex struct {
	Sitemaps []string `xml:"sitemap>loc"`
}

func parseXML(t *testing.T, body string, v any) {
	t.Helper()
	if err := xml.Unmarshal([]byte(body), v); err != nil {
		t.Fatalf("not well-formed XML: %v\n%.300s", err, body)
	}
}

// robotsBlocks reports whether a Disallow rule of robots.txt matches a path, as
// search engines read it: a prefix, or the whole path when the rule ends in $.
func robotsBlocks(t *testing.T, robots, path string) bool {
	t.Helper()
	rules := 0
	for _, l := range strings.Split(robots, "\n") {
		rule, ok := strings.CutPrefix(l, "Disallow: ")
		if !ok {
			continue
		}
		rules++
		if strings.Contains(rule, "*") {
			t.Fatalf("rule %q: this test does not read *", rule)
		}
		if whole, ok := strings.CutSuffix(rule, "$"); ok && path == whole || !ok && strings.HasPrefix(path, rule) {
			return true
		}
	}
	if rules == 0 {
		t.Fatal("no Disallow rule")
	}
	return false
}

// No page of a sitemap, and no sitemap, is blocked by robots.txt (the rule
// "/ip" once blocked /ip-ranges-by-country).
func TestRobotsLeavesPagesOpen(t *testing.T) {
	s := rangesASNServer(t)
	robots := get(s, "GET", "/robots.txt").Body.String()
	for _, p := range []string{"/ip", "/json", "/json/192.0.2.1", "/api/as64500", "/resolver"} {
		if !robotsBlocks(t, robots, p) {
			t.Errorf("%s is open", p)
		}
	}
	var idx sitemapIndex
	parseXML(t, get(s, "GET", "/sitemap-index.xml").Body.String(), &idx)
	seen := map[string]bool{}
	for _, m := range idx.Sitemaps {
		file := strings.TrimPrefix(m, "https://openipdata.org")
		w := get(s, "GET", file)
		if w.Code != 200 {
			t.Fatalf("%s: %d", file, w.Code)
		}
		var u urlset
		parseXML(t, w.Body.String(), &u)
		for _, p := range append(u.URLs, m) {
			p = strings.TrimPrefix(p, "https://openipdata.org")
			seen[p] = true
			if robotsBlocks(t, robots, p) {
				t.Errorf("robots.txt blocks %s", p)
			}
		}
	}
	for _, p := range []string{"/", "/api", "/mcp", "/bulk-ip-lookup", "/ip-ranges-by-country", "/as64500"} {
		if !seen[p] {
			t.Errorf("%s is in no sitemap, so it was not checked", p)
		}
	}
}

func TestSitemaps(t *testing.T) {
	s, _ := asnServer(t)
	check := func(target string) (string, *urlset) {
		t.Helper()
		w := get(s, "GET", target)
		if w.Code != 200 || w.Header().Get("Content-Type") != "application/xml; charset=utf-8" || w.Header().Get("Cache-Control") != "public, max-age=3600" {
			t.Fatalf("%s: %d %v", target, w.Code, w.Header())
		}
		var u urlset
		parseXML(t, w.Body.String(), &u)
		return w.Body.String(), &u
	}

	w := get(s, "GET", "/sitemap-index.xml")
	var idx sitemapIndex
	parseXML(t, w.Body.String(), &idx)
	want := []string{"https://openipdata.org/sitemap.xml", "https://openipdata.org/sitemap-networks-1.xml", "https://openipdata.org/sitemap-organizations-1.xml", "https://openipdata.org/sitemap-countries.xml", "https://openipdata.org/sitemap-ip-ranges.xml"}
	if fmt.Sprint(idx.Sitemaps) != fmt.Sprint(want) || !strings.Contains(w.Body.String(), `xmlns="http://www.sitemaps.org/schemas/sitemap/0.9"`) || w.Code != 200 {
		t.Errorf("index %v", idx.Sitemaps)
	}

	main, pages := check("/sitemap.xml")
	if !strings.Contains(main, "<urlset") || fmt.Sprint(pages.URLs) != fmt.Sprint(slices.Concat([]string{"https://openipdata.org/", "https://openipdata.org/geolite2-alternative", "https://openipdata.org/download", "https://openipdata.org/bulk-ip-lookup", "https://openipdata.org/api", "https://openipdata.org/mcp"}, blogURLs(), []string{"https://openipdata.org/top-asn-by-ip-address", "https://openipdata.org/top-asn-by-ipv6",
		"https://openipdata.org/top-organizations-by-ip-address", "https://openipdata.org/list-of-countries-by-ipv4-allocation"})) {
		t.Errorf("pages %v", pages.URLs)
	}
	mods := sitemapMods(t, main)
	for _, p := range []string{"/", "/geolite2-alternative", "/download", "/top-asn-by-ip-address", "/top-asn-by-ipv6", "/top-organizations-by-ip-address", "/list-of-countries-by-ipv4-allocation"} {
		if !lastmodRE.MatchString(mods["https://openipdata.org"+p]) {
			t.Errorf("%s lastmod %q", p, mods["https://openipdata.org"+p])
		}
	}
	if m, ok := mods["https://openipdata.org/bulk-ip-lookup"]; !ok || m != "" {
		t.Errorf("bulk lastmod %q", m)
	}
	if w := get(s, "GET", "/sitemap-pages.xml"); w.Code != 301 || w.Header().Get("Location") != "/sitemap.xml" {
		t.Errorf("pages: %d %q", w.Code, w.Header().Get("Location"))
	}
	if w := get(s, "GET", "/sitemap.xml"); w.Header().Get("ETag") == "" {
		t.Error("no etag")
	} else {
		r := httptest.NewRequest("GET", "/sitemap.xml", nil)
		r.Header.Set("If-None-Match", w.Header().Get("ETag"))
		w2 := httptest.NewRecorder()
		s.ServeHTTP(w2, r)
		if w2.Code != 304 {
			t.Errorf("etag: %d", w2.Code)
		}
	}

	_, nets := check("/sitemap-networks-1.xml")
	if len(nets.URLs) != 645 || nets.URLs[0] != "https://openipdata.org/as64500" || strings.Contains(strings.Join(nets.URLs, " "), "/as64502") {
		t.Errorf("networks: %d, first %q", len(nets.URLs), nets.URLs[0])
	}
	for i := 1; i < len(nets.URLs); i++ {
		var a, b int
		fmt.Sscanf(nets.URLs[i-1], "https://openipdata.org/as%d", &a)
		fmt.Sscanf(nets.URLs[i], "https://openipdata.org/as%d", &b)
		if a >= b {
			t.Fatalf("networks not ordered: %d then %d", a, b)
		}
	}
	_, orgs := check("/sitemap-organizations-1.xml")
	// Only organizations with two networks or more, biggest first: the page of one with a single network redirects to its network's page.
	if fmt.Sprint(orgs.URLs) != "[https://openipdata.org/asn-huge-net https://openipdata.org/asn-many-net https://openipdata.org/asn-example-net]" {
		t.Errorf("organizations %v", orgs.URLs)
	}
	for _, u := range slices.Concat(orgs.URLs, nets.URLs[:5]) { // a listed page is its own canonical
		if c := canonOf(get(s, "GET", strings.TrimPrefix(u, "https://openipdata.org")).Body.String()); c != u {
			t.Errorf("%s: canonical %q", u, c)
		}
	}
	if w := get(s, "GET", "/asn-big-net"); w.Code != 301 || w.Header().Get("Location") != "/as64503" {
		t.Errorf("organization with one network: %d %q", w.Code, w.Header().Get("Location"))
	}

	w = get(s, "HEAD", "/sitemap.xml")
	if w.Code != 200 || w.Body.Len() != 0 || w.Header().Get("Content-Length") == "" {
		t.Errorf("HEAD: %d, %d bytes", w.Code, w.Body.Len())
	}
	if w := get(s, "POST", "/sitemap.xml"); w.Code != 405 {
		t.Errorf("POST: %d", w.Code)
	}
	for _, target := range []string{"/sitemap-networks-0.xml", "/sitemap-networks-2.xml", "/sitemap-networks-01.xml", "/sitemap-networks-x.xml", "/sitemap-networks-.xml",
		"/sitemap-networks-1", "/sitemap-organizations-2.xml", "/sitemap-organizations--1.xml", "/sitemap-other.xml", "/sitemap-networks-99999999999999999999.xml", "/sitemap"} {
		if w := get(s, "GET", target); w.Code != 404 || strings.Contains(w.Body.String(), "<urlset") {
			t.Errorf("%s: %d", target, w.Code)
		}
	}
}

// The page of a network or organization that announces nothing is noindex, with
// no canonical, description or breadcrumb, and is in no sitemap.
func TestNothingAnnounced(t *testing.T) {
	path := filepath.Join(t.TempDir(), "asn-openipdata.sqlite3")
	writeASNFile(t, path, []fixtureRow{
		{asn: 64500, handle: "FULL", org: "Full Net", slug: "full-net", cc: "PT", v4: 256, v4Prefixes: []string{"203.0.113.0/24"}},
		{asn: 64501, handle: "EMPTY-ONE", org: "Empty One", slug: "empty-one", cc: "PT"},
		{asn: 64502, handle: "EMPTY-A", org: "Empty Two", slug: "empty-two", cc: "PT"},
		{asn: 64503, handle: "EMPTY-B", org: "Empty Two", slug: "empty-two", cc: "PT"},
		{asn: 64504, handle: "HALF-A", org: "Half Net", slug: "half-net", cc: "PT"},
		{asn: 64505, handle: "HALF-B", org: "Half Net", slug: "half-net", cc: "PT", v6: 1.2e24, v6Prefixes: []string{"2001:db8::/32"}}, // IPv6 only
	})
	s, err := newServer("testdata/lookup-geo.mmdb", "testdata/lookup-asn.mmdb", "X-Real-IP")
	if err != nil {
		t.Fatal(err)
	}
	s.useASN(path)
	maps := get(s, "GET", "/sitemap-networks-1.xml").Body.String() + get(s, "GET", "/sitemap-organizations-1.xml").Body.String()
	for _, c := range []struct {
		path          string
		empty, listed bool
	}{
		{"/as64500", false, true},
		{"/as64501", true, false},
		{"/as64502", true, false}, {"/asn-empty-two", true, false},
		{"/as64504", true, false}, {"/as64505", false, true}, {"/asn-half-net", false, true},
	} {
		w := get(s, "GET", c.path)
		b := w.Body.String()
		if w.Code != 200 {
			t.Errorf("%s: %d", c.path, w.Code)
		}
		if got := strings.Contains(b, `<meta name="robots" content="noindex">`); got != c.empty {
			t.Errorf("%s: noindex %v, want %v", c.path, got, c.empty)
		}
		if c.empty && (canonOf(b) != "" || metaOf(b, "description") != "" || strings.Contains(b, "ld+json")) {
			t.Errorf("%s: canonical, description or breadcrumb on a noindex page", c.path)
		}
		if !c.empty && (canonOf(b) == "" || metaOf(b, "description") == "") {
			t.Errorf("%s: no canonical or description", c.path)
		}
		if got := strings.Contains(maps, "<loc>https://openipdata.org"+c.path+"</loc>"); got != c.listed {
			t.Errorf("%s: in a sitemap %v, want %v", c.path, got, c.listed)
		}
	}
	// An organization with one network has no page: announcing or not, it redirects and is not listed.
	for p, to := range map[string]string{"/asn-full-net": "/as64500", "/asn-empty-one": "/as64501"} {
		if w := get(s, "GET", p); w.Code != 301 || w.Header().Get("Location") != to || strings.Contains(maps, "<loc>https://openipdata.org"+p+"</loc>") {
			t.Errorf("%s: %d %q", p, w.Code, w.Header().Get("Location"))
		}
	}
}

func TestSitemapChunks(t *testing.T) {
	old := sitemapChunk
	sitemapChunk = 100
	defer func() { sitemapChunk = old }()
	s, _ := asnServer(t)
	var idx sitemapIndex
	parseXML(t, get(s, "GET", "/sitemap-index.xml").Body.String(), &idx)
	// 645 networks = 7 files; 3 organizations with several networks = 1 file.
	if len(idx.Sitemaps) != 1+7+1+1+1 || idx.Sitemaps[0] != "https://openipdata.org/sitemap.xml" || idx.Sitemaps[7] != "https://openipdata.org/sitemap-networks-7.xml" || idx.Sitemaps[8] != "https://openipdata.org/sitemap-organizations-1.xml" {
		t.Errorf("index %v", idx.Sitemaps)
	}
	seen := map[string]bool{}
	for k := 1; k <= 7; k++ {
		var u urlset
		parseXML(t, get(s, "GET", fmt.Sprintf("/sitemap-networks-%d.xml", k)).Body.String(), &u)
		want := 100
		if k == 7 {
			want = 45
		}
		if len(u.URLs) != want {
			t.Errorf("file %d: %d urls, want %d", k, len(u.URLs), want)
		}
		for _, x := range u.URLs {
			if seen[x] {
				t.Errorf("%s twice", x)
			}
			seen[x] = true
		}
	}
	if len(seen) != 645 {
		t.Errorf("%d networks in all", len(seen))
	}
	if w := get(s, "GET", "/sitemap-networks-8.xml"); w.Code != 404 {
		t.Errorf("past the end: %d", w.Code)
	}
}

func TestSitemapsWithoutData(t *testing.T) {
	s := fixtureServer(t) // no ASN data
	w := get(s, "GET", "/sitemap-index.xml")
	if w.Code != 503 || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Retry-After") == "" {
		t.Errorf("index %d %v", w.Code, w.Header())
	}
	// The main sitemap does not need ASN data.
	if w := get(s, "GET", "/sitemap.xml"); w.Code != 200 || !strings.Contains(w.Body.String(), "<loc>https://openipdata.org/top-asn-by-ipv6</loc>") {
		t.Errorf("main: %d", w.Code)
	}
	// A file that is not loaded gives no date, never a made-up one.
	e, err := newServer("", "", "X-Real-IP")
	if err != nil {
		t.Fatal(err)
	}
	body := get(e, "GET", "/sitemap.xml").Body.String()
	for u, m := range sitemapMods(t, body) { // the blog dates are the posts' own, not data dates
		if m != "" && !strings.HasPrefix(u, "https://openipdata.org/blog") {
			t.Errorf("date without data: %s %s", u, m)
		}
	}
	// ASN MMDB loaded but no SQLite: the rankings (built from SQLite) have no date.
	m := sitemapMods(t, body2(t, s))
	if m["https://openipdata.org/top-asn-by-ipv6"] != "" || m["https://openipdata.org/download"] == "" {
		t.Errorf("mmdb without sqlite: %v", m)
	}
	// With the geo file only, the rankings (ASN data) still have no date.
	g, err := newServer("testdata/lookup-geo.mmdb", "", "X-Real-IP")
	if err != nil {
		t.Fatal(err)
	}
	mods := sitemapMods(t, get(g, "GET", "/sitemap.xml").Body.String())
	if mods["https://openipdata.org/top-asn-by-ipv6"] != "" || mods["https://openipdata.org/download"] == "" {
		t.Errorf("geo only: %v", mods)
	}
	for _, target := range []string{"/sitemap-networks-1.xml", "/sitemap-organizations-1.xml"} {
		if w := get(s, "GET", target); w.Code != 503 || w.Header().Get("Retry-After") == "" || w.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s: %d %v", target, w.Code, w.Header())
		}
	}
	if w := get(s, "GET", "/sitemap-networks-x.xml"); w.Code != 404 {
		t.Errorf("malformed k without data: %d", w.Code)
	}
}

func TestSEOHomeVariantsNotIndexed(t *testing.T) {
	s, _ := asnServer(t)
	for _, target := range []string{"/?2001:db8::1", "/?203.0.113.9"} {
		body := get(s, "GET", target).Body.String()
		if strings.Contains(body, `rel="canonical"`) || strings.Contains(body, `name="description"`) {
			t.Errorf("%s: canonical or description", target)
		}
	}
	// No client address (no X-Real-IP): "Address unknown".
	w := get(s, "GET", "/")
	t.Logf("address unknown home: canonical %q, description %q", canonOf(w.Body.String()), metaOf(w.Body.String(), "description"))
}

func body2(t *testing.T, s *server) string {
	t.Helper()
	return get(s, "GET", "/sitemap.xml").Body.String()
}

// blogURLs are the blog entries of /sitemap.xml: the list, then every post newest first.
func blogURLs() []string {
	u := []string{"https://openipdata.org/blog"}
	for _, p := range blogPosts {
		u = append(u, "https://openipdata.org"+p.Href)
	}
	return u
}
