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
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"openipdata.org/hatchet/schema"
)

// CollectOutput is the task output: counts only.
type CollectOutput struct {
	Networks            int            `json:"networks"`
	Prefixes            int            `json:"prefixes"`
	HostingNetworks     int            `json:"hosting_networks"`
	HostingPrefixes     int            `json:"hosting_prefixes"`
	BadPrefixes         int            `json:"bad_prefixes"`
	Categories          map[string]int `json:"categories"`
	TorAddresses        int            `json:"tor_addresses"`
	TorExits            int            `json:"tor_exits"`
	TorNewestAgeHours   int            `json:"tor_newest_age_hours"`
	BotnetNewestAgeDays int            `json:"botnet_newest_age_days"`
	RelayPrefixes       int            `json:"relay_prefixes"`
	BotnetAddresses     int            `json:"botnet_addresses"`
	AbuseAddresses      int            `json:"abuse_addresses"`
	AbuseRecent         int            `json:"abuse_recent"`
	AbuseOld            int            `json:"abuse_old"`
	AbuseNewestAgeHours int            `json:"abuse_newest_age_hours"`
	RelayBad            int            `json:"relay_bad"`
	ConnectionNets      int            `json:"connection_nets"`
	ConnByWords         int            `json:"connection_by_words"`
	ConnByDomain        int            `json:"connection_by_domain"`
	ConnDomains         int            `json:"connection_domains_learned"`
	ConnKinds           map[string]int `json:"connection_kinds,omitempty"`
	ConnBad             int            `json:"connection_bad"`
	RelayStatus         string         `json:"relay_status"`
	CloudPrefixes       int            `json:"cloud_prefixes"`
	CloudByProvider     map[string]int `json:"cloud_by_provider,omitempty"`
	CloudRegions        map[string]int `json:"cloud_regions,omitempty"`
	CloudSkipped        []string       `json:"cloud_skipped,omitempty"`
	SkippedFlags        []string       `json:"skipped_flags,omitempty"`
	Rows                int            `json:"rows"`
	Bytes               int64          `json:"bytes"`
}

// inputRow is one row of the input file.
type inputRow struct {
	prefix netip.Prefix
	kind   string // network, connection, cloud, relay, tor, botnet or abuse
	value  string // hosting (network), the kind (connection), exit (tor), the malware name (botnet), "<hits> <YYYY-MM-DD> recent|old" (abuse), else empty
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
func writeInput(path string, rows []inputRow, skipped []string) (int64, error) {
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

	nets, err := readNetworks(ctx, conn)
	if err != nil {
		return out, fmt.Errorf("read networks: %w", err)
	}
	out.Networks, out.Prefixes, out.BadPrefixes = nets.Networks, len(nets.Prefixes), nets.Bad
	out.HostingNetworks, out.HostingPrefixes = nets.HostingNetworks, nets.hostingPrefixes()
	out.Categories = topCategories(nets.Categories, maxCategories)
	if len(nets.Prefixes) < minPrefixes {
		return out, fmt.Errorf("%w: %d valid announced prefixes", ErrNotData, len(nets.Prefixes))
	}
	p.log("collect: %d networks (%d hosting), %d prefixes (%d hosting), %d bad", out.Networks, out.HostingNetworks, out.Prefixes, out.HostingPrefixes, out.BadPrefixes)

	rows := make([]inputRow, 0, len(nets.Prefixes))
	for prefix, hosting := range nets.Prefixes {
		row := inputRow{prefix: prefix, kind: "network"}
		if hosting {
			row.value = "hosting"
		}
		rows = append(rows, row)
	}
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

	botnet, botnetAge, ok, err := readBotnet(ctx, conn, p.now())
	if err != nil {
		return out, fmt.Errorf("read botnet servers: %w", err)
	}
	if ok {
		rows = append(rows, botnet...)
		out.BotnetAddresses = len(botnet)
		out.BotnetNewestAgeDays = int(botnetAge / (24 * time.Hour))
	} else {
		out.SkippedFlags = append(out.SkippedFlags, "botnet")
		p.log("collect: botnet: no command-and-control address seen within 60 days, the flag is skipped")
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

	connRes, connBad, ok, err := readConnection(ctx, conn, p.now())
	if err != nil {
		return out, fmt.Errorf("read customer names: %w", err)
	}
	if ok {
		rows = append(rows, connRes.rows...)
		out.ConnectionNets, out.ConnByWords, out.ConnByDomain = len(connRes.rows), connRes.byWords, connRes.byDomain
		out.ConnDomains, out.ConnKinds, out.ConnBad = connRes.domainsLearned, connRes.kinds, connBad
	} else {
		out.SkippedFlags = append(out.SkippedFlags, "connection")
		p.log("collect: connection: no recent customer names, the connection type is skipped")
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
	out.CloudPrefixes, out.CloudByProvider, out.CloudRegions, out.CloudSkipped = len(cloud.Rows), cloud.ByID, cloud.Regions, cloud.Skipped

	out.Rows = len(rows)
	if out.Bytes, err = writeInput(p.inputPath(), rows, out.SkippedFlags); err != nil {
		return out, err
	}
	p.log("collect: wrote %d rows, %d bytes (tor %d, botnet %d, abuse %d, relay %d prefixes, connection %d, skipped flags %v)", out.Rows, out.Bytes, out.TorAddresses, out.BotnetAddresses, out.AbuseAddresses, out.RelayPrefixes, out.ConnectionNets, out.SkippedFlags)
	return out, nil
}
