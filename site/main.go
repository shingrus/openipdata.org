// Command openipdata-site serves the openipdata.org website.
//
// Settings (environment):
//
//	LISTEN    address to listen on (default 127.0.0.1:8080)
//	GEO_MMDB  path of the ip2geo MMDB: city and country of an address, and in its
//	          metadata the scores (default
//	          /var/lib/openipdata-site/data/openipdata-org-ip2geo.mmdb)
//	ASN_MMDB  path of the ip2asn MMDB: network, AS number and announced prefix
//	          (default /var/lib/openipdata-site/data/openipdata-org-ip2asn.mmdb)
//	RISK_MMDB  path of the ip2risk MMDB: Tor, hosting, Private Relay and botnet
//	          flags, a score and the reasons (default
//	          /var/lib/openipdata-site/data/ip2risk.mmdb); without it there is no
//	          Risk panel and no risk fields in the JSON
//	ASN_SQLITE  path of the SQLite file with the ASN data, published by the
//	          worker as asn-openipdata.sqlite3 (default
//	          /var/lib/openipdata-site/data/asn-openipdata.sqlite3)
//	REAL_IP_HEADER  header that holds the visitor address (default X-Real-IP;
//	          set it to empty to use the address of the TCP connection).
//	          Trusted only when the connection comes from loopback, i.e. from
//	          our nginx.
//	V4_URL, V6_URL  URLs that answer GET with the visitor's own address, on
//	          a name that has only an A (V4_URL) or only an AAAA (V6_URL) record;
//	          the page asks the one of the family the visitor did not use
//	          (default https://v4.openipdata.org/ and https://v6.openipdata.org/).
//	          Each is an absolute https URL (http only for 127.0.0.1 and
//	          localhost) or empty: with the URL of that family empty the page
//	          has no second row and no script.
//
//	BEACON_ZONE  zone of the one-time names the DNS row makes the browser look
//	          up (<token>.<zone>, e.g. r.openipdata.org); empty (the default) = no DNS row,
//	          no script, /resolver answers 404.
//	REDIS_ADDR  loopback address of the Redis where our DNS server records the
//	          resolver of each name, where shared reports are kept and where the
//	          lifetime counts of the MCP tool calls are kept (default 127.0.0.1:6379).
//	SHARE     on (default) or off: POST /share (the Share button) saves a report
//	          for 30 days and /report/<id> serves it; a page view never writes.
//	          Needs Redis; with it off /share and /report/... answer 404.
//	SITE_ORIGIN  origin of the share links, the canonical URLs, robots.txt and the
//	          sitemaps (default https://openipdata.org; an absolute https URL
//	          without path).
//	MAINTENANCE_TOKEN  the one secret of every endpoint the worker calls on the site
//	          (16 to 200 printable characters, no blank): GET /api/honeypot, GET
//	          /api/fixes and POST /api/fixes/ack answer a bearer of it. Empty (the
//	          default) or invalid (one log line) = those features are off. When it is
//	          empty, HONEYPOT_TOKEN (its old name) is read instead, with one log line;
//	          when both are set (valid or not) HONEYPOT_TOKEN is ignored (one log line)
//	          and an invalid MAINTENANCE_TOKEN is never replaced by it.
//	HONEYPOT  on (default) or off: the honeypot trap. On, with a valid token: hits on
//	          the trap paths are counted and flushed to Redis every minute and
//	          /api/honeypot is served; otherwise the trap paths and the endpoint are
//	          plain 404s. A value other than on or off logs one line and leaves
//	          the honeypot off (it never stops the start).
//	FIXES     on or off (default off): the location reports. On, with a valid token
//	          and Redis: the "Use my location" button, the "Wrong location?" links and
//	          the /fix page are on, new reports are flushed to the Redis stream
//	          fx:rows every minute and /api/fixes and /api/fixes/ack are served;
//	          otherwise /fix, /fix/location and the endpoints are plain 404s. A value
//	          other than on or off logs one line and leaves it off. FIXES_TOKEN is no
//	          longer read (a leftover one logs one line).
//
// The MMDBs are opened again when their file changes; a missing file only
// means unknown values on the page. The ASN SQLite file is loaded again when
// it changes; without it the ASN pages answer 503 and the rest works.
// Addresses are never logged.
package main

