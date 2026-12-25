package main

// The MCP server: POST /mcp, a public, read-only, stateless Streamable HTTP
// endpoint with seven tools over the same data as the JSON API and the pages.
// It speaks the legacy protocol (2025-03-26 to 2025-11-25) and the 2026-07-28
// revision on the one URL; a request is modern when it names that version.
// No sessions, no SSE, no visitor data (no tool uses the caller's address),
// and nothing from a request is logged.

import (
	"bytes"
	"cmp"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	mcpBodyMax    = 64 << 10
	mcpModern     = "2026-07-28"
	mcpMetaKey    = "io.modelcontextprotocol/protocolVersion"
	mcpInfoKey    = "io.modelcontextprotocol/serverInfo"
	mcpSearchMax  = 20
	mcpInsideMax  = 20
	mcpPlacesMax  = 10
	mcpCoverMax   = 5
	mcpAnnouncedN = 5
	mcpTextMax    = 60000 // most characters of the text argument
	mcpTextIPs    = 100   // most addresses lookup_text looks up
	mcpSummaryIPs = bulkMax
	mcpSummaryTop = 20
)

// mcpPrefixLimit is the most prefixes per family list_prefixes returns (a variable for the tests).
var mcpPrefixLimit = 500

var (
	mcpLegacy    = []string{"2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05"}
	mcpSupported = []string{mcpModern, "2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05"}
)

const mcpInstructions = "openipdata.org is a free (CC0) IP geolocation, ASN and IP risk database, rebuilt twice a day (risk data hourly). " +
	"Tools: lookup_ip (country, city, network and risk of up to 100 addresses), lookup_text (the addresses in pasted text), " +
	"summarize_ips (counts by country, network and risk for up to 1000 addresses), lookup_asn (one network by AS number), " +
	"list_prefixes (announced prefixes of a network or organization), search_networks (organizations by name) and lookup_prefix (who announces a prefix and where it is). " +
	"A value that is unknown is absent, never guessed. " +
	"risk_level unknown means the risk data was unavailable, not clean."

type rpcReq struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
	Result  json.RawMessage `json:"result"`
	Error   json.RawMessage `json:"error"`
}

type rpcParams struct {
	Meta            map[string]any  `json:"_meta"`
	ProtocolVersion string          `json:"protocolVersion"`
	Name            string          `json:"name"`
	Arguments       json.RawMessage `json:"arguments"`
}

type rpcErr struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type rpcResp struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcErr         `json:"error,omitempty"`
}

func mcpEncode(v any) []byte {
	var buf bytes.Buffer
	e := json.NewEncoder(&buf)
	e.SetEscapeHTML(false)
	if e.Encode(v) != nil {
		return []byte(`{"jsonrpc":"2.0","id":null,"error":{"code":-32603,"message":"internal error"}}`)
	}
	return bytes.TrimRight(buf.Bytes(), "\n")
}

func mcpWrite(w http.ResponseWriter, code int, id json.RawMessage, result any, e *rpcErr) {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	b := mcpEncode(rpcResp{JSONRPC: "2.0", ID: id, Result: result, Error: e})
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Content-Length", strconv.Itoa(len(b)))
	w.WriteHeader(code)
	w.Write(b)
}

func mcpFail(w http.ResponseWriter, httpCode int, id json.RawMessage, code int, msg string, data any) {
	mcpWrite(w, httpCode, id, nil, &rpcErr{Code: code, Message: msg, Data: data})
}

func (s *server) mcpInfo() map[string]any {
	// The icons are served by the MCP host itself (same origin as the server).
	icon := strings.TrimSuffix(s.mcpURL, s.mcpEP)
	return map[string]any{"name": "openipdata", "title": "openipdata.org", "version": version, "websiteUrl": s.origin,
		"icons": []map[string]any{
			{"src": icon + "/favicon-192.png", "mimeType": "image/png", "sizes": []string{"192x192"}},
			{"src": icon + "/favicon.svg", "mimeType": "image/svg+xml", "sizes": []string{"any"}},
		}}
}

// mcpPreflight answers the CORS preflight of the endpoint (also from /mcp on
// the main host, so a browser client that follows the redirect can).
func mcpPreflight(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Access-Control-Allow-Origin", "*")
	h.Set("Access-Control-Allow-Methods", "POST, OPTIONS")
	h.Set("Access-Control-Allow-Headers", "Content-Type, Accept, MCP-Protocol-Version, Mcp-Method, Mcp-Name, Mcp-Session-Id")
	h.Set("Access-Control-Max-Age", "86400")
	w.WriteHeader(http.StatusNoContent)
}

