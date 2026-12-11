package main

// The RTT city check (mmdbbuilder geo -rtt-city): the speed-of-light test of rttcountry.go
// applied to cities.
//
// Each client /24 of the RTT file (the same file as -rtt-country) has, per M-Lab server, a
// lowest round-trip time r ms. The client is at most r * 100 km + 100 km from the server, so
// the /24 lies inside one disk per row. A part of the tree inside the /24 whose city has a
// point outside any disk has an impossible city, unless its city_source is 70-geofeeds (the
// operator's own statement). It is replaced, in the same country, by the first of:
//
//	B: the city with most addresses in the (ASN, country) group of the /24 that lies inside
//	   every disk (cities counted as the guesses count them: placed by GeoNames, not a guess);
//	   city_source 87-rtt-network;
//	C: the most populous city of the country (any source) that lies inside every disk;
//	   city_source 87-rtt-country;
//	else the record stays.
//
// Both are guesses (guessSources). The check runs after all layers and after the guesses, just
// before the write; evidence comes from one snapshot of the tree taken before it changes
// anything, and a guessed city never counts as evidence for B. It needs -geonames; without
// -asn-main only C is tried. IPv4 only; the output without the flag is unchanged.
//
// -ping-city adds a second source of disks: the ping times of the hosting ping file of
// -ping-country (pingcountry.go), only those of at most 30 ms. They join the reply-time rows of
// their /24, so the pass, the rules and both sources are the same; the check runs when either file
// is given.

import (
	"errors"
	"fmt"
	"math"
	"net/netip"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/maxmind/mmdbwriter"
	"github.com/maxmind/mmdbwriter/inserter"
	"github.com/maxmind/mmdbwriter/mmdbtype"
)

const (
	// The city_sources of the two replacements, both guesses.
	rttNetworkSource = "87-rtt-network"
	rttCountrySource = "87-rtt-country"

	rttCityKmPerMs  = 100.0 // km one way per ms of round-trip time
	rttCityMarginKm = 100.0 // added to every disk
	rttCityKeep     = "70-geofeeds"

	// Ping times (-ping-city) above this are not used: longer ones were measured to change nothing.
	pingCityMaxMs = rttMaxMs
)

type rttCityCounts struct {
	rows, skipped, clients, impossible, byNet, byCountry, kept int
	moved                                                      int            // parts moved to another country (-rtt-city-move)
	feedImpossible, feedReplaced, feedPrefixes                 int            // 70-geofeeds parts impossible / replaced, /24s with a replaced part (-rtt-city-feed)
	ping                                                       pingCityCounts // empty without -ping-city
	feedAddrs                                                  uint64         // addresses of the replaced 70-geofeeds parts
}

func (c rttCityCounts) String() string {
	return fmt.Sprintf("rtt-city: %d rows, %d skipped, %d /24s, %d impossible parts, %d 87-rtt-network, %d 87-rtt-country, %d kept",
		c.rows, c.skipped, c.clients, c.impossible, c.byNet, c.byCountry, c.kept)
}

// rttMoveKm is the value of -rtt-city-move, set by main (0 = off). It is a package variable because
// buildGeoNames has many callers; applyRTTCity takes it as a parameter.
var rttMoveKm float64

// rttFeedKm is the value of -rtt-city-feed, set by main (0 = off): a 70-geofeeds city is checked too,
// but is impossible only when its excess is above this many km. The excess is the largest, over the
// disks of the /24, of (distance from the disk centre to the city - disk radius): how far the city
// lies beyond the most violated disk.
var rttFeedKm float64

// diskExcessKm returns the largest distance by which the point lies beyond a disk (<= 0 inside all,
// -Inf for no disk).
func diskExcessKm(disks []disk, lat, lon float64) float64 {
	m := math.Inf(-1)
	for _, d := range disks {
		m = math.Max(m, haversineKm(d.lat, d.lon, lat, lon)-d.km)
	}
	return m
}

func (c rttCityCounts) moveLine() string {
	return fmt.Sprintf("rtt-city-move: %d parts moved to another country", c.moved)
}

