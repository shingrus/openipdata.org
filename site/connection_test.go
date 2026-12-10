package main

import (
	"strings"
	"testing"
)

// connServer is the risk fixture with an ASN file in which AS64500 (the network
// of 203.0.113.0/24 and 2001:db8::/32) has the given category.
func connServer(t *testing.T, category string) *server {
	t.Helper()
	s := netServer(t, []fixtureRow{{asn: 64500, handle: "EXAMPLE-NET", org: "Example Net", slug: "example-net", cc: "PT", v4: 512,
		country: "Portugal", category: category, v4Prefixes: []string{"203.0.113.0/24"}}})
	s.useRisk("testdata/lookup-risk.mmdb")
	return s
}

func TestConnectionJSON(t *testing.T) {
	for _, c := range []struct{ cat, want string }{
		{"isp", "isp"}, {"business", "business"}, {"education_research", "education"}, {"government_admin", "government"},
		{"hosting", "isp"}, {"cable_dsl_isp", ""}, {"", ""},
	} {
		s := connServer(t, c.cat)
		// A hosting record is always "hosting", whatever the category; the category
		// shows on an address with no record (a hosting category then gives isp: the risk file
		// cleared the network).
		for _, ip := range []string{"203.0.113.11", "203.0.113.9"} {
			b := get(s, "GET", "/json/"+ip).Body.String()
			if !strings.Contains(b, `"prefix":"203.0.113.0/24","connection":"hosting","hosting":true`) {
				t.Errorf("%s %q: %s", ip, c.cat, b)
			}
		}
		b := get(s, "GET", "/json/2001:db8::5").Body.String()
		if c.want == "" {
			if strings.Contains(b, `"connection"`) {
				t.Errorf("%q: connection present: %s", c.cat, b)
			}
		} else if !strings.Contains(b, `"connection":"`+c.want+`","risk_score":0,"risk_level":"none"`) {
			t.Errorf("%q: %s", c.cat, b)
		}
		// the risk keys do not depend on it
		b = get(s, "GET", "/json/203.0.113.9").Body.String()
		if !strings.Contains(b, `"risk_score":75,"risk_level":"high","risk_reasons":["tor","hosting"]`) {
			t.Errorf("%q: risk keys changed: %s", c.cat, b)
		}
	}
	// An address on no list: connection, then the zero score.
	s := connServer(t, "isp")
	b := get(s, "GET", "/json/2001:db8::5").Body.String()
	if !strings.Contains(b, `"connection":"isp","risk_score":0,"risk_level":"none"`) {
		t.Errorf("no record: %s", b)
	}
	// Without the risk file the connection is still there, and risk_level is "unknown".
	nr := netServer(t, []fixtureRow{{asn: 64500, handle: "EXAMPLE-NET", org: "Example Net", cc: "PT", v4: 5, category: "business"}})
	if b := get(nr, "GET", "/json/203.0.113.9").Body.String(); !strings.Contains(b, `"connection":"business"`) || strings.Contains(b, "risk_score") {
		t.Errorf("no risk file: %s", b)
	}
	// Without ASN data the connection comes only from the risk file.
	rs := riskServer(t)
	if b := get(rs, "GET", "/json/2001:db8::5").Body.String(); strings.Contains(b, "connection") {
		t.Errorf("no ASN data: %s", b)
	}
	if b := get(rs, "GET", "/json/203.0.113.11").Body.String(); !strings.Contains(b, `"connection":"hosting"`) {
		t.Errorf("no ASN data, hosting: %s", b)
	}
	if b := get(rs, "GET", "/json/203.0.113.130").Body.String(); !strings.Contains(b, `"connection":"residential"`) {
		t.Errorf("no ASN data, residential: %s", b)
	}
	// A list uses the same lookup.
	if b := get(s, "GET", "/json/203.0.113.9,2001:db8::5").Body.String(); strings.Count(b, `"connection":"isp"`) != 1 || strings.Count(b, `"connection":"hosting"`) != 1 {
		t.Errorf("list: %s", b)
	}
}

