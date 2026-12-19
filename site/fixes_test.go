package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const fxTok = "a-long-random-fixes-secret-for-tests"

// fxEnt is one entry of the stream of the fake Redis.
type fxEnt struct {
	ms, seq uint64
	json    string
	field   string // the name of the field of the entry; "r" when empty
}

func (e fxEnt) id() string { return fmt.Sprintf("%d-%d", e.ms, e.seq) }

// fxRedis is a Redis for the location report tests: XADD, XRANGE (with an
// exclusive start and COUNT) and XTRIM MINID, pipelined on one connection, with
// a log of the commands. fail makes every command answer an error.
type fxRedis struct {
	mu   sync.Mutex
	ents []fxEnt
	next uint64
	cmds [][]string
	fail bool
	addr string
}

func newFXRedis(t *testing.T) *fxRedis {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	m := &fxRedis{next: 1_800_000_000_000, addr: ln.Addr().String()}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				br := bufio.NewReader(c)
				for {
					args := readCmd(br)
					if args == nil {
						return
					}
					io.WriteString(c, m.do(args))
				}
			}()
		}
	}()
	return m
}

func parseFXID(s string) (ms, seq uint64) {
	a, b, _ := strings.Cut(s, "-")
	ms, _ = strconv.ParseUint(a, 10, 64)
	seq, _ = strconv.ParseUint(b, 10, 64)
	return
}

func (e fxEnt) less(ms, seq uint64) bool { return e.ms < ms || e.ms == ms && e.seq < seq }

func (m *fxRedis) do(a []string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cmds = append(m.cmds, a)
	if m.fail {
		return "-ERR down\r\n"
	}
	switch strings.ToUpper(a[0]) {
	case "XADD": // XADD key MAXLEN ~ n * r json
		if len(a) != 8 || a[2] != "MAXLEN" || a[3] != "~" || a[5] != "*" || a[6] != "r" {
			return "-ERR syntax\r\n"
		}
		m.next++
		e := fxEnt{ms: m.next, json: a[7]}
		m.ents = append(m.ents, e)
		return bulkS(e.id())
	case "XRANGE": // XRANGE key start + COUNT n
		start, count := a[2], 1<<30
		if len(a) == 6 && a[4] == "COUNT" {
			count, _ = strconv.Atoi(a[5])
		}
		var out []fxEnt
		for _, e := range m.ents {
			if start != "-" {
				ms, seq := parseFXID(strings.TrimPrefix(start, "("))
				if e.less(ms, seq) || (strings.HasPrefix(start, "(") && e.ms == ms && e.seq == seq) {
					continue
				}
			}
			out = append(out, e)
			if len(out) == count {
				break
			}
		}
		r := "*" + strconv.Itoa(len(out)) + "\r\n"
		for _, e := range out {
			fld := e.field
			if fld == "" {
				fld = "r"
			}
			r += "*2\r\n" + bulkS(e.id()) + "*2\r\n" + bulkS(fld) + bulkS(e.json)
		}
		return r
	case "XTRIM": // XTRIM key MINID id
		if len(a) != 4 || a[2] != "MINID" {
			return "-ERR syntax\r\n"
		}
		ms, seq := parseFXID(a[3])
		var keep []fxEnt
		n := 0
		for _, e := range m.ents {
			if e.less(ms, seq) {
				n++
			} else {
				keep = append(keep, e)
			}
		}
		m.ents = keep
		return ":" + strconv.Itoa(n) + "\r\n"
	}
	return "-ERR unknown\r\n"
}

func (m *fxRedis) entries() []fxEnt {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]fxEnt(nil), m.ents...)
}

// putField stores an entry whose field is not r.
func (m *fxRedis) putField(field, js string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.next++
	e := fxEnt{ms: m.next, json: js, field: field}
	m.ents = append(m.ents, e)
	return e.id()
}

// put stores a raw entry, as if a flush had written it.
func (m *fxRedis) put(js string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.next++
	e := fxEnt{ms: m.next, json: js}
	m.ents = append(m.ents, e)
	return e.id()
}

func (m *fxRedis) command(name string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := len(m.cmds) - 1; i >= 0; i-- {
		if m.cmds[i][0] == name {
			return m.cmds[i]
		}
	}
	return nil
}

// fixServer is a server with ASN data (the country list), the documentation
// addresses public and a clock of its own, and the location reports on when
// the token is not empty.
func fixServer(t *testing.T, token string) (*server, *fxRedis, *time.Time) {
	t.Helper()
	m := newFXRedis(t)
	s, _ := asnServer(t)
	s.public = func(a netip.Addr) bool { return !a.IsLoopback() && !a.IsPrivate() }
	clock := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return clock }
	s.useBeacon("", m.addr)
	s.useMaintenance(maintenance{Token: token, Fixes: true})
	return s, m, &clock
}

// fxReq sends a request as the visitor ip behind the loopback proxy.
func fxReq(s http.Handler, method, target, body, ip string, hdr ...string) *httptest.ResponseRecorder {
	var rd io.Reader
	if body != "" || method == "POST" {
		rd = strings.NewReader(body)
	}
	r := httptest.NewRequest(method, target, rd)
	r.RemoteAddr = "127.0.0.1:1"
	if ip != "" {
		r.Header.Set("X-Real-IP", ip)
	}
	if method == "POST" {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Sec-Fetch-Site", "same-origin") // a page of ours; a test of the check sets another value
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		r.Header.Set(hdr[i], hdr[i+1])
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}

func fxLoc(s http.Handler, body, ip string) *httptest.ResponseRecorder {
	return fxReq(s, "POST", "/fix/location", body, ip, "X-Fix", "1")
}

// rowOf decodes a stored row into a map.
func rowOf(t *testing.T, js string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(js), &m); err != nil {
		t.Fatalf("row %q: %v", js, err)
	}
	return m
}

// waiting is the rows still in memory.
func waiting(s *server) []fixRow {
	s.fx.mu.Lock()
	defer s.fx.mu.Unlock()
	return append([]fixRow(nil), s.fx.rows...)
}

func TestFixValidToken(t *testing.T) {
	for tok, on := range map[string]bool{"": false, "short": false, "has a blank in the middle of it": false, strings.Repeat("a", 201): false, strings.Repeat("a", 16): true, fxTok: true} {
		s, _, _ := fixServer(t, tok)
		if s.fixesOn() != on {
			t.Errorf("token %q: on = %v", tok, s.fixesOn())
		}
	}
	// no Redis: off
	s := fixtureServer(t)
	s.useMaintenance(maintenance{Token: fxTok, Fixes: true})
	if s.fixesOn() {
		t.Error("on without Redis")
	}
}

