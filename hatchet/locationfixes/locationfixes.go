// Package locationfixes implements the sync-location-fixes workflow: it pulls the visitors' own
// location reports (the browser's position of a visitor, or a correction typed in the form) from
// the website's token-protected collector API into public.location_fixes, and then tells the site
// to delete what it has stored. This package only collects: the browser rows are read by build-geo-data for the layer 75-location-fixes (hatchet/geo/locationfixes.go), never written there.
//
// The setting (LOCATION_FIXES_FEED) holds a URL and a token: no log line, task output or error of
// this package may contain a URL, a host, a token, a prefix or a row.
package locationfixes

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"openipdata.org/hatchet/outputs"
	"openipdata.org/hatchet/schema"
)

const (
	maxBody   = 32 << 20 // a longer answer is not read
	maxRows   = 5000     // rows in one page; more is unusable
	maxPages  = 100      // pages in one run
	maxFuture = 24 * time.Hour
)

// Fixed statuses of a run (the task output holds nothing else about a failure).
const (
	statusOK        = "ok"
	statusPageLimit = "page limit"
	statusInvalid   = "invalid feed"
	statusFetch     = "fetch failed"
	statusTooLarge  = "too large"
	statusTooMany   = "too many rows"
	statusNotPage   = "not a page"
	statusAck       = "ack failed"
	statusNoIDs     = "no usable ids"
	statusNoProg    = "no progress"
)

// Pipeline runs sync-location-fixes.
type Pipeline struct {
	PGSQL    string
	Feed     string // LOCATION_FIXES_FEED, a secret: "URL|token", an https URL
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

// SyncOutput is the task output: counts only.
type SyncOutput struct {
	Pages      int            `json:"pages"`             // pages read and parsed
	Rows       int            `json:"rows"`              // rows read
	Stored     int            `json:"stored"`            // rows inserted
	Duplicates int            `json:"duplicates"`        // good rows that were already in the table
	Bad        map[string]int `json:"bad,omitempty"`     // bad rows by reason
	Acked      int            `json:"acked"`             // rows of the pages the site has been told to delete
	Status     string         `json:"status,omitempty"`  // ok, or a fixed reason the run stopped early
	Skipped    string         `json:"skipped,omitempty"` // set when nothing was done
}

// feedSpec is the parsed setting.
type feedSpec struct {
	base  *url.URL // the /api/fixes URL
	token string
}

// parseFeed reads "URL|token": an https URL with a host, no user name and no query, and a token.
func parseFeed(setting string) (feedSpec, bool) {
	raw, token, ok := strings.Cut(strings.TrimSpace(setting), "|")
	raw, token = strings.TrimSpace(raw), strings.TrimSpace(token)
	if !ok || token == "" {
		return feedSpec{}, false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return feedSpec{}, false
	}
	return feedSpec{base: u, token: token}, true
}

func (s feedSpec) pageURL(after string) string {
	u := *s.base
	if after != "" {
		u.RawQuery = url.Values{"after": {after}}.Encode()
	}
	return u.String()
}

func (s feedSpec) ackURL() string {
	u := *s.base
	u.Path = strings.TrimRight(u.Path, "/") + "/ack"
	u.RawPath = ""
	return u.String()
}

// Sync pulls the pages and stores them. A feed problem is a status of the output; only a database
// error or a cancellation fails the task.
func (p *Pipeline) Sync(ctx context.Context) (SyncOutput, error) {
	out := SyncOutput{Bad: map[string]int{}}
	if strings.TrimSpace(p.Feed) == "" {
		out.Skipped = "no feed"
		p.log("sync: no LOCATION_FIXES_FEED, nothing done")
		return out, nil
	}
	spec, ok := parseFeed(p.Feed)
	if !ok {
		out.Skipped, out.Status = statusInvalid, statusInvalid
		p.log("sync: LOCATION_FIXES_FEED is not usable, nothing done")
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
	if err := schema.EnsureLocationFixes(ctx, conn); err != nil {
		return out, err
	}

	client := p.Client
	if client == nil {
		client = &http.Client{Timeout: 2 * time.Minute}
	}
	// A redirect could carry the token somewhere else: it is never followed.
	c := *client
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	p.log("sync: reading the feed, at most %d pages of %d rows", maxPages, maxRows)
	pace := outputs.Pace{Every: outputs.ProgressEvery}
	after := ""
	for {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		if out.Pages >= maxPages {
			out.Status = statusPageLimit
			break
		}
		page, status := p.fetch(ctx, &c, spec, after)
		if err := ctx.Err(); err != nil {
			return out, err
		}
		if status != "" {
			out.Status = status
			break
		}
		out.Pages++
		out.Rows += page.Total
		for reason, n := range page.Bad {
			out.Bad[reason] += n
		}
		if page.Total == 0 && !page.More {
			out.Status = statusOK
			break
		}
		if page.LastID == "" {
			// Nothing to acknowledge and nothing to continue from: the page would come again.
			out.Status = statusNoIDs
			break
		}
		if after != "" && !idAfter(page.LastID, after) {
			out.Status = statusNoProg
			break
		}
		stored, err := store(ctx, conn, page.Rows)
		if err != nil {
			return out, err
		}
		out.Stored += stored
		out.Duplicates += len(page.Rows) - stored
		if status := p.ack(ctx, &c, spec, page.LastID); status != "" {
			out.Status = status
			break
		}
		out.Acked += page.Total
		after = page.LastID
		if pace.Due() {
			p.log("sync: %d pages, %d rows, %d stored so far", out.Pages, out.Rows, out.Stored)
		}
		if !page.More {
			out.Status = statusOK
			break
		}
	}
	for reason := range out.Bad {
		if out.Bad[reason] == 0 {
			delete(out.Bad, reason)
		}
	}
	p.log("sync: %s, %d pages, %d rows, %d stored, %d duplicates, %d acked", out.Status, out.Pages, out.Rows, out.Stored, out.Duplicates, out.Acked)
	return out, nil
}

// idAfter reports whether stream id a ("<ms>-<seq>", already checked) is after b.
func idAfter(a, b string) bool {
	ams, aseq := splitID(a)
	bms, bseq := splitID(b)
	return ams > bms || ams == bms && aseq > bseq
}

func splitID(id string) (ms, seq uint64) {
	m, s, _ := strings.Cut(id, "-")
	fmt.Sscanf(m, "%d", &ms)
	fmt.Sscanf(s, "%d", &seq)
	return ms, seq
}
