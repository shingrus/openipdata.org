package risk

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"openipdata.org/hatchet/publish"
)

// Connection strings pgx cannot parse well enough to redact the password.
func TestConnectErrorHidesDSN(t *testing.T) {
	for _, dsn := range []string{"s3cr3t-password", "host=h pass=s3cr3t-password x"} {
		p := &Pipeline{DataDir: t.TempDir(), PGSQL: dsn}
		_, err := p.Collect(context.Background())
		if err == nil || strings.Contains(err.Error(), "s3cr3t") {
			t.Errorf("%q: err = %v", dsn, err)
		}
	}
}

func TestParseRelayPrefixes(t *testing.T) {
	var b strings.Builder
	for i := 0; i < minRelayRows; i++ {
		fmt.Fprintf(&b, "%d.%d.%d.0/24,US,US-CA,Los Angeles,\n", 20+i/65536, (i/256)%256, i%256)
	}
	extra := strings.Join([]string{
		"2a02:26f7:b3c0:4000::/64,DE,DE-BE,Berlin,", // valid IPv6 /64
		"20.0.0.0/24,US,US-CA,Dup,",                 // duplicate of the first
		"20.0.1.5/24,US,,,",                         // not masked
		"10.0.0.0/24,US,,,",                         // private
		"20.1.0.0/15,US,,,",                         // too wide (IPv4 /16 minimum)
		"2a02::/16,DE,,,",                           // too wide (IPv6 /24 minimum)
		"not a prefix",
		"",
		"198.51.100.0/24,US,,,", // documentation
		"::ffff:20.5.5.0/120,US,,,",
		strings.Repeat("x", 2000) + ",US,,,", // over 1 KB
		"20.9.9.9/32,US,,,",                  // valid /32, last line without newline
	}, "\n")
	got, bad, err := parseRelayPrefixes(strings.NewReader(b.String() + extra))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != minRelayRows+2 {
		t.Errorf("prefixes = %d, want %d", len(got), minRelayRows+2)
	}
	if bad != 8 { // unmasked, private, /15, /16 v6, text, documentation, mapped, long
		t.Errorf("bad = %d, want 8", bad)
	}
	if got[0] != netip.MustParsePrefix("20.0.0.0/24") || got[len(got)-1] != netip.MustParsePrefix("20.9.9.9/32") {
		t.Errorf("order: first %v last %v", got[0], got[len(got)-1])
	}
}

func TestParseRelayPrefixesTooFew(t *testing.T) {
	var b strings.Builder
	for i := 0; i < minRelayRows-1; i++ {
		fmt.Fprintf(&b, "%d.%d.%d.0/24,US,,,\n", 20+i/65536, (i/256)%256, i%256)
	}
	if _, _, err := parseRelayPrefixes(strings.NewReader(b.String() + "20.0.0.0/24,US,,,\n")); err != errNotRelayFile {
		t.Errorf("duplicates do not count: err = %v", err)
	}
	if _, _, err := parseRelayPrefixes(strings.NewReader("")); err != errNotRelayFile {
		t.Errorf("empty: err = %v", err)
	}
}

func TestParseRelayPrefixesTooManyLines(t *testing.T) {
	r := io.MultiReader(strings.NewReader(strings.Repeat("\n", maxRelayLines+1)))
	if _, _, err := parseRelayPrefixes(r); err != errNotRelayFile {
		t.Errorf("err = %v", err)
	}
}

