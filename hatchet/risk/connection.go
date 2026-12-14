package risk

import (
	"net/netip"
	"strings"
	"time"

	"openipdata.org/hatchet/ipdata"
	"openipdata.org/hatchet/rdnsrules"
)

const (
	// connWindow is how old a sampled /24 may be (the window of locate and the learner).
	connWindow = 200 * 24 * time.Hour
	// A domain whose words cover at least connDomainMinNets /24s, with one kind holding at least
	// connDomainMinShare of them, gives that kind to its /24s that carry no word.
	connDomainMinNets  = 50
	connDomainMinShare = 0.9
)

// Connection kinds, in the order the first match wins. The word lists were chosen from a token
// count of the stored names on 2026-11-29 (`static` is left out on purpose: it is used for
// business lines and fixed home lines alike). Education is not a word list: it is a domain rule, checked after mobile and before residential.
//
// The saved file (connfile.go) keeps what these lists, nameKind, eduDomain and
// rdnsrules.RegisteredDomain gave. A change of a list is noticed by the file's fingerprint; a
// change of the logic of nameKind, eduDomain or RegisteredDomain is not, so it must bump
// connFileVersion by hand.
var (
	connMobileWords      = []string{"mobile", "mob", "lte", "4g", "5g", "3g", "gprs", "umts", "cellular", "myvzw"}
	connResidentialWords = []string{"dynamic", "dyn", "dsl", "adsl", "vdsl", "xdsl", "pool", "cable", "hsd", "ppp", "pppoe", "bb", "broad", "broadband", "abo", "cust", "customer", "user", "ftth", "fttx", "fttb", "fiber", "fibre", "dhcp", "dialup", "dial", "home", "resi", "residential"}
	connBusinessWords    = []string{"business", "biz", "corp"}
)

var connKindWords = []struct {
	kind  string
	words map[string]bool
}{
	{"mobile", wordSet(connMobileWords)},
	{"residential", wordSet(connResidentialWords)},
	{"business", wordSet(connBusinessWords)},
}

func wordSet(w []string) map[string]bool {
	m := make(map[string]bool, len(w))
	for _, s := range w {
		m[s] = true
	}
	return m
}

// eduDomain reports whether a registered domain ends in .edu, .ac.<cc> or .edu.<cc>.
func eduDomain(domain string) bool {
	l := strings.Split(domain, ".")
	if len(l) < 2 {
		return false
	}
	if l[len(l)-1] == "edu" {
		return true
	}
	return len(l) >= 3 && len(l[len(l)-1]) == 2 && (l[len(l)-2] == "ac" || l[len(l)-2] == "edu")
}

