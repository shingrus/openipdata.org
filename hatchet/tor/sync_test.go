package tor

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func TestSync(t *testing.T) {
	conn, dsn := testConn(t)
	ctx := context.Background()
	body := doc("2026-11-28 19:00:00", fill(minRelays)+`,{"or_addresses":["46.5.5.5:443"],"flags":["Exit"]}`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-Modified-Since") != "" {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Last-Modified", time.Date(2026, 11, 28, 19, 0, 5, 0, time.UTC).Format(http.TimeFormat))
		w.Write([]byte(body))
	}))
	defer srv.Close()
	now := time.Date(2026, 11, 28, 19, 30, 0, 0, time.UTC)
	p := &Pipeline{DataDir: t.TempDir(), PGSQL: dsn, URL: srv.URL, Now: func() time.Time { return now }}

	out, err := p.Sync(ctx)
	if err != nil || out.Status != "downloaded" || out.Relays != minRelays+1 || out.Exits != 1 || out.Inserted != minRelays+1 || out.Stored != minRelays+1 {
		t.Fatalf("first run: %+v %v", out, err)
	}
	out, err = p.Sync(ctx)
	if err != nil || out.Status != "cached" || out.Inserted != 0 || out.Updated != 0 || out.Stored != minRelays+1 {
		t.Fatalf("second run: %+v %v", out, err)
	}

	// a list older than 6 hours changes nothing
	p.Now = func() time.Time { return now.Add(7 * time.Hour) }
	out, err = p.Sync(ctx)
	if err != nil || out.Skipped != "stale list" || out.Inserted != 0 {
		t.Fatalf("stale run: %+v %v", out, err)
	}

	// an unusable file is removed with its etag, and the table stays
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("<html>")) })
	os.Remove(p.listPath())
	_, err = p.Sync(ctx)
	if err == nil || !strings.Contains(err.Error(), "unusable") {
		t.Fatalf("unusable run: %v", err)
	}
	if _, statErr := os.Stat(p.listPath()); statErr == nil {
		t.Error("unusable file kept")
	}
	var n int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM public.tor_relays`).Scan(&n); err != nil || n != minRelays+1 {
		t.Errorf("table after unusable run: %d %v", n, err)
	}
}
