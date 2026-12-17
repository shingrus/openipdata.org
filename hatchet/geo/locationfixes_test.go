package geo

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

var fixNow = time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

// city makes a GeoNames line (19 fields).
func fixCity(id, name, lat, lon, code, cc, admin1, pop string) string {
	return strings.Join([]string{id, name, name, "", lat, lon, "P", code, cc, "", admin1, "", "", "", pop, "", "", "UTC", "2024-01-01"}, "\t") + "\n"
}

// The places: Paris and the smaller Montrouge 4.8 km south of it, Mission in Kansas and in Texas,
// a ghost "Old Paris" 1 km from the Paris point, a district, and two places near the antimeridian.
var fixGeoNames = fixCity("1", "Paris", "48.85341", "2.3488", "PPLC", "FR", "11", "2138551") +
	fixCity("2", "Montrouge", "48.8162", "2.3139", "PPL", "FR", "11", "48000") +
	fixCity("3", "Mission", "39.0167", "-94.6558", "PPL", "US", "KS", "9400") +
	fixCity("4", "Mission", "26.2159", "-98.3253", "PPL", "US", "TX", "85000") +
	fixCity("5", "Old Paris", "48.8584", "2.3488", "PPLH", "FR", "11", "0") +
	fixCity("6", "Paris 1er", "48.8584", "2.3488", "PPLX", "FR", "11", "0") +
	fixCity("7", "Taveuni East", "-16.8", "179.9", "PPL", "FJ", "03", "3000") +
	fixCity("8", "Bern", "46.94809", "7.44744", "PPLC", "CH", "BE", "134591") +
	// Newport in Wales (116,000) and on the Isle of Wight (25,000): the builder places the name
	// "Newport" in GB at the first one, so the second does not own it.
	fixCity("10", "Newport", "51.5842", "-2.9977", "PPL", "GB", "WLS", "116000") +
	fixCity("11", "Newport", "50.7", "-1.29", "PPL", "GB", "ENG", "25000") +
	// A town of France 12 km from the French side of the border with Switzerland (Geneva side).
	fixCity("12", "Saint-Genis-Pouilly", "46.2467", "6.0214", "PPL", "FR", "84", "11000") +
	fixCity("13", "Geneva", "46.2022", "6.1457", "PPLA", "CH", "GE", "183981") +
	// A big place that has the small place's name as an ALTERNATE name: the primary name wins, so
	// Tinyville owns "Tinyville" although Bigcity is far more populous.
	fixCityAlt("20", "Bigcity", "Tinyville", "47.0", "3.0", "PPL", "FR", "37", "900000") +
	fixCity("21", "Tinyville", "47.2", "3.2", "PPL", "FR", "37", "1500")

// fixCityAlt is fixCity with an alternate name.
func fixCityAlt(id, name, alt, lat, lon, code, cc, admin1, pop string) string {
	return strings.Replace(fixCity(id, name, lat, lon, code, cc, admin1, pop), name+"\t"+name+"\t\t", name+"\t"+name+"\t"+alt+"\t", 1)
}

func fixPlacesFrom(t *testing.T, text string) fixPlaces {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cities1000.txt")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	x, err := readFixPlaces(path)
	if err != nil {
		t.Fatal(err)
	}
	return x
}

func str(v string) *string { return &v }

func f64(v float64) *float64 { return &v }
func i32(v int32) *int32     { return &v }

// good is a usable report; a test changes one field.
func goodFix(prefix string, lat, lon float64, at time.Time) fixReport {
	return fixReport{prefix: prefix, lat: f64(lat), lon: f64(lon), accuracy: i32(100), geoCountry: str("FR"), at: at}
}

// goodFixIn is goodFix for a visitor our database shows in the country cc.
func goodFixIn(cc, prefix string, lat, lon float64, at time.Time) fixReport {
	r := goodFix(prefix, lat, lon, at)
	r.geoCountry = str(cc)
	return r
}

