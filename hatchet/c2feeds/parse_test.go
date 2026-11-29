package c2feeds

import (
	"errors"
	"net/netip"
	"os"
	"strings"
	"testing"
	"time"
)

var now = time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)

func byAddr(f *Feed) map[string]Row {
	m := map[string]Row{}
	for _, r := range f.Rows {
		m[r.Addr.String()] = r
	}
	return m
}

// The samples are rows of the live files of 2026-11-29.
func TestParseViriBackLiveSample(t *testing.T) {
	b, err := os.ReadFile("testdata/viriback-sample.csv")
	if err != nil {
		t.Fatal(err)
	}
	f, err := parseViriBack(strings.NewReader(string(b)), now)
	if err != nil {
		t.Fatal(err)
	}
	m := byAddr(f)
	if len(m) != 9 || len(f.Bad) != 0 {
		t.Fatalf("rows %d bad %v", len(m), f.Bad)
	}
	if r := m["111.68.15.221"]; r.Family != "Supershell" || !r.Seen.Equal(time.Date(2026, 11, 19, 0, 0, 0, 0, time.UTC)) || r.Source != SourceViriBack {
		t.Errorf("row: %+v", r)
	}
	if r := m["95.213.204.53"]; !r.Seen.Equal(time.Date(2019, 6, 1, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("old row: %+v", r)
	}
}

func TestParseViriBackRules(t *testing.T) {
	in := strings.Join([]string{
		"Family,URL,IP,FirstSeen",
		"Pony,http://a.example/x,45.1.1.1,01-11-2026",
		"Zeus,http://a.example/y,45.1.1.1,05-11-2026",          // newer wins with its family
		`Lokibot,"http://b.example/a,b,c",45.1.1.2,10-11-2026`, // a quoted URL with commas
		"Lokibot,http://b.example/a,b,c,45.1.1.7,10-11-2026",   // an unquoted one is a bad row
		"Bad<Family>,http://c.example/,45.1.1.3,10-11-2026",    // family dropped, row kept
		"Mirai,http://d.example/,45.1.1.4,31-12-2026",          // future: now
		"X,http://e.example/,10.0.0.1,01-11-2026",
		"X,http://e.example/,nonsense,01-11-2026",
		"X,http://e.example/,45.1.1.5,2026-11-01",
		"short,row",
		"X,http://" + strings.Repeat("a", maxViriLine) + "/,45.1.1.6,01-11-2026",
		"X,http://f.example/,2a00:1::5,01-11-2026",
		"",
	}, "\n")
	f, err := parseViriBack(strings.NewReader(in), now)
	if err != nil {
		t.Fatal(err)
	}
	m := byAddr(f)
	if m["45.1.1.1"].Family != "Zeus" || !m["45.1.1.1"].Seen.Equal(time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("newest: %+v", m["45.1.1.1"])
	}
	if m["45.1.1.2"].Family != "Lokibot" {
		t.Errorf("comma URL: %+v", m["45.1.1.2"])
	}
	if r, ok := m["45.1.1.3"]; !ok || r.Family != "" {
		t.Errorf("bad family: %+v %v", r, ok)
	}
	if !m["45.1.1.4"].Seen.Equal(now) {
		t.Errorf("future date: %+v", m["45.1.1.4"])
	}
	if _, ok := m["2a00:1::5"]; !ok || len(m) != 5 {
		t.Errorf("rows: %v", m)
	}
	for k, want := range map[string]int{"not_public": 1, "address": 1, "date": 1, "fields": 2, "too_long": 1} {
		if f.Bad[k] != want {
			t.Errorf("bad[%s] = %d (%v)", k, f.Bad[k], f.Bad)
		}
	}
}

func TestParseViriBackUnusable(t *testing.T) {
	for name, in := range map[string]string{
		"empty": "", "html": "<html>\n<body>\n", "wrong header": "a,b,c,d\nX,u,45.1.1.1,01-11-2026\n", "a column missing": "Family,URL,IP\nX,u,45.1.1.1\n",
		"no valid row": "Family,URL,IP,FirstSeen\nX,u,10.0.0.1,01-11-2026\n", "header only": "Family,URL,IP,FirstSeen\n",
	} {
		if _, err := parseViriBack(strings.NewReader(in), now); !errors.Is(err, errNotFeed) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := parseViriBack(strings.NewReader("Family,URL,IP,FirstSeen\n"+strings.Repeat("\n", maxLines+1)), now); !errors.Is(err, errNotFeed) {
		t.Errorf("too many lines: %v", err)
	}
}

func TestParseC2Intel(t *testing.T) {
	b, err := os.ReadFile("testdata/c2intel-sample.csv")
	if err != nil {
		t.Fatal(err)
	}
	f, err := parseC2Intel(strings.NewReader(string(b)), now)
	if err != nil {
		t.Fatal(err)
	}
	m := byAddr(f)
	if len(m) != 3 || m["1.117.74.144"].Family != "Cobalt Strike" || !m["1.117.74.144"].Seen.Equal(now) || m["1.117.74.144"].Source != SourceC2Intel {
		t.Errorf("sample: %+v", m)
	}
	in := "#ip,ioc\n45.1.1.1,Possible Cobaltstrike C2 IP\n45.1.1.1,Something else\n45.1.1.2,Something else\n45.1.1.3\n10.0.0.1,x\nnope,x\n" + strings.Repeat("1", maxC2Line+1) + "\n"
	f, err = parseC2Intel(strings.NewReader(in), now)
	if err != nil {
		t.Fatal(err)
	}
	m = byAddr(f)
	if m["45.1.1.1"].Family != "Cobalt Strike" || m["45.1.1.2"].Family != "" || m["45.1.1.3"].Addr != netip.MustParseAddr("45.1.1.3") || len(m) != 3 {
		t.Errorf("rows: %+v", m)
	}
	for k, want := range map[string]int{"not_public": 1, "address": 1, "too_long": 1} {
		if f.Bad[k] != want {
			t.Errorf("bad[%s] = %d (%v)", k, f.Bad[k], f.Bad)
		}
	}
	for _, in := range []string{"", "<html>", "#ip,ioc\n", "#ip,ioc\n10.0.0.1,x\n"} {
		if _, err := parseC2Intel(strings.NewReader(in), now); !errors.Is(err, errNotFeed) {
			t.Errorf("%q: %v", in, err)
		}
	}
}

func TestParseViriBackHeaderByName(t *testing.T) {
	// a BOM, other column order and an added column do not break it
	in := "\ufeffIP,Notes,FirstSeen,Family,URL\n45.1.1.1,n,05-11-2026,Pony,http://x.example/\n45.1.1.2,n,06-11-2026,Zeus\n"
	f, err := parseViriBack(strings.NewReader(in), now)
	if err != nil {
		t.Fatal(err)
	}
	m := byAddr(f)
	if len(m) != 1 || m["45.1.1.1"].Family != "Pony" || !m["45.1.1.1"].Seen.Equal(time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)) || f.Bad["fields"] != 1 {
		t.Errorf("rows %v bad %v", m, f.Bad)
	}
}
