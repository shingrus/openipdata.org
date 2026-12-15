package locationfixes

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const insertSQL = `INSERT INTO public.location_fixes
	(stream_id, source, prefix, own, lat, lon, accuracy_m, country, city, note, geo_country, geo_city, asn, risk_flags, reported_at)
	VALUES ($1, $2, $3, $4, $5::float8, $6::float8, $7, $8, $9, $10, $11, $12, $13, $14, $15)
	ON CONFLICT (stream_id) DO NOTHING`

// store inserts the rows of one page in one transaction and returns how many were new. A row that
// is already there (the page was read before) is left as it is.
func store(ctx context.Context, conn *pgx.Conn, rows []Row) (int, error) {
	if len(rows) == 0 {
		return 0, nil
	}
	tx, err := conn.Begin(ctx)
	if err != nil {
		return 0, dbError("begin", err)
	}
	defer tx.Rollback(context.Background())
	batch := &pgx.Batch{}
	for _, r := range rows {
		batch.Queue(insertSQL, r.ID, r.Source, r.Prefix, r.Own, r.Lat, r.Lon, r.Accuracy,
			r.Country, r.City, r.Note, r.GeoCountry, r.GeoCity, r.ASN, r.Risk, r.At)
	}
	res := tx.SendBatch(ctx, batch)
	stored := 0
	for range rows {
		tag, err := res.Exec()
		if err != nil {
			res.Close()
			return 0, dbError("insert", err)
		}
		stored += int(tag.RowsAffected())
	}
	if err := res.Close(); err != nil {
		return 0, dbError("insert", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, dbError("commit", err)
	}
	return stored, nil
}

// dbError names the step and the SQLSTATE only: a database message could quote a prefix.
func dbError(op string, err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		return fmt.Errorf("location_fixes %s failed (SQLSTATE %s)", op, pg.Code)
	}
	return fmt.Errorf("location_fixes %s failed", op)
}