func (c rttCityCounts) feedLine() string {
	return fmt.Sprintf("rtt-city-feed: %d geofeed parts impossible, %d replaced, %d /24s, %d addresses", c.feedImpossible, c.feedReplaced, c.feedPrefixes, c.feedAddrs)
}

// anyCand is a counted city of any country (the candidates of -rtt-city-move).
type anyCand struct {
	code string
	pickCand
}

// anyCands lists the placed counted cities of every country, most populous first (ties: code, name,
// key); built once, on the first use.
func (ev *cityEvidence) anyCands(index geoNames) []anyCand {
	if ev.all != nil {
		return ev.all
	}
	ev.all = []anyCand{}
	for code, g := range ev.countries {
		for _, c := range g.pick(code, index) {
			ev.all = append(ev.all, anyCand{code, c})
		}
	}
	slices.SortFunc(ev.all, func(a, b anyCand) int {
		switch {
		case a.pop != b.pop:
			if a.pop > b.pop {
				return -1
			}
			return 1
		case a.code != b.code:
			return strings.Compare(a.code, b.code)
		case a.c.name != b.c.name:
			return strings.Compare(a.c.name, b.c.name)
		}
		return strings.Compare(a.key, b.key)
	})
	return ev.all
}

// pickAny returns the most populous candidate of any country that lies inside every disk.
func (ev *cityEvidence) pickAny(index geoNames, disks []disk) (anyCand, bool) {
	minKm := math.Inf(1)
	var ref disk
	for _, d := range disks {
		if d.km < minKm {
			minKm, ref = d.km, d
		}
	}
	// 111.0 is a little under a real degree (111.195 km): the pre-check must never reject a point insideAll accepts
	deg := minKm / 111.0
	for _, c := range ev.anyCands(index) {
		if math.Abs(c.lat-ref.lat) > deg || !insideAll(disks, c.lat, c.lon) {
			continue
		}
		return c, true
	}
	return anyCand{}, false
}

// cityLeaf is a range of the snapshot with a country, a city and its source.
type cityLeaf struct {
	lo, hi uint32
	rec    uint32
}

type cityRec struct{ code, city, source, region string }

// snapshotCities lists the IPv4 networks of the tree that have a country, in address order
// (like treeLeaves, but with the city_source). The tree is only read.
func snapshotCities(tree *mmdbwriter.Tree) ([]cityLeaf, []cityRec) {
	var leaves []cityLeaf
	var recs []cityRec
	index := map[cityRec]uint32{}
	for addr := netip.IPv4Unspecified(); ; {
		n, value := tree.Get(addr.AsSlice())
		q := treePrefix(n, addr)
		lo, hi := prefixBounds(q)
		if m, ok := value.(mmdbtype.Map); ok {
			code, _ := m["country_code"].(mmdbtype.String)
			city, _ := m["city_name"].(mmdbtype.String)
			src, _ := m["city_source"].(mmdbtype.String)
			region, _ := m["city_region"].(mmdbtype.String)
			if code != "" {
				r := cityRec{string(code), strings.TrimSpace(string(city)), string(src), string(region)}
				id, ok := index[r]
				if !ok {
					id = uint32(len(recs))
					index[r] = id
					recs = append(recs, r)
				}
				if k := len(leaves); k > 0 && leaves[k-1].rec == id && leaves[k-1].hi+1 == lo {
					leaves[k-1].hi = hi
				} else {
					leaves = append(leaves, cityLeaf{lo, hi, id})
				}
			}
		}
		if hi == 1<<32-1 {
			return leaves, recs
		}
		addr = netip.AddrFrom4([4]byte{byte((hi + 1) >> 24), byte((hi + 1) >> 16), byte((hi + 1) >> 8), byte(hi + 1)})
	}
}

// cityEvidence holds the counted cities of the snapshot.
type cityEvidence struct {
	groups    map[groupKey]*asnGroup // not-guess cities per (ASN, country)
	countries map[string]*asnGroup   // every counted city per country
	all       []anyCand              // every placed counted city of every country, for -rtt-city-move
}

