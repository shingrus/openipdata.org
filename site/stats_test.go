package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// statsRedis is a Redis for the counts: HGETALL, HGET and HINCRBY inside
// MULTI/EXEC on one connection. down makes it close every connection.
type statsRedis struct {
	mu    sync.Mutex
	h     map[string]map[string]string
	down  bool
	execs int
	cmds  int // commands received
	addr  string

	stall     bool          // accept, read, never answer (until close)
	gate      chan struct{} // when set, EXEC waits for it before it runs
	inExec    chan struct{} // receives once for each EXEC that waits at the gate
	execDelay time.Duration // EXEC waits this long before it runs
	quit      chan struct{} // closed with the test: ends the stalled connections
}

func newStatsRedis(t *testing.T) *statsRedis {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	m := &statsRedis{h: map[string]map[string]string{}, addr: ln.Addr().String(), quit: make(chan struct{})}
	t.Cleanup(func() { ln.Close(); close(m.quit) })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go m.serve(c)
		}
	}()
	return m
}

func (m *statsRedis) serve(c net.Conn) {
	defer c.Close()
	m.mu.Lock()
	down := m.down
	m.mu.Unlock()
	if down {
		return
	}
	br := bufio.NewReader(c)
	var queue [][]string
	multi := false
	for {
		a := readCmd(br)
		if a == nil {
			return
		}
		m.mu.Lock()
		m.cmds++
		if m.stall {
			m.mu.Unlock()
			<-m.quit
			return
		}
		out := ""
		switch strings.ToUpper(a[0]) {
		case "MULTI":
			multi, queue, out = true, nil, "+OK\r\n"
		case "HINCRBY":
			if !multi {
				out = "-ERR\r\n"
				break
			}
			queue = append(queue, a)
			out = "+QUEUED\r\n"
		case "EXEC":
			if gate, in, delay := m.gate, m.inExec, m.execDelay; gate != nil || delay > 0 {
				m.mu.Unlock()
				if gate != nil {
					in <- struct{}{}
					<-gate
				}
				time.Sleep(delay)
				m.mu.Lock()
			}
			m.execs++
			out = "*" + strconv.Itoa(len(queue)) + "\r\n"
			for _, q := range queue {
				if m.h[q[1]] == nil {
					m.h[q[1]] = map[string]string{}
				}
				n, err := strconv.ParseInt(m.h[q[1]][q[2]], 10, 64)
				if _, there := m.h[q[1]][q[2]]; there && err != nil { // not an integer: this command fails, the others run
					out += "-ERR hash value is not an integer\r\n"
					continue
				}
				d, _ := strconv.ParseInt(q[3], 10, 64)
				m.h[q[1]][q[2]] = strconv.FormatInt(n+d, 10)
				out += ":" + m.h[q[1]][q[2]] + "\r\n"
			}
			multi = false
		case "HGETALL":
			out = "*" + strconv.Itoa(2*len(m.h[a[1]])) + "\r\n"
			for k, v := range m.h[a[1]] {
				out += bulkS(k) + bulkS(v)
			}
		case "HGET":
			if v, ok := m.h[a[1]][a[2]]; ok {
				out = bulkS(v)
			} else {
				out = "$-1\r\n"
			}
		default:
			out = "-ERR unknown\r\n"
		}
		m.mu.Unlock()
		io.WriteString(c, out)
	}
}

func (m *statsRedis) set(key, field, v string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.h[key] == nil {
		m.h[key] = map[string]string{}
	}
	m.h[key][field] = v
}

func (m *statsRedis) get(key, field string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.h[key][field]
}

func (m *statsRedis) setDown(d bool) {
	m.mu.Lock()
	m.down = d
	m.mu.Unlock()
}

// statsServer is mcpServer with the DNS beacon on and Redis at the fake.
func statsServer(t *testing.T, m *statsRedis) *server {
	t.Helper()
	s := mcpServer(t)
	s.useBeacon("r.example.test", m.addr)
	return s
}

