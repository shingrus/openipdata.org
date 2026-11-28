// Package tor implements the sync-tor workflow: it keeps the public addresses of the running
// Tor relays (Onionoo, the Tor Project's relay list) in public.tor_relays, with the list time
// each address was last seen and last seen as an exit. build-risk-data reads the table.
package tor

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
	sourceURL  = "https://onionoo.torproject.org/details?type=relay&running=true&fields=or_addresses,exit_addresses,flags"
	maxFile    = 64 << 20
	maxRelays  = 100000        // more entries: not the file
	minRelays  = 2000          // fewer relays with a valid address: not the file
	maxListAge = 6 * time.Hour // an older list changes nothing
	maxFuture  = time.Hour     // a list time further ahead is unusable
	pruneAfter = 90 * 24 * time.Hour
)

// ErrUnusable is returned for a list that is not the Onionoo file (damaged, too many entries,
// too few relays, bad list time). A retry would read the same file, so the task does not retry;
// the saved file is removed so the next run fetches again.
var ErrUnusable = errors.New("tor relay list is unusable")

// Pipeline runs sync-tor.
type Pipeline struct {
	DataDir  string
	PGSQL    string
	Progress func(string)

	// The fields below are for tests; the zero values are the real source, client and clock.
	URL    string
	Client *http.Client
	Now    func() time.Time
}

func (p *Pipeline) dir() string      { return filepath.Join(p.DataDir, "tor") }
func (p *Pipeline) listPath() string { return filepath.Join(p.dir(), "relays.json") }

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
	Status       string `json:"status,omitempty"` // downloaded or cached
	Relays       int    `json:"relays"`
	Addresses    int    `json:"addresses"`
	Exits        int    `json:"exits"`
	BadAddresses int    `json:"bad_addresses"`
	Inserted     int    `json:"inserted"`
	Updated      int    `json:"updated"`
	Pruned       int    `json:"pruned"`
	Stored       int    `json:"stored"`
	ListTime     string `json:"list_time,omitempty"`
	Skipped      string `json:"skipped,omitempty"`
}

// Sync downloads the relay list unless the local copy is current, parses the file on disk
// (also after a 304) and stores it.
func (p *Pipeline) Sync(ctx context.Context) (SyncOutput, error) {
	var out SyncOutput
	if p.PGSQL == "" {
		return out, errors.New("PGSQL is not set")
	}
	conn, err := pgx.Connect(ctx, p.PGSQL)
	if err != nil {
		return out, schema.HideDSN(err)
	}
	defer conn.Close(context.Background())
	if err := schema.EnsureTor(ctx, conn); err != nil {
		return out, err
	}
	if err := os.MkdirAll(p.dir(), 0o750); err != nil {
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
	out.Status, err = download.File(ctx, download.Capped(client, maxFile), url, p.listPath())
	if err != nil {
		return out, fmt.Errorf("download relay list: %w", err)
	}

	f, err := os.Open(p.listPath())
	if err != nil {
		return out, err
	}
	list, err := parseList(f, p.now())
	f.Close()
	if err != nil {
		if errors.Is(err, ErrUnusable) {
			os.Remove(p.listPath())
			os.Remove(p.listPath() + ".etag")
		}
		return out, err
	}
	out.Relays, out.Addresses, out.BadAddresses = list.Relays, len(list.Addrs), list.Bad
	out.ListTime = list.Published.UTC().Format(time.RFC3339)
	for _, exit := range list.Addrs {
		if exit {
			out.Exits++
		}
	}
	if p.now().Sub(list.Published) > maxListAge {
		out.Skipped = "stale list"
		p.log("sync: stale list, nothing changed")
		return out, nil
	}

	stats, err := store(ctx, conn, list)
	if err != nil {
		return out, err
	}
	out.Inserted, out.Updated, out.Pruned, out.Stored = stats.Inserted, stats.Updated, stats.Pruned, stats.Stored
	p.log("sync: %s, %d relays, %d addresses (%d exits), %d inserted, %d updated, %d pruned, %d stored",
		out.Status, out.Relays, out.Addresses, out.Exits, out.Inserted, out.Updated, out.Pruned, out.Stored)
	return out, nil
}
