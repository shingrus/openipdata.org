package geo

import (
	"context"
	"encoding/csv"
	"fmt"

	"openipdata.org/hatchet/ipdata"
)

// The scopes of public.rdns_geo_layer (written by resolve-ips), one per layer.
const (
	rdnsTraced = "traced" // 65-rdns: /24s whose traceroute passed a router with a city in its name
	rdnsWide   = "wide"   // 35-rdns-wide: announced prefixes (at most /16) that such /24s voted for
	rdnsNamed  = "named"  // 67-rdns-names: gap /24s whose sampled customer PTR names decode to one city
)

// rdnsLayers are the layers written from public.rdns_geo_layer, by scope, in layer order.
// 35-rdns-wide is off since 2026-11-21: on RIPE Atlas its city was right for 36% of the
// 722 probes it answered, below every guess, and a rebuild of that day's layers without it
// gained 53 and lost 32 probes (right city 59.98% -> 60.13%, precision 60.97% -> 61.12%;
// moving it below 30-pdb and 25-bgp, or letting it only fill, changed nothing). resolve-ips
// still writes the scope; adding the line back turns the layer on again.
var rdnsLayers = []struct{ name, scope string }{
	{RDNSLayer, rdnsTraced},
	{RDNSNamesLayer, rdnsNamed},
}

// rdnsQuery lists the rows of one scope. Read only. router_ptr is the PTR name that gave
// the city (NULL for none); only the named scope uses it.
const rdnsQuery = `SELECT prefix::text, upper(btrim(country)), btrim(city), router_ptr
	FROM public.rdns_geo_layer
	WHERE scope = $1
	  AND length(btrim(country)) = 2
	  AND btrim(city) <> ''
	ORDER BY prefix`

// writeRDNSRows writes the rows of one scope of public.rdns_geo_layer as a
// layer and returns how many. It only reads: no DDL, resolve-ips owns the table.
// It returns ErrNoRows when the table does not exist yet or has no row of the
// scope, which skips the layer for this run.
func writeRDNSRows(ctx context.Context, dsn, scope string, w *csv.Writer) (int, error) {
	if scope != rdnsTraced && scope != rdnsWide && scope != rdnsNamed {
		return 0, fmt.Errorf("unknown rDNS scope %q", scope)
	}
	conn, err := connect(ctx, dsn)
	if err != nil {
		return 0, err
	}
	defer conn.Close(ctx)
	// to_regclass is NULL for a table that does not exist yet.
	var table *string
	if err := conn.QueryRow(ctx, `SELECT to_regclass('public.rdns_geo_layer')::text`).Scan(&table); err != nil {
		return 0, err
	}
	if table == nil {
		return 0, ErrNoRows
	}
	rows, err := conn.Query(ctx, rdnsQuery, scope)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var prefix, code, city string
		var ptr *string
		if err := rows.Scan(&prefix, &code, &city, &ptr); err != nil {
			return 0, err
		}
		p := ""
		if ptr != nil {
			p = *ptr
		}
		rdnsRow(w, scope, prefix, code, city, p)
		n++
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if n == 0 {
		return 0, ErrNoRows
	}
	return n, nil
}

// rdnsRow writes one row. In the named scope a US city gets the region of the state that its
// PTR name writes next to the city (a CLLI-like code "brlnvt", or "burlington.vt"; see
// ipdata.USStateInName), so the builder does not place it in the most populous namesake
// (Mission TX for Mission KS). The first version of the rule, limited to the AT&T and
// Verizon domains, gave on the 7 Dec 2026 bench layers RIPE Atlas +3 right / -0 lost
// (Mission KS, Fayetteville AR, Greenville SC); the layer had 235,330 US rows, none with a
// region. The rule is no longer limited to those domains: on the same bench 8 more of the
// probe /24s' rows got a region (106, were 98) and no probe changed. Other scopes (the traced
// scope has not been measured) and rows whose name gives no single state are unchanged.
func rdnsRow(w *csv.Writer, scope, prefix, country, city, ptr string) {
	if scope == rdnsNamed && country == "US" {
		if st := ipdata.USStateInName(city, ptr); st != "" {
			layerRowRegion(w, prefix, country, "US-"+st, city)
			return
		}
	}
	layerRow(w, prefix, country, city)
}
