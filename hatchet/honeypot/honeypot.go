// Package honeypot implements the sync-honeypots workflow: it keeps the trap hits that
// honeypot feeds report (addresses that asked for pages no visitor has a reason to ask for) in
// public.honeypot_hits, one row per address and feed. build-risk-data reads the table.
//
// The feed list (HONEYPOT_FEEDS) holds URLs and tokens: no log line, task output or error of
// this package may contain a URL, a host, a token or an address. Feeds are named by their
// position in the list (1, 2, 3) everywhere outside the table.
package honeypot

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"openipdata.org/hatchet/schema"
)

const (
	maxBody    = 32 << 20 // a longer feed is not read
	maxEntries = 100000   // more entries in one feed: unusable
	maxPaths   = 16       // trap paths per entry
	maxPath    = 64       // bytes per path
	maxHits    = 1000000000
	maxFuture  = 24 * time.Hour
	pruneAfter = 120 * 24 * time.Hour
)

// Pipeline runs sync-honeypots.
type Pipeline struct {
	PGSQL    string
	Feeds    string // HONEYPOT_FEEDS, a secret: entries "URL" or "URL|token", separated by commas
	Progress func(string)

	// The fields below are for tests; the zero values are the real client and clock.
	Client *http.Client
	Now    func() time.Time
}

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

// FeedOutput is the result of one feed, named by its position in HONEYPOT_FEEDS (from 1).
type FeedOutput struct {
	Feed    int    `json:"feed"`
	Entries int    `json:"entries"` // entries read
	Bad     int    `json:"bad"`     // entries dropped
	Stored  int    `json:"stored"`  // rows now in the table for this feed
	Status  string `json:"status"`  // ok, or a fixed reason the feed failed
}

// SyncOutput is the task output: counts only.
type SyncOutput struct {
	Feeds   int          `json:"feeds"`
	Failed  int          `json:"failed"`
	Results []FeedOutput `json:"results,omitempty"`
	Removed int          `json:"removed"` // rows of feeds no longer in the list
	Pruned  int          `json:"pruned"`  // rows older than 60 days
	Skipped string       `json:"skipped,omitempty"`
}

// feedSpec is one entry of HONEYPOT_FEEDS.
type feedSpec struct {
	url, token, source string
}

// parseFeeds reads the setting. Each element of the result is a spec, or has a non-empty
// reason when the entry is unusable (the entry text is never echoed): a URL that is not https
// (http only for an entry with no token), a URL with a user name, or a missing host.
func parseFeeds(setting string) (specs []feedSpec, reasons []string) {
	for _, entry := range strings.Split(setting, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		raw, token, _ := strings.Cut(entry, "|")
		raw, token = strings.TrimSpace(raw), strings.TrimSpace(token)
		u, err := url.Parse(raw)
		switch {
		case err != nil || u.Host == "" || u.User != nil:
			specs, reasons = append(specs, feedSpec{}), append(reasons, "invalid entry")
		case u.Scheme == "https" || u.Scheme == "http" && token == "":
			specs, reasons = append(specs, feedSpec{url: raw, token: token, source: strings.ToLower(u.Host)}), append(reasons, "")
		case u.Scheme == "http":
			specs, reasons = append(specs, feedSpec{}), append(reasons, "token over plain http")
		default:
			specs, reasons = append(specs, feedSpec{}), append(reasons, "invalid entry")
		}
	}
	return specs, reasons
}

// Sync reads every feed and replaces the rows of each feed that worked. A feed that fails keeps
// its old rows. Only a database error or a cancellation fails the task.
func (p *Pipeline) Sync(ctx context.Context) (SyncOutput, error) {
	var out SyncOutput
	specs, reasons := parseFeeds(p.Feeds)
	if len(specs) == 0 {
		out.Skipped = "no feeds"
		p.log("sync: no HONEYPOT_FEEDS, nothing done")
		return out, nil
	}
	if p.PGSQL == "" {
		return out, errors.New("PGSQL is not set")
	}
	conn, err := pgx.Connect(ctx, p.PGSQL)
	if err != nil {
		return out, schema.HideDSN(err)
	}
	defer conn.Close(context.Background())
	if err := schema.EnsureHoneypotHits(ctx, conn); err != nil {
		return out, err
	}

	client := p.Client
	if client == nil {
		client = &http.Client{Timeout: 2 * time.Minute}
	}
	// A redirect could carry the token somewhere else: it is never followed.
	c := *client
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	out.Feeds = len(specs)
	var sources []string
	seen := map[string]bool{}
	anyInvalid := false
	for i, spec := range specs {
		res := FeedOutput{Feed: i + 1}
		switch {
		case reasons[i] != "":
			res.Status = reasons[i]
			anyInvalid = true
		case seen[spec.source]:
			res.Status = "duplicate feed"
		default:
			seen[spec.source] = true
			sources = append(sources, spec.source)
			if err := p.syncFeed(ctx, conn, &c, spec, &res); err != nil {
				return out, err
			}
		}
		if res.Status != "ok" {
			out.Failed++
		}
		out.Results = append(out.Results, res)
		p.log("sync: feed %d: %s, %d entries, %d bad, %d stored", res.Feed, res.Status, res.Entries, res.Bad, res.Stored)
	}

	// Feeds that left the list lose their rows; with an unusable entry in the list nothing is
	// removed, because its source is not known.
	if !anyInvalid {
		tag, err := conn.Exec(ctx, `DELETE FROM public.honeypot_hits WHERE NOT (source = ANY($1))`, sources)
		if err != nil {
			return out, err
		}
		out.Removed = int(tag.RowsAffected())
	}
	tag, err := conn.Exec(ctx, `DELETE FROM public.honeypot_hits WHERE last_seen_at < $1`, p.now().Add(-pruneAfter))
	if err != nil {
		return out, err
	}
	out.Pruned = int(tag.RowsAffected())
	return out, nil
}

// syncFeed fetches and parses one feed and, when it gave rows, replaces that feed's rows. A
// feed problem sets res.Status; the returned error is a database error or a cancellation.
func (p *Pipeline) syncFeed(ctx context.Context, conn *pgx.Conn, client *http.Client, spec feedSpec, res *FeedOutput) error {
	parsed, status := p.fetch(ctx, client, spec)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if parsed != nil {
		res.Entries, res.Bad = parsed.Entries, parsed.Bad
	}
	if status != "" {
		res.Status = status
		return nil
	}
	if len(parsed.Rows) == 0 {
		res.Status = "no valid entries"
		return nil
	}
	if err := store(ctx, conn, spec.source, parsed.Rows); err != nil {
		return err
	}
	res.Stored, res.Status = len(parsed.Rows), "ok"
	return nil
}
