package main

import (
	"fmt"
	"net/netip"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestCountrySlug(t *testing.T) {
	for name, want := range map[string]string{
		"United Kingdom":                   "united-kingdom",
		"Côte d'Ivoire":                    "cote-d-ivoire",
		"Åland Islands":                    "aland-islands",
		"São Tomé and Príncipe":            "sao-tome-and-principe",
		"Curaçao":                          "curacao",
		"Réunion":                          "reunion",
		"Türkiye":                          "turkiye",
		"Saint Barthélemy":                 "saint-barthelemy",
		"Bonaire, Sint Eustatius and Saba": "bonaire-sint-eustatius-and-saba",
		"ÉÀÑ  Øß Æ":                        "ean-oss-ae",
		"  --  ":                           "",
		"":                                 "",
		"中国":                               "",
	} {
		if got := countrySlug(name); got != want {
			t.Errorf("countrySlug(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestCountrySlugIndex(t *testing.T) {
	d := &asnData{countries: []countryRow{
		{cc: "AA", name: "Same Name", v4: 100}, {cc: "BB", name: "Same-Name", v4: 50}, {cc: "CC", name: "Other", v4: 10},
		{cc: "ZZ", name: "中国", v4: 5}, {cc: "YY", name: "Same Name", v4: 1},
	}}
	d.indexCountries()
	want := map[string]string{"AA": "same-name", "BB": "same-name-bb", "CC": "other", "ZZ": "zz", "YY": "same-name-yy"}
	for cc, slug := range want {
		if d.cslug[cc] != slug || d.cbySlug[slug] != cc {
			t.Errorf("%s: slug %q (back %q), want %q", cc, d.cslug[cc], d.cbySlug[d.cslug[cc]], slug)
		}
	}
}

func TestCountryRoutes(t *testing.T) {
	s, _ := asnServer(t)
	for _, c := range []struct {
		name, target string
		code         int
		loc          string
		want, not    []string
	}{
		{"canonical", "/germany-asn-list", 200, "", []string{
			"<title>Germany ASN list: networks by IPv4 addresses</title>", "<h1>Germany ASN list</h1>", `<span class="r">520 networks</span>`,
			`<link rel="canonical" href="https://openipdata.org/germany-asn-list">`, `<a href="/as65519">AS65519</a>`, `<p class="note"><span>1</span> · <a href="/germany-asn-list/2">2</a></p>`, `value=""`,
			"<th class=\"n s\">IPv6 /64 networks</th>", "<th class=\"n\">IPv4 addresses</th>", `<td><a href="/asn-huge-net">Huge Net</a></td>`,
		}, []string{`content="noindex"`, "France", "more networks"}},
		{"upper case", "/Germany-ASN-list", 301, "/germany-asn-list", nil, nil},
		{"all upper", "/GERMANY-ASN-LIST", 301, "/germany-asn-list", nil, nil},
		{"code", "/de-asn-list", 301, "/germany-asn-list", nil, nil},
		{"code upper", "/DE-asn-list", 301, "/germany-asn-list", nil, nil},
		{"code mixed", "/Pt-asn-list", 301, "/portugal-asn-list", nil, nil},
		{"unknown code", "/xx-asn-list", 404, "", []string{"Country not found", `content="noindex"`}, nil},
		{"unknown", "/narnia-asn-list", 404, "", []string{"<h1>Not found</h1>", "Country not found", `content="noindex"`}, nil},
		{"bad characters", "/ger_many-asn-list", 404, "", nil, nil},
		{"no slug", "/-asn-list", 404, "", nil, []string{"Country not found"}},
		{"suffix only", "/asn-list", 404, "", nil, nil},
		{"small country", "/portugal-asn-list", 200, "", []string{"<h1>Portugal ASN list</h1>", `<span class="r">2 networks</span>`, `<a href="/as64500">AS64500</a>`}, []string{`class="note"`}},
		{"spain only has networks with addresses", "/spain-asn-list", 200, "", []string{`<span class="r">3 networks</span>`}, nil},
	} {
		w := get(s, "GET", c.target)
		if w.Code != c.code {
			t.Errorf("%s: status %d, want %d", c.name, w.Code, c.code)
		}
		if got := w.Header().Get("Location"); got != c.loc {
			t.Errorf("%s: Location %q, want %q", c.name, got, c.loc)
		}
		if c.loc != "" && w.Header().Get("Cache-Control") != asnCache {
			t.Errorf("%s: cache %q", c.name, w.Header().Get("Cache-Control"))
		}
		body := w.Body.String()
		for _, x := range c.want {
			if !strings.Contains(body, x) {
				t.Errorf("%s: page lacks %q", c.name, x)
			}
		}
		for _, x := range c.not {
			if strings.Contains(body, x) {
				t.Errorf("%s: page has %q", c.name, x)
			}
		}
	}
}

func TestCountryPageContent(t *testing.T) {
	s, _ := asnServer(t)
	w := get(s, "GET", "/germany-asn-list")
	body := w.Body.String()
	desc := metaOf(body, "description")
	if want := "All 520 networks (autonomous systems) registered in Germany, ranked by announced IPv4 addresses, with their organizations and IPv6 space."; desc != want {
		t.Errorf("description %q", desc)
	}
	// Ranked by IPv4 addresses, biggest first: 10+519 = 529 is AS65519; 500 rows, 20 on page 2.
	rows := regexp.MustCompile(`<td class="a"><a href="/as(\d+)">`).FindAllStringSubmatch(body, -1)
	if len(rows) != 500 || rows[0][1] != "65519" || rows[1][1] != "65518" {
		t.Errorf("%d rows, first %v", len(rows), rows[:2])
	}
	// ETag and 304; served with the page headers.
	etag := w.Header().Get("ETag")
	if etag == "" || w.Header().Get("Cache-Control") != edgeCache || w.Header().Get("Content-Security-Policy") == "" {
		t.Errorf("headers %v", w.Header())
	}
	if w2 := get(s, "GET", "/germany-asn-list", "If-None-Match", etag); w2.Code != 304 || w2.Body.Len() != 0 {
		t.Errorf("If-None-Match: %d", w2.Code)
	}
	if w2 := get(s, "HEAD", "/germany-asn-list"); w2.Code != 200 || w2.Body.Len() != 0 {
		t.Errorf("HEAD: %d", w2.Code)
	}
	// The same bytes every time (rendered once).
	if get(s, "GET", "/germany-asn-list").Header().Get("ETag") != etag {
		t.Error("ETag changed")
	}
	// A prefix of the lookup bar page and visitor data are not in it.
	if strings.Contains(body, "X-Real-IP") {
		t.Error("visitor data")
	}
	// Long names keep the title whole.
	if title, _ := countryMeta("Democratic Republic of the Congo", 12, 1); title != "Democratic Republic of the Congo ASN list" {
		t.Errorf("long title %q", title)
	}
	if title, desc := countryMeta("Democratic Republic of the Congo", 123456, 1); len([]rune(title)) > titleLimit || len([]rune(desc)) > 155 {
		t.Errorf("long meta %q %q", title, desc)
	}
}

// The further pages of a country: 500 rows each, the rank continues, every
// network on exactly one page.
func TestCountryPages(t *testing.T) {
	s, _ := asnServer(t)
	w := get(s, "GET", "/germany-asn-list/2")
	body := w.Body.String()
	if w.Code != 200 || w.Header().Get("Cache-Control") != edgeCache || w.Header().Get("ETag") == "" || w.Header().Get("Content-Security-Policy") == "" {
		t.Fatalf("page 2: %d %v", w.Code, w.Header())
	}
	for _, x := range []string{"<title>Germany ASN list: networks by IPv4 addresses, page 2</title>", "<h1>Germany ASN list</h1>", `<span class="r">520 networks</span>`,
		`<link rel="canonical" href="https://openipdata.org/germany-asn-list/2">`, `<p class="note"><a href="/germany-asn-list">1</a> · <span>2</span></p>`,
		`<td class="r">501</td><td class="a"><a href="/as65019">AS65019</a></td>`, `<td class="r">520</td><td class="a"><a href="/as65000">AS65000</a></td>`,
		`"url":"https://openipdata.org/as65019"`} {
		if !strings.Contains(body, x) {
			t.Errorf("page 2 lacks %q", x)
		}
	}
	if strings.Contains(body, `content="noindex"`) || strings.Contains(body, "more networks") {
		t.Error("page 2 is noindex or has the old note")
	}
	if want, got := "Networks 501 to 520 of 520 registered in Germany, ranked by announced IPv4 addresses, with their organizations and IPv6 space.", metaOf(body, "description"); got != want {
		t.Errorf("description %q", got)
	}
	if w2 := get(s, "GET", "/germany-asn-list/2", "If-None-Match", w.Header().Get("ETag")); w2.Code != 304 {
		t.Errorf("If-None-Match: %d", w2.Code)
	}

	row := regexp.MustCompile(`<td class="a"><a href="/as(\d+)">`)
	seen := map[string]int{}
	for _, p := range []string{"/germany-asn-list", "/germany-asn-list/2"} {
		for _, m := range row.FindAllStringSubmatch(get(s, "GET", p).Body.String(), -1) {
			seen[m[1]]++
		}
	}
	for i := range 520 {
		if n := seen[fmt.Sprint(65000+i)]; n != 1 {
			t.Errorf("AS%d is on %d pages", 65000+i, n)
		}
	}
	if len(seen) != 520 {
		t.Errorf("%d networks on the pages", len(seen))
	}

	for target, loc := range map[string]string{
		"/germany-asn-list/1": "/germany-asn-list", "/Germany-ASN-list/1": "/germany-asn-list", "/de-asn-list/1": "/germany-asn-list",
		"/Germany-ASN-list/2": "/germany-asn-list/2", "/GERMANY-ASN-LIST/2": "/germany-asn-list/2", "/de-asn-list/2": "/germany-asn-list/2",
		"/germany-asn-list/": "/germany-asn-list", // the trailing slash rule of every one-segment path
	} {
		if w := get(s, "GET", target); w.Code != 301 || w.Header().Get("Location") != loc || w.Header().Get("Cache-Control") != asnCache {
			t.Errorf("%s: %d %q %q", target, w.Code, w.Header().Get("Location"), w.Header().Get("Cache-Control"))
		}
	}
	empty := fixtureServer(t)
	noPage := func(srv *server, p string) {
		if w := get(srv, "GET", p); w.Code != 404 || w.Header().Get("Cache-Control") != edgeCache || w.Header().Get("Location") != "" ||
			!strings.Contains(w.Body.String(), "Page not found") || !strings.Contains(w.Body.String(), `content="noindex"`) {
			t.Errorf("%s: %d %q %q", p, w.Code, w.Header().Get("Cache-Control"), w.Header().Get("Location"))
		}
	}
	for _, p := range []string{"/germany-asn-list/3", "/germany-asn-list/0", "/germany-asn-list/01", "/germany-asn-list/02",
		"/germany-asn-list/99999999999999999999", "/Germany-asn-list/01", "/de-asn-list/0", "/portugal-asn-list/2"} {
		noPage(s, p)
	}
	noPage(empty, "/germany-asn-list/01")
	if w := get(s, "GET", "/narnia-asn-list/2"); w.Code != 404 || w.Header().Get("Cache-Control") != edgeCache || !strings.Contains(w.Body.String(), "Country not found") {
		t.Errorf("unknown country, page 2: %d", w.Code)
	}
	// Anything but digits after the slash is an unknown path like any other.
	unknown := get(s, "GET", "/zzz-unknown-path")
	if unknown.Code != 404 || unknown.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("unknown path: %d %v", unknown.Code, unknown.Header())
	}
	for _, p := range []string{"/germany-asn-list/x", "/germany-asn-list/+2", "/germany-asn-list/-1", "/germany-asn-list/2/", "/germany-asn-list/1/",
		"/germany-asn-list//", "/germany-asn-list/2/3", "/germany-asn-list/a.php", "/germany-asn-list/.env", "/Germany-asn-list/x", "/de-asn-list/x"} {
		w := get(s, "GET", p)
		if w.Code != unknown.Code || w.Body.String() != unknown.Body.String() || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Location") != "" {
			t.Errorf("%s: %d %q %q", p, w.Code, w.Header().Get("Cache-Control"), w.Body.String()[:min(60, w.Body.Len())])
		}
	}

	if w := get(empty, "GET", "/germany-asn-list/2"); w.Code != 503 {
		t.Errorf("no data: %d", w.Code)
	}
	if w := get(empty, "GET", "/Germany-asn-list/2"); w.Code != 301 || w.Header().Get("Location") != "/germany-asn-list/2" {
		t.Errorf("case without data: %d %q", w.Code, w.Header().Get("Location"))
	}

	for n, want := range map[int]int{0: 1, 1: 1, 500: 1, 501: 2, 1000: 2, 1001: 3} {
		if got := countryPages(n); got != want {
			t.Errorf("countryPages(%d) = %d, want %d", n, got, want)
		}
	}
	title, desc := countryMeta("United States", 2648, 2)
	if title != "United States ASN list: networks by IPv4 addresses, page 2" || !strings.HasPrefix(desc, "Networks 501 to 1,000 of 2,648 registered in United States, ") {
		t.Errorf("meta %q %q", title, desc)
	}
	title, desc = countryMeta("Democratic Republic of the Congo", 123456, 247)
	if !strings.HasSuffix(title, "ASN list, page 247") || len([]rune(title)) > titleLimit || len([]rune(desc)) > 155 {
		t.Errorf("long meta %q %q", title, desc)
	}
}

// The pages at their edges; the rank has no thousands separator.
func TestCountryPageCounts(t *testing.T) {
	var rows []fixtureRow
	add := func(cc, country string, n int) {
		for range n {
			asn := int64(64500 + len(rows))
			rows = append(rows, fixtureRow{asn: asn, cc: cc, v4: 1, country: country})
		}
	}
	add("PT", "Portugal", 500)
	add("ES", "Spain", 501)
	add("FR", "France", 1000)
	s := netServer(t, rows)
	rank := regexp.MustCompile(`<td class="r">([0-9]+)</td>`)
	for slug, last := range map[string][]string{"portugal": {"500"}, "spain": {"500", "501"}, "france": {"500", "1000"}} {
		for k := 1; k <= len(last)+1; k++ {
			p := countryPageHref(slug, k)
			w := get(s, "GET", p)
			if k > len(last) {
				if w.Code != 404 {
					t.Errorf("%s: %d, want 404", p, w.Code)
				}
				continue
			}
			m := rank.FindAllStringSubmatch(w.Body.String(), -1)
			if w.Code != 200 || len(m) == 0 || m[len(m)-1][1] != last[k-1] {
				t.Errorf("%s: %d, %d rows, want the last rank %s", p, w.Code, len(m), last[k-1])
			}
		}
	}
}

// A new range index (the IP ranges link) renders every cached page again and
// drops the pages of the old one.
func TestCountryPagesFollowRangeIndex(t *testing.T) {
	s, _ := asnServer(t)
	pages := []string{"/germany-asn-list", "/germany-asn-list/2"}
	check := func(link bool) {
		t.Helper()
		for _, p := range pages {
			if got := strings.Contains(get(s, "GET", p).Body.String(), `<a href="/germany-ip-ranges">IP ranges →</a>`); got != link {
				t.Errorf("%s: ranges link %v, want %v", p, got, link)
			}
		}
	}
	store := func(cc, name string) {
		s.ranges.Store(newRangeIndex(map[string]*rangeAcc{cc: {name: name, v6: []iv6{{u128{1, 0}, u128{1, ^uint64(0)}}}}}, time.Unix(1763200296, 0)))
	}
	check(false)
	store("DE", "Germany")
	check(true)
	store("PT", "Portugal")
	get(s, "GET", "/germany-asn-list/2")
	if n := len(s.asnf.data().cpg); n != 1 {
		t.Errorf("%d cached pages after the index changed, want 1", n)
	}
	check(false)
}

func TestCountryWithoutData(t *testing.T) {
	s := fixtureServer(t)
	if w := get(s, "GET", "/germany-asn-list"); w.Code != 503 || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Retry-After") == "" {
		t.Errorf("no data: %d %v", w.Code, w.Header())
	}
	// The case alone needs no data.
	if w := get(s, "GET", "/Germany-asn-list"); w.Code != 301 || w.Header().Get("Location") != "/germany-asn-list" {
		t.Errorf("case without data: %d %q", w.Code, w.Header().Get("Location"))
	}
	if w := get(s, "GET", "/de-asn-list"); w.Code != 503 {
		t.Errorf("code without data: %d", w.Code)
	}
	if w := get(s, "GET", "/sitemap-countries.xml"); w.Code != 503 || w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("sitemap without data: %d", w.Code)
	}
}

