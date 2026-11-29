package main

// risk: a gzipped CSV of IP risk flags (prefix,kind,value) -> one MMDB with the
// flags, a score and the reasons per address. An address with no flag has no record.

import (
	"bufio"
	"compress/gzip"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"sort"
	"strings"

	"github.com/maxmind/mmdbwriter/inserter"
	"github.com/maxmind/mmdbwriter/mmdbtype"
)

// riskFlags is the set of flags of one address.
type riskFlags uint8

const (
	flagHosting riskFlags = 1 << iota
	flagTor
	flagTorExit
	flagRelay
	flagBotnet
)

// Reason weights. The values are a first guess, not measured. vpn, proxy and abuse are
// reserved for later input kinds: nothing sets them yet.
const (
	weightHosting  = 25
	weightRelay    = 30
	weightTor      = 40
	weightTorExit  = 70
	weightVPN      = 50 // reserved
	weightProxy    = 75 // reserved
	weightAbuse    = 80 // reserved
	weightBotnet   = 100
	furtherReason  = 5 // added for each reason after the heaviest
	riskScoreLimit = 100
)

// riskReason is a reason of a record with its weight.
type riskReason struct {
	name   string
	weight int
}

// riskReasons lists the reasons of a flag set (tor_exit is a flag, not a reason).
func riskReasons(f riskFlags) []riskReason {
	var out []riskReason
	if f&flagHosting != 0 {
		out = append(out, riskReason{"hosting", weightHosting})
	}
	if f&flagRelay != 0 {
		out = append(out, riskReason{"relay", weightRelay})
	}
	if f&flagTor != 0 {
		w := weightTor
		if f&flagTorExit != 0 {
			w = weightTorExit
		}
		out = append(out, riskReason{"tor", w})
	}
	if f&flagBotnet != 0 {
		out = append(out, riskReason{"botnet", weightBotnet})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].weight != out[j].weight {
			return out[i].weight > out[j].weight
		}
		return out[i].name < out[j].name
	})
	return out
}

// riskScore returns the score (1 to 100), the level and the reasons by weight, heaviest
// first. Flags with no reason give score 0 and no level.
func riskScore(f riskFlags) (int, string, []string) {
	reasons := riskReasons(f)
	if len(reasons) == 0 {
		return 0, "", nil
	}
	names := make([]string, len(reasons))
	for i, r := range reasons {
		names[i] = r.name
	}
	score := min(reasons[0].weight+furtherReason*(len(reasons)-1), riskScoreLimit)
	level := "low"
	switch {
	case score >= 70:
		level = "high"
	case score >= 40:
		level = "medium"
	}
	return score, level, names
}

// riskRecord builds the record of a flag set and botnet family; keys are written only when
// true or known.
func riskRecord(f riskFlags, family, connection string) mmdbtype.Map {
	score, level, reasons := riskScore(f)
	m := mmdbtype.Map{}
	if connection != "" {
		m["connection"] = mmdbtype.String(connection)
	}
	if score == 0 {
		// A connection with no flag has no score keys.
		if len(m) == 0 {
			return nil
		}
		return m
	}
	if f&flagHosting != 0 {
		m["hosting"] = mmdbtype.Bool(true)
	}
	if f&flagTor != 0 {
		m["tor"] = mmdbtype.Bool(true)
		if f&flagTorExit != 0 {
			m["tor_exit"] = mmdbtype.Bool(true)
		}
	}
	if f&flagRelay != 0 {
		m["relay"] = mmdbtype.Bool(true)
	}
	if f&flagBotnet != 0 {
		m["botnet"] = mmdbtype.Bool(true)
		if family != "" {
			m["botnet_family"] = mmdbtype.String(family)
		}
	}
	m["risk_score"] = mmdbtype.Uint16(score)
	m["risk_level"] = mmdbtype.String(level)
	list := make(mmdbtype.Slice, len(reasons))
	for i, r := range reasons {
		list[i] = mmdbtype.String(r)
	}
	m["risk_reasons"] = list
	return m
}

