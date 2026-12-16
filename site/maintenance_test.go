package main

import (
	"bytes"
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

	// both set: MAINTENANCE_TOKEN wins, the old one opens nothing and is not mentioned
	s = mtBase(t)
	logs.Reset()
	s.useMaintenance(maintenance{Token: mtTok, OldToken: mtOld, Honeypot: true, Fixes: true})
	if logs.Len() != 0 {
		t.Errorf("log %q", logs.String())
	}
	if h, f, a := mtEndpoints(s, mtTok); !h || !f || !a {
		t.Errorf("both set, new token: honeypot %v, fixes %v, ack %v", h, f, a)
	}
	if h, f, a := mtEndpoints(s, mtOld); h || f || a {
		t.Errorf("both set, old token: honeypot %v, fixes %v, ack %v", h, f, a)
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
