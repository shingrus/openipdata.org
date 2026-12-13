package main

// The IP range pages: /<slug>-ip-ranges (one country), /<slug>-ipv4.txt and
// /<slug>-ipv6.txt (the CIDR lists) and /ip-ranges-by-country. The ranges come
// from the ip2geo MMDB: every record with a country, merged into the fewest
// CIDR blocks. They are where the addresses are LOCATED, not where a registry
// handed the block out. The index is built in the background after each load
// of the MMDB and replaced when ready; until then the routes answer 503. The
// text files are written per request from the in-memory ranges. Nothing here
// shows visitor data or logs an address.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"html/template"
	"log"
	"math"
	"math/bits"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/oschwald/maxminddb-golang/v2"
)

const (
	ranges4Suffix = "-ipv4.txt"
	ranges6Suffix = "-ipv6.txt"
	rangesSuffix  = "-ip-ranges"
	rangesIndex   = "/ip-ranges-by-country"
	rangesMap     = "/sitemap-ip-ranges.xml"
	maxBigRanges  = 100 // largest ranges in the table of a country page
	thinAddrs     = 256 // a country with fewer IPv4 addresses and no IPv6 has a noindex page
)

// rc4 and rc6 are one CIDR block of the merged list.
type rc4 struct {
	addr uint32
	bits uint8
}

type rc6 struct {
	hi, lo uint64
	bits   uint8
}

// rangeCountry is the merged ranges of one country, sorted by address.
type rangeCountry struct {
	cc, name, slug string
	v4             []rc4
	v6             []rc6
	addrs4         uint64  // IPv4 addresses
	size6          float64 // IPv6 addresses (a float: 2^128 does not fit)
}

// country is the ranges of a country code, nil with no index or no such country.
func (idx *rangeIndex) country(cc string) *rangeCountry {
	if idx == nil {
		return nil
	}
	return idx.byCC[cc]
}

func (c *rangeCountry) thin() bool { return c.addrs4 < thinAddrs && len(c.v6) == 0 }

// rangeIndex is the ranges of every country of one load of the ip2geo MMDB. It
// is never changed after it is stored.
type rangeIndex struct {
	built  time.Time
	list   []*rangeCountry // biggest IPv4 first, ties by code
	byCC   map[string]*rangeCountry
	bySlug map[string]*rangeCountry
	total4 uint64
}

// u128 is an IPv6 address as a number.
type u128 struct{ hi, lo uint64 }

func (a u128) cmp(b u128) int {
	switch {
	case a.hi != b.hi:
		if a.hi < b.hi {
			return -1
		}
		return 1
	case a.lo != b.lo:
		if a.lo < b.lo {
			return -1
		}
		return 1
	}
	return 0
}

// inc is a+1; carry is true when a was the largest value.
func (a u128) inc() (r u128, carry bool) {
	lo, c := bits.Add64(a.lo, 1, 0)
	hi, c2 := bits.Add64(a.hi, 0, c)
	return u128{hi, lo}, c2 != 0
}

func (a u128) sub(b u128) u128 {
	lo, bw := bits.Sub64(a.lo, b.lo, 0)
	hi, _ := bits.Sub64(a.hi, b.hi, bw)
	return u128{hi, lo}
}

func (a u128) trailing() int {
	if a.lo != 0 {
		return bits.TrailingZeros64(a.lo)
	}
	if a.hi != 0 {
		return 64 + bits.TrailingZeros64(a.hi)
	}
	return 128
}

func (a u128) bitLen() int {
	if a.hi != 0 {
		return 64 + bits.Len64(a.hi)
	}
	return bits.Len64(a.lo)
}

// addPow2 is a + 2^k (k below 128); carry is true when it wrapped.
func (a u128) addPow2(k int) (r u128, carry bool) {
	var b u128
	if k >= 64 {
		b.hi = 1 << (k - 64)
	} else {
		b.lo = 1 << k
	}
	lo, c := bits.Add64(a.lo, b.lo, 0)
	hi, c2 := bits.Add64(a.hi, b.hi, c)
	return u128{hi, lo}, c2 != 0
}

// iv4 and iv6 are inclusive address intervals.
type iv4 struct{ lo, hi uint32 }

type iv6 struct{ lo, hi u128 }

