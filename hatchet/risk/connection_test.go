package risk

import (
	"context"
	"fmt"
	"testing"
	"time"

	"openipdata.org/hatchet/schema"
)

func TestNameKind(t *testing.T) {
	cases := []struct{ name, domain, want string }{
		{"dynamic-1-2-3-4.example.net", "example.net", "residential"},
		{"1-2-3-4.lte.example.net", "example.net", "mobile"},
		{"lte-dsl.example.net", "example.net", "mobile"}, // mobile wins
		{"static-1-2-3-4.example.net", "example.net", ""},
		{"biz-1.example.net", "example.net", "business"},
		{"host.cs.uni.edu", "uni.edu", "education"},
		{"host.uni.ac.uk", "uni.ac.uk", "education"},
		{"host.uni.edu.au", "uni.edu.au", "education"},
		{"dhcp-1.cs.uni.edu", "uni.edu", "education"},
		{"lte-1.uni.edu", "uni.edu", "mobile"},
		{"host.edu.com", "edu.com", ""},
		{"pool-5g.x.net", "x.net", "mobile"}, // mobile is checked first
		{"host1.example.biz", "example.biz", ""},
		{"serwer1.home.pl", "home.pl", ""},
		{"ip-1-2.t-mobile.com", "t-mobile.com", ""},
		{"dsl-1.home.pl", "home.pl", "residential"},
		{"mobility.example.net", "example.net", ""},
	}
	for _, c := range cases {
		if got := nameKind(c.name, c.domain); got != c.want {
			t.Errorf("%q: %q, want %q", c.name, got, c.want)
		}
	}
}

// resultOfRows is the whole classification of a few rows: entries, then the result.
func resultOfRows(rows []connRow) (connResult, int) {
	var dom connDomains
	var entries []connEntry
	for _, r := range rows {
		if e, ok := connEntryOf(r.prefix, r.names, r.at, &dom); ok {
			entries = append(entries, e)
		}
	}
	return connResultOf(entries, len(dom.names))
}

func TestConnMajorityAndBad(t *testing.T) {
	res, bad := resultOfRows([]connRow{
		{prefix: "8.8.8.0/24", names: []string{"dyn-1.x.net", "dyn-2.x.net", "lte-3.x.net"}},
		{prefix: "8.8.9.0/24", names: []string{"dyn-1.x.net", "lte-2.x.net"}}, // tie: not more than half
		{prefix: "10.0.0.0/24", names: []string{"dyn-1.x.net"}},               // not public
		{prefix: "8.8.10.0/23", names: []string{"dyn-1.x.net"}},               // not a /24
		{prefix: "2001:db8::/32", names: nil},                                 // not IPv4
	})
	if bad != 3 || len(res.rows) != 1 || res.rows[0].value != "residential" || res.byWords != 1 {
		t.Errorf("bad %d res %+v", bad, res)
	}
}

func TestConnLearnsDomain(t *testing.T) {
	var rows []connRow
	// 50 /24s of att.net with a word, 4 without a word, 5 of another domain without a word
	for i := 0; i < connDomainMinNets; i++ {
		rows = append(rows, connRow{prefix: fmt.Sprintf("20.0.%d.0/24", i), names: []string{"dsl-1.att.net"}})
	}
	for i := 0; i < 4; i++ {
		rows = append(rows, connRow{prefix: fmt.Sprintf("21.0.%d.0/24", i), names: []string{"lightspeed-1.att.net", "lightspeed-2.att.net"}})
	}
	for i := 0; i < 5; i++ {
		rows = append(rows, connRow{prefix: fmt.Sprintf("22.0.%d.0/24", i), names: []string{"host-1.other.net"}})
	}
	res, _ := resultOfRows(rows)
	if res.domainsLearned != 1 || res.byWords != 50 || res.byDomain != 4 || len(res.rows) != 54 || res.kinds["residential"] != 54 {
		t.Errorf("%+v", res)
	}
	// one short: nothing is learned
	var b []connRow
	for i := 0; i < connDomainMinNets-1; i++ {
		b = append(b, connRow{prefix: fmt.Sprintf("20.0.%d.0/24", i), names: []string{"dsl-1.att.net"}})
	}
	b = append(b, connRow{prefix: "21.0.0.0/24", names: []string{"lightspeed-1.att.net"}})
	if r, _ := resultOfRows(b); r.domainsLearned != 0 || r.byDomain != 0 {
		t.Errorf("short: %+v", r)
	}
	// a split domain (80% / 20%) is not learned
	var c []connRow
	for i := 0; i < 40; i++ {
		c = append(c, connRow{prefix: fmt.Sprintf("20.0.%d.0/24", i), names: []string{"dsl-1.x.net"}})
	}
	for i := 0; i < 10; i++ {
		c = append(c, connRow{prefix: fmt.Sprintf("21.0.%d.0/24", i), names: []string{"biz-1.x.net"}})
	}
	c = append(c, connRow{prefix: "22.0.0.0/24", names: []string{"plain.x.net"}})
	if r, _ := resultOfRows(c); r.domainsLearned != 0 || r.byDomain != 0 {
		t.Errorf("split: %+v", r)
	}
}

