package locationfixes

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

var testNow = time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

type m = map[string]any

func browserRow() m {
	return m{"id": "1765800000000-0", "source": "browser", "prefix": "47.1.1.0/24", "own": true,
		"lat": 51.51, "lon": -0.13, "acc": 35, "geo_country": "GB", "geo_city": "London", "asn": 12345,
		"risk": []string{"cloud", "hosting"}, "at": "2026-12-15T11:00:00Z"}
}

func formRow() m {
	return m{"id": "1765800000001-3", "source": "form", "prefix": "47.2.0.0/16", "country": "DE", "city": "Köln",
		"note": "wrong city", "at": "2026-12-15T11:00:00Z"}
}

// with returns a copy of r with the keys set; a nil value removes the key.
func with(r m, kv ...any) m {
	out := m{}
	for k, v := range r {
		out[k] = v
	}
	for i := 0; i < len(kv); i += 2 {
		if kv[i+1] == nil {
			delete(out, kv[i].(string))
		} else {
			out[kv[i].(string)] = kv[i+1]
		}
	}
	return out
}

func pageJSON(more bool, rows ...m) string {
	b, _ := json.Marshal(m{"rows": rows, "more": more})
	return string(b)
}

func TestGoodRows(t *testing.T) {
	p, err := parsePage(strings.NewReader(pageJSON(true, browserRow(), formRow(),
		with(formRow(), "id", "1765800000002-0", "prefix", "47.3.3.0/24", "city", nil, "note", nil),
		with(formRow(), "id", "1765800000003-0", "prefix", "2001:4860::/32", "own", true),
		with(browserRow(), "id", "1765800000004-0", "prefix", "2001:4860:1::/48", "geo_country", nil, "geo_city", nil, "asn", nil, "risk", nil, "lat", 0, "lon", 12.5))), testNow)
	if err != nil {
		t.Fatal(err)
	}
	if p.Total != 5 || len(p.Rows) != 5 || len(p.Bad) != 0 || !p.More || p.LastID != "1765800000004-0" {
		t.Fatalf("%+v", p)
	}
	b := p.Rows[0]
	if b.ID != "1765800000000-0" || b.Source != "browser" || b.Prefix.String() != "47.1.1.0/24" || !b.Own ||
		*b.Lat != 51.51 || *b.Lon != -0.13 || *b.Accuracy != 35 || *b.GeoCountry != "GB" || *b.GeoCity != "London" ||
		*b.ASN != 12345 || len(b.Risk) != 2 || !b.At.Equal(testNow.Add(-time.Hour)) || b.Country != nil || b.City != nil {
		t.Errorf("browser row %+v", b)
	}
	f := p.Rows[1]
	if f.Source != "form" || f.Own || *f.Country != "DE" || *f.City != "Köln" || *f.Note != "wrong city" || f.Lat != nil || f.Accuracy != nil || f.Prefix.Bits() != 16 {
		t.Errorf("form row %+v", f)
	}
	if p.Rows[2].City != nil || p.Rows[2].Note != nil || p.Rows[3].Prefix.Bits() != 32 || p.Rows[4].GeoCountry != nil || p.Rows[4].ASN != nil || p.Rows[4].Risk != nil {
		t.Errorf("optional fields %+v %+v %+v", p.Rows[2], p.Rows[3], p.Rows[4])
	}
}

// The site's flag "unknown" (the risk answer was not a complete "no") is a flag like the others: it
// is accepted, alone or with real flags, in sorted order, and stored as it is.
func TestUnknownRiskFlag(t *testing.T) {
	p, err := parsePage(strings.NewReader(pageJSON(false,
		with(browserRow(), "risk", []string{"unknown"}),
		with(browserRow(), "id", "1765800000001-0", "risk", []string{"hosting", "unknown", "vpn"}),
		with(browserRow(), "id", "1765800000002-0", "risk", []string{"vpn", "unknown"}))), testNow)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Rows) != 2 || len(p.Bad) != 1 || p.Bad[badRisk] != 1 || !slices.Equal(p.Rows[0].Risk, []string{"unknown"}) || !slices.Equal(p.Rows[1].Risk, []string{"hosting", "unknown", "vpn"}) {
		t.Errorf("%+v", p)
	}
}