func TestCountrySitemap(t *testing.T) {
	s, _ := asnServer(t)
	w := get(s, "GET", "/sitemap-countries.xml")
	var u urlset
	parseXML(t, w.Body.String(), &u)
	// By the Countries ranking: Germany (most IPv4), then France, Portugal, Spain.
	want := []string{"https://openipdata.org/germany-asn-list", "https://openipdata.org/germany-asn-list/2", "https://openipdata.org/france-asn-list", "https://openipdata.org/portugal-asn-list", "https://openipdata.org/spain-asn-list"}
	if w.Code != 200 || fmt.Sprint(u.URLs) != fmt.Sprint(want) || w.Header().Get("ETag") == "" {
		t.Errorf("sitemap: %d %v", w.Code, u.URLs)
	}
	if !strings.Contains(get(s, "GET", "/sitemap-index.xml").Body.String(), "/sitemap-countries.xml") {
		t.Error("the index does not list the countries file")
	}
	// Without data the index is not served.
	if w := get(fixtureServer(t), "GET", "/sitemap-index.xml"); w.Code != 503 || strings.Contains(w.Body.String(), "countries") {
		t.Errorf("index without data: %d", w.Code)
	}
}

func TestCountryLinks(t *testing.T) {
	s, _ := asnServer(t)
	s.public = func(a netip.Addr) bool { return true }
	// The ranking and the network page.
	if b := get(s, "GET", "/list-of-countries-by-ipv4-allocation").Body.String(); !strings.Contains(b, `<td><a href="/germany-asn-list">Germany</a></td>`) {
		t.Error("ranking has no link")
	}
	if b := get(s, "GET", "/as64500").Body.String(); !strings.Contains(b, `<span>Country</span><b><a href="/portugal-asn-list">Portugal</a></b>`) {
		t.Error("network page has no link")
	}
	// A network with no country has no link.
	if b := get(s, "GET", "/as64502").Body.String(); strings.Contains(b, "-asn-list") && !strings.Contains(b, `href="/list-of-countries`) {
		t.Error("link on a network without country")
	}
	// The panel: a city links the second line, a country alone the big line.
	b := get(s, "GET", "/?203.0.113.9").Body.String()
	if !strings.Contains(b, `<h1>Lisbon</h1><p><a href="/portugal-asn-list">Portugal</a></p>`) || !strings.Contains(b, `<svg class="map"`) {
		t.Errorf("panel with a city: %s", b[strings.Index(b, `class="place`):][:300])
	}
	b = get(s, "GET", "/?198.51.100.1").Body.String()
	if !strings.Contains(b, `<h1><a href="/spain-asn-list">Spain</a></h1>`) || strings.Contains(b, "<p><a") {
		t.Error("panel with a country only")
	}
	// Location unknown is no link.
	if b := get(s, "GET", "/?192.0.2.1").Body.String(); !strings.Contains(b, "<h1>Location unknown</h1>") {
		t.Error("unknown location")
	}
	// Without data: plain text.
	if b := get(fixtureServer(t), "GET", "/?203.0.113.9").Body.String(); strings.Contains(b, "-asn-list") {
		t.Error("link without data")
	}
	// A country the data does not have: plain text.
	if s.countryHref("QQ") != "" || s.countryHref("") != "" {
		t.Error("link for an unknown country")
	}
}
