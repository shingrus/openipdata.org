package main

// Lifetime counts of the MCP tool calls, kept in the Redis hash stats:mcp (one
// field per tool, no expiry). Counted in memory, flushed to Redis every 8 to 12
// minutes (only the difference, HINCRBY inside MULTI/EXEC, so two processes of a
// blue/green deploy add up), once more at shutdown. No total is kept in memory:
// the status page reads the hash when it is drawn and adds what this process has
// not stored yet. Counts only: no argument, address, client name or tool name
// sent by a client is kept or logged. A crash loses everything since the last
// successful flush (normally at most 12 minutes) plus what Redis has not
// snapshotted yet (save 900 1: up to 15 minutes). The page may be off by the
// calls of one flush for a few milliseconds while it runs: the Redis read and
// the memory are not one snapshot.

import (
	"context"
	"math/rand/v2"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	mcpStatsKey    = "stats:mcp"
	beaconStatsKey = "stats:beacon" // written by openipdata-beacon, only read here
	statsFlushMin  = 8 * time.Minute
	statsFlushVar  = 4 * time.Minute // the interval is drawn anew from [min, min+var)
	statsWait      = 5 * time.Second // a flush; the status page uses redisDeadline
	statsMaxValue  = 64
)

// statsEvery is the time until the next flush (a variable for the tests).
var statsEvery = func() time.Duration { return statsFlushMin + rand.N(statsFlushVar) }

// toolStats is the count of each tool that is not stored yet: pending since the
// last flush, flying while a flush is being sent. No total is kept: the status
// page reads the hash when it is drawn and adds these.
type toolStats struct {
	mu      sync.Mutex
	flushMu sync.Mutex // one flush at a time
	names   []string
	known   map[string]bool // the tool names, never changed
	pending map[string]int64
	flying  map[string]int64
	done    chan struct{} // closed when run has made its last flush
}

// newToolStats has one entry per tool of mcpTools.
func newToolStats() *toolStats {
	t := &toolStats{known: map[string]bool{}, pending: map[string]int64{}, flying: map[string]int64{}, done: make(chan struct{})}
	for _, tl := range mcpTools {
		n := tl["name"].(string)
		t.names = append(t.names, n)
		t.known[n] = true
		t.pending[n], t.flying[n] = 0, 0
	}
	return t
}

// add counts one call. A name that is not a tool is ignored.
func (t *toolStats) add(name string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, ok := t.pending[name]; ok {
		t.pending[name]++
	}
}

// unstored is what this process has counted and Redis may not hold yet.
func (t *toolStats) unstored(name string) int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.pending[name] + t.flying[name]
}

// parseCount reads a count: digits only, no sign, no leading zero.
func parseCount(s string) (int64, bool) {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 0 || strconv.FormatInt(n, 10) != s {
		return 0, false
	}
	return n, true
}

// lifetime reads the stored counts (one HGETALL): a missing field is 0, fields
// that are not tools are ignored. ok is false for a Redis error or a tool field
// that is not a plain count: the numbers are then unknown, not 0. It waits at
// most redisDeadline (a page must not hang on a stalled Redis); reachable is
// false when Redis could not be reached or was too slow, so the page can skip
// its other calls (a bad value under this key says nothing about them).
func (t *toolStats) lifetime(c *redisClient) (counts map[string]int64, ok, reachable bool) {
	res, err := c.pipeline(redisDeadline, statsMaxValue, [][]string{{"HGETALL", mcpStatsKey}})
	if err != nil {
		return nil, false, err == errRedisReply
	}
	if len(res) != 1 || res[0].kind != '*' || len(res[0].arr)%2 != 0 {
		return nil, false, true
	}
	got := map[string]int64{}
	a := res[0].arr
	for i := 0; i < len(a); i += 2 {
		name := a[i].text
		if !t.known[name] {
			continue
		}
		n, good := parseCount(a[i+1].text)
		if !good || a[i].kind != '$' || a[i+1].kind != '$' {
			return nil, false, true
		}
		got[name] = n
	}
	return got, true, true
}

// flush sends the difference of each tool (HINCRBY inside MULTI/EXEC, never a
// SET, so two processes add up). MULTI/EXEC does not roll back: when EXEC
// answered, a field that is not an integer answers an error of its own and the
// others ran, so only that difference is put back; with no EXEC answer (error,
// timeout) everything is put back. Nothing is logged but the fixed text of the
// client, never the text of an error reply.
func (t *toolStats) flush(c *redisClient) {
	t.flushMu.Lock()
	defer t.flushMu.Unlock()
	t.mu.Lock()
	var send []string
	cmds := [][]string{{"MULTI"}}
	for _, n := range t.names {
		if d := t.pending[n]; d > 0 {
			t.flying[n], t.pending[n] = d, 0
			send = append(send, n)
			cmds = append(cmds, []string{"HINCRBY", mcpStatsKey, n, strconv.FormatInt(d, 10)})
		}
	}
	t.mu.Unlock()
	if len(send) == 0 {
		return
	}
	cmds = append(cmds, []string{"EXEC"})
	res, err := c.pipelineTx(statsWait, statsMaxValue, cmds)
	var exec []rvalue // the answers of the commands, when EXEC answered
	if err == nil && len(res) == len(cmds) && res[len(res)-1].kind == '*' && len(res[len(res)-1].arr) == len(send) {
		exec = res[len(res)-1].arr
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for i, n := range send {
		if exec == nil || exec[i].kind == '-' {
			t.pending[n] += t.flying[n]
		}
		t.flying[n] = 0
	}
}

// run flushes at random intervals until ctx ends, then once more, then closes done.
func (t *toolStats) run(ctx context.Context, c *redisClient) {
	defer close(t.done)
	for {
		tm := time.NewTimer(statsEvery())
		select {
		case <-ctx.Done():
			tm.Stop()
			t.flush(c)
			return
		case <-tm.C:
			t.flush(c)
		}
	}
}

// statsOn reports whether the counts are kept in Redis (the DNS beacon is on).
func (s *server) statsOn() bool { return s.zone != "" && s.redis != nil }

// mcpBotWords are parts of the User-Agent of a directory, crawler or probe.
var mcpBotWords = []string{"bot", "crawl", "spider", "probe", "index", "liveness", "healthcheck", "monitor", "scanner",
	"checker", "collector", "mcpwatch", "histor", "sentinel"}

// mcpBot reports whether a User-Agent is a directory bot or a probe, whose calls
// are not counted. An agent that acts for a person (Claude-User, ChatGPT-User,
// Perplexity-User, MistralAI-User) is counted even with a bot link. An empty or
// plain library User-Agent is counted. The text is only compared, never kept.
func mcpBot(ua string) bool {
	ua = strings.ToLower(ua)
	if strings.Contains(ua, "-user") {
		return false
	}
	if strings.Contains(ua, "+http") {
		return true
	}
	for _, w := range mcpBotWords {
		if strings.Contains(ua, w) {
			return true
		}
	}
	return false
}
