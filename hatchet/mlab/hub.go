package mlab

// The hub rule of 36-mlab: a winner is dropped when its city comes mostly from hub routers (routers
// with clients of many networks, whose own city says little about one client) and the winning hops
// hold less than half of all hop sightings of the client /24. A sighting (pair.traces) is a
// traceroute seen at one hop: each traceroute counts once per hop, up to 3, and hops with no city
// count too.

import (
	"context"
	"net/netip"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"openipdata.org/hatchet/ipdata"
	"openipdata.org/hatchet/rdns"
)

const (
	// hubASNs: a hop with clients of at least this many networks (ASNs) is a hub router. Measured
	// on RIPE Atlas with a 90-day export; 20 to 50 score about the same (docs/decisions/mlab.md).
	hubASNs = 31
	// minASNPrefixes: public.asn announces about 430,000 IPv4 prefixes of /8 to /24; with fewer than
	// this the table is not filled and the hub rule would silently drop almost nothing.
	minASNPrefixes = 100_000
)

// asnPrefix is one announced prefix of an ASN.
type asnPrefix struct {
	prefix netip.Prefix
	asn    uint32
}

// clientASNs gives every /24 (the index is its first three octets) the ASN of the longest
// announced IPv4 prefix of /8 to /24 that holds it, 0 for none. Of one prefix announced by two
// ASNs the later in list wins (the list is in ASN order: the highest ASN, as measured; rdns
// (originTable) takes the lowest). used counts the prefixes taken. It sorts list.
func clientASNs(list []asnPrefix) (table []uint32, used int) {
	table = make([]uint32, 1<<24)
	slices.SortStableFunc(list, func(a, b asnPrefix) int { return a.prefix.Bits() - b.prefix.Bits() })
	for _, a := range list {
		bits := a.prefix.Bits()
		if !a.prefix.Addr().Is4() || bits < 8 || bits > 24 {
			continue
		}
		used++
		first := u32Of(a.prefix.Masked().Addr()) >> 8
		for i := range uint32(1) << (24 - bits) {
			table[first+i] = a.asn
		}
	}
	return table, used
}

// hubHops judges every hop that has a city (rule or MMDB) and a client /24 other than its own:
// true when those clients are of at least hubASNs ASNs (clients with no ASN count for nothing).
// A hop seen only inside its own /24 is not in the map.
func hubHops(pairs []pair, rule, mmdb map[uint32]place, asns []uint32) map[uint32]bool {
	hubs := map[uint32]bool{}
	seen := map[uint32][]uint32{} // the ASNs of a hop that is not (yet) a hub
	for _, pr := range pairs {
		client := pr.client()
		if pr.hop>>8 == client {
			continue
		}
		if _, ok := rule[pr.hop]; !ok {
			if _, ok := mmdb[pr.hop]; !ok {
				continue
			}
		}
		hub, ok := hubs[pr.hop]
		if !ok {
			hubs[pr.hop] = false
		}
		asn := asns[client]
		if hub || asn == 0 || slices.Contains(seen[pr.hop], asn) {
			continue
		}
		if seen[pr.hop] = append(seen[pr.hop], asn); len(seen[pr.hop]) >= hubASNs {
			hubs[pr.hop] = true
			delete(seen, pr.hop)
		}
	}
	return hubs
}

// dropAtHub decides for one client /24 (group) whether its winner is dropped. city gives the city
// of a pair's hop in the winning round. Both must hold: more than half of the sightings of the
// winning hops (those in hubs) are on hub routers, which is the same as a sighting-weighted median
// of at least hubASNs client ASNs per hop; and the winning hops hold less than half of all hop
// sightings of the client /24 (see the top of the file).
func dropAtHub(group []pair, hubs map[uint32]bool, city func(pr pair) uint32, win uint32) bool {
	var all, support, judged, onHubs uint64
	for _, pr := range group {
		t := uint64(pr.traces)
		all += t
		if city(pr) != win {
			continue
		}
		support += t
		if hub, ok := hubs[pr.hop]; ok {
			judged += t
			if hub {
				onHubs += t
			}
		}
	}
	return onHubs*2 > judged && support*2 < all // less than one half
}

// readASNPrefixes reads the announced IPv4 prefixes of the current ASNs of public.asn, in ASN
// order (read only).
func (p *Pipeline) readASNPrefixes(ctx context.Context) ([]asnPrefix, error) {
	if err := p.CheckPGSQL(); err != nil {
		return nil, err
	}
	conn, err := rdns.Connect(ctx, p.PGSQL)
	if err != nil {
		return nil, err
	}
	defer conn.Close(ctx)
	return queryASNPrefixes(ctx, conn)
}

func queryASNPrefixes(ctx context.Context, conn *pgx.Conn) ([]asnPrefix, error) {
	var got prefixList
	if err := ipdata.ReadAnnounced(ctx, conn, got.reset, got.visit); err != nil {
		return nil, rdns.DBError("read announced prefixes", err)
	}
	return got.list, nil
}

// prefixList collects what ipdata.ReadAnnounced reads.
type prefixList struct{ list []asnPrefix }

// reset empties the list: ReadAnnounced starts again from the first ASN.
func (l *prefixList) reset() { l.list = l.list[:0] }

// visit adds the prefixes of one ASN; a text that is no prefix is left out.
func (l *prefixList) visit(asn int64, _ *string, texts []string) {
	for _, text := range texts {
		if q, err := netip.ParsePrefix(strings.TrimSpace(text)); err == nil {
			l.list = append(l.list, asnPrefix{q, uint32(asn)})
		}
	}
}
