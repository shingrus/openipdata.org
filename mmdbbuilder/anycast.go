package main

// The anycast mark (mmdbbuilder geo -anycast): an IPv4 /24 that two measuring sites of the hosting
// ping file answered faster than one place can be near both is anycast: one address, many places.
// Light in fibre covers about anycastKmPerMs km of distance per ms of round-trip time, so for two
// sites i and j that both answered, in t_i and t_j ms, the /24 cannot be one place when
//
//	distance(i, j) - anycastKmPerMs * (t_i + t_j) >= anycastMarginKm.
//
// It reads the file of -ping-country (pingcountry.go: same header checks, same sites, same
// minimum of columns and of times per row) and runs LAST, after the guesses and the city check.
// A marked /24 that has a record gets the same record plus the key anycast = true; nothing else
// in it changes. It is information only: it never changes a country or a city. IPv4 only; // output without the flag is unchanged.

import (
	"errors"
	"fmt"
	"math"
	"net/netip"

	"github.com/maxmind/mmdbwriter"
	"github.com/maxmind/mmdbwriter/inserter"
	"github.com/maxmind/mmdbwriter/mmdbtype"
)

const (
	// Measured on 2026-12-05 on the real hosting ping file: 13,094 /24s break the limit with no
	// margin (12,955 of them by 3000 km or more, 15 by under 200 km). anycastKmPerMs is the km of
	// distance that light in fibre covers per ms of round-trip time; anycastMarginKm keeps out the
	// 61 borderline /24s (15 under 200 km, 46 between 200 and 1000 km).
	anycastKmPerMs  = 100.0
	anycastMarginKm = 1000.0
)

// anycastFile is the value of the -anycast flag, set by main (a package variable, like
// kosovoOn, because buildGeoNames has many callers). "" is off.
var anycastFile string

// anycastCounts is what the mark did.
type anycastCounts struct {
	rows        int // usable rows of the file
	anycast     int // /24s that break the limit
	marked      int // of them, /24s with a record that got the key
	noRecord    int // of them, /24s with no record in the tree
	ignored     int // site columns that were not used
	skippedFile bool
}

func (c anycastCounts) String() string {
	return fmt.Sprintf("anycast: %d rows, %d /24s anycast, %d /24s marked, %d without a record", c.rows, c.anycast, c.marked, c.noRecord)
}

// siteDistances is the great-circle distance in km between every two sites.
func siteDistances(sites []pingSite) [][]float64 {
	d := make([][]float64, len(sites))
	for i := range sites {
		d[i] = make([]float64, len(sites))
	}
	for i := range sites {
		for j := i + 1; j < len(sites); j++ {
			a, b := sites[i], sites[j]
			dot := math.Max(-1, math.Min(1, a.x*b.x+a.y*b.y+a.z*b.z))
			d[i][j] = math.Acos(dot) * pingEarthKm
			d[j][i] = d[i][j]
		}
	}
	return d
}

// isAnycast says whether some pair of the answering sites breaks the limit.
func isAnycast(disks []pingDisk, dist [][]float64) bool {
	for a := range disks {
		for b := a + 1; b < len(disks); b++ {
			if dist[disks[a].site][disks[b].site]-anycastKmPerMs*(disks[a].rtt+disks[b].rtt) >= anycastMarginKm {
				return true
			}
		}
	}
	return false
}

// applyAnycast streams the ping file and marks the anycast /24s in the tree.
func applyAnycast(tree *mmdbwriter.Tree, path string, index geoNames) (anycastCounts, error) {
	var counts anycastCounts
	p, err := openPing(path, index)
	if errors.Is(err, errFewPingSites) {
		counts.skippedFile = true
		return counts, nil
	}
	if err != nil {
		return counts, err
	}
	defer p.Close()
	counts.ignored = p.ignored
	dist := siteDistances(p.sites)
	for {
		client, disks, ok, err := p.next()
		if err != nil {
			return counts, err
		}
		if !ok {
			return counts, nil
		}
		counts.rows++
		if !isAnycast(disks, dist) {
			continue
		}
		counts.anycast++
		prefix := netip.PrefixFrom(netip.AddrFrom4([4]byte{byte(client >> 24), byte(client >> 16), byte(client >> 8), 0}), 24)
		found := false
		fn := func(existing mmdbtype.DataType) (mmdbtype.DataType, error) {
			m, ok := existing.(mmdbtype.Map)
			if !ok {
				return existing, nil
			}
			found = true
			marked := make(mmdbtype.Map, len(m)+1)
			for k, v := range m {
				marked[k] = v
			}
			marked["anycast"] = mmdbtype.Bool(true)
			return marked, nil
		}
		if err := tree.InsertFunc(ipNet(prefix), inserter.Func(fn)); err != nil {
			return counts, fmt.Errorf("insert %s (anycast): %w", prefix, err)
		}
		if found {
			counts.marked++
		} else {
			counts.noRecord++
		}
	}
}
