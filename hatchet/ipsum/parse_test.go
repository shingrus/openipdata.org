package ipsum

import (
	"errors"
	"fmt"
	"net/netip"
	"os"
	"strings"
	"testing"
)

// filler gives n distinct public addresses with 3 lists, so a sample reaches minAddrs.
func filler(n int) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, "60.%d.%d.%d\t3\n", i/65536, i/256%256, i%256)
	}
	return b.String()
}

// The sample is the head and a few lines of the live file of 2026-11-29 (comment lines, then
// "ip<TAB>count").
func TestParseLiveSample(t *testing.T) {
	b, err := os.ReadFile("testdata/ipsum-sample.txt")
	if err != nil {
		t.Fatal(err)
	}
	// alone it is too small to be the file
	if _, err := parseList(strings.NewReader(string(b))); !errors.Is(err, ErrUnusable) {
		t.Fatalf("small sample: %v", err)
	}
	l, err := parseList(strings.NewReader(string(b) + filler(minAddrs)))
	if err != nil {
		t.Fatal(err)
	}
	if l.Addrs[netip.MustParseAddr("193.47.62.153")] != 10 || l.Addrs[netip.MustParseAddr("1.0.164.165")] != 3 || l.Addrs[netip.MustParseAddr("1.12.70.212")] != 0 {
		t.Errorf("counts: %v", l.Addrs[netip.MustParseAddr("193.47.62.153")])
	}
	if len(l.Addrs) != minAddrs+7 || l.BelowMin != 4 || len(l.Bad) != 0 {
		t.Errorf("addrs %d below %d bad %v", len(l.Addrs), l.BelowMin, l.Bad)
	}
}

func TestParseBadLines(t *testing.T) {
	in := strings.Join([]string{
		"# comment", "", "  ",
		"45.1.1.1\t4",
		"45.1.1.1\t7", // repeated: the highest count
		"45.1.1.2 3",  // spaces instead of a tab
		"45.1.1.3\t2", // below the minimum
		"10.0.0.1\t5", // not public
		"2a00:1::5\t5",
		"::ffff:45.1.1.9\t5", // mapped: IPv4
		"nonsense\t5", "45.1.1.4", "45.1.1.5\tx", "45.1.1.6\t0", "45.1.1.7\t100", "45.1.1.8\t3\textra",
		strings.Repeat("1", maxLine+1),
	}, "\n") + "\n" + filler(minAddrs)
	l, err := parseList(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]int{"too_long": 1, "fields": 2, "address": 1, "count": 3, "not_public": 1, "not_ipv4": 1} {
		if l.Bad[k] != want {
			t.Errorf("bad[%s] = %d, want %d (%v)", k, l.Bad[k], want, l.Bad)
		}
	}
	if l.Addrs[netip.MustParseAddr("45.1.1.1")] != 7 || l.Addrs[netip.MustParseAddr("45.1.1.2")] != 3 || l.Addrs[netip.MustParseAddr("45.1.1.9")] != 5 || l.BelowMin != 1 {
		t.Errorf("addrs: %v below %d", l.Addrs, l.BelowMin)
	}
}

func TestParseUnusable(t *testing.T) {
	for name, in := range map[string]string{"empty": "", "below the minimum": filler(minAddrs - 1), "only low counts": strings.ReplaceAll(filler(minAddrs+5), "\t3", "\t2")} {
		if _, err := parseList(strings.NewReader(in)); !errors.Is(err, ErrUnusable) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := parseList(strings.NewReader(strings.Repeat("# c\n", maxLines+1))); !errors.Is(err, ErrUnusable) {
		t.Errorf("too many lines: %v", err)
	}
}
