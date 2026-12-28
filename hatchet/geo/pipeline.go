// Package geo builds the ip2geo MMDB (build-geo-data). Each Pipeline method
// is one task; the Hatchet workflow and the local run-geo command call them
// in the same order.
//
// The database is built in layers. A layer is a gzipped CSV file named
// NN-name.csv.gz in the geofeed (RFC 8805) layout, with a header line
// prefix,country,region,city,source (region may be empty; source is free
// text: the feed URL, whois:<registry>, or empty). mmdbbuilder applies every
// file of the layers directory in name order, each replacing what the files
// before it put under its prefixes:
//
//	10-rir        RIR delegated stats: the country every block was delegated to (IPv4, IPv6)
//	20-ipverse    ipverse/geo-ip-blocks: the country in registration records (IPv4 only)
//	25-bgp        BGP community values (sync-bgp, private R2): the city that the community
//	              values of a routing table prefix mean, learned on prefixes whose city a
//	              geofeed gives; every later layer replaces it, so it only shows where
//	              nothing else gives a city; applied only where the earlier layers give the
//	              same country; skipped while the object is missing or older than 3 days
//	30-pdb        PeeringDB: country and city of ASNs with one dominant city (Postgres);
//	              applied only where 10 and 20 gave the same country or none
//	35-rdns-wide  resolve-ips (Postgres): the city that most /24s of an announced prefix (at
//	              most /16) got from the PTR names of routers near them; applied only
//	              where the earlier layers give the same country; skipped while the
//	              table has no such rows
//	35-speedtest-site  import-mlab-sites (private R2, from the M-Lab reply time export the owner copies
//	              in by hand): the city of the speed test server for a client /24 whose lowest
//	              reply time to it is at most 5 ms; applied only where the earlier layers give the
//	              same country; skipped while the object is missing or older than 45 days (the
//	              health check ping is still sent)
//	36-mlab       import-mlab (private R2, from the M-Lab traceroute export the owner copies in
//	              by hand): the city of the router hops before each client /24; applied only
//	              where the earlier layers give the same country; skipped while the object is
//	              missing or older than 45 days (the health check ping is still sent)
//	36-same-router import-mlab (private R2, made by locate from the same traces as 36-mlab): the
//	              city that all the well-located client /24s behind a router share, for the
//	              weakly located client /24s behind it; applied only where the earlier layers
//	              give the same country; skipped while the object is missing or older than 45
//	              days (the health check ping is still sent)
//	37-whois-arin sync-arin-whois (private R2): the registrant city of the ARIN records of at
//	              most a /20 that GeoNames places in the record's own state, for the /24s our
//	              database gives a country but only a weak city; applied only where the earlier
//	              layers give the same country; skipped while the object is missing or older
//	              than 14 days (the health check ping is still sent)
//	37-whois-text sync-geofeeds (private R2): the city that the descr and netname lines of a
//	              RIPE or AFRINIC inetnum, or the city line of a LACNIC one, name (a GeoNames place of
//	              the object's country); applied only
//	              where the earlier layers give the same country; skipped while the object is
//	              missing or older than 14 days (the health check ping is still sent)
//	38-asn-geofeed  the dominant geofeed city of an ASN (Postgres announced prefixes, the
//	              geofeed layer): every announced prefix of an ASN whose own geofeed rows
//	              put 80% of their addresses in one city; applied only where the earlier
//	              layers give the same country; skipped while there are no such ASNs; the region
//	              column is US-XX when the city's rows name that state
//	39-github-geofeeds  sync-geofeeds (private R2): the rows of geofeed files in public GitHub
//	              repositories whose name contains "geofeed" that no whois record links; applied
//	              only where the earlier layers give the same country; skipped while the object is
//	              missing or older than 14 days (the health check ping is still sent)
//	40-hosting    hosting networks whose PeeringDB facilities are all in one city: that
//	              city and country for every announced prefix (Postgres); applied only
//	              where the RIR stats give the same country, so it can only change a
//	              country back to the delegated one; skipped while no network matches
//	50-ix         PeeringDB internet exchange peering LAN prefixes: the exchange's country
//	              and city (Postgres); exchanges without a city are left out, and the
//	              whole layer is skipped while the table has no rows
//	60-whois      whois geoloc rows from sync-geofeeds (private R2): the most populous
//	              place within 25 km of the "geoloc:" point of RIPE, APNIC and AFRINIC
//	              inetnums; a row broader than one RIR block is skipped; skipped while
//	              the object is missing
//	65-rdns       resolve-ips (Postgres): the city of each /24 whose traceroute passed a router
//	              with a city in its PTR name; applied only where the earlier layers give the
//	              same country; skipped while the table has no such rows
//	67-rdns-names resolve-ips (Postgres): the city of each gap /24 (a country but no city in the
//	              last published MMDB) whose sampled customer PTR names decode to one city;
//	              applied only where the earlier layers give the same country; skipped while
//	              the table has no such rows
//	68-cloud-regions  the region file of a cloud operator (Amazon's ip-ranges.json, IPv4 only)
//	              turned into cities: a region or zone (its network_border_group, else its
//	              region) whose geofeed addresses (the geofeed layer) have one main city (at
//	              least 80%, from at least 4,096 addresses) gives that city and country to all
//	              its ranges (the region column is US-XX when its geofeed rows name that state);
//	              may change a country (-within-first); skipped while none qualifies
//	70-geofeeds   geofeed rows from sync-geofeeds (private R2); a row broader than one
//	              RIR block is skipped
//	75-location-fixes  build-geo-data reads public.location_fixes (sync-location-fixes' table, never
//	              written here): the nearest GeoNames place (at most 30 km, in the country our
//	              database showed the visitor, owning its name the way the builder places it) of
//	              each browser location report (accuracy at most 2 km, at most 180 days old, not
//	              from a tor, vpn, relay, proxy, hosting or cloud address) of a /24 or /48, the city most
//	              reports of a prefix name; applied only where the earlier layers give the same
//	              country, so it replaces a geofeed city of that country; skipped while the
//	              table or GeoNames is missing or no report gives a city; internal, never uploaded
//
// The layers directory is emptied at the start of each Download and the build
// passes whatever files are in it: the file name is the order, and layerRules
// is the one place that says which layer gets a special rule.
package geo

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"openipdata.org/hatchet/geofeeds"
	"openipdata.org/hatchet/outputs"
	"openipdata.org/hatchet/publish"
)

const (
	mmdbFileFormat  = "ip2geo-openipdata-%s.mmdb"  // the internal flat build output, never published
	releaseAsset    = "openipdata-org-ip2geo.mmdb" // the published file (GeoLite2-City layout)
	publishedFmt    = "openipdata-org-ip2geo-%s.mmdb"
	keepOutputDirs  = 3
	dateTagLayout   = "20060102"
	dateFolderShape = "2006-01-02"

	// Minimum sizes; a smaller source fails the run instead of thinning the database.
	minStatsBlocks  = 1000 // per RIR
	minGeoCountries = 200
	minPDBASNs      = 100
	minIXPrefixes   = 200 // the hosting and whois layers have no minimum: they may legitimately be small

	// An R2 layer older than rowsMaxAge is still used (old rows are better
	// than none), but the run warns and skips the health check ping.
	rowsMaxAge = 3 * 24 * time.Hour
)

// Layer files in DataDir/geo/layers, rebuilt by Download. The name is the
// order. The last two are the files sync-geofeeds uploads to R2, under the
// same names.
const (
	RIRLayer          = "10-rir.csv.gz"
	IPverseLayer      = "20-ipverse.csv.gz"
	PDBLayer          = "30-pdb.csv.gz"
	RDNSWideLayer     = "35-rdns-wide.csv.gz"
	ASNFeedLayer      = "38-asn-geofeed.csv.gz"
	HostingLayer      = "40-hosting.csv.gz"
	IXLayer           = "50-ix.csv.gz"
	WhoisLayer        = geofeeds.WhoisRowsFile // 60-whois.csv.gz
	RDNSLayer         = "65-rdns.csv.gz"
	RDNSNamesLayer    = "67-rdns-names.csv.gz"
	CloudRegionsLayer = "68-cloud-regions.csv.gz"
	FeedsLayer        = geofeeds.RowsFile // 70-geofeeds.csv.gz
	NamesFile         = "names.tsv"       // not a layer
)