func fixRowsText(t *testing.T, reports []fixReport, places fixPlaces) (string, fixStats, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "layer.csv.gz")
	var st fixStats
	_, err := writeLayer(path, func(w *csv.Writer) error {
		var err error
		st, err = locationFixRows(reports, places, w)
		return err
	})
	if err != nil {
		return "", st, err
	}
	return readGzip(t, path), st, nil
}

func TestLocationFixRowsSelection(t *testing.T) {
	places := fixPlacesFrom(t, fixGeoNames)
	day := fixNow.Add(-24 * time.Hour)
	bad := func(change func(*fixReport)) fixReport {
		r := goodFix("93.184.216.0/24", 48.85, 2.35, day)
		change(&r)
		return r
	}
	reports := []fixReport{
		goodFix("93.184.216.0/24", 48.85, 2.35, day), // used
		bad(func(r *fixReport) { r.accuracy = nil }),
		bad(func(r *fixReport) { r.accuracy = i32(2001) }),
		bad(func(r *fixReport) { r.accuracy = i32(2000) }), // at the limit: used
		bad(func(r *fixReport) { r.lat, r.lon = nil, nil }),
		bad(func(r *fixReport) { r.lat, r.lon = f64(0), f64(0) }),
		bad(func(r *fixReport) { r.lat = f64(91) }),
		bad(func(r *fixReport) { r.prefix = "203.0.113.0/23" }),
		bad(func(r *fixReport) { r.prefix = "203.0.113.5/24" }),
		bad(func(r *fixReport) { r.prefix = "2001:db8::/64" }),
		bad(func(r *fixReport) { r.prefix = "garbage" }),
		bad(func(r *fixReport) { r.prefix = "10.1.2.0/24" }),    // not public
		bad(func(r *fixReport) { r.prefix = "203.0.113.0/24" }), // documentation
		bad(func(r *fixReport) { r.prefix = "2001:db8::/48" }),  // documentation
		bad(func(r *fixReport) { r.prefix = "2002:c000::/48" }), // 6to4
		bad(func(r *fixReport) { r.prefix = "fd00::/48" }),      // outside 2000::/3
		bad(func(r *fixReport) { r.geoCountry = nil }),
		bad(func(r *fixReport) { r.geoCountry = str("fr") }),
		bad(func(r *fixReport) { r.geoCountry = str("") }),
		bad(func(r *fixReport) { r.geoCountry = str("DE") }), // no German place within 30 km
		bad(func(r *fixReport) { r.risk = []string{"tor"} }), // each flag of the list
		bad(func(r *fixReport) { r.risk = []string{"abuse", "vpn"} }),
		bad(func(r *fixReport) { r.risk = []string{"relay"} }),
		bad(func(r *fixReport) { r.risk = []string{"hosting"} }),
		bad(func(r *fixReport) { r.risk = []string{"cloud"} }),
		bad(func(r *fixReport) { r.risk = []string{"unknown"} }), // the site could not tell
		bad(func(r *fixReport) { r.risk = []string{"abuse", "unknown"} }),
		bad(func(r *fixReport) { r.risk = []string{"abuse", "spam"} }), // other flags do not matter: used
		bad(func(r *fixReport) { r.risk = []string{} }),                // an empty array is no flag: used
		bad(func(r *fixReport) { r.lat, r.lon = f64(40), f64(-40) }),   // mid-ocean: no place at all
	}
	text, st, err := fixRowsText(t, reports, places)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int{fixSkipAccuracy: 2, fixSkipPosition: 3, fixSkipPrefix: 9, fixSkipCountry: 4, fixSkipRisk: 5, fixSkipRiskUnk: 2, fixSkipNoPlace: 1}
	if st.Read != len(reports) || st.Used != 4 || st.Prefixes != 1 || len(st.Skipped) != len(want) {
		t.Fatalf("stats %+v", st)
	}
	for k, n := range want {
		if st.Skipped[k] != n {
			t.Errorf("skipped[%s] = %d, want %d", k, st.Skipped[k], n)
		}
	}
	if text != "prefix,country,region,city,source\n93.184.216.0/24,FR,,Paris,\n" {
		t.Errorf("layer = %q", text)
	}
}

