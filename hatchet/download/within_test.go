package download

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestWithin(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		if hits > 1 {
			http.Error(w, "down", http.StatusInternalServerError)
			return
		}
		w.Write([]byte("45.1.1.1\n"))
	}))
	defer srv.Close()
	path := t.TempDir() + "/f.txt"
	now := time.Date(2026, 11, 28, 19, 0, 0, 0, time.UTC)
	logf := func(string, ...any) {}
	within := func(at time.Time) (string, error) {
		return Within(context.Background(), srv.Client(), srv.URL, path, at, 5*time.Hour+30*time.Minute, 7*24*time.Hour, logf, "x")
	}
	if st, err := within(now); err != nil || st != "downloaded" {
		t.Fatalf("first: %q %v", st, err)
	}
	// within the ask interval no request is made
	if st, err := within(now.Add(5 * time.Hour)); err != nil || st != "recent" || hits != 1 {
		t.Fatalf("recent: %q %v hits=%d", st, err, hits)
	}
	// a failed fetch uses the saved copy while it is younger than 7 days, then fails
	if st, err := within(now.Add(24 * time.Hour)); err != nil || st != "saved copy" {
		t.Fatalf("saved copy: %q %v", st, err)
	}
	if _, err := within(now.Add(8 * 24 * time.Hour)); !errors.Is(err, ErrFetchFailed) {
		t.Fatalf("an old copy stood in: %v", err)
	}
	RemoveCopy(path)
}

func TestWithinLocalErrorFailsAndStatsCheckedAt(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("x")) }))
	defer srv.Close()
	dir := t.TempDir()
	now := time.Date(2026, 11, 28, 19, 0, 0, 0, time.UTC)
	logf := func(string, ...any) {}
	// the directory of the file does not exist: a local error, not a failed fetch
	_, err := Within(context.Background(), srv.Client(), srv.URL, dir+"/missing/f.txt", now, time.Hour, time.Hour, logf, "x")
	var le *LocalError
	if !errors.As(err, &le) || errors.Is(err, ErrFetchFailed) {
		t.Fatalf("err = %v", err)
	}
	path := dir + "/f.txt"
	if _, ok := CheckedAt(path); ok {
		t.Error("stamp before a fetch")
	}
	if _, err := Within(context.Background(), srv.Client(), srv.URL, path, now, time.Hour, time.Hour, logf, "x"); err != nil {
		t.Fatal(err)
	}
	if at, ok := CheckedAt(path); !ok || !at.Equal(now) {
		t.Errorf("CheckedAt = %v %v", at, ok)
	}
}
