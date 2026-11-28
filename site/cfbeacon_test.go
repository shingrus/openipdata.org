package main

import (
	"net/http"
	"strings"
	"testing"
)

// The Cloudflare beacon is on indexable pages only, with its origins in the
// policy; without the token nothing of it is anywhere.
func TestCloudflareBeacon(t *testing.T) {
	const tok = "0123456789abcdef0123456789abcdef"
	s := testServer(t, "testdata/stamped.mmdb")
	if w := get(s, http.MethodGet, "/download"); strings.Contains(w.Body.String(), "cloudflareinsights") || strings.Contains(w.Header().Get("Content-Security-Policy"), "cloudflareinsights") {
		t.Fatal("beacon without a token")
	}
	cfToken = tok
	defer func() { cfToken = "" }()
	s = testServer(t, "testdata/stamped.mmdb")
	for _, u := range []string{"/download", "/"} {
		w := get(s, http.MethodGet, u)
		if !strings.Contains(w.Body.String(), `data-cf-beacon='{"token":"`+tok+`"}'`) {
			t.Errorf("%s: no beacon", u)
		}
		c := w.Header().Get("Content-Security-Policy")
		if !strings.Contains(c, "script-src") || !strings.Contains(c, cfScriptOrigin) || !strings.Contains(c, "connect-src "+cfReportOrigin) {
			t.Errorf("%s: policy %q", u, c)
		}
	}
	// noindex pages: a lookup (looked-up address in the URL), a search, an error
	for _, u := range []string{"/?192.0.2.1", "/?q=zz-no-such-org", "/no-such-page"} {
		if b := get(s, http.MethodGet, u).Body.String(); strings.Contains(b, "cloudflareinsights") {
			t.Errorf("%s: beacon on a noindex page", u)
		}
	}
}
