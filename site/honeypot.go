package main

// The honeypot trap: a few paths that only scanners ask for. A hit from a public
// address is counted in memory (no write per request); every minute the counts
// go to Redis in one pipelined batch and are forgotten here. The worker's
// collector reads them back through GET /api/honeypot. Off unless HONEYPOT_TOKEN
// is set. A trap path answers exactly like any unknown path, and no address is
// ever logged.

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"log"
	"net/http"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// hpKinds are the kinds of trap path; the index is the field p<index> in Redis and
// the order of the feed's `paths`. Only append.
var hpKinds = [...]string{"env", "vcs", "secrets", "wordpress", "php", "admin", "backup", "devices", "login"}

const hpLogin = 8 // the kind of a POST to the fake WordPress login

const (
	hpMaxAddrs   = 10000 // addresses held in memory between two flushes
	hpIndexCap   = 50000 // addresses kept in Redis (the index hk:idx)
	hpFlushEvery = time.Minute
	hpTTL        = 30 * 24 * 3600 // seconds: a key expires 30 days after its last write
	hpIdxTTL     = 31 * 24 * 3600
	hpWindowDays = 30
	hpChunk      = 2000 // addresses per pipeline
	hpFlushWait  = 5 * time.Second
	hpMinToken   = 16
	hpMaxToken   = 200
	hpIndex      = "hk:idx"
)

type hpDay struct {
	day string // YYYYMMDD, UTC
	n   uint32
}

// hpEntry is what one address (an IPv4 address or an IPv6 /64) did since the last flush.
type hpEntry struct {
	days        []hpDay
	pday        [len(hpKinds)]string // day of the last try of each kind, "" = not tried
	first, last int64
}

type honeypot struct {
	token [sha256.Size]byte // hash of HONEYPOT_TOKEN, compared in constant time
	now   func() time.Time

	mu      sync.Mutex
	m       map[string]*hpEntry
	dropped uint64 // hits of new addresses over the cap

	done chan struct{} // closed when run has made its last flush
}

// validHoneypotToken says the token is a usable secret: long enough, printable, no blank.
func validHoneypotToken(v string) bool {
	if len(v) < hpMinToken || len(v) > hpMaxToken {
		return false
	}
	for i := 0; i < len(v); i++ {
		if v[i] <= ' ' || v[i] > '~' {
			return false
		}
	}
	return true
}

// useHoneypot turns the trap on (a valid token) or leaves it off.
func (s *server) useHoneypot(token string) {
	if token == "" {
		s.hp = nil
		return
	}
	if !validHoneypotToken(token) {
		log.Printf("HONEYPOT_TOKEN is not %d to %d printable characters without blanks: no honeypot", hpMinToken, hpMaxToken)
		s.hp = nil
		return
	}
	s.hp = &honeypot{token: sha256.Sum256([]byte(token)), now: s.now, m: map[string]*hpEntry{}, done: make(chan struct{})}
}

func hasAnyPrefix(p string, l ...string) bool {
	for _, x := range l {
		if strings.HasPrefix(p, x) {
			return true
		}
	}
	return false
}

func hasAnySuffix(p string, l ...string) bool {
	for _, x := range l {
		if strings.HasSuffix(p, x) {
			return true
		}
	}
	return false
}

// hpKind is the kind of trap path of a request path (lower-cased here, no
// query), -1 for any other path. The order of the checks is fixed; the first
// match wins. A real route of the site must never match (TestTrapRulesMissEveryRoute).
func hpKind(path string) int {
	p := strings.ToLower(path)
	switch {
	case strings.HasSuffix(p, ".env") || strings.HasPrefix(p, "/.env"):
		return 0
	case p == "/.git" || p == "/.ds_store" || hasAnyPrefix(p, "/.git/", "/.svn/", "/.hg/"):
		return 1
	case p == "/config.json" || p == "/config.yml" || p == "/config.yaml" || p == "/docker-compose.yml" || p == "/credentials" ||
		hasAnyPrefix(p, "/.aws/", "/.ssh/", "/.docker/", "/.vscode/", "/.idea/"):
		return 2
	case p == "/xmlrpc.php" || hasAnyPrefix(p, "/wp-", "/wordpress"):
		return 3
	case hasAnySuffix(p, ".php", ".phtml", ".asp", ".aspx", ".jsp", ".cgi"):
		return 4
	case hasAnyPrefix(p, "/phpmyadmin", "/pma", "/myadmin", "/adminer", "/administrator", "/manager/html", "/jenkins", "/console", "/solr"):
		return 5
	case hasAnySuffix(p, ".sql", ".bak", ".old", ".swp", ".zip", ".tar", ".tgz"):
		return 6
	case hasAnyPrefix(p, "/cgi-bin/", "/boaform/", "/hnap1", "/actuator", "/server-status", "/owa/", "/autodiscover/", "/remote/login", "/global-protect/", "/vendor/phpunit/"):
		return 7
	}
	return -1
}

