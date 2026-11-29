package geo

import (
	"encoding/csv"
	"strings"
	"testing"
)

func TestDropBroadV4(t *testing.T) {
	rows := []prefixRow{
		{"10.0.0.0/8", "DE", "Berlin"},
		{"10.0.0.0/15", "DE", "Berlin"},
		{"10.1.0.0/16", "DE", "Berlin"},
		{"10.2.3.0/24", "DE", "Berlin"},
		{"2a00::/32", "DE", "Berlin"},
	}
	var sb strings.Builder
	w := csv.NewWriter(&sb)
	kept, broad := dropBroadV4(rows, pdbMinBitsV4)
	for _, r := range kept {
		layerRow(w, r.prefix, r.code, r.city)
	}
	w.Flush()
	if broad != 2 || len(kept) != 3 {
		t.Fatalf("kept %d, broad %d", len(kept), broad)
	}
	for _, want := range []string{"10.1.0.0/16", "10.2.3.0/24", "2a00::/32"} {
		if !strings.Contains(sb.String(), want) {
			t.Errorf("missing %s in %s", want, sb.String())
		}
	}
	// Hosting path: no cut.
	kept, broad = dropBroadV4(rows, 0)
	if broad != 0 || len(kept) != 5 {
		t.Fatalf("no cut: kept %d, broad %d", len(kept), broad)
	}
}
