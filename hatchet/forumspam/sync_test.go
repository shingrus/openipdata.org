package forumspam

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"openipdata.org/hatchet/schema"
)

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
	name := fmt.Sprintf("fs_it_%d", time.Now().UnixNano())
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

func zipBody(t *testing.T, text string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	f, _ := zw.Create("listed_ip_30_ipv46_all.txt")
	f.Write([]byte(text))
	zw.Close()
	return buf.Bytes()
}

func TestStoreReplacesAndKeepsFirstSeen(t *testing.T) {
	conn, _ := testConn(t)
	ctx := context.Background()
	if err := schema.EnsureForumSpam(ctx, conn); err != nil {
		t.Fatal(err)
	}
	row := func(ip string, reports int, last time.Time) Row {
		l, _ := (&List{}).parseRow(fmt.Sprintf(`"%s","%d","%s"`, ip, reports, last.Format(timeLayout)), last.Add(time.Hour))
		return l
	}
	t1 := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(48 * time.Hour)
	st, err := store(ctx, conn, []Row{row("45.1.1.1", 1, t1), row("45.1.1.2", 4, t1), row("45.1.1.3", 2, t1)}, false)
	if err != nil || st.Previous != 0 || st.Inserted != 3 || st.Stored != 3 {
		t.Fatalf("first: %+v %v", st, err)
	}
	st, err = store(ctx, conn, []Row{row("45.1.1.1", 3, t2), row("45.1.1.2", 4, t1), row("45.1.1.4", 1, t2)}, false)
	if err != nil || st.Previous != 3 || st.Inserted != 1 || st.Updated != 1 || st.Deleted != 1 || st.Stored != 3 {
		t.Fatalf("second: %+v %v", st, err)
	}
	type rec struct {
		reports     int
		first, last time.Time
	}
	read := func() map[string]rec {
		rs, err := conn.Query(ctx, `SELECT host(ip), reports, first_seen_at, last_seen_at FROM public.forum_spam_ips`)
		if err != nil {
			t.Fatal(err)
		}
		defer rs.Close()
		out := map[string]rec{}
		for rs.Next() {
			var ip string
			var r rec
			if err := rs.Scan(&ip, &r.reports, &r.first, &r.last); err != nil {
				t.Fatal(err)
			}
			out[ip] = r
		}
		return out
	}
	rows := read()
	if r := rows["45.1.1.1"]; r.reports != 3 || !r.first.Equal(t1) || !r.last.Equal(t2) {
		t.Errorf("updated row: %+v", r)
	}
	if r := rows["45.1.1.4"]; !r.first.Equal(t2) || !r.last.Equal(t2) {
		t.Errorf("new row: %+v", r)
	}
	if _, ok := rows["45.1.1.3"]; ok {
		t.Error("an address missing from the list stayed")
	}
	// a list below half of the stored rows is refused and changes nothing, unless forced
	if _, err := store(ctx, conn, []Row{row("45.1.1.9", 1, t2)}, false); !errors.Is(err, ErrShrink) {
		t.Fatalf("shrink: %v", err)
	}
	if len(read()) != 3 {
		t.Error("the refused list changed the table")
	}
	if st, err = store(ctx, conn, []Row{row("45.1.1.9", 1, t2)}, true); err != nil || st.Stored != 1 {
		t.Fatalf("forced: %+v %v", st, err)
	}
}

func TestSync(t *testing.T) {
	conn, dsn := testConn(t)
	ctx := context.Background()
	body := zipBody(t, filler(minAddrs))
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Write(body)
	}))
	defer srv.Close()
	now := time.Date(2026, 12, 4, 4, 47, 0, 0, time.UTC)
	p := &Pipeline{DataDir: t.TempDir(), PGSQL: dsn, URL: srv.URL, Now: func() time.Time { return now }}
	out, err := p.Sync(ctx, false)
	if err != nil || out.Addresses != minAddrs || out.Inserted != minAddrs || out.Stored != minAddrs || out.Status != "downloaded" {
		t.Fatalf("first run: %+v %v", out, err)
	}
	// a second run and a manual one inside the gate do not ask the server again
	p.Now = func() time.Time { return now.Add(askEvery - time.Minute) }
	if out, err = p.Sync(ctx, false); err != nil || out.Status != "recent" || hits.Load() != 1 {
		t.Fatalf("recent run: %+v %v hits %d", out, err, hits.Load())
	}
	// an unusable file removes the saved copy and changes nothing
	body = []byte("<html>")
	p.Now = func() time.Time { return now.Add(24 * time.Hour) }
	if _, err := p.Sync(ctx, false); !errors.Is(err, ErrUnusable) {
		t.Fatalf("unusable run: %v", err)
	}
	if _, statErr := os.Stat(p.path()); statErr == nil {
		t.Error("unusable copy kept")
	}
	var n int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM public.forum_spam_ips`).Scan(&n); err != nil || n != minAddrs {
		t.Errorf("table after unusable run: %d %v", n, err)
	}
	// a failed download is ErrDownload and does not mention the URL
	srv.Close()
	p2 := &Pipeline{DataDir: t.TempDir(), PGSQL: dsn, URL: srv.URL, Now: func() time.Time { return now }}
	if _, err := p2.Sync(ctx, false); !errors.Is(err, ErrDownload) || strings.Contains(err.Error(), "127.0.0.1") {
		t.Errorf("download failure: %v", err)
	}
}
