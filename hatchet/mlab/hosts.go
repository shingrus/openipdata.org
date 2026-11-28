package mlab

import (
	"context"
	"encoding/csv"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Host-managed servers. Besides its own sites, M-Lab's export lists servers that outside operators
// run. Their names are three letters and an AS number (pvh1916); the three letters are the IATA
// airport code the operator declared, and the export's country and city of such a server are an IP
// geolocation of it, which can be far off. So the server's place is the airport of the code, from
// OurAirports' airports.csv (the workflow's own copy, DataDir/mlab/airports.csv). The city is the
// airport's municipality when GeoNames places that name in the airport's country; otherwise the
// main name of the most populous GeoNames place of the country within hostNearKm of the airport;
// otherwise the server has no place and its rows are dropped.

func (p *Pipeline) airportsPath() string { return filepath.Join(p.dir(), airportsFile) }

// airport is the chosen entry of airports.csv for one IATA code.
type airport struct {
	country string // upper case
	muni    string // as the table writes it
	lat     float64
	lon     float64
	rank    int // 0 large_airport, 1 medium_airport, 2 any other type
	sched   bool
}

// hostAirport is a host-managed site code with its airport and, filled while GeoNames is read, the
// best nearby place.
type hostAirport struct {
	code string // upper-case IATA code
	airport
	key string // placeKey of the municipality

	haveNear bool
	nearPop  int
	nearID   int
	nearName string
}

// nearIndex groups the airports by country for the GeoNames pass.
func nearIndex(list []*hostAirport) map[string][]*hostAirport {
	if len(list) == 0 {
		return nil
	}
	m := map[string][]*hostAirport{}
	for _, a := range list {
		m[a.country] = append(m[a.country], a)
	}
	return m
}

// considerPlace offers one GeoNames line (fields, already split; lat and lon parsed) to the
// airports of its country. The most populous place within hostNearKm wins; ties go to the smaller id.
func considerPlace(airports []*hostAirport, fields []string, lat, lon float64) {
	name := strings.TrimSpace(fields[1])
	if name == "" || !cityOK([]byte(name)) {
		return
	}
	id, err := strconv.Atoi(strings.TrimSpace(fields[0]))
	if err != nil {
		return
	}
	pop, _ := strconv.Atoi(strings.TrimSpace(fields[14]))
	for _, a := range airports {
		if math.Abs(a.lat-lat) > hostNearKm/100 { // a degree of latitude is 111 km
			continue
		}
		if distKm(a.lat, a.lon, lat, lon) > hostNearKm {
			continue
		}
		if !a.haveNear || pop > a.nearPop || pop == a.nearPop && id < a.nearID {
			a.haveNear, a.nearPop, a.nearID, a.nearName = true, pop, id, name
		}
	}
}

// distKm is the great-circle distance between two points in kilometres.
func distKm(lat1, lon1, lat2, lon2 float64) float64 {
	const rad = math.Pi / 180
	dLat, dLon := (lat2-lat1)*rad, (lon2-lon1)*rad
	h := math.Sin(dLat/2)*math.Sin(dLat/2) + math.Cos(lat1*rad)*math.Cos(lat2*rad)*math.Sin(dLon/2)*math.Sin(dLon/2)
	return 2 * 6371.0 * math.Asin(math.Min(1, math.Sqrt(h)))
}

// loadAirports fetches the airport table (only called when the export has host-managed rows) and
// returns the airport of each code that has one. No table at all, or one that cannot be read, gives
// none (status "none"): the rows of the host-managed sites are then dropped and the task goes on.
func (p *Pipeline) loadAirports(ctx context.Context, codes []string, out *SiteLayerOutput) ([]*hostAirport, error) {
	url := p.airURL
	if url == "" {
		url = airportsURL
	}
	status, err := p.fetchCopy(ctx, p.airportsPath(), url, airportsMaxBytes, airportsGate, errNoAirports)
	if err != nil {
		if errors.Is(err, errNoAirports) {
			out.Airports = "none"
			return nil, nil
		}
		return nil, err
	}
	need := make(map[string]bool, len(codes))
	for _, c := range codes {
		need[c] = true
	}
	table, err := readAirports(ctx, p.airportsPath(), need)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		path := p.airportsPath()
		os.Remove(path)
		os.Remove(path + ".etag")
		os.Remove(path + checkedSuffix)
		p.log("site-layer: WARNING %s could not be read and was removed", airportsFile)
		out.Airports = "none"
		return nil, nil
	}
	out.Airports = status
	var list []*hostAirport
	for _, code := range codes {
		if a, ok := table[code]; ok {
			list = append(list, &hostAirport{code: code, airport: a, key: placeKey(a.country, a.muni)})
		}
	}
	return list, nil
}

