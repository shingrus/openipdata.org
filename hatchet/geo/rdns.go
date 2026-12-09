package geo

import (
	"context"
	"encoding/csv"
	"fmt"
	"strings"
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

// rdnsRow writes one row. In the named scope a US city gets the region of the CLLI-like
// code in its PTR name, so the builder does not place it in the most populous namesake
// (Mission TX for Mission KS). On the 7 Dec 2026 bench layers this gave RIPE Atlas
// +3 right / -0 lost (Mission KS, Fayetteville AR, Greenville SC); the layer had 235,330
// US rows, none with a region. Other scopes and rows without such a name are unchanged.
func rdnsRow(w *csv.Writer, scope, prefix, country, city, ptr string) {
	if scope == rdnsNamed && country == "US" {
		if st := clliState(city, ptr); st != "" {
			layerRowRegion(w, prefix, country, "US-"+st, city)
			return
		}
	}
	layerRow(w, prefix, country, city)
}

// clliDomains are the customer-name domains of AT&T and Verizon whose host names carry a
// 6-letter CLLI-like code (4 letters of the city, 2 of the state) just before the domain.
var clliDomains = []string{".sbcglobal.net", ".swbell.net", ".pacbell.net", ".bellsouth.net", ".ameritech.net", ".fios.verizon.net"}

var usStates = func() map[string]bool {
	m := map[string]bool{}
	for _, s := range strings.Fields("AL AK AZ AR CA CO CT DE DC FL GA HI ID IL IN IA KS KY LA ME MD MA MI MN MS MO MT NE NV NH NJ NM NY NC ND OH OK OR PA RI SC SD TN TX UT VT VA WA WV WI WY") {
		m[s] = true
	}
	return m
}()

// clliState returns the US state (or DC) in the PTR name's CLLI-like label when the
// label's first 4 letters are an in-order part of the city name and the city starts with
// the label's first letter. It returns "" otherwise.
func clliState(city, ptr string) string {
	name := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(ptr)), ".")
	for _, d := range clliDomains {
		rest, ok := strings.CutSuffix(name, d)
		if !ok {
			continue
		}
		code := rest[strings.LastIndexByte(rest, '.')+1:]
		if len(code) != 6 {
			return ""
		}
		for i := 0; i < 6; i++ {
			if code[i] < 'a' || code[i] > 'z' {
				return ""
			}
		}
		state := strings.ToUpper(code[4:])
		if !usStates[state] {
			return ""
		}
		var letters []byte
		for _, r := range strings.ToLower(city) {
			if r >= 'a' && r <= 'z' {
				letters = append(letters, byte(r))
			}
		}
		// A label that is just the city's own name (austin, IN) is a word, not a code.
		if len(letters) == 0 || letters[0] != code[0] || string(letters) == code {
			return ""
		}
		j := 0
		for _, c := range letters {
			if j < 4 && c == code[j] {
				j++
			}
		}
		if j < 4 {
			return ""
		}
		return state
	}
	return ""
}
