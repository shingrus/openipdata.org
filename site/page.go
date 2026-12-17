package main

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"html/template"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// The styles, inlined into every page. Each page carries only the parts it
// uses: style.css (all pages), map.css (a page with a map), live.css (the copy
// buttons and the rows with links: a home, lookup or shared report page whose
// panel has an address), visitor.css (the Share and Headers buttons, the
// Browser, other-family and DNS rows: the visitor's own page), acc.css (the
// Accuracy panel: home and lookup pages), net.css and api.css (the Network and
// API panels, where they are), asn.css (tables and lists: ASN, prefix
// and search pages) and band.css (the name band and its cells: only a
// page with a place block, after asn.css and before place.css and net.css). cssText drops comments and line breaks once at start.
//
//go:embed static/style.css
var styleSrc string

//go:embed static/live.css
var liveSrc string

//go:embed static/acc.css
var accSrc string

//go:embed static/map.css
var mapSrc string

//go:embed static/visitor.css
var visitorSrc string

//go:embed static/net.css
var netSrc string

//go:embed static/api.css
var apiSrc string

//go:embed static/db.css
var dbSrc string

//go:embed static/place.css
var placeSrc string

//go:embed static/conn.css
var connSrc string

//go:embed static/rows.css
var rowsSrc string

//go:embed static/pf.css
var pfSrc string

//go:embed static/risk.css
var riskSrc string

//go:embed static/fixlink.css
var fixLinkSrc string

//go:embed static/form.css
var formSrc string

//go:embed static/btn.css
var btnSrc string

var (
	styleCSS   = cssText(styleSrc)
	liveCSS    = cssText(liveSrc)
	accCSS     = cssText(accSrc)
	asnCSS     = cssText(asnSrc)
	bandCSS    = cssText(bandSrc)
	mapCSS     = cssText(mapSrc)
	visitorCSS = cssText(visitorSrc)
	netCSS     = cssText(netSrc)
	apiCSS     = cssText(apiSrc)
	dbCSS      = cssText(dbSrc)
	placeCSS   = cssText(placeSrc)
	connCSS    = cssText(connSrc)
	rowsCSS    = cssText(rowsSrc)
	pfCSS      = cssText(pfSrc)
	riskCSS    = cssText(riskSrc)
	fixLinkCSS = cssText(fixLinkSrc)
	formCSS    = cssText(formSrc)
	btnCSS     = cssText(btnSrc)
)

// homeCSS is the style of a home or lookup page: only the parts this view
// shows. Call it when the view is complete.
func (v *view) homeCSS() template.CSS {
	css := styleCSS
	if p := v.Panel; p != nil {
		if p.Msg == "" { // a full panel: the place block and the rows
			css += placeCSS + connCSS + rowsCSS
		}
		if p.Map != "" {
			css += mapCSS
		}
		if p.Copy {
			css += liveCSS
		}
		if p.Share || p.Br != nil || p.Geo || v.Fill || v.Res {
			css += btnCSS + visitorCSS
		}
		if p.Fix != "" {
			css += fixLinkCSS
		}
	}
	css += accCSS
	if v.Net != nil || v.Home {
		css += netCSS // .cells: the Network panel and the Database panel
	}
	if v.Risk != nil {
		css += riskCSS
	}
	if v.API != nil {
		css += apiCSS
	}
	if v.Home {
		css += dbCSS
	}
	return template.CSS(css)
}

var cssComment = regexp.MustCompile(`(?s)/\*.*?\*/`)

// cssText is a stylesheet without its comments, line breaks and the white
// space around them (the files are written one rule a line, so nothing else
// needs a space).
func cssText(src string) string {
	var b strings.Builder
	for _, l := range strings.Split(cssComment.ReplaceAllString(src, ""), "\n") {
		b.WriteString(strings.TrimSpace(l))
	}
	return b.String()
}

