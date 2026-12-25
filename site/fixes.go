package main

// Location reports (decided 2026-12-15, docs/decisions/location-fixes.md): a
// visitor can tell us where an address really is, from the browser's position
// (POST /fix/location, sent by geo.js) or by the form on /fix. The site only
// COLLECTS; the worker's build-geo-data reads the browser rows (layer 75-location-fixes). The flow is the honeypot's: new rows wait in memory, every minute
// they go to the Redis stream fx:rows in one pipelined batch, and the worker
// pulls them through GET /api/fixes and tells us to delete what it has stored
// (POST /api/fixes/ack). Off unless FIXES is on, MAINTENANCE_TOKEN is valid and Redis is set; off
// means no button, no link, and /fix, /fix/location and the endpoints answer
// as an unknown path.
//
// No full address is ever stored, logged or sent on: a row holds the /24 (IPv4)
// or /48 (IPv6) only. The reporter's own address is used in memory to look up
// our answer for it and to key the limits (the IPv4 address, or the IPv6 /48),
// and is dropped with the day. Nothing here puts an address, a position or a
// text into a log line or an error: counts only.

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"hash/fnv"
	"html/template"
	"log"
	"math"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	fxPath    = "/fix"          // the form
	fxLocPath = "/fix/location" // POST: the browser's position
	fxAPIPath = "/api/fixes"    // the worker reads the rows here
	fxAckPath = "/api/fixes/ack"

	fxStream     = "fx:rows"
	fxStreamCap  = "100000"           // MAXLEN ~ of the stream (a ring buffer)
	fxKeep       = 7 * 24 * time.Hour // rows older than this leave the stream (matters only when the worker is down)
	fxMaxRows    = 5000               // rows in memory between two flushes
	fxPageRows   = 5000               // rows of one GET /api/fixes
	fxMaxReps    = 50000              // reporters the limiter holds
	fxChunk      = 500                // XADD commands per pipeline
	fxFlushEvery = time.Minute
	fxFlushWait  = 5 * time.Second
	fxMaxJSON    = 4096 // longest row JSON read back from Redis

	fxPerMinute     = 1000 // rows admitted into the buffer in one clock minute, all reporters together
	fxBrowserPerDay = 10
	fxFormPerHour   = 5
	fxFormPerDay    = 20
	fxMaxAcc        = 100000 // metres; a worse reading is dropped
	fxCityMax       = 80     // runes
	fxNoteMax       = 200
	fxLocBody       = 1 << 10
	fxFormBody      = 8 << 10
	fxTitle         = "Wrong location? · openipdata.org"
)

var fxIDRE = regexp.MustCompile(`^[0-9]{1,15}-[0-9]{1,10}$`) // the worker's idPattern (hatchet/locationfixes)

// fixRow is one report as it is kept in Redis and served to the worker. The
// stream id is added when it is read back. Its pair is rawRow in
// hatchet/locationfixes/parse.go: change both together.
type fixRow struct {
	ID         string   `json:"id,omitempty"`
	Source     string   `json:"source"` // browser or form
	Prefix     string   `json:"prefix"` // the reported network, masked
	Own        bool     `json:"own"`    // the reporter's address is inside Prefix
	Lat        *float64 `json:"lat,omitempty"`
	Lon        *float64 `json:"lon,omitempty"`
	Acc        int      `json:"acc,omitempty"` // metres
	Country    string   `json:"country,omitempty"`
	City       string   `json:"city,omitempty"`
	Note       string   `json:"note,omitempty"`
	GeoCountry string   `json:"geo_country,omitempty"` // our own answer at that time
	GeoCity    string   `json:"geo_city,omitempty"`
	ASN        uint32   `json:"asn,omitempty"`
	Risk       []string `json:"risk,omitempty"`
	At         string   `json:"at"` // RFC 3339, UTC
}