// acceptsPageOnly reports whether an Accept header lists text/html and does not
// list text/event-stream: a browser, not an MCP client (which gets the 405 that
// tells it there is no SSE stream).
func acceptsPageOnly(accept string) bool {
	html, sse := false, false
	for _, part := range strings.Split(accept, ",") {
		mt, _, _ := strings.Cut(part, ";")
		switch strings.ToLower(strings.TrimSpace(mt)) {
		case "text/html":
			html = true
		case "text/event-stream":
			sse = true
		}
	}
	return html && !sse
}

// serveMCP answers the endpoint. A browser that opens it (GET or HEAD whose
// Accept lists text/html and not text/event-stream) goes to the setup page.
func (s *server) serveMCP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Access-Control-Allow-Origin", "*")
	h.Set("X-Content-Type-Options", "nosniff")
	switch r.Method {
	case http.MethodOptions:
		mcpPreflight(w)
		return
	case http.MethodPost:
	default:
		if (r.Method == http.MethodGet || r.Method == http.MethodHead) && acceptsPageOnly(r.Header.Get("Accept")) {
			if to := s.canon(mcpPath); s.origin != "" && to != s.mcpURL { // never to the endpoint itself
				h.Set("Vary", "Accept")
				h.Set("Location", to)
				w.WriteHeader(http.StatusFound)
				return
			}
		}
		h.Set("Allow", "POST")
		plain(w, http.StatusMethodNotAllowed, "method not allowed\n")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(serverWriter(w), r.Body, mcpBodyMax))
	if err != nil {
		var mb *http.MaxBytesError
		if errors.As(err, &mb) {
			mcpFail(w, http.StatusRequestEntityTooLarge, nil, -32600, "Request body too large (64 KB at most)", nil)
		} else {
			mcpFail(w, http.StatusBadRequest, nil, -32700, "Parse error", nil)
		}
		return
	}
	body = bytes.TrimSpace(body)
	if len(body) > 0 && body[0] == '[' {
		mcpFail(w, http.StatusBadRequest, nil, -32600, "Batch requests are not supported", nil)
		return
	}
	var req rpcReq
	if !json.Valid(body) {
		mcpFail(w, http.StatusBadRequest, nil, -32700, "Parse error", nil)
		return
	}
	if body[0] != '{' || json.Unmarshal(body, &req) != nil { // valid JSON, but not a request object (e.g. a method that is not a string)
		mcpFail(w, http.StatusBadRequest, nil, -32600, "Invalid Request", nil)
		return
	}
	if req.JSONRPC != "2.0" {
		mcpFail(w, http.StatusBadRequest, nil, -32600, "Invalid Request", nil)
		return
	}
	if req.Method == "" {
		if len(req.Result) > 0 || len(req.Error) > 0 { // a response from the client
			w.WriteHeader(http.StatusAccepted)
			return
		}
		mcpFail(w, http.StatusBadRequest, req.ID, -32600, "Invalid Request", nil)
		return
	}
	if len(req.ID) == 0 { // a notification
		w.WriteHeader(http.StatusAccepted)
		return
	}
	var p rpcParams
	if len(req.Params) > 0 && string(req.Params) != "null" {
		if json.Unmarshal(req.Params, &p) != nil {
			mcpFail(w, http.StatusOK, req.ID, -32602, "Invalid params", nil)
			return
		}
	}
	hdr := r.Header.Get("MCP-Protocol-Version")
	metaV, _ := p.Meta[mcpMetaKey].(string)
	modern := metaV != "" || hdr == mcpModern
	if modern {
		if metaV != "" && metaV != mcpModern {
			mcpFail(w, http.StatusBadRequest, req.ID, -32022, "Unsupported protocol version", map[string]any{"supported": mcpSupported, "requested": clip(metaV, 64)})
			return
		}
		if hdr != "" && metaV != "" && hdr != metaV { // the header must name the version of the body
			mcpFail(w, http.StatusBadRequest, req.ID, -32020, "Header mismatch", nil)
			return
		}
		if m := r.Header.Get("Mcp-Method"); m != "" && m != req.Method {
			mcpFail(w, http.StatusBadRequest, req.ID, -32020, "Header mismatch", nil)
			return
		}
		if n := r.Header.Get("Mcp-Name"); n != "" && req.Method == "tools/call" && n != p.Name {
			mcpFail(w, http.StatusBadRequest, req.ID, -32020, "Header mismatch", nil)
			return
		}
	} else if hdr != "" && !slices.Contains(mcpLegacy, hdr) {
		mcpFail(w, http.StatusBadRequest, req.ID, -32600, "Unsupported protocol version", map[string]any{"supported": mcpSupported, "requested": clip(hdr, 64)})
		return
	}
	done := func(res map[string]any) {
		if modern {
			res["resultType"] = "complete"
			res["_meta"] = map[string]any{mcpInfoKey: s.mcpInfo()}
		}
		mcpWrite(w, http.StatusOK, req.ID, res, nil)
	}
	switch {
	case req.Method == "initialize" && !modern:
		v := "2025-11-25"
		if slices.Contains(mcpLegacy, p.ProtocolVersion) {
			v = p.ProtocolVersion
		}
		done(map[string]any{"protocolVersion": v, "capabilities": map[string]any{"tools": map[string]any{"listChanged": false}},
			"serverInfo": s.mcpInfo(), "instructions": mcpInstructions})
	case req.Method == "ping" && !modern:
		done(map[string]any{})
	case req.Method == "server/discover" && modern:
		mcpWrite(w, http.StatusOK, req.ID, map[string]any{"resultType": "complete", "supportedVersions": []string{mcpModern},
			"capabilities": map[string]any{"tools": map[string]any{}}, "instructions": mcpInstructions, "ttlMs": 3600000, "cacheScope": "public",
			"_meta": map[string]any{mcpInfoKey: s.mcpInfo()}}, nil)
	case req.Method == "tools/list":
		res := map[string]any{"tools": mcpTools}
		if modern {
			res["ttlMs"], res["cacheScope"] = 3600000, "public"
		}
		done(res)
	case req.Method == "tools/call":
		res, ok := s.mcpCall(r, p)
		if !ok {
			mcpFail(w, http.StatusOK, req.ID, -32602, "Unknown tool: "+strings.ToValidUTF8(clip(p.Name, 64), ""), nil)
			return
		}
		done(res)
	default:
		code := http.StatusOK
		if modern {
			code = http.StatusNotFound
		}
		mcpFail(w, code, req.ID, -32601, "Method not found", nil)
	}
}

