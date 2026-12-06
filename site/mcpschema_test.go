package main

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// checkSchema validates v (decoded JSON) against the small subset of JSON Schema
// the outputSchemas use: type, required, properties, items, additionalProperties
// (as a schema), anyOf. A property the schema does not list is an error unless
// the schema describes a map (additionalProperties), so the schema stays complete.
func checkSchema(path string, sch map[string]any, v any) []string {
	if alts, ok := sch["anyOf"].([]any); ok {
		var all []string
		for _, a := range alts {
			errs := checkSchema(path, a.(map[string]any), v)
			if len(errs) == 0 {
				return nil
			}
			all = append(all, errs...)
		}
		return []string{path + ": matches no anyOf branch: " + strings.Join(all, "; ")}
	}
	var errs []string
	switch sch["type"] {
	case "object":
		m, ok := v.(map[string]any)
		if !ok {
			return []string{fmt.Sprintf("%s: want object, got %T", path, v)}
		}
		props, _ := sch["properties"].(map[string]any)
		extra, _ := sch["additionalProperties"].(map[string]any)
		for k, x := range m {
			switch {
			case props[k] != nil:
				errs = append(errs, checkSchema(path+"."+k, props[k].(map[string]any), x)...)
			case extra != nil:
				errs = append(errs, checkSchema(path+"."+k, extra, x)...)
			default:
				errs = append(errs, path+"."+k+": not in the schema")
			}
		}
		for _, r := range schemaStrings(sch["required"]) {
			if _, ok := m[r]; !ok {
				errs = append(errs, path+"."+r+": required, missing")
			}
		}
	case "array":
		a, ok := v.([]any)
		if !ok {
			return []string{fmt.Sprintf("%s: want array, got %T", path, v)}
		}
		for i, x := range a {
			errs = append(errs, checkSchema(fmt.Sprintf("%s[%d]", path, i), sch["items"].(map[string]any), x)...)
		}
	case "string":
		if _, ok := v.(string); !ok {
			errs = append(errs, fmt.Sprintf("%s: want string, got %T", path, v))
		}
	case "boolean":
		if _, ok := v.(bool); !ok {
			errs = append(errs, fmt.Sprintf("%s: want boolean, got %T", path, v))
		}
	case "number":
		if _, ok := v.(float64); !ok {
			errs = append(errs, fmt.Sprintf("%s: want number, got %T", path, v))
		}
	case "integer":
		if f, ok := v.(float64); !ok || f != float64(int64(f)) {
			errs = append(errs, fmt.Sprintf("%s: want integer, got %v", path, v))
		}
	default:
		errs = append(errs, fmt.Sprintf("%s: validator does not know type %v", path, sch["type"]))
	}
	return errs
}

func schemaStrings(v any) []string {
	switch x := v.(type) {
	case []string:
		return x
	case []any:
		var out []string
		for _, s := range x {
			out = append(out, s.(string))
		}
		return out
	}
	return nil
}

// schemaOfTool is the outputSchema from the real tools/list answer.
func schemaOfTool(t *testing.T, s *server, name string) map[string]any {
	t.Helper()
	res := mcpJSON(t, mcpPost(s, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))["result"].(map[string]any)
	for _, x := range res["tools"].([]any) {
		if tl := x.(map[string]any); tl["name"] == name {
			sch, _ := tl["outputSchema"].(map[string]any)
			if sch == nil || sch["type"] != "object" {
				t.Fatalf("%s: no object outputSchema", name)
			}
			return sch
		}
	}
	t.Fatalf("no tool %s", name)
	return nil
}