// The country is the one our database showed the visitor: only a place of that country counts,
// also where the position lies across a border (Geneva, with a visitor shown in France).
func TestLocationFixRowsCountry(t *testing.T) {
	places := fixPlacesFrom(t, fixGeoNames)
	at := fixNow.Add(-time.Hour)
	text, st, err := fixRowsText(t, []fixReport{
		goodFixIn("FR", "93.184.216.0/24", 46.2022, 6.1457, at), // in Geneva, shown in France: the French town 10 km away
		goodFixIn("CH", "93.184.217.0/24", 46.2022, 6.1457, at),
		goodFixIn("DE", "93.184.218.0/24", 46.2022, 6.1457, at), // places near, none German
	}, places)
	if err != nil {
		t.Fatal(err)
	}
	if text != "prefix,country,region,city,source\n93.184.216.0/24,FR,,Saint-Genis-Pouilly,\n93.184.217.0/24,CH,,Geneva,\n" || st.Skipped[fixSkipCountry] != 1 {
		t.Errorf("layer = %q, stats %+v", text, st)
	}
}

// A place that does not own its name (Newport on the Isle of Wight: the builder would draw the
// city at Newport in Wales) is never used. The nearest name-owning place within 30 km is, and a
// report with none is skipped as a homonym.
func TestLocationFixRowsHomonym(t *testing.T) {
	at := fixNow.Add(-time.Hour)
	report := goodFixIn("GB", "93.184.216.0/24", 50.70, -1.29, at)
	places := fixPlacesFrom(t, fixGeoNames)
	if p, ok := places.nearest(50.70, -1.29, 30, func(p fixPlace) bool { return p.country == "GB" }); !ok || p.id != 11 || p.owns {
		t.Fatalf("the nearest place is Newport (Isle of Wight), which does not own the name: %+v %v", p, ok)
	}
	if p, ok := places.nearest(51.58, -3.0, 30, func(p fixPlace) bool { return p.country == "GB" }); !ok || p.id != 10 || !p.owns {
		t.Fatalf("Newport in Wales owns the name: %+v %v", p, ok)
	}
	_, st, err := fixRowsText(t, []fixReport{report}, places)
	if !errors.Is(err, ErrNoRows) || st.Skipped[fixSkipHomonym] != 1 || st.Used != 0 {
		t.Errorf("err %v, stats %+v", err, st)
	}
	// With a name-owning town within 30 km it is the town.
	cowes := fixGeoNames + fixCity("15", "Cowes", "50.76", "-1.30", "PPL", "GB", "ENG", "9600")
	text, _, err := fixRowsText(t, []fixReport{report}, fixPlacesFrom(t, cowes))
	if err != nil || text != "prefix,country,region,city,source\n93.184.216.0/24,GB,,Cowes,\n" {
		t.Errorf("%q %v", text, err)
	}
	// A primary name beats an alternate name of a bigger place; US places own per state.
	for _, c := range []struct {
		id    uint32
		owns  bool
		label string
	}{{21, true, "Tinyville"}, {20, true, "Bigcity"}, {3, true, "Mission KS"}, {4, true, "Mission TX"}} {
		var found fixPlace
		for _, cell := range places {
			for _, p := range cell {
				if p.id == c.id {
					found = p
				}
			}
		}
		if found.id != c.id || found.owns != c.owns {
			t.Errorf("%s: %+v", c.label, found)
		}
	}
}

