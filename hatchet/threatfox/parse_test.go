package threatfox

import (
	"archive/zip"
	"bytes"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"strings"
	"testing"
	"time"
)

const hdr = `# "first_seen_utc","ioc_id","ioc_value","ioc_type","threat_type","fk_malware","malware_alias","malware_printable","last_seen_utc","confidence_level","is_compromised","reference","tags","anonymous","reporter"`

// line builds a data line in the real format (a space after each comma).
func line(first, value, typ, threat, family, last, conf string) string {
	return fmt.Sprintf(`"%s", "1", "%s", "%s", "%s", "x", "", "%s", "%s", "%s", "False", "", "", "0", "r"`, first, value, typ, threat, family, last, conf)
}

// fill gives n distinct good addresses so the file passes the minimum.
func fill(n int) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		b.WriteString(line("2026-11-01 00:00:00", fmt.Sprintf("46.%d.%d.9:443", i/250, i%250+1), "ip:port", "botnet_cc", "Cobalt Strike", "2026-11-02 00:00:00", "75") + "\n")
	}
	return b.String()
}

func parseText(t *testing.T, body string) *Result {
	t.Helper()
	res, err := parseCSV(strings.NewReader("# comment\n" + hdr + "\n" + fill(minAddrs) + body))
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func find(res *Result, addr string) *Row {
	a := netip.MustParseAddr(addr)
	for i := range res.Rows {
		if res.Rows[i].Addr == a {
			return &res.Rows[i]
		}
	}
	return nil
}

func TestParseRows(t *testing.T) {
	body := strings.Join([]string{
		line("2026-11-28 20:31:18", "1.2.3.4:443", "ip:port", "botnet_cc", "Cobalt Strike", "2026-11-28 20:40:00", "75"),
		line("2026-11-28 20:31:18", "example.com", "domain", "botnet_cc", "X", "2026-11-28 20:40:00", "75"),
		line("2026-11-28 20:31:18", "5.6.7.8:80", "ip:port", "payload_delivery", "X", "2026-11-28 20:40:00", "75"),
		line("2026-11-28 20:31:18", "[2001:4860:4860::8888]:443", "ip:port", "botnet_cc", "Sliver", "", "100"),
		line("2026-11-28 20:31:18", "192.168.1.1:443", "ip:port", "botnet_cc", "X", "2026-11-28 20:40:00", "75"),
		line("2026-11-28 20:31:18", "9.9.9.9:443", "ip:port", "botnet_cc", "X", "yesterday", "75"),
		line("2026-11-28 20:31:18", "9.9.9.10:443", "ip:port", "botnet_cc", "X", "2026-11-28 20:40:00", "101"),
		line("2026-11-28 20:31:18", "9.9.9.11:443", "ip:port", "botnet_cc", "Unknown malware", "2026-11-28 20:40:00", "0"),
		line("2026-11-28 20:31:18", "nocolon", "ip:port", "botnet_cc", "X", "2026-11-28 20:40:00", "75"),
		line("2026-11-28 20:31:18", "9.9.9.12:443", "ip:port", "botnet_cc", strings.Repeat("a", 65), "2026-11-28 20:40:00", "75"),
		`"short"`,
		"",
		strings.Repeat("x", maxLine+10),
	}, "\n") + "\n"
	res := parseText(t, body)
	if r := find(res, "1.2.3.4"); r == nil || r.Malware != "Cobalt Strike" || r.Confidence != 75 || !r.LastSeen.Equal(time.Date(2026, 11, 28, 20, 40, 0, 0, time.UTC)) {
		t.Errorf("1.2.3.4: %+v", r)
	}
	if r := find(res, "2001:4860:4860::8888"); r == nil || r.Malware != "Sliver" || r.Confidence != 100 || !r.LastSeen.Equal(r.FirstSeen) {
		t.Errorf("ipv6: %+v", r)
	}
	if find(res, "5.6.7.8") != nil || find(res, "192.168.1.1") != nil || find(res, "9.9.9.9") != nil || find(res, "9.9.9.10") != nil {
		t.Error("a bad or other row was kept")
	}
	if r := find(res, "9.9.9.11"); r == nil || r.Malware != "" || r.Confidence != 0 {
		t.Errorf("unknown malware: %+v", r)
	}
	if r := find(res, "9.9.9.12"); r == nil || r.Malware != "" {
		t.Errorf("long family: %+v", r)
	}
	want := map[string]int{"not_public": 1, "bad_time": 1, "bad_confidence": 1, "bad_value": 1, "bad_columns": 1, "line_too_long": 1}
	for k, v := range want {
		if res.Bad[k] != v {
			t.Errorf("bad[%s] = %d, want %d (%v)", k, res.Bad[k], v, res.Bad)
		}
	}
	if len(res.Rows) != minAddrs+4 {
		t.Errorf("rows = %d", len(res.Rows))
	}
}

func TestDedupe(t *testing.T) {
	body := strings.Join([]string{
		line("2026-11-10 00:00:00", "7.7.7.7:1", "ip:port", "botnet_cc", "Old", "2026-11-11 00:00:00", "90"),
		line("2026-11-05 00:00:00", "7.7.7.7:2", "ip:port", "botnet_cc", "Newest", "2026-11-20 00:00:00", "60"),
		line("2026-11-12 00:00:00", "7.7.7.7:3", "ip:port", "botnet_cc", "Zeta", "2026-11-20 00:00:00", "60"),
		line("2026-11-12 00:00:00", "7.7.7.7:4", "ip:port", "botnet_cc", "Alpha", "2026-11-20 00:00:00", "60"),
		line("2026-11-12 00:00:00", "7.7.7.7:5", "ip:port", "botnet_cc", "Conf", "2026-11-20 00:00:00", "80"),
		line("2026-11-12 00:00:00", "7.7.7.7:6", "ip:port", "botnet_cc", "Older", "2026-11-19 00:00:00", "100"),
	}, "\n") + "\n"
	for _, reverse := range []bool{false, true} {
		lines := strings.Split(strings.TrimSpace(body), "\n")
		if reverse {
			for i, j := 0, len(lines)-1; i < j; i, j = i+1, j-1 {
				lines[i], lines[j] = lines[j], lines[i]
			}
		}
		res := parseText(t, strings.Join(lines, "\n")+"\n")
		r := find(res, "7.7.7.7")
		if r == nil || r.Malware != "Conf" || r.Confidence != 80 || !r.LastSeen.Equal(time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)) || !r.FirstSeen.Equal(time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)) {
			t.Errorf("reverse=%v: %+v", reverse, r)
		}
	}
	// tie on time and confidence: the smaller family
	tie := line("2026-11-12 00:00:00", "7.7.7.8:1", "ip:port", "botnet_cc", "Zeta", "2026-11-20 00:00:00", "60") + "\n" +
		line("2026-11-12 00:00:00", "7.7.7.8:2", "ip:port", "botnet_cc", "Alpha", "2026-11-20 00:00:00", "60") + "\n"
	if r := find(parseText(t, tie), "7.7.7.8"); r == nil || r.Malware != "Alpha" {
		t.Errorf("tie: %+v", r)
	}
}

