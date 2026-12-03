package mlab

import "slices"

// The router layer 36-same-router (source "mlab-router"). The same traces that give 36-mlab show
// which routers sit in front of each client /24. When all the well-located client /24s behind a
// router share one city, the weakly located client /24s behind that router take that city.
//
// The rule is the one measured on RIPE Atlas; the constants below are part of it.
const (
	// routerMinClients is the fewest strong client /24s behind a router for it to serve a city.
	routerMinClients = 3
	// routerMaxClients is the most client /24s (strong and weak) behind a router that still serves
	// a city. It counts the client /24s seen in the export; 300 was measured on a 21-day and a 90-day window.
	routerMaxClients = 300

	// routerMinLayerRows: a router layer with fewer rows is not written (and the old file is removed).
	routerMinLayerRows = 1000

	routerSource = "mlab-router" // the "source" column of the layer rows
)

// routerEvidenceSources are the city_sources of our own MMDB that make a client /24 STRONG: the
// sources that place a network from its own data or a statement about it. Every other client /24
// (no record, no city, the guesses, 36-mlab, this layer itself) is weak. This list is separate
// from mmdbStrongSources, which decides the hops of the M round of 36-mlab.
var routerEvidenceSources = []string{
	"70-geofeeds", "60-whois", "40-hosting", "50-ix", "38-asn-geofeed", "68-cloud-regions",
	"37-whois-text", "37-whois-arin", "39-github-geofeeds", "65-rdns", "67-rdns-names", "35-speedtest-site",
}

// routerEvidence is what our MMDB says about the strong client /24s: the city id (cities, 1-based)
// of each one. The spelling of a city is the form most of its strong records use.
type routerEvidence struct {
	c      *cities
	strong map[uint32]uint32 // client /24 -> city id
}

func newRouterEvidence() *routerEvidence {
	return &routerEvidence{c: &cities{ids: map[place]uint32{}}, strong: map[uint32]uint32{}}
}

// add records a strong client /24. A second answer for the same /24 (an address that is both a
// hop and a client's .1 is in the lookup list twice) is ignored, so a spelling counts once.
func (e *routerEvidence) add(client uint32, p place) {
	if _, ok := e.strong[client]; !ok {
		e.strong[client] = e.c.id(p)
	}
}

// routerStats counts what routerLayer found (counts only).
type routerStats struct {
	Routers      int // routers with at least one strong client /24
	Cities       int // routers with a served city
	TooBig       int // routers that pass the rule except for the cap routerMaxClients
	Located      int // rows
	Ties         int // weak client /24s with no row: two cities with the same largest weight
	OtherCountry int // weak client /24s with no row: no country in our MMDB, or the winner is in another country
}

type hopStat struct {
	total  uint32 // client /24s behind the router
	strong uint32 // of them, strong
	city   uint32 // the city id of the first strong one
	mixed  bool   // two cities among the strong ones
}

// routerLayer is the pure rule. pairs must be sorted by client /24 (one row per client and hop).
// countries is the client /24's country in our MMDB. A hop inside the client's own /24 is no
// evidence and no vote.
func routerLayer(pairs []pair, ev *routerEvidence, countries map[uint32][2]byte) ([]layerRow, routerStats) {
	var st routerStats
	hops := map[uint32]*hopStat{}
	for _, pr := range pairs {
		client := pr.client()
		if pr.hop>>8 == client {
			continue
		}
		h := hops[pr.hop]
		if h == nil {
			h = &hopStat{}
			hops[pr.hop] = h
		}
		h.total++
		if id, ok := ev.strong[client]; ok {
			if h.strong == 0 {
				h.city = id
			} else if h.city != id {
				h.mixed = true
			}
			h.strong++
		}
	}
	served := make(map[uint32]uint32, len(hops)/4) // hop -> city id
	for hop, h := range hops {
		if h.strong > 0 {
			st.Routers++
		}
		if h.mixed || h.strong < routerMinClients {
			continue
		}
		if h.total > routerMaxClients {
			st.TooBig++
			continue
		}
		served[hop] = h.city
		st.Cities++
	}

	type tally struct {
		id uint32
		w  uint64
	}
	var tallies []tally
	var rows []layerRow
	for i := 0; i < len(pairs); {
		client := pairs[i].client()
		j := i
		for j < len(pairs) && pairs[j].client() == client {
			j++
		}
		group := pairs[i:j]
		i = j
		if _, ok := ev.strong[client]; ok {
			continue
		}
		tallies = tallies[:0]
		for _, pr := range group {
			if pr.hop>>8 == client {
				continue
			}
			id, ok := served[pr.hop]
			if !ok {
				continue
			}
			k := slices.IndexFunc(tallies, func(t tally) bool { return t.id == id })
			if k < 0 {
				tallies = append(tallies, tally{id: id})
				k = len(tallies) - 1
			}
			tallies[k].w += uint64(pr.traces)
		}
		if len(tallies) == 0 {
			continue
		}
		best, tied := 0, false
		for k := 1; k < len(tallies); k++ {
			switch {
			case tallies[k].w > tallies[best].w:
				best, tied = k, false
			case tallies[k].w == tallies[best].w:
				tied = true
			}
		}
		if tied {
			st.Ties++
			continue
		}
		win := tallies[best].id
		cb, ok := countries[client]
		if !ok || string(cb[:]) != ev.c.keys[win-1].Country {
			st.OtherCountry++
			continue
		}
		rows = append(rows, layerRow{Client: client, Country: ev.c.keys[win-1].Country, City: ev.c.spelling(win)})
		st.Located++
	}
	return rows, st
}