func TestFixPlacesNearest(t *testing.T) {
	places := fixPlacesFrom(t, fixGeoNames)
	any := func(fixPlace) bool { return true }
	// Nearest, not most populous: this point is 0.3 km from Montrouge and 4.5 km from Paris.
	if p, ok := places.nearest(48.8165, 2.3139, 30, any); !ok || p.name != "Montrouge" {
		t.Errorf("near Montrouge: %+v %v", p, ok)
	}
	// The ghost and the district 1 km from the Paris point are never the place.
	if p, ok := places.nearest(48.8584, 2.3488, 30, any); !ok || p.name != "Paris" {
		t.Errorf("ghost and district: %+v %v", p, ok)
	}
	// The US state comes with a US place.
	if p, ok := places.nearest(39.0, -94.66, 30, any); !ok || p.name != "Mission" || p.region != "US-KS" || p.country != "US" {
		t.Errorf("Mission KS: %+v %v", p, ok)
	}
	if p, ok := places.nearest(26.22, -98.33, 30, any); !ok || p.region != "US-TX" {
		t.Errorf("Mission TX: %+v %v", p, ok)
	}
	// A place outside the US has no region.
	if p, ok := places.nearest(46.95, 7.45, 30, any); !ok || p.region != "" || p.country != "CH" {
		t.Errorf("Bern: %+v %v", p, ok)
	}
	// The 30 km limit: 27.4 km north of Paris is found, 30.8 km is not.
	if p, ok := places.nearest(49.10, 2.3488, 30, any); !ok || p.name != "Paris" {
		t.Errorf("27 km from Paris: %+v %v", p, ok)
	}
	if p, ok := places.nearest(49.13, 2.3488, 30, any); ok {
		t.Errorf("31 km from Paris was found: %+v", p)
	}
	// Across the antimeridian: the place is at 179.9, the point at -179.95.
	if p, ok := places.nearest(-16.8, -179.95, 30, any); !ok || p.country != "FJ" {
		t.Errorf("antimeridian: %+v %v", p, ok)
	}
}

func TestLocationFixRowsMajority(t *testing.T) {
	places := fixPlacesFrom(t, fixGeoNames)
	at := func(h int) time.Time { return fixNow.Add(-time.Duration(h) * time.Hour) }
	paris := func(h int) fixReport { return goodFix("93.184.216.0/24", 48.85, 2.35, at(h)) }
	montrouge := func(h int) fixReport { return goodFix("93.184.216.0/24", 48.8165, 2.3139, at(h)) }

	// Two Montrouge reports on two days against one Paris, the Paris report being the newest: the
	// majority wins.
	text, _, err := fixRowsText(t, []fixReport{paris(1), montrouge(5), montrouge(30)}, places)
	if err != nil || !strings.Contains(text, "93.184.216.0/24,FR,,Montrouge,\n") {
		t.Errorf("majority: %q %v", text, err)
	}
	// A tie goes to the newest report, whatever the order of the rows.
	for _, reports := range [][]fixReport{
		{paris(2), montrouge(5), paris(30), montrouge(20)},
		{montrouge(20), paris(30), montrouge(5), paris(2)},
	} {
		text, _, err = fixRowsText(t, reports, places)
		if err != nil || !strings.Contains(text, ",Paris,\n") || strings.Contains(text, "Montrouge") {
			t.Errorf("tie: %q %v", text, err)
		}
	}
	// Two reports of one place on one day are one vote; the newest report decides the tie.
	text, _, err = fixRowsText(t, []fixReport{paris(1), paris(2), montrouge(3)}, places)
	if err != nil || !strings.Contains(text, ",Paris,\n") {
		t.Errorf("same place: %q %v", text, err)
	}
}

