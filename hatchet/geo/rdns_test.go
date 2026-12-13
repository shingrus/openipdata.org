package geo

import (
	"bytes"
	"encoding/csv"
	"testing"
)

func TestRDNSRow(t *testing.T) {
	ptr := "99-20-244-1.lightspeed.mssnks.sbcglobal.net"
	cases := []struct{ name, scope, country, ptr, want string }{
		{"named US", rdnsNamed, "US", ptr, "1.2.3.0/24,US,US-KS,Mission,\n"},
		{"named non-US", rdnsNamed, "CA", ptr, "1.2.3.0/24,CA,,Mission,\n"},
		{"traced", rdnsTraced, "US", ptr, "1.2.3.0/24,US,,Mission,\n"},
		{"empty ptr", rdnsNamed, "US", "", "1.2.3.0/24,US,,Mission,\n"},
		{"named, any domain", rdnsNamed, "US", "host-1.mission.ks.example.net", "1.2.3.0/24,US,US-KS,Mission,\n"},
		{"named, two states", rdnsNamed, "US", "mssnks.mssntx.example.net", "1.2.3.0/24,US,,Mission,\n"},
		{"traced, any domain", rdnsTraced, "US", "host-1.mission.ks.example.net", "1.2.3.0/24,US,,Mission,\n"},
	}
	for _, c := range cases {
		var b bytes.Buffer
		w := csv.NewWriter(&b)
		rdnsRow(w, c.scope, "1.2.3.0/24", c.country, "Mission", c.ptr)
		w.Flush()
		if b.String() != c.want {
			t.Errorf("%s: got %q, want %q", c.name, b.String(), c.want)
		}
	}
}