// round2 keeps two decimals: a small share or a part of one /64 is not shown as 0.
func round2(v float64) float64 { return math.Round(v*100) / 100 }

func mcpError(msg string) map[string]any {
	return map[string]any{"content": []any{map[string]any{"type": "text", "text": msg}}, "isError": true}
}

func mcpOK(v any) map[string]any {
	return map[string]any{"content": []any{map[string]any{"type": "text", "text": string(mcpEncode(v))}}, "structuredContent": v}
}

// mcpCall runs a tool. ok is false for an unknown tool.
func (s *server) mcpCall(r *http.Request, p rpcParams) (map[string]any, bool) {
	if !mcpBot(r.UserAgent()) { // directory bots and probes are not counted; a name that is not a tool is ignored
		s.stats.add(p.Name)
	}
	args := p.Arguments
	if len(args) == 0 || string(args) == "null" {
		args = json.RawMessage("{}")
	}
	switch p.Name {
	case "lookup_ip":
		return s.toolLookupIP(args), true
	case "lookup_text":
		return s.toolLookupText(args), true
	case "summarize_ips":
		return s.toolSummarize(args), true
	case "lookup_asn":
		return s.toolLookupASN(r, args), true
	case "list_prefixes":
		return s.toolListPrefixes(args), true
	case "search_networks":
		return s.toolSearch(args), true
	case "lookup_prefix":
		return s.toolPrefix(args), true
	}
	return nil, false
}

func mcpArgs(raw json.RawMessage, v any) bool {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	return d.Decode(v) == nil
}

func (s *server) toolLookupIP(raw json.RawMessage) map[string]any {
	var a struct {
		IPs []string `json:"ips"`
	}
	if !mcpArgs(raw, &a) || len(a.IPs) == 0 {
		return mcpError("Invalid arguments: ips must be an array of 1 to 100 strings.")
	}
	if len(a.IPs) > jsonListMax {
		return mcpError("At most 100 addresses per call.")
	}
	out := make([]any, len(a.IPs))
	for i, it := range a.IPs {
		out[i] = s.listEntry(it)
	}
	return mcpOK(map[string]any{"results": out})
}