const (
	lookupIPArgs = `{"ips":["8.8.8.8"]}`
	plainUA      = "node"
	glamaUA      = "Glama/1.0 (+https://glama.ai/bot)"
)

func mcpCallUA(t *testing.T, s *server, ua, name, args string) {
	t.Helper()
	w := mcpPost(s, fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, name, args), "User-Agent", ua)
	if w.Code != 200 {
		t.Fatalf("%s: %d %s", name, w.Code, w.Body)
	}
}

// shown is what /ss shows for a tool (its row of the MCP tool calls tile) or for
// "Unique beacons" (its tile): the number, or "-" for a dash.
func shown(t *testing.T, s *server, tool string) string {
	t.Helper()
	b := get(s, "GET", "/ss").Body.String()
	open, end := "<span>"+tool+"</span><b", "</b>"
	if tool == "Unique beacons" {
		open, end = "<h2>"+tool+"</h2><p", "</p>"
	}
	i := strings.Index(b, open)
	if i < 0 {
		t.Fatalf("no row for %s", tool)
	}
	row := b[i+len(open) : i+strings.Index(b[i:], end)]
	if strings.Contains(row, "none") {
		return "-"
	}
	return strings.ReplaceAll(row[strings.Index(row, ">")+1:], ",", "")
}

func TestMcpBotUserAgents(t *testing.T) {
	for _, c := range []struct {
		ua  string
		bot bool
	}{
		{"Claude-User", false},
		{"Mozilla/5.0 AppleWebKit/537.36 (KHTML, like Gecko; compatible; ChatGPT-User/1.0; +https://openai.com/bot)", false},
		{"Perplexity-User/1.0 (+https://perplexity.ai/perplexity-user)", false},
		{"MistralAI-User/1.0 (+https://docs.mistral.ai/robots)", false},
		{"Glama/1.0 (+https://glama.ai/bot)", true},
		{"mcptry.com indexer (+https://mcptry.com/about)", true},
		{"ainet-probe/0.1 (+https://ainet.example)", true},
		{"GPTBot/1.1", true},
		{"Googlebot/2.1", true},
		{"UptimeMonitor", true},
		{"mcpwatch/1", true},
		{"HealthCheck/2", true},
		{"MCP-Sentinel", true},
		{"some Scanner", true},
		{"+http://example.org/x", true},
		{"python-requests/2.33.0", false},
		{"node", false},
		{"Bun/1.2", false},
		{"curl/8.7.1", false},
		{"", false},
		{"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0.0.0 Safari/537.36", false},
	} {
		if got := mcpBot(c.ua); got != c.bot {
			t.Errorf("mcpBot(%q) = %v, want %v", c.ua, got, c.bot)
		}
	}
}

