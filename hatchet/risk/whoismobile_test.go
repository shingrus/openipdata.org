package risk

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func scanAll(t *testing.T, text string) (res whoisScan, got [][3]uint32) {
	t.Helper()
	res, err := scanInetnums(strings.NewReader(text), nil, func(s, e uint32, m bool) {
		v := uint32(0)
		if m {
			v = 1
		}
		got = append(got, [3]uint32{s, e, v})
	})
	if err != nil {
		t.Fatal(err)
	}
	return res, got
}

func ip4(a, b, c, d int) uint32 { return uint32(a)<<24 | uint32(b)<<16 | uint32(c)<<8 | uint32(d) }

func TestScanInetnums(t *testing.T) {
	long := "descr:          " + strings.Repeat("x", 5000)
	text := strings.Join([]string{
		"% comment", "# comment", "",
		"aut-num:        AS1", "netname:        MOBILE", "", // not an inetnum: ignored whole
		"inetnum:        20.1.0.0 - 20.1.255.255", "netname:        FOO-LTE", "# a comment inside", "descr:          plain", "",
		"inetnum:        20.2.0.0 - 20.2.255.255", "netname:        BAR", long, "descr:          Mobile", "country:        DE", "",
		"inetnum:        20.3.0.1 - 20.3.0.0", "netname:        BAD-LTE", "", // end before start
		"inetnum:        nonsense", "netname:        BAD-LTE", "",
		"inetnum:        20.4.0.0 - 20.4.255.255\r", "netname:        NOLF-4G\r", "",
		"inetnum:        20.5.0.0 - 20.5.255.255", "descr:          cellular", // torn: no blank line, no newline
	}, "\n")
	text = strings.TrimSuffix(text, "\n")
	res, got := scanAll(t, text)
	want := [][3]uint32{
		{ip4(20, 1, 0, 0), ip4(20, 1, 255, 255), 1},
		{ip4(20, 2, 0, 0), ip4(20, 2, 255, 255), 0}, // descr "Mobile" alone is not enough
		{ip4(20, 4, 0, 0), ip4(20, 4, 255, 255), 1},
		{ip4(20, 5, 0, 0), ip4(20, 5, 255, 255), 1},
	}
	if !slices.Equal(got, want) {
		t.Errorf("got %v want %v", got, want)
	}
	if res.Objects != 4 || res.BadRange != 2 || res.LongLine != 1 {
		t.Errorf("%+v", res)
	}
}

// classify scans one /16 object with the given netname and descr lines.
func classify(t *testing.T, netname string, descr ...string) bool {
	t.Helper()
	text := "inetnum: 20.1.0.0 - 20.1.255.255\nnetname: " + netname + "\n"
	for _, d := range descr {
		text += "descr: " + d + "\n"
	}
	_, got := scanAll(t, text)
	if len(got) != 1 {
		t.Fatalf("%q: %v", text, got)
	}
	return got[0][2] == 1
}

