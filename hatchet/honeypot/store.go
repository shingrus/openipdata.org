package honeypot

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// store replaces the rows of one source in one transaction: the feed is the complete current
// window, so the old rows of that source go first.
func store(ctx context.Context, conn *pgx.Conn, source string, rows []Row) error {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(ctx, `DELETE FROM public.honeypot_hits WHERE source = $1`, source); err != nil {
		return err
	}
	copyRows := make([][]any, len(rows))
	for i, r := range rows {
		var paths any
		if len(r.Paths) > 0 {
			paths = r.Paths
		}
		copyRows[i] = []any{r.Prefix, source, int32(r.Hits), paths, r.FirstSeen, r.LastSeen}
	}
	if _, err := tx.CopyFrom(ctx, pgx.Identifier{"public", "honeypot_hits"},
		[]string{"ip", "source", "hits", "paths", "first_seen_at", "last_seen_at"}, pgx.CopyFromRows(copyRows)); err != nil {
		return fmt.Errorf("copy rows: %w", err)
	}
	return tx.Commit(ctx)
}
