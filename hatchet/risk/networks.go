package risk

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"sort"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"openipdata.org/hatchet/ipdata"
)

// networksQuery reads, for every current ASN, the category (metadata.category of the json
// column, ipverse data) and the announced IPv4 and IPv6 prefixes, so the rest of each document
// is never sent. public.asn.json is TEXT: a value that is not a JSON object has no data, and the
// CASE keeps the cast to jsonb away from it. Postgres 15 compatible. Read only.
const networksQuery = `SELECT a.asn, COALESCE(d.doc #>> '{metadata,category}', ''),
		ARRAY(SELECT t.e FROM jsonb_array_elements_text(CASE WHEN jsonb_typeof(d.doc #> '{prefixes,ipv4}') = 'array' THEN d.doc #> '{prefixes,ipv4}' ELSE '[]'::jsonb END) AS t(e) WHERE t.e IS NOT NULL),
		ARRAY(SELECT t.e FROM jsonb_array_elements_text(CASE WHEN jsonb_typeof(d.doc #> '{prefixes,ipv6}') = 'array' THEN d.doc #> '{prefixes,ipv6}' ELSE '[]'::jsonb END) AS t(e) WHERE t.e IS NOT NULL)
	FROM public.asn a
	CROSS JOIN LATERAL (SELECT CASE WHEN ltrim(a.json, E' \t\r\n') LIKE '{%' THEN a.json::jsonb END AS doc) d
	WHERE ` + ipdata.SeenAtFilter + ` ORDER BY a.asn`

// networksFallbackQuery sends the whole json, for the case that networksQuery cannot cast one
// of the documents to jsonb (ipdata.WithJSONFallback).
const networksFallbackQuery = `SELECT a.asn, a.json FROM public.asn a WHERE ` + ipdata.SeenAtFilter + ` ORDER BY a.asn`

// ispQuery reads the ASNs whose PeeringDB main type is exactly Cable/DSL/ISP or Content
// (public.asn_geo_pdb, written by sync-peeringdb), one query for both sets. Read only.
const ispQuery = `SELECT asn, info_type FROM public.asn_geo_pdb WHERE info_type IN ('Cable/DSL/ISP', 'Content')`

// minISPNetworks is the fewest ASNs the ISP set must have to be used (production has about
// 12,600); a smaller set means the table is empty or half written, and the rule is skipped.
const minISPNetworks = 5000

// ispSet is the PeeringDB part of the rules "an ipverse hosting network whose PeeringDB main type
// is Cable/DSL/ISP is not hosting for the risk file" (ASNs) and "a network with many users is not
// hosting, unless its PeeringDB main type is Content" (Content). Skipped is true when the set could
// not be read or is too small: then no network is cleared by either rule.
type ispSet struct {
	ASNs    map[int64]bool
	Content map[int64]bool
	Skipped bool
}

// key is the part of the networks cache key that follows the set: the skipped state, or the
// count and the sum of the ASNs of each set (order free).
func (s ispSet) key() string {
	if s.Skipped {
		return "skipped"
	}
	return fmt.Sprintf("%s|content:%s", asnSetKey(s.ASNs), asnSetKey(s.Content))
}

func asnSetKey(set map[int64]bool) string {
	var sum int64
	for a := range set {
		sum += a
	}
	return fmt.Sprintf("%d:%d", len(set), sum)
}

// readISPSet reads the ISP set and the Content set. It never fails: any error or an ISP set below
// minISPNetworks gives Skipped, so every hosting network stays hosting.
func readISPSet(ctx context.Context, conn *pgx.Conn) ispSet {
	rows, err := conn.Query(ctx, ispQuery)
	if err != nil {
		return ispSet{Skipped: true}
	}
	defer rows.Close()
	asns, content := map[int64]bool{}, map[int64]bool{}
	for rows.Next() {
		var asn int64
		var kind string
		if rows.Scan(&asn, &kind) != nil {
			return ispSet{Skipped: true}
		}
		if kind == "Content" {
			content[asn] = true
		} else {
			asns[asn] = true
		}
	}
	if rows.Err() != nil || len(asns) < minISPNetworks {
		return ispSet{Skipped: true}
	}
	return ispSet{ASNs: asns, Content: content}
}

// The network types of a network row (the value of the row): the ipverse category mapped to one
// of these, or empty (unknown stays unknown).
const (
	typeHosting    = "hosting"
	typeISP        = "isp"
	typeBusiness   = "business"
	typeEducation  = "education"
	typeGovernment = "government"
	typeGateway    = "gateway"
)

