package main

// GET /download: the data files with their size and date, four copy-ready
// examples, and the licence and sources. GET /llms.txt: the same for AI agents
// in the llms.txt convention. Nothing here holds visitor data.

import (
	_ "embed"
	"encoding/json"
	"html/template"
	"net/http"
	"strings"
	"sync"
	"time"
)

//go:embed static/download.css
var dlSrc string

var dlCSS = cssText(dlSrc)

const (
	releaseBase  = "https://github.com/shingrus/openipdata.org/releases/latest/download/"
	cc0URL       = "https://creativecommons.org/publicdomain/zero/1.0/"
	geonamesURL  = "https://www.geonames.org/"
	geoFile      = "openipdata-org-ip2geo.mmdb"
	asnFileName  = "openipdata-org-ip2asn.mmdb"
	sqliteFile   = "asn-openipdata.sqlite3"
	downloadPath = "/download"

	downloadTitle = "IP geolocation database download (MMDB) | openipdata.org"
	downloadDesc  = "Download the free IP geolocation and ASN database as MMDB and SQLite. CC0, no signup, rebuilt twice a day. Python, Node.js, Go and AI agent examples."

	// The record fields of the two MMDBs, as mmdbbuilder convert writes them: the
	// GeoLite2-City and GeoLite2-ASN layouts; any field can be absent.
	geoFields = "country.iso_code, country.names.en, city.names.en, location.latitude, location.longitude, city_source; also continent, location.time_zone"
	asnFields = "autonomous_system_number, autonomous_system_organization"
)

const promptText = `Add IP geolocation to this project with the free openipdata.org database (public domain, CC0, no API key). Download ` + releaseBase + geoFile + ` (GeoLite2-City layout) and read it with the MaxMind DB (MMDB) reader library for this language; Python geoip2 reader.city(ip) works, and geoip2-golang does not open it, so decode with maxminddb-golang into your own struct. Fields: country.iso_code, country.names.en, city.names.en, location.latitude, location.longitude, city_source; any field can be absent (often the city and the coordinates). For the network of an address use ` + asnFileName + ` (GeoLite2-ASN layout: autonomous_system_number, autonomous_system_organization; reader.asn(ip) works). Download the files again once a day. In Python or Node.js the openipdata package (pip install openipdata / npm i openipdata) downloads and reads the files: download(), then lookup(ip).`

const pythonText = `# pip install openipdata
import openipdata

openipdata.download()  # both files to the user cache folder; run once a day
r = openipdata.lookup("8.8.8.8")
if r:
    print(r.get("country", {}).get("iso_code"), r.get("city", {}).get("names", {}).get("en"), r.get("asn", {}).get("autonomous_system_number"))

# Or with geoip2 (pip install geoip2), on the same files:
import geoip2.database

d = openipdata.default_dir()
with geoip2.database.Reader(d / "openipdata-org-ip2geo.mmdb") as g:
    c = g.city("8.8.8.8")
    print(c.country.iso_code, c.city.name, c.location.latitude)

with geoip2.database.Reader(d / "openipdata-org-ip2asn.mmdb") as g:
    a = g.asn("8.8.8.8")
    print(a.autonomous_system_number, a.autonomous_system_organization)`

const nodeText = `// npm i openipdata; save as app.mjs
import { download, lookup } from "openipdata";

await download(); // both files to the user cache folder; run once a day
const r = await lookup("8.8.8.8");
console.log(r?.country?.iso_code, r?.city?.names?.en, r?.asn?.autonomous_system_number);`

const goText = `package main

import (
	"fmt"
	"net/netip"

	"github.com/oschwald/maxminddb-golang/v2"
)

type Place struct {
	Country struct {
		ISO   string ` + "`maxminddb:\"iso_code\"`" + `
		Names struct {
			EN string ` + "`maxminddb:\"en\"`" + `
		} ` + "`maxminddb:\"names\"`" + `
	} ` + "`maxminddb:\"country\"`" + `
	City struct {
		Names struct {
			EN string ` + "`maxminddb:\"en\"`" + `
		} ` + "`maxminddb:\"names\"`" + `
	} ` + "`maxminddb:\"city\"`" + `
	Location struct {
		Latitude  *float64 ` + "`maxminddb:\"latitude\"`" + `
		Longitude *float64 ` + "`maxminddb:\"longitude\"`" + `
	} ` + "`maxminddb:\"location\"`" + `
}

func main() {
	db, err := maxminddb.Open("openipdata-org-ip2geo.mmdb")
	if err != nil {
		panic(err)
	}
	defer db.Close()

	var p Place
	if err := db.Lookup(netip.MustParseAddr("8.8.8.8")).Decode(&p); err != nil {
		panic(err)
	}
	fmt.Println(p.Country.ISO, p.City.Names.EN)
}`