type mcpTextOut struct {
	Results   []ipJSON `json:"results"`
	Found     int      `json:"found"`
	More      bool     `json:"more,omitempty"`
	NotPublic int      `json:"not_public,omitempty"`
	Invalid   int      `json:"invalid,omitempty"`
}

func (s *server) toolLookupText(raw json.RawMessage) map[string]any {
	var a struct {
		Text string `json:"text"`
	}
	if !mcpArgs(raw, &a) || a.Text == "" || utf8.RuneCountInString(a.Text) > mcpTextMax {
		return mcpError("Invalid arguments: text must be 1 to 60000 characters.")
	}
	addrs, np, inv, more := s.extractAddrs(a.Text, mcpTextIPs)
	out := mcpTextOut{Results: make([]ipJSON, 0, len(addrs)), Found: len(addrs), More: more, NotPublic: np, Invalid: inv}
	for _, ad := range addrs {
		out.Results = append(out.Results, s.ipJSONFor(ad))
	}
	return mcpOK(out)
}

type mcpCountry struct {
	Code    string `json:"country_code"`
	Country string `json:"country,omitempty"`
	Count   int    `json:"count"`
}

type mcpNetwork struct {
	ASN    uint32 `json:"asn"`
	ASName string `json:"as_name,omitempty"`
	Org    string `json:"org,omitempty"`
	Count  int    `json:"count"`
}

type mcpSummary struct {
	Addresses      int            `json:"addresses"`
	More           bool           `json:"more,omitempty"`
	NotPublic      int            `json:"not_public,omitempty"`
	Invalid        int            `json:"invalid,omitempty"`
	Countries      []mcpCountry   `json:"countries"`
	CountriesTotal int            `json:"countries_total"`
	UnknownCountry int            `json:"unknown_country,omitempty"`
	Networks       []mcpNetwork   `json:"networks"`
	NetworksTotal  int            `json:"networks_total"`
	UnknownNetwork int            `json:"unknown_network,omitempty"`
	Connection     map[string]int `json:"connection,omitempty"`
	RiskLevel      map[string]int `json:"risk_level,omitempty"`
	Flags          map[string]int `json:"flags,omitempty"`
	RiskUnknown    []string       `json:"risk_unknown_flags,omitempty"`
}

