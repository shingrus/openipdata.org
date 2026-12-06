package main

// The outputSchema of every MCP tool: what structuredContent holds. The schemas
// are read from the Go types that build the answers (the json tags: a field
// without omitempty is always present and so required), so a schema cannot
// drift from its answer; TestMcpOutputSchemas checks both ways.

import "reflect"

// schemaOf is the JSON Schema of the JSON that v's type marshals to.
func schemaOf(v any) map[string]any { return schemaType(reflect.TypeOf(v)) }

func schemaType(t reflect.Type) map[string]any {
	switch t.Kind() {
	case reflect.Pointer:
		return schemaType(t.Elem())
	case reflect.String:
		return map[string]any{"type": "string"}
	case reflect.Bool:
		return map[string]any{"type": "boolean"}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return map[string]any{"type": "integer"}
	case reflect.Float32, reflect.Float64:
		return map[string]any{"type": "number"}
	case reflect.Slice:
		return map[string]any{"type": "array", "items": schemaType(t.Elem())}
	case reflect.Map: // counts by name
		return map[string]any{"type": "object", "additionalProperties": schemaType(t.Elem())}
	case reflect.Struct:
		props, req := map[string]any{}, []string{}
		for i := 0; i < t.NumField(); i++ {
			name, opts, _ := cutTag(t.Field(i).Tag.Get("json"))
			props[name] = schemaType(t.Field(i).Type)
			if opts != "omitempty" {
				req = append(req, name)
			}
		}
		sch := map[string]any{"type": "object", "properties": props}
		if len(req) > 0 {
			sch["required"] = req
		}
		return sch
	}
	panic("mcp output schema: unsupported type " + t.String()) // a new field type: teach this function
}

func cutTag(tag string) (name, opts string, ok bool) {
	for i := 0; i < len(tag); i++ {
		if tag[i] == ',' {
			return tag[:i], tag[i+1:], true
		}
	}
	return tag, "", false
}

// mcpOutputSchemas is the outputSchema by tool name. The entries of lookup_ip
// are an address answer (ipJSON, as /json gives) or an error entry (errJSON).
var mcpOutputSchemas = map[string]map[string]any{
	"lookup_ip": {"type": "object", "required": []string{"results"}, "properties": map[string]any{
		"results": map[string]any{"type": "array", "items": map[string]any{"anyOf": []any{schemaOf(ipJSON{}), schemaOf(errJSON{})}}}}},
	"lookup_text":     schemaOf(mcpTextOut{}),
	"summarize_ips":   schemaOf(mcpSummary{}),
	"lookup_asn":      schemaOf(mcpASN{}),
	"list_prefixes":   schemaOf(mcpPrefixList{}),
	"search_networks": schemaOf(mcpSearchOut{}),
	"lookup_prefix":   schemaOf(mcpPrefixOut{}),
}
