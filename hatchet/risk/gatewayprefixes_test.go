package risk

import (
	"context"
	"maps"
	"net/netip"
	"testing"

	"openipdata.org/hatchet/ipdata"
	"openipdata.org/hatchet/schema"
)

// applyGatewayPrefixes marks exactly the announced part of the table's ranges, whatever the type
// of the announcing network, and leaves the per-network type changes alone.
func TestApplyGatewayPrefixes(t *testing.T) {
	p := netip.MustParsePrefix
	table := []netip.Prefix{p("20.1.0.0/19")}
	for _, c := range []struct {
		name string
		in   map[netip.Prefix]string
		want map[netip.Prefix]string
		n    int
	}{
		{"announced inside and equal",
			map[netip.Prefix]string{p("20.1.0.0/19"): typeHosting, p("20.1.4.0/24"): "", p("20.1.31.0/24"): typeISP},
			map[netip.Prefix]string{p("20.1.0.0/19"): typeGateway, p("20.1.4.0/24"): typeGateway, p("20.1.31.0/24"): typeGateway}, 3},
		{"covered by a larger announced prefix",
			map[netip.Prefix]string{p("20.0.0.0/8"): typeHosting},
			map[netip.Prefix]string{p("20.0.0.0/8"): typeHosting, p("20.1.0.0/19"): typeGateway}, 1},
		{"covered and announced inside",
			map[netip.Prefix]string{p("20.1.0.0/16"): "", p("20.1.2.0/24"): typeHosting},
			map[netip.Prefix]string{p("20.1.0.0/16"): "", p("20.1.0.0/19"): typeGateway, p("20.1.2.0/24"): typeGateway}, 2},
		{"nothing announced", map[netip.Prefix]string{}, map[netip.Prefix]string{}, 0},
		{"outside the table",
			map[netip.Prefix]string{p("20.1.32.0/24"): typeHosting, p("20.2.0.0/16"): typeISP},
			map[netip.Prefix]string{p("20.1.32.0/24"): typeHosting, p("20.2.0.0/16"): typeISP}, 0},
	} {
		d := newNetData(usersTestISP(), testUsers(nil))
		maps.Copy(d.Prefixes, c.in)
		d.TypeChanges[199524] = typeHosting
		d.applyGatewayPrefixes(table)
		if !maps.Equal(d.Prefixes, c.want) || d.GatewayPrefixes != c.n {
			t.Errorf("%s: got %v (%d), want %v (%d)", c.name, d.Prefixes, d.GatewayPrefixes, c.want, c.n)
		}
		if !maps.Equal(d.TypeChanges, map[int64]string{199524: typeHosting}) {
			t.Errorf("%s: type changes %v", c.name, d.TypeChanges)
		}
	}
}

// Every range of the real table is a masked, public IPv4 prefix (the builder skips any other row).
func TestGatewayPrefixesTable(t *testing.T) {
	for _, p := range gatewayPrefixes {
		if p != p.Masked() || !p.Addr().Is4() || !ipdata.PublicPrefix(p) {
			t.Errorf("bad range %s", p)
		}
	}
}

// readNetworks applies the real table: the range inside a larger hosting prefix is added, the
// range announced exactly and the prefix inside it turn gateway, the network stays hosting.
func TestReadNetworksGatewayPrefixes(t *testing.T) {
	conn, _ := testConn(t)
	ctx := context.Background()
	if err := schema.Ensure(ctx, conn); err != nil {
		t.Fatal(err)
	}
	insertASN(t, conn, 8075, `{"metadata":{"category":"hosting"},"prefixes":{"ipv4":["128.94.0.0/16","151.206.0.0/16","151.206.4.0/24","20.1.0.0/24"]}}`, "now()")
	d, err := readNetworks(ctx, conn, ispSet{Skipped: true}, noUsers)
	if err != nil {
		t.Fatal(err)
	}
	want := map[netip.Prefix]string{
		mustPrefix("128.94.0.0/16"):  typeHosting,
		mustPrefix("128.94.0.0/19"):  typeGateway,
		mustPrefix("151.206.0.0/16"): typeGateway,
		mustPrefix("151.206.4.0/24"): typeGateway,
		mustPrefix("20.1.0.0/24"):    typeHosting,
	}
	if !maps.Equal(d.Prefixes, want) || d.GatewayPrefixes != 3 || d.HostingNetworks != 1 || len(d.TypeChanges) != 0 {
		t.Errorf("prefixes %v, gateway prefixes %d, hosting networks %d, type changes %v", d.Prefixes, d.GatewayPrefixes, d.HostingNetworks, d.TypeChanges)
	}
}
