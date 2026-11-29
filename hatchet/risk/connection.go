package risk

import (
	"context"
	"net/netip"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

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

// majority returns the kind with more than half of the counted names, else "".
func majority(counts map[string]int) string {
	total, best, bestN := 0, "", 0
	for k, n := range counts {
		total += n
		if n > bestN || (n == bestN && k < best) {
			best, bestN = k, n
		}
	}
	if bestN*2 > total {
		return best
	}
	return ""
}

// connAgg collects the sampled /24s.
type connAgg struct {
	nets    map[netip.Prefix]string         // /24 -> kind by words ("" = none yet)
	pending map[netip.Prefix]map[string]int // /24 without a word kind -> names per domain
	domains map[string]map[string]int       // domain -> kind -> /24s whose words (of that domain) gave it
	intern  map[string]string
	bad     int
}

func newConnAgg() *connAgg {
	return &connAgg{
		nets:    map[netip.Prefix]string{},
		pending: map[netip.Prefix]map[string]int{},
		domains: map[string]map[string]int{},
		intern:  map[string]string{},
	}
}

// add takes one sampled /24 with its names. A prefix that is not a public IPv4 /24 is counted as bad.
func (a *connAgg) add(prefixText string, names []string) {
	p, err := netip.ParsePrefix(prefixText)
	if err != nil || !p.Addr().Is4() || p.Bits() != 24 || p.Masked() != p || !ipdata.PublicV4(p.Addr()) {
		a.bad++
		return
	}
	total := map[string]int{}
	perDomain := map[string]map[string]int{} // domain -> kind -> names
	unkinded := map[string]int{}
	for _, n := range names {
		d := rdnsrules.RegisteredDomain(n)
		if d != "" {
			if s, ok := a.intern[d]; ok {
				d = s
			} else {
				a.intern[d] = d
			}
		}
		k := nameKind(n, d)
		if k == "" {
			if d != "" {
				unkinded[d]++
			}
			continue
		}
		total[k]++
		if d != "" {
			if perDomain[d] == nil {
				perDomain[d] = map[string]int{}
			}
			perDomain[d][k]++
		}
	}
	for d, c := range perDomain {
		if k := majority(c); k != "" {
			if a.domains[d] == nil {
				a.domains[d] = map[string]int{}
			}
			a.domains[d][k]++
		}
	}
	kind := majority(total)
	a.nets[p] = kind
	if kind == "" && len(unkinded) > 0 {
		a.pending[p] = unkinded
	}
}

// connResult is the finished classification.
type connResult struct {
	rows           []inputRow
	byWords        int
	byDomain       int
	domainsLearned int
	kinds          map[string]int
}

// finish learns the domains and writes a row for every /24 that got a kind.
func (a *connAgg) finish() connResult {
	learned := map[string]string{}
	for d, c := range a.domains {
		total, best, bestN := 0, "", 0
		for k, n := range c {
			total += n
			if n > bestN || (n == bestN && k < best) {
				best, bestN = k, n
			}
		}
		if total >= connDomainMinNets && float64(bestN) >= connDomainMinShare*float64(total) {
			learned[d] = best
		}
	}
	res := connResult{kinds: map[string]int{}, domainsLearned: len(learned)}
	for p, kind := range a.nets {
		if kind != "" {
			res.byWords++
		} else if dom := a.pending[p]; len(dom) > 0 {
			votes := map[string]int{}
			for d, n := range dom {
				if k, ok := learned[d]; ok {
					votes[k] += n
				}
			}
			if kind = majority(votes); kind != "" {
				res.byDomain++
			}
		}
		if kind == "" {
			continue
		}
		res.kinds[kind]++
		res.rows = append(res.rows, inputRow{prefix: p, kind: "connection", value: kind})
	}
	return res
}

// readConnection reads the sampled customer names of the last connWindow before now and
// classifies them. ok is false when the table is missing or has no such row; the caller then
// skips the kind. No name, address or domain is kept in the result or logged.
func readConnection(ctx context.Context, conn *pgx.Conn, now time.Time) (res connResult, bad int, ok bool, err error) {
	var table *string
	if err := conn.QueryRow(ctx, `SELECT to_regclass('public.customer_name_networks')::text`).Scan(&table); err != nil {
		return res, 0, false, err
	}
	if table == nil {
		return res, 0, false, nil
	}
	rows, err := conn.Query(ctx, `SELECT prefix::text, names FROM public.customer_name_networks WHERE sampled_at > $1`, now.Add(-connWindow))
	if err != nil {
		return res, 0, false, err
	}
	defer rows.Close()
	agg := newConnAgg()
	read := 0
	for rows.Next() {
		var prefix string
		var names []string
		if err := rows.Scan(&prefix, &names); err != nil {
			return res, 0, false, err
		}
		read++
		agg.add(prefix, names)
	}
	if err := rows.Err(); err != nil {
		return res, 0, false, err
	}
	if read == 0 {
		return res, 0, false, nil
	}
	return agg.finish(), agg.bad, true, nil
}
