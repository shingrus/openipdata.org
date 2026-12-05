package main

// Titles that are never cut mid-phrase, the Open Graph tags, the JSON-LD blocks,
// the first heading of a page, the sitemap index and the closing line of the
// API, MCP and download pages.

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// alsoLine is the closing line of /api, /mcp and /download: the same links in
// the same order, the page itself left out.
func alsoLine(skip string) string {
	var l []string
	for _, x := range []struct{ id, href, text string }{
		{"api", "/api", "JSON API"}, {"mcp", "/mcp", "MCP server"}, {"download", "/download", "Download"},
		{"", "/openapi.json", "OpenAPI"}, {"", "/geolite2-alternative", "Compare with GeoLite2"},
	} {
		if x.id != skip {
			l = append(l, `<a href="`+x.href+`">`+x.text+`</a>`)
		}
	}
	return `<p class="small">` + strings.Join(l, " · ") + `</p>`
}

func TestAlsoLineIsTheSameOnThreePages(t *testing.T) {
	s, _ := asnServer(t)
	for _, c := range []struct{ path, skip string }{{"/api", "api"}, {"/mcp", "mcp"}, {"/download", "download"}} {
		body := get(s, "GET", c.path).Body.String()
		if strings.Count(body, `<p class="small">`) != 1 || !strings.Contains(body, alsoLine(c.skip)) {
			t.Errorf("%s: closing line", c.path)
		}
	}
}

func TestCutTitle(t *testing.T) {
	for _, c := range []struct {
		in   string
		max  int
		want string
	}{
		{"Short", 60, "Short"},
		{"Is this IP a Tor exit, a VPN or a botnet? A free risk score", 50, "Is this IP a Tor exit, a VPN or a botnet?"},
		{"The city of the router: located neighbours vouch for the unknown", 60, "The city of the router"},
		{"Portland, Maine is not Portland, Oregon: placing cities by region", 60, "Portland, Maine is not Portland, Oregon"},
		{"University of Southern California, Information Sciences Institute", 40, "University of Southern California"},
		{"Cities for the Amazon and Oracle cloud regions of the world", 40, "Cities for the Amazon and Oracle cloud"},         // a word boundary: no clause to cut at
		{"Cities for the Amazon and Oracle cloud regions of the world", 49, "Cities for the Amazon and Oracle cloud regions"}, // never ends on "of"
		{"Cities for the Amazon and the", 25, "Cities for the Amazon"},                                                        // never ends on "and"
		{"Prefix lists of 1,000 networks and more", 25, "Prefix lists of 1,000"},                                              // the comma of a number is no clause
	} {
		got := cutTitle(c.in, c.max)
		if got != c.want || utf8.RuneCountInString(got) > c.max {
			t.Errorf("cutTitle(%q, %d) = %q, want %q", c.in, c.max, got, c.want)
		}
	}
}