import (
	"context"
	"embed"
	"errors"
	"flag"
	"fmt"
	"html/template"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

//go:embed templates/*.html
var templateFiles embed.FS

//go:embed static/fonts/*.woff2
var fontFiles embed.FS

// The home-screen icon (180x180, the three connected nodes of the favicon in
// the accent colour on the dark background), asked for as /apple-touch-icon.png and, by iOS, as the
// -precomposed name.
//
//go:embed static/apple-touch-icon.png
var touchIcon []byte

// The favicon as files: the SVG for browsers, a 192x192 PNG and an ICO (16, 32
// and 48 px PNG frames) for Google Search, which reads neither SVG nor a data:
// URI, and for MCP clients (serverInfo icons). Same mark as the touch icon,
// without the background.
var (
	//go:embed static/favicon.svg
	faviconSVG []byte
	//go:embed static/favicon-192.png
	faviconPNG []byte
	//go:embed static/favicon.ico
	faviconICO []byte
)

// siteIcon is one icon file and its type.
type siteIcon struct {
	typ  string
	body []byte
	long bool // the touch icon: a year, immutable; the favicons a week (their URLs must not change)
}

var siteIcons = map[string]siteIcon{
	"/favicon.ico":                      {"image/x-icon", faviconICO, false},
	"/favicon.svg":                      {"image/svg+xml", faviconSVG, false},
	"/favicon-192.png":                  {"image/png", faviconPNG, false},
	"/apple-touch-icon.png":             {"image/png", touchIcon, true},
	"/apple-touch-icon-precomposed.png": {"image/png", touchIcon, true},
}

// serveIcon answers the icon files (on the site and on the MCP host); it
// reports whether p is one.
func serveIcon(w http.ResponseWriter, r *http.Request, p string) bool {
	ic, ok := siteIcons[p]
	if !ok {
		return false
	}
	h := w.Header()
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		h.Set("Allow", "GET, HEAD")
		plain(w, http.StatusMethodNotAllowed, "method not allowed\n")
		return true
	}
	h.Set("Content-Type", ic.typ)
	if ic.long {
		h.Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		h.Set("Cache-Control", "public, max-age=604800")
	}
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "default-src 'none'")
	h.Set("Content-Length", strconv.Itoa(len(ic.body)))
	if r.Method == http.MethodGet {
		w.Write(ic.body)
	}
	return true
}

// version is the commit the binary was built from; the release build sets it
// with -ldflags "-X main.version=<sha>".
var version = "dev"

const reloadEvery = 30 * time.Second

type fileSig struct {
	mod  time.Time
	size int64
}

type server struct {
	tmpl   *template.Template
	csp    string
	fonts  map[string][]byte
	scores atomic.Pointer[scores]
	deltas atomic.Pointer[deltaCache] // the Accuracy change marks of the loaded stamp and history (cardMarks)

	geo, asn   *mmdbFile // kept open for lookups
	risk       *mmdbFile // the risk MMDB; no path or no file = no risk data
	asnf       *asnFile  // the ASN data (SQLite), loaded into memory; nothing loaded until useASN
	realIP     string    // header that holds the visitor address, or ""
	v4, v6     string    // URLs that answer with the visitor's IPv4 / IPv6 address, or ""
	cspFill    string    // csp of a page that has the fill script
	cspRes     string    // csp of a page that has the DNS row script
	cspBoth    string    // csp of a page that has both scripts
	origins    []string  // origins of V4_URL and V6_URL
	zone       string    // names of the DNS row are <token>.<zone>; empty = no DNS row
	redis      *redisClient
	hp         *honeypot                  // the trap paths; nil = off (HONEYPOT, MAINTENANCE_TOKEN)
	fx         *fixes                     // the location reports; nil = off (FIXES, MAINTENANCE_TOKEN, and Redis)
	share      bool                       // SHARE: save a snapshot of every visit and serve /report/<id> (needs Redis)
	origin     string                     // SITE_ORIGIN: the origin of the share links
	seo        atomic.Pointer[seoStatic]  // robots.txt, llms.txt, openapi.json and the fixed sitemaps for s.origin
	dl         dlCache                    // the rendered /download page
	bulk       bulkCache                  // the rendered GET /bulk-ip-lookup page
	mcp        mcpCache                   // the rendered GET /mcp page
	api        apiCache                   // the rendered GET /api page
	apiEx      netip.Addr                 // the address of the example answer on /api
	mcpURL     string                     // MCP_URL: where the MCP endpoint is
	mcpHost    string                     // host (and port) of MCP_URL: the only thing served there
	mcpEP      string                     // path of MCP_URL
	smMain     smMainCache                // the rendered /sitemap.xml
	ranges     atomic.Pointer[rangeIndex] // the IP ranges of every country (ranges.go); nil until built
	rangeMu    sync.Mutex                 // guards rangeRun and rangeAgain
	rangeRun   bool                       // a background build is running
	rangeAgain bool                       // the file changed during that build: build once more
	cmp        cmpCache                   // the rendered /geolite2-alternative page
	blog       blogCache                  // the rendered /blog pages
	shareMu    [64]sync.Mutex             // updates of one report run one after another (see updateReport)
	cspGeo     string                     // csp of the /fix page with the "Use my location" button: geo.js and connect-src 'self' only
	cspPnl     [16]string                 // csp of a page that has panel.js, by fill (1), res (2), the Share button (4) and the "Use my location" button (8)
	public     func(netip.Addr) bool
	world      *world           // country outlines for the map, decoded once at start
	placeLimit int              // most MMDB records read for the places of a prefix page
	started    time.Time        // when this process started (the status page)
	stats      *toolStats       // lifetime counts of the MCP tool calls (stats.go)
	now        func() time.Time // the clock of the status page; time.Now
}

