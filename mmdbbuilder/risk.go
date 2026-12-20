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
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/maxmind/mmdbwriter/inserter"
	"github.com/maxmind/mmdbwriter/mmdbtype"
)

// riskFlags is the set of flags of one address.
type riskFlags uint16

const (
	flagHosting riskFlags = 1 << iota
	flagTor
	flagTorExit
	flagRelay
	flagBotnet
	flagUnannounced
	flagAbuse
	flagAbuseOld // with flagAbuse: the rule was met only in the 30 to 90 day window
	flagVPN
	flagAttacker // an address on 3 or more public blocklists (stamparm/ipsum)
	flagSpam     // reported for forum or blog spam within 30 days (StopForumSpam)
	flagScanner  // a known internet-wide scanner (OpenFilters/internet-scanners); set from the record's scanner slug
	flagProxy    // on a public list of working open proxies (monosans, IPLocate, Databay, vakhov, mannfred)
)

// Reason weights. Most values are a first guess; relay and attacker were measured (below).
const (
	weightUnannounced = 20 // no network announces the address in BGP
	weightHosting     = 25
	weightRelay       = 10 // measured 2026-12-04: Apple Private Relay is as clean as plain ISP space (0 of 105,755 addresses on 3 or more blocklists)
	weightTor         = 40
	weightTorExit     = 70
	weightVPN         = 40
	weightAttacker    = 60 // on 3 or 4 public blocklists (a first guess)
	// An attacker on 5 or more lists weighs more. Measured on 2026-12-04: addresses on 5 to 7
	// lists hit our trap pages 5 times as often as those on 3 or 4 lists (3.15% against 0.62%).
	weightAttackerMany = 70
	attackerManyLists  = 5
	// A spam address weighs 40 (a first guess). Measured on 2026-12-04 on the 53,486 addresses of
	// the 30-day StopForumSpam list: only 5% are on ipsum, so it is a signal of its own. Per
	// 100,000 addresses, those that also hit our trap pages: 60 with 1 report, 106 with 2, 214
	// with 3 to 9 and 280 with 10 to 99, against 0.23 for hosting space. On an ipsum list (any
	// count): 2.4% of the addresses with 1 report and 20.6% of those with 10 to 99, so 10 or more
	// reports weigh 60.
	weightSpam      = 40
	weightSpamMany  = 60
	spamManyReports = 10
	// An open proxy weighs 75 (a first guess). Measured 2026-12-19: of 19,669 listed addresses 13.0% were on a
	// public attack blocklist, random addresses 0.004%.
	weightProxy    = 75
	weightAbuse    = 80
	weightAbuseOld = 40 // abuse met only within 90 days, not 30 (a first guess, not measured)
	// An old abuser with many hits fades slower. Measured on 2026-11-30 (small sample): the
	// share of the trap feed's addresses that are also on a public blocklist (ipsum, any
	// count) was 42% (13 of 31) for addresses last seen 31 to 90 days ago with 1000 or more
	// hits, 20% with fewer hits, and 48% for recent ones with fewer than 1000 hits.
	weightAbuseOldHeavy = 60
	abuseHeavyHits      = 1000
	weightBotnet        = 100
	// A known research or attack-surface scanner (Censys, Shodan, Shadowserver, ...) weighs 15
	// (the owner's decision, 2026-12-07). Measured on the live file that day: the attacker flag
	// sat on 18% of Censys, 41 to 56% of Palo Alto Xpanse, 81% of Driftnet, 34% of Shadowserver
	// and 44% of Shodan addresses, so scanners scored medium; the scanner rule drops attacker,
	// hosting and unannounced from the record.
	weightScanner  = 15
	furtherReason  = 5 // added for each reason after the heaviest
	riskScoreLimit = 100
)

// riskKnownFlags are the flags this builder knows (metadata description "flags", sorted); a new
// flag is added here, and a site treats a flag missing from the list as unknown.
var riskKnownFlags = []string{"abuse", "attacker", "botnet", "cloud", "connection", "hosting", "known_bot", "proxy", "relay", "scanner", "spam", "tor", "unannounced", "vpn"}

// riskBotOrder is the list of known bots (verified crawlers and fetchers that publish their
// ranges), in the order of hatchet/risk (a copy, pinned by a test there).
var riskBotOrder = []string{"googlebot", "google-special", "google-fetcher", "bingbot", "gptbot", "oai-searchbot", "oai-adsbot", "chatgpt-user", "applebot", "perplexitybot", "perplexity-user", "duckduckbot", "claudebot", "ccbot", "ahrefsbot", "mojeekbot", "seznambot", "yahoo-crawler", "mistralai-index", "mistralai-user", "amazonbot", "amzn-user", "amzn-searchbot"}

// riskBots maps each slug to its kind, `crawler` or `user` (a fetch a person triggered); a slug
// that is not here is a bad row.
var riskBots = map[string]string{"googlebot": "crawler", "google-special": "crawler", "google-fetcher": "user", "bingbot": "crawler", "gptbot": "crawler", "oai-searchbot": "crawler", "oai-adsbot": "crawler", "chatgpt-user": "user", "applebot": "crawler", "perplexitybot": "crawler", "perplexity-user": "user", "duckduckbot": "crawler", "claudebot": "crawler", "ccbot": "crawler", "ahrefsbot": "crawler", "mojeekbot": "crawler", "seznambot": "crawler", "yahoo-crawler": "crawler", "mistralai-index": "crawler", "mistralai-user": "user", "amazonbot": "crawler", "amzn-user": "user", "amzn-searchbot": "crawler"}