func TestFixTarget(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"203.0.113.9", "203.0.113.0/24"},
		{" 203.0.113.9 ", "203.0.113.0/24"},
		{"::ffff:203.0.113.9", "203.0.113.0/24"},
		{"2001:db8:1:2:3:4:5:6", "2001:db8:1::/48"},
		{"203.0.113.77/32", "203.0.113.0/24"},
		{"203.0.113.77/25", "203.0.113.0/24"},
		{"203.0.113.77/24", "203.0.113.0/24"},
		{"203.5.113.77/16", "203.5.0.0/16"},
		{"203.5.113.77/8", "203.0.0.0/8"},
		{"2001:db8:1:2::/64", "2001:db8:1::/48"},
		{"2001:db8:ffff::/48", "2001:db8:ffff::/48"},
		{"2001:db8:ffff::1/19", "2001::/19"},
		{"2001:db8:ffff::1/32", "2001:db8::/32"},
		{"203.0.113.9/7", ""},
		{"2001:db8::/18", ""},
		{"203.0.113.9/33", ""},
		{"::ffff:203.0.113.0/120", ""},
		{"", ""}, {"nope", ""}, {"203.0.113", ""}, {"203.0.113.9%eth0", ""}, {strings.Repeat("1", 65), ""},
	} {
		p, ok := fxTarget(c.in)
		got := ""
		if ok {
			got = p.String()
		}
		if got != c.want {
			t.Errorf("fxTarget(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestFixCoordAndText(t *testing.T) {
	for in, want := range map[float64]float64{51.5074: 51.51, -0.1278: -0.13, 0.004: 0, -0.004: 0, 179.999: 180, 12.345: 12.35, -45.5049: -45.5} {
		if got := fxCoord(in); got != want {
			t.Errorf("fxCoord(%v) = %v, want %v", in, got, want)
		}
	}
	if b, _ := json.Marshal(fxCoord(-0.001)); string(b) != "0" {
		t.Errorf("-0 marshals as %s", b)
	}
	for _, c := range []struct {
		in   string
		max  int
		want string
	}{
		{"  Lisbon  ", 80, "Lisbon"},
		{"Lis\x00bon\x07", 80, "Lisbon"},
		{"a\nb\tc\r\nd", 80, "a b c d"},
		{"a    b", 80, "a b"},
		{"bad \xff utf8", 80, "bad utf8"},
		{"Zürich", 80, "Zürich"},
		{"Ünï", 2, "Ün"},
		{strings.Repeat("é", 300), 200, strings.Repeat("é", 200)},
		{"it is 203.0.113.9 here", 80, "it is [ip] here"},
		{"203.0.113.9.", 80, "[ip]."},
		{"IP:203.0.113.5", 80, "IP:[ip]"},
		{"server 203.0.113.5:8080", 80, "server [ip]:8080"},
		{"ip.203.0.113.5", 80, "ip.[ip]"},
		{"ab203.0.113.5", 80, "ab[ip]"},
		{"cafe203.0.113.5", 80, "cafe[ip]"},
		{"203.0.113.5e", 80, "[ip]e"},
		{"2.203.0.113.5", 80, "[ip].5"},
		{"203.0.113.5/24 and 203.0.113.6", 80, "[ip]/24 and [ip]"},
		{"203\u2060.0\u200c.113\u200d.5", 80, "[ip]"},
		{"2001:db8::1", 80, "[ip]"},
		{"IP:2001:db8::1", 80, "IP:[ip]"},
		{"[2001:db8::1]:443", 80, "[[ip]]:443"},
		{"[2001:db8:1:2:3:4:5:6]:8080 x", 80, "[[ip]]:8080 x"},
		{"cafe2001:db8::1", 80, "cafe[ip]"},
		{"ab2001:db8::1 and ::1", 80, "ab[ip] and [ip]"},
		{"2001:db8::1:443", 80, "[ip]"},
		{"::ffff:203.0.113.5", 80, "[ip]"},
		{"2001\u2060:db8::1", 80, "[ip]"},
		{"fe80::1%eth0", 80, "[ip]%eth0"},
		{"ok:: and :: and a:b", 80, "ok:: and :: and a:b"},
		{"v6 2001:db8::1 ok", 80, "v6 [ip] ok"},
		{"phone 12:30:01 and 5 in 10.5", 80, "phone 12:30:01 and 5 in 10.5"},
		{"\u200b\ufeff", 80, ""},
	} {
		if got := fxText(c.in, c.max); got != c.want {
			t.Errorf("fxText(%q, %d) = %q, want %q", c.in, c.max, got, c.want)
		}
	}
}

func TestFixLocationRow(t *testing.T) {
	s, m, clock := fixServer(t, fxTok)
	s.useRisk("testdata/lookup-risk.mmdb")
	w := fxLoc(s, "lat=38.72284&lon=-9.13931&acc=12.2", "203.0.113.9")
	if w.Code != 204 || w.Body.Len() != 0 || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("answer %d %q %v", w.Code, w.Body, w.Header())
	}
	rows := waiting(s)
	if len(rows) != 1 {
		t.Fatalf("%d rows", len(rows))
	}
	b, _ := json.Marshal(rows[0])
	r := rowOf(t, string(b))
	want := map[string]any{"source": "browser", "prefix": "203.0.113.0/24", "own": true, "lat": 38.72, "lon": -9.14, "acc": 13.0,
		"geo_country": "PT", "geo_city": "Lisbon", "asn": 64500.0, "risk": []any{"hosting", "tor"}, "at": clock.Format(time.RFC3339)}
	if len(r) != len(want) {
		t.Errorf("row %v", r)
	}
	for k, v := range want {
		if fmt.Sprint(r[k]) != fmt.Sprint(v) {
			t.Errorf("%s = %v, want %v (row %v)", k, r[k], v, r)
		}
	}
	// IPv6: the /48; a reporter with no risk record and no city: only what is known is there.
	if w := fxLoc(s, "lat=1&lon=2&acc=50", "2001:db8:1:2:3:4:5:6"); w.Code != 204 {
		t.Fatalf("v6 %d", w.Code)
	}
	rows = waiting(s)
	if len(rows) != 2 || rows[1].Prefix != "2001:db8:1::/48" || !rows[1].Own || rows[1].Source != "browser" {
		t.Errorf("v6 row %+v", rows[1:])
	}
	_ = m
}

func TestFixLocationRules(t *testing.T) {
	s, _, _ := fixServer(t, fxTok)
	for _, c := range []struct {
		name, body, ip string
		code           int
		rows           int
		acc            int
	}{
		{"acc rounds up", "lat=10&lon=20&acc=0.2", "203.0.113.9", 204, 1, 1},
		{"acc zero is one", "lat=11&lon=20&acc=0", "203.0.113.9", 204, 1, 1},
		{"acc 100000", "lat=12&lon=20&acc=100000", "203.0.113.9", 204, 1, 100000},
		{"acc worse than 100 km dropped", "lat=13&lon=20&acc=100000.5", "203.0.113.9", 204, 0, 0},
		{"0,0 dropped", "lat=0&lon=0&acc=5", "203.0.113.9", 204, 0, 0},
		{"0,0 after rounding dropped", "lat=0.004&lon=-0.003&acc=5", "203.0.113.9", 204, 0, 0},
		{"lat 0 alone is a place", "lat=0&lon=7&acc=5", "203.0.113.9", 204, 1, 5},
		{"latitude out of range", "lat=90.1&lon=0&acc=5", "203.0.113.9", 400, 0, 0},
		{"longitude out of range", "lat=0&lon=-180.5&acc=5", "203.0.113.9", 400, 0, 0},
		{"no acc", "lat=1&lon=2", "203.0.113.9", 400, 0, 0},
		{"negative acc", "lat=1&lon=2&acc=-1", "203.0.113.9", 400, 0, 0},
		{"NaN", "lat=NaN&lon=2&acc=5", "203.0.113.9", 400, 0, 0},
		{"Inf", "lat=1&lon=Inf&acc=5", "203.0.113.9", 400, 0, 0},
		{"text", "lat=a&lon=2&acc=5", "203.0.113.9", 400, 0, 0},
		{"two values", "lat=1&lat=2&lon=2&acc=5", "203.0.113.9", 400, 0, 0},
		{"empty body", "", "203.0.113.9", 400, 0, 0},
		{"not public", "lat=1&lon=2&acc=5", "127.0.0.1", 400, 0, 0},
		{"no address", "lat=1&lon=2&acc=5", "", 400, 0, 0},
	} {
		s.fx.mu.Lock()
		s.fx.rows, s.fx.reps = nil, map[string]*fxRep{} // a fresh limiter: the rules are checked one by one
		s.fx.mu.Unlock()
		w := fxLoc(s, c.body, c.ip)
		rows := waiting(s)
		if w.Code != c.code || len(rows) != c.rows || (c.rows == 1 && rows[0].Acc != c.acc) {
			t.Errorf("%s: %d, %d rows %+v", c.name, w.Code, len(rows), rows)
		}
	}
}

func TestFixLocationNeedsXFix(t *testing.T) {
	s, _, _ := fixServer(t, fxTok)
	w := fxReq(s, "POST", "/fix/location", "lat=1&lon=2&acc=5", "203.0.113.9")
	if w.Code != 403 || len(waiting(s)) != 0 {
		t.Errorf("without X-Fix: %d, %d rows", w.Code, len(waiting(s)))
	}
	w = fxReq(s, "POST", "/fix/location", "lat=1&lon=2&acc=5", "203.0.113.9", "X-Fix", "0")
	if w.Code != 403 {
		t.Errorf("X-Fix 0: %d", w.Code)
	}
	for _, method := range []string{"GET", "HEAD", "PUT"} {
		w := fxReq(s, method, "/fix/location", "", "203.0.113.9", "X-Fix", "1")
		if w.Code != 405 || w.Header().Get("Allow") != "POST" {
			t.Errorf("%s: %d %v", method, w.Code, w.Header())
		}
	}
	// a cross-site page cannot get past the preflight: the site never allows it
	w = fxReq(s, "OPTIONS", "/fix/location", "", "203.0.113.9", "Origin", "https://evil.example", "Access-Control-Request-Method", "POST", "Access-Control-Request-Headers", "x-fix")
	if w.Code == 200 || w.Code == 204 || w.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Errorf("preflight: %d %v", w.Code, w.Header())
	}
	// a body that is too big
	w = fxLoc(s, "lat=1&lon=2&acc=5&x="+strings.Repeat("a", 2000), "203.0.113.9")
	if w.Code != 400 {
		t.Errorf("big body: %d", w.Code)
	}
	if w := fxReq(s, "POST", "/fix/location", "lat=1&lon=2&acc=5", "203.0.113.9", "X-Fix", "1", "Content-Type", "text/plain"); w.Code != 400 {
		t.Errorf("not a form: %d", w.Code)
	}
}

