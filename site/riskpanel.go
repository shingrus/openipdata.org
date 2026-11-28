package main

// The risk data: a record of the ip2risk MMDB for an address (flags, a score, a
// level and the reasons), the fields it adds to the JSON API and the Risk panel
// of the visitor's page and of a lookup page. An address with no flag has no
// record, and no record is never "safe": the panel then says "None known".

import (
	"net/netip"
	"strconv"
)

// riskRecord is a record of the ip2risk MMDB. A key is present only when true
// or known.
type riskRecord struct {
	Hosting      bool     `maxminddb:"hosting"`
	Tor          bool     `maxminddb:"tor"`
	TorExit      bool     `maxminddb:"tor_exit"`
	Relay        bool     `maxminddb:"relay"`
	Botnet       bool     `maxminddb:"botnet"`
	BotnetFamily string   `maxminddb:"botnet_family"`
	Score        uint16   `maxminddb:"risk_score"`
	Level        string   `maxminddb:"risk_level"`
	Reasons      []string `maxminddb:"risk_reasons"`
}

// norm trims what a page or the API repeats: the strings are short in a good
// file and are cut here in a bad one.
func (r *riskRecord) norm() {
	r.BotnetFamily = clip(r.BotnetFamily, 48)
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

// riskOf returns the risk record of a public address; ok is false with no risk
// file, no record or an unusable one.
func (s *server) riskOf(a netip.Addr) (rec riskRecord, ok bool) {
	if _, found := s.risk.lookup(a, &rec); !found || !rec.valid() {
		return riskRecord{}, false
	}
	return rec, true
}

// riskPanel is the Risk panel: one traffic light (Lit is the lamp that is on,
// 0 red, 1 orange, 2 green, -1 none), the score, the level line and four rows.
type riskPanel struct {
	Class string // h, m or l: the colour of the lit lamp and the score; empty = none known
	Lit   int
	Score string // the number, or a dash
	Of    bool   // "/100" follows the score
	Line  string
	Rows  []kv
}

func yesOrDash(v bool) string {
	if v {
		return "Yes"
	}
	return dash
}

// riskPanelFor builds the panel of a public address, or nil when the risk file
// is not loaded.
func (s *server) riskPanelFor(a netip.Addr) *riskPanel {
	if !s.risk.status().Loaded || !s.public(a) {
		return nil
	}
	rec, ok := s.riskOf(a)
	p := &riskPanel{Lit: -1, Score: dash, Line: "None known"}
	if ok {
		p.Score, p.Of = strconv.Itoa(int(rec.Score)), true
		switch rec.Level {
		case "high":
			p.Class, p.Lit, p.Line = "h", 0, "High risk"
		case "medium":
			p.Class, p.Lit, p.Line = "m", 1, "Medium risk"
		default:
			p.Class, p.Lit, p.Line = "l", 2, "Low risk"
		}
	}
	tor := dash
	switch {
	case rec.TorExit:
		tor = "Exit relay"
	case rec.Tor:
		tor = "Relay"
	}
	botnet := yesOrDash(rec.Botnet)
	if rec.Botnet && rec.BotnetFamily != "" {
		botnet = rec.BotnetFamily
	}
	p.Rows = []kv{{K: "Tor", V: tor}, {K: "Hosting", V: yesOrDash(rec.Hosting)}, {K: "Botnet", V: botnet}, {K: "Private Relay", V: yesOrDash(rec.Relay)}}
	return p
}
