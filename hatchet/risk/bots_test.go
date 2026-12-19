package risk

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func parseBots(t *testing.T, body string) *botSet {
	t.Helper()
	s, err := parseBotFile(strings.NewReader(body))
	if err != nil {
		t.Fatalf("%v", err)
	}
	return s
}

func listOf(s *botSet) []string {
	var out []string
	for _, p := range s.list {
		out = append(out, p.String())
	}
	return out
}

// The formats of the live files: Google (IPv4 and IPv6 entries), the Microsoft and OpenAI form
// with a time stamp, Common Crawl with notes, and Ahrefs' plain list.
func TestParseBotFormats(t *testing.T) {
	g := parseBots(t, `{"creationTime":"2026-11-27T15:45:56.000000","prefixes":[{"ipv6Prefix":"2001:4860:4801:10::/64"},{"ipv4Prefix":"66.249.64.0/27"},{"ipv4Prefix":"66.249.64.32/27"}]}`)
	if got := listOf(g); !slices.Equal(got, []string{"2001:4860:4801:10::/64", "66.249.64.0/27", "66.249.64.32/27"}) {
		t.Errorf("google %v", got)
	}
	c := parseBots(t, `{"synctoken":"20260811134000","creationTime":"2026-08-11T13:40:00Z","notes":"IP ranges used by CCBot.","prefixes":[{"ipv6Prefix":"2600:1f28:365:8000::/56"},{"ipv4Prefix":"3.224.220.101/32"}]}`)
	if got := listOf(c); !slices.Equal(got, []string{"2600:1f28:365:8000::/56", "3.224.220.101/32"}) {
		t.Errorf("ccbot %v", got)
	}
	// compact, one line, tabs and odd spacing
	m := parseBots(t, "{\"prefixes\":[\t{\"ipv4Prefix\":\"5.102.173.64/28\"} ]}")
	if len(m.list) != 1 {
		t.Errorf("mojeek %v", m.list)
	}
	// the plain-address form of Ahrefs' API
	a := parseBots(t, `{"ips":[{"ip_address":"5.39.1.224","published_date":"2025-01-01"},{"ip_address":"2a02:4780::1"},{"ip_address":"nope"},{"ip_address":"10.0.0.1"}]}`)
	if got := listOf(a); !slices.Equal(got, []string{"5.39.1.224/32", "2a02:4780::1/128"}) || a.bad != 2 {
		t.Errorf("ahrefs %v bad %d", got, a.bad)
	}
}

func TestParseBotBadEntries(t *testing.T) {
	s := parseBots(t, `{"prefixes":[
	  {"ipv4Prefix":"66.249.64.0/27"},
	  {"ipv4Prefix":"66.249.64.0/27"},
	  {"ipv4Prefix":"66.249.64.1/27"},
	  {"ipv4Prefix":"10.0.0.0/24"},
	  {"ipv4Prefix":"100.0.0.0/8"},
	  {"ipv4Prefix":"66.0.0.0/15"},
	  {"ipv4Prefix":"66.1.0.0/16"},
	  {"ipv4Prefix":"::ffff:66.2.0.0/112"},
	  {"ipv6Prefix":"2001:4860::/31"},
	  {"ipv6Prefix":"2001:4860::/32"},
	  {"ipv6Prefix":"fc00::/32"},
	  {"ipv4Prefix":"x"},
	  {"ipv4Prefix":""},
	  {}
	]}`)
	// valid: 66.249.64.0/27 once, 66.1.0.0/16, 2001:4860::/32
	if got := listOf(s); !slices.Equal(got, []string{"66.249.64.0/27", "66.1.0.0/16", "2001:4860::/32"}) {
		t.Errorf("list %v", got)
	}
	// bad: unmasked, private, 100.0.0.0/8 (holds CGNAT and is /8), /15, mapped, v6 /31, fc00, "x"
	if s.bad != 8 {
		t.Errorf("bad %d", s.bad)
	}
}

