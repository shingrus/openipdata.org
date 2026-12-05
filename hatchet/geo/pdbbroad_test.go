package geo

import (
	"encoding/csv"
	"strings"
	"testing"
)

func TestDropBroadV4(t *testing.T) {
	rows := []prefixRow{
		{prefix: "10.0.0.0/8", code: "DE", city: "Berlin"},
		{prefix: "10.0.0.0/15", code: "DE", city: "Berlin"},
		{prefix: "10.1.0.0/16", code: "DE", city: "Berlin"},
		{prefix: "10.2.3.0/24", code: "DE", city: "Berlin"},
		{prefix: "2a00::/32", code: "DE", city: "Berlin"},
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