// networkType maps an ipverse category (lower case) to a network type; any other category gives
// the empty type.
func networkType(category string) string {
	switch category {
	case "hosting":
		return typeHosting
	case "isp":
		return typeISP
	case "business":
		return typeBusiness
	case "education_research":
		return typeEducation
	case "government_admin":
		return typeGovernment
	}
	return ""
}

// netData is what the networks of public.asn give.
type netData struct {
	Networks int
	// HostingNetworks counts the networks that are hosting AFTER the ISP rule and the users rule.
	HostingNetworks int
	// ISPCleared counts the networks of ipverse category hosting that the ISP rule cleared.
	ISPCleared int
	// ContentHosting counts the networks of category business made hosting by their PeeringDB
	// type Content; HandHosting the networks of the hand table alwaysHosting that were read.
	ContentHosting int
	HandHosting    int
	// Gateways counts the networks of the hand table companyGateways that were read (they are
	// not counted in HostingNetworks).
	Gateways int
	// GatewayPrefixes counts the prefixes that applyGatewayPrefixes made gateway.
	GatewayPrefixes int
	// UsersHostingCleared and UsersBusinessCleared count the networks of ipverse category hosting
	// (after the ISP rule) and business that the users rule made isp.
	UsersHostingCleared  int
	UsersBusinessCleared int
	Bad                  int
	// Categories counts networks per category name (lower case, "none" for an empty one).
	Categories map[string]int
	// Prefixes holds each valid announced prefix once; the value is its network type (hosting,
	// isp, business, education, government, gateway), or empty when it is unknown. A prefix announced by
	// several networks has a type only when every one of them has that same type.
	// applyGatewayPrefixes may add a range of gatewayPrefixes that is announced only as part of a
	// larger prefix.
	Prefixes map[netip.Prefix]string
	// VPNOwn holds the announced prefixes of the networks of vpnOwnNetworks with their provider.
	VPNOwn map[netip.Prefix]string
	// TypeChanges holds the networks whose final type differs from the type their ipverse
	// category gives (by any rule), with that final type. The site shows it on the network page.
	TypeChanges map[int64]string
	isp         ispSet
	users       usersSet
}

func newNetData(isp ispSet, users usersSet) *netData {
	return &netData{Categories: map[string]int{}, Prefixes: map[netip.Prefix]string{}, VPNOwn: map[netip.Prefix]string{}, TypeChanges: map[int64]string{}, isp: isp, users: users}
}

// usersRuleOn reports whether the users rule is in use: it needs both the user estimates and the
// PeeringDB sets (the Content exclusion).
func (d *netData) usersRuleOn() bool { return !d.users.Skipped && !d.isp.Skipped }

// alwaysHosting lists the networks that are hosting whatever their category, PeeringDB type or
// users say (a hand table, the owner's rule: hand corrections live in the code). They rent
// servers or addresses and no open source says so: ipverse has them as isp or business, PeeringDB
// as Cable/DSL/ISP, NSP, Enterprise or nothing. Named by an outside review of one day of web
// traffic (2026-12-18), where two other methods saw them as hosting.
var alwaysHosting = map[int64]bool{
	199524: true, // G-Core Labs
	137409: true, // GSL Networks
	834:    true, // IPXO
	12027:  true, // Hytron Network Services
	17433:  true,
	151407: true,
	202662: true,
	401434: true,
	983:    true, // Akari Networks
	38136:  true,
	131466: true,
	139734: true,
	400951: true,
	211381: true, // Podaon
}

// companyGateways lists the networks of security-gateway vendors (a hand table): office users of
// many companies leave to the internet through their addresses, so they are not hosting.
// Measured 2026-12-18 with the APNIC user estimates: about 1.73 million IPv4 addresses and about
// 960,000 users; 1.62 million of the addresses had the hosting type. The users rule misses them
// because their users are spread over many countries. It wins over every other rule.
var companyGateways = map[int64]bool{
	22616:  true, // Zscaler
	53813:  true,
	62044:  true,
	55256:  true, // Netskope
	36692:  true, // Cisco Umbrella
	25605:  true,
	13150:  true, // Cato Networks
	138627: true,
	396253: true, // iboss
	202276: true,
	137922: true,
	44444:  true, // Forcepoint
	203724: true, // Skyhigh Security
	205272: true,
	62654:  true, // Menlo Security
}

// gatewayPrefixes lists the address ranges of security-gateway vendors that lie inside a network
// of another type, so companyGateways cannot mark them (a hand table): Microsoft Global Secure
// Access sends office users out of two ranges inside the space AS8075 announces, and AS8075 is
// hosting. Measured 2026-12-23: 288 /24s, all hosting before. It wins over every other network
// rule; a connection row of a /24 still replaces gateway, as for companyGateways.
var gatewayPrefixes = []netip.Prefix{
	netip.MustParsePrefix("128.94.0.0/19"), // Microsoft Global Secure Access
	netip.MustParsePrefix("151.206.0.0/16"),
}

