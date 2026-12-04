package forumspam

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// StoreStats counts what one store changed.
type StoreStats struct {
	Previous, Inserted, Updated, Deleted, Stored int
}

// store replaces public.forum_spam_ips with rows in one transaction. The file is the whole
// 30-day list: an address that is in it is inserted or updated (reports and last_seen_at; the
// older first_seen_at is kept, a new address starts with its last report time), every other row
// is deleted. A list below minKeep of the old rows is refused unless force.
func store(ctx context.Context, conn *pgx.Conn, rows []Row, force bool) (StoreStats, error) {
	var stats StoreStats
	tx, err := conn.Begin(ctx)
	if err != nil {
		return stats, err
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(ctx, `LOCK TABLE public.forum_spam_ips IN EXCLUSIVE MODE`); err != nil {
		return stats, err
	}
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM public.forum_spam_ips`).Scan(&stats.Previous); err != nil {
		return stats, err
	}
	if !force && stats.Previous > 0 && float64(len(rows)) < float64(stats.Previous)*minKeep {
		return stats, fmt.Errorf("%w (%d new, %d stored)", ErrShrink, len(rows), stats.Previous)
	}
	if _, err := tx.Exec(ctx, `CREATE TEMP TABLE forum_spam_incoming (ip text NOT NULL, reports integer NOT NULL, last_seen_at timestamptz NOT NULL) ON COMMIT DROP`); err != nil {
		return stats, err
	}
	copyRows := make([][]any, len(rows))
	for i, r := range rows {
		copyRows[i] = []any{r.Addr.String(), int32(r.Reports), r.LastSeen.UTC().Truncate(time.Microsecond)}
	}
	if _, err := tx.CopyFrom(ctx, pgx.Identifier{"forum_spam_incoming"}, []string{"ip", "reports", "last_seen_at"}, pgx.CopyFromRows(copyRows)); err != nil {
		return stats, fmt.Errorf("copy rows: %w", err)
	}
	res, err := tx.Query(ctx, `INSERT INTO public.forum_spam_ips AS t (ip, reports, first_seen_at, last_seen_at)
		SELECT s.ip::inet, s.reports, s.last_seen_at, s.last_seen_at FROM forum_spam_incoming s
		ON CONFLICT (ip) DO UPDATE SET reports = EXCLUDED.reports, last_seen_at = EXCLUDED.last_seen_at,
			first_seen_at = LEAST(t.first_seen_at, EXCLUDED.last_seen_at)
		WHERE t.reports IS DISTINCT FROM EXCLUDED.reports OR t.last_seen_at IS DISTINCT FROM EXCLUDED.last_seen_at
			OR t.first_seen_at > EXCLUDED.last_seen_at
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
	tag, err := tx.Exec(ctx, `DELETE FROM public.forum_spam_ips t WHERE NOT EXISTS (SELECT 1 FROM forum_spam_incoming s WHERE s.ip::inet = t.ip)`)
	if err != nil {
		return stats, err
	}
	stats.Deleted = int(tag.RowsAffected())
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM public.forum_spam_ips`).Scan(&stats.Stored); err != nil {
		return stats, err
	}
	return stats, tx.Commit(ctx)
}
