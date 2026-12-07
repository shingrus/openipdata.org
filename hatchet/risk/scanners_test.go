package risk

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// zipOf makes a zip from name -> text, in the order of the names given.
func zipOf(t *testing.T, names []string, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, n := range names {
		w, err := zw.Create(n)
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte(files[n]))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// scannerFixture has 22 usable names (one /24 each, 9.<i>.0.0/24, plus a /16 for "big") and the
// entries the rules ignore or count.
func scannerFixture(t *testing.T) []byte {
	files := map[string]string{}
	var names []string
	put := func(n, text string) {
		names = append(names, n)
		files[n] = text
	}
	put("scan-main/README.md", "x")
	put("scan-main/cidr/", "")
	for i := 1; i <= 21; i++ {
		put(fmt.Sprintf("scan-main/cidr/s%02d_v4.txt", i), fmt.Sprintf("9.%d.0.0/24\n", i))
	}
	put("scan-main/cidr/big_v4.txt", "# a comment\n\n15.0.0.0/8\n11.0.0.0/16\n192.0.2.1\n12.0.0.0/7\n12.0.0.1/24\nnot-an-ip\n9.1.0.0/24\n")
	put("scan-main/cidr/big_v6.txt", "2602:80d:1000::/48\n2602::/16\n2001:4860:4860::8888\n::ffff:9.9.9.9/128\n")
	put("scan-main/cidr/shodan_v4.txt", "13.0.0.5\n")
	put("scan-main/cidr/shodan_v6.txt", "")
	put("scan-main/cidr/a-shodan_v4.txt", "13.0.0.5\n")    // the smaller slug wins the address
	put("scan-main/cidr/fofa_v4.txt", "14.0.0.0/24\n")     // left out
	put("scan-main/cidr/other_v4.txt", "14.0.1.0/24\n")    // left out
	put("scan-main/cidr/Bad_Name_v4.txt", "14.0.2.0/24\n") // not a slug
	put("scan-main/cidr/"+strings.Repeat("a", 33)+"_v4.txt", "14.0.3.0/24\n")
	put("scan-main/cidr/inactive/old_v4.txt", "14.0.4.0/24\n") // deeper
	put("scan-main/inactive/old_v4.txt", "14.0.5.0/24\n")      // not cidr/
	put("scan-main/cidr/x.nft", "14.0.6.0/24\n")
	put("scan-main/cidr/noext", "14.0.7.0/24\n")
	put("other-top/cidr/zzz_v4.txt", "14.0.8.0/24\n") // another top directory
	put("cidr/nope_v4.txt", "14.0.9.0/24\n")
	return zipOf(t, names, files)
}

func TestParseScannerZip(t *testing.T) {
	s, err := parseScannerZip(scannerFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	// 21 s## names, big, shodan, a-shodan
	if len(s.names) != 24 || s.left != 2 || s.badName != 2 {
		t.Errorf("names %d left %d badName %d", len(s.names), s.left, s.badName)
	}
	// bad lines: 12.0.0.0/7 (too broad), 12.0.0.1/24 (host bits), not-an-ip, 2602::/16 (too broad),
	// ::ffff:9.9.9.9/128 (mapped), 192.0.2.1 (not public) = 6
	if s.bad != 6 {
		t.Errorf("bad %d", s.bad)
	}
	for _, want := range []struct{ p, slug string }{
		{"9.5.0.0/24", "s05"}, {"11.0.0.0/16", "big"}, {"15.0.0.0/8", "big"}, {"2602:80d:1000::/48", "big"}, {"2001:4860:4860::8888/128", "big"}, {"13.0.0.5/32", "a-shodan"},
	} {
		if got := s.slugOf[netip.MustParsePrefix(want.p)]; got != want.slug {
			t.Errorf("%s: %q", want.p, got)
		}
	}
	// the same prefix under two names: the smaller slug, whatever the order
	if got := s.slugOf[netip.MustParsePrefix("9.1.0.0/24")]; got != "big" {
		t.Errorf("9.1.0.0/24: %q", got)
	}
	for _, p := range []string{"14.0.0.0/24", "14.0.1.0/24", "14.0.2.0/24", "14.0.4.0/24", "14.0.5.0/24", "14.0.6.0/24", "14.0.7.0/24", "14.0.8.0/24", "14.0.9.0/24", "12.0.0.0/7", "12.0.0.0/24"} {
		if _, ok := s.slugOf[netip.MustParsePrefix(p)]; ok {
			t.Errorf("%s is in the set", p)
		}
	}
	rows := s.rows()
	if len(rows) != len(s.slugOf) || rows[0].kind != "scanner" {
		t.Errorf("rows %d", len(rows))
	}
}

func TestParseScannerZipNotTheFile(t *testing.T) {
	few := map[string]string{}
	var names []string
	for i := 0; i < 19; i++ {
		n := fmt.Sprintf("t/cidr/s%02d_v4.txt", i)
		names = append(names, n)
		few[n] = fmt.Sprintf("9.%d.0.0/16\n", i)
	}
	if _, err := parseScannerZip(zipOf(t, names, few)); err != errNotScannerFile {
		t.Errorf("19 names: %v", err)
	}
	small := map[string]string{}
	names = nil
	for i := 0; i < 25; i++ {
		n := fmt.Sprintf("t/cidr/s%02d_v4.txt", i)
		names = append(names, n)
		small[n] = fmt.Sprintf("9.%d.0.0/27\n", i) // 32 addresses each: 800 in all
	}
	if _, err := parseScannerZip(zipOf(t, names, small)); err != errNotScannerFile {
		t.Errorf("few addresses: %v", err)
	}
	if _, err := parseScannerZip([]byte("not a zip")); err == nil || !isZipError(err) {
		t.Errorf("not a zip: %v", err)
	}
	// too many entries
	many := map[string]string{}
	names = nil
	for i := 0; i <= maxScannerEntries; i++ {
		n := fmt.Sprintf("t/x%d", i)
		names = append(names, n)
		many[n] = ""
	}
	if _, err := parseScannerZip(zipOf(t, names, many)); err != errNotScannerFile {
		t.Errorf("many entries: %v", err)
	}
	// one entry over the limit
	if _, err := parseScannerZip(zipOf(t, []string{"t/cidr/big_v4.txt"}, map[string]string{"t/cidr/big_v4.txt": strings.Repeat("9.0.0.0/24\n", maxScannerEntry/10)})); err != errNotScannerFile {
		t.Errorf("big entry: %v", err)
	}
}

func scannerPipe(t *testing.T, now *time.Time, url string) *Pipeline {
	return &Pipeline{DataDir: t.TempDir(), ScannerURL: url, Now: func() time.Time { return *now }}
}

func TestReadScanners(t *testing.T) {
	var hits atomic.Int64
	var fail atomic.Bool
	body := scannerFixture(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if fail.Load() {
			http.Error(w, "no", http.StatusInternalServerError)
			return
		}
		w.Write(body)
	}))
	defer srv.Close()
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	p := scannerPipe(t, &now, srv.URL)
	res, err := p.readScanners(context.Background())
	if err != nil || res.Names != 24 || res.Left != 2 || res.BadNames != 2 || res.Bad != 6 || res.V4 == 0 || res.V6 != 2 || len(res.Rows) != res.V4+res.V6 || res.Reason != "" {
		t.Fatalf("%+v %v", res, err)
	}
	if hits.Load() != 1 {
		t.Errorf("hits %d", hits.Load())
	}
	// confirmed within 12 hours: not fetched again
	now = now.Add(time.Hour)
	if _, err := p.readScanners(context.Background()); err != nil || hits.Load() != 1 {
		t.Errorf("fresh: %v %d", err, hits.Load())
	}
	// a failed fetch: the saved copy stands in while it is young
	now = now.Add(24 * time.Hour)
	fail.Store(true)
	if res, err = p.readScanners(context.Background()); err != nil || res.Names != 24 {
		t.Errorf("saved copy: %+v %v", res, err)
	}
	// too old to stand in: the source is left out, no error
	now = now.Add(botMaxAge + time.Hour)
	if res, err = p.readScanners(context.Background()); err != nil || res.Names != 0 || res.Reason != "fetch failed" || len(res.Rows) != 0 {
		t.Errorf("old copy: %+v %v", res, err)
	}
}

