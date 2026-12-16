package main

import (
	"bytes"
	"crypto/sha256"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

const (
	mtTok = "a-long-random-maintenance-secret"
	mtOld = "a-long-random-old-honeypot-secret"
)

// mtServer is a server with a fake Redis and the maintenance settings m.
func mtServer(t *testing.T, m maintenance) *server {
	t.Helper()
	s := mtBase(t)
	s.useMaintenance(m)
	return s
}

// mtBase is the server before the maintenance settings.
func mtBase(t *testing.T) *server {
	t.Helper()
	r := newHPRedis(t)
	s := fixtureServer(t)
	s.useBeacon("", r.addr)
	return s
}

// mtCall sends a request with a bearer token and returns the answer.
func mtCall(s http.Handler, method, path, token string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, nil)
	r.RemoteAddr = "127.0.0.1:1"
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}

// mtEndpoints says which of the three endpoints answer the token with
// something else than an unknown path of the same method answers.
func mtEndpoints(s http.Handler, token string) (honeypot, fixes, ack bool) {
	served := func(method, path string) bool {
		got, ref := mtCall(s, method, path, token), mtCall(s, method, "/api/zzz", token)
		return got.Code != ref.Code || got.Body.String() != ref.Body.String()
	}
	return served("GET", "/api/honeypot"), served("GET", "/api/fixes"), served("POST", "/api/fixes/ack")
}

func TestMaintenanceTokenAlone(t *testing.T) {
	// the defaults of main: HONEYPOT on, FIXES off
	s := mtServer(t, maintenance{Token: mtTok, Honeypot: true})
	if s.hp == nil || s.fixesOn() {
		t.Fatalf("hp %v, fixes %v", s.hp != nil, s.fixesOn())
	}
	if h, f, a := mtEndpoints(s, mtTok); !h || f || a {
		t.Errorf("honeypot %v, fixes %v, ack %v", h, f, a)
	}
	// a wrong token answers like an unknown path
	if h, f, a := mtEndpoints(s, mtTok+"x"); h || f || a {
		t.Errorf("wrong token: honeypot %v, fixes %v, ack %v", h, f, a)
	}
	if h, _, _ := mtEndpoints(s, ""); h {
		t.Error("no token served")
	}
}

func TestMaintenanceFixesOn(t *testing.T) {
	s := mtServer(t, maintenance{Token: mtTok, Honeypot: true, Fixes: true})
	if h, f, a := mtEndpoints(s, mtTok); !h || !f || !a {
		t.Errorf("honeypot %v, fixes %v, ack %v", h, f, a)
	}
	// both compare against the same hash
	if s.hp.token != s.fx.token {
		t.Error("the two features hold different token hashes")
	}
	if h, f, a := mtEndpoints(s, mtTok+"x"); h || f || a {
		t.Errorf("wrong token: honeypot %v, fixes %v, ack %v", h, f, a)
	}
}

func TestMaintenanceHoneypotOff(t *testing.T) {
	s := mtServer(t, maintenance{Token: mtTok, Fixes: true})
	if s.hp != nil || !s.fixesOn() {
		t.Fatalf("hp %v, fixes %v", s.hp != nil, s.fixesOn())
	}
	if h, f, a := mtEndpoints(s, mtTok); h || !f || !a {
		t.Errorf("honeypot %v, fixes %v, ack %v", h, f, a)
	}
	// the trap paths are plain 404s without bait
	if w := get(s, "GET", "/.env"); w.Code != 404 || strings.Contains(w.Body.String(), "APP_KEY") {
		t.Errorf("/.env: %d", w.Code)
	}
}

func TestMaintenanceFixesNeedRedis(t *testing.T) {
	s := fixtureServer(t)
	s.useMaintenance(maintenance{Token: mtTok, Honeypot: true, Fixes: true})
	if s.fixesOn() || s.fx != nil {
		t.Error("location reports on without Redis")
	}
	if s.hp == nil {
		t.Error("honeypot off because the reports have no Redis")
	}
}

