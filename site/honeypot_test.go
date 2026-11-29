package main

import (
	"bufio"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const hpTok = "a-long-random-secret-for-tests"

// hpRedis is a Redis for the honeypot tests: pipelined commands on one
// connection (HGET, HINCRBY, HSETNX, HSET, HDEL, EXPIRE, DEL, ZADD [GT], ZCARD,
// ZRANGE, ZREVRANGE WITHSCORES, ZREM, HGETALL), with a log.
type hpRedis struct {
	mu   sync.Mutex
	h    map[string]map[string]string
	z    map[string]float64
	ttl  map[string]int
	cmds [][]string
	addr string
}

func newHPRedis(t *testing.T) *hpRedis {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	m := &hpRedis{h: map[string]map[string]string{}, z: map[string]float64{}, ttl: map[string]int{}, addr: ln.Addr().String()}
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

func bulkS(v string) string { return "$" + strconv.Itoa(len(v)) + "\r\n" + v + "\r\n" }

// ordered returns the index members by score, oldest first (ties by name).
func (m *hpRedis) ordered() []string {
	var ks []string
	for k := range m.z {
		ks = append(ks, k)
	}
	sort.Slice(ks, func(i, j int) bool {
		if m.z[ks[i]] != m.z[ks[j]] {
			return m.z[ks[i]] < m.z[ks[j]]
		}
		return ks[i] < ks[j]
	})
	return ks
}

func (m *hpRedis) do(a []string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cmds = append(m.cmds, a)
	hash := func(k string) map[string]string {
		if m.h[k] == nil {
			m.h[k] = map[string]string{}
		}
		return m.h[k]
	}
	switch strings.ToUpper(a[0]) {
	case "HINCRBY":
		n, _ := strconv.Atoi(hash(a[1])[a[2]])
		d, _ := strconv.Atoi(a[3])
		hash(a[1])[a[2]] = strconv.Itoa(n + d)
		return ":" + strconv.Itoa(n+d) + "\r\n"
	case "HSETNX":
		if _, ok := hash(a[1])[a[2]]; ok {
			return ":0\r\n"
		}
		hash(a[1])[a[2]] = a[3]
		return ":1\r\n"
	case "HSET":
		for i := 2; i+1 < len(a); i += 2 {
			hash(a[1])[a[i]] = a[i+1]
		}
		return ":" + strconv.Itoa((len(a)-2)/2) + "\r\n"
	case "HDEL":
		n := 0
		for _, f := range a[2:] {
			if _, ok := m.h[a[1]][f]; ok {
				delete(m.h[a[1]], f)
				n++
			}
		}
		return ":" + strconv.Itoa(n) + "\r\n"
	case "EXPIRE":
		m.ttl[a[1]], _ = strconv.Atoi(a[2])
		return ":1\r\n"
	case "DEL":
		for _, k := range a[1:] {
			delete(m.h, k)
		}
		return ":" + strconv.Itoa(len(a)-1) + "\r\n"
	case "ZADD": // ZADD key GT score member
		if strings.ToUpper(a[2]) != "GT" {
			return "-ERR syntax\r\n"
		}
		sc, _ := strconv.ParseFloat(a[3], 64)
		old, ok := m.z[a[4]]
		if !ok || sc > old {
			m.z[a[4]] = sc
			return ":1\r\n"
		}
		return ":0\r\n"
	case "ZCARD":
		return ":" + strconv.Itoa(len(m.z)) + "\r\n"
	case "ZREMRANGEBYSCORE":
		hi, _ := strconv.ParseFloat(a[3], 64)
		n := 0
		for k, v := range m.z {
			if v <= hi {
				delete(m.z, k)
				n++
			}
		}
		return ":" + strconv.Itoa(n) + "\r\n"
	case "ZPOPMIN":
		ks := m.ordered()
		n, _ := strconv.Atoi(a[2])
		ks = ks[:min(n, len(ks))]
		out := "*" + strconv.Itoa(2*len(ks)) + "\r\n"
		for _, k := range ks {
			out += bulkS(k) + bulkS(strconv.FormatFloat(m.z[k], 'f', -1, 64))
			delete(m.z, k)
		}
		return out
	case "ZREM":
		for _, k := range a[2:] {
			delete(m.z, k)
		}
		return ":" + strconv.Itoa(len(a)-2) + "\r\n"
	case "ZRANGE", "ZREVRANGE":
		ks := m.ordered()
		if strings.ToUpper(a[0]) == "ZREVRANGE" {
			sort.SliceStable(ks, func(i, j int) bool { return m.z[ks[i]] > m.z[ks[j]] })
		}
		to, _ := strconv.Atoi(a[3])
		ks = ks[:min(to+1, len(ks))]
		ws := len(a) > 4 && strings.ToUpper(a[4]) == "WITHSCORES"
		n := len(ks)
		if ws {
			n *= 2
		}
		out := "*" + strconv.Itoa(n) + "\r\n"
		for _, k := range ks {
			out += bulkS(k)
			if ws {
				out += bulkS(strconv.FormatFloat(m.z[k], 'f', -1, 64))
			}
		}
		return out
	case "HGETALL":
		var f []string
		for k := range m.h[a[1]] {
			f = append(f, k)
		}
		sort.Strings(f)
		out := "*" + strconv.Itoa(2*len(f)) + "\r\n"
		for _, k := range f {
			out += bulkS(k) + bulkS(m.h[a[1]][k])
		}
		return out
	}
	return "-ERR unknown\r\n"
}

func (m *hpRedis) field(key, f string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.h["hp:"+key][f]
}

func hpServer(t *testing.T, token string) (*server, *hpRedis, *time.Time) {
	t.Helper()
	m := newHPRedis(t)
	s := fixtureServer(t)
	s.public = func(a netip.Addr) bool { return !a.IsLoopback() && !a.IsPrivate() }
	clock := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return clock }
	s.useBeacon("", m.addr)
	s.useHoneypot(token)
	return s, m, &clock
}

// trapGet sends a request for p as the visitor ip behind the loopback proxy.
func trapGet(s http.Handler, method, p, ip string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, p, nil)
	r.RemoteAddr = "127.0.0.1:1"
	if ip != "" {
		r.Header.Set("X-Real-IP", ip)
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}

func TestTrapAnswersLikeUnknownPath(t *testing.T) {
	for _, tok := range []string{hpTok, ""} {
		s, _, _ := hpServer(t, tok)
		for _, method := range []string{"GET", "HEAD", "POST"} {
			ref := trapGet(s, method, "/nothing-here.php", "203.0.113.9")
			for _, p := range hpPaths {
				for _, q := range []string{"", "?x=1"} {
					w := trapGet(s, method, p+q, "203.0.113.9")
					if w.Code != ref.Code || w.Body.String() != ref.Body.String() || w.Header().Get("Content-Type") != ref.Header().Get("Content-Type") || len(w.Header()) != len(ref.Header()) {
						t.Errorf("%s %s%s (token %q): %d %q %v, unknown path %d %q %v", method, p, q, tok, w.Code, w.Body, w.Header(), ref.Code, ref.Body, ref.Header())
					}
				}
			}
		}
	}
}

func TestTrapRecordsPublicOnlyAndOnlyWithToken(t *testing.T) {
	s, _, _ := hpServer(t, hpTok)
	trapGet(s, "GET", "/.env", "203.0.113.9")
	trapGet(s, "POST", "/wp-login.php", "203.0.113.9")
	trapGet(s, "GET", "/.env", "10.0.0.5")          // not public
	trapGet(s, "GET", "/.env", "")                  // unknown
	trapGet(s, "GET", "/robots.txt", "203.0.113.7") // not a trap
	trapGet(s, "PUT", "/.env", "203.0.113.8")       // not GET, HEAD or POST
	trapGet(s, "GET", "/.env", "2001:db8:1:2::1")   // IPv6: kept by its /64
	trapGet(s, "GET", "/xmlrpc.php", "2001:db8:1:2:ffff::9")
	m, _ := s.hp.swap()
	if len(m) != 2 {
		t.Fatalf("recorded %d addresses", len(m))
	}
	e := m["203.0.113.9"]
	if e == nil || len(e.days) != 1 || e.days[0].n != 2 || e.pday[0] != "20261201" || e.pday[3] != "20261201" || e.pday[1] != "" {
		t.Errorf("entry %+v", e)
	}
	if v6 := m["2001:db8:1:2::/64"]; v6 == nil || v6.days[0].n != 2 {
		t.Errorf("v6 %v", m)
	}
	off, _, _ := hpServer(t, "")
	trapGet(off, "GET", "/.env", "203.0.113.9")
	if off.hp != nil {
		t.Error("trap on without token")
	}
	short, _, _ := hpServer(t, "short")
	if short.hp != nil {
		t.Error("short token accepted")
	}
}

func TestTrapCap(t *testing.T) {
	h := &honeypot{now: time.Now, m: map[string]*hpEntry{}}
	for i := 0; i < hpMaxAddrs+5; i++ {
		h.hit(netip.AddrFrom4([4]byte{198, byte(i >> 16), byte(i >> 8), byte(i)}).String(), 0)
	}
	h.hit("198.0.0.0", 1) // a known address still counts
	if len(h.m) != hpMaxAddrs || h.dropped != 5 || len(h.m["198.0.0.0"].days) != 1 || h.m["198.0.0.0"].days[0].n != 2 {
		t.Errorf("%d addresses, %d dropped", len(h.m), h.dropped)
	}
}

func TestHoneypotFlushCommands(t *testing.T) {
	s, m, clock := hpServer(t, hpTok)
	trapGet(s, "GET", "/.env", "203.0.113.9")
	trapGet(s, "GET", "/xmlrpc.php", "203.0.113.9")
	*clock = clock.Add(time.Minute)
	trapGet(s, "GET", "/.env", "203.0.113.9")
	t1 := strconv.FormatInt(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC).Unix(), 10)
	t2 := strconv.FormatInt(clock.Unix(), 10)
	s.hp.flush(s.redis)
	if m.field("203.0.113.9", "d20261201") != "3" || m.field("203.0.113.9", "first") != t1 ||
		m.field("203.0.113.9", "p0") != "20261201" || m.field("203.0.113.9", "p4") != "20261201" || m.field("203.0.113.9", "p1") != "" {
		t.Errorf("stored %v", m.h)
	}
	if m.z["203.0.113.9"] != float64(clock.Unix()) || m.ttl["hp:203.0.113.9"] != 2592000 || m.ttl["hp:idx"] != 31*24*3600 {
		t.Errorf("index %v ttl %v", m.z, m.ttl)
	}
	var got []string
	for _, c := range m.cmds {
		x := strings.Join(c, " ")
		if c[0] == "HDEL" { // 30 fields: 31 to 60 days ago
			if len(c) != 32 || c[2] != "d20261031" || c[31] != "d20261002" {
				t.Errorf("HDEL %s", x)
			}
			x = "HDEL"
		}
		got = append(got, x)
	}
	want := "HINCRBY hp:203.0.113.9 d20261201 3|HSETNX hp:203.0.113.9 first " + t1 + "|HSET hp:203.0.113.9 p0 20261201 p4 20261201|HDEL|ZADD hp:idx GT " + t2 + " 203.0.113.9|EXPIRE hp:203.0.113.9 2592000|EXPIRE hp:idx 2678400|ZREMRANGEBYSCORE hp:idx -inf 1793577599|ZCARD hp:idx"
	if strings.Join(got, "|") != want {
		t.Errorf("commands\n%s\nwant\n%s", strings.Join(got, "|"), want)
	}
	n := len(m.cmds)
	s.hp.flush(s.redis)
	if len(m.cmds) != n {
		t.Error("empty flush sent commands")
	}
	// An older hit (another instance) never moves the score back; counts add up.
	*clock = time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	trapGet(s, "GET", "/phpinfo.php", "203.0.113.9")
	s.hp.flush(s.redis)
	if m.field("203.0.113.9", "d20261201") != "4" || m.field("203.0.113.9", "first") != t1 || m.z["203.0.113.9"] != float64(time.Date(2026, 12, 1, 10, 1, 0, 0, time.UTC).Unix()) || m.field("203.0.113.9", "p1") != "20261201" {
		t.Errorf("after second flush %v %v", m.h, m.z)
	}
	// IPv6 is keyed by its /64.
	trapGet(s, "GET", "/.env", "2001:db8:1:2::77")
	s.hp.flush(s.redis)
	if _, ok := m.z["2001:db8:1:2::/64"]; !ok || m.field("2001:db8:1:2::/64", "d20261201") != "1" {
		t.Errorf("v6 %v", m.z)
	}
}

