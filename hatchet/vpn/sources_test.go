package vpn

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

var testNow = time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

func gluetunJSON(ts int64, ips ...string) string {
	q := make([]string, len(ips))
	for i, ip := range ips {
		q[i] = fmt.Sprintf("%q", ip)
	}
	return fmt.Sprintf(`{"version":2,"timestamp":%d,"servers":[{"vpn":"openvpn","country":"X","city":"Y","hostname":"h","udp":true,"ips":[%s]},{"hostname":"h2","ips":["45.1.1.1"]}]}`, ts, strings.Join(q, ","))
}

func TestParseGluetun(t *testing.T) {
	in := gluetunJSON(testNow.Unix()-86400, "45.1.1.2", "45.1.1.1", "2a00:1::5", "10.1.1.1", "nonsense", "45.0.0.0/8", "")
	got, bad, err := parseGluetun(strings.NewReader(in), "torguard", testNow)
	if err != nil {
		t.Fatal(err)
	}
	var texts []string
	for _, k := range got {
		if k.provider != "torguard" {
			t.Errorf("provider %q", k.provider)
		}
		texts = append(texts, k.prefix.String())
	}
	if want := "45.1.1.1/32 45.1.1.2/32 2a00:1::5/128"; strings.Join(texts, " ") != want {
		t.Errorf("prefixes = %v", texts)
	}
	if bad["not_public"] != 1 || bad["unparsable"] != 3 {
		t.Errorf("bad = %v", bad)
	}
}

func TestParseGluetunUnusable(t *testing.T) {
	old := testNow.Add(-gluetunMaxAge - time.Hour).Unix()
	if _, _, err := parseGluetun(strings.NewReader(gluetunJSON(old, "45.1.1.2")), "x", testNow); !errors.Is(err, errStale) {
		t.Errorf("stale: %v", err)
	}
	fresh := testNow.Unix()
	if _, _, err := parseGluetun(strings.NewReader(gluetunJSON(testNow.Add(-gluetunMaxAge+time.Hour).Unix(), "45.1.1.2")), "x", testNow); err != nil {
		t.Errorf("just inside the limit: %v", err)
	}
	for name, in := range map[string]string{
		"empty":       "",
		"no servers":  `{"timestamp":` + fmt.Sprint(fresh) + `,"servers":[]}`,
		"wrong shape": `["45.1.1.1"]`,
		"ips type":    `{"timestamp":` + fmt.Sprint(fresh) + `,"servers":[{"ips":[1,2]}]}`,
		"no valid":    gluetunJSON(fresh, "10.0.0.1", "abc"),
		"not json":    "45.1.1.1\n",
	} {
		// the second server of gluetunJSON is valid, so only build "no valid" without it
		if name == "no valid" {
			in = fmt.Sprintf(`{"timestamp":%d,"servers":[{"ips":["10.0.0.1","abc"]}]}`, fresh)
		}
		if _, _, err := parseGluetun(strings.NewReader(in), "x", testNow); !errors.Is(err, errNotList) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, `{"timestamp":%d,"servers":[`, fresh)
	for i := 0; i <= gluetunMaxItems; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`{"ips":["45.1.1.1"]}`)
	}
	b.WriteString("]}")
	if _, _, err := parseGluetun(strings.NewReader(b.String()), "x", testNow); !errors.Is(err, errNotList) {
		t.Errorf("too many entries: %v", err)
	}
}

type zf struct{ name, body string }

func makeZip(t *testing.T, files []zf) *bytes.Reader {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, f := range files {
		w, err := zw.Create(f.name)
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte(f.body))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return bytes.NewReader(buf.Bytes())
}

func ovpn(host string) string {
	return "client\ndev tun\nremote " + host + " 443\nproto udp\n"
}

func hostFiles(n int) []zf {
	var files []zf
	for i := 0; i < n; i++ {
		files = append(files, zf{fmt.Sprintf("ipvanish-X-h%d.ovpn", i), ovpn(fmt.Sprintf("H%d.IPVanish.com", i))})
	}
	return files
}