func TestSharedPrefixIsHostingOnlyWhenAllAre(t *testing.T) {
	d := newNetData(ispSet{Skipped: true}, noUsers)
	d.add(1, "hosting", []string{"20.0.0.0/24", "20.1.0.0/24", "2a00:1::/32"})
	d.add(1, "isp", []string{"20.0.0.0/24"})      // shared with a non-hosting network
	d.add(1, "Hosting ", []string{"20.1.0.0/24"}) // shared by two hosting networks (case, space)
	d.add(1, "", []string{"20.2.0.0/24", "bad"})  // no category
	d.add(1, "hosting", []string{"20.0.0.0/24"})  // order must not matter: still not hosting
	d.add(1, "hosting", []string{"10.0.0.0/24", "20.3.0.0/7", "20.3.0.1/24", "2a00::/12", "2a00:1::/49"})
	want := map[string]string{"20.0.0.0/24": "", "20.1.0.0/24": "hosting", "2a00:1::/32": "hosting", "20.2.0.0/24": ""}
	if len(d.Prefixes) != len(want) {
		t.Fatalf("prefixes = %v", d.Prefixes)
	}
	for s, h := range want {
		if got, ok := d.Prefixes[netip.MustParsePrefix(s)]; !ok || got != h {
			t.Errorf("%s: type=%q present=%v, want %q", s, got, ok, h)
		}
	}
	if d.Bad != 6 {
		t.Errorf("bad = %d, want 6", d.Bad)
	}
	if d.Networks != 6 || d.HostingNetworks != 4 || d.hostingPrefixes() != 2 {
		t.Errorf("networks %d hosting networks %d hosting prefixes %d", d.Networks, d.HostingNetworks, d.hostingPrefixes())
	}
	if d.Categories["hosting"] != 4 || d.Categories["none"] != 1 || d.Categories["isp"] != 1 {
		t.Errorf("categories = %v", d.Categories)
	}
}

func TestTopCategories(t *testing.T) {
	all := map[string]int{}
	for i := 0; i < 60; i++ {
		all[fmt.Sprintf("c%02d", i)] = 100 - i
	}
	got := topCategories(all, maxCategories)
	if len(got) != maxCategories || got["c00"] != 100 {
		t.Fatalf("len %d, %v", len(got), got["c00"])
	}
	// c49..c59 are summed: 51+50+...+41
	if want := (51 + 41) * 11 / 2; got["other"] != want {
		t.Errorf("other = %d, want %d", got["other"], want)
	}
	if len(topCategories(map[string]int{"a": 1}, maxCategories)) != 1 {
		t.Error("small map changed")
	}
}

func TestParseWholeJSON(t *testing.T) {
	cat, prefixes := parseWholeJSON(`{"metadata":{"category":"hosting"},"prefixes":{"ipv4":["20.0.0.0/24"],"ipv6":["2a00:1::/32"]}}`)
	if cat != "hosting" || len(prefixes) != 2 {
		t.Errorf("%q %v", cat, prefixes)
	}
	if cat, p := parseWholeJSON(`{"metadata":{"category":3}}`); cat != "" || len(p) != 0 {
		t.Errorf("number category: %q %v", cat, p)
	}
	if cat, p := parseWholeJSON(`junk`); cat != "" || p != nil {
		t.Errorf("junk: %q %v", cat, p)
	}
}

func TestWriteInputIsSortedAndStable(t *testing.T) {
	rows := []inputRow{
		{netip.MustParsePrefix("2a00:1::/32"), "network", "hosting"},
		{netip.MustParsePrefix("20.0.0.0/24"), "network", ""},
		{netip.MustParsePrefix("20.0.0.0/16"), "network", "hosting"},
		{netip.MustParsePrefix("9.9.9.9/32"), "tor", "exit"},
		{netip.MustParsePrefix("2001:4860::1/128"), "tor", ""},
		{netip.MustParsePrefix("17.0.0.0/16"), "relay", ""},
		{netip.MustParsePrefix("8.0.0.0/8"), "network", ""},
	}
	dir := t.TempDir()
	a := filepath.Join(dir, "a.csv.gz")
	if _, err := writeInput(a, append([]inputRow(nil), rows...), nil, nil); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		shuffled := append([]inputRow(nil), rows...)
		rand.Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })
		b := filepath.Join(dir, "b.csv.gz")
		if _, err := writeInput(b, shuffled, nil, nil); err != nil {
			t.Fatal(err)
		}
		x, _ := os.ReadFile(a)
		y, _ := os.ReadFile(b)
		if !bytes.Equal(x, y) {
			t.Fatal("same rows, different bytes")
		}
	}
	raw, _ := os.ReadFile(a)
	zr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if !zr.ModTime.IsZero() || zr.Name != "" {
		t.Errorf("gzip header has time %v or name %q", zr.ModTime, zr.Name)
	}
	text, _ := io.ReadAll(zr)
	want := `prefix,kind,value
8.0.0.0/8,network,
20.0.0.0/16,network,hosting
20.0.0.0/24,network,
2a00:1::/32,network,hosting
17.0.0.0/16,relay,
9.9.9.9/32,tor,exit
2001:4860::1/128,tor,
`
	if string(text) != want {
		t.Errorf("got:\n%s\nwant:\n%s", text, want)
	}
	if _, err := os.Stat(a + ".tmp"); err == nil {
		t.Error("temporary file left")
	}
}

