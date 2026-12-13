package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"reflect"
	"strings"
	"testing"
)

func mcpServer(t *testing.T) *server {
	t.Helper()
	rows := prefixRows()
	rows[0].category, rows[0].role, rows[0].domain = "isp", "tier1_transit", "example.net"
	return netServer(t, rows)
}

func mcpPost(s http.Handler, body string, hdr ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", "https://mcp.openipdata.org/mcp", strings.NewReader(body))
	for i := 0; i+1 < len(hdr); i += 2 {
		r.Header.Set(hdr[i], hdr[i+1])
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}

func mcpJSON(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
		t.Fatalf("not JSON: %v %q", err, w.Body.String())
	}
	return m
}

func mcpErrCode(t *testing.T, w *httptest.ResponseRecorder, http_ int, code float64) map[string]any {
	t.Helper()
	m := mcpJSON(t, w)
	e, _ := m["error"].(map[string]any)
	if w.Code != http_ || e == nil || e["code"] != code {
		t.Fatalf("want HTTP %d code %v, got %d %s", http_, code, w.Code, w.Body.String())
	}
	return e
}

func mcpCallTool(t *testing.T, s http.Handler, name, args string) map[string]any {
	t.Helper()
	w := mcpPost(s, fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, name, args))
	if w.Code != 200 {
		t.Fatalf("%s: %d %s", name, w.Code, w.Body)
	}
	res, _ := mcpJSON(t, w)["result"].(map[string]any)
	if res == nil {
		t.Fatalf("%s: no result: %s", name, w.Body)
	}
	return res
}

func mcpIsError(t *testing.T, res map[string]any, want string) {
	t.Helper()
	c := res["content"].([]any)[0].(map[string]any)["text"].(string)
	if res["isError"] != true || !strings.Contains(c, want) {
		t.Errorf("want isError %q, got %v", want, res)
	}
}

func TestMcpLegacyBasics(t *testing.T) {
	s := mcpServer(t)
	w := mcpPost(s, `{"jsonrpc":"2.0","id":7,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`)
	res := mcpJSON(t, w)["result"].(map[string]any)
	info := res["serverInfo"].(map[string]any)
	if w.Code != 200 || res["protocolVersion"] != "2025-06-18" || info["name"] != "openipdata" || info["websiteUrl"] != "https://openipdata.org" ||
		info["version"] != version || res["instructions"] == "" || res["_meta"] != nil || res["resultType"] != nil {
		t.Errorf("initialize: %d %s", w.Code, w.Body)
	}
	for k, v := range map[string]string{"Cache-Control": "no-store", "Access-Control-Allow-Origin": "*", "Content-Type": "application/json"} {
		if w.Header().Get(k) != v {
			t.Errorf("header %s = %q", k, w.Header().Get(k))
		}
	}
	if m := mcpJSON(t, w); m["id"] != float64(7) || m["jsonrpc"] != "2.0" {
		t.Errorf("envelope %v", m)
	}
	// An unsupported or missing version falls back to the newest legacy one.
	for _, body := range []string{`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"1999-01-01"}}`, `{"jsonrpc":"2.0","id":1,"method":"initialize"}`} {
		if v := mcpJSON(t, mcpPost(s, body))["result"].(map[string]any)["protocolVersion"]; v != "2025-11-25" {
			t.Errorf("fallback version %v", v)
		}
	}
	for _, body := range []string{`{"jsonrpc":"2.0","method":"notifications/initialized"}`, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{}}`, `{"jsonrpc":"2.0","id":1,"result":{}}`} {
		if w := mcpPost(s, body); w.Code != 202 || w.Body.Len() != 0 {
			t.Errorf("%s: %d %q", body, w.Code, w.Body)
		}
	}
	if w := mcpPost(s, `{"jsonrpc":"2.0","id":2,"method":"ping"}`); w.Code != 200 || !reflect.DeepEqual(mcpJSON(t, w)["result"], map[string]any{}) {
		t.Errorf("ping %d %s", w.Code, w.Body)
	}
	// A known legacy header is fine; an unknown one is 400.
	if w := mcpPost(s, `{"jsonrpc":"2.0","id":2,"method":"ping"}`, "MCP-Protocol-Version", "2025-03-26"); w.Code != 200 {
		t.Errorf("legacy header %d", w.Code)
	}
	e := mcpErrCode(t, mcpPost(s, `{"jsonrpc":"2.0","id":2,"method":"ping"}`, "MCP-Protocol-Version", "2024-01-01"), 400, -32600)
	if e["data"].(map[string]any)["requested"] != "2024-01-01" {
		t.Errorf("data %v", e["data"])
	}
	mcpErrCode(t, mcpPost(s, `{"jsonrpc":"2.0","id":2,"method":"nope"}`), 200, -32601)
	mcpErrCode(t, mcpPost(s, `{"jsonrpc":"2.0","id":2,"method":"server/discover"}`), 200, -32601) // a legacy request has no discover
	// A 2024-11-05 client keeps its version; a method that is not a string is an invalid request, not a parse error.
	if v := mcpJSON(t, mcpPost(s, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05"}}`))["result"].(map[string]any)["protocolVersion"]; v != "2024-11-05" {
		t.Errorf("2024-11-05 initialize gave %v", v)
	}
	mcpErrCode(t, mcpPost(s, `{"jsonrpc":"2.0","id":1,"method":5}`), 400, -32600)
}

func TestMcpToolsList(t *testing.T) {
	s := mcpServer(t)
	for _, c := range []struct {
		hdr    []string
		params string
		modern bool
	}{{nil, ``, false}, {nil, `,"params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28"}}`, true}, {[]string{"MCP-Protocol-Version", "2026-07-28"}, ``, true}} {
		w := mcpPost(s, `{"jsonrpc":"2.0","id":1,"method":"tools/list"`+c.params+`}`, c.hdr...)
		res := mcpJSON(t, w)["result"].(map[string]any)
		if (res["resultType"] == "complete") != c.modern || (res["ttlMs"] == float64(3600000)) != c.modern || (res["cacheScope"] == "public") != c.modern || (res["_meta"] != nil) != c.modern {
			t.Errorf("modern=%v: %s", c.modern, w.Body)
		}
		tools := res["tools"].([]any)
		var names []string
		for _, x := range tools {
			tl := x.(map[string]any)
			name := tl["name"].(string)
			names = append(names, name)
			sch := tl["inputSchema"].(map[string]any)
			an := tl["annotations"].(map[string]any)
			req, _ := sch["required"].([]any)
			if (name == "summarize_ips" || name == "list_prefixes") != (req == nil) || len(req) > 1 {
				t.Errorf("tool %s: required %v", name, req)
			}
			if sch["type"] != "object" || sch["additionalProperties"] != false || tl["title"] == "" || tl["description"] == "" ||
				an["readOnlyHint"] != true || an["destructiveHint"] != false || an["idempotentHint"] != true || an["openWorldHint"] != false {
				t.Errorf("tool %v", tl)
			}
		}
		if !reflect.DeepEqual(names, []string{"lookup_ip", "lookup_text", "summarize_ips", "lookup_asn", "list_prefixes", "search_networks", "lookup_prefix"}) {
			t.Errorf("tools %v", names)
		}
	}
}

