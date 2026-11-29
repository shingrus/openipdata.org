package vpn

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
	name := fmt.Sprintf("vpn_it_%d", time.Now().UnixNano())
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

func pk(prefix, provider string) prefixKey {
	return prefixKey{prefix: netip.MustParsePrefix(prefix), provider: provider}
}

type vpnRow struct{ first, last time.Time }

func readRows(t *testing.T, conn *pgx.Conn) map[string]vpnRow {
	t.Helper()
	rows, err := conn.Query(context.Background(), `SELECT text(prefix), provider, first_seen_at, last_seen_at FROM public.vpn_addresses`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]vpnRow{}
	for rows.Next() {
		var p, prov string
		var r vpnRow
		if err := rows.Scan(&p, &prov, &r.first, &r.last); err != nil {
			t.Fatal(err)
		}
		out[p+"|"+prov] = r
	}
	return out
}

func TestStore(t *testing.T) {
	conn, _ := testConn(t)
	ctx := context.Background()
	if err := schema.EnsureVPN(ctx, conn); err != nil {
		t.Fatal(err)
	}
	t1 := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	st, err := store(ctx, conn, []prefixKey{pk("45.1.1.1/32", "mullvad"), pk("45.1.1.1/32", ""), pk("45.2.0.0/16", ""), pk("45.1.1.1/32", "mullvad")}, t1)
	if err != nil || st.Inserted != 3 || st.Updated != 0 || st.Deleted != 0 || st.Stored != 3 {
		t.Fatalf("first: %+v %v", st, err)
	}
	// the same address from a provider and from X4BNet are two rows
	rows := readRows(t, conn)
	if r := rows["45.1.1.1/32|mullvad"]; !r.first.Equal(t1) || !r.last.Equal(t1) {
		t.Errorf("row: %+v", r)
	}

	// a later run: one row seen again, one new; the rows not in the list are untouched
	t2 := t1.Add(6 * time.Hour)
	st, err = store(ctx, conn, []prefixKey{pk("45.1.1.1/32", "mullvad"), pk("46.0.0.0/20", "ivpn")}, t2)
	if err != nil || st.Inserted != 1 || st.Updated != 1 || st.Stored != 4 {
		t.Fatalf("second: %+v %v", st, err)
	}
	rows = readRows(t, conn)
	if r := rows["45.1.1.1/32|mullvad"]; !r.first.Equal(t1) || !r.last.Equal(t2) {
		t.Errorf("seen again: %+v", r)
	}
	if r := rows["45.2.0.0/16|"]; !r.last.Equal(t1) {
		t.Errorf("a source that was skipped was touched: %+v", r)
	}

	// 90 days after the first run only what was seen since stays
	t3 := t1.Add(pruneAfter + time.Hour)
	st, err = store(ctx, conn, []prefixKey{pk("46.0.0.0/20", "ivpn")}, t3)
	if err != nil || st.Deleted != 2 || st.Stored != 2 {
		t.Fatalf("prune: %+v %v", st, err)
	}
}

func list(n int, prefix string) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, "%s.%d.%d\n", prefix, i/256%256, i%256)
	}
	return b.String()
}

