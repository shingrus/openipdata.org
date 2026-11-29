package risk

import (
	"context"
	"encoding/json"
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

// netData is what the networks of public.asn give.
type netData struct {
	Networks        int
	HostingNetworks int
	Bad             int
	// Categories counts networks per category name (lower case, "none" for an empty one).
	Categories map[string]int
	// Prefixes holds each valid announced prefix once; the value is true while every network
	// that announces it is hosting.
	Prefixes map[netip.Prefix]bool
}

func newNetData() *netData {
	return &netData{Categories: map[string]int{}, Prefixes: map[netip.Prefix]bool{}}
}

// add records one network. A prefix announced by several networks is hosting only when all of
// them are.
func (d *netData) add(category string, prefixes []string) {
	category = strings.ToLower(strings.TrimSpace(category))
	if len(category) > 32 {
		category = category[:32]
	}
	hosting := category == "hosting"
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
func readNetworks(ctx context.Context, conn *pgx.Conn) (*netData, error) {
	var data *netData
	err := ipdata.WithJSONFallback(networksQuery, networksFallbackQuery, func(query string) error {
		d := newNetData() // a pass starts from nothing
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
				d.add(category, append(v4, v6...))
				continue
			}
			var raw string
			if err := rows.Scan(&asn, &raw); err != nil {
				return err
			}
			category, prefixes := parseWholeJSON(raw)
			d.add(category, prefixes)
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
