// Package mlab holds two workflows, import-mlab and import-mlab-sites (see the end of this comment).
// import-mlab: M-Lab (Measurement Lab) publishes, under CC0, a
// traceroute from its speed-test server back to every client. The owner exports from BigQuery,
// by hand about once a month, the last 3 router hops before each client /24 (see the README) and
// copies the CSV into the inbox (DataDir/mlab/inbox). The workflow turns it into the ip2geo layer
// 36-mlab: each client /24 gets the city of its hops. Locate also makes a second layer from the
// same pairs, 36-same-router (see router.go): a router whose well-located client /24s (strong
// sources of our own MMDB) all share one city gives that city to the weakly located client /24s behind it.
//
// Each Pipeline method is one task; the Hatchet workflow and the local run-mlab command call
// them in the same order:
//
//	Import       the CSV -> pairs.csv.gz (one row per client /24 and hop IP; replaces the last one)
//	ResolveNames PTR names of the distinct hop IPs -> public.mlab_hop_names (this workflow is the
//	             only writer; learn-rdns-rules reads the ok names)
//	Locate       pairs + names + the production rules (+ the city of the hop IP in our own
//	             published ip2geo MMDB) -> 36-mlab.csv.gz and 36-same-router.csv.gz; reads
//	             public.asn for the hub rule of 36-mlab (hub.go)
//	Upload       the layers -> the fixed keys LayerKey and RouterLayerKey in the private R2 bucket (build-geo-data reads them)
//
// A client /24 takes its city in two rounds (the variant measured on RIPE Atlas, "R then M"). R: the
// hops whose router name the rules of resolve-ips decode to a city (the legacy public.generated_rules,
// then the candidate rules: the LLM rules of public.rdns_city_rules first, then the Hoiho rules of
// public.rdns_hoiho_rules, then the learned rules of public.rdns_city_rules) vote, each with the
// traces it has there; the city with the largest weight wins. When R gives no winner (no rule
// city, or a tie), M: the hops with a city in the hop IP's own record in our published MMDB vote the same way, but only records
// whose city_source is one of mmdbStrongSources count (never a guess or a weak layer) and not a hop
// inside the client /24 itself. Only a city in the client /24's country (its country in our MMDB)
// votes. A tie in both rounds gives none.
//
// The second workflow, import-mlab-sites, has one task, SiteLayer. It makes the layer
// 35-speedtest-site from a second export (the lowest reply time between M-Lab's speed test servers
// and each client /24, see sites.go). It uses none of the tasks above, and it is a workflow of its
// own so that a new reply time export does not run them again.
//
// Hop IPs are public router addresses, but the CSV is untrusted input: bad rows are counted,
// never echoed, and no IP is put in a log line, output or returned error.
package mlab

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"time"

	"openipdata.org/hatchet/rdns"
)

const (
	// LayerFile is the ip2geo layer this workflow writes (in DataDir/mlab) and build-geo-data reads.
	LayerFile = "36-mlab.csv.gz"
	// LayerKey is the one fixed key in the private R2 bucket, replaced by each upload.
	LayerKey = "internal/layers/" + LayerFile

	// SiteLayerFile is the second ip2geo layer (35-speedtest-site, see sites.go), made by the workflow
	// import-mlab-sites (task site-layer) from the reply time export. SiteLayerKey is its fixed key in the private R2 bucket.
	SiteLayerFile = "35-speedtest-site.csv.gz"
	SiteLayerKey  = "internal/layers/" + SiteLayerFile

	// SiteRTTFile is the reply times of the same export (every row within 30 ms whose site city
	// GeoNames places), written by the same task. It is not a layer: build-geo-data passes it to
	// mmdbbuilder as -rtt-country (the speed-of-light country check). SiteRTTKey is its fixed key.
	SiteRTTFile = "speedtest-rtt.csv.gz"
	SiteRTTKey  = "internal/mlab/" + SiteRTTFile

	// RouterLayerFile is the third ip2geo layer of import-mlab (36-same-router, see router.go), made
	// by Locate from the same pairs. It sorts after 36-mlab.csv.gz and before 37-. RouterLayerKey is its fixed key.
	RouterLayerFile = "36-same-router.csv.gz"
	RouterLayerKey  = "internal/layers/" + RouterLayerFile

	pairsFile = "pairs.csv.gz"
	inboxDir  = "inbox"

	layerSource = "mlab" // the "source" column of the layer rows
)