// layerRules is the one place that gives a layer a special rule: the
// "mmdbbuilder geo" flag that names the layer. A layer that is not here is a
// plain layer: it replaces what the layers before it put under its prefixes.
//
//   - -same-country: the PeeringDB rows only refine. An ASN's city must not
//     replace more specific networks that the registration data puts in another
//     country.
//   - -same-country also holds for the three rDNS layers, the ASN geofeed layer, the BGP community layer, the two M-Lab layers (speed test site and hop) and the whois text
//     layer: they add cities and never change a country (a router name is evidence of a city, not of
//     who holds the block; the ASN geofeed rows extend an ASN's own geofeed evidence to its other
//     prefixes; a whois description names a place, but the record's country may be the holder's).
//   - -first-country: a hosting row applies only where the RIR stats (the first
//     layer) give the row's country, so the layer can only change a country back
//     to the delegated one; PeeringDB facility lists can be incomplete.
//   - -within-first: rows no broader than one prefix of the first layer. A broad
//     row cannot change the country of networks that belong to someone else.
//   - -pockets (pocketsFlag, not a rule of this map): a PeeringDB /24 with a city inside a broader
//     whois-text block keeps its own city: the whois text names the holder's town for the whole
//     block, the PeeringDB /24 is the network's own statement.
//   - -keep-narrow (keepNarrowFlag, not a rule of this map): where the city is from PeeringDB and
//     a PeeringDB row with a city of /keepNarrowBits or longer covers the address (not necessarily
//     the row that wrote the city), an M-Lab hop row writes nothing: a narrow PeeringDB prefix is
//     the network's own statement about that range, a hop city is an inference.
//
// The cloud region layer has -within-first too and may change a country: the region file is the
// operator's own statement of where a range is (many ranges the registry data labels US are in
// regions abroad), and its city is learned from that operator's own geofeed rows.
//
// The whois layer, like the geofeeds, may change a network's country: it has
// only -within-first, no -first-country, because the inetnum's own country is
// usually right (measured: 4% of geoloc /24s lie in another country than the
// geofeed truth).
var layerRules = map[string]string{
	PDBLayer:          "-same-country",
	RDNSWideLayer:     "-same-country",
	HostingLayer:      "-first-country",
	WhoisLayer:        "-within-first",
	MLabSitesLayer:    "-same-country",
	MLabLayer:         "-same-country",
	MLabRouterLayer:   "-same-country",
	ARINLayer:         "-same-country",
	WhoisTextLayer:    "-same-country",
	RDNSLayer:         "-same-country",
	RDNSNamesLayer:    "-same-country",
	FeedsLayer:        "-within-first",
	CloudRegionsLayer: "-within-first",
	ASNFeedLayer:      "-same-country",
	GitHubFeedsLayer:  "-same-country",
	BGPLayer:          "-same-country",
	// the owner's choice (2026-12-17): a browser location report changes the city only where
	// the earlier layers give the same country, and it comes after 70-geofeeds
	LocationFixesLayer: "-same-country",
}

// optionalLayers may be missing: a run without one is reported in
// Source.SkippedLayers. Every other layer is required: a run without it fails.
// Only this list and r2Layers know about layers, and only for reporting;
// the build takes whatever files the directory holds.
var optionalLayers = []string{BGPLayer, RDNSWideLayer, MLabSitesLayer, MLabLayer, MLabRouterLayer, ARINLayer, WhoisTextLayer, ASNFeedLayer, GitHubFeedsLayer, HostingLayer, IXLayer, WhoisLayer, RDNSLayer, RDNSNamesLayer, CloudRegionsLayer, LocationFixesLayer}

// r2Layers are the layer files that sync-geofeeds uploads; Download fetches
// them as they are. One that is missing or older than rowsMaxAge also skips
// the health check ping.
var r2Layers = []struct{ Name, Key string }{
	{WhoisLayer, geofeeds.WhoisRowsKey},
	{FeedsLayer, geofeeds.RowsKey},
}

// Pipeline runs the geo database build.
type Pipeline struct {
	DataDir     string
	PGSQL       string
	MMDBBuilder string // path to the mmdbbuilder binary
	Progress    func(string)

	R2          string // the private bucket: the R2 layers in, MMDB out
	GitHubToken string
	GitHubRepo  string // owner/name of the repo whose "latest" release gets the MMDB
	HCPing      string // optional healthchecks.io ping URL
	// Optional; without one Evaluate skips that reference. Secrets: never log them.
	MaxMindKey string // MAXMIND_LICENSE_KEY

	// Tests only.
	cloudRegionsURL  string
	oracleRegionsURL string
	stats            []struct{ Name, URL string }
	geoBlocks        string
	refURLs          *evalURLs
	writeIX          func(ctx context.Context, w *csv.Writer) (int, error)
	writeHosting     func(ctx context.Context, w *csv.Writer) (int, error)
	writeRDNS        func(ctx context.Context, scope string, w *csv.Writer) (int, error)
	readAnnounced    func(ctx context.Context) ([]asnPrefix, error)
	readOrgCities    func(ctx context.Context) ([]orgCityRow, bool, error)
	heldOutURLs      func(ctx context.Context) (map[string]int64, error)
	readFixes        func(ctx context.Context) ([]fixReport, error)
	fixesTimeout     time.Duration
}

// Source is what Download prepared for the run.
type Source struct {
	DateTag     string            `json:"date_tag"`
	Rows        map[string]int    `json:"rows"` // rows per layer file written from a source here (not the R2 layers)
	StatsStatus map[string]string `json:"stats_status"`
	GeoBlocks   string            `json:"geo_ip_blocks_status"`
	PDBASNs     int               `json:"pdb_asns"`
	PDBBroad    int               `json:"pdb_broad_skipped"`
	// PDBOrgCity is the number of 30-pdb ASNs (with a prefix) whose city is the PeeringDB organization's.
	PDBOrgCity int `json:"pdb_org_city"`
	// PDBOrgColumns is true when the organization query was used (asn_geo_pdb has the org_* columns);
	// false means the plain presence-city rows (the fallback before the columns exist).
	PDBOrgColumns bool `json:"pdb_org_columns"`
	// OrgCities is the number of rows of the organization cities file (the 81-org-city guess); 0
	// when no file was written.
	OrgCities int `json:"org_cities"`
	// ASNFeedASNs is the number of ASNs in the 38-asn-geofeed layer.
	ASNFeedASNs int `json:"asn_feed_asns"`
	// ASNFeedStates is the number of its decisions (an ASN and an address family) whose rows carry a
	// US state in the region column.
	ASNFeedStates int `json:"asn_feed_states"`
	// CloudRegions is the number of regions that got a city for the 68-cloud-regions layer and
	// CloudRegionsSeen the labels (regions and zones, the pseudo label global left out) in the region file.
	CloudRegions     int `json:"cloud_regions"`
	CloudRegionsSeen int `json:"cloud_regions_seen"`
	// CloudRegionsStates is how many of those regions carry a US state in the region column.
	CloudRegionsStates int `json:"cloud_regions_states"`
	// Both are summed over the operators of the layer (aws, oracle) whose file could be read.
	// CloudRegionsLeftOut names the operators that gave no rows.
	CloudRegionsLeftOut []string `json:"cloud_regions_left_out,omitempty"`
	// BGPRules is the number of community values learned as a city rule for the 25-bgp layer,
	// BGPKnown the prefixes of the communities file with a known geofeed city (the truth the
	// rules are learned on) and BGPPrefixes the prefixes that got a city.
	BGPRules    int `json:"bgp_rules"`
	BGPKnown    int `json:"bgp_known_prefixes"`
	BGPPrefixes int `json:"bgp_prefixes"`
	// BGPCut says which cuts of the 25-bgp layer ran ("on", "partial: no GeoNames", "partial: no
	// ASN prefixes", "off: ..."); the two counts are the rows left out (a row for both counts as
	// small city). bgp_prefixes is before the cut; the rows written are in rows["25-bgp.csv.gz"].
	BGPCut          string `json:"bgp_cut,omitempty"`
	BGPCutSmallCity int    `json:"bgp_cut_small_city"`
	BGPCutBigASN    int    `json:"bgp_cut_big_asn"`
	// LocationFixesRead is the number of browser location reports the 75-location-fixes layer read,
	// LocationFixesUsed those that gave a place and LocationFixesSkipped the rest by reason (counts only).
	LocationFixesRead    int            `json:"location_fixes_read,omitempty"`
	LocationFixesUsed    int            `json:"location_fixes_used,omitempty"`
	LocationFixesSkipped map[string]int `json:"location_fixes_skipped,omitempty"`
	// LocationFixesCapped is true when the read stopped at its row cap (only the newest reports are used).
	LocationFixesCapped bool `json:"location_fixes_capped,omitempty"`
	// R2Uploaded tells when sync-geofeeds uploaded each R2 layer in the build.
	R2Uploaded map[string]string `json:"r2_layers_uploaded"`
	// R2Reused lists the R2 layers that were not downloaded because the copy saved by
	// an earlier run still has the object's ETag.
	R2Reused []string `json:"r2_layers_reused,omitempty"`
	// StaleLayers are the R2 layers that were missing or older than rowsMaxAge;
	// Publish sends no health check ping then.
	StaleLayers []string `json:"stale_layers,omitempty"`

	// SkippedLayers are the optional layers (see optionalLayers) that are not
	// in the build this run: they had no rows or no object, or skip_layers
	// named them. The holder blocks file of the 85-holder-city guess (not a layer) is listed
	// by that name when it is missing, old or could not be fetched; so is the RTT file of the
	// country check (RTTCountrySource) and the hosting ping file of the ping country check (PingCountrySource).
	SkippedLayers []string `json:"skipped_layers,omitempty"`
}