type dlFile struct{ Name, Href, Contains, Size, Updated string }

type dlBlock struct{ Title, Text string }

type dlView struct {
	pageBase
	Files                  []dlFile
	Blocks                 []dlBlock
	Sources                string
	GeoFields, ASNFields   string
	GeoNames, CC0, Release string
}

type ldDist struct {
	Type           string `json:"@type"`
	ContentURL     string `json:"contentUrl"`
	EncodingFormat string `json:"encodingFormat"`
}

type ldDataset struct {
	Context             string   `json:"@context"`
	Type                string   `json:"@type"`
	Name                string   `json:"name"`
	Description         string   `json:"description"`
	URL                 string   `json:"url"`
	License             string   `json:"license"`
	IsAccessibleForFree bool     `json:"isAccessibleForFree"`
	Creator             ldOrg    `json:"creator"`
	DateModified        string   `json:"dateModified,omitempty"`
	Distribution        []ldDist `json:"distribution"`
}

type ldOrg struct {
	Type string `json:"@type"`
	Name string `json:"name"`
	URL  string `json:"url"`
}

// dlDate is "2 Jan 2006" in UTC, or a dash for no time.
func dlDate(t time.Time) string {
	if t.IsZero() {
		return dash
	}
	return t.UTC().Format("2 Jan 2006")
}

func dlSize(st fileStatus) string {
	if !st.Loaded {
		return dash
	}
	return fmtMB(st.Size)
}

// downloadCSS is the whole style of the page (the tabs and boxed code of /mcp and /api included), joined once.
var downloadCSS = template.CSS(styleCSS + dlCSS + tabsCSS)

// dlKey is everything the page shows that changes: the rows of the table, the
// date of the JSON-LD and the origin. The page is rendered again only when it
// differs from the key of the page held.
type dlKey struct {
	files [3]dlFile
	mod   string
	org   string
}

// dlCache holds the one rendered page.
type dlCache struct {
	mu  sync.Mutex
	key dlKey
	pg  *cachedPage
}

// downloadPage returns the rendered page for the files this process has loaded
// (a file that is not loaded has a dash for its size and date).
func (s *server) downloadPage() (*cachedPage, error) {
	pg, _, err := s.downloadPageC()
	return pg, err
}

// downloadPageC is downloadPage that also says whether all three files are
// loaded (else the page has dashes and keeps the short cache).
func (s *server) downloadPageC() (*cachedPage, bool, error) {
	geo, asn := s.geo.status(), s.asn.status()
	sq, _ := s.asnf.status()
	complete := geo.Loaded && asn.Loaded && sq.Loaded
	key := dlKey{org: s.origin, files: [3]dlFile{
		{geoFile, releaseBase + geoFile, "IP to country, city, coordinates (MaxMind GeoLite2-City compatible)", dlSize(geo), dlDate(geo.Built)},
		{asnFileName, releaseBase + asnFileName, "IP to network (MaxMind GeoLite2-ASN compatible)", dlSize(asn), dlDate(asn.Built)},
		// Both ASN files come from the same build-asn-data run: the SQLite row shows the
		// build date of the loaded ip2asn MMDB, not the mtime of the local copy (the pull time).
		{sqliteFile, releaseBase + sqliteFile, "Networks, organizations, prefixes", dlSize(sq), dlDate(asn.Built)},
	}}
	if geo.Loaded && !geo.Built.IsZero() {
		key.mod = geo.Built.UTC().Format("2006-01-02")
	}
	c := &s.dl
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pg != nil && c.key == key {
		return c.pg, complete, nil
	}
	ld := ldDataset{
		Context: "https://schema.org", Type: "Dataset",
		Name: "openipdata.org IP geolocation and ASN database", Description: downloadDesc,
		URL: s.canon(downloadPath), License: cc0URL, IsAccessibleForFree: true,
		Creator: ldOrg{"Organization", "openipdata.org", s.canon("/")}, DateModified: key.mod,
	}
	for i, f := range key.files {
		format := "application/vnd.maxmind.db"
		if i == 2 {
			format = "application/vnd.sqlite3"
		}
		ld.Distribution = append(ld.Distribution, ldDist{"DataDownload", f.Href, format})
	}
	// encoding/json writes < > & as \u003c \u003e \u0026, so no "</script>" can
	// end the block. A data block is not executed: script-src needs no hash for
	// it, the page keeps the policy of every page with panel.js.
	b, err := json.Marshal(ld)
	if err != nil {
		return nil, false, err
	}
	v := &dlView{pageBase: pageBase{
		HeadJS: template.JS(headJS), ThemeJS: template.JS(themeJS), CSS: downloadCSS,
		Title: downloadTitle, Desc: downloadDesc, Canon: s.canon(downloadPath), LD: template.JS(b),
		Pnl: true, PnlJS: template.JS(panelJS),
	}, Files: key.files[:], Blocks: []dlBlock{{"Prompt for a coding agent", promptText}, {"Python", pythonText}, {"Node.js", nodeText}, {"Go", goText}},
		Sources: sourcesList, GeoFields: geoFields, ASNFields: asnFields, GeoNames: geonamesURL, CC0: cc0URL}
	body, err := render(s.tmpl, "download.html", v)
	if err != nil {
		return nil, false, err
	}
	c.key, c.pg = key, newPage(body)
	return c.pg, complete, nil
}

