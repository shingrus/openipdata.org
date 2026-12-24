package main

// The country pages: /<country-slug>-asn-list, the networks of one country
// ranked by IPv4 addresses, in pages of maxCountryNet: /<country-slug>-asn-list
// is page 1, /<country-slug>-asn-list/<k> page k from 2. The slug is the country name the data has (see
// countrySlug). Nothing here shows visitor data.

import (
	"bytes"
	"net/http"
	"slices"
	"strconv"
	"strings"
)

const (
	countrySuffix = "-asn-list"
	maxCountryNet = 500 // networks on one page of a country
)

// foldLatin turns the Latin letters with marks that occur in country names into
// ASCII (upper case too).
var foldLatin = strings.NewReplacer(
	"á", "a", "à", "a", "â", "a", "ã", "a", "ä", "a", "å", "a", "Á", "a", "À", "a", "Â", "a", "Ã", "a", "Ä", "a", "Å", "a",
	"ç", "c", "č", "c", "ć", "c", "Ç", "c", "Č", "c", "Ć", "c",
	"é", "e", "è", "e", "ê", "e", "ë", "e", "É", "e", "È", "e", "Ê", "e", "Ë", "e",
	"í", "i", "ì", "i", "î", "i", "ï", "i", "ı", "i", "Í", "i", "Ì", "i", "Î", "i", "Ï", "i", "İ", "i",
	"ñ", "n", "Ñ", "n", "ł", "l", "Ł", "l", "đ", "d", "Đ", "d",
	"ó", "o", "ò", "o", "ô", "o", "õ", "o", "ö", "o", "ø", "o", "Ó", "o", "Ò", "o", "Ô", "o", "Õ", "o", "Ö", "o", "Ø", "o",
	"š", "s", "ş", "s", "Š", "s", "Ş", "s", "ğ", "g", "Ğ", "g",
	"ú", "u", "ù", "u", "û", "u", "ü", "u", "Ú", "u", "Ù", "u", "Û", "u", "Ü", "u",
	"ý", "y", "ÿ", "y", "Ý", "y", "ž", "z", "Ž", "z",
	"æ", "ae", "Æ", "ae", "œ", "oe", "Œ", "oe", "ß", "ss",
)

// countrySlug is a country name as a slug: lower case, marks folded to ASCII,
// every run of other characters one "-", no "-" at the ends. "" when nothing is
// left.
func countrySlug(name string) string { return slugify(foldLatin.Replace(name)) }

// indexCountries gives every country of d.countries (biggest first) its slug.
// A slug that is taken (two codes, one name) goes to the bigger country; the
// other gets "<slug>-<cc>". A name with no letters or digits uses the code.
func (d *asnData) indexCountries() {
	d.cslug = make(map[string]string, len(d.countries))
	d.cbySlug = make(map[string]string, len(d.countries))
	for _, c := range d.countries {
		cc := strings.ToLower(c.cc)
		base := countrySlug(c.name)
		if base == "" {
			base = cc
		}
		for _, slug := range []string{base, base + "-" + cc} {
			if _, taken := d.cbySlug[slug]; !taken {
				d.cslug[c.cc], d.cbySlug[slug] = slug, c.cc
				break
			}
		}
	}
}

func countryHrefOf(slug string) string { return "/" + slug + countrySuffix }

// countryPageHref is page k (from 1) of a country.
func countryPageHref(slug string, k int) string {
	if k == 1 {
		return countryHrefOf(slug)
	}
	return countryHrefOf(slug) + "/" + strconv.Itoa(k)
}

// countryPages is how many pages a country with n listed networks has.
func countryPages(n int) int { return max(1, (n+maxCountryNet-1)/maxCountryNet) }

// onCountryPage reports whether the pages of the network's country list it.
func (n *network) onCountryPage() bool { return n.v4 > 0 || n.v6 > 0 }

type cpKey struct {
	cc string
	k  int
}

// countryHref is the page of a country code when the ASN data is loaded and has
// the country, else "".
func (s *server) countryHref(cc string) string {
	d := s.asnf.data()
	if d == nil {
		return ""
	}
	if slug := d.cslug[cc]; slug != "" {
		return countryHrefOf(slug)
	}
	return ""
}

