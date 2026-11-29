// Package ipsum implements the sync-ipsum workflow: it keeps the public IPv4 addresses that
// 3 or more public blocklists name, as aggregated by stamparm/ipsum (Unlicense), in
// public.attacker_ips with the run time each address was first and last seen. build-risk-data
// reads the table.
package ipsum

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/jackc/pgx/v5"

	"openipdata.org/hatchet/download"
	"openipdata.org/hatchet/schema"
)

const (
	sourceURL   = "https://raw.githubusercontent.com/stamparm/ipsum/master/ipsum.txt"
	maxFile     = 16 << 20
	askEvery    = 5*time.Hour + 30*time.Minute // below the cron interval of a day: every run asks
	savedMaxAge = 7 * 24 * time.Hour           // a saved copy this young stands in for a failed fetch
	pruneAfter  = 90 * 24 * time.Hour
	minLists    = 3    // an address needs this many blocklists
	minAddrs    = 5000 // fewer addresses at minLists or more: not the file
	maxLists    = 99
)

// ErrUnusable is returned for a file that is not the ipsum list. A retry would read the same
// file, so the task does not retry; the saved copy is removed so the next run fetches again.
var ErrUnusable = errors.New("ipsum list is unusable")

// Pipeline runs sync-ipsum.
type Pipeline struct {
	DataDir  string
	PGSQL    string
	Progress func(string)

	// The fields below are for tests; the zero values are the real source, client and clock.
	URL    string
	Client *http.Client
	Now    func() time.Time
}

func (p *Pipeline) path() string { return filepath.Join(p.DataDir, "ipsum", "downloads", "ipsum.txt") }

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

// SyncOutput is the task output: counts only.
type SyncOutput struct {
	Status          string         `json:"status,omitempty"` // downloaded, cached, recent or saved copy
	Addresses       int            `json:"addresses"`        // at minLists or more
	ByLists         map[string]int `json:"by_lists,omitempty"`
	BelowMin        int            `json:"below_min"`
	Bad             map[string]int `json:"bad,omitempty"`
	Inserted        int            `json:"inserted"`
	Updated         int            `json:"updated"`
	Deleted         int            `json:"deleted"`
	Stored          int            `json:"stored"`
	DurationSeconds float64        `json:"duration_seconds"`
}

// Sync fetches the list, parses the file on disk and merges the addresses with 3 or more lists.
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
	if err := schema.EnsureAttackers(ctx, conn); err != nil {
		return out, err
	}
	path := p.path()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return out, err
	}
	client := p.Client
	if client == nil {
		client = &http.Client{Timeout: 2 * time.Minute}
	}
	url := p.URL
	if url == "" {
		url = sourceURL
	}
	now := p.now()
	out.Status, err = download.Within(ctx, download.Capped(client, maxFile), url, path, now, askEvery, savedMaxAge, p.log, "ipsum")
	if err != nil {
		return out, fmt.Errorf("download ipsum: %w", err)
	}
	f, err := os.Open(path)
	if err != nil {
		return out, err
	}
	list, err := parseList(f)
	f.Close()
	out.Bad, out.BelowMin = list.Bad, list.BelowMin
	if err != nil {
		if errors.Is(err, ErrUnusable) {
			download.RemoveCopy(path)
		}
		return out, err
	}
	out.Addresses = len(list.Addrs)
	out.ByLists = map[string]int{}
	for _, n := range list.Addrs {
		out.ByLists[fmt.Sprint(n)]++
	}
	// A saved copy is as old as its last good fetch: rows get that time, not the run time, so
	// collect's max-age guard can fire when the source stays unreachable.
	seen := now
	if out.Status == "saved copy" {
		if at, ok := download.CheckedAt(path); ok && at.Before(now) {
			seen = at
		}
	}
	stats, err := store(ctx, conn, list.Addrs, seen, now)
	if err != nil {
		return out, err
	}
	out.Inserted, out.Updated, out.Deleted, out.Stored = stats.Inserted, stats.Updated, stats.Deleted, stats.Stored
	out.DurationSeconds = time.Since(start).Seconds()
	p.log("sync: %s, %d addresses with %d or more lists, %d below, %d inserted, %d updated, %d deleted, %d stored",
		out.Status, out.Addresses, minLists, out.BelowMin, out.Inserted, out.Updated, out.Deleted, out.Stored)
	return out, nil
}