func (s *server) toolSummarize(raw json.RawMessage) map[string]any {
	var a struct {
		IPs  *[]string `json:"ips"`
		Text *string   `json:"text"`
	}
	const bad = "Invalid arguments: give ips (1 to 1000 addresses) or text, not both."
	if !mcpArgs(raw, &a) || (a.IPs == nil) == (a.Text == nil) {
		return mcpError(bad)
	}
	var (
		addrs   []netip.Addr
		np, inv int
		more    bool
	)
	if a.IPs != nil {
		if len(*a.IPs) == 0 {
			return mcpError(bad)
		}
		if len(*a.IPs) > mcpSummaryIPs {
			return mcpError("At most 1000 addresses per call.")
		}
		seen := map[netip.Addr]struct{}{}
		for _, it := range *a.IPs {
			ad, ok := parseAddr(it)
			if !ok {
				inv++
				continue
			}
			if _, dup := seen[ad]; dup {
				continue
			}
			seen[ad] = struct{}{}
			if !s.public(ad) {
				np++
				continue
			}
			addrs = append(addrs, ad)
		}
	} else {
		if *a.Text == "" || utf8.RuneCountInString(*a.Text) > mcpTextMax {
			return mcpError(bad)
		}
		addrs, np, inv, more = s.extractAddrs(*a.Text, mcpSummaryIPs)
	}
	out := mcpSummary{Addresses: len(addrs), More: more, NotPublic: np, Invalid: inv}
	countries := map[string]*mcpCountry{}
	networks := map[uint32]*mcpNetwork{}
	conn, risk, flags := map[string]int{}, map[string]int{}, map[string]int{}
	for _, ad := range addrs {
		j := s.ipJSONFor(ad)
		if j.CountryCode == "" {
			out.UnknownCountry++
		} else if c := countries[j.CountryCode]; c != nil {
			c.Count++
		} else {
			countries[j.CountryCode] = &mcpCountry{j.CountryCode, clip(j.CountryName, 120), 1}
		}
		if j.ASN == 0 {
			out.UnknownNetwork++
		} else if n := networks[j.ASN]; n != nil {
			n.Count++
		} else {
			networks[j.ASN] = &mcpNetwork{j.ASN, clip(j.ASName, 120), clip(j.Org, 255), 1}
		}
		if j.Connection != "" {
			conn[j.Connection]++
		}
		risk[j.RiskLevel]++
		for name, on := range map[string]bool{"tor": j.Tor, "tor_exit": j.TorExit, "vpn": j.VPN, "relay": j.Relay, "botnet": j.Botnet,
			"attacker": j.Attacker, "abuse": j.Abuse, "spam": j.Spam, "proxy": j.Proxy, "hosting": j.Hosting, "known_bot": j.KnownBot != "", "scanner": j.Scanner != "", "anycast": j.Anycast} {
			if on {
				flags[name]++
			}
		}
	}
	out.Countries, out.CountriesTotal = []mcpCountry{}, len(countries)
	for _, c := range countries {
		out.Countries = append(out.Countries, *c)
	}
	slices.SortFunc(out.Countries, func(x, y mcpCountry) int {
		if x.Count != y.Count {
			return y.Count - x.Count
		}
		return strings.Compare(x.Code, y.Code)
	})
	out.Countries = out.Countries[:min(len(out.Countries), mcpSummaryTop)]
	out.Networks, out.NetworksTotal = []mcpNetwork{}, len(networks)
	for _, n := range networks {
		out.Networks = append(out.Networks, *n)
	}
	slices.SortFunc(out.Networks, func(x, y mcpNetwork) int {
		if x.Count != y.Count {
			return y.Count - x.Count
		}
		return cmp.Compare(x.ASN, y.ASN)
	})
	out.Networks = out.Networks[:min(len(out.Networks), mcpSummaryTop)]
	out.Connection, out.RiskLevel, out.Flags = conn, risk, flags
	out.RiskUnknown = s.skippedRiskFlags()
	return mcpOK(out)
}

type mcpPrefixList struct {
	ASN          uint32   `json:"asn,omitempty"`
	Organization string   `json:"organization,omitempty"`
	Networks     int      `json:"networks,omitempty"`
	IPv4Total    int      `json:"ipv4_total"`
	IPv6Total    int      `json:"ipv6_total"`
	IPv4         []string `json:"ipv4"`
	IPv6         []string `json:"ipv6"`
	Truncated    bool     `json:"truncated,omitempty"`
	URL          string   `json:"url"`
}

func (s *server) toolListPrefixes(raw json.RawMessage) map[string]any {
	var a struct {
		ASN          json.RawMessage `json:"asn"`
		Organization json.RawMessage `json:"organization"`
	}
	const bad = "Invalid arguments: give asn (an AS number such as 15169 or AS15169) or organization (a slug such as example-net), not both."
	if !mcpArgs(raw, &a) {
		return mcpError(bad)
	}
	hasASN, hasOrg := len(a.ASN) > 0 && string(a.ASN) != "null", len(a.Organization) > 0 && string(a.Organization) != "null"
	if hasASN == hasOrg {
		return mcpError(bad)
	}
	var (
		num  uint32
		slug string
	)
	if hasASN {
		var ok bool
		if num, ok = mcpASNArg(a.ASN); !ok {
			return mcpError(bad)
		}
	} else if json.Unmarshal(a.Organization, &slug) != nil || !validSlug(slug) {
		return mcpError(bad)
	}
	d := s.asnf.data()
	if d == nil {
		return mcpError("ASN data is not loaded, try again later.")
	}
	var (
		nums []uint32
		out  mcpPrefixList
		path string
	)
	if hasASN {
		if nw, ok := d.find(num); !ok || nw == nil {
			return mcpError("AS" + strconv.FormatUint(uint64(num), 10) + " is not in the data.")
		}
		nums, out.ASN, path = []uint32{num}, num, asnHref(num)
	} else {
		ids := d.org(slug)
		if len(ids) == 0 {
			return mcpError("Organization " + slug + " is not in the data.")
		}
		for _, id := range ids {
			nums = append(nums, d.nets[id].asn)
		}
		out.Organization, out.Networks, path = slug, len(nums), d.orgHref(slug)
	}
	out.IPv4, out.IPv6, out.IPv4Total, out.IPv6Total = d.idx.listOf(newASNSet(nums), mcpPrefixLimit)
	out.Truncated = out.IPv4Total > len(out.IPv4) || out.IPv6Total > len(out.IPv6)
	out.URL = s.origin + prefixesHref(path)
	return mcpOK(out)
}

