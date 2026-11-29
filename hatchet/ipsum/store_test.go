package ipsum

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"openipdata.org/hatchet/schema"
)

func TestConnectErrorHidesDSN(t *testing.T) {
	for _, dsn := range []string{"s3cr3t-password", "host=h pass=s3cr3t-password x"} {
		p := &Pipeline{DataDir: t.TempDir(), PGSQL: dsn}
		_, err := p.Sync(context.Background())
		if err == nil || strings.Contains(err.Error(), "s3cr3t") {
			t.Errorf("%q: err = %v", dsn, err)
		}
	}
}

// testConn makes a throwaway database on the server of OPENIPDATA_TEST_PGSQL.
func testConn(t *testing.T) (*pgx.Conn, string) {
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
	name := fmt.Sprintf("ipsum_it_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, `CREATE DATABASE `+name); err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	dsn := u.String()
	t.Cleanup(func() {
		admin.Exec(context.Background(), `DROP DATABASE `+name+` WITH (FORCE)`)
		admin.Close(context.Background())
	})
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(schema.HideDSN(err))
	}
	t.Cleanup(func() { conn.Close(context.Background()) })
	return conn, dsn
}

func addrs(m map[string]int) map[netip.Addr]int {
	out := map[netip.Addr]int{}
	for s, n := range m {
		out[netip.MustParseAddr(s)] = n
	}
	return out
}

func TestStore(t *testing.T) {
	conn, _ := testConn(t)
	ctx := context.Background()
	if err := schema.EnsureAttackers(ctx, conn); err != nil {
		t.Fatal(err)
	}
	t1 := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	st, err := store(ctx, conn, addrs(map[string]int{"45.1.1.1": 3, "45.1.1.2": 5}), t1, t1)
	if err != nil || st.Inserted != 2 || st.Updated != 0 || st.Stored != 2 {
		t.Fatalf("first: %+v %v", st, err)
	}
	t2 := t1.Add(24 * time.Hour)
	st, err = store(ctx, conn, addrs(map[string]int{"45.1.1.1": 4, "45.1.1.3": 3}), t2, t2)
	if err != nil || st.Inserted != 1 || st.Updated != 1 || st.Stored != 3 {
		t.Fatalf("second: %+v %v", st, err)
	}
	type row struct {
		lists       int
		first, last time.Time
	}
	read := func() map[string]row {
		rs, err := conn.Query(ctx, `SELECT host(ip), lists, first_seen_at, last_seen_at FROM public.attacker_ips`)
		if err != nil {
			t.Fatal(err)
		}
		defer rs.Close()
		out := map[string]row{}
		for rs.Next() {
			var ip string
			var r row
			if err := rs.Scan(&ip, &r.lists, &r.first, &r.last); err != nil {
				t.Fatal(err)
			}
			out[ip] = r
		}
		return out
	}
	rows := read()
	if r := rows["45.1.1.1"]; r.lists != 4 || !r.first.Equal(t1) || !r.last.Equal(t2) {
		t.Errorf("updated row: %+v", r)
	}
	if r := rows["45.1.1.2"]; r.lists != 5 || !r.last.Equal(t1) {
		t.Errorf("an address missing from the list was touched: %+v", r)
	}
	// 90 days after the first run the address not seen since is gone
	st, err = store(ctx, conn, addrs(map[string]int{"45.1.1.3": 3}), t1.Add(pruneAfter+time.Hour), t1.Add(pruneAfter+time.Hour))
	if err != nil || st.Deleted != 1 || st.Stored != 2 {
		t.Fatalf("prune: %+v %v", st, err)
	}
}

func TestSync(t *testing.T) {
	conn, dsn := testConn(t)
	ctx := context.Background()
	body := "# IPsum\n#\n" + filler(minAddrs) + "45.1.1.1\t2\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(body)) }))
	defer srv.Close()
	now := time.Date(2026, 11, 29, 3, 51, 0, 0, time.UTC)
	p := &Pipeline{DataDir: t.TempDir(), PGSQL: dsn, URL: srv.URL, Now: func() time.Time { return now }}
	out, err := p.Sync(ctx)
	if err != nil || out.Addresses != minAddrs || out.BelowMin != 1 || out.Inserted != minAddrs || out.ByLists["3"] != minAddrs {
		t.Fatalf("first run: %+v %v", out, err)
	}
	// an unusable file removes the saved copy and changes nothing
	body = "<html>"
	p.Now = func() time.Time { return now.Add(24 * time.Hour) }
	if _, err := p.Sync(ctx); err == nil || !strings.Contains(err.Error(), "unusable") {
		t.Fatalf("unusable run: %v", err)
	}
	if _, statErr := os.Stat(p.path()); statErr == nil {
		t.Error("unusable copy kept")
	}
	var n int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM public.attacker_ips`).Scan(&n); err != nil || n != minAddrs {
		t.Errorf("table after unusable run: %d %v", n, err)
	}
}

// A saved copy stamps rows with the time of its last good fetch, so the age guard of collect can fire.
func TestSyncSavedCopyUsesTheFetchTime(t *testing.T) {
	conn, dsn := testConn(t)
	ctx := context.Background()
	body := "# IPsum\n" + filler(minAddrs)
	down := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		w.Write([]byte(body))
	}))
	defer srv.Close()
	now := time.Date(2026, 11, 29, 3, 51, 0, 0, time.UTC)
	p := &Pipeline{DataDir: t.TempDir(), PGSQL: dsn, URL: srv.URL, Now: func() time.Time { return now }}
	if _, err := p.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	down = true
	p.Now = func() time.Time { return now.Add(3 * 24 * time.Hour) }
	out, err := p.Sync(ctx)
	if err != nil || out.Status != "saved copy" {
		t.Fatalf("saved copy run: %+v %v", out, err)
	}
	var last time.Time
	if err := conn.QueryRow(ctx, `SELECT max(last_seen_at) FROM public.attacker_ips`).Scan(&last); err != nil || !last.Equal(now) {
		t.Errorf("last_seen_at = %v %v, want the fetch time %v", last, err, now)
	}
}
