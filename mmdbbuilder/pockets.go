package main

// A "pocket" is an IPv4 /24 row of a lower layer that has a city. When a higher layer writes a
// broader row over it, the row is written around the pocket, so the /24 keeps what the layers
// before the higher one left there (usually the lower layer's city).
// Measured and described in docs/decisions/geo-placing.md.

import (
	"errors"
	"fmt"
	"net/netip"
	"path/filepath"
	"sort"
	"strings"
)

// pocketPair names a lower and a higher layer file.
type pocketPair struct{ lower, higher string }

// pocketPairs is the value of -pockets, set by main (a package variable, like kosovoOn, because
// buildGeoNames has many callers). Nil is off.
var pocketPairs []pocketPair

// parsePockets parses "lower:higher[,lower:higher...]". "" is off.
func parsePockets(s string) ([]pocketPair, error) {
	if strings.TrimSpace(s) == "" {
		return nil, nil
	}
	var pairs []pocketPair
	for _, item := range strings.Split(s, ",") {
		lower, higher, ok := strings.Cut(item, ":")
		lower, higher = strings.TrimSpace(lower), strings.TrimSpace(higher)
		if !ok || lower == "" || higher == "" || lower == higher || strings.Contains(higher, ":") {
			return nil, errors.New("-pockets needs <lower>:<higher> layer file names")
		}
		pairs = append(pairs, pocketPair{lower, higher})
	}
	return pairs, nil
}

// activePockets are the pairs whose two layers are both among the layer files; a pair with
// an absent layer is ignored. The lower layer must come first.
func activePockets(layers []string) ([]pocketPair, error) {
	at := map[string]int{}
	for i, path := range layers {
		at[filepath.Base(path)] = i
	}
	var out []pocketPair
	for _, pr := range pocketPairs {
		lo, okLo := at[pr.lower]
		hi, okHi := at[pr.higher]
		if !okLo || !okHi {
			continue
		}
		if lo > hi {
			return nil, fmt.Errorf("-pockets %s:%s: the lower layer comes after the higher one", pr.lower, pr.higher)
		}
		out = append(out, pr)
	}
	return out, nil
}

// v4Num is an IPv4 address as a number.
func v4Num(a netip.Addr) uint32 {
	b := a.As4()
	return uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
}

func numV4(n uint32) netip.Addr {
	return netip.AddrFrom4([4]byte{byte(n >> 24), byte(n >> 16), byte(n >> 8), byte(n)})
}

// pocketsInside returns the indexes [from, to) of the sorted /24 network addresses that lie
// inside p (an IPv4 prefix of at most 24 bits).
func pocketsInside(pockets []uint32, p netip.Prefix) (int, int) {
	start := v4Num(p.Addr())
	end := start | (^uint32(0) >> uint(p.Bits())) // last address
	from := sort.Search(len(pockets), func(i int) bool { return pockets[i] >= start })
	to := sort.Search(len(pockets), func(i int) bool { return pockets[i] > end })
	return from, to
}

// subtractPockets returns the fewest prefixes that cover p except the /24s in inside (sorted,
// all inside p).
func subtractPockets(p netip.Prefix, inside []uint32) []netip.Prefix {
	if len(inside) == 0 {
		return []netip.Prefix{p}
	}
	if p.Bits() >= 24 {
		return nil // p is the pocket itself
	}
	base := v4Num(p.Addr())
	mid := base | (uint32(1) << uint(31-p.Bits())) // first address of the upper half
	cut := sort.Search(len(inside), func(i int) bool { return inside[i] >= mid })
	lo := netip.PrefixFrom(numV4(base), p.Bits()+1)
	hi := netip.PrefixFrom(numV4(mid), p.Bits()+1)
	return append(subtractPockets(lo, inside[:cut]), subtractPockets(hi, inside[cut:])...)
}

// pocketSet is the pockets of one pair and what the higher layer did to them.
type pocketSet struct {
	pair  pocketPair
	nets  []uint32 // sorted /24 network addresses
	used  []bool   // per pocket: cut out of at least one row
	rows  int      // higher-layer rows that were split
	usedN int      // pockets cut out of at least one row
}

// collectPockets adds the pockets of a lower layer: entries are sorted and the last of a repeated
// prefix wins; hasCity says whether the entry's record has a city.
func collectPockets(sets []*pocketSet, layer string, entries []geoEntry, hasCity func(geoEntry) bool) {
	for _, ps := range sets {
		if ps.pair.lower != layer {
			continue
		}
		for i, e := range entries {
			if i+1 < len(entries) && entries[i+1].prefix == e.prefix {
				continue
			}
			if e.prefix.Addr().Is4() && e.prefix.Bits() == 24 && hasCity(e) {
				ps.nets = append(ps.nets, v4Num(e.prefix.Addr()))
			}
		}
		sort.Slice(ps.nets, func(i, j int) bool { return ps.nets[i] < ps.nets[j] })
		ps.used = make([]bool, len(ps.nets))
	}
}

// splitAround returns the parts of a higher-layer row written around the pockets of ps, and
// whether any pocket was cut out. Only IPv4 rows broader than a /24 are touched.
func (ps *pocketSet) splitAround(parts []netip.Prefix) ([]netip.Prefix, bool) {
	if len(ps.nets) == 0 {
		return parts, false
	}
	var out []netip.Prefix
	split := false
	for _, part := range parts {
		if !part.Addr().Is4() || part.Bits() >= 24 {
			out = append(out, part)
			continue
		}
		from, to := pocketsInside(ps.nets, part)
		if from == to {
			out = append(out, part)
			continue
		}
		split = true
		for i := from; i < to; i++ {
			if !ps.used[i] {
				ps.used[i] = true
				ps.usedN++
			}
		}
		out = append(out, subtractPockets(part, ps.nets[from:to])...)
	}
	return out, split
}
