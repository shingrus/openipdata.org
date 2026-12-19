package proxies

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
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
	name := fmt.Sprintf("proxies_it_%d", time.Now().UnixNano())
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

type row struct {
	lists       int
	first, last time.Time
}

func readRows(t *testing.T, conn *pgx.Conn) map[string]row {
	t.Helper()
	rs, err := conn.Query(context.Background(), `SELECT host(ip), lists, first_seen_at, last_seen_at FROM public.open_proxy_ips`)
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

func seenOf(m map[string]struct {
	lists int
	at    time.Time
}) map[netip.Addr]*seenAddr {
	out := map[netip.Addr]*seenAddr{}
	for s, v := range m {
		out[netip.MustParseAddr(s)] = &seenAddr{lists: v.lists, seen: v.at}
	}
	return out
}

func TestStore(t *testing.T) {
	conn, _ := testConn(t)
	ctx := context.Background()
	if err := schema.EnsureOpenProxies(ctx, conn); err != nil {
		t.Fatal(err)
	}
	type in = map[string]struct {
		lists int
		at    time.Time
	}
	t1 := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	st, err := store(ctx, conn, seenOf(in{"45.1.1.1": {1, t1}, "45.1.1.2": {2, t1}}), t1)
	if err != nil || st.Inserted != 2 || st.Updated != 0 || st.Stored != 2 {
		t.Fatalf("first: %+v %v", st, err)
	}
	t2 := t1.Add(24 * time.Hour)
	st, err = store(ctx, conn, seenOf(in{"45.1.1.1": {3, t2}, "45.1.1.3": {1, t2}}), t2)
	if err != nil || st.Inserted != 1 || st.Updated != 1 || st.Stored != 3 {
		t.Fatalf("second: %+v %v", st, err)
	}
	rows := readRows(t, conn)
	if r := rows["45.1.1.1"]; r.lists != 3 || !r.first.Equal(t1) || !r.last.Equal(t2) {
		t.Errorf("updated row: %+v", r)
	}
	if r := rows["45.1.1.2"]; r.lists != 2 || !r.last.Equal(t1) {
		t.Errorf("an address missing from the run was touched: %+v", r)
	}
	// an older seen time (a saved copy) never moves last_seen_at back
	st, err = store(ctx, conn, seenOf(in{"45.1.1.1": {3, t1}}), t2)
	if err != nil || st.Inserted != 0 || st.Updated != 0 {
		t.Fatalf("older: %+v %v", st, err)
	}
	if r := readRows(t, conn)["45.1.1.1"]; !r.last.Equal(t2) {
		t.Errorf("last_seen_at moved back: %+v", r)
	}
	// 30 days after the first run, the addresses not seen since are gone
	t3 := t2.Add(pruneAfter + time.Hour)
	st, err = store(ctx, conn, seenOf(in{"45.1.1.3": {1, t3}}), t3)
	if err != nil || st.Deleted != 2 || st.Stored != 1 {
		t.Fatalf("prune: %+v %v", st, err)
	}
}

// list makes a host:port file of n addresses 40+a.b.c.d, a, b, c, d from base on.
func list(base, n int) string {
	var b strings.Builder
	for i := base; i < base+n; i++ {
		fmt.Fprintf(&b, "40.%d.%d.%d:8080\n", i/65536, i/256%256, i%256)
	}
	return b.String()
}

func ipOf(i int) string { return fmt.Sprintf("40.%d.%d.%d", i/65536, i/256%256, i%256) }

// server serves the bodies by path; a path set to "down" answers 502 and an unknown path 404.
type server struct {
	mu     sync.Mutex
	bodies map[string]string
	srv    *httptest.Server
}

func newServer(bodies map[string]string) *server {
	s := &server{bodies: bodies}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		body, ok := s.bodies[r.URL.Path]
		s.mu.Unlock()
		switch {
		case !ok:
			http.NotFound(w, r)
		case body == "down":
			http.Error(w, "down", http.StatusBadGateway)
		default:
			w.Write([]byte(body))
		}
	}))
	return s
}

func (s *server) set(path, body string) {
	s.mu.Lock()
	s.bodies[path] = body
	s.mu.Unlock()
}

var ipText = regexp.MustCompile(`\d+\.\d+\.\d+\.\d+`)

