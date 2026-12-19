package main

// The risk data: a record of the ip2risk MMDB for an address (flags, a score, a
// level and the reasons), the fields it adds to the JSON API and the Risk panel
// of the visitor's page and of a lookup page. An address with no flag has no
// record: it is shown as score 0, "No risk found" (0 = no risk, 100 = highest).

import (
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// connLabel is the Connection row of the Risk panel, for the types that are a
// positive signal (hosting is already the Hosting row).
var connLabel = map[string]string{"residential": "Home connection", "mobile": "Mobile network", "isp": "ISP network", "business": "Business network", "education": "Education network", "government": "Government network", "gateway": "Company gateway"}

// cloudNames are the providers of the risk file's cloud_provider key and how the
// Cloud row shows them.
var cloudNames = map[string]string{"aws": "AWS", "google": "Google Cloud", "azure": "Microsoft Azure", "oracle": "Oracle Cloud", "cloudflare": "Cloudflare", "fastly": "Fastly", "linode": "Akamai (Linode)", "digitalocean": "DigitalOcean", "vultr": "Vultr", "huawei": "Huawei Cloud", "hostinger": "Hostinger"}

// vpnNames are the providers of the risk file's vpn_provider key (the provider slugs of the
// sync-vpn sources: Joe12387 lists, gluetun-servers lists, IPVanish) and how the VPN pair shows
// them; an unknown slug shows "Yes".
var vpnNames = map[string]string{"airvpn": "AirVPN", "ivpn": "IVPN", "mullvad": "Mullvad", "nordvpn": "NordVPN", "ovpn": "OVPN", "pia": "Private Internet Access", "protonvpn": "Proton VPN", "riseupvpn": "Riseup VPN", "surfshark": "Surfshark", "windscribe": "Windscribe", "cyberghost": "CyberGhost", "expressvpn": "ExpressVPN", "fastestvpn": "FastestVPN", "privado": "PrivadoVPN", "privatevpn": "PrivateVPN", "purevpn": "PureVPN", "slickvpn": "SlickVPN", "torguard": "TorGuard", "vpnsecure": "VPNSecure", "vyprvpn": "VyprVPN", "ipvanish": "IPVanish"}

// botNames are the known bots of the risk file's known_bot key (the slugs and kinds are copies of
// mmdbbuilder riskBots, pinned by TestBotNames) and how the Bot pair shows them.
var botNames = map[string]struct{ name, kind string }{
	"googlebot": {"Googlebot", "crawler"}, "google-special": {"Google special crawler", "crawler"}, "google-fetcher": {"Google fetcher", "user"},
	"bingbot": {"Bingbot", "crawler"}, "gptbot": {"GPTBot", "crawler"}, "oai-searchbot": {"OAI-SearchBot", "crawler"}, "oai-adsbot": {"OAI-AdsBot", "crawler"},
	"chatgpt-user": {"ChatGPT-User", "user"}, "applebot": {"Applebot", "crawler"}, "perplexitybot": {"PerplexityBot", "crawler"}, "perplexity-user": {"Perplexity-User", "user"},
	"duckduckbot": {"DuckDuckBot", "crawler"}, "claudebot": {"ClaudeBot", "crawler"}, "ccbot": {"CCBot", "crawler"}, "ahrefsbot": {"AhrefsBot", "crawler"}, "mojeekbot": {"MojeekBot", "crawler"},
	"seznambot": {"SeznamBot", "crawler"}, "yahoo-crawler": {"Yahoo crawler", "crawler"}, "mistralai-index": {"MistralAI-Index", "crawler"}, "mistralai-user": {"MistralAI-User", "user"}, "amazonbot": {"Amazonbot", "crawler"}, "amzn-user": {"Amazon user fetcher", "user"}, "amzn-searchbot": {"Amazon SearchBot", "crawler"},
}

// scannerNames are the display names of the best known scanners of the risk file's scanner key
// (a slug of the OpenFilters/internet-scanners repository); an unknown slug shows as written.
var scannerNames = map[string]string{"censys": "Censys", "shodan": "Shodan", "shadowserver": "Shadowserver", "paloaltonetworks": "Palo Alto Networks", "binaryedge": "BinaryEdge", "driftnet": "Driftnet", "rapid7": "Rapid7", "onyphe": "Onyphe", "bitsight": "Bitsight", "leakix": "LeakIX", "netlas": "Netlas", "criminalip": "Criminal IP", "modat": "Modat", "tenableasm": "Tenable", "recordedfuture": "Recorded Future", "universities": "University research", "virustotal": "VirusTotal", "crowdstrikefalconsurface": "CrowdStrike", "mandiantasm": "Mandiant", "internetmeasurementresearch": "Internet measurement research"}

// scannerName is the name shown for a scanner slug.
func scannerName(slug string) string {
	if n, ok := scannerNames[slug]; ok {
		return n
	}
	return slug
}

var vpnSlugRE = regexp.MustCompile(`^[a-z0-9-]{1,32}$`)

var cloudRegionRE = regexp.MustCompile(`^[a-z0-9-]{1,48}$`)

// riskRecord is a record of the ip2risk MMDB. A key is present only when true
// or known.
type riskRecord struct {
	Hosting        bool     `maxminddb:"hosting"`
	Tor            bool     `maxminddb:"tor"`
	TorExit        bool     `maxminddb:"tor_exit"`
	Relay          bool     `maxminddb:"relay"`
	VPN            bool     `maxminddb:"vpn"`
	VPNProvider    string   `maxminddb:"vpn_provider"` // a slug, only when known
	Unannounced    bool     `maxminddb:"unannounced"`
	Abuse          bool     `maxminddb:"abuse"`           // probed the trap paths of our own sites
	AbuseHits      uint32   `maxminddb:"abuse_hits"`      // hits in the 30 day window (90 days when AbuseOld)
	AbuseLastSeen  string   `maxminddb:"abuse_last_seen"` // YYYY-MM-DD
	AbuseOld       bool     `maxminddb:"abuse_old"`       // met only over the last 90 days
	Botnet         bool     `maxminddb:"botnet"`
	BotnetFamily   string   `maxminddb:"botnet_family"`
	Attacker       bool     `maxminddb:"attacker"`
	AttackerLists  uint16   `maxminddb:"attacker_lists"` // blocklists that name the address
	Spam           bool     `maxminddb:"spam"`           // reported for forum spam in the last 30 days
	SpamReports    uint32   `maxminddb:"spam_reports"`   // reports in those 30 days
	SpamLastSeen   string   `maxminddb:"spam_last_seen"` // YYYY-MM-DD
	Proxy          bool     `maxminddb:"proxy"`          // on a public list of working open proxies
	Score          uint16   `maxminddb:"risk_score"`
	Level          string   `maxminddb:"risk_level"`
	Reasons        []string `maxminddb:"risk_reasons"`
	Connection     string   `maxminddb:"connection"` // per /24: residential, mobile, business or education; per network: isp, business, education, government or gateway
	CloudProvider  string   `maxminddb:"cloud_provider"`
	CloudRegion    string   `maxminddb:"cloud_region"`
	KnownBot       string   `maxminddb:"known_bot"`       // a slug of botNames
	KnownBotKind   string   `maxminddb:"known_bot_kind"`  // crawler or user
	Scanner        string   `maxminddb:"scanner"`         // a known scanner's slug (a-z, 0-9, -)
	NetworkFlagged uint16   `maxminddb:"network_flagged"` // per /24: addresses with a botnet, attacker or abuse flag (5 to 256); information only
	hasConn        bool     // set by norm: the record had a connection key, whatever its value
	clipped        bool     // set by norm: Reasons had more than 8 entries
}

// norm trims what a page or the API repeats: the strings are short in a good
// file and are cut here in a bad one.
func (r *riskRecord) norm() {
	if r.NetworkFlagged < 5 || r.NetworkFlagged > 256 {
		r.NetworkFlagged = 0
	}
	r.hasConn = r.Connection != "" || r.CloudProvider != "" || r.KnownBot != "" || r.NetworkFlagged != 0
	if b, ok := botNames[r.KnownBot]; ok {
		r.KnownBotKind = b.kind // the table decides, whatever the file says
	} else {
		r.KnownBot, r.KnownBotKind = "", ""
	}
	if _, ok := cloudNames[r.CloudProvider]; !ok {
		r.CloudProvider = ""
	}
	if r.CloudProvider == "" || !cloudRegionRE.MatchString(r.CloudRegion) {
		r.CloudRegion = ""
	}
	if r.Hosting {
		r.Connection = "" // hosting wins: the network category is shown instead
	}
	switch r.Connection {
	case "residential", "mobile", "business", "education", "isp", "government", "gateway":
	default:
		r.Connection = ""
	}
	if !vpnSlugRE.MatchString(r.Scanner) {
		r.Scanner = ""
	}
	if !r.VPN || !vpnSlugRE.MatchString(r.VPNProvider) {
		r.VPNProvider = ""
	}
	if !r.Attacker {
		r.AttackerLists = 0
	}
	if !r.Spam {
		r.SpamReports = 0
	}
	if _, err := time.Parse("2006-01-02", r.SpamLastSeen); err != nil || !r.Spam {
		r.SpamLastSeen = ""
	}
	r.BotnetFamily = clip(r.BotnetFamily, 48)
	if !r.Abuse {
		r.AbuseOld = false
	}
	if _, err := time.Parse("2006-01-02", r.AbuseLastSeen); err != nil {
		r.AbuseLastSeen = ""
	}
	if len(r.Reasons) > 8 {
		r.clipped = true
		r.Reasons = r.Reasons[:8]
	}
	for i, v := range r.Reasons {
		r.Reasons[i] = clip(v, 32)
	}
}

// valid says the record has a usable score and level (a record that has not is
// ignored, as if there were none).
func (r *riskRecord) valid() bool {
	if r.Score < 1 || r.Score > 100 {
		return false
	}
	return r.Level == "low" || r.Level == "medium" || r.Level == "high"
}

// flags says the record has any flag set.
func (r *riskRecord) flags() bool {
	return r.Hosting || r.Unannounced || r.Abuse || r.Tor || r.TorExit || r.Relay || r.VPN || r.Attacker || r.Spam || r.Proxy || r.Scanner != "" || r.Botnet || r.BotnetFamily != "" || len(r.Reasons) > 0
}

// riskState is what one look at the risk file says about an address.
type riskState int

const (
	riskUnknown riskState = iota // no file, a lookup or decode error, or an unusable record
	riskNone                     // the file is loaded and the address is not in it
	riskFound                    // a usable record
)

// riskCheck reads the risk file once, under one lock, for a public address.
// Only a real miss in a loaded file is riskNone; anything that went wrong is
// riskUnknown, never "no risk".
func (s *server) riskCheck(a netip.Addr) (rec riskRecord, st riskState) {
	_, ls := s.risk.find(a, &rec)
	switch ls {
	case lookupMiss:
		return riskRecord{}, riskNone
	case lookupHit:
		return riskDecide(rec)
	}
	return riskRecord{}, riskUnknown
}

// riskDecide classifies a decoded record. A usable score and level is riskFound.
// A record with only a connection, cloud provider, known bot or neighbour count (no flag, no score, no
// level) means "no flag; information known": riskNone, carrying it. Anything else is unusable.
func riskDecide(rec riskRecord) (riskRecord, riskState) {
	if rec.valid() {
		return rec, riskFound
	}
	if rec.Score == 0 && rec.Level == "" && !rec.flags() && rec.hasConn {
		return riskRecord{Connection: rec.Connection, CloudProvider: rec.CloudProvider, CloudRegion: rec.CloudRegion, KnownBot: rec.KnownBot, KnownBotKind: rec.KnownBotKind, NetworkFlagged: rec.NetworkFlagged}, riskNone
	}
	return riskRecord{}, riskUnknown
}

// connectionOf is the connection shown: on a hosting record always "hosting"
// (hosting wins), else the value of the risk file (the /24 value, else the type of the network),
// else the network category. A network categorised hosting whose record has no hosting flag was
// cleared by the risk file (PeeringDB type Cable/DSL/ISP, or many users): a current file says "isp"
// itself; an older one has no value, and it gives "isp" here (the category stays on the network
// pages). A loaded file without the address (riskNone) counts too.
func connectionOf(rec riskRecord, st riskState, category string) string {
	if st == riskFound && rec.Hosting {
		return "hosting"
	}
	// a known bot or scanner drops hosting for its own reason: its category stays
	if st != riskUnknown && category == "hosting" && rec.KnownBot == "" && rec.Scanner == "" {
		return firstNonEmpty(rec.Connection, "isp")
	}
	return firstNonEmpty(rec.Connection, category)
}

// riskPair is one label/value pair of the Risk band; Tick adds the green check mark.
type riskPair struct {
	K, V string
	Tick bool
}

// riskPanel is the Risk panel: one band with a traffic light on its side (Lit is
// the lamp that is on, 0 red, 1 orange, 2 green), the score, the level text and
// short pairs: Tor, VPN, Botnet and Abuse always, the others only when set or known.
type riskPanel struct {
	Class string // h, m or l: the colour of the lit lamp and the score
	Lit   int
	Score string
	Line  string
	Why   []riskWhy // one row per reason, heaviest first; empty without reasons
	Pairs []riskPair
}

// riskWhy is one reason row: the points (empty when they cannot be stated for sure),
// the text and an optional muted detail.
type riskWhy struct{ Pts, Text, Detail string }

// cappedWeights are the weights (copies of mmdbbuilder/risk.go, pinned by TestLlmsRiskNumbers
// through the llms.txt text) of the only reasons that can lead a score of 100: a recent
// abuse and a Tor exit, the weaker forms never get there with 8 reasons.
var cappedWeights = map[string]int{"botnet": 100, "abuse": 80, "tor": 70}

// riskWhyRows lists the reasons with their points. The points are shown only when they are
// certain: below 100 the first reason is the score less 5 for each further one (and must be
// at least 1); at exactly 100 the score may be capped, so only when the first weight plus 5
// for each further reason reaches 100; never when Reasons was cut to 8.
func riskWhyRows(rec riskRecord, host string) []riskWhy {
	n := len(rec.Reasons)
	if n == 0 {
		return nil
	}
	first := -1
	if !rec.clipped {
		if int(rec.Score) < 100 {
			first = int(rec.Score) - 5*(n-1)
		} else if w := cappedWeights[rec.Reasons[0]]; w+5*(n-1) >= 100 {
			first = w
		}
		if first < 1 {
			first = -1
		}
	}
	out := make([]riskWhy, n)
	for i, name := range rec.Reasons {
		w := riskWhy{Text: strings.ReplaceAll(name, "_", " ")}
		switch {
		case first < 0:
		case i == 0:
			w.Pts = strconv.Itoa(first)
		default:
			w.Pts = "+5"
		}
		switch name {
		case "abuse":
			w.Text = "Attacked our trap pages"
			switch {
			case rec.AbuseHits == 1:
				w.Text += " 1 time"
			case rec.AbuseHits > 1:
				w.Text += " " + fmtInt(int64(rec.AbuseHits)) + " times"
			}
			var d []string
			if t, err := time.Parse("2006-01-02", rec.AbuseLastSeen); err == nil {
				d = append(d, "last on "+t.Format("2 Jan"))
			}
			if rec.AbuseOld {
				d = append(d, "over 30 days ago")
			}
			w.Detail = strings.Join(d, ", ")
		case "tor":
			w.Text = "Tor relay"
			if rec.TorExit {
				w.Text = "Tor exit relay"
			}
		case "vpn":
			w.Text, w.Detail = "VPN", vpnNames[rec.VPNProvider]
		case "hosting":
			w.Text, w.Detail = "Hosting network", clip(host, 64)
		case "unannounced":
			w.Text = "Address space no network announces"
		case "relay":
			w.Text = "Apple Private Relay"
		case "attacker":
			w.Text = "On attacker blocklists"
			switch {
			case rec.AttackerLists == 1:
				w.Text = "On 1 attacker blocklist"
			case rec.AttackerLists > 1:
				w.Text = "On " + strconv.Itoa(int(rec.AttackerLists)) + " attacker blocklists"
			}
		case "spam":
			w.Text = "Reported for forum spam"
			switch {
			case rec.SpamReports == 1:
				w.Text += " 1 time"
			case rec.SpamReports > 1:
				w.Text += " " + fmtInt(int64(rec.SpamReports)) + " times"
			}
			if t, err := time.Parse("2006-01-02", rec.SpamLastSeen); err == nil {
				w.Detail = "last on " + t.Format("2 Jan")
			}
		case "proxy":
			w.Text = "Open proxy"
		case "botnet":
			w.Text, w.Detail = "Botnet control server", rec.BotnetFamily
		case "scanner":
			w.Text, w.Detail = "Known scanner", scannerName(rec.Scanner)
		}
		out[i] = w
	}
	return out
}

// reasonPair names the pair a reason replaces.
var reasonPair = map[string]string{"tor": "Tor", "vpn": "VPN", "botnet": "Botnet", "abuse": "Abuse", "hosting": "Hosting", "unannounced": "Unannounced", "relay": "Private Relay", "attacker": "Attacker", "spam": "Spam", "scanner": "Scanner"}

// riskPanelFor builds the panel of a public address, or nil when the risk file
// is not loaded or the lookup gave nothing usable.
func (s *server) riskPanelFor(a netip.Addr, conn, host string) *riskPanel {
	if !s.public(a) {
		return nil
	}
	rec, st := s.riskCheck(a)
	if st == riskUnknown {
		return nil
	}
	p := &riskPanel{Class: "l", Lit: 2, Score: "0", Line: "No risk found"}
	if st == riskFound {
		p.Score = strconv.Itoa(int(rec.Score))
		switch rec.Level {
		case "high":
			p.Class, p.Lit, p.Line = "h", 0, "High risk"
		case "medium":
			p.Class, p.Lit, p.Line = "m", 1, "Medium risk"
		default:
			p.Class, p.Lit, p.Line = "l", 2, "Low risk"
		}
	}
	// Connection and Cloud are information only: the score never reads them.
	p.Pairs = riskPairs(rec, connLabel[connectionOf(rec, st, conn)], host, s.risk.skipped())
	if st == riskFound {
		if p.Why = riskWhyRows(rec, host); len(p.Why) > 0 {
			// the reasons say what the pairs of their flags would: keep the rest, with no tick
			drop := map[string]bool{}
			for _, r := range rec.Reasons {
				drop[reasonPair[r]] = true
			}
			kept := p.Pairs[:0]
			for _, x := range p.Pairs {
				if !drop[x.K] {
					x.Tick = false
					kept = append(kept, x)
				}
			}
			p.Pairs = kept
		}
	}
	return p
}

// riskPairs are the pairs of the band: Connection (a positive label, with the
// tick), Cloud, Bot (a known crawler or fetcher, only when set), Hosting (the organisation's name), Unannounced, Private Relay and Attacker
// only when set or known, then Tor, VPN, Botnet and Abuse always (`no` when not set, a
// dash when the build skipped that flag: unknown stays unknown).
func riskPairs(rec riskRecord, conn, host string, skipped map[string]bool) []riskPair {
	var p []riskPair
	if conn != "" {
		p = append(p, riskPair{K: "Connection", V: conn, Tick: true})
	}
	if n := cloudNames[rec.CloudProvider]; n != "" {
		if rec.CloudRegion != "" {
			n += " \u00b7 " + rec.CloudRegion
		}
		p = append(p, riskPair{K: "Cloud", V: n})
	}
	if b, ok := botNames[rec.KnownBot]; ok {
		v := b.name
		if rec.KnownBotKind == "user" {
			v += " (user fetch)"
		}
		p = append(p, riskPair{K: "Bot", V: v})
	}
	if rec.Scanner != "" {
		p = append(p, riskPair{K: "Scanner", V: scannerName(rec.Scanner)})
	}
	if rec.Hosting {
		p = append(p, riskPair{K: "Hosting", V: firstNonEmpty(clip(host, 64), "yes")})
	}
	if rec.Unannounced {
		p = append(p, riskPair{K: "Unannounced", V: "yes"})
	}
	if rec.Relay {
		p = append(p, riskPair{K: "Private Relay", V: "yes"})
	}
	if rec.Attacker {
		v := "yes"
		switch {
		case rec.AttackerLists == 1:
			v = "on 1 list"
		case rec.AttackerLists > 1:
			v = "on " + strconv.Itoa(int(rec.AttackerLists)) + " lists"
		}
		p = append(p, riskPair{K: "Attacker", V: v})
	}
	if rec.NetworkFlagged > 0 {
		p = append(p, riskPair{K: "Neighbours", V: strconv.Itoa(int(rec.NetworkFlagged)) + " of 256 flagged"})
	}
	no := func(flag string) string {
		if skipped[flag] {
			return "\u2014"
		}
		return "no"
	}
	tor := no("tor")
	switch {
	case rec.TorExit:
		tor = "exit relay"
	case rec.Tor:
		tor = "relay"
	}
	vpn := no("vpn")
	if rec.VPN {
		vpn = firstNonEmpty(vpnNames[rec.VPNProvider], "yes")
	}
	bot := no("botnet")
	if rec.Botnet {
		bot = firstNonEmpty(rec.BotnetFamily, "yes")
	}
	abuse := no("abuse")
	if rec.Abuse {
		abuse = "yes"
		if rec.AbuseHits > 0 {
			abuse = strconv.FormatUint(uint64(rec.AbuseHits), 10) + " hit"
			if rec.AbuseHits != 1 {
				abuse += "s"
			}
		}
		if t, err := time.Parse("2006-01-02", rec.AbuseLastSeen); err == nil {
			if rec.AbuseHits > 0 {
				abuse += " \u00b7 "
			} else {
				abuse = ""
			}
			abuse += "last " + t.Format("2 Jan")
		}
	}
	return append(p, riskPair{K: "Tor", V: tor}, riskPair{K: "VPN", V: vpn}, riskPair{K: "Botnet", V: bot}, riskPair{K: "Abuse", V: abuse})
}
