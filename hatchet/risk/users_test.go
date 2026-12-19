package risk

import (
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

	"openipdata.org/hatchet/schema"
)

// usersJSON builds an answer of the APNIC Labs service with n good rows (AS 1000 up) and the
// extra rows (raw JSON objects) after them.
func usersJSON(n int, extra ...string) string {
	var b strings.Builder
	b.WriteString(`{"copyright":"(C) APNIC Pty/Ltd. Re-use with attribution permitted","Date":"16/12/2026","Window":"60 Days","Data":[`)
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, `{"rank":%d,"AS":%d,"Description":"x","CC":"IN","Users":%d,"Percent of CC Pop":1.5,"Percent of Internet":0.1,"Samples":10}`, i+1, 1000+i, 100+i)
	}
	for _, e := range extra {
		b.WriteString(",")
		b.WriteString(e)
	}
	b.WriteString(`]}`)
	return b.String()
}

func TestParseUsers(t *testing.T) {
	users, bad, err := parseUsers(strings.NewReader(usersJSON(minUsersRows)))
	if err != nil || bad != 0 || len(users) != minUsersRows || users[1000] != (userCount{100, 100}) || users[1000+minUsersRows-1] != (userCount{100 + minUsersRows - 1, 100 + minUsersRows - 1}) {
		t.Fatalf("good file: %d rows, %d bad, %v", len(users), bad, err)
	}
	// bad rows are counted, the rest is kept; a number written as 12.0 or 1.2e3 is a whole number
	users, bad, err = parseUsers(strings.NewReader(usersJSON(minUsersRows,
		`{"AS":0,"Users":5}`,              // AS too small
		`{"AS":4294967296,"Users":5}`,     // AS too large
		`{"AS":4294967295,"Users":7}`,     // good: the largest AS
		`{"AS":500,"Users":-1}`,           // negative users
		`{"AS":501,"Users":100000000001}`, // more users than the cap
		`{"AS":"502","Users":5}`,          // a string is not a number
		`{"AS":503,"Users":"5"}`,          // likewise
		`{"AS":504}`,                      // no users
		`{"Users":5}`,                     // no AS
		`{"AS":505.5,"Users":5}`,          // a fraction
		`{"AS":506,"Users":5.5}`,          // a fraction
		`{"AS":507,"Users":null}`,         // null
		`{"AS":1000,"Users":999}`,         // a second row of an ASN (another country): summed
		`{"AS":508.0,"Users":1.2e3}`,      // good, written as floats
		`17`,                              // not an object
		`"text"`,                          // not an object
		`null`,                            // an empty object
		`{"AS":509,"Users":0}`,            // good: zero users
	)))
	if err != nil {
		t.Fatal(err)
	}
	if bad != 14 || len(users) != minUsersRows+3 {
		t.Errorf("bad %d rows %d", bad, len(users))
	}
	if users[4294967295] != (userCount{7, 7}) || users[508] != (userCount{1200, 1200}) || users[509] != (userCount{0, 0}) || users[1000] != (userCount{1099, 999}) {
		t.Errorf("values: %v %v %v %v", users[4294967295], users[508], users[509], users[1000])
	}
	if _, ok := users[500]; ok {
		t.Error("a bad row was kept")
	}
}

// TestParseUsersSumsCountries: the file has one row per network and country; the users of an ASN
// are the sum, and the largest row is kept as Top.
func TestParseUsersSumsCountries(t *testing.T) {
	users, bad, err := parseUsers(strings.NewReader(usersJSON(minUsersRows,
		`{"AS":7,"CC":"DE","Users":600}`,
		`{"AS":7,"CC":"FR","Users":300}`,
		`{"AS":7,"CC":"NL","Users":100}`,
		`{"AS":8,"CC":"DE","Users":50}`,
		`{"AS":9,"CC":"DE","Users":100000000000}`,
		`{"AS":9,"CC":"FR","Users":100000000000}`, // the sum is capped
	)))
	if err != nil || bad != 0 {
		t.Fatalf("%d bad, %v", bad, err)
	}
	if users[7] != (userCount{1000, 600}) || users[8] != (userCount{50, 50}) || users[9] != (userCount{maxUsersValue, 100000000000}) || len(users) != minUsersRows+3 {
		t.Errorf("sums: %v %v %v, %d networks", users[7], users[8], users[9], len(users))
	}
}

