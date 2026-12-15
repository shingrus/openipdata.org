package locationfixes

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"openipdata.org/hatchet/schema"
)

func TestSyncSkipsWithoutFeed(t *testing.T) {
	out, err := (&Pipeline{}).Sync(context.Background())
	if err != nil || out.Skipped != "no feed" || out.Pages != 0 {
		t.Errorf("%+v %v", out, err)
	}
}

func TestInvalidFeedIsNotUsed(t *testing.T) {
	for _, feed := range []string{
		"http://x.example/api/fixes|tok", // plain http
		"https://x.example/api/fixes",    // no token
		"https://x.example/api/fixes|",   // empty token
		"https://x.example/api/fixes?a=1|tok",
		"https://u:p@x.example/api/fixes|tok",
		"ftp://x.example/api/fixes|tok",
		"|tok",
		"not a url|tok",
	} {
		var logged []string
		p := &Pipeline{PGSQL: "host=h pass=s3cr3t x", Feed: feed, Progress: func(s string) { logged = append(logged, s) }}
		out, err := p.Sync(context.Background())
		if err != nil || out.Skipped != statusInvalid || out.Pages != 0 {
			t.Errorf("%q: %+v %v", feed, out, err)
		}
		if all := strings.Join(logged, "\n"); strings.Contains(all, "x.example") || strings.Contains(all, "tok") {
			t.Errorf("%q: log %s", feed, all)
		}
	}
}

func TestConnectErrorHidesDSN(t *testing.T) {
	p := &Pipeline{PGSQL: "host=h pass=s3cr3t-password x", Feed: "https://x.example/api/fixes|tok"}
	if _, err := p.Sync(context.Background()); err == nil || strings.Contains(err.Error(), "s3cr3t") {
		t.Errorf("err = %v", err)
	}
}

func TestFeedURLs(t *testing.T) {
	for _, base := range []string{"https://x.example/api/fixes", "https://x.example/api/fixes/"} {
		s, ok := parseFeed(base + "|tok")
		if !ok || s.token != "tok" {
			t.Fatal(base)
		}
		if got := s.pageURL(""); got != "https://x.example/api/fixes" && got != "https://x.example/api/fixes/" {
			t.Errorf("page %s", got)
		}
		if got := s.pageURL("5-1"); !strings.HasSuffix(got, "?after=5-1") {
			t.Errorf("page %s", got)
		}
		if got := s.ackURL(); got != "https://x.example/api/fixes/ack" {
			t.Errorf("ack %s", got)
		}
	}
}