func (s Source) skipped(layer string) bool { return slices.Contains(s.SkippedLayers, layer) }

// ValidateSkipLayers accepts only the optional layers.
func ValidateSkipLayers(layers []string) error {
	for _, name := range layers {
		if !slices.Contains(optionalLayers, name) {
			return fmt.Errorf("skip_layers: unknown layer %q (allowed: %s)", name, strings.Join(optionalLayers, ", "))
		}
	}
	return nil
}

// SkipLayers removes the named optional layers (see ValidateSkipLayers) from
// the layers directory and adds them to src.SkippedLayers, for manual test
// runs; the build and the holdout build then leave them out. A layer that is
// already skipped is not added twice.
func (p *Pipeline) SkipLayers(src *Source, layers []string) error {
	for _, name := range layers {
		if err := os.Remove(filepath.Join(p.layersDir(), name)); err != nil && !os.IsNotExist(err) {
			return err
		}
		if !src.skipped(name) {
			src.SkippedLayers = append(src.SkippedLayers, name)
			p.log("download: skipping %s (skip_layers)", name)
		}
	}
	return nil
}

func (p *Pipeline) dir() string       { return filepath.Join(p.DataDir, "geo") }
func (p *Pipeline) layersDir() string { return filepath.Join(p.dir(), "layers") }
func (p *Pipeline) outDir(dateTag string) string {
	return filepath.Join(p.DataDir, "out", "geo", dateTag)
}

func (p *Pipeline) log(format string, args ...any) {
	if p.Progress != nil {
		p.Progress(fmt.Sprintf(format, args...))
	}
}

// CheckSettings fails when a setting the run needs is missing or invalid, so
// a run stops before the downloads. R2 and PGSQL are always needed; GitHub
// only when publishing.
func (p *Pipeline) CheckSettings(publishing bool) error {
	if p.PGSQL == "" {
		return errors.New("PGSQL is not set")
	}
	if _, err := publish.NewR2(p.R2); err != nil {
		return err
	}
	if publishing {
		_, err := publish.NewRelease(p.GitHubToken, p.GitHubRepo)
		return err
	}
	return nil
}

// Download rebuilds the layer files from scratch: RIR stats and geo-ip-blocks
// from the web, the PeeringDB rows, exchange prefixes and rDNS rows from Postgres,
// and the whois geoloc and geofeed layers as sync-geofeeds uploaded them to R2.
func (p *Pipeline) Download(ctx context.Context, now time.Time) (Source, error) {
	src := Source{DateTag: now.UTC().Format(dateTagLayout), Rows: map[string]int{}, StatsStatus: map[string]string{},
		R2Uploaded: map[string]string{}}
	layers := p.layersDir()
	downloads := filepath.Join(p.dir(), "downloads")
	// Outputs are rebuilt each run: no layer file of an earlier run may outlive its source.
	if err := os.RemoveAll(layers); err != nil {
		return src, err
	}
	for _, dir := range []string{layers, downloads} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return src, err
		}
	}
	client := newHTTPClient()

	// 1. RIR stats.
	stats := p.stats
	if stats == nil {
		stats = rirStats
	}
	for _, s := range stats {
		path := filepath.Join(downloads, "delegated-"+s.Name)
		status, err := fetch(ctx, client, s.URL, path, now)
		if err != nil {
			return src, fmt.Errorf("%s stats: %w", s.Name, err)
		}
		src.StatsStatus[s.Name] = status
	}
	rows, err := writeLayer(filepath.Join(layers, RIRLayer), func(w *csv.Writer) error {
		for _, s := range stats {
			blocks, err := writeStatsRows(filepath.Join(downloads, "delegated-"+s.Name), w)
			if err != nil {
				return fmt.Errorf("%s stats: %w", s.Name, err)
			}
			if blocks < minStatsBlocks {
				return fmt.Errorf("%s stats: %d blocks, fewer than %d", s.Name, blocks, minStatsBlocks)
			}
			p.log("download: %s stats %s, %d blocks", s.Name, src.StatsStatus[s.Name], blocks)
		}
		return nil
	})
	if err != nil {
		return src, err
	}
	src.Rows[RIRLayer] = rows

	// 2. geo-ip-blocks.
	blocksURL := p.geoBlocks
	if blocksURL == "" {
		blocksURL = geoIPBlocksURL
	}
	tarball := filepath.Join(downloads, "geo-ip-blocks.tar.gz")
	if src.GeoBlocks, err = fetch(ctx, client, blocksURL, tarball, now); err != nil {
		return src, fmt.Errorf("geo-ip-blocks: %w", err)
	}
	var names map[string]string
	rows, err = writeLayer(filepath.Join(layers, IPverseLayer), func(w *csv.Writer) error {
		var err error
		names, _, err = writeGeoIPBlocksRows(tarball, w)
		if err == nil && len(names) < minGeoCountries {
			err = fmt.Errorf("%d countries, fewer than %d", len(names), minGeoCountries)
		}
		if err != nil {
			return fmt.Errorf("geo-ip-blocks: %w", err)
		}
		return nil
	})
	if err != nil {
		return src, err
	}
	src.Rows[IPverseLayer] = rows
	p.log("download: geo-ip-blocks %s, %d countries, %d IPv4 prefixes", src.GeoBlocks, len(names), rows)
	if err := writeNames(filepath.Join(layers, NamesFile), names); err != nil {
		return src, err
	}

	// 3. PeeringDB rows.
	rows, err = writeLayer(filepath.Join(layers, PDBLayer), func(w *csv.Writer) error {
		asns, _, broad, orgCity, orgColumns, err := writePDBRows(ctx, p.PGSQL, w)
		if err == nil && asns < minPDBASNs {
			err = fmt.Errorf("%d ASNs, fewer than %d", asns, minPDBASNs)
		}
		if err != nil {
			return fmt.Errorf("PeeringDB rows: %w", err)
		}
		src.PDBASNs = asns
		src.PDBBroad = broad
		src.PDBOrgCity = orgCity
		src.PDBOrgColumns = orgColumns
		return nil
	})
	if err != nil {
		return src, err
	}
	src.Rows[PDBLayer] = rows
	p.log("download: PeeringDB rows for %d ASNs, %d prefixes, %d broad IPv4 skipped, %d ASNs with the organization city (org columns %t)", src.PDBASNs, rows, src.PDBBroad, src.PDBOrgCity, src.PDBOrgColumns)

	// 3b. The organization cities of the same table, for the 81-org-city guess (not a layer).
	if err := p.downloadOrgCities(ctx, &src); err != nil {
		return src, err
	}

	// 4. Hosting networks with all facilities in one city.
	write := p.writeHosting
	if write == nil {
		write = func(ctx context.Context, w *csv.Writer) (int, error) { return writeHostingRows(ctx, p.PGSQL, w) }
	}
	if err := p.downloadOptional(ctx, layers, &src, HostingLayer, 0, "PeeringDB hosting networks",
		"has sync-peeringdb run since the facility columns were added?", write); err != nil {
		return src, err
	}

	// 5. Internet exchange peering LAN prefixes.
	write = p.writeIX
	if write == nil {
		write = func(ctx context.Context, w *csv.Writer) (int, error) { return writeIXRows(ctx, p.PGSQL, w) }
	}
	if err := p.downloadOptional(ctx, layers, &src, IXLayer, minIXPrefixes, "PeeringDB exchange prefixes",
		"has sync-peeringdb run since the exchange layer was added?", write); err != nil {
		return src, err
	}

	// 6. to 8. The rDNS layers resolve-ips wrote: the announced prefixes (wide), the traced /24s
	// and the /24s located by their sampled customer names.
	writeScope := p.writeRDNS
	if writeScope == nil {
		writeScope = func(ctx context.Context, scope string, w *csv.Writer) (int, error) {
			return writeRDNSRows(ctx, p.PGSQL, scope, w)
		}
	}
	for _, l := range rdnsLayers {
		if err := p.downloadOptional(ctx, layers, &src, l.name, 0, "rDNS "+l.scope+" rows",
			"has resolve-ips run?", func(ctx context.Context, w *csv.Writer) (int, error) {
				return writeScope(ctx, l.scope, w)
			}); err != nil {
			return src, err
		}
	}

	// 9. and 10. The layers sync-geofeeds uploaded: whois geoloc and geofeeds.
	r2, err := publish.NewR2(p.R2)
	if err != nil {
		return src, err
	}
	if err := p.downloadR2Layers(ctx, r2.DownloadIfChanged, downloads, layers, now, &src); err != nil {
		return src, err
	}

	// 11. The dominant geofeed city of each ASN, from the geofeed layer just downloaded.
	if err := p.downloadASNFeed(ctx, layers, &src); err != nil {
		return src, err
	}

	// 11b. The cities that the region file of Amazon stands for, learned on the geofeed layer.
	if err := p.downloadCloudRegions(ctx, client, downloads, layers, now, &src); err != nil {
		return src, err
	}

	// 12. The cities that BGP community values stand for (sync-bgp's file in R2), learned on
	// the geofeed layer.
	if err := p.downloadBGP(ctx, r2.DownloadIfChanged, client, downloads, layers, now, &src); err != nil {
		return src, err
	}

	// 13. The M-Lab hop cities (import-mlab's layer file in R2), put in as it is.
	if err := p.downloadMLab(ctx, r2.DownloadIfChanged, downloads, layers, now, &src); err != nil {
		return src, err
	}

	// 13a. The M-Lab same-router cities (import-mlab's second layer file in R2), put in as it is.
	if err := p.downloadMLabRouter(ctx, r2.DownloadIfChanged, downloads, layers, now, &src); err != nil {
		return src, err
	}

	// 13b. The M-Lab speed test site cities (import-mlab-sites' layer file in R2), put in as it is.
	if err := p.downloadMLabSites(ctx, r2.DownloadIfChanged, downloads, layers, now, &src); err != nil {
		return src, err
	}

	// 14. The ARIN registrant cities (sync-arin-whois's layer file in R2), put in as it is.
	if err := p.downloadARIN(ctx, r2.DownloadIfChanged, downloads, layers, now, &src); err != nil {
		return src, err
	}

	// 14b. The holder blocks of ARIN (the same workflow's second file), for the 85-holder-city guess.
	if err := p.downloadHolderCities(ctx, r2.DownloadIfChanged, downloads, now, &src); err != nil {
		return src, err
	}

	// 14c. The M-Lab reply times (import-mlab-sites' second file), for the RTT country check.
	if err := p.downloadRTTCountry(ctx, r2.DownloadIfChanged, downloads, now, &src); err != nil {
		return src, err
	}

	// 14d. The hosting ping times (sync-hosting-ping's file), for the ping country check and the ping city check.
	if err := p.downloadPingCountry(ctx, r2.DownloadIfChanged, downloads, now, &src); err != nil {
		return src, err
	}

	// 15. The cities named by whois descriptions (sync-geofeeds' layer file in R2), put in as it is.
	if err := p.downloadWhoisText(ctx, r2.DownloadIfChanged, downloads, layers, now, &src); err != nil {
		return src, err
	}

	// 16. The geofeed files found in GitHub repositories (sync-geofeeds' layer file in R2), put in as it is.
	if err := p.downloadGitHubFeeds(ctx, r2.DownloadIfChanged, downloads, layers, now, &src); err != nil {
		return src, err
	}

	// 17. The cities of the browser location reports (public.location_fixes), placed with GeoNames.
	if err := p.downloadLocationFixes(ctx, client, layers, now, &src); err != nil {
		return src, err
	}
	return src, nil
}