func TestParseUsersNotTheFile(t *testing.T) {
	for name, text := range map[string]string{
		"too small":     usersJSON(minUsersRows - 1),
		"empty":         ``,
		"html":          `<html>busy</html>`,
		"array":         `[{"AS":1,"Users":5}]`,
		"no data":       `{"copyright":"x","Date":"y"}`,
		"data not list": `{"Data":{"AS":1}}`,
		"data twice":    `{"Data":[],"Data":[]}`,
		"truncated":     usersJSON(minUsersRows)[:1000000],
		"broken row":    `{"Data":[{"AS":1,"Users":5},{]}`,
	} {
		if _, _, err := parseUsers(strings.NewReader(text)); err != errNotUsersFile {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	// the rows of a file below its minimum are not returned; a bad row is never echoed
	if _, _, err := parseUsers(strings.NewReader(`{"Data":[{"AS":"secret-name","Users":1}]}`)); err == nil || strings.Contains(err.Error(), "secret") {
		t.Errorf("err = %v", err)
	}
}

// testUsers is a set where each network has all its users in one country.
func testUsers(m map[int64]int64) usersSet {
	set := usersSet{Users: map[int64]userCount{}}
	for as, n := range m {
		set.Users[as] = userCount{n, n}
	}
	return set
}

// usersTestISP is a PeeringDB set with Content ASNs, usable by the users rule.
func usersTestISP(content ...int64) ispSet {
	s := testISP(900)
	s.Content = map[int64]bool{}
	for _, a := range content {
		s.Content[a] = true
	}
	return s
}

func TestUsersRuleThresholds(t *testing.T) {
	// 20.0.0.0/22 is 1,024 addresses; 20.0.0.0/16 is 65,536
	one := []string{"20.0.0.0/22"}
	big := []string{"20.0.0.0/16"}
	for _, c := range []struct {
		name     string
		category string
		asn      int64
		users    int64
		prefixes []string
		isp      ispSet
		want     string
	}{
		{"hosting, many users", "hosting", 1, 20000, one, usersTestISP(), "isp"},
		{"business, many users", "business", 1, 20000, one, usersTestISP(), "isp"},
		{"hosting, 9,999 users", "hosting", 1, 9999, one, usersTestISP(), "hosting"},
		{"hosting, exactly 10,000 users", "hosting", 1, 10000, one, usersTestISP(), "isp"},
		{"hosting, users one below a quarter of the addresses", "hosting", 1, 16383, big, usersTestISP(), "hosting"},
		{"hosting, users exactly a quarter of the addresses", "hosting", 1, 16384, big, usersTestISP(), "isp"},
		{"hosting, Content in PeeringDB", "hosting", 1, 20000, one, usersTestISP(1), "hosting"},
		{"business, Content in PeeringDB", "business", 1, 20000, one, usersTestISP(1), "hosting"}, // the Content rule comes first
		{"another ASN is Content", "hosting", 1, 20000, one, usersTestISP(2), "isp"},
		{"no users known", "hosting", 2, 0, one, usersTestISP(), "hosting"},
		{"IPv6 only", "hosting", 1, 20000, []string{"2a00:1::/32"}, usersTestISP(), "hosting"},
		{"IPv4 and IPv6", "hosting", 1, 20000, []string{"20.0.0.0/22", "2a00:1::/32"}, usersTestISP(), "isp"},
		{"a prefix inside another counts once", "hosting", 1, 16384, []string{"20.0.0.0/16", "20.0.4.0/24", "20.0.0.0/16", "20.0.8.0/22"}, usersTestISP(), "isp"},
		{"two separate prefixes add up", "hosting", 1, 16384, []string{"20.0.0.0/16", "21.0.0.0/24"}, usersTestISP(), "hosting"},
		{"education is never changed", "education_research", 1, 20000, one, usersTestISP(), "education"},
		{"isp stays isp", "isp", 1, 20000, one, usersTestISP(), "isp"},
		{"no category", "", 1, 20000, one, usersTestISP(), ""},
		{"the ISP rule comes first", "hosting", 900, 5, one, usersTestISP(), "isp"},
		{"PeeringDB skipped: the rule is skipped too", "hosting", 1, 20000, one, ispSet{Skipped: true}, "hosting"},
	} {
		d := newNetData(c.isp, testUsers(map[int64]int64{1: c.users, 900: 5}))
		d.add(c.asn, c.category, c.prefixes)
		got := d.Prefixes[mustPrefix(c.prefixes[0])]
		if got != c.want {
			t.Errorf("%s: type %q, want %q", c.name, got, c.want)
		}
	}

	// the counts
	d := newNetData(usersTestISP(), testUsers(map[int64]int64{1: 20000, 2: 20000, 3: 20000}))
	d.add(1, "hosting", one)
	d.add(2, "business", []string{"21.0.0.0/22"})
	d.add(3, "hosting", []string{"22.0.0.0/22"})
	d.add(4, "hosting", []string{"23.0.0.0/22"})
	if d.UsersHostingCleared != 2 || d.UsersBusinessCleared != 1 || d.HostingNetworks != 1 || d.ISPCleared != 0 || d.Categories["hosting"] != 3 {
		t.Errorf("counts: %+v", d)
	}
	if got := d.typePrefixes(); got["hosting"] != 1 || got["isp"] != 3 || len(got) != 2 {
		t.Errorf("type prefixes %v", got)
	}

	// the users rule off when the estimates are skipped
	d = newNetData(usersTestISP(), usersSet{Skipped: true})
	d.add(1, "hosting", one)
	if d.Prefixes[mustPrefix(one[0])] != "hosting" || d.UsersHostingCleared != 0 {
		t.Errorf("skipped users: %v", d.Prefixes)
	}
}

// TestUsersRuleTopShareAndTable: users spread over many countries are a VPN or proxy network;
// the hand table is never changed.
func TestUsersRuleTopShareAndTable(t *testing.T) {
	one := []string{"20.0.0.0/22"}
	for _, c := range []struct {
		name      string
		asn       int64
		total, tp int64
		want      string
	}{
		{"all in one country", 1, 100000, 100000, "isp"},
		{"89 percent in the top country", 1, 100000, 89000, "hosting"},
		{"90 percent in the top country", 1, 100000, 90000, "isp"},
		{"spread over many countries", 1, 100000, 5000, "hosting"},
		{"Hurricane Electric, one country", 6939, 100000, 100000, "hosting"},
	} {
		set := usersSet{Users: map[int64]userCount{c.asn: {c.total, c.tp}}}
		d := newNetData(usersTestISP(), set)
		d.add(c.asn, "hosting", one)
		if got := d.Prefixes[mustPrefix(one[0])]; got != c.want {
			t.Errorf("%s: type %q, want %q", c.name, got, c.want)
		}
	}
	// the thresholds of users and addresses use the total, not the top country
	set := usersSet{Users: map[int64]userCount{1: {20000, 19000}}}
	d := newNetData(usersTestISP(), set)
	d.add(1, "business", []string{"20.0.0.0/16"}) // 65,536 addresses need 16,384 users
	if d.Prefixes[mustPrefix("20.0.0.0/16")] != "isp" || d.UsersBusinessCleared != 1 {
		t.Errorf("total over the address threshold: %v", d.Prefixes)
	}
	// the hand table does not stop the PeeringDB ISP rule
	isp := testISP(6939)
	isp.Content = map[int64]bool{}
	d = newNetData(isp, testUsers(map[int64]int64{6939: 100000}))
	d.add(6939, "hosting", one)
	if d.Prefixes[mustPrefix(one[0])] != "isp" || d.ISPCleared != 1 || d.UsersHostingCleared != 0 {
		t.Errorf("table and the ISP rule: %v", d.Prefixes)
	}
}

func TestNetworkTypesOfPrefixes(t *testing.T) {
	d := newNetData(ispSet{Skipped: true}, noUsers)
	d.add(1, "isp", []string{"20.0.0.0/24", "20.1.0.0/24", "20.2.0.0/24", "20.3.0.0/24"})
	d.add(2, "isp", []string{"20.0.0.0/24"})                     // the same type: kept
	d.add(3, "business", []string{"20.1.0.0/24"})                // another type: unknown
	d.add(4, "government_admin", []string{"20.4.0.0/24"})        // mapped
	d.add(5, "education_research", []string{"20.5.0.0/24"})      // mapped
	d.add(6, "hosting", []string{"20.2.0.0/24"})                 // hosting and isp: unknown
	d.add(7, "something_else", []string{"20.3.0.0/24"})          // unknown category: unknown
	d.add(8, "business", []string{"20.6.0.0/24"})                // business
	d.add(9, "business", []string{"20.6.0.0/24", "20.1.0.0/24"}) // a prefix of unknown stays unknown
	want := map[string]string{"20.0.0.0/24": "isp", "20.1.0.0/24": "", "20.2.0.0/24": "", "20.3.0.0/24": "", "20.4.0.0/24": "government", "20.5.0.0/24": "education", "20.6.0.0/24": "business"}
	for s, w := range want {
		if got := d.Prefixes[mustPrefix(s)]; got != w {
			t.Errorf("%s: %q, want %q", s, got, w)
		}
	}
	if got := d.typePrefixes(); got["isp"] != 1 || got["government"] != 1 || got["education"] != 1 || got["business"] != 1 || len(got) != 4 {
		t.Errorf("type prefixes %v", got)
	}
}

func TestIPv4Addresses(t *testing.T) {
	ps := func(s ...string) []netip.Prefix {
		var out []netip.Prefix
		for _, x := range s {
			out = append(out, netip.MustParsePrefix(x))
		}
		return out
	}
	for _, c := range []struct {
		in   []string
		want uint64
	}{
		{nil, 0},
		{[]string{"2a00::/32"}, 0},
		{[]string{"20.0.0.0/24"}, 256},
		{[]string{"20.0.0.0/24", "20.0.0.0/24"}, 256},
		{[]string{"20.0.1.0/24", "20.0.0.0/16", "20.0.0.0/23"}, 65536},
		{[]string{"20.0.1.0/24", "20.0.0.0/24", "21.0.0.0/8"}, 512 + 1<<24},
	} {
		if got := ipv4Addresses(ps(c.in...)); got != c.want {
			t.Errorf("%v: %d, want %d", c.in, got, c.want)
		}
	}
}

func TestUsersSetKey(t *testing.T) {
	a := testUsers(map[int64]int64{1: 10, 2: 20})
	b := testUsers(map[int64]int64{2: 20, 1: 10})
	if a.key() != b.key() {
		t.Error("the key must not depend on order")
	}
	if a.key() == testUsers(map[int64]int64{1: 10, 2: 21}).key() || a.key() == testUsers(map[int64]int64{1: 10}).key() {
		t.Error("changed data must change the key")
	}
	// a change of only the top country changes the key
	top1 := usersSet{Users: map[int64]userCount{1: {100, 100}, 2: {50, 50}}}
	top2 := usersSet{Users: map[int64]userCount{1: {100, 60}, 2: {50, 50}}}
	if top1.key() == top2.key() {
		t.Error("the key must cover the top rows")
	}
	if (usersSet{Skipped: true}).key() == a.key() {
		t.Error("skipped key")
	}
	// the Content set is part of the ISP key
	x, y := usersTestISP(5), usersTestISP(6)
	if x.key() == y.key() || x.key() != usersTestISP(5).key() || x.key() == testISP(900).key() {
		t.Errorf("content key: %q %q", x.key(), y.key())
	}
}

func TestReadISPSetGivesContent(t *testing.T) {
	conn, _ := testConn(t)
	ctx := context.Background()
	if err := schema.Ensure(ctx, conn); err != nil {
		t.Fatal(err)
	}
	if s := readISPSet(ctx, conn); !s.Skipped {
		t.Fatal("an empty table must skip the set")
	}
	if _, err := conn.Exec(ctx, `INSERT INTO public.asn_geo_pdb (asn, info_type)
		SELECT g, 'Cable/DSL/ISP' FROM generate_series(1000, 1000 + $1 - 1) g`, minISPNetworks); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `INSERT INTO public.asn_geo_pdb (asn, info_type) VALUES (50, 'Content'), (51, 'Content'), (52, 'NSP'), (53, NULL), (54, 'Content ')`); err != nil {
		t.Fatal(err)
	}
	s := readISPSet(ctx, conn)
	if s.Skipped || len(s.ASNs) != minISPNetworks || len(s.Content) != 2 || !s.Content[50] || !s.Content[51] || s.ASNs[50] {
		t.Fatalf("set: skipped %v isp %d content %v", s.Skipped, len(s.ASNs), s.Content)
	}
}

// TestNetworksCacheKeyHasUsers: a change of the user estimates reads the networks again.
func TestNetworksCacheKeyHasUsers(t *testing.T) {
	resetCaches()
	t.Cleanup(resetCaches)
	conn, _ := testConn(t)
	ctx := context.Background()
	if err := schema.Ensure(ctx, conn); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `INSERT INTO public.asn_geo_pdb (asn, info_type)
		SELECT g, 'Cable/DSL/ISP' FROM generate_series(1000, 1000 + $1 - 1) g`, minISPNetworks); err != nil {
		t.Fatal(err)
	}
	insertASN(t, conn, 1, `{"metadata":{"category":"hosting"},"prefixes":{"ipv4":["20.0.0.0/22"]}}`, "now()")

	few := testUsers(map[int64]int64{1: 500})
	many := testUsers(map[int64]int64{1: 50000})
	d, cached, err := readNetworksCached(ctx, conn, testNow, few)
	if err != nil || cached || d.Prefixes[mustPrefix("20.0.0.0/22")] != "hosting" {
		t.Fatalf("few users: cached %v err %v %v", cached, err, d.Prefixes)
	}
	if _, cached, _ = readNetworksCached(ctx, conn, testNow.Add(time.Hour), few); !cached {
		t.Error("the same estimates must come from the cache")
	}
	d, cached, err = readNetworksCached(ctx, conn, testNow.Add(time.Hour), many)
	if err != nil || cached || d.Prefixes[mustPrefix("20.0.0.0/22")] != "isp" || d.UsersHostingCleared != 1 {
		t.Fatalf("many users: cached %v err %v %v", cached, err, d.Prefixes)
	}
	// only the top country changes (the same total): the networks are read again
	spread := usersSet{Users: map[int64]userCount{1: {50000, 1000}}}
	d, cached, err = readNetworksCached(ctx, conn, testNow.Add(time.Hour), spread)
	if err != nil || cached || d.Prefixes[mustPrefix("20.0.0.0/22")] != "hosting" {
		t.Fatalf("spread: cached %v err %v %v", cached, err, d.Prefixes)
	}
	// the estimates skipped (the file is gone): hosting again, never the earlier result
	d, cached, err = readNetworksCached(ctx, conn, testNow.Add(time.Hour), usersSet{Skipped: true})
	if err != nil || cached || d.Prefixes[mustPrefix("20.0.0.0/22")] != "hosting" {
		t.Fatalf("skipped: cached %v err %v %v", cached, err, d.Prefixes)
	}
	// a Content row of PeeringDB changes the key too
	if _, err := conn.Exec(ctx, `INSERT INTO public.asn_geo_pdb (asn, info_type) VALUES (1, 'Content')`); err != nil {
		t.Fatal(err)
	}
	d, cached, err = readNetworksCached(ctx, conn, testNow.Add(time.Hour), many)
	if err != nil || cached || d.Prefixes[mustPrefix("20.0.0.0/22")] != "hosting" {
		t.Fatalf("content: cached %v err %v %v", cached, err, d.Prefixes)
	}
}

