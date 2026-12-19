package risk

import (
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"openipdata.org/hatchet/schema"
)

var testNow = time.Date(2026, 11, 28, 20, 0, 0, 0, time.UTC)

// testConn makes a throwaway database on the server of OPENIPDATA_TEST_PGSQL.
func testConn(t *testing.T) (*pgx.Conn, string) {
	t.Helper()
	base := os.Getenv("OPENIPDATA_TEST_PGSQL")
	if base == "" {
		t.Skip("set OPENIPDATA_TEST_PGSQL to run disposable Postgres integration tests")
	}
	// The in-process caches would otherwise carry results from another test's database.
	resetCaches()
	t.Cleanup(resetCaches)
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatal(schema.HideDSN(err))
	}
	name := fmt.Sprintf("risk_it_%d", time.Now().UnixNano())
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

func insertASN(t *testing.T, conn *pgx.Conn, asn int, json string, seen string) {
	t.Helper()
	if _, err := conn.Exec(context.Background(),
		`INSERT INTO public.asn (asn, json, seen_at) VALUES ($1, $2, `+seen+`)`, asn, json); err != nil {
		t.Fatal(err)
	}
}

func TestReadNetworks(t *testing.T) {
	conn, _ := testConn(t)
	ctx := context.Background()
	if err := schema.Ensure(ctx, conn); err != nil {
		t.Fatal(err)
	}
	insertASN(t, conn, 1, `{"metadata":{"category":"hosting"},"prefixes":{"ipv4":["20.0.0.0/24","20.1.0.0/24"],"ipv6":["2a00:1::/32"]}}`, "now()")
	insertASN(t, conn, 2, `{"metadata":{"category":"isp"},"prefixes":{"ipv4":["20.0.0.0/24"],"ipv6":[]}}`, "now()")
	insertASN(t, conn, 3, `{"metadata":{"category":null},"prefixes":{"ipv4":["20.2.0.0/24","10.0.0.0/8"]}}`, "now()")
	insertASN(t, conn, 4, ``, "now()")
	insertASN(t, conn, 5, `{"metadata":{"category":"hosting"},"prefixes":{"ipv4":["30.0.0.0/24"]}}`, "now() - interval '30 days'") // not current
	insertASN(t, conn, 6, `{"metadata":{"category":"Hosting"},"prefixes":{"ipv4":"nope"}}`, "now()")

	check := func(d *netData) {
		t.Helper()
		if d.Networks != 5 || d.HostingNetworks != 2 || d.Bad != 1 {
			t.Errorf("networks %d hosting %d bad %d", d.Networks, d.HostingNetworks, d.Bad)
		}
		if len(d.Prefixes) != 4 || d.Prefixes[mustPrefix("20.0.0.0/24")] != "" || d.Prefixes[mustPrefix("20.1.0.0/24")] != "hosting" || d.Prefixes[mustPrefix("2a00:1::/32")] != "hosting" {
			t.Errorf("prefixes = %v", d.Prefixes)
		}
		if d.Categories["hosting"] != 2 || d.Categories["isp"] != 1 || d.Categories["none"] != 2 {
			t.Errorf("categories = %v", d.Categories)
		}
	}
	d, err := readNetworks(ctx, conn, ispSet{Skipped: true}, noUsers)
	if err != nil {
		t.Fatal(err)
	}
	check(d)

	// a document Postgres cannot cast to jsonb sends the read through the whole-json query
	insertASN(t, conn, 7, `{"metadata":{"category":"x\u0000"}`, "now()")
	insertASN(t, conn, 8, "{\"metadata\":{\"category\":\"x\\u0000\"},\"prefixes\":{\"ipv4\":[\"20.5.0.0/24\"]}}", "now()")
	d, err = readNetworks(ctx, conn, ispSet{Skipped: true}, noUsers)
	if err != nil {
		t.Fatal(err)
	}
	if d.Networks != 7 || len(d.Prefixes) != 5 {
		t.Errorf("fallback read: networks %d prefixes %d", d.Networks, len(d.Prefixes))
	}
}

