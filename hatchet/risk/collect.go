package risk

import (
	"compress/gzip"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"openipdata.org/hatchet/schema"
)

// CollectOutput is the task output: counts only.
type CollectOutput struct {
	NetworksCached         bool           `json:"networks_cached"`
	ConnectionCached       bool           `json:"connection_cached"`
	ConnectionRead         int            `json:"connection_read"`                     // rows read from Postgres in this run
	ConnectionStale        bool           `json:"connection_stale,omitempty"`          // the read failed; the last good result is used
	ConnectionAgeHours     *int           `json:"connection_read_age_hours,omitempty"` // now minus the newest row read, when known
	Networks               int            `json:"networks"`
	Prefixes               int            `json:"prefixes"`
	HostingNetworks        int            `json:"hosting_networks"` // after the PeeringDB ISP rule and the users rule
	PDBISPNetworks         int            `json:"pdb_isp_networks"` // hosting networks cleared by the PeeringDB ISP rule
	PDBISPSkipped          bool           `json:"pdb_isp_skipped,omitempty"`
	UsersStatus            string         `json:"users_status"`   // downloaded, cached, recent, saved copy or skipped
	UsersNetworks          int            `json:"users_networks"` // ASNs with a good user estimate
	UsersBad               int            `json:"users_bad"`
	UsersHostingCleared    int            `json:"users_hosting_cleared"`    // hosting networks made isp by the users rule
	UsersBusinessCleared   int            `json:"users_business_cleared"`   // business networks made isp by the users rule
	ContentHostingNetworks int            `json:"content_hosting_networks"` // business networks made hosting by PeeringDB type Content
	HandHostingNetworks    int            `json:"hand_hosting_networks"`    // networks of the hand table alwaysHosting
	GatewayNetworks        int            `json:"gateway_networks"`         // networks of the hand table companyGateways
	GatewayPrefixes        int            `json:"gateway_prefixes"`         // network rows made gateway by the hand table gatewayPrefixes
	NetworkTypeChanges     int            `json:"network_type_changes"`     // networks whose final type differs from their category's (listed in the input's "#network-types" line)
	HostingPrefixes        int            `json:"hosting_prefixes"`
	NetworkTypes           map[string]int `json:"network_types"` // prefixes per network type; the unknown ones are not counted
	BadPrefixes            int            `json:"bad_prefixes"`
	Categories             map[string]int `json:"categories"`
	TorAddresses           int            `json:"tor_addresses"`
	TorExits               int            `json:"tor_exits"`
	TorNewestAgeHours      int            `json:"tor_newest_age_hours"`
	BotnetNewestAgeDays    int            `json:"botnet_newest_age_days"`
	BotnetCDNDropped       int            `json:"botnet_cdn_dropped"`
	AttackerAddresses      int            `json:"attacker_addresses"`
	AttackerNewestAge      int            `json:"attacker_newest_age_hours"`
	SpamAddresses          int            `json:"spam_addresses"`     // spam rows: IPv4 addresses and IPv6 /64s
	SpamIPv6Networks       int            `json:"spam_ipv6_networks"` // the IPv6 /64 rows among them
	SpamNewestAge          int            `json:"spam_newest_age_hours"`
	ProxyAddresses         int            `json:"proxy_addresses"`
	ProxyNewestAge         int            `json:"proxy_newest_age_hours"`
	C2FeedAddresses        int            `json:"c2_feed_addresses"`
	C2FeedSources          map[string]int `json:"c2_feed_sources,omitempty"`
	C2FeedNewestAge        map[string]int `json:"c2_feed_newest_age_hours,omitempty"`
	VPNPrefixes            int            `json:"vpn_prefixes"`
	VPNProviders           map[string]int `json:"vpn_providers,omitempty"`
	VPNNamedByNetwork      int            `json:"vpn_named_by_network"` // vpn rows with no provider that got one from the provider's own network
	VPNNewestAgeHours      int            `json:"vpn_newest_age_hours"`
	RelayPrefixes          int            `json:"relay_prefixes"`
	BotnetAddresses        int            `json:"botnet_addresses"`
	AbuseAddresses         int            `json:"abuse_addresses"`
	AbuseRecent            int            `json:"abuse_recent"`
	AbuseOld               int            `json:"abuse_old"`
	AbuseNewestAgeHours    int            `json:"abuse_newest_age_hours"`
	RelayBad               int            `json:"relay_bad"`
	ConnectionNets         int            `json:"connection_nets"`
	ConnByWords            int            `json:"connection_by_words"`
	ConnByDomain           int            `json:"connection_by_domain"`
	ConnDomains            int            `json:"connection_domains_learned"`
	ConnKinds              map[string]int `json:"connection_kinds,omitempty"`
	ConnBad                int            `json:"connection_bad"`
	RelayStatus            string         `json:"relay_status"`
	ConnWhoisObjects       int            `json:"connection_whois_objects"`
	ConnWhoisMobile        int            `json:"connection_whois_mobile"`
	ConnWhoisAdded         int            `json:"connection_whois_added"`
	ConnWhoisStatus        string         `json:"connection_whois_status"`
	CloudPrefixes          int            `json:"cloud_prefixes"`
	CloudByProvider        map[string]int `json:"cloud_by_provider,omitempty"`
	CloudRegions           map[string]int `json:"cloud_regions,omitempty"`
	CloudSkipped           []string       `json:"cloud_skipped,omitempty"`
	BotPrefixes            int            `json:"bot_prefixes"`
	Bots                   map[string]int `json:"bots,omitempty"`
	BotsLeftOut            []string       `json:"bots_left_out,omitempty"`
	BotsBad                int            `json:"bots_bad"`
	ScannerPrefixes        int            `json:"scanner_prefixes"`
	ScannerV4              int            `json:"scanner_v4_prefixes"`
	ScannerV6              int            `json:"scanner_v6_prefixes"`
	ScannerNames           int            `json:"scanner_names"`
	ScannersLeftOut        int            `json:"scanner_files_left_out"`
	ScannersBadNames       int            `json:"scanner_bad_names"`
	ScannersBad            int            `json:"scanners_bad"`
	SkippedFlags           []string       `json:"skipped_flags,omitempty"`
	Rows                   int            `json:"rows"`
	Bytes                  int64          `json:"bytes"`
}