// countryPath reports whether a path is /<letters, digits, "-">-asn-list (any
// case, ASCII only), alone or with "/<digits>" after it, and returns the part
// before the suffix, lower-cased, and the digits ("" = none given). Anything
// else after the slash is not a country path: it gets the default 404, never
// cached, like every unknown path (the trap paths among them). A lone trailing
// slash is serveMoved's.
func countryPath(p string) (mid, page string, ok bool) {
	if p == "" || p[0] != '/' {
		return "", "", false
	}
	if i := strings.IndexByte(p[1:], '/'); i >= 0 {
		if p, page = p[:i+1], p[i+2:]; page == "" || strings.Trim(page, "0123456789") != "" {
			return "", "", false
		}
	}
	if len(p) < len("/x"+countrySuffix) || strings.ToLower(p[len(p)-len(countrySuffix):]) != countrySuffix {
		return "", "", false
	}
	mid = p[1 : len(p)-len(countrySuffix)]
	for i := 0; i < len(mid); i++ {
		c := mid[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
			return "", "", false
		}
	}
	return strings.ToLower(mid), page, true
}

// serveCountry answers /<slug>-asn-list and its further pages and reports
// whether the path was one. The canonical path is lower case with the slug of
// the country name, page 1 without a number; another case, a country code
// (/gb-asn-list) or "/1" redirects to it. A decision that needs the data
// answers 503 without it.
func (s *server) serveCountry(w http.ResponseWriter, r *http.Request) bool {
	p := r.URL.Path
	mid, page, ok := countryPath(p)
	if !ok {
		return false
	}
	noPage := func() { s.asnNotice(w, r, http.StatusNotFound, "Not found", "Page not found", edgeCache) }
	k := 1
	if page != "" {
		n, err := strconv.Atoi(page)
		if err != nil || page[0] == '0' { // too big, 0 or a leading zero: no such page, whatever the slug
			noPage()
			return true
		}
		k = n
	}
	redirect := func(to string) {
		h := w.Header()
		h.Set("Cache-Control", asnCache)
		h.Set("Location", to)
		w.WriteHeader(http.StatusMovedPermanently)
	}
	low := countryPageHref(mid, k)
	d := s.asnf.data()
	if d == nil {
		if p != low {
			redirect(low) // the case alone needs no data
		} else {
			s.notLoaded(w, r)
		}
		return true
	}
	cc, known := d.cbySlug[mid]
	if !known && len(mid) == 2 { // a country code in any case
		if slug := d.cslug[strings.ToUpper(mid)]; slug != "" {
			redirect(countryPageHref(slug, k))
			return true
		}
	}
	switch {
	case !known:
		s.asnNotice(w, r, http.StatusNotFound, "Not found", "Country not found", edgeCache)
	case p != low:
		redirect(low)
	default:
		pg, found := s.countryPage(d, cc, k)
		if !found {
			noPage()
			return true
		}
		if pg == nil {
			plain(w, http.StatusInternalServerError, "error\n")
			return true
		}
		pageHeaders(w.Header(), s.csp)
		servePage(w, r, pg, "text/html; charset=utf-8", edgeCache)
	}
	return true
}

// countryNets are the indexes of the networks the pages of a country list,
// ranked; made once per data load. The caller holds cpMu.
func (d *asnData) countryNets(cc string) []int32 {
	if ids, ok := d.cids[cc]; ok {
		return ids
	}
	var ids []int32
	for i := range d.nets {
		if n := &d.nets[i]; n.cc == cc && n.onCountryPage() {
			ids = append(ids, int32(i))
		}
	}
	slices.SortFunc(ids, func(a, b int32) int {
		x, y := &d.nets[a], &d.nets[b]
		switch {
		case x.v4 != y.v4:
			if x.v4 > y.v4 {
				return -1
			}
			return 1
		case x.v6 != y.v6:
			if x.v6 > y.v6 {
				return -1
			}
			return 1
		}
		return int(x.asn) - int(y.asn)
	})
	if d.cids == nil {
		d.cids = map[string][]int32{}
	}
	d.cids[cc] = ids
	return ids
}