// vpnOwnNetworks lists the networks that a VPN provider runs for itself (a hand table): every
// address of them that a VPN list flags without a provider gets this provider. Measured
// 2026-12-18: the lists name single server addresses (17,246) but flag whole ranges (3.4 million
// addresses), so 0.5% of the flagged space had a name; these networks hold about 1,330 of its
// 13,861 /24s. Networks that rent to several providers (M247, Datacamp: 77% of the space) cannot
// be named. In each network below every named server address belongs to the one provider.
var vpnOwnNetworks = map[int64]string{
	136787: "nordvpn", // PacketHub
	207137: "nordvpn",
	147049: "nordvpn",
	141039: "nordvpn",
	209854: "surfshark", // Cyberzone
	209103: "protonvpn", // Proton AG
	199218: "protonvpn",
	208172: "protonvpn",
	39351:  "mullvad", // 31173 Services
}

// nameVPNRows gives the provider of vpnOwn to every vpn row that has none and lies inside one of
// its prefixes (the longest one). It returns how many rows got a name.
func nameVPNRows(rows []inputRow, vpnOwn map[netip.Prefix]string) int {
	if len(vpnOwn) == 0 {
		return 0
	}
	named := 0
	for i, row := range rows {
		if row.kind != "vpn" || row.value != "" {
			continue
		}
		for bits := row.prefix.Bits(); bits >= 0; bits-- {
			cover, err := row.prefix.Addr().Prefix(bits)
			if err != nil {
				break
			}
			if provider, ok := vpnOwn[cover]; ok {
				rows[i].value = provider
				named++
				break
			}
		}
	}
	return named
}

// add records one network, by the first rule that fits: a network of companyGateways is gateway
// (never hosting, never counted as hosting); a network of alwaysHosting is hosting; a
// network of category business whose PeeringDB main type is Content is hosting (measured
// 2026-12-18: 933 networks, 8 home and 18 data-centre RIPE Atlas probes inside them, 4.0 addresses
// per 100,000 on 3 or more blocklists against 1.6 for the hosting category). A network of category hosting whose ASN is in the ISP set is isp (the
// category is still counted as ipverse gives it); then a hosting or business network with many
// users (usersCleared) is isp too. A prefix announced by several networks keeps its type only when
// all of them have the same one.
func (d *netData) add(asn int64, category string, prefixes []string) {
	category = strings.ToLower(strings.TrimSpace(category))
	if len(category) > 32 {
		category = category[:32]
	}
	typ := networkType(category)
	categoryType := typ
	if category == "" {
		category = "none"
	}
	d.Networks++
	d.Categories[category]++
	valid := make([]netip.Prefix, 0, len(prefixes))
	for _, text := range prefixes {
		p, ok := parseNetworkPrefix(text)
		if !ok {
			d.Bad++
			continue
		}
		valid = append(valid, p)
	}
	if companyGateways[asn] {
		typ = typeGateway
		d.Gateways++
	} else if alwaysHosting[asn] {
		typ = typeHosting
		d.HandHosting++
	} else if typ == typeBusiness && !d.isp.Skipped && d.isp.Content[asn] {
		typ = typeHosting
		d.ContentHosting++
	} else if typ == typeHosting && !d.isp.Skipped && d.isp.ASNs[asn] {
		typ = typeISP
		d.ISPCleared++
	} else if (typ == typeHosting || typ == typeBusiness) && d.usersCleared(asn, valid) {
		if typ == typeHosting {
			d.UsersHostingCleared++
		} else {
			d.UsersBusinessCleared++
		}
		typ = typeISP
	}
	if typ == typeHosting {
		d.HostingNetworks++
	}
	if typ != "" && typ != categoryType {
		d.TypeChanges[asn] = typ
	}
	if provider := vpnOwnNetworks[asn]; provider != "" {
		for _, p := range valid {
			d.VPNOwn[p] = provider
		}
	}
	for _, p := range valid {
		if old, seen := d.Prefixes[p]; seen {
			if old != typ {
				d.Prefixes[p] = ""
			}
		} else {
			d.Prefixes[p] = typ
		}
	}
}