// fxRep is what the limiter knows of one reporter today.
type fxRep struct {
	seen    []uint64 // browser: hashes of prefix and position already sent today
	browser int      // browser rows today
	form    int      // form rows today
	hour    int64    // the hour (unix hours) of formHour
	formHr  int      // form rows in that hour
}

type fixes struct {
	token [sha256.Size]byte // hash of the maintenance token, compared in constant time
	now   func() time.Time

	mu      sync.Mutex
	rows    []fixRow // waiting for the flush, oldest first
	dropped uint64   // rows lost: buffer full, over a limit, or a repeat
	refused uint64   // reporters refused because the limiter was full
	day     string   // UTC day of reps
	reps    map[string]*fxRep
	minute  int64 // the clock minute (unix minutes) of minuteN
	minuteN int   // rows admitted in that minute

	done chan struct{} // closed when run has made its last flush
}

// fixesOn reports whether the location reports are on.
func (s *server) fixesOn() bool { return s.fx != nil && s.redis != nil }

func plainNotFound(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	plain(w, http.StatusNotFound, "not found\n")
}

// ---------------------------------------------------------------- limits

// fxKey is the reporter of the limits: the IPv4 address, or the IPv6 /48 (a
// reporter can change its address inside its /64 at will, and often inside a /48).
func fxKey(a netip.Addr) string {
	a = a.Unmap()
	if a.Is4() {
		return a.String()
	}
	p, _ := a.Prefix(48)
	return p.String()
}

// fx6to4 is 2002::/16: a 6to4 address holds a whole IPv4 address in its /48, so
// no row may name one. The worker's public check (ipdata.PublicAddr in
// hatchet/ipdata) refuses it; the site's own check (isPublic) does not, and is
// otherwise the stricter one (it also refuses 192.88.99.0/24). Only for the
// location reports.
var fx6to4 = netip.MustParsePrefix("2002::/16")

// fxPublic is s.public plus what the worker refuses and the site does not.
func (s *server) fxPublic(a netip.Addr) bool { return s.public(a) && !fx6to4.Contains(a.Unmap()) }

// sameOrigin reports whether a browser request comes from our own pages
// (CSRF): Sec-Fetch-Site says same-origin; a browser without that header must
// send an Origin that is our origin (SITE_ORIGIN) or the host of the request.
func (s *server) sameOrigin(r *http.Request) bool {
	if v := r.Header.Get("Sec-Fetch-Site"); v != "" {
		return v == "same-origin"
	}
	o := r.Header.Get("Origin")
	if o == "" {
		return false
	}
	if o == s.origin {
		return true
	}
	u, err := url.Parse(o)
	return err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != "" && u.Host == r.Host && u.Path == "" && u.User == nil
}

// roll clears the limiter when the UTC day has changed. The caller holds mu.
func (f *fixes) roll(now time.Time) {
	if d := now.UTC().Format("20060102"); d != f.day {
		f.day, f.reps = d, map[string]*fxRep{}
	}
}

// rep returns the entry of a reporter, made when it is new. When the limiter
// is full one other entry is forgotten (counted), so that many addresses can
// never shut new visitors out until the next day. The caller holds mu.
func (f *fixes) rep(key string) *fxRep {
	r := f.reps[key]
	if r == nil {
		if len(f.reps) >= fxMaxReps {
			for k := range f.reps {
				delete(f.reps, k)
				break
			}
			f.refused++
		}
		r = &fxRep{}
		f.reps[key] = r
	}
	return r
}

// push queues a row for the next flush. The caller holds mu.
func (f *fixes) push(row fixRow) {
	if len(f.rows) >= fxMaxRows {
		f.dropped++
		return
	}
	f.rows = append(f.rows, row)
}

// perMinute says one more row may go into the buffer in this clock minute (at
// most fxPerMinute in all); over that the row is dropped and counted. The caller holds mu.
func (f *fixes) perMinute(now time.Time) bool {
	if m := now.Unix() / 60; m != f.minute {
		f.minute, f.minuteN = m, 0
	}
	if f.minuteN >= fxPerMinute {
		f.dropped++
		return false
	}
	f.minuteN++
	return true
}

