package rdns

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"

	"openipdata.org/hatchet/ipdata"
)

// cityRule is a learned extraction rule. V1 consumes candidates only; active
// rules stay unused until sticky learned rows with provenance and revocation exist.
// A domain has up to 4 rules of public.rdns_city_rules (ranks 1 to 3 learned, rank 4 from the LLM). A
// Hoiho rule (hoiho = true, a row of public.rdns_hoiho_rules, CAIDA's router-name rules; its seq is
// the rank) may have several capture groups, whose lower-case values joined with a comma are the
// key of its places. The order in which the kinds are tried is in firstCityRuleMatchRule.
type cityRule struct {
	domain  string
	rank    int
	hoiho   bool
	llm     bool // a row of public.rdns_city_rules with origin llm
	re      *regexp.Regexp
	places  map[string]cityKey
	status  string
	version string
}

type cityRuleRow struct {
	Domain, Pattern, PlacesJSON, Status, Version string
	Rank                                         int
	Hoiho                                        bool   // a row of public.rdns_hoiho_rules (Rank is its seq)
	Origin                                       string // rdns_city_rules.origin: learned, llm, ...
}

// cityRuleStats counts the rules read: Loaded all usable ones (Hoiho included), Hoiho of them the
// Hoiho rules. Missing is true when public.rdns_city_rules does not exist.
type cityRuleStats struct {
	Loaded, Invalid, Skipped, Hoiho int
	Missing                         bool
}

const cityRulesQuery = `SELECT domain, rank::int, pattern, places::text, status, version, origin
	FROM public.rdns_city_rules ORDER BY lower(domain), domain, rank`

const hoihoRulesQuery = `SELECT domain, seq::int, pattern, places::text, status, version, 'hoiho'::text
	FROM public.rdns_hoiho_rules ORDER BY lower(domain), domain, seq`

func compileCityRules(rows []cityRuleRow) ([]cityRule, cityRuleStats) {
	st := cityRuleStats{}
	out := make([]cityRule, 0, len(rows))
	for _, row := range rows {
		// Only candidates are eligible in v1. Rejected and active rows cannot
		// contribute a vote.
		if row.Status != "candidate" {
			continue
		}
		domain := strings.Trim(strings.ToLower(strings.TrimSpace(row.Domain)), ".")
		var raw map[string][]string
		if domain == "" || strings.TrimSpace(row.Pattern) == "" || json.Unmarshal([]byte(row.PlacesJSON), &raw) != nil {
			st.Invalid++
			continue
		}
		re, err := regexp.Compile("(?i)" + row.Pattern)
		if err != nil {
			st.Skipped++
			continue
		}
		if groups := re.NumSubexp(); groups < 1 || groups != 1 && !row.Hoiho {
			st.Invalid++
			continue
		}
		places := make(map[string]cityKey, len(raw))
		conflict := false
		for token, place := range raw {
			if len(place) != 2 {
				continue
			}
			country, city := strings.ToUpper(strings.TrimSpace(place[0])), strings.TrimSpace(place[1])
			if !ipdata.IsCountryCode(country) || city == "" {
				continue
			}
			key, value := strings.ToLower(strings.TrimSpace(token)), cityKey{Country: country, City: city}
			if existing, ok := places[key]; ok {
				if existing != value {
					conflict = true
					break
				}
				continue // equivalent normalized keys can be merged
			}
			places[key] = value
		}
		if conflict || len(places) == 0 {
			st.Invalid++
			continue
		}
		out = append(out, cityRule{domain: domain, rank: max(row.Rank, 1), hoiho: row.Hoiho, llm: !row.Hoiho && row.Origin == "llm", re: re, places: places, status: row.Status, version: row.Version})
		if row.Hoiho {
			st.Hoiho++
		}
	}
	st.Loaded = len(out)
	return out, st
}

func (r *cityRule) match(ptr string) (cityKey, bool) {
	host := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(ptr)), ".")
	if host == "" || (host != r.domain && !strings.HasSuffix(host, "."+r.domain)) {
		return cityKey{}, false
	}
	m := r.re.FindStringSubmatch(host)
	if len(m) < 2 {
		return cityKey{}, false
	}
	// The key is the lower-case captures joined with a comma; an empty capture is no match.
	key := ""
	for i, capture := range m[1:] {
		capture = strings.ToLower(strings.TrimSpace(capture))
		if capture == "" {
			return cityKey{}, false
		}
		if i > 0 {
			key += ","
		}
		key += capture
	}
	c, ok := r.places[key]
	if ok {
		if fix, found := codeFixes[r.domain+" "+key]; found {
			c = cityKey{Country: fix[0], City: fix[1]}
		}
	}
	return c, ok
}