func TestIDAfter(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{{"2-0", "1-5", true}, {"1-6", "1-5", true}, {"1-5", "1-5", false}, {"1-4", "1-5", false}, {"9-0", "10-0", false}, {"10-0", "9-9", true}} {
		if idAfter(c.a, c.b) != c.want {
			t.Errorf("%s after %s", c.a, c.b)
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
	name := fmt.Sprintf("lf_it_%d", time.Now().UnixNano())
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
	if err := conn.QueryRow(context.Background(), `SELECT count(*) FROM public.location_fixes WHERE `+where).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// fakeSite is the collector API of the website: rows in order, a page size, an ack that deletes.
type fakeSite struct {
	t        *testing.T
	token    string
	pageSize int
	conn     *pgx.Conn // checks, at the ack, that the rows were committed

	mu        sync.Mutex
	rows      []fakeRow // oldest first
	gets      []string  // the after parameter of each GET
	acks      []string  // the upto of each ack
	badAuth   int
	getCode   func(n int) int // nth GET (from 1) answers this status, 0 = normal
	ackCode   int             // ack status, 0 = 200
	keep      bool            // the ack answers 200 but deletes nothing
	notCommit []string        // acked rows that were not in the table
}

type fakeRow struct {
	id   string
	json any
}

func (s *fakeSite) add(id string, row m) { s.rows = append(s.rows, fakeRow{id, with(row, "id", id)}) }

func (s *fakeSite) handler() http.Handler {
	mux := http.NewServeMux()
	auth := func(w http.ResponseWriter, r *http.Request) bool {
		if r.Header.Get("Authorization") != "Bearer "+s.token {
			s.badAuth++
			w.WriteHeader(http.StatusNotFound)
			return false
		}
		return true
	}
	mux.HandleFunc("GET /api/fixes", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if !auth(w, r) {
			return
		}
		after := r.URL.Query().Get("after")
		s.gets = append(s.gets, after)
		if s.getCode != nil {
			if code := s.getCode(len(s.gets)); code != 0 {
				w.WriteHeader(code)
				return
			}
		}
		var out []any
		more := false
		for _, row := range s.rows {
			if after != "" && !idAfter(row.id, after) {
				continue
			}
			if len(out) == s.pageSize {
				more = true
				break
			}
			out = append(out, row.json)
		}
		if out == nil {
			out = []any{}
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(m{"rows": out, "more": more})
	})
	mux.HandleFunc("POST /api/fixes/ack", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if !auth(w, r) {
			return
		}
		if ct := r.Header.Get("Content-Type"); ct != "application/x-www-form-urlencoded" {
			s.t.Errorf("ack content type %q", ct)
		}
		r.ParseForm()
		upto := r.PostForm.Get("upto")
		s.acks = append(s.acks, upto)
		if s.ackCode != 0 {
			w.WriteHeader(s.ackCode)
			return
		}
		// the good rows up to upto must already be committed
		if s.conn != nil {
			for _, row := range s.rows {
				if idAfter(row.id, upto) {
					break
				}
				if rm, ok := row.json.(m); ok && rm["prefix"] == "47.1.1.0/24" || rm["prefix"] == "47.2.0.0/16" {
					var n int
					s.conn.QueryRow(r.Context(), `SELECT count(*) FROM public.location_fixes WHERE stream_id = $1`, row.id).Scan(&n)
					if n != 1 {
						s.notCommit = append(s.notCommit, row.id)
					}
				}
			}
		}
		deleted := 0
		if !s.keep {
			var left []fakeRow
			for _, row := range s.rows {
				if idAfter(row.id, upto) {
					left = append(left, row)
				} else {
					deleted++
				}
			}
			s.rows = left
		}
		json.NewEncoder(w).Encode(m{"deleted": deleted})
	})
	return mux
}

func newSite(t *testing.T, conn *pgx.Conn, pageSize int) (*fakeSite, *httptest.Server) {
	site := &fakeSite{t: t, token: "sekrit-token-xyz", pageSize: pageSize, conn: conn}
	srv := httptest.NewTLSServer(site.handler())
	t.Cleanup(srv.Close)
	return site, srv
}

func pipeline(dsn string, site *fakeSite, srv *httptest.Server) *Pipeline {
	return &Pipeline{PGSQL: dsn, Feed: srv.URL + "/api/fixes|" + site.token, Client: srv.Client(), Now: func() time.Time { return testNow }}
}

func fillSite(site *fakeSite) {
	site.add("1765800000000-0", browserRow())
	site.add("1765800000001-0", formRow())
	site.add("1765800000002-0", with(formRow(), "prefix", "47.9.9.0/25")) // bad prefix
	site.add("1765800000003-0", with(browserRow(), "prefix", "47.4.4.0/24", "lat", 91))
	site.add("1765800000004-0", with(formRow(), "prefix", "47.5.0.0/16", "city", nil, "note", nil))
}

func TestSyncPages(t *testing.T) {
	conn, dsn := testConn(t)
	ctx := context.Background()
	site, srv := newSite(t, conn, 2)
	fillSite(site)
	var logged []string
	p := pipeline(dsn, site, srv)
	p.Progress = func(s string) { logged = append(logged, s) }

	out, err := p.Sync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if out.Status != "ok" || out.Pages != 3 || out.Rows != 5 || out.Stored != 3 || out.Duplicates != 0 || out.Acked != 5 || out.Bad[badPrefix] != 1 || out.Bad[badPosition] != 1 || len(out.Bad) != 2 {
		t.Fatalf("%+v", out)
	}
	// after is the last id of the previous page; the ack comes after the commit
	if fmt.Sprint(site.gets) != "[ 1765800000001-0 1765800000003-0]" || fmt.Sprint(site.acks) != "[1765800000001-0 1765800000003-0 1765800000004-0]" {
		t.Errorf("gets %q acks %q", site.gets, site.acks)
	}
	if len(site.notCommit) != 0 || len(site.rows) != 0 || site.badAuth != 0 {
		t.Errorf("not committed at the ack %v, rows left %d, bad auth %d", site.notCommit, len(site.rows), site.badAuth)
	}
	if count(t, conn, "true") != 3 {
		t.Errorf("rows in table: %d", count(t, conn, "true"))
	}

	// the stored values
	var (
		prefix, source, country, city string
		own                           bool
		lat, lon                      *float64
		acc                           *int32
		asn                           *int64
		risk                          []string
		at                            time.Time
	)
	err = conn.QueryRow(ctx, `SELECT prefix::text, source, own, lat::float8, lon::float8, accuracy_m, asn, risk_flags, reported_at, coalesce(country,''), coalesce(geo_city,'')
		FROM public.location_fixes WHERE stream_id = '1765800000000-0'`).Scan(&prefix, &source, &own, &lat, &lon, &acc, &asn, &risk, &at, &country, &city)
	if err != nil || prefix != "47.1.1.0/24" || source != "browser" || !own || *lat != 51.51 || *lon != -0.13 || *acc != 35 || *asn != 12345 ||
		fmt.Sprint(risk) != "[cloud hosting]" || !at.Equal(testNow.Add(-time.Hour)) || country != "" || city != "London" {
		t.Errorf("browser row: %v %s %s %v %v %v %v %v %v %v", err, prefix, source, own, lat, lon, acc, asn, risk, at)
	}
	var cnt int
	conn.QueryRow(ctx, `SELECT count(*) FROM public.location_fixes WHERE stream_id = '1765800000004-0' AND lat IS NULL AND accuracy_m IS NULL AND asn IS NULL AND risk_flags IS NULL AND city IS NULL AND note IS NULL AND country = 'DE' AND prefix = '47.5.0.0/16'::cidr`).Scan(&cnt)
	if cnt != 1 {
		t.Error("form row with nulls")
	}

	// the site could not delete (keep): the same rows come again and are duplicates
	site.keep = true
	site.rows = nil
	fillSite(site)
	site.gets, site.acks = nil, nil
	out, err = p.Sync(ctx)
	if err != nil || out.Status != "ok" || out.Stored != 0 || out.Duplicates != 3 || out.Rows != 5 || count(t, conn, "true") != 3 {
		t.Fatalf("again: %+v %v", out, err)
	}

	// nothing in the log, the output or the table's reach holds the token, the host or a prefix
	js, _ := json.Marshal(out)
	all := strings.Join(logged, "\n") + string(js)
	for _, bad := range []string{site.token, "127.0.0.1", "47.", "https", "api/fixes", "2001"} {
		if strings.Contains(all, bad) {
			t.Errorf("log or output holds %q: %s", bad, all)
		}
	}
	if len(logged) == 0 {
		t.Error("no progress logged")
	}
}

func TestSyncEmptyAndAllBad(t *testing.T) {
	conn, dsn := testConn(t)
	ctx := context.Background()
	site, srv := newSite(t, conn, 10)
	p := pipeline(dsn, site, srv)
	out, err := p.Sync(ctx)
	if err != nil || out.Status != "ok" || out.Pages != 1 || out.Rows != 0 || len(site.acks) != 0 {
		t.Fatalf("empty: %+v %v acks %v", out, err, site.acks)
	}
	// a page of only bad rows is still acknowledged, so it cannot block the stream
	site.add("5-0", with(formRow(), "prefix", "10.0.0.0/16"))
	site.add("6-0", with(formRow(), "country", "xx"))
	out, err = p.Sync(ctx)
	if err != nil || out.Status != "ok" || out.Stored != 0 || out.Rows != 2 || out.Acked != 2 || fmt.Sprint(site.acks) != "[6-0]" || len(site.rows) != 0 {
		t.Fatalf("all bad: %+v %v acks %v", out, err, site.acks)
	}
}

// The site sends an entry that is not a valid row as an id-only row: it is bad and acked.
func TestSyncAcksIDOnlyRows(t *testing.T) {
	conn, dsn := testConn(t)
	site, srv := newSite(t, conn, 10)
	site.add("1765800000000-0", browserRow())
	site.rows = append(site.rows, fakeRow{"1765800000001-0", m{"id": "1765800000001-0"}})
	out, err := pipeline(dsn, site, srv).Sync(context.Background())
	if err != nil || out.Status != "ok" || out.Stored != 1 || out.Rows != 2 || out.Acked != 2 || out.Bad[badSource] != 1 ||
		fmt.Sprint(site.acks) != "[1765800000001-0]" || len(site.rows) != 0 {
		t.Fatalf("%+v %v acks %v", out, err, site.acks)
	}
}

func TestSyncStopsOnFetchFailure(t *testing.T) {
	conn, dsn := testConn(t)
	site, srv := newSite(t, conn, 2)
	fillSite(site)
	site.getCode = func(n int) int {
		if n == 2 {
			return 503
		}
		return 0
	}
	out, err := pipeline(dsn, site, srv).Sync(context.Background())
	if err != nil || out.Status != "http 503" || out.Pages != 1 || out.Stored != 2 || out.Acked != 2 || count(t, conn, "true") != 2 {
		t.Fatalf("%+v %v", out, err)
	}
	// the next run reads the rest
	site.getCode = nil
	out, err = pipeline(dsn, site, srv).Sync(context.Background())
	if err != nil || out.Status != "ok" || out.Stored != 1 || count(t, conn, "true") != 3 {
		t.Fatalf("next run: %+v %v", out, err)
	}
}

func TestSyncStopsOnAckFailure(t *testing.T) {
	conn, dsn := testConn(t)
	site, srv := newSite(t, conn, 2)
	fillSite(site)
	site.ackCode = 500
	out, err := pipeline(dsn, site, srv).Sync(context.Background())
	if err != nil || out.Status != "ack failed" || out.Pages != 1 || out.Stored != 2 || out.Acked != 0 || len(site.gets) != 1 || len(site.rows) != 5 {
		t.Fatalf("%+v %v gets %v", out, err, site.gets)
	}
	// rows stay stored; the next run reads them again, the duplicate is ignored
	site.ackCode = 0
	out, err = pipeline(dsn, site, srv).Sync(context.Background())
	if err != nil || out.Status != "ok" || out.Duplicates != 2 || out.Stored != 1 || count(t, conn, "true") != 3 {
		t.Fatalf("next run: %+v %v", out, err)
	}
}

func TestSyncAckAnswerMustBeJSON(t *testing.T) {
	conn, dsn := testConn(t)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			w.Write([]byte("<html>ok</html>"))
			return
		}
		fmt.Fprint(w, pageJSON(false, formRow()))
	}))
	defer srv.Close()
	p := &Pipeline{PGSQL: dsn, Feed: srv.URL + "/api/fixes|tok", Client: srv.Client(), Now: func() time.Time { return testNow }}
	out, err := p.Sync(context.Background())
	if err != nil || out.Status != "ack failed" || out.Acked != 0 || out.Stored != 1 {
		t.Fatalf("%+v %v", out, err)
	}
	_ = conn
}

