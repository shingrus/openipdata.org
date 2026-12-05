package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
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
			names = append(names, tl["name"].(string))
			sch := tl["inputSchema"].(map[string]any)
			an := tl["annotations"].(map[string]any)
			if sch["type"] != "object" || sch["additionalProperties"] != false || len(sch["required"].([]any)) != 1 || tl["title"] == "" || tl["description"] == "" ||
				an["readOnlyHint"] != true || an["destructiveHint"] != false || an["idempotentHint"] != true || an["openWorldHint"] != false {
				t.Errorf("tool %v", tl)
			}
		}
		if !reflect.DeepEqual(names, []string{"lookup_ip", "lookup_asn", "search_networks", "lookup_prefix"}) {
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
		`&#34;mcpServers&#34;: {`, `Add custom connector`,
		`<td class="f">lookup_ip</td>`, `<td class="f">lookup_asn</td>`, `<td class="f">search_networks</td>`, `<td class="f">lookup_prefix</td>`,
		`href="/download"`, `href="/llms.txt"`, `<a href="/mcp">MCP</a>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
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
	if b := get(s, "GET", "/llms.txt").Body.String(); !strings.Contains(b, "## MCP server\n\nhttps://mcp.openipdata.org/mcp (Streamable HTTP, no key; setup: https://openipdata.org/mcp)") {
		t.Errorf("llms.txt: %q", b)
	}
	if b := get(s, "GET", "/sitemap.xml").Body.String(); !strings.Contains(b, "<loc>https://openipdata.org/mcp</loc>") {
		t.Errorf("sitemap: %q", b)
	}
}