func TestSync(t *testing.T) {
	conn, dsn := testConn(t)
	ctx := context.Background()
	bodies := map[string]string{
		"/mullvad": "# list\n" + list(minJoeAddrs, "45.1"),
		"/ivpn":    "46.1.1.1\n46.1.1.2\n",
		"/x4b4":    list(minX4B4, "47.1"),
		"/x4b6":    "2a00:1::/32\n",
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, ok := bodies[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte(b))
	}))
	defer srv.Close()
	now := time.Date(2026, 11, 28, 19, 0, 0, 0, time.UTC)
	p := &Pipeline{DataDir: t.TempDir(), PGSQL: dsn, Now: func() time.Time { return now }, URLs: map[string]string{
		"joe-mullvad": srv.URL + "/mullvad", "joe-ivpn": srv.URL + "/ivpn", "x4b-ipv4": srv.URL + "/x4b4", "x4b-ipv6": srv.URL + "/x4b6",
	}}

	out, err := p.Sync(ctx)
	if err != nil || out.ProviderRows["mullvad"] != minJoeAddrs || out.ProviderRows["ivpn"] != 2 || out.X4BRanges != minX4B4+1 || len(out.SkippedSources) != 0 {
		t.Fatalf("first run: %+v %v", out, err)
	}
	total := minJoeAddrs + 2 + minX4B4 + 1
	if out.Inserted != total || out.Stored != total {
		t.Errorf("first run counts: %+v", out)
	}

	// 7 hours later the X4BNet IPv4 file turns into something that is not the list: that source is
	// skipped, its saved copy is removed and its rows are not touched; the others move on
	bodies["/x4b4"] = "47.1.1.1\n"
	p.Now = func() time.Time { return now.Add(7 * time.Hour) }
	out, err = p.Sync(ctx)
	if err != nil || len(out.SkippedSources) != 1 || out.SkippedSources[0] != "x4b-ipv4" {
		t.Fatalf("second run: %+v %v", out, err)
	}
	if _, statErr := os.Stat(p.dir() + "/x4b-ipv4.txt"); statErr == nil {
		t.Error("unusable copy kept")
	}
	var last time.Time
	if err := conn.QueryRow(ctx, `SELECT last_seen_at FROM public.vpn_addresses WHERE prefix = '47.1.0.0/32'`).Scan(&last); err != nil || !last.Equal(now) {
		t.Errorf("skipped source touched: %v %v", last, err)
	}
	if err := conn.QueryRow(ctx, `SELECT last_seen_at FROM public.vpn_addresses WHERE prefix = '45.1.0.0/32'`).Scan(&last); err != nil || !last.Equal(now.Add(7*time.Hour)) {
		t.Errorf("source not refreshed: %v %v", last, err)
	}

	// Joe12387 lists with fewer than minJoeAddrs IPv4 addresses in all: every Joe source is skipped
	bodies["/mullvad"] = "45.1.1.1\n"
	p.Now = func() time.Time { return now.Add(14 * time.Hour) }
	out, err = p.Sync(ctx)
	if err != nil || len(out.ProviderRows) != 0 || out.X4BRanges != 1 {
		t.Fatalf("third run: %+v %v", out, err)
	}
	if strings.Join(out.SkippedSources, ",") != "joe-ivpn,joe-mullvad,x4b-ipv4" {
		t.Errorf("skipped = %v", out.SkippedSources)
	}
}

// A saved copy stamps its rows with the time of its last good fetch, so the age guard of collect can fire.
func TestSyncSavedCopyUsesTheFetchTime(t *testing.T) {
	conn, dsn := testConn(t)
	ctx := context.Background()
	down := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		w.Write([]byte(list(minX4B4, "47.1")))
	}))
	defer srv.Close()
	now := time.Date(2026, 11, 28, 19, 0, 0, 0, time.UTC)
	p := &Pipeline{DataDir: t.TempDir(), PGSQL: dsn, Now: func() time.Time { return now }, URLs: map[string]string{"x4b-ipv4": srv.URL}}
	if _, err := p.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	down = true
	p.Now = func() time.Time { return now.Add(3 * 24 * time.Hour) }
	if out, err := p.Sync(ctx); err != nil || out.X4BRanges != minX4B4 {
		t.Fatalf("saved copy run: %+v %v", out, err)
	}
	var last time.Time
	if err := conn.QueryRow(ctx, `SELECT max(last_seen_at) FROM public.vpn_addresses`).Scan(&last); err != nil || !last.Equal(now) {
		t.Errorf("last_seen_at = %v %v, want the fetch time %v", last, err, now)
	}
}