type mcpASN struct {
	ASN          uint32  `json:"asn"`
	Handle       string  `json:"handle,omitempty"`
	Organization string  `json:"organization,omitempty"`
	Slug         string  `json:"slug,omitempty"`
	CountryCode  string  `json:"country_code,omitempty"`
	Country      string  `json:"country,omitempty"`
	Type         string  `json:"type,omitempty"`
	Role         string  `json:"role,omitempty"`
	Domain       string  `json:"domain,omitempty"`
	IPv4Prefixes uint32  `json:"ipv4_prefixes,omitempty"`
	IPv6Prefixes uint32  `json:"ipv6_prefixes,omitempty"`
	IPv4Addrs    int64   `json:"ipv4_addresses,omitempty"`
	IPv664s      float64 `json:"ipv6_64s,omitempty"`
	RankIPv4     int32   `json:"rank_ipv4,omitempty"`
	URL          string  `json:"url"`
	OrgURL       string  `json:"organization_url,omitempty"`
}

// mcpASNArg reads an AS number given as 15169, "15169", "AS15169", "AS 15169" or "ASN15169".
func mcpASNArg(raw json.RawMessage) (uint32, bool) {
	var text string
	if json.Unmarshal(raw, &text) != nil {
		var n json.Number
		if json.Unmarshal(raw, &n) != nil {
			return 0, false
		}
		text = n.String()
	}
	text = strings.TrimSpace(text)
	if len(text) >= 3 && strings.EqualFold(text[:3], "asn") {
		text = text[3:]
	} else if len(text) >= 2 && strings.EqualFold(text[:2], "as") {
		text = text[2:]
	}
	text = strings.TrimSpace(text) // "AS 15169"
	num, _, ok := asNumber(text)
	return num, ok && num != 0
}

func (s *server) toolLookupASN(r *http.Request, raw json.RawMessage) map[string]any {
	var a struct {
		ASN json.RawMessage `json:"asn"`
	}
	const bad = "Invalid arguments: asn must be an AS number such as 15169 or AS15169 (1 to 4294967295)."
	if !mcpArgs(raw, &a) || len(a.ASN) == 0 {
		return mcpError(bad)
	}
	num, ok := mcpASNArg(a.ASN)
	if !ok {
		return mcpError(bad)
	}
	var (
		out       mcpASN
		found     bool
		cat, role string
		dom       string
	)
	loaded := s.asnf.read(func(db *sql.DB, d *asnData) {
		nw, ok := d.find(num)
		if !ok || nw == nil {
			return
		}
		found = true
		var c, ro sql.NullString
		if db.QueryRowContext(r.Context(), `SELECT CASE WHEN json_valid(json) THEN json_extract(json, '$.metadata.category') END,
 CASE WHEN json_valid(json) THEN json_extract(json, '$.metadata.networkRole') END FROM asn WHERE asn = ?`, int64(num)).Scan(&c, &ro) == nil {
			cat, role = clip(c.String, 120), clip(ro.String, 120)
		}
		dom = clip(asnDomain(r.Context(), db, num), 253)
		out = mcpASN{ASN: num, Handle: clip(nw.handle, 120), Organization: clip(nw.org, 255), CountryCode: nw.cc,
			IPv4Prefixes: nw.n4, IPv6Prefixes: nw.n6, IPv4Addrs: nw.v4, IPv664s: round2(math.Ldexp(nw.v6, -64)),
			RankIPv4: d.rankV4(num), URL: s.origin + asnHref(num)}
		if nw.cc != "" {
			out.Country = clip(d.countryName(nw.cc), 120)
		}
		if validSlug(nw.slug) {
			out.Slug = nw.slug
			out.OrgURL = s.origin + d.orgHref(nw.slug)
		}
	})
	switch {
	case !loaded:
		return mcpError("ASN data is not loaded, try again later.")
	case !found:
		return mcpError("AS" + strconv.FormatUint(uint64(num), 10) + " is not in the data.")
	}
	out.Type, out.Role, out.Domain = netType(num, cat, s.risk.networkType(num)), roleText(role), dom
	return mcpOK(out)
}