func TestMaintenanceNoTokenIsOff(t *testing.T) {
	for _, m := range []maintenance{
		{Honeypot: true, Fixes: true},
		{Token: "short", Honeypot: true, Fixes: true},
		{Token: "has a blank in the middle of it", Honeypot: true, Fixes: true},
		{Token: strings.Repeat("a", 201), Honeypot: true, Fixes: true},
		{OldToken: "short", Honeypot: true, Fixes: true},
	} {
		s := mtServer(t, m)
		if s.hp != nil || s.fx != nil {
			t.Errorf("%+v: a feature is on", m)
		}
		// the three endpoints answer like an unknown path, with any token and none
		for _, tok := range []string{"", mtTok, mtOld, m.Token, m.OldToken} {
			if h, f, a := mtEndpoints(s, tok); h || f || a {
				t.Errorf("%+v, bearer %q: honeypot %v, fixes %v, ack %v", m, tok, h, f, a)
			}
		}
	}
	// the length limits
	for tok, on := range map[string]bool{strings.Repeat("a", 15): false, strings.Repeat("a", 16): true, strings.Repeat("a", 200): true, strings.Repeat("a", 201): false} {
		if s := mtServer(t, maintenance{Token: tok, Honeypot: true}); (s.hp != nil) != on {
			t.Errorf("token of %d characters: on = %v", len(tok), s.hp != nil)
		}
	}
}

// useLog collects the log lines of a test.
func useLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var b bytes.Buffer
	log.SetOutput(&b)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return &b
}

func TestMaintenanceOldName(t *testing.T) {
	// MAINTENANCE_TOKEN empty: HONEYPOT_TOKEN is the token, with one log line
	s := mtBase(t)
	logs := useLog(t)
	s.useMaintenance(maintenance{OldToken: mtOld, Honeypot: true, Fixes: true})
	if l := logs.String(); strings.Count(l, "HONEYPOT_TOKEN is the old name of MAINTENANCE_TOKEN") != 1 || strings.Count(l, "\n") != 1 || strings.Contains(l, mtOld) {
		t.Errorf("log %q", l)
	}
	if h, f, a := mtEndpoints(s, mtOld); !h || !f || !a {
		t.Errorf("old name: honeypot %v, fixes %v, ack %v", h, f, a)
	}

	// both set: MAINTENANCE_TOKEN wins, the old one opens nothing; one line asks to remove it
	s = mtBase(t)
	logs.Reset()
	s.useMaintenance(maintenance{Token: mtTok, OldToken: mtOld, Honeypot: true, Fixes: true})
	if l := logs.String(); strings.Count(l, "HONEYPOT_TOKEN is ignored (MAINTENANCE_TOKEN is set): remove it") != 1 || strings.Count(l, "\n") != 1 || strings.Contains(l, mtOld) || strings.Contains(l, mtTok) {
		t.Errorf("log %q", l)
	}
	if h, f, a := mtEndpoints(s, mtTok); !h || !f || !a {
		t.Errorf("both set, new token: honeypot %v, fixes %v, ack %v", h, f, a)
	}
	if h, f, a := mtEndpoints(s, mtOld); h || f || a {
		t.Errorf("both set, old token: honeypot %v, fixes %v, ack %v", h, f, a)
	}
}

// An invalid MAINTENANCE_TOKEN is never replaced by a valid HONEYPOT_TOKEN: both features stay off
// and the old secret gets the unknown-path answers.
func TestMaintenanceInvalidNewTokenNoFallback(t *testing.T) {
	s := mtBase(t)
	logs := useLog(t)
	s.useMaintenance(maintenance{Token: "short", OldToken: mtOld, Honeypot: true, HoneypotExplicit: true, Fixes: true})
	if s.hp != nil || s.fx != nil {
		t.Fatalf("hp %v, fx %v", s.hp != nil, s.fx != nil)
	}
	want := "HONEYPOT_TOKEN is ignored (MAINTENANCE_TOKEN is set): remove it\n"
	if l := logs.String(); !strings.Contains(l, want) || strings.Count(l, "\n") != 2 || strings.Contains(l, mtOld) {
		t.Errorf("log %q", l)
	}
	for _, tok := range []string{mtOld, "short", "", mtTok} {
		if h, f, a := mtEndpoints(s, tok); h || f || a {
			t.Errorf("bearer %q: honeypot %v, fixes %v, ack %v", tok, h, f, a)
		}
	}
}