func TestParseBotUnusable(t *testing.T) {
	for _, body := range []string{
		``, `<html>`, `[]`, `{"prefixes":[]}`, `{"prefixes":"x"}`, `{"prefixes":[{"ipv4Prefix":5}]}`,
		`{"prefixes":[{"ipv4Prefix":"10.0.0.0/8"}]}`, `{"ips":[{"ip_address":7}]}`, `{"prefixes":[{"ipv4Prefix":"66.1.0.0/16"}`,
	} {
		if s, err := parseBotFile(strings.NewReader(body)); err == nil {
			t.Errorf("accepted %q: %v", body, s.list)
		}
	}
	// over 50,000 entries is not the file, even when every entry is valid
	var b strings.Builder
	b.WriteString(`{"prefixes":[`)
	for i := 0; i <= maxBotPrefixes; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, `{"ipv4Prefix":"%d.%d.%d.0/24"}`, 20+i/65536, (i/256)%256, i%256)
	}
	b.WriteString(`]}`)
	if _, err := parseBotFile(strings.NewReader(b.String())); err != errNotBotFile {
		t.Errorf("50,001 entries: %v", err)
	}
}

// The builder keeps a copy of the slugs and kinds (mmdbbuilder riskBotOrder, riskBots);
// TestRiskBotTable there pins the same list, and so does the site.
func TestBotSources(t *testing.T) {
	var parts []string
	seen := map[string]bool{}
	for _, s := range botSources {
		parts = append(parts, s.slug+":"+s.kind)
		if seen[s.url] || !strings.HasPrefix(s.url, "https://") {
			t.Errorf("url %q", s.url)
		}
		seen[s.url] = true
	}
	want := "googlebot:crawler google-special:crawler google-fetcher:user bingbot:crawler gptbot:crawler oai-searchbot:crawler oai-adsbot:crawler chatgpt-user:user applebot:crawler perplexitybot:crawler perplexity-user:user duckduckbot:crawler claudebot:crawler ccbot:crawler ahrefsbot:crawler mojeekbot:crawler seznambot:crawler yahoo-crawler:crawler mistralai-index:crawler mistralai-user:user amazonbot:crawler amzn-user:user amzn-searchbot:crawler"
	if strings.Join(parts, " ") != want {
		t.Errorf("sources %v", parts)
	}
	// the Google fetcher file is the Google-triggered one, not the general list
	for _, s := range botSources {
		if s.slug == "google-fetcher" && !strings.HasSuffix(s.url, "/user-triggered-fetchers-google.json") {
			t.Errorf("google-fetcher url %s", s.url)
		}
	}
}

const botGood = `{"prefixes":[{"ipv4Prefix":"66.249.64.0/27"},{"ipv4Prefix":"66.249.64.32/27"},{"ipv4Prefix":"66.249.64.64/27"},{"ipv4Prefix":"66.249.64.96/27"}]}`

func botPipe(t *testing.T, now *time.Time, urls map[string]string) *Pipeline {
	return &Pipeline{DataDir: t.TempDir(), BotURLs: urls, ScannerURL: "-", Now: func() time.Time { return *now }}
}

