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

func TestConnAggMajorityAndBad(t *testing.T) {
	a := newConnAgg()
	a.add("8.8.8.0/24", []string{"dyn-1.x.net", "dyn-2.x.net", "lte-3.x.net"})
	a.add("8.8.9.0/24", []string{"dyn-1.x.net", "lte-2.x.net"}) // tie: not more than half
	a.add("10.0.0.0/24", []string{"dyn-1.x.net"})               // not public
	a.add("8.8.10.0/23", []string{"dyn-1.x.net"})               // not a /24
	a.add("nonsense", nil)
	res := a.finish()
	if a.bad != 3 || len(res.rows) != 1 || res.rows[0].value != "residential" || res.byWords != 1 {
		t.Errorf("bad %d res %+v", a.bad, res)
	}
}

func TestConnAggLearnsDomain(t *testing.T) {
	a := newConnAgg()
	// 50 /24s of att.net with a word, 4 without a word, 5 of another domain without a word
	for i := 0; i < connDomainMinNets; i++ {
		a.add(fmt.Sprintf("20.0.%d.0/24", i), []string{"dsl-1.att.net"})
	}
	for i := 0; i < 4; i++ {
		a.add(fmt.Sprintf("21.0.%d.0/24", i), []string{"lightspeed-1.att.net", "lightspeed-2.att.net"})
	}
	for i := 0; i < 5; i++ {
		a.add(fmt.Sprintf("22.0.%d.0/24", i), []string{"host-1.other.net"})
	}
	res := a.finish()
	if res.domainsLearned != 1 || res.byWords != 50 || res.byDomain != 4 || len(res.rows) != 54 || res.kinds["residential"] != 54 {
		t.Errorf("%+v", res)
	}
	// one short: nothing is learned
	b := newConnAgg()
	for i := 0; i < connDomainMinNets-1; i++ {
		b.add(fmt.Sprintf("20.0.%d.0/24", i), []string{"dsl-1.att.net"})
	}
	b.add("21.0.0.0/24", []string{"lightspeed-1.att.net"})
	if r := b.finish(); r.domainsLearned != 0 || r.byDomain != 0 {
		t.Errorf("short: %+v", r)
	}
	// a split domain (80% / 20%) is not learned
	c := newConnAgg()
	for i := 0; i < 40; i++ {
		c.add(fmt.Sprintf("20.0.%d.0/24", i), []string{"dsl-1.x.net"})
	}
	for i := 0; i < 10; i++ {
		c.add(fmt.Sprintf("21.0.%d.0/24", i), []string{"biz-1.x.net"})
	}
	c.add("22.0.0.0/24", []string{"plain.x.net"})
	if r := c.finish(); r.domainsLearned != 0 || r.byDomain != 0 {
		t.Errorf("split: %+v", r)
	}
}

func TestReadConnection(t *testing.T) {
	conn, _ := testConn(t)
	ctx := context.Background()
	if _, _, ok, err := readConnection(ctx, conn, testNow); err != nil || ok {
		t.Fatalf("missing table: ok %v err %v", ok, err)
	}
	if err := schema.EnsureRDNS(ctx, conn); err != nil {
		t.Fatal(err)
	}
	if _, _, ok, err := readConnection(ctx, conn, testNow); err != nil || ok {
		t.Fatalf("no rows: ok %v err %v", ok, err)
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
	} {
		if _, err := conn.Exec(ctx, ins, r.prefix, r.names, r.at); err != nil {
			t.Fatal(err)
		}
	}
	res, bad, ok, err := readConnection(ctx, conn, testNow)
	if err != nil || !ok || bad != 0 || len(res.rows) != 2 || res.kinds["residential"] != 1 || res.kinds["mobile"] != 1 {
		t.Errorf("res %+v bad %d ok %v err %v", res, bad, ok, err)
	}
}