// hpKey is the member of the index and the part after "hk:": the address of an
// IPv4 visitor, the /64 prefix of an IPv6 one (a scanner owns a whole /64).
func hpKey(a netip.Addr) string {
	if a.Is4() {
		return a.String()
	}
	return netip.PrefixFrom(a, 64).Masked().String()
}

// trap records a hit on a trap path (GET, HEAD or POST) from a public
// address and answers the bait when there is one (it returns true then);
// otherwise the caller answers as for any unknown path.
func (s *server) trap(w http.ResponseWriter, r *http.Request) bool {
	if s.hp == nil {
		return false
	}
	kind := hpKind(r.URL.Path)
	if kind < 0 || (r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodPost) {
		return false
	}
	lp := strings.ToLower(r.URL.Path)
	login := lp == "/wp-login.php" && r.Method == http.MethodPost
	if login {
		kind = hpLogin
	}
	if a, ok := clientAddr(r, s.realIP); ok && s.public(a) {
		s.hp.hit(hpKey(a), kind)
	}
	if serveBait(w, r, kind, lp, login) {
		return true
	}
	if strings.HasSuffix(lp, "/") && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
		// Not the cacheable 301 of serveMoved: a shared cache would hide the repeat probes.
		w.Header().Set("Cache-Control", "no-store")
		plain(w, http.StatusNotFound, "not found\n")
		return true
	}
	return false
}

func (h *honeypot) hit(key string, path int) {
	now := h.now().UTC()
	t, day := now.Unix(), now.Format("20060102")
	h.mu.Lock()
	defer h.mu.Unlock()
	e := h.m[key]
	if e == nil {
		if len(h.m) >= hpMaxAddrs {
			h.dropped++
			return
		}
		e = &hpEntry{first: t}
		h.m[key] = e
	}
	if n := len(e.days); n > 0 && e.days[n-1].day == day {
		e.days[n-1].n++
	} else {
		e.days = append(e.days, hpDay{day, 1})
	}
	e.pday[path] = day
	e.last = t
}

// swap takes the counts out and starts a new map.
func (h *honeypot) swap() (map[string]*hpEntry, uint64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	m, d := h.m, h.dropped
	h.m, h.dropped = map[string]*hpEntry{}, 0
	return m, d
}

// flush writes the counts to Redis and forgets them. Redis down or an error
// reply: the batch is dropped and counted (one log line per kind, via note).
// A count (a number only) is logged when something was dropped.
func (h *honeypot) flush(c *redisClient) {
	m, dropped := h.swap()
	if len(m) > 0 {
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		stale := hpStaleFields(h.now())
		card, ok := 0, true
		for len(keys) > 0 && ok {
			n := min(len(keys), hpChunk)
			card, ok = h.writeChunk(c, m, keys[:n], stale)
			if ok {
				keys = keys[n:]
			}
		}
		if ok {
			ok = h.trim(c, card)
		}
		if !ok {
			dropped += uint64(len(keys))
		}
	}
	if dropped > 0 {
		log.Printf("honeypot: dropped %d", dropped)
	}
}

// hpCutoff is the start (00:00 UTC) of the oldest day that counts.
func hpCutoff(now time.Time) time.Time {
	n := now.UTC()
	return time.Date(n.Year(), n.Month(), n.Day()-(hpWindowDays-1), 0, 0, 0, 0, time.UTC)
}

// hpStaleFields are the day fields of 31 to 60 days ago. The key expires 30
// days after its last write, so two writes of a live key are at most 30 days
// apart: every day field leaves the window of 30 days and is, at some write,
// between 31 and 60 days old, and that write removes it. The endpoint counts
// only the last 30 days whatever is stored, so nothing is wrong in between.
func hpStaleFields(now time.Time) []string {
	f := make([]string, 0, 30)
	for age := hpWindowDays + 1; age <= 2*hpWindowDays; age++ {
		f = append(f, "d"+now.UTC().AddDate(0, 0, -age).Format("20060102"))
	}
	return f
}