// admitBrowser says whether a browser report may be taken: once per reporter,
// prefix and rounded position a day, and at most fxBrowserPerDay a day. A
// refusal is a drop (the browser still gets its 204).
func (f *fixes) admitBrowser(key string, h uint64) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := f.now()
	f.roll(now)
	r := f.rep(key)
	switch {
	case slices.Contains(r.seen, h):
		return false // a repeat: not counted as lost
	case r.browser >= fxBrowserPerDay:
		f.dropped++
		return false
	case !f.perMinute(now): // last, so a refused request never takes a slot
		return false
	}
	r.seen = append(r.seen, h)
	r.browser++
	return true
}

// admitForm says whether a form report may be taken: fxFormPerHour in a clock
// hour and fxFormPerDay a day per reporter. false = answer 429.
func (f *fixes) admitForm(key string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := f.now()
	f.roll(now)
	r := f.rep(key)
	if hr := now.Unix() / 3600; r.hour != hr {
		r.hour, r.formHr = hr, 0
	}
	if r.formHr >= fxFormPerHour || r.form >= fxFormPerDay || !f.perMinute(now) {
		return false
	}
	r.formHr++
	r.form++
	return true
}

// add queues a row.
func (f *fixes) add(row fixRow) {
	f.mu.Lock()
	f.push(row)
	f.mu.Unlock()
}

// ---------------------------------------------------------------- rows

// fxMask is the network a report keeps: the /24 of an IPv4 address, the /48 of an IPv6 one.
func fxMask(a netip.Addr) netip.Prefix {
	a = a.Unmap()
	bits := 24
	if a.Is6() {
		bits = 48
	}
	p, _ := a.Prefix(bits)
	return p
}

// fxTarget reads the network a form names: an address (masked to /24 or /48),
// or a prefix, masked, from /8 to /24 (IPv4) or /19 to /48 (IPv6); a longer one
// is cut to /24 or /48. Anything else is not a target.
func fxTarget(v string) (netip.Prefix, bool) {
	v = strings.TrimSpace(v)
	if v == "" || len(v) > 64 {
		return netip.Prefix{}, false
	}
	if !strings.Contains(v, "/") {
		a, ok := parseAddr(v)
		if !ok {
			return netip.Prefix{}, false
		}
		return fxMask(a), true
	}
	p, err := netip.ParsePrefix(v)
	if err != nil || p.Addr().Is4In6() {
		return netip.Prefix{}, false
	}
	a, bits := p.Addr(), p.Bits()
	lo, hi := 8, 24
	if a.Is6() {
		lo, hi = 19, 48
	}
	if bits < lo {
		return netip.Prefix{}, false
	}
	m, _ := a.Prefix(min(bits, hi))
	return m, true
}

// fxCoord rounds a coordinate to 2 decimals (about 1 km); -0 becomes 0.
func fxCoord(v float64) float64 {
	v = math.Round(v*100) / 100
	if v == 0 {
		return 0
	}
	return v
}

var (
	fxV4Text = regexp.MustCompile(`[0-9]{1,3}(?:\.[0-9]{1,3}){3}`) // an IPv4 address anywhere, glued to other text or not
	fxHexRun = regexp.MustCompile(`[0-9A-Fa-f:.]+`)                // where an IPv6 address can be
)

// fxIsV6 says t is a whole IPv6 address (not "::" alone).
func fxIsV6(t string) bool {
	if strings.Count(t, ":") < 2 || !strings.ContainsAny(t, "0123456789abcdefABCDEF") {
		return false
	}
	a, err := netip.ParseAddr(t)
	return err == nil && a.Is6()
}

