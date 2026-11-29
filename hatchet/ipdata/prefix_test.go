package ipdata

import (
	"net/netip"
	"testing"
)

func TestPublicPrefix(t *testing.T) {
	cases := map[string]bool{
		"8.8.8.0/24":    true,
		"100.0.0.0/8":   false, // holds 100.64.0.0/10
		"172.0.0.0/8":   false, // holds 172.16.0.0/12
		"100.128.0.0/9": true,
		"100.64.0.0/10": false,
		"192.0.1.0/24":  true,
		"192.0.0.0/16":  false,
		"2a00:1::/32":   true,
		"2001::/16":     false, // holds 2001::/23
		"2001:200::/23": true,
		"2001:db8::/32": false,
		"2000::/3":      false, // holds 2001::/23
		"2000::/2":      false,
		"3fff::/16":     false,
		"fe80::/64":     false,
	}
	for text, want := range cases {
		p := netip.MustParsePrefix(text)
		if got := PublicPrefix(p); got != want {
			t.Errorf("%s: %v, want %v", text, got, want)
		}
	}
}