// writeChunk writes the entries of keys and returns the size of the index.
func (h *honeypot) writeChunk(c *redisClient, m map[string]*hpEntry, keys []string, stale []string) (int, bool) {
	var cmds [][]string
	for _, k := range keys {
		e, key := m[k], "hk:"+k
		for _, d := range e.days {
			cmds = append(cmds, []string{"HINCRBY", key, "d" + d.day, strconv.FormatUint(uint64(d.n), 10)})
		}
		cmds = append(cmds, []string{"HSETNX", key, "first", strconv.FormatInt(e.first, 10)})
		set := []string{"HSET", key}
		for p, day := range e.pday {
			if day != "" {
				set = append(set, "p"+strconv.Itoa(p), day)
			}
		}
		cmds = append(cmds, set, append([]string{"HDEL", key}, stale...),
			// GT: the score (last seen) only moves forward, whichever instance writes.
			[]string{"ZADD", hpIndex, "GT", strconv.FormatInt(e.last, 10), k},
			[]string{"EXPIRE", key, strconv.Itoa(hpTTL)})
	}
	// Members whose hash has expired (no hit in the window) leave the index.
	cmds = append(cmds, []string{"EXPIRE", hpIndex, strconv.Itoa(hpIdxTTL)},
		[]string{"ZREMRANGEBYSCORE", hpIndex, "-inf", strconv.FormatInt(hpCutoff(h.now()).Unix()-1, 10)}, []string{"ZCARD", hpIndex})
	res, err := c.pipeline(hpFlushWait, redisMaxValue, cmds)
	if err != nil {
		return 0, false
	}
	card, err := strconv.Atoi(res[len(res)-1].text)
	return card, err == nil
}

// trim removes the oldest addresses (and their keys) beyond hpIndexCap. ZPOPMIN
// takes them out of the index in one atomic step, so two instances never
// remove the same member; a key rewritten between the pop and the DEL (only an
// address among the oldest of a full index) can lose that one entry.
func (h *honeypot) trim(c *redisClient, card int) bool {
	for rounds := 0; card > hpIndexCap && rounds < 50; rounds++ {
		n := min(card-hpIndexCap, hpChunk)
		res, err := c.pipeline(hpFlushWait, redisMaxValue, [][]string{{"ZPOPMIN", hpIndex, strconv.Itoa(n)}})
		if err != nil || len(res) != 1 || res[0].kind != '*' || len(res[0].arr) == 0 {
			return err == nil
		}
		del := []string{"DEL"}
		for i := 0; i < len(res[0].arr); i += 2 { // member, score
			del = append(del, "hk:"+res[0].arr[i].text)
		}
		if _, err := c.pipeline(hpFlushWait, redisMaxValue, [][]string{del}); err != nil {
			return false
		}
		card -= len(del) - 1
	}
	return true
}

// run flushes every minute until ctx ends, then once more, then closes done.
func (h *honeypot) run(ctx context.Context, c *redisClient) {
	defer close(h.done)
	t := time.NewTicker(hpFlushEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			h.flush(c)
			return
		case <-t.C:
			h.flush(c)
		}
	}
}

// authorized checks "Authorization: Bearer <token>" in constant time.
func (h *honeypot) authorized(r *http.Request) bool { return bearer(r, &h.token) }

// bearer checks "Authorization: Bearer <token>" against the hash of the token,
// in constant time (the honeypot and the location reports).
func bearer(r *http.Request, want *[sha256.Size]byte) bool {
	v := r.Header.Get("Authorization")
	if len(v) < 8 || !strings.EqualFold(v[:7], "Bearer ") {
		return false
	}
	got := sha256.Sum256([]byte(v[7:]))
	return subtle.ConstantTimeCompare(got[:], want[:]) == 1
}

type hpCount struct {
	IP        string   `json:"ip"`
	Hits      int64    `json:"hits"`
	FirstSeen string   `json:"firstSeen"`
	LastSeen  string   `json:"lastSeen"`
	Paths     []string `json:"paths"`
}

