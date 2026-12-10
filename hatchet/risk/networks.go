package risk

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"sort"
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

// ispQuery reads the ASNs whose PeeringDB main type is exactly Cable/DSL/ISP
// (public.asn_geo_pdb, written by sync-peeringdb). Read only.
const ispQuery = `SELECT asn FROM public.asn_geo_pdb WHERE info_type = 'Cable/DSL/ISP'`

// minISPNetworks is the fewest ASNs the ISP set must have to be used (production has about
// 12,600); a smaller set means the table is empty or half written, and the rule is skipped.
const minISPNetworks = 5000

// ispSet is the ISP set of the rule "an ipverse hosting network whose PeeringDB main type is
// Cable/DSL/ISP is not hosting for the risk file". Skipped is true when the set could not be
// read or is too small: then no network is cleared.
type ispSet struct {
	ASNs    map[int64]bool
	Skipped bool
}

// key is the part of the networks cache key that follows the set: the skipped state, or the
// count and the sum of the ASNs (order free).
func (s ispSet) key() string {
	if s.Skipped {
		return "skipped"
	}
	var sum int64
	for a := range s.ASNs {
		sum += a
	}
	return fmt.Sprintf("%d:%d", len(s.ASNs), sum)
}

// readISPSet reads the ISP set. It never fails: any error or a set below minISPNetworks gives
// Skipped, so every hosting network stays hosting.
func readISPSet(ctx context.Context, conn *pgx.Conn) ispSet {
	rows, err := conn.Query(ctx, ispQuery)
	if err != nil {
		return ispSet{Skipped: true}
	}
	defer rows.Close()
	asns := map[int64]bool{}
	for rows.Next() {
		var asn int64
		if rows.Scan(&asn) != nil {
			return ispSet{Skipped: true}
		}
		asns[asn] = true
	}
	if rows.Err() != nil || len(asns) < minISPNetworks {
		return ispSet{Skipped: true}
	}
	return ispSet{ASNs: asns}
}

// netData is what the networks of public.asn give.
type netData struct {
	Networks int
	// HostingNetworks counts the networks that are hosting AFTER the ISP rule.
	HostingNetworks int
	// ISPCleared counts the networks of ipverse category hosting that the ISP rule cleared.
	ISPCleared int
	Bad        int
	// Categories counts networks per category name (lower case, "none" for an empty one).
	Categories map[string]int
	// Prefixes holds each valid announced prefix once; the value is true while every network
	// that announces it is hosting.
	Prefixes map[netip.Prefix]bool
	isp      ispSet
}

func newNetData(isp ispSet) *netData {
	return &netData{Categories: map[string]int{}, Prefixes: map[netip.Prefix]bool{}, isp: isp}
}

// add records one network. A prefix announced by several networks is hosting only when all of
// them are. A network of category hosting whose ASN is in the ISP set is not hosting (the
// category is still counted as ipverse gives it).
func (d *netData) add(asn int64, category string, prefixes []string) {
	category = strings.ToLower(strings.TrimSpace(category))
	if len(category) > 32 {
		category = category[:32]
	}
	hosting := category == "hosting"
	if hosting && !d.isp.Skipped && d.isp.ASNs[asn] {
		hosting = false
		d.ISPCleared++
	}
	if category == "" {
		category = "none"
	}
	d.Networks++
	d.Categories[category]++
	if hosting {
		d.HostingNetworks++
	}
	for _, text := range prefixes {
		p, ok := parseNetworkPrefix(text)
		if !ok {
			d.Bad++
			continue
		}
		if old, seen := d.Prefixes[p]; seen {
			d.Prefixes[p] = old && hosting
		} else {
			d.Prefixes[p] = hosting
		}
	}
}

// hostingPrefixes counts the prefixes that every announcing network has as hosting.
func (d *netData) hostingPrefixes() int {
	n := 0
	for _, h := range d.Prefixes {
		if h {
			n++
		}
	}
	return n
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
func readNetworks(ctx context.Context, conn *pgx.Conn, isp ispSet) (*netData, error) {
	var data *netData
	err := ipdata.WithJSONFallback(networksQuery, networksFallbackQuery, func(query string) error {
		d := newNetData(isp) // a pass starts from nothing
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
