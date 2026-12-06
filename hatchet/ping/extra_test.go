package ping

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"openipdata.org/hatchet/ipdata"
)

func v4(s string) uint32 { return addrValue(netip.MustParseAddr(s)) }

const zoneFixture = `; comment
.                    86400 IN SOA a.root-servers.net. nstld.verisign-grs.com. 1 1800 900 604800 86400
aaa.                 172800 IN NS A.NIC.AAA.
aaa.                 172800 IN NS b.nic.aaa.
a.nic.aaa.           172800 IN A 37.209.192.9
A.NIC.AAA.           172800 IN A 37.209.192.9
b.nic.aaa.           172800 IN A 37.209.194.9
b.nic.aaa.           172800 IN AAAA 2001:db8::1
b.nic.aaa.           172800 IN A 10.1.2.3
b.nic.aaa.           172800 IN A not-an-address
b.nic.aaa.           172800 IN A 2001:db8::2
other.example.       172800 IN A 8.8.8.8
bbb.                 172800 IN NS ns.bbb.
ns.bbb.              172800 IN A 192.0.2.1
ccc. 172800 IN NS
a.nic.aaa. 172800 CH A 37.209.192.77
`

func TestParseRootZone(t *testing.T) {
	addrs, st, err := parseRootZone(strings.NewReader(zoneFixture))
	if err != nil {
		t.Fatal(err)
	}
	// The joined names are lower-cased, the duplicate A is once, 10.1.2.3 and 192.0.2.1 are not
	// public, AAAA and SOA are ignored, other.example. is not an NS target; the NS line without a
	// value and the CH line are the two bad lines.
	want := []uint32{v4("37.209.192.9"), v4("37.209.194.9")}
	if len(addrs) != 2 || addrs[0] != want[0] || addrs[1] != want[1] {
		t.Errorf("addrs %v", addrs)
	}
	if st.NameServers != 3 || st.BadLines != 2 || st.BadAddress != 2 || st.NotPublic != 2 {
		t.Errorf("stats %+v", st)
	}
	// A line over the limit is a bad line and the next line still counts.
	long := strings.Repeat("x", rootZoneMaxLine+10)
	addrs, st, err = parseRootZone(strings.NewReader("aaa. 1 IN NS a.nic.aaa.\n" + long + "\na.nic.aaa. 1 IN A 37.209.192.9\n"))
	if err != nil || len(addrs) != 1 || st.BadLines != 1 {
		t.Errorf("long line: %v %+v %v", addrs, st, err)
	}
}

func gzBytes(t *testing.T, s string) []byte {
	t.Helper()
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	w.Write([]byte(s))
	w.Close()
	return b.Bytes()
}

// bigZone has n NS names, each with one public address.
func bigZone(n int) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		a, c := 20+i/65000, (i/250)%256
		fmt.Fprintf(&b, "t%d. 1 IN NS ns.t%d.\nns.t%d. 1 IN A %d.%d.%d.%d\n", i, i, i, a, c, i%250, 7)
	}
	return b.String()
}

func zoneServer(t *testing.T, status int, body []byte) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if status != 200 {
			http.Error(w, "secret body", status)
			return
		}
		w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestTLDServersMinimum(t *testing.T) {
	p, _ := targetsPipe(t, listSource([]string{"20.0.0.0/22"}))
	srv := zoneServer(t, 200, gzBytes(t, zoneFixture))
	addrs, status := p.tldServers(context.Background(), extraSource{zoneURL: srv.URL, client: srv.Client()})
	if status != zoneTooFew || addrs != nil {
		t.Errorf("%q %v", status, addrs)
	}
	// The copy of a file that is not the zone is removed.
	if _, _, err := readRootZone(p.dir() + "/" + rootZoneFile); err == nil {
		t.Error("the saved copy was kept")
	}
	srv = zoneServer(t, 200, gzBytes(t, bigZone(1200)))
	addrs, status = p.tldServers(context.Background(), extraSource{zoneURL: srv.URL, client: srv.Client()})
	if status != zoneOK || len(addrs) != 1200 {
		t.Errorf("%q %d", status, len(addrs))
	}
	srv = zoneServer(t, 200, []byte("not gzip"))
	if _, status = p.tldServers(context.Background(), extraSource{zoneURL: srv.URL, client: srv.Client()}); status != zoneDamaged {
		t.Errorf("%q", status)
	}
}