func TestParseBuilderLine(t *testing.T) {
	const out0 = "wrote x (7 rows, 1 hosting prefixes, 1 tor addresses, 1 exits, 1 vpn prefixes, 1 relay prefixes, 1 botnet addresses, 1 attacker addresses, 1 abuse addresses, 1 connection prefixes, 1 cloud prefixes, 1 bot prefixes, 4 scanner prefixes, 1 unannounced seed blocks, 1 skipped)\n"
	out, ok := parseBuilderLine("some noise\nwrote /var/lib/x/ip2risk.mmdb (1200 rows, 300 hosting prefixes, 20 tor addresses, 5 exits, 12 vpn prefixes, 40 relay prefixes, 6 botnet addresses, 13 attacker addresses, 8 abuse addresses, 9 connection prefixes, 11 cloud prefixes, 77 bot prefixes, 4 scanner prefixes, 150 unannounced seed blocks, 3 skipped)\n")
	if !ok || out.Rows != 1200 || out.HostingPrefixes != 300 || out.TorAddresses != 20 || out.TorExits != 5 || out.VPNPrefixes != 12 || out.RelayPrefixes != 40 || out.BotnetAddresses != 6 || out.AttackerAddresses != 13 || out.AbuseAddresses != 8 || out.ConnectionPrefixes != 9 || out.CloudPrefixes != 11 || out.BotPrefixes != 77 || out.ScannerPrefixes != 4 || out.UnannouncedSeedBlocks != 150 || out.Skipped != 3 {
		t.Errorf("%+v %v", out, ok)
	}
	// the extra "near:" line the builder prints after the summary does not break the parse
	if o, ok := parseBuilderLine("wrote x (7 rows, 1 hosting prefixes, 1 tor addresses, 1 exits, 1 vpn prefixes, 1 relay prefixes, 1 botnet addresses, 1 attacker addresses, 1 abuse addresses, 1 connection prefixes, 1 cloud prefixes, 1 bot prefixes, 4 scanner prefixes, 1 unannounced seed blocks, 1 skipped)\nnear: 12 /24s with 5 or more flagged addresses\n"); !ok || o.Rows != 7 {
		t.Errorf("near line: %+v %v", o, ok)
	}
	// the "spam:" line is read when it is there, and its absence leaves 0
	if o, ok := parseBuilderLine("wrote x (7 rows, 1 hosting prefixes, 1 tor addresses, 1 exits, 1 vpn prefixes, 1 relay prefixes, 1 botnet addresses, 1 attacker addresses, 1 abuse addresses, 1 connection prefixes, 1 cloud prefixes, 1 bot prefixes, 4 scanner prefixes, 1 unannounced seed blocks, 1 skipped)\nnear: 12 /24s with 5 or more flagged addresses\nspam: 4321 addresses\n"); !ok || o.Rows != 7 || o.SpamAddresses != 4321 {
		t.Errorf("spam line: %+v %v", o, ok)
	}
	if o, _ := parseBuilderLine(out0); o.SpamAddresses != 0 || o.NetworkTypePrefixes != 0 {
		t.Errorf("no spam line: %+v", o)
	}
	// the "proxy:" line is read when it is there, and its absence leaves 0
	if o, ok := parseBuilderLine(out0 + "spam: 4321 addresses\nproxy: 777 addresses\n"); !ok || o.SpamAddresses != 4321 || o.ProxyAddresses != 777 {
		t.Errorf("proxy line: %+v %v", o, ok)
	}
	if o, _ := parseBuilderLine(out0); o.ProxyAddresses != 0 {
		t.Errorf("no proxy line: %+v", o)
	}
	// the "network types:" line is read when it is there
	if o, ok := parseBuilderLine(out0 + "near: 12 /24s with 5 or more flagged addresses\nspam: 4321 addresses\nnetwork types: 654321 prefixes\n"); !ok || o.Rows != 7 || o.SpamAddresses != 4321 || o.NetworkTypePrefixes != 654321 {
		t.Errorf("network types line: %+v %v", o, ok)
	}
	// the line of the builder before the bot count (no "bot prefixes") is not read
	old := "wrote x (1 rows, 1 hosting prefixes, 1 tor addresses, 1 exits, 1 vpn prefixes, 1 relay prefixes, 1 botnet addresses, 1 attacker addresses, 1 abuse addresses, 1 connection prefixes, 1 cloud prefixes, 1 unannounced seed blocks, 1 skipped)"
	for _, s := range []string{"", "wrote x (1 rows)", "done", old} {
		if _, ok := parseBuilderLine(s); ok {
			t.Errorf("%q parsed", s)
		}
	}
}