// useURLs sets V4_URL and V6_URL (already checked) and the policy of the pages
// that have the fill script. Without any URL no page has it.
func (s *server) useURLs(v4, v6 string) {
	s.v4, s.v6 = v4, v6
	var origins []string
	for _, u := range []string{v4, v6} {
		if u != "" {
			x, _ := url.Parse(u)
			if o := x.Scheme + "://" + x.Host; !slices.Contains(origins, o) {
				origins = append(origins, o)
			}
		}
	}
	s.origins = origins
	s.buildCSP()
}

// buildCSP sets the policies of the pages that have the fill script, the DNS
// row script or both. Without any of them a page keeps s.csp.
func (s *server) buildCSP() {
	s.cspFill, s.cspRes, s.cspBoth = s.csp, s.csp, s.csp
	if len(s.origins) > 0 {
		s.cspFill = csp(s.origins...)
		s.cspBoth = s.cspFill
	}
	if s.zone != "" {
		s.cspRes = cspWith(nil, s.zone)
		s.cspBoth = cspWith(s.origins, s.zone)
	}
	// The /fix page with the "Use my location" button: geo.js and connect-src 'self' only.
	s.cspGeo = cspFor(nil, "", false, false, true)
	// The same four with panel.js, and the four again for the page with the Share button
	// (its POST goes to the same origin), and all eight again for the page with the
	// "Use my location" button (same).
	for i := range s.cspPnl {
		var o []string
		if i&1 != 0 {
			o = s.origins
		}
		z := ""
		if i&2 != 0 {
			z = s.zone
		}
		s.cspPnl[i] = cspFor(o, z, true, i&4 != 0, i&8 != 0)
	}
}

// pageCSP is the policy of a page with the fill script, the DNS row script
// and/or the panel script (copy and share buttons).
func (s *server) pageCSP(fill, res, pnl, share bool) string {
	return s.pageCSPGeo(fill, res, pnl, share, false)
}

// pageCSPGeo is pageCSP for a page that may also have the "Use my location"
// button (here geo is only ever set together with pnl: the /fix page uses s.cspGeo).
func (s *server) pageCSPGeo(fill, res, pnl, share, geo bool) string {
	if pnl {
		i := 0
		if share {
			i |= 4
		}
		if fill {
			i |= 1
		}
		if res {
			i |= 2
		}
		if geo {
			i |= 8
		}
		return s.cspPnl[i]
	}
	switch {
	case fill && res:
		return s.cspBoth
	case fill:
		return s.cspFill
	case res:
		return s.cspRes
	}
	return s.csp
}