func TestReadBots(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.URL.Path {
		case "/g":
			w.Write([]byte(botGood))
		case "/gptbot":
			w.Write([]byte(`{"prefixes":[{"ipv4Prefix":"20.125.66.80/28"},{"ipv4Prefix":"66.249.64.0/27"}]}`))
		case "/html":
			w.Write([]byte("<html>"))
		case "/empty":
			w.Write([]byte(`{"prefixes":[]}`))
		default:
			http.Error(w, "x", 500)
		}
	}))
	defer srv.Close()
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	p := botPipe(t, &now, map[string]string{"googlebot": srv.URL + "/g", "gptbot": srv.URL + "/gptbot", "bingbot": srv.URL + "/html", "applebot": srv.URL + "/empty", "ccbot": srv.URL + "/down"})
	res, err := p.readBots(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.BySlug["googlebot"] != 4 || res.BySlug["gptbot"] != 2 || len(res.BySlug) != 2 {
		t.Errorf("by slug %v", res.BySlug)
	}
	if !slices.Equal(res.LeftOut, []string{"bingbot", "applebot", "ccbot"}) {
		t.Errorf("left out %v", res.LeftOut)
	}
	// the same prefix of two bots is two rows, each with its slug
	n := 0
	for _, r := range res.Rows {
		if r.kind != "bot" {
			t.Fatalf("kind %q", r.kind)
		}
		if r.prefix.String() == "66.249.64.0/27" {
			n++
		}
	}
	if n != 2 || len(res.Rows) != 6 {
		t.Errorf("rows %d, shared %d", len(res.Rows), n)
	}
	// bad copies are removed, good ones kept with a stamp
	for _, slug := range []string{"bingbot", "applebot"} {
		if _, err := os.Stat(p.botPath(slug)); err == nil {
			t.Errorf("bad %s copy kept", slug)
		}
	}
	if _, err := os.Stat(p.botPath("googlebot") + ".checked"); err != nil {
		t.Error("no stamp")
	}
	// within 12 hours nothing is fetched again
	before := hits.Load()
	now = now.Add(11 * time.Hour)
	if res, err = p.readBots(context.Background()); err != nil || res.BySlug["googlebot"] != 4 || hits.Load() != before+3 { // the three left-out ones are asked again
		t.Errorf("fresh copies fetched again: %v %v hits %d -> %d", res.BySlug, err, before, hits.Load())
	}
}

func TestReadBotsShrinkAndSavedCopy(t *testing.T) {
	var body atomic.Value
	var down atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down.Load() {
			http.Error(w, "x", 502)
			return
		}
		w.Write([]byte(body.Load().(string)))
	}))
	defer srv.Close()
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	p := botPipe(t, &now, map[string]string{"googlebot": srv.URL})
	body.Store(botGood)
	res, err := p.readBots(context.Background())
	if err != nil || res.BySlug["googlebot"] != 4 {
		t.Fatalf("first: %v %v", res, err)
	}
	// fewer than half the prefixes of the saved copy (1 of 4): the saved copy stands in, and is kept
	now = now.Add(13 * time.Hour)
	body.Store(`{"prefixes":[{"ipv4Prefix":"66.249.64.0/27"}]}`)
	if res, err = p.readBots(context.Background()); err != nil || res.BySlug["googlebot"] != 4 || len(res.LeftOut) != 0 {
		t.Fatalf("shrunk: %v %v", res, err)
	}
	saved, _ := os.ReadFile(p.botPath("googlebot"))
	if string(saved) != botGood {
		t.Errorf("saved copy replaced: %s", saved)
	}
	// exactly half is still fine and replaces the copy
	now = now.Add(13 * time.Hour)
	body.Store(`{"prefixes":[{"ipv4Prefix":"66.249.64.0/27"},{"ipv4Prefix":"66.249.64.32/27"}]}`)
	if res, err = p.readBots(context.Background()); err != nil || res.BySlug["googlebot"] != 2 {
		t.Fatalf("half: %v %v", res, err)
	}
	// an empty file with a young copy: the copy; the stamp was not renewed by the bad file, so
	// after 3 days of bad files the source is left out
	body.Store(`{"prefixes":[]}`)
	now = now.Add(13 * time.Hour)
	if res, err = p.readBots(context.Background()); err != nil || res.BySlug["googlebot"] != 2 {
		t.Fatalf("empty, young copy: %v %v", res, err)
	}
	now = now.Add(60 * time.Hour) // 73 hours after the last good fetch
	if res, err = p.readBots(context.Background()); err != nil || res.BySlug["googlebot"] != 0 || !slices.Equal(res.LeftOut, []string{"googlebot"}) {
		t.Fatalf("empty, old copy: %v %v", res, err)
	}
	// a failed fetch: a young saved copy stands in, an old one does not
	body.Store(botGood)
	now = now.Add(time.Hour)
	if res, err = p.readBots(context.Background()); err != nil || res.BySlug["googlebot"] != 4 {
		t.Fatalf("recovered: %v %v", res, err)
	}
	down.Store(true)
	now = now.Add(13 * time.Hour)
	if res, err = p.readBots(context.Background()); err != nil || res.BySlug["googlebot"] != 4 {
		t.Fatalf("down, saved copy: %v %v", res, err)
	}
	now = now.Add(botMaxAge)
	if res, err = p.readBots(context.Background()); err != nil || len(res.BySlug) != 0 || !slices.Equal(res.LeftOut, []string{"googlebot"}) {
		t.Fatalf("down, old copy: %v %v", res, err)
	}
}