func buildCityEvidence(leaves []cityLeaf, recs []cityRec, segs []asnSeg, index geoNames) *cityEvidence {
	ev := &cityEvidence{groups: map[groupKey]*asnGroup{}, countries: map[string]*asnGroup{}}
	newGroup := func() *asnGroup { return &asnGroup{cities: map[string]*cityCount{}} }
	keys := make([]string, len(recs))
	state := make([]uint8, len(recs)) // 0 unknown, 1 placed, 2 not placed
	for _, l := range leaves {
		r := recs[l.rec]
		norm := normCity(r.city)
		if norm == "" {
			continue
		}
		if state[l.rec] == 0 {
			state[l.rec] = 2
			if pl, ok := index.placeOf(place{code: r.code, city: r.city, region: r.region}); ok {
				state[l.rec] = 1
				keys[l.rec] = placeKey(pl)
			}
		}
		if state[l.rec] != 1 {
			continue
		}
		g := ev.countries[r.code]
		if g == nil {
			g = newGroup()
			ev.countries[r.code] = g
		}
		g.add(keys[l.rec], norm, spelled{r.city, r.region}, uint64(l.hi)-uint64(l.lo)+1)
		if isGuessSource(r.source) {
			continue
		}
		overlaps(segs, l.lo, l.hi, func(seg asnSeg, a, b uint32) {
			key := groupKey{seg.asn, r.code}
			g := ev.groups[key]
			if g == nil {
				g = newGroup()
				ev.groups[key] = g
			}
			g.add(keys[l.rec], norm, spelled{r.city, r.region}, uint64(b)-uint64(a)+1)
		})
	}
	return ev
}

type disk struct{ lat, lon, km float64 }

func insideAll(disks []disk, lat, lon float64) bool {
	for _, d := range disks {
		if haversineKm(d.lat, d.lon, lat, lon) > d.km {
			return false
		}
	}
	return true
}

// pickCity chooses the replacement among the cities of g that lie inside every disk: with
// byCount the one with most addresses (B), else the most populous (C). Ties: smaller name, then the
// smaller place key (two places of one name, such as the Portlands, are two entries).
// It returns the written spelling (the city and its region).
func pickCity(g *asnGroup, code string, index geoNames, disks []disk, byCount bool) (spelled, bool) {
	best := pickCityCand(g, code, index, disks, byCount)
	if best == nil {
		return spelled{}, false
	}
	return best.c.spelling(), true
}

func pickCityCand(g *asnGroup, code string, index geoNames, disks []disk, byCount bool) *pickCand {
	var best *pickCand
	for i := range g.pick(code, index) {
		c := &g.picks[i]
		if !insideAll(disks, c.lat, c.lon) {
			continue
		}
		var better bool
		switch {
		case best == nil:
			better = true
		case byCount:
			better = c.c.n > best.c.n || c.c.n == best.c.n && (c.c.name < best.c.name || c.c.name == best.c.name && c.key < best.key)
		default:
			better = c.pop > best.pop || c.pop == best.pop && (c.c.name < best.c.name || c.c.name == best.c.name && c.key < best.key)
		}
		if better {
			best = c
		}
	}
	return best
}

// pickCand is a counted city of a group that the index places: its place and written spelling,
// found once per group (pickCity asks for every city of the group for every impossible part).
type pickCand struct {
	key      string
	c        *cityCount
	lat, lon float64
	pop      int64
}

// pick returns the placed cities of the group for the country code (built on the first call and
// dropped when the group changes). The result does not depend on the order of the cities: pickCity
// breaks every tie by the key, which is unique.
func (g *asnGroup) pick(code string, index geoNames) []pickCand {
	if g.picks == nil || g.picksCode != code {
		g.picks, g.picksCode = make([]pickCand, 0, len(g.cities)), code
		for key, c := range g.cities {
			spell := c.spelling()
			if pl, ok := index.placeOf(place{code: code, city: spell.city, region: spell.region}); ok {
				g.picks = append(g.picks, pickCand{key, c, pl.lat, pl.lon, pl.pop})
			}
		}
	}
	return g.picks
}

func segASN(segs []asnSeg, x uint32) (uint32, bool) {
	i := sort.Search(len(segs), func(i int) bool { return segs[i].hi >= x })
	if i < len(segs) && segs[i].lo <= x {
		return segs[i].asn, true
	}
	return 0, false
}

