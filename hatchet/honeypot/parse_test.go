package honeypot

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

var testNow = time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)

func TestParseFeed(t *testing.T) {
	body := `{"version":3,"other":{"x":[1,2]},"counts":[
	 {"ip":"47.1.1.1","hits":5,"lastSeen":"2026-11-29T10:00:00Z","firstSeen":"2026-11-20T10:00:00Z","paths":["/.env","/wp-login.php","/.env"]},
	 {"ip":"47.1.1.2","hits":"7","lastSeen":"2026-11-29T10:00:00+02:00"},
	 {"ip":"47.1.1.2","hits":1,"lastSeen":"2026-11-29T11:00:00Z","firstSeen":"2026-11-01T00:00:00Z","paths":["/a"]},
	 {"ip":"::ffff:47.1.1.3","hits":1,"lastSeen":"2026-11-29T10:00:00Z","firstSeen":"2026-12-01T00:00:00Z"},
	 {"ip":"10.0.0.1","hits":1,"lastSeen":"2026-11-29T10:00:00Z"},
	 {"ip":"nonsense","hits":1,"lastSeen":"2026-11-29T10:00:00Z"},
	 {"ip":"47.1.1.4","hits":0,"lastSeen":"2026-11-29T10:00:00Z"},
	 {"ip":"47.1.1.4","hits":1000000001,"lastSeen":"2026-11-29T10:00:00Z"},
	 {"ip":"47.1.1.4","hits":1.5,"lastSeen":"2026-11-29T10:00:00Z"},
	 {"ip":"47.1.1.4","hits":"x","lastSeen":"2026-11-29T10:00:00Z"},
	 {"ip":"47.1.1.4","hits":1,"lastSeen":"yesterday"},
	 {"ip":"47.1.1.4","hits":1,"lastSeen":"2026-11-30T13:00:00Z"},
	 {"ip":"47.1.1.4","hits":1,"lastSeen":"2026-11-29T10:00:00Z","firstSeen":"soon"},
	 {"ip":"47.1.1.4","hits":1,"lastSeen":"2026-11-29T10:00:00Z","paths":["no-slash"]},
	 {"ip":"47.1.1.4","hits":1,"lastSeen":"2026-11-29T10:00:00Z","paths":["/` + strings.Repeat("a", 64) + `"]},
	 {"ip":"47.1.1.4","hits":1,"lastSeen":"2026-11-29T10:00:00Z","paths":["/café"]},
	 {"ip":"47.1.1.4","hits":1,"lastSeen":"2026-11-29T10:00:00Z","paths":[1]},
	 {"ip":"47.1.1.4","hits":1,"lastSeen":"2026-11-29T10:00:00Z","paths":"/a"},
	 {"ip":"47.1.1.4","hits":1,"lastSeen":"2026-11-29T10:00:00Z","paths":["/1","/2","/3","/4","/5","/6","/7","/8","/9","/10","/11","/12","/13","/14","/15","/16","/17"]},
	 {"ip":"2001:4860:1:2::/64","hits":2,"lastSeen":"2026-11-29T10:00:00Z"},
	 {"ip":"2001:4860:1:3:aaaa::/64","hits":3,"lastSeen":"2026-11-29T10:00:00Z"},
	 {"ip":"2001:4860:1:2::5","hits":1,"lastSeen":"2026-11-29T10:00:00Z"},
	 {"ip":"2001:4860:1::/48","hits":1,"lastSeen":"2026-11-29T10:00:00Z"},
	 {"ip":"47.1.0.0/24","hits":1,"lastSeen":"2026-11-29T10:00:00Z"},
	 {"ip":"fd00:1:2:3::/64","hits":1,"lastSeen":"2026-11-29T10:00:00Z"},
	 7,
	 {"ip":1,"hits":1,"lastSeen":"2026-11-29T10:00:00Z"}
	]}`
	res, err := parseFeed(strings.NewReader(body), testNow)
	if err != nil {
		t.Fatal(err)
	}
	if res.Entries != 27 || res.Bad != 20 || len(res.Rows) != 6 {
		t.Fatalf("entries %d bad %d rows %d", res.Entries, res.Bad, len(res.Rows))
	}
	r1, r2, r3 := res.Rows[0], res.Rows[1], res.Rows[2]
	// a /64 is masked and kept as a prefix; an address of it from the same feed stays a separate row
	if res.Rows[3].Prefix.String() != "2001:4860:1:2::/64" || res.Rows[4].Prefix.String() != "2001:4860:1:2::5/128" || res.Rows[5].Prefix.String() != "2001:4860:1:3::/64" {
		t.Errorf("v6 rows %v %v %v", res.Rows[3].Prefix, res.Rows[4].Prefix, res.Rows[5].Prefix)
	}
	if r1.Prefix.Addr().String() != "47.1.1.1" || r1.Hits != 5 || len(r1.Paths) != 2 || r1.FirstSeen.Day() != 20 {
		t.Errorf("r1 %+v", r1)
	}
	// the same address twice: hits summed, paths unioned, first = earliest, last = latest
	if r2.Prefix.Addr().String() != "47.1.1.2" || r2.Hits != 8 || len(r2.Paths) != 0 || r2.FirstSeen.Month() != 11 || r2.FirstSeen.Day() != 1 || r2.LastSeen.Hour() != 11 {
		t.Errorf("r2 %+v", r2)
	}
	// IPv4-mapped is the IPv4 address; firstSeen after lastSeen is lastSeen
	if r3.Prefix.Addr().String() != "47.1.1.3" || !r3.FirstSeen.Equal(r3.LastSeen) {
		t.Errorf("r3 %+v", r3)
	}
}