// merge4 sorts the intervals and combines overlapping and adjacent ones.
func merge4(in []iv4) []iv4 {
	slices.SortFunc(in, func(a, b iv4) int {
		switch {
		case a.lo < b.lo:
			return -1
		case a.lo > b.lo:
			return 1
		}
		return 0
	})
	out := in[:0]
	for _, v := range in {
		if n := len(out); n > 0 && uint64(v.lo) <= uint64(out[n-1].hi)+1 {
			if v.hi > out[n-1].hi {
				out[n-1].hi = v.hi
			}
			continue
		}
		out = append(out, v)
	}
	return out
}

func merge6(in []iv6) []iv6 {
	slices.SortFunc(in, func(a, b iv6) int { return a.lo.cmp(b.lo) })
	out := in[:0]
	for _, v := range in {
		if n := len(out); n > 0 {
			last := &out[n-1]
			next, carry := last.hi.inc()
			if carry || v.lo.cmp(next) <= 0 { // overlapping or adjacent
				if v.hi.cmp(last.hi) > 0 {
					last.hi = v.hi
				}
				continue
			}
		}
		out = append(out, v)
	}
	return out
}

// cidrs4 writes the interval as the fewest CIDR blocks, in address order.
func cidrs4(lo, hi uint32, out []rc4) []rc4 {
	start, end := uint64(lo), uint64(hi)
	for start <= end {
		k := 32
		if start != 0 {
			k = bits.TrailingZeros64(start)
		}
		if l := bits.Len64(end-start+1) - 1; l < k {
			k = l
		}
		out = append(out, rc4{uint32(start), uint8(32 - k)})
		start += 1 << k
	}
	return out
}

func cidrs6(lo, hi u128, out []rc6) []rc6 {
	start := lo
	for {
		k := start.trailing() // 128 for ::
		d := hi.sub(start)    // addresses left, minus one
		kl := 128
		if next, carry := d.inc(); !carry {
			kl = next.bitLen() - 1
		}
		if kl < k {
			k = kl
		}
		out = append(out, rc6{start.hi, start.lo, uint8(128 - k)})
		if k >= 128 {
			return out
		}
		next, carry := start.addPow2(k)
		if carry || next.cmp(hi) > 0 {
			return out
		}
		start = next
	}
}

// rangeRec is the part of a record the ranges need, in either layout.
type rangeRec struct {
	CountryCode string `maxminddb:"country_code"`
	CountryName string `maxminddb:"country_name"`
	Country     struct {
		ISO   string `maxminddb:"iso_code"`
		Names struct {
			EN string `maxminddb:"en"`
		} `maxminddb:"names"`
	} `maxminddb:"country"`
}

// rangeAcc collects the intervals of one country during the walk.
type rangeAcc struct {
	name string
	v4   []iv4
	v6   []iv6
}

