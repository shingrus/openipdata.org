// Package vpn implements the sync-vpn workflow: it keeps the VPN address lists of public
// sources in public.vpn_addresses, with the run time each prefix was first and last seen.
// build-risk-data reads the table.
//
// Sources: the lists of Joe12387's open-source-vpn-ip-lists (one file per provider, CC0),
// X4BNet's lists_vpn (IPv4 and IPv6 ranges, no provider, MIT), ten provider server lists of
// qdm12's gluetun-servers (MIT, JSON) and IPVanish's own configs.zip, whose host names are
// resolved here (entry addresses, not always the exit a website sees). The files are untrusted.
package vpn

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"

	"openipdata.org/hatchet/download"
	"openipdata.org/hatchet/schema"
)

const (
	joeBase     = "https://raw.githubusercontent.com/Joe12387/open-source-vpn-ip-lists/master/"
	x4bBase     = "https://raw.githubusercontent.com/X4BNet/lists_vpn/main/output/vpn/"
	maxFile     = 16 << 20
	askEvery    = 5*time.Hour + 30*time.Minute // a copy confirmed this recently is not asked for again (below the 6-hour cron)
	savedMaxAge = 7 * 24 * time.Hour           // a saved copy this young stands in for a failed fetch
	pruneAfter  = 90 * 24 * time.Hour
	minJoeAddrs = 5000 // fewer valid IPv4 addresses in all Joe12387 files: not the lists
	minX4B4     = 5000 // fewer valid prefixes in the X4BNet IPv4 file: not the file
)

// joeProviders are the files of the Joe12387 repository; the file name is the provider slug.
var joeProviders = []string{"airvpn", "ivpn", "mullvad", "nordvpn", "ovpn", "pia", "protonvpn", "riseupvpn", "surfshark", "windscribe"}

// source is one file. id names it in tests and logs; provider is empty for X4BNet.
type source struct {
	id       string
	url      string
	provider string
	joe      bool
	kind     int    // kindList, kindGluetun or kindIPVanish
	ext      string // saved file extension, default "txt"
	v4min    int    // X4BNet IPv4: minimum valid prefixes
}

func realSources() []source {
	var list []source
	for _, name := range joeProviders {
		list = append(list, source{id: "joe-" + name, url: joeBase + name + ".txt", provider: name, joe: true})
	}
	for _, name := range gluetunProviders {
		list = append(list, source{id: "gluetun-" + name, url: gluetunBase + name + ".json", provider: name, kind: kindGluetun, ext: "json"})
	}
	list = append(list, source{id: "ipvanish-configs", url: ipvanishURL, provider: "ipvanish", kind: kindIPVanish, ext: "zip"})
	list = append(list,
		source{id: "x4b-ipv4", url: x4bBase + "ipv4.txt", v4min: minX4B4},
		source{id: "x4b-ipv6", url: x4bBase + "ipv6.txt"})
	return list
}

// Pipeline runs sync-vpn.
type Pipeline struct {
	DataDir  string
	PGSQL    string
	Progress func(string)

	// The fields below are for tests; the zero values are the real sources, client and clock.
	URLs   map[string]string // nil = the real sources; else only these ids ("joe-<name>", "gluetun-<name>", "ipvanish-configs", "x4b-ipv4", "x4b-ipv6")
	Client *http.Client
	Now    func() time.Time
	// Resolver looks up the IPVanish host names; nil = net.DefaultResolver.
	Resolver Resolver
}

func (p *Pipeline) resolver() Resolver {
	if p.Resolver != nil {
		return p.Resolver
	}
	return net.DefaultResolver
}

func (p *Pipeline) dir() string { return filepath.Join(p.DataDir, "vpn", "downloads") }

func (p *Pipeline) log(format string, args ...any) {
	if p.Progress != nil {
		p.Progress(fmt.Sprintf(format, args...))
	}
}

func (p *Pipeline) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

func (p *Pipeline) sources() []source {
	all := realSources()
	if p.URLs == nil {
		return all
	}
	var list []source
	for _, s := range all {
		if u, ok := p.URLs[s.id]; ok {
			s.url = u
			list = append(list, s)
		}
	}
	return list
}

