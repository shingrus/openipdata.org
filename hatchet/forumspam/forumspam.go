// Package forumspam implements the sync-forum-spam workflow: it keeps the public addresses that
// StopForumSpam reports for forum and blog spam in the last 30 days (IPv4 and IPv6) in
// public.forum_spam_ips, with the number of reports and the time of the last one. build-risk-data reads the table.
//
// StopForumSpam's licence is a modified Creative Commons licence for non-commercial use with no
// resale (https://www.stopforumspam.com/license); its download page limits the 30-day file to 2
// downloads a day per address, so the file is fetched at most once every askEvery.
package forumspam

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"openipdata.org/hatchet/download"
	"openipdata.org/hatchet/schema"
)

const (
	fileName    = "listed_ip_30_ipv46_all.zip"
	oldFileName = "listed_ip_30_all.zip" // the IPv4-only file of earlier versions; its saved copy is removed
	sourceURL   = "https://www.stopforumspam.com/downloads/" + fileName
	maxZip      = 16 << 20 // the zip is about 0.6 MB
	maxTXT      = 64 << 20 // the uncompressed stream (about 2.6 MB)
	maxLines    = 2000000  // data lines; more: not the file
	maxLine     = 1024     // a longer line is bad
	minAddrs    = 10000    // fewer valid addresses: not the file
	minKeep     = 0.5      // a replace below this share of the old rows is refused
	maxReports  = 1000000  // a larger count is clamped
	askEvery    = 20 * time.Hour
	savedMaxAge = 2 * 24 * time.Hour // a saved copy this young stands in for a failed fetch
)

// ErrUnusable is returned for a file that is not the StopForumSpam list. A retry would read the
// same file, so the task does not retry; the saved copy is removed so the next run fetches again.
var ErrUnusable = errors.New("forum spam list is unusable")

// ErrShrink is returned when the new list is much smaller than the stored one. Only a person
// decides whether that is real (force_replace).
var ErrShrink = errors.New("refusing to replace public.forum_spam_ips: far fewer addresses than stored")

// ErrDownload is returned when the list could not be fetched. The task does not retry it: the
// source allows only 2 downloads a day, so a failed fetch waits for the next cron run.
var ErrDownload = errors.New("forum spam list download failed")

// Pipeline runs sync-forum-spam.
type Pipeline struct {
	DataDir  string
	PGSQL    string
	Progress func(string)

	// The fields below are for tests; the zero values are the real source, client and clock.
	URL    string
	Client *http.Client
	Now    func() time.Time
}

func (p *Pipeline) path() string {
	return filepath.Join(p.DataDir, "forumspam", "downloads", fileName)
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
	Status          string         `json:"status,omitempty"` // downloaded, cached, recent or saved copy
	Lines           int            `json:"lines"`
	Addresses       int            `json:"addresses"`
	IPv4Addresses   int            `json:"ipv4_addresses"`
	IPv6Addresses   int            `json:"ipv6_addresses"`
	Bad             map[string]int `json:"bad,omitempty"`
	Clamped         int            `json:"clamped,omitempty"` // report counts cut to maxReports
	NewestSeen      string         `json:"newest_seen,omitempty"`
	Previous        int            `json:"previous"`
	Inserted        int            `json:"inserted"`
	Updated         int            `json:"updated"`
	Deleted         int            `json:"deleted"`
	Stored          int            `json:"stored"`
	DurationSeconds float64        `json:"duration_seconds"`
}

// Sync fetches the list (at most once every askEvery), parses the file on disk and replaces the
// table. force skips the shrink check.
func (p *Pipeline) Sync(ctx context.Context, force bool) (SyncOutput, error) {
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
	if err := schema.EnsureForumSpam(ctx, conn); err != nil {
		return out, err
	}
	path := p.path()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return out, err
	}
	// the saved copy of the IPv4-only file is not used any more; best effort, a missing file is fine
	download.RemoveCopy(filepath.Join(filepath.Dir(path), oldFileName))
	client := p.Client
	if client == nil {
		client = &http.Client{Timeout: 2 * time.Minute}
	}
	url := p.URL
	if url == "" {
		url = sourceURL
	}
	now := p.now()
	out.Status, err = download.Within(ctx, download.Capped(client, maxZip), url, path, now, askEvery, savedMaxAge, p.log, "forum spam")
	if err != nil {
		var le *download.LocalError
		if ctx.Err() != nil || errors.As(err, &le) {
			return out, fmt.Errorf("download forum spam list: %w", err)
		}
		return out, ErrDownload
	}
	list, err := parseSaved(path, now)
	if list != nil {
		out.Lines, out.Bad, out.Clamped = list.Lines, list.Bad, list.Clamped
	}
	if err != nil {
		if errors.Is(err, ErrUnusable) {
			download.RemoveCopy(path)
		}
		return out, err
	}
	out.Addresses = len(list.Rows)
	out.IPv4Addresses, out.IPv6Addresses = countFamilies(list.Rows)
	out.NewestSeen = list.newest().UTC().Format(time.RFC3339)
	stats, err := store(ctx, conn, list.Rows, force)
	if err != nil {
		return out, err
	}
	out.Previous, out.Inserted, out.Updated, out.Deleted, out.Stored = stats.Previous, stats.Inserted, stats.Updated, stats.Deleted, stats.Stored
	out.DurationSeconds = time.Since(start).Seconds()
	p.log("sync: %s, %d lines, %d addresses (%d IPv4, %d IPv6), %d bad, %d inserted, %d updated, %d deleted, %d stored (was %d)",
		out.Status, out.Lines, out.Addresses, out.IPv4Addresses, out.IPv6Addresses, sumBad(list.Bad), out.Inserted, out.Updated, out.Deleted, out.Stored, out.Previous)
	return out, nil
}

// countFamilies counts the IPv4 and the IPv6 addresses of the list.
func countFamilies(rows []Row) (v4, v6 int) {
	for _, r := range rows {
		if r.Addr.Is4() {
			v4++
		} else {
			v6++
		}
	}
	return v4, v6
}

func sumBad(m map[string]int) int {
	n := 0
	for _, v := range m {
		n += v
	}
	return n
}

// parseSaved opens the zip on disk and parses its first .txt or .csv entry as a stream.
func parseSaved(path string, now time.Time) (*List, error) {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return nil, fmt.Errorf("%w: not a zip file", ErrUnusable)
	}
	defer zr.Close()
	var entry *zip.File
	for _, f := range zr.File {
		if name := strings.ToLower(f.Name); strings.HasSuffix(name, ".txt") || strings.HasSuffix(name, ".csv") {
			entry = f
			break
		}
	}
	if entry == nil {
		return nil, unusable("no text entry")
	}
	if entry.UncompressedSize64 > maxTXT {
		return nil, unusable("the entry is too large")
	}
	rc, err := entry.Open()
	if err != nil {
		return nil, unusable("the entry cannot be opened")
	}
	defer rc.Close()
	list, err := parseList(&capReader{r: rc, left: maxTXT}, now)
	if err != nil && !errors.Is(err, ErrUnusable) {
		// a read error inside the zip stream: the saved file is bad
		return list, unusable("the stream cannot be read")
	}
	return list, err
}

// capReader fails once more than the allowed number of bytes has been read.
type capReader struct {
	r    io.Reader
	left int64
}

var errStreamTooLarge = unusable("the stream is too large")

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
