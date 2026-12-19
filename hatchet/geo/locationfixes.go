package geo

import (
	"bufio"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"openipdata.org/hatchet/ipdata"
)

// The location fixes layer (75-location-fixes): the city a visitor's own browser reported.
// public.location_fixes (written only by sync-location-fixes; this file only reads it) holds the
// browser reports of the Geolocation API: the reporter's network (an IPv4 /24 or an IPv6 /48), a
// position rounded to about 1 km, its accuracy, the country our database showed the visitor
// (geo_country) and the risk flags of the address. Owner decision 2026-12-17: one report corrects
// the city, above the geofeeds, in the same country only.
//
//  1. The SQL keeps only rows with source browser (the typed /fix rows are never used) reported
//     within the last locationFixesDays days, so those two rules are not counted here. Go applies
//     the rest and counts every skipped report by reason, never echoing it: an accuracy of at
//     most locationFixesMaxAccuracy metres; a valid position (not 0,0); a public canonical /24
//     or /48 (an IPv6 one inside 2000::/3); a geo_country of two capital letters; no risk flag
//     tor, vpn, relay, proxy, hosting or cloud (the browser then shows where the visitor is, not where
//     the address is: a VPN or a data centre), and not the flag unknown (the site could not read
//     a risk collector; a row written before that flag existed is NULL either way).
//  2. The position becomes the NEAREST place of the GeoNames list the build already has
//     (cities1000, the same copy as the builder's -geonames) within locationFixesMaxKm that
//     (a) lies in geo_country, the country our database showed the visitor (so the layer is
//     truly same-country, also at a border), (b) is not a district or former place (the kinds
//     the whois geoloc layer skips) and (c) OWNS its name the way the builder decides it: the
//     builder places a city by name at the most populous place of that name in the country (a
//     primary name beats an alternate one), for the US per state; a place that does not own its
//     name would be drawn at its more populous namesake (Newport on the Isle of Wight at Newport
//     in Wales). The nearest name-owning place is used, not the nearest place: a report near a
//     namesake gets the next name-owning place within the limit, and is skipped (homonym) when
//     there is none. Country, region and city are that place's: its main name, its country, and
//     for a US place its state as "US-XX".
//  3. One row per prefix: the city most votes name wins, a tie goes to the newest report. A vote
//     is one per prefix, place and UTC day, so one reporter's ten reports in a day count once.
//
// The layer has -same-country (layerRules): it only changes the city where the earlier layers
// give the same country. Being number 75 it comes after 70-geofeeds and wins over a geofeed city
// of that country. It is optional: no table, no row, no GeoNames, a database error or a read
// that takes longer than locationFixesTimeout skips it (Source.SkippedLayers) and never fails
// the build nor withholds the health check ping. The file is internal: never uploaded, never
// published. Not measured against RIPE Atlas (about 3 reports exist; the owner shipped it
// without a measurement); measure once there are 100 or more used reports.
const (
	// LocationFixesLayer is the layer file in DataDir/geo/layers.
	LocationFixesLayer = "75-location-fixes.csv.gz"

	locationFixesDays        = 180
	locationFixesMaxAccuracy = 2000 // metres
	locationFixesMaxKm       = 30.0
	locationFixesRowCap      = 100000 // rows read; the site's ring buffer holds at most this many
	locationFixesTimeout     = 2 * time.Minute
)

// Why a report is not used (counted in Source.LocationFixesSkipped, never echoed). Rows of another
// source and rows older than locationFixesDays are not here: the SQL leaves them out.
const (
	fixSkipAccuracy = "accuracy"     // no accuracy, or worse than locationFixesMaxAccuracy
	fixSkipPosition = "position"     // no position, out of range or exactly 0,0
	fixSkipPrefix   = "prefix"       // not a public canonical /24 or /48
	fixSkipCountry  = "country"      // no valid geo_country, or no place of that country within the limit
	fixSkipRisk     = "risk"         // tor, vpn, relay, proxy, hosting or cloud: the position is not the address's
	fixSkipRiskUnk  = "risk_unknown" // the site could not tell (flag "unknown"): absence is not clean
	fixSkipHomonym  = "homonym"      // a place of the country is near, but none of them owns its name
	fixSkipNoPlace  = "no_place"     // no GeoNames place at all within locationFixesMaxKm
)

