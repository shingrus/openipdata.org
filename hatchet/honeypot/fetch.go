package honeypot

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"openipdata.org/hatchet/download"
)

// fetch downloads and parses one feed. status is empty on success, else a fixed reason; it never
// quotes the URL, the token or anything the feed sent.
func (p *Pipeline) fetch(ctx context.Context, client *http.Client, spec feedSpec) (*Result, string) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, spec.url, nil)
	if err != nil {
		return nil, "invalid entry"
	}
	req.Header.Set("User-Agent", download.UserAgent)
	req.Header.Set("Accept", "application/json")
	if spec.token != "" {
		req.Header.Set("Authorization", "Bearer "+spec.token)
	}
	resp, err := download.Capped(client, maxBody).Do(req)
	if err != nil {
		if errors.Is(err, download.ErrTooLarge) {
			return nil, "too large"
		}
		return nil, "fetch failed"
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Sprintf("http %d", resp.StatusCode)
	}
	parsed, err := parseFeed(resp.Body, p.now())
	switch {
	case err == nil:
		return parsed, ""
	case errors.Is(err, download.ErrTooLarge):
		return nil, "too large"
	case errors.Is(err, errTooMany):
		return parsed, "too many entries"
	case errors.Is(err, errNotFeed):
		return parsed, "not a feed"
	}
	return nil, "fetch failed"
}
