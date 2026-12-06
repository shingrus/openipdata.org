package main

import (
	"encoding/json"
	"net/netip"
	"strings"
	"testing"
)

// testdata/lookup-geo-anycast.mmdb is lookup-geo.mmdb plus 198.18.9.0/24 (PT) with
// traits.is_anycast true (made by the mmdbbuilder hook TestWriteSiteAnycastFixture; command in site/README.md).
func TestAnycastInJSONAndMCP(t *testing.T) {
	s, err := newServer("testdata/lookup-geo-anycast.mmdb", "testdata/lookup-asn.mmdb", "X-Real-IP")
	if err != nil {
		t.Fatal(err)
	}
	s.public = func(a netip.Addr) bool { return !a.IsLoopback() && !a.IsPrivate() }

	m := jsonBody(t, get(s, "GET", "/json/198.18.9.7").Body.String())
	if m["anycast"] != true {
		t.Errorf("/json anycast: %v", m)
	}
	m = jsonBody(t, get(s, "GET", "/json/203.0.113.9").Body.String())
	if _, ok := m["anycast"]; ok {
		t.Errorf("record without the trait has anycast: %v", m)
	}

	args, _ := json.Marshal(map[string]any{"ips": []string{"198.18.9.7", "203.0.113.9"}})
	res := mcpCallTool(t, s, "lookup_ip", string(args))
	rs := res["structuredContent"].(map[string]any)["results"].([]any)
	if rs[0].(map[string]any)["anycast"] != true {
		t.Errorf("mcp anycast: %v", rs[0])
	}
	if _, ok := rs[1].(map[string]any)["anycast"]; ok {
		t.Errorf("mcp record without the trait has anycast: %v", rs[1])
	}
}

func TestSummarizeIPsAnycast(t *testing.T) {
	s, err := newServer("testdata/lookup-geo-anycast.mmdb", "testdata/lookup-asn.mmdb", "X-Real-IP")
	if err != nil {
		t.Fatal(err)
	}
	s.public = func(a netip.Addr) bool { return !a.IsLoopback() && !a.IsPrivate() }
	flags := func(ips ...string) map[string]any {
		args, _ := json.Marshal(map[string]any{"ips": ips})
		res := mcpCallTool(t, s, "summarize_ips", string(args))
		f, _ := res["structuredContent"].(map[string]any)["flags"].(map[string]any)
		return f
	}
	if f := flags("198.18.9.7", "198.18.9.8", "203.0.113.9"); f["anycast"] != float64(2) {
		t.Errorf("flags: %v", f)
	}
	if f := flags("203.0.113.9"); f["anycast"] != nil {
		t.Errorf("flags without anycast: %v", f)
	}
}

// The Anycast row is in the Place panel of the lookup page and of the visitor's own page only when true.
func TestAnycastRowOnPages(t *testing.T) {
	s, err := newServer("testdata/lookup-geo-anycast.mmdb", "testdata/lookup-asn.mmdb", "X-Real-IP")
	if err != nil {
		t.Fatal(err)
	}
	s.public = func(a netip.Addr) bool { return !a.IsLoopback() && !a.IsPrivate() }
	const row = "<dt>Anycast</dt><dd>yes</dd>"
	for ip, want := range map[string]bool{"198.18.9.7": true, "203.0.113.9": false} {
		if got := strings.Contains(get(s, "GET", "/?"+ip).Body.String(), row); got != want {
			t.Errorf("lookup %s: row present %v, want %v", ip, got, want)
		}
		b := fromPeer(s, "/", "127.0.0.1:1", "X-Real-IP", ip).Body.String()
		if got := strings.Contains(b, row); got != want {
			t.Errorf("visitor %s: row present %v, want %v", ip, got, want)
		}
		if !want && strings.Contains(b, "<dt>Anycast</dt>") {
			t.Errorf("visitor %s: Anycast without the trait", ip)
		}
	}
}