// buildRanges walks the open ip2geo MMDB and stores a new index. The walk holds
// the read lock of the file, so the reader is not closed under it. With no file
// open it changes nothing. It reports whether an index was stored.
func (s *server) buildRanges() bool {
	f := s.geo
	f.mu.RLock()
	path, built, open := f.path, f.st.Built, f.r != nil
	f.mu.RUnlock()
	if !open {
		return false
	}
	// The walk uses its own handle: holding the read lock for seconds would
	// stall every lookup behind a reload that waits for the write lock.
	start := time.Now()
	r, err := maxminddb.Open(path)
	if err != nil {
		log.Printf("ip ranges: open %s: %v (keeping what is loaded)", path, err)
		return false
	}
	defer r.Close()
	if r.Metadata.BuildEpoch != uint(max(built.Unix(), 0)) {
		log.Printf("ip ranges: %s changed during the build; waiting for its reload", path)
		return false // another file is being loaded: its reload starts another build
	}
	acc := map[string]*rangeAcc{}
	for res := range r.Networks() {
		if res.Err() != nil || !res.Found() {
			continue
		}
		var g rangeRec
		if res.Decode(&g) != nil {
			continue
		}
		cc, name := g.CountryCode, g.CountryName
		if g.Country.ISO != "" {
			cc = g.Country.ISO
		}
		if g.Country.Names.EN != "" {
			name = g.Country.Names.EN
		}
		if !validCC(cc) {
			continue
		}
		p := res.Prefix()
		a := p.Addr()
		bitsN := p.Bits()
		if a.Is4In6() {
			a, bitsN = a.Unmap(), bitsN-96
			if bitsN < 0 {
				continue
			}
		}
		c := acc[cc]
		if c == nil {
			c = &rangeAcc{}
			acc[cc] = c
		}
		if c.name == "" {
			c.name = name
		}
		if a.Is4() {
			lo := addr4(a)
			hi := lo | uint32(uint64(1)<<(32-bitsN)-1)
			if n := len(c.v4); n > 0 && uint64(lo) == uint64(c.v4[n-1].hi)+1 {
				c.v4[n-1].hi = hi // the walk is in address order: extend the last interval
			} else {
				c.v4 = append(c.v4, iv4{lo, hi})
			}
		} else {
			hi0, lo0 := split6(a)
			lo := u128{hi0, lo0}
			hi := lo
			if bitsN < 128 {
				k := 128 - bitsN
				if k >= 64 {
					hi.hi |= uint64(1)<<(k-64) - 1
					hi.lo = math.MaxUint64
					if k == 128 {
						hi.hi = math.MaxUint64
					}
				} else {
					hi.lo |= uint64(1)<<k - 1
				}
			}
			if n := len(c.v6); n > 0 {
				if next, carry := c.v6[n-1].hi.inc(); !carry && next == lo {
					c.v6[n-1].hi = hi
					continue
				}
			}
			c.v6 = append(c.v6, iv6{lo, hi})
		}
	}
	idx := newRangeIndex(acc, built)
	s.ranges.Store(idx)
	n4 := 0
	for _, c := range idx.list {
		n4 += len(c.v4)
	}
	log.Printf("ip ranges: %d countries, %d IPv4 ranges in %s", len(idx.list), n4, time.Since(start).Round(time.Millisecond))
	return true
}

// newRangeIndex merges the intervals of every country into CIDR lists and
// gives the countries their slugs.
func newRangeIndex(acc map[string]*rangeAcc, built time.Time) *rangeIndex {
	idx := &rangeIndex{built: built, byCC: map[string]*rangeCountry{}, bySlug: map[string]*rangeCountry{}}
	for cc, a := range acc {
		c := &rangeCountry{cc: cc, name: firstNonEmpty(a.name, cc)}
		for _, v := range merge4(a.v4) {
			c.v4 = cidrs4(v.lo, v.hi, c.v4)
		}
		for _, v := range merge6(a.v6) {
			c.v6 = cidrs6(v.lo, v.hi, c.v6)
		}
		c.v4, c.v6 = slices.Clip(c.v4), slices.Clip(c.v6)
		for _, b := range c.v4 {
			c.addrs4 += 1 << (32 - b.bits)
		}
		for _, b := range c.v6 {
			c.size6 += math.Ldexp(1, 128-int(b.bits))
		}
		idx.total4 += c.addrs4
		idx.list = append(idx.list, c)
		idx.byCC[cc] = c
	}
	slices.SortFunc(idx.list, func(a, b *rangeCountry) int {
		switch {
		case a.addrs4 != b.addrs4:
			if a.addrs4 > b.addrs4 {
				return -1
			}
			return 1
		}
		return strings.Compare(a.cc, b.cc)
	})
	for _, c := range idx.list { // the biggest country gets the plain slug, as in indexCountries
		cc := strings.ToLower(c.cc)
		base := countrySlug(c.name)
		if base == "" {
			base = cc
		}
		for _, slug := range []string{base, base + "-" + cc} {
			if _, taken := idx.bySlug[slug]; !taken {
				c.slug, idx.bySlug[slug] = slug, c
				break
			}
		}
	}
	return idx
}

// startRanges builds the index in the background; a call while a build runs
// asks for one more build when that one is done (the file changed under it).
func (s *server) startRanges() {
	s.rangeMu.Lock()
	if s.rangeRun {
		s.rangeAgain = true
		s.rangeMu.Unlock()
		return
	}
	s.rangeRun = true
	s.rangeMu.Unlock()
	go func() {
		for {
			s.buildRanges()
			s.rangeMu.Lock()
			if !s.rangeAgain {
				s.rangeRun = false
				s.rangeMu.Unlock()
				return
			}
			s.rangeAgain = false
			s.rangeMu.Unlock()
		}
	}()
}

