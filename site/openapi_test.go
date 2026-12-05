package main

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
)

func openAPIDoc(t *testing.T, s *server) map[string]any {
	t.Helper()
	w := get(s, "GET", openAPIPath)
	if w.Code != 200 {
		t.Fatalf("status %d", w.Code)
	}
	var doc map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &doc); err != nil {
		t.Fatalf("not JSON: %v", err)
	}
	return doc
}

func TestOpenAPIDocument(t *testing.T) {
	s, _ := asnServer(t)
	s.origin = "https://example.test"
	doc := openAPIDoc(t, s)
	if doc["openapi"] != "3.1.0" {
		t.Errorf("openapi %v", doc["openapi"])
	}
	info := doc["info"].(map[string]any)
	if info["title"] != "openipdata.org IP geolocation API" || info["version"] != version || info["license"].(map[string]any)["url"] != cc0URL {
		t.Errorf("info %v", info)
	}
	if srv := doc["servers"].([]any); len(srv) != 1 || srv[0].(map[string]any)["url"] != "https://example.test" {
		t.Errorf("servers %v", srv)
	}
	paths := doc["paths"].(map[string]any)
	for _, p := range []string{"/json", "/json/{ips}", "/api/as{asn}", "/as{asn}/prefixes.txt", "/asn-{slug}/prefixes.txt"} {
		if paths[p] == nil {
			t.Errorf("path %s missing", p)
		}
	}
	if len(paths) != 5 {
		t.Errorf("%d paths", len(paths))
	}
	if _, ok := paths["/json"].(map[string]any)["post"]; !ok {
		t.Error("POST /json missing")
	}
	// Every $ref points at a schema that is there.
	schemas := doc["components"].(map[string]any)["schemas"].(map[string]any)
	raw := get(s, "GET", openAPIPath).Body.String()
	for _, part := range strings.Split(raw, `"$ref":"#/components/schemas/`)[1:] {
		name := part[:strings.IndexByte(part, '"')]
		if schemas[name] == nil {
			t.Errorf("schema %s is not defined", name)
		}
	}
	// IPInfo has exactly the fields of the answer; only ip is required.
	ii := schemas["IPInfo"].(map[string]any)
	props := ii["properties"].(map[string]any)
	if len(props) != len(ipJSONFields) {
		t.Errorf("%d properties for %d fields", len(props), len(ipJSONFields))
	}
	for _, f := range ipJSONFields {
		p, ok := props[f].(map[string]any)
		if !ok {
			t.Errorf("property %s missing", f)
			continue
		}
		if p["description"] == "" || p["type"] == nil {
			t.Errorf("property %s: %v", f, p)
		}
	}
	if req := ii["required"].([]any); len(req) != 1 || req[0] != "ip" {
		t.Errorf("required %v", req)
	}
	if props["risk_level"].(map[string]any)["enum"] == nil {
		t.Error("risk_level has no enum")
	}
	// The order of the properties is the order of the struct.
	i := -1
	for _, f := range ipJSONFields {
		j := strings.Index(raw, `"`+f+`":{"type"`)
		if j < i {
			t.Errorf("property %s out of order", f)
		}
		i = j
	}
	for _, name := range []string{"IPError", "Error", "Network"} {
		if schemas[name] == nil {
			t.Errorf("schema %s missing", name)
		}
	}
}

// TestOpenAPIDocsCoverFields: every ipJSON field has a description and every
// description belongs to a field.
func TestOpenAPIDocsCoverFields(t *testing.T) {
	for _, f := range ipJSONFields {
		if strings.TrimSpace(ipJSONDocs[f]) == "" {
			t.Errorf("field %s has no description in ipJSONDocs", f)
		}
	}
	for k := range ipJSONDocs {
		if !slices.Contains(ipJSONFields, k) {
			t.Errorf("ipJSONDocs has %q, which is not a field", k)
		}
	}
}

func TestOpenAPIServing(t *testing.T) {
	s, _ := asnServer(t)
	w := get(s, "GET", openAPIPath)
	h := w.Header()
	if w.Code != 200 || h.Get("Content-Type") != "application/json" || h.Get("Cache-Control") != seoCache || h.Get("Access-Control-Allow-Origin") != "*" || h.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("headers %d %v", w.Code, h)
	}
	if strings.Contains(h.Get("Cache-Control"), "s-maxage") {
		t.Error("the edge cache is not for the spec")
	}
	hd := get(s, http.MethodHead, openAPIPath)
	if hd.Code != 200 || hd.Body.Len() != 0 || hd.Header().Get("Content-Length") != h.Get("Content-Length") {
		t.Errorf("HEAD %d, %d bytes, length %q", hd.Code, hd.Body.Len(), hd.Header().Get("Content-Length"))
	}
	// llms.txt links it.
	if l := get(s, "GET", "/llms.txt").Body.String(); !strings.Contains(l, "OpenAPI: "+s.origin+openAPIPath+"\n") {
		t.Error("llms.txt does not link the spec")
	}
	// Not a trap path.
	if k := hpKind(openAPIPath); k >= 0 {
		t.Errorf("trap kind %d", k)
	}
}