// pingCityCounts is what reading the ping file (-ping-city) gave.
type pingCityCounts struct {
	times       int  // ping times of at most pingCityMaxMs used
	skipped     int  // rows the reader skipped
	clients     int  // /24s that gave at least one time
	ignored     int  // site columns that were not used
	skippedFile bool // fewer than pingMinColumn usable site columns: the file gave nothing
}

// addPingRows streams the ping file (-ping-city) and adds its times of at most pingCityMaxMs to
// the rows as extra disks; the file's sites are appended to the site table. The rows are sorted
// again, so the loop of applyRTTCity needs no change. A /24 on two lines only adds disks (and is
// counted twice in clients).
func addPingRows(path string, index geoNames, rows []rttRow, sites []rttSite, c *pingCityCounts) ([]rttRow, []rttSite, error) {
	p, err := openPing(path, index)
	if errors.Is(err, errFewPingSites) {
		c.skippedFile = true
		return rows, sites, nil
	}
	if err != nil {
		return nil, nil, err
	}
	defer p.Close()
	c.ignored = p.ignored
	base := uint32(len(sites))
	for _, s := range p.sites {
		sites = append(sites, rttSite{place: gnPlace{lat: s.lat, lon: s.lon}})
	}
	for {
		client, disks, ok, err := p.next()
		c.skipped = p.skipped
		if err != nil {
			return nil, nil, err
		}
		if !ok {
			break
		}
		n := 0
		for _, d := range disks {
			if d.rtt <= pingCityMaxMs {
				rows = append(rows, rttRow{client, base + uint32(d.site), float32(d.rtt)})
				n++
			}
		}
		c.times += n
		if n > 0 {
			c.clients++
		}
	}
	slices.SortFunc(rows, cmpRTTRow)
	return rows, sites, nil
}

