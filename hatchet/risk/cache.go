package risk

import (
	"context"
	"strconv"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

// The worker is one long-running process but every run builds a new Pipeline, so the derived
// results of the two big Postgres reads live here, in the process. Only derived results are
// kept (never the rows, so no PTR name stays in memory between runs). A deploy restarts the
// process and starts with an empty cache. A failed or partial read is never stored.
var (
	cacheMu   sync.Mutex
	netsCache struct {
		key  string
		data *netData
	}
	connCache struct {
		key string
		res connResult
		bad int
	}
)

// cacheKey joins the data version with the UTC day of the run, so a row that leaves its window
// (7 days of seen_at, connWindow of sampled_at) is noticed within a day.
func cacheKey(version string, now time.Time) string {
	return version + "|" + now.UTC().Format("2006-01-02")
}

// dataVersion runs a one-value version query; ok is false when it fails.
func dataVersion(ctx context.Context, conn *pgx.Conn, query string) (string, bool) {
	var v string
	if err := conn.QueryRow(ctx, query).Scan(&v); err != nil {
		return "", false
	}
	return v, true
}

// readNetworksCached is readNetworks, skipped while public.asn has no newer seen_at (same UTC
// day). The cached netData is only read by Collect (it ranges over Prefixes and copies
// Categories through topCategories), so it is handed out without a copy. If the version
// cannot be read, the read is made as without a cache. The ISP set is read every run (about
// 12,600 integers) and is part of the key, so a change of it reads the networks again.
func readNetworksCached(ctx context.Context, conn *pgx.Conn, now time.Time) (data *netData, cached bool, err error) {
	isp := readISPSet(ctx, conn)
	ver, ok := dataVersion(ctx, conn, `SELECT coalesce(max(seen_at)::text, '') FROM public.asn`)
	if !ok {
		data, err = readNetworks(ctx, conn, isp)
		return data, false, err
	}
	key := cacheKey(ver+"|isp:"+isp.key(), now)
	cacheMu.Lock()
	if netsCache.data != nil && netsCache.key == key {
		d := netsCache.data
		cacheMu.Unlock()
		return d, true, nil
	}
	cacheMu.Unlock()
	data, err = readNetworks(ctx, conn, isp)
	if err != nil || data == nil {
		return data, false, err
	}
	cacheMu.Lock()
	netsCache.key, netsCache.data = key, data
	cacheMu.Unlock()
	return data, false, nil
}

// cloneConn copies what Collect may change: the kinds map (the output keeps it and adds the
// whois mobile /24s to it). The rows slice is only read (appended element by element).
func cloneConn(r connResult) connResult {
	k := make(map[string]int, len(r.kinds))
	for a, n := range r.kinds {
		k[a] = n
	}
	r.kinds = k
	return r
}

// connEvery is how often the customer names are read again. sample-names adds rows every 30 minutes,
// so a change check would read the table every hour; the connection type is information only
// (never in the score), so a new /24 may wait up to this long for it (owner, 2026-12-06: 4 a day).
const connEvery = 6 * time.Hour

// connSlot is the key of the connection cache: the UTC day and the connEvery slot of the run.
func connSlot(now time.Time) string {
	now = now.UTC()
	return now.Format("2006-01-02") + "/" + strconv.Itoa(now.Hour()/int(connEvery/time.Hour))
}

// readConnectionCached is readConnection, done at most once per connEvery slot (00, 06, 12 and 18
// UTC); the other runs of the slot reuse the result. A missing table gives ok=false as before and
// is never cached.
func readConnectionCached(ctx context.Context, conn *pgx.Conn, now time.Time) (res connResult, bad int, ok, cached bool, err error) {
	var table *string
	if err := conn.QueryRow(ctx, `SELECT to_regclass('public.customer_name_networks')::text`).Scan(&table); err != nil {
		return res, 0, false, false, err
	}
	if table == nil {
		return res, 0, false, false, nil
	}
	key := connSlot(now)
	cacheMu.Lock()
	if connCache.key == key {
		res, bad = cloneConn(connCache.res), connCache.bad
		cacheMu.Unlock()
		return res, bad, true, true, nil
	}
	cacheMu.Unlock()
	res, bad, ok, err = readConnection(ctx, conn, now)
	if err != nil || !ok {
		return res, bad, ok, false, err
	}
	cacheMu.Lock()
	connCache.key, connCache.res, connCache.bad = key, cloneConn(res), bad
	cacheMu.Unlock()
	return res, bad, true, false, nil
}

// resetCaches empties both caches (tests).
func resetCaches() {
	cacheMu.Lock()
	netsCache.key, netsCache.data = "", nil
	connCache.key, connCache.res, connCache.bad = "", connResult{}, 0
	cacheMu.Unlock()
}
