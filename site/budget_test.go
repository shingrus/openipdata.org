package main

// The page budgets: the guard against a page that gets heavier or slower.
// Every kind of page has a limit on its size (raw and gzipped), on the memory
// one request allocates and on the time one request takes, all measured on the
// test fixture. A change that goes over a limit fails the tests, and the site
// workflow runs the tests before it publishes a build.
//
// A limit is about 10% above the size, and well above the memory and the time,
// measured when it was set. Raise one only for a change the owner agreed to,
// in the same commit, with the reason on its line. Run
//
//	go test -run TestPageBudgets -v
//
// to see the current numbers of every page. Under the race detector only the
// sizes are checked; the site workflow runs this test a second time without it.

import (
	"io"
	"log"
	"net/netip"
	"os"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

type pageBudget struct {
	target string
	raw    int           // response body, bytes
	gz     int           // the same gzipped (what a visitor downloads)
	alloc  int           // memory allocated by one request, bytes
	took   time.Duration // one request (the fastest of several, so a busy machine does not fail it)
}

// pageBudgets lists one page of every kind. The time limits are loose on
// purpose (a slow CI machine must pass): they catch a page that got several
// times slower, the memory limit catches the smaller regressions. The comment
// on each line is what was measured when the limit was set (2026-11-17).
var pageBudgets = []pageBudget{
	{"/", 13600, 4820, 110000, 2000 * time.Microsecond},                                    // 11634, 4239, 75278, 27µs (home heading and Database panel, 2026-11-20; 10185, 3888, 59609, 25µs before); +OG tags and the WebSite/Organization JSON-LD block (owner 2026-12-05): 13327, 4721 (12513, 4547 before): limits 13000/4700 -> 13600/4820
	{"/download", 24200, 7480, 35700, 2000 * time.Microsecond},                             // 21990, 6800, 32476, 3µs: made consistent with /api and /mcp (owner asked 2026-12-05): tabs.css, one tab group for the three examples, a Fields and licence panel; limits 21000/6900/40000 -> 24200/7480/35700 (was 18649, 6240, 25772, 3µs)
	{"/bulk-ip-lookup", 16200, 5500, 30000, 2000 * time.Microsecond},                       // 14711, 5004, 22714, 2µs
	{"/api", 31300, 9350, 46500, 2000 * time.Microsecond},                                  // 28480, 8501, 42293, 9µs: restructured into panels, tabs and collapsed sections (owner asked 2026-12-05), limits 27000/8600/42200 -> 31300/9350/46500 (was 24508, 7804, 38357 as one article column)
	{"/mcp", 25000, 7150, 35300, 2000 * time.Microsecond},                                  // 22902, 6551, 32089, 2µs after the tabs.css split (tabs and boxed code shared with /api and /download, owner asked 2026-12-05; limits unchanged); 22710, 6496, 32090, 2µs: setup page with app tabs (CSS only), install buttons and copy blocks (owner asked 2026-12-05), limits 16450/5720/26300 -> 19600/6350/28600 (was 15334, 5297, 23898); 14951, 5200, 23898, 2µs (new page, 2026-12-05)
	{"/geolite2-alternative", 25500, 7880, 56000, 2000 * time.Microsecond},                 // 24412, 7617, 51027, 7µs with the My IP link in the lookup bar (2026-12-05, +163 raw on every page but the visitor's); 24363, 7612, 51028, 6µs with "MaxMind GeoLite2" on the page (2026-12-02, owner; alloc limit 51000 -> 56000: it sat at the measured value); 24252, 7587, 50772, 7µs with chart.js, its data block and cursor CSS (2026-11-29, owner approved; gz limit was 7450, raw unchanged; 21874, 6798 before); 22158, 6796, 46516, 4µs with the score history chart of 3 points (2026-11-22, owner agreed; was 19300/6150/40000 for 18258, 5799, 28084 without a chart; a longer history draws a longer chart); 17505, 5597, 27380, 3µs 17505, 5597, 27380, 3µs (new page, 2026-11-21); +OG tags (owner 2026-12-05): 24964, 7717 (24456, 7635 before): limits 24600/7800 -> 25500/7880
	{"/blog", 12800, 4850, 22000, 2000 * time.Microsecond},                                 // MCP footer link (owner, 2026-12-05): limits 12000/4650 -> 12100/4700 for 12010, 4657; 11825, 4619, 19802, 2µs (eight posts, the cap of a list page since 2026-12-04); 10917, 4246, 18602, 2µs (new page, 2026-11-22; six posts); +OG tags (owner 2026-12-05): 12512, 4751 (12032, 4667 before): limits 12100/4700 -> 12800/4850
	{"/blog/page/2", 12000, 4650, 20000, 2000 * time.Microsecond},                          // 9701, 3838, 17256, 2µs (new page, 2026-12-04, two posts; the limit of /blog, since it holds eight at most)
	{"/blog/anycast", 15500, 5750, 24000, 2000 * time.Microsecond},                         // 14241, 5268, 21866, 2µs (new page, 2026-12-06)
	{"/blog/risk-score-updates", 16300, 5950, 26000, 2000 * time.Microsecond},              // 15008, 5460, 23946, 3µs (new page, 2026-12-06)
	{"/blog/cloud-regions", 14100, 5300, 22000, 2000 * time.Microsecond},                   // 12857, 4831, 19914, 2µs (new page, 2026-11-22)
	{"/as64500", 16100, 5330, 130000, 2000 * time.Microsecond},                             // 14611, 4842, 104124, 77µs (name band and cells, no map, 2026-11-17; limits were 17900 raw, 6350 gz, 140000 alloc; before 16249, 5778, 124460)
	{"/as64503", 79000, 12000, 1290000, 19000 * time.Microsecond},                          // 71991, 10877, 1028954, 1797µs (name band and cells, no map, 2026-11-17; gz limit was 13300, alloc 1490000; before 74125, 12086, 1060929)
	{"/as64600", 32200, 6670, 490000, 7000 * time.Microsecond},                             // 29253, 6065, 389413, 712µs (name band and cells, no map, 2026-11-17; limits were 36600 raw, 8750 gz; before 33292, 7956, 434588)
	{"/asn-example-net", 15900, 5240, 130000, 2000 * time.Microsecond},                     // 14448, 4767, 103532, 72µs (name band and cells, no map, 2026-11-17; limits were 17700 raw, 6270 gz; before 16086, 5701, 123286)
	{"/asn-huge-net", 125700, 14100, 2440000, 41000 * time.Microsecond},                    // 114294, 12808, 1947549, 4481µs (name band and cells, no map, 2026-11-17; limits were 131800 raw, 17000 gz, 2530000 alloc; before 119843, 15460, 2092884)
	{"/prefix/203.0.113.0/24", 15800, 5240, 130000, 2000 * time.Microsecond},               // 14395, 4767, 102611, 67µs (name band and cells, no map, 2026-11-17; limits were 17000 raw, 6000 gz, 150000 alloc; before 15685, 5546, 97560)
	{"/prefix/198.18.0.0/24", 16200, 5320, 130000, 2000 * time.Microsecond},                // 14767, 4834, 106093, 71µs (name band and cells, no map, 2026-11-17; limits were 15500 raw, 5200 gz; before 13769, 4652, 86304; the Places table grew with the new cells)
	{"/?203.0.113.5", 22850, 7850, 190000, 2000 * time.Microsecond},                        // Risk band redesign, owner-approved 2026-11-29: gz limit 7100 -> 7850 for 7141 (raw 21212, limit kept); Risk panel, owner-approved 2026-11-28: raw limit 20700 -> 22850 for 20770 (19589 before; gz 7046, 6756 before; alloc 158813, 138901 before); 18801, 6489, 130668, 70µs (API head link removed 2026-11-20; 19099, 6550, 125837, 65µs before; lowered with the coarse land of the map)
	{"/top-asn-by-ip-address", 30200, 6200, 50000, 2000 * time.Microsecond},                // 27444, 5634, 35018, 2µs (organizations linked, 2026-11-17; raw limit was 27000)
	{"/list-of-countries-by-ipv4-allocation", 14500, 4900, 30000, 2000 * time.Microsecond}, // 12884, 4377, 19946, 2µs
	{"/germany-asn-list/2", 17200, 5000, 40000, 2000 * time.Microsecond},                   // 15598, 4520, 23954, 7µs (new page, 2026-12-24: page 2 of a country, the fixture's 20 rows after the first 500)
	{"/as64500/prefixes.txt", 100, 100, 30000, 2000 * time.Microsecond},                    // 45, 60, 16020, 7µs
	{"/asn-huge-net/prefixes.txt", 100, 70, 60000, 2000 * time.Microsecond},                // 13, 34, 35956, 24µs
	{"/sitemap.xml", 2550, 510, 20000, 2000 * time.Microsecond},                            // limit 2300/480 -> 2550/510 (2026-12-05, owner): /ip-ranges-by-country is listed once the ranges index loads, +103 raw (2366 in production; the test loads no index); 2063, 433, 8784, 2µs (ten posts, 2026-12-04: every post is listed, one line each); 1635, 371, 8208, 1µs (the blog list and six posts, 2026-11-22; was 990/320 for 896, 288); 896, 288, 8233, 12µs (main pages with lastmod, 2026-11-21; was the index: 550, 250)
	{"/sitemap-networks-1.xml", 38000, 2000, 80000, 2000 * time.Microsecond},               // 34295, 1812, 47277, 3µs
	{"/llms.txt", 30000, 12000, 20000, 2000 * time.Microsecond},                            // owner 2026-12-05: llms.txt need not be tiny, limits 8050/3300 -> 30000/12000 (8087, 3222 with the seven MCP tool names); MCP server section (the endpoint line and the four tool names, owner brief 2026-12-05): limits 7800/3150 -> 8050/3300 for 7895, 3156; known_bot keys, the score rule and the crawler credit line, owner-agreed 2026-11-29: limits 7050/2860 -> 7800/3150 for 7077, 2857 (the sixteen slugs and the rule are the content asked for); attacker and botnet-feed keys, weight and the source credits (ipsum, C2IntelFeeds, ViriBack; the VPN lists), owner-approved 2026-11-29: limits 6200/2500 -> 7050/2860 for 6409, 2600; abuse row and key, owner-approved 2026-11-29: limits 5390/2195 -> 6200/2500 for 5639, 2270; risk key descriptions, owner asked 2026-11-29: limits 4050/1590 -> 5390/2195 for 4901, 1995 (was 3686, 1441); the nine risk field names of /json, Risk data, owner-approved 2026-11-28: limits 3600/1420 -> 4050/1590 for 3686, 1441; 3078, 1190, 9392, 1µs; raised 2026-11-18 for the agent Quick start (owner); 3483, 1359 with the GeoLite2 page line, 2026-11-21
	{"/openapi.json", 11400, 2980, 19000, 2000 * time.Microsecond},                         // OpenAPI spec (owner 2026-12-05): 10369, 2707, 17178, 1µs
	{"/ss", 20200, 6600, 125000, 2000 * time.Microsecond},                                  // 20195, 6585, 109864 with the tiles of bento.css instead of the rows (2026-12-13, owner approved; limits unchanged: rows.css and asn.css are no longer on the page); 19575, 6286, 113380 to 114040, 47µs with chart.js (alloc limit 114000 -> 125000: the measured value sat at the limit), its data block and cursor CSS (2026-11-29, owner approved; limits were 18800/5920; 17197, 5423 before); 17170, 5412, 103938, 43µs (with a score history chart of 3 points, 2026-11-22; new line)
	{"/ip-ranges-by-country", 14200, 4990, 86000, 2000 * time.Microsecond},                 // new page (2026-12-05): measured 12927, 4538, 77968, 51µs
	{"/portugal-ip-ranges", 28200, 8070, 136500, 2000 * time.Microsecond},                  // new page (2026-12-05): measured 25610, 7333, 124109, 83µs (the country page: cells, two download blocks, three tabs, 3-row table, questions; fixture country has 3 ranges)
	{"/fix", 13580, 4960, 62900, 2000 * time.Microsecond},                                  // 12585, 4568, 57168, 29µs (2026-12-16, owner: the "Use my location" button, geo.js inlined and btn.css (the shared .sh,.hd rule), +1330 raw, +497 gz, +2449 alloc; limits were 12250, 4460, 60400; before 11255, 4071, 54719, 21µs; new page 2026-12-15, location reports: the form in label/value rows, style + rows + form CSS; the fixture ASN data has 3 countries, the real list of about 250 adds about 9 KB raw)
	{"/robots.txt", 200, 150, 10000, 2000 * time.Microsecond},                              // 124, 107, 6319, 1µs
}

// budgetServers builds the fixture servers of the page list and returns the one
// that serves a target (TestNoTransformEveryPage walks the same list).
func budgetServers(t *testing.T) func(target string) *server {
	t.Helper()
	main, _ := asnServer(t)
	rng, _ := asnServer(t) // the range pages need the built index; a server of their own keeps /sitemap.xml (which then lists the index page, +103 bytes) as it was
	rng.buildRanges()
	main.apiEx = netip.MustParseAddr("203.0.113.9") // /api shows the real answer for the example address; the fixtures hold documentation addresses
	pfx := prefixServer(t)                          // the fixture with prefix pages; documentation addresses count as public there
	pfx.useRisk("testdata/lookup-risk.mmdb")        // /?203.0.113.5 carries the Risk panel (hosting, low)
	hist := historyServer(t)                        // /ss with a score history
	fx, _, _ := fixServer(t, fxTok)                 // /fix: the location reports on, the country list of the fixture ASN data
	return func(target string) *server {
		switch {
		case target == "/ss" || target == "/geolite2-alternative":
			return hist
		case target == "/ip-ranges-by-country" || target == "/portugal-ip-ranges":
			return rng
		case target == "/fix":
			return fx
		case strings.HasPrefix(target, "/prefix/") || strings.HasPrefix(target, "/?"):
			return pfx
		}
		return main
	}
}

func TestPageBudgets(t *testing.T) {
	log.SetOutput(io.Discard)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	serverFor := budgetServers(t)
	const runs = 40
	for _, c := range pageBudgets {
		s := serverFor(c.target)
		w := get(s, "GET", c.target) // also warms what is built once (cached pages, maps)
		if w.Code != 200 {
			t.Errorf("%s: status %d", c.target, w.Code)
			continue
		}
		get(s, "GET", c.target)
		body := w.Body.Bytes()
		raw, gz := len(body), gzipped(body)

		times := make([]time.Duration, runs)
		var m0, m1 runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&m0)
		for i := range times {
			start := time.Now()
			get(s, "GET", c.target)
			times[i] = time.Since(start)
		}
		runtime.ReadMemStats(&m1)
		alloc := int(m1.TotalAlloc-m0.TotalAlloc) / runs
		took := slices.Min(times)

		t.Logf("%-40s %6d raw %5d gz %8d alloc %8s", c.target, raw, gz, alloc, took.Round(time.Microsecond))
		if raw > c.raw {
			t.Errorf("%s: %d bytes, the limit is %d", c.target, raw, c.raw)
		}
		if gz > c.gz {
			t.Errorf("%s: %d bytes gzipped, the limit is %d", c.target, gz, c.gz)
		}
		if raceOn {
			continue // sizes only: the workflow runs this test once more without the race detector
		}
		if alloc > c.alloc {
			t.Errorf("%s: one request allocates %d bytes, the limit is %d", c.target, alloc, c.alloc)
		}
		if !testing.Short() && took > c.took {
			t.Errorf("%s: one request takes %s, the limit is %s", c.target, took, c.took)
		}
	}
}