// inputRow is one row of the input file.
type inputRow struct {
	prefix netip.Prefix
	kind   string // network, connection, cloud, bot, scanner, relay, tor, vpn, botnet, attacker, spam, proxy or abuse
	value  string // the bot slug (bot), the scanner slug (scanner), the network type or empty (network: hosting, isp, business, education, government, gateway), the kind (connection), exit (tor), the malware name (botnet), the provider slug (vpn), "<hits> <YYYY-MM-DD> recent|old" (abuse), "<reports> <YYYY-MM-DD>" (spam), else empty
}

// sortRows orders rows by kind, then address, then prefix length, then value, so the same data
// gives the same file.
func sortRows(rows []inputRow) {
	sort.Slice(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if a.kind != b.kind {
			return a.kind < b.kind
		}
		if c := a.prefix.Addr().Compare(b.prefix.Addr()); c != 0 {
			return c < 0
		}
		if a.prefix.Bits() != b.prefix.Bits() {
			return a.prefix.Bits() < b.prefix.Bits()
		}
		return a.value < b.value
	})
}

// writeInput sorts rows and writes the gzipped CSV through a temporary file. The gzip header
// carries no time and no name.
func writeInput(path string, rows []inputRow, skipped []string, typeChanges map[int64]string) (int64, error) {
	sortRows(rows)
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return 0, err
	}
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o640)
	if err != nil {
		return 0, err
	}
	defer os.Remove(tmp)
	gz := gzip.NewWriter(f)
	// The flags that could not be read are the first line, inside the file, so one rename covers both.
	if len(skipped) > 0 {
		list := append([]string(nil), skipped...)
		sort.Strings(list)
		gz.Write([]byte("#skipped " + strings.Join(list, ",") + "\n"))
	}
	// The networks whose type differs from their category's follow, for the builder's metadata.
	if line := typeChangesLine(typeChanges); line != "" {
		gz.Write([]byte(line + "\n"))
	}
	w := csv.NewWriter(gz)
	w.Write([]string{"prefix", "kind", "value"})
	for _, r := range rows {
		w.Write([]string{r.prefix.String(), r.kind, r.value})
	}
	w.Flush()
	if err := errors.Join(w.Error(), gz.Close(), f.Close()); err != nil {
		return 0, err
	}
	if err := os.Rename(tmp, path); err != nil {
		return 0, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	return info.Size(), nil
}

// torRows is what the Tor table gave.
type torData struct {
	rows  []inputRow
	exits int
}

// newestSeen returns the newest last_seen_at of a table (never later than now) (a fixed name, never input). ok is false
// when the table is missing or empty, or when that time is older than maxAge before now.
func newestSeen(ctx context.Context, conn *pgx.Conn, table string, now time.Time, maxAge time.Duration) (newest time.Time, ok bool, err error) {
	var reg *string
	if err := conn.QueryRow(ctx, `SELECT to_regclass($1)::text`, table).Scan(&reg); err != nil {
		return newest, false, err
	}
	if reg == nil {
		return newest, false, nil
	}
	var t *time.Time
	if err := conn.QueryRow(ctx, `SELECT LEAST(max(last_seen_at), $1) FROM `+table, now).Scan(&t); err != nil {
		return newest, false, err
	}
	if t == nil || now.Sub(*t) > maxAge {
		return newest, false, nil
	}
	return *t, true, nil
}

// readTor reads the Tor addresses seen within torWindow before the newest seen time of the
// table. ok is false when the table is missing or empty or its newest time is older than
// torMaxAge; the caller then skips the flag. age is the age of that newest time.
func readTor(ctx context.Context, conn *pgx.Conn, now time.Time) (data torData, age time.Duration, ok bool, err error) {
	newest, ok, err := newestSeen(ctx, conn, "public.tor_relays", now, torMaxAge)
	if err != nil || !ok {
		return data, 0, false, err
	}
	age = now.Sub(newest)
	cutoff := newest.Add(-torWindow)
	rows, err := conn.Query(ctx, `SELECT host(ip), COALESCE(exit_seen_at > $1, false) FROM public.tor_relays WHERE last_seen_at > $1`, cutoff)
	if err != nil {
		return data, 0, false, err
	}
	defer rows.Close()
	for rows.Next() {
		var text string
		var exit bool
		if err := rows.Scan(&text, &exit); err != nil {
			return data, 0, false, err
		}
		addr, perr := netip.ParseAddr(text)
		if perr != nil {
			continue
		}
		row := inputRow{prefix: netip.PrefixFrom(addr, addr.BitLen()), kind: "tor"}
		if exit {
			row.value = "exit"
			data.exits++
		}
		data.rows = append(data.rows, row)
	}
	if err := rows.Err(); err != nil {
		return data, 0, false, err
	}
	return data, age, len(data.rows) > 0, nil
}