func TestMcpOutputSchemas(t *testing.T) {
	risk := mcpRiskServer(t, "testdata/lookup-risk.mmdb")
	skipped := mcpRiskServer(t, "testdata/lookup-risk-skipped.mmdb")
	plain := mcpServer(t)
	orgs := netServer(t, orgRows())
	anycast, err := newServer("testdata/lookup-geo-anycast.mmdb", "testdata/lookup-asn.mmdb", "X-Real-IP") // 198.18.9.0/24 is anycast
	if err != nil {
		t.Fatal(err)
	}
	anycast.public = plain.public

	var sweep strings.Builder // many fixture addresses, to meet the optional fields
	for i := 0; i < 256; i++ {
		fmt.Fprintf(&sweep, "203.0.113.%d 198.51.100.%d 192.0.2.%d 198.18.0.%d 2001:db8::%x\n", i, i, i, i, i)
	}
	type call struct {
		srv  *server
		tool string
		args string
	}
	var calls []call
	jarg := func(k string, v any) string { b, _ := json.Marshal(map[string]any{k: v}); return string(b) }
	ips := []string{"203.0.113.9", "10.1.2.3", "not-an-ip", "2001:db8::5", "198.51.100.200", "192.0.2.1"}
	calls = append(calls, call{anycast, "lookup_ip", jarg("ips", []string{"198.18.9.7", "203.0.113.9"})}, call{anycast, "summarize_ips", jarg("ips", []string{"198.18.9.7"})})
	for _, s := range []*server{risk, skipped, plain} {
		calls = append(calls,
			call{s, "lookup_ip", jarg("ips", ips)},
			call{s, "lookup_text", jarg("text", "a 203.0.113.9 b 10.1.2.3 c 999.1.1.1 d 2001:db8::5")},
			call{s, "lookup_text", jarg("text", "nothing here")},
			call{s, "summarize_ips", jarg("ips", ips)},
			call{s, "summarize_ips", jarg("text", sweep.String())},
		)
	}
	lines := strings.Split(strings.TrimSpace(sweep.String()), "\n")
	for i := 0; i < len(lines); i += 20 { // lookup_text takes at most 100 addresses (5 per line)
		part := strings.Join(lines[i:min(i+20, len(lines))], "\n")
		calls = append(calls, call{risk, "lookup_text", jarg("text", part)}, call{skipped, "lookup_text", jarg("text", part)},
			call{risk, "lookup_ip", jarg("ips", strings.Fields(part)[:min(100, len(strings.Fields(part)))])})
	}
	calls = append(calls,
		call{plain, "lookup_asn", `{"asn":"AS64500"}`},
		call{orgs, "lookup_asn", `{"asn":64502}`},
		call{orgs, "list_prefixes", `{"asn":64500}`},
		call{orgs, "list_prefixes", `{"asn":64502}`},
		call{orgs, "list_prefixes", `{"asn":"AS64503"}`},
		call{orgs, "list_prefixes", `{"organization":"example-net"}`},
		call{plain, "search_networks", `{"query":"example"}`},
		call{plain, "search_networks", `{"query":"zzzzqq"}`},
		call{plain, "lookup_prefix", `{"prefix":"203.0.113.0/24"}`},
		call{plain, "lookup_prefix", `{"prefix":"203.0.114.0/24"}`},
		call{plain, "lookup_prefix", `{"prefix":"198.20.0.0/23"}`},
		call{plain, "lookup_prefix", `{"prefix":"198.18.0.0/24"}`},
		call{plain, "lookup_prefix", `{"prefix":"2001:db8::/32"}`},
	)
	seen := map[string]bool{} // the keys of the address entries the calls produced
	var results int
	for _, c := range calls {
		sch := schemaOfTool(t, c.srv, c.tool)
		res := mcpCallTool(t, c.srv, c.tool, c.args)
		sc, _ := res["structuredContent"].(map[string]any)
		if res["isError"] != nil || sc == nil {
			t.Errorf("%s %.60s: %v", c.tool, c.args, res)
			continue
		}
		if errs := checkSchema("$", sch, sc); len(errs) > 0 {
			t.Errorf("%s %.60s:\n  %s", c.tool, c.args, strings.Join(errs[:min(len(errs), 8)], "\n  "))
		}
		if c.tool == "lookup_ip" || c.tool == "lookup_text" {
			for _, e := range sc["results"].([]any) {
				results++
				for k := range e.(map[string]any) {
					seen[k] = true
				}
			}
		}
	}
	// The sweep must have met most of the optional fields, or the check above proves little.
	var missing []string
	for _, f := range ipJSONFields {
		if !seen[f] {
			missing = append(missing, f)
		}
	}
	slices.Sort(missing)
	t.Logf("%d address entries; fields never produced by the fixtures (%d of %d): %v", results, len(missing), len(ipJSONFields), missing)
	if len(missing) > len(ipJSONFields)/2 {
		t.Errorf("the fixtures produce too few fields: %v", missing)
	}
	// An error entry matches the error branch only through its own keys.
	if errs := checkSchema("$", schemaOfTool(t, plain, "lookup_ip"), map[string]any{"results": []any{map[string]any{"ip": "10.1.2.3", "error": "x"}, map[string]any{"input": "x", "error": "y"}}}); len(errs) > 0 {
		t.Errorf("error entries: %v", errs)
	}
	// The validator itself: a missing required field, a wrong type and an unlisted key fail.
	sch := schemaOfTool(t, plain, "search_networks")
	for _, bad := range []string{`{"total":1}`, `{"total":"1","organizations":[]}`, `{"total":1,"organizations":[],"x":1}`, `{"total":1,"organizations":[{"name":"a"}]}`} {
		var v any
		json.Unmarshal([]byte(bad), &v)
		if len(checkSchema("$", sch, v)) == 0 {
			t.Errorf("validator accepted %s", bad)
		}
	}
}

// TestMcpOutputSchemaTools: every tool has an outputSchema, an object schema, listed in tools/list.
func TestMcpOutputSchemaTools(t *testing.T) {
	for _, tl := range mcpTools {
		sch, _ := tl["outputSchema"].(map[string]any)
		if sch == nil || sch["type"] != "object" || sch["properties"] == nil {
			t.Errorf("%v: outputSchema %v", tl["name"], sch)
		}
	}
	if len(mcpOutputSchemas) != len(mcpTools) {
		t.Errorf("%d schemas for %d tools", len(mcpOutputSchemas), len(mcpTools))
	}
}