// fxScrubV6 replaces every IPv6 address inside s, also one glued to hex letters
// or digits before it ("cafe2001:db8::1") or followed by a port or a bracket.
// In each run of hex characters, colons and dots it takes, from the left, the
// longest piece that is an address. The runs are short: the text is cut first.
func fxScrubV6(s string) string {
	return fxHexRun.ReplaceAllStringFunc(s, func(run string) string {
		if strings.Count(run, ":") < 2 {
			return run
		}
		var b strings.Builder
		for i := 0; i < len(run); {
			n := 0
			if run[i] != '.' {
				for j := len(run); j > i+1; j-- {
					if fxIsV6(run[i:j]) {
						n = j - i
						break
					}
				}
			}
			if n > 0 {
				b.WriteString("[ip]")
				i += n
			} else {
				b.WriteByte(run[i])
				i++
			}
		}
		return b.String()
	})
}

// fxText cleans a free text of a form: valid UTF-8, line breaks as spaces,
// control and format characters (the invisible ones that could split an
// address) removed, runs of white space one space, cut to max runes, then every
// IPv4 and IPv6 address in it replaced by [ip], whatever it is glued to (no
// address is kept).
func fxText(s string, max int) string {
	s = strings.ToValidUTF8(s, "")
	s = strings.Map(func(r rune) rune {
		switch {
		case r == '\t' || r == '\n' || r == '\r':
			return ' '
		case unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029' || r == utf8.RuneError:
			// U+FFFD too: the worker refuses it (textOrAbsent)
			return -1
		}
		return r
	}, s)
	s = clip(strings.Join(strings.Fields(s), " "), max)
	s = fxV4Text.ReplaceAllString(fxScrubV6(s), "[ip]")
	return clip(strings.Join(strings.Fields(s), " "), max)
}

// fixRiskCollectors are the names of the risk file's "skipped" list (the flags the collector could
// not read) behind the flags tor, vpn, relay and proxy, which the location layer of the build filters on.
// hosting never appears there (the collect fails instead) and a cloud provider that failed is not
// written to the file at all, so a cloud address can then come out clean (a known gap).
var fixRiskCollectors = []string{"proxy", "relay", "tor", "vpn"}

// fixRisk are the flags the risk file says are true for the address, sorted. The flag "unknown"
// is added (among the real ones) when the answer is not a complete "no": the risk file is not
// loaded, the lookup failed, or the file's skipped list holds tor, vpn, relay or proxy. A clean lookup with every one of those collectors present gives none, so no
// flag means clean for a row written from now on. The names tor, vpn, relay, proxy, hosting, cloud and
// unknown are read by hatchet/geo/locationfixes.go (fixRiskSkip, fixRiskUnknown); keep them equal.
func (s *server) fixRisk(a netip.Addr) []string {
	rec, st := s.riskCheck(a)
	unknown := st == riskUnknown
	if !unknown {
		skipped := s.risk.skipped()
		for _, name := range fixRiskCollectors {
			if skipped[name] {
				unknown = true
			}
		}
	}
	var f []string
	for _, c := range []struct {
		name string
		on   bool
	}{
		{"abuse", rec.Abuse}, {"attacker", rec.Attacker}, {"botnet", rec.Botnet || rec.BotnetFamily != ""},
		{"cloud", rec.CloudProvider != ""}, {"hosting", rec.Hosting}, {"proxy", rec.Proxy}, {"relay", rec.Relay}, {"spam", rec.Spam},
		{"tor", rec.Tor || rec.TorExit}, {"unannounced", rec.Unannounced}, {"unknown", unknown}, {"vpn", rec.VPN},
	} {
		if c.on {
			f = append(f, c.name)
		}
	}
	return f
}

// fixInfo adds our own answer for the address a to the row: country, city, network, risk flags.
func (s *server) fixInfo(row *fixRow, a netip.Addr) {
	var g geoRecord
	if s.geo.lookup(a, &g); codeSlot(g.CountryCode) >= 0 {
		row.GeoCountry = g.CountryCode
	}
	row.GeoCity = clip(g.CityName, 120)
	var n asnRecord
	if _, ok := s.asn.lookup(a, &n); ok {
		if v, err := strconv.ParseUint(n.ASN, 10, 32); err == nil {
			row.ASN = uint32(v)
		}
	}
	row.Risk = s.fixRisk(a)
}

