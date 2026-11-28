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
	"time"

	"github.com/jackc/pgx/v5"

	"openipdata.org/hatchet/schema"
)

// CollectOutput is the task output: counts only.
type CollectOutput struct {
	Networks        int            `json:"networks"`
	Prefixes        int            `json:"prefixes"`
	HostingNetworks int            `json:"hosting_networks"`
	HostingPrefixes int            `json:"hosting_prefixes"`
	BadPrefixes     int            `json:"bad_prefixes"`
	Categories      map[string]int `json:"categories"`
	TorAddresses    int            `json:"tor_addresses"`
	TorExits        int            `json:"tor_exits"`
	RelayPrefixes   int            `json:"relay_prefixes"`
	BotnetAddresses int            `json:"botnet_addresses"`
	RelayBad        int            `json:"relay_bad"`
	RelayStatus     string         `json:"relay_status"`
	SkippedFlags    []string       `json:"skipped_flags,omitempty"`
	Rows            int            `json:"rows"`
	Bytes           int64          `json:"bytes"`
}

// inputRow is one row of the input file.
type inputRow struct {
	prefix netip.Prefix
	kind   string // network, relay, tor or botnet
	value  string // hosting (network), exit (tor), the malware name (botnet), else empty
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
func writeInput(path string, rows []inputRow) (int64, error) {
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

// readTor reads the Tor addresses seen within torWindow before now. ok is false when the
// table is missing or has no such row; the caller then skips the flag.
func readTor(ctx context.Context, conn *pgx.Conn, now time.Time) (data torData, ok bool, err error) {
	var table *string
	if err := conn.QueryRow(ctx, `SELECT to_regclass('public.tor_relays')::text`).Scan(&table); err != nil {
		return data, false, err
	}
	if table == nil {
		return data, false, nil
	}
	cutoff := now.Add(-torWindow)
	rows, err := conn.Query(ctx, `SELECT host(ip), COALESCE(exit_seen_at > $1, false) FROM public.tor_relays WHERE last_seen_at > $1`, cutoff)
	if err != nil {
		return data, false, err
	}
	defer rows.Close()
	for rows.Next() {
		var text string
		var exit bool
		if err := rows.Scan(&text, &exit); err != nil {
			return data, false, err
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
		return data, false, err
	}
	return data, len(data.rows) > 0, nil
}

// readBotnet reads the botnet command-and-control addresses seen within botnetWindow before now
// with a confidence of at least botnetMinConfidence. ok is false when the table is missing or has
// no such row; the caller then skips the flag.
func readBotnet(ctx context.Context, conn *pgx.Conn, now time.Time) (rows []inputRow, ok bool, err error) {
	var table *string
	if err := conn.QueryRow(ctx, `SELECT to_regclass('public.botnet_c2_servers')::text`).Scan(&table); err != nil {
		return nil, false, err
	}
	if table == nil {
		return nil, false, nil
	}
	res, err := conn.Query(ctx, `SELECT host(ip), COALESCE(malware, '') FROM public.botnet_c2_servers WHERE last_seen_at > $1 AND confidence >= $2`,
		now.Add(-botnetWindow), botnetMinConfidence)
	if err != nil {
		return nil, false, err
	}
	defer res.Close()
	for res.Next() {
		var text, malware string
		if err := res.Scan(&text, &malware); err != nil {
			return nil, false, err
		}
		addr, perr := netip.ParseAddr(text)
		if perr != nil {
			continue
		}
		rows = append(rows, inputRow{prefix: netip.PrefixFrom(addr, addr.BitLen()), kind: "botnet", value: malware})
	}
	if err := res.Err(); err != nil {
		return nil, false, err
	}
	return rows, len(rows) > 0, nil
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

	tor, ok, err := readTor(ctx, conn, p.now())
	if err != nil {
		return out, fmt.Errorf("read tor relays: %w", err)
	}
	if ok {
		rows = append(rows, tor.rows...)
		out.TorAddresses, out.TorExits = len(tor.rows), tor.exits
	} else {
		out.SkippedFlags = append(out.SkippedFlags, "tor")
		p.log("collect: tor: no recent relay addresses, the flag is skipped")
	}

	botnet, ok, err := readBotnet(ctx, conn, p.now())
	if err != nil {
		return out, fmt.Errorf("read botnet servers: %w", err)
	}
	if ok {
		rows = append(rows, botnet...)
		out.BotnetAddresses = len(botnet)
	} else {
		out.SkippedFlags = append(out.SkippedFlags, "botnet")
		p.log("collect: botnet: no recent command-and-control addresses, the flag is skipped")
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

	out.Rows = len(rows)
	if out.Bytes, err = writeInput(p.inputPath(), rows); err != nil {
		return out, err
	}
	p.log("collect: wrote %d rows, %d bytes (tor %d, botnet %d, relay %d prefixes, skipped flags %v)", out.Rows, out.Bytes, out.TorAddresses, out.BotnetAddresses, out.RelayPrefixes, out.SkippedFlags)
	return out, nil
}