// fixSkipReasons is the order the reasons are logged in.
var fixSkipReasons = []string{fixSkipAccuracy, fixSkipPosition, fixSkipPrefix, fixSkipCountry, fixSkipRisk, fixSkipRiskUnk, fixSkipHomonym, fixSkipNoPlace}

// fixRiskUnknown is the flag the site writes when its risk answer was not a complete "no" (no risk
// file, a failed lookup, or a collector behind tor, vpn, relay, proxy, hosting or cloud skipped).
const fixRiskUnknown = "unknown"

// fixRiskSkip are the risk flags (the names the site writes, site/fixes.go fixRisk) that make a
// report unusable.
var fixRiskSkip = []string{"tor", "vpn", "relay", "proxy", "hosting", "cloud"}

// fixReport is one row of public.location_fixes as the layer reads it. A pointer is a column that
// can be NULL.
type fixReport struct {
	prefix     string
	lat, lon   *float64
	accuracy   *int32
	geoCountry *string
	risk       []string // NULL and an empty array both read as none, see readLocationFixes
	at         time.Time
}

// fixStats counts what one layer pass saw.
type fixStats struct {
	Read     int            // reports read
	Used     int            // reports that gave a place
	Skipped  map[string]int // by reason
	Prefixes int            // rows written
}

// fixPlace is a GeoNames place a report can name.
type fixPlace struct {
	id       uint32
	name     string
	country  string
	region   string // "US-XX" for a US place with a state, else ""
	lat, lon float64
	pop      int
	owns     bool // the builder places the name at this place (see readFixPlaces)
}

// fixPlaces finds the nearest place to a point with a grid of 0.5 degree cells.
type fixPlaces map[[2]int][]fixPlace

const (
	fixCellsPerDegree = 2
	fixEarthKm        = 6371.0088
)

// fixGlobalV6 is the global unicast block; a reported IPv6 prefix lies inside it.
var fixGlobalV6 = netip.MustParsePrefix("2000::/3")

// fixSkipFeature lists the GeoNames feature codes of a district of a place and of places that no
// longer exist; they are never the city a report names.
var fixSkipFeature = map[string]bool{"PPLX": true, "PPLH": true, "PPLQ": true, "PPLW": true, "PPLCH": true}

func fixCell(lat, lon float64) [2]int {
	return [2]int{int(math.Floor((lat + 90) * fixCellsPerDegree)), int(math.Floor((lon + 180) * fixCellsPerDegree))}
}

// fixLonCells is the number of cells around the world; a cell's longitude index is wrapped into it.
const fixLonCells = 360 * fixCellsPerDegree

func fixWrap(c int) int { return (c%fixLonCells + fixLonCells) % fixLonCells }

func (x fixPlaces) add(p fixPlace) {
	c := fixCell(p.lat, p.lon)
	c[1] = fixWrap(c[1])
	x[c] = append(x[c], p)
}

// fixKm is the great-circle distance (haversine).
func fixKm(lat1, lon1, lat2, lon2 float64) float64 {
	const rad = math.Pi / 180
	dLat, dLon := (lat2-lat1)*rad, (lon2-lon1)*rad
	a := math.Sin(dLat/2)*math.Sin(dLat/2) + math.Cos(lat1*rad)*math.Cos(lat2*rad)*math.Sin(dLon/2)*math.Sin(dLon/2)
	return 2 * fixEarthKm * math.Asin(math.Min(1, math.Sqrt(a)))
}