func TestReadScannersBadFileKeepsSavedCopy(t *testing.T) {
	var bad atomic.Bool
	good := scannerFixture(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if bad.Load() {
			w.Write([]byte("<html>moved</html>"))
			return
		}
		w.Write(good)
	}))
	defer srv.Close()
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	p := scannerPipe(t, &now, srv.URL)
	if res, err := p.readScanners(context.Background()); err != nil || res.Names != 24 {
		t.Fatalf("%+v %v", res, err)
	}
	now = now.Add(13 * time.Hour)
	bad.Store(true)
	res, err := p.readScanners(context.Background())
	if err != nil || res.Names != 24 {
		t.Errorf("not the file, a saved copy: %+v %v", res, err)
	}
	if b, _ := os.ReadFile(p.scannerPath()); !bytes.Equal(b, good) {
		t.Error("the saved copy was not put back")
	}
	// no saved copy: left out
	p2 := scannerPipe(t, &now, srv.URL)
	if res, err = p2.readScanners(context.Background()); err != nil || res.Names != 0 || res.Reason != "not the file" {
		t.Errorf("no copy: %+v %v", res, err)
	}
	if _, err := os.Stat(p2.scannerPath()); err == nil {
		t.Error("a bad file was kept")
	}
	// the off setting
	if res, err = (&Pipeline{DataDir: t.TempDir(), ScannerURL: "-"}).readScanners(context.Background()); err != nil || res.Reason != "off" {
		t.Errorf("off: %+v %v", res, err)
	}
}

func TestReadScannersCancelled(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(scannerFixture(t)) }))
	defer srv.Close()
	now := time.Now()
	p := scannerPipe(t, &now, srv.URL)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := p.readScanners(ctx); err == nil {
		t.Error("cancelled: no error")
	}
}