// ---------------------------------------------------------------- the browser's position

// fxFloat reads one number of a form field: finite, at most 32 characters.
func fxFloat(f url.Values, k string) (float64, bool) {
	v := f[k]
	if len(v) != 1 || v[0] == "" || len(v[0]) > 32 {
		return 0, false
	}
	x, err := strconv.ParseFloat(v[0], 64)
	if err != nil || math.IsNaN(x) || math.IsInf(x, 0) {
		return 0, false
	}
	return x, true
}

// serveFixLocation answers POST /fix/location: 204 for a taken, a repeated or
// a dropped position, 400 for a bad body or a visitor without a public address,
// 403 without the X-Fix header (a page of another site cannot send it without
// a CORS preflight, which the site never allows), 404 when the reports are off.
func (s *server) serveFixLocation(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	if !s.fixesOn() {
		plainNotFound(w)
		return
	}
	if r.Method != http.MethodPost {
		h.Set("Allow", "POST")
		plain(w, http.StatusMethodNotAllowed, "method not allowed\n")
		return
	}
	if r.Header.Get("X-Fix") != "1" || !s.sameOrigin(r) {
		plain(w, http.StatusForbidden, "forbidden\n")
		return
	}
	r.Body = http.MaxBytesReader(serverWriter(w), r.Body, fxLocBody)
	if err := r.ParseForm(); err != nil {
		plain(w, http.StatusBadRequest, "bad request\n")
		return
	}
	lat, ok1 := fxFloat(r.PostForm, "lat")
	lon, ok2 := fxFloat(r.PostForm, "lon")
	acc, ok3 := fxFloat(r.PostForm, "acc")
	a, ok4 := clientAddr(r, s.realIP)
	if !ok1 || !ok2 || !ok3 || !ok4 || lat < -90 || lat > 90 || lon < -180 || lon > 180 || acc < 0 || !s.public(a) {
		plain(w, http.StatusBadRequest, "bad request\n")
		return
	}
	lat, lon = fxCoord(lat), fxCoord(lon)
	metres := int(math.Max(1, math.Ceil(acc)))
	if (lat == 0 && lon == 0) || acc > fxMaxAcc || !s.fxPublic(a) {
		w.WriteHeader(http.StatusNoContent) // 0,0 is the default of a broken device; a reading this loose says nothing; a 6to4 address holds an IPv4 one
		return
	}
	pfx := fxMask(a)
	hs := fnv.New64a()
	hs.Write([]byte(pfx.String() + "|" + strconv.FormatFloat(lat, 'f', 2, 64) + "|" + strconv.FormatFloat(lon, 'f', 2, 64)))
	if s.fx.admitBrowser(fxKey(a), hs.Sum64()) {
		row := fixRow{Source: "browser", Prefix: pfx.String(), Own: true, Lat: &lat, Lon: &lon, Acc: metres, At: s.fx.now().UTC().Format(time.RFC3339)}
		s.fixInfo(&row, a)
		s.fx.add(row)
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---------------------------------------------------------------- the form page

// fixCountry is one option of the country select.
type fixCountry struct{ Code, Name string }

type fixView struct {
	pageBase
	Sent                    bool   // the thanks, after a good post
	Msg                     string // one short message above the form
	IP, Country, City, Note string
	Countries               []fixCountry
}

var fixPageCSS = template.CSS(styleCSS + rowsCSS + formCSS)

// fixGeoCSS is the style of the /fix page with the "Use my location" button:
// the button parts the visitor's own page shares (btnCSS).
var fixGeoCSS = template.CSS(styleCSS + rowsCSS + formCSS + btnCSS)

// fixCountries is the country list of the site (the countries of the ASN
// data), by name.
func fixCountries(d *asnData) []fixCountry {
	out := make([]fixCountry, 0, len(d.countries))
	for _, c := range d.countries {
		out = append(out, fixCountry{c.cc, c.name})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].Code < out[j].Code
	})
	return out
}