// applyGatewayPrefixes is the last rule for the prefixes, run when every network has been added:
// an announced prefix inside a range of table (or equal to it) is gateway, and a range that only
// a less specific announced prefix covers is added as gateway itself (the builder lets the more
// specific network row win). A range with nothing announced over or inside it adds nothing.
// TypeChanges is per network and stays as it is.
func (d *netData) applyGatewayPrefixes(table []netip.Prefix) {
	for p := range d.Prefixes {
		for _, t := range table {
			if t.Bits() <= p.Bits() && t.Contains(p.Addr()) {
				d.Prefixes[p] = typeGateway
				d.GatewayPrefixes++
				break
			}
		}
	}
	for _, t := range table {
		if _, announced := d.Prefixes[t]; announced {
			continue
		}
		for bits := t.Bits() - 1; bits >= 0; bits-- {
			cover, err := t.Addr().Prefix(bits)
			if err != nil {
				break
			}
			if _, ok := d.Prefixes[cover]; ok {
				d.Prefixes[t] = typeGateway
				d.GatewayPrefixes++
				break
			}
		}
	}
}

// The users rule (APNIC Labs user estimates, users.go): a network of category hosting or business
// is isp when ALL hold: its users (the sum over its countries) are at least usersMinUsers and at
// least usersMinPerAddress per IPv4 address it announces; at least usersMinTopShare of them are in
// its largest country; its PeeringDB main type is not Content; it is not in usersNeverISP. A
// network with no IPv4 is never changed.
// Measured 2026-12-18 (APNIC file of 16 December, the whole rule before the hand table): hosting,
// 334 networks cleared, 83 home and 5 data-centre RIPE Atlas probes inside them; business, 2,288
// networks, 166 home and 4 data-centre probes. Without the one-country condition 38 data-centre
// probes were inside the cleared hosting networks (M247, Datacamp, Vultr). The cleared hosting
// space, without Hurricane Electric, has about 0.8 addresses per 100,000 on 3 or more blocklists
// against 1.6 for the hosting that stays.
const (
	usersMinUsers      = 10000
	usersMinPerAddress = 0.25
	// Users spread over many countries are a VPN or proxy network, not an access network.
	usersMinTopShare = 0.9
)

// usersNeverISP lists the networks the users rule must never change (a hand table, the owner's
// rule: corrections live in code).
var usersNeverISP = map[int64]bool{
	6939: true, // Hurricane Electric: transit and tunnel broker; 377 addresses on 3+ blocklists, measured 2026-12-18
}

// usersCleared reports whether the users rule applies to the network asn that announces the valid
// prefixes.
func (d *netData) usersCleared(asn int64, valid []netip.Prefix) bool {
	if !d.usersRuleOn() {
		return false
	}
	u := d.users.Users[asn]
	if u.Total < usersMinUsers || float64(u.Top) < usersMinTopShare*float64(u.Total) || d.isp.Content[asn] || usersNeverISP[asn] {
		return false
	}
	addrs := ipv4Addresses(valid)
	return addrs > 0 && float64(u.Total) >= usersMinPerAddress*float64(addrs)
}

// ipv4Addresses counts the IPv4 addresses of the prefixes; a prefix inside another one of the
// list (or the same one twice) counts once. IPv6 prefixes are ignored.
func ipv4Addresses(prefixes []netip.Prefix) uint64 {
	v4 := make([]netip.Prefix, 0, len(prefixes))
	for _, p := range prefixes {
		if p.Addr().Is4() {
			v4 = append(v4, p)
		}
	}
	sort.Slice(v4, func(i, j int) bool {
		if c := v4[i].Addr().Compare(v4[j].Addr()); c != 0 {
			return c < 0
		}
		return v4[i].Bits() < v4[j].Bits()
	})
	var total uint64
	var last netip.Prefix
	for _, p := range v4 {
		if last.IsValid() && last.Contains(p.Addr()) {
			continue // a shorter prefix with the same address comes first, so it is the container
		}
		last = p
		total += 1 << (32 - p.Bits())
	}
	return total
}

// hostingPrefixes counts the prefixes that every announcing network has as hosting.
func (d *netData) hostingPrefixes() int {
	n := 0
	for _, t := range d.Prefixes {
		if t == typeHosting {
			n++
		}
	}
	return n
}

// typePrefixes counts the prefixes per network type (hosting included; the unknown ones are not
// counted).
func (d *netData) typePrefixes() map[string]int {
	out := map[string]int{}
	for _, t := range d.Prefixes {
		if t != "" {
			out[t]++
		}
	}
	return out
}