// readVPN reads the VPN prefixes seen within vpnWindow before the newest seen time of the table,
// one row per (prefix, provider); the value is the provider slug, empty for an X4BNet range. ok is
// false when the table is missing or empty or its newest time is older than vpnMaxAge; the caller
// then skips the flag. age is the age of that newest time; providers counts rows per slug.
func readVPN(ctx context.Context, conn *pgx.Conn, now time.Time) (rows []inputRow, providers map[string]int, age time.Duration, ok bool, err error) {
	newest, ok, err := newestSeen(ctx, conn, "public.vpn_addresses", now, vpnMaxAge)
	if err != nil || !ok {
		return nil, nil, 0, false, err
	}
	age = now.Sub(newest)
	res, err := conn.Query(ctx, `SELECT text(prefix), provider FROM public.vpn_addresses WHERE last_seen_at > $1`, newest.Add(-vpnWindow))
	if err != nil {
		return nil, nil, 0, false, err
	}
	defer res.Close()
	providers = map[string]int{}
	for res.Next() {
		var text, provider string
		if err := res.Scan(&text, &provider); err != nil {
			return nil, nil, 0, false, err
		}
		prefix, perr := netip.ParsePrefix(text)
		if perr != nil {
			continue
		}
		rows = append(rows, inputRow{prefix: prefix, kind: "vpn", value: provider})
		if provider != "" {
			providers[provider]++
		}
	}
	if err := res.Err(); err != nil {
		return nil, nil, 0, false, err
	}
	return rows, providers, age, len(rows) > 0, nil
}

// dropCDNBotnet removes every botnet row whose address lies inside a Cloudflare or Fastly range of
// the cloud rows: one shared CDN address would flag every site behind it. When those ranges could
// not be read (no such cloud row) nothing is dropped. It returns the rows and how many were dropped.
func dropCDNBotnet(rows, cloud []inputRow) ([]inputRow, int) {
	var cdn []netip.Prefix
	for _, c := range cloud {
		if id, _, _ := strings.Cut(c.value, "/"); id == "cloudflare" || id == "fastly" {
			cdn = append(cdn, c.prefix)
		}
	}
	if len(cdn) == 0 {
		return rows, 0
	}
	kept, dropped := rows[:0], 0
	for _, r := range rows {
		in := false
		if r.kind == "botnet" {
			for _, p := range cdn {
				if p.Contains(r.prefix.Addr()) {
					in = true
					break
				}
			}
		}
		if in {
			dropped++
			continue
		}
		kept = append(kept, r)
	}
	return kept, dropped
}

// readAttackers reads the addresses seen within attackerWindow before the newest seen time of the
// table; the value is the number of blocklists. ok is false when the table is missing or empty or
// its newest time is older than attackerMaxAge; the caller then skips the flag.
func readAttackers(ctx context.Context, conn *pgx.Conn, now time.Time) (rows []inputRow, age time.Duration, ok bool, err error) {
	newest, ok, err := newestSeen(ctx, conn, "public.attacker_ips", now, attackerMaxAge)
	if err != nil || !ok {
		return nil, 0, false, err
	}
	age = now.Sub(newest)
	res, err := conn.Query(ctx, `SELECT host(ip), lists FROM public.attacker_ips WHERE last_seen_at > $1`, newest.Add(-attackerWindow))
	if err != nil {
		return nil, 0, false, err
	}
	defer res.Close()
	for res.Next() {
		var text string
		var lists int16
		if err := res.Scan(&text, &lists); err != nil {
			return nil, 0, false, err
		}
		addr, perr := netip.ParseAddr(text)
		if perr != nil {
			continue
		}
		rows = append(rows, inputRow{prefix: netip.PrefixFrom(addr, addr.BitLen()), kind: "attacker", value: strconv.Itoa(int(lists))})
	}
	if err := res.Err(); err != nil {
		return nil, 0, false, err
	}
	return rows, age, len(rows) > 0, nil
}

// spamEntry is one reported address of public.forum_spam_ips.
type spamEntry struct {
	addr    netip.Addr
	reports int
	last    time.Time
}

// spamMaxReports caps the summed reports of an IPv6 /64.
const spamMaxReports = 1000000