// readAirports reads airports.csv (untrusted) and returns the airport of each IATA code in need.
// Columns are found by header. An entry is usable when its code is three ASCII letters, its country
// two, its municipality passes the check of a city and its coordinates are in range. Among several
// entries of one code: large_airport, then medium_airport, then any other type; then scheduled
// service; then the first in the file.
func readAirports(ctx context.Context, path string, need map[string]bool) (map[string]airport, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	r := csv.NewReader(f)
	r.FieldsPerRecord = -1
	r.ReuseRecord = true
	head, err := r.Read()
	if err != nil {
		return nil, err
	}
	col := map[string]int{}
	for i, h := range head {
		h = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(h, "\xef\xbb\xbf")))
		if _, dup := col[h]; !dup {
			col[h] = i
		}
	}
	cIATA, ok1 := col["iata_code"]
	cMuni, ok2 := col["municipality"]
	cCountry, ok3 := col["iso_country"]
	cLat, ok4 := col["latitude_deg"]
	cLon, ok5 := col["longitude_deg"]
	if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 {
		return nil, errors.New("airports.csv lacks a column")
	}
	cType, hasType := col["type"]
	cSched, hasSched := col["scheduled_service"]
	width := max(cIATA, cMuni, cCountry, cLat, cLon) + 1

	table := map[string]airport{}
	rows := 0
	for {
		rec, err := r.Read()
		if err == io.EOF {
			break
		}
		if rows++; rows&0xFFF == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		var pe *csv.ParseError
		if errors.As(err, &pe) {
			continue // a malformed row is skipped
		}
		if err != nil {
			return nil, err
		}
		if len(rec) < width {
			continue
		}
		code := strings.ToUpper(strings.TrimSpace(rec[cIATA]))
		if !need[code] || len(code) != 3 || !isASCIILetter(code[0]) || !isASCIILetter(code[1]) || !isASCIILetter(code[2]) {
			continue
		}
		country := strings.ToUpper(strings.TrimSpace(rec[cCountry]))
		if len(country) != 2 || !isASCIILetter(country[0]) || !isASCIILetter(country[1]) {
			continue
		}
		muni := strings.TrimSpace(rec[cMuni])
		if muni == "" || !cityOK([]byte(muni)) || !utf8.ValidString(muni) {
			continue
		}
		lat, err1 := strconv.ParseFloat(strings.TrimSpace(rec[cLat]), 64)
		lon, err2 := strconv.ParseFloat(strings.TrimSpace(rec[cLon]), 64)
		if err1 != nil || err2 != nil || math.IsNaN(lat) || math.IsNaN(lon) || lat < -90 || lat > 90 || lon < -180 || lon > 180 {
			continue
		}
		a := airport{country: country, muni: muni, lat: lat, lon: lon, rank: 2}
		if hasType {
			switch strings.TrimSpace(rec[cType]) {
			case "large_airport":
				a.rank = 0
			case "medium_airport":
				a.rank = 1
			}
		}
		if hasSched && cSched < len(rec) {
			a.sched = strings.EqualFold(strings.TrimSpace(rec[cSched]), "yes")
		}
		if old, have := table[code]; !have || a.rank < old.rank || a.rank == old.rank && a.sched && !old.sched {
			table[code] = a
		}
	}
	return table, nil
}

// addHosts places the host-managed rows. A code is placed when its airport's municipality is a
// GeoNames place (wanted says so after findPlaces), else at the most populous place near the
// airport, by its main name. The rows of a code with no place, and all of them when there is no
// airport table, are dropped. Placed rows join the cities, the candidates and the RTT rows as if
// the export had labelled them so. wanted gets the keys of the cities that were added.
func (d *siteData) addHosts(out *SiteLayerOutput, airports []*hostAirport, wanted map[string]bool) {
	if len(d.hostRows) == 0 {
		return
	}
	ids := make([]int64, len(d.hostCodes)) // city index of each code, -1 when it has no place
	for i := range ids {
		ids[i] = -1
	}
	index := map[string]int{}
	for i, c := range d.hostCodes {
		index[c] = i
	}
	for _, a := range airports {
		city := ""
		switch {
		case wanted[a.key]:
			city = a.muni
		case a.haveNear:
			city = a.nearName
			wanted[placeKey(a.country, city)] = true
		default:
			continue
		}
		id, ok := d.internCity(a.country, city)
		if !ok {
			continue
		}
		ids[index[a.code]] = int64(id)
		out.HostPlaced++
	}
	for _, r := range d.hostRows {
		if ids[r.code] < 0 {
			out.HostDropped++
			continue
		}
		d.add(out, r.client, uint32(ids[r.code]), r.rtt)
	}
	d.hostRows = nil
}

// internCity returns the index of a (country, city) pair of the table, adding it; false when the
// table is full (maxSiteCities).
func (d *siteData) internCity(country, city string) (uint32, bool) {
	k := country + "|" + city
	if id, ok := d.ids[k]; ok {
		return id, true
	}
	if len(d.cities) >= maxSiteCities {
		return 0, false
	}
	id := uint32(len(d.cities))
	d.cities = append(d.cities, siteCity{country, city})
	d.ids[k] = id
	return id, true
}
