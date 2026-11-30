package rdnsrules

import (
	"fmt"
	"testing"
)

// This test changes the package-level roleTokens table, so it must not run in parallel.
func TestFdrIsARoleToken(t *testing.T) {
	if !roleTokens["fdr"] {
		t.Fatal("fdr is not a role token")
	}
	dict := Dictionaries{"geonames": {"fdr": {Country: "US", City: "Frederick"}, "plan": {Country: "US", City: "Plano"}}}
	var names []Name
	for i := 1; i <= 6; i++ {
		names = append(names, Name{IP: fmt.Sprintf("192.0.2.%d", i), PTR: fmt.Sprintf("47-1-1-%d.%s0%d.tx.ip.frontiernet.net", i, []string{"fdr", "plan"}[i%2], i), Country: "US"})
	}
	if c, ok := learnDomain("frontiernet.net", names, dict); ok {
		t.Fatalf("fdr decoded: %+v", c)
	}
	// The same names do give a rule when fdr is not a role token: the test sees the difference.
	delete(roleTokens, "fdr")
	defer func() { roleTokens["fdr"] = true }()
	if _, ok := learnDomain("frontiernet.net", names, dict); !ok {
		t.Fatal("test names give no rule even without the stop list")
	}
}