func (s *server) renderFix(w http.ResponseWriter, r *http.Request, code int, v *fixView) {
	v.pageBase = pageBase{HeadJS: template.JS(headJS), ThemeJS: template.JS(themeJS), CSS: fixPageCSS, Title: fxTitle, NoIndex: true}
	csp := s.csp
	if v.Sent {
		v.CSS = template.CSS(styleCSS) // the thanks has no rows and no form
	} else if a, ok := clientAddr(r, s.realIP); ok && s.fxPublic(a) { // the visitor's own network, whatever the ip field says; not 6to4: nothing would be kept
		v.Geo, v.GeoJS, v.CSS = true, template.JS(geoJS), fixGeoCSS
		csp = s.cspGeo
	}
	body, err := render(s.tmpl, "fix.html", v)
	if err != nil {
		plain(w, http.StatusInternalServerError, "error\n")
		return
	}
	pageHeaders(w.Header(), csp)
	w.Header().Set("Cache-Control", "no-store")
	writeBody(w, r, code, "text/html; charset=utf-8", body)
}

// serveFix answers GET and POST /fix.
func (s *server) serveFix(w http.ResponseWriter, r *http.Request) {
	if !s.fixesOn() {
		plainNotFound(w)
		return
	}
	if r.Method == http.MethodPost && !s.sameOrigin(r) {
		plain(w, http.StatusForbidden, "forbidden\n")
		return
	}
	d := s.asnf.data()
	if d == nil {
		s.notLoaded(w, r)
		return
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		v := &fixView{Countries: fixCountries(d)}
		q := r.URL.Query()
		if q.Get("sent") == "1" {
			v.Sent = true
		} else {
			v.IP = s.fixPrefill(r, q.Get("ip"))
		}
		s.renderFix(w, r, http.StatusOK, v)
	case http.MethodPost:
		s.fixPost(w, r, d)
	default:
		w.Header().Set("Allow", "GET, HEAD, POST")
		plain(w, http.StatusMethodNotAllowed, "method not allowed\n")
	}
}

// fixPrefill is the address or prefix the form starts with: the one in ?ip= when it
// is valid, else the visitor's own address (this page is never cached).
func (s *server) fixPrefill(r *http.Request, v string) string {
	v = strings.TrimSpace(v)
	if len(v) <= 64 {
		if a, ok := parseAddr(v); ok {
			return a.String()
		}
		if p, err := netip.ParsePrefix(v); err == nil && !p.Addr().Is4In6() {
			return p.String()
		}
	}
	if a, ok := clientAddr(r, s.realIP); ok && s.public(a) {
		return a.String()
	}
	return ""
}

// fixPost takes a form report: a good one answers 303 to /fix?sent=1; a bad
// field shows the form again (400) with the values kept; over the limits it
// answers 429.
func (s *server) fixPost(w http.ResponseWriter, r *http.Request, d *asnData) {
	r.Body = http.MaxBytesReader(serverWriter(w), r.Body, fxFormBody)
	if err := r.ParseForm(); err != nil {
		var mb *http.MaxBytesError
		if errors.As(err, &mb) {
			plain(w, http.StatusRequestEntityTooLarge, "request too large\n")
		} else {
			plain(w, http.StatusBadRequest, "bad request\n")
		}
		return
	}
	f := r.PostForm
	v := &fixView{Countries: fixCountries(d),
		IP: clip(f.Get("ip"), 64), Country: f.Get("country"), City: clip(f.Get("city"), fxCityMax), Note: clip(f.Get("note"), fxNoteMax)}
	pfx, ok := fxTarget(f.Get("ip"))
	switch {
	case !ok || !s.fxPublic(pfx.Addr()):
		v.Msg = "Not a public IP address or prefix"
	case !slices.ContainsFunc(v.Countries, func(c fixCountry) bool { return c.Code == v.Country }):
		v.Msg = "Choose a country"
	}
	if v.Msg != "" {
		s.renderFix(w, r, http.StatusBadRequest, v)
		return
	}
	a, known := clientAddr(r, s.realIP)
	key := "?" // every reporter whose address is unknown shares one entry
	if known {
		key = fxKey(a)
	}
	if !s.fx.admitForm(key) {
		v.Msg = "Too many reports. Try again later."
		s.renderFix(w, r, http.StatusTooManyRequests, v)
		return
	}
	row := fixRow{Source: "form", Prefix: pfx.String(), Own: known && pfx.Contains(a), Country: v.Country,
		City: fxText(f.Get("city"), fxCityMax), Note: fxText(f.Get("note"), fxNoteMax), At: s.fx.now().UTC().Format(time.RFC3339)}
	s.fixInfo(&row, pfx.Addr())
	s.fx.add(row)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Location", fxPath+"?sent=1")
	w.WriteHeader(http.StatusSeeOther)
}

