package locationfixes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"openipdata.org/hatchet/download"
)

// fetch reads one page. status is empty on success, else a fixed reason; it never quotes the URL,
// the token or anything the site sent.
func (p *Pipeline) fetch(ctx context.Context, client *http.Client, spec feedSpec, after string) (*Page, string) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, spec.pageURL(after), nil)
	if err != nil {
		return nil, statusInvalid
	}
	req.Header.Set("User-Agent", download.UserAgent)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+spec.token)
	resp, err := download.Capped(client, maxBody).Do(req)
	if err != nil {
		if errors.Is(err, download.ErrTooLarge) {
			return nil, statusTooLarge
		}
		return nil, statusFetch
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Sprintf("http %d", resp.StatusCode)
	}
	page, err := parsePage(resp.Body, p.now())
	switch {
	case err == nil:
		return page, ""
	case errors.Is(err, download.ErrTooLarge):
		return nil, statusTooLarge
	case errors.Is(err, errTooMany):
		return nil, statusTooMany
	case errors.Is(err, errNotPage):
		return nil, statusNotPage
	}
	return nil, statusFetch
}

// ack tells the site to delete every row up to and including id. status is empty on success.
func (p *Pipeline) ack(ctx context.Context, client *http.Client, spec feedSpec, id string) string {
	body := url.Values{"upto": {id}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, spec.ackURL(), strings.NewReader(body))
	if err != nil {
		return statusInvalid
	}
	req.Header.Set("User-Agent", download.UserAgent)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Authorization", "Bearer "+spec.token)
	resp, err := download.Capped(client, 1<<20).Do(req)
	if err != nil {
		return statusAck
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return statusAck
	}
	var answer struct {
		Deleted *int `json:"deleted"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&answer); err != nil || answer.Deleted == nil || *answer.Deleted < 0 {
		return statusAck
	}
	return ""
}