func TestBuildMMDBNeedsInputAndBuilder(t *testing.T) {
	p := &Pipeline{DataDir: t.TempDir(), MMDBBuilder: "/bin/true"}
	if _, err := p.BuildMMDB(context.Background()); err != ErrNoInput {
		t.Errorf("err = %v, want ErrNoInput", err)
	}
	p.MMDBBuilder = ""
	if _, err := p.BuildMMDB(context.Background()); err == nil {
		t.Error("no builder: no error")
	}
}

func TestBuildMMDBRunsBuilder(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "fake-builder")
	body := `#!/bin/sh
# args: risk -in IN -out OUT
echo data > "$5"
echo "wrote $5 (10 rows, 2 hosting prefixes, 3 tor addresses, 1 exits, 14 vpn prefixes, 4 relay prefixes, 7 botnet addresses, 15 attacker addresses, 9 abuse addresses, 5 connection prefixes, 6 cloud prefixes, 12 bot prefixes, 4 scanner prefixes, 8 unannounced seed blocks, 0 skipped)"
`
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	p := &Pipeline{DataDir: dir, MMDBBuilder: script}
	if err := os.MkdirAll(p.dir(), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p.inputPath(), []byte("x"), 0o640); err != nil {
		t.Fatal(err)
	}
	out, err := p.BuildMMDB(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if out.Rows != 10 || out.TorExits != 1 || out.VPNPrefixes != 14 || out.RelayPrefixes != 4 || out.BotnetAddresses != 7 || out.AttackerAddresses != 15 || out.AbuseAddresses != 9 || out.CloudPrefixes != 6 || out.BotPrefixes != 12 || out.UnannouncedSeedBlocks != 8 || out.Bytes != 5 {
		t.Errorf("%+v", out)
	}
}

func TestSortRowsValueIsLastKey(t *testing.T) {
	rows := []inputRow{
		{prefix: mustPrefix("1.2.3.4/32"), kind: "botnet", value: "b"},
		{prefix: mustPrefix("1.2.3.4/32"), kind: "botnet", value: "a"},
		{prefix: mustPrefix("1.2.3.4/32"), kind: "botnet"},
	}
	sortRows(rows)
	if rows[0].value != "" || rows[1].value != "a" || rows[2].value != "b" {
		t.Errorf("order = %+v", rows)
	}
}

