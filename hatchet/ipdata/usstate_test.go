package ipdata

import "testing"

func TestUSStateInName(t *testing.T) {
	cases := []struct{ name, city, host, want string }{
		// The CLLI-like code of AT&T and Verizon names (ported from the first version of the rule).
		{"mission KS", "Mission", "99-20-244-1.lightspeed.mssnks.sbcglobal.net", "KS"},
		{"fayetteville AR", "Fayetteville", "adsl-1-2-3-4.fyvlar.sbcglobal.net", "AR"},
		{"greenville SC", "Greenville", "1-2-3-4.gnvlsc.swbell.net", "SC"},
		{"washington DC", "Washington", "pool-71-1-2-3.washdc.fios.verizon.net", "DC"},
		{"trailing dot", "Mission", "99-20-244-1.lightspeed.mssnks.sbcglobal.net.", "KS"},
		{"upper case", "MISSION", "99-20-244-1.LIGHTSPEED.MSSNKS.SBCGLOBAL.NET", "KS"},
		{"first letter differs", "Mission", "x.xssnks.sbcglobal.net", ""},
		{"letters out of order", "Mission", "x.mxsnks.sbcglobal.net", ""},
		{"not a state", "Mission", "x.mssnzz.sbcglobal.net", ""},
		{"five letters", "Mission", "x.mssks.sbcglobal.net", ""},
		{"seven letters", "Mission", "x.mssnksx.sbcglobal.net", ""},
		{"city's own name looks like a code", "Austin", "x.austin.sbcglobal.net", ""},
		{"empty name", "Mission", "", ""},
		// The first version only read the AT&T and Verizon domains; any domain counts now.
		{"other domain", "Mission", "x.mssnks.comcast.net", "KS"},

		// The city, then the state.
		{"dotted state", "Burlington", "xe-0.burlington.vt.example.net", "VT"},
		{"city at the end of a longer label", "Burlington", "xe-0-burlington.vt.example.net", "VT"},
		{"short city", "Burlington", "burl.vt.example.net", "VT"},
		{"digits after the city in its label", "Burlington", "burlington-1.vt.example.net", "VT"},
		{"city followed by another word in its label", "Burlington", "burlington-core.vt.example.net", ""},
		{"city of several words", "Salt Lake City", "saltlakecity.ut.example.net", "UT"},
		{"city of several words, code", "Salt Lake City", "ge-1.slkcut.example.net", "UT"},
		{"city without a state next to it", "Burlington", "xe-0.burlington.example.net", ""},
		{"three letters of the city are too few", "Burlington", "bur.vt.example.net", ""},

		// Forms that are not read: a two-letter token in the city's own label is often a router
		// role (ar, co, ne), and the other forms were never seen in the measured names.
		{"state in the same label", "Burlington", "burlington-vt-2.example.net", ""},
		{"role code in the same label", "Jacksonville", "jacksonville-ar1.example.net", ""},
		{"state label with digits", "Burlington", "burl.vt01.example.net", ""},
		{"glued state", "Burlington", "burlingtonvt.example.net", ""},

		// 8-letter codes.
		{"8-letter code", "Mission", "x.mssnks01.example.net", "KS"},
		{"8-letter code, letters for the building", "Mission", "x.mssnksxa.example.net", "KS"},
		{"9-letter token is no code", "Mission", "x.mssnksxab.example.net", ""},

		// More than one state, or none.
		{"two different states", "Mission", "mssnks.mssntx.example.net", ""},
		{"the same state twice", "Burlington", "brlnvt.burlington.vt.example.net", "VT"},
		{"a code and a label that disagree", "Burlington", "brlnnc.burlington.vt.example.net", ""},
		{"state only in the domain labels", "Burlington", "x.burlington.vt.net", ""},
		{"state only in the domain labels, glued", "Burlington", "x.burlingtonvt.net", ""},
		{"fewer than three labels", "Burlington", "burlington.vt", ""},
		{"two labels", "Burlington", "burlingtonvt.net", ""},

		// Empty or odd input.
		{"empty city", "", "x.mssnks.example.net", ""},
		{"city without ASCII letters", "1234", "x.mssnks.example.net", ""},
		{"both empty", "", "", ""},
		{"spaces around", "Mission", "  x.mssnks.example.net.  ", "KS"},
		{"city with accents, dots and hyphens", "St. Louis-Park", "x.stlpmn.example.net", "MN"},
	}
	for _, c := range cases {
		if got := USStateInName(c.city, c.host); got != c.want {
			t.Errorf("%s: USStateInName(%q, %q) = %q, want %q", c.name, c.city, c.host, got, c.want)
		}
	}
}
