package risk

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"openipdata.org/hatchet/schema"
)

// add records the networks whose final type differs from their category's, by every rule, and
// nothing for an unchanged network or one with no type.
func TestTypeChanges(t *testing.T) {
	one := []string{"20.0.0.0/22"}
	for _, c := range []struct {
		name     string
		asn      int64
		category string
		isp      ispSet
		users    usersSet
		want     string // "" = no change recorded
	}{
		{"gateway, hosting category", 22616, "hosting", usersTestISP(), testUsers(nil), "gateway"},
		{"gateway, no category", 13150, "", usersTestISP(), testUsers(nil), "gateway"},
		{"hand hosting, isp category", 199524, "isp", usersTestISP(), testUsers(nil), "hosting"},
		{"hand hosting, hosting category", 199524, "hosting", usersTestISP(), testUsers(nil), ""},
		{"content, business category", 5, "business", usersTestISP(5), testUsers(nil), "hosting"},
		{"PeeringDB ISP, hosting category", 7, "hosting", testISP(7), testUsers(nil), "isp"},
		{"users rule, hosting category", 1, "hosting", usersTestISP(), testUsers(map[int64]int64{1: 20000}), "isp"},
		{"users rule, business category", 1, "business", usersTestISP(), testUsers(map[int64]int64{1: 20000}), "isp"},
		{"unchanged hosting", 901, "hosting", usersTestISP(), testUsers(nil), ""},
		{"unchanged education", 901, "education_research", usersTestISP(), testUsers(nil), ""},
		{"unknown category", 901, "other", usersTestISP(), testUsers(nil), ""},
		{"no category", 901, "", usersTestISP(), testUsers(nil), ""},
	} {
		d := newNetData(c.isp, c.users)
		d.add(c.asn, c.category, one)
		got, ok := d.TypeChanges[c.asn]
		if c.want == "" && (ok || len(d.TypeChanges) != 0) {
			t.Errorf("%s: recorded %v, want nothing", c.name, d.TypeChanges)
		}
		if c.want != "" && got != c.want {
			t.Errorf("%s: recorded %q, want %q", c.name, got, c.want)
		}
	}
}

func TestTypeChangesLine(t *testing.T) {
	if typeChangesLine(nil) != "" || typeChangesLine(map[int64]string{}) != "" {
		t.Error("an empty map gives no line")
	}
	got := typeChangesLine(map[int64]string{22616: "gateway", 13150: "gateway", 9: "isp", 100: "hosting", 7: "hosting", 12: "isp"})
	if want := "#network-types gateway=13150,22616;hosting=7,100;isp=9,12"; got != want {
		t.Errorf("line %q, want %q", got, want)
	}
	big := map[int64]string{}
	for i := int64(1); i <= maxTypeChanges+1; i++ {
		big[i] = "isp"
	}
	if typeChangesLine(big) != "" {
		t.Error("a list above the cap is left out")
	}
	delete(big, 1)
	if typeChangesLine(big) == "" {
		t.Error("a list at the cap is written")
	}
}

func TestWriteInputTypeChangesLine(t *testing.T) {
	dir := t.TempDir()
	rows := []inputRow{{prefix: mustPrefix("1.2.3.4/32"), kind: "tor"}}
	changes := map[int64]string{13150: "gateway", 5: "isp"}
	a := filepath.Join(dir, "a.csv.gz")
	if _, err := writeInput(a, rows, []string{"tor"}, changes); err != nil {
		t.Fatal(err)
	}
	if got, want := readInput(t, a), "#skipped tor\n#network-types gateway=13150;isp=5\nprefix,kind,value\n1.2.3.4/32,tor,\n"; got != want {
		t.Errorf("input %q, want %q", got, want)
	}
	b := filepath.Join(dir, "b.csv.gz")
	if _, err := writeInput(b, rows, nil, changes); err != nil {
		t.Fatal(err)
	}
	if got, want := readInput(t, b), "#network-types gateway=13150;isp=5\nprefix,kind,value\n1.2.3.4/32,tor,\n"; got != want {
		t.Errorf("input %q, want %q", got, want)
	}
}

// The networks cache keeps the whole netData, so the list is the same from the cache.
func TestTypeChangesSurviveCache(t *testing.T) {
	resetCaches()
	t.Cleanup(resetCaches)
	conn, _ := testConn(t)
	ctx := context.Background()
	if err := schema.Ensure(ctx, conn); err != nil {
		t.Fatal(err)
	}
	insertASN(t, conn, 22616, `{"metadata":{"category":"hosting"},"prefixes":{"ipv4":["20.0.0.0/24"]}}`, "now()")
	insertASN(t, conn, 2, `{"metadata":{"category":"isp"},"prefixes":{"ipv4":["20.1.0.0/24"]}}`, "now()")
	d1, cached, err := readNetworksCached(ctx, conn, testNow, noUsers)
	if err != nil || cached || len(d1.TypeChanges) != 1 || d1.TypeChanges[22616] != "gateway" {
		t.Fatalf("first run: cached %v err %v changes %v", cached, err, d1.TypeChanges)
	}
	d2, cached, err := readNetworksCached(ctx, conn, testNow.Add(time.Hour), noUsers)
	if err != nil || !cached || len(d2.TypeChanges) != 1 || d2.TypeChanges[22616] != "gateway" {
		t.Fatalf("second run: cached %v err %v changes %v", cached, err, d2.TypeChanges)
	}
}

func TestParseBuilderNetworkTypeList(t *testing.T) {
	out0 := "wrote x (7 rows, 1 hosting prefixes, 1 tor addresses, 1 exits, 1 vpn prefixes, 1 relay prefixes, 1 botnet addresses, 1 attacker addresses, 1 abuse addresses, 1 connection prefixes, 1 cloud prefixes, 1 bot prefixes, 4 scanner prefixes, 1 unannounced seed blocks, 1 skipped)\n"
	if o, ok := parseBuilderLine(out0 + "network types: 654321 prefixes\nnetwork types: 4400 networks\n"); !ok || o.NetworkTypePrefixes != 654321 || o.NetworkTypeNetworks != 4400 {
		t.Errorf("both lines: %+v %v", o, ok)
	}
	if o, _ := parseBuilderLine(out0); o.NetworkTypeNetworks != 0 {
		t.Errorf("no line: %+v", o)
	}
}