// mmdbStrongSources are the city_sources of our own MMDB whose city of a hop IP may stand for the
// router's city: the sources that place a network from its own data (the router layer has its own,
// longer list, routerEvidenceSources). Everything else (80-asn-main,
// 25-bgp, 30-pdb, 35-rdns-wide, 35-speedtest-site, 36-mlab itself, 65-rdns, 67-rdns-names, no source) never counts.
var mmdbStrongSources = []string{"70-geofeeds", "60-whois", "40-hosting", "50-ix", "38-asn-geofeed"}

// ErrPermanent marks an error that no retry can fix (a bad input file, too few rows). The worker
// turns it into a non-retryable task error.
var ErrPermanent = errors.New("permanent")

func permanent(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrPermanent, fmt.Sprintf(format, args...))
}

// Pipeline runs import-mlab.
type Pipeline struct {
	DataDir  string
	PGSQL    string
	Progress func(string)

	// MMDBBuilder is the mmdbbuilder binary next to the worker, and R2 the setting of the private
	// bucket (the published ip2geo MMDB is read from it, the layer is uploaded to it).
	MMDBBuilder string
	R2          string

	// PTRResolver is the local recursive resolver for resolve-names (empty: the system resolver).
	PTRResolver string

	// Tests only.
	store         rdns.ObjectStore
	lookup        lookupFunc
	resolve       resolveFunc
	loadDecoder   func(ctx context.Context) (decodeFunc, error)
	readNames     func(ctx context.Context, hops []uint32) (map[uint32]string, error)
	readPrefixes  func(ctx context.Context) ([]asnPrefix, error)
	upload        uploadFunc
	now           func() time.Time
	minRows       int
	minLayerRows  int
	minRouterRows int
	maxPairs      int
	budget        time.Duration
	batch         int

	minASNPrefixes int // overrides the constant of the same name

	minSiteRows      int
	minSiteLayerRows int
	geoURL           string
	airURL           string
	dlClient         *http.Client
}

func (p *Pipeline) dir() string       { return filepath.Join(p.DataDir, "mlab") }
func (p *Pipeline) inbox() string     { return filepath.Join(p.dir(), inboxDir) }
func (p *Pipeline) pairsPath() string { return filepath.Join(p.dir(), pairsFile) }
func (p *Pipeline) LayerPath() string { return filepath.Join(p.dir(), LayerFile) }

func (p *Pipeline) RouterLayerPath() string { return filepath.Join(p.dir(), RouterLayerFile) }

func (p *Pipeline) sitesInbox() string    { return filepath.Join(p.dir(), sitesInboxDir) }
func (p *Pipeline) SiteLayerPath() string { return filepath.Join(p.dir(), SiteLayerFile) }
func (p *Pipeline) SiteRTTPath() string   { return filepath.Join(p.dir(), SiteRTTFile) }

func (p *Pipeline) log(format string, args ...any) {
	if p.Progress != nil {
		p.Progress(fmt.Sprintf(format, args...))
	}
}

func (p *Pipeline) clock() time.Time {
	if p.now != nil {
		return p.now()
	}
	return time.Now()
}

// CheckPGSQL fails when PGSQL is not set, so a run stops before the first task works.
func (p *Pipeline) CheckPGSQL() error {
	if p.PGSQL == "" {
		return errors.New("PGSQL is not set")
	}
	return nil
}