// downloadASNFeed writes the 38-asn-geofeed layer from the geofeed layer in the
// layers directory and the announced prefixes in Postgres (read once). The prefixes
// are saved in the geo directory, outside the layers, for the holdout build. The
// layer is skipped (src.SkippedLayers) when there is no geofeed layer or no ASN
// has a dominant city; a database error fails.
func (p *Pipeline) downloadASNFeed(ctx context.Context, layers string, src *Source) error {
	prefixesPath := filepath.Join(p.dir(), asnPrefixesFile)
	// An old copy must not outlive this run: the holdout build trusts it matches the layer.
	if err := os.Remove(prefixesPath); err != nil && !os.IsNotExist(err) {
		return err
	}
	feeds := filepath.Join(layers, FeedsLayer)
	if _, err := os.Stat(feeds); err != nil {
		if !os.IsNotExist(err) {
			return err
		}
		src.SkippedLayers = append(src.SkippedLayers, ASNFeedLayer)
		p.log("download: WARNING no %s; building without the %s layer", FeedsLayer, ASNFeedLayer)
		return nil
	}
	read := p.readAnnounced
	if read == nil {
		read = func(ctx context.Context) ([]asnPrefix, error) { return readAnnounced(ctx, p.PGSQL) }
	}
	announced, err := read(ctx)
	if err != nil {
		return fmt.Errorf("ASN announced prefixes: %w", err)
	}
	if err := writeAnnouncedFile(prefixesPath, announced); err != nil {
		return fmt.Errorf("save ASN announced prefixes: %w", err)
	}
	asns, states := 0, 0
	rows, err := writeLayer(filepath.Join(layers, ASNFeedLayer), func(w *csv.Writer) error {
		var n int
		var err error
		asns, n, states, err = asnFeedRows(feeds, announced, w)
		if err == nil && n == 0 {
			err = ErrNoRows
		}
		return err
	})
	if errors.Is(err, ErrNoRows) {
		src.SkippedLayers = append(src.SkippedLayers, ASNFeedLayer)
		p.log("download: WARNING no ASN has a dominant geofeed city; building without the %s layer", ASNFeedLayer)
		return nil
	}
	if err != nil {
		return fmt.Errorf("ASN geofeed rows: %w", err)
	}
	src.ASNFeedASNs = asns
	src.ASNFeedStates = states
	src.Rows[ASNFeedLayer] = rows
	p.log("download: ASN geofeed city for %d ASNs, %d prefixes (%d decisions with a state)", asns, rows, states)
	return nil
}

// r2Fetch is publish.R2.DownloadIfChanged: it saves the object at key to path
// unless its ETag is etag (then downloaded is false), and says what the object is.
type r2Fetch func(ctx context.Context, key, path, etag string) (info publish.ObjectInfo, downloaded bool, err error)

// downloadR2Layers puts the R2 layers into the layers directory as they are
// (no conversion). sync-geofeeds replaces them once a day, so the last download
// of each stays in downloads (which Download does not empty) with its ETag in
// <name>.etag beside it: an object with that ETag is not downloaded again, the
// saved copy is copied into the layers directory (which is rebuilt every run).
// A missing optional one is skipped with a warning; any other error fails. A layer
// that is missing or older than rowsMaxAge (by the object's own modified time, also
// for a reused copy) goes into src.StaleLayers.
func (p *Pipeline) downloadR2Layers(ctx context.Context, fetch r2Fetch, downloads, layers string, now time.Time, src *Source) error {
	for _, l := range r2Layers {
		saved := filepath.Join(downloads, l.Name)
		info, downloaded, err := fetch(ctx, l.Key, saved, savedETag(saved))
		if errors.Is(err, publish.ErrNotFound) && slices.Contains(optionalLayers, l.Name) {
			src.SkippedLayers = append(src.SkippedLayers, l.Name)
			src.StaleLayers = append(src.StaleLayers, l.Name)
			p.log("download: WARNING %s is not in R2 (has sync-geofeeds uploaded it?); building without it", l.Name)
			continue
		}
		if err != nil {
			return fmt.Errorf("%s (has sync-geofeeds uploaded it?): %w", l.Name, err)
		}
		if downloaded {
			p.saveETag(saved, info.ETag, l.Name)
		} else {
			src.R2Reused = append(src.R2Reused, l.Name)
		}
		if err := copyFile(saved, filepath.Join(layers, l.Name)); err != nil {
			return err
		}
		src.R2Uploaded[l.Name] = info.LastModified.UTC().Format(time.RFC3339)
		if now.Sub(info.LastModified) > rowsMaxAge {
			src.StaleLayers = append(src.StaleLayers, l.Name)
			p.log("download: WARNING %s is from %s; is sync-geofeeds failing?", l.Name, src.R2Uploaded[l.Name])
		}
		how := "downloaded"
		if !downloaded {
			how = "unchanged, saved copy used"
		}
		p.log("download: %s uploaded %s (%s)", l.Name, src.R2Uploaded[l.Name], how)
	}
	return nil
}

// saveETag writes the ETag beside the saved copy of an R2 object. It is written after the
// file: a crash in between only costs one more download.
func (p *Pipeline) saveETag(saved, etag, name string) {
	err := os.WriteFile(saved+etagSuffix+".tmp", []byte(etag), 0o640)
	if err == nil {
		err = os.Rename(saved+etagSuffix+".tmp", saved+etagSuffix)
	}
	if err != nil {
		os.Remove(saved + etagSuffix)
		p.log("download: could not save the ETag of %s: %v", name, err)
	}
}

// etagSuffix names the file that holds the ETag of a saved R2 layer.
const etagSuffix = ".etag"

// savedETag returns the ETag saved for the R2 layer copy at path, or "" when the
// copy or its ETag is missing: then the layer is downloaded.
func savedETag(path string) string {
	if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
		return ""
	}
	data, err := os.ReadFile(path + etagSuffix)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// copyFile copies src to dst through a temporary file.
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".tmp"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o640)
	if err != nil {
		return err
	}
	defer os.Remove(tmp)
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

