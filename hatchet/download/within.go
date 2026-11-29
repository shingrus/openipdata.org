package download

import (
	"context"
	"errors"
	"net/http"
	"os"
	"time"
)

// LocalError is a failure to write our own file, as opposed to a failed fetch.
type LocalError struct{ Err error }

func (e *LocalError) Error() string { return e.Err.Error() }
func (e *LocalError) Unwrap() error { return e.Err }

// ErrFetchFailed is returned by Within when the fetch failed and no saved copy stands in. It
// carries no URL, so callers whose URL holds a secret can show it.
var ErrFetchFailed = errors.New("fetch failed")

// Within downloads like File, but asks the server at most every askEvery: a copy whose
// <path>.checked stamp is younger is used as it is (status "recent"). A successful fetch touches
// the stamp with now. When the server fails, a copy confirmed less than savedMax ago stands in
// (status "saved copy", logged with id). Any other failure is ErrFetchFailed; a failure to write
// the stamp, or on our own disk while saving the file, is a *LocalError (no saved copy then).
func Within(ctx context.Context, client *http.Client, rawURL, path string, now time.Time, askEvery, savedMax time.Duration, logf func(string, ...any), id string) (string, error) {
	checked := path + ".checked"
	if _, err := os.Stat(path); err == nil {
		if info, err := os.Stat(checked); err == nil && now.Sub(info.ModTime()) < askEvery {
			return "recent", nil
		}
	}
	status, err := File(ctx, client, rawURL, path)
	if err == nil {
		if err := os.WriteFile(checked, nil, 0o640); err != nil {
			return "", &LocalError{err}
		}
		if err := os.Chtimes(checked, now, now); err != nil {
			return "", &LocalError{err}
		}
		return status, nil
	}
	if ctx.Err() != nil {
		return "", err
	}
	var le *LocalError
	if errors.As(err, &le) {
		return "", err // our own disk: the task fails, no saved copy stands in
	}
	if _, statErr := os.Stat(path); statErr == nil {
		if info, statErr := os.Stat(checked); statErr == nil && now.Sub(info.ModTime()) < savedMax {
			logf("sync: %s: fetch failed, the saved copy stands in", id)
			return "saved copy", nil
		}
	}
	return "", ErrFetchFailed
}

// CheckedAt is the time of the last good fetch of path (the mtime of its .checked stamp).
func CheckedAt(path string) (time.Time, bool) {
	info, err := os.Stat(path + ".checked")
	if err != nil {
		return time.Time{}, false
	}
	return info.ModTime(), true
}

// RemoveCopy deletes a saved file with its ETag and stamp (a file that turned out not to be
// the list, so the next run fetches again).
func RemoveCopy(path string) {
	os.Remove(path)
	os.Remove(path + ".etag")
	os.Remove(path + ".checked")
}