// checkURL accepts an empty value or an absolute https URL (http only for
// 127.0.0.1 and localhost, for local tests) without user info or fragment.
func checkURL(v string) error {
	if v == "" {
		return nil
	}
	u, err := url.Parse(v)
	if err != nil || !u.IsAbs() || u.Host == "" || u.Hostname() == "" || u.User != nil || u.Fragment != "" || strings.ContainsAny(v, " \t\r\n\"'<>") {
		return errors.New("not an absolute https URL")
	}
	local := u.Hostname() == "127.0.0.1" || u.Hostname() == "localhost"
	if u.Scheme != "https" && !(u.Scheme == "http" && local) {
		return errors.New("must be an https URL")
	}
	return nil
}

func newServer(geoPath, asnPath, realIP string) (*server, error) {
	tmpl, err := template.New("").Funcs(template.FuncMap{"cfBeacon": func() string { return cfToken }}).ParseFS(templateFiles, "templates/*.html")
	if err != nil {
		return nil, err
	}
	w, err := parseWorld(worldBin)
	if err != nil {
		return nil, fmt.Errorf("map data: %w", err)
	}
	s := &server{
		world: w, placeLimit: placeRecords,
		tmpl: tmpl, csp: csp(), fonts: map[string][]byte{},
		geo: &mmdbFile{path: geoPath}, asn: &mmdbFile{path: asnPath}, risk: &mmdbFile{wantType: riskDBType, setting: "RISK_MMDB"}, asnf: &asnFile{},
		realIP: realIP, public: isPublic, share: true, origin: defaultOrigin,
		apiEx:   netip.MustParseAddr(apiExampleIP),
		started: time.Now(), now: time.Now, stats: newToolStats(),
	}
	for _, name := range []string{"geist-latin.woff2", "geist-mono-latin.woff2"} {
		b, err := fontFiles.ReadFile("static/fonts/" + name)
		if err != nil {
			return nil, err
		}
		s.fonts["/fonts/"+name] = b
	}
	// A missing or unreadable MMDB is not fatal: the page then shows dashes
	// and unknowns until check finds a readable file.
	s.geo.reload()
	s.asn.reload()
	sc := s.geo.stamp()
	s.scores.Store(&sc)
	s.buildCSP()
	if err := s.useMCP(defaultMCPURL); err != nil {
		return nil, err
	}
	return s, nil
}

// useASN sets the SQLite file of the ASN pages and loads it. A missing or
// unreadable file is not fatal: the ASN pages then answer 503 until check
// finds a readable file.
func (s *server) useASN(path string) {
	s.asnf.path = path
	s.asnf.onLoad = s.renderASNPages
	s.asnf.reload()
}

// useRisk sets the risk MMDB and opens it. A missing or unreadable file is not
// fatal: there is then no risk data until check finds a readable file.
func (s *server) useRisk(path string) {
	s.risk.path = path
	s.risk.reload()
}

// check opens the MMDBs again when their files changed and takes the
// scores from the new ip2geo file. A failed reload keeps what is in use (the
// readers and the scores) and logs one line per distinct error.
func (s *server) check() {
	if s.geo.reload() {
		sc := s.geo.stamp()
		s.scores.Store(&sc)
		s.startRanges() // in the background: the old ranges serve until the new ones are ready
	}
	s.asn.reload()
	s.risk.reload()
	s.asnf.reload()
}

func (s *server) watch(ctx context.Context) {
	t := time.NewTicker(reloadEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.check()
		}
	}
}