type mcpOrg struct {
	Name  string `json:"name"`
	Slug  string `json:"slug"`
	Nets  int    `json:"networks"`
	Addrs int64  `json:"ipv4_addresses"`
	URL   string `json:"url"`
}

type mcpSearchOut struct {
	Total         int      `json:"total"`
	Organizations []mcpOrg `json:"organizations"`
}

func (s *server) toolSearch(raw json.RawMessage) map[string]any {
	var a struct {
		Query string `json:"query"`
	}
	const bad = "Invalid arguments: query must be 2 to 100 characters with at least 2 letters or digits."
	if !mcpArgs(raw, &a) {
		return mcpError(bad)
	}
	if n := utf8.RuneCountInString(a.Query); n < 2 || n > 100 {
		return mcpError(bad)
	}
	term := slugify(a.Query)
	if len(term) < 2 {
		return mcpError(bad)
	}
	d := s.asnf.data()
	if d == nil {
		return mcpError("ASN data is not loaded, try again later.")
	}
	rows, total := d.searchOrgs(term)
	orgs := []mcpOrg{}
	for _, o := range rows[:min(len(rows), mcpSearchMax)] {
		orgs = append(orgs, mcpOrg{clip(o.name, 255), o.slug, o.n, o.v4, s.origin + d.orgHref(o.slug)})
	}
	return mcpOK(mcpSearchOut{Total: total, Organizations: orgs})
}

type mcpPfx struct {
	Prefix string `json:"prefix"`
	ASN    uint32 `json:"asn"`
}

type mcpAnnouncer struct {
	ASN          uint32 `json:"asn"`
	Handle       string `json:"handle,omitempty"`
	Organization string `json:"organization,omitempty"`
}

type mcpPlace struct {
	CountryCode string  `json:"country_code,omitempty"`
	Country     string  `json:"country,omitempty"`
	City        string  `json:"city,omitempty"`
	SharePct    float64 `json:"share_pct"`
}

type mcpPrefixOut struct {
	Prefix       string         `json:"prefix"`
	AnnouncedBy  []mcpAnnouncer `json:"announced_by,omitempty"`
	PartOf       []mcpPfx       `json:"part_of,omitempty"`
	MoreTotal    int            `json:"more_specific_total"`
	MoreSpecific []mcpPfx       `json:"more_specific,omitempty"`
	Places       []mcpPlace     `json:"places,omitempty"`
	UnknownPct   *float64       `json:"unknown_pct,omitempty"`
	URL          string         `json:"url"`
}

func (s *server) toolPrefix(raw json.RawMessage) map[string]any {
	var a struct {
		Prefix string `json:"prefix"`
	}
	if !mcpArgs(raw, &a) {
		return mcpError("Invalid arguments: prefix must be a CIDR string such as 8.8.8.0/24.")
	}
	p, ok := parseCIDR(strings.TrimSpace(a.Prefix))
	if !ok || !prefixOK(p) {
		return mcpError("Not a valid prefix: use CIDR, IPv4 /8 to /32 or IPv6 /16 to /128.")
	}
	if !s.public(p.Addr()) {
		return mcpError("Not a public prefix.")
	}
	d := s.asnf.data()
	if d == nil {
		return mcpError("ASN data is not loaded, try again later.")
	}
	exact := d.idx.exact(p)
	cover := d.idx.covering(p)
	inside, nInside := d.idx.inside(p, mcpInsideMax)
	if len(exact) == 0 && len(cover) == 0 && nInside == 0 {
		return mcpError("Not announced.")
	}
	out := mcpPrefixOut{Prefix: p.String(), MoreTotal: nInside, URL: s.origin + prefixHref(p)}
	for _, n := range exact[:min(len(exact), mcpAnnouncedN)] {
		an := mcpAnnouncer{ASN: n}
		if nw, ok := d.find(n); ok {
			an.Handle, an.Organization = clip(nw.handle, 120), clip(nw.org, 255)
		}
		out.AnnouncedBy = append(out.AnnouncedBy, an)
	}
	for _, c := range cover[:min(len(cover), mcpCoverMax)] {
		out.PartOf = append(out.PartOf, mcpPfx{c.Prefix.String(), c.ASN})
	}
	for _, c := range inside {
		out.MoreSpecific = append(out.MoreSpecific, mcpPfx{c.Prefix.String(), c.ASN})
	}
	if s.geo.status().Loaded {
		if sum, ok := s.geo.within(p, s.placeLimit); ok {
			pct := func(v float64) float64 { return round2(v / sum.total * 100) }
			for _, a := range sum.places[:min(len(sum.places), mcpPlacesMax)] {
				out.Places = append(out.Places, mcpPlace{a.rec.CountryCode, clip(a.rec.CountryName, 120), clip(a.rec.CityName, 120), pct(a.amount)})
			}
			if sum.partial {
				u := pct(sum.unknown)
				out.UnknownPct = &u
			}
		}
	}
	return mcpOK(out)
}

