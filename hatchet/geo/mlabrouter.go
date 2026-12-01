package geo

import (
	"context"
	"path/filepath"
	"time"

	"openipdata.org/hatchet/mlab"
)

// The M-Lab same-router layer (36-same-router). import-mlab (task locate) makes it from the same
// traces as 36-mlab and uploads it to the fixed R2 key mlab.RouterLayerKey: when all the strongly
// located client /24s behind a router share one city, the weakly located client /24s behind that
// router get that city (see hatchet/mlab/router.go). build-geo-data puts the file in as it is, with
// -same-country (it adds cities, never changes a country). It sorts between 36-mlab and
// 37-whois-arin, so every later layer replaces it.
//
// The age limit is mlabMaxAge, as for 36-mlab. A missing or older object, or any fetch error, skips
// the layer with a warning and never skips the health check ping.
//
// The holdout build passes the layer as it is, like 36-mlab. It has no row for a /24 that a geofeed
// places (such a /24 is strong), but its evidence does read geofeed cities from the published
// MMDB, so a held-out feed can reach the holdout score through it a little; the holdout is a
// trend, not an absolute score.
const (
	// MLabRouterLayer is the layer file in DataDir/geo/layers.
	MLabRouterLayer = mlab.RouterLayerFile
)

// downloadMLabRouter puts the 36-same-router layer into the layers directory as it is
// (fetchOptionalLayer does the ETag and age rules, in downloads).
func (p *Pipeline) downloadMLabRouter(ctx context.Context, fetch r2Fetch, downloads, layers string, now time.Time, src *Source) error {
	saved := filepath.Join(downloads, MLabRouterLayer)
	if ok, err := p.fetchOptionalLayer(ctx, fetch, saved, mlab.RouterLayerKey, MLabRouterLayer, "import-mlab", mlabMaxAge, now, src); err != nil || !ok {
		return err
	}
	if err := copyFile(saved, filepath.Join(layers, MLabRouterLayer)); err != nil {
		return err
	}
	p.log("download: %s uploaded %s", MLabRouterLayer, src.R2Uploaded[MLabRouterLayer])
	return nil
}