// serveHoneypot answers the collector. It returns false (the caller then
// answers as for any unknown path) unless the trap is on and the token is right.
func (s *server) serveHoneypot(w http.ResponseWriter, r *http.Request) bool {
	if s.hp == nil || s.redis == nil || (r.Method != http.MethodGet && r.Method != http.MethodHead) || !s.hp.authorized(r) {
		return false
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	rows, err := s.hp.collect(s.redis)
	if err != nil {
		writeBody(w, r, http.StatusServiceUnavailable, "application/json", []byte("{}\n"))
		return true
	}
	body, _ := json.Marshal(struct {
		Since  string    `json:"since"`
		Counts []hpCount `json:"counts"`
	}{hpCutoff(s.now()).Format(time.RFC3339), rows})
	writeBody(w, r, http.StatusOK, "application/json", append(body, '\n'))
	return true
}

// collect reads the index newest first (at most hpIndexCap addresses), then
// each hash in pipelined chunks. Only the last hpWindowDays days count; an
// address with no hit in the window is left out.
func (h *honeypot) collect(c *redisClient) ([]hpCount, error) {
	res, err := c.pipeline(hpFlushWait, redisMaxValue, [][]string{{"ZREVRANGE", hpIndex, "0", strconv.Itoa(hpIndexCap - 1), "WITHSCORES"}})
	if err != nil {
		return nil, err
	}
	if len(res) != 1 || res[0].kind != '*' || len(res[0].arr)%2 != 0 {
		return nil, errRedisReply
	}
	type member struct {
		key  string
		last int64
	}
	var ms []member
	for i := 0; i+1 < len(res[0].arr); i += 2 {
		f, err := strconv.ParseFloat(res[0].arr[i+1].text, 64)
		if err != nil {
			continue
		}
		ms = append(ms, member{res[0].arr[i].text, int64(f)})
	}
	cutoff := h.now().UTC().AddDate(0, 0, -(hpWindowDays - 1)).Format("20060102")
	out := []hpCount{}
	for len(ms) > 0 {
		n := min(len(ms), hpChunk)
		cmds := make([][]string, n)
		for i, m := range ms[:n] {
			cmds[i] = []string{"HGETALL", "hk:" + m.key}
		}
		rs, err := c.pipeline(hpFlushWait, redisMaxValue, cmds)
		if err != nil {
			return nil, err
		}
		for i, v := range rs {
			if e, ok := parseHP(ms[i].key, ms[i].last, v, cutoff); ok {
				out = append(out, e)
			}
		}
		ms = ms[n:]
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].LastSeen != out[j].LastSeen {
			return out[i].LastSeen > out[j].LastSeen
		}
		return out[i].IP < out[j].IP
	})
	return out, nil
}

// hpMember checks the index member: an IPv4 address or an IPv6 /64, canonical.
func hpMember(k string) bool {
	if p, err := netip.ParsePrefix(k); err == nil {
		return p.Addr().Is6() && p.Bits() == 64 && p == p.Masked() && p.String() == k
	}
	a, err := netip.ParseAddr(k)
	return err == nil && a.Is4() && a.String() == k
}

// parseHP reads one HGETALL answer; anything malformed is skipped.
func parseHP(key string, last int64, v rvalue, cutoff string) (hpCount, bool) {
	if !hpMember(key) || v.kind != '*' || len(v.arr)%2 != 0 {
		return hpCount{}, false
	}
	var hits int64
	var first int64
	var paths []string
	pd := map[string]string{}
	for i := 0; i+1 < len(v.arr); i += 2 {
		f, val := v.arr[i].text, v.arr[i+1].text
		switch {
		case f == "first":
			first, _ = strconv.ParseInt(val, 10, 64)
		case len(f) == 9 && f[0] == 'd' && f[1:] >= cutoff:
			n, err := strconv.ParseInt(val, 10, 64)
			if err == nil && n > 0 {
				hits += n
			}
		case len(f) > 1 && f[0] == 'p' && val >= cutoff:
			pd[f] = val
		}
	}
	if hits < 1 {
		return hpCount{}, false
	}
	for i, p := range hpKinds {
		if _, ok := pd["p"+strconv.Itoa(i)]; ok {
			paths = append(paths, p)
		}
	}
	if paths == nil {
		paths = []string{}
	}
	return hpCount{IP: key, Hits: hits, FirstSeen: time.Unix(first, 0).UTC().Format(time.RFC3339), LastSeen: time.Unix(last, 0).UTC().Format(time.RFC3339), Paths: paths}, true
}