func TestBadRows(t *testing.T) {
	long := func(n int) string { return strings.Repeat("é", n) }
	cases := []struct {
		name   string
		row    any
		reason string
	}{
		{"not an object", 7, badShape},
		{"wrong type", with(browserRow(), "own", "yes"), badShape},
		{"wrong type lat as string", with(browserRow(), "lat", "51.5"), badPosition},
		{"no id", with(browserRow(), "id", nil), badID},
		{"id without seq", with(browserRow(), "id", "1765800000000"), badID},
		{"id too long", with(browserRow(), "id", "1234567890123456-0"), badID},
		{"id seq too long", with(browserRow(), "id", "1-12345678901"), badID},
		{"id letters", with(browserRow(), "id", "a-b"), badID},
		{"source", with(browserRow(), "source", "api"), badSource},
		{"no source", with(browserRow(), "source", nil), badSource},
		{"no prefix", with(browserRow(), "prefix", nil), badPrefix},
		{"prefix not a prefix", with(browserRow(), "prefix", "47.1.1.1"), badPrefix},
		{"prefix not masked", with(browserRow(), "prefix", "47.1.1.5/24"), badPrefix},
		{"prefix not canonical", with(formRow(), "prefix", "2001:DB8::/32"), badPrefix},
		{"prefix non public", with(formRow(), "prefix", "10.1.0.0/16"), badPrefix},
		{"prefix mapped", with(formRow(), "prefix", "::ffff:47.1.0.0/112"), badPrefix},
		{"prefix zone", with(formRow(), "prefix", "fe80::%eth0/64"), badPrefix},
		{"v4 too short", with(formRow(), "prefix", "47.0.0.0/7"), badPrefix},
		{"v4 too long", with(formRow(), "prefix", "47.1.1.0/25"), badPrefix},
		{"v6 too short", with(formRow(), "prefix", "2000::/18"), badPrefix},
		{"v6 too long", with(formRow(), "prefix", "2001:4860:1:2::/64"), badPrefix},
		{"browser /16", with(browserRow(), "prefix", "47.1.0.0/16"), badPrefix},
		{"browser v6 /32", with(browserRow(), "prefix", "2001:4860::/32"), badPrefix},
		{"browser not own", with(browserRow(), "own", false), badFields},
		{"browser own missing", with(browserRow(), "own", nil), badFields},
		{"browser no lat", with(browserRow(), "lat", nil), badFields},
		{"browser no lon", with(browserRow(), "lon", nil), badFields},
		{"browser no acc", with(browserRow(), "acc", nil), badFields},
		{"browser country", with(browserRow(), "country", "GB"), badFields},
		{"browser city", with(browserRow(), "city", "London"), badFields},
		{"browser note", with(browserRow(), "note", "x"), badFields},
		{"form no country", with(formRow(), "country", nil), badFields},
		{"form lat", with(formRow(), "lat", 1.5), badFields},
		{"form lon", with(formRow(), "lon", 1.5), badFields},
		{"form acc", with(formRow(), "acc", 10), badFields},
		{"lat 91", with(browserRow(), "lat", 91), badPosition},
		{"lat -90.01", with(browserRow(), "lat", -90.01), badPosition},
		{"lon 180.01", with(browserRow(), "lon", 180.01), badPosition},
		{"lat 3 decimals", with(browserRow(), "lat", 51.511), badPosition},
		{"lat exponent", with(browserRow(), "lat", json.RawMessage("1e1")), badPosition},
		{"zero zero", with(browserRow(), "lat", 0, "lon", 0), badPosition},
		{"acc 0", with(browserRow(), "acc", 0), badPosition},
		{"acc 100001", with(browserRow(), "acc", 100001), badPosition},
		{"acc fraction", with(browserRow(), "acc", 10.5), badPosition},
		{"acc negative", with(browserRow(), "acc", -1), badPosition},
		{"country lower", with(formRow(), "country", "de"), badCountry},
		{"country three", with(formRow(), "country", "DEU"), badCountry},
		{"country digits", with(formRow(), "country", "D1"), badCountry},
		{"geo country", with(browserRow(), "geo_country", "gb"), badCountry},
		{"city 81 runes", with(formRow(), "city", long(81)), badText},
		{"note 201 runes", with(formRow(), "note", long(201)), badText},
		{"geo city 201 runes", with(browserRow(), "geo_city", long(201)), badText},
		{"city control", with(formRow(), "city", "a\x01b"), badText},
		{"city newline", with(formRow(), "city", "a\nb"), badText},
		{"note tab", with(formRow(), "note", "a\tb"), badText},
		{"city bad utf8", json.RawMessage("{\"id\":\"1-1\",\"source\":\"form\",\"prefix\":\"47.2.0.0/16\",\"country\":\"DE\",\"city\":\"a\xffb\",\"at\":\"2026-12-15T11:00:00Z\"}"), badText},
		{"city ipv4", with(formRow(), "city", "see 203.0.113.5"), badAddress},
		{"city ipv4 glued after", with(formRow(), "city", "IP:203.0.113.5"), badAddress},
		{"note ipv4 with port", with(formRow(), "note", "203.0.113.5:8080"), badAddress},
		{"note ipv4 glued before", with(formRow(), "note", "cafe203.0.113.5"), badAddress},
		{"geo city ipv4", with(browserRow(), "geo_city", "x1.2.3.4y"), badAddress},
		{"note ipv6 bracketed", with(formRow(), "note", "[2001:db8::1]:443"), badAddress},
		{"note ipv6", with(formRow(), "note", "my ip is 2001:db8::1."), badAddress},
		{"city ipv6 glued", with(formRow(), "city", "cafe2001:db8:0:0:0:0:0:1"), badAddress},
		{"city ipv6 short", with(formRow(), "city", "x::1"), badAddress},
		{"note ipv4 mapped", with(formRow(), "note", "::ffff:1.2.3.4"), badAddress},
		{"city zero width space", with(formRow(), "city", "Ko\u200bln"), badAddress},
		{"note bidi override", with(formRow(), "note", "a\u202eb"), badAddress},
		{"note soft hyphen", with(formRow(), "note", "a\u00adb"), badAddress},
		{"id only row", m{"id": "1765800000009-0"}, badSource},
		{"asn 0", with(browserRow(), "asn", 0), badASN},
		{"asn too big", with(browserRow(), "asn", 4294967296), badASN},
		{"asn fraction", with(browserRow(), "asn", 1.5), badASN},
		{"asn string", with(browserRow(), "asn", "12"), badASN},
		{"risk 17", with(browserRow(), "risk", []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k", "l", "m", "n", "o", "p", "q"}), badRisk},
		{"risk upper", with(browserRow(), "risk", []string{"Tor"}), badRisk},
		{"risk digit", with(browserRow(), "risk", []string{"tor2"}), badRisk},
		{"risk long", with(browserRow(), "risk", []string{strings.Repeat("a", 33)}), badRisk},
		{"risk empty", with(browserRow(), "risk", []string{""}), badRisk},
		{"risk unsorted", with(browserRow(), "risk", []string{"vpn", "tor"}), badRisk},
		{"risk duplicate", with(browserRow(), "risk", []string{"tor", "tor"}), badRisk},
		{"no at", with(browserRow(), "at", nil), badTime},
		{"at not a time", with(browserRow(), "at", "yesterday"), badTime},
		{"at in two days", with(browserRow(), "at", "2026-12-17T12:00:00Z"), badTime},
	}
	for _, c := range cases {
		b, err := json.Marshal(c.row)
		if err != nil {
			t.Fatal(err)
		}
		p, err := parsePage(strings.NewReader(`{"rows":[`+string(b)+`],"more":false}`), testNow)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if len(p.Rows) != 0 || p.Total != 1 || p.Bad[c.reason] != 1 || len(p.Bad) != 1 {
			t.Errorf("%s: rows %d bad %v, want reason %q", c.name, len(p.Rows), p.Bad, c.reason)
		}
	}
}

func TestLimitsAreInclusive(t *testing.T) {
	edge := []m{
		with(formRow(), "prefix", "8.0.0.0/8"),
		with(formRow(), "prefix", "47.1.1.0/24"),
		with(formRow(), "prefix", "2001:4000::/19"),
		with(formRow(), "prefix", "2001:4860:1::/48", "city", strings.Repeat("é", 80), "note", strings.Repeat("é", 200)),
		with(browserRow(), "lat", 90, "lon", 180, "acc", 100000, "asn", 4294967295, "geo_city", strings.Repeat("é", 200)),
		with(browserRow(), "lat", -90, "lon", -180, "acc", 1, "asn", 1),
		with(browserRow(), "at", "2026-12-16T12:00:00Z"),
		with(browserRow(), "risk", []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k", "l", "m", "n", "o", "p"}),
	}
	p, err := parsePage(strings.NewReader(pageJSON(false, edge...)), testNow)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Rows) != len(edge) {
		t.Errorf("good %d of %d, bad %v", len(p.Rows), len(edge), p.Bad)
	}
}

func TestPageShape(t *testing.T) {
	for name, body := range map[string]string{
		"html":          `<html>`,
		"array":         `[]`,
		"no rows":       `{"more":false}`,
		"no more":       `{"rows":[]}`,
		"rows not list": `{"rows":{},"more":false}`,
		"more not bool": `{"rows":[],"more":"no"}`,
		"truncated":     `{"rows":[{"id":"1-1"`,
		"empty":         ``,
	} {
		if _, err := parsePage(strings.NewReader(body), testNow); !errors.Is(err, errNotPage) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	// unknown keys are ignored, a row without an id still counts as bad and gives no LastID
	p, err := parsePage(strings.NewReader(`{"x":[1,{"y":2}],"rows":[{"source":"form"}],"more":true}`), testNow)
	if err != nil || p.Total != 1 || p.Bad[badID] != 1 || p.LastID != "" || !p.More {
		t.Errorf("%+v %v", p, err)
	}
}

func TestTooManyRows(t *testing.T) {
	row := `{"id":"1-1"},`
	body := `{"rows":[` + strings.Repeat(row, maxRows) + `{"id":"1-1"}],"more":false}`
	if _, err := parsePage(strings.NewReader(body), testNow); !errors.Is(err, errTooMany) {
		t.Errorf("5001 rows: %v", err)
	}
	body = `{"rows":[` + strings.Repeat(row, maxRows-1) + `{"id":"1-1"}],"more":false}`
	p, err := parsePage(strings.NewReader(body), testNow)
	if err != nil || p.Total != maxRows || p.Bad[badSource] != maxRows {
		t.Errorf("5000 rows: %v %+v", err, p)
	}
}

// A bad row is never echoed: the counts hold reasons only.
func TestBadRowsAreNotEchoed(t *testing.T) {
	p, _ := parsePage(strings.NewReader(pageJSON(false, with(formRow(), "prefix", "47.9.9.0/25"), with(formRow(), "city", "a\x01SECRETCITY"))), testNow)
	if s := fmt.Sprint(p.Bad); strings.Contains(s, "47.9.9") || strings.Contains(s, "SECRET") {
		t.Error(s)
	}
}

// Texts that look a little like addresses but are not stay good.
func TestAddressLikeTextsAreFine(t *testing.T) {
	var rows []m
	for i, text := range []string{"Km 12.5", "Room 12:30", "St. Petersburg", "Route 66, 1.5 km", "A1.2.3 wing", "Al-Ain", "12:30:45", "Añasco", "a:b:c"} {
		rows = append(rows, with(formRow(), "id", fmt.Sprintf("%d-0", 100+i), "note", text, "city", text))
	}
	p, err := parsePage(strings.NewReader(pageJSON(false, rows...)), testNow)
	if err != nil || len(p.Rows) != len(rows) {
		t.Errorf("good %d of %d, bad %v, %v", len(p.Rows), len(rows), p.Bad, err)
	}
}