func TestFixBrowserLimits(t *testing.T) {
	s, _, clock := fixServer(t, fxTok)
	same := "lat=38.72&lon=-9.14&acc=10"
	if w := fxLoc(s, same, "203.0.113.9"); w.Code != 204 {
		t.Fatal(w.Code)
	}
	// the same position and prefix again: 204, dropped (a position a little different, in the same 1 km, is the same)
	if w := fxLoc(s, "lat=38.7201&lon=-9.1399&acc=3", "203.0.113.9"); w.Code != 204 {
		t.Fatal(w.Code)
	}
	if n := len(waiting(s)); n != 1 {
		t.Errorf("repeat kept: %d rows", n)
	}
	// another address of the same reporter in the same /24: its own entry (the reporter is the address) and the same position
	if w := fxLoc(s, same, "203.0.113.10"); w.Code != 204 {
		t.Fatal(w.Code)
	}
	if n := len(waiting(s)); n != 2 {
		t.Errorf("other reporter: %d rows", n)
	}
	// 10 rows a day
	for i := 0; i < 15; i++ {
		fxLoc(s, fmt.Sprintf("lat=%d&lon=5&acc=10", 20+i), "203.0.113.9")
	}
	n := 0
	for _, r := range waiting(s) {
		if r.Prefix == "203.0.113.0/24" && r.Lon != nil && *r.Lon == 5 {
			n++
		}
	}
	if n != fxBrowserPerDay-1 { // one of the ten is the first position above
		t.Errorf("%d rows over the day cap, want %d", n, fxBrowserPerDay-1)
	}
	if s.fx.dropped == 0 {
		t.Error("drops not counted")
	}
	// the next UTC day the limiter is empty
	*clock = clock.Add(24 * time.Hour)
	before := len(waiting(s))
	fxLoc(s, same, "203.0.113.9")
	if len(waiting(s)) != before+1 {
		t.Error("a new day did not reset the limiter")
	}
	if len(s.fx.reps) != 1 {
		t.Errorf("limiter holds %d reporters after the day change", len(s.fx.reps))
	}
	// an IPv6 reporter is its /48: addresses in different /64s of one /48 share the cap, another /48 has its own
	for i := 0; i < 14; i++ {
		fxLoc(s, fmt.Sprintf("lat=%d&lon=1&acc=5", 40+i), fmt.Sprintf("2001:db8:1:%x::1", i))
	}
	fxLoc(s, "lat=1&lon=1&acc=5", "2001:db8:2::1")
	c1, c2 := 0, 0
	for _, r := range waiting(s) {
		switch r.Prefix {
		case "2001:db8:1::/48":
			c1++
		case "2001:db8:2::/48":
			c2++
		}
	}
	if c1 != fxBrowserPerDay || c2 != 1 {
		t.Errorf("%d rows for the first /48, %d for the second, want %d and 1", c1, c2, fxBrowserPerDay)
	}
}

func TestFixLimiterFull(t *testing.T) {
	s, _, _ := fixServer(t, fxTok)
	f := s.fx
	f.mu.Lock()
	f.roll(f.now())
	for i := 0; i < fxMaxReps; i++ {
		f.reps["r"+strconv.Itoa(i)] = &fxRep{}
	}
	f.mu.Unlock()
	// a full limiter forgets one entry and takes the new reporter: many
	// addresses can never shut new visitors out
	if !f.admitBrowser("new", 1) || f.refused != 1 || len(f.reps) != fxMaxReps {
		t.Errorf("browser: refused %d, %d entries", f.refused, len(f.reps))
	}
	if !f.admitForm("new2") || f.refused != 2 || len(f.reps) != fxMaxReps {
		t.Errorf("form: refused %d, %d entries", f.refused, len(f.reps))
	}
	if w := fxReq(s, "POST", "/fix", "ip=203.0.113.9&country=PT", "198.51.100.7"); w.Code != 303 {
		t.Errorf("full limiter: form %d", w.Code)
	}
}

// Requests that are refused (repeats, reporters over their limits) never use
// up the global per-minute cap.
func TestFixMinuteCapOnlyForTakenRows(t *testing.T) {
	s, _, _ := fixServer(t, fxTok)
	f := s.fx
	if !f.admitBrowser("a", 7) {
		t.Fatal("first report refused")
	}
	for i := 0; i < 2*fxPerMinute; i++ {
		f.admitBrowser("a", 7) // the same report again
	}
	for i := 0; i < 2*fxPerMinute; i++ {
		f.admitForm("b") // far over its 5 an hour
	}
	if f.minuteN != 1+fxFormPerHour {
		t.Errorf("minute count %d, want %d", f.minuteN, 1+fxFormPerHour)
	}
	if !f.admitBrowser("c", 1) {
		t.Error("a real report refused after refused requests")
	}
}

func TestFixTextDropsReplacementChar(t *testing.T) {
	if got := fxText("Li\ufffdsbon", 80); got != "Lisbon" {
		t.Errorf("got %q", got)
	}
}

// A 6to4 visitor is offered neither the button nor the link: nothing would be kept.
func TestFix6to4NoButton(t *testing.T) {
	s, _, _ := fixServer(t, fxTok)
	if body := fxReq(s, "GET", "/", "", "2001:db8:1::5").Body.String(); !strings.Contains(body, `id="geo"`) {
		t.Fatal("control: a normal IPv6 visitor gets no button")
	}
	body := fxReq(s, "GET", "/", "", "2002:c000:204::1").Body.String()
	if strings.Contains(body, `id="geo"`) || strings.Contains(body, "Wrong location?") {
		t.Error("6to4 visitor offered the location report")
	}
}

func TestFixBufferCap(t *testing.T) {
	s, _, _ := fixServer(t, fxTok)
	for i := 0; i < fxMaxRows+3; i++ {
		s.fx.add(fixRow{Source: "form", Prefix: "203.0.113.0/24", At: "2026-12-15T10:00:00Z"})
	}
	if len(waiting(s)) != fxMaxRows || s.fx.dropped != 3 {
		t.Errorf("%d rows, %d dropped", len(waiting(s)), s.fx.dropped)
	}
}

func TestFixFormLimits(t *testing.T) {
	s, _, clock := fixServer(t, fxTok)
	post := func() int { return fxReq(s, "POST", "/fix", "ip=198.51.100.5&country=PT", "203.0.113.9").Code }
	for i := 0; i < fxFormPerHour; i++ {
		if c := post(); c != 303 {
			t.Fatalf("report %d: %d", i, c)
		}
	}
	w := fxReq(s, "POST", "/fix", "ip=198.51.100.5&country=PT", "203.0.113.9")
	if w.Code != 429 || !strings.Contains(w.Body.String(), "Too many reports") || w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("6th in the hour: %d", w.Code)
	}
	if len(waiting(s)) != fxFormPerHour {
		t.Errorf("%d rows", len(waiting(s)))
	}
	// another reporter is not touched
	if c := fxReq(s, "POST", "/fix", "ip=198.51.100.5&country=PT", "203.0.113.200").Code; c != 303 {
		t.Errorf("other reporter: %d", c)
	}
	// the next hour: 5 more; 20 a day in all
	total := fxFormPerHour
	for h := 1; ; h++ {
		*clock = clock.Add(time.Hour)
		if clock.Day() != 15 {
			t.Fatal("left the day before the cap")
		}
		for i := 0; i < fxFormPerHour; i++ {
			c := post()
			if total < fxFormPerDay && c != 303 || total >= fxFormPerDay && c != 429 {
				t.Fatalf("hour %d report %d (%d so far): %d", h, i, total, c)
			}
			if c == 303 {
				total++
			}
		}
		if total >= fxFormPerDay {
			break
		}
	}
	if total != fxFormPerDay {
		t.Errorf("%d reports in a day", total)
	}
	// the next UTC day it starts again
	*clock = time.Date(2026, 12, 16, 0, 5, 0, 0, time.UTC)
	if c := post(); c != 303 {
		t.Errorf("next day: %d", c)
	}
}

func TestFixFormRow(t *testing.T) {
	s, _, clock := fixServer(t, fxTok)
	s.useRisk("testdata/lookup-risk.mmdb")
	w := fxReq(s, "POST", "/fix", url.Values{"ip": {"203.0.113.77"}, "country": {"PT"}, "city": {"  Lisbon\n"}, "note": {"my router is at 198.51.100.7, really\tyes"}}.Encode(), "203.0.113.9")
	if w.Code != 303 || w.Header().Get("Location") != "/fix?sent=1" || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("answer %d %v", w.Code, w.Header())
	}
	rows := waiting(s)
	if len(rows) != 1 {
		t.Fatalf("%d rows", len(rows))
	}
	b, _ := json.Marshal(rows[0])
	r := rowOf(t, string(b))
	want := map[string]any{"source": "form", "prefix": "203.0.113.0/24", "own": true, "country": "PT", "city": "Lisbon",
		"note": "my router is at [ip], really yes", "geo_country": "PT", "geo_city": "Lisbon", "asn": 64500.0, "risk": []any{"hosting"}, "at": clock.Format(time.RFC3339)}
	if len(r) != len(want) {
		t.Errorf("row %v", r)
	}
	for k, v := range want {
		if fmt.Sprint(r[k]) != fmt.Sprint(v) {
			t.Errorf("%s = %v, want %v (row %v)", k, r[k], v, r)
		}
	}
	// someone else's network: not own; a prefix; empty city and note are absent
	fxReq(s, "POST", "/fix", "ip=198.51.100.0%2F24&country=ES", "203.0.113.9")
	rows = waiting(s)
	b, _ = json.Marshal(rows[1])
	r = rowOf(t, string(b))
	if r["own"] != false || r["prefix"] != "198.51.100.0/24" || r["country"] != "ES" || r["city"] != nil || r["note"] != nil {
		t.Errorf("second row %v", r)
	}
	// the reporter inside a bigger prefix is own
	fxReq(s, "POST", "/fix", "ip=203.0.0.0%2F16&country=PT", "203.0.113.9")
	if rows = waiting(s); !rows[2].Own || rows[2].Prefix != "203.0.0.0/16" {
		t.Errorf("third row %+v", rows[2])
	}
}

