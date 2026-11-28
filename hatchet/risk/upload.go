package risk

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sort"

	"openipdata.org/hatchet/publish"
)

// RiskKey is the fixed key of the risk MMDB in the private R2 bucket (read by the website's
// data puller, not published).
const RiskKey = "internal/risk/ip2risk.mmdb"

// UploadOutput is the upload task's result: counts only.
type UploadOutput struct {
	Key     string `json:"key,omitempty"`
	Upload  string `json:"upload"` // uploaded, unchanged or skipped
	Bytes   int64  `json:"bytes,omitempty"`
	Skipped string `json:"skipped,omitempty"`
}

// CheckUpload fails when the R2 setting is invalid (an empty one is fine: the upload is skipped).
func (p *Pipeline) CheckUpload() error {
	if p.R2 == "" {
		return nil
	}
	_, err := publish.NewR2(p.R2)
	return err
}

// newestMMDB is the ip2risk.mmdb of the newest dated output directory.
func (p *Pipeline) newestMMDB() (string, error) {
	dirs, err := filepath.Glob(filepath.Join(p.outRoot(), "*", "ip2risk.mmdb"))
	if err != nil || len(dirs) == 0 {
		return "", ErrNoMMDB
	}
	sort.Strings(dirs) // the directories are dates
	return dirs[len(dirs)-1], nil
}

// ErrNoMMDB is returned when build-mmdb has not written a file. Only another build fixes it.
var ErrNoMMDB = errors.New("no ip2risk.mmdb to upload (has build-mmdb run?)")

// UploadMMDB puts the newest risk MMDB at RiskKey with its sha256 in the object's metadata (an
// identical object is not sent again). No R2 setting: skipped. An invalid setting fails with
// publish.ErrInvalidR2.
func (p *Pipeline) UploadMMDB(ctx context.Context) (UploadOutput, error) {
	var out UploadOutput
	if p.R2 == "" {
		out.Upload, out.Skipped = "skipped", "no R2"
		p.log("upload: no R2 setting, skipped")
		return out, nil
	}
	put := p.Upload
	if put == nil {
		r2, err := publish.NewR2(p.R2)
		if err != nil {
			return out, err
		}
		put = r2.Put
	}
	path, err := p.newestMMDB()
	if err != nil {
		return out, err
	}
	fi, err := os.Stat(path)
	if err != nil {
		return out, err
	}
	_, status, err := put(ctx, RiskKey, path, publish.PutOptions{})
	if err != nil {
		return out, err
	}
	out.Key, out.Upload, out.Bytes = RiskKey, string(status), fi.Size()
	p.log("upload: %s (%d bytes)", status, out.Bytes)
	return out, nil
}