// betterBot reports whether slug a beats slug b on one address: a crawler beats a user fetcher,
// then the smaller slug; any slug beats none.
func betterBot(a, b string) bool {
	if b == "" {
		return a != ""
	}
	if a == "" {
		return false
	}
	if ka, kb := riskBots[a], riskBots[b]; ka != kb {
		return ka == "crawler"
	}
	return a < b
}

// riskReason is a reason of a record with its weight.
type riskReason struct {
	name   string
	weight int
}

// riskReasons lists the reasons of a flag set (tor_exit is a flag, not a reason).
func riskReasons(f riskFlags, abuseHits uint32, attackerLists uint16, spamReports uint32) []riskReason {
	var out []riskReason
	if f&flagHosting != 0 {
		out = append(out, riskReason{"hosting", weightHosting})
	}
	if f&flagUnannounced != 0 {
		out = append(out, riskReason{"unannounced", weightUnannounced})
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
	if f&flagVPN != 0 {
		out = append(out, riskReason{"vpn", weightVPN})
	}
	if f&flagAttacker != 0 {
		w := weightAttacker
		if attackerLists >= attackerManyLists {
			w = weightAttackerMany
		}
		out = append(out, riskReason{"attacker", w})
	}
	if f&flagSpam != 0 {
		w := weightSpam
		if spamReports >= spamManyReports {
			w = weightSpamMany
		}
		out = append(out, riskReason{"spam", w})
	}
	if f&flagProxy != 0 {
		out = append(out, riskReason{"proxy", weightProxy})
	}
	if f&flagAbuse != 0 {
		w := weightAbuse
		if f&flagAbuseOld != 0 {
			w = weightAbuseOld
			if abuseHits >= abuseHeavyHits {
				w = weightAbuseOldHeavy
			}
		}
		out = append(out, riskReason{"abuse", w})
	}
	if f&flagBotnet != 0 {
		out = append(out, riskReason{"botnet", weightBotnet})
	}
	if f&flagScanner != 0 {
		out = append(out, riskReason{"scanner", weightScanner})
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
func riskScore(f riskFlags, abuseHits uint32, attackerLists uint16, spamReports uint32) (int, string, []string) {
	reasons := riskReasons(f, abuseHits, attackerLists, spamReports)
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

// applyKnownRules applies the rules of the known bot and the known scanner. A known bot is not
// hosting or unannounced risk, and a known bot wins over a scanner: the scanner is dropped (also
// its key). A known scanner is not attacker, hosting or unannounced risk and carries the scanner
// flag; every other flag counts as usual.
func applyKnownRules(f riskFlags, x riskExtra) (riskFlags, riskExtra) {
	if x.bot != "" {
		f &^= flagHosting | flagUnannounced
		x.scanner = ""
	}
	if x.scanner != "" {
		f &^= flagAttacker | flagHosting | flagUnannounced
		f |= flagScanner
	} else {
		f &^= flagScanner
	}
	return f, x
}

// riskRecord builds the record of a flag set and botnet family; keys are written only when
// true or known.
func riskRecord(f riskFlags, x riskExtra) mmdbtype.Map {
	family := x.family
	f, x = applyKnownRules(f, x)
	if f&flagRelay != 0 && x.vpnProvider == "" {
		// Apple's relay ranges are all inside the generic VPN ranges; without a named
		// provider the address is the relay, not a VPN
		f &^= flagVPN
	}
	score, level, reasons := riskScore(f, x.abuseHits, x.attackerLists, x.spamReports)
	m := mmdbtype.Map{}
	if x.bot != "" {
		m["known_bot"] = mmdbtype.String(x.bot)
		m["known_bot_kind"] = mmdbtype.String(riskBots[x.bot])
	}
	if x.scanner != "" {
		m["scanner"] = mmdbtype.String(x.scanner)
	}
	if x.connection != "" {
		m["connection"] = mmdbtype.String(x.connection)
	}
	if x.near > 0 {
		m["network_flagged"] = mmdbtype.Uint16(x.near)
	}
	if x.provider != "" {
		m["cloud_provider"] = mmdbtype.String(x.provider)
		if x.region != "" {
			m["cloud_region"] = mmdbtype.String(x.region)
		}
	}
	if score == 0 {
		// A connection, cloud provider or known bot with no reason has no score keys.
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
	if f&flagVPN != 0 {
		m["vpn"] = mmdbtype.Bool(true)
		if x.vpnProvider != "" {
			m["vpn_provider"] = mmdbtype.String(x.vpnProvider)
		}
	}
	if f&flagAttacker != 0 {
		m["attacker"] = mmdbtype.Bool(true)
		if x.attackerLists > 0 {
			m["attacker_lists"] = mmdbtype.Uint16(x.attackerLists)
		}
	}
	if f&flagSpam != 0 {
		m["spam"] = mmdbtype.Bool(true)
		if x.spamReports > 0 {
			m["spam_reports"] = mmdbtype.Uint32(x.spamReports)
		}
		if x.spamLast != "" {
			m["spam_last_seen"] = mmdbtype.String(x.spamLast)
		}
	}
	if f&flagProxy != 0 {
		m["proxy"] = mmdbtype.Bool(true)
	}
	if f&flagUnannounced != 0 {
		m["unannounced"] = mmdbtype.Bool(true)
	}
	if f&flagBotnet != 0 {
		m["botnet"] = mmdbtype.Bool(true)
		if family != "" {
			m["botnet_family"] = mmdbtype.String(family)
		}
	}
	if f&flagAbuse != 0 {
		m["abuse"] = mmdbtype.Bool(true)
		if f&flagAbuseOld != 0 {
			m["abuse_old"] = mmdbtype.Bool(true)
		}
		if x.abuseHits > 0 {
			m["abuse_hits"] = mmdbtype.Uint32(x.abuseHits)
		}
		if x.abuseLast != "" {
			m["abuse_last_seen"] = mmdbtype.String(x.abuseLast)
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

// riskExtra is what a record holds besides its flags.
type riskExtra struct {
	family, connection, provider, region string
	bot                                  string // a known bot's slug
	scanner                              string // a known scanner's slug (sets flagScanner)
	vpnProvider                          string // with flagVPN
	attackerLists                        uint16 // with flagAttacker: the most blocklists that name the address
	abuseHits                            uint32 // with flagAbuse
	abuseLast                            string // YYYY-MM-DD, with flagAbuse
	spamReports                          uint32 // with flagSpam
	spamLast                             string // YYYY-MM-DD, with flagSpam
	near                                 uint16 // flagged addresses in the /24 (nearMinFlagged to 256); information only
}

// cloudProviderOrder is the fixed list of cloud provider ids; the earlier one wins when two
// providers list the same prefix (a copy of hatchet/risk's list, pinned by a test there).
var cloudProviderOrder = []string{"aws", "google", "azure", "oracle", "cloudflare", "fastly", "linode", "digitalocean", "vultr", "huawei", "hostinger"}

func cloudIndex(id string) int {
	for i, p := range cloudProviderOrder {
		if p == id {
			return i
		}
	}
	return -1
}

// recordFlags reads the flags and the extras back from a record's keys.
func recordFlags(existing mmdbtype.DataType) (riskFlags, riskExtra) {
	m, ok := existing.(mmdbtype.Map)
	if !ok {
		return 0, riskExtra{}
	}
	var f riskFlags
	for key, flag := range map[mmdbtype.String]riskFlags{"hosting": flagHosting, "tor": flagTor, "tor_exit": flagTorExit, "relay": flagRelay, "botnet": flagBotnet, "unannounced": flagUnannounced, "abuse": flagAbuse, "abuse_old": flagAbuseOld, "vpn": flagVPN, "attacker": flagAttacker, "spam": flagSpam, "proxy": flagProxy} {
		if v, ok := m[key].(mmdbtype.Bool); ok && bool(v) {
			f |= flag
		}
	}
	family, _ := m["botnet_family"].(mmdbtype.String)
	conn, _ := m["connection"].(mmdbtype.String)
	prov, _ := m["cloud_provider"].(mmdbtype.String)
	region, _ := m["cloud_region"].(mmdbtype.String)
	bot, _ := m["known_bot"].(mmdbtype.String)
	scanner, _ := m["scanner"].(mmdbtype.String)
	var hits uint32
	if v, ok := m["abuse_hits"].(mmdbtype.Uint32); ok {
		hits = uint32(v)
	}
	last, _ := m["abuse_last_seen"].(mmdbtype.String)
	var spamReports uint32
	if v, ok := m["spam_reports"].(mmdbtype.Uint32); ok {
		spamReports = uint32(v)
	}
	spamLast, _ := m["spam_last_seen"].(mmdbtype.String)
	vpnProv, _ := m["vpn_provider"].(mmdbtype.String)
	var lists uint16
	if v, ok := m["attacker_lists"].(mmdbtype.Uint16); ok {
		lists = uint16(v)
	}
	var near uint16
	if v, ok := m["network_flagged"].(mmdbtype.Uint16); ok {
		near = uint16(v)
	}
	return f, riskExtra{near: near, attackerLists: lists, bot: string(bot), scanner: string(scanner), vpnProvider: string(vpnProv), family: string(family), connection: string(conn), provider: string(prov), region: string(region), abuseHits: hits, abuseLast: string(last), spamReports: spamReports, spamLast: string(spamLast)}
}

// riskRow is one valid input row.
type riskRow struct {
	prefix netip.Prefix
	kind   string
	value  string
}

type riskStats struct {
	rows, hosting, tor, exits, vpn, relay, botnet, attacker, abuse, connection, cloud, bot, scanner, unannounced, skipped int
	// spam is the number of spam rows (not in the summary line, which hatchet parses; printed as
	// its own line, like near)
	spam int
	// proxy is the number of proxy rows (printed as its own line, like spam)
	proxy int
	// networkTypes is the number of network rows with a type (isp, business, education,
	// government or gateway; not in the summary line; printed as its own line, like spam)
	networkTypes int
	// typedNetworks is the number of networks listed in the "#network-types" line (0 when the
	// line is absent; printed as its own line)
	typedNetworks int
	// connectionOnHosting counts the parts of the tree whose connection was dropped because hosting wins
	// (not in the printed line).
	connectionOnHosting int
	// near is the number of IPv4 /24s with nearMinFlagged or more flagged addresses (not in the
	// summary line, which hatchet parses; printed as its own line)
	near int
}

// nearMinFlagged is the fewest distinct single IPv4 addresses with a botnet, attacker or abuse
// flag that make a /24 carry the key network_flagged on every address. Information only, never
// in the score: measured 2026-12-03 on two snapshots of a public blocklist 4 days apart, an
// unlisted address was newly listed 0.0015% of the time in a /24 with none listed, 0.8% with 5
// to 9, 1.5% with 10 to 29 and 4.5% with 30 or more, too low per address for a score.
const nearMinFlagged = 5

// nearSummary is the line printed after the summary line.
func nearSummary(s riskStats) string {
	return fmt.Sprintf("near: %d /24s with %d or more flagged addresses", s.near, nearMinFlagged)
}

// spamSummary is the line printed after the summary line.
func spamSummary(s riskStats) string {
	return fmt.Sprintf("spam: %d addresses", s.spam)
}

// proxySummary is the line printed after the summary line.
func proxySummary(s riskStats) string {
	return fmt.Sprintf("proxy: %d addresses", s.proxy)
}

// networkTypesSummary is the line printed after the summary line when network rows had a type.
func networkTypesSummary(s riskStats) string {
	return fmt.Sprintf("network types: %d prefixes", s.networkTypes)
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

// publicBlocks returns the CIDRs that cover base minus every non-public block (the largest
// ones, in address order).
func publicBlocks(base netip.Prefix) []netip.Prefix {
	for _, n := range riskNonPublic {
		if n.Bits() <= base.Bits() && n.Overlaps(base) {
			return nil
		}
	}
	clean := true
	for _, n := range riskNonPublic {
		if n.Overlaps(base) {
			clean = false
			break
		}
	}
	if clean {
		return []netip.Prefix{base}
	}
	a := base.Addr()
	lo := netip.PrefixFrom(a, base.Bits()+1)
	hiAddr := a.As16()
	bit := base.Bits() + 1
	if a.Is4() {
		b4 := a.As4()
		b4[(bit-1)/8] |= 0x80 >> ((bit - 1) % 8)
		hi := netip.PrefixFrom(netip.AddrFrom4(b4), bit)
		return append(publicBlocks(lo), publicBlocks(hi)...)
	}
	hiAddr[(bit-1)/8] |= 0x80 >> ((bit - 1) % 8)
	hi := netip.PrefixFrom(netip.AddrFrom16(hiAddr), bit)
	return append(publicBlocks(lo), publicBlocks(hi)...)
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

// riskConnections are the values of a connection row (the type of one /24).
var riskConnections = map[string]bool{"residential": true, "mobile": true, "business": true, "education": true}

// riskNetworkTypes are the values of a network row besides hosting and empty: the type of the
// announced prefix, written as the record's connection. A connection row of a /24 replaces it.
var riskNetworkTypes = map[string]bool{"isp": true, "business": true, "education": true, "government": true, "gateway": true}

// riskScannerSlug reports whether v is 1 to 32 bytes of a-z, 0-9 and -.
func riskScannerSlug(v string) bool {
	return len(v) <= 32 && validCloudRegion(v)
}

// scannerDrops reports whether a scanner rule drops the attacker flag of address a: a scanner
// prefix covers it and no known bot prefix does (a known bot wins over a scanner).
func scannerDrops(a netip.Addr, scanners, bots map[netip.Prefix]bool) bool {
	covered := func(set map[netip.Prefix]bool) bool {
		for bits := a.BitLen(); bits >= 0; bits-- {
			if p, err := a.Prefix(bits); err == nil && set[p] {
				return true
			}
		}
		return false
	}
	return len(scanners) > 0 && covered(scanners) && !covered(bots)
}

// validCloudRegion reports whether r is 1 to 48 bytes of a-z, 0-9 and -.
func validCloudRegion(r string) bool {
	if len(r) == 0 || len(r) > 48 {
		return false
	}
	for i := 0; i < len(r); i++ {
		c := r[i]
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
			return false
		}
	}
	return true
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

// vpnProvider returns the trimmed slug when it is 1 to 32 bytes of a-z, 0-9 and -, else "".
func vpnProvider(v string) string {
	if len(v) == 0 || len(v) > 32 {
		return ""
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
			return ""
		}
	}
	return v
}

// parseAbuse reads an abuse value "<hits> <YYYY-MM-DD> [recent|old]": hits 1 to 4e9, a valid date;
// no third field is recent.
func parseAbuse(v string) (hits uint32, last string, old, ok bool) {
	f := strings.Fields(v)
	if len(f) != 2 && len(f) != 3 {
		return 0, "", false, false
	}
	if len(f) == 3 {
		switch f[2] {
		case "recent":
		case "old":
			old = true
		default:
			return 0, "", false, false
		}
	}
	n, err := strconv.ParseUint(f[0], 10, 32)
	if err != nil || n < 1 || n > 4_000_000_000 {
		return 0, "", false, false
	}
	d, err := time.Parse("2006-01-02", f[1])
	if err != nil || d.Format("2006-01-02") != f[1] {
		return 0, "", false, false
	}
	return uint32(n), f[1], old, true
}

// parseSpam reads a spam value "<reports> <YYYY-MM-DD>": reports 1 to 4e9, a valid date.
func parseSpam(v string) (reports uint32, last string, ok bool) {
	if len(strings.Fields(v)) != 2 {
		return 0, "", false
	}
	reports, last, old, ok := parseAbuse(v)
	return reports, last, ok && !old
}

func formatAbuse(hits uint32, last string, old bool) string {
	age := "recent"
	if old {
		age = "old"
	}
	return strconv.FormatUint(uint64(hits), 10) + " " + last + " " + age
}

// networkRank orders the values of a network row: empty, a type, hosting.
func networkRank(value string) int {
	switch value {
	case "":
		return 0
	case "hosting":
		return 2
	}
	return 1
}

// typedNetworksSummary is the line printed after the summary line when the input had a
// "#network-types" line.
func typedNetworksSummary(s riskStats) string {
	return fmt.Sprintf("network types: %d networks", s.typedNetworks)
}

// riskSummary is the line printed after a build.
func riskSummary(path string, s riskStats) string {
	return fmt.Sprintf("wrote %s (%d rows, %d hosting prefixes, %d tor addresses, %d exits, %d vpn prefixes, %d relay prefixes, %d botnet addresses, %d attacker addresses, %d abuse addresses, %d connection prefixes, %d cloud prefixes, %d bot prefixes, %d scanner prefixes, %d unannounced seed blocks, %d skipped)",
		path, s.rows, s.hosting, s.tor, s.exits, s.vpn, s.relay, s.botnet, s.attacker, s.abuse, s.connection, s.cloud, s.bot, s.scanner, s.unannounced, s.skipped)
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
		if value != "" && value != "hosting" && !riskNetworkTypes[value] {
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
	case "cloud":
		id, region, hasRegion := strings.Cut(value, "/")
		if cloudIndex(id) < 0 || (hasRegion && !validCloudRegion(region)) {
			return riskRow{}, false
		}
		if (is4 && (bits < 8 || bits > 32)) || (!is4 && bits < 16) {
			return riskRow{}, false
		}
	case "bot":
		if riskBots[value] == "" {
			return riskRow{}, false
		}
		if (is4 && (bits < 16 || bits > 32)) || (!is4 && (bits < 32 || bits > 128)) {
			return riskRow{}, false
		}
	case "scanner":
		if !riskScannerSlug(value) {
			return riskRow{}, false
		}
		if (is4 && (bits < 8 || bits > 32)) || (!is4 && (bits < 24 || bits > 128)) {
			return riskRow{}, false
		}
	case "connection":
		if !riskConnections[value] {
			return riskRow{}, false
		}
		if (is4 && (bits < 16 || bits > 32)) || (!is4 && (bits < 32 || bits > 64)) {
			return riskRow{}, false
		}
	case "vpn":
		value = vpnProvider(value)
		if (is4 && (bits < 12 || bits > 32)) || (!is4 && bits < 24) {
			return riskRow{}, false
		}
	case "attacker":
		n, err := strconv.ParseUint(value, 10, 16)
		if err != nil || n < 1 || !is4 || bits != 32 {
			return riskRow{}, false
		}
		value = strconv.FormatUint(n, 10)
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
	case "spam":
		// an IPv4 /32, or an IPv6 /64 to /128 (IPv6 spam is keyed by its /64, like abuse)
		if (is4 && bits != 32) || (!is4 && bits < 64) {
			return riskRow{}, false
		}
		reports, last, ok := parseSpam(value)
		if !ok {
			return riskRow{}, false
		}
		value = strconv.FormatUint(uint64(reports), 10) + " " + last
	case "proxy":
		// an IPv4 address only
		value = ""
		if !is4 || bits != 32 {
			return riskRow{}, false
		}
	case "abuse":
		if (is4 && bits != 32) || (!is4 && bits < 64) {
			return riskRow{}, false
		}
		hits, last, old, ok := parseAbuse(value)
		if !ok {
			return riskRow{}, false
		}
		value = formatAbuse(hits, last, old)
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
// The first line of the file may be "#skipped tor,botnet": the flags the collector could not read.
// readRisk stores them (sorted, validated) in head.skipped; a malformed line is an error. The
// line "#network-types gateway=1,2;isp=3" may follow it (once): the networks whose type differs
// from the type of their category; its text is stored in head.networkTypes.
func readRisk(path string, head *riskHeader) ([]riskRow, int, error) {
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
	br := bufio.NewReader(&capReader{r: gz, left: riskMaxBytes})
	if peek, _ := br.Peek(len(skippedLine)); string(peek) == skippedLine {
		line, err := br.ReadSlice('\n')
		if err != nil && err != io.EOF {
			return nil, 0, errors.New("malformed #skipped line")
		}
		list, err := parseSkipped(strings.TrimSpace(string(line[len(skippedLine):])))
		if err != nil || len(list) == 0 {
			return nil, 0, errors.New("malformed #skipped line")
		}
		head.skipped = list
	}
	if peek, _ := br.Peek(len(networkTypesLineStart)); string(peek) == networkTypesLineStart {
		line, err := readLongLine(br, riskMaxTypesLine)
		if err != nil {
			return nil, 0, errors.New("malformed #network-types line")
		}
		text, n, err := parseNetworkTypes(string(line[len(networkTypesLineStart):]))
		if err != nil {
			return nil, 0, errors.New("malformed #network-types line")
		}
		head.networkTypes, head.typedNetworks = text, n
	}
	r := csv.NewReader(br)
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
	var head riskHeader
	rows, skipped, err := readRisk(inPath, &head)
	return buildRiskRows(rows, skipped, err, head, outPath)
}

// riskHeader is what the optional first lines of the input hold.
type riskHeader struct {
	skipped       []string // the flags the collector could not read ("#skipped")
	networkTypes  string   // the canonical list of "#network-types", without the line start
	typedNetworks int      // the number of networks in networkTypes
}

// networkTypesLineStart starts the optional line after "#skipped": "#network-types gateway=1,2;isp=3".
const networkTypesLineStart = "#network-types "

const (
	// riskMaxTypesLine caps the "#network-types" line in bytes, riskMaxTypedNetworks the networks
	// in it (production has about 4,400). Data rows keep the caps they had.
	riskMaxTypesLine     = 400_000
	riskMaxTypedNetworks = 20_000
)

// readLongLine reads one line, with its line break, of at most max bytes (the reader's buffer is
// smaller than that).
func readLongLine(br *bufio.Reader, max int) ([]byte, error) {
	var line []byte
	for {
		part, err := br.ReadSlice('\n')
		line = append(line, part...)
		if len(line) > max {
			return nil, errors.New("line too long")
		}
		if err == nil {
			return line, nil
		}
		if err != bufio.ErrBufferFull {
			return nil, err
		}
	}
}

// parseNetworkTypes reads the text after "#network-types ": "type=asn,asn;type=asn", with the
// types in alphabetical order, each type once and only from the network types, the ASNs decimal
// without sign or leading zero (1 to 4294967295), ascending within a type, each ASN in one type
// only, at most riskMaxTypedNetworks in all. The text must end in one line break. It returns the
// text without it (it is canonical) and the number of networks. Any other text is an error.
func parseNetworkTypes(text string) (string, int, error) {
	text, ok := strings.CutSuffix(text, "\n")
	if !ok || text == "" {
		return "", 0, errors.New("#network-types: bad line")
	}
	seen := map[uint32]bool{}
	last, total := "", 0
	for _, part := range strings.Split(text, ";") {
		typ, list, ok := strings.Cut(part, "=")
		if !ok || (typ != "hosting" && !riskNetworkTypes[typ]) || typ <= last {
			return "", 0, errors.New("#network-types: bad type")
		}
		last = typ
		var prev uint64
		for _, a := range strings.Split(list, ",") {
			n, ok := parseTypedASN(a)
			if !ok || n <= prev || seen[uint32(n)] {
				return "", 0, errors.New("#network-types: bad ASN")
			}
			prev = n
			seen[uint32(n)] = true
			total++
			if total > riskMaxTypedNetworks {
				return "", 0, errors.New("#network-types: too many networks")
			}
		}
	}
	return text, total, nil
}

// parseTypedASN reads a decimal ASN of 1 to 4294967295 without sign or leading zero.
func parseTypedASN(text string) (uint64, bool) {
	if text == "" || len(text) > 10 || text[0] == '0' {
		return 0, false
	}
	for i := 0; i < len(text); i++ {
		if text[i] < '0' || text[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.ParseUint(text, 10, 64)
	return n, err == nil && n <= 4294967295
}

// skippedLine starts the optional first line of the input: "#skipped tor,botnet".
const skippedLine = "#skipped "

// parseSkipped reads a skipped list: comma-separated names from riskKnownFlags;
// the result is sorted and without repeats. An empty text is none.
func parseSkipped(text string) ([]string, error) {
	set := map[string]bool{}
	for _, name := range strings.Split(text, ",") {
		name = strings.TrimSpace(name)
		if name == "" && text == "" {
			continue
		}
		if name == "" || len(name) > 32 {
			return nil, errors.New("#skipped: a flag name is empty or too long")
		}
		if !slices.Contains(riskKnownFlags, name) {
			return nil, errors.New("#skipped: an unknown flag name")
		}
		set[name] = true
	}
	var out []string
	for name := range set {
		out = append(out, name)
	}
	sort.Strings(out)
	return out, nil
}

// buildRiskRows builds the file from the rows read. unknownFlags are the flags the collector could
// not read (the "#skipped" line): they are written to the metadata description under "skipped"
// (sorted, comma-separated; absent when none), so a reader knows they are unknown, not false.
func buildRiskRows(rows []riskRow, skipped int, err error, head riskHeader, outPath string) (riskStats, error) {
	unknownFlags := head.skipped
	stats := riskStats{skipped: skipped, typedNetworks: head.typedNetworks}
	if err != nil {
		return stats, err
	}
	if len(rows) == 0 {
		return stats, errors.New("no valid rows")
	}
	kindOrder := map[string]int{"network": 0, "connection": 1, "cloud": 2, "bot": 3, "relay": 4, "tor": 5, "vpn": 6, "botnet": 7, "abuse": 8, "attacker": 9, "spam": 10, "scanner": 11, "proxy": 12}
	sort.Slice(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if kindOrder[a.kind] != kindOrder[b.kind] {
			return kindOrder[a.kind] < kindOrder[b.kind]
		}
		if (a.kind == "network" || a.kind == "cloud") && a.prefix.Bits() != b.prefix.Bits() {
			return a.prefix.Bits() < b.prefix.Bits()
		}
		if c := a.prefix.Addr().Compare(b.prefix.Addr()); c != 0 {
			return c < 0
		}
		if a.prefix.Bits() != b.prefix.Bits() {
			return a.prefix.Bits() < b.prefix.Bits()
		}
		if a.kind == "cloud" {
			// the same prefix from two providers: the later one first, so the earlier one is
			// applied last and wins
			ia, ib := cloudIndex(strings.SplitN(a.value, "/", 2)[0]), cloudIndex(strings.SplitN(b.value, "/", 2)[0])
			if ia != ib {
				return ia > ib
			}
		}
		if a.kind == "network" && a.value != b.value {
			// the same network twice: the later one is applied last and wins, so hosting wins over
			// a type, and a type over empty
			return networkRank(a.value) < networkRank(b.value)
		}
		return a.value < b.value
	})

	// "flags" lists every flag this build knows, so a reader can tell a flag the build does not
	// know (an older file) from one that is false.
	desc := map[string]string{"en": "openipdata.org IP risk flags", "flags": strings.Join(riskKnownFlags, ",")}
	if len(unknownFlags) > 0 {
		desc["skipped"] = strings.Join(unknownFlags, ",")
	}
	// the networks whose type differs from their category's (already canonical)
	if head.networkTypes != "" {
		desc["network_types"] = head.networkTypes
	}
	writer, err := newWriterDesc("OpenIPData-Risk", desc)
	if err != nil {
		return stats, err
	}
	// Each distinct (flags, extras) record is built once and shared.
	type recKey struct {
		f riskFlags
		x riskExtra
	}
	cache := map[recKey]mmdbtype.Map{}
	record := func(f riskFlags, x riskExtra) mmdbtype.DataType {
		if f&flagTorExit != 0 {
			f |= flagTor
		}
		f, x = applyKnownRules(f, x)
		if f&flagBotnet == 0 {
			x.family = ""
		}
		if f&flagVPN == 0 {
			x.vpnProvider = ""
		}
		if f&flagAttacker == 0 {
			x.attackerLists = 0
		}
		if f&flagAbuse == 0 {
			x.abuseHits, x.abuseLast = 0, ""
			f &^= flagAbuseOld
		}
		if f&flagSpam == 0 {
			x.spamReports, x.spamLast = 0, ""
		}
		k := recKey{f, x}
		m, ok := cache[k]
		if !ok {
			m = riskRecord(f, x)
			cache[k] = m
		}
		if m == nil {
			return nil
		}
		return m
	}
	// merge adds a flag and the extras in add to the record there: the smallest known family
	// wins, a connection or a cloud provider replaces the one there.
	merge := func(addFlags riskFlags, add riskExtra) inserter.Func {
		return func(existing mmdbtype.DataType) (mmdbtype.DataType, error) {
			f, old := recordFlags(existing)
			x := old
			if add.connection != "" {
				x.connection = add.connection
			}
			if add.provider != "" {
				x.provider, x.region = add.provider, add.region
			}
			if add.near > 0 {
				x.near = add.near
			}
			// hosting wins: a record with the hosting flag keeps no connection
			if (f|addFlags)&flagHosting != 0 && x.connection != "" {
				x.connection = ""
				stats.connectionOnHosting++
			}
			// a crawler beats a user fetcher, then the smallest slug
			if betterBot(add.bot, old.bot) {
				x.bot = add.bot
			}
			// the smallest scanner slug wins (a known bot beats it when the record is built)
			if add.scanner != "" && (old.scanner == "" || add.scanner < old.scanner) {
				x.scanner = add.scanner
			}
			// the most blocklists win
			if add.attackerLists > old.attackerLists {
				x.attackerLists = add.attackerLists
			}
			// a known provider wins over none, then the smallest slug
			if add.vpnProvider != "" && (old.vpnProvider == "" || add.vpnProvider < old.vpnProvider) {
				x.vpnProvider = add.vpnProvider
			}
			if add.family != "" && (old.family == "" || add.family < old.family) {
				x.family = add.family
			}
			nf := f | addFlags
			if addFlags&flagSpam != 0 {
				// the most reports win, then the later date
				if add.spamReports > x.spamReports {
					x.spamReports = add.spamReports
				}
				if add.spamLast > x.spamLast {
					x.spamLast = add.spamLast
				}
			}
			if addFlags&flagAbuse != 0 {
				// recent wins over old, then the higher hits, then the later date
				addOld := addFlags&flagAbuseOld != 0
				had := f&flagAbuse != 0
				oldThere := had && f&flagAbuseOld != 0
				switch {
				case !had:
					x.abuseHits, x.abuseLast = add.abuseHits, add.abuseLast
				case oldThere && !addOld:
					nf &^= flagAbuseOld
					x.abuseHits, x.abuseLast = add.abuseHits, add.abuseLast
				case !oldThere && addOld:
					nf &^= flagAbuseOld
				default:
					if add.abuseHits > x.abuseHits {
						x.abuseHits = add.abuseHits
					}
					if add.abuseLast > x.abuseLast {
						x.abuseLast = add.abuseLast
					}
				}
			}
			return record(nf, x), nil
		}
	}
	// Every public address starts as unannounced; the network rows (the announced prefixes)
	// then replace or clear it. Without a network row nothing is known, so nothing is added.
	// flagged counts the distinct single IPv4 addresses with a botnet, attacker or abuse row, per /24.
	// An attacker row inside a known scanner's prefix is dropped from the record (and a scanner
	// prefix inside a known bot's is not), so it does not count either.
	scannerSet, botSet := map[netip.Prefix]bool{}, map[netip.Prefix]bool{}
	for _, row := range rows {
		switch row.kind {
		case "scanner":
			scannerSet[row.prefix] = true
		case "bot":
			botSet[row.prefix] = true
		}
	}
	flagged := map[netip.Addr]bool{}
	for _, row := range rows {
		if a := row.prefix.Addr(); a.Is4() && row.prefix.Bits() == 32 && (row.kind == "botnet" || row.kind == "attacker" || row.kind == "abuse") {
			if row.kind == "attacker" && scannerDrops(a, scannerSet, botSet) {
				continue
			}
			flagged[a] = true
		}
	}
	hasNetwork := false
	for _, row := range rows {
		if row.kind == "network" {
			hasNetwork = true
			break
		}
	}
	if hasNetwork {
		un := record(flagUnannounced, riskExtra{})
		for _, base := range []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0"), globalV6} {
			for _, p := range publicBlocks(base) {
				if err := writer.InsertFunc(ipNet(p), inserter.ReplaceWith(un)); err != nil {
					return stats, errors.New("insert an unannounced block")
				}
				stats.unannounced++
			}
		}
	}
	for _, row := range rows {
		var fn inserter.Func
		switch row.kind {
		case "network":
			switch {
			case row.value == "hosting":
				fn = inserter.ReplaceWith(record(flagHosting, riskExtra{}))
				stats.hosting++
			case row.value != "":
				// a typed network: its connection, until a /24 connection row replaces it
				fn = inserter.ReplaceWith(record(0, riskExtra{connection: row.value}))
				stats.networkTypes++
			default:
				fn = inserter.Remove
			}
		case "connection":
			fn = merge(0, riskExtra{connection: row.value})
			stats.connection++
		case "cloud":
			id, region, _ := strings.Cut(row.value, "/")
			fn = merge(0, riskExtra{provider: id, region: region})
			stats.cloud++
		case "bot":
			fn = merge(0, riskExtra{bot: row.value})
			stats.bot++
		case "scanner":
			fn = merge(0, riskExtra{scanner: row.value})
			stats.scanner++
		case "relay":
			fn = merge(flagRelay, riskExtra{})
			stats.relay++
		case "tor":
			add := flagTor
			if row.value == "exit" {
				add |= flagTorExit
				stats.exits++
			}
			fn = merge(add, riskExtra{})
			stats.tor++
		case "vpn":
			fn = merge(flagVPN, riskExtra{vpnProvider: row.value})
			stats.vpn++
		case "attacker":
			n, _ := strconv.ParseUint(row.value, 10, 16)
			fn = merge(flagAttacker, riskExtra{attackerLists: uint16(n)})
			stats.attacker++
		case "botnet":
			fn = merge(flagBotnet, riskExtra{family: row.value})
			stats.botnet++
		case "spam":
			reports, last, _ := parseSpam(row.value)
			fn = merge(flagSpam, riskExtra{spamReports: reports, spamLast: last})
			stats.spam++
		case "proxy":
			fn = merge(flagProxy, riskExtra{})
			stats.proxy++
		case "abuse":
			hits, last, old, _ := parseAbuse(row.value)
			add := flagAbuse
			if old {
				add |= flagAbuseOld
			}
			fn = merge(add, riskExtra{abuseHits: hits, abuseLast: last})
			stats.abuse++
		}
		if err := writer.InsertFunc(ipNet(row.prefix), fn); err != nil {
			return stats, fmt.Errorf("insert a %s row: %w", row.kind, err)
		}
		stats.rows++
	}
	// Neighbours: every address of a /24 with enough flagged addresses gets the count, whether
	// flagged or not, with or without another record.
	perNet := map[netip.Prefix]int{}
	for a := range flagged {
		p, _ := a.Prefix(24)
		perNet[p]++
	}
	nets := make([]netip.Prefix, 0, len(perNet))
	for p, n := range perNet {
		if n >= nearMinFlagged {
			nets = append(nets, p)
		}
	}
	sort.Slice(nets, func(i, j int) bool { return nets[i].Addr().Less(nets[j].Addr()) })
	for _, p := range nets {
		if err := writer.InsertFunc(ipNet(p), merge(0, riskExtra{near: uint16(perNet[p])})); err != nil {
			return stats, errors.New("insert a neighbours row")
		}
		stats.near++
	}
	return stats, writeAtomic(writer, outPath)
}
