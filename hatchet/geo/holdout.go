package geo

import (
	"compress/gzip"
	"context"
	"encoding/binary"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// The holdout test: a frozen tenth of the geofeeds is left out of a second
// build. The feeds are the best data we have, so how well that build, which
// only has the lower layers and the other feeds, guesses the held-out rows
// measures how good those layers are where nobody told us the answer.
//
// The sample must not move when the feed list changes, or the score swings
// without a real change and trips the publish gate. public.geofeed_urls only
// gets upserts and its ids never change, so the feeds with id % 10 = 0 that
// were first seen before the freeze date are the same every run (dead feeds
// just drop out). Feeds found later are never held out. Moving the date on
// purpose picks a new sample and moves the score once.
const (
	holdoutBuckets  = 10
	holdoutBucket   = 0
	holdoutFrozenAt = "2026-11-11 00:00:00+00"
)

// loadHeldOut returns the held-out feeds from public.geofeed_urls (read only;
// sync-geofeeds owns the table) as feed URL -> the id of its row.
func (p *Pipeline) loadHeldOut(ctx context.Context) (map[string]int64, error) {
	if p.heldOutURLs != nil {
		return p.heldOutURLs(ctx)
	}
	conn, err := connect(ctx, p.PGSQL)
	if err != nil {
		return nil, err
	}
	defer conn.Close(ctx)
	rows, err := conn.Query(ctx, `SELECT id, url FROM public.geofeed_urls WHERE id % $1 = $2 AND first_seen_at < $3::timestamptz`,
		holdoutBuckets, holdoutBucket, holdoutFrozenAt)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	urls := map[string]int64{}
	for rows.Next() {
		var id int64
		var url string
		if err := rows.Scan(&id, &url); err != nil {
			return nil, err
		}
		urls[url] = id
	}
	return urls, rows.Err()
}

// holdoutStats counts what splitFeeds did.
type holdoutStats struct {
	Feeds, HeldFeeds int
	KeptRows         int
	HeldRows         int // rows of the held-out feeds
	TruthRows        int // held-out IPv4 rows no kept row overlaps
}

// block is a range of IPv4 addresses.
type block struct{ lo, hi uint32 }

// parseV4 reads an IPv4 prefix or single address; ok is false for anything else.
func parseV4(text string) (netip.Prefix, bool) {
	text = strings.TrimSpace(text)
	p, err := netip.ParsePrefix(text)
	if err != nil {
		addr, aerr := netip.ParseAddr(text)
		if aerr != nil {
			return netip.Prefix{}, false
		}
		p = netip.PrefixFrom(addr, addr.BitLen())
	}
	if !p.Addr().Is4() {
		return netip.Prefix{}, false
	}
	return p.Masked(), true
}

func prefixBlock(p netip.Prefix) block {
	a := p.Addr().As4()
	lo := binary.BigEndian.Uint32(a[:])
	return block{lo, uint32(uint64(lo) + 1<<(32-p.Bits()) - 1)}
}

// splitFeeds reads the geofeeds layer (prefix,country,region,city,source; the
// source is the feed URL) and writes
//
//   - keptPath: the same file without the rows of the feeds in heldOut (feed
//     URL -> the id of the feed's row in public.geofeed_urls)
//   - truthPath: prefix,country,city,feed (the feed's id) of the held-out IPv4 rows that no kept
//     row overlaps. Where a kept row covers or lies inside a held-out prefix,
//     the holdout build still knows its answer, and the score would measure
//     the overlap of two feeds, not our lower layers.
//
// Both are written through temporary files.
func splitFeeds(feedsPath, keptPath, truthPath string, heldOut map[string]int64) (holdoutStats, error) {
	var stats holdoutStats
	in, err := os.Open(feedsPath)
	if err != nil {
		return stats, err
	}
	defer in.Close()
	gz, err := gzip.NewReader(in)
	if err != nil {
		return stats, err
	}
	defer gz.Close()
	r := csv.NewReader(gz)
	r.FieldsPerRecord = -1
	header, err := r.Read()
	if err != nil {
		return stats, fmt.Errorf("read header: %w", err)
	}
	col := func(name string) (int, error) {
		if i := slices.Index(header, name); i >= 0 {
			return i, nil
		}
		return 0, fmt.Errorf("header %q lacks %s", strings.Join(header, ","), name)
	}
	prefixCol, err1 := col("prefix")
	countryCol, err2 := col("country")
	cityCol, err3 := col("city")
	urlCol, err4 := col("source")
	if err := errors.Join(err1, err2, err3, err4); err != nil {
		return stats, err
	}

	keptTmp := keptPath + ".tmp"
	kept, err := os.Create(keptTmp)
	if err != nil {
		return stats, err
	}
	defer os.Remove(keptTmp)
	defer kept.Close()
	keptGz := gzip.NewWriter(kept)
	keptCSV := csv.NewWriter(keptGz)
	keptCSV.Write(header)

	type heldRow struct {
		block
		prefix, country, city string
		feed                  int64
	}
	var keptBlocks []block
	var held []heldRow
	feeds := map[string]bool{} // feed URL -> held out
	for {
		rec, err := r.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			var parseErr *csv.ParseError
			if errors.As(err, &parseErr) {
				continue // the build skips such a row as well
			}
			return stats, err
		}
		field := func(i int) string {
			if i < len(rec) {
				return rec[i]
			}
			return ""
		}
		feedURL := field(urlCol)
		feedID, isHeld := heldOut[feedURL]
		feeds[feedURL] = isHeld
		p, isV4 := parseV4(field(prefixCol))
		if !isHeld {
			keptCSV.Write(rec)
			stats.KeptRows++
			if isV4 {
				keptBlocks = append(keptBlocks, prefixBlock(p))
			}
			continue
		}
		stats.HeldRows++
		if country := strings.ToUpper(strings.TrimSpace(field(countryCol))); isV4 && len(country) == 2 {
			held = append(held, heldRow{prefixBlock(p), p.String(), country, strings.TrimSpace(field(cityCol)), feedID})
		}
	}
	stats.Feeds = len(feeds)
	for _, isHeld := range feeds {
		if isHeld {
			stats.HeldFeeds++
		}
	}
	keptCSV.Flush()
	if err := errors.Join(keptCSV.Error(), keptGz.Close(), kept.Close()); err != nil {
		return stats, err
	}

	// The kept rows as sorted, merged blocks, to test overlaps by binary search.
	slices.SortFunc(keptBlocks, func(a, b block) int { return cmpU32(a.lo, b.lo) })
	merged := keptBlocks[:0]
	for _, b := range keptBlocks {
		if n := len(merged); n > 0 && uint64(b.lo) <= uint64(merged[n-1].hi)+1 {
			merged[n-1].hi = max(merged[n-1].hi, b.hi)
			continue
		}
		merged = append(merged, b)
	}
	overlaps := func(b block) bool {
		// The first merged block that ends at or after b starts; it overlaps if it starts by b's end.
		i, _ := slices.BinarySearchFunc(merged, b.lo, func(m block, lo uint32) int { return cmpU32(m.hi, lo) })
		return i < len(merged) && merged[i].lo <= b.hi
	}

	truthTmp := truthPath + ".tmp"
	truth, err := os.Create(truthTmp)
	if err != nil {
		return stats, err
	}
	defer os.Remove(truthTmp)
	defer truth.Close()
	truthCSV := csv.NewWriter(truth)
	truthCSV.Write([]string{"prefix", "country", "city", "feed"})
	for _, row := range held {
		if overlaps(row.block) {
			continue
		}
		truthCSV.Write([]string{row.prefix, row.country, row.city, strconv.FormatInt(row.feed, 10)})
		stats.TruthRows++
	}
	truthCSV.Flush()
	if err := errors.Join(truthCSV.Error(), truth.Close()); err != nil {
		return stats, err
	}
	return stats, errors.Join(os.Rename(keptTmp, keptPath), os.Rename(truthTmp, truthPath))
}

