package rdns

import (
	"context"
	"fmt"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"openipdata.org/hatchet/ipdata"
)

// originTable answers "which ASN announces this address, and under which
// prefix" from the announced IPv4 prefixes of public.asn, in memory. When two ASNs
// announce the same prefix, the lower ASN wins.
type originTable struct {
	byLen [33]map[uint32]int64 // masked address -> ASN, per prefix length
}

func newOriginTable() *originTable { return &originTable{} }

func addrKey(a netip.Addr) uint32 {
	b := a.As4()
	return uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
}

// add records an announced IPv4 prefix. A prefix shorter than /8 is not a real
// announcement and is left out.
func (o *originTable) add(p netip.Prefix, asn int64) {
	if !p.Addr().Is4() || p.Bits() < 8 {
		return
	}
	p = p.Masked()
	if o.byLen[p.Bits()] == nil {
		o.byLen[p.Bits()] = map[uint32]int64{}
	}
	if _, ok := o.byLen[p.Bits()][addrKey(p.Addr())]; !ok {
		o.byLen[p.Bits()][addrKey(p.Addr())] = asn
	}
}

// lookup returns the longest announced prefix containing addr and its ASN.
func (o *originTable) lookup(addr netip.Addr) (netip.Prefix, int64, bool) {
	return o.longest(addr, 32)
}

// containing returns the longest announced prefix of at most p's length that
// contains all of p, and its ASN.
func (o *originTable) containing(p netip.Prefix) (netip.Prefix, int64, bool) {
	return o.longest(p.Addr(), p.Bits())
}

func (o *originTable) longest(addr netip.Addr, maxBits int) (netip.Prefix, int64, bool) {
	addr = addr.Unmap()
	if !addr.Is4() {
		return netip.Prefix{}, 0, false
	}
	for bits := maxBits; bits >= 8; bits-- {
		m := o.byLen[bits]
		if m == nil {
			continue
		}
		p, err := addr.Prefix(bits)
		if err != nil {
			continue
		}
		if asn, ok := m[addrKey(p.Addr())]; ok {
			return p, asn, true
		}
	}
	return netip.Prefix{}, 0, false
}

// originQuery and originFallbackQuery are the shared reads of ipdata (also used by
// learn-rdns-rules); the country column is not used here.
const (
	originQuery         = ipdata.AnnouncedQuery
	originFallbackQuery = ipdata.AnnouncedFallbackQuery
)

// addPrefixes adds the IPv4 prefixes among texts (as written in the json: spaces
// around them are ignored, unparsable ones are left out) to o and returns how many.
func (o *originTable) addPrefixes(asn int64, texts []string) int {
	n := 0
	for _, text := range texts {
		if p, err := netip.ParsePrefix(strings.TrimSpace(text)); err == nil && p.Addr().Is4() {
			o.add(p, asn)
			n++
		}
	}
	return n
}

// loadOrigin reads the announced IPv4 prefixes of public.asn (see ipdata.ReadAnnounced).
func loadOrigin(ctx context.Context, conn *pgx.Conn) (*originTable, int, error) {
	o := newOriginTable()
	prefixes := 0
	reset := func() { o, prefixes = newOriginTable(), 0 }
	err := ipdata.ReadAnnounced(ctx, conn, reset, func(asn int64, _ *string, texts []string) {
		prefixes += o.addPrefixes(asn, texts)
	})
	if err != nil {
		return nil, 0, err
	}
	if prefixes == 0 {
		return nil, 0, fmt.Errorf("public.asn has no announced IPv4 prefixes")
	}
	return o, prefixes, nil
}

// originVersionQuery is the key of the announced prefixes: the newest seen_at (build-asn-data sets
// it on every changed row and at least once a day on the others; rows are never deleted).
const originVersionQuery = `SELECT coalesce(max(seen_at)::text, '') FROM public.asn`

// originCache keeps the last loadOrigin result. The key is the newest seen_at plus the UTC day,
// so an ASN that leaves the 7-day window of ipdata.SeenAtFilter is noticed within a day. The
// table is only read after it is built (lookup, containing), so it is shared.
var originCache struct {
	sync.Mutex
	key      string
	table    *originTable
	prefixes int
}

// loadOriginCached is loadOrigin, skipped when the key is unchanged. When the key cannot be read
// the table is read as before and not stored. cached says the table came from memory.
func loadOriginCached(ctx context.Context, conn *pgx.Conn, now time.Time) (o *originTable, prefixes int, cached bool, err error) {
	key := ""
	var ver string
	if conn.QueryRow(ctx, originVersionQuery).Scan(&ver) == nil {
		key = ver + "|" + now.UTC().Format("2006-01-02")
	}
	if key != "" {
		originCache.Lock()
		if originCache.table != nil && originCache.key == key {
			o, prefixes = originCache.table, originCache.prefixes
		}
		originCache.Unlock()
		if o != nil {
			return o, prefixes, true, nil
		}
	}
	o, prefixes, err = loadOrigin(ctx, conn)
	if err != nil {
		return nil, 0, false, err
	}
	if key != "" {
		originCache.Lock()
		originCache.key, originCache.table, originCache.prefixes = key, o, prefixes
		originCache.Unlock()
	}
	return o, prefixes, false, nil
}

// originFor is what locate calls: loadOriginCached on the pipeline clock, with one log line when
// the cache is used.
func (p *Pipeline) originFor(ctx context.Context, conn *pgx.Conn) (*originTable, int, error) {
	o, prefixes, cached, err := loadOriginCached(ctx, conn, p.clock())
	if err == nil && cached {
		p.log("locate: announced prefixes from memory (%d IPv4 prefixes, source unchanged)", prefixes)
	}
	return o, prefixes, err
}
