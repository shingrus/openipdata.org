package threatfox

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

const fakeKey = "KEYSECRET123"

func TestNoKeySkips(t *testing.T) {
	p := &Pipeline{DataDir: t.TempDir()}
	out, err := p.Sync(context.Background(), false)
	if err != nil || out.Skipped != "no key" {
		t.Errorf("%+v %v", out, err)
	}
	if _, err := os.Stat(p.dir()); err == nil {
		t.Error("touched the data dir")
	}
}

func TestConnectErrorHidesDSN(t *testing.T) {
	for _, dsn := range []string{"s3cr3t-password", "host=h pass=s3cr3t-password x"} {
		p := &Pipeline{DataDir: t.TempDir(), PGSQL: dsn, APIKey: fakeKey}
		_, err := p.Sync(context.Background(), false)
		if err == nil || strings.Contains(err.Error(), "s3cr3t") {
			t.Errorf("%q: err = %v", dsn, err)
		}
	}
}

// downloadErr runs only the download part against a server, through downloadError.
func TestDownloadErrorsHideKeyAndURL(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "denied "+r.URL.Path, http.StatusUnauthorized)
	}))
	target := srv.URL + "/v2/files/exports/" + fakeKey + "/full.csv.zip"
	check := func(err error, want string) {
		t.Helper()
		if err == nil || err.Error() != want {
			t.Errorf("err = %v, want %q", err, want)
		}
		if err != nil && (strings.Contains(err.Error(), fakeKey) || strings.Contains(err.Error(), "127.0.0.1") || strings.Contains(err.Error(), "http")) {
			t.Errorf("error leaks the URL or key: %v", err)
		}
	}
	p := &Pipeline{DataDir: t.TempDir(), URL: target}
	os.MkdirAll(p.dir(), 0o750)
	_, err := p.fetch(context.Background())
	check(err, "ThreatFox download failed: HTTP 401")

	srv.Close() // connection refused: the Go error quotes the URL
	_, err = p.fetch(context.Background())
	check(err, "ThreatFox download failed")
}

func TestDownloadErrorKeepsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := downloadError(ctx, errors.New("Get \"https://x/"+fakeKey+"\": boom")); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
}

func TestSyncStore(t *testing.T) {
	conn, dsn := testConn(t)
	ctx := context.Background()
	body := hdr + "\n" + fill(minAddrs+500)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-Modified-Since") != "" {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		makeZipTo(t, w, map[string]string{"full.csv": body})
	}))
	defer srv.Close()
	p := &Pipeline{DataDir: t.TempDir(), PGSQL: dsn, URL: srv.URL + "/" + fakeKey}

	out, err := p.Sync(ctx, false)
	if err != nil || out.Status != "downloaded" || out.Addresses != minAddrs+500 || out.Stored != minAddrs+500 || out.Previous != 0 || out.WithFamily != out.Addresses {
		t.Fatalf("first run: %+v %v", out, err)
	}
	var n int
	var malware *string
	if err := conn.QueryRow(ctx, `SELECT count(*), min(malware) FROM public.botnet_c2_servers`).Scan(&n, &malware); err != nil || n != minAddrs+500 || malware == nil || *malware != "Cobalt Strike" {
		t.Fatalf("table: %d %v %v", n, malware, err)
	}
	out, err = p.Sync(ctx, false)
	if err != nil || out.Status != "cached" || out.Previous != minAddrs+500 || out.Stored != minAddrs+500 {
		t.Fatalf("second run: %+v %v", out, err)
	}

	// a much smaller list is refused, force replaces it
	small := hdr + "\n" + fill(minAddrs)
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { makeZipTo(t, w, map[string]string{"full.csv": small}) })
	os.Remove(p.zipPath())
	os.Remove(p.zipPath() + ".etag")
	if _, err = p.Sync(ctx, false); !errors.Is(err, ErrShrink) {
		t.Fatalf("shrink: %v", err)
	}
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM public.botnet_c2_servers`).Scan(&n); err != nil || n != minAddrs+500 {
		t.Errorf("table after refusal: %d %v", n, err)
	}
	out, err = p.Sync(ctx, true)
	if err != nil || out.Stored != minAddrs || out.Previous != minAddrs+500 {
		t.Fatalf("force: %+v %v", out, err)
	}

	// an unusable file is removed with its etag and the table stays
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("<html>")) })
	os.Remove(p.zipPath())
	if _, err = p.Sync(ctx, false); !errors.Is(err, ErrUnusable) {
		t.Fatalf("unusable: %v", err)
	}
	if _, statErr := os.Stat(p.zipPath()); statErr == nil {
		t.Error("unusable file kept")
	}
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM public.botnet_c2_servers`).Scan(&n); err != nil || n != minAddrs {
		t.Errorf("table after unusable: %d %v", n, err)
	}
}

func rateServer(t *testing.T, codes ...int) (*Pipeline, *int) {
	t.Helper()
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c := codes[min(calls, len(codes)-1)]
		calls++
		if c != 200 {
			http.Error(w, "x", c)
			return
		}
		makeZipTo(t, w, map[string]string{"full.csv": "a"})
	}))
	t.Cleanup(srv.Close)
	p := &Pipeline{DataDir: t.TempDir(), URL: srv.URL + "/" + fakeKey}
	os.MkdirAll(p.dir(), 0o750)
	return p, &calls
}

func TestFetchRetryRecovers(t *testing.T) {
	p, calls := rateServer(t, 429, 200)
	var waits []time.Duration
	p.Sleep = func(_ context.Context, d time.Duration) error { waits = append(waits, d); return nil }
	retries := 0
	st, err := p.fetchRetry(context.Background(), &retries)
	if err != nil || st != "downloaded" || retries != 1 || *calls != 2 || len(waits) != 1 || waits[0] != time.Minute {
		t.Fatalf("%q %v retries=%d calls=%d waits=%v", st, err, retries, *calls, waits)
	}
}

func TestFetchRetryGivesUp(t *testing.T) {
	p, calls := rateServer(t, 429)
	var waits []time.Duration
	p.Sleep = func(_ context.Context, d time.Duration) error { waits = append(waits, d); return nil }
	retries := 0
	_, err := p.fetchRetry(context.Background(), &retries)
	if !errors.Is(err, errRateLimited) || retries != 3 || *calls != 4 {
		t.Fatalf("%v retries=%d calls=%d", err, retries, *calls)
	}
	if len(waits) != 3 || waits[0] != time.Minute || waits[1] != 5*time.Minute || waits[2] != 10*time.Minute {
		t.Errorf("waits = %v", waits)
	}
}

func TestFetchRetryOtherErrorFails(t *testing.T) {
	p, calls := rateServer(t, 500)
	p.Sleep = func(context.Context, time.Duration) error { t.Error("slept"); return nil }
	retries := 0
	_, err := p.fetchRetry(context.Background(), &retries)
	if err == nil || err.Error() != "ThreatFox download failed: HTTP 500" || *calls != 1 || retries != 0 {
		t.Fatalf("%v calls=%d", err, *calls)
	}
}

func TestFetchRetryCancelDuringWait(t *testing.T) {
	p, _ := rateServer(t, 429)
	ctx, cancel := context.WithCancel(context.Background())
	p.Sleep = func(ctx context.Context, d time.Duration) error { cancel(); return sleepCtx(ctx, d) }
	retries := 0
	if _, err := p.fetchRetry(ctx, &retries); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
}