// recordFlags reads the flags, the botnet family and the connection back from a record's keys.
func recordFlags(existing mmdbtype.DataType) (riskFlags, string, string) {
	m, ok := existing.(mmdbtype.Map)
	if !ok {
		return 0, "", ""
	}
	var f riskFlags
	for key, flag := range map[mmdbtype.String]riskFlags{"hosting": flagHosting, "tor": flagTor, "tor_exit": flagTorExit, "relay": flagRelay, "botnet": flagBotnet} {
		if v, ok := m[key].(mmdbtype.Bool); ok && bool(v) {
			f |= flag
		}
	}
	family, _ := m["botnet_family"].(mmdbtype.String)
	conn, _ := m["connection"].(mmdbtype.String)
	return f, string(family), string(conn)
}

// riskRow is one valid input row.
type riskRow struct {
	prefix netip.Prefix
	kind   string
	value  string
}

type riskStats struct {
	rows, hosting, tor, exits, relay, botnet, connection, skipped int
	// connectionOnHosting counts the parts of the tree whose connection was dropped because hosting wins
	// (not in the printed line).
	connectionOnHosting int
}

// riskNonPublic is a copy of hatchet/ipdata's NonPublicV4 and nonPublicV6 (mmdbbuilder must not
// import hatchet), so the builder never drops a row the collector wrote; TestRiskNonPublicList
// pins it.
var riskNonPublic = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("224.0.0.0/4"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("2001::/23"),     // IETF protocol assignments, Teredo included
	netip.MustParsePrefix("2001:db8::/32"), // documentation
	netip.MustParsePrefix("3fff::/20"),     // documentation
	netip.MustParsePrefix("2002::/16"),     // 6to4: stands for IPv4 addresses
}

// publicPrefix reports whether all of p is public global unicast space.
func publicPrefix(p netip.Prefix) bool {
	a := p.Addr()
	// The tree keeps IPv4 at ::/96, so an IPv6 row must stay inside global unicast space.
	if a.Is6() && (!globalV6.Contains(a) || p.Bits() < globalV6.Bits()) {
		return false
	}
	// The whole prefix must be public: one that overlaps a non-public block (100.0.0.0/8 holds
	// 100.64.0.0/10) is not.
	for _, n := range riskNonPublic {
		if n.Overlaps(p) {
			return false
		}
	}
	return true
}

// riskPublic decides whether a row's prefix is kept; a test replaces it to build a fixture
// from documentation addresses.
var riskPublic = publicPrefix

// riskConnections are the values of a connection row.
var riskConnections = map[string]bool{"residential": true, "mobile": true, "business": true, "education": true}

// botnetFamily returns the trimmed family when it is 1 to 48 bytes of ASCII letters,
// digits, space and . _ - + ( ), else "".
func botnetFamily(v string) string {
	if len(v) == 0 || len(v) > 48 {
		return ""
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte(" ._-+()", c) >= 0 {
			continue
		}
		return ""
	}
	return v
}

// riskSummary is the line printed after a build.
func riskSummary(path string, s riskStats) string {
	return fmt.Sprintf("wrote %s (%d rows, %d hosting prefixes, %d tor addresses, %d exits, %d relay prefixes, %d botnet addresses, %d connection prefixes, %d skipped)",
		path, s.rows, s.hosting, s.tor, s.exits, s.relay, s.botnet, s.connection, s.skipped)
}