func TestHoneypotTrimsTheIndex(t *testing.T) {
	s, m, clock := hpServer(t, hpTok)
	m.mu.Lock()
	for i := 0; i < hpIndexCap; i++ { // a full index of old addresses
		ip := netip.AddrFrom4([4]byte{100, 0, byte(i >> 8), byte(i)}).String()
		m.z[ip] = float64(1796000000 + i)
		m.h["hp:"+ip] = map[string]string{"hits": "1"}
	}
	m.mu.Unlock()
	*clock = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	trapGet(s, "GET", "/.env", "203.0.113.9")
	trapGet(s, "GET", "/.env", "203.0.113.10")
	s.hp.flush(s.redis)
	m.mu.Lock()
	defer m.mu.Unlock()
	_, a := m.z["100.0.0.0"]
	_, b := m.z["100.0.0.1"]
	_, c := m.z["100.0.0.2"]
	_, gone := m.h["hp:100.0.0.0"]
	if len(m.z) != hpIndexCap || a || b || !c || gone || m.z["203.0.113.9"] == 0 {
		t.Errorf("index %d, oldest kept %v %v %v, key left %v", len(m.z), a, b, c, gone)
	}
}

func TestHoneypotFlushRedisDown(t *testing.T) {
	s, _, _ := hpServer(t, hpTok)
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := ln.Addr().String()
	ln.Close()
	s.redis = &redisClient{addr: addr}
	logs := captureLog(t)
	trapGet(s, "GET", "/.env", "203.0.113.9")
	trapGet(s, "GET", "/.env", "203.0.113.10")
	s.hp.flush(s.redis)
	trapGet(s, "GET", "/.env", "203.0.113.11")
	s.hp.flush(s.redis)
	if len(s.hp.m) != 0 {
		t.Errorf("kept %d", len(s.hp.m))
	}
	l := logs.String()
	if strings.Count(l, "redis: cannot connect") != 1 || strings.Count(l, "honeypot: dropped 2") != 1 || strings.Count(l, "honeypot: dropped 1") != 1 || strings.Contains(l, "203.0.113") {
		t.Errorf("log %q", l)
	}
}

