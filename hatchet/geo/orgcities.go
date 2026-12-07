package geo

import (
	"compress/gzip"
	"context"
	"encoding/csv"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// The organization city guess (81-org-city). The ISPs that have no city from any layer get the
// PeeringDB organization's own city of their ASN, before the other ASN guesses (the builder's
// -org-cities, only together with -asn-main). Measured 2026-12-07 on RIPE Atlas (14,249 probes): +57
// right and 37 lost (net +20), country unchanged; the file and the numbers are in
// docs/decisions/geo-guesses-and-checks.md.
//
// The file is not a layer: every *.csv.gz in the layers directory becomes one. It is written in the
// geo directory, outside the layers, like the ASN prefixes. A Postgres error or missing org_*
// columns only skip the guess; they never fail the build.
const (
	// OrgCitySource is the name mmdbbuilder prints ("layer 81-org-city: ...") and writes as city_source.
	OrgCitySource = "81-org-city"

	// orgCitiesFlag is the "mmdbbuilder geo" flag that gives the builder the organization cities file.
	orgCitiesFlag = "-org-cities"

	orgCitiesFile = "org-cities.csv.gz"
)

// orgCityRow is one row of the file: the organization city of an ASN, with its US state (two
// letters) or an empty region.
type orgCityRow struct {
	asn                   int64
	country, city, region string
}

// orgCitiesQuery reads the organization city of every network of the types in pdbOrgCityTypes that has one
// in a two-letter country. The builder only uses a row for addresses of that ASN in that country, and
// only when GeoNames places the city. Read only.
var orgCitiesQuery = func() string {
	types := make([]string, len(pdbOrgCityTypes))
	for i, t := range pdbOrgCityTypes {
		types[i] = "'" + t + "'"
	}
	return `SELECT g.asn, upper(btrim(g.org_country)), btrim(g.org_city),
		CASE WHEN upper(btrim(g.org_country)) = 'US' AND upper(btrim(coalesce(g.org_state, ''))) ~ '^[A-Z]{2}$'
			THEN upper(btrim(g.org_state)) ELSE '' END
	FROM public.asn_geo_pdb g
	WHERE g.info_type IN (` + strings.Join(types, ", ") + `)
	  AND btrim(coalesce(g.org_city, '')) <> ''
	  AND upper(btrim(coalesce(g.org_country, ''))) ~ '^[A-Z]{2}$'
	ORDER BY g.asn`
}()

// readOrgCityRows reads the rows. It returns ok = false (and no rows) when public.asn_geo_pdb lacks
// the org_* columns (the same information_schema check as the PeeringDB layer, no DDL).
func readOrgCityRows(ctx context.Context, dsn string) (rows []orgCityRow, ok bool, err error) {
	conn, err := connect(ctx, dsn)
	if err != nil {
		return nil, false, err
	}
	defer conn.Close(ctx)
	if _, _, ok, err = pdbQueries(ctx, conn); err != nil || !ok {
		return nil, false, err
	}
	res, err := conn.Query(ctx, orgCitiesQuery)
	if err != nil {
		return nil, false, err
	}
	defer res.Close()
	for res.Next() {
		var r orgCityRow
		if err := res.Scan(&r.asn, &r.country, &r.city, &r.region); err != nil {
			return nil, false, err
		}
		rows = append(rows, r)
	}
	return rows, true, res.Err()
}

// writeOrgCitiesFile writes the rows as a gzipped CSV (header asn,country,city,region) through a
// .tmp file and a rename.
func writeOrgCitiesFile(path string, rows []orgCityRow) error {
	tmp := path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	defer os.Remove(tmp)
	defer f.Close()
	gz := gzip.NewWriter(f)
	w := csv.NewWriter(gz)
	w.Write([]string{"asn", "country", "city", "region"})
	for _, r := range rows {
		w.Write([]string{strconv.FormatInt(r.asn, 10), r.country, r.city, r.region})
	}
	w.Flush()
	if err := w.Error(); err != nil {
		return err
	}
	if err := gz.Close(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// downloadOrgCities writes the organization cities file into the geo directory and sets
// src.OrgCities to the rows written. A copy of an older run is removed first, so a file that is there
// always belongs to this run. It never returns an error for the data: a Postgres error, missing
// columns or no rows only skip the guess (logged once, with no values).
func (p *Pipeline) downloadOrgCities(ctx context.Context, src *Source) error {
	path := filepath.Join(p.dir(), orgCitiesFile)
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	read := p.readOrgCities
	if read == nil {
		read = func(ctx context.Context) ([]orgCityRow, bool, error) { return readOrgCityRows(ctx, p.PGSQL) }
	}
	rows, ok, err := read(ctx)
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case err != nil:
		p.log("download: WARNING organization cities not read, building without %s: %v", OrgCitySource, err)
		return nil
	case !ok:
		p.log("download: no org_* columns in asn_geo_pdb yet, building without %s", OrgCitySource)
		return nil
	case len(rows) == 0:
		p.log("download: no organization cities, building without %s", OrgCitySource)
		return nil
	}
	if err := writeOrgCitiesFile(path, rows); err != nil {
		p.log("download: WARNING organization cities not saved, building without %s: %v", OrgCitySource, err)
		return nil
	}
	src.OrgCities = len(rows)
	p.log("download: %d organization cities", len(rows))
	return nil
}

// orgCityArgs is the flag that gives mmdbbuilder the organization cities file, and the status for
// the output: "on", "skipped: no ASN prefixes" (the ASN main fill is not on; the builder refuses
// -org-cities without -asn-main), "skipped: no organization cities" (no file) or
// "skipped: organization cities unreadable". A bad file never fails the build.
func (p *Pipeline) orgCityArgs(asnMainOn bool) (args []string, status string) {
	if !asnMainOn {
		return nil, "skipped: no ASN prefixes"
	}
	path := filepath.Join(p.dir(), orgCitiesFile)
	if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
		return nil, "skipped: no organization cities"
	}
	if err := checkGzipCSV(path, "asn", "country", "city"); err != nil {
		p.log("mmdb: WARNING %s is unreadable or empty; building without the %s guess", orgCitiesFile, OrgCitySource)
		return nil, "skipped: organization cities unreadable"
	}
	return []string{orgCitiesFlag, path}, "on"
}