func (s *server) serveDownload(w http.ResponseWriter, r *http.Request) {
	pg, complete, err := s.downloadPageC()
	if err != nil {
		plain(w, http.StatusInternalServerError, "error\n")
		return
	}
	pageHeaders(w.Header(), s.pageCSP(false, false, true, false))
	servePage(w, r, pg, "text/html; charset=utf-8", pageCache(complete))
}

// llmsText is /llms.txt in the llms.txt convention.
func (s *server) llmsText() string {
	o := s.canon("")
	var b strings.Builder
	b.WriteString("# openipdata.org\n\n")
	b.WriteString("> Free IP geolocation and ASN database at city level. Public domain (CC0), no signup, no API key. Accuracy is measured and published on the home page.\n\n")
	b.WriteString("## Quick start (agents, LLMs)\n\n")
	b.WriteString("```sh\n")
	cmds := [][2]string{
		{"curl -sL " + o + "/json", "# your own IP"},
		{"curl -sL " + o + "/json/8.8.8.8", "# any IP"},
		{"curl -sL " + o + "/json/1.1.1.1,8.8.8.8", "# up to 100, in order"},
		{"curl -s --data-binary @ips.txt " + o + "/json", "# up to 1000, one per line"},
	}
	col := 0
	for _, c := range cmds {
		col = max(col, len(c[0]))
	}
	for _, c := range cmds {
		b.WriteString(c[0] + strings.Repeat(" ", col+2-len(c[0])) + c[1] + "\n")
	}
	b.WriteString("```\n\nFields: `" + strings.Join(ipJSONFields, "`, `") + "`. A field is absent when unknown. An address that cannot be looked up gives `{\"ip\" or \"input\", \"error\"}` instead.\n\n")
	b.WriteString("OpenAPI: " + o + openAPIPath + "\n\n")
	b.WriteString(riskLlms)
	b.WriteString("## MCP server\n\n" + s.mcpURL + " (Streamable HTTP, no key; setup: " + o + mcpPath + "): tools lookup_ip, lookup_text, summarize_ips, lookup_asn, list_prefixes, search_networks, lookup_prefix.\n\n")
	b.WriteString("## Download\n\n")
	for _, f := range []struct{ name, what string }{
		{geoFile, "IP to country, city and coordinates (MMDB)"},
		{asnFileName, "IP to network (MMDB)"},
		{sqliteFile, "networks, organizations, prefixes (SQLite)"},
	} {
		b.WriteString("- [" + f.name + "](" + releaseBase + f.name + "): " + f.what + "\n")
	}
	b.WriteString("\n## Record fields\n\n")
	b.WriteString("- " + geoFile + " (GeoLite2-City layout): " + geoFields + ". Any field can be absent (often the city and the coordinates).\n")
	b.WriteString("- " + asnFileName + " (GeoLite2-ASN layout): " + asnFields + ".\n")
	b.WriteString("\n## Use\n\n")
	b.WriteString("Read the MMDB files with any MaxMind DB (MMDB) reader: Python geoip2 `city()` and `asn()` work. In Go use maxminddb-golang with your own struct (geoip2-golang does not open the files). Rebuilt twice a day. Examples: [" + o + downloadPath + "](" + o + downloadPath + ").\n")
	b.WriteString("\nPackages that download the files, read them and call the API: `pip install openipdata` ([PyPI](https://pypi.org/project/openipdata/)), `npm i openipdata` ([npm](https://www.npmjs.com/package/openipdata)).\n")
	b.WriteString("\n## Licence and sources\n\n")
	b.WriteString("[CC0 1.0](" + cc0URL + "). " + sourcesText + "\n")
	b.WriteString("\n## Pages\n\n")
	b.WriteString("- [Download](" + o + downloadPath + ")\n")
	b.WriteString("- [API reference](" + o + apiPath + "): endpoints, every JSON field, limits and examples\n")
	b.WriteString("- [Bulk IP lookup](" + o + bulkPath + "): up to 1000 addresses at once, as a table or CSV\n")
	if len(blogPosts) > 0 {
		b.WriteString("- [Blog](" + o + blogPath + "): updates to the database, new sources and measurements\n")
	}
	b.WriteString("- [IP ranges by country](" + o + rangesIndex + "): free CIDR lists of the IPv4 and IPv6 addresses located in each country, as pages and plain text\n")
	b.WriteString("- [Free GeoLite2 alternative](" + o + comparePath + "): same MMDB layout, accuracy compared with GeoLite2 and DB-IP\n")
	for _, rk := range rankings {
		b.WriteString("- [" + rk.h1 + "](" + o + rk.path + ")\n")
	}
	b.WriteString("\n## URL patterns\n\n")
	b.WriteString("- " + o + "/?<ip>: one address\n")
	b.WriteString("- " + o + "/as<number>: one network\n")
	b.WriteString("- " + o + "/as<number>/prefixes.txt: the prefixes of one network, one per line\n")
	b.WriteString("- " + o + "/asn-<slug>/prefixes.txt: the prefixes of one organization, one per line\n")
	b.WriteString("- " + o + "/prefix/<cidr>: one announced prefix\n")
	b.WriteString("- " + o + "/api/as<number>: one network as JSON\n")
	b.WriteString("- " + o + "/<country>-asn-list: the networks of one country (for example /united-kingdom-asn-list)\n")
	b.WriteString("- " + o + "/<country>-ip-ranges: the IP ranges located in one country (for example /united-kingdom-ip-ranges)\n")
	b.WriteString("- " + o + "/<country>-ipv4.txt and /<country>-ipv6.txt: the same ranges as plain text, one CIDR per line\n")
	return b.String()
}

