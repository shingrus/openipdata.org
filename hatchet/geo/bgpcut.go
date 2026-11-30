package geo

import (
	"bufio"
	"context"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Two cuts on the 25-bgp layer (measured 2026-11-29 with the real builder: both together
// +11 right and -3 lost RIPE Atlas probes; the layer's rows were right 10-19% for cities
// under 100,000 people and 0 of 31 for ASNs with 16M+ addresses). A row is not written when
//   - its city has fewer than bgpMinCityPop people in GeoNames (a city GeoNames does not
//     know counts as 0), or
//   - its ASN (the one of the longest announced prefix containing the row's first address;
//     a prefix of several ASNs gives none, and the row is kept) announces bgpMaxASNAddrs
//     or more IPv4 addresses (summed over its prefixes, overlaps counted twice).
//
// The addresses then get a guess instead.
const (
	bgpMinCityPop  = 100000
	bgpMaxASNAddrs = 1 << 24
)

// Why a 25-bgp row was cut.
const (
	bgpKept = iota
	bgpCutSmallCity
	bgpCutBigASN
)

// bgpCut decides which rows of the layer are cut. Either input may be nil: then only the
// other cut applies. A nil *bgpCut cuts nothing. decide is pure and needs no files.
type bgpCut struct {
	pop   map[string]popEntry // GeoNames "CC|name" -> population; nil: no city cut
	index *announcedIndex     // announced prefixes; nil: no ASN cut
	size  map[int64]uint64    // IPv4 addresses announced per ASN
}

// popEntry is the population of a GeoNames name; a primary name (name or asciiname) beats an
// alternate name, and among primary names, and among alternate names, the larger population wins.
type popEntry struct {
	pop     int
	primary bool
}

func popKey(country, name string) string {
	return country + "|" + strings.ToLower(strings.TrimSpace(name))
}

// readPopulations reads GeoNames cities1000.txt into a map of country|name -> population.
func readPopulations(path string) (map[string]popEntry, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	m := map[string]popEntry{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for sc.Scan() {
		fields := strings.Split(sc.Text(), "\t")
		if len(fields) < geonamesMinCols {
			continue
		}
		cc := fields[8]
		pop, _ := strconv.Atoi(fields[14])
		for _, n := range fields[1:3] {
			k := popKey(cc, n)
			if e, ok := m[k]; !ok || !e.primary || pop > e.pop {
				m[k] = popEntry{pop, true}
			}
		}
		for _, n := range strings.Split(fields[3], ",") {
			if strings.TrimSpace(n) == "" {
				continue
			}
			k := popKey(cc, n)
			if e, ok := m[k]; !ok || (!e.primary && pop > e.pop) {
				m[k] = popEntry{pop, false}
			}
		}
	}
	return m, sc.Err()
}

// newBGPCut builds the decision from the two inputs; a nil pop or nil announced turns that cut off.
func newBGPCut(pop map[string]popEntry, announced []asnPrefix) *bgpCut {
	c := &bgpCut{pop: pop}
	if announced != nil {
		c.index = newAnnouncedIndex(announced)
		c.size = map[int64]uint64{}
		for _, a := range announced {
			if a.Prefix.Addr().Is4() {
				c.size[a.ASN] += 1 << (32 - a.Prefix.Bits())
			}
		}
	}
	return c
}

// decide says why a row (first address, country, city) is cut, or bgpKept. A small city comes first.
func (c *bgpCut) decide(first uint32, country, city string) int {
	if c == nil {
		return bgpKept
	}
	if c.pop != nil && c.pop[popKey(country, city)].pop < bgpMinCityPop {
		return bgpCutSmallCity
	}
	if c.index != nil {
		a := netip.AddrFrom4([4]byte{byte(first >> 24), byte(first >> 16), byte(first >> 8), byte(first)})
		if e, ok := c.index.lookup(netip.PrefixFrom(a, 32)); ok && !e.ambiguous && c.size[e.asn] >= bgpMaxASNAddrs {
			return bgpCutBigASN
		}
	}
	return bgpKept
}

// loadBGPCut reads the inputs of the cut and says what is applied: "on",
// "partial: no GeoNames", "partial: no ASN prefixes" or "off: no GeoNames or ASN prefixes".
// The ASN prefixes are the file Download saved for this run (asnPrefixesFile). GeoNames is the
// build's own copy in the eval dir: with a client it is fetched with the usual 7-day gate (the
// build-mmdb step then finds it fresh), without one (the holdout build) only the saved copy is
// read. logPrefix starts the log lines ("download" or "holdout"). Never an error: a missing input only turns its cut off.
func (p *Pipeline) loadBGPCut(ctx context.Context, client *http.Client, now time.Time, logPrefix string) (*bgpCut, string) {
	var pop map[string]popEntry
	dir := p.evalDir()
	path := filepath.Join(dir, geonamesEntry)
	if client != nil {
		path = ""
		if err := os.MkdirAll(dir, 0o750); err == nil {
			fetchCtx, cancel := context.WithTimeout(ctx, geoNamesWait)
			var status string
			path, status = p.fetchGeoNames(fetchCtx, client, dir, now)
			cancel()
			if path == "" {
				p.log("%s: WARNING no GeoNames for the %s layer cut: %s", logPrefix, BGPLayer, status)
			}
		}
	} else if !looksLikeGeoNames(path) {
		path = ""
	}
	if path != "" {
		if m, err := readPopulations(path); err == nil && len(m) > 0 {
			pop = m
		} else {
			p.log("%s: WARNING GeoNames is unreadable; no city cut for the %s layer", logPrefix, BGPLayer)
		}
	}
	var announced []asnPrefix
	if rows, err := readAnnouncedFile(filepath.Join(p.dir(), asnPrefixesFile)); err == nil && len(rows) > 0 {
		announced = rows
	}
	switch {
	case pop != nil && announced != nil:
		return newBGPCut(pop, announced), "on"
	case announced != nil:
		return newBGPCut(nil, announced), "partial: no GeoNames"
	case pop != nil:
		return newBGPCut(pop, nil), "partial: no ASN prefixes"
	}
	return nil, "off: no GeoNames or ASN prefixes"
}