// ---- text

func (c *rangeCountry) text(fam int) []byte {
	var b bytes.Buffer
	if fam == 4 {
		b.Grow(len(c.v4) * 19)
		for _, r := range c.v4 {
			b.WriteString(netip.AddrFrom4([4]byte{byte(r.addr >> 24), byte(r.addr >> 16), byte(r.addr >> 8), byte(r.addr)}).String())
			b.WriteByte('/')
			b.WriteString(strconv.Itoa(int(r.bits)))
			b.WriteByte('\n')
		}
		return b.Bytes()
	}
	for _, r := range c.v6 {
		b.WriteString(join6(r.hi, r.lo).String())
		b.WriteByte('/')
		b.WriteString(strconv.Itoa(int(r.bits)))
		b.WriteByte('\n')
	}
	return b.Bytes()
}

func (r rc4) prefix() netip.Prefix {
	return netip.PrefixFrom(netip.AddrFrom4([4]byte{byte(r.addr >> 24), byte(r.addr >> 16), byte(r.addr >> 8), byte(r.addr)}), int(r.bits))
}

// ---- routes

// rangesPath reports whether a path is /<slug><suffix> (any case, ASCII only)
// and returns the slug part, lower-cased.
func rangesPath(p, suffix string) (string, bool) {
	if len(p) < len("/x"+suffix) || p[0] != '/' || !strings.EqualFold(p[len(p)-len(suffix):], suffix) {
		return "", false
	}
	mid := p[1 : len(p)-len(suffix)]
	for i := 0; i < len(mid); i++ {
		c := mid[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
			return "", false
		}
	}
	return strings.ToLower(mid), true
}

func (s *server) rangesNotLoaded(w http.ResponseWriter, r *http.Request, txt bool) {
	if txt {
		h := w.Header()
		h.Set("Cache-Control", "no-store")
		h.Set("Retry-After", "60")
		plain(w, http.StatusServiceUnavailable, "IP ranges are not loaded\n")
		return
	}
	s.asnNotice(w, r, http.StatusServiceUnavailable, "Unavailable", "IP ranges are not loaded", "no-store")
}

// serveRanges answers the range routes and reports whether the path was one.
// The canonical path is lower case with the slug of the country name; another
// case, or a country code (/cn-ip-ranges), redirects to it in one hop.
func (s *server) serveRanges(w http.ResponseWriter, r *http.Request) bool {
	p := r.URL.Path
	if p == rangesIndex {
		s.serveRangesIndex(w, r)
		return true
	}
	var mid, suffix string
	for _, sf := range []string{rangesSuffix, ranges4Suffix, ranges6Suffix} {
		if m, ok := rangesPath(p, sf); ok {
			mid, suffix = m, sf
			break
		}
	}
	if suffix == "" {
		return false
	}
	txt := suffix != rangesSuffix
	redirect := func(to string) {
		h := w.Header()
		h.Set("Cache-Control", asnCache)
		h.Set("Location", to)
		w.WriteHeader(http.StatusMovedPermanently)
	}
	low := "/" + mid + suffix
	idx := s.ranges.Load()
	if idx == nil {
		if p != low {
			redirect(low) // the case alone needs no data
		} else {
			s.rangesNotLoaded(w, r, txt)
		}
		return true
	}
	c := idx.bySlug[mid]
	if c == nil && len(mid) == 2 { // a country code in any case
		if cc := idx.byCC[strings.ToUpper(mid)]; cc != nil {
			redirect("/" + cc.slug + suffix)
			return true
		}
	}
	switch {
	case c == nil && txt:
		h := w.Header()
		h.Set("Cache-Control", edgeCache)
		plain(w, http.StatusNotFound, "not found\n")
	case c == nil:
		s.asnNotice(w, r, http.StatusNotFound, "Not found", "Country not found", edgeCache)
	case p != low:
		redirect(low)
	case txt:
		s.serveRangesText(w, r, idx, c, suffix == ranges4Suffix)
	default:
		s.serveRangesPage(w, r, idx, c)
	}
	return true
}