// One vote per prefix, place and UTC day: ten reports of one reporter in a day count once, so two
// reports on two days beat them.
func TestLocationFixRowsOneVotePerDay(t *testing.T) {
	places := fixPlacesFrom(t, fixGeoNames)
	at := func(h int) time.Time { return fixNow.Add(-time.Duration(h) * time.Hour) } // now is 12:00 UTC
	var reports []fixReport
	for h := 1; h <= 10; h++ { // ten reports on the 17th
		reports = append(reports, goodFix("93.184.216.0/24", 48.85, 2.35, at(h)))
	}
	reports = append(reports,
		goodFix("93.184.216.0/24", 48.8165, 2.3139, at(30)), // the 16th
		goodFix("93.184.216.0/24", 48.8165, 2.3139, at(60))) // the 15th, a third day
	text, st, err := fixRowsText(t, reports, places)
	if err != nil || !strings.Contains(text, ",Montrouge,\n") || st.Used != 12 {
		t.Errorf("two days against one: %q %v %+v", text, err, st)
	}
	// With the ten reports on three days the city is Paris; one report a day for Montrouge ties
	// at three votes each and the newest report decides.
	reports = nil
	for _, h := range []int{1, 2, 25, 26, 49, 50} {
		reports = append(reports, goodFix("93.184.216.0/24", 48.85, 2.35, at(h)))
	}
	for _, h := range []int{3, 27, 51} {
		reports = append(reports, goodFix("93.184.216.0/24", 48.8165, 2.3139, at(h)))
	}
	text, _, err = fixRowsText(t, reports, places)
	if err != nil || !strings.Contains(text, ",Paris,\n") {
		t.Errorf("tie on days, newest wins: %q %v", text, err)
	}
}

func TestLocationFixRowsPrefixes(t *testing.T) {
	places := fixPlacesFrom(t, fixGeoNames)
	at := fixNow.Add(-time.Hour)
	text, st, err := fixRowsText(t, []fixReport{
		goodFixIn("CH", "2a00:1450:1::/48", 46.95, 7.45, at),
		goodFixIn("US", "93.184.217.0/24", 39.0, -94.66, at),
		goodFix("100.128.0.0/24", 48.85, 2.35, at),
		goodFixIn("CH", "2a00:1450:1::/48", 46.95, 7.45, at),
		goodFix("2a00:1450::/48", 48.85, 2.35, at),
	}, places)
	if err != nil {
		t.Fatal(err)
	}
	// One row per prefix, sorted by address: IPv4 before IPv6, the US state in the region column.
	want := "prefix,country,region,city,source\n" +
		"93.184.217.0/24,US,US-KS,Mission,\n" +
		"100.128.0.0/24,FR,,Paris,\n" +
		"2a00:1450::/48,FR,,Paris,\n" +
		"2a00:1450:1::/48,CH,,Bern,\n"
	if text != want || st.Prefixes != 4 || st.Used != 5 {
		t.Errorf("layer = %q, stats %+v", text, st)
	}
}

func TestLocationFixRowsNoRows(t *testing.T) {
	places := fixPlacesFrom(t, fixGeoNames)
	r := goodFix("93.184.216.0/24", 48.85, 2.35, fixNow)
	r.risk = []string{"vpn"}
	if _, st, err := fixRowsText(t, []fixReport{r}, places); !errors.Is(err, ErrNoRows) || st.Skipped[fixSkipRisk] != 1 {
		t.Errorf("err %v, stats %+v", err, st)
	}
}

// The layer is optional, has -same-country, is not a guess and is the last of the layers.
func TestLocationFixesLayerRules(t *testing.T) {
	if LocationFixesLayer != "75-location-fixes.csv.gz" || layerRules[LocationFixesLayer] != "-same-country" || !slices.Contains(optionalLayers, LocationFixesLayer) || !ValidSkip(LocationFixesLayer) {
		t.Errorf("rule %q", layerRules[LocationFixesLayer])
	}
	if LocationFixesLayer <= FeedsLayer {
		t.Errorf("%s must come after %s", LocationFixesLayer, FeedsLayer)
	}
	// Passed to the builder with the same-country flag, after the geofeeds.
	p := &Pipeline{DataDir: t.TempDir()}
	touchLayers(t, p, RIRLayer, FeedsLayer, LocationFixesLayer)
	args, err := p.geoArgs("out.mmdb", nil)
	if err != nil {
		t.Fatal(err)
	}
	line := strings.Join(args, " ")
	if !strings.Contains(line, "-same-country "+LocationFixesLayer) || !strings.HasSuffix(line, LocationFixesLayer) {
		t.Errorf("args = %s", line)
	}
	// Not a guess source.
	if strings.HasPrefix(LocationFixesLayer, "8") {
		t.Error("a layer, not a guess")
	}
}

