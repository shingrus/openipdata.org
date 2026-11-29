package geo

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"net/netip"
	"strconv"

	"github.com/jackc/pgx/v5"

	"openipdata.org/hatchet/ipdata"
	"openipdata.org/hatchet/schema"
)

// pdbQuery picks the ASNs whose PeeringDB city is known (sync-peeringdb sets
// it only when it holds at least 30% of the ASN's presence) and whose
// PeeringDB country matches the whois country of public.asn. Read only.
//
// Only networks whose main city holds at least pdbMinDominance (40%) of their
// presence are used, although sync-peeringdb stores cities from 30% (the website and the SQLite
// export read that table). Measured 2026-11-22 on RIPE Atlas: networks at 30-40% dominance were
// right 29.5% of the time, below every guess; the 40% bar gained +44 and lost 30 probes (net +14),
// a 50% bar net +13.
//
// Global-scope networks are kept: leaving them out (2026-11-10) halved the
// holdout city score (6.48% to 3.41%), so their dominant city is mostly right.
//
// public.asn never loses rows, so an ASN that left the source is left out
// after 7 days without a build-asn-data run seeing it. A NULL seen_at counts
// only until the first run has stamped some row: after that, NULL means the
// ASN was already gone when the column was added.
//
// The json column is read reduced to its prefixes object (ipdata.PrefixesJSON);
// pdbWholeQuery is the same with the whole json, for a damaged value (writeASNPrefixRows).
const pdbMinDominance = 0.4

// pdbMinBitsV4: 30-pdb writes no IPv4 row broader than a /16 (fewer than 16 prefix bits); IPv6 and
// 40-hosting are unchanged. Measured 2026-11-29 on RIPE Atlas: dropping the 772 IPv4 rows broader
// than /16 (247M addresses) gave +20 right and 8 lost probes (net +12), the guesses fill those
// addresses; PeeringDB rows were right 39% at /8-/15, 47% at /16-/19, 63% at /20-/23, 74% at /24.
const pdbMinBitsV4 = 16

var (
	pdbQuery      = pdbSelect(ipdata.PrefixesJSON)
	pdbWholeQuery = pdbSelect("a.json")
)

func pdbSelect(doc string) string {
	return `SELECT ` + doc + `, upper(btrim(g.country)), btrim(g.city)
	FROM public.asn a JOIN public.asn_geo_pdb g USING (asn)
	WHERE btrim(coalesce(g.city, '')) <> ''
	  AND upper(btrim(a.country)) = upper(btrim(g.country))
	  AND g.dominance >= ` + strconv.FormatFloat(pdbMinDominance, 'f', -1, 64) + `
	  AND ` + ipdata.SeenAtFilter + `
	ORDER BY a.asn`
}

// hostingQuery picks hosting networks whose PeeringDB facilities are all in
// one city (sync-peeringdb sets fac_city only then). "Content" is PeeringDB's
// network type for hosting, cloud and content networks. A Global-scope
// network is left out, and so is one without a 2-letter facility country.
// The registration country is not compared: this layer may change it, which
// is the point (a hoster's block registered to a customer abroad). Read only.
//
// Like pdbQuery it reads the json reduced (hostingWholeQuery: the whole json).
var (
	hostingQuery      = hostingSelect(ipdata.PrefixesJSON)
	hostingWholeQuery = hostingSelect("a.json")
)

func hostingSelect(doc string) string {
	return `SELECT ` + doc + `, upper(btrim(g.fac_country)), btrim(g.fac_city)
	FROM public.asn a JOIN public.asn_geo_pdb g USING (asn)
	WHERE g.info_type = 'Content'
	  AND coalesce(g.info_scope, '') <> 'Global'
	  AND g.fac_count >= 1
	  AND btrim(coalesce(g.fac_city, '')) <> ''
	  AND length(btrim(coalesce(g.fac_country, ''))) = 2
	  AND ` + ipdata.SeenAtFilter + `
	ORDER BY a.asn`
}

// writePDBRows writes every announced prefix of those ASNs as a layer row
// with the PeeringDB country and city.
// It returns the ASNs that had a prefix, the rows written and the IPv4 rows skipped for having
// fewer than pdbMinBitsV4 prefix bits.
func writePDBRows(ctx context.Context, dsn string, w *csv.Writer) (asns, prefixes, broad int, err error) {
	conn, err := connect(ctx, dsn)
	if err != nil {
		return 0, 0, 0, err
	}
	defer conn.Close(ctx)
	return writeASNPrefixRows(ctx, conn, pdbQuery, pdbWholeQuery, pdbMinBitsV4, w)
}

// connect opens the read-only connection. There is no schema.Ensure in this
// workflow: Ensure's ALTER TABLE statements take ACCESS EXCLUSIVE locks on
// tables the writers own. The writers create the columns the queries use.
func connect(ctx context.Context, dsn string) (*pgx.Conn, error) {
	if dsn == "" {
		return nil, fmt.Errorf("PGSQL is not set")
	}
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return nil, fmt.Errorf("connect to Postgres: %w", schema.HideDSN(err))
	}
	return conn, nil
}