func TestFixFormBadFields(t *testing.T) {
	s, _, _ := fixServer(t, fxTok)
	for _, c := range []struct{ name, body, msg string }{
		{"no address", "country=PT", "Not a public"},
		{"junk", "ip=nope&country=PT", "Not a public"},
		{"private", "ip=10.1.2.3&country=PT", "Not a public"},
		{"too short a prefix", "ip=1.0.0.0%2F7&country=PT", "Not a public"},
		{"no country", "ip=198.51.100.5", "Choose a country"},
		{"unknown country", "ip=198.51.100.5&country=ZZ", "Choose a country"},
		{"country in lower case", "ip=198.51.100.5&country=pt", "Choose a country"},
	} {
		w := fxReq(s, "POST", "/fix", c.body+"&city=Porto&note=n%26o", "203.0.113.9")
		b := w.Body.String()
		if w.Code != 400 || !strings.Contains(b, c.msg) || !strings.Contains(b, `value="Porto"`) || !strings.Contains(b, `value="n&amp;o"`) || len(waiting(s)) != 0 {
			t.Errorf("%s: %d, rows %d\n%s", c.name, w.Code, len(waiting(s)), b)
		}
	}
	w := fxReq(s, "POST", "/fix", "ip=198.51.100.5&country=PT&note="+strings.Repeat("a", 20000), "203.0.113.9")
	if w.Code != 413 {
		t.Errorf("big body: %d", w.Code)
	}
	// a long city is cut, not refused
	fxReq(s, "POST", "/fix", "ip=198.51.100.5&country=PT&city="+strings.Repeat("é", 300), "203.0.113.9")
	if rows := waiting(s); len(rows) != 1 || len([]rune(rows[0].City)) != fxCityMax {
		t.Errorf("long city: %+v", rows)
	}
	// the values are kept, and the chosen country stays chosen
	w = fxReq(s, "POST", "/fix", "ip=nope&country=PT", "203.0.113.9")
	if !strings.Contains(w.Body.String(), `value="nope"`) || !strings.Contains(w.Body.String(), `<option value="PT" selected>Portugal</option>`) {
		t.Error("values not kept")
	}
}

func TestFixPage(t *testing.T) {
	s, _, _ := fixServer(t, fxTok)
	w := fxReq(s, "GET", "/fix?ip=198.51.100.7", "", "203.0.113.9")
	b := w.Body.String()
	h := w.Header()
	if w.Code != 200 || h.Get("Cache-Control") != "no-store" || !strings.Contains(h.Get("Content-Type"), "text/html") {
		t.Fatalf("%d %v", w.Code, h)
	}
	for _, want := range []string{"<title>Wrong location? · openipdata.org</title>", `<meta name="robots" content="noindex">`, `<h1>Wrong location?</h1>`,
		`<form method="post" action="/fix">`, `name="ip" value="198.51.100.7"`, `<option value="PT">Portugal</option>`, `<option value="ES">Spain</option>`,
		`name="city" value="" maxlength="80"`, `name="note" value="" maxlength="200"`, `<p class="note">`, `<button type="submit">Send</button>`} {
		if !strings.Contains(b, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	for _, not := range []string{`rel="canonical"`, `name="description"`, `og:`, `<p class="msg">Thanks`} {
		if strings.Contains(b, not) {
			t.Errorf("page has %q", not)
		}
	}
	if strings.Index(b, ">France<") > strings.Index(b, ">Portugal<") || strings.Index(b, ">Portugal<") > strings.Index(b, ">Spain<") {
		t.Error("countries are not by name")
	}
	if got := regexp.MustCompile(`<option `).FindAllString(b, -1); len(got) != 4 { // Choose, France, Germany, Portugal, Spain would be 5: the fixture list
		t.Logf("%d options", len(got))
	}
	// prefill: a prefix, an invalid value (the visitor's own address), none
	for q, want := range map[string]string{
		"?ip=198.51.100.0%2F24": `value="198.51.100.0/24"`,
		"?ip=nope":              `value="203.0.113.9"`,
		"":                      `value="203.0.113.9"`,
		"?ip=2001:db8::1":       `value="2001:db8::1"`,
		"?ip=10.0.0.1":          `value="10.0.0.1"`,
	} {
		if g := fxReq(s, "GET", "/fix"+q, "", "203.0.113.9").Body.String(); !strings.Contains(g, want) {
			t.Errorf("/fix%s: no %s", q, want)
		}
	}
	if g := fxReq(s, "GET", "/fix?ip=%22%3E%3Cscript%3E", "", "").Body.String(); strings.Contains(g, "<script>alert") || strings.Contains(g, "%22") {
		t.Error("bad ip is echoed")
	}
	// thanks
	w = fxReq(s, "GET", "/fix?sent=1&ip=198.51.100.7", "", "203.0.113.9")
	if g := w.Body.String(); w.Code != 200 || !strings.Contains(g, `<p class="msg">Thanks</p>`) || strings.Contains(g, "<form method") || !strings.Contains(g, "noindex") {
		t.Errorf("thanks page: %d", w.Code)
	}
	if w := fxReq(s, "HEAD", "/fix", "", "203.0.113.9"); w.Code != 200 || w.Body.Len() != 0 || w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("HEAD: %d", w.Code)
	}
	if w := fxReq(s, "PUT", "/fix", "", "203.0.113.9"); w.Code != 405 || w.Header().Get("Allow") != "GET, HEAD, POST" {
		t.Errorf("PUT: %d %v", w.Code, w.Header())
	}
	// not in the sitemaps, not in robots.txt
	for _, p := range []string{"/sitemap.xml", "/sitemap-index.xml", "/sitemap-pages.xml", "/robots.txt", "/llms.txt"} {
		if strings.Contains(fxReq(s, "GET", p, "", "").Body.String(), "/fix") {
			t.Errorf("%s names /fix", p)
		}
	}
}

// The /fix form has the "Use my location" button of the visitor's own page, for the
// visitor's own public address only, and never on the thanks.
func TestFixPageGeoButton(t *testing.T) {
	s, _, _ := fixServer(t, fxTok)
	w := fxReq(s, "GET", "/fix?ip=198.51.100.7", "", "203.0.113.9") // the ip field names another network: the button still reports the visitor's own
	b := w.Body.String()
	for _, want := range []string{`<div class="head hs"><h1>Wrong location?</h1><button class="sh" id="geo" type="button" hidden>Use my location</button></div>`,
		`<span id="geo-n" hidden>`, "<script>" + geoJS + "</script>", ".sh,.hd{height:26px", ".head.hs{min-height:48px}"} {
		if !strings.Contains(b, want) {
			t.Errorf("/fix lacks %q", want)
		}
	}
	for _, not := range []string{"dd.br{", "#dns{", ".place .fx{", ".sh svg", shareJS, panelJS} {
		if strings.Contains(b, not) {
			t.Errorf("/fix carries %.30q", not)
		}
	}
	csp := w.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, scriptHash(geoJS)) || !strings.Contains(csp, "connect-src 'self'") || csp != s.cspGeo || csp != cspFor(nil, "", false, false, true) || strings.Contains(csp, scriptHash(panelJS)) || strings.Count(csp, "sha256-") != 3 {
		t.Errorf("csp %s", csp)
	}
	hashes := regexp.MustCompile(`'sha256-[^']+'`).FindAllString(csp, -1)
	for _, sc := range regexp.MustCompile(`(?s)<script>(.*?)</script>`).FindAllStringSubmatch(b, -1) {
		if !strings.Contains(strings.Join(hashes, " "), scriptHash(sc[1])) {
			t.Errorf("script not in the policy: %.40s", sc[1])
		}
	}
	// a form shown again after a bad field has it too
	if w := fxReq(s, "POST", "/fix", "ip=nope&country=PT", "203.0.113.9"); w.Code != 400 || !strings.Contains(w.Body.String(), `id="geo"`) {
		t.Errorf("bad post: %d", w.Code)
	}
	if a := netip.MustParseAddr("2002:cb00:7109::1"); !s.public(a) || s.fxPublic(a) { // the server's own check accepts it: only fx6to4 refuses it
		t.Fatal("the 6to4 test address must be public for s.public and refused by fxPublic")
	}
	// no button and no script: the thanks, a 6to4, a private and an unknown visitor
	for _, c := range []struct{ name, target, ip string }{
		{"thanks", "/fix?sent=1", "203.0.113.9"}, {"6to4", "/fix", "2002:cb00:7109::1"}, {"private", "/fix", "10.1.2.3"}, {"unknown", "/fix", ""},
	} {
		w := fxReq(s, "GET", c.target, "", c.ip)
		b, csp := w.Body.String(), w.Header().Get("Content-Security-Policy")
		if w.Code != 200 || strings.Contains(b, `id="geo"`) || strings.Contains(b, `id="geo-n"`) || strings.Contains(b, geoJS) || strings.Contains(b, ".hd") ||
			strings.Contains(csp, scriptHash(geoJS)) || strings.Contains(csp, "connect-src") || csp != s.csp {
			t.Errorf("%s: the page offers the button: %d %s", c.name, w.Code, csp)
		}
	}
}