func TestConnectionRow(t *testing.T) {
	row := func(label string) string {
		return `<span>Connection <b class="mono">` + label + ` <svg class="up" width="14" height="14" viewBox="0 0 16 16" aria-hidden="true"><use href="#i-ck"/></svg></b></span>`
	}
	for _, c := range []struct{ cat, label string }{
		{"isp", "ISP network"}, {"business", "Business network"}, {"education_research", "Education network"},
		{"government_admin", "Government network"}, {"hosting", "ISP network"}, {"other", ""}, {"", ""},
	} {
		s := connServer(t, c.cat)
		for name, b := range map[string]string{
			"lookup":  get(s, "GET", "/?2001:db8::5").Body.String(), // on no list
			"hosted":  get(s, "GET", "/?203.0.113.11").Body.String(),
			"visitor": fromPeer(s, "/", "127.0.0.1:1", "X-Real-IP", "2001:db8::5").Body.String(),
		} {
			r := b[strings.Index(b, "<h2>Risk</h2>"):]
			r = r[:strings.Index(r, "</section>")]
			if name == "hosted" && !strings.Contains(r, "Hosting network") {
				t.Errorf("hosted row missing")
			}
			if c.label == "" || name == "hosted" { // hosting wins: no positive row beside Hosting
				if strings.Contains(r, "Connection") {
					t.Errorf("%s %q: row present", name, c.cat)
				}
				continue
			}
			if !strings.Contains(r, `<div class="rp">`+row(c.label)+"<span>Tor ") {
				t.Errorf("%s %q: no first row in\n%s", name, c.cat, r)
			}
			if name != "hosted" && (strings.Count(r, "<span>") != 5 || !strings.Contains(r, `<span class="lv">No risk found</span>`)) {
				t.Errorf("%s %q: on no list: %s", name, c.cat, r)
			}
			if name == "hosted" {
				continue
			}
			if !strings.Contains(b, `<symbol id="i-ck"`) || !strings.Contains(b, `<use href="#i-ck"/>`) {
				t.Errorf("%s: no i-ck symbol", name)
			}
		}
	}
}

func TestConnectionPerSlash24(t *testing.T) {
	s := connServer(t, "isp")
	// connection-only record: residential overrides isp, score 0
	b := get(s, "GET", "/json/203.0.113.130").Body.String()
	if !strings.Contains(b, `"connection":"residential","risk_score":0,"risk_level":"none"`) || strings.Contains(b, `"hosting"`) {
		t.Errorf("residential: %s", b)
	}
	// hosting wins: the fixture's .32 is hosting with a mobile record, which is ignored
	b = get(s, "GET", "/json/203.0.113.32").Body.String()
	if !strings.Contains(b, `"connection":"hosting","hosting":true,"tor":true`) || !strings.Contains(b, `"risk_score":45,"risk_level":"medium"`) {
		t.Errorf("hosting wins: %s", b)
	}
	// flagged mobile outside hosting: the connection, the score kept
	b = get(s, "GET", "/json/203.0.113.70").Body.String()
	if !strings.Contains(b, `"connection":"mobile","tor":true`) || strings.Contains(b, `"hosting"`) || !strings.Contains(b, `"risk_score":40,"risk_level":"medium"`) {
		t.Errorf("flagged mobile: %s", b)
	}
	h0 := get(s, "GET", "/?203.0.113.70").Body.String()
	i, j := strings.Index(h0, "Mobile network"), strings.Index(h0, "Tor relay")
	if i < 0 || j < 0 || j > i || strings.Contains(h0, "ISP network") {
		t.Errorf("mobile panel: %d %d", i, j)
	}
	// hosting record under an isp network: still "hosting", no positive row
	if h := get(s, "GET", "/?203.0.113.32").Body.String(); strings.Contains(h, "<span>Connection <b") {
		t.Error("positive row beside Hosting")
	}
	// hosting network: no connection from the file, no positive row
	hs := connServer(t, "hosting")
	if b := get(hs, "GET", "/json/203.0.113.32").Body.String(); !strings.Contains(b, `"connection":"hosting"`) {
		t.Errorf("hosting category: %s", b)
	}
	if h := get(hs, "GET", "/?203.0.113.32").Body.String(); strings.Contains(h, "<span>Connection <b") {
		t.Error("positive row for hosting")
	}
	// the network category still shows where the file has none
	if b := get(s, "GET", "/json/2001:db8::5").Body.String(); !strings.Contains(b, `"connection":"isp"`) {
		t.Errorf("fallback: %s", b)
	}
	// panels
	h := get(s, "GET", "/?203.0.113.130").Body.String()
	if !strings.Contains(h, "Home connection") || !strings.Contains(h, "No risk found") || strings.Contains(h, "ISP network") {
		t.Errorf("residential panel missing")
	}
	h = get(s, "GET", "/?203.0.113.32").Body.String()
	if strings.Contains(h, "Mobile network") || !strings.Contains(h, "Tor relay") {
		t.Errorf("hosting panel shows the mobile row")
	}
}
