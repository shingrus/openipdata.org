package main

import (
	"encoding/json"
	"net/netip"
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
