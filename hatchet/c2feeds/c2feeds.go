// Package c2feeds implements the sync-c2-feeds workflow: it keeps the botnet command-and-control
// addresses of two public feeds, the ViriBack C2 tracker and drb-ra's C2IntelFeeds 30-day list, in
// public.c2_feed_servers (address, feed, malware family, first and last seen). build-risk-data
// reads the table together with public.botnet_c2_servers (sync-threatfox).
package c2feeds

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"

	"openipdata.org/hatchet/download"
	"openipdata.org/hatchet/schema"
)

const (
	maxFile     = 16 << 20
	askEvery    = 5*time.Hour + 30*time.Minute // below the 6-hour cron
	savedMaxAge = 7 * 24 * time.Hour           // a saved copy this young stands in for a failed fetch
	pruneAfter  = 90 * 24 * time.Hour
)

// Source ids; they are the values of public.c2_feed_servers.source.
const (
	SourceViriBack = "viriback"
	SourceC2Intel  = "c2intelfeeds"
)

type source struct {
	id    string
	url   string
	parse func(r io.Reader, now time.Time) (*Feed, error)
}

func realSources() []source {
	return []source{
		{SourceViriBack, "https://tracker.viriback.com/dump.php", parseViriBack},
		{SourceC2Intel, "https://raw.githubusercontent.com/drb-ra/C2IntelFeeds/master/feeds/IPC2s-30day.csv", parseC2Intel},
	}
}

// Pipeline runs sync-c2-feeds.
type Pipeline struct {
	DataDir  string
	PGSQL    string
	Progress func(string)

	// The fields below are for tests; the zero values are the real sources, client and clock.
	URLs   map[string]string // nil = the real sources; else only these ids
	Client *http.Client
	Now    func() time.Time
}

func (p *Pipeline) dir() string { return filepath.Join(p.DataDir, "c2feeds", "downloads") }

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
	Addresses       map[string]int `json:"addresses,omitempty"` // per source read this run
	WithFamily      map[string]int `json:"with_family,omitempty"`
	Old             map[string]int `json:"old,omitempty"` // rows older than the 90-day limit, not stored
	Bad             map[string]int `json:"bad,omitempty"`
	SkippedSources  []string       `json:"skipped_sources,omitempty"`
	Inserted        int            `json:"inserted"`
	Updated         int            `json:"updated"`
	Deleted         int            `json:"deleted"`
	Stored          int            `json:"stored"`
	Skipped         string         `json:"skipped,omitempty"`
	DurationSeconds float64        `json:"duration_seconds"`
}

// Sync fetches both feeds, parses what could be read and merges the usable sources into
// public.c2_feed_servers. A source that is skipped touches none of its rows.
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
	if err := schema.EnsureC2Feeds(ctx, conn); err != nil {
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
	out.Addresses, out.WithFamily, out.Old, out.Bad = map[string]int{}, map[string]int{}, map[string]int{}, map[string]int{}
	var rows []Row
	for _, s := range p.sources() {
		feed, err := p.read(ctx, client, s, now)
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
		for reason, n := range feed.Bad {
			out.Bad[reason] += n
		}
		cut := now.Add(-pruneAfter)
		for _, r := range feed.Rows {
			if r.Seen.Before(cut) {
				out.Old[s.id]++
				continue
			}
			out.Addresses[s.id]++
			if r.Family != "" {
				out.WithFamily[s.id]++
			}
			rows = append(rows, r)
		}
	}
	sort.Strings(out.SkippedSources)
	if len(out.Addresses) == 0 {
		out.Skipped = "no usable source"
		out.DurationSeconds = time.Since(start).Seconds()
		p.log("sync: no usable source, nothing changed")
		return out, nil
	}
	stats, err := store(ctx, conn, rows, now)
	if err != nil {
		return out, err
	}
	out.Inserted, out.Updated, out.Deleted, out.Stored = stats.Inserted, stats.Updated, stats.Deleted, stats.Stored
	out.DurationSeconds = time.Since(start).Seconds()
	p.log("sync: %v addresses, %d sources skipped, %d inserted, %d updated, %d deleted, %d stored",
		out.Addresses, len(out.SkippedSources), out.Inserted, out.Updated, out.Deleted, out.Stored)
	return out, nil
}

// read fetches one source (unless asked for within askEvery) and parses the file on disk. An
// unusable file is removed with its ETag and stamp.
func (p *Pipeline) read(ctx context.Context, client *http.Client, s source, now time.Time) (*Feed, error) {
	path := filepath.Join(p.dir(), s.id+".csv")
	status, err := download.Within(ctx, client, s.url, path, now, askEvery, savedMaxAge, p.log, s.id)
	if err != nil {
		return nil, err
	}
	// A saved copy is as old as its last good fetch: undated rows get that time, so the age guard
	// of collect can fire when the source stays unreachable.
	if status == "saved copy" {
		if at, ok := download.CheckedAt(path); ok && at.Before(now) {
			now = at
		}
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, &download.LocalError{Err: err}
	}
	defer f.Close()
	feed, err := s.parse(f, now)
	if err != nil {
		if errors.Is(err, errNotFeed) {
			download.RemoveCopy(path)
			return nil, errors.New("not the feed")
		}
		return nil, err
	}
	return feed, nil
}
