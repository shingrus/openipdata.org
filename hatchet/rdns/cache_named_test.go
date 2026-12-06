package rdns

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func resetNamedCache(key time.Time, rows map[uint32]string) {
	namedCache.Lock()
	namedCache.key, namedCache.rows = key, rows
	namedCache.Unlock()
}

func TestNamedCacheHitNeedsNoConnection(t *testing.T) {
	path := filepath.Join(t.TempDir(), locateStateFile)
	at := time.Date(2026, 12, 6, 1, 2, 3, 0, time.UTC)
	if err := writeLocateState(path, locateState{RebuiltAt: at}); err != nil {
		t.Fatal(err)
	}
	rows := map[uint32]string{1: "DE"}
	resetNamedCache(at, rows)
	t.Cleanup(func() { resetNamedCache(time.Time{}, nil) })
	// A nil connection would panic on any query, so a hit reads nothing.
	got, cached, err := loadNamedCached(context.Background(), nil, path)
	if err != nil || !cached || got[1] != "DE" {
		t.Fatalf("hit: %v cached=%v", err, cached)
	}
}

// Needs OPENIPDATA_TEST_PGSQL; runs in a throwaway database (newTestDB).
func TestNamedCachePostgres(t *testing.T) {
	dsn := newTestDB(t)
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal("connect failed")
	}
	defer conn.Close(ctx)
	if _, err = conn.Exec(ctx, `CREATE TABLE public.rdns_geo_layer (prefix cidr, country text, scope text)`); err != nil {
		t.Fatal(err)
	}
	if _, err = conn.Exec(ctx, `INSERT INTO public.rdns_geo_layer VALUES ('1.2.3.0/24','de','named'), ('1.2.4.0/24','FR','other')`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resetNamedCache(time.Time{}, nil) })
	resetNamedCache(time.Time{}, nil)
	path := filepath.Join(t.TempDir(), locateStateFile)

	// No state: read as today, store nothing.
	got, cached, err := loadNamedCached(ctx, conn, path)
	if err != nil || cached || len(got) != 1 {
		t.Fatalf("no state: %v cached=%v n=%d", err, cached, len(got))
	}
	namedCache.Lock()
	stored := namedCache.rows != nil
	namedCache.Unlock()
	if stored {
		t.Fatal("stored without a state")
	}
	at := time.Now().UTC()
	if err := writeLocateState(path, locateState{RebuiltAt: at}); err != nil {
		t.Fatal(err)
	}
	first, cached, err := loadNamedCached(ctx, conn, path)
	if err != nil || cached {
		t.Fatalf("first: %v cached=%v", err, cached)
	}
	plain, _ := loadNamed(ctx, conn)
	if len(first) != len(plain) || first[0x010203] != "DE" {
		t.Fatal("cached result differs from a plain read")
	}
	// The table changes behind the same state: the cache answers (that is the design).
	if _, err = conn.Exec(ctx, `INSERT INTO public.rdns_geo_layer VALUES ('1.2.5.0/24','IT','named')`); err != nil {
		t.Fatal(err)
	}
	if again, cached, _ := loadNamedCached(ctx, conn, path); !cached || len(again) != 1 {
		t.Fatal("same RebuiltAt should hit")
	}
	// A new RebuiltAt misses and reads the new rows.
	if err := writeLocateState(path, locateState{RebuiltAt: at.Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if fresh, cached, _ := loadNamedCached(ctx, conn, path); cached || len(fresh) != 2 {
		t.Fatalf("new key: cached=%v n=%d", cached, len(fresh))
	}
	// A failed read stores nothing and keeps the old entry's key untouched.
	resetNamedCache(time.Time{}, nil)
	if _, err = conn.Exec(ctx, `ALTER TABLE public.rdns_geo_layer RENAME COLUMN scope TO scope2`); err != nil {
		t.Fatal(err)
	}
	if _, _, err = loadNamedCached(ctx, conn, path); err == nil {
		t.Fatal("want an error")
	}
	namedCache.Lock()
	stored = namedCache.rows != nil
	namedCache.Unlock()
	if stored {
		t.Fatal("a failed read was stored")
	}
}