// usersServer serves body, counts the requests and fails with 502 while fail is set.
func usersServer(t *testing.T, body *atomic.Value, fail *atomic.Bool, hits *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if fail.Load() {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		w.Write([]byte(body.Load().(string)))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestReadUsers(t *testing.T) {
	var body atomic.Value
	var fail atomic.Bool
	var hits atomic.Int32
	body.Store(usersJSON(minUsersRows, `{"AS":"x","Users":1}`))
	srv := usersServer(t, &body, &fail, &hits)
	now := testNow
	p := &Pipeline{DataDir: t.TempDir(), UsersURL: srv.URL, Now: func() time.Time { return now }}
	ctx := context.Background()

	res, err := p.readUsers(ctx)
	if err != nil || res.Status != "downloaded" || res.Set.Skipped || len(res.Set.Users) != minUsersRows || res.Bad != 1 {
		t.Fatalf("first: %+v %v", res, err)
	}
	// asked at most once a day
	now = testNow.Add(23 * time.Hour)
	if res, err = p.readUsers(ctx); err != nil || res.Status != "recent" || len(res.Set.Users) != minUsersRows || hits.Load() != 1 {
		t.Fatalf("within a day: %+v %v hits %d", res, err, hits.Load())
	}
	now = testNow.Add(25 * time.Hour)
	body.Store(usersJSON(minUsersRows + 5))
	if res, err = p.readUsers(ctx); err != nil || res.Status != "downloaded" || len(res.Set.Users) != minUsersRows+5 || hits.Load() != 2 {
		t.Fatalf("next day: %+v %v hits %d", res, err, hits.Load())
	}

	// the server fails: the saved copy stands in for 30 days, then the rule is skipped
	fail.Store(true)
	now = testNow.Add(50 * time.Hour)
	if res, err = p.readUsers(ctx); err != nil || res.Status != "saved copy" || len(res.Set.Users) != minUsersRows+5 {
		t.Fatalf("saved copy: %+v %v", res, err)
	}
	now = testNow.Add(25*time.Hour + usersSavedMax + time.Hour)
	if res, err = p.readUsers(ctx); err != nil || res.Status != "skipped" || !res.Set.Skipped || res.Bad != 0 {
		t.Fatalf("old copy: %+v %v", res, err)
	}

	// a new file that is not the list: the last good copy stands in while it is young
	fail.Store(false)
	t6 := testNow.Add(25*time.Hour + usersSavedMax + 2*time.Hour)
	now = t6
	if res, err = p.readUsers(ctx); err != nil || res.Status != "downloaded" {
		t.Fatalf("good again: %+v %v", res, err)
	}
	now = t6.Add(30 * time.Hour)
	body.Store(`<html>maintenance</html>`)
	if res, err = p.readUsers(ctx); err != nil || res.Status != "saved copy" || len(res.Set.Users) != minUsersRows+5 {
		t.Fatalf("bad file with a good copy: %+v %v", res, err)
	}
	if _, err := os.Stat(p.usersPath()); err == nil {
		t.Error("the bad file was kept")
	}
	// the same, once the good copy is too old
	now = t6.Add(usersSavedMax + time.Hour)
	if res, err = p.readUsers(ctx); err != nil || res.Status != "skipped" || !res.Set.Skipped {
		t.Fatalf("bad file, old good copy: %+v %v", res, err)
	}

	// a file that is too small, with no earlier copy at all
	q := &Pipeline{DataDir: t.TempDir(), UsersURL: srv.URL, Now: func() time.Time { return testNow }}
	body.Store(usersJSON(minUsersRows - 1))
	if res, err = q.readUsers(ctx); err != nil || res.Status != "skipped" || !res.Set.Skipped {
		t.Fatalf("too small: %+v %v", res, err)
	}
	if _, err := os.Stat(q.usersPath()); err == nil {
		t.Error("the small file was kept")
	}

	// the source is off
	if res, err = (&Pipeline{DataDir: t.TempDir(), UsersURL: "-"}).readUsers(ctx); err != nil || res.Status != "skipped" || !res.Set.Skipped {
		t.Errorf("off: %+v %v", res, err)
	}
	// cancelled
	dead, cancel := context.WithCancel(ctx)
	cancel()
	body.Store(usersJSON(minUsersRows))
	if _, err = (&Pipeline{DataDir: t.TempDir(), UsersURL: srv.URL, Now: func() time.Time { return testNow }}).readUsers(dead); err == nil {
		t.Error("a cancelled run must return the error")
	}
}

func TestReadUsersTooBig(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		chunk := []byte(strings.Repeat(" ", 1<<20))
		for i := 0; i < maxUsersFile>>20+2; i++ {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	}))
	defer srv.Close()
	p := &Pipeline{DataDir: t.TempDir(), UsersURL: srv.URL, Now: func() time.Time { return testNow }}
	res, err := p.readUsers(context.Background())
	if err != nil || res.Status != "skipped" || !res.Set.Skipped {
		t.Fatalf("oversized: %+v %v", res, err)
	}
	if _, err := os.Stat(p.usersPath()); err == nil {
		t.Error("an oversized file was kept")
	}
}

