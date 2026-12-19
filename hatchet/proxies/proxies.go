// Package proxies implements the sync-proxies workflow: it keeps the public IPv4 addresses that
// public lists of working open proxies name in public.open_proxy_ips, with the number of sources
// that list each address and the run time it was first and last seen. build-risk-data reads the
// table.
//
// Sources (one line each in realSources): monosans/proxy-list (MIT), iplocate/free-proxy-list
// (MIT), databay-labs/free-proxy-list (MIT), vakhov/fresh-proxy-list (MIT) and mannfredcom's
// semi-static-proxy-ips (use freely, attribution appreciated). The files are untrusted: size and
// line caps, strict parsing, bad lines counted by reason and never echoed. A port is read only to
// check the line and is not stored.
package proxies

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"

	"openipdata.org/hatchet/download"
	"openipdata.org/hatchet/schema"
)

const (
	maxFile     = 4 << 20             // one list file; the largest real file is a few hundred KB
	askEvery    = 45 * time.Minute    // below the hourly cron: every run asks (conditional)
	savedMaxAge = 24 * time.Hour      // a saved copy this young stands in for a failed fetch
	pruneAfter  = 30 * 24 * time.Hour // rows not seen for this long are deleted
	maxLists    = 99                  // the number of sources is far below this
	rawBase     = "https://raw.githubusercontent.com/"
	pagesBase   = "https://vakhov.github.io/fresh-proxy-list/"
	mannfredURL = "https://github.com/mannfredcom/semi-static-proxy-ips/raw/main/proxy_exits_7d_ipv4.csv"
)

// ErrNoSource is returned when no source could be used this run (every list failed, was not the
// list, or was below its minimum). A retry would read the same files, so the task does not retry;
// the next hourly run asks again.
var ErrNoSource = errors.New("no usable open proxy list")

// Formats of a list file.
const (
	formatHostPort = iota // host:port per line (monosans, Databay, vakhov)
	formatURL             // scheme://host:port per line (IPLocate)
	formatCSV             // "#" comment lines, a header line, then "ip,comment" rows (mannfred)
)

// source is one list, made of one or more files. slug names it in the output and the logs; min is
// the fewest distinct public IPv4 addresses (all its files together) that make it the real list,
// about a quarter of its size on 2026-12-19.
type source struct {
	slug   string
	urls   []string
	format int
	min    int
}

func realSources() []source {
	return []source{
		{"monosans", []string{
			rawBase + "monosans/proxy-list/main/proxies/http.txt",
			rawBase + "monosans/proxy-list/main/proxies/socks4.txt",
			rawBase + "monosans/proxy-list/main/proxies/socks5.txt"}, formatHostPort, 300},
		{"iplocate", []string{rawBase + "iplocate/free-proxy-list/main/all-proxies.txt"}, formatURL, 350},
		{"databay", []string{
			rawBase + "databay-labs/free-proxy-list/master/http.txt",
			rawBase + "databay-labs/free-proxy-list/master/https.txt",
			rawBase + "databay-labs/free-proxy-list/master/socks4.txt",
			rawBase + "databay-labs/free-proxy-list/master/socks5.txt"}, formatHostPort, 2500},
		{"vakhov", []string{
			pagesBase + "http.txt", pagesBase + "https.txt", pagesBase + "socks4.txt", pagesBase + "socks5.txt"}, formatHostPort, 150},
		{"mannfred", []string{mannfredURL}, formatCSV, 2500},
	}
}

// Pipeline runs sync-proxies.
type Pipeline struct {
	DataDir  string
	PGSQL    string
	Progress func(string)

	// The fields below are for tests; the zero values are the real sources, client and clock.
	URLs    map[string][]string // nil = the real sources; else only these slugs, with these URLs
	MinAddr int                 // > 0 = the minimum of every source
	Client  *http.Client
	Now     func() time.Time
}

func (p *Pipeline) dir() string { return filepath.Join(p.DataDir, "proxies", "downloads") }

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
	var list []source
	for _, s := range all {
		if p.URLs != nil {
			u, ok := p.URLs[s.slug]
			if !ok {
				continue
			}
			s.urls = u
		}
		if p.MinAddr > 0 {
			s.min = p.MinAddr
		}
		list = append(list, s)
	}
	return list
}