func hpAuth(s http.Handler, method, auth string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "/api/honeypot", nil)
	r.RemoteAddr = "127.0.0.1:1"
	if auth != "" {
		r.Header.Set("Authorization", auth)
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}

func TestHoneypotEndpoint(t *testing.T) {
	s, m, clock := hpServer(t, hpTok)
	ref := get(s, "GET", "/api/zzz")
	for _, a := range []string{"", "Bearer wrong-token-of-some-length", "Bearer " + hpTok + "x", "Basic " + hpTok, hpTok} {
		w := hpAuth(s, "GET", a)
		if w.Code != ref.Code || w.Body.String() != ref.Body.String() {
			t.Errorf("auth %q: %d %q, want as unknown %d %q", a, w.Code, w.Body, ref.Code, ref.Body)
		}
	}
	if w := hpAuth(s, "POST", "Bearer "+hpTok); w.Code == 200 {
		t.Error("POST answered")
	}
	off, _, _ := hpServer(t, "")
	if w := hpAuth(off, "GET", "Bearer "+hpTok); w.Code != ref.Code || w.Body.String() != ref.Body.String() {
		t.Errorf("no token setting: %d %q", w.Code, w.Body)
	}
	for i, ip := range []string{"203.0.113.1", "203.0.113.2", "203.0.113.3", "203.0.113.4"} {
		*clock = time.Date(2026, 12, 1, 10, i, 0, 0, time.UTC)
		trapGet(s, "GET", "/.env", ip)
		if i == 2 {
			trapGet(s, "POST", "/.git/config", ip)
		}
	}
	// An address whose only hits are older than 30 days, and one path tried long ago.
	m.mu.Lock()
	m.z["203.0.113.50"] = float64(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC).Unix())
	m.h["hp:203.0.113.50"] = map[string]string{"d20261101": "9", "first": "1", "p0": "20261101"}
	m.mu.Unlock()
	*clock = time.Date(2026, 12, 1, 10, 3, 30, 0, time.UTC)
	trapGet(s, "GET", "/.env", "2001:db8:5:6::1")
	s.hp.flush(s.redis)
	// An old day and an old path try on a live address do not count.
	m.mu.Lock()
	m.h["hp:203.0.113.2"]["d20261020"] = "100"
	m.h["hp:203.0.113.2"]["p5"] = "20261020"
	m.mu.Unlock()
	*clock = time.Date(2026, 12, 1, 11, 0, 0, 0, time.UTC)
	w := hpAuth(s, "GET", "bearer "+hpTok)
	if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("%d %v", w.Code, w.Header())
	}
	var out struct {
		Since  string
		Counts []struct {
			IP, FirstSeen, LastSeen string
			Hits                    int
			Paths                   []string
		}
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Since != "2026-11-02T00:00:00Z" || len(out.Counts) != 5 {
		t.Fatalf("%+v", out)
	}
	var ips []string
	for _, c := range out.Counts {
		ips = append(ips, c.IP)
	}
	if strings.Join(ips, ",") != "2001:db8:5:6::/64,203.0.113.4,203.0.113.3,203.0.113.2,203.0.113.1" {
		t.Errorf("order %v", ips)
	}
	c := out.Counts[2]
	if c.Hits != 2 || c.FirstSeen != "2026-12-01T10:02:00Z" || c.LastSeen != "2026-12-01T10:02:00Z" || strings.Join(c.Paths, ",") != "/.env,/.git/config" {
		t.Errorf("entry %+v", c)
	}
	if c := out.Counts[3]; c.Hits != 1 || strings.Join(c.Paths, ",") != "/.env" {
		t.Errorf("old day counted: %+v", c)
	}
	if h := hpAuth(s, "HEAD", "Bearer "+hpTok); h.Code != 200 || h.Body.Len() != 0 {
		t.Errorf("HEAD %d", h.Code)
	}
	s.redis = &redisClient{addr: "127.0.0.1:1"}
	if d := hpAuth(s, "GET", "Bearer "+hpTok); d.Code != 503 || d.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("down: %d", d.Code)
	}
}

func TestHoneypotNothingLogsAnAddress(t *testing.T) {
	s, _, _ := hpServer(t, hpTok)
	logs := captureLog(t)
	trapGet(s, "GET", "/.env", "203.0.113.9")
	s.hp.flush(s.redis)
	hpAuth(s, "GET", "Bearer "+hpTok)
	if strings.Contains(logs.String(), "203.0.113") || strings.Contains(logs.String(), hpTok) {
		t.Errorf("log %q", logs)
	}
}
