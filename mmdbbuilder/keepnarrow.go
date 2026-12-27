package main

// The "keep narrow" rule between two layers: at an IPv4 address whose city the lower layer wrote,
// and which a narrow row with a city of the lower layer covers, a row of the higher layer writes
// nothing. Measured and described in docs/decisions/geo-placing.md.

import (
	"cmp"
	"errors"
	"fmt"
	"net/netip"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/maxmind/mmdbwriter/inserter"
	"github.com/maxmind/mmdbwriter/mmdbtype"
)

// keepNarrowPair names a lower and a higher layer file, and how narrow (prefix length, at least)
// a lower row must be.
type keepNarrowPair struct {
	lower, higher string
	bits          int
}

// keepNarrowPairs is the value of -keep-narrow, set by main (a package variable, like
// pocketPairs). Nil is off.
var keepNarrowPairs []keepNarrowPair

// parseKeepNarrow parses "lower:higher:bits[,lower:higher:bits...]". "" is off.
func parseKeepNarrow(s string) ([]keepNarrowPair, error) {
	if strings.TrimSpace(s) == "" {
		return nil, nil
	}
	bad := errors.New("-keep-narrow needs <lower>:<higher>:<bits> (layer file names, bits 1 to 32)")
	var pairs []keepNarrowPair
	for _, item := range strings.Split(s, ",") {
		f := strings.Split(item, ":")
		if len(f) != 3 {
			return nil, bad
		}
		lower, higher := strings.TrimSpace(f[0]), strings.TrimSpace(f[1])
		bits, err := strconv.Atoi(strings.TrimSpace(f[2]))
		if err != nil || bits < 1 || bits > 32 || lower == "" || higher == "" || lower == higher {
			return nil, bad
		}
		pairs = append(pairs, keepNarrowPair{lower, higher, bits})
	}
	return pairs, nil
}

// narrowSet is one active pair: where the lower layer's narrow city rows are, and what the higher
// layer's rows did there.
type narrowSet struct {
	pair   keepNarrowPair
	source mmdbtype.String // city_source of the lower layer
	ranges []addrRange     // sorted, neither overlapping nor adjacent
	held   bool            // the current higher row was kept out somewhere
	kept   int             // higher rows kept out at one address or more
	rows   int             // IPv4 rows of the higher layer
}

// activeKeepNarrow are the pairs whose two layers are both among the layer files; a pair with an
// absent layer is ignored. The lower layer must come first.
func activeKeepNarrow(layers []string) ([]*narrowSet, error) {
	at := map[string]int{}
	for i, path := range layers {
		at[filepath.Base(path)] = i
	}
	var out []*narrowSet
	for _, pr := range keepNarrowPairs {
		lo, okLo := at[pr.lower]
		hi, okHi := at[pr.higher]
		if !okLo || !okHi {
			continue
		}
		if lo > hi {
			return nil, fmt.Errorf("-keep-narrow %s:%s: the lower layer comes after the higher one", pr.lower, pr.higher)
		}
		out = append(out, &narrowSet{pair: pr, source: mmdbtype.String(layerSource(pr.lower))})
	}
	return out, nil
}

// collectNarrow remembers where the narrow city rows of a lower layer apply: entries are sorted
// and the last of a repeated prefix wins; hasCity says whether the entry's record has a city.
func collectNarrow(sets []*narrowSet, layer string, entries []geoEntry, hasCity func(geoEntry) bool) {
	for _, ns := range sets {
		if ns.pair.lower != layer {
			continue
		}
		var all []addrRange
		for i, e := range entries {
			if i+1 < len(entries) && entries[i+1].prefix == e.prefix {
				continue
			}
			if !e.prefix.Addr().Is4() || e.prefix.Bits() < ns.pair.bits || !hasCity(e) {
				continue
			}
			if e.parts == nil {
				lo, hi := prefixBounds(e.prefix)
				all = append(all, addrRange{lo, hi})
				continue
			}
			for _, part := range e.parts {
				lo, hi := prefixBounds(part)
				all = append(all, addrRange{lo, hi})
			}
		}
		ns.ranges = mergeSpans(all)
	}
}

// mergeSpans sorts the ranges and joins those that overlap or touch.
func mergeSpans(all []addrRange) []addrRange {
	slices.SortFunc(all, func(a, b addrRange) int { return cmp.Compare(a.lo, b.lo) })
	var out []addrRange
	for _, r := range all {
		if n := len(out); n > 0 && uint64(r.lo) <= uint64(out[n-1].hi)+1 {
			out[n-1].hi = max(out[n-1].hi, r.hi)
			continue
		}
		out = append(out, r)
	}
	return out
}

// split cuts an IPv4 prefix of a higher row at the edges of the lower layer's narrow rows and
// calls emit for each piece: with insert where no such row is, and with the guarded insert inside.
func (ns *narrowSet) split(p netip.Prefix, insert inserter.Func, emit func(netip.Prefix, inserter.Func) error) error {
	var err error
	pieces := func(insert inserter.Func) func(a, b uint32) {
		return func(a, b uint32) {
			for _, q := range rangePrefixes(a, b) {
				if err == nil {
					err = emit(q, insert)
				}
			}
		}
	}
	lo, hi := prefixBounds(p)
	splitRange(ns.ranges, lo, hi, pieces(ns.guard(insert)), pieces(insert))
	return err
}

// guard is insert, except that a record whose city the lower layer wrote stays as it is.
func (ns *narrowSet) guard(insert inserter.Func) inserter.Func {
	return func(existing mmdbtype.DataType) (mmdbtype.DataType, error) {
		m, ok := existing.(mmdbtype.Map)
		if src, _ := m["city_source"].(mmdbtype.String); !ok || src != ns.source {
			return insert(existing)
		}
		written, err := insert(existing)
		if err != nil {
			return nil, err
		}
		if written == nil || !written.Equal(existing) {
			ns.held = true // the row would have changed this record
		}
		return existing, nil
	}
}

// insertKeeping gives emit the pieces of an IPv4 prefix with each set's guard on its own ranges.
func insertKeeping(sets []*narrowSet, p netip.Prefix, insert inserter.Func, emit func(netip.Prefix, inserter.Func) error) error {
	if len(sets) == 0 {
		return emit(p, insert)
	}
	return sets[0].split(p, insert, func(q netip.Prefix, f inserter.Func) error {
		return insertKeeping(sets[1:], q, f, emit)
	})
}