func TestWhoisClassification(t *testing.T) {
	for _, c := range []struct {
		name    string
		netname string
		descr   []string
		want    bool
	}{
		{"netname word", "ACME-LTE-POOL", nil, true},
		{"netname mobile", "MOBILE", nil, true},
		{"descr tech word", "ACME", []string{"3G data network"}, true},
		{"descr mobile only", "ACME", []string{"China Mobile"}, false},
		{"fix word", "ACME-LTE", []string{"fiber to the home"}, false},
		{"fix in netname", "LTE-HOSTING", nil, false},
		{"mobile broadband", "MOBILE-BROADBAND", nil, true},
		{"descr mobile broadband is not enough", "ACME", []string{"Mobile Broadband"}, false},
		{"mbb", "ACME-MBB", []string{"broadband"}, true},
		{"broadband alone", "ACME", []string{"LTE broadband"}, false},
		{"no word", "ACME-NET", []string{"customers"}, false},
		{"case and digits", "acme-4G-x", nil, true},
		{"4gx is not 4g", "ACME-4GX", nil, false},
	} {
		if got := classify(t, c.netname, c.descr...); got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
	// descr text past the cap is not read
	text := "inetnum: 20.1.0.0 - 20.1.255.255\nnetname: ACME\ndescr: " + strings.Repeat("a ", 1500) + " lte\n"
	if _, got := scanAll(t, text); got[0][2] != 0 {
		t.Error("text after the descr cap counted")
	}
}

func TestWhoisOwners(t *testing.T) {
	obj := func(a, b, c int, bits int, mobile bool, reg uint8) whoisObj {
		return whoisObj{start: ip4(a, b, c, 0), size: 1 << (32 - bits), mobile: mobile, registry: reg}
	}
	objs := []whoisObj{
		obj(20, 1, 0, 16, true, 0),  // mobile /16
		obj(20, 1, 5, 24, false, 1), // non-mobile /24 inside: removes that /24
		obj(20, 2, 0, 16, false, 0), // non-mobile /16
		obj(20, 2, 8, 22, true, 2),  // mobile /22 inside: 4 /24s
		obj(20, 3, 0, 16, false, 0), // big mobile, not mobile by size: owns but is not mobile
		obj(10, 0, 0, 16, true, 0),  // private: counted raw, not public
	}
	objs[4].mobile = false
	res := whoisOwners(objs)
	if res.Raw != 255+4+256 || len(res.Nets) != 255+4 {
		t.Errorf("raw %d nets %d", res.Raw, len(res.Nets))
	}
	if res.ByRegistry != [3]int{255 + 256, 0, 4} || res.MobileObjects != 3 {
		t.Errorf("%+v", res)
	}
	has := func(a, b, c int) bool { return slices.Contains(res.Nets, ip4(a, b, c, 0)>>8) }
	if has(20, 1, 5) || !has(20, 1, 4) || !has(20, 1, 6) || !has(20, 2, 8) || !has(20, 2, 11) || has(20, 2, 12) || has(20, 2, 7) || has(20, 3, 0) {
		t.Error("ownership")
	}
	// the same range twice: a non-mobile duplicate wins
	dup := whoisOwners([]whoisObj{obj(20, 1, 0, 24, true, 0), obj(20, 1, 0, 24, false, 1)})
	if dup.Raw != 0 {
		t.Errorf("duplicate: %+v", dup)
	}
}

func TestAddWhoisMobile(t *testing.T) {
	have := []inputRow{
		{prefix: netip.MustParsePrefix("20.1.0.0/24"), kind: "connection", value: "residential"},
		{prefix: netip.MustParsePrefix("20.1.1.0/24"), kind: "connection", value: "business"},
	}
	added := addWhoisMobile(have, []uint32{ip4(20, 1, 0, 0) >> 8, ip4(20, 1, 1, 0) >> 8, ip4(20, 1, 2, 0) >> 8})
	if len(added) != 1 || added[0].prefix.String() != "20.1.2.0/24" || added[0].kind != "connection" || added[0].value != "mobile" {
		t.Errorf("%+v", added)
	}
	if got := addWhoisMobile(nil, []uint32{1}); len(got) != 1 {
		t.Errorf("no PTR rows: %+v", got)
	}
}

func gz(t *testing.T, text string) []byte {
	t.Helper()
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	w.Write([]byte(text))
	w.Close()
	return b.Bytes()
}

// whoisFixture is a tiny dump: n mobile /24s (a /16 of 20.<oct>.0.0) and one other object.
func whoisFixture(oct int) string {
	return fmt.Sprintf("inetnum: 20.%d.0.0 - 20.%d.255.255\nnetname: ACME-LTE\n\ninetnum: 21.0.0.0 - 21.0.255.255\nnetname: PLAIN\n\n", oct, oct)
}

func lowerWhoisMinimums(t *testing.T) {
	o, m := whoisMinObjects, whoisMinMobile
	whoisMinObjects, whoisMinMobile = 2, 200
	t.Cleanup(func() { whoisMinObjects, whoisMinMobile = o, m })
}

func whoisPipeline(t *testing.T, srv *httptest.Server, now time.Time) *Pipeline {
	p := &Pipeline{DataDir: t.TempDir(), Client: srv.Client(), Now: func() time.Time { return now }}
	p.WhoisURLs = map[string]string{"ripe": srv.URL + "/ripe", "apnic": srv.URL + "/apnic", "afrinic": srv.URL + "/afrinic"}
	return p
}

func TestReadWhoisMobileCache(t *testing.T) {
	lowerWhoisMinimums(t)
	var hits atomic.Int32
	body := map[string][]byte{"/ripe": gz(t, whoisFixture(1)), "/apnic": gz(t, whoisFixture(2)), "/afrinic": gz(t, whoisFixture(3))}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		b, ok := body[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Write(b)
	}))
	defer srv.Close()
	p := whoisPipeline(t, srv, time.Now())
	p.Now = time.Now
	ctx := context.Background()
	r, err := p.readWhoisMobile(ctx)
	if err != nil || r.Status != "downloaded" || len(r.Nets) != 3*256 || r.Objects != 6 || r.MobileObjects != 3 {
		t.Fatalf("first: %+v err %v", r, err)
	}
	// unchanged dumps: the cache is used (marked by a number the parse cannot give)
	files := []whoisFile{}
	for i, d := range whoisDumps {
		info, _ := os.Stat(p.whoisPath(d.id))
		files = append(files, whoisFile{path: p.whoisPath(d.id), size: info.Size(), mtime: info.ModTime().UnixNano(), registry: uint8(i)})
	}
	marked := r
	marked.Objects = 999
	if err := writeWhoisCache(p.whoisCachePath(), whoisKey(files), marked); err != nil {
		t.Fatal(err)
	}
	before := hits.Load()
	r, err = p.readWhoisMobile(ctx)
	if err != nil || r.Objects != 999 || r.Status != "recent" || len(r.Nets) != 3*256 {
		t.Errorf("cache not used: %+v err %v", r, err)
	}
	if hits.Load() != before {
		t.Error("a recent dump was asked again")
	}
	// a changed dump: recomputed
	if err := os.WriteFile(p.whoisPath("apnic"), gz(t, whoisFixture(2)+whoisFixture(4)), 0o640); err != nil {
		t.Fatal(err)
	}
	r, err = p.readWhoisMobile(ctx)
	if err != nil || r.Objects == 999 || len(r.Nets) != 4*256 {
		t.Errorf("not recomputed: %+v err %v", r, err)
	}
	// a cache older than 14 days is not used: with unchanged dumps the result is recomputed
	old := time.Now().Add(-whoisCacheMaxAge - time.Hour)
	marked.Objects = 999
	files[1].size, files[1].mtime = func() (int64, int64) {
		i, _ := os.Stat(p.whoisPath("apnic"))
		return i.Size(), i.ModTime().UnixNano()
	}()
	writeWhoisCache(p.whoisCachePath(), whoisKey(files), marked)
	os.Chtimes(p.whoisCachePath(), old, old)
	if r, err = p.readWhoisMobile(ctx); err != nil || r.Objects == 999 {
		t.Errorf("old cache used: %+v err %v", r, err)
	}
}