// downloadOptional writes an optional layer file. When write returns ErrNoRows
// (its source is missing or empty, the state before sync-peeringdb has filled
// it) the layer is skipped for this run: its name goes into src.SkippedLayers
// and no file is written, so BuildMMDB and Evaluate leave it out. Any other
// error fails, and so does fewer than minRows rows (a minRows of 0 accepts any
// count).
func (p *Pipeline) downloadOptional(ctx context.Context, layers string, src *Source, name string, minRows int,
	label, hint string, write func(context.Context, *csv.Writer) (int, error)) error {
	path := filepath.Join(layers, name)
	rows, err := writeLayer(path, func(w *csv.Writer) error {
		n, err := write(ctx, w)
		if err == nil && n < minRows {
			err = fmt.Errorf("%d prefixes, fewer than %d", n, minRows)
		}
		return err
	})
	if errors.Is(err, ErrNoRows) {
		src.SkippedLayers = append(src.SkippedLayers, name)
		p.log("download: WARNING %s has no rows (%s); building without the %s layer", label, hint, name)
		return nil
	}
	if err != nil {
		return fmt.Errorf("%s: %w", label, err)
	}
	src.Rows[name] = rows
	p.log("download: %s, %d rows", label, rows)
	return nil
}

// writeLayer writes a layer file (gzipped, with the header line
// prefix,country,region,city,source) through a temporary file and returns its
// row count. Every source here writes its layer through it; fill writes the
// rows with layerRow.
func writeLayer(path string, fill func(w *csv.Writer) error) (int, error) {
	tmp := path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return 0, err
	}
	defer os.Remove(tmp)
	defer f.Close()
	gz := gzip.NewWriter(f)
	counter := &countingWriter{w: gz}
	w := csv.NewWriter(counter)
	w.Write([]string{"prefix", "country", "region", "city", "source"})
	if err := fill(w); err != nil {
		return 0, err
	}
	w.Flush()
	if err := w.Error(); err != nil {
		return 0, err
	}
	if err := gz.Close(); err != nil {
		return 0, err
	}
	if err := f.Close(); err != nil {
		return 0, err
	}
	return counter.lines - 1, os.Rename(tmp, path)
}

// countingWriter counts the lines written through it.
type countingWriter struct {
	w     io.Writer
	lines int
}

func (c *countingWriter) Write(b []byte) (int, error) {
	c.lines += bytes.Count(b, []byte{'\n'})
	return c.w.Write(b)
}

func writeNames(path string, names map[string]string) error {
	codes := make([]string, 0, len(names))
	for code := range names {
		codes = append(codes, code)
	}
	sort.Strings(codes)
	var b strings.Builder
	for _, code := range codes {
		fmt.Fprintf(&b, "%s\t%s\n", code, names[code])
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(b.String()), 0o640); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// BuildMMDBOutput describes the built ip2geo MMDB.
type BuildMMDBOutput struct {
	Path      string         `json:"path"`
	Prefixes  map[string]int `json:"prefixes"` // networks written per layer
	Skipped   map[string]int `json:"skipped,omitempty"`
	SizeBytes int64          `json:"size_bytes"`
	// Coordinates is "on" when the build placed cities with the GeoNames copy
	// (latitude and longitude), or "skipped: <reason>" when it was built without.
	Coordinates string `json:"coordinates"`
	// ASNMain is "on" when the build gave the main city of each ASN to its addresses
	// that have a country and no city (-asn-main, a guess), or "skipped: no ASN prefixes" / "skipped: ASN prefixes unreadable".
	ASNMain string `json:"asn_main"`
	// HolderCity is "on" when the build gave the registrant city of ARIN's wide blocks to
	// unannounced address space inside them (-holders, the guess 85-holder-city; it needs the
	// ASN main fill), or "skipped: no ASN prefixes" / "skipped: no holder blocks" /
	// "skipped: holder blocks unreadable".
	HolderCity string `json:"holder_city"`
	// OrgCity is "on" when the build gave the PeeringDB organization city of an ASN to its addresses
	// that have no city, before the other guesses (-org-cities, the guess 81-org-city; it needs the
	// ASN main fill), or "skipped: no ASN prefixes" / "skipped: no organization cities" /
	// "skipped: organization cities unreadable". OrgCityAddresses counts the addresses it filled.
	OrgCity          string `json:"org_city"`
	OrgCityAddresses int    `json:"org_city_addresses,omitempty"`
	// RTTCountry is "on" when the build ran the speed-of-light country check with the M-Lab reply
	// times (-rtt-country; needs GeoNames), or "skipped: no GeoNames" / "skipped: no reply times" /
	// "skipped: reply times unreadable". RTTCountryChanged counts the /24s whose country it changed.
	RTTCountry        string `json:"rtt_country"`
	RTTCountryChanged int    `json:"rtt_country_changed,omitempty"`
	// RTTCity is the status of the speed-of-light city check (-rtt-city, after the guesses; it
	// gets the same file and has the same values as RTTCountry). RTTCityChanged counts the tree
	// parts the whole city check gave another city (87-rtt-network plus 87-rtt-country), with the
	// ping times of PingCity too when they are on. RTTCity is the status of the M-Lab file only:
	// with PingCity on the check runs, and RTTCityChanged is set, also when RTTCity says skipped.
	RTTCity        string `json:"rtt_city"`
	RTTCityChanged int    `json:"rtt_city_changed,omitempty"`
	// RTTCityMoved counts the parts the city check moved to another country (-rtt-city-move);
	// they are also in RTTCityChanged.
	RTTCityMoved int `json:"rtt_city_moved,omitempty"`
	// RTTCityFeedReplaced counts the 70-geofeeds parts the city check replaced (-rtt-city-feed);
	// they are also in RTTCityChanged.
	RTTCityFeedReplaced int `json:"rtt_city_feed_replaced,omitempty"`
	// KosovoRows counts the rows the builder relabelled AL -> XK (-kosovo).
	KosovoRows int `json:"kosovo_rows,omitempty"`
	// PocketRows counts the higher-layer rows the builder wrote around lower-layer /24s (-pockets).
	PocketRows int `json:"pocket_rows,omitempty"`
	// KeepNarrowRows counts the higher-layer rows the builder kept out of a narrow lower-layer
	// city, at one address or more (-keep-narrow).
	KeepNarrowRows int `json:"keep_narrow_rows,omitempty"`
	// PingCountry is the status of the speed-of-light country check with the hosting ping times
	// (-ping-country, the same kind of check as RTTCountry): "on", "skipped: no GeoNames",
	// "skipped: no ping times", "skipped: ping times unreadable" or "skipped: sites not placed" (the
	// builder found fewer than 3 site columns GeoNames places). PingCountryChanged counts the
	// /24s whose country it changed.
	PingCountry        string `json:"ping_country"`
	PingCountryChanged int    `json:"ping_country_changed,omitempty"`
	// PingCity is the status of the ping times (at most 30 ms) as extra disks of the city check
	// (-ping-city; the same file and the same values as PingCountry). PingCityNetworks counts the
	// /24s of the ping file that gave at least one such time.
	PingCity         string `json:"ping_city"`
	PingCityNetworks int    `json:"ping_city_networks,omitempty"`
	// AnycastNetworks counts the /24s the builder marked anycast (-anycast; the same file and the same
	// conditions as PingCity; information only).
	AnycastNetworks int `json:"anycast_networks,omitempty"`
	// GeoNamesAll is "on" when the build passed the full GeoNames list (-geonames-all; it needs
	// GeoNames), so a city the main list does not place is looked up in it, or "skipped: no
	// GeoNames" / "skipped: no full list" / "skipped: full list unreadable".
	// GeoNamesAllPlaced counts the distinct (country, city) names it placed.
	GeoNamesAll       string `json:"geonames_all"`
	GeoNamesAllPlaced int    `json:"geonames_all_placed,omitempty"`
	// Fallback is "on": the build passes -fallback, so the addresses still without a city
	// get the guesses 82-asn-likely, 84-asn-near, 85-asn-half, 88-asn-far, 89-asn-anywhere and 89-country-near (only with the ASN prefixes)
	// and 86-country-main (always).
	Fallback string `json:"fallback"`
	// CoordinatesPlaced and CoordinatesUnplaced count the new records with a city
	// that got coordinates and that GeoNames could not place (counts only).
	CoordinatesPlaced   int `json:"coordinates_placed,omitempty"`
	CoordinatesUnplaced int `json:"coordinates_unplaced,omitempty"`
}

// coordinatesSummary matches mmdbbuilder's "coordinates: P records placed, U cities not placed".
var coordinatesSummary = regexp.MustCompile(`(?m)^coordinates: (\d+) records placed, (\d+) cities not placed$`)

// rttCitySummary matches mmdbbuilder's "rtt-city: R rows, S skipped, N /24s, I impossible parts, B 87-rtt-network, C 87-rtt-country, K kept".
var rttCitySummary = regexp.MustCompile(`(?m)^rtt-city: \d+ rows, \d+ skipped, \d+ /24s, \d+ impossible parts, (\d+) 87-rtt-network, (\d+) 87-rtt-country, \d+ kept$`)

// rttCityMoveSummary matches mmdbbuilder's "rtt-city-move: M parts moved to another country".
var rttCityMoveSummary = regexp.MustCompile(`(?m)^rtt-city-move: (\d+) parts moved to another country$`)

// rttCityFeedSummary matches mmdbbuilder's "rtt-city-feed: N geofeed parts impossible, M replaced,
// P /24s, A addresses"; the first group is M.
var rttCityFeedSummary = regexp.MustCompile(`(?m)^rtt-city-feed: \d+ geofeed parts impossible, (\d+) replaced, \d+ /24s, \d+ addresses$`)

// kosovoSummary matches mmdbbuilder's "kosovo: R rows moved to XK".
var kosovoSummary = regexp.MustCompile(`(?m)^kosovo: (\d+) rows moved to XK$`)

// orgCitySummary matches mmdbbuilder's "org-city: R rows, P placed, S skipped; A addresses filled".
var orgCitySummary = regexp.MustCompile(`(?m)^org-city: \d+ rows, \d+ placed, \d+ skipped; (\d+) addresses filled$`)

// pocketsSummary matches mmdbbuilder's "pockets: <layer> rows split R around P <layer> /24s".
var pocketsSummary = regexp.MustCompile(`(?m)^pockets: \S+ rows split (\d+) around \d+ \S+ /24s$`)

// keepNarrowSummary matches mmdbbuilder's "keep-narrow: <layer> rows kept out N of M for <layer> cities of /B or longer".
var keepNarrowSummary = regexp.MustCompile(`(?m)^keep-narrow: \S+ rows kept out (\d+) of \d+ for \S+ cities of /\d+ or longer$`)

// pingCountrySummary matches mmdbbuilder's "ping-country: R rows, S skipped, N /24s, C /24s changed, P parts changed".
var pingCountrySummary = regexp.MustCompile(`(?m)^ping-country: \d+ rows, \d+ skipped, \d+ /24s, (\d+) /24s changed, \d+ parts changed$`)

// pingCountrySkipped matches mmdbbuilder's line for a ping file whose sites GeoNames does not place
// (the check is skipped, the build goes on).
var pingCountrySkipped = regexp.MustCompile(`(?m)^ping-country: skipped: `)

// pingCitySummary matches mmdbbuilder's "ping-city: R times, S skipped, N /24s".
var pingCitySummary = regexp.MustCompile(`(?m)^ping-city: \d+ times, \d+ skipped, (\d+) /24s$`)

// anycastSummary matches mmdbbuilder's "anycast: R rows, A /24s anycast, M /24s marked, N without a record".
var anycastSummary = regexp.MustCompile(`(?m)^anycast: \d+ rows, \d+ /24s anycast, (\d+) /24s marked, \d+ without a record$`)

// pingCitySkipped matches mmdbbuilder's line for a ping file whose sites GeoNames does not place.
var pingCitySkipped = regexp.MustCompile(`(?m)^ping-city: skipped: `)

// rttCountrySummary matches mmdbbuilder's "rtt-country: R rows, S skipped, N /24s, C /24s changed, P parts changed".
var rttCountrySummary = regexp.MustCompile(`(?m)^rtt-country: \d+ rows, \d+ skipped, \d+ /24s, (\d+) /24s changed, \d+ parts changed$`)

// cityFallbackSummary matches mmdbbuilder's "city-fallback: R rows placed from the full list, N names placed, A ambiguous, U still unplaced".
var cityFallbackSummary = regexp.MustCompile(`(?m)^city-fallback: \d+ rows placed from the full list, (\d+) names placed, \d+ ambiguous, \d+ still unplaced$`)

// geoNamesWait bounds the GeoNames download of the build: a stalled server
// only costs the coordinates, never the build.
const geoNamesWait = 5 * time.Minute

// prepareGeoNames makes build-geo-data's own copy of GeoNames cities1000.txt
// available (the same copy, 7-day gate and .checked file the evaluation uses).
// It returns the path, or "" and the reason; a problem here never fails the build.
func (p *Pipeline) prepareGeoNames(ctx context.Context) (path, status string) {
	dir := p.evalDir()
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return "", "skipped: " + err.Error()
	}
	fetchCtx, cancel := context.WithTimeout(ctx, geoNamesWait)
	defer cancel()
	path, status = p.fetchGeoNames(fetchCtx, newHTTPClient(), dir, time.Now().UTC())
	p.log("mmdb: geonames: %s", status)
	return path, status
}

