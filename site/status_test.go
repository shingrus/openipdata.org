package main

import (
	"bufio"
	"io"
	"math"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAgeText(t *testing.T) {
	now := time.Date(2026, 11, 15, 13, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		ago  time.Duration
		want string
	}{
		{0, "just now"}, {59 * time.Second, "just now"}, {-time.Hour, "just now"},
		{time.Minute, "1 minute ago"}, {2*time.Minute + 5*time.Second, "2 minutes ago"}, {59 * time.Minute, "59 minutes ago"},
		{time.Hour, "1 hour ago"}, {6 * time.Hour, "6 hours ago"}, {23*time.Hour + 59*time.Minute, "23 hours ago"},
		{24 * time.Hour, "1 day ago"}, {49 * time.Hour, "2 days ago"},
	} {
		if got := ageText(now.Add(-c.ago), now); got != c.want {
			t.Errorf("%v: %q, want %q", c.ago, got, c.want)
		}
	}
}

// statusServer is asnServer with a fixed clock: started and every file loaded
// six hours before now.
func statusServer(t *testing.T) *server {
	t.Helper()
	s, _ := asnServer(t)
	now := time.Date(2026, 11, 15, 13, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	s.started = now.Add(-6 * time.Hour)
	for _, f := range []*mmdbFile{s.geo, s.asn} {
		f.mu.Lock()
		f.st.LoadedAt = now.Add(-2 * time.Hour)
		f.mu.Unlock()
	}
	s.asnf.mu.Lock()
	s.asnf.cur.st.LoadedAt = now.Add(-time.Hour)
	s.asnf.mu.Unlock()
	return s
}

func TestStatusPage(t *testing.T) {
	s := statusServer(t)
	w := get(s, "GET", "/ss?q=1.2.3.4")
	body := w.Body.String()
	if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Content-Security-Policy") != s.csp {
		t.Fatalf("code %d headers %v", w.Code, w.Header())
	}
	if !strings.Contains(body, `<meta name="robots" content="noindex">`) || !strings.Contains(body, `<input name="q" value=""`) {
		t.Error("noindex or lookup bar")
	}
	if strings.Count(body, "<h1") != 1 || !strings.Contains(body, `<div class="bento">`+"\n<h1>Status</h1>") {
		t.Error("one h1, Status, first in the tiles")
	}
	for _, want := range []string{
		`<p class="n mono">6<i> hours</i></p><p class="sub mono">dev</p>`, // Up for: started 6 hours ago, the version "dev" as it is
		`<h2 class="mono">lookup-geo.mmdb</h2>`, `<h2 class="mono">lookup-asn.mmdb</h2>`, `<h2 class="mono">asn-openipdata.sqlite3</h2>`,
		`loaded <span title="15 Nov 2026 11:00 UTC">11:00</span></span><span class="mono">`, // both MMDB files, loaded two hours ago
		`loaded <span title="15 Nov 2026 12:00 UTC">12:00</span></span><span class="mono">`, // the SQLite file, one hour ago
		"<dt>Networks</dt>", "<dt>Organizations</dt>", "<dt>Prefixes</dt>", "<dt>Load time</dt>", " MB</span>",
		"<h2>In the ASN file</h2>", "<h2>Right city</h2>", "<h2>Right country</h2>", "<h2>Have a city</h2>",
		"<h2>Unique beacons</h2>", "<h2>Up for</h2>", "<h2>Score history</h2>", `<h2 class="sr">Services</h2>`,
		`<dt>DNS beacon</dt><dd class="none">off</dd>`, `<dt>Redis</dt><dd class="none">` + dash + `</dd>`, `<dt>Share</dt><dd class="none">off</dd>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q", want)
		}
	}
	// The tiles come in this order.
	last := -1
	for _, h := range []string{"Right city", "Score history", "Right country", "Have a city", "MCP tool calls", "Unique beacons", "Up for", "Services", "lookup-geo.mmdb", "lookup-asn.mmdb", "asn-openipdata.sqlite3", "In the ASN file"} {
		i := strings.Index(body, ">"+h+"</h2>")
		if i < 0 || i < last {
			t.Errorf("tile %q missing or out of order", h)
		}
		last = i
	}
	for _, tl := range mcpTools {
		if !strings.Contains(body, "<span>"+tl["name"].(string)+"</span><b") {
			t.Errorf("tool %v missing on the page", tl["name"])
		}
	}
	if strings.Contains(body, "testdata") || strings.Contains(body, "1.2.3.4") {
		t.Error("path or request data on the page")
	}
	// What the page does not use is not in its style.
	css := body[:strings.Index(body, "</style>")]
	for _, rule := range []string{".bento{display:grid", ".tbl{", "dl{min-width:0", ".acc{"} {
		if has, want := strings.Contains(css, rule), rule == ".bento{display:grid"; has != want {
			t.Errorf("style has %s: %v", rule, has)
		}
	}
	t.Logf("page size %d bytes", len(body))

	h := get(s, "HEAD", "/ss")
	if h.Code != 200 || h.Body.Len() != 0 || h.Header().Get("Content-Length") == "" {
		t.Errorf("HEAD: %d, %d bytes", h.Code, h.Body.Len())
	}
}

// The scores tiles: the right city in the accent, the others plain, with the devices and the age of the build.
func TestStatusScoreTiles(t *testing.T) {
	s := statusServer(t)
	now := s.now()
	s.scores.Store(&scores{Country: 97.7, City: 64.9, Coverage: 100, Probes: 14434, Built: now.Add(-2 * time.Hour)})
	body := get(s, "GET", "/ss").Body.String()
	for _, want := range []string{
		`<h2>Right city</h2><p class="n mono big">64.9<i>%</i></p><p class="sub">14,434 devices · built 2 hours ago</p>`,
		`<h2>Right country</h2><p class="n mono sm">97.7<i>%</i></p>`,
		`<h2>Have a city</h2><p class="n mono sm">100.0<i>%</i></p>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q", want)
		}
	}
	// A build time without a probe count, and the other way round: only what is known.
	s.scores.Store(&scores{Country: math.NaN(), City: math.NaN(), Coverage: math.NaN(), Probes: -1, Built: now.Add(-30 * time.Second)})
	body = get(s, "GET", "/ss").Body.String()
	if !strings.Contains(body, `<p class="sub">built just now</p>`) || !strings.Contains(body, `<h2>Right city</h2><p class="n mono big none">`+dash+`</p>`) {
		t.Error("only the build time, and a faint dash for the city")
	}
	s.scores.Store(&scores{Country: math.NaN(), City: 101, Coverage: -1, Probes: 0})
	body = get(s, "GET", "/ss").Body.String()
	if !strings.Contains(body, `<p class="sub">0 devices</p>`) || strings.Count(body, `<p class="n mono sm none">`+dash+`</p>`) != 2 {
		t.Error("devices only, dashes for the scores")
	}
}

