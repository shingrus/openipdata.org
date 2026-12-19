package proxies

import (
	"context"
	"net/netip"
	"time"

	"github.com/jackc/pgx/v5"
)

// StoreStats counts what one store changed.
type StoreStats struct {
	Inserted, Updated, Deleted, Stored int
}

// store merges the addresses into public.open_proxy_ips in one transaction (a new address: first
// = last = its seen time; a known one: last_seen_at = its seen time, never earlier than the row
// has, and lists as in this run) and deletes the rows not seen for pruneAfter before now.
func store(ctx context.Context, conn *pgx.Conn, addrs map[netip.Addr]*seenAddr, now time.Time) (StoreStats, error) {
	var stats StoreStats
	now = now.UTC().Truncate(time.Microsecond)
	tx, err := conn.Begin(ctx)
	if err != nil {
		return stats, err
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(ctx, `CREATE TEMP TABLE proxy_incoming (ip text NOT NULL, lists smallint NOT NULL, seen timestamptz NOT NULL) ON COMMIT DROP`); err != nil {
		return stats, err
	}
	rows := make([][]any, 0, len(addrs))
	for a, e := range addrs {
		rows = append(rows, []any{a.String(), int16(min(e.lists, maxLists)), e.seen.UTC().Truncate(time.Microsecond)})
	}
	if _, err := tx.CopyFrom(ctx, pgx.Identifier{"proxy_incoming"}, []string{"ip", "lists", "seen"}, pgx.CopyFromRows(rows)); err != nil {
		return stats, err
	}
	res, err := tx.Query(ctx, `INSERT INTO public.open_proxy_ips AS t (ip, lists, first_seen_at, last_seen_at)
		SELECT s.ip::inet, s.lists, s.seen, s.seen FROM proxy_incoming s
		ON CONFLICT (ip) DO UPDATE SET lists = EXCLUDED.lists, last_seen_at = GREATEST(t.last_seen_at, EXCLUDED.last_seen_at)
		WHERE t.last_seen_at < EXCLUDED.last_seen_at OR t.lists IS DISTINCT FROM EXCLUDED.lists
		RETURNING (xmax = 0)`)
	if err != nil {
		return stats, err
	}
	for res.Next() {
		var inserted bool
		if err := res.Scan(&inserted); err != nil {
			res.Close()
			return stats, err
		}
		if inserted {
			stats.Inserted++
		} else {
			stats.Updated++
		}
	}
	res.Close()
	if err := res.Err(); err != nil {
		return stats, err
	}
	tag, err := tx.Exec(ctx, `DELETE FROM public.open_proxy_ips WHERE last_seen_at < $1`, now.Add(-pruneAfter))
	if err != nil {
		return stats, err
	}
	stats.Deleted = int(tag.RowsAffected())
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM public.open_proxy_ips`).Scan(&stats.Stored); err != nil {
		return stats, err
	}
	return stats, tx.Commit(ctx)
}