func TestStatsCountsThroughTheHandler(t *testing.T) {
	m := newStatsRedis(t)
	s := statsServer(t, m)
	args := map[string]string{
		"lookup_ip": lookupIPArgs, "lookup_text": `{"text":"8.8.8.8"}`, "summarize_ips": lookupIPArgs,
		"lookup_asn": `{"asn":"AS1"}`, "list_prefixes": `{"asn":"AS1"}`, "search_networks": `{"query":"telecom"}`,
		"lookup_prefix": `{"prefix":"8.8.8.0/24"}`,
	}
	if len(s.stats.names) != len(mcpTools) || len(args) != len(mcpTools) {
		t.Fatalf("%d counters, %d arguments, %d tools", len(s.stats.names), len(args), len(mcpTools))
	}
	counts := func() map[string]int64 {
		c := map[string]int64{}
		for _, n := range s.stats.names {
			c[n] = s.stats.unstored(n)
		}
		return c
	}
	for _, n := range s.stats.names {
		before := counts()
		mcpCallUA(t, s, plainUA, n, args[n])
		for k, v := range counts() {
			want := before[k]
			if k == n {
				want++
			}
			if v != want {
				t.Errorf("call %s: %s is %d, want %d", n, k, v, want)
			}
		}
	}
	// A bot is not counted, a person's agent is, bad arguments count, an unknown tool does not.
	before := counts()
	mcpCallUA(t, s, glamaUA, "lookup_ip", lookupIPArgs)
	mcpCallUA(t, s, "Mozilla/5.0 (compatible; ChatGPT-User/1.0; +https://openai.com/bot)", "lookup_asn", `{"asn":"AS1"}`)
	mcpCallUA(t, s, plainUA, "lookup_ip", `{}`)
	w := mcpPost(s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"zz_secret_tool","arguments":{}}}`, "User-Agent", plainUA)
	mcpErrCode(t, w, 200, -32602)
	after := counts()
	for k, v := range after {
		want := before[k]
		switch k {
		case "lookup_ip", "lookup_asn":
			want++
		}
		if v != want {
			t.Errorf("%s is %d, want %d", k, v, want)
		}
	}
	if b := get(s, "GET", "/ss").Body.String(); strings.Contains(b, "zz_secret_tool") {
		t.Error("an unknown tool name is on the status page")
	}
	// The status page shows all seven names with the lifetime numbers.
	body := get(s, "GET", "/ss").Body.String()
	for _, n := range s.stats.names {
		if i := strings.Index(body, "<span>"+n+"</span><b>"); i < 0 {
			t.Errorf("tool %s on /ss", n)
		}
	}
}

func TestStatsSurviveARestart(t *testing.T) {
	m := newStatsRedis(t)
	m.set(mcpStatsKey, "lookup_ip", "41")
	m.set(mcpStatsKey, "not_a_tool", "garbage") // ignored
	s1 := statsServer(t, m)
	if got := shown(t, s1, "lookup_ip"); got != "41" {
		t.Errorf("stored only: %s", got)
	}
	if got := shown(t, s1, "lookup_asn"); got != "0" {
		t.Errorf("a missing field: %s", got)
	}
	for i := 0; i < 3; i++ {
		mcpCallUA(t, s1, plainUA, "lookup_ip", lookupIPArgs)
	}
	mcpCallUA(t, s1, plainUA, "lookup_asn", `{"asn":"AS1"}`)
	if got := shown(t, s1, "lookup_ip"); got != "44" { // stored + not yet stored
		t.Errorf("before the flush: %s", got)
	}
	s1.stats.flush(s1.redis)
	if m.get(mcpStatsKey, "lookup_ip") != "44" || m.get(mcpStatsKey, "lookup_asn") != "1" || m.get(mcpStatsKey, "lookup_text") != "" {
		t.Errorf("stored: %v", m.h[mcpStatsKey])
	}
	if got := shown(t, s1, "lookup_ip"); got != "44" {
		t.Errorf("after the flush (nothing counted twice): %s", got)
	}
	// A new process shows the same numbers and goes on.
	s2 := statsServer(t, m)
	mcpCallUA(t, s2, plainUA, "lookup_ip", lookupIPArgs)
	if got := shown(t, s2, "lookup_ip"); got != "45" {
		t.Errorf("after the restart: %s", got)
	}
	if got := shown(t, s2, "lookup_asn"); got != "1" {
		t.Errorf("lookup_asn: %s", got)
	}
}

// The new process starts, then the old one makes its last flush: the new /ss shows it at once.
func TestStatsOldProcessFlushesAfterTheNewOneStarted(t *testing.T) {
	m := newStatsRedis(t)
	old := statsServer(t, m)
	for i := 0; i < 5; i++ {
		mcpCallUA(t, old, plainUA, "lookup_ip", lookupIPArgs)
	}
	nw := statsServer(t, m) // starts before the old process has stored anything
	if got := shown(t, nw, "lookup_ip"); got != "0" {
		t.Fatalf("new process before the flush: %s", got)
	}
	old.stats.flush(old.redis) // the last flush of the old process
	if got := shown(t, nw, "lookup_ip"); got != "5" {
		t.Errorf("new process after the flush: %s, want 5", got)
	}
	mcpCallUA(t, nw, plainUA, "lookup_ip", lookupIPArgs)
	if got := shown(t, nw, "lookup_ip"); got != "6" {
		t.Errorf("with its own count: %s, want 6", got)
	}
}

func TestStatsFailedFlushLosesNothing(t *testing.T) {
	m := newStatsRedis(t)
	s := statsServer(t, m)
	mcpCallUA(t, s, plainUA, "lookup_ip", lookupIPArgs)
	mcpCallUA(t, s, plainUA, "lookup_ip", lookupIPArgs)
	m.setDown(true)
	s.stats.flush(s.redis)
	if n := s.stats.unstored("lookup_ip"); n != 2 {
		t.Errorf("after a failed flush: %d", n)
	}
	mcpCallUA(t, s, plainUA, "lookup_ip", lookupIPArgs)
	m.setDown(false)
	s.stats.flush(s.redis)
	if got := m.get(mcpStatsKey, "lookup_ip"); got != "3" {
		t.Errorf("stored %q, want 3", got)
	}
	if n := s.stats.unstored("lookup_ip"); n != 0 {
		t.Errorf("unstored %d", n)
	}
	m.mu.Lock()
	e := m.execs
	m.mu.Unlock()
	s.stats.flush(s.redis) // nothing to send: no round trip
	m.mu.Lock()
	if m.execs != e {
		t.Error("an empty flush sent a command")
	}
	m.mu.Unlock()
}

func TestStatsDashWhenUnknown(t *testing.T) {
	// A Redis error: a dash, and the counts wait in memory.
	m := newStatsRedis(t)
	m.set(mcpStatsKey, "lookup_ip", "10")
	m.setDown(true)
	s := statsServer(t, m)
	mcpCallUA(t, s, plainUA, "lookup_ip", lookupIPArgs)
	if got := shown(t, s, "lookup_ip"); got != "-" {
		t.Errorf("Redis down: %s", got)
	}
	m.setDown(false)
	if got := shown(t, s, "lookup_ip"); got != "11" {
		t.Errorf("Redis back: %s", got)
	}
	// A value that is not a plain count: a dash for every tool (strict). Other fields are ignored.
	for _, bad := range []string{"-1", "+5", "007", "1e3", "x", "", "99999999999999999999"} {
		m := newStatsRedis(t)
		m.set(mcpStatsKey, "lookup_ip", bad)
		m.set(mcpStatsKey, "not_a_tool", "garbage")
		if got := shown(t, statsServer(t, m), "lookup_asn"); got != "-" {
			t.Errorf("%q: %s", bad, got)
		}
	}
	m = newStatsRedis(t)
	m.set(mcpStatsKey, "not_a_tool", "garbage")
	if got := shown(t, statsServer(t, m), "lookup_asn"); got != "0" {
		t.Errorf("unknown field only: %s", got)
	}
	// An answer the client refuses (too long) is about this key only: Redis is there, the beacon row stays.
	m = newStatsRedis(t)
	m.set(mcpStatsKey, "lookup_ip", strings.Repeat("9", 70))
	m.set(beaconStatsKey, "unique", "42")
	s = statsServer(t, m)
	if a, b := shown(t, s, "lookup_ip"), shown(t, s, "Unique beacons"); a != "-" || b != "42" {
		t.Errorf("too long a value: lookup_ip %s, Unique beacons %s", a, b)
	}
	// The page reads the hash once, not once per tool.
	m = newStatsRedis(t)
	s = statsServer(t, m)
	m.mu.Lock()
	m.cmds = 0
	m.mu.Unlock()
	get(s, "GET", "/ss")
	m.mu.Lock()
	n := m.cmds
	m.mu.Unlock()
	if n != 1+1+1 { // HGETALL stats:mcp, HGET status:none (Redis ok), HGET stats:beacon
		t.Errorf("%d Redis commands for a page", n)
	}
}

func TestStatsTwoProcessesAddUp(t *testing.T) {
	m := newStatsRedis(t)
	a, b := statsServer(t, m), statsServer(t, m)
	for i := 0; i < 4; i++ {
		mcpCallUA(t, a, plainUA, "lookup_prefix", `{"prefix":"8.8.8.0/24"}`)
	}
	for i := 0; i < 6; i++ {
		mcpCallUA(t, b, plainUA, "lookup_prefix", `{"prefix":"8.8.8.0/24"}`)
	}
	a.stats.flush(a.redis)
	b.stats.flush(b.redis)
	if got := m.get(mcpStatsKey, "lookup_prefix"); got != "10" {
		t.Errorf("stored %q, want 10", got)
	}
	if got := shown(t, b, "lookup_prefix"); got != "10" {
		t.Errorf("b shows %s, want 10", got)
	}
}

func TestStatsNoRedisShowsDash(t *testing.T) {
	s := mcpServer(t) // no beacon zone: the DNS row and the counts are off
	mcpCallUA(t, s, plainUA, "lookup_ip", lookupIPArgs)
	if s.statsOn() {
		t.Error("stats on without a zone")
	}
	body := get(s, "GET", "/ss").Body.String()
	for _, n := range s.stats.names {
		if !strings.Contains(body, `<span>`+n+`</span><b class="none">`+dash+`</b>`) {
			t.Errorf("%s is not a dash", n)
		}
	}
	if !strings.Contains(body, `<h2>MCP tool calls</h2><p class="n mono none">`+dash+`</p>`) || strings.Contains(body, "--v:100") {
		t.Error("the total is not a faint dash, or a bar is filled")
	}
}

func TestStatsInterval(t *testing.T) {
	seen := map[time.Duration]bool{}
	for i := 0; i < 2000; i++ {
		d := statsEvery()
		if d < 8*time.Minute || d >= 12*time.Minute {
			t.Fatalf("interval %v", d)
		}
		seen[d] = true
	}
	if len(seen) < 100 {
		t.Errorf("only %d distinct intervals: not drawn anew", len(seen))
	}
}

func TestStatsRunFlushesAtShutdown(t *testing.T) {
	old := statsEvery
	statsEvery = func() time.Duration { return time.Hour }
	t.Cleanup(func() { statsEvery = old })
	m := newStatsRedis(t)
	m.set(mcpStatsKey, "lookup_ip", "5")
	s := statsServer(t, m)
	ctx, cancel := context.WithCancel(context.Background())
	go s.stats.run(ctx, s.redis)
	mcpCallUA(t, s, plainUA, "lookup_ip", lookupIPArgs)
	cancel()
	select {
	case <-s.stats.done:
	case <-time.After(5 * time.Second):
		t.Fatal("run did not finish")
	}
	if got := m.get(mcpStatsKey, "lookup_ip"); got != "6" {
		t.Errorf("stored %q, want 6", got)
	}
}

func TestStatsRunTicks(t *testing.T) {
	old := statsEvery
	statsEvery = func() time.Duration { return 20 * time.Millisecond }
	t.Cleanup(func() { statsEvery = old })
	m := newStatsRedis(t)
	s := statsServer(t, m)
	ctx, cancel := context.WithCancel(context.Background())
	defer func() { // the loop reads statsEvery: it ends before the cleanup restores it
		cancel()
		<-s.stats.done
	}()
	go s.stats.run(ctx, s.redis)
	mcpCallUA(t, s, plainUA, "lookup_text", `{"text":"8.8.8.8"}`)
	deadline := time.Now().Add(5 * time.Second)
	for m.get(mcpStatsKey, "lookup_text") != "1" {
		if time.Now().After(deadline) {
			t.Fatal("no timed flush")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestStatsConcurrent(t *testing.T) {
	m := newStatsRedis(t)
	s := statsServer(t, m)
	const workers, each = 8, 25
	var wg sync.WaitGroup
	stop := make(chan struct{})
	go func() { // flushes while the calls run
		for {
			select {
			case <-stop:
				return
			default:
				s.stats.flush(s.redis)
				time.Sleep(time.Millisecond)
			}
		}
	}()
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < each; j++ {
				w := mcpPost(s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"lookup_ip","arguments":{"ips":["8.8.8.8"]}}}`, "User-Agent", plainUA)
				if w.Code != 200 {
					t.Errorf("code %d", w.Code)
					return
				}
				get(s, "GET", "/ss")
			}
		}()
	}
	wg.Wait()
	close(stop)
	time.Sleep(20 * time.Millisecond)
	s.stats.flush(s.redis)
	if n := s.stats.unstored("lookup_ip"); n != 0 {
		t.Errorf("unstored %d after the last flush", n)
	}
	if got := m.get(mcpStatsKey, "lookup_ip"); got != strconv.Itoa(workers*each) {
		t.Errorf("stored %q", got)
	}
}