// nameKind classifies one PTR name; domain is its registered domain ("" when none). "" = no kind.
// A change of this logic must bump connFileVersion (connfile.go): the saved file holds its answers.
func nameKind(name, domain string) string {
	// Tokens come only from the labels before the registered domain, so the domain and its TLD
	// (.biz, home.pl, t-mobile.com) never count.
	labels := strings.Join(rdnsrules.LabelsBeforeDomain(name, domain), ".")
	tokens := strings.FieldsFunc(strings.ToLower(labels), func(r rune) bool { return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9') })
	// Order: mobile words, the education domain rule, residential words, business words, so a
	// campus name with dhcp or pool is still education.
	for i, k := range connKindWords {
		if i == 1 && domain != "" && eduDomain(domain) {
			return "education"
		}
		for _, t := range tokens {
			if k.words[t] {
				return k.kind
			}
		}
	}
	return ""
}

// connKinds are the kinds as the saved file and the entries hold them (an index; 0 = no kind). The
// order is part of the file's fingerprint.
var connKinds = [...]string{"", "mobile", "residential", "business", "education"}

func kindIndex(kind string) uint8 {
	for i, k := range connKinds {
		if k == kind {
			return uint8(i)
		}
	}
	return 0
}

// connCounts counts names or /24s per kind (index as connKinds; index 0 is not used).
type connCounts [len(connKinds)]int

// majorityKind returns the kind with more than half of the counted names, else 0 (no kind).
func majorityKind(c *connCounts) uint8 {
	total, best, bestN := 0, 0, 0
	for k := 1; k < len(c); k++ {
		total += c[k]
		if c[k] > bestN {
			best, bestN = k, c[k]
		}
	}
	if bestN*2 > total {
		return uint8(best)
	}
	return 0
}

// connDomains numbers the registered domains of the entries; the file holds the table.
type connDomains struct {
	names []string
	ids   map[string]uint32
}

func (d *connDomains) id(domain string) uint32 {
	if id, ok := d.ids[domain]; ok {
		return id
	}
	if d.ids == nil {
		d.ids = map[string]uint32{}
	}
	// A copy: the domain is a piece of a PTR name, which must not stay in memory with it.
	domain = strings.Clone(domain)
	id := uint32(len(d.names))
	d.names = append(d.names, domain)
	d.ids[domain] = id
	return id
}

// connRef is one domain of an entry: the domain's number and a value (a kind or a count).
type connRef struct{ dom, v uint32 }

// connEntry is what is kept of one sampled /24: all that connResultOf needs, and no name or host
// address. refs holds first nDoms pairs (domain, kind) for the domains whose names of this /24
// gave a kind by majority, then, only when kind is 0, pairs (domain, names) for the domains with
// names that gave no kind. bad marks a prefix that is not a public IPv4 /24 (counted, never kept
// as a row).
type connEntry struct {
	prefix netip.Prefix
	at     int64 // sampled_at, Unix microseconds
	refs   []connRef
	nDoms  uint16
	kind   uint8
	bad    bool
}

// validConnPrefix says whether a sampled prefix is a public IPv4 /24.
func validConnPrefix(p netip.Prefix) bool {
	return p.Addr().Is4() && p.Bits() == 24 && p.Masked() == p && ipdata.PublicV4(p.Addr())
}

// domTally is the count of the names of one domain in one /24.
type domTally struct {
	id       uint32
	kinds    connCounts
	unkinded int
}

// connEntryOf turns one sampled /24 with its names into its entry: the one place that classifies.
// ok is false only when the prefix text cannot be read at all (Postgres never gives such a cidr).
// A prefix that is not a public IPv4 /24 gives a bad entry.
func connEntryOf(prefixText string, names []string, at int64, dom *connDomains) (e connEntry, ok bool) {
	p, err := netip.ParsePrefix(prefixText)
	if err != nil {
		return e, false
	}
	e = connEntry{prefix: p, at: at}
	if !validConnPrefix(p) {
		e.bad = true
		return e, true
	}
	var total connCounts
	var per []domTally
	for _, n := range names {
		d := rdnsrules.RegisteredDomain(n)
		k := kindIndex(nameKind(n, d))
		var t *domTally
		if d != "" {
			id := dom.id(d)
			for i := range per {
				if per[i].id == id {
					t = &per[i]
					break
				}
			}
			if t == nil {
				per = append(per, domTally{id: id})
				t = &per[len(per)-1]
			}
		}
		if k == 0 {
			if t != nil {
				t.unkinded++
			}
			continue
		}
		total[k]++
		if t != nil {
			t.kinds[k]++
		}
	}
	e.kind = majorityKind(&total)
	for i := range per {
		if k := majorityKind(&per[i].kinds); k != 0 {
			e.refs = append(e.refs, connRef{per[i].id, uint32(k)})
		}
	}
	e.nDoms = uint16(len(e.refs))
	if e.kind == 0 {
		for i := range per {
			if per[i].unkinded > 0 {
				e.refs = append(e.refs, connRef{per[i].id, uint32(per[i].unkinded)})
			}
		}
	}
	return e, true
}

// connResult is the finished classification.
type connResult struct {
	rows           []inputRow
	byWords        int
	byDomain       int
	domainsLearned int
	kinds          map[string]int
}

// connResultOf learns the domains and gives a row for every /24 that got a kind, and the number
// of bad prefixes. The order of the entries does not matter. domains is the size of the domain
// table the entries refer to.
func connResultOf(entries []connEntry, domains int) (connResult, int) {
	bad := 0
	perDomain := make([]connCounts, domains)
	for i := range entries {
		e := &entries[i]
		if e.bad {
			bad++
			continue
		}
		for _, r := range e.refs[:e.nDoms] {
			perDomain[r.dom][r.v]++
		}
	}
	// A domain whose words cover at least connDomainMinNets /24s, one kind holding at least
	// connDomainMinShare of them, gives that kind to its /24s without a word.
	learned := make([]uint8, domains)
	res := connResult{kinds: map[string]int{}}
	for d := range perDomain {
		c := &perDomain[d]
		total, best, bestN := 0, 0, 0
		for k := 1; k < len(c); k++ {
			total += c[k]
			if c[k] > bestN {
				best, bestN = k, c[k]
			}
		}
		if total >= connDomainMinNets && float64(bestN) >= connDomainMinShare*float64(total) {
			learned[d] = uint8(best)
			res.domainsLearned++
		}
	}
	for i := range entries {
		e := &entries[i]
		if e.bad {
			continue
		}
		kind := e.kind
		if kind != 0 {
			res.byWords++
		} else if len(e.refs) > int(e.nDoms) {
			var votes connCounts
			for _, r := range e.refs[e.nDoms:] {
				if k := learned[r.dom]; k != 0 {
					votes[k] += int(r.v)
				}
			}
			if kind = majorityKind(&votes); kind != 0 {
				res.byDomain++
			}
		}
		if kind == 0 {
			continue
		}
		res.kinds[connKinds[kind]]++
		res.rows = append(res.rows, inputRow{prefix: e.prefix, kind: "connection", value: connKinds[kind]})
	}
	return res, bad
}
