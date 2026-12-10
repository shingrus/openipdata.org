package forumspam

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var testNow = time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)

// filler gives n distinct public addresses with 1 report, so a sample reaches minAddrs.
func filler(n int) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, "\"60.%d.%d.%d\",\"1\",\"2026-11-20 10:00:00\"\n", i/65536, i/256%256, i%256)
	}
	return b.String()
}

// The sample has the lines of the live file of 2026-12-04 with documentation addresses (all
// non-public), so they are counted and dropped.
func TestParseSampleFormat(t *testing.T) {
	b, err := os.ReadFile("testdata/listed-sample.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parseList(strings.NewReader(string(b)), testNow); !errors.Is(err, ErrUnusable) {
		t.Fatalf("small sample: %v", err)
	}
	l, err := parseList(strings.NewReader(string(b)+filler(minAddrs)), testNow)
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Rows) != minAddrs || l.Bad["not_public"] != 7 || len(l.Bad) != 1 || l.Lines != minAddrs+7 {
		t.Errorf("rows %d lines %d bad %v", len(l.Rows), l.Lines, l.Bad)
	}
}

func TestParseRows(t *testing.T) {
	in := strings.Join([]string{
		`"45.1.1.1","1","2026-11-17 05:22:31"`,
		`"45.1.1.2","5000000","2026-11-17 05:22:31"`, // clamped
		`"45.1.1.3","2","2026-12-05 11:00:00"`,       // a day ahead, still inside the limit
		`"45.1.1.4","2","2026-12-05 12:00:01"`,       // too far ahead
		`"45.1.1.5","0","2026-11-17 05:22:31"`,
		`"45.1.1.6","x","2026-11-17 05:22:31"`,
		`"45.1.1.7","1","yesterday"`,
		`"45.1.1.8","1"`,
		`"45.1.1.9","1","2026-11-17 05:22:31","extra"`,
		`"nonsense","1","2026-11-17 05:22:31"`,
		`"10.0.0.1","1","2026-11-17 05:22:31"`,
		`"fe80::1%eth0","1","2026-11-17 05:22:31"`,
		`"2a00:1450::5","4","2026-11-17 05:22:31"`, // an IPv6 row is accepted
		`"::ffff:45.1.1.20","3","2026-11-10 00:00:00"`,
		`"45.1.1.20","7","2026-11-09 00:00:00"`, // repeated: the larger count, the newer time
		`"45.1.1.21","7","2026-11-09 00:00:00"`,
		`"45.1.1.21","2","2026-11-18 00:00:00"`,
		strings.Repeat("1", maxLine+1),
		"", "  ",
	}, "\n") + "\n" + filler(minAddrs)
	l, err := parseList(strings.NewReader(in), testNow)
	if err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]int{"line_too_long": 1, "fields": 2, "address": 2, "not_public": 1, "reports": 2, "time": 2} {
		if l.Bad[k] != want {
			t.Errorf("bad[%s] = %d, want %d (%v)", k, l.Bad[k], want, l.Bad)
		}
	}
	by := map[netip.Addr]Row{}
	for _, r := range l.Rows {
		by[r.Addr] = r
	}
	if r := by[netip.MustParseAddr("45.1.1.2")]; r.Reports != maxReports || l.Clamped != 1 {
		t.Errorf("clamp: %+v %d", r, l.Clamped)
	}
	if _, ok := by[netip.MustParseAddr("45.1.1.3")]; !ok {
		t.Error("45.1.1.3 missing")
	}
	if r := by[netip.MustParseAddr("2a00:1450::5")]; r.Reports != 4 {
		t.Errorf("ipv6: %+v", r)
	}
	if v4, v6 := countFamilies(l.Rows); v6 != 1 || v4 != len(l.Rows)-1 {
		t.Errorf("families: %d IPv4, %d IPv6", v4, v6)
	}
	if r := by[netip.MustParseAddr("45.1.1.20")]; r.Reports != 7 || !r.LastSeen.Equal(time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("repeat: %+v", r)
	}
	if r := by[netip.MustParseAddr("45.1.1.21")]; r.Reports != 7 || !r.LastSeen.Equal(time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("repeat 2: %+v", r)
	}
	for i := 1; i < len(l.Rows); i++ {
		if !l.Rows[i-1].Addr.Less(l.Rows[i].Addr) {
			t.Fatal("rows not sorted")
		}
	}
}

func TestParseUnusable(t *testing.T) {
	for name, in := range map[string]string{"empty": "", "below the minimum": filler(minAddrs - 1)} {
		if _, err := parseList(strings.NewReader(in), testNow); !errors.Is(err, ErrUnusable) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := parseList(strings.NewReader(strings.Repeat("x\n", maxLines+1)), testNow); !errors.Is(err, ErrUnusable) {
		t.Errorf("too many lines: %v", err)
	}
}

func writeZip(t *testing.T, files map[string]string) string {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range files {
		f, _ := zw.Create(name)
		f.Write([]byte(body))
	}
	zw.Close()
	path := filepath.Join(t.TempDir(), "x.zip")
	if err := os.WriteFile(path, buf.Bytes(), 0o640); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestParseSavedZip(t *testing.T) {
	good := writeZip(t, map[string]string{"listed_ip_30_ipv46_all.txt": filler(minAddrs)})
	if l, err := parseSaved(good, testNow); err != nil || len(l.Rows) != minAddrs {
		t.Fatalf("good: %v", err)
	}
	notZip := filepath.Join(t.TempDir(), "n.zip")
	os.WriteFile(notZip, []byte("not a zip"), 0o640)
	for name, path := range map[string]string{
		"not a zip":  notZip,
		"no entry":   writeZip(t, map[string]string{"readme.md": "x"}),
		"too few":    writeZip(t, map[string]string{"a.txt": filler(5)}),
		"empty file": writeZip(t, map[string]string{"a.txt": ""}),
	} {
		if _, err := parseSaved(path, testNow); !errors.Is(err, ErrUnusable) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestCapReader(t *testing.T) {
	cr := &capReader{r: strings.NewReader(strings.Repeat("a", 100)), left: 50}
	b := make([]byte, 200)
	var total int
	var err error
	for err == nil {
		var n int
		n, err = cr.Read(b)
		total += n
	}
	if !errors.Is(err, ErrUnusable) || total > 51 {
		t.Errorf("total %d err %v", total, err)
	}
}

func TestConnectErrorHidesDSN(t *testing.T) {
	for _, dsn := range []string{"s3cr3t-password", "host=h pass=s3cr3t-password x"} {
		p := &Pipeline{DataDir: t.TempDir(), PGSQL: dsn}
		_, err := p.Sync(context.Background(), false)
		if err == nil || strings.Contains(err.Error(), "s3cr3t") {
			t.Errorf("%q: err = %v", dsn, err)
		}
	}
}