func TestReadTor(t *testing.T) {
	conn, _ := testConn(t)
	ctx := context.Background()
	if _, _, ok, err := readTor(ctx, conn, testNow); err != nil || ok {
		t.Fatalf("missing table: ok=%v err=%v", ok, err)
	}
	if err := schema.EnsureTor(ctx, conn); err != nil {
		t.Fatal(err)
	}
	if _, _, ok, err := readTor(ctx, conn, testNow); err != nil || ok {
		t.Fatalf("empty table: ok=%v err=%v", ok, err)
	}
	h := func(hours float64) time.Time { return testNow.Add(-time.Duration(hours * float64(time.Hour))) }
	for _, r := range []struct {
		ip   string
		last time.Time
		exit *time.Time
	}{
		{"45.1.1.1", h(1), ptr(h(1))},   // exit now
		{"45.1.1.2", h(1), ptr(h(30))},  // was an exit, not within the window
		{"45.1.1.3", h(25), nil},        // inside the window
		{"45.1.1.4", h(27), ptr(h(27))}, // outside the window
		{"2a00:1::7", h(2), nil},        // IPv6
	} {
		if _, err := conn.Exec(ctx, `INSERT INTO public.tor_relays (ip, first_seen_at, last_seen_at, exit_seen_at) VALUES ($1::inet, $2, $2, $3)`, r.ip, r.last, r.exit); err != nil {
			t.Fatal(err)
		}
	}
	data, _, ok, err := readTor(ctx, conn, testNow)
	if err != nil || !ok || len(data.rows) != 4 || data.exits != 1 {
		t.Fatalf("ok=%v err=%v rows=%d exits=%d", ok, err, len(data.rows), data.exits)
	}
	got := map[string]string{}
	for _, r := range data.rows {
		got[r.prefix.String()] = r.value
	}
	if got["45.1.1.1/32"] != "exit" || got["45.1.1.2/32"] != "" || got["2a00:1::7/128"] != "" || len(got) != 4 {
		t.Errorf("rows = %v", got)
	}
	// a collector outage of 3 days: the window counts back from the newest time, the flag stays
	data, age, ok, err := readTor(ctx, conn, testNow.Add(72*time.Hour))
	if err != nil || !ok || len(data.rows) != 4 || age != 73*time.Hour {
		t.Errorf("outage: ok=%v err=%v rows=%d age=%v", ok, err, len(data.rows), age)
	}
	// the newest time older than the hard limit: skipped
	if _, _, ok, err := readTor(ctx, conn, testNow.Add(8*24*time.Hour)); err != nil || ok {
		t.Errorf("old table: ok=%v err=%v", ok, err)
	}
}

func TestNewestSeenIgnoresTheFuture(t *testing.T) {
	conn, _ := testConn(t)
	ctx := context.Background()
	if err := schema.EnsureTor(ctx, conn); err != nil {
		t.Fatal(err)
	}
	for ip, at := range map[string]time.Time{"45.1.1.1": testNow.Add(-time.Hour), "45.1.1.2": testNow.Add(400 * 24 * time.Hour)} {
		if _, err := conn.Exec(ctx, `INSERT INTO public.tor_relays (ip, first_seen_at, last_seen_at) VALUES ($1::inet, $2, $2)`, ip, at); err != nil {
			t.Fatal(err)
		}
	}
	newest, ok, err := newestSeen(ctx, conn, "public.tor_relays", testNow, torMaxAge)
	if err != nil || !ok || !newest.Equal(testNow) {
		t.Errorf("newest %v ok %v err %v", newest, ok, err)
	}
}

func ptr(t time.Time) *time.Time { return &t }

