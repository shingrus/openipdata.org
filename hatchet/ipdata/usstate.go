package ipdata

import "strings"

// usStateCodes are the 50 US states and DC.
var usStateCodes = func() map[string]bool {
	m := map[string]bool{}
	for _, s := range strings.Fields("AL AK AZ AR CA CO CT DE DC FL GA HI ID IL IN IA KS KY LA ME MD MA MI MN MS MO MT NE NV NH NJ NM NY NC ND OH OK OR PA RI SC SD TN TX UT VT VA WA WV WI WY") {
		m[strings.ToLower(s)] = true
	}
	return m
}()

// USStateInName returns the US state (two capital letters, DC included) that the host name
// writes next to the US city city, or "" when it names no state or more than one. A US city name
// that exists in several states (Burlington VT, Burlington NC) is otherwise placed in the most
// populous namesake, so a state in the name of the router or customer host is the better
// evidence. The state is read in two ways, both on the labels before the registered domain
// (the last two labels), so a state-like word of the domain never counts:
//   - a CLLI-like token of 6 or 8 letters: 4 letters that are an in-order part of the city
//     (the first letter the city's own), then the state code (brlnvt, brlnvtxa);
//   - the city (or its first 4 or more letters) as the last token of a label, when the next
//     label is exactly a state code (burlington.vt, xe-0-burl.vt).
//
// A token that is just the city's own name (austin, which looks like a code with IN) is a word,
// not a code. Only these forms were seen and measured (RIPE Atlas, 7 Dec 2026 bench layers); a
// state code in the same label as the city (dallas-ar1) is not read: there a two-letter token is
// often a router role (ar, co, ne), not a state. The function reads no data and does no I/O.
func USStateInName(city, name string) string {
	name = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(name)), ".")
	labels := strings.Split(name, ".")
	if len(labels) < 3 {
		return ""
	}
	labels = labels[:len(labels)-2]
	var letters []byte
	for _, r := range strings.ToLower(city) {
		if r >= 'a' && r <= 'z' {
			letters = append(letters, byte(r))
		}
	}
	if len(letters) == 0 {
		return ""
	}
	s := string(letters)
	found := ""
	multiple := false
	add := func(state string) {
		switch found {
		case "", state:
			found = state
		default:
			multiple = true
		}
	}
	for i, label := range labels {
		tokens := letterRuns(label)
		for j, t := range tokens {
			// A CLLI-like code: 4 letters of the city, the state, and for 8 letters the building.
			if (len(t) == 6 || len(t) == 8) && t != s && usStateCodes[t[4:6]] && abbreviates(s, t[:4]) {
				add(t[4:6])
			}
			// The city at the end of its label, then a label that is exactly a state code.
			if j == len(tokens)-1 && i+1 < len(labels) && (t == s || (len(t) >= 4 && strings.HasPrefix(s, t))) && usStateCodes[labels[i+1]] {
				add(labels[i+1])
			}
		}
	}
	if multiple {
		return ""
	}
	return strings.ToUpper(found)
}

// letterRuns cuts s into its maximal runs of the letters a-z (digits and hyphens separate them).
func letterRuns(s string) []string {
	var out []string
	start := -1
	for i := 0; i < len(s); i++ {
		if s[i] >= 'a' && s[i] <= 'z' {
			if start < 0 {
				start = i
			}
			continue
		}
		if start >= 0 {
			out = append(out, s[start:i])
			start = -1
		}
	}
	if start >= 0 {
		out = append(out, s[start:])
	}
	return out
}

// abbreviates reports whether the code a is an abbreviation of the city letters s: the same
// first letter, and the other letters of a in s in order.
func abbreviates(s, a string) bool {
	if s == "" || a == "" || s[0] != a[0] {
		return false
	}
	rest := s[1:]
	for k := 1; k < len(a); k++ {
		i := strings.IndexByte(rest, a[k])
		if i < 0 {
			return false
		}
		rest = rest[i+1:]
	}
	return true
}