func (s *server) serveRangesText(w http.ResponseWriter, r *http.Request, idx *rangeIndex, c *rangeCountry, v4 bool) {
	fam := 6
	if v4 {
		fam = 4
	}
	etag := `"` + strconv.FormatInt(idx.built.Unix(), 36) + "-" + strings.ToLower(c.cc) + "-" + strconv.Itoa(fam) + `"`
	h := w.Header()
	h.Set("Cache-Control", edgeCache)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Robots-Tag", "noindex")
	h.Set("ETag", etag)
	if etagMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	writeBody(w, r, http.StatusOK, "text/plain; charset=utf-8", c.text(fam))
}

// ---- pages

func rangesHref(c *rangeCountry) string { return "/" + c.slug + rangesSuffix }

// humanCount writes a count short: 1.6B, 12.4M, 340K.
func humanCount(n uint64) string {
	f := float64(n)
	for _, u := range []struct {
		v float64
		s string
	}{{1e9, "B"}, {1e6, "M"}, {1e3, "K"}} {
		if f >= u.v {
			x := math.Round(f/u.v*10) / 10
			return strconv.FormatFloat(x, 'f', -1, 64) + u.s
		}
	}
	return strconv.FormatUint(n, 10)
}

// rangesMeta is the title and description of a country page.
func rangesMeta(name string, c *rangeCountry) (title, desc string) {
	title = fitTitle("", name, " IP ranges: IPv4 and IPv6 CIDR list"+siteTail, " IP ranges"+siteTail)
	fam, n, addrs := "IPv4", int64(len(c.v4)), c.addrs4
	if n == 0 {
		fam, n = "IPv6", int64(len(c.v6))
	}
	for _, limit := range []int{len([]rune(name)), 40, 25} {
		desc = "All " + fmtInt(n) + " " + fam + " ranges"
		if fam == "IPv4" {
			desc += " (" + humanCount(addrs) + " addresses)"
		}
		desc += " located in " + cutWords(name, limit) + " as a CIDR list. Free, CC0, rebuilt twice a day."
		if len([]rune(desc)) <= 155 {
			break
		}
	}
	return title, desc
}

type rangesFile struct{ Label, Href, Name, Lines, Curl string }

type rangesView struct {
	pageBase
	H1, Name, IdxHref, ASNHref string
	Index                      bool // the page of all countries
	Cells                      []kv
	Files                      []rangesFile
	IPSet, Nginx, NginxAllow   string
	Table                      table
	More                       string
	CC0, GeoNames              string
}

var rangesCSS = template.CSS(styleCSS + dlCSS + tabsCSS + netCSS + asnCSS + cssText(apiRefSrc))

// rangesBase is the base of a country page (copy buttons, tabs and cells).
func (s *server) rangesBase(title string) pageBase {
	return pageBase{HeadJS: template.JS(headJS), ThemeJS: template.JS(themeJS), CSS: rangesCSS, Title: title,
		Pnl: true, PnlJS: template.JS(panelJS)}
}

func (idx *rangeIndex) share(c *rangeCountry) string {
	if idx.total4 == 0 || c.addrs4 == 0 {
		return "0%"
	}
	v := float64(c.addrs4) / float64(idx.total4) * 100
	if v < 0.1 {
		return "<0.1%"
	}
	return strconv.FormatFloat(math.Round(v*10)/10, 'f', 1, 64) + "%"
}

// biggest returns the n largest IPv4 blocks of a country (size first, then
// address).
func (c *rangeCountry) biggest(n int) []rc4 {
	var by [33][]rc4
	for _, r := range c.v4 {
		if len(by[r.bits]) < n {
			by[r.bits] = append(by[r.bits], r)
		}
	}
	var out []rc4
	for _, l := range by {
		for _, r := range l {
			if len(out) < n {
				out = append(out, r)
			}
		}
	}
	return out
}

func (s *server) serveRangesPage(w http.ResponseWriter, r *http.Request, idx *rangeIndex, c *rangeCountry) {
	d := s.asnf.data()
	body, err := s.rangesView(idx, c, d)
	if err != nil {
		plain(w, http.StatusInternalServerError, "error\n")
		return
	}
	pg := newPage(body)
	pageHeaders(w.Header(), s.pageCSP(false, false, true, false))
	servePage(w, r, pg, "text/html; charset=utf-8", pageCache(d != nil))
}