func TestStatusUniqueBeacons(t *testing.T) {
	m := newStatsRedis(t)
	s := statsServer(t, m)
	tile := func() string {
		b := get(s, "GET", "/ss").Body.String()
		i := strings.Index(b, "<h2>Unique beacons</h2>")
		if i < 0 {
			t.Fatal("no Unique beacons tile")
		}
		return b[i : i+strings.Index(b[i:], "</section>")]
	}
	if got := tile(); !strings.Contains(got, `<p class="n mono">0</p>`) || !strings.Contains(got, `<p class="sub">r.example.test</p>`) {
		t.Errorf("no key yet: %s", got)
	}
	m.set(beaconStatsKey, "unique", "12345")
	if got := tile(); !strings.Contains(got, `<p class="n mono">12,345</p>`) {
		t.Errorf("with a count: %s", got)
	}
	m.set(beaconStatsKey, "unique", "junk")
	if got := tile(); !strings.Contains(got, `<p class="n mono none">`+dash) {
		t.Errorf("junk: %s", got)
	}
	m.setDown(true)
	if got := tile(); !strings.Contains(got, `<p class="n mono none">`+dash) {
		t.Errorf("Redis down: %s", got)
	}
	// Without the beacon the tile is a faint dash and has no zone.
	if got := get(mcpServer(t), "GET", "/ss").Body.String(); !strings.Contains(got, `<h2>Unique beacons</h2><p class="n mono none">`+dash+`</p></section>`) {
		t.Error("tile without the DNS beacon")
	}
}