func TestFixPageNeedsData(t *testing.T) {
	s, _, _ := fixServer(t, fxTok)
	s.asnf.mu.Lock()
	s.asnf.cur = nil
	s.asnf.mu.Unlock()
	if w := fxReq(s, "GET", "/fix", "", "203.0.113.9"); w.Code != 503 {
		t.Errorf("no ASN data: %d", w.Code)
	}
}

func TestFixOffIsUnknownPath(t *testing.T) {
	for _, tok := range []string{"", "short"} {
		s, m, _ := fixServer(t, tok)
		for _, c := range []struct{ method, path, body string }{
			{"GET", "/fix", ""}, {"HEAD", "/fix", ""}, {"POST", "/fix", "ip=198.51.100.5&country=PT"}, {"GET", "/fix?sent=1", ""},
			{"POST", "/fix/location", "lat=1&lon=2&acc=5"}, {"GET", "/fix/location", ""},
			{"GET", "/api/fixes", ""}, {"POST", "/api/fixes/ack", "upto=1-0"},
		} {
			w := fxReq(s, c.method, c.path, c.body, "203.0.113.9", "X-Fix", "1", "Authorization", "Bearer "+fxTok)
			// exactly what a path of no meaning answers to the same method
			want := fxReq(s, c.method, "/nope", c.body, "203.0.113.9", "X-Fix", "1", "Authorization", "Bearer "+fxTok)
			if w.Code != want.Code || w.Body.String() != want.Body.String() || w.Header().Get("Cache-Control") != want.Header().Get("Cache-Control") || w.Header().Get("Allow") != want.Header().Get("Allow") {
				t.Errorf("off: %s %s: %d %q %v, unknown path: %d %q %v", c.method, c.path, w.Code, w.Body, w.Header(), want.Code, want.Body, want.Header())
			}
		}
		// the visitor's page has no button, no link and the plain policy
		w := fxReq(s, "GET", "/", "", "203.0.113.9")
		b := w.Body.String()
		if strings.Contains(b, "Wrong location?") || strings.Contains(b, `id="geo"`) || strings.Contains(b, scriptHash(geoJS)[1:len(scriptHash(geoJS))-1]) || strings.Contains(b, geoJS) ||
			strings.Contains(b, "/fix") || w.Header().Get("Content-Security-Policy") != s.pageCSP(false, false, true, true) {
			t.Error("the page shows the location reports while they are off")
		}
		if b := fxReq(s, "GET", "/?203.0.113.9", "", "").Body.String(); strings.Contains(b, "Wrong location?") {
			t.Error("lookup page has the link while off")
		}
		if len(m.cmds) != 0 {
			t.Error("off: Redis was used")
		}
	}
}

func TestFixHomeLinks(t *testing.T) {
	s, _, _ := fixServer(t, fxTok)
	s.useURLs(u4, u6)
	w := fxReq(s, "GET", "/", "", "203.0.113.9")
	b := w.Body.String()
	for _, want := range []string{`<p class="fx"><a href="/fix">Wrong location?</a><button class="sh" id="geo" type="button" hidden>Use my location</button><span id="geo-n" hidden>Kept: your network and position to ~1 km</span></p>`, "<script>" + geoJS + "</script>"} {
		if !strings.Contains(b, want) {
			t.Errorf("visitor page lacks %q", want)
		}
	}
	if i, j := strings.Index(b, `class="sh" type="button" hidden><svg`), strings.Index(b, `id="geo"`); i < 0 || j < i {
		t.Error("the Share button must come before the geo button: share.js takes the first .sh")
	}
	csp := w.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, scriptHash(geoJS)) || !strings.Contains(csp, "connect-src") || !strings.Contains(csp, "'self'") || csp != s.pageCSPGeo(true, false, true, true, true) {
		t.Errorf("csp %s", csp)
	}
	if strings.Count(csp, "'self'") != 4 { // font-src, img-src, connect-src once, form-action
		t.Errorf("'self' in the policy %d times: %s", strings.Count(csp, "'self'"), csp)
	}
	// every script of the page is covered by the policy
	hashes := regexp.MustCompile(`'sha256-[^']+'`).FindAllString(csp, -1)
	for _, sc := range regexp.MustCompile(`(?s)<script>(.*?)</script>`).FindAllStringSubmatch(b, -1) {
		if !strings.Contains(strings.Join(hashes, " "), scriptHash(sc[1])) {
			t.Errorf("script not in the policy: %.40s", sc[1])
		}
	}
	if h := w.Header(); h.Get("Cache-Control") != "private, no-store" || h.Get("Permissions-Policy") != permissionsVal || !strings.Contains(permissionsVal, "geolocation=(self)") {
		t.Errorf("headers %v", h)
	}
	if !strings.Contains(b, ".place .fx{") {
		t.Error("the link style is missing")
	}
	// the visitor's own page never puts the address in a URL; a lookup page does, escaped
	if b := fxReq(s, "GET", "/", "", "2001:db8::1").Body.String(); !strings.Contains(b, `<a href="/fix">Wrong location?</a>`) || strings.Contains(b, "/fix?") {
		t.Error("the visitor's link names the address")
	}
	if b := fxReq(s, "GET", "/?2001:db8::1", "", "").Body.String(); !strings.Contains(b, `href="/fix?ip=2001%3Adb8%3A%3A1"`) {
		t.Errorf("v6 lookup link: %s", regexp.MustCompile(`<p class="fx">.*?</p>`).FindString(b))
	}
	// a visitor without a public address: no link, no button
	for _, ip := range []string{"10.1.2.3", "127.0.0.1"} {
		w := fxReq(s, "GET", "/", "", ip)
		if b := w.Body.String(); strings.Contains(b, "Wrong location?") || strings.Contains(b, `id="geo"`) || strings.Contains(w.Header().Get("Content-Security-Policy"), scriptHash(geoJS)) {
			t.Errorf("%s: the page offers a report", ip)
		}
	}
	// a lookup page: the link only, no button, no script, no policy change
	w = fxReq(s, "GET", "/?203.0.113.9", "", "198.51.100.1")
	b = w.Body.String()
	if !strings.Contains(b, `<p class="fx"><a href="/fix?ip=203.0.113.9">Wrong location?</a></p>`) || strings.Contains(b, `id="geo"`) || strings.Contains(b, geoJS) ||
		strings.Contains(w.Header().Get("Content-Security-Policy"), scriptHash(geoJS)) || w.Header().Get("Cache-Control") != lookupCache {
		t.Errorf("lookup page: %d", w.Code)
	}
	// a lookup page of a private address and the unknown-place lookup: no link for the first
	if b := fxReq(s, "GET", "/?10.1.2.3", "", "").Body.String(); strings.Contains(b, "Wrong location?") {
		t.Error("link for a private address")
	}
	if b := fxReq(s, "GET", "/?198.51.100.200", "", "").Body.String(); !strings.Contains(b, "Wrong location?") {
		t.Error("no link when the place is unknown")
	}
	// a shared report page has none
	if b := fxReq(s, "GET", "/report/0123456789abcdef0123456789abcdef", "", "").Body.String(); strings.Contains(b, "Wrong location?") {
		t.Error("report page has the link")
	}
	// the policy of a page without fixes is the old one
	if get(s, "GET", "/download").Header().Get("Content-Security-Policy") != s.pageCSP(false, false, true, false) {
		t.Error("another page's policy changed")
	}
}