// The only scripts of the page: static/head.js (saved theme, browser bar
// colour), static/theme.js (theme button, the / key), static/fill.js (fills the
// row of the other address family, see home.html; it sits at the end of the
// body), static/resolver.js (fills the DNS row, after fill.js), static/panel.js
// (the copy buttons, last but one; only on a page that has them) and
// static/share.js (the Share button; only on the visitor's own page) and
// static/geo.js (the "Use my location" button, last; only on the visitor's own page and the /fix form page, when the location reports are on and the visitor's own address is public).
// They are put into the page inline, and their sha256 goes into the CSP, so
// both use the very same string from scriptText(). Never built from request
// data.
//
//go:embed static/asn.css
var asnSrc string

//go:embed static/band.css
var bandSrc string

//go:embed static/head.js
var headSrc string

//go:embed static/theme.js
var themeSrc string

//go:embed static/fill.js
var fillSrc string

//go:embed static/resolver.js
var resolverSrc string

//go:embed static/panel.js
var panelSrc string

//go:embed static/share.js
var shareSrc string

//go:embed static/chart.js
var chartSrcJS string

//go:embed static/geo.js
var geoSrc string

var headJS, themeJS, fillJS, resolverJS, panelJS, shareJS = scriptText("head.js", headSrc), scriptText("theme.js", themeSrc), scriptText("fill.js", fillSrc), scriptText("resolver.js", resolverSrc), scriptText("panel.js", panelSrc), scriptText("share.js", shareSrc)

// geoJS is the script of the "Use my location" button (static/geo.js).
var geoJS = scriptText("geo.js", geoSrc)

// chartJS is the hover cursor of the score history chart (static/chart.js); a
// page puts it in only when it shows the chart, and withChartCSP adds its hash.
var chartJS = scriptText("chart.js", chartSrcJS)

// withChartCSP adds the hash of chart.js to the script-src of a policy.
func withChartCSP(csp string) string {
	return strings.Replace(csp, "script-src ", "script-src "+scriptHash(chartJS)+" ", 1)
}