// sourcesText names what the published files are built from (docs/pipeline.md);
// GeoNames is where the coordinates come from and needs attribution.
const sourcesList = "RIR delegation files, ipverse (geo-ip-blocks, asn-ip), PeeringDB, whois and operator geofeeds, router names from traceroutes, RIPE RIS, APNIC Labs user estimates"

const sourcesText = "Sources: " + sourcesList + ". Place ids, time zones and coordinates: GeoNames (CC BY 4.0)."

func (s *server) serveLLMs(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", seoCache)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	writeBody(w, r, http.StatusOK, "text/plain; charset=utf-8", s.static().llms)
}

// riskLlms describes the risk keys of /json in llms.txt. The weights, the further-reason
// 5 and the level limits 40 and 70 are copies of mmdbbuilder/risk.go (kept equal by
// TestLlmsRiskNumbers, which reads that file).
const riskLlms = "## Risk keys\n\n" +
	"- `connection`: the kind of line the address is on: `residential`, `mobile`, `business` or `education` (per /24, from customer reverse-DNS names), else the network's category (`isp`, `business`, `education`, `government`, `gateway`, `hosting`); `gateway` is a company security gateway shared by many office users; the hosting flag always gives `hosting`; a network categorised hosting but without the hosting flag gives `isp`. Information only, not in the score.\n" +
	"- `anycast`: `true` when the /24 was measured as anycast; absent when not known. Information only.\n" +
	"- `cloud_provider`, `cloud_region`: the cloud that publishes the address range (`aws`, `google`, `azure`, `oracle`, `cloudflare`, `fastly`, `linode`, `digitalocean`, `vultr`, `huawei`, `hostinger`) and its region when the file has one, from the provider's own range files. Information only, not in the score.\n" +
	"- `known_bot`, `known_bot_kind`: the address is in the range file of a verified crawler or fetcher (`googlebot`, `google-special`, `google-fetcher`, `bingbot`, `gptbot`, `oai-searchbot`, `oai-adsbot`, `chatgpt-user`, `applebot`, `perplexitybot`, `perplexity-user`, `duckduckbot`, `claudebot`, `ccbot`, `ahrefsbot`, `mojeekbot`, `seznambot`, `yahoo-crawler`, `mistralai-index`, `mistralai-user`, `amazonbot`, `amzn-user`, `amzn-searchbot`); the kind is `crawler` or `user` (a person triggered the fetch). A known bot is not a risk: `hosting` and `unannounced` are dropped, so with no other reason `risk_score` is 0; any other reason still counts.\n" +
	"- `scanner`: the slug of a known internet-wide research or attack-surface scanner that owns the address (`censys`, `shodan`, `shadowserver`, `paloaltonetworks`, `binaryedge`, `driftnet`, `rapid7`, and others from the OpenFilters list). It is a low reason (weight 15). A known scanner drops `attacker`, `hosting` and `unannounced` from the record (they are not scored there); `botnet`, `abuse`, `spam`, `proxy`, `tor`, `vpn` and `relay` still count. A known bot wins over a scanner: the address then has no `scanner` key.\n" +
	"- `network_flagged`: how many of the 256 addresses of the /24 have a botnet, attacker or abuse flag; present only for 5 or more. Information only, not in the score.\n" +
	"- `hosting`: a hosting or cloud network (by the network's category, except networks whose PeeringDB main type is Cable/DSL/ISP and networks with many users). `unannounced`: no network announces the address in BGP. `abuse`: the address probed known trap paths on our sites (at least 3 hits or 2 different trap kinds); it scores 80 when the rule is met within the last 30 days, and 40 when it is met only over the last 90 days; `abuse_hits` is the number of hits and `abuse_last_seen` the date (YYYY-MM-DD) of the last. `tor`: a running Tor relay, seen within a day of the newest relay list. `tor_exit`: a Tor exit. `relay`: Apple iCloud Private Relay egress. `vpn`: the address is in a public VPN address list (seen in the last 30 days).; an Apple Private Relay address is `relay`, not `vpn`, unless a provider is named. `vpn_provider`: the provider's slug (`airvpn`, `ivpn`, `mullvad`, `nordvpn`, `ovpn`, `pia`, `protonvpn`, `riseupvpn`, `surfshark`, `windscribe`), only when the list names one. `botnet`: a botnet command-and-control server seen in the last 30 days (ThreatFox; ViriBack by its first-reported date) or 7 days (C2IntelFeeds). `botnet_family`: its malware family, when known. `attacker`: named by 3 or more public blocklists (aggregated by ipsum) in the last 7 days; `attacker_lists`: how many. `spam`: reported for forum or blog spam in the last 30 days (StopForumSpam; an IPv6 address is keyed by its /64, and the reports of the /64 are summed); `spam_reports`: how many reports in those 30 days and `spam_last_seen` the date (YYYY-MM-DD) of the last. `proxy`: the address is on a public list of working open proxies (monosans, IPLocate, Databay, vakhov, mannfred; seen in the last 7 days). Each is present only when true.\n" +
	"- `risk_score`: 0 to 100. 0 means on none of the lists, 100 is the highest risk. It is the weight of the heaviest reason plus 5 for each further reason, at most 100. Weights (mostly first guesses): botnet 100, abuse 80 (40 when only 30 to 90 days old, 60 with 1,000+ hits), open proxy 75, attacker 60 (70 on 5 or more lists), Tor exit 70, spam 40 (60 with 10+ reports), Tor relay 40, VPN 40, Private Relay 10, hosting 25, unannounced 20, known scanner 15.\n" +
	"- `risk_level`: `none` (score 0: nothing known against the address, which does not prove it is safe), `low` (below 40), `medium` (40 to 69), `high` (70 and up).\n" +
	"- `risk_reasons`: the reasons behind the score, heaviest first.\n" +
	"- `risk_unknown_flags`: with a known risk, the flags the risk data could not check (unknown, not \"no\").\n" +
	"- Sources: Joe12387 (CC0), X4BNet (MIT) and gluetun-servers (MIT) VPN lists, IPVanish's published configs; ipsum by stamparm (Unlicense); open proxy lists by monosans, IPLocate, Databay and vakhov (MIT) and mannfredcom (free use); StopForumSpam (its own Creative Commons based licence, non-commercial use, no resale: https://www.stopforumspam.com/license); C2IntelFeeds by drb-ra (CC BY-NC-SA 4.0); ViriBack C2 tracker; crawler ranges published by their operators (Google: CC BY 4.0); OpenFilters internet-scanners (Unlicense).\n" +
	"- When the risk data is not loaded, `risk_level` is `unknown` and there is no other risk key.\n\n"
