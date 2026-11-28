package tor

import (
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"testing"
	"time"
)

var testNow = time.Date(2026, 11, 28, 20, 0, 0, 0, time.UTC)

// fill returns n relay entries with unique public addresses (one octet pair per relay).
func fill(n int) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, `{"or_addresses":["45.%d.%d.7:9001"],"flags":["Running"]}`, i/250+1, i%250+1)
	}
	return b.String()
}

func doc(published, relays string) string {
	return `{"version":"8.0","relays_published":"` + published + `","relays":[` + relays + `]}`
}

func parse(s string) (*List, error) { return parseList(strings.NewReader(s), testNow) }

func TestParseAddresses(t *testing.T) {
	relays := fill(minRelays) + `,
	{"or_addresses":["204.8.96.141:444","[2620:7:6003::141]:81"],"exit_addresses":["204.8.96.141"],"flags":["Running"]},
	{"or_addresses":["198.51.100.9:443","10.0.0.1:9001","not-an-address","1.2.3.4","[::ffff:46.1.1.1]:9001"],"flags":["Exit","Running"]},
	{"or_addresses":["46.1.1.1:80"],"exit_addresses":["bad","999.1.1.1"],"flags":[]},
	{"or_addresses":[],"flags":["Exit"]}`
	l, err := parse(doc("2026-11-28 19:00:00", relays))
	if err != nil {
		t.Fatal(err)
	}
	exit := func(s string) (bool, bool) {
		v, ok := l.Addrs[netip.MustParseAddr(s)]
		return v, ok
	}
	// by exit_addresses only, port and brackets stripped
	if v, ok := exit("204.8.96.141"); !ok || !v {
		t.Errorf("204.8.96.141: exit=%v present=%v", v, ok)
	}
	if v, ok := exit("2620:7:6003::141"); !ok || v {
		t.Errorf("IPv6 relay address: exit=%v present=%v", v, ok)
	}
	// documentation address: not public, counted bad
	if _, ok := exit("198.51.100.9"); ok {
		t.Error("documentation address kept")
	}
	// IPv4-mapped is unmapped, exit by flag, and the same address of another relay does not undo it
	if v, ok := exit("46.1.1.1"); !ok || !v {
		t.Errorf("46.1.1.1: exit=%v present=%v", v, ok)
	}
	if len(l.Addrs) != minRelays+3 {
		t.Errorf("addresses = %d, want %d", len(l.Addrs), minRelays+3)
	}
	// 198.51.100.9, 10.0.0.1, not-an-address, 1.2.3.4 (no port), bad, 999.1.1.1
	if l.Bad != 6 {
		t.Errorf("bad = %d, want 6", l.Bad)
	}
	// the last relay has no address, the one with only bad ones would not count either
	if l.Relays != minRelays+3 {
		t.Errorf("relays = %d, want %d", l.Relays, minRelays+3)
	}
	if !l.Published.Equal(time.Date(2026, 11, 28, 19, 0, 0, 0, time.UTC)) {
		t.Errorf("published = %v", l.Published)
	}
}

func TestParseDedupeExitWins(t *testing.T) {
	relays := fill(minRelays) + `,{"or_addresses":["46.2.2.2:443"],"flags":["Running"]},{"or_addresses":["46.2.2.2:9001"],"flags":["Exit"]}`
	l, err := parse(doc("2026-11-28 19:00:00", relays))
	if err != nil {
		t.Fatal(err)
	}
	if !l.Addrs[netip.MustParseAddr("46.2.2.2")] || len(l.Addrs) != minRelays+1 {
		t.Errorf("exit=%v addrs=%d", l.Addrs[netip.MustParseAddr("46.2.2.2")], len(l.Addrs))
	}
}

func TestParseUnusable(t *testing.T) {
	good := fill(minRelays)
	cases := map[string]string{
		"too few":     doc("2026-11-28 19:00:00", fill(minRelays-1)),
		"not json":    `<html>`,
		"array":       `[]`,
		"future":      doc("2026-11-28 21:00:01", good),
		"bad time":    doc("yesterday", good),
		"missing":     `{"relays":[` + good + `]}`,
		"cut off":     doc("2026-11-28 19:00:00", good)[:len(good)+60],
		"bad entry":   doc("2026-11-28 19:00:00", good+`,{"or_addresses":"x"}`),
		"relays type": `{"relays_published":"2026-11-28 19:00:00","relays":{}}`,
	}
	for name, s := range cases {
		if _, err := parse(s); !errors.Is(err, ErrUnusable) {
			t.Errorf("%s: err = %v, want ErrUnusable", name, err)
		}
	}
}

func TestParseTooManyEntries(t *testing.T) {
	// entries without addresses are cheap; the limit counts entries, not addresses
	entries := strings.Repeat(`{},`, maxRelays) + `{}`
	if _, err := parse(doc("2026-11-28 19:00:00", entries)); !errors.Is(err, ErrUnusable) || !strings.Contains(err.Error(), "too many") {
		t.Errorf("maxRelays+1 entries: %v", err)
	}
	// exactly maxRelays entries are within the limit (but too few have addresses)
	entries = fill(minRelays) + strings.Repeat(`,{}`, maxRelays-minRelays)
	if l, err := parse(doc("2026-11-28 19:00:00", entries)); err != nil || l.Relays != minRelays {
		t.Errorf("maxRelays entries: %v", err)
	}
}

func TestParseListTime(t *testing.T) {
	good := fill(minRelays)
	// exactly one hour ahead is accepted; a stale list is still parsed (Sync skips it)
	for _, ts := range []string{"2026-11-28 21:00:00", "2026-11-28 10:00:00"} {
		if _, err := parse(doc(ts, good)); err != nil {
			t.Errorf("%s: %v", ts, err)
		}
	}
}
