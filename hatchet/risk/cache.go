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
// process and starts with an empty cache. A failed or partial read is never stored (the
// connection result of an earlier slot stays).
var (
	cacheMu   sync.Mutex
	netsCache struct {
		key  string
		data *netData
	}
	connCache struct {
		key       string
		res       connResult
		bad       int
		readUntil int64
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
// cannot be read, the read is made as without a cache. The ISP and Content sets are read every
// run (about 12,600 integers and a few thousand) and the user estimates come from the caller;
// both are part of the key, so a change of either reads the networks again.
func readNetworksCached(ctx context.Context, conn *pgx.Conn, now time.Time, users usersSet) (data *netData, cached bool, err error) {
	isp := readISPSet(ctx, conn)
	ver, ok := dataVersion(ctx, conn, `SELECT coalesce(max(seen_at)::text, '') FROM public.asn`)
	if !ok {
		data, err = readNetworks(ctx, conn, isp, users)
		return data, false, err
	}
	key := cacheKey(ver+"|isp:"+isp.key()+"|users:"+users.key(), now)
	cacheMu.Lock()
	if netsCache.data != nil && netsCache.key == key {
		d := netsCache.data
		cacheMu.Unlock()
		return d, true, nil
	}
	cacheMu.Unlock()
	data, err = readNetworks(ctx, conn, isp, users)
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

// connReadBudget is how long one run may read the customer names. A database that is slow without
// failing must not use up the time limit of collect: the read then ends like a failed one, and the
// next run goes on from there. A variable so a test can use a short one.
var connReadBudget = 6 * time.Minute

// connOutcome is what readConnectionCached gives.
type connOutcome struct {
	res       connResult
	bad       int
	ok        bool      // false: the table is missing, has no recent row or could not be used; the flag is skipped
	cached    bool      // the result of this slot, kept in the process
	stale     bool      // not current: the read failed and the last good result stands in
	read      int       // rows read from Postgres in this call
	readUntil time.Time // the newest sampled_at read so far (zero: not known)
}

// readConnectionCached gives the connection kinds: from the saved file brought up to date with the
// rows sampled since (connfile.go), done at most once per connEvery slot (00, 06, 12 and 18 UTC);
// the other runs of the slot reuse the result. A failed read of Postgres, or one that takes longer
// than connReadBudget, is never an error: the
// pages read so far are saved, and then a state that has been read to the end of the table gives
// its result as stale (the slot is not marked done, so the next run tries again), else the result
// of an earlier slot in this process stands in (stale), else ok is false. Only a cancelled ctx is an
// error (after the progress is saved). A missing table gives ok=false and is never cached.
func readConnectionCached(ctx context.Context, src connSource, path string, now time.Time, log func(format string, args ...any)) (connOutcome, error) {
	if log == nil {
		log = func(string, ...any) {}
	}
	key := connSlot(now)
	cacheMu.Lock()
	if connCache.key == key {
		out := connOutcome{res: cloneConn(connCache.res), bad: connCache.bad, ok: true, cached: true, readUntil: microTime(connCache.readUntil)}
		cacheMu.Unlock()
		return out, nil
	}
	cacheMu.Unlock()

	readCtx, cancel := context.WithTimeout(ctx, connReadBudget)
	defer cancel()
	exists, err := src.exists(readCtx)
	if err != nil {
		if ctx.Err() != nil {
			return connOutcome{}, ctx.Err()
		}
		log("collect: connection: the customer names could not be read (%s)", dbCode(err))
		return connFallback(loadConnState(path, func(string, ...any) {}), 0, log), nil
	}
	if !exists {
		return connOutcome{}, nil
	}
	st := loadConnState(path, log)
	cutoff := now.Add(-connWindow).UnixMicro()
	rd := &connReader{dom: &st.dom}
	readErr := src.since(readCtx, microTime(st.startOf(cutoff)), rd.add)
	st.merge(rd.read, rd.newest, cutoff, now.UnixMicro())
	if readErr == nil {
		st.complete = true
	}
	// Whatever pages were read are progress (the pages come in order of sampled_at), also when the
	// read failed. Nothing read and nothing wrong: nothing new to save.
	if readErr == nil || rd.rows > 0 {
		if err := writeConnFile(path, st, now); err != nil {
			log("collect: connection: could not save %s", connFileName)
		}
	}
	if readErr != nil {
		if ctx.Err() != nil {
			return connOutcome{}, ctx.Err()
		}
		log("collect: connection: the read of the customer names failed after %d rows (%s)", rd.rows, dbCode(readErr))
		return connFallback(st, rd.rows, log), nil
	}
	if len(st.entries) == 0 {
		return connOutcome{read: rd.rows}, nil
	}
	res, bad := connResultOf(st.entries, len(st.dom.names))
	cacheMu.Lock()
	connCache.key, connCache.res, connCache.bad, connCache.readUntil = key, cloneConn(res), bad, st.readUntil
	cacheMu.Unlock()
	return connOutcome{res: res, bad: bad, ok: true, read: rd.rows, readUntil: microTime(st.readUntil)}, nil
}

// connFallback is the result of a failed read, never stored under the slot: the saved state when it
// has been read to the end of the table (nothing in it: the flag is skipped), else the result of an
// earlier slot kept in this process, else none.
func connFallback(st *connState, read int, log func(format string, args ...any)) connOutcome {
	if st.complete {
		if len(st.entries) == 0 {
			return connOutcome{read: read}
		}
		res, bad := connResultOf(st.entries, len(st.dom.names))
		log("collect: connection: using the saved file, which has been read to the end of the table before")
		return connOutcome{res: res, bad: bad, ok: true, stale: true, read: read, readUntil: microTime(st.readUntil)}
	}
	cacheMu.Lock()
	defer cacheMu.Unlock()
	if connCache.key == "" {
		return connOutcome{read: read}
	}
	log("collect: connection: using the result of an earlier read")
	return connOutcome{res: cloneConn(connCache.res), bad: connCache.bad, ok: true, stale: true, read: read, readUntil: microTime(connCache.readUntil)}
}

// microTime is a Unix microsecond count as a time; 0 gives the zero time.
func microTime(us int64) time.Time {
	if us == 0 {
		return time.Time{}
	}
	return time.UnixMicro(us).UTC()
}

// resetCaches empties both caches (tests).
func resetCaches() {
	cacheMu.Lock()
	netsCache.key, netsCache.data = "", nil
	connCache.key, connCache.res, connCache.bad, connCache.readUntil = "", connResult{}, 0, 0
	cacheMu.Unlock()
}
