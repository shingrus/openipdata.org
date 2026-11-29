package ipsum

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

// store merges the addresses into public.attacker_ips in one transaction with seen (the run time,
// or the time of the saved copy's last good fetch) as seen time (a new address: first = last = now; a known one: last_seen_at = now and lists as in
// the file) and deletes the rows not seen for pruneAfter before now.
func store(ctx context.Context, conn *pgx.Conn, addrs map[netip.Addr]int, seen, now time.Time) (StoreStats, error) {
	var stats StoreStats
	seen, now = seen.UTC().Truncate(time.Microsecond), now.UTC().Truncate(time.Microsecond)
	tx, err := conn.Begin(ctx)
	if err != nil {
		return stats, err
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(ctx, `CREATE TEMP TABLE attacker_incoming (ip text NOT NULL, lists smallint NOT NULL) ON COMMIT DROP`); err != nil {
		return stats, err
	}
	rows := make([][]any, 0, len(addrs))
	for a, n := range addrs {
		rows = append(rows, []any{a.String(), int16(n)})
	}
	if _, err := tx.CopyFrom(ctx, pgx.Identifier{"attacker_incoming"}, []string{"ip", "lists"}, pgx.CopyFromRows(rows)); err != nil {
		return stats, err
	}
	res, err := tx.Query(ctx, `INSERT INTO public.attacker_ips AS t (ip, lists, first_seen_at, last_seen_at)
		SELECT s.ip::inet, s.lists, $1::timestamptz, $1::timestamptz FROM attacker_incoming s
		ON CONFLICT (ip) DO UPDATE SET lists = EXCLUDED.lists, last_seen_at = GREATEST(t.last_seen_at, EXCLUDED.last_seen_at)
		WHERE t.last_seen_at < EXCLUDED.last_seen_at OR t.lists IS DISTINCT FROM EXCLUDED.lists
		RETURNING (xmax = 0)`, seen)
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
	tag, err := tx.Exec(ctx, `DELETE FROM public.attacker_ips WHERE last_seen_at < $1`, now.Add(-pruneAfter))
	if err != nil {
		return stats, err
	}
	stats.Deleted = int(tag.RowsAffected())
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM public.attacker_ips`).Scan(&stats.Stored); err != nil {
		return stats, err
	}
	return stats, tx.Commit(ctx)
}
