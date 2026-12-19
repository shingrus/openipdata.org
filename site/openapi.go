package main

// GET /openapi.json: the OpenAPI 3.1 description of the JSON API (/json, /api/as<n>
// and the prefix lists), built once for the origin with the other generated text
// files (llms.txt, robots.txt). The IPInfo properties are read from the ipJSON
// struct, so the spec cannot drift from the answer; TestOpenAPIDocsCoverFields
// fails when a field has no description here.

import (
	"bytes"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
)

const openAPIPath = "/openapi.json"

// oKV is one member of an ordered JSON object.
type oKV struct {
	K string
	V any
}

// oMap is a JSON object that keeps the order of its members.
type oMap []oKV

func (m oMap) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, e := range m {
		if i > 0 {
			b.WriteByte(',')
		}
		k, err := json.Marshal(e.K)
		if err != nil {
			return nil, err
		}
		v, err := json.Marshal(e.V)
		if err != nil {
			return nil, err
		}
		b.Write(k)
		b.WriteByte(':')
		b.Write(v)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

// ipJSONDocs describes every field of ipJSON by its JSON name.
var ipJSONDocs = map[string]string{
	"ip":                 "The address, in its canonical spelling.",
	"continent_code":     "Two-letter continent code.",
	"continent_name":     "Continent name.",
	"country_code":       "ISO 3166-1 alpha-2 country code.",
	"country_name":       "Country name.",
	"in_eu":              "Whether the country is in the European Union. Present only with a country.",
	"city_name":          "City name.",
	"city_source":        "Where the city came from (the data layer). Present only with a city.",
	"latitude":           "Latitude of the city. Present only for a placed city.",
	"longitude":          "Longitude of the city.",
	"timezone":           "IANA time zone of the city.",
	"asn":                "Autonomous system number of the network announcing the address.",
	"as_name":            "Network handle (else the name in the database).",
	"org":                "Organization that holds the network.",
	"prefix":             "Longest announced prefix that contains the address.",
	"connection":         "Kind of line: residential, mobile, isp, business, education, government, gateway (a company security gateway shared by many office users) or hosting. Information only, not in the score.",
	"anycast":            "True when the hosting pings measured the /24 as anycast. Absent means not known, not no.",
	"cloud_provider":     "Cloud that publishes the address range (aws, google, azure, ...). Information only.",
	"cloud_region":       "Region of the cloud range, when known.",
	"known_bot":          "Slug of a verified crawler or fetcher that owns the address (googlebot, gptbot, ...). Not a risk.",
	"known_bot_kind":     "crawler, or user when a person triggered the fetch.",
	"scanner":            "Slug of a known internet-wide scanner (censys, shodan, shadowserver, ...). A low risk reason (weight 15); the address is then not scored as attacker, hosting or unannounced.",
	"hosting":            "A hosting or cloud network. A network whose PeeringDB type is Cable/DSL/ISP, or that has many users, is not hosting.",
	"unannounced":        "No network announces the address in BGP.",
	"abuse":              "The address probed known trap paths on our sites.",
	"abuse_hits":         "Number of trap hits.",
	"abuse_last_seen":    "Date (YYYY-MM-DD) of the last trap hit.",
	"tor":                "A running Tor relay.",
	"tor_exit":           "A Tor exit.",
	"relay":              "Apple iCloud Private Relay egress.",
	"vpn":                "In a public VPN address list (seen in the last 30 days).",
	"vpn_provider":       "Slug of the VPN provider (mullvad, nordvpn, ...), only when known.",
	"botnet":             "A botnet command-and-control server seen recently.",
	"botnet_family":      "Malware family of the botnet, when known.",
	"attacker":           "Named by 3 or more public blocklists in the last 7 days.",
	"attacker_lists":     "How many blocklists name it.",
	"spam":               "Reported for forum or blog spam in the last 30 days. An IPv6 address is matched by its /64.",
	"spam_reports":       "How many spam reports.",
	"spam_last_seen":     "Date (YYYY-MM-DD) of the last spam report.",
	"proxy":              "True when the address is on a public list of working open proxies.",
	"network_flagged":    "Addresses of the /24 with a botnet, attacker or abuse flag. Present only for 5 or more. Information only, not in the score.",
	"risk_score":         "0 (nothing known against the address) to 100.",
	"risk_level":         "none (score 0), low (below 40), medium (40 to 69), high (70 and up), or unknown when the risk data is not available (no score and no other risk key).",
	"risk_reasons":       "The reasons behind the score, heaviest first.",
	"risk_unknown_flags": "With a known risk: the flags the risk data could not check (unknown, not no).",
}

// jsonSchemaOf is the schema type of a Go field type of ipJSON.
func jsonSchemaOf(t reflect.Type) oMap {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch t.Kind() {
	case reflect.Bool:
		return oMap{{"type", "boolean"}}
	case reflect.Float32, reflect.Float64:
		return oMap{{"type", "number"}}
	case reflect.Int, reflect.Int32, reflect.Int64, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return oMap{{"type", "integer"}}
	case reflect.Slice:
		return oMap{{"type", "array"}, {"items", jsonSchemaOf(t.Elem())}}
	}
	return oMap{{"type", "string"}}
}

// ipInfoSchema is the IPInfo schema: every ipJSON field, in struct order.
func ipInfoSchema() oMap {
	t := reflect.TypeOf(ipJSON{})
	props := oMap{}
	for i := 0; i < t.NumField(); i++ {
		name := strings.Split(t.Field(i).Tag.Get("json"), ",")[0]
		sc := jsonSchemaOf(t.Field(i).Type)
		sc = append(sc, oKV{"description", ipJSONDocs[name]})
		switch name {
		case "risk_level":
			sc = append(sc, oKV{"enum", []string{"none", "low", "medium", "high", "unknown"}})
		case "risk_score":
			sc = append(sc, oKV{"minimum", 0}, oKV{"maximum", 100})
		case "latitude":
			sc = append(sc, oKV{"minimum", -90}, oKV{"maximum", 90})
		case "longitude":
			sc = append(sc, oKV{"minimum", -180}, oKV{"maximum", 180})
		}
		props = append(props, oKV{name, sc})
	}
	return oMap{{"type", "object"}, {"description", "One address. A field is absent when unknown."}, {"required", []string{"ip"}}, {"additionalProperties", false}, {"properties", props}}
}

func schemaRef(name string) oMap { return oMap{{"$ref", "#/components/schemas/" + name}} }

func jsonResp(desc string, schema any) oMap {
	return oMap{{"description", desc}, {"content", oMap{{"application/json", oMap{{"schema", schema}}}}}}
}

func textResp(desc string) oMap {
	return oMap{{"description", desc}, {"content", oMap{{"text/plain", oMap{{"schema", oMap{{"type", "string"}}}}}}}}
}

// openAPIText is the OpenAPI document for the origin.
func openAPIText(origin string) []byte {
	entry := oMap{{"oneOf", []any{schemaRef("IPInfo"), schemaRef("IPError")}}}
	list := func(desc string) oMap {
		return jsonResp(desc, oMap{{"type", "array"}, {"items", entry}})
	}
	errResp := func(desc string) oMap { return jsonResp(desc, schemaRef("IPError")) }
	asnParam := oMap{{"name", "asn"}, {"in", "path"}, {"required", true}, {"description", "AS number, without leading zeros."},
		{"schema", oMap{{"type", "integer"}, {"minimum", 1}, {"maximum", maxASN}}}}
	retry := oMap{{"Retry-After", oMap{{"description", "Seconds to wait."}, {"schema", oMap{{"type", "integer"}}}}}}
	notLoaded := func(content oMap) oMap {
		return append(oMap{{"headers", retry}}, content...)
	}
	asnJSONErr := jsonResp("No such network.", schemaRef("Error"))
	asnJSONDown := jsonResp("The network data is not loaded.", schemaRef("Error"))
	doc := oMap{
		{"openapi", "3.1.0"},
		{"info", oMap{
			{"title", "openipdata.org IP geolocation API"},
			{"version", version},
			{"description", "Free IP geolocation, ASN and IP risk data. Public domain (CC0), no API key."},
			{"license", oMap{{"name", "CC0-1.0"}, {"url", cc0URL}}},
		}},
		{"servers", []any{oMap{{"url", origin}}}},
		{"paths", oMap{
			{"/json", oMap{
				{"get", oMap{
					{"operationId", "getOwnIP"},
					{"summary", "The address of the caller"},
					{"responses", oMap{
						{"200", jsonResp("The caller's address.", schemaRef("IPInfo"))},
						{"400", errResp("Not a public address.")},
						{"503", errResp("The address is unknown.")},
					}},
				}},
				{"post", oMap{
					{"operationId", "lookupMany"},
					{"summary", "Up to 1000 addresses"},
					{"requestBody", oMap{{"required", true}, {"content", oMap{
						{"application/json", oMap{{"schema", oMap{{"type", "array"}, {"items", oMap{{"type", "string"}}}, {"maxItems", jsonPostMax}}}}},
						{"text/plain", oMap{{"schema", oMap{{"type", "string"}, {"description", "Addresses separated by white space or commas."}}}}},
					}}}},
					{"responses", oMap{
						{"200", list("One entry per address, in order.")},
						{"400", errResp("Bad JSON, no addresses, or more than 1000.")},
						{"413", errResp("Body larger than 64 KiB.")},
					}},
				}},
			}},
			{"/json/{ips}", oMap{{"get", oMap{
				{"operationId", "lookup"},
				{"summary", "One address, or up to 100 separated by commas"},
				{"parameters", []any{oMap{{"name", "ips"}, {"in", "path"}, {"required", true},
					{"description", "An IPv4 or IPv6 address, or up to 100 of them separated by commas."}, {"schema", oMap{{"type", "string"}}}}}},
				{"responses", oMap{
					{"200", jsonResp("One address gives an IPInfo object; a comma-separated list gives an array with one IPInfo or IPError per item, in order.",
						oMap{{"oneOf", []any{schemaRef("IPInfo"), oMap{{"type", "array"}, {"items", entry}}}}})},
					{"301", oMap{{"description", "Not the canonical spelling of the address: redirects to it."}}},
					{"400", errResp("Not an IP address, not a public address, or more than 100 addresses.")},
				}},
			}}}},
			{"/api/as{asn}", oMap{{"get", oMap{
				{"operationId", "getNetwork"},
				{"summary", "One network by AS number, with all its prefixes"},
				{"parameters", []any{asnParam}},
				{"responses", oMap{
					{"200", jsonResp("The network.", schemaRef("Network"))},
					{"404", asnJSONErr},
					{"503", notLoaded(asnJSONDown)},
				}},
			}}}},
			{"/as{asn}/prefixes.txt", oMap{{"get", oMap{
				{"operationId", "getNetworkPrefixes"},
				{"summary", "The prefixes of one network, one per line (IPv4 then IPv6)"},
				{"parameters", []any{asnParam}},
				{"responses", oMap{
					{"200", textResp("One prefix per line.")},
					{"404", textResp("No such network.")},
					{"503", notLoaded(textResp("The network data is not loaded."))},
				}},
			}}}},
			{"/asn-{slug}/prefixes.txt", oMap{{"get", oMap{
				{"operationId", "getOrganizationPrefixes"},
				{"summary", "The prefixes of all networks of one organization, one per line (IPv4 then IPv6)"},
				{"parameters", []any{oMap{{"name", "slug"}, {"in", "path"}, {"required", true}, {"description", "Organization slug."},
					{"schema", oMap{{"type", "string"}, {"pattern", "^[a-z0-9-]+$"}, {"maxLength", 255}}}}}},
				{"responses", oMap{
					{"200", textResp("One prefix per line.")},
					{"404", textResp("No such organization.")},
					{"503", notLoaded(textResp("The network data is not loaded."))},
				}},
			}}}},
		}},
		{"components", oMap{{"schemas", oMap{
			{"IPInfo", ipInfoSchema()},
			{"IPError", oMap{{"type", "object"}, {"description", "An address that cannot be looked up."}, {"required", []string{"error"}}, {"additionalProperties", false}, {"properties", oMap{
				{"ip", oMap{{"type", "string"}, {"description", "The address, when it parsed."}}},
				{"input", oMap{{"type", "string"}, {"description", "The input, when it did not parse (cut to 64 bytes)."}}},
				{"error", oMap{{"type", "string"}}},
			}}}},
			{"Error", oMap{{"type", "object"}, {"required", []string{"error"}}, {"properties", oMap{{"error", oMap{{"type", "string"}}}}}}},
			{"Network", oMap{{"type", "object"}, {"required", []string{"asn", "data"}}, {"properties", oMap{
				{"asn", oMap{{"type", "integer"}}},
				{"domain", oMap{{"type", "string"}, {"description", "The network's domain. Absent when unknown."}}},
				{"data", oMap{{"type", []string{"object", "null"}}, {"description", "The network record as stored."}, {"properties", oMap{
					{"metadata", oMap{{"type", "object"}, {"additionalProperties", true}, {"properties", oMap{
						{"handle", oMap{{"type", "string"}}},
						{"category", oMap{{"type", "string"}}},
						{"country", oMap{{"type", "string"}}},
						{"countryCode", oMap{{"type", "string"}}},
					}}}},
					{"prefixes", oMap{{"type", "object"}, {"properties", oMap{
						{"ipv4", oMap{{"type", "array"}, {"items", oMap{{"type", "string"}}}}},
						{"ipv6", oMap{{"type", "array"}, {"items", oMap{{"type", "string"}}}}},
					}}}},
				}}}},
			}}}},
		}}}},
	}
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	if e.Encode(doc) != nil {
		return []byte("{}\n")
	}
	return b.Bytes()
}

// serveOpenAPI answers /openapi.json like /llms.txt (an hour, never the edge cache).
func (s *server) serveOpenAPI(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Cache-Control", seoCache)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Access-Control-Allow-Origin", "*")
	writeBody(w, r, http.StatusOK, "application/json", s.static().openapi)
}