// spamRows turns the reported addresses into rows: an IPv4 address is a /32 row as it is; the
// IPv6 addresses of one /64 are one row on the masked /64 with the SUM of their reports (capped
// at spamMaxReports) and the newest of their last report times (IPv6 spam is keyed by its /64,
// like the abuse rows). The value is "<reports> <YYYY-MM-DD of the last report>". An entry with
// fewer than 1 report is left out. IPv4 rows keep the input order, then the /64 rows by prefix.
func spamRows(entries []spamEntry) []inputRow {
	type net64 struct {
		reports int
		last    time.Time
	}
	var rows []inputRow
	nets := map[netip.Prefix]*net64{}
	for _, e := range entries {
		if e.reports < 1 || !e.addr.IsValid() {
			continue
		}
		if e.addr.Is4() {
			rows = append(rows, inputRow{prefix: netip.PrefixFrom(e.addr, 32), kind: "spam", value: fmt.Sprintf("%d %s", e.reports, e.last.UTC().Format("2006-01-02"))})
			continue
		}
		p := netip.PrefixFrom(e.addr, 64).Masked()
		n := nets[p]
		if n == nil {
			n = &net64{}
			nets[p] = n
		}
		n.reports = min(n.reports+e.reports, spamMaxReports)
		if e.last.After(n.last) {
			n.last = e.last
		}
	}
	keys := make([]netip.Prefix, 0, len(nets))
	for p := range nets {
		keys = append(keys, p)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i].Addr().Less(keys[j].Addr()) })
	for _, p := range keys {
		n := nets[p]
		rows = append(rows, inputRow{prefix: p, kind: "spam", value: fmt.Sprintf("%d %s", n.reports, n.last.UTC().Format("2006-01-02"))})
	}
	return rows
}

// readForumSpam reads the addresses whose last report is within spamWindow before the newest seen
// time of the table (see spamRows for the rows); the value is "<reports> <YYYY-MM-DD of the last
// report>". ok is false when the table is missing or empty or its newest time is older than
// spamMaxAge; the caller then skips the flag.
func readForumSpam(ctx context.Context, conn *pgx.Conn, now time.Time) (rows []inputRow, age time.Duration, ok bool, err error) {
	newest, ok, err := newestSeen(ctx, conn, "public.forum_spam_ips", now, spamMaxAge)
	if err != nil || !ok {
		return nil, 0, false, err
	}
	age = now.Sub(newest)
	res, err := conn.Query(ctx, `SELECT host(ip), reports, last_seen_at FROM public.forum_spam_ips WHERE last_seen_at > $1`, newest.Add(-spamWindow))
	if err != nil {
		return nil, 0, false, err
	}
	defer res.Close()
	var entries []spamEntry
	for res.Next() {
		var text string
		var reports int32
		var last time.Time
		if err := res.Scan(&text, &reports, &last); err != nil {
			return nil, 0, false, err
		}
		addr, perr := netip.ParseAddr(text)
		if perr != nil {
			continue
		}
		entries = append(entries, spamEntry{addr: addr, reports: int(reports), last: last})
	}
	if err := res.Err(); err != nil {
		return nil, 0, false, err
	}
	rows = spamRows(entries)
	return rows, age, len(rows) > 0, nil
}

// readProxies reads the addresses seen within proxyWindow before the newest seen time of the
// table (public.open_proxy_ips; the value is empty). ok is false when the table is missing or empty
// or its newest time is older than proxyMaxAge; the caller then skips the flag. It runs no DDL.
func readProxies(ctx context.Context, conn *pgx.Conn, now time.Time) (rows []inputRow, age time.Duration, ok bool, err error) {
	newest, ok, err := newestSeen(ctx, conn, "public.open_proxy_ips", now, proxyMaxAge)
	if err != nil || !ok {
		return nil, 0, false, err
	}
	age = now.Sub(newest)
	res, err := conn.Query(ctx, `SELECT host(ip) FROM public.open_proxy_ips WHERE last_seen_at > $1`, newest.Add(-proxyWindow))
	if err != nil {
		return nil, 0, false, err
	}
	defer res.Close()
	for res.Next() {
		var text string
		if err := res.Scan(&text); err != nil {
			return nil, 0, false, err
		}
		addr, perr := netip.ParseAddr(text)
		if perr != nil || !addr.Is4() {
			continue
		}
		rows = append(rows, inputRow{prefix: netip.PrefixFrom(addr, addr.BitLen()), kind: "proxy"})
	}
	if err := res.Err(); err != nil {
		return nil, 0, false, err
	}
	return rows, age, len(rows) > 0, nil
}

// c2FeedLimits are the window and the max age of a feed of public.c2_feed_servers. ViriBack rows
// carry their own dates, so it keeps the botnet windows; C2IntelFeeds is a current list (the
// source is refreshed every run), so it keeps 7 days. Any other source uses the botnet limits.
func c2FeedLimits(source string) (window, maxAge time.Duration) {
	if source == "c2intelfeeds" {
		return 7 * 24 * time.Hour, 7 * 24 * time.Hour
	}
	return botnetWindow, botnetMaxAge
}