func TestPostTitle(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		// 59 characters: fits alone but not with the site name.
		{"Is this IP a Tor exit, a VPN or a botnet? A free risk score", "Is this IP a Tor exit, a VPN or a botnet? A free risk score"},
		// 64: cut at the colon, the short rest takes the site name.
		{"The city of the router: located neighbours vouch for the unknown", "The city of the router | openipdata.org"},
		{"Portland, Maine is not Portland, Oregon: placing cities by region", "Portland, Maine is not Portland, Oregon | openipdata.org"},
		{"City from M-Lab speed test servers", "City from M-Lab speed test servers | openipdata.org"},
	} {
		if got := postTitle(c.in); got != c.want {
			t.Errorf("postTitle(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	// Every real post: within the limit, never ends on a joining word or a separator.
	for _, p := range blogPosts {
		got := postTitle(p.Title)
		core := strings.TrimSuffix(got, siteTail)
		last := core[strings.LastIndexByte(core, ' ')+1:]
		if n := utf8.RuneCountInString(got); n > titleLimit || titleStop[strings.ToLower(last)] || strings.HasSuffix(core, ":") || strings.HasSuffix(core, ",") {
			t.Errorf("%s: title %q (%d)", p.Slug, got, n)
		}
	}
}

func TestFitTitleKeepsTheNameFirst(t *testing.T) {
	for _, c := range []struct {
		n    uint32
		name string
		want string
	}{
		{4, "University of Southern California", "AS4 University of Southern California: IP ranges"},
		{15169, "Google LLC", "AS15169 Google LLC: IP ranges and prefixes"},
		{1, "Level 3 Parent LLC", "AS1 Level 3 Parent LLC: IP ranges and prefixes"},
		{4294967295, "Telecommunications Company of the Republic of Somewhere", "AS4294967295 Telecommunications Company of the Republic"},
		{8075, "Microsoft Corporation, a very long legal name that goes on and on and on", "AS8075 Microsoft Corporation"},
	} {
		title, _ := networkMeta(c.n, c.name, "United States", 1, 1, true)
		if title != c.want || utf8.RuneCountInString(title) > titleLimit {
			t.Errorf("AS%d: %q, want %q", c.n, title, c.want)
		}
	}
	// The organization title: the tail shortens first, the site name goes before the name is cut.
	for _, c := range []struct{ name, want string }{
		{"Google LLC", "Google LLC: AS numbers and IP ranges | openipdata.org"},
		{"University of Southern California", "University of Southern California: AS numbers and IP ranges"},
		{"The Regents of the University of California", "The Regents of the University of California: IP ranges"},
		{"Deutsche Telekom Global Business and Carrier Services Division GmbH", "Deutsche Telekom Global Business and Carrier Services"},
	} {
		title, desc := orgMeta(c.name, 2, 1024)
		if title != c.want || utf8.RuneCountInString(title) > titleLimit {
			t.Errorf("%q: %q, want %q", c.name, title, c.want)
		}
		if n := utf8.RuneCountInString(desc); n < 70 || n > 160 {
			t.Errorf("%q: description of %d characters: %q", c.name, n, desc)
		}
	}
	if _, desc := orgMeta("Solo Net", 1, 256); desc != "Solo Net operates 1 network (ASN) with 256 IPv4 addresses. List of AS numbers, IP ranges and prefixes by country." {
		t.Errorf("singular: %q", desc)
	}
}

func TestRankingTitlesAndDescriptions(t *testing.T) {
	want := map[string]string{
		"/top-asn-by-ip-address":                "Top ASN by IPv4 addresses: largest networks | openipdata.org",
		"/top-asn-by-ipv6":                      "Top ASN by IPv6 space (/64 networks) | openipdata.org",
		"/top-organizations-by-ip-address":      "Top organizations by IPv4 addresses | openipdata.org",
		"/list-of-countries-by-ipv4-allocation": "Countries by IPv4 allocation | openipdata.org",
	}
	for _, r := range rankings {
		if r.title != want[r.path] || utf8.RuneCountInString(r.title) > titleLimit {
			t.Errorf("%s: title %q", r.path, r.title)
		}
		if n := utf8.RuneCountInString(r.desc); n < 70 || n > 160 {
			t.Errorf("%s: description of %d characters", r.path, n)
		}
		// The h1 holds "ASN" where the title does.
		if strings.Contains(r.title, "ASN") != strings.Contains(r.h1, "ASN") {
			t.Errorf("%s: h1 %q, title %q", r.path, r.h1, r.title)
		}
	}
	for _, d := range []string{downloadDesc, apiDesc, mcpDesc, homeDesc} {
		if n := utf8.RuneCountInString(d); n < 70 || n > 160 {
			t.Errorf("description of %d characters: %q", n, d)
		}
	}
	for _, ti := range []string{downloadTitle, apiTitle, mcpTitle, homeTitle, compareTitle, bulkTitle, blogTitle} {
		if n := utf8.RuneCountInString(ti); n > titleLimit {
			t.Errorf("title of %d characters: %q", n, ti)
		}
	}
	if downloadDesc == homeDesc {
		t.Error("download and home share a description")
	}
}

// ogTags returns the content of every og: and twitter: meta tag of a page.
func ogTags(body string) map[string]string {
	m := map[string]string{}
	for _, x := range regexp.MustCompile(`<meta (?:property|name)="((?:og|twitter):[a-z_]+)" content="([^"]*)">`).FindAllStringSubmatch(body, -1) {
		m[x[1]] = x[2]
	}
	return m
}

func TestOpenGraphOnIndexablePagesOnly(t *testing.T) {
	s, _ := asnServer(t)
	ps := prefixServer(t)
	post := "/blog/" + blogPosts[0].Slug
	for _, c := range []struct {
		srv    *server
		target string
		hdr    []string
	}{
		{s, "/", nil}, {s, "/", []string{"X-Real-IP", "203.0.113.9"}}, {s, "/as64500", nil}, {s, "/asn-example-net", nil}, {s, "/top-asn-by-ip-address", nil},
		{s, "/portugal-asn-list", nil}, {s, "/api", nil}, {s, "/mcp", nil}, {s, "/download", nil}, {s, "/bulk-ip-lookup", nil},
		{s, "/geolite2-alternative", nil}, {s, "/blog", nil}, {s, post, nil}, {ps, "/prefix/203.0.113.0/24", nil},
	} {
		body := fromPeer(c.srv, c.target, "127.0.0.1:1", c.hdr...).Body.String()
		og := ogTags(body)
		typ := "website"
		if c.target == post {
			typ = "article"
		}
		title := regexp.MustCompile(`<title>([^<]*)</title>`).FindStringSubmatch(body)[1]
		want := map[string]string{
			"og:title": title, "og:description": metaOf(body, "description"), "og:url": canonOf(body),
			"og:type": typ, "og:site_name": "openipdata.org", "twitter:card": "summary",
		}
		if want["og:description"] == "" || want["og:url"] == "" {
			t.Errorf("%s: no description or canonical", c.target)
		}
		for k, v := range want {
			if og[k] != v {
				t.Errorf("%s: %s = %q, want %q", c.target, k, og[k], v)
			}
		}
		if len(og) != len(want) || strings.Contains(body, "og:image") || strings.Contains(body, "twitter:image") {
			t.Errorf("%s: tags %v", c.target, og)
		}
	}
	// A page without a canonical link has none: lookups, status, search, errors, a report.
	for _, target := range []string{"/?203.0.113.9", "/?nothing-here", "/status", "/as1", "/blog/page/2", "/asn-nothing"} {
		body := get(s, "GET", target).Body.String()
		if strings.Contains(body, `property="og:`) || strings.Contains(body, `name="twitter:`) {
			t.Errorf("%s: Open Graph tags on a page that is not indexed", target)
		}
	}
}

// ldBlocks returns the JSON-LD objects of a page (a block may be one object or a list).
func ldBlocks(t *testing.T, body string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, m := range regexp.MustCompile(`(?s)<script type="application/ld\+json">(.*?)</script>`).FindAllStringSubmatch(body, -1) {
		var one map[string]any
		if json.Unmarshal([]byte(m[1]), &one) == nil {
			out = append(out, one)
			continue
		}
		var many []map[string]any
		if err := json.Unmarshal([]byte(m[1]), &many); err != nil {
			t.Fatalf("not JSON: %v", err)
		}
		out = append(out, many...)
	}
	return out
}

func ldTypes(l []map[string]any) string {
	var t []string
	for _, b := range l {
		t = append(t, b["@type"].(string))
	}
	return strings.Join(t, ",")
}

func TestJSONLDBlocks(t *testing.T) {
	s, _ := asnServer(t)
	// Home: the site and its organization, the same for every visitor and no address in it.
	a := fromPeer(s, "/", "127.0.0.1:1", "X-Real-IP", "203.0.113.9").Body.String()
	b := fromPeer(s, "/", "127.0.0.1:1", "X-Real-IP", "198.51.100.7").Body.String()
	la, lb := ldBlocks(t, a), ldBlocks(t, b)
	if ldTypes(la) != "WebSite,Organization" || ldTypes(lb) != ldTypes(la) {
		t.Fatalf("home blocks %s", ldTypes(la))
	}
	if la[0]["url"] != "https://openipdata.org/" || la[0]["name"] != "openipdata.org" {
		t.Errorf("WebSite %v", la[0])
	}
	if sa, _ := la[1]["sameAs"].([]any); len(sa) != 1 || sa[0] != repoURL || !strings.Contains(a, `href="`+repoURL+`"`) {
		t.Errorf("Organization %v", la[1])
	}
	raw := regexp.MustCompile(`(?s)<script type="application/ld\+json">(.*?)</script>`)
	if raw.FindStringSubmatch(a)[1] != raw.FindStringSubmatch(b)[1] || strings.Contains(raw.FindStringSubmatch(a)[1], "203.0.113") {
		t.Error("the home block depends on the visitor")
	}
	if strings.Contains(get(s, "GET", "/?203.0.113.9").Body.String(), "ld+json") {
		t.Error("JSON-LD on a lookup page")
	}
	// Ranking pages and country lists: an ItemList of at most ten entries.
	for _, target := range []string{"/top-asn-by-ip-address", "/top-asn-by-ipv6", "/top-organizations-by-ip-address", "/list-of-countries-by-ipv4-allocation", "/germany-asn-list", "/portugal-asn-list"} {
		l := ldBlocks(t, get(s, "GET", target).Body.String())
		if ldTypes(l) != "ItemList" {
			t.Errorf("%s: blocks %s", target, ldTypes(l))
			continue
		}
		items, _ := l[0]["itemListElement"].([]any)
		if len(items) == 0 || len(items) > maxLDItems {
			t.Errorf("%s: %d items", target, len(items))
		}
		for i, it := range items {
			m := it.(map[string]any)
			if m["@type"] != "ListItem" || int(m["position"].(float64)) != i+1 || m["name"] == "" || !strings.HasPrefix(m["url"].(string), "https://openipdata.org/") {
				t.Errorf("%s: item %v", target, m)
			}
		}
	}
	// The first entry of the IPv4 ranking is the first row of its table.
	l := ldBlocks(t, get(s, "GET", "/top-asn-by-ip-address").Body.String())
	if first := l[0]["itemListElement"].([]any)[0].(map[string]any); !strings.HasPrefix(first["name"].(string), "AS") || !strings.HasPrefix(first["url"].(string), "https://openipdata.org/as") {
		t.Errorf("first item %v", first)
	}
	// /mcp: a free WebAPI, like /api.
	m := ldBlocks(t, get(s, "GET", "/mcp").Body.String())
	if ldTypes(m) != "WebAPI" || m[0]["isAccessibleForFree"] != true || m[0]["url"] != "https://openipdata.org/mcp" || m[0]["offers"].(map[string]any)["price"] != "0" {
		t.Errorf("/mcp block %v", m)
	}
	if p := m[0]["provider"].(map[string]any); p["name"] != "openipdata.org" || m[0]["description"] != mcpDesc {
		t.Errorf("/mcp provider %v", p)
	}
	if ldTypes(ldBlocks(t, get(s, "GET", "/api").Body.String())) != "WebAPI" {
		t.Error("/api block")
	}
}

// firstHeading is the first h1..h6 tag of a page.
func firstHeading(body string) string {
	m := regexp.MustCompile(`<h[1-6][ >]`).FindString(body)
	return strings.TrimRight(m, " >")
}

func TestH1IsTheFirstHeading(t *testing.T) {
	s, _ := asnServer(t)
	ps := prefixServer(t)
	for _, c := range []struct {
		srv    *server
		target string
		h1     string
	}{
		{s, "/blog", "<h1>Blog</h1>"}, {s, "/blog/" + blogPosts[0].Slug, "<h1>" + blogPosts[0].Title + "</h1>"},
		{s, "/as64500", "<h1>AS64500 Example Net</h1>"}, {s, "/asn-example-net", "<h1>Example Net</h1>"},
		{ps, "/prefix/203.0.113.0/24", "<h1>203.0.113.0/24</h1>"}, {s, "/status", "<h1>Server</h1>"},
		{s, "/?203.0.113.9", "<h1>"}, {s, "/?1.2.3", "<h1>Lookup</h1>"}, {s, "/", "<h1 class=\"tag\">Free IP geolocation database</h1>"},
		{s, "/api", "<h1>IP geolocation API</h1>"}, {s, "/mcp", "<h1>IP geolocation MCP server</h1>"},
		{s, "/download", "<h1>IP geolocation database download</h1>"}, {s, "/top-asn-by-ip-address", "<h1>Top ASN by IPv4 addresses</h1>"},
		{s, "/germany-asn-list", "<h1>Germany ASN list</h1>"},
	} {
		body := get(c.srv, "GET", c.target).Body.String()
		if firstHeading(body) != "<h1" || strings.Count(body, "<h1") != 1 || !strings.Contains(body, c.h1) {
			t.Errorf("%s: first heading %q, %d h1, want %s", c.target, firstHeading(body), strings.Count(body, "<h1"), c.h1)
		}
	}
	// An unknown network has no name to add.
	if b := get(s, "GET", "/as64500").Body.String(); !strings.Contains(b, "<h2>Example Net</h2>") {
		t.Error("the name is not the h2 of the band")
	}
}

func TestSitemapIndexLeadsWithTheCorePages(t *testing.T) {
	s, _ := asnServer(t)
	var idx sitemapIndex
	parseXML(t, get(s, "GET", "/sitemap-index.xml").Body.String(), &idx)
	if len(idx.Sitemaps) < 2 || idx.Sitemaps[0] != "https://openipdata.org/sitemap.xml" {
		t.Errorf("index %v", idx.Sitemaps)
	}
}

func TestStaticPagesHaveTheBuildTimeAsLastmod(t *testing.T) {
	old := buildTime
	defer func() { buildTime = old }()
	buildTime = time.Date(2026, 12, 5, 9, 30, 0, 0, time.UTC)
	s, _ := asnServer(t)
	m := sitemapMods(t, get(s, "GET", "/sitemap.xml").Body.String())
	for _, p := range []string{"/api", "/mcp", "/bulk-ip-lookup"} {
		if got := m["https://openipdata.org"+p]; got != "2026-12-05T09:30:00Z" {
			t.Errorf("%s lastmod %q", p, got)
		}
	}
	// A build without the time gives no date, never a made-up one.
	buildTime = time.Time{}
	s2, _ := asnServer(t)
	m = sitemapMods(t, get(s2, "GET", "/sitemap.xml").Body.String())
	for _, p := range []string{"/api", "/mcp", "/bulk-ip-lookup"} {
		if got := m["https://openipdata.org"+p]; got != "" {
			t.Errorf("%s lastmod %q without a build time", p, got)
		}
	}
}

// The landing pages a post is about are linked from it once, with the keyword as the link text.
func TestPostsLinkTheirLandingPage(t *testing.T) {
	for slug, link := range map[string]struct{ href, text string }{
		"bulk-ip-lookup":        {"/bulk-ip-lookup", "bulk ip lookup"},
		"geolite2-comparison":   {"/geolite2-alternative", "geolite2 alternative"},
		"geolite2-layout-files": {"/download", "download the database"},
		"ip-risk-score":         {"/api", "ip geolocation api"},
	} {
		var body string
		for _, p := range blogPosts {
			if p.Slug == slug {
				body = string(p.Body)
			}
		}
		links := regexp.MustCompile(`<a href="`+regexp.QuoteMeta(link.href)+`">([^<]*)</a>`).FindAllStringSubmatch(body, -1)
		if len(links) != 1 || !strings.Contains(strings.ToLower(links[0][1]), link.text) {
			t.Errorf("%s: links to %s: %v", slug, link.href, links)
		}
	}
	// The same post links /api once, whatever its other links.
	for _, p := range blogPosts {
		if n := strings.Count(string(p.Body), `href="/api"`); n > 1 {
			t.Errorf("%s links /api %d times", p.Slug, n)
		}
	}
}