// nearest returns the closest place within km of the point that ok accepts; of equal distances
// the more populous, then the first by id. It covers every cell the circle can touch and wraps at
// the antimeridian.
func (x fixPlaces) nearest(lat, lon, km float64, ok func(fixPlace) bool) (best fixPlace, found bool) {
	delta := km / fixEarthKm * 180 / math.Pi // degrees of latitude
	dLon := 180.0                            // degrees of longitude the circle spans; all of them near a pole
	if s := math.Sin(km/fixEarthKm) / math.Cos(lat*math.Pi/180); s > 0 && s < 1 {
		dLon = math.Asin(s) * 180 / math.Pi
	}
	loLat, hiLat := fixCell(lat-delta, 0)[0], fixCell(lat+delta, 0)[0]
	loLon, hiLon := fixCell(0, lon-dLon)[1], fixCell(0, lon+dLon)[1]
	if hiLon-loLon+1 >= fixLonCells {
		loLon, hiLon = 0, fixLonCells-1
	}
	bestKm := 0.0
	for la := loLat; la <= hiLat; la++ {
		for lo := loLon; lo <= hiLon; lo++ {
			for _, p := range x[[2]int{la, fixWrap(lo)}] {
				d := fixKm(lat, lon, p.lat, p.lon)
				if d > km || !ok(p) {
					continue
				}
				if !found || d < bestKm || d == bestKm && (p.pop > best.pop || p.pop == best.pop && p.id < best.id) {
					best, bestKm, found = p, d, true
				}
			}
		}
	}
	return best, found
}

// fixOwner is the place a name is filed under in the builder's index.
type fixOwner struct {
	id      uint32
	pop     int64
	primary bool
}

// fixNameKey is the builder's key of a name: country, then the trimmed lower case name;
// a US place with a state is filed under "US:XX" too (mmdbbuilder geoNamesKey, regionalKey).
func fixNameKey(country, name string) string {
	return country + "|" + strings.ToLower(strings.TrimSpace(name))
}

