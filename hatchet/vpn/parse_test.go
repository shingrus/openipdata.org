package vpn

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestParseList(t *testing.T) {
	long := strings.Repeat("1", maxLine+1)
	in := strings.Join([]string{
		"# a comment", "", "  ",
		"45.1.1.1", "45.1.1.1", // repeated
		"45.2.0.0/16", "45.3.4.5/24", // host bits are masked
		"2a00:1::5", "2a00:2::/32",
		"10.1.1.1",       // not public
		"100.64.0.0/12",  // not public in whole
		"45.0.0.0/8",     // too broad
		"2a00::/16",      // too broad
		"::ffff:1.2.3.4", // mapped
		"nonsense", "1.2.3", "45.1.1.1 extra",
		long,
	}, "\n")
	got, bad, err := parseList(strings.NewReader(in), "mullvad")
	if err != nil {
		t.Fatal(err)
	}
	var texts []string
	for _, k := range got {
		if k.provider != "mullvad" {
			t.Errorf("provider %q", k.provider)
		}
		texts = append(texts, k.prefix.String())
	}
	want := "45.1.1.1/32 45.2.0.0/16 45.3.4.0/24 2a00:1::5/128 2a00:2::/32"
	if strings.Join(texts, " ") != want {
		t.Errorf("prefixes = %v", texts)
	}
	for reason, n := range map[string]int{"too_long": 1, "unparsable": 4, "length": 2, "not_public": 2} {
		if bad[reason] != n {
			t.Errorf("bad[%s] = %d, want %d (%v)", reason, bad[reason], n, bad)
		}
	}
}

func TestParseListNoEchoOfBadLines(t *testing.T) {
	_, bad, _ := parseList(strings.NewReader("secret-token\n45.1.1.1\n"), "")
	for reason := range bad {
		if strings.Contains(reason, "secret") {
			t.Errorf("reason %q echoes a line", reason)
		}
	}
}

func TestParseListUnusable(t *testing.T) {
	for name, in := range map[string]string{"empty": "", "comments": "# x\n\n", "no valid": "abc\n10.0.0.1\n"} {
		if _, _, err := parseList(strings.NewReader(in), ""); !errors.Is(err, errNotList) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	var b strings.Builder
	for i := 0; i <= maxLines; i++ {
		fmt.Fprintf(&b, "45.%d.%d.1\n", i/256%256, i%256)
	}
	if _, _, err := parseList(strings.NewReader(b.String()), ""); !errors.Is(err, errNotList) {
		t.Errorf("too many lines: %v", err)
	}
}

func TestAddresses4(t *testing.T) {
	got, _, _ := parseList(strings.NewReader("45.1.1.1\n45.2.0.0/24\n2a00:1::/32\n"), "")
	if n := (loaded{prefixes: got}).addresses4(); n != 257 {
		t.Errorf("addresses4 = %d", n)
	}
}
