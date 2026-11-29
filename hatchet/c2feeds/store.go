package c2feeds

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

// StoreStats counts what one store changed.
type StoreStats struct {
	Inserted, Updated, Deleted, Stored int
}

// store merges the rows into public.c2_feed_servers in one transaction and deletes the rows not
// seen for pruneAfter. A new row has first = last = the row's seen time; a known one never moves
// last_seen_at back, never moves first_seen_at forward, and takes a known family only from a row
// that is at least as new. Rows of a source that was not read are not touched.
func store(ctx context.Context, conn *pgx.Conn, rows []Row, now time.Time) (StoreStats, error) {
	var stats StoreStats
	now = now.UTC().Truncate(time.Microsecond)
	tx, err := conn.Begin(ctx)
	if err != nil {
		return stats, err
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(ctx, `CREATE TEMP TABLE c2_incoming (ip text NOT NULL, source text NOT NULL, family text NOT NULL, seen timestamptz NOT NULL) ON COMMIT DROP`); err != nil {
		return stats, err
	}
	data := make([][]any, 0, len(rows))
	for _, r := range rows {
		data = append(data, []any{r.Addr.String(), r.Source, r.Family, r.Seen.UTC().Truncate(time.Microsecond)})
	}
	if _, err := tx.CopyFrom(ctx, pgx.Identifier{"c2_incoming"}, []string{"ip", "source", "family", "seen"}, pgx.CopyFromRows(data)); err != nil {
		return stats, err
	}
	res, err := tx.Query(ctx, `INSERT INTO public.c2_feed_servers AS t (ip, source, family, first_seen_at, last_seen_at)
		SELECT s.ip::inet, s.source, s.family, s.seen, s.seen FROM c2_incoming s
		ON CONFLICT (ip, source) DO UPDATE SET
			last_seen_at = GREATEST(t.last_seen_at, EXCLUDED.last_seen_at),
			first_seen_at = LEAST(t.first_seen_at, EXCLUDED.first_seen_at),
			family = CASE WHEN EXCLUDED.family <> '' AND EXCLUDED.last_seen_at >= t.last_seen_at THEN EXCLUDED.family ELSE t.family END
		WHERE t.last_seen_at < EXCLUDED.last_seen_at OR t.first_seen_at > EXCLUDED.first_seen_at
			OR (EXCLUDED.family <> '' AND EXCLUDED.last_seen_at >= t.last_seen_at AND t.family <> EXCLUDED.family)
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
	tag, err := tx.Exec(ctx, `DELETE FROM public.c2_feed_servers WHERE last_seen_at < $1`, now.Add(-pruneAfter))
	if err != nil {
		return stats, err
	}
	stats.Deleted = int(tag.RowsAffected())
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM public.c2_feed_servers`).Scan(&stats.Stored); err != nil {
		return stats, err
	}
	return stats, tx.Commit(ctx)
}