// While a flush waits for Redis, the calls being sent (flying) are still counted on /ss.
func TestStatsFlyingCountedDuringAFlush(t *testing.T) {
	m := newStatsRedis(t)
	s := statsServer(t, m)
	for i := 0; i < 3; i++ {
		mcpCallUA(t, s, plainUA, "lookup_ip", lookupIPArgs)
	}
	m.mu.Lock()
	m.gate, m.inExec = make(chan struct{}), make(chan struct{}, 1)
	gate, in := m.gate, m.inExec
	m.mu.Unlock()
	done := make(chan struct{})
	go func() { s.stats.flush(s.redis); close(done) }()
	select {
	case <-in:
	case <-time.After(5 * time.Second):
		t.Fatal("the flush did not reach Redis")
	}
	if got := shown(t, s, "lookup_ip"); got != "3" { // not stored yet, not pending: flying
		t.Errorf("during the flush: %s, want 3", got)
	}
	close(gate)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the flush did not end")
	}
	if got := shown(t, s, "lookup_ip"); got != "3" || m.get(mcpStatsKey, "lookup_ip") != "3" {
		t.Errorf("after the flush: %s, stored %q", got, m.get(mcpStatsKey, "lookup_ip"))
	}
}

// MULTI/EXEC does not roll back: a field that is not an integer fails alone and the rest is stored once.
func TestStatsFlushPutsBackOnlyTheFailedField(t *testing.T) {
	m := newStatsRedis(t)
	m.set(mcpStatsKey, "lookup_ip", "abc")
	s := statsServer(t, m)
	mcpCallUA(t, s, plainUA, "lookup_ip", lookupIPArgs)
	mcpCallUA(t, s, plainUA, "lookup_ip", lookupIPArgs)
	mcpCallUA(t, s, plainUA, "lookup_asn", `{"asn":"AS1"}`)
	for round := 1; round <= 3; round++ {
		s.stats.flush(s.redis)
		if got := m.get(mcpStatsKey, "lookup_asn"); got != "1" {
			t.Errorf("round %d: lookup_asn stored %q, want 1 (sent once)", round, got)
		}
		if got := m.get(mcpStatsKey, "lookup_ip"); got != "abc" {
			t.Errorf("round %d: lookup_ip is %q", round, got)
		}
		if n := s.stats.unstored("lookup_ip"); n != 2 {
			t.Errorf("round %d: lookup_ip unstored %d, want 2 (put back)", round, n)
		}
		if n := s.stats.unstored("lookup_asn"); n != 0 {
			t.Errorf("round %d: lookup_asn unstored %d", round, n)
		}
	}
}

