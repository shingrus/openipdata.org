package main

// MCP_URL and the page GET /mcp. The endpoint lives on its own host
// (default https://mcp.openipdata.org/mcp); nothing else of the site is served
// there. On every other host /mcp is the description page, and a POST there
// is sent on to the endpoint.

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"strings"
	"sync"

	_ "embed"
)

const (
	mcpPath       = "/mcp"
	defaultMCPURL = "https://mcp.openipdata.org/mcp"
	mcpTitle      = "IP geolocation MCP server, free and no key | openipdata.org"
	mcpDesc       = "Free MCP server for IP geolocation, ASN and IP risk data. No key, read-only. Add it to Claude, Claude Code, Cursor or VS Code with one URL."
)

// checkMCPURL accepts an absolute https URL with a host and a path (http only
// for 127.0.0.1, localhost and *.localhost). It cannot be empty.
func checkMCPURL(v string) (*url.URL, error) {
	u, err := url.Parse(v)
	if err != nil || !u.IsAbs() || u.Hostname() == "" || u.User != nil || u.Fragment != "" || u.RawQuery != "" || strings.ContainsAny(v, " \t\r\n\"'<>") {
		return nil, errors.New("not an absolute https URL")
	}
	h := u.Hostname()
	local := h == "127.0.0.1" || h == "localhost" || strings.HasSuffix(h, ".localhost")
	if u.Scheme != "https" && !(u.Scheme == "http" && local) {
		return nil, errors.New("must be an https URL")
	}
	if len(u.Path) < 2 || u.Path[0] != '/' {
		return nil, errors.New("needs a path")
	}
	// nginx passes $host: lower case, no port, no trailing dot. A port is
	// kept only for a local run, where the site sees the Host as sent.
	if !local && (u.Port() != "" || strings.HasSuffix(h, ".")) {
		return nil, errors.New("no port or trailing dot outside a local run")
	}
	return u, nil
}

// useMCP sets the endpoint (already checked here).
func (s *server) useMCP(v string) error {
	u, err := checkMCPURL(v)
	if err != nil {
		return err
	}
	// The site's own host would hand every page to the MCP handler.
	if o, err := url.Parse(s.origin); err == nil && s.origin != "" && strings.EqualFold(o.Host, u.Host) {
		return errors.New("must not be the host of SITE_ORIGIN")
	}
	s.mcpURL, s.mcpHost, s.mcpEP = v, strings.ToLower(u.Host), u.Path
	return nil
}

// serveMCPHost answers what belongs to MCP: everything on the MCP host, and
// /mcp on any other. It reports whether it answered.
func (s *server) serveMCPHost(w http.ResponseWriter, r *http.Request) bool {
	if strings.EqualFold(r.Host, s.mcpHost) {
		if r.URL.Path == s.mcpEP {
			s.serveMCP(w, r)
		} else if !serveIcon(w, r, r.URL.Path) { // the icons, for MCP clients and favicon services
			w.Header().Set("Cache-Control", "no-store")
			plain(w, http.StatusNotFound, "not found\n")
		}
		return true
	}
	if r.URL.Path != mcpPath {
		return false
	}
	h := w.Header()
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		pg, err := s.mcpPage()
		if err != nil {
			plain(w, http.StatusInternalServerError, "error\n")
			return true
		}
		pageHeaders(h, s.pageCSP(false, false, true, false))
		servePage(w, r, pg, "text/html; charset=utf-8", edgeCache)
	case http.MethodPost:
		h.Set("Cache-Control", "no-store")
		h.Set("Access-Control-Allow-Origin", "*") // a browser client may follow it
		h.Set("Location", s.mcpURL)
		w.WriteHeader(http.StatusPermanentRedirect)
	case http.MethodOptions:
		mcpPreflight(w)
	default:
		h.Set("Allow", "GET, HEAD, POST")
		plain(w, http.StatusMethodNotAllowed, "method not allowed\n")
	}
	return true
}

type mcpTool struct{ Name, Returns, Example string }

// mcpClient is one tab of the Connect panel: the steps to add the server in one app.
type mcpClient struct {
	ID, Name string
	Steps    []mcpStep
}

// mcpStep is one numbered step: a line of text, then a link button or a block to copy.
type mcpStep struct {
	Text string
	Link *mcpLink
	Code string
}

// mcpLink is a one-click install link (an app's own URL scheme).
type mcpLink struct {
	Name string
	Href template.URL
}

type mcpView struct {
	pageBase
	Endpoint string
	Command  string // the Claude Code command, in the hero and in its tab
	Clients  []mcpClient
	Tools    []mcpTool
}

//go:embed static/mcp.css
var mcpSrc string

//go:embed static/tabs.css
var tabsSrc string

// tabsCSS is the boxed code blocks and the radio tabs (/mcp and /api).
var tabsCSS = cssText(tabsSrc)

// mcpCSS is the style of the page: the download page's, the tabs, plus the
// install links and the numbered steps.
var mcpCSS = template.CSS(styleCSS + dlCSS + tabsCSS + cssText(mcpSrc))

// jsonOf is the compact JSON of v (the types below keep the key order).
func jsonOf(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "" // cannot happen: strings and structs of strings
	}
	return string(b)
}

// jsonIndent is v as the 2-space JSON the config files show.
func jsonIndent(v any) string {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return ""
	}
	return string(b)
}

type (
	mcpURLConf struct {
		URL string `json:"url"`
	}
	mcpHTTPConf struct{ Name, Type, URL string }
	mcpServers  struct {
		MCPServers map[string]any `json:"mcpServers"`
	}
	mcpGemini struct {
		HTTPURL string `json:"httpUrl"`
	}
)