// parseRiskRow checks one row; ok is false for a row to skip.
func parseRiskRow(prefixText, kind, value string) (riskRow, bool) {
	kind = strings.ToLower(strings.TrimSpace(kind))
	value = strings.TrimSpace(value)
	if kind != "botnet" {
		value = strings.ToLower(value)
	}
	p, err := netip.ParsePrefix(strings.TrimSpace(prefixText))
	if err != nil || p.Addr().Is4In6() || p.Masked() != p || !riskPublic(p) {
		return riskRow{}, false
	}
	bits, is4 := p.Bits(), p.Addr().Is4()
	switch kind {
	case "network":
		if value != "" && value != "hosting" {
			return riskRow{}, false
		}
		if (is4 && (bits < 8 || bits > 32)) || (!is4 && bits < 16) {
			return riskRow{}, false
		}
	case "tor":
		if value != "" && value != "exit" {
			return riskRow{}, false
		}
		if bits != p.Addr().BitLen() {
			return riskRow{}, false
		}
	case "connection":
		if !riskConnections[value] {
			return riskRow{}, false
		}
		if (is4 && (bits < 16 || bits > 32)) || (!is4 && (bits < 32 || bits > 64)) {
			return riskRow{}, false
		}
	case "relay":
		value = ""
		if (is4 && bits < 16) || (!is4 && bits < 24) {
			return riskRow{}, false
		}
	case "botnet":
		if bits != p.Addr().BitLen() {
			return riskRow{}, false
		}
		value = botnetFamily(value)
	default:
		return riskRow{}, false
	}
	return riskRow{p, kind, value}, true
}

// riskMaxBytes caps the decompressed bytes read, riskMaxRows the data rows (lines), and a build
// fails when more than riskMaxBadShare of the rows are skipped (variables so a test can change
// them).
var (
	riskMaxBytes    int64 = 2 << 30
	riskMaxRows           = 20_000_000
	riskMaxBadShare       = 0.10
)

var errRiskTooLarge = errors.New("input is too large")

// capReader fails once more than left bytes have been read.
type capReader struct {
	r    io.Reader
	left int64
}

func (c *capReader) Read(b []byte) (int, error) {
	if c.left < 0 {
		return 0, errRiskTooLarge
	}
	if int64(len(b)) > c.left+1 {
		b = b[:c.left+1]
	}
	n, err := c.r.Read(b)
	c.left -= int64(n)
	if c.left < 0 {
		return n, errRiskTooLarge
	}
	return n, err
}

// readRisk reads the input file. Bad rows are counted, never echoed.
func readRisk(path string) ([]riskRow, int, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	gz, err := gzip.NewReader(bufio.NewReader(f))
	if err != nil {
		return nil, 0, err
	}
	defer gz.Close()
	r := csv.NewReader(&capReader{r: gz, left: riskMaxBytes})
	r.FieldsPerRecord = -1
	r.ReuseRecord = true
	header, err := r.Read()
	if err != nil {
		return nil, 0, fmt.Errorf("read header: %w", err)
	}
	col := map[string]int{}
	for i, name := range header {
		col[strings.ToLower(strings.TrimSpace(name))] = i
	}
	pc, ok1 := col["prefix"]
	kc, ok2 := col["kind"]
	vc, ok3 := col["value"]
	if !ok1 || !ok2 || !ok3 {
		return nil, 0, errors.New("header lacks prefix, kind, or value")
	}
	var rows []riskRow
	skipped, total := 0, 0
	// done checks the caps once the file is read to its end.
	done := func() ([]riskRow, int, error) {
		if total > 0 && float64(skipped) > riskMaxBadShare*float64(total) {
			return nil, 0, fmt.Errorf("%d of %d data rows are bad", skipped, total)
		}
		return rows, skipped, nil
	}
	for {
		rec, err := r.Read()
		if err == io.EOF {
			return done()
		}
		if err != nil {
			var parseErr *csv.ParseError
			if errors.As(err, &parseErr) {
				// a record that swallowed several lines counts as all of them
				n := 1
				if parseErr.Line > parseErr.StartLine {
					n = parseErr.Line - parseErr.StartLine + 1
				}
				skipped += n
				total += n
				if total > riskMaxRows {
					return nil, 0, errors.New("too many rows")
				}
				continue
			}
			return nil, 0, err
		}
		total++
		if total > riskMaxRows {
			return nil, 0, errors.New("too many rows")
		}
		if len(rec) != len(header) {
			skipped++
			continue
		}
		row, ok := parseRiskRow(rec[pc], rec[kc], rec[vc])
		if !ok {
			skipped++
			continue
		}
		rows = append(rows, row)
	}
}