func TestParseIPVanishZip(t *testing.T) {
	files := hostFiles(minIPVHosts)
	files = append(files,
		zf{"readme.txt", ovpn("txt1.ipvanish.com")},                                                         // not .ovpn
		zf{"x.ovpn", ovpn("evil.example.com") + ovpn("a.ipvanish.com.evil.com")},                            // foreign hosts
		zf{"y.ovpn", ovpn("h0.ipvanish.com") + "remote onlyhost\n"},                                         // repeated host, short line
		zf{"big.ovpn", strings.Repeat("#"+strings.Repeat("a", 1000)+"\n", 100) + ovpn("late.ipvanish.com")}, // past the 64 KB cut
	)
	zr := makeZip(t, files)
	hosts, err := parseIPVanishZip(zr, zr.Size())
	if err != nil {
		t.Fatal(err)
	}
	if len(hosts) != minIPVHosts {
		t.Errorf("hosts = %d", len(hosts))
	}
	for _, h := range hosts {
		if strings.Contains(h, "evil") || h == "txt1.ipvanish.com" || h == "late.ipvanish.com" || h != strings.ToLower(h) {
			t.Errorf("bad host %q", h)
		}
	}
}

func TestParseIPVanishZipLimits(t *testing.T) {
	zr := makeZip(t, hostFiles(minIPVHosts-1))
	if _, err := parseIPVanishZip(zr, zr.Size()); !errors.Is(err, errNotList) {
		t.Errorf("too few hosts: %v", err)
	}
	if _, err := parseIPVanishZip(bytes.NewReader([]byte("not a zip")), 9); !errors.Is(err, errNotList) {
		t.Errorf("not a zip: %v", err)
	}
	// more entries than zipMaxEntries
	many := make([]zf, zipMaxEntries+1)
	for i := range many {
		many[i] = zf{fmt.Sprintf("f%d.txt", i), ""}
	}
	zr = makeZip(t, many)
	if _, err := parseIPVanishZip(zr, zr.Size()); !errors.Is(err, errNotList) {
		t.Errorf("too many entries: %v", err)
	}
	// an entry is cut at zipMaxEntry: a remote line after it is never read
	cut := []zf{{"a.ovpn", strings.Repeat("x", zipMaxEntry) + "\n" + ovpn("cut.ipvanish.com")}}
	zr = makeZip(t, append(hostFiles(minIPVHosts), cut...))
	hosts, err := parseIPVanishZip(zr, zr.Size())
	if err != nil || len(hosts) != minIPVHosts {
		t.Errorf("cut entry: %d %v", len(hosts), err)
	}
}

type fakeResolver struct {
	mu    sync.Mutex
	calls int
	fn    func(ctx context.Context, host string) ([]net.IP, error)
}

func (f *fakeResolver) LookupIP(ctx context.Context, network string, host string) ([]net.IP, error) {
	f.mu.Lock()
	f.calls++
	f.mu.Unlock()
	if network != "ip4" {
		return nil, errors.New("network")
	}
	return f.fn(ctx, host)
}

func hostList(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("h%d.ipvanish.com", i)
	}
	return out
}

func TestResolveHosts(t *testing.T) {
	var ok fakeResolver
	ok.fn = func(_ context.Context, h string) ([]net.IP, error) {
		var i int
		fmt.Sscanf(h, "h%d.", &i)
		return []net.IP{net.IPv4(45, 1, byte(i/256), byte(i%256)), net.IPv4(45, 1, byte(i/256), byte(i%256))}, nil
	}
	addrs, resolved, failed := resolveHosts(context.Background(), &ok, hostList(300))
	if resolved != 300 || failed != 0 || len(addrs) != 300 || ok.calls != 300 {
		t.Errorf("all resolve: %d %d %d calls %d", len(addrs), resolved, failed, ok.calls)
	}

	// every other host fails; an address of a non-public range is dropped later by addrKeys
	var half fakeResolver
	half.fn = func(_ context.Context, h string) ([]net.IP, error) {
		var i int
		fmt.Sscanf(h, "h%d.", &i)
		if i%2 == 1 {
			return nil, &net.DNSError{IsNotFound: true}
		}
		return []net.IP{net.IPv4(10, 0, 0, byte(i))}, nil
	}
	addrs, resolved, failed = resolveHosts(context.Background(), &half, hostList(100))
	if resolved != 50 || failed != 50 {
		t.Errorf("half: resolved %d failed %d", resolved, failed)
	}
	bad := map[string]int{}
	if _, err := addrKeys(addrs, "ipvanish", bad); !errors.Is(err, errNotList) || bad["not_public"] != 50 {
		t.Errorf("private answers: %v %v", err, bad)
	}
}

