// Package threatfox implements the sync-threatfox workflow: it keeps the botnet command-and-control
// addresses of the abuse.ch ThreatFox export (all indicators of the last 6 months) in
// public.botnet_c2_servers, one row per public address. build-risk-data reads the table.
//
// The download URL holds the account key (ABUSE_CH_KEY): no log line, output or error of this
// package may contain the URL or the key.
package threatfox

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"openipdata.org/hatchet/download"
	"openipdata.org/hatchet/schema"
)

const (
	sourceBase = "https://threatfox-api.abuse.ch/v2/files/exports/"
	maxZip     = 64 << 20  // the zip is about 5.5 MB
	maxCSV     = 256 << 20 // the uncompressed stream (about 36 MB)
	maxLines   = 2000000   // data lines; more: not the file
	maxLine    = 64 << 10  // a longer line is bad
	minAddrs   = 1000      // fewer distinct addresses: not the file
	minKeep    = 0.7       // a replace below this share of the old rows is refused
)

// ErrUnusable is returned for an export that is not the ThreatFox file (not a zip, no csv entry,
// too large, missing columns, too many lines, too few addresses). A retry would read the same
// file, so the task does not retry; the saved file is removed so the next run fetches again.
var ErrUnusable = errors.New("threatfox export is unusable")

// ErrShrink is returned when the new list is much smaller than the stored one. Only a person
// decides whether that is real (force_replace).
var ErrShrink = errors.New("refusing to replace public.botnet_c2_servers: far fewer addresses than stored")

// Pipeline runs sync-threatfox.
type Pipeline struct {
	DataDir  string
	PGSQL    string
	APIKey   string // ABUSE_CH_KEY, a secret
	Progress func(string)

	// The fields below are for tests; the zero values are the real source and client.
	URL    string
	Client *http.Client
	// Sleep waits d or returns the context error; nil = a real, cancellable timer.
	Sleep func(ctx context.Context, d time.Duration) error
}

// rateLimitWaits are the fixed waits before each retry after an HTTP 429.
var rateLimitWaits = []time.Duration{time.Minute, 5 * time.Minute, 10 * time.Minute}

// errRateLimited is returned by fetchRetry when every retry got an HTTP 429 as well.
var errRateLimited = errors.New("ThreatFox download failed: HTTP 429")

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *Pipeline) dir() string     { return filepath.Join(p.DataDir, "threatfox") }
func (p *Pipeline) zipPath() string { return filepath.Join(p.dir(), "full.csv.zip") }

func (p *Pipeline) log(format string, args ...any) {
	if p.Progress != nil {
		p.Progress(fmt.Sprintf(format, args...))
	}
}

// SyncOutput is the task output: counts only.
type SyncOutput struct {
	Status        string         `json:"status,omitempty"` // downloaded or cached
	Rows          int            `json:"rows"`             // data lines read
	IPPortRows    int            `json:"ip_port_rows"`     // ip:port botnet_cc rows
	Addresses     int            `json:"addresses"`
	WithFamily    int            `json:"with_family"`
	Bad           map[string]int `json:"bad,omitempty"`
	FamilyDropped int            `json:"family_dropped,omitempty"`
	Previous      int            `json:"previous"`
	Stored        int            `json:"stored"`
	NewestSeen    string         `json:"newest_seen,omitempty"`
	Skipped       string         `json:"skipped,omitempty"`
	RateLimited   int            `json:"rate_limited_retries,omitempty"` // waits after an HTTP 429
}

// downloadError is the only error a failed download shows: it never quotes the URL or the key.
func downloadError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var se *download.StatusError
	if errors.As(err, &se) {
		return fmt.Errorf("ThreatFox download failed: HTTP %d", se.Code)
	}
	if errors.Is(err, download.ErrTooLarge) {
		return errors.New("ThreatFox download failed: too large")
	}
	return errors.New("ThreatFox download failed")
}

// fetch downloads the export (conditional); its error never quotes the URL or the key.
func (p *Pipeline) fetch(ctx context.Context) (string, error) {
	client := p.Client
	if client == nil {
		client = &http.Client{Timeout: 3 * time.Minute}
	}
	src := p.URL
	if src == "" {
		src = sourceBase + url.PathEscape(p.APIKey) + "/full.csv.zip"
	}
	status, err := download.File(ctx, download.Capped(client, maxZip), src, p.zipPath())
	if err != nil {
		return "", downloadError(ctx, err)
	}
	return status, nil
}

