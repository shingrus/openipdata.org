package rdns

import (
	"context"
	"net/netip"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// scopeNamed rows of rdns_geo_layer: a gap /24 whose customer PTR names (see sample.go) decode to
// one city, layer 67-rdns-names. They are volatile: recomputed every rebuild from the current
// rules, never sticky (not carried, not in the shrink guard), never marking traced_networks
// located, and they cast no wide vote.
const scopeNamed = "named"

// customerName is the PTR name of one sampled host.
type customerName struct {
	IP  netip.Addr
	PTR string
}

// customerNet is a /24 of customer_name_networks with the ok names of its hosts.
type customerNet struct {
	Prefix  netip.Prefix
	Country string
	Names   []customerName
}

// namedStats counts what locateNamed found.
type namedStats struct {
	Networks int // /24s read (with at least one name)
	Names    int // names read
	Matched  int // names that gave a city
	Rows     int // /24s given a row
	Ties     int // /24s skipped: two cities with the most names
	Foreign  int // /24s skipped: the city's country is not the row's
}

// locateNamed gives each /24 the city most of its names decode to. Per name the rules are tried as
// target names are in locate: the legacy rules first, then the learned candidate rules (a
// domain's ranks in order); a name gives at most one city. The /24 gets the city with the most
// names (a tie gives none) when its country is the row's country. The row's router_ip and
// router_ptr are the first host (by address) that gave the winning city, a legacy match
// preferred; rule_name and method are that name's, as for traced rows. same_asn is NULL.
func locateNamed(nets []customerNet, rules []rule, cityRules cityRuleIndex) ([]geoRow, namedStats) {
	var st namedStats
	var rows []geoRow
	type found struct {
		city   cityKey
		ip     netip.Addr
		ptr    string
		rule   string
		method string
	}
	for _, n := range nets {
		if len(n.Names) == 0 {
			continue
		}
		st.Networks++
		var hits []found
		for _, nm := range n.Names {
			st.Names++
			if r := firstMatch(rules, nm.PTR); r != nil {
				hits = append(hits, found{cityKey{r.country, r.city}, nm.IP, nm.PTR, r.name, methodRule})
			} else if c, r, ok := firstCityRuleMatchRule(cityRules, nm.PTR); ok {
				hits = append(hits, found{c, nm.IP, nm.PTR, candidateRuleName(r), methodCandidate})
			} else {
				continue
			}
			st.Matched++
		}
		count := map[cityKey]int{}
		for _, h := range hits {
			count[h.city]++
		}
		var top cityKey
		topN, tied := 0, false
		for c, k := range count {
			switch {
			case k > topN:
				top, topN, tied = c, k, false
			case k == topN:
				tied = true
			}
		}
		if topN == 0 {
			continue
		}
		if tied {
			st.Ties++
			continue
		}
		if !strings.EqualFold(top.Country, n.Country) {
			st.Foreign++
			continue
		}
		var best *found
		for i := range hits {
			h := &hits[i]
			if h.city != top {
				continue
			}
			if best == nil || (best.method != methodRule && h.method == methodRule) ||
				(best.method == h.method && h.ip.Less(best.ip)) {
				best = h
			}
		}
		rows = append(rows, geoRow{Prefix: n.Prefix, Scope: scopeNamed, Country: top.Country, City: top.City,
			RouterIP: best.ip, PTR: best.ptr, Rule: best.rule, Method: best.method})
		st.Rows++
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Prefix.Addr().Less(rows[j].Prefix.Addr()) })
	return rows, st
}

// customerPageRows is the number of /24s one page of readCustomerNets reads (a variable so a test
// can use a small page). 2026-12-06: the single statement that unnested and sorted every name hit the
// server's statement timeout at about 949,000 /24s and 2.68 million names; the table grows by about
// 200,000 /24s a day, so each statement now reads one page on the primary key.
var customerPageRows = 20000

// customerCutoffQuery computes the start of the window once, so every page uses the same cutoff.
const customerCutoffQuery = `SELECT now() - $1::text::interval`

// customerPageFirst and customerPageNext read one page of /24s (hosts and names as arrays, no
// unnest, no sort beyond the primary key). Read only. ORDER BY c.prefix, not prefix: the output column
// is prefix::text, and a bare name in ORDER BY means that column, which sorts as text, not as addresses.
const (
	customerPageFirst = `SELECT c.prefix::text, c.country, c.hosts, c.names FROM public.customer_name_networks c
	WHERE c.sampled_at > $1 ORDER BY c.prefix LIMIT $2`
	customerPageNext = `SELECT c.prefix::text, c.country, c.hosts, c.names FROM public.customer_name_networks c
	WHERE c.sampled_at > $1 AND c.prefix > $3::text::cidr ORDER BY c.prefix LIMIT $2`
)

// customerNetOf builds the customerNet of one row: the hosts that have a name, by address. A row
// whose hosts and names differ in length, or without a name, gives none.
func customerNetOf(prefix, country string, hosts []netip.Prefix, names []*string) (customerNet, bool) {
	p, err := netip.ParsePrefix(prefix)
	if err != nil || len(hosts) != len(names) {
		return customerNet{}, false
	}
	n := customerNet{Prefix: p, Country: strings.ToUpper(strings.TrimSpace(country))}
	for i, h := range hosts {
		if names[i] == nil || *names[i] == "" {
			continue
		}
		n.Names = append(n.Names, customerName{IP: h.Addr().Unmap(), PTR: *names[i]})
	}
	if len(n.Names) == 0 {
		return customerNet{}, false
	}
	sort.SliceStable(n.Names, func(i, j int) bool { return n.Names[i].IP.Less(n.Names[j].IP) })
	return n, true
}

// readCustomerNets reads the sampled /24s of the last window with their ok names, in keyset pages
// on the primary key (see customerPageRows), ordered by prefix and then host address. A missing
// table (sample-names has not run) means none.
func readCustomerNets(ctx context.Context, conn *pgx.Conn, window string) ([]customerNet, error) {
	var table *string
	if err := conn.QueryRow(ctx, `SELECT to_regclass('public.customer_name_networks')::text`).Scan(&table); err != nil {
		return nil, dbError("read customer names", err)
	}
	if table == nil {
		return nil, nil
	}
	var cutoff time.Time
	if err := conn.QueryRow(ctx, customerCutoffQuery, window).Scan(&cutoff); err != nil {
		return nil, dbError("read customer names", err)
	}
	var nets []customerNet
	last := ""
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var rows pgx.Rows
		var err error
		if last == "" {
			rows, err = conn.Query(ctx, customerPageFirst, cutoff, customerPageRows)
		} else {
			rows, err = conn.Query(ctx, customerPageNext, cutoff, customerPageRows, last)
		}
		if err != nil {
			return nil, dbError("read customer names", err)
		}
		count := 0
		for rows.Next() {
			var prefix, country string
			var hosts []netip.Prefix
			var names []*string
			if err := rows.Scan(&prefix, &country, &hosts, &names); err != nil {
				rows.Close()
				return nil, dbError("read customer names", err)
			}
			count++
			last = prefix
			if n, ok := customerNetOf(prefix, country, hosts, names); ok {
				nets = append(nets, n)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, dbError("read customer names", err)
		}
		if count < customerPageRows {
			return nets, nil
		}
	}
}
