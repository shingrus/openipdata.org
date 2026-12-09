package geo

import (
	"bytes"
	"encoding/csv"
	"testing"
)

func TestCLLIState(t *testing.T) {
	cases := []struct{ city, ptr, want string }{
		{"Mission", "99-20-244-1.lightspeed.mssnks.sbcglobal.net", "KS"},
		{"Fayetteville", "adsl-1-2-3-4.fyvlar.sbcglobal.net", "AR"},
		{"Greenville", "1-2-3-4.gnvlsc.swbell.net", "SC"},
		{"Washington", "pool-71-1-2-3.washdc.fios.verizon.net", "DC"},
		{"Mission", "99-20-244-1.lightspeed.mssnks.sbcglobal.net.", "KS"},
		{"MISSION", "99-20-244-1.LIGHTSPEED.MSSNKS.SBCGLOBAL.NET", "KS"},
		{"Mission", "x.xssnks.sbcglobal.net", ""},
		{"Mission", "x.mxsnks.sbcglobal.net", ""},
		{"Mission", "x.mssnzz.sbcglobal.net", ""},
		{"Mission", "x.mssks.sbcglobal.net", ""},
		{"Mission", "x.mssnksx.sbcglobal.net", ""},
		{"Mission", "x.mssnks.comcast.net", ""},
		{"Austin", "x.austin.sbcglobal.net", ""},
		{"Mission", "", ""},
	}
	for _, c := range cases {
		if got := clliState(c.city, c.ptr); got != c.want {
			t.Errorf("clliState(%q, %q) = %q, want %q", c.city, c.ptr, got, c.want)
		}
	}
}

func TestRDNSRow(t *testing.T) {
	ptr := "99-20-244-1.lightspeed.mssnks.sbcglobal.net"
	cases := []struct{ name, scope, country, ptr, want string }{
		{"named US", rdnsNamed, "US", ptr, "1.2.3.0/24,US,US-KS,Mission,\n"},
		{"named non-US", rdnsNamed, "CA", ptr, "1.2.3.0/24,CA,,Mission,\n"},
		{"traced", rdnsTraced, "US", ptr, "1.2.3.0/24,US,,Mission,\n"},
		{"empty ptr", rdnsNamed, "US", "", "1.2.3.0/24,US,,Mission,\n"},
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