func TestSync(t *testing.T) {
	conn, dsn := testConn(t)
	ctx := context.Background()
	// a lists addresses 0-9, b lists 5-14 over two files (one of them down), c is too small,
	// d is not the list
	s := newServer(map[string]string{
		"/a":  list(0, 10),
		"/b1": list(5, 6) + "garbage\n" + "10.0.0.1:80\n",
		"/b2": "down",
		"/c":  list(100, 2),
		"/d":  "<html>\n",
	})
	defer s.srv.Close()
	var logs []string
	now := time.Date(2026, 12, 19, 10, 53, 0, 0, time.UTC)
	p := &Pipeline{DataDir: t.TempDir(), PGSQL: dsn, MinAddr: 5, Now: func() time.Time { return now },
		Progress: func(l string) { logs = append(logs, l) },
		URLs: map[string][]string{
			"monosans": {s.srv.URL + "/a"},
			"iplocate": {s.srv.URL + "/b1", s.srv.URL + "/b2"},
			"databay":  {s.srv.URL + "/c"},
			"vakhov":   {s.srv.URL + "/d"},
		}}
	// iplocate is the URL format: give it scheme lines
	s.set("/b1", strings.ReplaceAll(list(5, 6), "40.", "http://40.")+"garbage\n"+"http://10.0.0.1:80\n")
	out, err := p.Sync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if out.Sources["monosans"] != 10 || out.Sources["iplocate"] != 6 || len(out.Sources) != 2 {
		t.Errorf("sources: %+v", out.Sources)
	}
	if strings.Join(out.SkippedSources, ",") != "databay,vakhov" || out.SkippedFiles != 1 {
		t.Errorf("skipped: %v files %d", out.SkippedSources, out.SkippedFiles)
	}
	if out.Bad["scheme"] != 1 || out.Bad["not_public"] != 1 || out.Bad["format"] != 1 {
		t.Errorf("bad: %v", out.Bad)
	}
	if out.Addresses != 11 || out.ByLists["1"] != 6 || out.ByLists["2"] != 5 || out.Inserted != 11 || out.Stored != 11 {
		t.Errorf("output: %+v", out)
	}
	rows := readRows(t, conn)
	if rows[ipOf(5)].lists != 2 || rows[ipOf(0)].lists != 1 || rows[ipOf(10)].lists != 1 || !rows[ipOf(0)].first.Equal(now) {
		t.Errorf("rows: %v", rows)
	}
	// nothing in the output or the log is an address
	text, _ := json.Marshal(out)
	if ipText.Match(text) || ipText.MatchString(strings.Join(logs, "\n")) {
		t.Errorf("an address in the output or the log: %s %v", text, logs)
	}

	// the second run an hour later: the first source is down, its saved copy stands in with the
	// time of its fetch, and the second source refreshes its own addresses
	s.set("/a", "down")
	now2 := now.Add(time.Hour)
	p.Now = func() time.Time { return now2 }
	out, err = p.Sync(ctx)
	if err != nil || out.Sources["monosans"] != 10 || out.Sources["iplocate"] != 6 || out.Addresses != 11 {
		t.Fatalf("second run: %+v %v", out, err)
	}
	rows = readRows(t, conn)
	if len(rows) != 11 || rows[ipOf(5)].lists != 2 || !rows[ipOf(5)].last.Equal(now2) || !rows[ipOf(0)].last.Equal(now) {
		t.Errorf("rows after the second run: %v", rows)
	}
}

func TestSyncSkippedSourceStopsRefreshingAndAgesOut(t *testing.T) {
	conn, dsn := testConn(t)
	ctx := context.Background()
	s := newServer(map[string]string{"/a": list(0, 6), "/b": list(100, 6)})
	defer s.srv.Close()
	now := time.Date(2026, 12, 19, 10, 53, 0, 0, time.UTC)
	p := &Pipeline{DataDir: t.TempDir(), PGSQL: dsn, MinAddr: 5, Now: func() time.Time { return now },
		URLs: map[string][]string{"monosans": {s.srv.URL + "/a"}, "databay": {s.srv.URL + "/b"}}}
	if _, err := p.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	// databay is gone for good (a body under the minimum is "not the list")
	s.set("/b", list(100, 1))
	p.Now = func() time.Time { return now.Add(31 * 24 * time.Hour) }
	out, err := p.Sync(ctx)
	if err != nil || strings.Join(out.SkippedSources, ",") != "databay" {
		t.Fatalf("run: %+v %v", out, err)
	}
	if out.Deleted != 6 || len(readRows(t, conn)) != 6 {
		t.Errorf("deleted %d, rows %d", out.Deleted, len(readRows(t, conn)))
	}
}