// pipelineTx reads an error reply inside the EXEC array as a value; pipeline and an error reply
// anywhere else stay errors.
func TestPipelineTxErrorInArray(t *testing.T) {
	reply := func(r string) *redisClient {
		addr, _ := fakeRedis(t, "", func(c net.Conn) {
			readCmd(bufio.NewReader(c))
			io.WriteString(c, r)
		})
		return &redisClient{addr: addr}
	}
	cmds := [][]string{{"EXEC"}}
	c := reply("*3\r\n:1\r\n-ERR secret text\r\n:2\r\n")
	res, err := c.pipelineTx(time.Second, 64, cmds)
	if err != nil || len(res) != 1 || len(res[0].arr) != 3 || res[0].arr[1].kind != '-' || res[0].arr[1].text != "" || res[0].arr[2].text != "2" {
		t.Errorf("pipelineTx: %+v %v", res, err)
	}
	if _, err := reply("*3\r\n:1\r\n-ERR x\r\n:2\r\n").pipeline(time.Second, 64, cmds); err != errRedisReply {
		t.Errorf("pipeline with an error in an array: %v", err)
	}
	if _, err := reply("-EXECABORT x\r\n").pipelineTx(time.Second, 64, cmds); err != errRedisReply {
		t.Errorf("pipelineTx with a top-level error: %v", err)
	}
}

// A stalled Redis (it answers nothing) must not hold /ss for seconds: one 300 ms wait, the other calls skipped.
func TestStatusStalledRedisIsFast(t *testing.T) {
	m := newStatsRedis(t)
	s := statsServer(t, m)
	m.mu.Lock()
	m.stall = true
	m.mu.Unlock()
	start := time.Now()
	body := get(s, "GET", "/ss").Body.String()
	if d := time.Since(start); d > 700*time.Millisecond {
		t.Errorf("/ss took %v with a stalled Redis", d)
	}
	for _, want := range []string{`<span>lookup_ip</span><b class="none">` + dash, `<dt>Redis</dt><dd class="none">unreachable`, `<h2>Unique beacons</h2><p class="n mono none">` + dash} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q", want)
		}
	}
	m.mu.Lock()
	n := m.cmds
	m.mu.Unlock()
	if n != 1 {
		t.Errorf("%d commands reached Redis, want 1 (the others skipped)", n)
	}
}