// readC2Feeds reads the botnet addresses of the feeds (public.c2_feed_servers) as botnet rows
// (value = the family, empty when unknown), per source: each source has its own newest seen time
// (never later than now), its own window before it and its own max age (c2FeedLimits). A source
// whose newest time is older than its max age drops only its own rows. ages is the age of each
// source's newest time in hours (every source in the table, also one that was dropped). The
// table missing or empty gives no rows.
func readC2Feeds(ctx context.Context, conn *pgx.Conn, now time.Time) (bySource map[string][]inputRow, ages map[string]int, err error) {
	var reg *string
	if err := conn.QueryRow(ctx, `SELECT to_regclass('public.c2_feed_servers')::text`).Scan(&reg); err != nil || reg == nil {
		return nil, nil, err
	}
	res, err := conn.Query(ctx, `SELECT source, LEAST(max(last_seen_at), $1) FROM public.c2_feed_servers GROUP BY source`, now)
	if err != nil {
		return nil, nil, err
	}
	newest := map[string]time.Time{}
	for res.Next() {
		var source string
		var t time.Time
		if err := res.Scan(&source, &t); err != nil {
			res.Close()
			return nil, nil, err
		}
		newest[source] = t
	}
	res.Close()
	if err := res.Err(); err != nil {
		return nil, nil, err
	}
	bySource, ages = map[string][]inputRow{}, map[string]int{}
	for source, t := range newest {
		ages[source] = int(now.Sub(t) / time.Hour)
		window, maxAge := c2FeedLimits(source)
		if now.Sub(t) > maxAge {
			continue
		}
		rs, err := conn.Query(ctx, `SELECT host(ip), family FROM public.c2_feed_servers WHERE source = $1 AND last_seen_at > $2`, source, t.Add(-window))
		if err != nil {
			return nil, nil, err
		}
		for rs.Next() {
			var text, family string
			if err := rs.Scan(&text, &family); err != nil {
				rs.Close()
				return nil, nil, err
			}
			addr, perr := netip.ParseAddr(text)
			if perr != nil {
				continue
			}
			bySource[source] = append(bySource[source], inputRow{prefix: netip.PrefixFrom(addr, addr.BitLen()), kind: "botnet", value: family})
		}
		rs.Close()
		if err := rs.Err(); err != nil {
			return nil, nil, err
		}
	}
	return bySource, ages, nil
}

// distinctAddrs counts the distinct addresses of the rows.
func distinctAddrs(rows []inputRow) int {
	seen := make(map[netip.Addr]struct{}, len(rows))
	for _, r := range rows {
		seen[r.prefix.Addr()] = struct{}{}
	}
	return len(seen)
}

// readBotnet reads the botnet command-and-control addresses seen within botnetWindow before the
// newest seen time of the table with a confidence of at least botnetMinConfidence. ok is false
// when the table is missing or empty or its newest time is older than botnetMaxAge; the caller
// then skips the flag. age is the age of that newest time.
func readBotnet(ctx context.Context, conn *pgx.Conn, now time.Time) (rows []inputRow, age time.Duration, ok bool, err error) {
	newest, ok, err := newestSeen(ctx, conn, "public.botnet_c2_servers", now, botnetMaxAge)
	if err != nil || !ok {
		return nil, 0, false, err
	}
	age = now.Sub(newest)
	res, err := conn.Query(ctx, `SELECT host(ip), COALESCE(malware, '') FROM public.botnet_c2_servers WHERE last_seen_at > $1 AND confidence >= $2`,
		newest.Add(-botnetWindow), botnetMinConfidence)
	if err != nil {
		return nil, 0, false, err
	}
	defer res.Close()
	for res.Next() {
		var text, malware string
		if err := res.Scan(&text, &malware); err != nil {
			return nil, 0, false, err
		}
		addr, perr := netip.ParseAddr(text)
		if perr != nil {
			continue
		}
		rows = append(rows, inputRow{prefix: netip.PrefixFrom(addr, addr.BitLen()), kind: "botnet", value: malware})
	}
	if err := res.Err(); err != nil {
		return nil, 0, false, err
	}
	return rows, age, len(rows) > 0, nil
}

// readAbuse reads the honeypot hits seen within abuseOldWindow before the newest seen time of the
// table and sums them per exact prefix (an address, or an IPv6 /64; the builder merges an address
// inside a /64) over all sources. The rule (at least abuseMinHits hits or abuseMinPaths different
// trap kinds) is checked on the last 30 days first (value "<hits> <last day> recent"), else on the
// last 90 days (value "<hits> <last day> old"), else no row. ok is false when the table is missing
// or empty or its newest time is older than abuseMaxAge; the caller then skips the flag.
//
// "Recent" is decided by the feed rows' last_seen_at (a row last seen within 30 days), while a
// row's hits and kinds are the totals its feed reports for its own window: openipdata's own feed
// already sums only the last 30 days, another feed may report totals over a longer time.
func readAbuse(ctx context.Context, conn *pgx.Conn, now time.Time) (rows []inputRow, recent, old int, age time.Duration, ok bool, err error) {
	newest, ok, err := newestSeen(ctx, conn, "public.honeypot_hits", now, abuseMaxAge)
	if err != nil || !ok {
		return nil, 0, 0, 0, false, err
	}
	age = now.Sub(newest)
	res, err := conn.Query(ctx, `WITH w AS (
			SELECT ip, hits, paths, last_seen_at, last_seen_at > $1 AS r FROM public.honeypot_hits WHERE last_seen_at > $2
		), h AS (
			SELECT ip,
				COALESCE(sum(hits) FILTER (WHERE r), 0)::bigint AS h30, max(last_seen_at) FILTER (WHERE r) AS l30,
				sum(hits)::bigint AS h90, max(last_seen_at) AS l90
			FROM w GROUP BY ip
		), p30 AS (
			SELECT w.ip, count(DISTINCT t.path) AS n FROM w, unnest(w.paths) AS t(path) WHERE w.r GROUP BY w.ip
		), p90 AS (
			SELECT w.ip, count(DISTINCT t.path) AS n FROM w, unnest(w.paths) AS t(path) GROUP BY w.ip
		)
		SELECT text(h.ip), h.h30, h.l30, COALESCE(p30.n, 0), h.h90, h.l90, COALESCE(p90.n, 0)
		FROM h LEFT JOIN p30 ON p30.ip = h.ip LEFT JOIN p90 ON p90.ip = h.ip`,
		newest.Add(-abuseWindow), newest.Add(-abuseOldWindow))
	if err != nil {
		return nil, 0, 0, 0, false, err
	}
	defer res.Close()
	for res.Next() {
		var text string
		var h30, h90, k30, k90 int64
		var l30 *time.Time
		var l90 time.Time
		if err := res.Scan(&text, &h30, &l30, &k30, &h90, &l90, &k90); err != nil {
			return nil, 0, 0, 0, false, err
		}
		prefix, perr := netip.ParsePrefix(text)
		if perr != nil {
			continue
		}
		var value string
		switch {
		case l30 != nil && (h30 >= abuseMinHits || k30 >= abuseMinPaths):
			value = fmt.Sprintf("%d %s recent", min(h30, abuseMaxHits), l30.UTC().Format("2006-01-02"))
			recent++
		case h90 >= abuseMinHits || k90 >= abuseMinPaths:
			value = fmt.Sprintf("%d %s old", min(h90, abuseMaxHits), l90.UTC().Format("2006-01-02"))
			old++
		default:
			continue
		}
		rows = append(rows, inputRow{prefix: prefix, kind: "abuse", value: value})
	}
	if err := res.Err(); err != nil {
		return nil, 0, 0, 0, false, err
	}
	return rows, recent, old, age, len(rows) > 0, nil
}