func TestFixesQueryReadsOnly(t *testing.T) {
	for _, bad := range []string{"INSERT", "UPDATE", "ALTER", "DELETE", "CREATE", "DROP"} {
		if strings.Contains(strings.ToUpper(fixesQuery), bad) {
			t.Errorf("fixesQuery contains %s", bad)
		}
	}
	for _, col := range []string{"note", "geo_city", "asn", "stream_id"} {
		if strings.Contains(fixesQuery, col) {
			t.Errorf("fixesQuery reads %s, which the layer does not need", col)
		}
	}
	// The source and the age are decided in SQL, so the Go side does not count them.
	for _, want := range []string{"source = 'browser'", "reported_at >= $1", "LIMIT $2", "geo_country", "risk_flags"} {
		if !strings.Contains(fixesQuery, want) {
			t.Errorf("fixesQuery lacks %s", want)
		}
	}
}

// downloadFixes runs downloadLocationFixes with a GeoNames server and the given reader.
func downloadFixes(t *testing.T, geoNames string, read func(context.Context) ([]fixReport, error)) (*Pipeline, Source, string, []string, error) {
	t.Helper()
	body := zipBytes(t, geoNames)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(body) }))
	t.Cleanup(server.Close)
	var logs []string
	p := &Pipeline{DataDir: t.TempDir(), refURLs: &evalURLs{geonames: server.URL + "/cities1000.zip"},
		readFixes: read, Progress: func(s string) { logs = append(logs, s) }}
	if err := os.MkdirAll(p.layersDir(), 0o750); err != nil {
		t.Fatal(err)
	}
	src := Source{Rows: map[string]int{}}
	err := p.downloadLocationFixes(context.Background(), server.Client(), p.layersDir(), fixNow, &src)
	return p, src, filepath.Join(p.layersDir(), LocationFixesLayer), logs, err
}

func TestDownloadLocationFixes(t *testing.T) {
	read := func(context.Context) ([]fixReport, error) {
		at := fixNow.Add(-time.Hour)
		return []fixReport{
			goodFix("93.184.216.0/24", 48.85, 2.35, at),
			{prefix: "93.184.217.0/24", lat: f64(40), lon: f64(-40), accuracy: i32(50), geoCountry: str("FR"), at: at},
		}, nil
	}
	_, src, path, logs, err := downloadFixes(t, fixGeoNames, read)
	if err != nil || len(src.SkippedLayers) != 0 || len(src.StaleLayers) != 0 {
		t.Fatalf("err %v, src %+v", err, src)
	}
	if got := readGzip(t, path); got != "prefix,country,region,city,source\n93.184.216.0/24,FR,,Paris,\n" {
		t.Errorf("layer = %q", got)
	}
	if src.Rows[LocationFixesLayer] != 1 || src.LocationFixesRead != 2 || src.LocationFixesUsed != 1 || src.LocationFixesSkipped[fixSkipNoPlace] != 1 {
		t.Errorf("src = %+v", src)
	}
	// The log has counts only.
	joined := strings.Join(logs, "\n")
	if !strings.Contains(joined, "2 reports read, 1 used, skipped (no_place 1), 1 prefixes") || strings.Contains(joined, "203.0.113") || strings.Contains(joined, "Paris") {
		t.Errorf("logs = %q", joined)
	}
}

