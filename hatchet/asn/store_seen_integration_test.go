package asn

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"openipdata.org/hatchet/schema"
)

// throwawayDSN makes a database on the server of OPENIPDATA_TEST_PGSQL that is dropped after the test.
func throwawayDSN(t *testing.T) string {
	t.Helper()
	base := os.Getenv("OPENIPDATA_TEST_PGSQL")
	if base == "" {
		t.Skip("set OPENIPDATA_TEST_PGSQL to run disposable Postgres integration tests")
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatal(schema.HideDSN(err))
	}
	name := fmt.Sprintf("asn_it_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, `CREATE DATABASE `+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		admin.Exec(context.Background(), `DROP DATABASE `+name+` WITH (FORCE)`)
		admin.Close(context.Background())
	})
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	return u.String()
}

// Ingest stamps seen_at on inserted and changed rows at once, and on unchanged rows only when
// their stamp is older than markSeenEvery. Needs OPENIPDATA_TEST_PGSQL (a throwaway database is made).
func TestIngestSeenAt(t *testing.T) {
	ctx := context.Background()
	s, err := OpenStore(ctx, throwawayDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := schema.Ensure(ctx, s.pool); err != nil {
		t.Fatal(err)
	}
	rec := func(asn int64, json string) Record {
		return Record{ASN: asn, IPAmount: "1", IPv4Amount: "1", IPv6Amount: "0", JSON: json}
	}
	seen := func() map[int64]time.Time {
		t.Helper()
		rows, err := s.pool.Query(ctx, `SELECT asn, seen_at FROM public.asn`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		m := map[int64]time.Time{}
		for rows.Next() {
			var asn int64
			var at *time.Time
			if err := rows.Scan(&asn, &at); err != nil {
				t.Fatal(err)
			}
			if at == nil {
				t.Fatalf("AS%d has no seen_at", asn)
			}
			m[asn] = *at
		}
		return m
	}

	if _, err := s.Ingest(ctx, []Record{rec(1, `{"a":1}`), rec(2, `{"a":2}`), rec(3, `{"a":3}`)}); err != nil {
		t.Fatal(err)
	}
	first := seen()
	if len(first) != 3 {
		t.Fatalf("rows = %d, want 3", len(first))
	}

	// AS1 unchanged and fresh: kept; AS2 changed: stamped again; AS3 left out: kept; AS4 new.
	if _, err := s.Ingest(ctx, []Record{rec(1, `{"a":1}`), rec(2, `{"a":22}`), rec(4, `{"a":4}`)}); err != nil {
		t.Fatal(err)
	}
	second := seen()
	if !second[1].Equal(first[1]) || !second[3].Equal(first[3]) {
		t.Errorf("unchanged or absent rows were stamped again: %v -> %v", first, second)
	}
	if !second[2].After(first[2]) {
		t.Errorf("changed AS2 not stamped: %v -> %v", first[2], second[2])
	}
	if _, ok := second[4]; !ok {
		t.Error("new AS4 has no row")
	}

	// A stamp older than markSeenEvery is renewed for an ASN still in the source, not for one
	// that is gone.
	if _, err := s.pool.Exec(ctx, `UPDATE public.asn SET seen_at = now() - interval '21 hours' WHERE asn IN (1, 3)`); err != nil {
		t.Fatal(err)
	}
	old := seen()
	if _, err := s.Ingest(ctx, []Record{rec(1, `{"a":1}`), rec(2, `{"a":22}`), rec(4, `{"a":4}`)}); err != nil {
		t.Fatal(err)
	}
	third := seen()
	if !third[1].After(old[1]) {
		t.Error("AS1 with an old stamp was not stamped")
	}
	if !third[3].Equal(old[3]) {
		t.Error("AS3, gone from the source, was stamped")
	}
	if !third[2].Equal(second[2]) {
		t.Error("fresh unchanged AS2 was stamped again")
	}
}