func TestResolveHostsTimeouts(t *testing.T) {
	oldL, oldB := lookupTimeout, resolveBudget
	lookupTimeout, resolveBudget = 20*time.Millisecond, 2*time.Second
	defer func() { lookupTimeout, resolveBudget = oldL, oldB }()
	var slow fakeResolver
	slow.fn = func(ctx context.Context, h string) ([]net.IP, error) {
		if h == "h0.ipvanish.com" {
			return []net.IP{net.IPv4(45, 1, 1, 1)}, nil
		}
		<-ctx.Done() // a lookup that only ends by its timeout
		return nil, ctx.Err()
	}
	start := time.Now()
	addrs, resolved, failed := resolveHosts(context.Background(), &slow, hostList(40))
	if resolved != 1 || failed != 39 || len(addrs) != 1 {
		t.Errorf("timeouts: %v %d %d", addrs, resolved, failed)
	}
	if time.Since(start) > time.Second {
		t.Errorf("took %v", time.Since(start))
	}

	// the whole budget runs out: hosts not reached are just not counted
	lookupTimeout, resolveBudget = time.Hour, 50*time.Millisecond
	_, resolved, failed = resolveHosts(context.Background(), &slow, hostList(100))
	if resolved+failed >= 100 {
		t.Errorf("budget did not cut the step: %d %d", resolved, failed)
	}
}

// readIPVanish: under half resolved is unusable, else the addresses are the rows.
func TestReadIPVanish(t *testing.T) {
	dir := t.TempDir()
	zr := makeZip(t, hostFiles(minIPVHosts))
	var raw bytes.Buffer
	zr.WriteTo(&raw)
	path := dir + "/c.zip"
	if err := writeFile(path, raw.Bytes()); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		okEvery int
		wantErr error
		rows    int
	}{{1, nil, minIPVHosts}, {2, nil, minIPVHosts / 2}, {3, errUnresolved, 0}} {
		res := &fakeResolver{fn: func(_ context.Context, h string) ([]net.IP, error) {
			var i int
			fmt.Sscanf(strings.ToLower(h), "h%d.", &i)
			if i%tc.okEvery != 0 {
				return nil, errors.New("fail")
			}
			return []net.IP{net.IPv4(45, 1, byte(i/256), byte(i%256))}, nil
		}}
		p := &Pipeline{Resolver: res}
		f := mustOpen(t, path)
		rows, _, err := p.readIPVanish(context.Background(), f, "ipvanish")
		f.Close()
		if !errors.Is(err, tc.wantErr) || len(rows) != tc.rows {
			t.Errorf("every %d: %d rows, err %v", tc.okEvery, len(rows), err)
		}
	}
}

// One Sync with the new sources through httptest.
func TestSyncNewSources(t *testing.T) {
	conn, dsn := testConn(t)
	ctx := context.Background()
	zr := makeZip(t, hostFiles(minIPVHosts))
	var raw bytes.Buffer
	zr.WriteTo(&raw)
	bodies := map[string][]byte{
		"/torguard": []byte(gluetunJSON(testNow.Unix(), "45.1.1.1", "45.1.1.2")),
		"/slick":    []byte(gluetunJSON(testNow.Add(-500*24*time.Hour).Unix(), "46.1.1.1")), // stale
		"/ipv":      raw.Bytes(),
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, ok := bodies[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Write(b)
	}))
	defer srv.Close()
	res := &fakeResolver{fn: func(_ context.Context, h string) ([]net.IP, error) {
		var i int
		fmt.Sscanf(h, "h%d.", &i)
		return []net.IP{net.IPv4(47, 1, byte(i/256), byte(i%256))}, nil
	}}
	p := &Pipeline{DataDir: t.TempDir(), PGSQL: dsn, Now: func() time.Time { return testNow }, Resolver: res, URLs: map[string]string{
		"gluetun-torguard": srv.URL + "/torguard", "gluetun-slickvpn": srv.URL + "/slick", "ipvanish-configs": srv.URL + "/ipv",
	}}
	out, err := p.Sync(ctx)
	if err != nil || out.ProviderRows["torguard"] != 2 || out.ProviderRows["ipvanish"] != minIPVHosts || strings.Join(out.SkippedSources, ",") != "gluetun-slickvpn" {
		t.Fatalf("sync: %+v %v", out, err)
	}
	var n int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM public.vpn_addresses WHERE provider = 'ipvanish'`).Scan(&n); err != nil || n != minIPVHosts {
		t.Errorf("ipvanish rows = %d %v", n, err)
	}
}

func writeFile(path string, b []byte) error { return os.WriteFile(path, b, 0o600) }

func mustOpen(t *testing.T, path string) *os.File {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	return f
}