// A database problem, a missing table, no GeoNames or no usable report only skips the layer.
func TestDownloadLocationFixesSkips(t *testing.T) {
	old := func(context.Context) ([]fixReport, error) {
		r := goodFix("93.184.216.0/24", 48.85, 2.35, fixNow)
		r.accuracy = i32(5000)
		return []fixReport{r}, nil
	}
	for name, c := range map[string]struct {
		geoNames string
		read     func(context.Context) ([]fixReport, error)
		logHas   string
	}{
		"db error": {fixGeoNames, func(context.Context) ([]fixReport, error) {
			return nil, errors.New("location_fixes read failed (SQLSTATE 57014)")
		}, "could not be read"},
		"no table":       {fixGeoNames, func(context.Context) ([]fixReport, error) { return nil, ErrNoRows }, "no browser reports"},
		"no GeoNames":    {"not geonames\n", func(context.Context) ([]fixReport, error) { return old(nil) }, "no GeoNames"},
		"only unusable":  {fixGeoNames, old, "no location report gave a city (accuracy 1)"},
		"empty GeoNames": {fixCity("9", "X", "1", "1", "PPLX", "FR", "", "1"), old, "GeoNames is unreadable"},
	} {
		p, src, path, logs, err := downloadFixes(t, c.geoNames, c.read)
		if err != nil {
			t.Errorf("%s: err %v", name, err)
		}
		if !slices.Equal(src.SkippedLayers, []string{LocationFixesLayer}) || len(src.StaleLayers) != 0 {
			t.Errorf("%s: skipped %v stale %v", name, src.SkippedLayers, src.StaleLayers)
		}
		if _, statErr := os.Stat(path); statErr == nil {
			t.Errorf("%s: a layer file was written", name)
		}
		if names, _ := p.layerFiles(); len(names) != 0 {
			t.Errorf("%s: layer files %v", name, names)
		}
		if !strings.Contains(strings.Join(logs, "\n"), c.logHas) {
			t.Errorf("%s: logs %q, want %q", name, logs, c.logHas)
		}
	}
}

// The real reader: no database turns into an error that the layer skips, and the password in the
// DSN never reaches the log.
func TestDownloadLocationFixesRealReader(t *testing.T) {
	for _, dsn := range []string{"", "postgres://user:s3cret@127.0.0.1:1/db?connect_timeout=1"} {
		body := zipBytes(t, fixGeoNames)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(body) }))
		var logs []string
		p := &Pipeline{DataDir: t.TempDir(), PGSQL: dsn, refURLs: &evalURLs{geonames: server.URL + "/cities1000.zip"},
			Progress: func(s string) { logs = append(logs, s) }}
		os.MkdirAll(p.layersDir(), 0o750)
		src := Source{Rows: map[string]int{}}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		err := p.downloadLocationFixes(ctx, server.Client(), p.layersDir(), fixNow, &src)
		cancel()
		server.Close()
		if err != nil || !slices.Equal(src.SkippedLayers, []string{LocationFixesLayer}) {
			t.Errorf("dsn %q: err %v skipped %v", dsn, err, src.SkippedLayers)
		}
		if strings.Contains(strings.Join(logs, "\n"), "s3cret") {
			t.Errorf("the password is in the log: %q", logs)
		}
	}
}

// Only a cancelled run is an error.
func TestDownloadLocationFixesCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	p := &Pipeline{DataDir: t.TempDir(), readFixes: func(context.Context) ([]fixReport, error) {
		cancel()
		return nil, context.Canceled
	}}
	src := Source{Rows: map[string]int{}}
	if err := p.downloadLocationFixes(ctx, nil, p.layersDir(), fixNow, &src); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
}