func (s *server) rangesView(idx *rangeIndex, c *rangeCountry, d *asnData) ([]byte, error) {
	o := s.origin
	lc := strings.ToLower(c.cc)
	title, desc := rangesMeta(c.name, c)
	v := &rangesView{pageBase: s.rangesBase(title), H1: c.name + " IP address ranges", Name: c.name, IdxHref: rangesIndex,
		ASNHref: s.countryHref(c.cc), CC0: cc0URL, GeoNames: geonamesURL}
	if c.thin() {
		v.NoIndex, v.Title = true, c.name+" IP ranges"+siteTail
	} else {
		v.Desc, v.Canon = desc, s.canon(rangesHref(c))
		ld := ldDataset{Context: "https://schema.org", Type: "Dataset",
			Name: c.name + " IP address ranges", Description: desc,
			URL: v.Canon, License: cc0URL, IsAccessibleForFree: true,
			Creator:      ldOrg{"Organization", "openipdata.org", s.canon("/")},
			Distribution: nil}
		if !idx.built.IsZero() {
			ld.DateModified = idx.built.UTC().Format("2006-01-02")
		}
		for _, f := range []struct {
			n   int
			suf string
		}{{len(c.v4), ranges4Suffix}, {len(c.v6), ranges6Suffix}} {
			if f.n > 0 {
				ld.Distribution = append(ld.Distribution, ldDist{"DataDownload", s.canon("/" + c.slug + f.suf), "text/plain"})
			}
		}
		cr := ldCrumbs{Context: "https://schema.org", Type: "BreadcrumbList", Items: []ldCrumb{
			{"ListItem", 1, "IP ranges by country", s.canon(rangesIndex)}, {"ListItem", 2, c.name, v.Canon}}}
		if b, err := json.Marshal([]any{ld, cr}); err == nil {
			v.LD = template.JS(b)
		}
	}
	v.Cells = []kv{
		{K: "IPv4 addresses", V: fmtInt(int64(c.addrs4))},
		{K: "IPv4 ranges", V: fmtInt(int64(len(c.v4)))},
		{K: "Share of world IPv4", V: idx.share(c)},
		{K: "IPv6 /64 networks", V: fmtV6(c.size6)},
		{K: "IPv6 ranges", V: fmtInt(int64(len(c.v6)))},
		{K: "Updated", V: dlDate(idx.built)},
	}
	for _, f := range []struct {
		fam, suf string
		n        int
	}{{"IPv4", ranges4Suffix, len(c.v4)}, {"IPv6", ranges6Suffix, len(c.v6)}} {
		if f.n == 0 {
			continue
		}
		href := "/" + c.slug + f.suf
		v.Files = append(v.Files, rangesFile{Label: f.fam, Href: href, Name: c.slug + f.suf,
			Lines: plural(int64(f.n), "line", "lines"), Curl: "curl -s " + o + href})
	}
	url4 := o + "/" + c.slug + ranges4Suffix
	set := "block-" + lc
	if len(c.v4) > 0 { // the snippets are IPv4 only
		v.IPSet = "ipset create " + set + " hash:net\ncurl -s " + url4 + " | while read r; do ipset add " + set + " \"$r\"; done\niptables -I INPUT -m set --match-set " + set + " src -j DROP"
		v.Nginx = "curl -s " + url4 + " | sed 's/.*/deny &;/' > /etc/nginx/" + set + ".conf\n# in the http or server block:\ninclude /etc/nginx/" + set + ".conf;"
		v.NginxAllow = "curl -s " + url4 + " | sed 's/.*/allow &;/' > /etc/nginx/allow-" + lc + ".conf\n# in the http or server block, after the include:\ninclude /etc/nginx/allow-" + lc + ".conf;\ndeny all;"
	}
	v.Table = table{Title: "Largest ranges", Right: plural(int64(len(c.v4)), "IPv4 range", "IPv4 ranges"),
		Cols: []column{{"Range", ""}, {"Addresses", "n"}, {"Network", ""}}}
	for _, b := range c.biggest(maxBigRanges) {
		p := b.prefix()
		rng := cell{Text: p.String(), Class: "a"}
		if d != nil && b.bits >= 8 {
			if _, _, ok := d.idx.longest(p.Addr()); ok {
				rng.Href = prefixHref(p)
			} else if _, n := d.idx.inside(p, 1); n > 0 {
				rng.Href = prefixHref(p)
			}
		}
		v.Table.Rows = append(v.Table.Rows, []cell{rng, {Text: fmtInt(1 << (32 - b.bits)), Class: "n"}, s.rangeNetwork(d, p)})
	}
	if n := len(c.v4) - len(v.Table.Rows); n > 0 {
		v.Table.Note = fmtInt(int64(n)) + " more IPv4 ranges in the list"
	}
	return render(s.tmpl, "ranges.html", v)
}