// layerSummary matches mmdbbuilder's "layer <name>: R rows, P prefixes, S skipped". The
// guesses print the same line (layer 81-org-city, 80-asn-main, 82-asn-likely, 84-asn-near, 85-asn-half, 85-holder-city, 86-country-main,
// 87-rtt-network, 87-rtt-country, 88-asn-far, 89-asn-anywhere, 89-country-near),
// so they are in the prefixes of the task output.
var layerSummary = regexp.MustCompile(`(?m)^layer (\S+): \d+ rows, (\d+) prefixes, (\d+) skipped$`)

// layerFiles lists the layer files in the layers directory, sorted by name:
// that is the order they are applied in.
func (p *Pipeline) layerFiles() ([]string, error) {
	entries, err := os.ReadDir(p.layersDir())
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".csv.gz") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	return names, nil
}

// geoArgs are the arguments of "mmdbbuilder geo": every layer file in the layers
// directory in name order (the first must be RIRLayer, which the
// -within-first and -first-country rules judge rows against), each rule of layerRules named for the layers that
// are there (a rule for an absent file is not passed). replace maps a layer name
// to another file passed in its place (the holdout build: the kept feeds, the
// ASN layer recomputed from them); an empty path leaves that layer out, and
// out of its rule flag. BuildMMDB passes none, and it and the holdout build both
// go through here, so they use the same layers and rules.
//
// extra are more flags of "mmdbbuilder geo", put before the layer files.
func (p *Pipeline) geoArgs(out string, replace map[string]string, extra ...string) ([]string, error) {
	names, err := p.layerFiles()
	if err != nil {
		return nil, err
	}
	// -within-first and -first-country judge rows against the first layer passed.
	if len(names) == 0 || names[0] != RIRLayer {
		return nil, fmt.Errorf("the layers must start with %s, not %v", RIRLayer, names)
	}
	names = slices.DeleteFunc(names, func(name string) bool { path, ok := replace[name]; return ok && path == "" })
	args := []string{"geo", "-out", out, "-names", filepath.Join(p.layersDir(), NamesFile)}
	args = append(args, extra...)
	// One flag per distinct rule of layerRules, sorted, naming its layers that are there.
	var flags []string
	for _, flag := range layerRules {
		if !slices.Contains(flags, flag) {
			flags = append(flags, flag)
		}
	}
	sort.Strings(flags)
	for _, flag := range flags {
		var named []string
		for _, name := range names {
			if layerRules[name] == flag {
				named = append(named, name)
			}
		}
		if len(named) > 0 {
			args = append(args, flag, strings.Join(named, ","))
		}
	}
	args = append(args, kosovoFlag) // every geo build (final, retries, holdout) passes it: one place, here
	if slices.Contains(names, PDBLayer) && slices.Contains(names, WhoisTextLayer) {
		args = append(args, pocketsFlag, PDBLayer+":"+WhoisTextLayer)
	}
	if slices.Contains(names, PDBLayer) && slices.Contains(names, MLabLayer) {
		args = append(args, keepNarrowFlag, PDBLayer+":"+MLabLayer+":"+strconv.Itoa(keepNarrowBits))
	}
	for _, name := range names {
		if path := replace[name]; path != "" {
			args = append(args, path)
		} else {
			args = append(args, filepath.Join(p.layersDir(), name))
		}
	}
	return args, nil
}

// runBuilder runs mmdbbuilder and returns what it printed.
func (p *Pipeline) runBuilder(ctx context.Context, args []string) (string, error) {
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, p.MMDBBuilder, args...)
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("mmdbbuilder %s: %w: %s", args[0], err, outputs.LastLines(stderr.String(), 5))
	}
	return stdout.String(), nil
}

// ASNMainSource is the name mmdbbuilder prints for the ASN main city fill ("layer 80-asn-main: ..."),
// and its city_source in the MMDB.
const ASNMainSource = "80-asn-main"

// asnMainFlag is the "mmdbbuilder geo" flag of the ASN main city fill.
const asnMainFlag = "-asn-main"

// asnMainArgs is the flag that gives mmdbbuilder the ASN prefixes Download saved, and
// the status for the output: "on", "skipped: no ASN prefixes" (no file) or
// "skipped: ASN prefixes unreadable" (the file cannot be read or has no rows); in both
// skipped cases no flag is passed, so a bad file never fails the build. The fill is a
// guess made inside the builder because it needs the merged result of all
// layers, so it is not a layer file (not in layerRules or optionalLayers).
// Download deletes the file at its start and writes it again only when it reads
// public.asn, so a file that is here belongs to this run's layers, never to an older one.
func (p *Pipeline) asnMainArgs() (args []string, status string) {
	path := filepath.Join(p.dir(), asnPrefixesFile)
	if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
		return nil, "skipped: no ASN prefixes"
	}
	rows, err := readAnnouncedFile(path)
	if err != nil || len(rows) == 0 {
		p.log("mmdb: WARNING %s is unreadable or empty; building without the %s fill", path, ASNMainSource)
		return nil, "skipped: ASN prefixes unreadable"
	}
	return []string{asnMainFlag, path}, "on"
}