func TestMaintenanceNeverLogsTheToken(t *testing.T) {
	logs := useLog(t)
	bad := []string{"short-secret", "has a blank in the middle of it", strings.Repeat("x", 201)}
	for _, tok := range bad {
		mtServer(t, maintenance{Token: tok, Honeypot: true, Fixes: true})
		mtServer(t, maintenance{OldToken: tok, Honeypot: true, Fixes: true})
	}
	// valid tokens, and the case of FIXES on without Redis
	for _, tok := range []string{mtTok, mtOld} {
		mtServer(t, maintenance{Token: tok, Honeypot: true, Fixes: true})
		mtServer(t, maintenance{OldToken: tok, Honeypot: true, Fixes: true})
		fixtureServer(t).useMaintenance(maintenance{Token: tok, Fixes: true})
	}
	l := logs.String()
	if l == "" {
		t.Fatal("nothing logged")
	}
	for _, tok := range append(bad, mtTok, mtOld) {
		if strings.Contains(l, tok) {
			t.Errorf("a token is in the log: %q", l)
		}
	}
	if !strings.Contains(l, "MAINTENANCE_TOKEN is not 16 to 200 printable characters") || !strings.Contains(l, "FIXES is on but there is no Redis") {
		t.Errorf("log %q", l)
	}
}

func TestOnOff(t *testing.T) {
	for _, c := range []struct {
		in      string
		def, on bool
		bad     bool
	}{
		{"", true, true, false}, {"", false, false, false},
		{"on", false, true, false}, {"on", true, true, false},
		{"off", true, false, false}, {"off", false, false, false},
		{"ON", true, false, true}, {"Off", true, false, true}, {"true", true, false, true}, {"1", false, false, true}, {" on", false, false, true}, {"yes", true, false, true},
	} {
		got, err := onOff(c.in, c.def)
		if (err != nil) != c.bad || (!c.bad && got != c.on) {
			t.Errorf("onOff(%q, %v) = %v, %v", c.in, c.def, got, err)
		}
	}
}

