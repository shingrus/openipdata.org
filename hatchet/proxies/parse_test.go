package proxies

import (
	"errors"
	"net/netip"
	"strings"
	"testing"
)

func has(l *List, ip string) bool {
	_, ok := l.Addrs[netip.MustParseAddr(ip)]
	return ok
}

func TestParseHostPort(t *testing.T) {
	in := strings.Join([]string{
		"# comment", "", "   ",
		"45.1.1.1:8080",
		"45.1.1.1:3128", // the same address again: one address
		"  45.1.1.2:80  ",
		"::ffff:45.1.1.9:80",   // not a valid host:port (colons)
		"[::ffff:45.1.1.8]:80", // mapped: IPv4
		"10.0.0.1:80",          // not public
		"192.168.1.1:80",
		"[2a00:1::5]:80", // IPv6
		"proxy.example.com:80",
		"45.1.1.3",       // no port
		"45.1.1.4:0",     // port 0
		"45.1.1.5:65536", // port too big
		"45.1.1.6:abc",
		"user:pw@45.1.1.7:80",
		"http://45.1.1.10:80", // a scheme is bad in this format
		strings.Repeat("1", maxLine+1),
	}, "\n") + "\n"
	l, err := parseList(strings.NewReader(in), formatHostPort)
	if err != nil {
		t.Fatal(err)
	}
	for _, ip := range []string{"45.1.1.1", "45.1.1.2", "45.1.1.8"} {
		if !has(l, ip) {
			t.Errorf("%s missing", ip)
		}
	}
	if len(l.Addrs) != 3 {
		t.Errorf("addresses: %v", l.Addrs)
	}
	want := map[string]int{"too_long": 1, "format": 4, "port": 3, "host": 1, "not_public": 2, "not_ipv4": 1}
	// "::ffff:45.1.1.9:80", "45.1.1.3", "user:pw@..." and "http://..." fail the split
	for k, n := range want {
		if l.Bad[k] != n {
			t.Errorf("bad[%s] = %d, want %d (%v)", k, l.Bad[k], n, l.Bad)
		}
	}
	for k := range l.Bad {
		if _, ok := want[k]; !ok {
			t.Errorf("unexpected reason %s", k)
		}
	}
}

func TestParseURL(t *testing.T) {
	in := strings.Join([]string{
		"http://45.1.1.1:8080",
		"HTTPS://45.1.1.2:443",
		"socks4://45.1.1.3:1080",
		"socks5://45.1.1.4:1080",
		"socks5://45.1.1.4:9050", // the same address again
		"ftp://45.1.1.5:21",      // unknown scheme
		"45.1.1.6:80",            // no scheme
		"http://10.1.1.1:80",
		"http://[2a00:1::5]:80",
		"http://host.example:80",
		"http://45.1.1.7:x",
		"http://45.1.1.8",
	}, "\n")
	l, err := parseList(strings.NewReader(in), formatURL)
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Addrs) != 4 || !has(l, "45.1.1.1") || !has(l, "45.1.1.2") || !has(l, "45.1.1.3") || !has(l, "45.1.1.4") {
		t.Errorf("addresses: %v", l.Addrs)
	}
	for k, n := range map[string]int{"scheme": 2, "not_public": 1, "not_ipv4": 1, "host": 1, "port": 1, "format": 1} {
		if l.Bad[k] != n {
			t.Errorf("bad[%s] = %d, want %d (%v)", k, l.Bad[k], n, l.Bad)
		}
	}
}

func TestParseCSV(t *testing.T) {
	in := strings.Join([]string{
		"# source: example",
		"# updated: today",
		"proxy exit ip,optional comment",
		"45.1.1.1,seen on port 80, twice", // a comma in the comment
		"45.1.1.2",
		"45.1.1.2,again",
		"45.1.1.3:80,port is not allowed",
		"192.168.0.1,private",
		"2a00:1::5,v6",
		"name.example,host",
		"",
		"# a comment after the header",
	}, "\n")
	l, err := parseList(strings.NewReader(in), formatCSV)
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Addrs) != 2 || !has(l, "45.1.1.1") || !has(l, "45.1.1.2") {
		t.Errorf("addresses: %v", l.Addrs)
	}
	for k, n := range map[string]int{"host": 2, "not_public": 1, "not_ipv4": 1} {
		if l.Bad[k] != n {
			t.Errorf("bad[%s] = %d, want %d (%v)", k, l.Bad[k], n, l.Bad)
		}
	}
}

func TestParseNotTheList(t *testing.T) {
	for name, tc := range map[string]struct {
		in     string
		format int
	}{
		"csv without a header":    {"45.1.1.1,x\n45.1.1.2,y\n", formatCSV},
		"csv with another header": {"ip,comment\n45.1.1.1,x\n", formatCSV},
		"csv with comments only":  {"# a\n# b\n", formatCSV},
		"too many lines":          {strings.Repeat("# c\n", maxLines+1), formatHostPort},
	} {
		if _, err := parseList(strings.NewReader(tc.in), tc.format); !errors.Is(err, errNotList) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// an empty or an HTML file is a list with no address (the minimum rejects it)
	for _, in := range []string{"", "<html>\n<body>nope</body>\n</html>\n"} {
		l, err := parseList(strings.NewReader(in), formatHostPort)
		if err != nil || len(l.Addrs) != 0 {
			t.Errorf("%q: %v %v", in, l, err)
		}
	}
}