func TestParseUnusable(t *testing.T) {
	cases := map[string]string{
		"no header":      fill(5),
		"missing column": "# \"ioc_value\",\"ioc_type\"\n" + fill(5),
		"too few":        hdr + "\n" + fill(minAddrs-1),
		"empty":          "",
	}
	for name, body := range cases {
		if !strings.HasPrefix(body, "#") && body != "" && name != "no header" {
			body = "#" + body
		}
		if _, err := parseCSV(strings.NewReader(body)); !errors.Is(err, ErrUnusable) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func makeZip(t *testing.T, path string, files map[string]string) {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range files {
		w, _ := zw.Create(name)
		w.Write([]byte(body))
	}
	zw.Close()
	if err := os.WriteFile(path, buf.Bytes(), 0o640); err != nil {
		t.Fatal(err)
	}
}

func TestZipLimits(t *testing.T) {
	p := &Pipeline{DataDir: t.TempDir()}
	os.MkdirAll(p.dir(), 0o750)

	makeZip(t, p.zipPath(), map[string]string{"readme.txt": "x"})
	if _, err := p.parseSaved(); !errors.Is(err, ErrUnusable) || !strings.Contains(err.Error(), "no csv") {
		t.Errorf("no csv: %v", err)
	}
	os.WriteFile(p.zipPath(), []byte("not a zip"), 0o640)
	if _, err := p.parseSaved(); !errors.Is(err, ErrUnusable) {
		t.Errorf("not a zip: %v", err)
	}
	makeZip(t, p.zipPath(), map[string]string{"full.csv": hdr + "\n" + fill(minAddrs)})
	if res, err := p.parseSaved(); err != nil || len(res.Rows) != minAddrs {
		t.Errorf("good zip: %v", err)
	}

	// the stream limit is enforced on the bytes read, whatever the zip header says
	r := &capReader{r: strings.NewReader(strings.Repeat("a", 100)), left: 50}
	if _, err := parseCSV(r); !errors.Is(err, ErrUnusable) {
		t.Errorf("stream too large: %v", err)
	}
}

func TestFamilyAndFutureTime(t *testing.T) {
	body := strings.Join([]string{
		line("2026-11-28 20:31:18", "1.2.3.4:443", "ip:port", "botnet_cc", "Cobalt\x00Strike", "2026-11-28 20:40:00", "75"),
		line("2026-11-28 20:31:18", "1.2.3.5:443", "ip:port", "botnet_cc", "Caf\xe9", "2026-11-28 20:40:00", "75"),
		line("2026-11-28 20:31:18", "1.2.3.6:443", "ip:port", "botnet_cc", strings.Repeat("a", 49), "2026-11-28 20:40:00", "75"),
		line("2026-11-28 20:31:18", "1.2.3.7:443", "ip:port", "botnet_cc", "Cobalt Strike", "2026-11-28 20:40:00", "75"),
		line("2026-11-28 20:31:18", "1.2.3.8:443", "ip:port", "botnet_cc", "X", "2099-01-01 00:00:00", "75"),
	}, "\n") + "\n"
	res := parseText(t, body)
	for _, ip := range []string{"1.2.3.4", "1.2.3.5", "1.2.3.6"} {
		if r := find(res, ip); r == nil || r.Malware != "" {
			t.Errorf("%s: %+v", ip, r)
		}
	}
	if r := find(res, "1.2.3.7"); r == nil || r.Malware != "Cobalt Strike" {
		t.Errorf("good family: %+v", r)
	}
	if res.FamilyDropped != 3 || res.Bad["bad_time"] != 1 || find(res, "1.2.3.8") != nil {
		t.Errorf("dropped %d bad %v", res.FamilyDropped, res.Bad)
	}
}

func TestStreamReadErrorIsUnusable(t *testing.T) {
	p := &Pipeline{DataDir: t.TempDir()}
	os.MkdirAll(p.dir(), 0o750)
	makeZip(t, p.zipPath(), map[string]string{"full.csv": hdr + "\n" + fill(minAddrs)})
	b, _ := os.ReadFile(p.zipPath())
	// flip bytes in the middle of the deflated data: the entry opens but cannot be read to its end
	for i := len(b) / 2; i < len(b)/2+40; i++ {
		b[i] ^= 0xff
	}
	os.WriteFile(p.zipPath(), b, 0o640)
	if _, err := p.parseSaved(); !errors.Is(err, ErrUnusable) {
		t.Errorf("damaged stream: %v", err)
	}
}

func TestFirstSeenInTheFuture(t *testing.T) {
	// no last_seen: the first seen time is used as the seen time and must not be in the future
	body := line("2099-01-01 00:00:00", "1.2.3.9:443", "ip:port", "botnet_cc", "X", "", "75") + "\n" +
		line("2026-11-28 20:31:18", "1.2.3.10:443", "ip:port", "botnet_cc", "X", "", "75") + "\n"
	res := parseText(t, body)
	if find(res, "1.2.3.9") != nil || find(res, "1.2.3.10") == nil || res.Bad["bad_time"] != 1 {
		t.Errorf("bad %v", res.Bad)
	}
}