func TestReadBotsBudget(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			select {
			case <-time.After(3 * time.Second):
			case <-r.Context().Done():
			}
			return
		}
		w.Write([]byte(botGood))
	}))
	defer srv.Close()
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	p := botPipe(t, &now, map[string]string{"googlebot": srv.URL + "/slow", "bingbot": srv.URL + "/ok"})
	p.BotBudget = 300 * time.Millisecond
	res, err := p.readBots(context.Background())
	if err != nil || len(res.BySlug) != 0 || !slices.Equal(res.LeftOut, []string{"googlebot", "bingbot"}) {
		t.Fatalf("budget: %v %v", res, err)
	}
	// with a saved copy under 3 days old, the spent budget uses it
	p.BotBudget = 0
	p.BotURLs = map[string]string{"bingbot": srv.URL + "/ok"}
	if res, err = p.readBots(context.Background()); err != nil || res.BySlug["bingbot"] != 4 {
		t.Fatalf("%v %v", res, err)
	}
	now = now.Add(13 * time.Hour)
	p.BotBudget = time.Nanosecond
	if res, err = p.readBots(context.Background()); err != nil || res.BySlug["bingbot"] != 4 {
		t.Errorf("saved copy after budget: %v %v", res, err)
	}
}

func TestReadBotsCancelled(t *testing.T) {
	now := time.Now()
	p := botPipe(t, &now, map[string]string{"googlebot": "http://127.0.0.1:1/x"})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := p.readBots(ctx); err == nil {
		t.Error("cancelled: no error")
	}
}

// builderKnownFlags is a copy of mmdbbuilder riskKnownFlags: the builder accepts a `#skipped`
// name only from this list, so every flag collect can skip must be in it.
var builderKnownFlags = strings.Fields("abuse attacker botnet cloud connection hosting known_bot proxy relay scanner spam tor unannounced vpn")

func TestSkippedFlagsAreKnownToTheBuilder(t *testing.T) {
	for _, f := range []string{"tor", "vpn", "botnet", "attacker", "abuse", "connection", "relay", "known_bot", "scanner", "spam", "proxy"} {
		if !slices.Contains(builderKnownFlags, f) {
			t.Errorf("collect can skip %q, which the builder rejects", f)
		}
	}
}

// A saved copy too old to stand in no longer holds back a list that really shrank.
func TestReadBotsShrinkAfterOldCopy(t *testing.T) {
	var body atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(body.Load().(string))) }))
	defer srv.Close()
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	p := botPipe(t, &now, map[string]string{"googlebot": srv.URL})
	body.Store(botGood)
	if res, err := p.readBots(context.Background()); err != nil || res.BySlug["googlebot"] != 4 {
		t.Fatalf("%v %v", res, err)
	}
	now = now.Add(botMaxAge + time.Hour)
	body.Store(`{"prefixes":[{"ipv4Prefix":"66.249.64.0/27"},{"ipv4Prefix":"10.0.0.0/8"}]}`)
	res, err := p.readBots(context.Background())
	if err != nil || res.BySlug["googlebot"] != 1 || res.Bad != 1 {
		t.Fatalf("%v %v", res, err)
	}
	if b, _ := os.ReadFile(p.botPath("googlebot")); !strings.Contains(string(b), "10.0.0.0/8") {
		t.Error("copy not replaced")
	}
}