// mcpTools is the tool list, built once.
var mcpTools = func() []map[string]any {
	ann := map[string]any{"readOnlyHint": true, "destructiveHint": false, "idempotentHint": true, "openWorldHint": false}
	str := func(desc string, min, max int) map[string]any {
		m := map[string]any{"type": "string", "description": desc}
		if max > 0 {
			m["minLength"], m["maxLength"] = min, max
		}
		return m
	}
	tool := func(name, title, desc string, props map[string]any, required ...string) map[string]any {
		sch := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
		if len(required) > 0 {
			sch["required"] = required
		}
		return map[string]any{"name": name, "title": title, "description": desc, "annotations": ann, "inputSchema": sch}
	}
	ips := func(max int) map[string]any {
		return map[string]any{"type": "array", "minItems": 1, "maxItems": max, "items": map[string]any{"type": "string"}, "description": "IPv4 or IPv6 addresses, for example 8.8.8.8."}
	}
	list := []map[string]any{
		tool("lookup_ip", "Look up IP addresses",
			"Country, city, coordinates, network (ASN) and risk of up to 100 IPv4 or IPv6 addresses in one call (send them together, not one call each). Returns one entry per input, in order; unknown fields are absent, and risk_level unknown means the risk data was unavailable.",
			map[string]any{"ips": ips(100)}, "ips"),
		tool("lookup_text", "Look up the addresses in text",
			"Paste raw text such as log lines; the distinct public IPv4 and IPv6 addresses in it are looked up like lookup_ip, in order of first appearance. At most 100 addresses are looked up (more: true says there were more); for more use summarize_ips.",
			map[string]any{"text": str("Raw text that contains IP addresses, for example log lines.", 1, mcpTextMax)}, "text"),
		tool("summarize_ips", "Summarize many IP addresses",
			"Counts by country, network, connection type and risk for up to 1000 addresses, given as a list or found in raw log text. Use it instead of lookup_ip for many addresses: it costs far fewer tokens. Give ips or text, not both.",
			map[string]any{"ips": ips(1000), "text": str("Raw text that contains IP addresses, for example log lines (up to 1000 addresses are counted).", 1, mcpTextMax)}),
		tool("lookup_asn", "Look up an AS number",
			"A short summary of one network (autonomous system): organization, country, type, domain and announced address space. Accepts 15169, AS15169, AS 15169 or ASN15169.",
			map[string]any{"asn": str("AS number, for example AS15169.", 1, 20)}, "asn"),
		tool("list_prefixes", "List announced prefixes",
			"All announced IPv4 and IPv6 prefixes of one network (asn) or of all networks of one organization (organization), for firewall rules and allow-lists. Up to 500 per family are returned with the totals; url has the full list. Give asn or organization, not both.",
			map[string]any{"asn": str("AS number, for example AS15169.", 1, 20), "organization": str("Organization slug as returned by search_networks or lookup_asn, for example google-llc.", 1, 100)}),
		tool("search_networks", "Search networks by name",
			"Finds organizations whose network name matches the text, biggest first (up to 20), with their number of networks and IPv4 addresses.",
			map[string]any{"query": str("Part of an organization name, for example telecom.", 2, 100)}, "query"),
		tool("lookup_prefix", "Look up a prefix",
			"Which networks announce a CIDR prefix, the announced prefixes that contain it or lie inside it, and where its addresses are (country and city shares).",
			map[string]any{"prefix": str("CIDR prefix, for example 8.8.8.0/24 (IPv4 /8 to /32, IPv6 /16 to /128).", 0, 0)}, "prefix"),
	}
	for _, t := range list {
		t["outputSchema"] = mcpOutputSchemas[t["name"].(string)] // a tool without one is a bug: it would show as nil
	}
	return list
}()
