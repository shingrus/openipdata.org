package risk

import (
	"net/netip"
	"testing"
	"time"
)

func TestSpamRowsGroupIPv6By64(t *testing.T) {
	d := func(day int) time.Time { return time.Date(2026, 12, day, 10, 0, 0, 0, time.UTC) }
	a := netip.MustParseAddr
	rows := spamRows([]spamEntry{
		{a("2001:db8:1:2::5"), 3, d(2)},
		{a("45.1.1.1"), 12, d(5)},
		{a("2001:db8:1:2:ffff::9"), 4, d(7)}, // same /64
		{a("2001:db8:1:2::6"), 2, d(1)},
		{a("2001:db8:1:3::1"), 1, d(3)}, // another /64
		{a("45.1.1.2"), 0, d(5)},        // no report: left out
	})
	got := map[string]string{}
	var order []string
	for _, r := range rows {
		if r.kind != "spam" {
			t.Fatalf("kind %q", r.kind)
		}
		got[r.prefix.String()] = r.value
		order = append(order, r.prefix.String())
	}
	want := map[string]string{
		"45.1.1.1/32":       "12 2026-12-05",
		"2001:db8:1:2::/64": "9 2026-12-07",
		"2001:db8:1:3::/64": "1 2026-12-03",
	}
	if len(got) != len(want) || len(rows) != len(want) {
		t.Fatalf("rows: %v", got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
	if order[0] != "45.1.1.1/32" || order[1] != "2001:db8:1:2::/64" || order[2] != "2001:db8:1:3::/64" {
		t.Errorf("order: %v", order)
	}
}

func TestSpamRowsCapSum(t *testing.T) {
	last := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	rows := spamRows([]spamEntry{
		{netip.MustParseAddr("2001:db8::1"), spamMaxReports - 5, last},
		{netip.MustParseAddr("2001:db8::2"), 100, last},
	})
	if len(rows) != 1 || rows[0].value != "1000000 2026-12-02" {
		t.Errorf("rows: %+v", rows)
	}
}