// countryPage is page k (from 1) of one country, rendered on its first request
// after a data load and kept with the data. found is false when the country has
// no page k; a nil page with found true could not be rendered.
func (s *server) countryPage(d *asnData, cc string, k int) (pg *cachedPage, found bool) {
	d.cpMu.Lock()
	defer d.cpMu.Unlock()
	// Pages rendered with another range index (their IP ranges link) are all
	// dropped, so none of them keeps that index alive.
	ridx := s.ranges.Load()
	if d.cpg == nil || d.cpr != ridx {
		d.cpg, d.cpr = map[cpKey]*cachedPage{}, ridx
	}
	key := cpKey{cc, k}
	if pg := d.cpg[key]; pg != nil {
		return pg, true
	}
	ids := d.countryNets(cc)
	pages := countryPages(len(ids))
	if k > pages {
		return nil, false
	}
	from := (k - 1) * maxCountryNet // rows before this page
	list := ids[from:min(len(ids), from+maxCountryNet)]
	name := d.countryName(cc)
	t := table{Title: name + " ASN list", H1: true, Right: plural(int64(len(ids)), "network", "networks"),
		Cols: []column{{"#", "r"}, {"AS", ""}, {"Organization", ""}, {"IPv4 addresses", "n"}, {"IPv6 /64 networks", "n s"}}}
	if rc := ridx.country(cc); rc != nil { // only a country the ranges index has
		t.RightHref, t.RightLink = rangesHref(rc), "IP ranges →"
	}
	for i, id := range list {
		n := &d.nets[id]
		t.Rows = append(t.Rows, []cell{
			{Text: strconv.Itoa(from + i + 1), Class: "r"}, // no separator: a wider first column breaks names on a phone
			{Text: asnText(n.asn), Href: asnHref(n.asn), Class: "a"},
			orgCell(d, n),
			{Text: fmtInt(n.v4), Class: "n"},
			{Text: fmtV6(n.v6), Class: "n s"},
		})
	}
	slug := d.cslug[cc]
	if pages > 1 {
		for i := 1; i <= pages; i++ {
			c := cell{Text: strconv.Itoa(i)}
			if i != k {
				c.Href = countryPageHref(slug, i)
			}
			t.Pages = append(t.Pages, c)
		}
	}
	title, desc := countryMeta(name, int64(len(ids)), k)
	v := &asnView{pageBase: s.asnBase(title, false), Tables: []table{t}}
	var top []string
	for _, id := range list[:min(len(list), maxLDItems)] {
		n := &d.nets[id]
		top = append(top, strings.TrimSpace(asnText(n.asn)+" "+nameOf(n)), asnHref(n.asn))
	}
	v.LD = s.itemList(top...)
	v.Desc, v.Canon = desc, s.canon(countryPageHref(slug, k))
	body, err := s.renderASN(v)
	if err != nil {
		return nil, true
	}
	pg = newPage(bytes.Clone(body)) // the render buffer has spare room the cache must not keep
	d.cpg[key] = pg
	return pg, true
}

// countryMeta is the title and description of page k of a country with n listed
// networks. A long name keeps the title shorter ("<Country> ASN list") rather
// than cut in the name.
func countryMeta(name string, n int64, k int) (title, desc string) {
	page, all := "", "All "+fmtInt(n)+" networks (autonomous systems)"
	if k > 1 {
		page = ", page " + strconv.Itoa(k)
		from, to := int64(k-1)*maxCountryNet+1, min(n, int64(k)*maxCountryNet)
		all = "Networks " + fmtInt(from) + " to " + fmtInt(to) + " of " + fmtInt(n)
		if from == to {
			all = "Network " + fmtInt(from) + " of " + fmtInt(n)
		}
	}
	title = fitTitle("", name, " ASN list: networks by IPv4 addresses"+page, " ASN list"+page)
	for _, limit := range []int{len([]rune(name)), 40, 25} { // never drop the facts, shrink the name
		head := all + " registered in " + cutWords(name, limit) + ", ranked by announced IPv4 addresses"
		for _, tail := range []string{", with their organizations and IPv6 space.", "."} {
			if desc = head + tail; len([]rune(desc)) <= 155 {
				return title, desc
			}
		}
	}
	return title, desc
}
