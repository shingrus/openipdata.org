package risk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"openipdata.org/hatchet/download"
)

// APNIC Labs user estimates per ASN (https://stats.labs.apnic.net/aspop), the source of the users
// rule (networks.go). Terms: "(C) APNIC Pty/Ltd. Re-use with attribution permitted". The JSON
// answer is {"copyright": ..., "Date": ..., "Window": ..., "Data": [{"rank": 1, "AS": 55836,
// "Users": 294743538, ...}, ...]}: one row per network and country, about 46,000 rows of 39,500
// networks, 8 MB. Every downloaded file is
// untrusted: size cap, strict row checks, bad rows counted and never echoed.
const (
	usersURL      = "https://stats.labs.apnic.net/cgi-bin/aspop?f=j"
	maxUsersFile  = 64 << 20
	minUsersRows  = 20000               // fewer good rows: not the file
	usersAskEvery = 24 * time.Hour      // the source is daily
	usersSavedMax = 30 * 24 * time.Hour // a saved copy this young stands in for a failed or bad fetch
	maxUsersValue = 100000000000        // a row with more users than this is bad
)

// errNotUsersFile is returned for a file that is not the APNIC Labs list.
var errNotUsersFile = errors.New("not the APNIC Labs user estimates file")

// userCount is the user estimate of one ASN: Total is the sum of its rows (one per country),
// Top the users of its largest single row (its main country).
type userCount struct{ Total, Top int64 }

// usersSet is the user estimate of each ASN. Skipped is true when no usable file is at hand:
// then the users rule is not used.
type usersSet struct {
	Users   map[int64]userCount
	Skipped bool
}

// key is the part of the networks cache key that holds the users data: the skipped state, or the
// number of ASNs and the sums of their totals and of their top rows.
func (s usersSet) key() string {
	if s.Skipped {
		return "skipped"
	}
	var total, top int64
	for _, u := range s.Users {
		total += u.Total
		top += u.Top
	}
	return fmt.Sprintf("%d:%d:%d", len(s.Users), total, top)
}

// parseUsers reads the answer as a stream and keeps the users of each valid row: AS 1 to
// 4294967295 and Users 0 to maxUsersValue (an integer). The file has one row per network and
// country, so the rows of an ASN are summed (Total, capped at maxUsersValue) and the largest
// single row is kept (Top). A row that does not fit is bad. Fewer than minUsersRows networks, a
// text that is not a JSON object with a "Data" list, or a broken JSON is errNotUsersFile.
func parseUsers(r io.Reader) (users map[int64]userCount, bad int, err error) {
	dec := json.NewDecoder(r)
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, 0, errNotUsersFile
	}
	users = map[int64]userCount{}
	seenData := false
	for dec.More() {
		t, err := dec.Token()
		key, isKey := t.(string)
		if err != nil || !isKey {
			return nil, 0, errNotUsersFile
		}
		if key != "Data" {
			var skip json.RawMessage
			if dec.Decode(&skip) != nil {
				return nil, 0, errNotUsersFile
			}
			continue
		}
		if seenData {
			return nil, 0, errNotUsersFile
		}
		seenData = true
		if t, err := dec.Token(); err != nil || t != json.Delim('[') {
			return nil, 0, errNotUsersFile
		}
		for dec.More() {
			var row struct {
				AS    json.RawMessage `json:"AS"`
				Users json.RawMessage `json:"Users"`
			}
			if err := dec.Decode(&row); err != nil {
				var typeErr *json.UnmarshalTypeError
				if errors.As(err, &typeErr) {
					bad++ // a row that is not an object; the stream is still in step
					continue
				}
				return nil, 0, errNotUsersFile
			}
			as, ok1 := wholeNumber(row.AS)
			n, ok2 := wholeNumber(row.Users)
			if !ok1 || !ok2 || as < 1 || as > 4294967295 || n < 0 || n > maxUsersValue {
				bad++
				continue
			}
			// the file has one row per network and country: the users of a network are the sum
			u := users[as]
			u.Total = min(u.Total+n, maxUsersValue)
			u.Top = max(u.Top, n)
			users[as] = u
		}
		if t, err := dec.Token(); err != nil || t != json.Delim(']') {
			return nil, 0, errNotUsersFile
		}
	}
	if !seenData || len(users) < minUsersRows {
		return nil, bad, errNotUsersFile
	}
	return users, bad, nil
}