func cmpU32(a, b uint32) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// prepareHoldout splits the geofeed rows and builds holdout.mmdb from the
// kept feeds with the same arguments as the real build. It returns the paths
// of the MMDB and the truth CSV, or empty paths and a status when there is
// nothing to score.
func (p *Pipeline) prepareHoldout(ctx context.Context, dir string) (mmdbPath, truthPath, status string, err error) {
	heldOut, err := p.loadHeldOut(ctx)
	if err != nil {
		return "", "", "", fmt.Errorf("holdout feeds: %w", err)
	}
	if len(heldOut) == 0 {
		return "", "", "skipped: no held-out feeds in public.geofeed_urls", nil
	}
	// The layer's file name matters: layerRules is keyed by it.
	keptDir := filepath.Join(dir, "holdout")
	if err := os.MkdirAll(keptDir, 0o750); err != nil {
		return "", "", "", err
	}
	kept := filepath.Join(keptDir, FeedsLayer)
	truthPath = filepath.Join(dir, "holdout-truth.csv")
	stats, err := splitFeeds(filepath.Join(p.layersDir(), FeedsLayer), kept, truthPath, heldOut)
	if err != nil {
		return "", "", "", fmt.Errorf("holdout split: %w", err)
	}
	summary := fmt.Sprintf("%d of %d feeds held out, %d of %d rows, %d scored", stats.HeldFeeds, stats.Feeds, stats.HeldRows, stats.HeldRows+stats.KeptRows, stats.TruthRows)
	if stats.KeptRows == 0 || stats.TruthRows == 0 {
		return "", "", "skipped: " + summary, nil
	}
	replace := map[string]string{FeedsLayer: kept}
	// The ASN layer is built from the geofeeds: recompute it from the kept feeds, or the
	// held-out feeds would reach the holdout build through it.
	if _, err := os.Stat(filepath.Join(p.layersDir(), ASNFeedLayer)); err == nil {
		note, err := p.holdoutASNFeed(kept, filepath.Join(keptDir, ASNFeedLayer), replace)
		if err != nil {
			return "", "", "", err
		}
		summary += note
	}
	// The BGP community layer learns from the geofeeds too.
	if _, err := os.Stat(filepath.Join(p.layersDir(), BGPLayer)); err == nil {
		note, err := p.holdoutBGP(kept, filepath.Join(keptDir, BGPLayer), replace)
		if err != nil {
			return "", "", "", err
		}
		summary += note
	}
	// The cloud region layer learns from the geofeeds too.
	if _, err := os.Stat(filepath.Join(p.layersDir(), CloudRegionsLayer)); err == nil {
		note, err := p.holdoutCloudRegions(kept, filepath.Join(keptDir, CloudRegionsLayer), replace)
		if err != nil {
			return "", "", "", err
		}
		summary += note
	}
	// The GitHub geofeed layer is left out: a copy of a held-out feed in another repository that
	// differs by a row or by row order passes both duplicate rules of export-rows and would bring
	// the held-out cities back.
	if _, err := os.Stat(filepath.Join(p.layersDir(), GitHubFeedsLayer)); err == nil {
		replace[GitHubFeedsLayer] = ""
		summary += "; " + GitHubFeedsLayer + " left out: a copy of a held-out feed could be in it"
	}
	// The location fixes layer is left out: a browser city replaces a geofeed city of the same
	// country, so it would change the answer for the held-out feeds the score is measured on.
	if _, err := os.Stat(filepath.Join(p.layersDir(), LocationFixesLayer)); err == nil {
		replace[LocationFixesLayer] = ""
		summary += "; " + LocationFixesLayer + " left out: a browser city would replace the held-out geofeed city"
	}
	mmdbPath = filepath.Join(dir, "holdout.mmdb")
	// The ASN main city fill is recomputed by the builder from this build's own merged
	// result, so the held-out feeds never reach it.
	asnMainArgs, asnMain := p.asnMainArgs()
	// The holder blocks file is passed as it is: it is not learned from the geofeed rows.
	holderArgs, _ := p.holderArgs(asnMain == "on")
	// No -org-cities: this build has no GeoNames, so the builder would skip every organization city.
	// No RTT country or city check: they need -geonames, which this build does not pass.
	// The fallback guesses are recomputed the same way (the country guess even without the
	// ASN prefixes).
	args, err := p.geoArgs(mmdbPath, replace, slices.Concat(asnMainArgs, holderArgs, []string{fallbackFlag})...)
	if err != nil {
		return "", "", "", err
	}
	if _, err := p.runBuilder(ctx, args); err != nil {
		return "", "", "", fmt.Errorf("holdout build: %w", err)
	}
	return mmdbPath, truthPath, summary, nil
}

// holdoutASNFeed recomputes the ASN geofeed layer from the kept feeds file and the
// announced prefixes Download saved, into out, and sets replace[ASNFeedLayer] to it.
// When the saved prefixes are missing or the result has no rows, the layer is left
// out of the holdout build (replace[...] = "") and the returned note says so.
func (p *Pipeline) holdoutASNFeed(kept, out string, replace map[string]string) (note string, err error) {
	replace[ASNFeedLayer] = ""
	announced, err := readAnnouncedFile(filepath.Join(p.dir(), asnPrefixesFile))
	if os.IsNotExist(err) {
		return "; " + ASNFeedLayer + " left out: no saved ASN prefixes", nil
	}
	if err != nil {
		return "", fmt.Errorf("holdout ASN prefixes: %w", err)
	}
	rows, err := writeLayer(out, func(w *csv.Writer) error {
		_, _, _, err := asnFeedRows(kept, announced, w)
		return err
	})
	if err != nil {
		return "", fmt.Errorf("holdout ASN geofeed rows: %w", err)
	}
	if rows == 0 {
		os.Remove(out)
		return "; " + ASNFeedLayer + " left out: no rows from the kept feeds", nil
	}
	replace[ASNFeedLayer] = out
	return "", nil
}