// applyRTTCity runs the check on the tree with the M-Lab reply times of path ("" for none) and
// the ping times of pingPath ("" for none). segs are the ASN segments fillGuesses read (nil
// without -asn-main). It returns the counts and the stats of the two sources.
func applyRTTCity(tree *mmdbwriter.Tree, path, pingPath string, segs []asnSeg, index geoNames, moveKm, feedKm float64, debug bool, recordFor func(place, *geoLayerStats) int, records func(int) mmdbtype.Map) (rttCityCounts, []geoLayerStats, error) {
	var counts rttCityCounts
	stNet, stCountry := geoLayerStats{name: rttNetworkSource}, geoLayerStats{name: rttCountrySource}
	var rows []rttRow
	var sites []rttSite
	if path != "" {
		var err error
		rows, sites, counts.skipped, err = readRTT(path, index)
		counts.rows = len(rows)
		if err != nil {
			return counts, nil, fmt.Errorf("%s: %w", filepath.Base(path), err)
		}
	}
	if pingPath != "" {
		var err error
		if rows, sites, err = addPingRows(pingPath, index, rows, sites, &counts.ping); err != nil {
			return counts, nil, fmt.Errorf("%s: %w", filepath.Base(pingPath), err)
		}
	}
	if len(rows) == 0 {
		return counts, []geoLayerStats{stNet, stCountry}, nil
	}
	leaves, recs := snapshotCities(tree)
	ev := buildCityEvidence(leaves, recs, segs, index)
	type decision struct {
		city spelled // an empty city keeps the record
		net  bool
		code string // -rtt-city-move: the country of a moved part, else ""
	}
	for lo := 0; lo < len(rows); {
		hi := lo
		for hi < len(rows) && rows[hi].client == rows[lo].client {
			hi++
		}
		group := rows[lo:hi]
		lo = hi
		counts.clients++
		prefix := netip.PrefixFrom(netip.AddrFrom4([4]byte{byte(group[0].client >> 24), byte(group[0].client >> 16), byte(group[0].client >> 8), 0}), 24)
		disks := make([]disk, len(group))
		for i, r := range group {
			p := sites[r.site].place
			disks[i] = disk{p.lat, p.lon, float64(r.rtt)*rttCityKmPerMs + rttCityMarginKm}
		}
		asn, hasASN := segASN(segs, group[0].client)
		decided := map[cityRec]decision{}
		feedKeys := map[cityRec]bool{}
		fn := func(existing mmdbtype.DataType) (mmdbtype.DataType, error) {
			m, ok := existing.(mmdbtype.Map)
			if !ok {
				return existing, nil
			}
			code, _ := m["country_code"].(mmdbtype.String)
			city, _ := m["city_name"].(mmdbtype.String)
			src, _ := m["city_source"].(mmdbtype.String)
			region, _ := m["city_region"].(mmdbtype.String)
			lat, ok1 := m["latitude"].(mmdbtype.Float64)
			lon, ok2 := m["longitude"].(mmdbtype.Float64)
			if code == "" || city == "" || !ok1 || !ok2 ||
				math.IsNaN(float64(lat)) || math.IsNaN(float64(lon)) || insideAll(disks, float64(lat), float64(lon)) {
				return existing, nil
			}
			if string(src) == rttCityKeep {
				if feedKm <= 0 || diskExcessKm(disks, float64(lat), float64(lon)) <= feedKm {
					return existing, nil
				}
				counts.feedImpossible++
			}
			counts.impossible++
			key := cityRec{string(code), string(city), string(src), string(region)}
			d, done := decided[key]
			if !done {
				if hasASN {
					if g := ev.groups[groupKey{asn, key.code}]; g != nil {
						if c, ok := pickCity(g, key.code, index, disks, true); ok {
							d = decision{city: c, net: true}
						}
					}
				}
				if d.city.city == "" {
					var own *pickCand
					if g := ev.countries[key.code]; g != nil {
						if c := pickCityCand(g, key.code, index, disks, false); c != nil {
							own = c
							d = decision{city: c.c.spelling()}
						}
					}
					// a geofeed part (-rtt-city-feed) keeps the operator's country
					if moveKm > 0 && key.source != rttCityKeep && own != nil && minDiskKm(disks) <= moveKm {
						if a, ok := ev.pickAny(index, disks); ok && a.code != key.code && a.pop >= own.pop {
							d = decision{city: a.c.spelling(), code: a.code}
						}
					}
				}
				decided[key] = d
			}
			if d.city.city == "" {
				counts.kept++
				return existing, nil
			}
			st, source := &stCountry, rttCountrySource
			outCode := key.code
			if d.code != "" {
				outCode = d.code
				counts.moved++
			}
			if d.net {
				counts.byNet++
				st, source = &stNet, rttNetworkSource
			} else {
				counts.byCountry++
			}
			st.rows++
			st.prefixes++
			if string(src) == rttCityKeep {
				counts.feedReplaced++
				feedKeys[cityRec{string(code), strings.TrimSpace(string(city)), string(src), string(region)}] = true
			}
			record := records(recordFor(place{code: outCode, city: d.city.city, source: source, region: d.city.region}, st))
			if debug {
				withNet := mmdbtype.Map{"network": mmdbtype.String(prefix.String())}
				for k, v := range record {
					withNet[k] = v
				}
				record = withNet
			}
			return record, nil
		}
		if err := tree.InsertFunc(ipNet(prefix), inserter.Func(fn)); err != nil {
			return counts, nil, fmt.Errorf("insert %s (rtt-city): %w", prefix, err)
		}
		if len(feedKeys) > 0 {
			counts.feedPrefixes++
			lo24, hi24 := prefixBounds(prefix)
			for i := sort.Search(len(leaves), func(i int) bool { return leaves[i].hi >= lo24 }); i < len(leaves) && leaves[i].lo <= hi24; i++ {
				if feedKeys[recs[leaves[i].rec]] {
					counts.feedAddrs += uint64(min(leaves[i].hi, hi24)) - uint64(max(leaves[i].lo, lo24)) + 1
				}
			}
		}
	}
	return counts, []geoLayerStats{stNet, stCountry}, nil
}

func minDiskKm(disks []disk) float64 {
	m := math.Inf(1)
	for _, d := range disks {
		m = math.Min(m, d.km)
	}
	return m
}