// ---------------------------------------------------------------- flush

// flush writes the waiting rows to Redis (XADD, in pipelines of fxChunk) and
// trims what is older than fxKeep. A chunk that fails stays in memory, ahead of
// the newer rows, up to fxMaxRows. One log line, counts only.
func (f *fixes) flush(c *redisClient) {
	f.mu.Lock()
	f.roll(f.now())
	rows, dropped, refused := f.rows, f.dropped, f.refused
	f.rows, f.dropped, f.refused = nil, 0, 0
	f.mu.Unlock()

	sent := 0
	for sent < len(rows) {
		n := min(len(rows)-sent, fxChunk)
		cmds := make([][]string, 0, n)
		for _, row := range rows[sent : sent+n] {
			b, err := json.Marshal(row)
			if err != nil || len(b) > fxMaxJSON { // too long to read back: dropped (cannot happen with the caps on the texts)
				dropped++
				continue
			}
			cmds = append(cmds, []string{"XADD", fxStream, "MAXLEN", "~", fxStreamCap, "*", "r", string(b)})
		}
		if len(cmds) > 0 {
			if _, err := c.pipeline(fxFlushWait, redisMaxValue, cmds); err != nil {
				break
			}
		}
		sent += n
	}
	if sent < len(rows) { // Redis did not take them: keep them for the next minute
		f.mu.Lock()
		keep := append(rows[sent:], f.rows...)
		if len(keep) > fxMaxRows {
			dropped += uint64(len(keep) - fxMaxRows)
			keep = keep[:fxMaxRows]
		}
		f.rows = keep
		f.mu.Unlock()
	}
	old := strconv.FormatInt(f.now().Add(-fxKeep).UnixMilli(), 10)
	c.pipeline(fxFlushWait, redisMaxValue, [][]string{{"XTRIM", fxStream, "MINID", old}})
	if dropped+refused > 0 {
		log.Printf("fixes: dropped %d, refused %d", dropped, refused)
	}
}

// run flushes every minute until ctx ends, then once more, then closes done.
func (f *fixes) run(ctx context.Context, c *redisClient) {
	defer close(f.done)
	t := time.NewTicker(fxFlushEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			f.flush(c)
			return
		case <-t.C:
			f.flush(c)
		}
	}
}

// ---------------------------------------------------------------- the collector

func fxJSON(w http.ResponseWriter, r *http.Request, code int, v any) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	b, _ := json.Marshal(v)
	writeBody(w, r, code, "application/json", append(b, '\n'))
}

// validRow says a row read back from Redis is one we wrote.
func (f *fixRow) valid() bool {
	if f.Source != "browser" && f.Source != "form" {
		return false
	}
	p, err := netip.ParsePrefix(f.Prefix)
	if err != nil || p != p.Masked() || p.String() != f.Prefix {
		return false
	}
	_, err = time.Parse(time.RFC3339, f.At)
	return err == nil
}