// scriptText returns the text that goes between <script> and </script>: the file
// without its first comment line, without every line that is only a // comment,
// without the white space around each line and without empty lines. The line
// breaks that stay keep automatic semicolon insertion as it is, which is why a
// comment never follows code on its line (a // inside a string or a regular
// expression is not at the start of a line, so it is safe). An empty file (or
// one with only comments) stops the program at start.
func scriptText(name, src string) string {
	if strings.HasPrefix(src, "//") {
		_, src, _ = strings.Cut(src, "\n")
	}
	var b strings.Builder
	for _, l := range strings.Split(src, "\n") {
		if l = strings.TrimSpace(l); l == "" || strings.HasPrefix(l, "//") {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(l)
	}
	if b.Len() == 0 {
		panic("static/" + name + " has no code")
	}
	return b.String()
}

const dash = "—"

type card struct {
	Num, Label, Bar string
	Pct             bool
	Delta           string // change in about a week ("+0.2"); empty = none (unknown or 0.0)
	Up              bool   // Delta is a gain: green; a drop is muted
}

// pageBase is what every page has: the header, the lookup bar and the scripts.
type pageBase struct {
	HeadJS, ThemeJS template.JS
	Fill            bool // the page has a row for fillJS to fill
	FillJS          template.JS
	Res             bool // the page has the DNS row for resolverJS to fill
	ResJS           template.JS
	Pnl             bool // the page has copy buttons for panelJS
	PnlJS           template.JS
	Share           bool // the page has the Share button for shareJS (after panelJS)
	ShareJS         template.JS
	Geo             bool // the page has the "Use my location" button for geoJS (the visitor's own page and the /fix form page, location reports on, own public address)
	GeoJS           template.JS
	ChartJS         template.JS // hover cursor of the score history chart; empty = no script
	CSS             template.CSS
	Title           string      // the page title
	Desc            string      // meta description; empty = no tag
	LD              template.JS // JSON-LD data block of the head (download page), or empty
	Canon           string      // absolute canonical URL of an indexable page; empty = no tag
	Input           string      // lookup bar value
	NoIndex         bool        // lookup, search and error pages: robots noindex
	Article         bool        // a blog post: og:type article (any other indexable page is a website)
	Home            bool        // the visitor's own page: the heading in the header and the Database panel
}

type view struct {
	pageBase
	Cards       []card
	Probes      string
	Updated     bool
	UpdatedISO  string
	UpdatedText string
	Latest      *blogPost // the newest blog post: the last line of the Database panel; nil = none
	Rebuilt     string    // age of the loaded geo database ("5 hours ago") or a dash: the Database panel
	Panel       *panel
	Net         *netPanel  // the Network panel (visitor and lookup pages with the network in the ASN data)
	Risk        *riskPanel // the Risk panel, after the Network panel; nil = none
	API         *apiPanel  // the API panel below the Network panel; nil = none
}

// fmtPct returns the number with one decimal, or false when v is missing,
// NaN or outside 0..100.
func fmtPct(v float64) (string, bool) {
	if math.IsNaN(v) || v < 0 || v > 100 {
		return dash, false
	}
	v = math.Abs(v) // turns -0 into 0
	return strconv.FormatFloat(v, 'f', 1, 64), true
}

// fmtInt prints n with commas between thousands.
func fmtInt(n int64) string {
	s := strconv.FormatInt(n, 10)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

func makeCard(label string, v float64) card {
	num, ok := fmtPct(v)
	if !ok {
		return card{Num: dash, Label: label, Bar: "0%"}
	}
	return card{Num: num, Label: label, Bar: num + "%", Pct: true}
}

func makeView(s scores) view {
	v := view{
		pageBase: pageBase{HeadJS: template.JS(headJS), ThemeJS: template.JS(themeJS), FillJS: template.JS(fillJS), ResJS: template.JS(resolverJS), PnlJS: template.JS(panelJS), ShareJS: template.JS(shareJS), GeoJS: template.JS(geoJS)},
		Cards: []card{
			makeCard("of addresses have a city", s.Coverage),
			makeCard("right country", s.Country),
			makeCard("right city", s.City),
		},
	}
	v.Rebuilt = dash
	if s.Probes > 0 {
		v.Probes = fmtInt(s.Probes)
	}
	if !s.Built.IsZero() {
		v.Updated = true
		v.UpdatedISO = s.Built.UTC().Format(time.RFC3339)
		v.UpdatedText = s.Built.UTC().Format("2 Jan 2006")
		v.Rebuilt = ageText(s.Built, time.Now())
	}
	return v
}

// deltaAge is how old the build the cards compare with is at least: a week,
// less a few hours, since builds run twice a day at slightly different times.
const deltaAge = 7*24*time.Hour - 6*time.Hour

// cardDelta is the change mark of one Accuracy card.
type cardDelta struct {
	Text string // "+0.2", "-0.1"; empty = none
	Up   bool
}

// cardDeltas is the change of each card (in the cards' order) since the newest
// build of the score history that is at least deltaAge older than the loaded
// one. The values are compared as they are shown (one decimal), so the mark
// matches the numbers; no build that old, an unknown value or a change of 0.0
// gives no mark.
func cardDeltas(s scores, hist []scorePoint) (out [3]cardDelta) {
	if s.Built.IsZero() {
		return
	}
	var old *scorePoint
	for i := len(hist) - 1; i >= 0; i-- {
		if !hist[i].t.After(s.Built.Add(-deltaAge)) {
			old = &hist[i]
			break
		}
	}
	if old == nil {
		return
	}
	// The cards' order; the history columns are scoreSeries: 0 has a city, 1 right country, 2 right city.
	cur := [3]float64{s.Coverage, s.Country, s.City}
	for i := range out {
		a, ok1 := fmtPct(cur[i])
		b, ok2 := fmtPct(old.v[i])
		if !ok1 || !ok2 {
			continue
		}
		x, _ := strconv.ParseFloat(a, 64)
		y, _ := strconv.ParseFloat(b, 64)
		d := math.Round((x-y)*10) / 10
		if d == 0 {
			continue
		}
		out[i] = cardDelta{Text: strconv.FormatFloat(d, 'f', 1, 64), Up: d > 0}
		if d > 0 {
			out[i].Text = "+" + out[i].Text
		}
	}
	return
}

// deltaCache keeps the marks for one loaded stamp and one loaded ASN data, so
// a page view only compares two pointers.
type deltaCache struct {
	sc *scores
	d  *asnData
	m  [3]cardDelta
}

// cardMarks returns the marks for the loaded stamp and score history; they
// are worked out again only when either was reloaded.
func (s *server) cardMarks(sc *scores) [3]cardDelta {
	d := s.asnf.data()
	if c := s.deltas.Load(); c != nil && c.sc == sc && c.d == d {
		return c.m
	}
	c := &deltaCache{sc: sc, d: d}
	if d != nil {
		c.m = cardDeltas(*sc, d.scores)
	}
	s.deltas.Store(c)
	return c.m
}

// render executes the named page template for v.
func render(t *template.Template, name string, v any) ([]byte, error) {
	var b bytes.Buffer
	if err := t.ExecuteTemplate(&b, name, v); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

func scriptHash(js string) string {
	h := sha256.Sum256([]byte(js))
	return "'sha256-" + base64.StdEncoding.EncodeToString(h[:]) + "'"
}

// cfToken is the token of Cloudflare Web Analytics (CF_ANALYTICS_TOKEN, set
// once at start before the server is made; empty = no beacon). It is set on
// the server only, never in the code; it is public (it is in every page). The beacon is a
// cookie-free script of Cloudflare's, the one third-party request of the site
// (owner, 2026-11-28); it is put only on indexable pages ("bottom" in
// layout.html), so no looked-up address, search term or report id reaches it,
// and every policy then allows its script and its report origin.
var cfToken string

const (
	cfScriptOrigin = "https://static.cloudflareinsights.com"
	cfReportOrigin = "https://cloudflareinsights.com"
)

// csp is the policy of every page. With origins (the origins of V4_URL and
// V6_URL) it is the policy of a page that has the fill script: that script's
// hash and connect-src for exactly those origins. Without, nothing is added.
func csp(origins ...string) string { return cspWith(origins, "") }

// cspWith is csp for a page that may also have the DNS row: with a zone the
// hash of resolver.js and connect-src for the names under the zone.
func cspWith(origins []string, zone string) string { return cspFor(origins, zone, false, false, false) }

// cspFor is cspWith for a page that may also have the copy and share buttons
// (pnl): the hash of panel.js. With share (the Share button, whose script
// share.js posts to POST /share) the hash of share.js and connect-src also
// allows the page's own origin. With geo (the "Use my location" button, whose
// script geo.js posts to POST /fix/location) the hash of geo.js and the same.
func cspFor(origins []string, zone string, pnl, share, geo bool) string {
	script := scriptHash(headJS) + " " + scriptHash(themeJS)
	var connect []string
	if cfToken != "" {
		script += " " + cfScriptOrigin
		connect = append(connect, cfReportOrigin)
	}
	if pnl {
		script += " " + scriptHash(panelJS)
	}
	if share {
		script += " " + scriptHash(shareJS)
		connect = append(connect, "'self'")
	}
	if geo {
		script += " " + scriptHash(geoJS)
		if !share {
			connect = append(connect, "'self'")
		}
	}
	connect = append(connect, origins...)
	if len(origins) > 0 {
		script += " " + scriptHash(fillJS)
	}
	if zone != "" {
		script += " " + scriptHash(resolverJS)
		connect = append(connect, "https://*."+zone)
	}
	d := []string{
		"default-src 'none'",
		"style-src 'unsafe-inline'",
		"font-src 'self'",
		"img-src 'self' data:",
		"script-src " + script,
	}
	if len(connect) > 0 {
		d = append(d, "connect-src "+strings.Join(connect, " "))
	}
	return strings.Join(append(d, "base-uri 'none'", "form-action 'self'", "frame-ancestors 'none'"), "; ")
}