// Sent on every answer of the site (and so of the v4, v6 and r hosts, which
// nginx proxies here). HSTS covers the subdomains: every host we serve has
// HTTPS. The policy turns off browser features no page uses; the clipboard
// is not listed, since the copy buttons need it, and geolocation is left to
// the site's own pages (the "Use my location" button).
const (
	hstsValue      = "max-age=31536000; includeSubDomains"
	permissionsVal = "camera=(), microphone=(), geolocation=(self), payment=(), usb=(), browsing-topics=()"
)

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Strict-Transport-Security", hstsValue)
	h.Set("Permissions-Policy", permissionsVal)
	if s.trap(w, r) {
		return
	}
	if s.serveMCPHost(w, r) {
		return
	}
	p, post := r.URL.Path, r.Method == http.MethodPost
	isJSON := p == "/json" || strings.HasPrefix(p, "/json/")
	switch {
	case p == "/share": // takes POST only
		s.serveShare(w, r)
		return
	case p == fxLocPath && s.fixesOn(): // takes POST only; off, it is an unknown path
		s.serveFixLocation(w, r)
		return
	case post && p == fxAckPath && s.serveFixAck(w, r):
		return
	case post && p == fxPath && s.fixesOn():
		s.serveFix(w, r)
		return
	case post && p == "/":
		s.servePostHome(w, r)
		return
	case post && p == bulkPath:
		s.serveBulk(w, r)
		return
	case isJSON && (post || r.Method == http.MethodOptions):
		s.serveIPJSON(w, r)
		return
	case r.Method == http.MethodGet || r.Method == http.MethodHead:
	default:
		allow := "GET, HEAD"
		if p == "/" || p == bulkPath || p == "/json" || (p == fxPath && s.fixesOn()) {
			allow = "GET, HEAD, POST"
		}
		w.Header().Set("Allow", allow)
		plain(w, http.StatusMethodNotAllowed, "method not allowed\n")
		return
	}
	switch {
	case p == "/":
		w.Header().Set("Vary", "User-Agent")
		if isCLI(r) && s.serveCLIHome(w, r) {
			return
		}
		s.serveHome(w, r)
	case p == "/ip":
		s.serveIP(w, r)
	case p == "/json" || strings.HasPrefix(p, "/json/"):
		s.serveIPJSON(w, r)
	case p == "/ss":
		s.serveStatus(w, r)
	case p == "/resolver":
		s.serveResolver(w, r)
	case strings.HasPrefix(p, "/report/"):
		s.serveReport(w, r)
	case p == downloadPath:
		s.serveDownload(w, r)
	case p == bulkPath:
		s.serveBulk(w, r)
	case p == fxPath && s.fixesOn():
		s.serveFix(w, r)
	case p == apiPath:
		s.serveAPIPage(w, r)
	case p == comparePath:
		s.serveCompare(w, r)
	case p == blogPath || strings.HasPrefix(p, blogPath+"/"):
		s.serveBlog(w, r)
	case p == "/maxmind-alternative":
		w.Header().Set("Cache-Control", asnCache)
		to := comparePath
		if r.URL.RawQuery != "" {
			to += "?" + r.URL.RawQuery
		}
		w.Header().Set("Location", to)
		w.WriteHeader(http.StatusMovedPermanently)
	case p == "/llms.txt":
		s.serveLLMs(w, r)
	case p == openAPIPath:
		s.serveOpenAPI(w, r)
	case p == "/robots.txt":
		s.serveRobots(w, r)
	case strings.HasPrefix(p, "/sitemap") && s.serveSitemap(w, r):
	case p == "/api/honeypot" && s.serveHoneypot(w, r):
	case p == fxAPIPath && s.serveFixes(w, r):
	case s.serveRanges(w, r):
	case s.serveASN(w, r):
	case p == "/healthz":
		w.Header().Set("Cache-Control", "no-store")
		plain(w, http.StatusOK, "ok "+version+"\n")
	case serveIcon(w, r, p):
	case strings.HasPrefix(p, "/fonts/"):
		b, ok := s.fonts[p]
		if !ok {
			plain(w, http.StatusNotFound, "not found\n")
			return
		}
		h := w.Header()
		h.Set("Content-Type", "font/woff2")
		h.Set("Cache-Control", "public, max-age=31536000, immutable")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Content-Length", strconv.Itoa(len(b)))
		w.Write(b)
	case s.serveMoved(w, r):
	default:
		// Never cached: a shared cache must not answer a repeated probe (the trap paths) without us.
		w.Header().Set("Cache-Control", "no-store")
		plain(w, http.StatusNotFound, "not found\n")
	}
}

// lookupCache is the cache of a lookup page (/?<ip>): a browser keeps it 5
// minutes, a shared cache an hour (the risk data is rebuilt hourly). The same
// URL answers JSON to a command-line client (isCLI, no-store), and Cloudflare
// ignores Vary, so its cache rule for these pages must leave those clients out.
const lookupCache = "public, max-age=300, s-maxage=3600"

