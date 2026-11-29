package c2feeds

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
	name := fmt.Sprintf("c2feeds_it_%d", time.Now().UnixNano())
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

func day(d int) time.Time { return time.Date(2026, 11, d, 0, 0, 0, 0, time.UTC) }

func row(src, ip, family string, seen time.Time) Row {
	return Row{Source: src, Addr: netip.MustParseAddr(ip), Family: family, Seen: seen}
}

type c2Row struct {
	family      string
	first, last time.Time
}

func readRows(t *testing.T, conn *pgx.Conn) map[string]c2Row {
	t.Helper()
	rs, err := conn.Query(context.Background(), `SELECT host(ip), source, family, first_seen_at, last_seen_at FROM public.c2_feed_servers`)
	if err != nil {
		t.Fatal(err)
	}
	defer rs.Close()
	out := map[string]c2Row{}
	for rs.Next() {
		var ip, src string
		var r c2Row
		if err := rs.Scan(&ip, &src, &r.family, &r.first, &r.last); err != nil {
			t.Fatal(err)
		}
		out[ip+"|"+src] = r
	}
	return out
}

func TestStore(t *testing.T) {
	conn, _ := testConn(t)
	ctx := context.Background()
	if err := schema.EnsureC2Feeds(ctx, conn); err != nil {
		t.Fatal(err)
	}
	run := day(20)
	st, err := store(ctx, conn, []Row{row("viriback", "45.1.1.1", "Pony", day(10)), row("viriback", "45.1.1.2", "", day(12)), row("c2intelfeeds", "45.1.1.1", "", run)}, run)
	if err != nil || st.Inserted != 3 || st.Stored != 3 {
		t.Fatalf("first: %+v %v", st, err)
	}
	// the same data again changes nothing (the c2intelfeeds row moves with the run time only)
	st, err = store(ctx, conn, []Row{row("viriback", "45.1.1.1", "Pony", day(10)), row("viriback", "45.1.1.2", "", day(12))}, run.Add(time.Hour))
	if err != nil || st.Inserted != 0 || st.Updated != 0 {
		t.Fatalf("same: %+v %v", st, err)
	}
	// a later date moves last_seen_at and brings a known family; an older date never moves it back;
	// an empty family never erases one
	st, err = store(ctx, conn, []Row{row("viriback", "45.1.1.1", "Zeus", day(15)), row("viriback", "45.1.1.2", "Loki", day(3))}, run.Add(2*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	rows := readRows(t, conn)
	if r := rows["45.1.1.1|viriback"]; r.family != "Zeus" || !r.first.Equal(day(10)) || !r.last.Equal(day(15)) {
		t.Errorf("newer row: %+v", r)
	}
	if r := rows["45.1.1.2|viriback"]; r.family != "" || !r.first.Equal(day(3)) || !r.last.Equal(day(12)) {
		t.Errorf("older row: %+v", r) // first moves back to the earlier date, last and the family stay
	}
	st, err = store(ctx, conn, []Row{row("viriback", "45.1.1.1", "", day(16))}, run.Add(3*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if r := readRows(t, conn)["45.1.1.1|viriback"]; r.family != "Zeus" || !r.last.Equal(day(16)) {
		t.Errorf("empty family: %+v", r)
	}
	// 90 days later a source that was not read keeps its rows until they are 90 days old
	st, err = store(ctx, conn, []Row{row("c2intelfeeds", "45.1.1.9", "", run.Add(91*24*time.Hour))}, run.Add(91*24*time.Hour))
	if err != nil || st.Deleted != 3 || st.Stored != 1 {
		t.Fatalf("prune: %+v %v", st, err)
	}
}

func TestSync(t *testing.T) {
	conn, dsn := testConn(t)
	ctx := context.Background()
	bodies := map[string]string{
		"/v": "Family,URL,IP,FirstSeen\nPony,http://x.example/a,45.1.1.1,19-11-2026\nOld,http://x.example/b,45.1.1.2,01-06-2019\n",
		"/c": "#ip,ioc\n46.1.1.1,Possible Cobaltstrike C2 IP\n46.1.1.2,Other\n",
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if b, ok := bodies[r.URL.Path]; ok {
			w.Write([]byte(b))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	p := &Pipeline{DataDir: t.TempDir(), PGSQL: dsn, Now: func() time.Time { return now }, URLs: map[string]string{SourceViriBack: srv.URL + "/v", SourceC2Intel: srv.URL + "/c"}}
	out, err := p.Sync(ctx)
	if err != nil || out.Addresses[SourceViriBack] != 1 || out.Old[SourceViriBack] != 1 || out.Addresses[SourceC2Intel] != 2 || out.WithFamily[SourceC2Intel] != 1 || out.Inserted != 3 || len(out.SkippedSources) != 0 {
		t.Fatalf("first run: %+v %v", out, err)
	}
	// ViriBack turns into something that is not the feed: skipped, its copy removed, its rows
	// untouched, the other source goes on
	bodies["/v"] = "<html>"
	p.Now = func() time.Time { return now.Add(6 * time.Hour) }
	out, err = p.Sync(ctx)
	if err != nil || len(out.SkippedSources) != 1 || out.SkippedSources[0] != SourceViriBack || out.Addresses[SourceC2Intel] != 2 {
		t.Fatalf("second run: %+v %v", out, err)
	}
	if _, statErr := os.Stat(p.dir() + "/viriback.csv"); statErr == nil {
		t.Error("unusable copy kept")
	}
	rows := readRows(t, conn)
	if r := rows["45.1.1.1|viriback"]; r.family != "Pony" || !r.last.Equal(day(19)) {
		t.Errorf("skipped source touched: %+v", r)
	}
	if r := rows["46.1.1.1|c2intelfeeds"]; r.family != "Cobalt Strike" || !r.last.Equal(now.Add(6*time.Hour)) {
		t.Errorf("c2intel row: %+v", r)
	}
	// both unusable: nothing changes
	bodies["/c"] = "<html>"
	p.Now = func() time.Time { return now.Add(12 * time.Hour) }
	out, err = p.Sync(ctx)
	if err != nil || out.Skipped != "no usable source" || out.Inserted != 0 {
		t.Fatalf("third run: %+v %v", out, err)
	}
}

// A saved copy stamps undated rows with the time of its last good fetch, so the age guard of
// collect can fire.
func TestSyncSavedCopyUsesTheFetchTime(t *testing.T) {
	conn, dsn := testConn(t)
	ctx := context.Background()
	down := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		w.Write([]byte("#ip,ioc\n46.1.1.1,Other\n"))
	}))
	defer srv.Close()
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	p := &Pipeline{DataDir: t.TempDir(), PGSQL: dsn, Now: func() time.Time { return now }, URLs: map[string]string{SourceC2Intel: srv.URL}}
	if _, err := p.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	down = true
	p.Now = func() time.Time { return now.Add(3 * 24 * time.Hour) }
	if out, err := p.Sync(ctx); err != nil || out.Addresses[SourceC2Intel] != 1 {
		t.Fatalf("saved copy run: %+v %v", out, err)
	}
	var last time.Time
	if err := conn.QueryRow(ctx, `SELECT last_seen_at FROM public.c2_feed_servers`).Scan(&last); err != nil || !last.Equal(now) {
		t.Errorf("last_seen_at = %v %v, want the fetch time %v", last, err, now)
	}
}