func TestCollect(t *testing.T) {
	conn, dsn := testConn(t)
	ctx := context.Background()
	if err := schema.Ensure(ctx, conn); err != nil {
		t.Fatal(err)
	}
	// 100,000 valid IPv4 /24 prefixes in a few networks, one of them hosting
	for n := 0; n < 4; n++ {
		var b strings.Builder
		for i := 0; i < minPrefixes/4; i++ {
			j := n*(minPrefixes/4) + i
			if i > 0 {
				b.WriteString(",")
			}
			fmt.Fprintf(&b, `"%d.%d.%d.0/24"`, 20+j/65536, (j/256)%256, j%256)
		}
		cat := "isp"
		if n == 0 {
			cat = "hosting"
		}
		insertASN(t, conn, 100+n, fmt.Sprintf(`{"metadata":{"category":%q},"prefixes":{"ipv4":[%s]}}`, cat, b.String()), "now()")
	}

	var relayBody atomic.Value
	{
		var b strings.Builder
		for i := 0; i < minRelayRows; i++ {
			fmt.Fprintf(&b, "%d.%d.%d.0/24,US,US-CA,Los Angeles,\n", 60+i/65536, (i/256)%256, i%256)
		}
		relayBody.Store(b.String())
	}
	var fail atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail.Load() {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		if r.URL.Path == "/gb" {
			w.Write([]byte(botGood))
			return
		}
		if r.URL.Path == "/cf" {
			w.Write([]byte("172.64.0.0/13\n173.245.48.0/20\n103.21.244.0/22\n103.22.200.0/22\n103.31.4.0/22\n"))
			return
		}
		w.Write([]byte(relayBody.Load().(string)))
	}))
	defer srv.Close()

	p := &Pipeline{DataDir: t.TempDir(), PGSQL: dsn, RelayURL: srv.URL, CloudURLs: map[string][]string{}, BotURLs: map[string]string{}, ScannerURL: "-", UsersURL: "-", WhoisURLs: map[string]string{}, Now: func() time.Time { return testNow }}
	out, err := p.Collect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if out.Networks != 4 || out.Prefixes != minPrefixes || out.HostingNetworks != 1 || out.HostingPrefixes != minPrefixes/4 || out.BadPrefixes != 0 {
		t.Errorf("networks: %+v", out)
	}
	if out.UsersStatus != "skipped" || out.NetworkTypes["hosting"] != minPrefixes/4 || out.NetworkTypes["isp"] != minPrefixes-minPrefixes/4 || len(out.NetworkTypes) != 2 {
		t.Errorf("network types: %+v", out)
	}
	if out.RelayStatus != "downloaded" || out.RelayPrefixes != minRelayRows || out.TorAddresses != 0 || !slices.Equal(out.SkippedFlags, []string{"tor", "vpn", "botnet", "attacker", "spam", "proxy", "abuse", "connection", "known_bot", "scanner"}) {
		t.Errorf("flags: %+v", out)
	}
	if out.Rows != minPrefixes+minRelayRows || out.Bytes == 0 {
		t.Errorf("rows %d bytes %d", out.Rows, out.Bytes)
	}
	text := readInput(t, p.inputPath())
	if !strings.HasPrefix(text, "#skipped abuse,attacker,botnet,connection,known_bot,proxy,scanner,spam,tor,vpn\nprefix,kind,value\n20.0.0.0/24,network,hosting\n") || !strings.Contains(text, "\n60.0.0.0/24,relay,\n") {
		t.Errorf("input starts %q", text[:80])
	}

	// the relay server fails: the saved copy stands in while it is young, then the flag is skipped
	fail.Store(true)
	if out, err = p.Collect(ctx); err != nil || out.RelayStatus != "saved copy" || out.RelayPrefixes != minRelayRows {
		t.Fatalf("saved copy: %+v %v", out, err)
	}
	p.Now = func() time.Time { return testNow.Add(relayMaxAge + time.Hour) }
	if out, err = p.Collect(ctx); err != nil || out.RelayStatus != "skipped" || !slices.Contains(out.SkippedFlags, "relay") {
		t.Fatalf("old copy: %+v %v", out, err)
	}
	// a file that is not Apple's is removed and the flag is skipped
	fail.Store(false)
	relayBody.Store("<html>\n")
	os.Remove(p.relayPath() + ".etag")
	if out, err = p.Collect(ctx); err != nil || out.RelayStatus != "skipped" {
		t.Fatalf("bad file: %+v %v", out, err)
	}
	if _, err := os.Stat(p.relayPath()); err == nil {
		t.Error("bad relay file kept")
	}

	// Tor addresses, once the table has fresh rows
	p.Now = func() time.Time { return testNow }
	if err := schema.EnsureTor(ctx, conn); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `INSERT INTO public.tor_relays VALUES ('45.1.1.1', $1, $1, $1), ('45.1.1.2', $1, $1, NULL)`, testNow.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if out, err = p.Collect(ctx); err != nil || out.TorAddresses != 2 || out.TorExits != 1 || slices.Contains(out.SkippedFlags, "tor") {
		t.Fatalf("tor: %+v %v", out, err)
	}
	if text = readInput(t, p.inputPath()); !strings.Contains(text, "\n45.1.1.1/32,tor,exit\n45.1.1.2/32,tor,\n") {
		t.Error("tor rows missing")
	}

	// VPN prefixes: the window counts back from the newest time; provider slugs counted
	if err := schema.EnsureVPN(ctx, conn); err != nil {
		t.Fatal(err)
	}
	if out, err = p.Collect(ctx); err != nil || !slices.Contains(out.SkippedFlags, "vpn") {
		t.Fatalf("empty vpn table: %+v %v", out, err)
	}
	if _, err := conn.Exec(ctx, `INSERT INTO public.vpn_addresses VALUES
		('45.9.9.9/32', 'mullvad', $1, $1), ('45.9.9.9/32', '', $1, $1), ('45.9.0.0/20', '', $1, $1),
		('2a00:9::/32', 'ivpn', $1, $1), ('45.9.8.8/32', 'old', $2, $2)`, testNow.Add(-time.Hour), testNow.Add(-vpnWindow-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if out, err = p.Collect(ctx); err != nil || out.VPNPrefixes != 4 || out.VPNProviders["mullvad"] != 1 || out.VPNProviders["ivpn"] != 1 || len(out.VPNProviders) != 2 || out.VPNNewestAgeHours != 1 || slices.Contains(out.SkippedFlags, "vpn") {
		t.Fatalf("vpn: %+v %v", out, err)
	}
	text = readInput(t, p.inputPath())
	for _, want := range []string{"\n45.9.0.0/20,vpn,\n", "\n45.9.9.9/32,vpn,\n", "\n45.9.9.9/32,vpn,mullvad\n", "\n2a00:9::/32,vpn,ivpn\n"} {
		if !strings.Contains(text, want) {
			t.Errorf("vpn row %q missing", want)
		}
	}
	if strings.Contains(text, "45.9.8.8") {
		t.Error("old vpn row written")
	}
	// an outage of 5 days keeps the flag, 8 days past the newest time skips it
	p.Now = func() time.Time { return testNow.Add(5 * 24 * time.Hour) }
	if out, err = p.Collect(ctx); err != nil || out.VPNPrefixes != 4 || slices.Contains(out.SkippedFlags, "vpn") {
		t.Fatalf("vpn outage: %+v %v", out, err)
	}
	p.Now = func() time.Time { return testNow.Add(8 * 24 * time.Hour) }
	if out, err = p.Collect(ctx); err != nil || out.VPNPrefixes != 0 || !slices.Contains(out.SkippedFlags, "vpn") {
		t.Fatalf("vpn too old: %+v %v", out, err)
	}
	p.Now = func() time.Time { return testNow }

	// botnet addresses: recent and confident only
	if err := schema.EnsureBotnetC2(ctx, conn); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `INSERT INTO public.botnet_c2_servers VALUES
		('46.1.1.1', 'Cobalt Strike', 75, $1, $1), ('46.1.1.2', NULL, 50, $1, $1),
		('46.1.1.3', 'Low', 49, $1, $1), ('46.1.1.4', 'Old', 90, $2, $2)`, testNow.Add(-time.Hour), testNow.Add(-botnetWindow-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if out, err = p.Collect(ctx); err != nil || out.BotnetAddresses != 2 || slices.Contains(out.SkippedFlags, "botnet") {
		t.Fatalf("botnet: %+v %v", out, err)
	}
	if text = readInput(t, p.inputPath()); !strings.Contains(text, "\n46.1.1.1/32,botnet,Cobalt Strike\n46.1.1.2/32,botnet,\n") {
		t.Error("botnet rows missing")
	}
	// an outage of 20 days: the window counts back from the newest time
	p.Now = func() time.Time { return testNow.Add(20 * 24 * time.Hour) }
	if out, err = p.Collect(ctx); err != nil || out.BotnetAddresses != 2 || out.BotnetNewestAgeDays != 20 || slices.Contains(out.SkippedFlags, "botnet") {
		t.Fatalf("botnet outage: %+v %v", out, err)
	}
	p.Now = func() time.Time { return testNow.Add(61 * 24 * time.Hour) }
	if out, err = p.Collect(ctx); err != nil || out.BotnetAddresses != 0 || !slices.Contains(out.SkippedFlags, "botnet") {
		t.Fatalf("botnet too old: %+v %v", out, err)
	}
	p.Now = func() time.Time { return testNow }

	// botnet feeds (ViriBack, C2IntelFeeds): read with ThreatFox's rows, each table on its own window
	if err := schema.EnsureC2Feeds(ctx, conn); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `INSERT INTO public.c2_feed_servers VALUES
		('47.1.1.1', 'viriback', 'Pony', $1, $1), ('47.1.1.2', 'viriback', '', $1, $1),
		('47.1.1.3', 'c2intelfeeds', 'Cobalt Strike', $1, $1), ('47.1.1.1', 'c2intelfeeds', '', $1, $1), ('47.1.1.4', 'viriback', 'Old', $2, $2)`, testNow.Add(-time.Hour), testNow.Add(-botnetWindow-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if out, err = p.Collect(ctx); err != nil || out.BotnetAddresses != 2 || out.C2FeedAddresses != 3 || out.C2FeedSources["viriback"] != 2 || out.C2FeedSources["c2intelfeeds"] != 2 || out.C2FeedNewestAge["viriback"] != 1 || slices.Contains(out.SkippedFlags, "botnet") {
		t.Fatalf("c2 feeds: %+v %v", out, err)
	}
	text = readInput(t, p.inputPath())
	for _, want := range []string{"\n47.1.1.1/32,botnet,Pony\n", "\n47.1.1.2/32,botnet,\n", "\n47.1.1.3/32,botnet,Cobalt Strike\n", "\n46.1.1.1/32,botnet,Cobalt Strike\n"} {
		if !strings.Contains(text, want) {
			t.Errorf("botnet row %q missing", want)
		}
	}
	if strings.Contains(text, "47.1.1.4") {
		t.Error("old feed row written")
	}
	// ThreatFox stale (61 days): only its rows drop out, the feeds' rows stay; both stale: skipped
	if _, err := conn.Exec(ctx, `UPDATE public.c2_feed_servers SET last_seen_at = $1 WHERE ip = '47.1.1.1' AND source = 'viriback'`, testNow.Add(60*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	p.Now = func() time.Time { return testNow.Add(61 * 24 * time.Hour) }
	if out, err = p.Collect(ctx); err != nil || out.BotnetAddresses != 0 || out.C2FeedAddresses != 1 || out.C2FeedSources["viriback"] != 1 || len(out.C2FeedSources) != 1 || out.C2FeedNewestAge["c2intelfeeds"] < 7*24 || slices.Contains(out.SkippedFlags, "botnet") {
		// ThreatFox and C2IntelFeeds (7 days) are stale; each drops only its own rows, ViriBack stays
		t.Fatalf("threatfox stale: %+v %v", out, err)
	}
	p.Now = func() time.Time { return testNow.Add(122 * 24 * time.Hour) }
	if out, err = p.Collect(ctx); err != nil || out.C2FeedAddresses != 0 || !slices.Contains(out.SkippedFlags, "botnet") {
		t.Fatalf("both stale: %+v %v", out, err)
	}
	if _, err := conn.Exec(ctx, `DELETE FROM public.c2_feed_servers`); err != nil {
		t.Fatal(err)
	}
	p.Now = func() time.Time { return testNow }

	// a botnet row inside a Cloudflare range is dropped (a shared CDN address would flag every
	// site behind it); with no Cloudflare range read this run, the row stays
	if _, err := conn.Exec(ctx, `INSERT INTO public.botnet_c2_servers VALUES ('172.64.80.1', 'Lunex', 90, $1, $1)`, testNow.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `INSERT INTO public.c2_feed_servers VALUES ('172.64.80.2', 'viriback', 'Lunex', $1, $1), ('47.1.1.5', 'viriback', '', $1, $1)`, testNow.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if out, err = p.Collect(ctx); err != nil || out.BotnetCDNDropped != 0 || !strings.Contains(readInput(t, p.inputPath()), "\n172.64.80.1/32,botnet,Lunex\n") {
		t.Fatalf("no cloudflare ranges: %+v %v", out, err)
	}
	p.CloudURLs = map[string][]string{"cloudflare": {srv.URL + "/cf"}}
	if out, err = p.Collect(ctx); err != nil || out.BotnetCDNDropped != 2 {
		t.Fatalf("cdn: %+v %v", out, err)
	}
	text = readInput(t, p.inputPath())
	if strings.Contains(text, "172.64.80.1/32,botnet") || strings.Contains(text, "172.64.80.2/32,botnet") || !strings.Contains(text, "\n47.1.1.5/32,botnet,\n") || !strings.Contains(text, "\n172.64.0.0/13,cloud,cloudflare\n") {
		t.Error("cdn rows dropped wrong")
	}
	p.CloudURLs = map[string][]string{}
	if _, err := conn.Exec(ctx, `DELETE FROM public.botnet_c2_servers WHERE ip = '172.64.80.1'`); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `DELETE FROM public.c2_feed_servers`); err != nil {
		t.Fatal(err)
	}

	// attackers: the lists count is the value; the window counts back from the newest time
	if err := schema.EnsureAttackers(ctx, conn); err != nil {
		t.Fatal(err)
	}
	if out, err = p.Collect(ctx); err != nil || !slices.Contains(out.SkippedFlags, "attacker") {
		t.Fatalf("empty attacker table: %+v %v", out, err)
	}
	if _, err := conn.Exec(ctx, `INSERT INTO public.attacker_ips VALUES ('48.1.1.1', 5, $1, $1), ('48.1.1.2', 3, $1, $1), ('48.1.1.3', 9, $2, $2)`, testNow.Add(-time.Hour), testNow.Add(-attackerWindow-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if out, err = p.Collect(ctx); err != nil || out.AttackerAddresses != 2 || out.AttackerNewestAge != 1 || slices.Contains(out.SkippedFlags, "attacker") {
		t.Fatalf("attacker: %+v %v", out, err)
	}
	text = readInput(t, p.inputPath())
	if !strings.Contains(text, "\n48.1.1.1/32,attacker,5\n48.1.1.2/32,attacker,3\n") || strings.Contains(text, "48.1.1.3") {
		t.Error("attacker rows wrong")
	}
	p.Now = func() time.Time { return testNow.Add(5 * 24 * time.Hour) }
	if out, err = p.Collect(ctx); err != nil || out.AttackerAddresses != 2 {
		t.Fatalf("attacker outage: %+v %v", out, err)
	}
	p.Now = func() time.Time { return testNow.Add(8 * 24 * time.Hour) }
	if out, err = p.Collect(ctx); err != nil || out.AttackerAddresses != 0 || !slices.Contains(out.SkippedFlags, "attacker") {
		t.Fatalf("attacker too old: %+v %v", out, err)
	}
	p.Now = func() time.Time { return testNow }

	// forum spam: "<reports> <date>" is the value; the window counts back from the newest time
	if err := schema.EnsureForumSpam(ctx, conn); err != nil {
		t.Fatal(err)
	}
	if out, err = p.Collect(ctx); err != nil || !slices.Contains(out.SkippedFlags, "spam") {
		t.Fatalf("empty spam table: %+v %v", out, err)
	}
	if _, err := conn.Exec(ctx, `INSERT INTO public.forum_spam_ips VALUES ('49.1.1.1', 12, $1, $1), ('49.1.1.2', 1, $1, $1), ('49.1.1.3', 9, $2, $2)`, testNow.Add(-time.Hour), testNow.Add(-spamWindow-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if out, err = p.Collect(ctx); err != nil || out.SpamAddresses != 2 || out.SpamNewestAge != 1 || slices.Contains(out.SkippedFlags, "spam") {
		t.Fatalf("spam: %+v %v", out, err)
	}
	text = readInput(t, p.inputPath())
	day := testNow.Add(-time.Hour).UTC().Format("2006-01-02")
	if !strings.Contains(text, "\n49.1.1.1/32,spam,12 "+day+"\n49.1.1.2/32,spam,1 "+day+"\n") || strings.Contains(text, "49.1.1.3") {
		t.Error("spam rows wrong")
	}
	// IPv6 spam: one row per /64 with the summed reports
	if _, err := conn.Exec(ctx, `INSERT INTO public.forum_spam_ips VALUES ('2001:db8:5:6::1', 2, $1, $1), ('2001:db8:5:6::2', 3, $1, $1)`, testNow.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if out, err = p.Collect(ctx); err != nil || out.SpamAddresses != 3 || out.SpamIPv6Networks != 1 {
		t.Fatalf("spam ipv6: %+v %v", out, err)
	}
	if !strings.Contains(readInput(t, p.inputPath()), "\n2001:db8:5:6::/64,spam,5 "+day+"\n") {
		t.Error("spam /64 row wrong")
	}
	if _, err := conn.Exec(ctx, `DELETE FROM public.forum_spam_ips WHERE family(ip) = 6`); err != nil {
		t.Fatal(err)
	}
	p.Now = func() time.Time { return testNow.Add(5 * 24 * time.Hour) }
	if out, err = p.Collect(ctx); err != nil || out.SpamAddresses != 2 {
		t.Fatalf("spam outage: %+v %v", out, err)
	}
	p.Now = func() time.Time { return testNow.Add(8 * 24 * time.Hour) }
	if out, err = p.Collect(ctx); err != nil || out.SpamAddresses != 0 || !slices.Contains(out.SkippedFlags, "spam") {
		t.Fatalf("spam too old: %+v %v", out, err)
	}
	p.Now = func() time.Time { return testNow }

	// open proxies: no value; the window counts back from the newest time, and the flag is skipped
	// when the table is missing, empty or its newest row is older than proxyMaxAge
	if out, err = p.Collect(ctx); err != nil || !slices.Contains(out.SkippedFlags, "proxy") {
		t.Fatalf("no proxy table: %+v %v", out, err)
	}
	if err := schema.EnsureOpenProxies(ctx, conn); err != nil {
		t.Fatal(err)
	}
	if out, err = p.Collect(ctx); err != nil || !slices.Contains(out.SkippedFlags, "proxy") {
		t.Fatalf("empty proxy table: %+v %v", out, err)
	}
	if _, err := conn.Exec(ctx, `INSERT INTO public.open_proxy_ips VALUES ('50.1.1.1', 2, $1, $1), ('50.1.1.2', 1, $1, $1), ('50.1.1.3', 1, $2, $2)`, testNow.Add(-time.Hour), testNow.Add(-proxyWindow-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if out, err = p.Collect(ctx); err != nil || out.ProxyAddresses != 2 || out.ProxyNewestAge != 1 || slices.Contains(out.SkippedFlags, "proxy") {
		t.Fatalf("proxy: %+v %v", out, err)
	}
	if text = readInput(t, p.inputPath()); !strings.Contains(text, "\n50.1.1.1/32,proxy,\n50.1.1.2/32,proxy,\n") || strings.Contains(text, "50.1.1.3") {
		t.Error("proxy rows wrong")
	}
	p.Now = func() time.Time { return testNow.Add(2 * 24 * time.Hour) }
	if out, err = p.Collect(ctx); err != nil || out.ProxyAddresses != 2 {
		t.Fatalf("proxy outage: %+v %v", out, err)
	}
	p.Now = func() time.Time { return testNow.Add(proxyMaxAge + time.Hour) }
	if out, err = p.Collect(ctx); err != nil || out.ProxyAddresses != 0 || !slices.Contains(out.SkippedFlags, "proxy") {
		t.Fatalf("proxy too old: %+v %v", out, err)
	}
	p.Now = func() time.Time { return testNow }

	// honeypot hits: summed over sources, at least 3 hits or 2 different trap paths in the window
	if err := schema.EnsureHoneypotHits(ctx, conn); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `INSERT INTO public.honeypot_hits VALUES
		('47.1.1.1', 'a.example', 2, NULL, $1, $1), ('47.1.1.1', 'b.example', 1, NULL, $1, $1),
		('47.1.1.2', 'a.example', 1, ARRAY['/wp-login.php'], $1, $1), ('47.1.1.2', 'b.example', 1, ARRAY['/.env','/wp-login.php'], $1, $1),
		('47.1.1.3', 'a.example', 2, ARRAY['/.env'], $1, $1), ('47.1.1.3', 'b.example', 1, ARRAY['/.env'], $1, $1),
		('47.1.1.4', 'a.example', 2, ARRAY['/x'], $1, $1),
		('2001:4860:1:2::/64', 'a.example', 2, NULL, $1, $1), ('2001:4860:1:2::/64', 'b.example', 1, NULL, $1, $1),
		('2001:4860:1:2::5', 'a.example', 1, NULL, $1, $1),
		('47.1.1.5', 'a.example', 9, NULL, $2, $2),
		('47.1.1.6', 'a.example', 1, NULL, $1, $1), ('47.1.1.6', 'b.example', 3, NULL, $2, $2),
		('47.1.1.7', 'a.example', 9, NULL, $3, $3)`, testNow.Add(-time.Hour), testNow.Add(-abuseWindow-time.Hour), testNow.Add(-abuseOldWindow-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if out, err = p.Collect(ctx); err != nil || out.AbuseAddresses != 6 || out.AbuseRecent != 4 || out.AbuseOld != 2 || out.AbuseNewestAgeHours != 1 || slices.Contains(out.SkippedFlags, "abuse") {
		t.Fatalf("abuse: %+v %v", out, err)
	}
	text = readInput(t, p.inputPath())
	for _, want := range []string{"\n47.1.1.1/32,abuse,3 " + day + " recent\n", "\n47.1.1.2/32,abuse,2 " + day + " recent\n", "\n47.1.1.3/32,abuse,3 " + day + " recent\n", "\n2001:4860:1:2::/64,abuse,3 " + day + " recent\n",
		// the rule met only in the 90-day window: old, with the hits and the last day of that window
		"\n47.1.1.5/32,abuse,9 " + testNow.Add(-abuseWindow-time.Hour).UTC().Format("2006-01-02") + " old\n", "\n47.1.1.6/32,abuse,4 " + day + " old\n"} {
		if !strings.Contains(text, want) {
			t.Errorf("abuse row %q missing", want)
		}
	}
	if strings.Contains(text, "47.1.1.4/32") || strings.Contains(text, "47.1.1.7/32") {
		t.Error("an address below the rule or outside the window was written")
	}
	p.Now = func() time.Time { return testNow.Add(8 * 24 * time.Hour) }
	if out, err = p.Collect(ctx); err != nil || out.AbuseAddresses != 0 || !slices.Contains(out.SkippedFlags, "abuse") {
		t.Fatalf("abuse too old: %+v %v", out, err)
	}
	p.Now = func() time.Time { return testNow }

	// the 30-day boundary and kinds that reach 2 only over 90 days
	if _, err := conn.Exec(ctx, `DELETE FROM public.honeypot_hits`); err != nil {
		t.Fatal(err)
	}
	newest := testNow.Add(-time.Hour)
	if _, err := conn.Exec(ctx, `INSERT INTO public.honeypot_hits VALUES
		('47.9.9.9', 'a.example', 1, NULL, $1, $1),
		('47.9.0.1', 'a.example', 3, NULL, $2, $2),
		('47.9.0.2', 'a.example', 3, NULL, $3, $3),
		('47.9.0.3', 'a.example', 1, ARRAY['env'], $4, $4), ('47.9.0.3', 'b.example', 1, ARRAY['vcs'], $5, $5)`,
		newest, newest.Add(-abuseWindow), newest.Add(-abuseWindow+time.Second), newest.Add(-24*time.Hour), newest.Add(-40*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if out, err = p.Collect(ctx); err != nil || out.AbuseAddresses != 3 || out.AbuseRecent != 1 || out.AbuseOld != 2 {
		t.Fatalf("abuse boundary: %+v %v", out, err)
	}
	text = readInput(t, p.inputPath())
	d := func(t time.Time) string { return t.UTC().Format("2006-01-02") }
	for _, want := range []string{
		"\n47.9.0.1/32,abuse,3 " + d(newest.Add(-abuseWindow)) + " old\n",                // exactly 30 days: not within the window
		"\n47.9.0.2/32,abuse,3 " + d(newest.Add(-abuseWindow+time.Second)) + " recent\n", // one second inside
		"\n47.9.0.3/32,abuse,2 " + d(newest.Add(-24*time.Hour)) + " old\n",               // 1 kind recently, 2 over 90 days
	} {
		if !strings.Contains(text, want) {
			t.Errorf("abuse row %q missing", want)
		}
	}

	// known bots: one source read (the rows carry the slug), the others left out and named; with a
	// source the flag is not skipped
	p.BotURLs = map[string]string{"googlebot": srv.URL + "/gb", "bingbot": srv.URL + "/down"}
	fail.Store(true)
	if out, err = p.Collect(ctx); err != nil || out.BotPrefixes != 0 || !slices.Contains(out.SkippedFlags, "known_bot") || !slices.Equal(out.BotsLeftOut, []string{"googlebot", "bingbot"}) {
		t.Fatalf("bots down: %+v %v", out, err)
	}
	fail.Store(false)
	p.BotURLs["bingbot"] = srv.URL + "/cf" // not a bot file
	if out, err = p.Collect(ctx); err != nil || out.BotPrefixes != 4 || out.Bots["googlebot"] != 4 || !slices.Equal(out.BotsLeftOut, []string{"bingbot"}) || slices.Contains(out.SkippedFlags, "known_bot") {
		t.Fatalf("bots: %+v %v", out, err)
	}
	text = readInput(t, p.inputPath())
	if !strings.Contains(text, "\n66.249.64.0/27,bot,googlebot\n") || !strings.Contains(text, "\n66.249.64.96/27,bot,googlebot\n") || strings.Contains(text, "bingbot") {
		t.Error("bot rows wrong")
	}
	if strings.HasPrefix(text, "#skipped") && strings.Contains(strings.SplitN(text, "\n", 2)[0], "known_bot") {
		t.Error("known_bot listed as skipped with a usable source")
	}
	p.BotURLs = map[string]string{}

	// customer names: a read of the table that fails never fails collect (the connection type is
	// information only): the saved file, read to the end before, stands in; then the result of the
	// earlier slot in the process; then the flag is skipped
	if err := schema.EnsureRDNS(ctx, conn); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `INSERT INTO public.customer_name_networks (prefix, country, hosts, names, sampled_at) VALUES
		('8.8.8.0/24', 'US', ARRAY['8.8.8.2']::inet[], ARRAY['dyn-1.x.net'], $1), ('8.8.9.0/24', 'US', ARRAY['8.8.9.2']::inet[], ARRAY['lte-1.x.net'], $1)`, testNow.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	p.Now = func() time.Time { return testNow }
	if out, err = p.Collect(ctx); err != nil || out.ConnectionNets != 2 || out.ConnectionRead != 2 || out.ConnectionStale || out.ConnectionCached || slices.Contains(out.SkippedFlags, "connection") ||
		out.ConnectionAgeHours == nil || *out.ConnectionAgeHours != 1 {
		t.Fatalf("connection: %+v %v", out, err)
	}
	connPath := filepath.Join(p.dir(), connFileName)
	if _, err := os.Stat(connPath); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`ALTER TABLE public.customer_name_networks RENAME TO customer_name_networks_real`,
		`CREATE VIEW public.customer_name_networks AS SELECT prefix, country, hosts,
			names || ARRAY[(1 / (length(prefix::text) - length(prefix::text)))::text] AS names, sampled_at FROM public.customer_name_networks_real`,
	} {
		if _, err := conn.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	p.Now = func() time.Time { return testNow.Add(6 * time.Hour) }
	if out, err = p.Collect(ctx); err != nil || out.ConnectionNets != 2 || !out.ConnectionStale || out.ConnectionRead != 0 || slices.Contains(out.SkippedFlags, "connection") {
		t.Fatalf("connection, failed read with a file: %+v %v", out, err)
	}
	os.Remove(connPath)
	if out, err = p.Collect(ctx); err != nil || out.ConnectionNets != 2 || !out.ConnectionStale {
		t.Fatalf("connection, failed read, earlier slot: %+v %v", out, err)
	}
	resetCaches()
	if out, err = p.Collect(ctx); err != nil || out.ConnectionNets != 0 || out.ConnectionStale || !slices.Contains(out.SkippedFlags, "connection") {
		t.Fatalf("connection, failed read, nothing: %+v %v", out, err)
	}
	for _, q := range []string{`DROP VIEW public.customer_name_networks`, `ALTER TABLE public.customer_name_networks_real RENAME TO customer_name_networks`} {
		if _, err := conn.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	p.Now = func() time.Time { return testNow }

	// too few announced prefixes: not the data, the old input stays
	before, _ := os.ReadFile(p.inputPath())
	if _, err := conn.Exec(ctx, `DELETE FROM public.asn WHERE asn <> 100`); err != nil {
		t.Fatal(err)
	}
	if _, err = p.Collect(ctx); err == nil || !strings.Contains(err.Error(), "too small") {
		t.Fatalf("small data: %v", err)
	}
	after, _ := os.ReadFile(p.inputPath())
	if string(before) != string(after) {
		t.Error("input file changed after a failed collect")
	}
}

func mustPrefix(s string) netip.Prefix { return netip.MustParsePrefix(s) }

func readInput(t *testing.T, path string) string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestDropCDNBotnet(t *testing.T) {
	cf := inputRow{prefix: netip.MustParsePrefix("172.64.0.0/13"), kind: "cloud", value: "cloudflare"}
	fastly := inputRow{prefix: netip.MustParsePrefix("151.101.0.0/16"), kind: "cloud", value: "fastly/global"}
	aws := inputRow{prefix: netip.MustParsePrefix("52.0.0.0/11"), kind: "cloud", value: "aws/us-east-1"}
	mk := func(ip, kind string) inputRow { return inputRow{prefix: netip.MustParsePrefix(ip), kind: kind} }
	rows := func() []inputRow {
		return []inputRow{mk("172.64.80.1/32", "botnet"), mk("151.101.1.1/32", "botnet"), mk("52.1.1.1/32", "botnet"), mk("172.64.80.1/32", "tor"), mk("2606:4700::1/128", "botnet")}
	}
	got, n := dropCDNBotnet(rows(), []inputRow{cf, fastly, aws})
	if n != 2 || len(got) != 3 || got[0].prefix.String() != "52.1.1.1/32" || got[1].kind != "tor" {
		t.Errorf("dropped %d: %v", n, got)
	}
	// only the providers that were read count; AWS alone drops nothing
	if got, n := dropCDNBotnet(rows(), []inputRow{aws}); n != 0 || len(got) != 5 {
		t.Errorf("aws only: %d %v", n, got)
	}
	if got, n := dropCDNBotnet(rows(), nil); n != 0 || len(got) != 5 {
		t.Errorf("no cloud rows: %d %v", n, got)
	}
	if _, n := dropCDNBotnet(rows(), []inputRow{fastly}); n != 1 {
		t.Errorf("fastly only: %d", n)
	}
}