func TestCombineTargets(t *testing.T) {
	ex, _ := parseExclude("40.0.0.0/24\n")
	blocks := []uint32{v4("20.0.0.0") >> 8, v4("30.0.0.0") >> 8}
	extra := []uint32{
		v4("20.0.0.1"), // equal to a hosting target
		v4("20.0.0.9"), // same /24, another address: kept
		v4("8.8.8.8"),
		v4("8.8.8.8"),  // twice: once
		v4("40.0.0.5"), // opt-out
		v4("40.0.0.6"), // opt-out
	}
	addrs, excluded, added := combineTargets(blocks, extra, ex)
	if len(addrs) != 4 || excluded != 2 || added != 2 {
		t.Errorf("%d %d %d", len(addrs), excluded, added)
	}
	seen := map[uint32]bool{}
	for _, a := range addrs {
		if seen[a] {
			t.Error("duplicate")
		}
		seen[a] = true
	}
	for _, w := range []string{"20.0.0.1", "30.0.0.1", "20.0.0.9", "8.8.8.8"} {
		if !seen[v4(w)] {
			t.Errorf("%s missing", w)
		}
	}
}

func TestAnycastList(t *testing.T) {
	seen := map[netip.Addr]bool{}
	for _, a := range anycastList {
		if !a.Is4() || a.Unmap() != a || !ipdata.PublicV4(a) {
			t.Errorf("%v is not a public IPv4 address", a)
		}
		if seen[a] {
			t.Errorf("%v twice", a)
		}
		seen[a] = true
	}
	if len(anycastList) != 34 {
		t.Errorf("%d addresses", len(anycastList))
	}
	for _, bad := range []string{"nope\n", "2001:db8::1\n", "8.8.8.8 8.8.4.4\n", "8.8.8\n"} {
		if _, err := parseAnycast(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if l, err := parseAnycast("# c\n\n8.8.8.8 # x\n"); err != nil || len(l) != 1 {
		t.Errorf("%v %v", l, err)
	}
}

func TestTargetsWithExtras(t *testing.T) {
	p, store := targetsPipe(t, listSource([]string{"20.0.0.0/22", "30.0.0.0/24"}))
	srv := zoneServer(t, 200, gzBytes(t, bigZone(1200)))
	p.extra = &extraSource{
		anycast: []netip.Addr{netip.MustParseAddr("8.8.8.8"), netip.MustParseAddr("20.0.0.1")},
		zoneURL: srv.URL, client: srv.Client(),
	}
	p.maxTargets = 10000
	out, err := p.Targets(context.Background())
	if err != nil || out.RootZone != zoneOK || out.AnycastList != 2 || out.TLDServers != 1200 || out.ExtraTargets != 1201 || out.Targets != 5+1201 {
		t.Fatalf("%+v %v", out, err)
	}
	lines := readLines(t, p.targetsPath())
	if len(lines) != out.Targets || !store.has(TargetsKey) {
		t.Errorf("%d lines", len(lines))
	}
	// A second run asks again with the saved copy; an unchanged server answers 304 or 200: both are fine.
	if _, err := p.Targets(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestTargetsRootZoneFailureDoesNotFail(t *testing.T) {
	p, store := targetsPipe(t, listSource([]string{"20.0.0.0/22", "30.0.0.0/24"}))
	srv := zoneServer(t, 503, nil)
	var logged []string
	p.Progress = func(s string) { logged = append(logged, s) }
	p.extra = &extraSource{anycast: []netip.Addr{netip.MustParseAddr("8.8.8.8")}, zoneURL: srv.URL, client: srv.Client()}
	out, err := p.Targets(context.Background())
	if err != nil || out.RootZone != zoneFailed || out.TLDServers != 0 || out.Targets != 6 || out.ExtraTargets != 1 || !store.has(TargetsKey) {
		t.Fatalf("%+v %v", out, err)
	}
	for _, l := range logged {
		if strings.Contains(l, "secret") || strings.Contains(l, srv.URL) {
			t.Errorf("log line quotes the answer: %q", l)
		}
	}
	// A server that is gone is the same.
	srv.Close()
	if out, err = p.Targets(context.Background()); err != nil || out.RootZone != zoneFailed {
		t.Fatalf("%+v %v", out, err)
	}
}

func TestTargetsRootZoneFailureUsesSavedCopy(t *testing.T) {
	p, _ := targetsPipe(t, listSource([]string{"20.0.0.0/22", "30.0.0.0/24"}))
	good := zoneServer(t, 200, gzBytes(t, bigZone(1200)))
	p.extra = &extraSource{zoneURL: good.URL, client: good.Client()}
	p.maxTargets = 10000
	if out, err := p.Targets(context.Background()); err != nil || out.RootZone != zoneOK {
		t.Fatalf("%+v %v", out, err)
	}
	// The next month the server fails: the saved copy of the good run is used.
	bad := zoneServer(t, 503, nil)
	p.extra = &extraSource{zoneURL: bad.URL, client: bad.Client()}
	out, err := p.Targets(context.Background())
	if err != nil || out.RootZone != zoneSaved || out.TLDServers != 1200 || out.Targets != 5+1200 {
		t.Fatalf("%+v %v", out, err)
	}
}