func TestStatusNothingLoaded(t *testing.T) {
	dir := t.TempDir()
	s, err := newServer(filepath.Join(dir, "g.mmdb"), filepath.Join(dir, "a.mmdb"), "")
	if err != nil {
		t.Fatal(err)
	}
	s.useASN(filepath.Join(dir, "x.sqlite3"))
	w := get(s, "GET", "/ss")
	body := w.Body.String()
	if w.Code != 200 || strings.Count(body, `<p class="n mono md none">not loaded</p></section>`) != 4 {
		t.Fatalf("code %d, body %s", w.Code, body)
	}
	if strings.Contains(body, dir) || !strings.Contains(body, `<h2 class="mono">g.mmdb</h2>`) || strings.Contains(body, "Built ") {
		t.Error("names, or a build time of a file that is not loaded")
	}
	// No scores, no history, no ASN data: dashes and the faint look, never the accent.
	for _, want := range []string{
		`<h2>Right city</h2><p class="n mono big none">` + dash + `</p><p class="sub none">` + dash + `</p>`,
		`<h2>Score history</h2><p class="n mono md none">no data</p>`,
		`<dt>Networks</dt><dd class="n xs none">` + dash + `</dd>`, `<dt>Load time</dt><dd class="n xs none">` + dash + `</dd>`,
		`<h2>MCP tool calls</h2><p class="n mono none">` + dash + `</p>`,
		`<h2>Unique beacons</h2><p class="n mono none">` + dash + `</p>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q", want)
		}
	}
	if strings.Contains(body, `class="chart"`) || strings.Contains(body, ".pw svg{") || strings.Contains(body, "<script>"+chartJS) {
		t.Error("chart parts without a chart")
	}
}

func TestStatusRedirectAndFooter(t *testing.T) {
	s := statusServer(t)
	if w := get(s, "GET", "/status"); w.Code != 404 {
		t.Errorf("/status: %d, want 404", w.Code)
	}
	for _, target := range []string{"/", "/ss"} {
		body := get(s, "GET", target).Body.String()
		if strings.Contains(body, `href="/ss"`) || strings.Contains(body, `href="/top-asn-by-ipv6"`) {
			t.Errorf("%s: the footer links Status or IPv6", target)
		}
	}
}

func TestStatusBeacon(t *testing.T) {
	s := statusServer(t)
	addr, _ := fakeRedis(t, "", func(c net.Conn) { // a null answer to every command (HGETALL has two arguments, the others three)
		br := bufio.NewReader(c)
		for readCmd(br) != nil {
			io.WriteString(c, "$-1\r\n")
		}
	})
	s.useBeacon("r.example.org", addr)
	body := get(s, "GET", "/ss").Body.String()
	for _, want := range []string{`<dt>DNS beacon</dt><dd class="ok">on</dd>`, `<p class="sub">r.example.org</p>`, `<dt>Redis</dt><dd class="ok">ok</dd>`} {
		if !strings.Contains(body, want) {
			t.Errorf("ok: missing %q", want)
		}
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := ln.Addr().String()
	ln.Close()
	s.useBeacon("r.example.org", dead)
	if body := get(s, "GET", "/ss").Body.String(); !strings.Contains(body, `<dt>Redis</dt><dd class="none">unreachable</dd>`) || !strings.Contains(body, `<dt>DNS beacon</dt><dd class="ok">on</dd>`) {
		t.Error("unreachable not shown")
	}
	s.useBeacon("", dead)
	body = get(s, "GET", "/ss").Body.String()
	if strings.Contains(body, "r.example.org") || !strings.Contains(body, `<dt>Redis</dt><dd class="none">`+dash+`</dd>`) || !strings.Contains(body, `<dt>DNS beacon</dt><dd class="none">off</dd>`) {
		t.Error("beacon off shows a zone or a Redis state")
	}
}

func TestAgeStat(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		ago  time.Duration
		tail string
		want stat
	}{
		{0, " ago", stat{N: "just now"}}, {59 * time.Second, " ago", stat{N: "just now"}}, {-time.Hour, "", stat{N: "just now"}},
		{time.Minute, " ago", stat{"1", " min ago", false}}, {7 * time.Minute, "", stat{"7", " min", false}}, {59 * time.Minute, " ago", stat{"59", " min ago", false}},
		{time.Hour, "", stat{"1", " hour", false}}, {3 * time.Hour, "", stat{"3", " hours", false}}, {2 * time.Hour, " ago", stat{"2", " hours ago", false}},
		{24 * time.Hour, "", stat{"1", " day", false}}, {12 * 24 * time.Hour, "", stat{"12", " days", false}}, {30 * time.Hour, " ago", stat{"1", " day ago", false}},
	} {
		if got := ageStat(now.Add(-c.ago), now, c.tail); got != c.want {
			t.Errorf("%v %q: %+v, want %+v", c.ago, c.tail, got, c.want)
		}
	}
}

func TestClockText(t *testing.T) {
	now := time.Date(2026, 12, 13, 9, 56, 0, 0, time.UTC)
	est := time.FixedZone("x", -5*3600)
	for _, c := range []struct {
		t    time.Time
		want string
	}{
		{time.Date(2026, 12, 13, 7, 10, 0, 0, time.UTC), "07:10"},
		{time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC), "00:00"},
		{time.Date(2026, 12, 12, 23, 59, 0, 0, time.UTC), "12 Dec 23:59"},
		{time.Date(2026, 12, 12, 7, 10, 0, 0, time.UTC), "12 Dec 07:10"},
		{time.Date(2025, 12, 13, 7, 10, 0, 0, time.UTC), "13 Dec 07:10"},                   // the same day of another year has its date
		{time.Date(2026, 12, 12, 22, 0, 0, 0, est), "03:00"},                               // converted to UTC first: 03:00 on the 13th
		{time.Date(2026, 12, 13, 2, 0, 0, 0, time.FixedZone("y", 5*3600)), "12 Dec 21:00"}, // and the other way round
		{time.Time{}, dash},
	} {
		if got := clockText(c.t, now); got != c.want {
			t.Errorf("%v: %q, want %q", c.t, got, c.want)
		}
	}
	// The hover text of a file tile is the full time.
	tile := newFileTile("x.mmdb", fileStatus{Loaded: true, Built: time.Date(2026, 12, 12, 7, 10, 0, 0, time.UTC), LoadedAt: now, Size: 3 << 20}, now)
	if tile.Built != "12 Dec 07:10" || tile.BuiltFull != "12 Dec 2026 07:10 UTC" || tile.Loaded != "09:56" || tile.LoadedFull != "13 Dec 2026 09:56 UTC" || tile.Size != "3.0 MB" {
		t.Errorf("%+v", tile)
	}
	if tile.Age != (stat{"1", " day ago", false}) {
		t.Errorf("age %+v", tile.Age)
	}
	// A build time that is not known: a dash and the faint look; the load is still shown.
	tile = newFileTile("x.mmdb", fileStatus{Loaded: true, LoadedAt: now}, now)
	if tile.Age != unknown() || tile.Built != dash || tile.BuiltFull != "" || tile.Loaded != "09:56" {
		t.Errorf("%+v", tile)
	}
	if tile := newFileTile("x.mmdb", fileStatus{}, now); tile.Open || tile.Age.N != "not loaded" || !tile.Age.None {
		t.Errorf("%+v", tile)
	}
}

func TestSplitVersion(t *testing.T) {
	for _, c := range []struct{ in, tag, commit string }{
		{"site-2026-12-13-stats@230b36a1234567890", "site-2026-12-13-stats", "230b36a"},
		{"site-2026@abc", "site-2026", "abc"},
		{"site-2026@", "site-2026", ""},
		{"dev", "dev", ""},
		{"230b36a", "230b36a", ""},
		{"", "", ""},
	} {
		if tag, commit := splitVersion(c.in); tag != c.tag || commit != c.commit {
			t.Errorf("%q: %q %q, want %q %q", c.in, tag, commit, c.tag, c.commit)
		}
	}
	old := version
	t.Cleanup(func() { version = old })
	version = "site-2026-12-13-stats@230b36a1234567890"
	body := get(statusServer(t), "GET", "/ss").Body.String()
	if !strings.Contains(body, `<p class="sub mono" title="`+version+`">site-2026-12-13-stats<br>230b36a</p>`) {
		t.Error("the version is not split on two lines with the full text on hover")
	}
	version = "dev"
	if body := get(statusServer(t), "GET", "/ss").Body.String(); !strings.Contains(body, `<p class="sub mono">dev</p>`) {
		t.Error("a version without @ is shown as it is")
	}
}

func TestToolRows(t *testing.T) {
	names := []string{"a", "b", "c"}
	rows, total := toolRows(names, []int64{10, 5, 0})
	if total != (stat{N: "15"}) || rows[0].Bar != "100.0%" || rows[1].Bar != "50.0%" || rows[2].Bar != "0%" || rows[2].Count != "0" || rows[2].None {
		t.Errorf("%+v %+v", rows, total)
	}
	// All zero: no division by zero, no bar, the total is 0 (known) and not faint.
	rows, total = toolRows(names, []int64{0, 0, 0})
	if total != (stat{N: "0"}) {
		t.Errorf("total %+v", total)
	}
	for _, r := range rows {
		if r.Bar != "0%" || r.Count != "0" || r.None {
			t.Errorf("%+v", r)
		}
	}
	// Large counts keep their share; a negative count (bad data) has no bar.
	rows, _ = toolRows(names, []int64{math.MaxInt64, math.MaxInt64 / 2, -5})
	if rows[0].Bar != "100.0%" || rows[1].Bar != "50.0%" || rows[2].Bar != "0%" {
		t.Errorf("%+v", rows)
	}
	// Unknown counts: dashes, the faint look, no bar, a dash as the total.
	rows, total = toolRows(names, nil)
	if total != unknown() || len(rows) != 3 {
		t.Errorf("%+v %+v", rows, total)
	}
	for _, r := range rows {
		if r.Count != dash || !r.None || r.Bar != "0%" {
			t.Errorf("%+v", r)
		}
	}
	// On the page: the order of mcpTools, the biggest bar full.
	body := get(statusServer(t), "GET", "/ss").Body.String()
	last := -1
	for _, tl := range mcpTools {
		i := strings.Index(body, "<span>"+tl["name"].(string)+"</span>")
		if i < last {
			t.Errorf("%v out of order", tl["name"])
		}
		last = i
	}
}

func TestLoadTime(t *testing.T) {
	for _, c := range []struct {
		d    time.Duration
		want stat
	}{
		{4051 * time.Millisecond, stat{"4.051", " s", false}}, {time.Second, stat{"1.000", " s", false}},
		{999 * time.Millisecond, stat{"999", " ms", false}}, {1200 * time.Microsecond, stat{"1", " ms", false}}, {0, stat{"0", " ms", false}},
	} {
		if got := loadTime(c.d); got != c.want {
			t.Errorf("%v: %+v, want %+v", c.d, got, c.want)
		}
	}
}