// buildRisk builds the risk MMDB from the input file and writes it to outPath atomically.
// Network rows go first, broadest first, each replacing what is below it (an empty value
// clears); tor, relay and botnet rows then merge their flag into the flags already there.
func buildRisk(inPath, outPath string) (riskStats, error) {
	rows, skipped, err := readRisk(inPath)
	stats := riskStats{skipped: skipped}
	if err != nil {
		return stats, err
	}
	if len(rows) == 0 {
		return stats, errors.New("no valid rows")
	}
	kindOrder := map[string]int{"network": 0, "connection": 1, "relay": 2, "tor": 3, "botnet": 4}
	sort.Slice(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if kindOrder[a.kind] != kindOrder[b.kind] {
			return kindOrder[a.kind] < kindOrder[b.kind]
		}
		if a.kind == "network" && a.prefix.Bits() != b.prefix.Bits() {
			return a.prefix.Bits() < b.prefix.Bits()
		}
		if c := a.prefix.Addr().Compare(b.prefix.Addr()); c != 0 {
			return c < 0
		}
		if a.prefix.Bits() != b.prefix.Bits() {
			return a.prefix.Bits() < b.prefix.Bits()
		}
		return a.value < b.value // the same network twice: hosting wins over empty
	})

	writer, err := newWriter("OpenIPData-Risk", "openipdata.org IP risk flags")
	if err != nil {
		return stats, err
	}
	// Each distinct (flags, family, connection) record is built once and shared.
	type recKey struct {
		f          riskFlags
		family     string
		connection string
	}
	cache := map[recKey]mmdbtype.Map{}
	record := func(f riskFlags, family, connection string) mmdbtype.DataType {
		if f&flagTorExit != 0 {
			f |= flagTor
		}
		if f&flagBotnet == 0 {
			family = ""
		}
		k := recKey{f, family, connection}
		m, ok := cache[k]
		if !ok {
			m = riskRecord(f, family, connection)
			cache[k] = m
		}
		if m == nil {
			return nil
		}
		return m
	}
	// merge adds a flag (and a family) to the record there; the smallest known family wins.
	merge := func(add riskFlags, family, connection string) inserter.Func {
		return func(existing mmdbtype.DataType) (mmdbtype.DataType, error) {
			f, old, oldConn := recordFlags(existing)
			conn := connection
			if conn == "" {
				conn = oldConn
			}
			// hosting wins: a record with the hosting flag keeps no connection
			if (f|add)&flagHosting != 0 && conn != "" {
				conn = ""
				stats.connectionOnHosting++
			}
			fam := family
			if old != "" && (fam == "" || old < fam) {
				fam = old
			}
			return record(f|add, fam, conn), nil
		}
	}
	for _, row := range rows {
		var fn inserter.Func
		switch row.kind {
		case "network":
			if row.value == "hosting" {
				fn = inserter.ReplaceWith(record(flagHosting, "", ""))
				stats.hosting++
			} else {
				fn = inserter.Remove
			}
		case "connection":
			fn = merge(0, "", row.value)
			stats.connection++
		case "relay":
			fn = merge(flagRelay, "", "")
			stats.relay++
		case "tor":
			add := flagTor
			if row.value == "exit" {
				add |= flagTorExit
				stats.exits++
			}
			fn = merge(add, "", "")
			stats.tor++
		case "botnet":
			fn = merge(flagBotnet, row.value, "")
			stats.botnet++
		}
		if err := writer.InsertFunc(ipNet(row.prefix), fn); err != nil {
			return stats, fmt.Errorf("insert a %s row: %w", row.kind, err)
		}
		stats.rows++
	}
	return stats, writeAtomic(writer, outPath)
}
