package main

import (
	"bytes"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func ntDo(h http.Handler, method, target, body string, hdr ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, target, strings.NewReader(body))
	r.RemoteAddr = "127.0.0.1:5000"
	r.Header.Set("X-Real-IP", "203.0.113.9")
	for i := 0; i+1 < len(hdr); i += 2 {
		r.Header.Set(hdr[i], hdr[i+1])
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestNoTransformHTML(t *testing.T) {
	s, _ := asnServer(t)
	for _, c := range []struct {
		name, method, target string
		code                 int
	}{
		{"indexable", "GET", "/download", 200},
		{"visitor", "GET", "/", 200},
		{"lookup", "GET", "/?203.0.113.5", 200},
		{"not found", "GET", "/as64999", 404},
		{"network", "GET", "/as64500", 200},
		{"country", "GET", "/germany-asn-list", 200},
		{"ranking", "GET", "/top-asn-by-ip-address", 200},
		{"bad query", "GET", "/?999.999.999.999", 400},
		{"head", "HEAD", "/as64500", 200},
	} {
		plainW := ntDo(s, c.method, c.target, "")
		w := ntDo(noTransform{s}, c.method, c.target, "")
		if c.code != 0 && w.Code != c.code || w.Code != plainW.Code {
			t.Errorf("%s: status %d, unwrapped %d", c.name, w.Code, plainW.Code)
		}
		if !strings.HasPrefix(w.Header().Get("Content-Type"), "text/html") {
			t.Errorf("%s: type %q", c.name, w.Header().Get("Content-Type"))
		}
		got, was := w.Header().Values("Cache-Control"), plainW.Header().Get("Cache-Control")
		if len(got) != 1 || was == "" || got[0] != was+", no-transform" {
			t.Errorf("%s: Cache-Control %q, unwrapped %q", c.name, got, was)
		}
		// The visitor's page shows request headers; they are the same for both requests.
		if !bytes.Equal(w.Body.Bytes(), plainW.Body.Bytes()) {
			t.Errorf("%s: the body differs", c.name)
		}
	}
	if get, head := ntDo(noTransform{s}, "GET", "/as64500", ""), ntDo(noTransform{s}, "HEAD", "/as64500", ""); get.Header().Get("Cache-Control") != head.Header().Get("Cache-Control") {
		t.Errorf("HEAD %q, GET %q", head.Header().Get("Cache-Control"), get.Header().Get("Cache-Control"))
	}
}

func TestNoTransformOthersUnchanged(t *testing.T) {
	s, _ := asnServer(t)
	for _, c := range []struct{ method, target, body string }{
		{"GET", "/json", ""},
		{"GET", "/as64500/prefixes.txt", ""},
		{"GET", "/sitemap.xml", ""},
		{"GET", "/sitemap.xml/", ""},
		{"GET", "/robots.txt", ""},
		{"GET", "/AS64500", ""},
		{"GET", "/?q=203.0.113.5", ""},
		{"GET", "/zzz-unknown-path", ""},
		{"GET", "/favicon.ico", ""},
		{"POST", "https://mcp.openipdata.org/mcp", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`},
		{"OPTIONS", "https://mcp.openipdata.org/mcp", ""},
		{"GET", "https://mcp.openipdata.org/", ""},
	} {
		plainW := ntDo(s, c.method, c.target, c.body)
		w := ntDo(noTransform{s}, c.method, c.target, c.body)
		if got, was := w.Header().Values("Cache-Control"), plainW.Header().Values("Cache-Control"); w.Code != plainW.Code || strings.Join(got, "|") != strings.Join(was, "|") || len(got) != len(was) {
			t.Errorf("%s %s: %d %q, unwrapped %d %q", c.method, c.target, w.Code, got, plainW.Code, was)
		}
		if !bytes.Equal(w.Body.Bytes(), plainW.Body.Bytes()) {
			t.Errorf("%s %s: the body differs", c.method, c.target)
		}
	}
}

// On a real server: a 304 of a page repeats the directive without sending a
// type, a 304 of anything else is as before, and a body over the limit still
// closes the connection (http.MaxBytesReader gets net/http's own writer).
func TestNoTransformServer(t *testing.T) {
	s, _ := asnServer(t)
	srv := httptest.NewServer(noTransform{s})
	defer srv.Close()
	do := func(method, path string, body io.Reader, hdr ...string) *http.Response {
		t.Helper()
		r, err := http.NewRequest(method, srv.URL+path, body)
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i+1 < len(hdr); i += 2 {
			r.Header.Set(hdr[i], hdr[i+1])
		}
		res, err := srv.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, res.Body)
		res.Body.Close()
		return res
	}
	for _, c := range []struct {
		path string
		html bool
	}{
		{"/download", true},              // servePage
		{"/germany-asn-list", true},      // servePage
		{"/top-asn-by-ip-address", true}, // serveRanking
		{"/sitemap.xml", false},          // servePage, XML
		{"/as64500/prefixes.txt", false}, // servePage, text
	} {
		full := do("GET", c.path, nil)
		etag := full.Header.Get("ETag")
		res := do("GET", c.path, nil, "If-None-Match", etag)
		if etag == "" || res.StatusCode != 304 {
			t.Errorf("%s: status %d, ETag %q", c.path, res.StatusCode, etag)
			continue
		}
		cc := res.Header.Get("Cache-Control")
		if cc != full.Header.Get("Cache-Control") || strings.HasSuffix(cc, ", no-transform") != c.html {
			t.Errorf("%s: 304 %q, 200 %q", c.path, cc, full.Header.Get("Cache-Control"))
		}
		if res.Header.Get("Content-Type") != "" {
			t.Errorf("%s: the 304 sends a Content-Type", c.path)
		}
	}
	if res := do("POST", "/json", strings.NewReader(strings.Repeat("a", jsonBodyMax+1))); !res.Close {
		t.Errorf("a body over the limit: status %d, the connection stays open", res.StatusCode)
	}
}

func TestNoTransformFlush(t *testing.T) {
	h := noTransform{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if r.URL.Path == "/controller" {
			if err := http.NewResponseController(w).Flush(); err != nil {
				t.Error(err)
			}
			return
		}
		w.(http.Flusher).Flush()
	})}
	for _, p := range []string{"/flusher", "/controller"} {
		w := ntDo(h, "GET", p, "")
		if !w.Flushed || w.Result().Header.Get("Cache-Control") != "no-transform" {
			t.Errorf("%s: flushed %v, Cache-Control %q", p, w.Flushed, w.Result().Header.Get("Cache-Control"))
		}
	}
}

// Every page kind: an HTML body must be named text/html (an answer that writes
// without setting Content-Type would slip past noTransform) and carry the
// directive; every other answer keeps the server's Cache-Control.
func TestNoTransformEveryPage(t *testing.T) {
	log.SetOutput(io.Discard)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	// check reports whether the answer was HTML.
	check := func(s *server, method, target, body string, code int, hdr ...string) bool {
		t.Helper()
		plainW := ntDo(s, method, target, body, hdr...)
		w := ntDo(noTransform{s}, method, target, body, hdr...)
		name := method + " " + target
		if w.Code != code || plainW.Code != code {
			t.Errorf("%s: status %d, unwrapped %d, want %d", name, w.Code, plainW.Code, code)
		}
		start := bytes.TrimSpace(w.Body.Bytes())
		html := len(start) >= 14 && strings.EqualFold(string(start[:14]), "<!doctype html")
		got, was := w.Header().Values("Cache-Control"), plainW.Header().Values("Cache-Control")
		if !html {
			if strings.Join(got, "|") != strings.Join(was, "|") || len(got) != len(was) {
				t.Errorf("%s: Cache-Control %q, unwrapped %q", name, got, was)
			}
			return false
		}
		if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
			t.Errorf("%s: an HTML body with Content-Type %q", name, ct)
		}
		want := "no-transform"
		if len(was) > 0 {
			want = was[0] + ", no-transform"
		}
		if len(got) != 1 || got[0] != want {
			t.Errorf("%s: Cache-Control %q, want %q", name, got, want)
		}
		return true
	}

	serverFor := budgetServers(t)
	for _, c := range pageBudgets {
		check(serverFor(c.target), "GET", c.target, "", 200)
	}

	// Kinds the budget list may lack (some are in it too); all are HTML.
	main, _ := asnServer(t)
	search := searchServer(t)
	share, _ := shareServer(t)
	trap, _, _ := hpServer(t, hpTok)
	noData := testServer(t, "testdata/lookup-geo.mmdb")
	for _, c := range []struct {
		s              *server
		method, target string
		code           int
	}{
		{main, "GET", "/asn-example-net", 200},
		{serverFor("/prefix/"), "GET", "/prefix/203.0.113.0/24", 200},
		{search, "GET", "/?q=acme", 200},
		{main, "GET", "/top-asn-by-ip-address", 200},
		{serverFor("/ss"), "GET", "/ss", 200},
		{main, "GET", "/blog/" + blogPosts[0].Slug, 200},
		{serverFor("/geolite2-alternative"), "GET", "/geolite2-alternative", 200},
		{main, "GET", "/download", 200},
		{main, "GET", "/api", 200},
		{main, "GET", "/mcp", 200},
		{main, "GET", "/bulk-ip-lookup", 200},
		{share, "GET", "/report/0123456789abcdef0123456789abcdef", 410}, // no such stored report: "expired"
		{main, "GET", "/?999.999.999.999", 400},
		{noData, "GET", "/as64500", 503},
		{trap, "GET", "/wp-login.php", 200},
		{trap, "POST", "/wp-login.php", 200},
		{trap, "GET", "/phpinfo.php", 200},
	} {
		if !check(c.s, c.method, c.target, "", c.code) {
			t.Errorf("%s %s: not an HTML page", c.method, c.target)
		}
	}

	// Pages that answer a form.
	formHdr := []string{"Content-Type", "application/x-www-form-urlencoded", "Sec-Fetch-Site", "same-origin"}
	for _, c := range []struct {
		s            *server
		target, body string
		code         int
	}{
		{bulkServer(t), "/bulk-ip-lookup", form("ips", "203.0.113.9 198.51.100.1"), 200},
		{serverFor("/fix"), "/fix", "ip=nope&country=PT", 400},
	} {
		if !check(c.s, "POST", c.target, c.body, c.code, formHdr...) {
			t.Errorf("POST %s: not an HTML page", c.target)
		}
	}
}

// http.MaxBytesReader tells net/http to close the connection through an
// unexported method of its own writer; noTransform's writer cannot pass it on.
func TestMaxBytesReaderGetsServerWriter(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(src), "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "//") {
				continue
			}
			n := strings.Count(line, "http.MaxBytesReader(")
			calls += n
			if strings.Contains(line, "http.MaxBytesHandler") {
				t.Errorf("%s:%d: do not use http.MaxBytesHandler: it gives http.MaxBytesReader the writer it was called with, and given the noTransform wrapper that can no longer make net/http close the connection after a body over the limit", f, i+1)
			}
			if n != strings.Count(line, "http.MaxBytesReader(serverWriter(") {
				t.Errorf("%s:%d: pass serverWriter(w) to http.MaxBytesReader: given the noTransform wrapper it can no longer make net/http close the connection after a body over the limit", f, i+1)
			}
		}
	}
	if calls == 0 {
		t.Error("no http.MaxBytesReader call found: the scan is broken")
	}
}