// serveFixes answers GET /api/fixes[?after=<id>]: the rows after that stream
// id, oldest first, at most fxPageRows, and whether more follow. It returns
// false (the caller then answers as for any unknown path) unless the reports
// are on and the token is right.
func (s *server) serveFixes(w http.ResponseWriter, r *http.Request) bool {
	if !s.fixesOn() || (r.Method != http.MethodGet && r.Method != http.MethodHead) || !bearer(r, &s.fx.token) {
		return false
	}
	start := "-"
	q, err := url.ParseQuery(r.URL.RawQuery)
	if a := q.Get("after"); err != nil || (a != "" && !fxIDRE.MatchString(a)) {
		fxJSON(w, r, http.StatusBadRequest, map[string]string{"error": "bad after"})
		return true
	} else if a != "" {
		start = "(" + a
	}
	// One more than a page, to know whether another page follows.
	res, err := s.redis.pipeline(fxFlushWait, fxMaxJSON, [][]string{{"XRANGE", fxStream, start, "+", "COUNT", strconv.Itoa(fxPageRows + 1)}})
	if err != nil || len(res) != 1 || res[0].kind != '*' {
		fxJSON(w, r, http.StatusServiceUnavailable, struct{}{})
		return true
	}
	ents := res[0].arr
	more := len(ents) > fxPageRows
	if more {
		ents = ents[:fxPageRows]
	}
	rows := []fixRow{}
	for _, e := range ents {
		if e.kind != '*' || len(e.arr) == 0 || !fxIDRE.MatchString(e.arr[0].text) {
			continue // no id to answer with
		}
		// An entry that is not a valid row (or has a strange shape) is sent with its id
		// only: the worker counts it as bad and still acks past it, so it cannot block the stream.
		row := fixRow{ID: e.arr[0].text}
		if len(e.arr) == 2 && e.arr[1].kind == '*' {
			fl := e.arr[1].arr
			for i := 0; i+1 < len(fl); i += 2 {
				if fl[i].text != "r" {
					continue
				}
				var got fixRow
				if json.Unmarshal([]byte(fl[i+1].text), &got) == nil && got.valid() {
					got.ID = row.ID
					row = got
				}
				break
			}
		}
		rows = append(rows, row)
	}
	fxJSON(w, r, http.StatusOK, struct {
		Rows []fixRow `json:"rows"`
		More bool     `json:"more"`
	}{rows, more})
	return true
}

// serveFixAck answers POST /api/fixes/ack (body upto=<id>): it deletes every
// row up to and including that stream id and answers how many went. Like
// serveFixes it returns false unless the reports are on and the token is right.
func (s *server) serveFixAck(w http.ResponseWriter, r *http.Request) bool {
	if !s.fixesOn() || r.Method != http.MethodPost || !bearer(r, &s.fx.token) {
		return false
	}
	r.Body = http.MaxBytesReader(serverWriter(w), r.Body, fxLocBody)
	if err := r.ParseForm(); err != nil {
		fxJSON(w, r, http.StatusBadRequest, map[string]string{"error": "bad request"})
		return true
	}
	upto := r.PostForm.Get("upto")
	ms, seq, ok := strings.Cut(upto, "-")
	n1, e1 := strconv.ParseUint(ms, 10, 64)
	n2, e2 := strconv.ParseUint(seq, 10, 64)
	if !fxIDRE.MatchString(upto) || !ok || e1 != nil || e2 != nil {
		fxJSON(w, r, http.StatusBadRequest, map[string]string{"error": "bad upto"})
		return true
	}
	next := strconv.FormatUint(n1, 10) + "-" + strconv.FormatUint(n2+1, 10)
	res, err := s.redis.pipeline(fxFlushWait, redisMaxValue, [][]string{{"XTRIM", fxStream, "MINID", next}})
	if err != nil || len(res) != 1 || res[0].kind != ':' {
		fxJSON(w, r, http.StatusServiceUnavailable, struct{}{})
		return true
	}
	n, _ := strconv.Atoi(res[0].text)
	fxJSON(w, r, http.StatusOK, struct {
		Deleted int `json:"deleted"`
	}{n})
	return true
}
