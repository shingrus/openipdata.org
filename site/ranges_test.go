package main

import (
	"encoding/json"
	"math/rand"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func rangesServer(t *testing.T) *server {
	t.Helper()
	s := fixtureServer(t)
	if !s.buildRanges() {
		t.Fatal("no ranges built")
	}
	return s
}

func rangesASNServer(t *testing.T) *server {
	t.Helper()
	s, _ := asnServer(t)
	if !s.buildRanges() {
		t.Fatal("no ranges built")
	}
	return s
}

func cidrText4(l []rc4) []string {
	var out []string
	for _, r := range l {
		out = append(out, r.prefix().String())
	}
	return out
}

func TestCidrs4(t *testing.T) {
	cases := []struct {
		name string
		in   []iv4
		want []string
	}{
		{"adjacent /24s make a /23", []iv4{{0xC6336400, 0xC63364FF}, {0xC6336500, 0xC63365FF}}, []string{"198.51.100.0/23"}},
		{"not aligned stays two", []iv4{{0xC6336500, 0xC63365FF}, {0xC6336600, 0xC63366FF}}, []string{"198.51.101.0/24", "198.51.102.0/24"}},
		{"nested", []iv4{{0x0A000000, 0x0AFFFFFF}, {0x0A010000, 0x0A0100FF}}, []string{"10.0.0.0/8"}},
		{"overlapping", []iv4{{0x0A000000, 0x0A0000FF}, {0x0A000080, 0x0A0001FF}}, []string{"10.0.0.0/23"}},
		{"gap", []iv4{{0x0A000000, 0x0A0000FF}, {0x0A000200, 0x0A0002FF}}, []string{"10.0.0.0/24", "10.0.2.0/24"}},
		{"unsorted", []iv4{{0x0A000100, 0x0A0001FF}, {0x0A000000, 0x0A0000FF}}, []string{"10.0.0.0/23"}},
		{"odd range", []iv4{{1, 6}}, []string{"0.0.0.1/32", "0.0.0.2/31", "0.0.0.4/31", "0.0.0.6/32"}},
		{"everything", []iv4{{0, 0xFFFFFFFF}}, []string{"0.0.0.0/0"}},
		{"top end", []iv4{{0xFFFFFF00, 0xFFFFFFFF}, {0xFFFFFE00, 0xFFFFFEFF}}, []string{"255.255.254.0/23"}},
		{"one address", []iv4{{5, 5}}, []string{"0.0.0.5/32"}},
	}
	for _, c := range cases {
		var out []rc4
		for _, v := range merge4(append([]iv4(nil), c.in...)) {
			out = cidrs4(v.lo, v.hi, out)
		}
		if got := cidrText4(out); strings.Join(got, " ") != strings.Join(c.want, " ") {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// Random intervals: the blocks are aligned, in order, touching and cover exactly the interval;
// the IPv6 split of the same numbers gives the same blocks 96 bits longer.
func TestCidrsRandom(t *testing.T) {
	rnd := rand.New(rand.NewSource(1))
	for i := 0; i < 3000; i++ {
		lo := uint32(rnd.Intn(5000))
		hi := lo + uint32(rnd.Intn(5000))
		if i%7 == 0 {
			hi = 0xFFFFFFFF - uint32(rnd.Intn(300))
			lo = hi - uint32(rnd.Intn(5000))
		}
		out := cidrs4(lo, hi, nil)
		next := uint64(lo)
		for _, b := range out {
			size := uint64(1) << (32 - b.bits)
			if uint64(b.addr) != next || uint64(b.addr)%size != 0 {
				t.Fatalf("[%d,%d]: block %v is not aligned or not next", lo, hi, b)
			}
			next += size
		}
		if next != uint64(hi)+1 {
			t.Fatalf("[%d,%d]: blocks end at %d", lo, hi, next)
		}
		out6 := cidrs6(u128{0, uint64(lo)}, u128{0, uint64(hi)}, nil)
		if len(out6) != len(out) {
			t.Fatalf("[%d,%d]: %d IPv4 blocks, %d IPv6", lo, hi, len(out), len(out6))
		}
		for j := range out {
			if out6[j].bits != out[j].bits+96 || out6[j].hi != 0 || out6[j].lo != uint64(out[j].addr) {
				t.Fatalf("[%d,%d]: block %d differs: %v and %v", lo, hi, j, out[j], out6[j])
			}
		}
	}
}

func TestCidrs6(t *testing.T) {
	max := u128{^uint64(0), ^uint64(0)}
	if out := cidrs6(u128{}, max, nil); len(out) != 1 || out[0].bits != 0 {
		t.Errorf("everything: %v", out)
	}
	// 2001:db8::/32 as two halves, in two pieces
	a := u128{0x20010db800000000, 0}
	mid := u128{0x20010db880000000, 0}
	z := merge6([]iv6{{mid, u128{0x20010db8ffffffff, ^uint64(0)}}, {a, u128{0x20010db87fffffff, ^uint64(0)}}})
	if len(z) != 1 {
		t.Fatalf("merge6: %v", z)
	}
	out := cidrs6(z[0].lo, z[0].hi, nil)
	if len(out) != 1 || out[0].bits != 32 || out[0].hi != a.hi {
		t.Errorf("2001:db8::/32: %v", out)
	}
	// a gap stays
	z = merge6([]iv6{{a, u128{a.hi, 0xFFFF}}, {u128{a.hi, 0x20000}, u128{a.hi, 0x2FFFF}}})
	if len(z) != 2 {
		t.Errorf("gap: %v", z)
	}
	// the top of the space
	top := merge6([]iv6{{u128{^uint64(0), 0}, max}, {u128{^uint64(0) - 1, 0}, u128{^uint64(0) - 1, ^uint64(0)}}})
	if len(top) != 1 || len(cidrs6(top[0].lo, top[0].hi, nil)) != 1 {
		t.Errorf("top: %v", top)
	}
}

func TestRangeSlugs(t *testing.T) {
	acc := map[string]*rangeAcc{
		"AA": {name: "Same Name", v4: []iv4{{0, 0xFFFF}}},
		"BB": {name: "Same Name", v4: []iv4{{0x10000, 0x10000 + 0xFFFFF}}},
		"CC": {name: "---", v4: []iv4{{0x01000000, 0x010000FE}}},
		"DD": {name: "", v4: []iv4{{0x02000000, 0x020000FF}}},
		"EE": {name: "Côte d’Ivoire", v6: []iv6{{u128{1, 0}, u128{1, 5}}}},
	}
	idx := newRangeIndex(acc, time.Unix(1700000000, 0))
	for cc, want := range map[string]string{"BB": "same-name", "AA": "same-name-aa", "CC": "cc", "DD": "dd", "EE": "cote-d-ivoire"} {
		if got := idx.byCC[cc].slug; got != want {
			t.Errorf("%s: slug %q, want %q", cc, got, want)
		}
		if idx.bySlug[want] != idx.byCC[cc] {
			t.Errorf("%s: bySlug", cc)
		}
	}
	if idx.list[0].cc != "BB" || idx.list[1].cc != "AA" {
		t.Errorf("order: %s %s", idx.list[0].cc, idx.list[1].cc)
	}
	if idx.byCC["EE"].thin() {
		t.Error("a country with IPv6 is not thin")
	}
	if !idx.byCC["CC"].thin() || idx.byCC["AA"].thin() {
		t.Error("thin: CC has 255 addresses and AA many")
	}
}

func TestRangesFixtureIndex(t *testing.T) {
	s := rangesServer(t)
	idx := s.ranges.Load()
	pt, es := idx.byCC["PT"], idx.byCC["ES"]
	if pt == nil || es == nil || len(idx.list) != 2 {
		t.Fatalf("countries: %v", idx.list)
	}
	if got := strings.Join(cidrText4(pt.v4), " "); got != "198.18.0.0/25 198.18.1.0/24 203.0.113.0/24" {
		t.Errorf("PT: %s", got)
	}
	if got := strings.Join(cidrText4(es.v4), " "); got != "198.18.0.128/26 198.51.100.0/24" {
		t.Errorf("ES: %s", got)
	}
	if pt.addrs4 != 128+256+256 || len(pt.v6) != 1 || pt.v6[0].bits != 32 {
		t.Errorf("PT totals: %d %v", pt.addrs4, pt.v6)
	}
	if idx.built.IsZero() {
		t.Error("no build time")
	}
}

func TestRangesNotLoadedBeforeIndex(t *testing.T) {
	s := fixtureServer(t) // no index yet
	for _, p := range []string{"/portugal-ip-ranges", "/portugal-ipv4.txt", "/portugal-ipv6.txt", "/ip-ranges-by-country", "/sitemap-ip-ranges.xml"} {
		w := get(s, "GET", p)
		if w.Code != 503 || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Retry-After") == "" {
			t.Errorf("%s: %d %q %q", p, w.Code, w.Header().Get("Cache-Control"), w.Header().Get("Retry-After"))
		}
	}
	if w := get(s, "GET", "/Portugal-IP-Ranges"); w.Code != 301 || w.Header().Get("Location") != "/portugal-ip-ranges" {
		t.Errorf("case redirect without index: %d %q", w.Code, w.Header().Get("Location"))
	}
	if w := get(s, "GET", "/sitemap.xml"); strings.Contains(w.Body.String(), "ip-ranges-by-country") {
		t.Error("the main sitemap lists the index page before it exists")
	}
	s.buildRanges()
	if w := get(s, "GET", "/portugal-ip-ranges"); w.Code != 200 {
		t.Errorf("after the build: %d", w.Code)
	}
}

func TestRangesText(t *testing.T) {
	s := rangesServer(t)
	w := get(s, "GET", "/portugal-ipv4.txt")
	if w.Code != 200 || w.Body.String() != "198.18.0.0/25\n198.18.1.0/24\n203.0.113.0/24\n" {
		t.Fatalf("v4: %d %q", w.Code, w.Body.String())
	}
	h := w.Header()
	if h.Get("Content-Type") != "text/plain; charset=utf-8" || h.Get("X-Robots-Tag") != "noindex" || h.Get("Cache-Control") != edgeCache || h.Get("ETag") == "" {
		t.Errorf("headers: %v", h)
	}
	etag := h.Get("ETag")
	if w2 := get(s, "GET", "/portugal-ipv4.txt", "If-None-Match", etag); w2.Code != 304 || w2.Body.Len() != 0 {
		t.Errorf("304: %d", w2.Code)
	}
	if e6 := get(s, "GET", "/portugal-ipv6.txt").Header().Get("ETag"); e6 == etag || e6 == "" {
		t.Errorf("etags: %q %q", e6, etag)
	}
	if w6 := get(s, "GET", "/portugal-ipv6.txt"); w6.Code != 200 || w6.Body.String() != "2001:db8::/32\n" {
		t.Errorf("v6: %d %q", w6.Code, w6.Body.String())
	}
	if w6 := get(s, "GET", "/spain-ipv6.txt"); w6.Code != 200 || w6.Body.Len() != 0 || w6.Header().Get("Cache-Control") != edgeCache {
		t.Errorf("empty family: %d %q", w6.Code, w6.Body.String())
	}
	if wh := get(s, "HEAD", "/portugal-ipv4.txt"); wh.Code != 200 || wh.Body.Len() != 0 || wh.Header().Get("Content-Length") == "" {
		t.Errorf("HEAD: %d", wh.Code)
	}
	for p, loc := range map[string]string{"/PT-ipv4.txt": "/portugal-ipv4.txt", "/pt-ipv6.txt": "/portugal-ipv6.txt", "/Portugal-IPv4.txt": "/portugal-ipv4.txt"} {
		if w := get(s, "GET", p); w.Code != 301 || w.Header().Get("Location") != loc {
			t.Errorf("%s: %d %q", p, w.Code, w.Header().Get("Location"))
		}
	}
	// The last two are no country list at all: an unknown path, never cached.
	for p, cache := range map[string]string{"/nowhere-ipv4.txt": edgeCache, "/zz-ipv4.txt": edgeCache, "/-ipv4.txt": "no-store", "/a/b-ipv4.txt": "no-store"} {
		if w := get(s, "GET", p); w.Code != 404 || strings.Contains(w.Body.String(), "<") || w.Header().Get("Cache-Control") != cache {
			t.Errorf("%s: %d, Cache-Control %q; want %q", p, w.Code, w.Header().Get("Cache-Control"), cache)
		}
	}
	if w := get(s, "POST", "/portugal-ipv4.txt"); w.Code != 405 {
		t.Errorf("POST: %d", w.Code)
	}
}

func TestRangesCountryPage(t *testing.T) {
	s := rangesASNServer(t)
	w := get(s, "GET", "/portugal-ip-ranges")
	b := w.Body.String()
	if w.Code != 200 || w.Header().Get("Cache-Control") != edgeCache || w.Header().Get("ETag") == "" {
		t.Fatalf("page: %d %q", w.Code, w.Header().Get("Cache-Control"))
	}
	for _, want := range []string{
		"<title>Portugal IP ranges: IPv4 and IPv6 CIDR list | openipdata.org</title>",
		`<link rel="canonical" href="https://openipdata.org/portugal-ip-ranges">`,
		`<meta name="description" content="All 3 IPv4 ranges (640 addresses) located in Portugal as a CIDR list. Free, CC0, rebuilt twice a day.">`,
		`og:title`, "<h1>Portugal IP address ranges</h1>",
		`<span>IPv4 addresses</span><b>640</b>`, `<span>IPv4 ranges</span><b>3</b>`, `<span>Share of world IPv4</span><b>66.7%</b>`,
		`<span>IPv6 ranges</span><b>1</b>`, `<span>Updated</span><b>15 Nov 2026</b>`,
		`<a href="/portugal-ipv4.txt">portugal-ipv4.txt</a> · 3 lines`, `<a href="/portugal-ipv6.txt">portugal-ipv6.txt</a> · 1 line`,
		"curl -s https://openipdata.org/portugal-ipv4.txt",
		"ipset create block-pt hash:net", `--match-set block-pt src -j DROP`, "deny &amp;;", "include /etc/nginx/block-pt.conf;",
		"<h2>Block or allow Portugal</h2>", "<h2>Largest ranges</h2>",
		`<a href="/prefix/203.0.113.0/24">203.0.113.0/24</a>`, `<a href="/as64500">EXAMPLE-NET</a>`,
		`<a href="/portugal-asn-list">ASN list</a>`, `<a href="/ip-ranges-by-country">All countries</a>`,
		"Registered or located?", "How often is it updated?", `<a href="/download">`,
		`"@type":"Dataset"`, `"@type":"BreadcrumbList"`,
	} {
		if !strings.Contains(b, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	if strings.Contains(b, `content="noindex`) {
		t.Error("a full country is noindex")
	}
	// the JSON-LD parses and holds both blocks
	i := strings.Index(b, `<script type="application/ld+json">`)
	j := strings.Index(b[i:], "</script>")
	var ld []map[string]any
	if i < 0 || json.Unmarshal([]byte(b[i+len(`<script type="application/ld+json">`):i+j]), &ld) != nil || len(ld) != 2 {
		t.Fatalf("json-ld: %v", ld)
	}
	if ld[0]["@type"] != "Dataset" || ld[0]["license"] != cc0URL || ld[0]["dateModified"] != "2026-11-15" || len(ld[0]["distribution"].([]any)) != 2 || ld[1]["@type"] != "BreadcrumbList" {
		t.Errorf("json-ld: %v", ld)
	}
	if e := w.Header().Get("ETag"); get(s, "GET", "/portugal-ip-ranges", "If-None-Match", e).Code != 304 {
		t.Error("no 304")
	}
	if w := get(s, "HEAD", "/portugal-ip-ranges"); w.Code != 200 || w.Body.Len() != 0 {
		t.Errorf("HEAD %d", w.Code)
	}
	if n := strings.Count(b, "<h1"); n != 1 {
		t.Errorf("%d h1", n)
	}
	// Spain has no IPv6: one download block, no IPv6 file
	es := get(s, "GET", "/spain-ip-ranges").Body.String()
	if strings.Contains(es, "spain-ipv6.txt") || !strings.Contains(es, "spain-ipv4.txt") {
		t.Error("Spain downloads")
	}
	// redirects
	for p, loc := range map[string]string{"/PT-ip-ranges": "/portugal-ip-ranges", "/pt-ip-ranges": "/portugal-ip-ranges", "/Portugal-Ip-Ranges": "/portugal-ip-ranges"} {
		if w := get(s, "GET", p); w.Code != 301 || w.Header().Get("Location") != loc {
			t.Errorf("%s: %d %q", p, w.Code, w.Header().Get("Location"))
		}
	}
	nf := get(s, "GET", "/nowhere-ip-ranges")
	if nf.Code != 404 || !strings.Contains(nf.Body.String(), "Country not found") || !strings.Contains(nf.Body.String(), `content="noindex`) {
		t.Errorf("unknown: %d", nf.Code)
	}
}

// Without ASN data the page is complete enough to read but keeps the short cache and plain handles.
func TestRangesPageWithoutASN(t *testing.T) {
	s := rangesServer(t)
	w := get(s, "GET", "/portugal-ip-ranges")
	if w.Code != 200 || w.Header().Get("Cache-Control") != asnCache || strings.Contains(w.Body.String(), `href="/prefix/`) {
		t.Errorf("%d %q", w.Code, w.Header().Get("Cache-Control"))
	}
}

func TestRangesThinCountryIsNoindex(t *testing.T) {
	s := rangesServer(t)
	s.ranges.Store(newRangeIndex(map[string]*rangeAcc{
		"PT": {name: "Portugal", v4: []iv4{{0xC6336400, 0xC63364FF}, {0xC6336500, 0xC63365FF}}},
		"TV": {name: "Tuvalu", v4: []iv4{{0x01000000, 0x010000FE}}},
	}, time.Unix(1763200296, 0)))
	b := get(s, "GET", "/tuvalu-ip-ranges").Body.String()
	if !strings.Contains(b, `<meta name="robots" content="noindex">`) || strings.Contains(b, "canonical") || strings.Contains(b, `name="description"`) || strings.Contains(b, "ld+json") {
		t.Errorf("thin page head: %q", b[:min(len(b), 600)])
	}
	if get(s, "GET", "/tuvalu-ipv4.txt").Code != 200 {
		t.Error("the text of a thin country")
	}
	sm := get(s, "GET", "/sitemap-ip-ranges.xml").Body.String()
	if strings.Contains(sm, "tuvalu") || !strings.Contains(sm, "<loc>https://openipdata.org/portugal-ip-ranges</loc>") {
		t.Errorf("sitemap: %s", sm)
	}
	if !strings.Contains(get(s, "GET", "/ip-ranges-by-country").Body.String(), "/tuvalu-ip-ranges") {
		t.Error("the index lists every country")
	}
}

func TestRangesIndexPage(t *testing.T) {
	s := rangesServer(t)
	w := get(s, "GET", "/ip-ranges-by-country")
	b := w.Body.String()
	if w.Code != 200 || w.Header().Get("Cache-Control") != edgeCache || w.Header().Get("ETag") == "" {
		t.Fatalf("%d %q", w.Code, w.Header().Get("Cache-Control"))
	}
	for _, want := range []string{
		"<title>IP address ranges by country: CIDR lists | openipdata.org</title>", `<link rel="canonical" href="https://openipdata.org/ip-ranges-by-country">`,
		`<meta name="description"`, "<h1>IP address ranges by country</h1>", "2 countries",
		`<td class="r">1</td><td><a href="/portugal-ip-ranges">Portugal</a></td><td class="n">640</td><td class="n s">66.7%</td>`,
		`<a href="/spain-ip-ranges">Spain</a>`, `"@type":"ItemList"`,
	} {
		if !strings.Contains(b, want) {
			t.Errorf("index lacks %q", want)
		}
	}
	if strings.Contains(b, `class="cp"`) {
		t.Error("copy buttons on the index")
	}
	if get(s, "GET", "/ip-ranges-by-country", "If-None-Match", w.Header().Get("ETag")).Code != 304 {
		t.Error("no 304")
	}
}

func TestRangesSitemaps(t *testing.T) {
	s := rangesServer(t)
	main := get(s, "GET", "/sitemap.xml").Body.String()
	if !strings.Contains(main, "<url><loc>https://openipdata.org/ip-ranges-by-country</loc><lastmod>2026-11-15T09:51:36Z</lastmod></url>") {
		t.Errorf("main sitemap: %s", main)
	}
	sm := get(s, "GET", "/sitemap-ip-ranges.xml")
	if sm.Code != 200 || sm.Header().Get("Content-Type") != xmlType || sm.Header().Get("ETag") == "" {
		t.Fatalf("%d", sm.Code)
	}
	for _, want := range []string{"<loc>https://openipdata.org/portugal-ip-ranges</loc><lastmod>2026-11-15T09:51:36Z</lastmod>", "<loc>https://openipdata.org/spain-ip-ranges</loc>"} {
		if !strings.Contains(sm.Body.String(), want) {
			t.Errorf("ranges sitemap lacks %q", want)
		}
	}
	if strings.Contains(sm.Body.String(), ".txt") {
		t.Error("txt files in the sitemap")
	}
	// the index of sitemaps needs ASN data (503 without it, as before) and lists the ranges file
	if get(s, "GET", "/sitemap-index.xml").Code != 503 {
		t.Error("index without ASN data")
	}
	as := rangesASNServer(t)
	if idx := get(as, "GET", "/sitemap-index.xml").Body.String(); !strings.Contains(idx, "<loc>https://openipdata.org/sitemap-ip-ranges.xml</loc>") {
		t.Errorf("sitemap index: %s", idx)
	}
}

func TestRangesLinksAndLLMs(t *testing.T) {
	s, _ := asnServer(t) // no range index yet
	if b := get(s, "GET", "/portugal-asn-list").Body.String(); strings.Contains(b, "IP ranges →") {
		t.Error("a link to ranges before the index exists")
	}
	s.buildRanges() // the page cached above is rendered again under the new index
	if b := get(s, "GET", "/portugal-asn-list").Body.String(); !strings.Contains(b, `<a href="/portugal-ip-ranges">IP ranges →</a>`) {
		t.Error("the country page has no link to its ranges after the build")
	}
	if b := get(s, "GET", "/germany-asn-list").Body.String(); strings.Contains(b, "IP ranges →") {
		t.Error("a link to a country the ranges index lacks")
	}
	if b := get(s, "GET", "/list-of-countries-by-ipv4-allocation").Body.String(); !strings.Contains(b, `<a href="/ip-ranges-by-country">IP ranges →</a>`) {
		t.Error("the Countries ranking has no link to the ranges")
	}
	if b := get(s, "GET", "/top-asn-by-ip-address").Body.String(); !strings.Contains(b, `<a href="/top-asn-by-ipv6">IPv6 →</a>`) {
		t.Error("IPv4 ranking has no IPv6 link")
	}
	if b := get(s, "GET", "/top-asn-by-ipv6").Body.String(); !strings.Contains(b, `<a href="/top-asn-by-ip-address">← IPv4</a>`) {
		t.Error("IPv6 ranking has no IPv4 link")
	}
	l := get(s, "GET", "/llms.txt").Body.String()
	for _, want := range []string{"[IP ranges by country](https://openipdata.org/ip-ranges-by-country)", "/<country>-ip-ranges:", "/<country>-ipv4.txt and /<country>-ipv6.txt"} {
		if !strings.Contains(l, want) {
			t.Errorf("llms.txt lacks %q", want)
		}
	}
}

func TestRangesReviewFixes(t *testing.T) {
	s := rangesASNServer(t)
	// 1. the walk leaves the file's lock free, and a file whose build time differs from the open one is not used
	s.geo.mu.Lock()
	s.geo.st.Built = s.geo.st.Built.Add(time.Hour)
	s.geo.mu.Unlock()
	if s.buildRanges() {
		t.Error("built from a file that is not the one open")
	}
	s.geo.mu.Lock()
	s.geo.st.Built = s.geo.st.Built.Add(-time.Hour)
	s.geo.mu.Unlock()
	s.geo.mu.Lock() // a writer waiting would block lookups; the build must not hold the lock while it walks
	done := make(chan bool)
	go func() { done <- s.buildRanges() }()
	s.geo.mu.Unlock()
	if !<-done {
		t.Error("no build")
	}
	// 2. a block no single announced prefix covers says Several
	b := get(s, "GET", "/portugal-ip-ranges").Body.String()
	if !strings.Contains(b, "<td>Several</td>") {
		t.Error("no Several cell")
	}
	if !strings.Contains(b, `<a href="/as64500">EXAMPLE-NET</a>`) {
		t.Error("a covered block lost its network")
	}
	// 4. no IPv4 ranges: no Block or allow panel
	s.ranges.Store(newRangeIndex(map[string]*rangeAcc{"PT": {name: "Portugal", v6: []iv6{{u128{1, 0}, u128{1, ^uint64(0)}}}}}, time.Unix(1763200296, 0)))
	if b := get(s, "GET", "/portugal-ip-ranges").Body.String(); strings.Contains(b, "Block or allow") || strings.Contains(b, "portugal-ipv4.txt") || !strings.Contains(b, "portugal-ipv6.txt") {
		t.Error("IPv6-only country page")
	}
	// 5. the description counts the countries
	s2 := rangesServer(t)
	if b := get(s2, "GET", "/ip-ranges-by-country").Body.String(); !strings.Contains(b, "each of 2 countries") || strings.Contains(b, "250") {
		t.Error("index description")
	}
}

func TestRangesBiggest(t *testing.T) {
	c := &rangeCountry{v4: []rc4{{1 << 24, 24}, {2 << 24, 8}, {3 << 24, 16}, {4 << 24, 16}, {5 << 24, 24}}}
	got := cidrText4(c.biggest(3))
	if strings.Join(got, " ") != "2.0.0.0/8 3.0.0.0/16 4.0.0.0/16" {
		t.Errorf("%v", got)
	}
	if h := humanCount(1_600_000_000); h != "1.6B" || humanCount(12_400_000) != "12.4M" || humanCount(340_000) != "340K" || humanCount(512) != "512" {
		t.Errorf("humanCount %s", h)
	}
}

func TestRangesStartBuildsInBackground(t *testing.T) {
	s := fixtureServer(t)
	s.startRanges()
	s.startRanges() // while the first runs: at most one more build
	for i := 0; i < 200 && s.ranges.Load() == nil; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if s.ranges.Load() == nil {
		t.Fatal("no index")
	}
	_ = netip.Addr{}
}
