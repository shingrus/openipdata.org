package main

// GET /api: the reference of the JSON IP API (/json): endpoints, the real
// answer for one address, every field, the questions and code examples, as
// console panels (tabs and collapsed sections, no script). Nothing here holds
// visitor data.

import (
	_ "embed"
	"encoding/json"
	"html/template"
	"net/http"
	"sync"
)

const (
	apiPath  = "/api"
	apiTitle = "Free IP geolocation API, no key, no limit | openipdata.org"
	apiDesc  = "Free IP geolocation API with no key and no daily limit: country, city, ASN and risk of any IPv4 or IPv6 address as JSON, over HTTPS with CORS."

	// apiExampleIP is the address of the example answer.
	apiExampleIP = "8.8.8.8"
)

// apiFieldText describes every field of ipJSON in a few words (TestAPIFieldDocs
// fails when a field has no text or a text names no field). A field is absent
// when unknown, and the page says so once.
var apiFieldText = map[string]string{
	"ip":                 "The address, in canonical form.",
	"continent_code":     "Two-letter continent code.",
	"continent_name":     "Continent name in English.",
	"country_code":       "ISO 3166-1 two-letter country code.",
	"country_name":       "Country name in English.",
	"in_eu":              "true when the country is a member of the European Union, else false.",
	"city_name":          "City name in English.",
	"city_source":        "Which data source gave the city. Only with a city.",
	"latitude":           "Latitude of the city. Only for a city placed on the map.",
	"longitude":          "Longitude of the city. Only for a city placed on the map.",
	"timezone":           "IANA time zone of the city.",
	"asn":                "Autonomous system number of the network that announces the address.",
	"as_name":            "Short name of that network.",
	"org":                "Organization that runs the network.",
	"prefix":             "Longest announced prefix that contains the address.",
	"connection":         "Kind of line: residential, mobile, business, education, isp, government, gateway (a company security gateway shared by many office users) or hosting. Information only, not in the score.",
	"anycast":            "true when the /24 was measured as anycast. Information only.",
	"cloud_provider":     "Cloud that publishes the address range: aws, google, azure, oracle and others.",
	"cloud_region":       "Region of that cloud range, when the provider names one.",
	"known_bot":          "Slug of a verified crawler or fetcher that owns the address, such as googlebot or gptbot. Not a risk.",
	"known_bot_kind":     "crawler, or user when a person triggered the fetch.",
	"scanner":            "Slug of a known internet-wide scanner (censys, shodan, shadowserver, ...). A low risk reason (weight 15); the address is then not scored as attacker, hosting or unannounced.",
	"hosting":            "Hosting or cloud network. A network whose PeeringDB type is Cable/DSL/ISP, or that has many users, is not hosting.",
	"unannounced":        "No network announces the address in BGP.",
	"abuse":              "The address probed known trap paths on our sites.",
	"abuse_hits":         "Number of trap hits.",
	"abuse_last_seen":    "Date of the last trap hit, YYYY-MM-DD.",
	"tor":                "A running Tor relay.",
	"tor_exit":           "A Tor exit relay.",
	"relay":              "Apple iCloud Private Relay egress address.",
	"vpn":                "In a public VPN address list.",
	"vpn_provider":       "Slug of the VPN provider, when the list names one.",
	"botnet":             "A botnet command-and-control server.",
	"botnet_family":      "Malware family of that server, when known.",
	"attacker":           "Named by 3 or more public blocklists.",
	"attacker_lists":     "How many lists name it.",
	"spam":               "Reported for forum or blog spam in the last 30 days. An IPv6 address is matched by its /64.",
	"spam_reports":       "Number of those reports.",
	"spam_last_seen":     "Date of the last report, YYYY-MM-DD.",
	"proxy":              "True when the address is on a public list of working open proxies.",
	"network_flagged":    "How many of the 256 addresses of the /24 carry a botnet, attacker or abuse flag. Present for 5 or more. Information only.",
	"risk_score":         "0 to 100: 0 means on none of the lists, 100 is the highest risk.",
	"risk_level":         "none, low (below 40), medium (40 to 69) or high (70 and up); unknown when the risk data could not be read.",
	"risk_reasons":       "The reasons behind the score, heaviest first.",
	"risk_unknown_flags": "Lists the risk data could not check this time (unknown, not \"no\").",
}

//go:embed static/apiref.css
var apiRefSrc string

// apiDocCSS is the style of the page: the download page's (panel table, copy
// buttons), the tabs and boxed code, and the few rules of the reference.
var apiDocCSS = template.CSS(styleCSS + dlCSS + tabsCSS + cssText(apiRefSrc))