// The holdout build leaves the layer out (a browser city would replace the held-out geofeed city);
// the real build passes it.
func TestPrepareHoldoutLocationFixes(t *testing.T) {
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "args")
	script := filepath.Join(dir, "mmdbbuilder")
	os.WriteFile(script, []byte("#!/bin/sh\necho \"$@\" > "+argsFile+"\n"), 0o755)
	p := &Pipeline{DataDir: dir, MMDBBuilder: script, heldOutURLs: heldOutSet(testHeldOut)}
	layers := p.layersDir()
	os.MkdirAll(layers, 0o750)
	writeGzip(t, filepath.Join(layers, RIRLayer), feedHeader)
	writeGzip(t, filepath.Join(layers, LocationFixesLayer), feedHeader+"10.0.0.0/24,DE,,Berlin,\n")
	feeds := feedHeader
	for i := 0; i < 3; i++ {
		feeds += fmt.Sprintf("10.0.%d.0/24,DE,,Berlin,https://feed0.example/geo.csv\n10.1.%d.0/24,FR,,Paris,https://feed1.example/geo.csv\n", i, i)
	}
	writeGzip(t, filepath.Join(layers, FeedsLayer), feeds)
	eval := p.evalDir()
	os.MkdirAll(eval, 0o750)
	mmdb, _, summary, err := p.prepareHoldout(context.Background(), eval)
	if err != nil || mmdb == "" {
		t.Fatalf("%q %q %v", mmdb, summary, err)
	}
	args, _ := os.ReadFile(argsFile)
	if strings.Contains(string(args), LocationFixesLayer) || !strings.Contains(string(args), "holdout/"+FeedsLayer) {
		t.Errorf("the holdout build must not pass the layer: %s", args)
	}
	if !strings.Contains(summary, LocationFixesLayer+" left out") {
		t.Errorf("summary = %q", summary)
	}
	real, err := p.geoArgs("o.mmdb", nil)
	if err != nil || !strings.Contains(strings.Join(real, " "), "-same-country "+LocationFixesLayer) {
		t.Errorf("real build args: %v %v", real, err)
	}
}

// A read that takes longer than the timeout only skips the layer; a read that stops at the cap is
// counted and logged once, with counts only.
func TestDownloadLocationFixesTimeoutAndCap(t *testing.T) {
	body := zipBytes(t, fixGeoNames)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(body) }))
	defer server.Close()
	run := func(timeout time.Duration, read func(context.Context) ([]fixReport, error)) (Source, []string, error) {
		var logs []string
		p := &Pipeline{DataDir: t.TempDir(), refURLs: &evalURLs{geonames: server.URL + "/cities1000.zip"}, readFixes: read,
			fixesTimeout: timeout, Progress: func(s string) { logs = append(logs, s) }}
		os.MkdirAll(p.layersDir(), 0o750)
		src := Source{Rows: map[string]int{}}
		return src, logs, p.downloadLocationFixes(context.Background(), server.Client(), p.layersDir(), fixNow, &src)
	}
	start := time.Now()
	src, _, err := run(50*time.Millisecond, func(ctx context.Context) ([]fixReport, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})
	if err != nil || !slices.Equal(src.SkippedLayers, []string{LocationFixesLayer}) || time.Since(start) > 10*time.Second {
		t.Errorf("timeout: err %v skipped %v", err, src.SkippedLayers)
	}
	// A read that ignores its context and returns late is skipped as well.
	src, _, err = run(20*time.Millisecond, func(context.Context) ([]fixReport, error) {
		time.Sleep(60 * time.Millisecond)
		return []fixReport{goodFix("93.184.216.0/24", 48.85, 2.35, fixNow)}, nil
	})
	if err != nil || !slices.Equal(src.SkippedLayers, []string{LocationFixesLayer}) {
		t.Errorf("late read: err %v skipped %v", err, src.SkippedLayers)
	}

	reports := make([]fixReport, locationFixesRowCap)
	for i := range reports {
		reports[i] = goodFix("93.184.216.0/24", 48.85, 2.35, fixNow)
	}
	src, logs, err := run(0, func(context.Context) ([]fixReport, error) { return reports, nil })
	capLines := 0
	for _, l := range logs {
		if strings.Contains(l, "cap of 100000") {
			capLines++
		}
	}
	if err != nil || !src.LocationFixesCapped || capLines != 1 || src.LocationFixesRead != locationFixesRowCap || src.Rows[LocationFixesLayer] != 1 {
		t.Errorf("cap: err %v capped %v lines %d src %+v", err, src.LocationFixesCapped, capLines, src)
	}
	src, _, _ = run(0, func(context.Context) ([]fixReport, error) { return reports[:10], nil })
	if src.LocationFixesCapped {
		t.Error("capped below the cap")
	}
}