func TestSyncPageLimit(t *testing.T) {
	conn, dsn := testConn(t)
	var mu sync.Mutex
	gets, acks := 0, 0
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodPost {
			acks++
			fmt.Fprint(w, `{"deleted":1}`)
			return
		}
		gets++
		fmt.Fprint(w, pageJSON(true, with(formRow(), "id", fmt.Sprintf("%d-0", 1000+gets), "prefix", fmt.Sprintf("47.%d.0.0/16", gets))))
	}))
	defer srv.Close()
	p := &Pipeline{PGSQL: dsn, Feed: srv.URL + "/api/fixes|tok", Client: srv.Client(), Now: func() time.Time { return testNow }}
	out, err := p.Sync(context.Background())
	if err != nil || out.Status != "page limit" || out.Pages != 100 || out.Stored != 100 || out.Acked != 100 || gets != 100 || acks != 100 || count(t, conn, "true") != 100 {
		t.Fatalf("%+v %v gets %d acks %d", out, err, gets, acks)
	}
}

func TestSyncNoProgress(t *testing.T) {
	_, dsn := testConn(t)
	gets := 0
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			fmt.Fprint(w, `{"deleted":0}`)
			return
		}
		gets++
		fmt.Fprint(w, pageJSON(true, formRow())) // always the same page
	}))
	defer srv.Close()
	p := &Pipeline{PGSQL: dsn, Feed: srv.URL + "/api/fixes|tok", Client: srv.Client(), Now: func() time.Time { return testNow }}
	out, err := p.Sync(context.Background())
	if err != nil || out.Status != "no progress" || gets != 2 || out.Pages != 2 {
		t.Fatalf("%+v %v gets %d", out, err, gets)
	}
	// an empty page that says there is more, or ids that are all unusable, also end the run
	srv2 := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"rows":[],"more":true}`)
	}))
	defer srv2.Close()
	p.Feed, p.Client = srv2.URL+"/api/fixes|tok", srv2.Client()
	if out, err = p.Sync(context.Background()); err != nil || out.Status != "no usable ids" {
		t.Fatalf("empty more: %+v %v", out, err)
	}
	srv3 := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, pageJSON(false, with(formRow(), "id", "x")))
	}))
	defer srv3.Close()
	p.Feed, p.Client = srv3.URL+"/api/fixes|tok", srv3.Client()
	if out, err = p.Sync(context.Background()); err != nil || out.Status != "no usable ids" || out.Bad[badID] != 1 || out.Acked != 0 {
		t.Fatalf("bad ids: %+v %v", out, err)
	}
}

func TestSyncFeedAnswers(t *testing.T) {
	_, dsn := testConn(t)
	for name, c := range map[string]struct {
		body   string
		status string
	}{
		"html":     {`<html>`, "not a page"},
		"too many": {`{"rows":[` + strings.Repeat(`{},`, maxRows) + `{}],"more":false}`, "too many rows"},
	} {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, c.body) }))
		p := &Pipeline{PGSQL: dsn, Feed: srv.URL + "/api/fixes|tok", Client: srv.Client(), Now: func() time.Time { return testNow }}
		out, err := p.Sync(context.Background())
		srv.Close()
		if err != nil || out.Status != c.status || out.Pages != 0 || out.Acked != 0 {
			t.Errorf("%s: %+v %v", name, out, err)
		}
	}
	// a server that is not there is a status, not a task error
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	feed, client := srv.URL+"/api/fixes|tok", srv.Client()
	srv.Close()
	out, err := (&Pipeline{PGSQL: dsn, Feed: feed, Client: client}).Sync(context.Background())
	if err != nil || out.Status != "fetch failed" {
		t.Errorf("down: %+v %v", out, err)
	}
	if js, _ := json.Marshal(out); strings.Contains(string(js), "127.0.0.1") {
		t.Errorf("output %s", js)
	}
}

func TestSyncDoesNotFollowRedirects(t *testing.T) {
	_, dsn := testConn(t)
	var hits int
	var mu sync.Mutex
	other := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
		if r.Header.Get("Authorization") != "" {
			t.Error("the token followed a redirect")
		}
		fmt.Fprint(w, pageJSON(false))
	}))
	defer other.Close()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/api/fixes", http.StatusFound)
	}))
	defer srv.Close()
	// both servers share the test certificate, so one client trusts both
	p := &Pipeline{PGSQL: dsn, Feed: srv.URL + "/api/fixes|tok", Client: srv.Client(), Now: func() time.Time { return testNow }}
	out, err := p.Sync(context.Background())
	if err != nil || out.Status != "http 302" || out.Pages != 0 {
		t.Fatalf("%+v %v", out, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if hits != 0 {
		t.Errorf("the redirect target was asked %d times", hits)
	}
}

func TestSyncCancelled(t *testing.T) {
	_, dsn := testConn(t)
	site, srv := newSite(t, nil, 2)
	fillSite(site)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := pipeline(dsn, site, srv).Sync(ctx); err == nil {
		t.Error("cancelled run did not fail")
	}
}