// MarshalJSON gives the VS Code form {"name","type","url"} in this order.
func (c mcpHTTPConf) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Name string `json:"name"`
		Type string `json:"type"`
		URL  string `json:"url"`
	}{c.Name, c.Type, c.URL})
}

// claudeCodeCommand is the command that adds the server to Claude Code. The
// hero of the page and the Claude Code tab both use it.
func claudeCodeCommand(endpoint string) string {
	return "claude mcp add --transport http openipdata " + endpoint
}

// mcpSetup builds the tabs of the Connect panel from the endpoint. The install
// links use schemes that html/template would turn into #ZgotmplZ, so they are
// template.URL; they are made only from the endpoint, which MCP_URL checked at
// start (an https URL without quotes, spaces or angle brackets), and from fixed
// text, never from a request.
func mcpSetup(endpoint string) []mcpClient {
	cursor := base64.StdEncoding.EncodeToString([]byte(jsonOf(mcpURLConf{endpoint})))
	vscode := jsonOf(mcpHTTPConf{"openipdata", "http", endpoint})
	generic := jsonIndent(mcpServers{map[string]any{"openipdata": mcpURLConf{endpoint}}})
	link := func(name, href string) *mcpLink { return &mcpLink{name, template.URL(href)} }
	return []mcpClient{
		{"claude", "Claude", []mcpStep{
			{Text: "In the Claude app or on claude.ai, open Customize → Connectors → Add custom connector."},
			{Text: "Paste the URL, choose no sign-in, and click Add.", Code: endpoint}}},
		{"claude-code", "Claude Code", []mcpStep{
			{Text: "Run in a terminal:", Code: claudeCodeCommand(endpoint)}}},
		{"chatgpt", "ChatGPT", []mcpStep{
			{Text: "Open Plugins → + → Add custom MCP server."},
			{Text: "Paste the URL as the connection, then create and install it.", Code: endpoint}}},
		{"cursor", "Cursor", []mcpStep{
			{Text: "Install with one click:", Link: link("Add to Cursor", "cursor://anysphere.cursor-deeplink/mcp/install?name=openipdata&config="+url.QueryEscape(cursor))},
			{Text: "Or add it to ~/.cursor/mcp.json:", Code: generic}}},
		{"vscode", "VS Code", []mcpStep{
			{Text: "Install with one click:", Link: link("Add to VS Code", "vscode:mcp/install?"+url.QueryEscape(vscode))},
			{Text: "Or run in a terminal:", Code: "code --add-mcp '" + vscode + "'"}}},
		{"codex", "Codex", []mcpStep{
			{Text: "Run in a terminal:", Code: "codex mcp add openipdata --url " + endpoint}}},
		{"gemini", "Gemini CLI", []mcpStep{
			{Text: "Add it to ~/.gemini/settings.json:", Code: jsonIndent(mcpServers{map[string]any{"openipdata": mcpGemini{endpoint}}})}}},
		{"lmstudio", "LM Studio", []mcpStep{
			{Text: "Install with one click:", Link: link("Add to LM Studio", "lmstudio://add_mcp?name=openipdata&config="+url.QueryEscape(cursor))},
			{Text: "Or add it to mcp.json (Program → Install → Edit mcp.json):", Code: generic}}},
		{"other", "Other apps", []mcpStep{
			{Text: "Windsurf and most other apps: add it to their mcp.json:", Code: generic}}},
	}
}

// mcpCache holds the one rendered page (it holds no data, only the settings).
type mcpCache struct {
	mu       sync.Mutex
	org, url string
	pg       *cachedPage
}

var mcpToolRows = []mcpTool{
	{"lookup_ip", "Country, city, coordinates, network and risk of up to 100 addresses", "Where is 8.8.8.8?"},
	{"lookup_text", "The addresses in pasted text, up to 100", "IPs in this log"},
	{"summarize_ips", "Counts by country, network and risk, up to 1000", "Summarize this log"},
	{"lookup_asn", "Organization, country, type, domain and address space of a network", "Who runs AS13335?"},
	{"list_prefixes", "Prefixes of a network or organization", "Prefixes of AS13335"},
	{"search_networks", "Organizations by name, biggest first", "Find Hetzner's networks"},
	{"lookup_prefix", "Who announces a prefix and where its addresses are", "Who announces 1.1.1.0/24?"},
}

func (s *server) mcpPage() (*cachedPage, error) {
	c := &s.mcp
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pg != nil && c.org == s.origin && c.url == s.mcpURL {
		return c.pg, nil
	}
	ld, err := json.Marshal(ldWebAPI{Context: "https://schema.org", Type: "WebAPI", Name: "openipdata.org MCP server",
		Description: mcpDesc, URL: s.canon(mcpPath), Documentation: s.canon(mcpPath),
		Provider: ldOrg{"Organization", "openipdata.org", s.canon("/")}, IsAccessibleForFree: true, Offers: ldOffer{"Offer", "0", "USD"}})
	if err != nil {
		return nil, err
	}
	v := &mcpView{pageBase: pageBase{
		HeadJS: template.JS(headJS), ThemeJS: template.JS(themeJS), CSS: mcpCSS,
		Title: mcpTitle, Desc: mcpDesc, Canon: s.canon(mcpPath), LD: template.JS(ld),
		Pnl: true, PnlJS: template.JS(panelJS),
	}, Endpoint: s.mcpURL, Command: claudeCodeCommand(s.mcpURL), Clients: mcpSetup(s.mcpURL), Tools: mcpToolRows}
	body, err := render(s.tmpl, "mcp.html", v)
	if err != nil {
		return nil, err
	}
	c.org, c.url, c.pg = s.origin, s.mcpURL, newPage(body)
	return c.pg, nil
}