// TestCollectUsersRule: collect with the source down never fails, says skipped, and counts nothing
// as cleared; with the file there the counts and the status are in the output.
func TestCollectUsersRule(t *testing.T) {
	conn, dsn := testConn(t)
	ctx := context.Background()
	if err := schema.Ensure(ctx, conn); err != nil {
		t.Fatal(err)
	}
	// one hosting network with many users, one without, and enough prefixes in an isp network
	insertASN(t, conn, 1, `{"metadata":{"category":"hosting"},"prefixes":{"ipv4":["20.0.0.0/22"]}}`, "now()")
	insertASN(t, conn, 2, `{"metadata":{"category":"hosting"},"prefixes":{"ipv4":["21.0.0.0/22"]}}`, "now()")
	insertASN(t, conn, 3, `{"metadata":{"category":"business"},"prefixes":{"ipv4":["22.0.0.0/22"]}}`, "now()")
	var b strings.Builder
	for i := 0; i < minPrefixes; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, `"%d.%d.%d.0/24"`, 30+i/65536, (i/256)%256, i%256)
	}
	insertASN(t, conn, 4, fmt.Sprintf(`{"metadata":{"category":"isp"},"prefixes":{"ipv4":[%s]}}`, b.String()), "now()")
	if _, err := conn.Exec(ctx, `INSERT INTO public.asn_geo_pdb (asn, info_type)
		SELECT g, 'Cable/DSL/ISP' FROM generate_series(1000, 1000 + $1 - 1) g`, minISPNetworks); err != nil {
		t.Fatal(err)
	}

	var body atomic.Value
	var fail atomic.Bool
	var hits atomic.Int32
	fail.Store(true)
	srv := usersServer(t, &body, &fail, &hits)
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "off", http.StatusNotFound) }))
	defer relay.Close()
	p := &Pipeline{DataDir: t.TempDir(), PGSQL: dsn, RelayURL: relay.URL, CloudURLs: map[string][]string{}, BotURLs: map[string]string{}, ScannerURL: "-", UsersURL: srv.URL, WhoisURLs: map[string]string{}, Now: func() time.Time { return testNow }}

	out, err := p.Collect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if out.UsersStatus != "skipped" || out.UsersNetworks != 0 || out.UsersHostingCleared != 0 || out.UsersBusinessCleared != 0 || out.HostingNetworks != 2 || out.NetworkTypes["hosting"] != 2 || out.NetworkTypes["isp"] != minPrefixes || out.NetworkTypes["business"] != 1 {
		t.Fatalf("source down: %+v", out)
	}
	if slicesContain(out.SkippedFlags, "users") {
		t.Error("the users rule is not a skipped flag")
	}
	text := readInput(t, p.inputPath())
	if !strings.Contains(text, "\n20.0.0.0/22,network,hosting\n") || !strings.Contains(text, "\n22.0.0.0/22,network,business\n") || !strings.Contains(text, "\n30.0.0.0/24,network,isp\n") {
		t.Error("network rows of the source-down run")
	}

	// the file is there: AS 1 (hosting) and AS 3 (business) have many users, AS 2 has few
	fail.Store(false)
	body.Store(usersJSON(minUsersRows, `{"AS":1,"Users":5000}`, `{"AS":2,"Users":50}`, `{"AS":3,"Users":5000}`))
	out, err = p.Collect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if out.UsersStatus != "downloaded" || out.UsersNetworks != minUsersRows+3 || out.UsersBad != 0 || out.NetworksCached {
		t.Fatalf("with the file: %+v", out)
	}
	// 1000 users is the lowest value of the generated rows; the extra rows above are 5000 and 50,
	// below the 10,000 minimum, so nothing is cleared yet
	if out.UsersHostingCleared != 0 || out.UsersBusinessCleared != 0 {
		t.Fatalf("below the minimum: %+v", out)
	}
	body.Store(usersJSON(minUsersRows, `{"AS":1,"Users":50000}`, `{"AS":2,"Users":50}`, `{"AS":3,"Users":50000}`, `{"AS":4,"Users":50000}`))
	p.Now = func() time.Time { return testNow.Add(25 * time.Hour) }
	out, err = p.Collect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if out.UsersHostingCleared != 1 || out.UsersBusinessCleared != 1 || out.HostingNetworks != 1 || out.NetworkTypes["hosting"] != 1 || out.NetworkTypes["isp"] != minPrefixes+2 || out.NetworkTypes["business"] != 0 || out.NetworksCached {
		t.Fatalf("rule on: %+v", out)
	}
	text = readInput(t, p.inputPath())
	if !strings.Contains(text, "\n20.0.0.0/22,network,isp\n") || !strings.Contains(text, "\n21.0.0.0/22,network,hosting\n") || !strings.Contains(text, "\n22.0.0.0/22,network,isp\n") {
		t.Error("network rows of the rule-on run")
	}
}