func TestParseFeedNotAFeed(t *testing.T) {
	for _, body := range []string{"", "<html>", "[]", `{"x":1}`, `{"counts":[{"ip":`, `{"counts":5}`} {
		if _, err := parseFeed(strings.NewReader(body), testNow); !errors.Is(err, errNotFeed) {
			t.Errorf("%q: %v", body, err)
		}
	}
}

func TestParseFeedTooMany(t *testing.T) {
	var b strings.Builder
	b.WriteString(`{"counts":[`)
	for i := 0; i <= maxEntries; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"ip":"47.%d.%d.1","hits":1,"lastSeen":"2026-11-29T10:00:00Z"}`, i/250%250, i%250)
	}
	b.WriteString(`]}`)
	if _, err := parseFeed(strings.NewReader(b.String()), testNow); !errors.Is(err, errTooMany) {
		t.Errorf("err = %v", err)
	}
}

func TestParseFeeds(t *testing.T) {
	specs, reasons := parseFeeds(" https://A.example/x|tok , http://b.example/y ,http://c.example/z|tok, ftp://d.example/, https://u:p@e.example/, ,https://f.example:8443/q?k=1")
	want := []string{"", "", "token over plain http", "invalid entry", "invalid entry", ""}
	if len(reasons) != len(want) {
		t.Fatalf("reasons %v", reasons)
	}
	for i := range want {
		if reasons[i] != want[i] {
			t.Errorf("entry %d: %q, want %q", i, reasons[i], want[i])
		}
	}
	if specs[0].source != "a.example" || specs[0].token != "tok" || specs[1].token != "" || specs[5].source != "f.example:8443" {
		t.Errorf("specs %+v", specs)
	}
	if s, _ := parseFeeds(" , "); len(s) != 0 {
		t.Error("empty setting gave feeds")
	}
}

// the answer of the site's honeypot API: trap kinds in "paths"
func TestParseFeedTrapKinds(t *testing.T) {
	body := `{"window":"30d","generated":"2026-11-29T11:00:00Z","counts":[
	 {"ip":"47.1.1.1","hits":5,"firstSeen":"2026-11-20T10:00:00Z","lastSeen":"2026-11-29T10:00:00Z","paths":["env","vcs","wordpress"]},
	 {"ip":"2001:4860:1:2::/64","hits":"2","lastSeen":"2026-11-29T10:00:00Z","paths":["secrets"]},
	 {"ip":"47.1.1.2","hits":1,"lastSeen":"2026-11-29T10:00:00Z","paths":["Env"]},
	 {"ip":"47.1.1.3","hits":1,"lastSeen":"2026-11-29T10:00:00Z","paths":["toolongkindnamehere"]},
	 {"ip":"47.1.1.4","hits":1,"lastSeen":"2026-11-29T10:00:00Z","paths":["env","/.env"]}
	]}`
	res, err := parseFeed(strings.NewReader(body), testNow)
	if err != nil || res.Entries != 5 || res.Bad != 2 || len(res.Rows) != 3 {
		t.Fatalf("%+v %v", res, err)
	}
	if got := strings.Join(res.Rows[0].Paths, ","); got != "env,vcs,wordpress" {
		t.Errorf("paths %q", got)
	}
	if got := strings.Join(res.Rows[1].Paths, ","); got != "env" {
		t.Errorf("mixed paths %q", got)
	}
}
