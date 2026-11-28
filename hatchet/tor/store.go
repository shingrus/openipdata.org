package tor

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

// StoreStats counts what one store changed.
type StoreStats struct {
	Inserted, Updated, Pruned, Stored int
}

// upsertSQL merges the incoming list (time $1). GREATEST ignores NULL, so a non-exit keeps the
// old exit time; a row is touched only when a time moves, so the same list twice changes nothing.
const upsertSQL = `INSERT INTO public.tor_relays AS t (ip, first_seen_at, last_seen_at, exit_seen_at)
	SELECT s.ip::inet, $1::timestamptz, $1::timestamptz, CASE WHEN s.is_exit THEN $1::timestamptz END FROM tor_incoming s
	ON CONFLICT (ip) DO UPDATE SET
		last_seen_at = GREATEST(t.last_seen_at, EXCLUDED.last_seen_at),
		exit_seen_at = GREATEST(t.exit_seen_at, EXCLUDED.exit_seen_at)
	WHERE t.last_seen_at < EXCLUDED.last_seen_at
		OR t.exit_seen_at IS DISTINCT FROM GREATEST(t.exit_seen_at, EXCLUDED.exit_seen_at)
	RETURNING (xmax = 0)`

// store merges the list into public.tor_relays in one transaction, with the list time (not
// now()) as the seen time, and deletes the rows not seen for pruneAfter before that time.
func store(ctx context.Context, conn *pgx.Conn, list *List) (StoreStats, error) {
	var stats StoreStats
	tx, err := conn.Begin(ctx)
	if err != nil {
		return stats, err
	}
	defer tx.Rollback(context.Background())

	if _, err := tx.Exec(ctx, `CREATE TEMP TABLE tor_incoming (ip text NOT NULL, is_exit boolean NOT NULL) ON COMMIT DROP`); err != nil {
		return stats, err
	}
	rows := make([][]any, 0, len(list.Addrs))
	for addr, exit := range list.Addrs {
		rows = append(rows, []any{addr.String(), exit})
	}
	if _, err := tx.CopyFrom(ctx, pgx.Identifier{"tor_incoming"}, []string{"ip", "is_exit"}, pgx.CopyFromRows(rows)); err != nil {
		return stats, err
	}

	res, err := tx.Query(ctx, upsertSQL, list.Published)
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

	tag, err := tx.Exec(ctx, `DELETE FROM public.tor_relays WHERE last_seen_at < $1`, list.Published.Add(-pruneAfter).Truncate(time.Microsecond))
	if err != nil {
		return stats, err
	}
	stats.Pruned = int(tag.RowsAffected())
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM public.tor_relays`).Scan(&stats.Stored); err != nil {
		return stats, err
	}
	return stats, tx.Commit(ctx)
}