// SyncOutput is the task output: counts only.
type SyncOutput struct {
	Sources         map[string]int `json:"sources,omitempty"` // distinct addresses per source used
	SkippedSources  []string       `json:"skipped_sources,omitempty"`
	SkippedFiles    int            `json:"skipped_files"` // files that failed or were not the list
	Bad             map[string]int `json:"bad,omitempty"`
	Addresses       int            `json:"addresses"` // distinct addresses seen this run
	ByLists         map[string]int `json:"by_lists,omitempty"`
	Inserted        int            `json:"inserted"`
	Updated         int            `json:"updated"`
	Deleted         int            `json:"deleted"`
	Stored          int            `json:"stored"`
	DurationSeconds float64        `json:"duration_seconds"`
}

// seenAddr is what one run knows of an address: how many sources list it and the newest time any
// of those files was fetched.
type seenAddr struct {
	lists int
	seen  time.Time
}

// Sync fetches every source, parses what could be read and merges the addresses of the usable
// sources into public.open_proxy_ips. A source that is skipped only stops refreshing its
// addresses (they age out after pruneAfter), so no shrink guard is needed: the run fails only when
// no source was usable.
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
	if err := schema.EnsureOpenProxies(ctx, conn); err != nil {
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
	out.Sources = map[string]int{}
	seen := map[netip.Addr]*seenAddr{}
	for _, s := range p.sources() {
		got, err := p.readSource(ctx, client, s, now, &out)
		if err != nil {
			return out, err
		}
		if got == nil {
			out.SkippedSources = append(out.SkippedSources, s.slug)
			p.log("sync: %s skipped", s.slug)
			continue
		}
		out.Sources[s.slug] = len(got)
		p.log("sync: %s: %d addresses", s.slug, len(got))
		for a, at := range got {
			e := seen[a]
			if e == nil {
				e = &seenAddr{}
				seen[a] = e
			}
			e.lists++
			if at.After(e.seen) {
				e.seen = at
			}
		}
	}
	sort.Strings(out.SkippedSources)
	if len(out.Sources) == 0 {
		out.DurationSeconds = time.Since(start).Seconds()
		return out, ErrNoSource
	}
	out.Addresses = len(seen)
	out.ByLists = map[string]int{}
	for _, e := range seen {
		out.ByLists[fmt.Sprint(e.lists)]++
	}
	stats, err := store(ctx, conn, seen, now)
	if err != nil {
		return out, err
	}
	out.Inserted, out.Updated, out.Deleted, out.Stored = stats.Inserted, stats.Updated, stats.Deleted, stats.Stored
	out.DurationSeconds = time.Since(start).Seconds()
	p.log("sync: %d sources used, %d skipped, %d addresses, %d inserted, %d updated, %d deleted, %d stored",
		len(out.Sources), len(out.SkippedSources), out.Addresses, out.Inserted, out.Updated, out.Deleted, out.Stored)
	return out, nil
}

// readSource fetches and parses the files of one source and returns its distinct addresses, each
// with the time of the fetch (the run time, or the last good fetch of a saved copy). nil means the
// source is skipped: no file was usable, or the addresses are fewer than its minimum. A failed
// file is counted in out.SkippedFiles and the other files are still used. An error is returned
// only for a failure that is ours (our disk) or the end of the context.
func (p *Pipeline) readSource(ctx context.Context, client *http.Client, s source, now time.Time, out *SyncOutput) (map[netip.Addr]time.Time, error) {
	got := map[netip.Addr]time.Time{}
	used := 0
	for i, url := range s.urls {
		path := filepath.Join(p.dir(), fmt.Sprintf("%s-%d.txt", s.slug, i))
		status, err := download.Within(ctx, client, url, path, now, askEvery, savedMaxAge, p.log, s.slug)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			var le *download.LocalError
			if errors.As(err, &le) {
				return nil, err
			}
			out.SkippedFiles++
			p.log("sync: %s: file %d could not be fetched, skipped", s.slug, i)
			continue
		}
		// A saved copy is as old as its last good fetch: its addresses get that time, not the run
		// time, so collect's max-age guard can fire when the source stays unreachable.
		at := now
		if status == "saved copy" {
			if t, ok := download.CheckedAt(path); ok && t.Before(now) {
				at = t
			}
		}
		f, err := os.Open(path)
		if err != nil {
			return nil, &download.LocalError{Err: err}
		}
		list, err := parseList(f, s.format)
		f.Close()
		for reason, n := range list.Bad {
			out.Bad[reason] += n
		}
		if err != nil {
			if errors.Is(err, errNotList) {
				download.RemoveCopy(path)
			}
			out.SkippedFiles++
			p.log("sync: %s: file %d is not the list, skipped", s.slug, i)
			continue
		}
		used++
		for a := range list.Addrs {
			if old, ok := got[a]; !ok || at.After(old) {
				got[a] = at
			}
		}
	}
	if used == 0 || len(got) < s.min {
		return nil, nil
	}
	return got, nil
}