// serveHome answers "/": the visitor's own connection (no query), a lookup
// (the raw query is one address), the redirect of the lookup form (q=<address>)
// an AS number, a prefix (CIDR), or a name search, or the "bad" answer. Only a lookup page holds no visitor data, so only it
// may be cached.
func (s *server) serveHome(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Content-Security-Policy", s.csp)

	q := parseQuery(r.URL.RawQuery)
	code, input, cache := http.StatusOK, "", "public, max-age=300"
	title, desc, canon := "openipdata.org", "", ""
	var p panel
	var ld template.JS
	fill, res := false, false
	var visitor netip.Addr
	switch q.kind {
	case "redirect":
		h.Set("Cache-Control", cache)
		loc := "/"
		if q.addr.IsValid() {
			loc = "/?" + q.addr.String()
		}
		h.Set("Location", loc)
		w.WriteHeader(http.StatusFound)
		return
	case "prefix":
		h.Set("Cache-Control", cache)
		h.Set("Location", prefixHref(q.pfx))
		w.WriteHeader(http.StatusFound)
		return
	case "asn":
		if q.asn == "" { // 0 or out of range: the not-found page of the /as route
			s.serveNetwork(w, r, 0)
			return
		}
		h.Set("Cache-Control", cache)
		h.Set("Location", pagePath+q.asn)
		w.WriteHeader(http.StatusFound)
		return
	case "search":
		s.serveSearch(w, r, q)
		return
	case "bad":
		code, input, cache = http.StatusBadRequest, q.input, "no-store"
		p = panel{Title: "Lookup", Msg: badMsg}
	case "lookup":
		cache = lookupCache
		input = q.addr.String()
		title = input + " · openipdata.org"
		p = s.panelFor("Lookup", q.addr)
		if p.Msg == "" && s.fixesOn() {
			p.Fix = fxPath + "?ip=" + url.QueryEscape(input)
		}
	default: // the visitor: private data
		cache = "private, no-store"
		title, desc, canon = homeTitle, homeDesc, s.canon("/")
		ld = s.static().homeLD // the same for every visitor
		if a, ok := clientAddr(r, s.realIP); ok {
			visitor = a
			input = a.String()
			p = s.panelFor("Your connection", a)
			if i := slices.IndexFunc(p.Rows, func(r row) bool { return r.Own }); i >= 0 {
				p.Rows[i].Look = "/?" + a.String() // the visitor's address opens its lookup page
			}
			fill = s.addFill(&p, a)
			res = s.addDNS(&p)
			if p.Msg == "" {
				p.Hdr = s.requestHeaders(r) // the visitor's own headers, only back to the visitor
				p.Br = browserRowFor(r.UserAgent(), r.Header.Get("Sec-CH-UA"))
			}
			p.Share = s.shareOn() && p.Msg == ""             // a page view stores nothing; the button makes the report
			if p.Msg == "" && s.fixesOn() && s.fxPublic(a) { // not 6to4: nothing would be kept
				p.Fix = fxPath // the form starts with the visitor's own address: it is not put in a URL
				p.Geo = true
			}
		} else {
			p = panel{Title: "Your connection", Msg: "Address unknown"}
		}
	}
	sc := s.scores.Load()
	v := makeView(*sc)
	for i, m := range s.cardMarks(sc) {
		v.Cards[i].Delta, v.Cards[i].Up = m.Text, m.Up
	}
	v.Panel, v.Input, v.Title, v.Fill, v.Res = &p, input, title, fill, res
	v.Pnl = p.Copy
	if p.Msg == "" && (q.kind == "lookup" || q.kind == "visitor") {
		if na, ok := netAddr(q, r, s.realIP); ok {
			v.Net = s.netPanelFor(r.Context(), na)
		}
	}
	if p.Msg == "" && (q.kind == "lookup" || q.kind == "visitor") {
		if na, ok := netAddr(q, r, s.realIP); ok {
			v.Risk = s.riskPanelFor(na, p.conn, p.host)
		}
	}
	if p.Msg == "" {
		switch q.kind {
		case "lookup":
			v.API = s.apiPanelFor("/json/"+q.addr.String(), q.addr)
		case "visitor":
			v.API = s.apiPanelFor("/json", visitor)
		}
	}
	v.Home = q.kind == "visitor"
	if v.Home {
		v.Latest = blogLatest()
	}
	p.H2 = v.Home // the heading in the header is the page's h1
	share := p.Share
	v.Share, v.Geo = share, p.Geo
	v.Desc, v.Canon, v.LD = desc, canon, ld
	v.NoIndex = q.kind == "bad" || q.kind == "lookup"
	if fill || res || v.Pnl {
		h.Set("Content-Security-Policy", s.pageCSPGeo(fill, res, v.Pnl, share, v.Geo))
	}
	v.CSS = v.homeCSS()
	body, err := render(s.tmpl, "home.html", v)
	if err != nil {
		plain(w, http.StatusInternalServerError, "error\n")
		return
	}
	h.Set("Cache-Control", cache)
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(code)
	if r.Method != http.MethodHead {
		w.Write(body)
	}
}

