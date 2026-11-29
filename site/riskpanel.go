package main

// The risk data: a record of the ip2risk MMDB for an address (flags, a score, a
// level and the reasons), the fields it adds to the JSON API and the Risk panel
// of the visitor's page and of a lookup page. An address with no flag has no
// record: it is shown as score 0, "No risk found" (0 = no risk, 100 = highest).

import (
	"net/netip"
	"regexp"
	"strconv"
	"time"
)

// connLabel is the Connection row of the Risk panel, for the types that are a
// positive signal (hosting is already the Hosting row).
var connLabel = map[string]string{"residential": "Home connection", "mobile": "Mobile network", "isp": "ISP network", "business": "Business network", "education": "Education network", "government": "Government network"}

// cloudNames are the providers of the risk file's cloud_provider key and how the
// Cloud row shows them.
var cloudNames = map[string]string{"aws": "AWS", "google": "Google Cloud", "azure": "Microsoft Azure", "oracle": "Oracle Cloud", "cloudflare": "Cloudflare", "fastly": "Fastly", "linode": "Akamai (Linode)", "digitalocean": "DigitalOcean", "vultr": "Vultr", "huawei": "Huawei Cloud", "hostinger": "Hostinger"}

var cloudRegionRE = regexp.MustCompile(`^[a-z0-9-]{1,48}$`)

// riskRecord is a record of the ip2risk MMDB. A key is present only when true
// or known.
type riskRecord struct {
	Hosting       bool     `maxminddb:"hosting"`
	Tor           bool     `maxminddb:"tor"`
	TorExit       bool     `maxminddb:"tor_exit"`
	Relay         bool     `maxminddb:"relay"`
	Unannounced   bool     `maxminddb:"unannounced"`
	Abuse         bool     `maxminddb:"abuse"`           // probed the trap paths of our own sites
	AbuseHits     uint32   `maxminddb:"abuse_hits"`      // hits in the last 30 days
	AbuseLastSeen string   `maxminddb:"abuse_last_seen"` // YYYY-MM-DD
	Botnet        bool     `maxminddb:"botnet"`
	BotnetFamily  string   `maxminddb:"botnet_family"`
	Score         uint16   `maxminddb:"risk_score"`
	Level         string   `maxminddb:"risk_level"`
	Reasons       []string `maxminddb:"risk_reasons"`
	Connection    string   `maxminddb:"connection"` // per /24: residential, mobile, business or education
	CloudProvider string   `maxminddb:"cloud_provider"`
	CloudRegion   string   `maxminddb:"cloud_region"`
	hasConn       bool     // set by norm: the record had a connection key, whatever its value
}

// norm trims what a page or the API repeats: the strings are short in a good
// file and are cut here in a bad one.
func (r *riskRecord) norm() {
	r.hasConn = r.Connection != "" || r.CloudProvider != ""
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
	case "residential", "mobile", "business", "education":
	default:
		r.Connection = ""
	}
	r.BotnetFamily = clip(r.BotnetFamily, 48)
	if _, err := time.Parse("2006-01-02", r.AbuseLastSeen); err != nil {
		r.AbuseLastSeen = ""
	}
	if len(r.Reasons) > 8 {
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
	return r.Hosting || r.Unannounced || r.Abuse || r.Tor || r.TorExit || r.Relay || r.Botnet || r.BotnetFamily != "" || len(r.Reasons) > 0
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
// A record with only a connection (no flag, no score, no level) means "no flag;
// connection known": riskNone, carrying the connection. Anything else is unusable.
func riskDecide(rec riskRecord) (riskRecord, riskState) {
	if rec.valid() {
		return rec, riskFound
	}
	if rec.Score == 0 && rec.Level == "" && !rec.flags() && rec.hasConn {
		return riskRecord{Connection: rec.Connection, CloudProvider: rec.CloudProvider, CloudRegion: rec.CloudRegion}, riskNone
	}
	return riskRecord{}, riskUnknown
}

// connectionOf is the connection shown: on a hosting record always "hosting"
// (hosting wins), else the /24 value of the risk file, else the network category.
func connectionOf(rec riskRecord, st riskState, category string) string {
	if st == riskFound && rec.Hosting {
		return "hosting"
	}
	return firstNonEmpty(rec.Connection, category)
}

// riskPanel is the Risk panel: one traffic light (Lit is the lamp that is on,
// 0 red, 1 orange, 2 green), the score, the level line and a row for each flag that is set.
type riskPanel struct {
	Class string // h, m or l: the colour of the lit lamp and the score
	Lit   int
	Score string
	Line  string
	Conn  string // positive first row (ISP network, ...); empty = none
	Rows  []kv
}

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
	// Information only: the score never reads it. Hosting has no positive row.
	p.Conn = connLabel[connectionOf(rec, st, conn)]
	p.Rows = riskRows(rec, host)
	if n := cloudNames[rec.CloudProvider]; n != "" {
		if rec.CloudRegion != "" {
			n += " \u00b7 " + rec.CloudRegion
		}
		p.Rows = append([]kv{{K: "Cloud", V: n}}, p.Rows...)
	}
	return p
}

// riskRows are the flag rows of a record: only the flags that are set. The
// Hosting row names the provider when its name is known.
func riskRows(rec riskRecord, host string) []kv {
	var rows []kv
	// Only the flags that are set are rows; an address on no list has none.
	switch {
	case rec.TorExit:
		rows = append(rows, kv{K: "Tor", V: "Exit relay"})
	case rec.Tor:
		rows = append(rows, kv{K: "Tor", V: "Relay"})
	}
	if rec.Hosting {
		rows = append(rows, kv{K: "Hosting", V: firstNonEmpty(clip(host, 64), "Yes")})
	}
	if rec.Unannounced {
		rows = append(rows, kv{K: "Unannounced", V: "Yes"})
	}
	if rec.Abuse {
		v := "Probed our traps"
		if rec.AbuseHits > 0 {
			v += " \u00b7 " + strconv.FormatUint(uint64(rec.AbuseHits), 10) + " hit"
			if rec.AbuseHits != 1 {
				v += "s"
			}
		}
		if t, err := time.Parse("2006-01-02", rec.AbuseLastSeen); err == nil {
			v += " \u00b7 last " + t.Format("2 Jan 2006")
		}
		rows = append(rows, kv{K: "Abuse", V: v})
	}
	if rec.Botnet {
		v := "Yes"
		if rec.BotnetFamily != "" {
			v = rec.BotnetFamily
		}
		rows = append(rows, kv{K: "Botnet", V: v})
	}
	if rec.Relay {
		rows = append(rows, kv{K: "Private Relay", V: "Yes"})
	}
	return rows
}