// rangeNetwork is the Network cell of a range: the handle of the network that
// announces its first address, linked to its page.
// With ASN data a block that no single announced prefix covers (it spans
// several networks) says "Several" and links nothing.
func (s *server) rangeNetwork(d *asnData, p netip.Prefix) cell {
	a := p.Addr()
	if d != nil {
		if lp, _, ok := d.idx.longest(a); !ok || lp.Bits() > p.Bits() {
			return cell{Text: "Several"}
		}
	}
	var n asnRecord
	if _, ok := s.asn.lookup(a, &n); !ok {
		return cell{Text: dash}
	}
	num, err := strconv.ParseUint(n.ASN, 10, 32)
	if err != nil || num == 0 {
		return cell{Text: dash}
	}
	if d != nil {
		if nw, ok := d.find(uint32(num)); ok {
			if nw.handle != "" {
				return handleCell(nw)
			}
			return cell{Text: asnText(nw.asn), Href: asnHref(nw.asn), Class: "h"}
		}
	}
	return cell{Text: asnText(uint32(num)), Class: "h"}
}

func (s *server) serveRangesIndex(w http.ResponseWriter, r *http.Request) {
	idx := s.ranges.Load()
	if idx == nil {
		s.rangesNotLoaded(w, r, false)
		return
	}
	v := &rangesView{pageBase: s.asnBase(rangesIndexTitle, false), H1: "IP address ranges by country"}
	v.Desc, v.Canon = fmt.Sprintf(rangesIndexDesc, len(idx.list)), s.canon(rangesIndex)
	t := table{Title: v.H1, H1: true, Right: fmtInt(int64(len(idx.list))) + " countries",
		Cols: []column{{"#", "r"}, {"Country", ""}, {"IPv4 addresses", "n"}, {"Share", "n s"}, {"IPv4 ranges", "n"}, {"IPv6 /64 networks", "n s"}}}
	var top []string
	for i, c := range idx.list {
		t.Rows = append(t.Rows, []cell{{Text: strconv.Itoa(i + 1), Class: "r"}, {Text: c.name, Href: rangesHref(c)},
			{Text: fmtInt(int64(c.addrs4)), Class: "n"}, {Text: idx.share(c), Class: "n s"},
			{Text: fmtInt(int64(len(c.v4))), Class: "n"}, {Text: fmtV6(c.size6), Class: "n s"}})
		if len(top) < 2*maxLDItems {
			top = append(top, c.name, rangesHref(c))
		}
	}
	v.LD = s.itemList(top...)
	v.Table = t
	v.Index = true
	body, err := render(s.tmpl, "ranges.html", v)
	if err != nil {
		plain(w, http.StatusInternalServerError, "error\n")
		return
	}
	pageHeaders(w.Header(), s.csp)
	servePage(w, r, newPage(body), "text/html; charset=utf-8", pageCache(true))
}

const (
	rangesIndexTitle = "IP address ranges by country: CIDR lists | openipdata.org"
	rangesIndexDesc  = "Free CIDR lists of the IPv4 and IPv6 addresses located in each of %d countries, as web pages and plain text files. CC0, rebuilt twice a day."
)

// rangesSitemap is /sitemap-ip-ranges.xml: every indexable country page (about
// 250 lines, built per request).
func (s *server) rangesSitemap(idx *rangeIndex) *cachedPage {
	eo := xmlEscape(s.origin)
	mod := lastmod(idx.built)
	b := []byte(urlsetOpen)
	for _, c := range idx.list {
		if !c.thin() {
			b = appendURL(b, eo, rangesHref(c), mod)
		}
	}
	return newPage(append(b, "</urlset>\n"...))
}