// writeASNPrefixRows runs a query that returns (public.asn.json or its prefixes object,
// country, city) and writes every announced prefix of each ASN as a layer row. It returns the
// number of ASNs that had a prefix (counted before the cut), the number of rows written and the
// number of IPv4 rows skipped for having fewer than minBitsV4 prefix bits (0 = no cut). A damaged json value fails the
// reduced query (a document Postgres cannot cast to jsonb, ipdata.WithJSONFallback) and the read is repeated with the whole query. The CSV writer
// is never touched by a failed pass: a pass collects its rows in memory and they are written
// only after it has read every row, so nothing is written twice or half.
func writeASNPrefixRows(ctx context.Context, conn *pgx.Conn, reduced, whole string, minBitsV4 int, w *csv.Writer) (asns, prefixes, broad int, err error) {
	var rows []prefixRow
	err = ipdata.WithJSONFallback(reduced, whole, func(query string) error {
		var perr error
		rows, asns, perr = readASNPrefixRows(ctx, conn, query)
		return perr
	})
	if err != nil {
		return 0, 0, 0, err
	}
	rows, broad = dropBroadV4(rows, minBitsV4)
	for _, r := range rows {
		layerRow(w, r.prefix, r.code, r.city)
	}
	return asns, len(rows), broad, nil
}

// dropBroadV4 removes the IPv4 rows with fewer than minBitsV4 prefix bits and counts them.
func dropBroadV4(rows []prefixRow, minBitsV4 int) ([]prefixRow, int) {
	if minBitsV4 <= 0 {
		return rows, 0
	}
	kept := rows[:0:0]
	for _, r := range rows {
		if p, err := netip.ParsePrefix(r.prefix); err == nil && p.Addr().Is4() && p.Bits() < minBitsV4 {
			continue
		}
		kept = append(kept, r)
	}
	return kept, len(rows) - len(kept)
}

// prefixRow is one layer row read by readASNPrefixRows.
type prefixRow struct{ prefix, code, city string }

// readASNPrefixRows reads the rows of one query: every announced prefix (masked) with the
// country and city of its ASN, and the number of ASNs that had a prefix.
func readASNPrefixRows(ctx context.Context, conn *pgx.Conn, query string) (out []prefixRow, asns int, err error) {
	rows, err := conn.Query(ctx, query)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var raw, code, city string
		if err := rows.Scan(&raw, &code, &city); err != nil {
			return nil, 0, err
		}
		before := len(out)
		for _, p := range ipdata.ASNPrefixes(raw) {
			out = append(out, prefixRow{p.Masked().String(), code, city})
		}
		if len(out) > before {
			asns++
		}
	}
	return out, asns, rows.Err()
}

// writeHostingRows writes every announced prefix of the hosting networks as a
// layer row and returns how many. Before sync-peeringdb has added the
// facility columns the query would fail, so it returns ErrNoRows then, and
// when nothing matches.
func writeHostingRows(ctx context.Context, dsn string, w *csv.Writer) (int, error) {
	conn, err := connect(ctx, dsn)
	if err != nil {
		return 0, err
	}
	defer conn.Close(ctx)
	var columns int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = 'asn_geo_pdb'
		  AND column_name IN ('info_type', 'info_scope', 'fac_count', 'fac_city', 'fac_country')`).Scan(&columns); err != nil {
		return 0, err
	}
	if columns < 5 {
		return 0, ErrNoRows
	}
	_, prefixes, _, err := writeASNPrefixRows(ctx, conn, hostingQuery, hostingWholeQuery, 0, w)
	if err != nil {
		return 0, err
	}
	if prefixes == 0 {
		return 0, ErrNoRows
	}
	return prefixes, nil
}

// ixQuery lists the internet exchange peering LAN prefixes with a 2-letter
// country (sync-peeringdb already drops the rest) and a city. An exchange
// without a city stays in the table but not in the layer: the layer is there
// for the exchange's city. Read only.
const ixQuery = `SELECT prefix, upper(btrim(country)), btrim(city)
	FROM public.geo_ix_pdb
	WHERE length(btrim(country)) = 2
	  AND btrim(coalesce(city, '')) <> ''
	ORDER BY prefix`

// ErrNoRows means an optional layer has no rows: its source does not exist yet
// or is empty, which is the state before sync-peeringdb has run once with the
// data the layer needs. The layer is skipped for that run.
var ErrNoRows = errors.New("layer has no rows")

// writeIXRows writes every exchange prefix that has a city as a layer row and
// returns how many. It only reads: no DDL, as ALTER TABLE would take a lock
// that can block on sync-peeringdb's replace. It returns ErrNoRows when the
// table is missing or empty.
func writeIXRows(ctx context.Context, dsn string, w *csv.Writer) (int, error) {
	conn, err := connect(ctx, dsn)
	if err != nil {
		return 0, err
	}
	defer conn.Close(ctx)
	// to_regclass is NULL for a table that does not exist yet.
	var table *string
	if err := conn.QueryRow(ctx, `SELECT to_regclass('public.geo_ix_pdb')::text`).Scan(&table); err != nil {
		return 0, err
	}
	if table == nil {
		return 0, ErrNoRows
	}
	rows, err := conn.Query(ctx, ixQuery)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var prefix, code, city string
		if err := rows.Scan(&prefix, &code, &city); err != nil {
			return 0, err
		}
		layerRow(w, prefix, code, city)
		n++
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if n > 0 {
		return n, nil
	}
	// Nothing written: an empty table is the rollout state, but a table
	// with rows that all lack a city or country is a data problem.
	var total int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM public.geo_ix_pdb`).Scan(&total); err != nil {
		return 0, err
	}
	if total == 0 {
		return 0, ErrNoRows
	}
	return 0, nil
}