func parsePage(t *testing.T, body string) *botSet {
	t.Helper()
	s, err := parseBotPage(strings.NewReader(body))
	if err != nil {
		t.Fatalf("%v", err)
	}
	return s
}

// Amazon's pages: the JSON sits once as text inside <code class="container">, with bare
// addresses (Amazonbot, user fetcher) or ip_prefix keys (SearchBot).
func TestParseBotPage(t *testing.T) {
	bare := `<html><body><pre><code class="container">{ &quot;creationTime&quot;: &quot;2026-12-01&quot;, &quot;prefixes&quot;: [ { &quot;ipv4Prefix&quot;: &quot;3.81.245.78&quot; }, { &quot;ipv4Prefix&quot;: &quot;3.81.245.79&quot; }, { &quot;ipv6Prefix&quot;: &quot;2600:1f28:365::1&quot; } ] }</code></pre></body></html>`
	if got := listOf(parsePage(t, bare)); !slices.Equal(got, []string{"3.81.245.78/32", "3.81.245.79/32", "2600:1f28:365::1/128"}) {
		t.Errorf("bare %v", got)
	}
	raw := "<p>x</p><pre><code class=\"container\">{\"prefixes\":[{\"ip_prefix\":\"3.81.245.78/32\"},{\"ip_prefix\":\"3.81.0.0/16\"}]}</code></pre>"
	if got := listOf(parsePage(t, raw)); !slices.Equal(got, []string{"3.81.245.78/32", "3.81.0.0/16"}) {
		t.Errorf("ip_prefix %v", got)
	}
	// the first marker wins
	two := `<code class="container">{"prefixes":[{"ipv4Prefix":"3.81.245.78"}]}</code><code class="container">{"prefixes":[{"ipv4Prefix":"3.81.245.79"}]}</code>`
	if got := listOf(parsePage(t, two)); !slices.Equal(got, []string{"3.81.245.78/32"}) {
		t.Errorf("two %v", got)
	}
	for name, body := range map[string]string{
		"no marker":    `<html><pre>{"prefixes":[{"ipv4Prefix":"3.81.245.78"}]}</pre></html>`,
		"unterminated": `<code class="container">{"prefixes":[{"ipv4Prefix":"3.81.245.78"}]}`,
		"bad json":     `<code class="container">not json</code>`,
		"no prefix":    `<code class="container">{"prefixes":[]}</code>`,
		"empty":        ``,
	} {
		if s, err := parseBotPage(strings.NewReader(body)); err == nil {
			t.Errorf("%s accepted: %v", name, s.list)
		}
	}
}

// A page source reads its saved copy as a page too.
func TestReadBotsPage(t *testing.T) {
	page := `<code class="container">{"prefixes":[{"ipv4Prefix":"66.249.64.1"},{"ipv4Prefix":"66.249.64.2"}]}</code>`
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		fmt.Fprint(w, page)
	}))
	defer srv.Close()
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	p := botPipe(t, &now, map[string]string{"amazonbot": srv.URL})
	res, err := p.readBots(context.Background())
	if err != nil || res.BySlug["amazonbot"] != 2 {
		t.Fatalf("%v %v", res.BySlug, err)
	}
	// within 12 hours the saved page is parsed, not fetched
	now = now.Add(time.Hour)
	res, err = p.readBots(context.Background())
	if err != nil || res.BySlug["amazonbot"] != 2 || hits.Load() != 1 {
		t.Fatalf("saved: %v %v hits %d", res.BySlug, err, hits.Load())
	}
	// a page that lost its marker falls back to the saved copy
	page = `<html>moved</html>`
	now = now.Add(24 * time.Hour)
	res, err = p.readBots(context.Background())
	if err != nil || res.BySlug["amazonbot"] != 2 {
		t.Fatalf("fallback: %v %v", res.BySlug, err)
	}
}