func TestUploadMMDB(t *testing.T) {
	ctx := context.Background()
	p := &Pipeline{DataDir: t.TempDir()}
	if out, err := p.UploadMMDB(ctx); err != nil || out.Upload != "skipped" || out.Skipped != "no R2" {
		t.Errorf("no R2: %+v %v", out, err)
	}
	p.R2 = "not-a-url-with-s3cr3t-key"
	if _, err := p.UploadMMDB(ctx); !errors.Is(err, publish.ErrInvalidR2) || strings.Contains(err.Error(), "s3cr3t") {
		t.Errorf("invalid R2: %v", err)
	}
	if err := p.CheckUpload(); !errors.Is(err, publish.ErrInvalidR2) {
		t.Errorf("CheckUpload: %v", err)
	}
	var gotKey, gotPath string
	var gotOpts publish.PutOptions
	p.R2 = "set"
	p.Upload = func(_ context.Context, key, path string, opts publish.PutOptions) (string, publish.PutStatus, error) {
		gotKey, gotPath, gotOpts = key, path, opts
		return "r2://x/" + key, publish.PutUnchanged, nil
	}
	if _, err := p.UploadMMDB(ctx); !errors.Is(err, ErrNoMMDB) {
		t.Errorf("no file: %v", err)
	}
	for _, day := range []string{"2026-11-27", "2026-11-28"} {
		dir := filepath.Join(p.outRoot(), day)
		os.MkdirAll(dir, 0o750)
		os.WriteFile(filepath.Join(dir, "ip2risk.mmdb"), []byte(day), 0o640)
	}
	out, err := p.UploadMMDB(ctx)
	if err != nil || out.Key != RiskKey || out.Upload != "unchanged" || out.Bytes != 10 {
		t.Fatalf("%+v %v", out, err)
	}
	if gotKey != "internal/risk/ip2risk.mmdb" || !strings.Contains(gotPath, "2026-11-28") || gotOpts != (publish.PutOptions{}) {
		t.Errorf("put(%q, %q, %+v)", gotKey, gotPath, gotOpts)
	}
}

func TestPublicPrefixEdges(t *testing.T) {
	for _, s := range []string{"100.0.0.0/8", "172.0.0.0/8", "2001::/16"} {
		if _, ok := parseNetworkPrefix(s); ok {
			t.Errorf("network %s accepted", s)
		}
	}
	for _, s := range []string{"100.0.0.0/16", "100.128.0.0/9", "2001:200::/23"} {
		if _, ok := parseNetworkPrefix(s); !ok {
			t.Errorf("network %s rejected", s)
		}
	}
	if _, ok := parseRelayPrefix("100.0.0.0/16"); !ok {
		t.Error("relay 100.0.0.0/16 rejected")
	}
	if _, ok := parseRelayPrefix("172.0.0.0/8"); ok {
		t.Error("relay 172.0.0.0/8 accepted")
	}
	if _, ok := parseRelayPrefix("100.0.0.0/10"); ok {
		t.Error("relay /10 over 100.64/10 accepted")
	}
}

func TestParseWholeJSONOddEntries(t *testing.T) {
	_, p := parseWholeJSON(`{"prefixes":{"ipv4":["20.0.0.0/24", 5, null, {"a":1}, "21.0.0.0/24"],"ipv6":"x"}}`)
	if len(p) != 2 || p[0] != "20.0.0.0/24" || p[1] != "21.0.0.0/24" {
		t.Errorf("%v", p)
	}
	if _, p := parseWholeJSON(" \n{\"prefixes\":{\"ipv4\":[\"20.0.0.0/24\"]}}"); len(p) != 1 {
		t.Errorf("leading space: %v", p)
	}
}

func TestFetchWithinStampErrorIsLocal(t *testing.T) {
	dir := t.TempDir()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("x")) }))
	defer srv.Close()
	// the stamp path is a directory: writing it fails
	path := filepath.Join(dir, "f.csv")
	os.Mkdir(path+".checked", 0o750)
	_, err := fetchWithin(context.Background(), srv.Client(), srv.URL, path, time.Now(), time.Hour, "test", func(string, ...any) {})
	var le *localError
	if !errors.As(err, &le) {
		t.Errorf("err = %v", err)
	}
}