// serveIP answers "/ip": the visitor's own address and a newline, nothing
// else, for the page to read from the names that have one address family only.
// Any site may read it (it is only the requester's own address). Never logged.
func (s *server) serveIP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Access-Control-Allow-Origin", "*")
	h.Set("Content-Type", "text/plain; charset=utf-8")
	h.Set("X-Content-Type-Options", "nosniff")
	code, body := http.StatusOK, "unknown\n"
	if a, ok := clientAddr(r, s.realIP); ok {
		body = a.String() + "\n"
		s.noteOther(r, a) // r=<report id>: the report gets this address when it is the other family's
	} else {
		code = http.StatusServiceUnavailable
	}
	h.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(code)
	if r.Method != http.MethodHead {
		w.Write([]byte(body))
	}
}

func plain(w http.ResponseWriter, code int, body string) {
	h := w.Header()
	h.Set("Content-Type", "text/plain; charset=utf-8")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(code)
	w.Write([]byte(body))
}

// validHeaderName allows letters, digits and "-" only.
func validHeaderName(n string) bool {
	for _, c := range n {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
			return false
		}
	}
	return true
}

// onOff reads an on/off setting: empty is the default, anything but on or off is an error.
func onOff(v string, def bool) (bool, error) {
	switch v {
	case "":
		return def, nil
	case "on":
		return true, nil
	case "off":
		return false, nil
	}
	return false, errors.New("must be on or off")
}

func fatal(name string, err error) {
	fmt.Fprintf(os.Stderr, "openipdata-site: %s: %v\n", name, err)
	os.Exit(2)
}