func TestMcpModern(t *testing.T) {
	s := mcpServer(t)
	const meta = `"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28"}`
	w := mcpPost(s, `{"jsonrpc":"2.0","id":1,"method":"server/discover","params":{`+meta+`}}`)
	res := mcpJSON(t, w)["result"].(map[string]any)
	info := res["_meta"].(map[string]any)["io.modelcontextprotocol/serverInfo"].(map[string]any)
	if w.Code != 200 || res["resultType"] != "complete" || !reflect.DeepEqual(res["supportedVersions"], []any{"2026-07-28"}) || res["ttlMs"] != float64(3600000) ||
		res["cacheScope"] != "public" || res["instructions"] == "" || info["name"] != "openipdata" || res["capabilities"] == nil {
		t.Errorf("discover %d %s", w.Code, w.Body)
	}
	e := mcpErrCode(t, mcpPost(s, `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2030-01-01"}}}`), 400, -32022)
	d := e["data"].(map[string]any)
	if d["requested"] != "2030-01-01" || !reflect.DeepEqual(d["supported"], []any{"2026-07-28", "2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05"}) {
		t.Errorf("data %v", d)
	}
	mcpErrCode(t, mcpPost(s, `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{`+meta+`}}`, "Mcp-Method", "tools/call"), 400, -32020)
	mcpErrCode(t, mcpPost(s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{`+meta+`,"name":"lookup_ip","arguments":{}}}`, "Mcp-Name", "lookup_asn"), 400, -32020)
	if w := mcpPost(s, `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{`+meta+`}}`, "Mcp-Method", "tools/list"); w.Code != 200 {
		t.Errorf("matching header %d", w.Code)
	}
	mcpErrCode(t, mcpPost(s, `{"jsonrpc":"2.0","id":1,"method":"nope","params":{`+meta+`}}`), 404, -32601)
	mcpErrCode(t, mcpPost(s, `{"jsonrpc":"2.0","id":1,"method":"ping","params":{`+meta+`}}`), 404, -32601) // ping is gone in 2026-07-28
	// The version header must name the version of the body.
	mcpErrCode(t, mcpPost(s, `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{`+meta+`}}`, "MCP-Protocol-Version", "2025-06-18"), 400, -32020)
	mcpErrCode(t, mcpPost(s, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{`+meta+`}}`), 404, -32601)
	// A modern call carries resultType and the server info.
	w = mcpPost(s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{`+meta+`,"name":"lookup_asn","arguments":{"asn":"64500"}}}`)
	if r := mcpJSON(t, w)["result"].(map[string]any); r["resultType"] != "complete" || r["structuredContent"] == nil || r["_meta"] == nil {
		t.Errorf("modern call %s", w.Body)
	}
}

func mcpReq(s http.Handler, method, target string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(method, target, nil))
	return w
}

func TestMcpTransport(t *testing.T) {
	s := mcpServer(t)
	for _, m := range []string{"GET", "DELETE", "PUT", "HEAD"} {
		if w := mcpReq(s, m, "https://mcp.openipdata.org/mcp"); w.Code != 405 || w.Header().Get("Allow") != "POST" || w.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s: %d %v", m, w.Code, w.Header())
		}
	}
	for _, p := range []string{"/", "/robots.txt", "/mcp/", "/json", "/healthz"} {
		if w := mcpReq(s, "GET", "https://MCP.openipdata.org"+p); w.Code != 404 || w.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("mcp host %s: %d %v", p, w.Code, w.Header())
		}
	}
	mcpErrCode(t, mcpPost(s, `[{"jsonrpc":"2.0","id":1,"method":"ping"}]`), 400, -32600)
	mcpErrCode(t, mcpPost(s, `{bad`), 400, -32700)
	mcpErrCode(t, mcpPost(s, ``), 400, -32700)
	mcpErrCode(t, mcpPost(s, `{"jsonrpc":"2.0","id":1}`), 400, -32600)
	if w := mcpPost(s, `{"jsonrpc":"2.0","id":1,"method":"ping","x":"`+strings.Repeat("a", 70<<10)+`"}`); w.Code != 413 {
		t.Errorf("big body: %d", w.Code)
	}
	r := httptest.NewRequest("OPTIONS", "https://mcp.openipdata.org/mcp", nil)
	r.Header.Set("Origin", "https://example.org")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	h := w.Header()
	if w.Code != 204 || h.Get("Access-Control-Allow-Origin") != "*" || !strings.Contains(h.Get("Access-Control-Allow-Methods"), "POST") ||
		!strings.Contains(h.Get("Access-Control-Allow-Headers"), "Mcp-Session-Id") || !strings.Contains(h.Get("Access-Control-Allow-Headers"), "MCP-Protocol-Version") {
		t.Errorf("preflight %d %v", w.Code, h)
	}
	// Any Origin is accepted; no session is minted.
	w = mcpPost(s, `{"jsonrpc":"2.0","id":1,"method":"ping"}`, "Origin", "https://evil.example", "Mcp-Session-Id", "abc")
	if w.Code != 200 || w.Header().Get("Mcp-Session-Id") != "" {
		t.Errorf("origin/session %d %v", w.Code, w.Header())
	}
}

func TestMcpLookupIP(t *testing.T) {
	s := mcpServer(t)
	items := []string{"203.0.113.9", "10.1.2.3", "not-an-ip", "2001:db8::5", "203.0.113.9"}
	args, _ := json.Marshal(map[string]any{"ips": items})
	res := mcpCallTool(t, s, "lookup_ip", string(args))
	want := make([]any, len(items))
	for i, it := range items {
		b, _ := json.Marshal(s.listEntry(it))
		json.Unmarshal(b, &want[i])
	}
	sc := res["structuredContent"].(map[string]any)
	if !reflect.DeepEqual(sc["results"], want) {
		t.Errorf("results differ:\n%v\n%v", sc["results"], want)
	}
	first := sc["results"].([]any)[0].(map[string]any)
	if first["city_name"] != "Lisbon" || first["asn"] != float64(64500) {
		t.Errorf("fixture data: %v", first)
	}
	// The entry is the /json answer: no city_guess (city_source stays); no risk file: risk_level is "unknown".
	if _, has := first["city_guess"]; has || first["city_source"] != "90-fixture" || first["risk_level"] != "unknown" {
		t.Errorf("mcp entry: %v", first)
	}
	if _, has := first["risk_score"]; has {
		t.Errorf("risk_score without a risk file: %v", first)
	}
	if m := jsonBody(t, get(s, "GET", "/json/203.0.113.9").Body.String()); !reflect.DeepEqual(m, first) {
		t.Errorf("/json differs from the MCP entry:\n%v\n%v", m, first)
	}
	// An error entry is left as it is.
	if e := sc["results"].([]any)[1].(map[string]any); e["error"] != "not a public address" || e["risk_level"] != nil {
		t.Errorf("error entry: %v", e)
	}
	text := res["content"].([]any)[0].(map[string]any)["text"].(string)
	var back map[string]any
	if json.Unmarshal([]byte(text), &back) != nil || !reflect.DeepEqual(back, sc) || strings.Contains(text, "\n") {
		t.Errorf("text is not the compact structured content: %q", text)
	}
	if res["isError"] != nil {
		t.Errorf("isError set")
	}
	many := make([]string, 101)
	for i := range many {
		many[i] = "203.0.113.9"
	}
	a, _ := json.Marshal(map[string]any{"ips": many})
	mcpIsError(t, mcpCallTool(t, s, "lookup_ip", string(a)), "At most 100")
	mcpIsError(t, mcpCallTool(t, s, "lookup_ip", `{"ips":[]}`), "Invalid arguments")
	mcpIsError(t, mcpCallTool(t, s, "lookup_ip", `{"ips":"1.1.1.1"}`), "Invalid arguments")
	mcpIsError(t, mcpCallTool(t, s, "lookup_ip", `{"ips":["1.1.1.1"],"x":1}`), "Invalid arguments")
}

func TestMcpLookupASN(t *testing.T) {
	s := mcpServer(t)
	for _, in := range []string{`"64500"`, `"AS64500"`, `"as064500"`, `64500`, `"AS 64500"`, `"ASN64500"`, `" asn 64500 "`} {
		res := mcpCallTool(t, s, "lookup_asn", `{"asn":`+in+`}`)
		sc, _ := res["structuredContent"].(map[string]any)
		want := map[string]any{"asn": 64500.0, "handle": "EXAMPLE-NET", "organization": "Example Net", "slug": "example-net", "country_code": "PT", "country": "Portugal",
			"type": "ISP", "role": "Tier 1 transit network", "domain": "example.net", "ipv4_prefixes": 3.0, "ipv6_prefixes": 1.0, "ipv4_addresses": 512.0,
			"url": "https://openipdata.org/as64500", "organization_url": "https://openipdata.org/asn-example-net"}
		for k, v := range want {
			if sc[k] != v {
				t.Errorf("%s: %s = %v, want %v", in, k, sc[k], v)
			}
		}
		if _, ok := sc["rank_ipv4"]; !ok {
			t.Errorf("no rank_ipv4: %v", sc)
		}
		if _, ok := sc["ipv6_64s"]; ok {
			t.Errorf("zero ipv6_64s must be omitted: %v", sc)
		}
	}
	// Unknown fields are omitted: a network with no slug, country or metadata.
	sc := mcpCallTool(t, s, "lookup_asn", `{"asn":"64551"}`)["structuredContent"].(map[string]any)
	for _, k := range []string{"slug", "country", "country_code", "type", "role", "domain", "organization_url"} {
		if _, ok := sc[k]; ok {
			t.Errorf("%s should be absent: %v", k, sc)
		}
	}
	mcpIsError(t, mcpCallTool(t, s, "lookup_asn", `{"asn":"64999"}`), "AS64999 is not in the data")
	for _, bad := range []string{`"abc"`, `"0"`, `"99999999999"`, `""`, `"AS"`} {
		mcpIsError(t, mcpCallTool(t, s, "lookup_asn", `{"asn":`+bad+`}`), "Invalid arguments")
	}
	// No ASN data loaded.
	empty := fixtureServer(t)
	mcpIsError(t, mcpCallTool(t, empty, "lookup_asn", `{"asn":"64500"}`), "not loaded")
	mcpIsError(t, mcpCallTool(t, empty, "search_networks", `{"query":"acme"}`), "not loaded")
	mcpIsError(t, mcpCallTool(t, empty, "lookup_prefix", `{"prefix":"203.0.113.0/24"}`), "not loaded")
}

func TestMcpSearch(t *testing.T) {
	s := searchServer(t)
	sc := mcpCallTool(t, s, "search_networks", `{"query":"Bulk Org"}`)["structuredContent"].(map[string]any)
	orgs := sc["organizations"].([]any)
	if sc["total"] != 60.0 || len(orgs) != 20 {
		t.Fatalf("total %v, %d orgs", sc["total"], len(orgs))
	}
	o := orgs[0].(map[string]any)
	if o["slug"] != "bulk-org-59" || o["name"] != "Bulk Org 59" || o["networks"] != 1.0 || o["ipv4_addresses"] != 159.0 || o["url"] != "https://openipdata.org/asn-bulk-org-59" {
		t.Errorf("first %v", o)
	}
	sc = mcpCallTool(t, s, "search_networks", `{"query":"zzzqqq"}`)["structuredContent"].(map[string]any)
	if sc["total"] != 0.0 || len(sc["organizations"].([]any)) != 0 {
		t.Errorf("none: %v", sc)
	}
	res := mcpCallTool(t, s, "search_networks", `{"query":"zzzqqq"}`)
	if res["isError"] != nil {
		t.Errorf("nothing found must not be an error")
	}
	for _, bad := range []string{`{"query":"a"}`, `{"query":"!!"}`, `{"query":"é-é"}`, `{"query":"` + strings.Repeat("a", 101) + `"}`, `{}`} {
		mcpIsError(t, mcpCallTool(t, s, "search_networks", bad), "Invalid arguments")
	}
}

func TestMcpPrefix(t *testing.T) {
	s := mcpServer(t)
	sc := mcpCallTool(t, s, "lookup_prefix", `{"prefix":"203.0.113.77/24"}`)["structuredContent"].(map[string]any)
	if sc["prefix"] != "203.0.113.0/24" || sc["url"] != "https://openipdata.org/prefix/203.0.113.0/24" {
		t.Errorf("canonical %v", sc)
	}
	ab := sc["announced_by"].([]any)
	if len(ab) != 2 || ab[0].(map[string]any)["asn"] != 64500.0 || ab[0].(map[string]any)["handle"] != "EXAMPLE-NET" || ab[1].(map[string]any)["asn"] != 64501.0 {
		t.Errorf("announced_by %v", ab)
	}
	if sc["more_specific_total"] != 1.0 || sc["more_specific"].([]any)[0].(map[string]any)["prefix"] != "203.0.113.128/25" {
		t.Errorf("more specific %v", sc)
	}
	pl := sc["places"].([]any)[0].(map[string]any)
	if pl["country_code"] != "PT" || pl["city"] != "Lisbon" || pl["share_pct"] != 100.0 || sc["unknown_pct"] != nil {
		t.Errorf("places %v", sc["places"])
	}
	// Covered but not announced exactly; 20 of 120 more specific prefixes are listed.
	sc = mcpCallTool(t, s, "lookup_prefix", `{"prefix":"203.0.114.0/24"}`)["structuredContent"].(map[string]any)
	if sc["more_specific_total"] != 120.0 || len(sc["more_specific"].([]any)) != 20 {
		t.Errorf("inside %v", sc["more_specific_total"])
	}
	sc = mcpCallTool(t, s, "lookup_prefix", `{"prefix":"198.20.0.0/23"}`)["structuredContent"].(map[string]any)
	if _, ok := sc["announced_by"]; ok || len(sc["part_of"].([]any)) != 5 || sc["part_of"].([]any)[0].(map[string]any)["prefix"] != "198.20.0.0/22" {
		t.Errorf("part_of %v", sc)
	}
	// Part known: the shares of the places and the unknown rest add up to 100.
	sc = mcpCallTool(t, s, "lookup_prefix", `{"prefix":"198.18.0.0/24"}`)["structuredContent"].(map[string]any)
	if pl := sc["places"].([]any); len(pl) != 2 || pl[0].(map[string]any)["city"] != "Lisbon" || pl[0].(map[string]any)["share_pct"] != 50.0 ||
		pl[1].(map[string]any)["country_code"] != "ES" || pl[1].(map[string]any)["share_pct"] != 25.0 || sc["unknown_pct"] != 25.0 {
		t.Errorf("partly unknown %v %v", sc["places"], sc["unknown_pct"])
	}
	mcpIsError(t, mcpCallTool(t, s, "lookup_prefix", `{"prefix":"192.0.2.0/24"}`), "Not announced")
	mcpIsError(t, mcpCallTool(t, s, "lookup_prefix", `{"prefix":"10.0.0.0/8"}`), "Not a public")
	mcpIsError(t, mcpCallTool(t, s, "lookup_prefix", `{"prefix":"2.0.0.0/7"}`), "Not a valid prefix")
	mcpIsError(t, mcpCallTool(t, s, "lookup_prefix", `{"prefix":"nope"}`), "Not a valid prefix")
	mcpIsError(t, mcpCallTool(t, s, "lookup_prefix", `{"prefix":5}`), "Invalid arguments")
}

func TestMcpUnknownTool(t *testing.T) {
	s := mcpServer(t)
	w := mcpPost(s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+strings.Repeat("x", 200)+`","arguments":{}}}`)
	e := mcpErrCode(t, w, 200, -32602)
	if m := e["message"].(string); !strings.HasPrefix(m, "Unknown tool: xxx") || len(m) > 90 {
		t.Errorf("message %q", m)
	}
}