func TestReadWhoisMobileSkipped(t *testing.T) {
	lowerWhoisMinimums(t)
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	var logs []string
	p := whoisPipeline(t, srv, time.Now())
	p.Progress = func(s string) { logs = append(logs, s) }
	r, err := p.readWhoisMobile(context.Background())
	if err != nil || r.Status != "skipped" || len(r.Nets) != 0 {
		t.Fatalf("%+v err %v", r, err)
	}
	for _, l := range logs {
		if strings.Contains(l, srv.URL) {
			t.Errorf("a log line has the URL: %q", l)
		}
	}
	// one dump fails and there is no cache: skipped, not a partial answer
	good := gz(t, whoisFixture(1))
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/afrinic" {
			http.NotFound(w, r)
			return
		}
		w.Write(good)
	}))
	defer srv2.Close()
	p2 := whoisPipeline(t, srv2, time.Now())
	if r, err := p2.readWhoisMobile(context.Background()); err != nil || r.Status != "skipped" {
		t.Errorf("one dump missing: %+v err %v", r, err)
	}
	// the files are not dumps: skipped and removed
	srv3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("not gzip")) }))
	defer srv3.Close()
	p3 := whoisPipeline(t, srv3, time.Now())
	if r, err := p3.readWhoisMobile(context.Background()); err != nil || r.Status != "skipped" {
		t.Errorf("garbage: %+v err %v", r, err)
	}
	if _, err := os.Stat(p3.whoisPath("ripe")); err == nil {
		t.Error("a bad dump was kept")
	}
	// too few mobile /24s: not the data
	whoisMinMobile = 100000
	p4 := whoisPipeline(t, srv2, time.Now())
	if r, _ := p4.readWhoisMobile(context.Background()); r.Status != "skipped" {
		t.Errorf("too few: %+v", r)
	}
}

func TestWhoisCacheRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c")
	r := whoisResult{Nets: []uint32{1, 5, 1 << 23}, Objects: 7, Used: 5, MobileObjects: 2, Raw: 4, ByRegistry: [3]int{1, 2, 1}}
	if err := writeWhoisCache(path, "k", r); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	got, ok := readWhoisCache(path, "k", now, time.Hour)
	if !ok || !slices.Equal(got.Nets, r.Nets) || got.Objects != 7 || got.Raw != 4 || got.ByRegistry != r.ByRegistry {
		t.Errorf("%+v %v", got, ok)
	}
	if _, ok := readWhoisCache(path, "other", now, time.Hour); ok {
		t.Error("another key")
	}
	os.WriteFile(path, []byte("whoismobile1 k 1 1 1 1 1 1 1 5\nxx"), 0o640)
	if _, ok := readWhoisCache(path, "k", now, time.Hour); ok {
		t.Error("damaged file")
	}
}

// TestWhoisRealDumps runs the real code on the three real dumps: set WHOIS_MOBILE_DUMPS to a
// directory with ripe.db.inetnum.gz, apnic.db.inetnum.gz and afrinic.db.gz.
func TestWhoisRealDumps(t *testing.T) {
	dir := os.Getenv("WHOIS_MOBILE_DUMPS")
	if dir == "" {
		t.Skip("set WHOIS_MOBILE_DUMPS to a directory with the three dumps")
	}
	var files []whoisFile
	for i, name := range []string{"ripe.db.inetnum.gz", "apnic.db.inetnum.gz", "afrinic.db.gz"} {
		files = append(files, whoisFile{path: filepath.Join(dir, name), registry: uint8(i)})
	}
	p := &Pipeline{DataDir: t.TempDir(), Progress: func(s string) { t.Log(s) }}
	start := time.Now()
	r, err := p.parseWhois(context.Background(), files)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%s: objects %d used %d mobile objects %d raw mobile /24s %d (ripe %d, apnic %d, afrinic %d) public %d",
		time.Since(start).Round(time.Second), r.Objects, r.Used, r.MobileObjects, r.Raw, r.ByRegistry[0], r.ByRegistry[1], r.ByRegistry[2], len(r.Nets))
}