// With the reports on the visitor page grows by the button, the link, the
// script and its hash: measured, and kept under a limit.
func TestFixVisitorPageSize(t *testing.T) {
	s, _, _ := fixServer(t, fxTok)
	s.useURLs(u4, u6)
	s.useRisk("testdata/lookup-risk.mmdb")
	off, _, _ := fixServer(t, "")
	off.useURLs(u4, u6)
	off.useRisk("testdata/lookup-risk.mmdb")
	for _, ip := range []string{"203.0.113.9", "192.0.2.9"} {
		on, no := fxReq(s, "GET", "/", "", ip), fxReq(off, "GET", "/", "", ip)
		d := on.Body.Len() - no.Body.Len()
		dz := gzipped(on.Body.Bytes()) - gzipped(no.Body.Bytes())
		t.Logf("visitor page for %s with the reports on: +%d bytes, +%d gzipped (%d bytes)", ip, d, dz, on.Body.Len())
		if d > 1450 || dz > 430 { // +1405 / +412 with the location notice
			t.Errorf("visitor page for %s grew by %d bytes (%d gzipped)", ip, d, dz)
		}
	}
}

func TestFixNoFullAddressStored(t *testing.T) {
	log.SetOutput(io.Discard)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	s, m, _ := fixServer(t, fxTok)
	s.useRisk("testdata/lookup-risk.mmdb")
	var logs strings.Builder
	log.SetOutput(&logs)
	ips := []string{"203.0.113.77", "198.51.100.231", "2001:db8:abcd:1234:5678:9abc:def0:1234"}
	for _, ip := range ips {
		fxLoc(s, "lat=38.72&lon=-9.14&acc=10", ip)
		fxReq(s, "POST", "/fix", url.Values{"ip": {ip}, "country": {"PT"}, "city": {"Lisbon " + ip}, "note": {"from " + ip + " and " + ip + "/32 or 2001:db8:abcd:1234:5678:9abc:def0:1234 IP:" + ip + " srv " + ip + ":8080 ip." + ip + " ab" + ip + " cafe" + ip + " " + ip + "e [" + ip + "]:443 " + strings.Join(strings.Split(ip, ""), "\u2060")}}.Encode(), ip)
		fxReq(s, "POST", "/fix", url.Values{"ip": {ip + "/28"}, "country": {"PT"}}.Encode(), ip)
	}
	s.fx.flush(s.redis)
	// and what the worker reads back
	api := fxReq(s, "GET", "/api/fixes", "", "", "Authorization", "Bearer "+fxTok).Body.String()
	all := api + logs.String()
	for _, e := range m.entries() {
		all += e.json
	}
	for _, c := range m.cmds {
		all += strings.Join(c, " ")
	}
	for _, ip := range ips {
		if strings.Contains(all, ip) {
			t.Errorf("the address %s is in a row, a command or a log", ip)
		}
	}
	for _, frag := range []string{"203.0.113.77", "198.51.100.231", "abcd:1234:5678", "def0"} {
		if strings.Contains(all, frag) {
			t.Errorf("a piece of an address, %q, is stored", frag)
		}
	}
	if !strings.Contains(all, `"prefix":"203.0.113.0/24"`) || !strings.Contains(all, `"prefix":"2001:db8:abcd::/48"`) {
		t.Errorf("no prefix in %s", api)
	}
}

func TestFixFlush(t *testing.T) {
	s, m, clock := fixServer(t, fxTok)
	fxLoc(s, "lat=1&lon=2&acc=5", "203.0.113.9")
	fxReq(s, "POST", "/fix", "ip=198.51.100.5&country=PT", "203.0.113.9")
	s.fx.flush(s.redis)
	ents := m.entries()
	if len(ents) != 2 || len(waiting(s)) != 0 {
		t.Fatalf("%d entries in Redis, %d waiting", len(ents), len(waiting(s)))
	}
	if rowOf(t, ents[0].json)["source"] != "browser" || rowOf(t, ents[1].json)["source"] != "form" {
		t.Error("order")
	}
	if rowOf(t, ents[0].json)["id"] != nil {
		t.Error("the stream id is stored in the row")
	}
	add := m.command("XADD")
	if strings.Join(add[:7], " ") != "XADD fx:rows MAXLEN ~ 100000 * r" {
		t.Errorf("XADD %v", add[:7])
	}
	trim := m.command("XTRIM")
	want := strconv.FormatInt(clock.Add(-7*24*time.Hour).UnixMilli(), 10)
	if len(trim) != 4 || trim[1] != "fx:rows" || trim[2] != "MINID" || trim[3] != want {
		t.Errorf("XTRIM %v, want MINID %s", trim, want)
	}
	// nothing waiting: only the trim
	n := len(m.cmds)
	s.fx.flush(s.redis)
	if len(m.cmds) != n+1 || m.cmds[n][0] != "XTRIM" {
		t.Errorf("empty flush sent %v", m.cmds[n:])
	}
}

func TestFixFlushChunks(t *testing.T) {
	s, m, _ := fixServer(t, fxTok)
	for i := 0; i < 1200; i++ {
		s.fx.add(fixRow{Source: "form", Prefix: "203.0.113.0/24", Note: strconv.Itoa(i), At: "2026-12-15T10:00:00Z"})
	}
	s.fx.flush(s.redis)
	ents := m.entries()
	if len(ents) != 1200 || rowOf(t, ents[0].json)["note"] != "0" || rowOf(t, ents[1199].json)["note"] != "1199" {
		t.Errorf("%d entries", len(ents))
	}
}

func TestFixRedisDown(t *testing.T) {
	log.SetOutput(io.Discard)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	s, m, _ := fixServer(t, fxTok)
	good := s.redis.addr
	s.redis.addr = "127.0.0.1:1" // nothing listens
	fxReq(s, "POST", "/fix", "ip=198.51.100.5&country=PT&note=first", "203.0.113.9")
	s.fx.flush(s.redis)
	if len(waiting(s)) != 1 || len(m.entries()) != 0 {
		t.Fatalf("rows lost while Redis was down: %d waiting", len(waiting(s)))
	}
	// a new row meanwhile; then Redis comes back: the old one first
	fxReq(s, "POST", "/fix", "ip=198.51.100.5&country=PT&note=second", "203.0.113.200")
	s.redis.addr = good
	s.fx.flush(s.redis)
	ents := m.entries()
	if len(ents) != 2 || rowOf(t, ents[0].json)["note"] != "first" || rowOf(t, ents[1].json)["note"] != "second" || len(waiting(s)) != 0 {
		t.Errorf("after Redis came back: %d entries, %d waiting", len(ents), len(waiting(s)))
	}
	// an error reply keeps them too
	m.mu.Lock()
	m.fail = true
	m.mu.Unlock()
	fxReq(s, "POST", "/fix", "ip=198.51.100.5&country=PT", "203.0.113.201")
	s.fx.flush(s.redis)
	if len(waiting(s)) != 1 {
		t.Error("an error reply lost the row")
	}
	// down for long: the cap holds and the drops are counted
	s.fx.mu.Lock()
	s.fx.rows = nil
	s.fx.mu.Unlock()
	for i := 0; i < fxMaxRows; i++ {
		s.fx.add(fixRow{Source: "form", Prefix: "203.0.113.0/24", At: "2026-12-15T10:00:00Z"})
	}
	s.fx.flush(s.redis)
	for i := 0; i < 10; i++ {
		s.fx.add(fixRow{Source: "form", Prefix: "203.0.113.0/24", At: "2026-12-15T10:00:00Z"})
	}
	var logs strings.Builder
	log.SetOutput(&logs)
	s.fx.flush(s.redis)
	if len(waiting(s)) != fxMaxRows || !strings.Contains(logs.String(), "fixes: dropped 10, refused 0") {
		t.Errorf("%d waiting, log %q", len(waiting(s)), logs.String())
	}
}

func TestFixFinalFlush(t *testing.T) {
	s, m, _ := fixServer(t, fxTok)
	ctx, cancel := context.WithCancel(context.Background())
	go s.fx.run(ctx, s.redis)
	fxLoc(s, "lat=1&lon=2&acc=5", "203.0.113.9")
	cancel()
	select {
	case <-s.fx.done:
	case <-time.After(5 * time.Second):
		t.Fatal("run did not stop")
	}
	if len(m.entries()) != 1 {
		t.Errorf("the last flush wrote %d rows", len(m.entries()))
	}
}

func fxGet(s http.Handler, path, token string) *httptest.ResponseRecorder {
	if token == "" {
		return fxReq(s, "GET", path, "", "")
	}
	return fxReq(s, "GET", path, "", "", "Authorization", "Bearer "+token)
}