func TestMcpPageOnTheMainHost(t *testing.T) {
	s := mcpServer(t)
	w := get(s, "GET", "/mcp")
	body := w.Body.String()
	if w.Code != 200 || w.Header().Get("Cache-Control") != edgeCache || w.Header().Get("Etag") == "" {
		t.Fatalf("page: %d %v", w.Code, w.Header())
	}
	for _, want := range []string{
		`<link rel="canonical" href="https://openipdata.org/mcp">`, `<title>` + mcpTitle + `</title>`, `<meta name="description"`,
		`<pre>https://mcp.openipdata.org/mcp</pre>`,
		`claude mcp add --transport http openipdata https://mcp.openipdata.org/mcp`,
		`&#34;mcpServers&#34;: {`, `Add custom connector`, `Add custom MCP server`,
		`codex mcp add openipdata --url https://mcp.openipdata.org/mcp`,
		`code --add-mcp &#39;{&#34;name&#34;:&#34;openipdata&#34;,&#34;type&#34;:&#34;http&#34;,&#34;url&#34;:&#34;https://mcp.openipdata.org/mcp&#34;}&#39;`,
		`&#34;httpUrl&#34;: &#34;https://mcp.openipdata.org/mcp&#34;`,
		`href="/openapi.json"`,
		`<td class="f">lookup_ip</td>`, `<td class="f">lookup_text</td>`, `<td class="f">summarize_ips</td>`, `<td class="f">lookup_asn</td>`, `<td class="f">list_prefixes</td>`, `<td class="f">search_networks</td>`, `<td class="f">lookup_prefix</td>`,
		`href="/download"`, alsoLine("mcp"), `<a href="/mcp">MCP</a>`, "<h1>IP geolocation MCP server</h1>",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	// The install links: exact hrefs, computed here from the literal JSON.
	cfg := base64.StdEncoding.EncodeToString([]byte(`{"url":"https://mcp.openipdata.org/mcp"}`))
	for _, want := range []string{
		`<a class="ib" href="cursor://anysphere.cursor-deeplink/mcp/install?name=openipdata&amp;config=` + url.QueryEscape(cfg) + `">Add to Cursor</a>`,
		`<a class="ib" href="vscode:mcp/install?` + url.QueryEscape(`{"name":"openipdata","type":"http","url":"https://mcp.openipdata.org/mcp"}`) + `">Add to VS Code</a>`,
		`<a class="ib" href="lmstudio://add_mcp?name=openipdata&amp;config=` + url.QueryEscape(cfg) + `">Add to LM Studio</a>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	if strings.Contains(body, "ZgotmplZ") {
		t.Error("an install link was blocked")
	}
	if strings.Contains(body, `name="robots"`) || len(mcpTitle) > 62 || len(mcpDesc) >= 155 {
		t.Errorf("indexable and short: %d %d", len(mcpTitle), len(mcpDesc))
	}
	if w2 := get(s, "GET", "/mcp", "If-None-Match", w.Header().Get("Etag")); w2.Code != 304 {
		t.Errorf("etag: %d", w2.Code)
	}
	if w2 := get(s, "HEAD", "/mcp"); w2.Code != 200 || w2.Body.Len() != 0 {
		t.Errorf("head: %d", w2.Code)
	}
	// POST goes on to the endpoint, preflight is answered, the rest is 405.
	w = mcpReq(s, "POST", "/mcp")
	if w.Code != 308 || w.Header().Get("Location") != defaultMCPURL || w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("post: %d %v", w.Code, w.Header())
	}
	w = mcpReq(s, "OPTIONS", "/mcp")
	if w.Code != 204 || w.Header().Get("Access-Control-Allow-Origin") != "*" || !strings.Contains(w.Header().Get("Access-Control-Allow-Methods"), "POST") {
		t.Errorf("preflight: %d %v", w.Code, w.Header())
	}
	if w = mcpReq(s, "DELETE", "/mcp"); w.Code != 405 || w.Header().Get("Allow") != "GET, HEAD, POST" {
		t.Errorf("delete: %d %v", w.Code, w.Header())
	}
}

func TestCheckMCPURL(t *testing.T) {
	for _, v := range []string{"https://mcp.openipdata.org/mcp", "http://127.0.0.1:8080/mcp", "http://localhost/mcp", "http://mcp.localhost:9/mcp"} {
		if _, err := checkMCPURL(v); err != nil {
			t.Errorf("%q: %v", v, err)
		}
	}
	for _, v := range []string{"", "mcp.openipdata.org/mcp", "http://mcp.openipdata.org/mcp", "https://mcp.openipdata.org", "https://mcp.openipdata.org/", "https://u@mcp.openipdata.org/mcp", "https://x/mcp?a=1", "https://x/mcp#f", "https:///mcp", "ftp://x/mcp", "https://x.example:8443/a/b", "https://mcp.openipdata.org./mcp"} {
		if _, err := checkMCPURL(v); err == nil {
			t.Errorf("%q accepted", v)
		}
	}
	s := mcpServer(t)
	if err := s.useMCP("http://127.0.0.1:1/x"); err != nil || s.mcpHost != "127.0.0.1:1" || s.mcpEP != "/x" {
		t.Errorf("useMCP: %v %q %q", err, s.mcpHost, s.mcpEP)
	}
	if w := mcpReq(s, "GET", "http://127.0.0.1:1/x"); w.Code != 405 {
		t.Errorf("custom endpoint: %d", w.Code)
	}
	s.origin = "https://openipdata.org"
	if err := s.useMCP("https://OpenIPData.org/mcp"); err == nil {
		t.Error("the site's own host accepted")
	}
}

func TestMcpInRobotsLlmsSitemap(t *testing.T) {
	s := mcpServer(t)
	if b := get(s, "GET", "/robots.txt").Body.String(); strings.Contains(b, "/mcp") {
		t.Errorf("robots.txt names /mcp: %q", b)
	}
	if b := get(s, "GET", "/llms.txt").Body.String(); !strings.Contains(b, "## MCP server\n\nhttps://mcp.openipdata.org/mcp (Streamable HTTP, no key; setup: https://openipdata.org/mcp): tools lookup_ip, lookup_text, summarize_ips, lookup_asn, list_prefixes, search_networks, lookup_prefix.\n") {
		t.Errorf("llms.txt: %q", b)
	}
	if b := get(s, "GET", "/sitemap.xml").Body.String(); !strings.Contains(b, "<loc>https://openipdata.org/mcp</loc>") {
		t.Errorf("sitemap: %q", b)
	}
}

func mcpRiskServer(t *testing.T, file string) *server {
	t.Helper()
	s := mcpServer(t)
	s.useRisk(file)
	if !s.risk.status().Loaded {
		t.Fatal("risk fixture not loaded")
	}
	return s
}

func mcpSC(t *testing.T, s http.Handler, tool, args string) map[string]any {
	t.Helper()
	res := mcpCallTool(t, s, tool, args)
	if res["isError"] != nil {
		t.Fatalf("%s %s: %v", tool, args, res)
	}
	return res["structuredContent"].(map[string]any)
}

func TestMcpRiskLevel(t *testing.T) {
	s := mcpRiskServer(t, "testdata/lookup-risk.mmdb")
	r := mcpSC(t, s, "lookup_ip", `{"ips":["203.0.113.9","198.51.100.200","10.1.2.3"]}`)["results"].([]any)
	if e := r[0].(map[string]any); e["risk_level"] != "high" || e["risk_score"] != 75.0 || e["risk_unknown_flags"] != nil {
		t.Errorf("found: %v", e)
	}
	if e := r[1].(map[string]any); e["risk_level"] != "none" {
		t.Errorf("none: %v", e)
	}
	if e := r[2].(map[string]any); e["risk_level"] != nil || e["error"] == nil {
		t.Errorf("error entry: %v", e)
	}
	// A file that skipped flags: they are listed, sorted, next to a known risk.
	s = mcpRiskServer(t, "testdata/lookup-risk-skipped.mmdb")
	r = mcpSC(t, s, "lookup_ip", `{"ips":["198.51.100.200"]}`)["results"].([]any)
	if e := r[0].(map[string]any); e["risk_level"] != "none" || !reflect.DeepEqual(e["risk_unknown_flags"], []any{"botnet", "tor", "vpn"}) {
		t.Errorf("skipped: %v", e)
	}
	// No risk file: no flags list.
	if e := mcpSC(t, mcpServer(t), "lookup_ip", `{"ips":["203.0.113.9"]}`)["results"].([]any)[0].(map[string]any); e["risk_unknown_flags"] != nil {
		t.Errorf("no file: %v", e)
	}
}

func TestMcpLookupText(t *testing.T) {
	s := mcpServer(t)
	text := "203.0.113.9 - - [05/Dec/2026:10:00:00 +0000] \"GET / HTTP/1.1\" 200 10.1.2.3:443 203.0.113.9:5555\n" +
		"from [2001:db8::5]:8080 and 198.51.100.1, garbage 999.1.1.1 words 1.2.3 version 1.2.3.4.5 203.0.113.9"
	args, _ := json.Marshal(map[string]any{"text": text})
	sc := mcpSC(t, s, "lookup_text", string(args))
	res := sc["results"].([]any)
	var ips []string
	for _, e := range res {
		ips = append(ips, e.(map[string]any)["ip"].(string))
	}
	if !reflect.DeepEqual(ips, []string{"203.0.113.9", "2001:db8::5", "198.51.100.1"}) || sc["found"] != 3.0 || sc["not_public"] != 1.0 || sc["more"] != nil {
		t.Errorf("results %v %v", ips, sc)
	}
	if _, has := sc["invalid"]; !has {
		t.Errorf("invalid not counted: %v", sc)
	}
	if e := res[0].(map[string]any); e["city_name"] != "Lisbon" || e["risk_level"] != "unknown" || e["city_guess"] != nil {
		t.Errorf("entry %v", e)
	}
	// Nothing found is a normal result.
	for _, in := range []string{"no addresses here", "10.0.0.1 only"} {
		res := mcpCallTool(t, s, "lookup_text", `{"text":"`+in+`"}`)
		sc := res["structuredContent"].(map[string]any)
		if res["isError"] != nil || sc["found"] != 0.0 || !reflect.DeepEqual(sc["results"], []any{}) {
			t.Errorf("%q: %v", in, res)
		}
	}
	// The cap: 100 looked up, more is set.
	var b strings.Builder
	for i := 1; i <= 120; i++ {
		fmt.Fprintf(&b, "198.51.100.%d 198.51.100.%d\n", i, i)
	}
	a, _ := json.Marshal(map[string]any{"text": b.String()})
	sc = mcpSC(t, s, "lookup_text", string(a))
	if sc["found"] != 100.0 || sc["more"] != true || len(sc["results"].([]any)) != 100 {
		t.Errorf("cap: found %v more %v", sc["found"], sc["more"])
	}
	// Exactly 100 is not more.
	b.Reset()
	for i := 1; i <= 100; i++ {
		fmt.Fprintf(&b, "198.51.100.%d\n", i)
	}
	a, _ = json.Marshal(map[string]any{"text": b.String()})
	if sc = mcpSC(t, s, "lookup_text", string(a)); sc["found"] != 100.0 || sc["more"] != nil {
		t.Errorf("100: %v %v", sc["found"], sc["more"])
	}
	for _, bad := range []string{`{}`, `{"text":""}`, `{"text":5}`, `{"text":"a","x":1}`, `{"text":"` + strings.Repeat("a", 60001) + `"}`} {
		mcpIsError(t, mcpCallTool(t, s, "lookup_text", bad), "Invalid arguments")
	}
	mcpSC(t, s, "lookup_text", `{"text":"`+strings.Repeat("a", 60000)+`"}`)
}

func TestMcpSummarize(t *testing.T) {
	s := mcpRiskServer(t, "testdata/lookup-risk.mmdb")
	items := []string{"203.0.113.9", "203.0.113.10", "203.0.113.9", "2001:db8::5", "198.51.100.1", "192.0.2.1", "10.1.2.3", "nope", "198.51.100.200"}
	args, _ := json.Marshal(map[string]any{"ips": items})
	sc := mcpSC(t, s, "summarize_ips", string(args))
	if sc["addresses"] != 6.0 || sc["not_public"] != 1.0 || sc["invalid"] != 1.0 || sc["more"] != nil {
		t.Errorf("counts %v", sc)
	}
	// Countries: PT 4 (the two 203.0.113 addresses, the v6 one, and 198.51.100.200?) is computed from the same lookups.
	want := map[string]int{}
	wantASN := map[uint32]int{}
	var unkC, unkN int
	flags := map[string]int{}
	risk := map[string]int{}
	conn := map[string]int{}
	for _, a := range []string{"203.0.113.9", "203.0.113.10", "2001:db8::5", "198.51.100.1", "192.0.2.1", "198.51.100.200"} {
		j := s.ipJSONFor(netip.MustParseAddr(a))
		if j.CountryCode == "" {
			unkC++
		} else {
			want[j.CountryCode]++
		}
		if j.ASN == 0 {
			unkN++
		} else {
			wantASN[j.ASN]++
		}
		risk[j.RiskLevel]++
		if j.Connection != "" {
			conn[j.Connection]++
		}
		if j.Tor {
			flags["tor"]++
		}
		if j.Botnet {
			flags["botnet"]++
		}
		if j.Hosting {
			flags["hosting"]++
		}
		if j.TorExit {
			flags["tor_exit"]++
		}
	}
	cs := sc["countries"].([]any)
	if sc["countries_total"] != float64(len(want)) || len(cs) != len(want) || (sc["unknown_country"] == nil) != (unkC == 0) {
		t.Errorf("countries %v want %v unknown %d", sc, want, unkC)
	}
	prev := 1 << 30
	for i, c := range cs {
		m := c.(map[string]any)
		n := int(m["count"].(float64))
		if n != want[m["country_code"].(string)] || m["country"] == "" || n > prev {
			t.Errorf("country %d %v", i, m)
		}
		prev = n
	}
	if first := cs[0].(map[string]any); first["country_code"] != "PT" || first["country"] != "Portugal" {
		t.Errorf("first country %v", first)
	}
	ns := sc["networks"].([]any)
	if sc["networks_total"] != float64(len(wantASN)) || len(ns) != len(wantASN) || (sc["unknown_network"] == nil) != (unkN == 0) {
		t.Errorf("networks %v want %v", sc, wantASN)
	}
	if n := ns[0].(map[string]any); n["asn"] != 64500.0 || n["as_name"] != "EXAMPLE-NET" || n["org"] != "Example Net" || int(n["count"].(float64)) != wantASN[64500] {
		t.Errorf("first network %v", n)
	}
	for _, c := range []struct {
		key  string
		want map[string]int
	}{{"risk_level", risk}, {"flags", flags}, {"connection", conn}} {
		got := map[string]int{}
		if m, ok := sc[c.key].(map[string]any); ok {
			for k, v := range m {
				got[k] = int(v.(float64))
			}
		}
		if !reflect.DeepEqual(got, c.want) && len(got)+len(c.want) > 0 {
			t.Errorf("%s: got %v want %v", c.key, got, c.want)
		}
	}
	if rl := sc["risk_level"].(map[string]any); rl["high"] != 2.0 || rl["none"] == nil || rl["unknown"] != nil {
		t.Errorf("risk_level %v", rl)
	}
	if fl := sc["flags"].(map[string]any); fl["tor"] != 1.0 || fl["tor_exit"] != 1.0 || fl["botnet"] != 1.0 || fl["hosting"] != 2.0 {
		t.Errorf("flags %v", fl)
	}
	if sc["risk_unknown_flags"] != nil {
		t.Errorf("no skipped flags: %v", sc["risk_unknown_flags"])
	}
	// Skipped flags are listed; without a risk file the level is unknown for every address.
	sk := mcpRiskServer(t, "testdata/lookup-risk-skipped.mmdb")
	if u := mcpSC(t, sk, "summarize_ips", `{"ips":["198.51.100.200"]}`)["risk_unknown_flags"]; !reflect.DeepEqual(u, []any{"botnet", "tor", "vpn"}) {
		t.Errorf("skipped %v", u)
	}
	plain := mcpSC(t, mcpServer(t), "summarize_ips", `{"ips":["203.0.113.9","198.51.100.1"]}`)
	if rl := plain["risk_level"].(map[string]any); !reflect.DeepEqual(rl, map[string]any{"unknown": 2.0}) || plain["flags"] != nil || plain["risk_unknown_flags"] != nil {
		t.Errorf("no risk file: %v", plain)
	}
	// Text: the same counts as the list, and the 1000 cap.
	tx := mcpSC(t, s, "summarize_ips", `{"text":"a 203.0.113.9:80 b 203.0.113.9 c 198.51.100.1 d 10.1.2.3 e 999.9.9.9"}`)
	if tx["addresses"] != 2.0 || tx["not_public"] != 1.0 || tx["invalid"] == nil || tx["countries_total"] != 2.0 {
		t.Errorf("text %v", tx)
	}
	var b strings.Builder
	for i := 0; i < 1100; i++ {
		fmt.Fprintf(&b, "203.%d.%d.1\n", i/250, i%250)
	}
	a, _ := json.Marshal(map[string]any{"text": b.String()})
	if big := mcpSC(t, s, "summarize_ips", string(a)); big["addresses"] != 1000.0 || big["more"] != true {
		t.Errorf("cap %v %v", big["addresses"], big["more"])
	}
	// More than 20 countries/networks: top 20 only, with the distinct totals.
	many := make([]string, 0, 30)
	for i := 1; i <= 30; i++ {
		many = append(many, fmt.Sprintf("198.51.100.%d", i))
	}
	a, _ = json.Marshal(map[string]any{"ips": many})
	if m := mcpSC(t, s, "summarize_ips", string(a)); m["addresses"] != 30.0 || len(m["countries"].([]any)) > 20 || len(m["networks"].([]any)) > 20 {
		t.Errorf("top lists %v", m)
	}
	// Errors.
	const bad = "Invalid arguments: give ips (1 to 1000 addresses) or text, not both."
	for _, in := range []string{`{}`, `{"ips":["1.1.1.1"],"text":"1.1.1.1"}`, `{"ips":[]}`, `{"ips":"1.1.1.1"}`, `{"text":""}`, `{"text":5}`, `{"ips":[1]}`, `{"text":"1.1.1.1","x":1}`, `{"text":"` + strings.Repeat("a", 60001) + `"}`} {
		mcpIsError(t, mcpCallTool(t, s, "summarize_ips", in), bad)
	}
	over := make([]string, 1001)
	for i := range over {
		over[i] = "198.51.100.1"
	}
	a, _ = json.Marshal(map[string]any{"ips": over})
	mcpIsError(t, mcpCallTool(t, s, "summarize_ips", string(a)), "At most 1000")
	// Nothing public: a normal result with zero counts.
	z := mcpSC(t, s, "summarize_ips", `{"ips":["10.0.0.1","x"]}`)
	if z["addresses"] != 0.0 || z["not_public"] != 1.0 || z["invalid"] != 1.0 || len(z["countries"].([]any)) != 0 {
		t.Errorf("zero %v", z)
	}
}

func TestMcpSummarizeOrder(t *testing.T) {
	// Ties are ordered by country code and AS number, whatever the lookup order.
	s := mcpServer(t)
	a := mcpSC(t, s, "summarize_ips", `{"ips":["198.51.100.1","203.0.113.9"]}`)
	b := mcpSC(t, s, "summarize_ips", `{"ips":["203.0.113.9","198.51.100.1"]}`)
	if !reflect.DeepEqual(a, b) {
		t.Errorf("order depends on input:\n%v\n%v", a, b)
	}
	cs := a["countries"].([]any)
	if len(cs) != 2 || cs[0].(map[string]any)["country_code"] != "ES" || cs[1].(map[string]any)["country_code"] != "PT" {
		t.Errorf("tie order %v", cs)
	}
}

func orgRows() []fixtureRow {
	rows := []fixtureRow{
		{asn: 64500, handle: "EXAMPLE-NET", org: "Example Net", slug: "example-net", cc: "PT", v4: 512, country: "Portugal",
			v4Prefixes: []string{"203.0.113.0/24", "198.51.100.0/24"}, v6Prefixes: []string{"2001:db8::/32"}},
		{asn: 64501, handle: "EXAMPLE-TWO", org: "Example Net", slug: "example-net", cc: "PT", v4: 256, country: "Portugal",
			v4Prefixes: []string{"203.0.113.0/24", "198.18.0.0/22"}, v6Prefixes: []string{"2001:db8:1::/48"}},
		{asn: 64502, handle: "EMPTY-NET", org: "Empty Net", slug: "empty-net", cc: "PT", v4: 0, country: "Portugal"},
	}
	var many []string
	for i := 0; i < 700; i++ {
		many = append(many, fmt.Sprintf("100.%d.%d.0/24", 64+i/256, i%256))
	}
	return append(rows, fixtureRow{asn: 64503, handle: "MANY-NET", org: "Many Net", slug: "many-net", cc: "ES", v4: 700, country: "Spain", v4Prefixes: many})
}

func TestMcpListPrefixes(t *testing.T) {
	s := netServer(t, orgRows())
	for _, in := range []string{`15169`, `64500`, `"64500"`, `"AS64500"`, `"as 64500"`, `"ASN64500"`} {
		if in == `15169` {
			mcpIsError(t, mcpCallTool(t, s, "list_prefixes", `{"asn":`+in+`}`), "AS15169 is not in the data.")
			continue
		}
		sc := mcpSC(t, s, "list_prefixes", `{"asn":`+in+`}`)
		want := map[string]any{"asn": 64500.0, "ipv4_total": 2.0, "ipv6_total": 1.0, "url": "https://openipdata.org/as64500/prefixes.txt",
			"ipv4": []any{"198.51.100.0/24", "203.0.113.0/24"}, "ipv6": []any{"2001:db8::/32"}}
		if !reflect.DeepEqual(sc, want) {
			t.Errorf("%s: %v", in, sc)
		}
	}
	// An organization with two networks: the shared prefix once, in address order, the same list as prefixes.txt.
	sc := mcpSC(t, s, "list_prefixes", `{"organization":"example-net"}`)
	want := map[string]any{"organization": "example-net", "networks": 2.0, "ipv4_total": 3.0, "ipv6_total": 2.0, "url": "https://openipdata.org/asn-example-net/prefixes.txt",
		"ipv4": []any{"198.18.0.0/22", "198.51.100.0/24", "203.0.113.0/24"}, "ipv6": []any{"2001:db8::/32", "2001:db8:1::/48"}}
	if !reflect.DeepEqual(sc, want) {
		t.Errorf("org: %v", sc)
	}
	if txt := get(s, "GET", "/asn-example-net/prefixes.txt").Body.String(); txt != "198.18.0.0/22\n198.51.100.0/24\n203.0.113.0/24\n2001:db8::/32\n2001:db8:1::/48\n" {
		t.Errorf("prefixes.txt differs: %q", txt)
	}
	// A network with no prefixes: empty arrays, not an error.
	sc = mcpSC(t, s, "list_prefixes", `{"asn":64502}`)
	if sc["ipv4_total"] != 0.0 || !reflect.DeepEqual(sc["ipv4"], []any{}) || !reflect.DeepEqual(sc["ipv6"], []any{}) || sc["truncated"] != nil {
		t.Errorf("empty %v", sc)
	}
	// The cap.
	sc = mcpSC(t, s, "list_prefixes", `{"asn":"AS64503"}`)
	if sc["ipv4_total"] != 700.0 || len(sc["ipv4"].([]any)) != 500 || sc["truncated"] != true || sc["ipv4"].([]any)[0] != "100.64.0.0/24" || sc["ipv4"].([]any)[499] != "100.65.243.0/24" {
		t.Errorf("cap: total %v n %d truncated %v", sc["ipv4_total"], len(sc["ipv4"].([]any)), sc["truncated"])
	}
	old := mcpPrefixLimit
	mcpPrefixLimit = 1
	defer func() { mcpPrefixLimit = old }()
	sc = mcpSC(t, s, "list_prefixes", `{"organization":"example-net"}`)
	if sc["truncated"] != true || len(sc["ipv4"].([]any)) != 1 || len(sc["ipv6"].([]any)) != 1 || sc["ipv4_total"] != 3.0 || sc["ipv6_total"] != 2.0 {
		t.Errorf("small cap %v", sc)
	}
	// A family at exactly the limit is not truncated.
	if sc = mcpSC(t, s, "list_prefixes", `{"asn":64500}`); sc["truncated"] != true {
		t.Errorf("2 of 2 IPv4 with limit 1: %v", sc)
	}
	mcpPrefixLimit = 2
	if sc = mcpSC(t, s, "list_prefixes", `{"asn":64500}`); sc["truncated"] != nil {
		t.Errorf("at the limit: %v", sc)
	}
	// Errors.
	mcpIsError(t, mcpCallTool(t, s, "list_prefixes", `{"asn":64999}`), "AS64999 is not in the data.")
	mcpIsError(t, mcpCallTool(t, s, "list_prefixes", `{"organization":"nope-net"}`), "Organization nope-net is not in the data.")
	for _, bad := range []string{`{}`, `{"asn":64500,"organization":"example-net"}`, `{"asn":"abc"}`, `{"asn":0}`, `{"organization":"Example Net"}`, `{"organization":""}`, `{"organization":5}`, `{"asn":null}`, `{"x":1}`} {
		mcpIsError(t, mcpCallTool(t, s, "list_prefixes", bad), "Invalid arguments")
	}
	mcpIsError(t, mcpCallTool(t, fixtureServer(t), "list_prefixes", `{"asn":64500}`), "not loaded")
	mcpIsError(t, mcpCallTool(t, fixtureServer(t), "list_prefixes", `{"organization":"example-net"}`), "not loaded")
}

// A browser that opens the endpoint goes to the setup page; every other GET or
// HEAD keeps the 405 that tells MCP clients there is no SSE stream.
func TestMcpBrowserRedirect(t *testing.T) {
	s := mcpServer(t)
	const url = "https://mcp.openipdata.org/mcp"
	for _, c := range []struct {
		accept   string
		redirect bool
	}{
		{"text/html", true},
		{"text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8", true},
		{"Text/HTML; q=0.9", true},
		{"application/json, text/html", true},
		{"", false},
		{"*/*", false},
		{"text/*", false},
		{"application/json", false},
		{"text/event-stream", false},
		{"application/json, text/event-stream", false},
		{"text/html, text/event-stream", false},
		{"text/event-stream;q=0.5, text/html", false},
		{"text/htmlx", false},
	} {
		for _, m := range []string{"GET", "HEAD"} {
			var w *httptest.ResponseRecorder
			if c.accept == "" {
				w = get(s, m, url)
			} else {
				w = get(s, m, url, "Accept", c.accept)
			}
			h := w.Header()
			if c.redirect {
				if w.Code != 302 || h.Get("Location") != "https://openipdata.org/mcp" || h.Get("Cache-Control") != "no-store" || h.Get("Vary") != "Accept" || h.Get("Allow") != "" {
					t.Errorf("%s %q: %d %v", m, c.accept, w.Code, h)
				}
			} else if w.Code != 405 || h.Get("Allow") != "POST" || h.Get("Cache-Control") != "no-store" || h.Get("Location") != "" {
				t.Errorf("%s %q: %d %v", m, c.accept, w.Code, h)
			}
		}
	}
	// POST with a browser Accept still answers JSON-RPC; OPTIONS and DELETE are unchanged.
	w := mcpPost(s, `{"jsonrpc":"2.0","id":1,"method":"ping"}`, "Accept", "text/html")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"result"`) || w.Header().Get("Location") != "" {
		t.Errorf("POST: %d %s", w.Code, w.Body)
	}
	if w := get(s, "DELETE", url, "Accept", "text/html"); w.Code != 405 || w.Header().Get("Allow") != "POST" {
		t.Errorf("DELETE: %d %v", w.Code, w.Header())
	}
	if w := get(s, "OPTIONS", url, "Accept", "text/html"); w.Code != 204 {
		t.Errorf("OPTIONS: %d", w.Code)
	}
	// Never to the endpoint itself: a page URL equal to MCP_URL keeps the 405.
	s.mcpURL = s.canon(mcpPath)
	if w := get(s, "GET", url, "Accept", "text/html"); w.Code != 405 {
		t.Errorf("same URL: %d %v", w.Code, w.Header())
	}
}
