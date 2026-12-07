package geo

import (
	"strings"
	"testing"
)

// -pockets is passed in every geo build that has both layers, and only then.
func TestGeoArgsPockets(t *testing.T) {
	p := &Pipeline{DataDir: t.TempDir()}
	touchLayers(t, p, RIRLayer, PDBLayer, WhoisTextLayer)
	join := func(replace map[string]string) string {
		got, err := p.geoArgs("o.mmdb", replace)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(got, " ")
	}
	want := " -kosovo -pockets " + PDBLayer + ":" + WhoisTextLayer + " "
	if got := join(nil); !strings.Contains(got, want) {
		t.Errorf("both layers:\n%s", got)
	}
	// A layer left out (the holdout build) drops the flag.
	if got := join(map[string]string{WhoisTextLayer: ""}); strings.Contains(got, "-pockets") {
		t.Errorf("whois text left out:\n%s", got)
	}
	if got := join(map[string]string{PDBLayer: ""}); strings.Contains(got, "-pockets") {
		t.Errorf("pdb left out:\n%s", got)
	}
}

func TestPocketsSummary(t *testing.T) {
	line := "pockets: " + WhoisTextLayer + " rows split 762 around 700 " + PDBLayer + " /24s"
	if m := pocketsSummary.FindStringSubmatch("x\n" + line + "\ny\n"); m == nil || m[1] != "762" {
		t.Errorf("no match: %v", m)
	}
	if pocketsSummary.MatchString("x pockets: a rows split 1 around 2 b /24s") {
		t.Error("matched inside a line")
	}
}