// SyncOutput is the task output: counts only.
type SyncOutput struct {
	ProviderRows    map[string]int `json:"provider_rows,omitempty"`
	X4BRanges       int            `json:"x4b_ranges"`
	Bad             map[string]int `json:"bad,omitempty"`
	ProviderDrop    []string       `json:"provider_drop,omitempty"`
	SkippedSources  []string       `json:"skipped_sources,omitempty"`
	Inserted        int            `json:"inserted"`
	Updated         int            `json:"updated"`
	Deleted         int            `json:"deleted"`
	Stored          int            `json:"stored"`
	Skipped         string         `json:"skipped,omitempty"`
	DurationSeconds float64        `json:"duration_seconds"`
}

// loaded is a usable source after parsing.
type loaded struct {
	src      source
	prefixes []prefixKey
}

// Sync fetches every source, parses what could be read, and merges the usable sources into
// public.vpn_addresses. A source that is skipped touches none of its rows.
func (p *Pipeline) Sync(ctx context.Context) (SyncOutput, error) {
	start := time.Now()
	var out SyncOutput
	if p.PGSQL == "" {
		return out, errors.New("PGSQL is not set")
	}
	conn, err := pgx.Connect(ctx, p.PGSQL)
	if err != nil {
		return out, schema.HideDSN(err)
	}
	defer conn.Close(context.Background())
	if err := schema.EnsureVPN(ctx, conn); err != nil {
		return out, err
	}
	if err := os.MkdirAll(p.dir(), 0o750); err != nil {
		return out, err
	}
	client := p.Client
	if client == nil {
		client = &http.Client{Timeout: 2 * time.Minute}
	}
	client = download.Capped(client, maxFile)

	now := p.now()
	out.Bad = map[string]int{}
	var use []loaded
	joeAddrs := 0
	for _, s := range p.sources() {
		l, bad, err := p.read(ctx, client, s, now)
		for reason, n := range bad {
			out.Bad[reason] += n
		}
		if err != nil {
			if ctx.Err() != nil {
				return out, ctx.Err()
			}
			var le *download.LocalError
			if errors.As(err, &le) {
				return out, err
			}
			out.SkippedSources = append(out.SkippedSources, s.id)
			p.log("sync: %s skipped: %v", s.id, err)
			continue
		}
		if s.joe {
			joeAddrs += l.addresses4()
		}
		use = append(use, l)
	}
	// All Joe12387 files together must hold enough IPv4 addresses to be the real lists.
	if joeAddrs < minJoeAddrs {
		kept := use[:0]
		dropped := false
		for _, l := range use {
			if l.src.joe {
				dropped = true
				out.SkippedSources = append(out.SkippedSources, l.src.id)
				continue
			}
			kept = append(kept, l)
		}
		use = kept
		if dropped {
			p.log("sync: the Joe12387 lists hold fewer than %d IPv4 addresses, all skipped", minJoeAddrs)
		}
	}
	sort.Strings(out.SkippedSources)
	if len(use) == 0 {
		out.Skipped = "no usable source"
		out.DurationSeconds = time.Since(start).Seconds()
		p.log("sync: no usable source, nothing changed")
		return out, nil
	}

	out.ProviderRows = map[string]int{}
	var rows []prefixKey
	for _, l := range use {
		if l.src.provider == "" {
			out.X4BRanges += len(l.prefixes)
		} else {
			out.ProviderRows[l.src.provider] += len(l.prefixes)
		}
		rows = append(rows, l.prefixes...)
	}
	out.ProviderDrop, err = providerDrop(ctx, conn, out.ProviderRows, out.X4BRanges, !slices.Contains(out.SkippedSources, "x4b-ipv4") && !slices.Contains(out.SkippedSources, "x4b-ipv6"))
	if err != nil {
		return out, err
	}
	for _, slug := range out.ProviderDrop {
		p.log("sync: %s: valid rows fell below half of the previous run's rows (the file is still used)", slug)
	}
	stats, err := store(ctx, conn, rows, now)
	if err != nil {
		return out, err
	}
	out.Inserted, out.Updated, out.Deleted, out.Stored = stats.Inserted, stats.Updated, stats.Deleted, stats.Stored
	out.DurationSeconds = time.Since(start).Seconds()
	p.log("sync: %d sources used, %d skipped, %d x4b ranges, %d inserted, %d updated, %d deleted, %d stored",
		len(use), len(out.SkippedSources), out.X4BRanges, out.Inserted, out.Updated, out.Deleted, out.Stored)
	return out, nil
}

