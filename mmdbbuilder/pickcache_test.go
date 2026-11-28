package main

import (
	"path/filepath"
	"strings"
	"testing"
)

// pickCityPlain is pickCity without the per-group cache: every city of the group is placed
// again on every call.
func pickCityPlain(g *asnGroup, code string, index geoNames, disks []disk, byCount bool) (spelled, bool) {
	var best *cityCount
	var bestPop int64
	var bestSpell spelled
	var bestKey string
	for key, c := range g.cities {
		spell := c.spelling()
		pl, ok := index.placeOf(place{code: code, city: spell.city, region: spell.region})
		if !ok || !insideAll(disks, pl.lat, pl.lon) {
			continue
		}
		var better bool
		switch {
		case best == nil:
			better = true
		case byCount:
			better = c.n > best.n || c.n == best.n && (c.name < best.name || c.name == best.name && key < bestKey)
		default:
			better = pl.pop > bestPop || pl.pop == bestPop && (c.name < best.name || c.name == best.name && key < bestKey)
		}
		if better {
			best, bestPop, bestSpell, bestKey = c, pl.pop, spell, key
		}
	}
	return bestSpell, best != nil
}

// The cached pickCity gives what the plain rule gives, for several disk sets and both orders,
// and the cache follows a change of the group.
func TestPickCityCacheMatchesPlain(t *testing.T) {
	dir := t.TempDir()
	path := writeFile(t, filepath.Join(dir, "cities1000.txt"),
		gnLine("1", "Springfield", "40.00000", "-90.00000", "US", "IL", "100000", "America/Chicago")+
			gnLine("2", "Springfield", "40.10000", "-90.10000", "US", "MO", "90000", "America/Chicago")+
			gnLine("3", "Portland", "43.66150", "-70.25530", "US", "ME", "60000", "America/New_York")+
			gnLine("4", "Portland", "45.52340", "-122.67620", "US", "OR", "600000", "America/Los_Angeles")+
			gnLine("5", "Boston", "42.35840", "-71.05980", "US", "MA", "650000", "America/New_York"))
	index, _, err := loadGeoNamesOpts(path, false, true)
	if err != nil {
		t.Fatal(err)
	}
	g := &asnGroup{cities: map[string]*cityCount{}}
	add := func(city, region string, n uint64) {
		key := "unplaced|" + city
		if pl, ok := index.placeOf(place{code: "US", city: city, region: region}); ok {
			key = placeKey(pl)
		}
		g.add(key, strings.ToLower(city), spelled{city, region}, n)
	}
	add("Springfield", "IL", 10)
	add("Springfield", "MO", 10)
	add("Portland", "ME", 5)
	add("Portland", "OR", 5)
	add("Nowhere", "", 50) // the index does not place it
	check := func(step string) {
		for _, disks := range [][]disk{
			nil,
			{{40.05, -90.05, 100}},
			{{43.66, -70.25, 50}},
			{{43.66, -70.25, 5000}},
			{{40, -90, 1}, {45.5, -122.6, 1}},
			{{20, 20, 10}},
		} {
			for _, byCount := range []bool{true, false} {
				got, ok := pickCity(g, "US", index, disks, byCount)
				want, wok := pickCityPlain(g, "US", index, disks, byCount)
				if got != want || ok != wok {
					t.Fatalf("%s, disks %v, byCount %v: got %v %v, want %v %v", step, disks, byCount, got, ok, want, wok)
				}
			}
		}
	}
	check("first")
	check("cached")
	add("Boston", "", 1000) // a change of the group drops the cache
	check("after add")
	if got, _ := pickCity(g, "US", index, []disk{{42.36, -71.06, 10}}, true); got.city != "Boston" {
		t.Fatalf("a city added after the first call is not seen: %v", got)
	}
	// another country code never reuses the places of the first
	if _, ok := pickCity(g, "CA", index, nil, true); ok {
		t.Fatal("country CA has no place of these names")
	}
}
