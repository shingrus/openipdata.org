package geo

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"openipdata.org/hatchet/mlab"
	"openipdata.org/hatchet/publish"
)

func TestDownloadMLabRouter(t *testing.T) {
	now := time.Date(2026, 12, 1, 7, 0, 0, 0, time.UTC)
	root := t.TempDir()
	layers, downloads := filepath.Join(root, "layers"), filepath.Join(root, "downloads")
	reset := func() {
		os.RemoveAll(layers)
		os.MkdirAll(layers, 0o750)
		os.MkdirAll(downloads, 0o750)
	}
	body := "router layer bytes"
	good := func(uploaded time.Time) map[string]fakeObject {
		return map[string]fakeObject{mlab.RouterLayerKey: {body, "e1", uploaded, nil}}
	}
	var logs, fetched []string
	run := func(objects map[string]fakeObject) (Source, error) {
		logs, fetched = nil, nil
		p := &Pipeline{Progress: func(s string) { logs = append(logs, s) }}
		src := Source{Rows: map[string]int{}, R2Uploaded: map[string]string{}}
		return src, p.downloadMLabRouter(context.Background(), fakeFetch(objects, &fetched), downloads, layers, now, &src)
	}
	skipped := func(src Source, err error, what string) {
		t.Helper()
		// A skipped layer never skips the health check ping (no StaleLayers).
		if err != nil || !reflect.DeepEqual(src.SkippedLayers, []string{MLabRouterLayer}) || len(src.StaleLayers) != 0 {
			t.Errorf("%s: %+v %v", what, src, err)
		}
		if _, err := os.Stat(filepath.Join(layers, MLabRouterLayer)); err == nil {
			t.Errorf("%s: a file for a skipped layer", what)
		}
		if len(logs) == 0 || !strings.Contains(logs[len(logs)-1], "WARNING") || !strings.Contains(logs[len(logs)-1], MLabRouterLayer) {
			t.Errorf("%s: logs %q", what, logs)
		}
	}

	reset()
	src, err := run(good(now.Add(-time.Hour)))
	if err != nil || len(src.SkippedLayers) != 0 || len(src.StaleLayers) != 0 || len(fetched) != 1 {
		t.Fatalf("fresh: %+v %v %v", src, err, fetched)
	}
	if data, _ := os.ReadFile(filepath.Join(layers, MLabRouterLayer)); string(data) != body {
		t.Errorf("layer = %q", data)
	}
	if data, _ := os.ReadFile(filepath.Join(downloads, MLabRouterLayer+".etag")); string(data) != "e1" {
		t.Errorf("saved ETag = %q", data)
	}
	// Unchanged: the saved copy is used, not downloaded again.
	reset()
	src, err = run(good(now.Add(-time.Hour)))
	if err != nil || len(fetched) != 0 || !reflect.DeepEqual(src.R2Reused, []string{MLabRouterLayer}) {
		t.Errorf("unchanged: %+v %v %v", src, err, fetched)
	}
	if data, _ := os.ReadFile(filepath.Join(layers, MLabRouterLayer)); string(data) != body {
		t.Errorf("reused layer = %q", data)
	}
	// Exactly 45 days is used; older is skipped.
	reset()
	if src, err = run(good(now.Add(-mlabMaxAge))); err != nil || len(src.SkippedLayers) != 0 {
		t.Errorf("45 days: %+v %v", src, err)
	}
	reset()
	src, err = run(good(now.Add(-mlabMaxAge - time.Hour)))
	skipped(src, err, "old object")
	reset()
	src, err = run(map[string]fakeObject{mlab.RouterLayerKey: {err: fmt.Errorf("download: stat: %w", publish.ErrNotFound)}})
	skipped(src, err, "missing object")
	reset()
	src, err = run(map[string]fakeObject{mlab.RouterLayerKey: {err: errors.New("boom")}})
	skipped(src, err, "R2 error")
}

// The layer is optional, between 36-mlab and 37-whois-arin, and has -same-country.
func TestMLabRouterLayerRules(t *testing.T) {
	if MLabRouterLayer != "36-same-router.csv.gz" || layerRules[MLabRouterLayer] != "-same-country" {
		t.Errorf("rule %q", layerRules[MLabRouterLayer])
	}
	if !ValidSkip(MLabRouterLayer) || MLabRouterLayer <= MLabLayer || MLabRouterLayer >= ARINLayer {
		t.Errorf("layer order or skip list")
	}
	if err := ValidateSkipLayers([]string{MLabRouterLayer}); err != nil {
		t.Errorf("ValidateSkipLayers: %v", err)
	}
	p := &Pipeline{DataDir: t.TempDir()}
	touchLayers(t, p, RIRLayer, PDBLayer, MLabLayer, MLabRouterLayer, ARINLayer, FeedsLayer)
	got, err := p.geoArgs("o.mmdb", nil)
	if err != nil {
		t.Fatal(err)
	}
	if line := strings.Join(got, " "); !strings.Contains(line, "-same-country "+PDBLayer+","+MLabLayer+","+MLabRouterLayer+","+ARINLayer+" ") {
		t.Errorf("args: %s", line)
	}
	src := Source{}
	if err := p.SkipLayers(&src, []string{MLabRouterLayer}); err != nil || !src.skipped(MLabRouterLayer) {
		t.Errorf("skip: %v %+v", err, src)
	}
}