// fetchRetry is fetch with the 429 rule: wait 1, 5 and 10 minutes between tries; when the last
// retry is also a 429 it returns errRateLimited. Any other error is returned at once.
func (p *Pipeline) fetchRetry(ctx context.Context, retries *int) (string, error) {
	sleep := p.Sleep
	if sleep == nil {
		sleep = sleepCtx
	}
	for i := 0; ; i++ {
		status, err := p.fetch(ctx)
		if err == nil || !is429(err) {
			return status, err
		}
		if i == len(rateLimitWaits) {
			return "", errRateLimited
		}
		p.log("sync: rate limited, retrying in %s (%d of %d)", rateLimitWaits[i], i+1, len(rateLimitWaits))
		if err := sleep(ctx, rateLimitWaits[i]); err != nil {
			return "", err
		}
		*retries = i + 1
	}
}

func is429(err error) bool { return err != nil && err.Error() == errRateLimited.Error() }

func (p *Pipeline) removeSaved() {
	os.Remove(p.zipPath())
	os.Remove(p.zipPath() + ".etag")
}

// Sync downloads the export unless the local copy is current, parses the file on disk (also after
// a 304) and replaces the table. force skips the shrink check.
func (p *Pipeline) Sync(ctx context.Context, force bool) (SyncOutput, error) {
	var out SyncOutput
	if p.APIKey == "" && p.URL == "" {
		out.Skipped = "no key"
		p.log("sync: no ABUSE_CH_KEY, nothing done")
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
	if err := schema.EnsureBotnetC2(ctx, conn); err != nil {
		return out, err
	}
	if err := os.MkdirAll(p.dir(), 0o750); err != nil {
		return out, err
	}

	out.Status, err = p.fetchRetry(ctx, &out.RateLimited)
	if errors.Is(err, errRateLimited) {
		out.Status = ""
		out.Skipped = "rate limited"
		p.log("sync: rate limited after %d retries, nothing changed", len(rateLimitWaits))
		return out, nil
	}
	if err != nil {
		return out, err
	}

	res, err := p.parseSaved()
	if err != nil {
		if errors.Is(err, ErrUnusable) {
			p.removeSaved()
		}
		return out, err
	}
	out.Rows, out.IPPortRows, out.Addresses, out.WithFamily, out.Bad = res.Lines, res.IPPortRows, len(res.Rows), res.withFamily(), res.Bad
	out.FamilyDropped = res.FamilyDropped
	out.NewestSeen = res.newest().UTC().Format(time.RFC3339)

	out.Previous, err = store(ctx, conn, res.Rows, force)
	if err != nil {
		return out, err
	}
	out.Stored = len(res.Rows)
	p.log("sync: %s, %d lines, %d ip:port rows, %d addresses (%d with a family), %d bad, %d stored (was %d)",
		out.Status, out.Rows, out.IPPortRows, out.Addresses, out.WithFamily, sumBad(res.Bad), out.Stored, out.Previous)
	return out, nil
}

func sumBad(m map[string]int) int {
	n := 0
	for _, v := range m {
		n += v
	}
	return n
}

// parseSaved opens the zip on disk and parses its first .csv entry as a stream.
func (p *Pipeline) parseSaved() (*Result, error) {
	zr, err := zip.OpenReader(p.zipPath())
	if err != nil {
		return nil, fmt.Errorf("%w: not a zip file", ErrUnusable)
	}
	defer zr.Close()
	var entry *zip.File
	for _, f := range zr.File {
		if strings.HasSuffix(strings.ToLower(f.Name), ".csv") {
			entry = f
			break
		}
	}
	if entry == nil {
		return nil, fmt.Errorf("%w: no csv entry", ErrUnusable)
	}
	if entry.UncompressedSize64 > maxCSV {
		return nil, fmt.Errorf("%w: csv entry is too large", ErrUnusable)
	}
	rc, err := entry.Open()
	if err != nil {
		return nil, fmt.Errorf("%w: csv entry cannot be opened", ErrUnusable)
	}
	defer rc.Close()
	res, err := parseCSV(&capReader{r: rc, left: maxCSV})
	if err != nil && !errors.Is(err, ErrUnusable) {
		// a read error inside the zip stream: the saved file is bad
		return nil, fmt.Errorf("%w: csv stream cannot be read", ErrUnusable)
	}
	return res, err
}

// capReader fails once more than the allowed number of bytes has been read.
type capReader struct {
	r    io.Reader
	left int64
}

var errStreamTooLarge = fmt.Errorf("%w: csv stream is too large", ErrUnusable)

func (c *capReader) Read(b []byte) (int, error) {
	if c.left < 0 {
		return 0, errStreamTooLarge
	}
	if int64(len(b)) > c.left+1 {
		b = b[:c.left+1]
	}
	n, err := c.r.Read(b)
	c.left -= int64(n)
	if c.left < 0 {
		return n, errStreamTooLarge
	}
	return n, err
}