// TestConnEntryHoldsNoName: an entry has the domains and counts, never a name.
func TestConnEntryHoldsNoName(t *testing.T) {
	var dom connDomains
	e, ok := connEntryOf("8.8.8.0/24", []string{"secretone.dyn.x.net", "secrettwo.plain.y.org", "localhost", ""}, 5, &dom)
	if !ok || e.bad || e.kind != kindIndex("residential") || e.nDoms != 1 || len(e.refs) != 1 {
		t.Fatalf("%+v", e)
	}
	if fmt.Sprint(dom.names) != "[x.net y.org]" {
		t.Errorf("domains %v", dom.names)
	}
	if _, ok := connEntryOf("nonsense", nil, 1, &dom); ok {
		t.Error("an unreadable prefix gave an entry")
	}
}

func TestReadConnection(t *testing.T) {
	conn, _ := testConn(t)
	ctx := context.Background()
	path := t.TempDir() + "/" + connFileName
	read := func(now time.Time) connOutcome {
		t.Helper()
		out, err := readConnectionCached(ctx, pgConnSource{conn: conn}, path, now, nil)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if out := read(testNow); out.ok {
		t.Fatalf("missing table: %+v", out)
	}
	if err := schema.EnsureRDNS(ctx, conn); err != nil {
		t.Fatal(err)
	}
	if out := read(testNow.Add(6 * time.Hour)); out.ok || out.stale {
		t.Fatalf("no rows: %+v", out)
	}
	ins := `INSERT INTO public.customer_name_networks (prefix, country, hosts, names, sampled_at) VALUES ($1, 'US', ARRAY['8.8.8.2']::inet[], $2, $3)`
	for _, r := range []struct {
		prefix string
		names  []string
		at     any
	}{
		{"8.8.8.0/24", []string{"dyn-1.x.net"}, testNow.Add(-time.Hour)},
		{"8.8.9.0/24", []string{"dyn-1.x.net"}, testNow.Add(-connWindow - time.Hour)}, // too old
		{"8.8.10.0/24", []string{"mobile-1.x.net"}, testNow.Add(-time.Hour)},
		{"10.0.0.0/24", []string{"mobile-1.x.net"}, testNow.Add(-time.Hour)}, // not public: bad
	} {
		if _, err := conn.Exec(ctx, ins, r.prefix, r.names, r.at); err != nil {
			t.Fatal(err)
		}
	}
	// a NULL name is skipped, as the writer never stores one
	if _, err := conn.Exec(ctx, `INSERT INTO public.customer_name_networks (prefix, country, hosts, names, sampled_at)
		VALUES ('8.8.11.0/24', 'US', ARRAY['8.8.11.2', '8.8.11.3']::inet[], ARRAY['dyn-1.x.net', NULL], $1)`, testNow.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	out := read(testNow.Add(12 * time.Hour))
	res := out.res
	if !out.ok || out.stale || out.bad != 1 || len(res.rows) != 3 || res.kinds["residential"] != 2 || res.kinds["mobile"] != 1 || out.read != 4 {
		t.Errorf("res %+v bad %d read %d ok %v", res, out.bad, out.read, out.ok)
	}
}