func main() {
	showVersion := flag.Bool("version", false, "print the version (the commit) and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return
	}
	listen := os.Getenv("LISTEN")
	if listen == "" {
		listen = "127.0.0.1:8080"
	}
	if _, port, err := net.SplitHostPort(listen); err != nil {
		fatal("LISTEN", err)
	} else if n, err := strconv.Atoi(port); err != nil || n < 0 || n > 65535 {
		fatal("LISTEN", errors.New("invalid port"))
	}
	mmdb := os.Getenv("GEO_MMDB")
	if mmdb == "" {
		mmdb = "/var/lib/openipdata-site/data/openipdata-org-ip2geo.mmdb"
	}
	if info, err := os.Stat(mmdb); err == nil && info.IsDir() {
		fatal("GEO_MMDB", errors.New("is a directory"))
	}
	asnDB := os.Getenv("ASN_MMDB")
	if asnDB == "" {
		asnDB = "/var/lib/openipdata-site/data/openipdata-org-ip2asn.mmdb"
	}
	if info, err := os.Stat(asnDB); err == nil && info.IsDir() {
		fatal("ASN_MMDB", errors.New("is a directory"))
	}
	riskDB := os.Getenv("RISK_MMDB")
	if riskDB == "" {
		riskDB = "/var/lib/openipdata-site/data/ip2risk.mmdb"
	}
	if info, err := os.Stat(riskDB); err == nil && info.IsDir() {
		fatal("RISK_MMDB", errors.New("is a directory"))
	}
	asnSQLite := os.Getenv("ASN_SQLITE")
	if asnSQLite == "" {
		asnSQLite = "/var/lib/openipdata-site/data/asn-openipdata.sqlite3"
	}
	if info, err := os.Stat(asnSQLite); err == nil && info.IsDir() {
		fatal("ASN_SQLITE", errors.New("is a directory"))
	}
	// Unset means X-Real-IP, so a new binary under an older unit still sees
	// the visitor behind nginx; set but empty means no header is trusted.
	realIP, isSet := os.LookupEnv("REAL_IP_HEADER")
	if !isSet {
		realIP = "X-Real-IP"
	}
	if realIP != "" && !validHeaderName(realIP) {
		fatal("REAL_IP_HEADER", errors.New("not a header name"))
	}
	if v := os.Getenv("TEST_IP"); v != "" {
		a, ok := parseAddr(v)
		if !ok {
			fatal("TEST_IP", errors.New("not an IP address"))
		}
		testAddr = a
		log.Printf("TEST_IP is set: a loopback request without the %s header is shown this address", realIP)
	}

	urls := map[string]string{"V4_URL": "https://v4.openipdata.org/", "V6_URL": "https://v6.openipdata.org/"}
	for _, name := range []string{"V4_URL", "V6_URL"} {
		if v, isSet := os.LookupEnv(name); isSet {
			urls[name] = v
		}
		if err := checkURL(urls[name]); err != nil {
			fatal(name, err)
		}
	}

	zone := os.Getenv("BEACON_ZONE") // off unless set: the row needs the DNS server and its certificate
	if err := checkZone(zone); zone != "" && err != nil {
		fatal("BEACON_ZONE", err)
	}
	redisAddr := os.Getenv("REDIS_ADDR")
	if redisAddr == "" {
		redisAddr = "127.0.0.1:6379"
	}
	if err := checkRedisAddr(redisAddr); err != nil {
		fatal("REDIS_ADDR", err)
	}

	// Before newServer: the page policies and the templates read it.
	// A bad value only switches the beacon off: a typo in the env file must
	// never stop the site (a restart of the live instance would loop) or make
	// the updater mark a good build bad.
	if v := os.Getenv("CF_ANALYTICS_TOKEN"); tokenRE.MatchString(v) {
		cfToken = v
	} else if v != "" {
		log.Printf("CF_ANALYTICS_TOKEN is not 32 lower-case hex characters: no analytics beacon")
	}

	shareOn, err := onOff(os.Getenv("SHARE"), true)
	if err != nil {
		fatal("SHARE", err)
	}
	origin := defaultOrigin
	if v := os.Getenv("SITE_ORIGIN"); v != "" {
		o, err := checkOrigin(v)
		if err != nil {
			fatal("SITE_ORIGIN", err)
		}
		origin = o
	}

	s, err := newServer(mmdb, asnDB, realIP)
	if err != nil {
		fatal("start", err)
	}
	s.useShare(shareOn, origin)
	s.useURLs(urls["V4_URL"], urls["V6_URL"])
	if v, isSet := os.LookupEnv("MCP_URL"); isSet {
		if err := s.useMCP(v); err != nil {
			fatal("MCP_URL", err)
		}
	}
	s.useBeacon(zone, redisAddr)
	s.useASN(asnSQLite)
	s.useRisk(riskDB)
	s.startRanges() // not in newServer, so a test builds the ranges itself and no goroutine races it
	s.useMaintenance(maintenanceFromEnv(os.Getenv))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go s.watch(ctx)
	hctx, hstop := context.WithCancel(context.Background())
	defer hstop()
	if s.hp != nil {
		go s.hp.run(hctx, s.redis) // stopped only after Shutdown, so the last flush has every hit
	}
	if s.fx != nil {
		go s.fx.run(hctx, s.redis) // same: the last flush has every row
	}

	if s.statsOn() {
		go s.stats.run(hctx, s.redis) // like the honeypot: stopped only after Shutdown
	} else {
		close(s.stats.done)
	}

	srv := &http.Server{
		Addr:              listen,
		Handler:           noTransform{s},
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second, // above keepalive_timeout in infra/site/nginx/upstream-*.conf
		MaxHeaderBytes:    16 << 10,
	}
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		fatal("LISTEN", err)
	}
	log.Printf("openipdata-site %s listening on %s, geo %s, asn %s, risk %s, asn data %s, real ip header %q", version, listen, mmdb, asnDB, riskDB, asnSQLite, realIP)
	done := make(chan struct{})
	go func() {
		<-ctx.Done()
		stop() // a second signal now kills the process at once
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		srv.Shutdown(sctx)
		hstop()
		close(done)
	}()
	if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
		fatal("serve", err)
	}
	<-done
	if s.hp != nil {
		<-s.hp.done // the last flush
	}
	<-s.stats.done
	if s.fx != nil {
		<-s.fx.done
	}
}