func TestSyncNoUsableSource(t *testing.T) {
	conn, dsn := testConn(t)
	ctx := context.Background()
	s := newServer(map[string]string{"/a": list(0, 6), "/b": list(100, 6)})
	defer s.srv.Close()
	now := time.Date(2026, 12, 19, 10, 53, 0, 0, time.UTC)
	p := &Pipeline{DataDir: t.TempDir(), PGSQL: dsn, MinAddr: 5, Now: func() time.Time { return now },
		URLs: map[string][]string{"monosans": {s.srv.URL + "/a"}, "databay": {s.srv.URL + "/b"}}}
	if _, err := p.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	// every source down, and the saved copies too old: the run fails and the table is unchanged
	s.set("/a", "down")
	s.set("/b", "down")
	p.Now = func() time.Time { return now.Add(savedMaxAge + time.Hour) }
	out, err := p.Sync(ctx)
	if !errors.Is(err, ErrNoSource) || len(out.SkippedSources) != 2 {
		t.Fatalf("all down: %+v %v", out, err)
	}
	if rows := readRows(t, conn); len(rows) != 12 || !rows[ipOf(0)].last.Equal(now) {
		t.Errorf("table changed: %d rows", len(rows))
	}
	// every body is not a list: also ErrNoSource, and the saved copy is removed
	s.set("/a", "<html>\n")
	s.set("/b", "<html>\n")
	p.Now = func() time.Time { return now.Add(2 * time.Hour) }
	if _, err := p.Sync(ctx); !errors.Is(err, ErrNoSource) {
		t.Fatalf("not lists: %v", err)
	}
}

// A saved copy stamps its addresses with the time of its last good fetch, so the age guard of
// collect can fire.
func TestSyncSavedCopyUsesTheFetchTime(t *testing.T) {
	conn, dsn := testConn(t)
	ctx := context.Background()
	s := newServer(map[string]string{"/a": list(0, 6)})
	defer s.srv.Close()
	now := time.Date(2026, 12, 19, 10, 53, 0, 0, time.UTC)
	p := &Pipeline{DataDir: t.TempDir(), PGSQL: dsn, MinAddr: 5, Now: func() time.Time { return now },
		URLs: map[string][]string{"monosans": {s.srv.URL + "/a"}}}
	if _, err := p.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	s.set("/a", "down")
	p.Now = func() time.Time { return now.Add(3 * time.Hour) }
	out, err := p.Sync(ctx)
	if err != nil || out.Sources["monosans"] != 6 {
		t.Fatalf("saved copy run: %+v %v", out, err)
	}
	for ip, r := range readRows(t, conn) {
		if !r.last.Equal(now) {
			t.Errorf("%s: last_seen_at %v, want the fetch time %v", ip, r.last, now)
		}
	}
}

func TestSyncCSVSource(t *testing.T) {
	conn, dsn := testConn(t)
	body := "# Use freely\n# 7 days\nproxy exit ip,optional comment\n"
	for i := 0; i < 6; i++ {
		body += ipOf(i) + ",seen\n"
	}
	s := newServer(map[string]string{"/m": body})
	defer s.srv.Close()
	p := &Pipeline{DataDir: t.TempDir(), PGSQL: dsn, MinAddr: 5, URLs: map[string][]string{"mannfred": {s.srv.URL + "/m"}}}
	out, err := p.Sync(context.Background())
	if err != nil || out.Sources["mannfred"] != 6 || len(readRows(t, conn)) != 6 {
		t.Fatalf("csv: %+v %v", out, err)
	}
}

func TestRealSources(t *testing.T) {
	seen := map[string]bool{}
	for _, s := range realSources() {
		if seen[s.slug] || s.min < 100 || len(s.urls) == 0 {
			t.Errorf("source %+v", s)
		}
		seen[s.slug] = true
		for _, u := range s.urls {
			if !strings.HasPrefix(u, "https://") {
				t.Errorf("%s: URL is not https", s.slug)
			}
		}
	}
	for _, slug := range []string{"monosans", "iplocate", "databay", "vakhov", "mannfred"} {
		if !seen[slug] {
			t.Errorf("source %s missing", slug)
		}
	}
}