// readFixPlaces reads GeoNames cities1000.txt (tab-separated: id, name, ascii name, alternate
// names, latitude, longitude, feature code, country, state code and population in fields 0 to 5,
// 7, 8, 10 and 14) and marks the places that own their name. It repeats the builder's rule
// (mmdbbuilder loadGeoNamesOpts, placeIn; the two must stay equal): every line indexes its name
// and ascii name (primary) and its alternate names that have a Latin letter (alternate) under
// the country, and for a US place with a two-letter state under the state too; on a collision a
// primary name beats an alternate and otherwise the more populous place wins (the first on a
// tie). The builder places a city of a row with a US state at the owner of the name in that
// state, any other city at the owner in the country. A place owns its name when that owner is
// the place itself. All lines count for the index, also the districts and former places that
// are never a candidate.
func readFixPlaces(path string) (fixPlaces, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	owners := map[string]fixOwner{}
	var cands []fixPlace
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for sc.Scan() {
		fields := strings.Split(sc.Text(), "\t")
		if len(fields) < geonamesMinCols {
			continue
		}
		lat, err1 := strconv.ParseFloat(fields[4], 64)
		lon, err2 := strconv.ParseFloat(fields[5], 64)
		cc := strings.ToUpper(strings.TrimSpace(fields[8]))
		id64, err3 := strconv.ParseUint(fields[0], 10, 32)
		if err1 != nil || err2 != nil || err3 != nil || len(cc) != 2 {
			continue
		}
		pop, _ := strconv.ParseInt(fields[14], 10, 64)
		p := fixPlace{id: uint32(id64), name: fields[1], country: cc, lat: lat, lon: lon, pop: int(pop)}
		if cc == "US" {
			if st := strings.ToUpper(strings.TrimSpace(fields[10])); usStateCode(st) {
				p.region = "US-" + st
			}
		}
		put := func(name string, primary bool) {
			keys := []string{fixNameKey(cc, name)}
			if p.region != "" {
				keys = append(keys, fixNameKey(cc+":"+p.region[3:], name))
			}
			for _, key := range keys {
				old, ok := owners[key]
				if !ok || primary && !old.primary || primary == old.primary && pop > old.pop {
					owners[key] = fixOwner{p.id, pop, primary}
				}
			}
		}
		for _, name := range fields[1:3] {
			if strings.TrimSpace(name) != "" {
				put(name, true)
			}
		}
		for _, name := range strings.Split(fields[3], ",") {
			if strings.ContainsFunc(strings.ToLower(strings.TrimSpace(name)), func(r rune) bool { return r >= 'a' && r <= 'z' }) {
				put(name, false)
			}
		}
		if !fixSkipFeature[fields[7]] && strings.TrimSpace(fields[1]) != "" && math.Abs(lat) <= 90 && math.Abs(lon) <= 180 {
			cands = append(cands, p)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	x := fixPlaces{}
	for _, p := range cands {
		key := fixNameKey(p.country, p.name)
		if p.region != "" {
			key = fixNameKey(p.country+":"+p.region[3:], p.name)
		}
		p.owns = owners[key].id == p.id
		x.add(p)
	}
	if len(x) == 0 {
		return nil, errors.New("no places in the GeoNames file")
	}
	return x, nil
}

// usStateCode reports whether s is two capital letters (GeoNames' admin1 code of a US place).
func usStateCode(s string) bool {
	return len(s) == 2 && s[0] >= 'A' && s[0] <= 'Z' && s[1] >= 'A' && s[1] <= 'Z'
}

// fixCountryCode reports whether s is two capital letters.
func fixCountryCode(s string) bool { return usStateCode(s) }

// fixTally is the reports of one prefix that name one place.
type fixTally struct {
	place  fixPlace
	count  int
	newest time.Time
	days   map[string]bool // the UTC days that already voted for this place
}

// locationFixRows selects the usable reports, finds each one's place and writes one row per
// prefix (the age is decided by the SQL). It writes nothing for a prefix without a
// usable report and returns ErrNoRows when no row was written. Rows come sorted by prefix.
func locationFixRows(reports []fixReport, places fixPlaces, w *csv.Writer) (fixStats, error) {
	st := fixStats{Read: len(reports), Skipped: map[string]int{}}
	byPrefix := map[netip.Prefix]map[uint32]*fixTally{}
	for _, r := range reports {
		var country string
		if r.geoCountry != nil {
			country = *r.geoCountry
		}
		prefix, perr := netip.ParsePrefix(r.prefix)
		switch {
		case r.accuracy == nil || *r.accuracy < 0 || *r.accuracy > locationFixesMaxAccuracy:
			st.Skipped[fixSkipAccuracy]++
			continue
		case r.lat == nil || r.lon == nil || !(math.Abs(*r.lat) <= 90 && math.Abs(*r.lon) <= 180) || *r.lat == 0 && *r.lon == 0:
			st.Skipped[fixSkipPosition]++
			continue
		case perr != nil || prefix.Masked() != prefix || !ipdata.PublicPrefix(prefix) ||
			prefix.Addr().Is4() && prefix.Bits() != 24 || prefix.Addr().Is6() && (prefix.Addr().Is4In6() || prefix.Bits() != 48 || !fixGlobalV6.Contains(prefix.Addr())):
			st.Skipped[fixSkipPrefix]++
			continue
		case !fixCountryCode(country):
			st.Skipped[fixSkipCountry]++
			continue
		case slices.ContainsFunc(r.risk, func(f string) bool { return slices.Contains(fixRiskSkip, f) }):
			st.Skipped[fixSkipRisk]++
			continue
		case slices.Contains(r.risk, fixRiskUnknown):
			st.Skipped[fixSkipRiskUnk]++
			continue
		}
		place, ok := places.nearest(*r.lat, *r.lon, locationFixesMaxKm, func(p fixPlace) bool { return p.owns && p.country == country })
		if !ok {
			switch _, same := places.nearest(*r.lat, *r.lon, locationFixesMaxKm, func(p fixPlace) bool { return p.country == country }); {
			case same:
				st.Skipped[fixSkipHomonym]++
			default:
				if _, any := places.nearest(*r.lat, *r.lon, locationFixesMaxKm, func(fixPlace) bool { return true }); any {
					st.Skipped[fixSkipCountry]++
				} else {
					st.Skipped[fixSkipNoPlace]++
				}
			}
			continue
		}
		st.Used++
		tallies := byPrefix[prefix]
		if tallies == nil {
			tallies = map[uint32]*fixTally{}
			byPrefix[prefix] = tallies
		}
		t := tallies[place.id]
		if t == nil {
			t = &fixTally{place: place}
			tallies[place.id] = t
		}
		// One vote per prefix, place and UTC day: ten reports of one reporter in a day count once.
		if day := r.at.UTC().Format("2006-01-02"); !t.days[day] {
			if t.days == nil {
				t.days = map[string]bool{}
			}
			t.days[day] = true
			t.count++
		}
		if r.at.After(t.newest) {
			t.newest = r.at
		}
	}
	prefixes := make([]netip.Prefix, 0, len(byPrefix))
	for p := range byPrefix {
		prefixes = append(prefixes, p)
	}
	sort.Slice(prefixes, func(i, j int) bool {
		if c := prefixes[i].Addr().Compare(prefixes[j].Addr()); c != 0 {
			return c < 0
		}
		return prefixes[i].Bits() < prefixes[j].Bits()
	})
	for _, prefix := range prefixes {
		var win *fixTally
		for _, t := range byPrefix[prefix] {
			if win == nil || t.count > win.count || t.count == win.count &&
				(t.newest.After(win.newest) || t.newest.Equal(win.newest) && t.place.id < win.place.id) {
				win = t
			}
		}
		layerRowRegion(w, prefix.String(), win.place.country, win.place.region, win.place.name)
		st.Prefixes++
	}
	if st.Prefixes == 0 {
		return st, ErrNoRows
	}
	return st, nil
}

// fixesQuery reads only the columns the layer needs: browser reports within the age window,
// newest first, capped. The source and the age are decided here, so locationFixRows does not
// count them; the other rules are applied there, which counts them by reason.
const fixesQuery = `SELECT prefix::text, lat::float8, lon::float8, accuracy_m, geo_country, risk_flags, reported_at
	FROM public.location_fixes
	WHERE source = 'browser' AND reported_at >= $1
	ORDER BY reported_at DESC
	LIMIT $2`

// readLocationFixes reads public.location_fixes. It only reads: no DDL, sync-location-fixes owns
// the table. It returns ErrNoRows when the table does not exist yet or no row matches. An error
// names the step and the SQLSTATE only (a database message could quote a prefix).
//
// risk_flags: the site writes the true flags of the risk file for the reporter's address, plus
// "unknown" when it could not give a complete answer (since 2026-12-17). NULL and an empty array
// are read as no flags: a clean lookup, or a row written before the "unknown" flag existed (those
// cannot be told apart).
func readLocationFixes(ctx context.Context, dsn string, now time.Time) ([]fixReport, error) {
	conn, err := connect(ctx, dsn)
	if err != nil {
		return nil, err
	}
	defer conn.Close(ctx)
	// to_regclass is NULL for a table that does not exist yet.
	var table *string
	if err := conn.QueryRow(ctx, `SELECT to_regclass('public.location_fixes')::text`).Scan(&table); err != nil {
		return nil, fixesDBError("check", err)
	}
	if table == nil {
		return nil, ErrNoRows
	}
	rows, err := conn.Query(ctx, fixesQuery, now.AddDate(0, 0, -locationFixesDays), locationFixesRowCap)
	if err != nil {
		return nil, fixesDBError("read", err)
	}
	defer rows.Close()
	var out []fixReport
	for rows.Next() {
		var r fixReport
		if err := rows.Scan(&r.prefix, &r.lat, &r.lon, &r.accuracy, &r.geoCountry, &r.risk, &r.at); err != nil {
			return nil, fixesDBError("scan", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fixesDBError("read", err)
	}
	if len(out) == 0 {
		return nil, ErrNoRows
	}
	return out, nil
}

// fixesDBError names the step and the SQLSTATE only: a database message could quote a prefix.
func fixesDBError(op string, err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		return fmt.Errorf("location_fixes %s failed (SQLSTATE %s)", op, pg.Code)
	}
	return fmt.Errorf("location_fixes %s failed", op)
}

// downloadLocationFixes writes the 75-location-fixes layer from public.location_fixes and the
// GeoNames list (the build's own copy, fetched with the usual 7-day gate). The layer is
// optional: no table, no usable report, no GeoNames or a database error skips it
// (src.SkippedLayers, a warning) and never fails the run. Only a cancelled context or a failure
// to write the file is an error.
func (p *Pipeline) downloadLocationFixes(ctx context.Context, client *http.Client, layers string, now time.Time, src *Source) error {
	skip := func(format string, args ...any) { p.skipLayer(src, LocationFixesLayer, format, args...) }
	read := p.readFixes
	if read == nil {
		read = func(ctx context.Context) ([]fixReport, error) { return readLocationFixes(ctx, p.PGSQL, now) }
	}
	timeout := p.fixesTimeout
	if timeout == 0 {
		timeout = locationFixesTimeout
	}
	readCtx, cancelRead := context.WithTimeout(ctx, timeout)
	reports, err := read(readCtx)
	timedOut := readCtx.Err() != nil && ctx.Err() == nil
	cancelRead()
	if cerr := ctx.Err(); cerr != nil {
		return cerr
	}
	if err == nil && len(reports) >= locationFixesRowCap {
		src.LocationFixesCapped = true
		p.log("download: location fixes: the read stopped at the cap of %d reports (the newest are used)", locationFixesRowCap)
	}
	switch {
	case timedOut:
		skip("the read of public.location_fixes took longer than %s", timeout)
		return nil
	case errors.Is(err, ErrNoRows):
		skip("public.location_fixes has no browser reports (has sync-location-fixes run?)")
		return nil
	case err != nil:
		skip("location fixes could not be read: %v", err)
		return nil
	}
	dir := p.evalDir()
	if err := os.MkdirAll(dir, 0o750); err != nil {
		skip("no GeoNames: %v", err)
		return nil
	}
	fetchCtx, cancel := context.WithTimeout(ctx, geoNamesWait)
	path, status := p.fetchGeoNames(fetchCtx, client, dir, now)
	cancel()
	if cerr := ctx.Err(); cerr != nil {
		return cerr
	}
	if path == "" {
		skip("no GeoNames: %s", status)
		return nil
	}
	places, err := readFixPlaces(path)
	if err != nil {
		skip("GeoNames is unreadable")
		return nil
	}
	var st fixStats
	rows, err := writeLayer(filepath.Join(layers, LocationFixesLayer), func(w *csv.Writer) error {
		var err error
		st, err = locationFixRows(reports, places, w)
		return err
	})
	src.LocationFixesRead, src.LocationFixesUsed = st.Read, st.Used
	if len(st.Skipped) > 0 {
		src.LocationFixesSkipped = st.Skipped
	}
	if errors.Is(err, ErrNoRows) {
		skip("no location report gave a city (%s)", fixSkippedText(st.Skipped))
		return nil
	}
	if err != nil {
		return fmt.Errorf("location fix rows: %w", err)
	}
	src.Rows[LocationFixesLayer] = rows
	p.log("download: location fixes: %d reports read, %d used, skipped (%s), %d prefixes", st.Read, st.Used, fixSkippedText(st.Skipped), rows)
	return nil
}

// fixSkippedText lists the skipped reports by reason, in a fixed order: "accuracy 3, no_place 1".
func fixSkippedText(skipped map[string]int) string {
	var parts []string
	for _, reason := range fixSkipReasons {
		if n := skipped[reason]; n > 0 {
			parts = append(parts, fmt.Sprintf("%s %d", reason, n))
		}
	}
	if len(parts) == 0 {
		return "none"
	}
	return strings.Join(parts, ", ")
}