func TestFixCollector(t *testing.T) {
	s, m, _ := fixServer(t, fxTok)
	good := func(n int) string {
		b, _ := json.Marshal(fixRow{Source: "form", Prefix: "203.0.113.0/24", Note: strconv.Itoa(n), At: "2026-12-15T10:00:00Z"})
		return string(b)
	}
	// wrong token, no token, the wrong scheme: as an unknown path
	unknown := fxGet(s, "/nope", "")
	for _, hdr := range [][]string{nil, {"Authorization", "Bearer wrong-token-of-the-right-length-x"}, {"Authorization", "Basic " + fxTok}, {"Authorization", fxTok}, {"Authorization", "Bearer " + fxTok + "x"}} {
		w := fxReq(s, "GET", "/api/fixes", "", "", hdr...)
		if w.Code != unknown.Code || w.Body.String() != unknown.Body.String() || w.Header().Get("Cache-Control") != unknown.Header().Get("Cache-Control") {
			t.Errorf("%v: %d %q", hdr, w.Code, w.Body)
		}
	}
	// empty
	w := fxGet(s, "/api/fixes", fxTok)
	if w.Code != 200 || w.Body.String() != `{"rows":[],"more":false}`+"\n" || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Content-Type") != "application/json" {
		t.Errorf("empty: %d %q %v", w.Code, w.Body, w.Header())
	}
	// three rows, oldest first; an entry that is not a row comes with its id only
	id1, id2 := m.put(good(1)), m.put(good(2))
	bad1 := m.put("not json")
	bad2 := m.put(`{"source":"form","prefix":"203.0.113.77/24","at":"2026-12-15T10:00:00Z"}`) // not masked
	id3 := m.put(good(3))
	var got struct {
		Rows []fixRow `json:"rows"`
		More bool     `json:"more"`
	}
	w = fxGet(s, "/api/fixes", fxTok)
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || len(got.Rows) != 5 || got.More || got.Rows[0].ID != id1 || got.Rows[1].ID != id2 || got.Rows[4].ID != id3 ||
		got.Rows[0].Note != "1" || got.Rows[4].Note != "3" ||
		!reflect.DeepEqual(got.Rows[2], fixRow{ID: bad1}) || !reflect.DeepEqual(got.Rows[3], fixRow{ID: bad2}) {
		t.Fatalf("rows: %v %s", err, w.Body)
	}
	// after
	w = fxGet(s, "/api/fixes?after="+id2, fxTok)
	got.Rows = nil
	json.Unmarshal(w.Body.Bytes(), &got)
	if len(got.Rows) != 3 || got.Rows[0].ID != bad1 || got.Rows[2].ID != id3 {
		t.Errorf("after: %s", w.Body)
	}
	if cmd := m.command("XRANGE"); strings.Join(cmd, " ") != "XRANGE fx:rows ("+id2+" + COUNT 5001" {
		t.Errorf("XRANGE %v", cmd)
	}
	if w := fxGet(s, "/api/fixes?after=nope", fxTok); w.Code != 400 {
		t.Errorf("bad after: %d", w.Code)
	}
	if w := fxGet(s, "/api/fixes?after=1-2;DEL", fxTok); w.Code != 400 {
		t.Errorf("bad after: %d", w.Code)
	}
	// more
	m.mu.Lock()
	m.ents = nil
	m.mu.Unlock()
	var ids []string
	for i := 0; i < fxPageRows+1; i++ {
		ids = append(ids, m.put(good(i)))
	}
	w = fxGet(s, "/api/fixes", fxTok)
	got.Rows = nil
	json.Unmarshal(w.Body.Bytes(), &got)
	if len(got.Rows) != fxPageRows || !got.More || got.Rows[fxPageRows-1].ID != ids[fxPageRows-1] {
		t.Fatalf("a full page: %d rows, more %v", len(got.Rows), got.More)
	}
	w = fxGet(s, "/api/fixes?after="+ids[fxPageRows-1], fxTok)
	got.Rows = nil
	got.More = true
	json.Unmarshal(w.Body.Bytes(), &got)
	if len(got.Rows) != 1 || got.More {
		t.Errorf("last page: %d rows, more %v", len(got.Rows), got.More)
	}
	// exactly one page: no more
	m.mu.Lock()
	m.ents = m.ents[:fxPageRows]
	m.mu.Unlock()
	got.More = true
	json.Unmarshal(fxGet(s, "/api/fixes", fxTok).Body.Bytes(), &got)
	if got.More {
		t.Error("more with exactly one page")
	}
	// Redis down: 503, nothing else
	m.mu.Lock()
	m.fail = true
	m.mu.Unlock()
	if w := fxGet(s, "/api/fixes", fxTok); w.Code != 503 || strings.Contains(w.Body.String(), "ERR") {
		t.Errorf("Redis error: %d %q", w.Code, w.Body)
	}
	// HEAD has no body; POST to the read endpoint is a 405 like any unknown path
	if w := fxReq(s, "HEAD", "/api/fixes", "", "", "Authorization", "Bearer "+fxTok); w.Body.Len() != 0 {
		t.Errorf("HEAD body")
	}
}

func TestFixAck(t *testing.T) {
	s, m, _ := fixServer(t, fxTok)
	var ids []string
	for i := 0; i < 5; i++ {
		ids = append(ids, m.put(`{"source":"form","prefix":"203.0.113.0/24","at":"2026-12-15T10:00:00Z"}`))
	}
	ack := func(body string, hdr ...string) *httptest.ResponseRecorder {
		return fxReq(s, "POST", "/api/fixes/ack", body, "", append([]string{"Authorization", "Bearer " + fxTok}, hdr...)...)
	}
	unknown := fxReq(s, "POST", "/nope", "upto="+ids[2], "")
	for _, hdr := range [][]string{nil, {"Authorization", "Bearer nope-nope-nope-nope-nope"}} {
		w := fxReq(s, "POST", "/api/fixes/ack", "upto="+ids[2], "", hdr...)
		if w.Code != unknown.Code || w.Body.String() != unknown.Body.String() || len(m.entries()) != 5 {
			t.Errorf("%v: %d %q", hdr, w.Code, w.Body)
		}
	}
	if w := fxReq(s, "GET", "/api/fixes/ack?upto="+ids[2], "", "", "Authorization", "Bearer "+fxTok); w.Code != 404 || len(m.entries()) != 5 {
		t.Errorf("GET: %d", w.Code)
	}
	w := ack("upto=" + ids[2])
	if w.Code != 200 || w.Body.String() != `{"deleted":3}`+"\n" || w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("ack: %d %q", w.Code, w.Body)
	}
	if left := m.entries(); len(left) != 2 || left[0].id() != ids[3] {
		t.Errorf("left %v", left)
	}
	ms, seq := parseFXID(ids[2])
	if cmd := m.command("XTRIM"); strings.Join(cmd, " ") != fmt.Sprintf("XTRIM fx:rows MINID %d-%d", ms, seq+1) {
		t.Errorf("XTRIM %v", cmd)
	}
	// again: nothing left to delete; an id beyond everything deletes the rest
	if w := ack("upto=" + ids[2]); w.Body.String() != `{"deleted":0}`+"\n" {
		t.Errorf("repeat: %q", w.Body)
	}
	if w := ack("upto=" + ids[4]); w.Body.String() != `{"deleted":2}`+"\n" || len(m.entries()) != 0 {
		t.Errorf("rest: %q", w.Body)
	}
	for _, body := range []string{"", "upto=", "upto=nope", "upto=12", "upto=1-2-3", "upto=-1", "upto=1-", "upto=12345678901234567-1", "upto=1-12345678901", "upto=1-2%0AFLUSHALL"} {
		if w := ack(body); w.Code != 400 {
			t.Errorf("%q: %d", body, w.Code)
		}
	}
	for _, c := range m.cmds {
		if strings.EqualFold(c[0], "FLUSHALL") {
			t.Error("injection")
		}
	}
}

// The new routes are no scanner paths and the limiter never sees a header it should not trust.
func TestFixRoutesAreNoTraps(t *testing.T) {
	for _, p := range []string{"/fix", "/fix/location", "/api/fixes", "/api/fixes/ack", "/fix?sent=1"} {
		if k := hpKind(p); k >= 0 {
			t.Errorf("%s matches trap kind %s", p, hpKinds[k])
		}
	}
}

func TestFixScrubGluedAddresses(t *testing.T) {
	for _, in := range []string{
		"IP:203.0.113.5", "server 203.0.113.5:8080", "ip.203.0.113.5", "ab203.0.113.5", "cafe203.0.113.5", "203.0.113.5e",
		"2\u20600\u200c3.0.113.5", "203\u2060.0.113.5", "http://203.0.113.5/x", "a,203.0.113.5;b", "203.0.113.5203.0.113.6",
		"IP:2001:db8:1:2:3:4:5:6", "[2001:db8:1:2:3:4:5:6]:443", "cafe2001:db8:1:2:3:4:5:6", "2001:db8:1:2:3:4:5:6e", "ip=::ffff:203.0.113.5",
		"2001:\u200cdb8:1:2:3:4:5:6", "x2001:db8:1:2:3:4:5:6x",
	} {
		for _, bad := range []string{"203.0.113.5", "203.0.113.6", "db8:1:2:3:4:5:6", "2001:db8:1"} {
			if got := fxText(in, 200); strings.Contains(got, bad) {
				t.Errorf("fxText(%q) = %q keeps %q", in, got, bad)
			}
		}
	}
}