func TestWriteInputSkippedLine(t *testing.T) {
	dir := t.TempDir()
	rows := []inputRow{{prefix: mustPrefix("1.2.3.4/32"), kind: "tor"}}
	a := filepath.Join(dir, "a.csv.gz")
	if _, err := writeInput(a, rows, []string{"tor", "botnet"}, nil); err != nil {
		t.Fatal(err)
	}
	if got := readInput(t, a); got != "#skipped botnet,tor\nprefix,kind,value\n1.2.3.4/32,tor,\n" {
		t.Errorf("input %q", got)
	}
	b := filepath.Join(dir, "b.csv.gz")
	if _, err := writeInput(b, rows, nil, nil); err != nil {
		t.Fatal(err)
	}
	if got := readInput(t, b); got != "prefix,kind,value\n1.2.3.4/32,tor,\n" {
		t.Errorf("input %q", got)
	}
}

var noUsers = usersSet{Skipped: true}

func testISP(asns ...int64) ispSet {
	s := ispSet{ASNs: map[int64]bool{}}
	for _, a := range asns {
		s.ASNs[a] = true
	}
	return s
}

func TestISPRuleClearsOnlyThatASN(t *testing.T) {
	d := newNetData(testISP(10), noUsers)
	d.add(10, "hosting", []string{"20.0.0.0/24"})
	d.add(11, "hosting", []string{"20.1.0.0/24"})
	d.add(10, "isp", []string{"20.2.0.0/24"}) // not hosting anyway: not counted as cleared
	if d.HostingNetworks != 1 || d.ISPCleared != 1 || d.Categories["hosting"] != 2 {
		t.Errorf("hosting %d cleared %d categories %v", d.HostingNetworks, d.ISPCleared, d.Categories)
	}
	if d.Prefixes[mustPrefix("20.0.0.0/24")] != "isp" || d.Prefixes[mustPrefix("20.1.0.0/24")] != "hosting" || d.Prefixes[mustPrefix("20.2.0.0/24")] != "isp" {
		t.Errorf("prefixes = %v", d.Prefixes)
	}
}

func TestISPRuleSharedPrefix(t *testing.T) {
	for _, order := range [][2]int64{{10, 11}, {11, 10}} {
		d := newNetData(testISP(10), noUsers)
		d.add(order[0], "hosting", []string{"20.0.0.0/24"})
		d.add(order[1], "hosting", []string{"20.0.0.0/24"})
		if d.Prefixes[mustPrefix("20.0.0.0/24")] != "" {
			t.Errorf("order %v: a prefix shared with a cleared network is not hosting", order)
		}
	}
}

func TestISPRuleSkipped(t *testing.T) {
	s := testISP(10)
	s.Skipped = true
	d := newNetData(s, noUsers)
	d.add(10, "hosting", []string{"20.0.0.0/24"})
	if d.HostingNetworks != 1 || d.ISPCleared != 0 || d.Prefixes[mustPrefix("20.0.0.0/24")] != "hosting" {
		t.Errorf("skipped set must keep hosting: %d %d", d.HostingNetworks, d.ISPCleared)
	}
}

func TestISPRuleWholeJSONPath(t *testing.T) {
	cat, prefixes := parseWholeJSON(`{"metadata":{"category":"hosting"},"prefixes":{"ipv4":["20.0.0.0/24"]}}`)
	d := newNetData(testISP(10), noUsers)
	d.add(10, cat, prefixes)
	d.add(11, cat, prefixes)
	if d.HostingNetworks != 1 || d.ISPCleared != 1 || d.Prefixes[mustPrefix("20.0.0.0/24")] != "" {
		t.Errorf("hosting %d cleared %d", d.HostingNetworks, d.ISPCleared)
	}
}

func TestISPSetKey(t *testing.T) {
	a, b := testISP(1, 2, 3), testISP(3, 2, 1)
	if a.key() != b.key() {
		t.Error("the key must not depend on order")
	}
	if a.key() == testISP(1, 2, 4).key() || a.key() == testISP(1, 2).key() {
		t.Error("a changed set must change the key")
	}
	if sk := (ispSet{Skipped: true}); sk.key() == a.key() || sk.key() != (ispSet{Skipped: true, ASNs: a.ASNs}).key() {
		t.Error("skipped key")
	}
}