// envOf is a getenv over a map.
func envOf(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

// logLines are the lines of the log without the time stamp.
func logLines(b *bytes.Buffer) []string {
	var out []string
	for _, l := range strings.Split(strings.TrimSpace(b.String()), "\n") {
		if l != "" {
			out = append(out, strings.SplitN(l, " ", 3)[2])
		}
	}
	return out
}

// useEnv runs maintenanceFromEnv and useMaintenance on a server with Redis and returns the server and the log lines.
func useEnv(t *testing.T, env map[string]string) (*server, []string) {
	t.Helper()
	s := mtBase(t)
	logs := useLog(t)
	s.useMaintenance(maintenanceFromEnv(envOf(env)))
	return s, logLines(logs)
}

// The production env of 2026-12-16: HONEYPOT_TOKEN set, nothing else.
func TestMaintenanceOldProductionEnv(t *testing.T) {
	s, lines := useEnv(t, map[string]string{"HONEYPOT_TOKEN": mtOld})
	if s.hp == nil || s.fx != nil || s.fixesOn() {
		t.Fatalf("hp %v, fx %v", s.hp != nil, s.fx != nil)
	}
	if s.hp.token != sha256.Sum256([]byte(mtOld)) {
		t.Error("the token hash differs from the one of HONEYPOT_TOKEN")
	}
	if h, f, a := mtEndpoints(s, mtOld); !h || f || a {
		t.Errorf("honeypot %v, fixes %v, ack %v", h, f, a)
	}
	if len(lines) != 1 || lines[0] != "HONEYPOT_TOKEN is the old name of MAINTENANCE_TOKEN: rename it in the env file" {
		t.Errorf("log %q", lines)
	}
}

// The env after the rename: MAINTENANCE_TOKEN valid and FIXES=on.
func TestMaintenanceProductionEnv(t *testing.T) {
	s, lines := useEnv(t, map[string]string{"MAINTENANCE_TOKEN": mtTok, "FIXES": "on"})
	if s.hp == nil || s.fx == nil {
		t.Fatalf("hp %v, fx %v", s.hp != nil, s.fx != nil)
	}
	if len(lines) != 0 {
		t.Errorf("log %q", lines)
	}
	if h, f, a := mtEndpoints(s, mtTok); !h || !f || !a {
		t.Errorf("right bearer: honeypot %v, fixes %v, ack %v", h, f, a)
	}
	for _, tok := range []string{mtTok + "x", mtOld, "", "short"} {
		if h, f, a := mtEndpoints(s, tok); h || f || a {
			t.Errorf("bearer %q: honeypot %v, fixes %v, ack %v", tok, h, f, a)
		}
	}
}

func TestMaintenanceFromEnv(t *testing.T) {
	for _, c := range []struct {
		name     string
		env      map[string]string
		hp, fx   bool
		hpHash   string // the token the honeypot hash must be of
		wantLogs []string
	}{
		{"nothing", nil, false, false, "", nil},
		{"new token", map[string]string{"MAINTENANCE_TOKEN": mtTok}, true, false, mtTok, nil},
		{"new token, fixes on", map[string]string{"MAINTENANCE_TOKEN": mtTok, "FIXES": "on"}, true, true, mtTok, nil},
		{"new token, both explicitly on (production)", map[string]string{"MAINTENANCE_TOKEN": mtTok, "HONEYPOT": "on", "FIXES": "on"}, true, true, mtTok, nil},
		{"new token, honeypot off", map[string]string{"MAINTENANCE_TOKEN": mtTok, "HONEYPOT": "off", "FIXES": "on"}, false, true, "", nil},
		{"point 1: leftover FIXES_TOKEN", map[string]string{"MAINTENANCE_TOKEN": mtTok, "FIXES_TOKEN": "leftover-secret-value-123"}, true, false, mtTok,
			[]string{"FIXES_TOKEN is no longer read: remove it (the location reports use MAINTENANCE_TOKEN and FIXES=on)"}},
		{"point 1: FIXES_TOKEN alone is no token", map[string]string{"FIXES_TOKEN": mtTok, "FIXES": "on"}, false, false, "",
			[]string{"FIXES_TOKEN is no longer read: remove it (the location reports use MAINTENANCE_TOKEN and FIXES=on)", "FIXES is on but MAINTENANCE_TOKEN is empty: no location reports"}},
		{"point 2: fixes on, no token", map[string]string{"FIXES": "on"}, false, false, "",
			[]string{"FIXES is on but MAINTENANCE_TOKEN is empty: no location reports"}},
		{"point 2: honeypot explicitly on, no token", map[string]string{"HONEYPOT": "on"}, false, false, "",
			[]string{"HONEYPOT is on but MAINTENANCE_TOKEN is empty: no honeypot"}},
		{"point 2: honeypot default, no token: quiet", map[string]string{"HONEYPOT": ""}, false, false, "", nil},
		{"point 3: both set", map[string]string{"MAINTENANCE_TOKEN": mtTok, "HONEYPOT_TOKEN": mtOld}, true, false, mtTok,
			[]string{"HONEYPOT_TOKEN is ignored (MAINTENANCE_TOKEN is set): remove it"}},
		{"point 4: new invalid, old valid: no fallback", map[string]string{"MAINTENANCE_TOKEN": "short", "HONEYPOT_TOKEN": mtOld, "HONEYPOT": "on", "FIXES": "on"}, false, false, "",
			[]string{"HONEYPOT_TOKEN is ignored (MAINTENANCE_TOKEN is set): remove it", "MAINTENANCE_TOKEN is not 16 to 200 printable characters without blanks: no honeypot, no location reports"}},
		{"point 4: both invalid", map[string]string{"MAINTENANCE_TOKEN": "short", "HONEYPOT_TOKEN": "tiny", "HONEYPOT": "on", "FIXES": "on"}, false, false, "",
			[]string{"HONEYPOT_TOKEN is ignored (MAINTENANCE_TOKEN is set): remove it", "MAINTENANCE_TOKEN is not 16 to 200 printable characters without blanks: no honeypot, no location reports"}},
		{"point 4: old invalid alone", map[string]string{"HONEYPOT_TOKEN": "tiny", "FIXES": "on"}, false, false, "",
			[]string{"HONEYPOT_TOKEN is the old name of MAINTENANCE_TOKEN: rename it in the env file", "HONEYPOT_TOKEN is not 16 to 200 printable characters without blanks: no location reports"}},
		{"point 5: only the honeypot is on (explicit)", map[string]string{"MAINTENANCE_TOKEN": "short", "HONEYPOT": "on"}, false, false, "",
			[]string{"MAINTENANCE_TOKEN is not 16 to 200 printable characters without blanks: no honeypot"}},
		{"point 5: honeypot on by default is not named", map[string]string{"MAINTENANCE_TOKEN": "short"}, false, false, "",
			[]string{"MAINTENANCE_TOKEN is not 16 to 200 printable characters without blanks"}},
		{"point 5: only the fixes are on", map[string]string{"MAINTENANCE_TOKEN": "short", "HONEYPOT": "off", "FIXES": "on"}, false, false, "",
			[]string{"MAINTENANCE_TOKEN is not 16 to 200 printable characters without blanks: no location reports"}},
		{"point 5: nothing is on", map[string]string{"MAINTENANCE_TOKEN": "short", "HONEYPOT": "off"}, false, false, "",
			[]string{"MAINTENANCE_TOKEN is not 16 to 200 printable characters without blanks"}},
		{"point 6: bad HONEYPOT is off", map[string]string{"MAINTENANCE_TOKEN": mtTok, "HONEYPOT": "maybe"}, false, false, "",
			[]string{"HONEYPOT is not on or off: honeypot off"}},
		{"point 6: HONEYPOT=Off is off", map[string]string{"MAINTENANCE_TOKEN": mtTok, "HONEYPOT": "Off"}, false, false, "",
			[]string{"HONEYPOT is not on or off: honeypot off"}},
		{"point 6: HONEYPOT=false is off", map[string]string{"MAINTENANCE_TOKEN": mtTok, "HONEYPOT": "false"}, false, false, "",
			[]string{"HONEYPOT is not on or off: honeypot off"}},
		{"point 6: bad FIXES is off", map[string]string{"MAINTENANCE_TOKEN": mtTok, "FIXES": "ON"}, true, false, mtTok,
			[]string{"FIXES is not on or off: location reports off"}},
	} {
		s, lines := useEnv(t, c.env)
		if (s.hp != nil) != c.hp || (s.fx != nil) != c.fx {
			t.Errorf("%s: hp %v, fx %v", c.name, s.hp != nil, s.fx != nil)
		}
		if c.hpHash != "" && (s.hp == nil || s.hp.token != sha256.Sum256([]byte(c.hpHash))) {
			t.Errorf("%s: wrong token hash", c.name)
		}
		if c.fx && (s.fx == nil || s.fx.token != sha256.Sum256([]byte(mtTok))) {
			t.Errorf("%s: wrong fixes token hash", c.name)
		}
		if strings.Join(lines, "\n") != strings.Join(c.wantLogs, "\n") {
			t.Errorf("%s: log %q, want %q", c.name, lines, c.wantLogs)
		}
		for _, l := range lines {
			for _, v := range c.env {
				if len(v) >= 16 && strings.Contains(l, v) {
					t.Errorf("%s: a value is in the log: %q", c.name, l)
				}
			}
		}
	}
}