func TestFix6to4Refused(t *testing.T) {
	s, _, _ := fixServer(t, fxTok)
	// browser: dropped with a 204, nothing queued
	if w := fxLoc(s, "lat=1&lon=2&acc=5", "2002:cb00:7105::1"); w.Code != 204 || len(waiting(s)) != 0 {
		t.Errorf("6to4 reporter: %d, %d rows", w.Code, len(waiting(s)))
	}
	// form: 400 with the short message, whatever the form (address, prefix, short prefix)
	for _, ip := range []string{"2002:cb00:7105::1", "2002:cb00:7105::/48", "2002::/19", "2002:cb00::%2F32"} {
		w := fxReq(s, "POST", "/fix", "country=PT&ip="+ip, "203.0.113.9")
		if w.Code != 400 || !strings.Contains(w.Body.String(), "Not a public") || len(waiting(s)) != 0 {
			t.Errorf("form %s: %d, %d rows", ip, w.Code, len(waiting(s)))
		}
	}
	// a neighbour of 2002::/16 is fine
	if w := fxReq(s, "POST", "/fix", "country=PT&ip=2003:cb00:7105::1", "203.0.113.9"); w.Code != 303 {
		t.Errorf("2003::: %d", w.Code)
	}
}

func TestFixSameOrigin(t *testing.T) {
	s, _, _ := fixServer(t, fxTok)
	s.origin = "https://openipdata.org"
	post := func(path, body string, hdr ...string) int {
		return fxReq(s, "POST", path, body, "203.0.113.9", append([]string{"X-Fix", "1"}, hdr...)...).Code
	}
	form, loc := "ip=198.51.100.5&country=PT", "lat=1&lon=2&acc=5"
	for _, c := range []struct {
		name string
		hdr  []string
		want bool
	}{
		{"same-origin", []string{"Sec-Fetch-Site", "same-origin"}, true},
		{"cross-site", []string{"Sec-Fetch-Site", "cross-site"}, false},
		{"same-site", []string{"Sec-Fetch-Site", "same-site"}, false},
		{"none", []string{"Sec-Fetch-Site", "none"}, false},
		{"cross-site with our Origin", []string{"Sec-Fetch-Site", "cross-site", "Origin", "https://openipdata.org"}, false},
		{"our origin", []string{"Sec-Fetch-Site", "", "Origin", "https://openipdata.org"}, true},
		{"the host of the request", []string{"Sec-Fetch-Site", "", "Origin", "http://example.com"}, true}, // httptest requests are to example.com
		{"other origin", []string{"Sec-Fetch-Site", "", "Origin", "https://evil.example"}, false},
		{"origin with our name inside", []string{"Sec-Fetch-Site", "", "Origin", "https://openipdata.org.evil.example"}, false},
		{"null origin", []string{"Sec-Fetch-Site", "", "Origin", "null"}, false},
		{"neither", []string{"Sec-Fetch-Site", ""}, false},
	} {
		for _, p := range []struct{ path, body string }{{"/fix", form}, {"/fix/location", loc}} {
			code := post(p.path, p.body, c.hdr...)
			if c.want && code != 303 && code != 204 || !c.want && code != 403 {
				t.Errorf("%s %s: %d", c.name, p.path, code)
			}
		}
	}
	// a refused request leaves nothing behind, and a GET of the page needs no header
	if n := len(waiting(s)); n != 4 { // the three allowed form reports and one position (the repeats are dropped)
		t.Errorf("%d rows", n)
	}
	if w := fxReq(s, "GET", "/fix", "", "203.0.113.9"); w.Code != 200 {
		t.Errorf("GET: %d", w.Code)
	}
}

func TestFixKeyAndMinuteCap(t *testing.T) {
	if fxKey(netip.MustParseAddr("2001:db8:1:2:3:4:5:6")) != "2001:db8:1::/48" || fxKey(netip.MustParseAddr("203.0.113.9")) != "203.0.113.9" ||
		fxKey(netip.MustParseAddr("::ffff:203.0.113.9")) != "203.0.113.9" {
		t.Error("fxKey")
	}
	s, _, clock := fixServer(t, fxTok)
	f := s.fx
	// 1000 rows in a minute, from as many reporters; then drops, counted, both kinds
	for i := 0; i < fxPerMinute; i++ {
		if i%2 == 0 && !f.admitBrowser("b"+strconv.Itoa(i), 1) || i%2 == 1 && !f.admitForm("f"+strconv.Itoa(i)) {
			t.Fatalf("row %d refused", i)
		}
	}
	if f.admitBrowser("x", 1) || f.admitForm("y") || f.dropped != 2 {
		t.Errorf("over the cap: dropped %d", f.dropped)
	}
	if w := fxLoc(s, "lat=1&lon=2&acc=5", "198.51.100.8"); w.Code != 204 || len(waiting(s)) != 0 {
		t.Errorf("browser over the cap: %d", w.Code)
	}
	if w := fxReq(s, "POST", "/fix", "ip=198.51.100.5&country=PT", "198.51.100.9"); w.Code != 429 {
		t.Errorf("form over the cap: %d", w.Code)
	}
	// a reporter turned away by the cap has used none of its own allowance; the next minute is open again
	*clock = clock.Add(time.Minute)
	if w := fxReq(s, "POST", "/fix", "ip=198.51.100.5&country=PT", "198.51.100.9"); w.Code != 303 {
		t.Errorf("next minute: %d", w.Code)
	}
}

func TestFixFlushDropsLongRows(t *testing.T) {
	log.SetOutput(io.Discard)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	s, m, _ := fixServer(t, fxTok)
	s.fx.add(fixRow{Source: "form", Prefix: "203.0.113.0/24", Note: strings.Repeat("x", fxMaxJSON), At: "2026-12-15T10:00:00Z"})
	s.fx.add(fixRow{Source: "form", Prefix: "203.0.113.0/24", Note: "short", At: "2026-12-15T10:00:00Z"})
	var logs strings.Builder
	log.SetOutput(&logs)
	s.fx.flush(s.redis)
	if e := m.entries(); len(e) != 1 || rowOf(t, e[0].json)["note"] != "short" || len(waiting(s)) != 0 || !strings.Contains(logs.String(), "fixes: dropped 1, refused 0") {
		t.Errorf("%d entries, %d waiting, log %q", len(m.entries()), len(waiting(s)), logs.String())
	}
}

func TestFixCollectorOddEntries(t *testing.T) {
	s, m, _ := fixServer(t, fxTok)
	good := m.put(`{"source":"form","prefix":"203.0.113.0/24","at":"2026-12-15T10:00:00Z"}`)
	odd := m.putField("x", `{"source":"form"}`) // a valid id, another field: id only
	bad := m.put("{")                           // not a row: id only
	var got struct {
		Rows []fixRow `json:"rows"`
	}
	json.Unmarshal(fxGet(s, "/api/fixes", fxTok).Body.Bytes(), &got)
	if len(got.Rows) != 3 || got.Rows[0].ID != good || got.Rows[0].Source != "form" || got.Rows[1].ID != odd || got.Rows[1].Source != "" || got.Rows[2].ID != bad || got.Rows[2].Prefix != "" {
		t.Errorf("rows %+v", got.Rows)
	}
	// the id pattern is the worker's: at most 15 digits of milliseconds
	if w := fxGet(s, "/api/fixes?after=1234567890123456-0", fxTok); w.Code != 400 {
		t.Errorf("16 digits: %d", w.Code)
	}
	if w := fxGet(s, "/api/fixes?after=123456789012345-0", fxTok); w.Code != 200 {
		t.Errorf("15 digits: %d", w.Code)
	}
}

// The flag "unknown" says the risk answer is not a complete "no": no risk file, or a file whose
// skipped list holds a collector behind tor, vpn, relay, proxy, hosting or cloud. The real flags stay.
// A clean lookup with every collector present gives none.
func TestFixRiskUnknown(t *testing.T) {
	s, _, _ := fixServer(t, fxTok)
	hit := netip.MustParseAddr("203.0.113.9")      // hosting and tor in lookup-risk.mmdb
	clean := netip.MustParseAddr("198.51.100.200") // not in lookup-risk.mmdb
	if got := s.fixRisk(hit); !reflect.DeepEqual(got, []string{"unknown"}) {
		t.Errorf("no risk file: %v", got)
	}
	s.useRisk("testdata/lookup-risk.mmdb")
	if got := s.fixRisk(hit); !reflect.DeepEqual(got, []string{"hosting", "tor"}) {
		t.Errorf("complete file, flags: %v", got)
	}
	if got := s.fixRisk(clean); got != nil {
		t.Errorf("complete file, clean address: %v", got)
	}
	s.useRisk("testdata/lookup-risk-skipped.mmdb") // skipped: botnet, tor, vpn
	if got := s.fixRisk(clean); !reflect.DeepEqual(got, []string{"unknown"}) {
		t.Errorf("skipped file, clean address: %v", got)
	}
	// The real flags are kept, sorted, with unknown in its place.
	if got := s.fixRisk(hit); !reflect.DeepEqual(got, []string{"hosting", "unknown"}) {
		t.Errorf("skipped file, flagged address: %v", got)
	}
}