// Collect reads the inputs and writes risk-input.csv.gz. Only the announced prefixes are
// required: Tor and the relay file only skip their flag when they cannot be used.
func (p *Pipeline) Collect(ctx context.Context) (CollectOutput, error) {
	var out CollectOutput
	if p.PGSQL == "" {
		return out, errors.New("PGSQL is not set")
	}
	conn, err := pgx.Connect(ctx, p.PGSQL)
	if err != nil {
		return out, schema.HideDSN(err)
	}
	defer conn.Close(context.Background())

	// The user estimates come before the networks: they are part of the networks cache key. Trouble
	// only skips the users rule (the status says so; it is not a skipped flag, like pdb_isp_skipped).
	users, err := p.readUsers(ctx)
	if err != nil {
		return out, err
	}
	out.UsersStatus, out.UsersNetworks, out.UsersBad = users.Status, len(users.Set.Users), users.Bad

	nets, netsCached, err := readNetworksCached(ctx, conn, p.now(), users.Set)
	if err != nil {
		return out, fmt.Errorf("read networks: %w", err)
	}
	out.NetworksCached = netsCached
	out.Networks, out.Prefixes, out.BadPrefixes = nets.Networks, len(nets.Prefixes), nets.Bad
	out.HostingNetworks, out.HostingPrefixes = nets.HostingNetworks, nets.hostingPrefixes()
	out.PDBISPNetworks, out.PDBISPSkipped = nets.ISPCleared, nets.isp.Skipped
	out.UsersHostingCleared, out.UsersBusinessCleared = nets.UsersHostingCleared, nets.UsersBusinessCleared
	out.ContentHostingNetworks, out.HandHostingNetworks = nets.ContentHosting, nets.HandHosting
	out.GatewayNetworks, out.GatewayPrefixes = nets.Gateways, nets.GatewayPrefixes
	out.NetworkTypeChanges = len(nets.TypeChanges)
	if out.NetworkTypeChanges > maxTypeChanges {
		p.log("collect: %d networks changed type, above the limit of %d: the list is left out of the file", out.NetworkTypeChanges, maxTypeChanges)
	}
	out.NetworkTypes = nets.typePrefixes()
	out.Categories = topCategories(nets.Categories, maxCategories)
	if len(nets.Prefixes) < minPrefixes {
		return out, fmt.Errorf("%w: %d valid announced prefixes", ErrNotData, len(nets.Prefixes))
	}
	p.log("collect: %d networks (%d hosting), %d prefixes (%d hosting), %d bad, %d hosting networks cleared by PeeringDB ISP type (skipped %t), users %s (%d ASNs, %d bad rows, rule on %t): %d hosting and %d business networks made isp, %d business networks made hosting by PeeringDB type Content, %d by the hand table, %d company gateways, %d gateway prefixes, cached %t", out.Networks, out.HostingNetworks, out.Prefixes, out.HostingPrefixes, out.BadPrefixes, out.PDBISPNetworks, out.PDBISPSkipped, out.UsersStatus, out.UsersNetworks, out.UsersBad, nets.usersRuleOn(), out.UsersHostingCleared, out.UsersBusinessCleared, out.ContentHostingNetworks, out.HandHostingNetworks, out.GatewayNetworks, out.GatewayPrefixes, out.NetworksCached)

	rows := make([]inputRow, 0, len(nets.Prefixes))
	for prefix, typ := range nets.Prefixes {
		rows = append(rows, inputRow{prefix: prefix, kind: "network", value: typ})
	}
	vpnOwn, typeChanges := nets.VPNOwn, nets.TypeChanges
	nets = nil

	tor, torAge, ok, err := readTor(ctx, conn, p.now())
	if err != nil {
		return out, fmt.Errorf("read tor relays: %w", err)
	}
	if ok {
		rows = append(rows, tor.rows...)
		out.TorAddresses, out.TorExits = len(tor.rows), tor.exits
		out.TorNewestAgeHours = int(torAge / time.Hour)
	} else {
		out.SkippedFlags = append(out.SkippedFlags, "tor")
		p.log("collect: tor: no relay address seen within 7 days, the flag is skipped")
	}

	vpn, vpnProviders, vpnAge, ok, err := readVPN(ctx, conn, p.now())
	if err != nil {
		return out, fmt.Errorf("read vpn addresses: %w", err)
	}
	if ok {
		// a row with no provider inside a provider's own network gets that provider
		out.VPNNamedByNetwork = nameVPNRows(vpn, vpnOwn)
		rows = append(rows, vpn...)
		out.VPNPrefixes, out.VPNProviders = len(vpn), vpnProviders
		out.VPNNewestAgeHours = int(vpnAge / time.Hour)
	} else {
		out.SkippedFlags = append(out.SkippedFlags, "vpn")
		p.log("collect: vpn: no VPN prefix seen within 7 days (or no table), the flag is skipped")
	}

	// botnet: ThreatFox and the feeds are read apart; a table that is missing, empty or stale only
	// drops its own rows, and the flag is skipped only when both are.
	// The botnet rows are added after the CDN drop, once the cloud ranges are known.
	botnet, botnetAge, tfOK, err := readBotnet(ctx, conn, p.now())
	if err != nil {
		return out, fmt.Errorf("read botnet servers: %w", err)
	}
	if tfOK {
		out.BotnetNewestAgeDays = int(botnetAge / (24 * time.Hour))
	}
	feeds, feedAges, err := readC2Feeds(ctx, conn, p.now())
	if err != nil {
		return out, fmt.Errorf("read botnet feed servers: %w", err)
	}
	out.C2FeedNewestAge = feedAges
	if !tfOK && len(feeds) == 0 {
		out.SkippedFlags = append(out.SkippedFlags, "botnet")
		p.log("collect: botnet: no command-and-control address seen within 60 days, the flag is skipped")
	}

	attackers, attackerAge, ok, err := readAttackers(ctx, conn, p.now())
	if err != nil {
		return out, fmt.Errorf("read attacker addresses: %w", err)
	}
	if ok {
		rows = append(rows, attackers...)
		out.AttackerAddresses = len(attackers)
		out.AttackerNewestAge = int(attackerAge / time.Hour)
	} else {
		out.SkippedFlags = append(out.SkippedFlags, "attacker")
		p.log("collect: attacker: no blocklisted address seen within 7 days (or no table), the flag is skipped")
	}

	spam, spamAge, ok, err := readForumSpam(ctx, conn, p.now())
	if err != nil {
		return out, fmt.Errorf("read forum spam addresses: %w", err)
	}
	if ok {
		rows = append(rows, spam...)
		out.SpamAddresses = len(spam)
		for _, r := range spam {
			if r.prefix.Addr().Is6() {
				out.SpamIPv6Networks++
			}
		}
		out.SpamNewestAge = int(spamAge / time.Hour)
	} else {
		out.SkippedFlags = append(out.SkippedFlags, "spam")
		p.log("collect: spam: no forum spam address seen within 7 days (or no table), the flag is skipped")
	}

	proxyRows, proxyAge, ok, err := readProxies(ctx, conn, p.now())
	if err != nil {
		return out, fmt.Errorf("read open proxy addresses: %w", err)
	}
	if ok {
		rows = append(rows, proxyRows...)
		out.ProxyAddresses = len(proxyRows)
		out.ProxyNewestAge = int(proxyAge / time.Hour)
	} else {
		out.SkippedFlags = append(out.SkippedFlags, "proxy")
		p.log("collect: proxy: no open proxy address seen within 3 days (or no table), the flag is skipped")
	}

	abuse, abuseRecent, abuseOld, abuseAge, ok, err := readAbuse(ctx, conn, p.now())
	if err != nil {
		return out, fmt.Errorf("read honeypot hits: %w", err)
	}
	if ok {
		rows = append(rows, abuse...)
		out.AbuseAddresses, out.AbuseRecent, out.AbuseOld = len(abuse), abuseRecent, abuseOld
		out.AbuseNewestAgeHours = int(abuseAge / time.Hour)
	} else {
		out.SkippedFlags = append(out.SkippedFlags, "abuse")
		p.log("collect: abuse: no honeypot hit seen within 7 days (or no table), the flag is skipped")
	}

	connStart := len(rows)
	// A failed read of the table is never an error (the kind is information only): see readConnectionCached.
	now := p.now()
	conRead, err := readConnectionCached(ctx, pgConnSource{conn: conn, log: p.log}, filepath.Join(p.dir(), connFileName), now, p.log)
	if err != nil {
		return out, fmt.Errorf("read customer names: %w", err)
	}
	out.ConnectionRead, out.ConnectionStale = conRead.read, conRead.stale
	if !conRead.readUntil.IsZero() {
		age := int(max(now.Sub(conRead.readUntil), 0) / time.Hour)
		out.ConnectionAgeHours = &age
	}
	if conRead.ok {
		connRes := conRead.res
		out.ConnectionCached = conRead.cached
		rows = append(rows, connRes.rows...)
		out.ConnectionNets, out.ConnByWords, out.ConnByDomain = len(connRes.rows), connRes.byWords, connRes.byDomain
		out.ConnDomains, out.ConnKinds, out.ConnBad = connRes.domainsLearned, connRes.kinds, conRead.bad
		p.log("collect: connection: %d /24s (%d by words, %d by domain), %d read from Postgres, cached %t, stale %t", out.ConnectionNets, out.ConnByWords, out.ConnByDomain, conRead.read, conRead.cached, conRead.stale)
	} else {
		out.SkippedFlags = append(out.SkippedFlags, "connection")
		p.log("collect: connection: no usable customer names (no table, no recent row, or the read failed), the connection type is skipped")
	}

	// The network names of the registries' dumps add the mobile /24s the customer names did not
	// kind. Trouble only skips this source (the status says so; it is not a skipped flag, because
	// the builder knows no such flag).
	whois, err := p.readWhoisMobile(ctx)
	if err != nil {
		return out, err
	}
	out.ConnWhoisStatus, out.ConnWhoisObjects, out.ConnWhoisMobile = whois.Status, whois.Objects, len(whois.Nets)
	if whois.Status != "skipped" {
		added := addWhoisMobile(rows[connStart:], whois.Nets)
		rows = append(rows, added...)
		out.ConnWhoisAdded = len(added)
		out.ConnectionNets += len(added)
		if out.ConnKinds == nil {
			out.ConnKinds = map[string]int{}
		}
		out.ConnKinds["mobile"] += len(added)
		p.log("collect: connection whois: %d mobile /24s, %d added", len(whois.Nets), len(added))
	}

	relay, err := p.readRelay(ctx)
	if err != nil {
		return out, err
	}
	out.RelayStatus, out.RelayBad = relay.Status, relay.Bad
	if relay.Status == "skipped" {
		out.SkippedFlags = append(out.SkippedFlags, "relay")
	} else {
		for _, prefix := range relay.Prefixes {
			rows = append(rows, inputRow{prefix: prefix, kind: "relay"})
		}
		out.RelayPrefixes = len(relay.Prefixes)
	}

	cloud, err := p.readCloud(ctx)
	if err != nil {
		return out, err
	}
	rows = append(rows, cloud.Rows...)
	bots, err := p.readBots(ctx)
	if err != nil {
		return out, err
	}
	rows = append(rows, bots.Rows...)
	out.BotPrefixes, out.Bots, out.BotsLeftOut, out.BotsBad = len(bots.Rows), bots.BySlug, bots.LeftOut, bots.Bad
	if len(bots.BySlug) == 0 {
		out.SkippedFlags = append(out.SkippedFlags, "known_bot")
		p.log("collect: bots: no source is usable, the flag is skipped")
	}
	scanners, err := p.readScanners(ctx)
	if err != nil {
		return out, err
	}
	rows = append(rows, scanners.Rows...)
	out.ScannerPrefixes, out.ScannerV4, out.ScannerV6, out.ScannerNames = len(scanners.Rows), scanners.V4, scanners.V6, scanners.Names
	out.ScannersLeftOut, out.ScannersBadNames, out.ScannersBad = scanners.Left, scanners.BadNames, scanners.Bad
	if scanners.Names == 0 {
		out.SkippedFlags = append(out.SkippedFlags, "scanner")
		p.log("collect: scanners: the source is not usable, the flag is skipped")
	}
	// Botnet rows inside a Cloudflare or Fastly range are dropped; the counts are distinct addresses
	// after the drop.
	var dropped int
	botnet, dropped = dropCDNBotnet(botnet, cloud.Rows)
	out.BotnetCDNDropped += dropped
	rows = append(rows, botnet...)
	out.BotnetAddresses = distinctAddrs(botnet)
	var feedRows []inputRow
	out.C2FeedSources = map[string]int{}
	for source, rs := range feeds {
		rs, dropped = dropCDNBotnet(rs, cloud.Rows)
		out.BotnetCDNDropped += dropped
		if len(rs) > 0 {
			out.C2FeedSources[source] = distinctAddrs(rs)
			feedRows = append(feedRows, rs...)
		}
	}
	rows = append(rows, feedRows...)
	out.C2FeedAddresses = distinctAddrs(feedRows)
	out.CloudPrefixes, out.CloudByProvider, out.CloudRegions, out.CloudSkipped = len(cloud.Rows), cloud.ByID, cloud.Regions, cloud.Skipped

	out.Rows = len(rows)
	if out.Bytes, err = writeInput(p.inputPath(), rows, out.SkippedFlags, typeChanges); err != nil {
		return out, err
	}
	p.log("collect: wrote %d rows, %d bytes (tor %d, vpn %d, botnet %d, c2 feeds %d, attacker %d, spam %d (%d IPv6 /64), proxy %d, abuse %d, relay %d prefixes, connection %d, skipped flags %v)", out.Rows, out.Bytes, out.TorAddresses, out.VPNPrefixes, out.BotnetAddresses, out.C2FeedAddresses, out.AttackerAddresses, out.SpamAddresses, out.SpamIPv6Networks, out.ProxyAddresses, out.AbuseAddresses, out.RelayPrefixes, out.ConnectionNets, out.SkippedFlags)
	return out, nil
}