// topCategories keeps the largest categories (ties by name) and sums the rest as "other", so the
// map has at most max keys.
func topCategories(all map[string]int, max int) map[string]int {
	if len(all) <= max {
		out := make(map[string]int, len(all))
		for k, v := range all {
			out[k] = v
		}
		return out
	}
	names := make([]string, 0, len(all))
	for k := range all {
		names = append(names, k)
	}
	sort.Slice(names, func(i, j int) bool {
		if all[names[i]] != all[names[j]] {
			return all[names[i]] > all[names[j]]
		}
		return names[i] < names[j]
	})
	out := map[string]int{}
	for i, k := range names {
		if i < max-1 {
			out[k] = all[k]
		} else {
			out["other"] += all[k]
		}
	}
	return out
}

// parseNetworkPrefix accepts a masked, public prefix: IPv4 /8 to /24, IPv6 /16 to /48.
func parseNetworkPrefix(text string) (netip.Prefix, bool) {
	p, err := netip.ParsePrefix(strings.TrimSpace(text))
	if err != nil || p != p.Masked() || p.Addr().Is4In6() || !ipdata.PublicPrefix(p) {
		return netip.Prefix{}, false
	}
	lo, hi := 8, 24
	if p.Addr().Is6() {
		lo, hi = 16, 48
	}
	if p.Bits() < lo || p.Bits() > hi {
		return netip.Prefix{}, false
	}
	return p, true
}

// readNetworks reads every current ASN of public.asn. A json that Postgres cannot cast to
// jsonb makes the query fail, and the read is repeated with the whole json parsed here.
func readNetworks(ctx context.Context, conn *pgx.Conn, isp ispSet, users usersSet) (*netData, error) {
	var data *netData
	err := ipdata.WithJSONFallback(networksQuery, networksFallbackQuery, func(query string) error {
		d := newNetData(isp, users) // a pass starts from nothing
		rows, err := conn.Query(ctx, query)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var asn int64
			if query == networksQuery {
				var category string
				var v4, v6 []string
				if err := rows.Scan(&asn, &category, &v4, &v6); err != nil {
					return err
				}
				d.add(asn, category, append(v4, v6...))
				continue
			}
			var raw string
			if err := rows.Scan(&asn, &raw); err != nil {
				return err
			}
			category, prefixes := parseWholeJSON(raw)
			d.add(asn, category, prefixes)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		d.applyGatewayPrefixes(gatewayPrefixes)
		data = d
		return nil
	})
	return data, err
}

// parseWholeJSON reads the category and the prefixes out of a whole public.asn.json value; a
// document that does not parse has none. Like the main query, a prefix list that is not an array
// is empty and an entry that is not a string is skipped (the others of the network stay).
func parseWholeJSON(raw string) (string, []string) {
	var doc struct {
		Metadata struct {
			Category any `json:"category"`
		} `json:"metadata"`
		Prefixes struct {
			IPv4 json.RawMessage `json:"ipv4"`
			IPv6 json.RawMessage `json:"ipv6"`
		} `json:"prefixes"`
	}
	if json.Unmarshal([]byte(raw), &doc) != nil {
		return "", nil
	}
	category, _ := doc.Metadata.Category.(string)
	var out []string
	for _, list := range []json.RawMessage{doc.Prefixes.IPv4, doc.Prefixes.IPv6} {
		var items []any
		if json.Unmarshal(list, &items) != nil {
			continue
		}
		for _, it := range items {
			if s, ok := it.(string); ok {
				out = append(out, s)
			}
		}
	}
	return category, out
}

// maxTypeChanges is the most networks the "#network-types" line may list (the builder's cap, a copy
// of its riskMaxTypedNetworks); production has about 4,400.
const maxTypeChanges = 20000

// typeChangesLine gives the canonical "#network-types" line (without the line break): the types in
// alphabetical order, each with its ASNs in ascending order, "gateway=1,2;hosting=3". It is empty
// when there is nothing to list or the list is above maxTypeChanges (then the line is left out and
// the site shows the category).
func typeChangesLine(changes map[int64]string) string {
	if len(changes) == 0 || len(changes) > maxTypeChanges {
		return ""
	}
	byType := map[string][]int64{}
	for asn, typ := range changes {
		byType[typ] = append(byType[typ], asn)
	}
	types := make([]string, 0, len(byType))
	for typ := range byType {
		types = append(types, typ)
	}
	sort.Strings(types)
	parts := make([]string, 0, len(types))
	for _, typ := range types {
		asns := byType[typ]
		sort.Slice(asns, func(i, j int) bool { return asns[i] < asns[j] })
		texts := make([]string, len(asns))
		for i, a := range asns {
			texts[i] = strconv.FormatInt(a, 10)
		}
		parts = append(parts, typ+"="+strings.Join(texts, ","))
	}
	return "#network-types " + strings.Join(parts, ";")
}
