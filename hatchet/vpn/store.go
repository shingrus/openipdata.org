package vpn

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

// store merges the rows into public.vpn_addresses in one transaction with the run time as the
// seen time, and deletes the rows not seen for pruneAfter. Rows of a source that was not read
// are not in the list and so are not touched (except by the 90-day delete).
func store(ctx context.Context, conn *pgx.Conn, rows []prefixKey, now time.Time) (StoreStats, error) {
	var stats StoreStats
	now = now.UTC().Truncate(time.Microsecond)
	tx, err := conn.Begin(ctx)
	if err != nil {
		return stats, err
	}
	defer tx.Rollback(context.Background())

	if _, err := tx.Exec(ctx, `CREATE TEMP TABLE vpn_incoming (prefix text NOT NULL, provider text NOT NULL, seen timestamptz NOT NULL) ON COMMIT DROP`); err != nil {
		return stats, err
	}
	data := make([][]any, 0, len(rows))
	type key struct {
		prefix   netip.Prefix
		provider string
	}
	done := map[key]bool{}
	for _, r := range rows {
		k := key{r.prefix, r.provider}
		if done[k] {
			continue
		}
		done[k] = true
		at := r.seen
		if at.IsZero() {
			at = now
		}
		data = append(data, []any{r.prefix.String(), r.provider, at.UTC().Truncate(time.Microsecond)})
	}
	if _, err := tx.CopyFrom(ctx, pgx.Identifier{"vpn_incoming"}, []string{"prefix", "provider", "seen"}, pgx.CopyFromRows(data)); err != nil {
		return stats, err
	}
	res, err := tx.Query(ctx, `INSERT INTO public.vpn_addresses AS t (prefix, provider, first_seen_at, last_seen_at)
		SELECT s.prefix::cidr, s.provider, s.seen, s.seen FROM vpn_incoming s
		ON CONFLICT (prefix, provider) DO UPDATE SET last_seen_at = GREATEST(t.last_seen_at, EXCLUDED.last_seen_at)
		WHERE t.last_seen_at < EXCLUDED.last_seen_at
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
	tag, err := tx.Exec(ctx, `DELETE FROM public.vpn_addresses WHERE last_seen_at < $1`, now.Add(-pruneAfter))
	if err != nil {
		return stats, err
	}
	stats.Deleted = int(tag.RowsAffected())
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM public.vpn_addresses`).Scan(&stats.Stored); err != nil {
		return stats, err
	}
	return stats, tx.Commit(ctx)
}
