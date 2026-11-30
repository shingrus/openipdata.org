package rdns

import "testing"

// withFixes changes the package-level codeFixes table: tests that use it must not run in parallel.
func withFixes(t *testing.T, m map[string][2]string) {
	old := codeFixes
	codeFixes = m
	t.Cleanup(func() { codeFixes = old })
}

func TestCodeFixesOverrideEveryRuleKind(t *testing.T) {
	withFixes(t, map[string][2]string{"fix.net sntcca": {"US", "Santa Clara"}})
	rows := []cityRuleRow{
		{Domain: "fix.net", Pattern: `^a\.([a-z]+)\.fix\.net$`, PlacesJSON: `{"sntcca":["US","Santa Clarita"],"lsanca":["US","Los Angeles"]}`, Status: "candidate", Rank: 4, Origin: "llm"},
		{Domain: "fix.net", Pattern: `^b\.([a-z]+)\.fix\.net$`, PlacesJSON: `{"sntcca":["US","Santa Clarita"]}`, Status: "candidate", Rank: 1, Origin: "learned"},
		{Domain: "fix.net", Pattern: `^c\.([a-z]+)\.([a-z]+)\.fix\.net$`, PlacesJSON: `{"sntcca,x":["US","Santa Clarita"]}`, Status: "candidate", Rank: 1, Hoiho: true, Origin: "hoiho"},
		{Domain: "fix.net", Pattern: `^d\.([a-z]+)\.fix\.net$`, PlacesJSON: `{"sntcca":["US","Santa Clarita"]}`, Status: "candidate", Rank: 1, Hoiho: true, Origin: "hoiho"},
		{Domain: "other.net", Pattern: `^a\.([a-z]+)\.other\.net$`, PlacesJSON: `{"sntcca":["US","Santa Clarita"]}`, Status: "candidate", Rank: 1, Origin: "learned"},
	}
	rules, _ := compileCityRules(rows)
	idx := indexCityRules(rules)
	for _, tc := range []struct{ ptr, city string }{
		{"a.sntcca.fix.net", "Santa Clara"},
		{"a.lsanca.fix.net", "Los Angeles"},
		{"b.sntcca.fix.net", "Santa Clara"},
		{"d.sntcca.fix.net", "Santa Clara"},
		{"c.sntcca.x.fix.net", "Santa Clarita"}, // key "sntcca,x" is not the fixed token
		{"a.sntcca.other.net", "Santa Clarita"},
	} {
		c, ok := firstCityRuleMatch(idx, tc.ptr)
		if !ok || c.City != tc.city {
			t.Errorf("%s = %+v %v, want %s", tc.ptr, c, ok, tc.city)
		}
	}
}

func TestCodeFixesHashFollowsTheTable(t *testing.T) {
	withFixes(t, map[string][2]string{})
	empty := codeFixesHash()
	codeFixes["a.net x"] = [2]string{"US", "A"}
	one := codeFixesHash()
	codeFixes["a.net x"] = [2]string{"US", "B"}
	if empty == one || one == codeFixesHash() {
		t.Fatal("hash does not change with the table")
	}
}
