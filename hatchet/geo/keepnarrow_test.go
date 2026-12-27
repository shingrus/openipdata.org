package geo

import (
	"strings"
	"testing"
)

// -keep-narrow is passed in every geo build that has both layers, and only then.
func TestGeoArgsKeepNarrow(t *testing.T) {
	p := &Pipeline{DataDir: t.TempDir()}
	touchLayers(t, p, RIRLayer, PDBLayer, MLabLayer)
	join := func(replace map[string]string) string {
		got, err := p.geoArgs("o.mmdb", replace)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(got, " ")
	}
	want := " -kosovo -keep-narrow 30-pdb.csv.gz:36-mlab.csv.gz:20 "
	if got := join(nil); !strings.Contains(got, want) {
		t.Errorf("both layers:\n%s", got)
	}
	// A layer left out (the holdout build) drops the flag.
	for _, name := range []string{PDBLayer, MLabLayer} {
		if got := join(map[string]string{name: ""}); strings.Contains(got, "-keep-narrow") {
			t.Errorf("%s left out:\n%s", name, got)
		}
	}
}

func TestKeepNarrowSummary(t *testing.T) {
	line := "keep-narrow: " + MLabLayer + " rows kept out 812 of 1865545 for " + PDBLayer + " cities of /20 or longer"
	if m := keepNarrowSummary.FindStringSubmatch("x\n" + line + "\ny\n"); m == nil || m[1] != "812" {
		t.Errorf("no match: %v", m)
	}
	if keepNarrowSummary.MatchString("x " + line) {
		t.Error("matched inside a line")
	}
}
