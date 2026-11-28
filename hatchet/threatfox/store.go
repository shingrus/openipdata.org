package threatfox

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// store replaces public.botnet_c2_servers with rows in one transaction and returns the old row
// count. The export is the complete current list, so the table is emptied first; a list below
// minKeep of the old rows is refused unless force.
func store(ctx context.Context, conn *pgx.Conn, rows []Row, force bool) (previous int, err error) {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(ctx, `LOCK TABLE public.botnet_c2_servers IN EXCLUSIVE MODE`); err != nil {
		return 0, err
	}
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM public.botnet_c2_servers`).Scan(&previous); err != nil {
		return 0, err
	}
	if !force && previous > 0 && float64(len(rows)) < float64(previous)*minKeep {
		return previous, fmt.Errorf("%w (%d new, %d stored)", ErrShrink, len(rows), previous)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM public.botnet_c2_servers`); err != nil {
		return previous, err
	}
	copyRows := make([][]any, len(rows))
	for i, r := range rows {
		var malware any
		if r.Malware != "" {
			malware = r.Malware
		}
		copyRows[i] = []any{r.Addr, malware, int16(r.Confidence), r.FirstSeen, r.LastSeen}
	}
	if _, err := tx.CopyFrom(ctx, pgx.Identifier{"public", "botnet_c2_servers"},
		[]string{"ip", "malware", "confidence", "first_seen_at", "last_seen_at"}, pgx.CopyFromRows(copyRows)); err != nil {
		return previous, fmt.Errorf("copy rows: %w", err)
	}
	return previous, tx.Commit(ctx)
}