// x4bSlug names the rows with no provider (X4BNet) in provider_drop.
const x4bSlug = "x4bnet"

// providerDrop returns the slugs of the sources read this run (provider rows, and the X4BNet
// ranges when both X4BNet files were read) whose valid rows are fewer than half of the rows that source had in
// the latest previous run, that is the rows with the newest last_seen_at of that provider in the
// table. It reads before the merge, so "previous" never includes this run.
func providerDrop(ctx context.Context, conn *pgx.Conn, rows map[string]int, x4b int, x4bWhole bool) ([]string, error) {
	res, err := conn.Query(ctx, `SELECT provider, count(*) FROM (
			SELECT provider, last_seen_at = max(last_seen_at) OVER (PARTITION BY provider) AS latest FROM public.vpn_addresses
		) t WHERE latest GROUP BY provider`)
	if err != nil {
		return nil, err
	}
	defer res.Close()
	var drop []string
	for res.Next() {
		var provider string
		var prev int
		if err := res.Scan(&provider, &prev); err != nil {
			return nil, err
		}
		now, slug := rows[provider], provider
		if provider == "" {
			now, slug = x4b, x4bSlug
		} else if _, read := rows[provider]; !read {
			continue
		}
		if provider == "" && (x4b == 0 || !x4bWhole) {
			continue
		}
		if prev > 0 && now*2 < prev {
			drop = append(drop, slug)
		}
	}
	sort.Strings(drop)
	return drop, res.Err()
}

// read fetches one source (unless asked for within askEvery) and parses the file on disk. An
// unusable file is removed with its ETag and stamp.
func (p *Pipeline) read(ctx context.Context, client *http.Client, s source, now time.Time) (loaded, map[string]int, error) {
	ext := s.ext
	if ext == "" {
		ext = "txt"
	}
	path := filepath.Join(p.dir(), s.id+"."+ext)
	status, err := download.Within(ctx, client, s.url, path, now, askEvery, savedMaxAge, p.log, s.id)
	if err != nil {
		return loaded{}, nil, err
	}
	// A saved copy is as old as its last good fetch: its rows get that time, not the run time, so
	// collect's max-age guard can fire when the source stays unreachable.
	seen := now
	if status == "saved copy" {
		if at, ok := download.CheckedAt(path); ok && at.Before(now) {
			seen = at
		}
	}
	f, err := os.Open(path)
	if err != nil {
		return loaded{}, nil, &download.LocalError{Err: err}
	}
	defer f.Close()
	var prefixes []prefixKey
	var bad map[string]int
	switch s.kind {
	case kindGluetun:
		prefixes, bad, err = parseGluetun(f, s.provider, now)
	case kindIPVanish:
		prefixes, bad, err = p.readIPVanish(ctx, f, s.provider)
		seen = now // the addresses are resolved now, whatever the age of the saved file
	default:
		prefixes, bad, err = parseList(f, s.provider)
	}
	if err == nil && s.v4min > 0 && len(prefixes) < s.v4min {
		err = errNotList
	}
	if err != nil {
		if errors.Is(err, errNotList) {
			download.RemoveCopy(path)
			return loaded{}, bad, errors.New("not the list")
		}
		return loaded{}, bad, err
	}
	for i := range prefixes {
		prefixes[i].seen = seen
	}
	return loaded{src: s, prefixes: prefixes}, bad, nil
}

// readIPVanish reads the host names of the configs archive and resolves them. Fewer than half
// resolved is errUnresolved (the source is skipped this run, its stored rows age).
func (p *Pipeline) readIPVanish(ctx context.Context, f *os.File, provider string) ([]prefixKey, map[string]int, error) {
	bad := map[string]int{}
	info, err := f.Stat()
	if err != nil {
		return nil, bad, &download.LocalError{Err: err}
	}
	hosts, err := parseIPVanishZip(f, info.Size())
	if err != nil {
		return nil, bad, err
	}
	addrs, resolved, failed := resolveHosts(ctx, p.resolver(), hosts)
	p.log("sync: ipvanish: %d hosts, %d resolved, %d failed, %d addresses", len(hosts), resolved, failed, len(addrs))
	if ctx.Err() != nil {
		return nil, bad, ctx.Err()
	}
	if resolved*2 < len(hosts) {
		return nil, bad, errUnresolved
	}
	out, err := addrKeys(addrs, provider, bad)
	return out, bad, err
}
