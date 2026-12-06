package rdns

import (
	"context"
	"net/netip"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func resetOriginCache() {
	originCache.Lock()
	originCache.key, originCache.table, originCache.prefixes = "", nil, 0
	originCache.Unlock()
}

func sameOrigin(a, b *originTable) bool {
	for i := range a.byLen {
		if len(a.byLen[i]) != len(b.byLen[i]) {
			return false
		}
		for k, v := range a.byLen[i] {
			if got, ok := b.byLen[i][k]; !ok || got != v {
				return false
			}
		}
	}
	return true
}

// Needs OPENIPDATA_TEST_PGSQL; runs in a throwaway database (newTestDB).
func TestOriginCachePostgres(t *testing.T) {
	dsn := newTestDB(t)
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal("connect failed")
	}
	defer conn.Close(ctx)
	if _, err = conn.Exec(ctx, `CREATE TABLE public.asn (asn bigint PRIMARY KEY, country text, json text NOT NULL DEFAULT '', seen_at timestamptz)`); err != nil {
		t.Fatal(err)
	}
	put := func(asn int, cidr string) {
		t.Helper()
		_, err := conn.Exec(ctx, `INSERT INTO public.asn (asn, country, json, seen_at) VALUES ($1, 'US', $2, clock_timestamp())
			ON CONFLICT (asn) DO UPDATE SET json = $2, seen_at = clock_timestamp()`,
			asn, `{"prefixes":{"ipv4":["`+cidr+`"]}}`)
		if err != nil {
			t.Fatal(err)
		}
	}
	put(1, "10.0.0.0/16")
	put(2, "11.0.0.0/16")
	resetOriginCache()
	now := time.Now()
	o1, n1, cached, err := loadOriginCached(ctx, conn, now)
	if err != nil || cached || n1 != 2 {
		t.Fatalf("first read: %v cached=%v n=%d", err, cached, n1)
	}
	ref, nref, err := loadOrigin(ctx, conn)
	if err != nil || nref != n1 || !sameOrigin(ref, o1) {
		t.Fatal("cached table differs from a plain read")
	}
	o2, _, cached, err := loadOriginCached(ctx, conn, now)
	if err != nil || !cached || o2 != o1 {
		t.Fatalf("same key should hit: %v cached=%v", err, cached)
	}
	if _, _, cached, _ = loadOriginCached(ctx, conn, now.Add(25*time.Hour)); cached {
		t.Fatal("a new UTC day should miss")
	}
	put(3, "12.0.0.0/16")
	o3, n3, cached, err := loadOriginCached(ctx, conn, now.Add(25*time.Hour))
	if err != nil || cached || n3 != 3 {
		t.Fatalf("changed row: %v cached=%v n=%d", err, cached, n3)
	}
	if _, asn, ok := o3.lookup(netip.MustParseAddr("12.0.1.1")); !ok || asn != 3 {
		t.Fatal("the new ASN was not picked up")
	}
	ref3, _, _ := loadOrigin(ctx, conn)
	if !sameOrigin(ref3, o3) {
		t.Fatal("cached table differs from a plain read after the change")
	}
	// A failed read stores nothing.
	resetOriginCache()
	if _, err = conn.Exec(ctx, `ALTER TABLE public.asn RENAME TO asn_gone`); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err = loadOriginCached(ctx, conn, now); err == nil {
		t.Fatal("want an error")
	}
	originCache.Lock()
	stored := originCache.table != nil
	originCache.Unlock()
	if stored {
		t.Fatal("a failed read was stored")
	}
}