// codeFixes are router-name codes the rules read wrong, with the right city: key "<domain> <token>"
// (the token as the rule produces it: the lower-case captures joined with a comma), value country
// and city. It is applied in cityRule.match, so every rule kind (LLM, Hoiho, learned) and every
// consumer (locate, named scope, import-mlab through LoadDecoder) gets it, and the database is never
// written. It is part of the locate fingerprint (codeFixesHash). To add a fix: one line here.
// sntcca is the CLLI code of Santa Clara, CA (RIPE Atlas, 2026-11-27: 18 probes carry it, Santa Clara
// right for 10, Santa Clarita for 0); the AI rule and the Hoiho CLLI guess read Santa Clarita.
// mtryca is the CLLI code of Monterey, CA; the rules read Monterey Park (Los Angeles), 480 km away
// (on the 7 Dec 2026 bench layers 503 /24s carried it; the fix gave RIPE Atlas +3 right / -0 lost).
var codeFixes = map[string][2]string{
	"sbcglobal.net sntcca": {"US", "Santa Clara"},
	"sbcglobal.net mtryca": {"US", "Monterey"},
}

// codeFixesHash is a short hash of codeFixes (sorted keys and values).
func codeFixesHash() string {
	keys := make([]string, 0, len(codeFixes))
	for k := range codeFixes {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	h := sha256.New()
	for _, k := range keys {
		fmt.Fprintf(h, "%s\x00%s\x00%s\x00", k, codeFixes[k][0], codeFixes[k][1])
	}
	return hex.EncodeToString(h.Sum(nil))[:12]
}

// cityRuleIndex holds the rules of each domain in rank order.
type cityRuleIndex map[string][]cityRule

func indexCityRules(rules []cityRule) cityRuleIndex {
	index := make(cityRuleIndex, len(rules))
	for _, rule := range rules {
		index[rule.domain] = append(index[rule.domain], rule)
	}
	for _, list := range index {
		sort.SliceStable(list, func(i, j int) bool { return list[i].rank < list[j].rank })
	}
	return index
}

// firstCityRuleMatch checks only registered-domain suffixes present in the
// index, so each hostname does work proportional to its label count rather than
// the number of learned domains. Three passes over the suffixes of the name (see ruleKinds):
// the LLM rules first, then the Hoiho rules (a domain's in seq order), then the others (the learned
// rules, a domain's in rank order); a regex match with no place does not stop the next rule.
func firstCityRuleMatch(rules cityRuleIndex, ptr string) (cityKey, bool) {
	c, _, ok := firstCityRuleMatchRule(rules, ptr)
	return c, ok
}

// The kinds of candidate rules, in the order they are tried. Measured on M-Lab hop names against
// the client's own strong city, where two kinds give cities more than 50 km apart: the LLM rules
// are right far more often than the Hoiho rules (59% against 12%), and the Hoiho rules far more
// often than the learned ones (55% against 7%).
const (
	ruleKindLLM = iota
	ruleKindHoiho
	ruleKindLearned
	ruleKinds
)

func (r *cityRule) kind() int {
	switch {
	case r.hoiho:
		return ruleKindHoiho
	case r.llm:
		return ruleKindLLM
	}
	return ruleKindLearned
}

// firstCityRuleMatchRule is firstCityRuleMatch that also returns the rule that matched.
func firstCityRuleMatchRule(rules cityRuleIndex, ptr string) (cityKey, *cityRule, bool) {
	host := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(ptr)), ".")
	for kind := 0; kind < ruleKinds; kind++ {
		for start := 0; start < len(host); {
			for i := range rules[host[start:]] {
				rule := &rules[host[start:]][i]
				if rule.kind() != kind {
					continue
				}
				if c, ok := rule.match(host); ok {
					return c, rule, true
				}
			}
			dot := strings.IndexByte(host[start:], '.')
			if dot < 0 {
				break
			}
			start += dot + 1
		}
	}
	return cityKey{}, nil, false
}

// loadCityRules reads the learner's published rows and the imported Hoiho rows. A missing table
// is expected during rollout and means no rules of that kind.
func loadCityRules(ctx context.Context, conn *pgx.Conn) ([]cityRule, cityRuleStats, error) {
	var all []cityRuleRow
	missing := false
	for _, src := range []struct {
		table, query string
		hoiho        bool
	}{{"public.rdns_city_rules", cityRulesQuery, false}, {"public.rdns_hoiho_rules", hoihoRulesQuery, true}} {
		var table *string
		if err := conn.QueryRow(ctx, `SELECT to_regclass($1)::text`, src.table).Scan(&table); err != nil {
			return nil, cityRuleStats{}, err
		}
		if table == nil {
			missing = missing || !src.hoiho
			continue
		}
		rows, err := conn.Query(ctx, src.query)
		if err != nil {
			return nil, cityRuleStats{}, err
		}
		for rows.Next() {
			row := cityRuleRow{Hoiho: src.hoiho}
			if err := rows.Scan(&row.Domain, &row.Rank, &row.Pattern, &row.PlacesJSON, &row.Status, &row.Version, &row.Origin); err != nil {
				rows.Close()
				return nil, cityRuleStats{}, err
			}
			all = append(all, row)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, cityRuleStats{}, err
		}
	}
	rules, st := compileCityRules(all)
	st.Missing = missing
	return rules, st, nil
}
