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
func riskRecord(f riskFlags, family string) mmdbtype.Map {
	score, level, reasons := riskScore(f)
	if score == 0 {
		return nil
	}
	m := mmdbtype.Map{}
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

// recordFlags reads the flags and the botnet family back from a record's keys.
func recordFlags(existing mmdbtype.DataType) (riskFlags, string) {
	m, ok := existing.(mmdbtype.Map)
	if !ok {
		return 0, ""
	}
	var f riskFlags
	for key, flag := range map[mmdbtype.String]riskFlags{"hosting": flagHosting, "tor": flagTor, "tor_exit": flagTorExit, "relay": flagRelay, "botnet": flagBotnet} {
		if v, ok := m[key].(mmdbtype.Bool); ok && bool(v) {
			f |= flag
		}
	}
	family, _ := m["botnet_family"].(mmdbtype.String)
	return f, string(family)
}

// riskRow is one valid input row.
type riskRow struct {
	prefix netip.Prefix
	kind   string
	value  string
}

type riskStats struct {
	rows, hosting, tor, exits, relay, botnet, skipped int
}

// publicPrefix reports whether the first address of p is a public global unicast address.
func publicPrefix(p netip.Prefix) bool {
	a := p.Addr()
	if !a.IsGlobalUnicast() || a.IsPrivate() {
		return false
	}
	if a.Is4() {
		b := a.As4()
		switch {
		case b[0] == 0, b[0] >= 240: // this network, reserved and broadcast
			return false
		case b[0] == 100 && b[1]&0xc0 == 64: // CGNAT 100.64.0.0/10
			return false
		case b[0] == 192 && b[1] == 0 && b[2] <= 2: // 192.0.0.0/24 and 192.0.2.0/24
			return false
		case b[0] == 198 && (b[1] == 18 || b[1] == 19): // benchmarking
			return false
		case b[0] == 198 && b[1] == 51 && b[2] == 100, b[0] == 203 && b[1] == 0 && b[2] == 113: // documentation
			return false
		}
		return true
	}
	// The tree keeps IPv4 at ::/96, so an IPv6 row must stay inside global unicast space.
	return globalV6.Contains(a) && !netip.MustParsePrefix("2001:db8::/32").Contains(a) && !netip.MustParsePrefix("3fff::/20").Contains(a)
}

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
	return fmt.Sprintf("wrote %s (%d rows, %d hosting prefixes, %d tor addresses, %d exits, %d relay prefixes, %d botnet addresses, %d skipped)",
		path, s.rows, s.hosting, s.tor, s.exits, s.relay, s.botnet, s.skipped)
}

// parseRiskRow checks one row; ok is false for a row to skip.
func parseRiskRow(prefixText, kind, value string) (riskRow, bool) {
	kind = strings.ToLower(strings.TrimSpace(kind))
	value = strings.TrimSpace(value)
	if kind != "botnet" {
		value = strings.ToLower(value)
	}
	p, err := netip.ParsePrefix(strings.TrimSpace(prefixText))
	if err != nil || p.Addr().Is4In6() || p.Masked() != p || !publicPrefix(p) {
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
	r := csv.NewReader(gz)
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
	skipped := 0
	for {
		rec, err := r.Read()
		if err == io.EOF {
			return rows, skipped, nil
		}
		if err != nil {
			var parseErr *csv.ParseError
			if errors.As(err, &parseErr) {
				skipped++
				continue
			}
			return nil, 0, err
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
	kindOrder := map[string]int{"network": 0, "relay": 1, "tor": 2, "botnet": 3}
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
	// Each distinct (flags, family) record is built once and shared.
	type recKey struct {
		f      riskFlags
		family string
	}
	cache := map[recKey]mmdbtype.Map{}
	record := func(f riskFlags, family string) mmdbtype.DataType {
		if f&flagTorExit != 0 {
			f |= flagTor
		}
		if f&flagBotnet == 0 {
			family = ""
		}
		k := recKey{f, family}
		m, ok := cache[k]
		if !ok {
			m = riskRecord(f, family)
			cache[k] = m
		}
		if m == nil {
			return nil
		}
		return m
	}
	// merge adds a flag (and a family) to the record there; the smallest known family wins.
	merge := func(add riskFlags, family string) inserter.Func {
		return func(existing mmdbtype.DataType) (mmdbtype.DataType, error) {
			f, old := recordFlags(existing)
			fam := family
			if old != "" && (fam == "" || old < fam) {
				fam = old
			}
			return record(f|add, fam), nil
		}
	}
	for _, row := range rows {
		var fn inserter.Func
		switch row.kind {
		case "network":
			if row.value == "hosting" {
				fn = inserter.ReplaceWith(record(flagHosting, ""))
				stats.hosting++
			} else {
				fn = inserter.Remove
			}
		case "relay":
			fn = merge(flagRelay, "")
			stats.relay++
		case "tor":
			add := flagTor
			if row.value == "exit" {
				add |= flagTorExit
				stats.exits++
			}
			fn = merge(add, "")
			stats.tor++
		case "botnet":
			fn = merge(flagBotnet, row.value)
			stats.botnet++
		}
		if err := writer.InsertFunc(ipNet(row.prefix), fn); err != nil {
			return stats, fmt.Errorf("insert %s: %w", row.prefix, err)
		}
		stats.rows++
	}
	return stats, writeAtomic(writer, outPath)
}
