package honeypot

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"openipdata.org/hatchet/schema"
)

func TestSyncSkipsWithoutFeeds(t *testing.T) {
	out, err := (&Pipeline{}).Sync(context.Background())
	if err != nil || out.Skipped != "no feeds" {
		t.Errorf("%+v %v", out, err)
	}
}

func TestConnectErrorHidesDSN(t *testing.T) {
	p := &Pipeline{PGSQL: "host=h pass=s3cr3t-password x", Feeds: "https://x.example/"}
	if _, err := p.Sync(context.Background()); err == nil || strings.Contains(err.Error(), "s3cr3t") {
		t.Errorf("err = %v", err)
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
	name := fmt.Sprintf("hp_it_%d", time.Now().UnixNano())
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

func count(t *testing.T, conn *pgx.Conn, where string) int {
	t.Helper()
	var n int
	if err := conn.QueryRow(context.Background(), `SELECT count(*) FROM public.honeypot_hits WHERE `+where).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestSync(t *testing.T) {
	conn, dsn := testConn(t)
	ctx := context.Background()
	var mu sync.Mutex
	var gotAuth []string
	var down atomic.Bool // feed A answers 503
	good := `{"counts":[{"ip":"47.1.1.1","hits":4,"lastSeen":"2026-11-29T10:00:00Z","paths":["/.env"]},{"ip":"47.1.1.2","hits":"2","lastSeen":"2026-11-29T10:00:00Z"}]}`
	feedA := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotAuth = append(gotAuth, r.Header.Get("Authorization"))
		mu.Unlock()
		if down.Load() {
			w.WriteHeader(503)
			return
		}
		if r.Header.Get("Authorization") != "Bearer sekrit" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Write([]byte(good))
	}))
	defer feedA.Close()
	var bodyB atomic.Value
	var statusB atomic.Int32
	bodyB.Store(`{"counts":[{"ip":"47.2.2.2","hits":1,"lastSeen":"2026-11-29T10:00:00Z"}]}`)
	statusB.Store(200)
	feedB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("a token was sent to a feed without one")
		}
		w.WriteHeader(int(statusB.Load()))
		w.Write([]byte(bodyB.Load().(string)))
	}))
	defer feedB.Close()

	p := &Pipeline{PGSQL: dsn, Client: feedA.Client(), Now: func() time.Time { return testNow }}
	p.Feeds = feedA.URL + "|sekrit," + feedB.URL
	out, err := p.Sync(ctx)
	if err != nil || out.Feeds != 2 || out.Failed != 0 || out.Results[0].Stored != 2 || out.Results[1].Stored != 1 {
		t.Fatalf("first: %+v %v", out, err)
	}
	if count(t, conn, "true") != 3 || count(t, conn, "paths IS NOT NULL") != 1 {
		t.Error("rows after first run")
	}

	// feed B fails: its old row stays and the failure is reported by index
	statusB.Store(500)
	out, err = p.Sync(ctx)
	if err != nil || out.Failed != 1 || out.Results[1].Status != "http 500" || count(t, conn, "true") != 3 {
		t.Fatalf("failing feed: %+v %v", out, err)
	}
	// not a feed, zero valid entries: also kept
	statusB.Store(200)
	bodyB.Store(`<html>`)
	if out, _ = p.Sync(ctx); out.Results[1].Status != "not a feed" || count(t, conn, "true") != 3 {
		t.Fatalf("not a feed: %+v", out)
	}
	bodyB.Store(`{"counts":[{"ip":"10.0.0.1","hits":1,"lastSeen":"2026-11-29T10:00:00Z"}]}`)
	if out, _ = p.Sync(ctx); out.Results[1].Status != "no valid entries" || out.Results[1].Bad != 1 || count(t, conn, "true") != 3 {
		t.Fatalf("no valid entries: %+v", out)
	}
	// a feed that works replaces its rows as a whole
	bodyB.Store(`{"counts":[{"ip":"47.3.3.3","hits":9,"lastSeen":"2026-11-29T10:00:00Z"}]}`)
	if out, _ = p.Sync(ctx); out.Failed != 0 || count(t, conn, "ip = '47.3.3.3'") != 1 || count(t, conn, "ip = '47.2.2.2'") != 0 {
		t.Fatalf("replace: %+v", out)
	}

	// an entry with an unusable URL: nothing is removed, the rest still runs
	p.Feeds = feedA.URL + "|sekrit,ftp://x.example/"
	if out, err = p.Sync(ctx); err != nil || out.Failed != 1 || out.Removed != 0 || count(t, conn, "true") != 3 {
		t.Fatalf("invalid entry: %+v %v", out, err)
	}
	// a token over plain http is never sent
	p.Feeds = feedB.URL + "|tok"
	if out, _ = p.Sync(ctx); out.Results[0].Status != "token over plain http" {
		t.Fatalf("plain http: %+v", out)
	}
	// feed B leaves the list: its rows go
	p.Feeds = feedA.URL + "|sekrit"
	if out, err = p.Sync(ctx); err != nil || out.Removed != 1 || count(t, conn, "true") != 2 {
		t.Fatalf("removed: %+v %v", out, err)
	}
	// rows older than 120 days go
	if _, err := conn.Exec(ctx, `UPDATE public.honeypot_hits SET last_seen_at = $1 WHERE ip = '47.1.1.2'`, testNow.Add(-121*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	down.Store(true)
	if out, err = p.Sync(ctx); err != nil || out.Pruned != 1 || out.Failed != 1 {
		t.Fatalf("pruned: %+v %v", out, err)
	}
	down.Store(false)

	// no log line or output holds a URL, a host, a token or an address
	var logged []string
	p.Progress = func(s string) { logged = append(logged, s) }
	p.Sync(ctx)
	all := strings.Join(logged, "\n")
	for _, bad := range []string{"sekrit", "127.0.0.1", "47.1.1", "http"} {
		if strings.Contains(all, bad) {
			t.Errorf("log holds %q: %s", bad, all)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	for _, a := range gotAuth {
		if a != "Bearer sekrit" && a != "" {
			t.Errorf("auth %q", a)
		}
	}
}