// fallbackFlag is the "mmdbbuilder geo" flag of the six more guesses (82-asn-likely,
// 84-asn-near, 86-country-main, 88-asn-far, 89-asn-anywhere, 89-country-near) for the addresses the ASN main city fill left without a city.
// Every build passes it, also when the ASN prefixes are missing: then only the country
// guess (86-country-main) runs.
const fallbackFlag = "-fallback"

// kosovoFlag makes the builder relabel AL rows inside the prefixes of Kosovo holders as XK (a
// fixed table in mmdbbuilder). geoArgs adds it to every build.
const kosovoFlag = "-kosovo"

// pocketsFlag makes the builder write a broader row of the second layer around the IPv4 /24 rows
// with a city of the first (see layerRules). geoArgs adds it to every build that has both layers.
const pocketsFlag = "-pockets"

// keepNarrowFlag makes the builder keep a city of a narrow row of the first layer (IPv4,
// keepNarrowBits or longer) when a row of the second would write over it (see layerRules).
// geoArgs adds it to every build that has both layers.
const keepNarrowFlag = "-keep-narrow"

// keepNarrowBits is how long a PeeringDB prefix must be for keepNarrowFlag.
const keepNarrowBits = 20

// BuildMMDB runs "mmdbbuilder geo" on the layer files.
func (p *Pipeline) BuildMMDB(ctx context.Context, src Source) (BuildMMDBOutput, error) {
	dir := p.outDir(src.DateTag)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return BuildMMDBOutput{}, err
	}
	// mmdbbuilder writes through a temporary file and renames it into place.
	final := filepath.Join(dir, fmt.Sprintf(mmdbFileFormat, src.DateTag))
	// GeoNames gives the cities their coordinates. Without it, or when the
	// builder cannot read it, the MMDB is built without them.
	geonames, status := p.prepareGeoNames(ctx)
	if err := ctx.Err(); err != nil {
		return BuildMMDBOutput{}, err
	}
	coordinates := "skipped: " + strings.TrimPrefix(status, "skipped: ")
	var extra []string
	var rttArgs []string
	rttStatus := "skipped: no GeoNames"
	var pingArgs []string
	pingStatus := "skipped: no GeoNames"
	allStatus := "skipped: no GeoNames"
	var all string // the full GeoNames list, only with GeoNames
	if geonames != "" {
		extra = []string{"-geonames", geonames}
		all, allStatus = p.prepareGeoNamesAll(ctx)
		if all != "" {
			extra = append(extra, geonamesAllFlag, all)
			allStatus = "on"
		} else if allStatus == geonamesAllRejected {
			allStatus = "skipped: full list unreadable" // a copy was fetched and rejected
		} else {
			allStatus = "skipped: no full list" // no download and no copy, or no directory
		}
		rttArgs, rttStatus = p.rttCountryArgs(true)
		if len(rttArgs) == 2 { // the city check takes the same file
			rttArgs = append(rttArgs, rttCityFlag, rttArgs[1])
		}
		pingArgs, pingStatus = p.pingCountryArgs(true)
		if len(pingArgs) == 2 { // the city check takes the same file
			pingArgs = append(pingArgs, pingCityFlag, pingArgs[1], anycastFlag, pingArgs[1]) // the city check and the anycast mark take the same file
		}
		coordinates = "on"
		if strings.HasPrefix(status, "stale: ") {
			coordinates = "on (" + status + ")"
		}
	}
	asnMainArgs, asnMain := p.asnMainArgs()
	holderArgs, holderCity := p.holderArgs(asnMain == "on")
	orgArgs, orgCity := p.orgCityArgs(asnMain == "on")
	guesses := slices.Concat(asnMainArgs, holderArgs, orgArgs, []string{fallbackFlag}) // the flags of the guesses; the retry without GeoNames passes the same ones
	extra = append(extra, guesses...)
	extra = append(extra, rttArgs...)  // -rtt-country and -rtt-city; not in guesses: the retry without GeoNames must not pass them
	extra = append(extra, pingArgs...) // -ping-country, -ping-city and -anycast, the same
	// the city check runs: it may move a country to a clearly fitting neighbour city, and it also
	// replaces a geofeed city that is far beyond the disks
	if slices.Contains(rttArgs, rttCityFlag) || slices.Contains(pingArgs, pingCityFlag) {
		extra = append(extra, rttCityMoveFlag, strconv.Itoa(rttCityMoveKm), rttCityFeedFlag, strconv.Itoa(rttCityFeedKm))
	}
	args, err := p.geoArgs(final, nil, extra...)
	if err != nil {
		return BuildMMDBOutput{}, err
	}
	stdout, err := p.runBuilder(ctx, args)
	if err != nil && all != "" && strings.Contains(err.Error(), all) {
		// The builder named the full list in its error: build again without that list only.
		p.log("mmdb: full GeoNames list unusable, building without it: %v", err)
		allStatus = "skipped: full list unreadable"
		extra = slices.DeleteFunc(extra, func(a string) bool { return a == geonamesAllFlag || a == all })
		if args, err = p.geoArgs(final, nil, extra...); err == nil {
			stdout, err = p.runBuilder(ctx, args)
		}
	}
	if err != nil && geonames != "" && strings.Contains(err.Error(), geonames) {
		// The builder named the GeoNames file in its error: build again without it.
		p.log("mmdb: geonames unusable, building without coordinates: %v", err)
		coordinates = "skipped: the builder could not read the GeoNames file"
		rttStatus = "skipped: no GeoNames"
		pingStatus = "skipped: no GeoNames"
		allStatus = "skipped: no GeoNames"
		if args, err = p.geoArgs(final, nil, guesses...); err == nil {
			stdout, err = p.runBuilder(ctx, args)
		}
	}
	if err != nil {
		return BuildMMDBOutput{}, err
	}
	for _, line := range strings.Split(strings.TrimSpace(stdout), "\n") {
		p.log("mmdb: %s", line)
	}
	out := BuildMMDBOutput{Path: final, Prefixes: map[string]int{}, Skipped: map[string]int{}, SizeBytes: outputs.FileSize(final), Coordinates: coordinates, ASNMain: asnMain, HolderCity: holderCity, OrgCity: orgCity, RTTCountry: rttStatus, RTTCity: rttStatus, PingCountry: pingStatus, PingCity: pingStatus, GeoNamesAll: allStatus, Fallback: "on"}
	if m := coordinatesSummary.FindStringSubmatch(stdout); m != nil {
		out.CoordinatesPlaced, _ = strconv.Atoi(m[1])
		out.CoordinatesUnplaced, _ = strconv.Atoi(m[2])
	}
	if m := cityFallbackSummary.FindStringSubmatch(stdout); m != nil {
		out.GeoNamesAllPlaced, _ = strconv.Atoi(m[1])
	}
	if m := rttCountrySummary.FindStringSubmatch(stdout); m != nil {
		out.RTTCountryChanged, _ = strconv.Atoi(m[1])
	}
	if m := pingCountrySummary.FindStringSubmatch(stdout); m != nil {
		out.PingCountryChanged, _ = strconv.Atoi(m[1])
	}
	if pingCountrySkipped.MatchString(stdout) {
		out.PingCountry = "skipped: sites not placed"
	}
	if m := anycastSummary.FindStringSubmatch(stdout); m != nil {
		out.AnycastNetworks, _ = strconv.Atoi(m[1])
	}
	if m := pingCitySummary.FindStringSubmatch(stdout); m != nil {
		out.PingCityNetworks, _ = strconv.Atoi(m[1])
	}
	if pingCitySkipped.MatchString(stdout) {
		out.PingCity = "skipped: sites not placed"
	}
	if m := rttCitySummary.FindStringSubmatch(stdout); m != nil {
		b, _ := strconv.Atoi(m[1])
		c, _ := strconv.Atoi(m[2])
		out.RTTCityChanged = b + c
	}
	if m := orgCitySummary.FindStringSubmatch(stdout); m != nil {
		out.OrgCityAddresses, _ = strconv.Atoi(m[1])
	}
	if m := kosovoSummary.FindStringSubmatch(stdout); m != nil {
		out.KosovoRows, _ = strconv.Atoi(m[1])
	}
	for _, m := range pocketsSummary.FindAllStringSubmatch(stdout, -1) {
		n, _ := strconv.Atoi(m[1])
		out.PocketRows += n
	}
	for _, m := range keepNarrowSummary.FindAllStringSubmatch(stdout, -1) {
		n, _ := strconv.Atoi(m[1])
		out.KeepNarrowRows += n
	}
	if m := rttCityMoveSummary.FindStringSubmatch(stdout); m != nil {
		out.RTTCityMoved, _ = strconv.Atoi(m[1])
	}
	if m := rttCityFeedSummary.FindStringSubmatch(stdout); m != nil {
		out.RTTCityFeedReplaced, _ = strconv.Atoi(m[1])
	}
	for _, m := range layerSummary.FindAllStringSubmatch(stdout, -1) {
		out.Prefixes[m[1]], _ = strconv.Atoi(m[2])
		if n, _ := strconv.Atoi(m[3]); n > 0 {
			out.Skipped[m[1]] = n
		}
	}
	if len(out.Skipped) == 0 {
		out.Skipped = nil
	}
	outputs.Prune(filepath.Join(p.DataDir, "out", "geo"), keepOutputDirs)
	return out, nil
}