func slicesContain(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// A business network of PeeringDB type Content is hosting; the hand table wins over every rule.
func TestContentAndHandHosting(t *testing.T) {
	one := []string{"20.0.0.0/22"}
	for _, c := range []struct {
		name     string
		asn      int64
		category string
		isp      ispSet
		users    usersSet
		want     string
	}{
		{"business, Content", 5, "business", usersTestISP(5), testUsers(nil), "hosting"},
		{"business, Content, many users", 5, "business", usersTestISP(5), testUsers(map[int64]int64{5: 100000}), "hosting"},
		{"business, not Content", 5, "business", usersTestISP(6), testUsers(nil), "business"},
		{"isp, Content", 5, "isp", usersTestISP(5), testUsers(nil), "isp"},
		{"business, Content, PeeringDB skipped", 5, "business", ispSet{Skipped: true}, testUsers(nil), "business"},
		{"hand table, isp", 199524, "isp", usersTestISP(), testUsers(nil), "hosting"},
		{"hand table, business with many users", 202662, "business", usersTestISP(), testUsers(map[int64]int64{202662: 100000}), "hosting"},
		{"hand table, PeeringDB ISP type", 38136, "hosting", testISP(38136), testUsers(nil), "hosting"},
		{"hand table, PeeringDB skipped", 834, "business", ispSet{Skipped: true}, usersSet{Skipped: true}, "hosting"},
	} {
		d := newNetData(c.isp, c.users)
		d.add(c.asn, c.category, one)
		if got := d.Prefixes[mustPrefix(one[0])]; got != c.want {
			t.Errorf("%s: type %q, want %q", c.name, got, c.want)
		}
		if wantHost := c.want == "hosting"; (d.HostingNetworks == 1) != wantHost || d.ContentHosting+d.HandHosting > 1 {
			t.Errorf("%s: counts %+v", c.name, d)
		}
	}
	d := newNetData(usersTestISP(5), testUsers(nil))
	d.add(5, "business", one)
	d.add(834, "business", []string{"20.1.0.0/22"})
	if d.ContentHosting != 1 || d.HandHosting != 1 || d.ISPCleared != 0 || d.Categories["business"] != 2 {
		t.Errorf("counts: %+v", d)
	}
}

// A listed network of a security-gateway vendor is gateway whatever its category says, and is not
// counted as hosting.
func TestCompanyGateways(t *testing.T) {
	one := []string{"20.0.0.0/22"}
	for _, c := range []struct {
		name     string
		category string
		isp      ispSet
		users    usersSet
	}{
		{"hosting", "hosting", usersTestISP(), testUsers(nil)},
		{"business", "business", usersTestISP(), testUsers(nil)},
		{"isp", "isp", usersTestISP(), testUsers(nil)},
		{"no category", "", usersTestISP(), testUsers(nil)},
		{"hosting, PeeringDB ISP type", "hosting", testISP(22616), testUsers(nil)},
		{"business, Content", "business", usersTestISP(22616), testUsers(nil)},
		{"hosting, many users in one country", "hosting", usersTestISP(), testUsers(map[int64]int64{22616: 1000000})},
		{"PeeringDB and users skipped", "hosting", ispSet{Skipped: true}, usersSet{Skipped: true}},
	} {
		d := newNetData(c.isp, c.users)
		d.add(22616, c.category, one)
		if got := d.Prefixes[mustPrefix(one[0])]; got != typeGateway {
			t.Errorf("%s: type %q, want gateway", c.name, got)
		}
		if d.Gateways != 1 || d.HostingNetworks != 0 || d.HandHosting != 0 || d.ContentHosting != 0 || d.ISPCleared != 0 || d.UsersHostingCleared+d.UsersBusinessCleared != 0 {
			t.Errorf("%s: counts %+v", c.name, d)
		}
	}
	// the tables do not overlap
	for asn := range companyGateways {
		if alwaysHosting[asn] || usersNeverISP[asn] || vpnOwnNetworks[asn] != "" {
			t.Errorf("AS%d is a company gateway and also in another hand table", asn)
		}
	}
	// a prefix shared by a gateway and a hosting network has no type
	d := newNetData(usersTestISP(), testUsers(nil))
	d.add(22616, "hosting", one)
	d.add(64500, "hosting", one)
	d.add(55256, "business", []string{"20.1.0.0/22"})
	if got := d.Prefixes[mustPrefix(one[0])]; got != "" {
		t.Errorf("shared prefix: type %q, want none", got)
	}
	if d.Gateways != 2 || d.HostingNetworks != 1 || d.typePrefixes()[typeGateway] != 1 {
		t.Errorf("counts %+v %v", d, d.typePrefixes())
	}
}

// A vpn row with no provider inside a provider's own network gets that provider.
func TestNameVPNRows(t *testing.T) {
	d := newNetData(usersTestISP(), testUsers(nil))
	d.add(136787, "hosting", []string{"20.0.0.0/16", "2a00:1000::/32"})
	d.add(209854, "hosting", []string{"20.0.5.0/24"})
	d.add(7, "hosting", []string{"30.0.0.0/16"})
	if len(d.VPNOwn) != 3 || d.VPNOwn[mustPrefix("20.0.5.0/24")] != "surfshark" {
		t.Fatalf("own prefixes: %v", d.VPNOwn)
	}
	rows := []inputRow{
		{prefix: mustPrefix("20.0.1.0/24"), kind: "vpn"},
		{prefix: mustPrefix("20.0.5.7/32"), kind: "vpn"},
		{prefix: mustPrefix("20.0.9.9/32"), kind: "vpn", value: "mullvad"},
		{prefix: mustPrefix("30.0.1.0/24"), kind: "vpn"},
		{prefix: mustPrefix("2a00:1000:5::/48"), kind: "vpn"},
		{prefix: mustPrefix("20.0.0.0/12"), kind: "vpn"},
		{prefix: mustPrefix("20.0.2.0/24"), kind: "tor"},
	}
	want := []string{"nordvpn", "surfshark", "mullvad", "", "nordvpn", "", ""}
	if n := nameVPNRows(rows, d.VPNOwn); n != 3 {
		t.Errorf("named %d, want 3", n)
	}
	for i, w := range want {
		if rows[i].value != w {
			t.Errorf("row %d (%v): %q, want %q", i, rows[i].prefix, rows[i].value, w)
		}
	}
	if nameVPNRows(rows, nil) != 0 {
		t.Error("no table: nothing is named")
	}
}