// wholeNumber reads a JSON number that is a whole number (also 12.0 or 1.2e3); a string, null or a
// fraction is not.
func wholeNumber(raw json.RawMessage) (int64, bool) {
	s := string(raw)
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return n, true
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f != math.Trunc(f) || math.Abs(f) > 1e15 {
		return 0, false
	}
	return int64(f), true
}

func (p *Pipeline) usersPath() string {
	return filepath.Join(p.dir(), "downloads", "apnic-users.json")
}

// usersResult is what the users source gave. Status is downloaded, cached, recent (the copy was
// confirmed within a day), saved copy or skipped.
type usersResult struct {
	Set    usersSet
	Bad    int
	Status string
}

// readUsers fetches (at most once a day) and parses the APNIC Labs file. Any problem only skips
// the rule (Status skipped, a log line); only cancellation and local file errors are returned.
// When the fetch fails or the new file is not the list, the last good copy stands in while it
// was confirmed less than usersSavedMax ago.
func (p *Pipeline) readUsers(ctx context.Context) (usersResult, error) {
	skipped := usersResult{Set: usersSet{Skipped: true}, Status: "skipped"}
	if p.UsersURL == "-" {
		return skipped, nil
	}
	path := p.usersPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return skipped, err
	}
	client := p.Client
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Minute}
	}
	url := p.UsersURL
	if url == "" {
		url = usersURL
	}
	status, err := download.Within(ctx, download.Capped(client, maxUsersFile), url, path, p.now(), usersAskEvery, usersSavedMax, p.log, "apnic users")
	if err != nil {
		if ctx.Err() != nil {
			return skipped, ctx.Err()
		}
		var le *download.LocalError
		if errors.As(err, &le) {
			return skipped, err // a local file error fails the task
		}
		p.log("collect: users: fetch failed and no recent saved copy")
	} else {
		users, bad, perr := parseUsersFile(path)
		switch {
		case perr == nil:
			if status == download.Downloaded || status == download.Cached {
				keepUsersCopy(path)
			}
			return usersResult{Set: usersSet{Users: users}, Bad: bad, Status: status}, nil
		case ctx.Err() != nil:
			return skipped, ctx.Err()
		case errors.Is(perr, errNotUsersFile):
			p.log("collect: users: the file is not the APNIC Labs list, removed")
			download.RemoveCopy(path)
		default:
			p.log("collect: users: read failed")
		}
	}
	return p.readGoodUsers(ctx, path)
}

// readGoodUsers is the last good copy of the file (a hard link made after each good download),
// used while it was confirmed less than usersSavedMax ago.
func (p *Pipeline) readGoodUsers(ctx context.Context, path string) (usersResult, error) {
	skipped := usersResult{Set: usersSet{Skipped: true}, Status: "skipped"}
	good := path + ".good"
	info, err := os.Stat(good + ".checked")
	if err != nil || p.now().Sub(info.ModTime()) >= usersSavedMax {
		return skipped, nil
	}
	users, bad, perr := parseUsersFile(good)
	if perr != nil {
		if ctx.Err() != nil {
			return skipped, ctx.Err()
		}
		if errors.Is(perr, errNotUsersFile) {
			removeUsersGood(good)
		}
		return skipped, nil
	}
	p.log("collect: users: the saved good copy stands in")
	return usersResult{Set: usersSet{Users: users}, Bad: bad, Status: "saved copy"}, nil
}

func parseUsersFile(path string) (map[int64]userCount, int, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	return parseUsers(f)
}

// keepUsersCopy keeps the file that was just parsed as the good copy: a hard link (a later
// download replaces path with a new file, so the link keeps the old one) with the time of the
// last good fetch. A failure only means no good copy.
func keepUsersCopy(path string) {
	good := path + ".good"
	removeUsersGood(good)
	t, ok := download.CheckedAt(path)
	if !ok || os.Link(path, good) != nil {
		return
	}
	stamp := good + ".checked"
	if os.WriteFile(stamp, nil, 0o640) != nil || os.Chtimes(stamp, t, t) != nil {
		removeUsersGood(good)
	}
}

func removeUsersGood(good string) {
	os.Remove(good)
	os.Remove(good + ".checked")
}