type apiField struct{ Name, Desc string }

type apiView struct {
	pageBase
	Origin, Own, One, List, Post, JS, Py string
	Answer                               template.HTML
	Fields                               []apiField
	NFields                              int
	CC0, GeoNames                        string
	// Country, City and Probes are the accuracy of the loaded build (empty when
	// the stamp lacks one of them).
	Country, City, Probes string
}

type ldWebAPI struct {
	Context             string  `json:"@context"`
	Type                string  `json:"@type"`
	Name                string  `json:"name"`
	Description         string  `json:"description"`
	URL                 string  `json:"url"`
	Documentation       string  `json:"documentation"`
	Provider            ldOrg   `json:"provider"`
	IsAccessibleForFree bool    `json:"isAccessibleForFree"`
	Offers              ldOffer `json:"offers"`
}

// apiKey is everything the page shows that changes: the origin and the example
// answer (which depends on the loaded data).
type apiKey struct{ org, ans, acc string }

// apiCache holds the one rendered page.
type apiCache struct {
	mu  sync.Mutex
	key apiKey
	pg  *cachedPage
}

// apiPage returns the page and whether the example answer is on it (else the
// page keeps the short cache).
func (s *server) apiPage() (*cachedPage, bool, error) {
	var ans template.HTML
	if a := s.apiEx; a.IsValid() {
		if j := s.ipJSONFor(a); j.CountryCode != "" || j.ASN != 0 {
			ans, _ = apiBody(j)
		}
	}
	sc := s.geo.stamp()
	country, okC := fmtPct(sc.Country)
	city, okY := fmtPct(sc.City)
	probes := ""
	if sc.Probes > 0 {
		probes = fmtInt(sc.Probes)
	}
	if !okC || !okY || probes == "" {
		country, city, probes = "", "", ""
	}
	key := apiKey{s.origin, string(ans), country + "|" + city + "|" + probes}
	c := &s.api
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pg != nil && c.key == key {
		return c.pg, ans != "", nil
	}
	b, err := json.Marshal(ldWebAPI{Context: "https://schema.org", Type: "WebAPI", Name: "openipdata.org IP geolocation API",
		Description: apiDesc, URL: s.canon(apiPath), Documentation: s.canon(apiPath),
		Provider: ldOrg{"Organization", "openipdata.org", s.canon("/")}, IsAccessibleForFree: true, Offers: ldOffer{"Offer", "0", "USD"}})
	if err != nil {
		return nil, false, err
	}
	o, ex := s.origin, apiExampleIP
	if s.apiEx.IsValid() {
		ex = s.apiEx.String()
	}
	v := &apiView{pageBase: pageBase{
		HeadJS: template.JS(headJS), ThemeJS: template.JS(themeJS), CSS: apiDocCSS,
		Title: apiTitle, Desc: apiDesc, Canon: s.canon(apiPath), LD: template.JS(b),
		Pnl: true, PnlJS: template.JS(panelJS),
	}, Origin: o, Own: "curl " + o + "/json", Answer: ans, Country: country, City: city, Probes: probes, CC0: cc0URL, GeoNames: geonamesURL,
		One:  "curl " + o + "/json/" + ex,
		List: "curl " + o + "/json/1.1.1.1," + ex,
		Post: "curl --data-binary @ips.txt " + o + "/json",
		JS:   "const r = await fetch(\"" + o + "/json/" + ex + "\");\nconst d = await r.json();\nconsole.log(d.country_code, d.city_name, d.asn);",
		Py:   "import json, urllib.request\n\nurl = \"" + o + "/json/" + ex + "\"\nd = json.load(urllib.request.urlopen(url))\nprint(d[\"country_code\"], d.get(\"city_name\"), d.get(\"asn\"))"}
	for _, f := range ipJSONFields {
		v.Fields = append(v.Fields, apiField{f, apiFieldText[f]})
	}
	v.NFields = len(v.Fields)
	body, err := render(s.tmpl, "api.html", v)
	if err != nil {
		return nil, false, err
	}
	c.key, c.pg = key, newPage(body)
	return c.pg, ans != "", nil
}

func (s *server) serveAPIPage(w http.ResponseWriter, r *http.Request) {
	pg, complete, err := s.apiPage()
	if err != nil {
		plain(w, http.StatusInternalServerError, "error\n")
		return
	}
	pageHeaders(w.Header(), s.pageCSP(false, false, true, false))
	servePage(w, r, pg, "text/html; charset=utf-8", pageCache(complete))
}
