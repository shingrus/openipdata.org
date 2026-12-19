// Package risk implements the build-risk-data workflow: the collect task reads the announced
// prefixes of public.asn (with the network's category), the Tor relay addresses of
// public.tor_relays, the VPN prefixes of public.vpn_addresses, the attacker addresses of public.attacker_ips, the spam addresses of public.forum_spam_ips, the open proxy addresses of public.open_proxy_ips, the botnet feed addresses of public.c2_feed_servers, the botnet command-and-control addresses of public.botnet_c2_servers and
// Apple's iCloud Private Relay egress ranges and the APNIC Labs user estimates per ASN into one gzipped CSV, the build-mmdb task runs
// "mmdbbuilder risk" on it, and the upload task puts the file in the private R2 bucket for the
// website. The file is not published anywhere else. The workflow only reads Postgres and runs no
// DDL.
package risk

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"time"

	"openipdata.org/hatchet/publish"
)

const (
	relayURL     = "https://mask-api.icloud.com/egress-ip-ranges.csv"
	maxRelayFile = 64 << 20
	relayMaxAge  = 7 * 24 * time.Hour // a saved copy this young stands in for a failed fetch
	torWindow    = 26 * time.Hour
	botnetWindow = 30 * 24 * time.Hour
	vpnWindow    = 30 * 24 * time.Hour
	// the c2_feed_servers table has its limits per source (c2FeedLimits)
	attackerWindow = 7 * 24 * time.Hour  // ipsum is a current list, refreshed every run
	spamWindow     = 30 * 24 * time.Hour // the StopForumSpam list is the last 30 days of reports
	proxyWindow    = 7 * 24 * time.Hour  // the proxy lists are current lists, refreshed every hour
	// A window counts back from the newest last_seen_at of the table, so a collector outage
	// does not drop the flag; the flag is skipped when even that newest time is older than
	// the hard limit.
	torMaxAge           = 7 * 24 * time.Hour
	botnetMaxAge        = 60 * 24 * time.Hour
	vpnMaxAge           = 7 * 24 * time.Hour
	attackerMaxAge      = 7 * 24 * time.Hour
	spamMaxAge          = 7 * 24 * time.Hour
	proxyMaxAge         = 3 * 24 * time.Hour // sync-proxies runs every hour, and a proxy list goes stale within days
	botnetMinConfidence = 50
	// honeypot hits (public.honeypot_hits): the window counts back from the newest last_seen_at
	// like Tor and the botnet list; an address is flagged with at least abuseMinHits hits or at
	// least abuseMinPaths different trap paths in the window.
	abuseWindow    = 30 * 24 * time.Hour // recent: the rule met within 30 days
	abuseOldWindow = 90 * 24 * time.Hour // old: the rule met only within 90 days
	abuseMaxAge    = 7 * 24 * time.Hour
	abuseMinHits   = 3
	abuseMinPaths  = 2
	abuseMaxHits   = 4000000000 // the builder's limit
	minPrefixes    = 100000     // fewer valid announced prefixes: not the data
	keepOutputDir  = 3
	maxCategories  = 50
)

// ErrNotData is returned when an input is too small to be the real data. A retry would read the
// same data, so the task does not retry.
var ErrNotData = errors.New("input is too small to be the real data")

// Pipeline runs build-risk-data. Each method is one task.
type Pipeline struct {
	DataDir     string
	PGSQL       string
	MMDBBuilder string
	R2          string // private bucket (RiskKey); empty = the upload task is skipped
	Progress    func(string)

	// The fields below are for tests; the zero values are the real source, client and clock.
	RelayURL    string
	WhoisURLs   map[string]string   // dump id (ripe, apnic, afrinic) -> URL; nil = the real ones, else all three ids are needed (empty = the source is skipped)
	CloudBudget time.Duration       // 0 = 6 minutes
	CloudURLs   map[string][]string // nil = the real sources; else only these ids (azure: the page URL)
	BotBudget   time.Duration       // 0 = 5 minutes
	BotURLs     map[string]string   // nil = the real sources; else only these slugs
	ScannerURL  string              // empty = the real zip; "-" = the source is off (tests)
	UsersURL    string              // empty = the real APNIC Labs file; "-" = the source is off (tests)
	Client      *http.Client
	Now         func() time.Time
	Upload      func(ctx context.Context, key, path string, opts publish.PutOptions) (string, publish.PutStatus, error)
}

func (p *Pipeline) dir() string       { return filepath.Join(p.DataDir, "risk") }
func (p *Pipeline) inputPath() string { return filepath.Join(p.dir(), "risk-input.csv.gz") }

func (p *Pipeline) relayPath() string { return filepath.Join(p.dir(), "downloads", "apple-relay.csv") }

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