// PublishOutput lists where the published MMDB (the GeoLite2-City layout file
// made by "mmdbbuilder convert", not the internal flat build output) went.
type PublishOutput struct {
	Skipped         bool    `json:"skipped,omitempty"`
	R2              string  `json:"r2,omitempty"`
	ReleaseURL      string  `json:"release_url,omitempty"`
	Bytes           int64   `json:"bytes"`
	DurationSeconds float64 `json:"duration_seconds"`
	// A file that is byte-identical to the one already in place is not sent again:
	// R2 compares the object's sha256 metadata, the release the asset's digest.
	R2Unchanged      bool `json:"r2_unchanged,omitempty"`
	ReleaseUnchanged bool `json:"release_unchanged,omitempty"`
	// GeoNames is "on" (geoname_id and time zone of placed cities) or "skipped: no GeoNames copy".
	GeoNames string `json:"geonames,omitempty"`
	// GeoNamesAll is "on" when the convert also got the full list (-geonames-all, set only when its
	// copy is there), or "skipped: convert failed with the full list"; empty without the copy.
	GeoNamesAll string `json:"geonames_all,omitempty"`
	// ASNRun says whether the publish task started a build-asn-data scores-only run
	// ("started" or "failed"); empty when it did not try. Set by the Hatchet task, never by Publish.
	ASNRun string `json:"asn_run,omitempty"`
}

// errConvert is the fixed error of a failed conversion; the builder's own
// (scrubbed) last stderr lines follow it, as runBuilder gives them.
var errConvert = errors.New("convert to the published layout failed")

// convertPublished runs "mmdbbuilder convert" for the flat MMDB at mmdbPath and
// returns the published file's path (next to it). It only uses an existing
// GeoNames copy, never downloads one. When the convert with the GeoNames copy fails
// (the copy may be unreadable beyond its first line), it runs once more without it;
// only a failure of that run is an error.
func (p *Pipeline) convertPublished(ctx context.Context, date time.Time, mmdbPath string, out *PublishOutput) (string, error) {
	path := filepath.Join(filepath.Dir(mmdbPath), fmt.Sprintf(publishedFmt, date.Format(dateTagLayout)))
	args := []string{"convert", "-db", mmdbPath, "-out", path}
	out.GeoNames = "skipped: no GeoNames copy"
	var stdout string
	var err error
	if txt := filepath.Join(p.evalDir(), geonamesEntry); looksLikeGeoNames(txt) {
		out.GeoNames = "on"
		withNames := append(slices.Clone(args), "-geonames", txt)
		// The full list, when the build's copy is there: the cities the build placed from it get
		// their id and time zone too. A failure only drops the list.
		if zip := filepath.Join(p.evalDir(), geonamesAllFile); looksLikeGeoNamesAll(zip) {
			out.GeoNamesAll = "on"
			stdout, err = p.runBuilder(ctx, append(slices.Clone(withNames), geonamesAllFlag, zip))
			if err != nil && ctx.Err() == nil {
				p.log("publish: convert with the full GeoNames list failed, converting without it: %v", err)
				out.GeoNamesAll = "skipped: convert failed with the full list"
				stdout, err = p.runBuilder(ctx, withNames)
			}
		} else {
			stdout, err = p.runBuilder(ctx, withNames)
		}
		if err != nil && ctx.Err() == nil {
			p.log("publish: convert with GeoNames failed, converting without it: %v", err)
			out.GeoNames = "skipped: convert failed with GeoNames"
			stdout, err = p.runBuilder(ctx, args)
		}
	} else {
		stdout, err = p.runBuilder(ctx, args)
	}
	if err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return "", cerr
		}
		return "", fmt.Errorf("%w: %w", errConvert, err)
	}
	p.log("publish: %s", strings.TrimSpace(stdout))
	return path, nil
}

// r2Putter is what publishFiles needs from R2 (tests fake it).
type r2Putter interface {
	Put(ctx context.Context, key, path string, opts publish.PutOptions) (string, publish.PutStatus, error)
}

// releaseReplacer is what publishFiles needs from the GitHub release (tests fake it).
type releaseReplacer interface {
	Replace(ctx context.Context, path, assetName, body string) (link string, replaced bool, err error)
}

// publishFiles converts the flat MMDB, then puts the converted file in R2 under
// <date folder>/ and replaces it on the release. A failed step stops the later ones.
func (p *Pipeline) publishFiles(ctx context.Context, r2 r2Putter, release releaseReplacer, date time.Time, mmdbPath string, out *PublishOutput) error {
	pubPath, err := p.convertPublished(ctx, date, mmdbPath, out)
	if err != nil {
		return err
	}
	var r2Status publish.PutStatus
	if out.R2, r2Status, err = r2.Put(ctx, date.Format(dateFolderShape)+"/"+filepath.Base(pubPath), pubPath, publish.PutOptions{}); err != nil {
		return err
	}
	out.R2Unchanged = r2Status == publish.PutUnchanged
	p.log("publish: %s (%s)", out.R2, r2Status)
	out.Bytes = outputs.FileSize(pubPath)
	var replaced bool
	if out.ReleaseURL, replaced, err = release.Replace(ctx, pubPath, releaseAsset, ""); err != nil {
		return err
	}
	out.ReleaseUnchanged = !replaced
	releaseStatus := "uploaded"
	if !replaced {
		releaseStatus = "unchanged"
	}
	p.log("publish: %s (%s)", out.ReleaseURL, releaseStatus)
	return nil
}

// evalFailure tells why ev cannot be trusted: Evaluate recorded an error, or
// no scores row was stored. It is empty for a usable result.
func evalFailure(ev EvalOutput) string {
	switch {
	case ev.Error != "":
		return ev.Error
	case ev.ID == 0:
		return "no scores were stored"
	}
	return ""
}

// Publish first checks the publish gate against the latest published scores
// (ErrGate; force skips it), then converts the flat build output at mmdbPath into
// the published GeoLite2-City layout file (a failed conversion fails Publish before
// anything is uploaded), uploads that file to R2 under <YYYY-MM-DD>/,
// replaces it on the rolling GitHub release (leaving the release text, which
// build-asn-data writes), each only when the file there is not already
// byte-identical (the identical file is the published file), marks ev's row in public.geo_eval as published, and
// pings HCPing if set and no R2 layer is missing or stale. A failed evaluation
// (ev.Error, or no stored row) is refused with ErrGate before anything else
// unless force is set; the row is then not marked, as there is none.
func (p *Pipeline) Publish(ctx context.Context, src Source, mmdbPath string, ev EvalOutput, force bool) (PublishOutput, error) {
	started := time.Now()
	out := PublishOutput{}
	if failure := evalFailure(ev); failure != "" {
		if !force {
			return out, fmt.Errorf("%w: evaluation failed: %s; check it, then run with force_publish", ErrGate, failure)
		}
		p.log("publish: evaluation failed (%s), publishing anyway (force_publish)", failure)
	}
	r2, err := publish.NewR2(p.R2)
	if err != nil {
		return out, err
	}
	release, err := publish.NewRelease(p.GitHubToken, p.GitHubRepo)
	if err != nil {
		return out, err
	}
	date, err := time.Parse(dateTagLayout, src.DateTag)
	if err != nil {
		return out, err
	}
	if force {
		p.log("publish: gate skipped (force_publish)")
	} else if err := p.CheckGate(ctx, ev); err != nil {
		return out, withSkippedLayers(err, src.SkippedLayers)
	}
	if err := p.publishFiles(ctx, r2, release, date, mmdbPath, &out); err != nil {
		return out, err
	}
	if ev.ID == 0 {
		p.log("publish: no scores row to mark as published")
	} else if err := p.markPublished(ctx, ev.ID); err != nil {
		return out, err
	}
	if len(src.StaleLayers) > 0 {
		// No ping: the missing one raises the alert that sync-geofeeds needs.
		p.log("publish: no health check ping, missing or old in R2: %s", strings.Join(src.StaleLayers, ", "))
	} else if err := publish.Ping(ctx, p.HCPing); err != nil {
		p.log("publish: %v", err) // the uploads succeeded; a missed ping only delays the alert
	}
	out.DurationSeconds = time.Since(started).Round(time.Second).Seconds()
	return out, nil
}
