package main

// GET /ss: a page for the owner with the state of this process and of the
// data it uses, and the lifetime number of calls of each MCP tool (stats.go;
// counts only, read from Redis when the page is drawn, a dash when unknown) and of unique DNS beacons.
// No visitor statistics exist or are collected; nothing from the request is
// used, no address, token or secret is shown.

import (
	_ "embed"
	"html/template"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

//go:embed static/bento.css
var bentoSrc string

var bentoCSS = cssText(bentoSrc)

// fileStatus describes one data file in use. Built is the build time of an
// MMDB (from its metadata) or the modification time of the SQLite file.
type fileStatus struct {
	Loaded   bool
	Built    time.Time
	LoadedAt time.Time
	Size     int64
}

// stat is a big number with its unit; None (a dash, or a state such as "not
// loaded") has the faint look and never the accent.
type stat struct {
	N, Unit string
	None    bool
}

func unknown() stat { return stat{N: dash, None: true} }

// pctStat is a score: the number and "%", or a dash.
func pctStat(v float64) stat {
	p, ok := fmtPct(v)
	if !ok {
		return unknown()
	}
	return stat{N: p, Unit: "%"}
}

// ageParts is how long ago t was as a count and the singular unit ("minute",
// "hour", "day"); the unit is empty under a minute, also for a time in the future.
func ageParts(t, now time.Time) (int64, string) {
	d := now.Sub(t)
	switch {
	case d < time.Minute:
		return 0, ""
	case d < time.Hour:
		return int64(d / time.Minute), "minute"
	case d < 24*time.Hour:
		return int64(d / time.Hour), "hour"
	}
	return int64(d / (24 * time.Hour)), "day"
}

func pluralUnit(n int64, unit string) string {
	if n != 1 {
		return unit + "s"
	}
	return unit
}

// ageText says how long ago t was: "just now" under a minute, then minutes,
// hours and days (singular for 1).
func ageText(t, now time.Time) string {
	n, u := ageParts(t, now)
	if u == "" {
		return "just now"
	}
	return strconv.FormatInt(n, 10) + " " + pluralUnit(n, u) + " ago"
}

// ageStat is the age as a big number and a small unit: 7 "min", 3 "hours",
// 12 "days" (singular for 1) and tail after the unit (" ago"). Under a minute
// there is no number: N is "just now" and the unit is empty.
func ageStat(t, now time.Time, tail string) stat {
	n, u := ageParts(t, now)
	switch u {
	case "":
		return stat{N: "just now"}
	case "minute":
		u = "min"
	default:
		u = pluralUnit(n, u)
	}
	return stat{N: strconv.FormatInt(n, 10), Unit: " " + u + tail}
}

// clockText is a time of day in UTC ("07:10"); when t is not on the UTC date of
// now the date comes first ("12 Dec 07:10"). A zero time is a dash.
func clockText(t, now time.Time) string {
	if t.IsZero() {
		return dash
	}
	t, now = t.UTC(), now.UTC()
	if t.Year() != now.Year() || t.YearDay() != now.YearDay() {
		return t.Format("2 Jan 15:04")
	}
	return t.Format("15:04")
}

func fmtMB(n int64) string {
	return strconv.FormatFloat(float64(n)/(1<<20), 'f', 1, 64) + " MB"
}

// fileTile is a data file: its name, its age as the big number, and (only for a
// file that is loaded) the build and load times of the day with the full text
// for a hover, and the size. A file that is not loaded is the big "not loaded".
type fileTile struct {
	Name, Built, BuiltFull, Loaded, LoadedFull, Size string
	Age                                              stat
	Open                                             bool
}

func newFileTile(name string, st fileStatus, now time.Time) fileTile {
	if !st.Loaded {
		return fileTile{Name: name, Age: stat{N: "not loaded", None: true}}
	}
	age := unknown()
	if !st.Built.IsZero() {
		age = ageStat(st.Built, now, " ago")
	}
	full := func(t time.Time) string { // the hover text of a time of day
		if t.IsZero() {
			return ""
		}
		return t.UTC().Format("2 Jan 2006 15:04 UTC")
	}
	return fileTile{
		Name: name, Open: true, Age: age,
		Built: clockText(st.Built, now), BuiltFull: full(st.Built),
		Loaded: clockText(st.LoadedAt, now), LoadedFull: full(st.LoadedAt),
		Size: fmtMB(st.Size),
	}
}

// toolRow is a line of the MCP tool calls tile: the count and a bar as a share
// of the largest count (0% for 0 or an unknown count).
type toolRow struct {
	Name, Count, Bar string
	None             bool
}

// toolRows lays out the counts in the order of names; counts is nil when they
// are unknown, then every row is a dash and the total too.
func toolRows(names []string, counts []int64) ([]toolRow, stat) {
	rows := make([]toolRow, len(names))
	if counts == nil {
		for i, n := range names {
			rows[i] = toolRow{Name: n, Count: dash, Bar: "0%", None: true}
		}
		return rows, unknown()
	}
	var max, sum int64
	for _, c := range counts {
		if c > max {
			max = c
		}
		sum += c
	}
	for i, n := range names {
		bar := "0%"
		if max > 0 && counts[i] > 0 {
			bar = strconv.FormatFloat(float64(counts[i])/float64(max)*100, 'f', 1, 64) + "%"
		}
		rows[i] = toolRow{Name: n, Count: fmtInt(counts[i]), Bar: bar}
	}
	return rows, stat{N: fmtInt(sum)}
}

// service is one cell of the services tile: its value is "on" or "ok" (Class
// "ok", with a check), or a state without one (Class "none", the faint look).
type service struct{ Label, V, Class string }

// asnCell is one number of the ASN file tile.
type asnCell struct {
	Label string
	Num   stat
}

// statusView is what the template lays out on /ss.
type statusView struct {
	City, Country, Coverage stat
	CityNote                string // "14,434 devices · built 2 hours ago", or a dash
	NoteNone                bool   // CityNote is a dash
	Chart                   template.HTML
	Total                   stat
	Tools                   []toolRow
	Beacons                 stat
	Zone                    string
	Up                      stat
	Tag, Commit, Version    string // the version split at "@"; Commit is empty without one
	Services                []service
	Files                   []fileTile
	SQLite                  fileTile
	ASN                     []asnCell
}

// baseName is the file name only, never the directory.
func baseName(path, fallback string) string {
	if path == "" {
		return fallback
	}
	return filepath.Base(path)
}

// splitVersion splits the version at "@" into the tag and the first 7 characters
// of the commit; a version without "@" is the tag alone.
func splitVersion(v string) (tag, commit string) {
	tag, commit, ok := strings.Cut(v, "@")
	if !ok {
		return v, ""
	}
	if len(commit) > 7 {
		commit = commit[:7]
	}
	return tag, commit
}

// loadTime is the load time of the ASN data in seconds, or in milliseconds under a second.
func loadTime(d time.Duration) stat {
	d = d.Round(time.Millisecond)
	if d < time.Second {
		return stat{N: strconv.FormatInt(d.Milliseconds(), 10), Unit: " ms"}
	}
	return stat{N: strconv.FormatFloat(d.Seconds(), 'f', 3, 64), Unit: " s"}
}

func (s *server) statusData() *statusView {
	now := s.now()
	v := &statusView{Version: version}
	v.Tag, v.Commit = splitVersion(version)
	v.Up = ageStat(s.started, now, "")
	if v.Up.Unit == "" {
		v.Up = stat{N: "0", Unit: " min"}
	}
	// One read of the hash per page. Unknown stays unknown: no Redis, a Redis error or a bad value is a dash.
	// Once a Redis call of the page has failed, the others are skipped (the page must stay fast).
	var stored map[string]int64
	storedOK, redisDown := false, false
	if s.statsOn() {
		var reachable bool
		stored, storedOK, reachable = s.stats.lifetime(s.redis)
		redisDown = !reachable
	}
	names := make([]string, len(mcpTools))
	var counts []int64
	if storedOK {
		counts = make([]int64, len(mcpTools))
	}
	for i, t := range mcpTools {
		names[i] = t["name"].(string)
		if storedOK {
			counts[i] = stored[names[i]] + s.stats.unstored(names[i])
		}
	}
	v.Tools, v.Total = toolRows(names, counts)

	g := s.geo.status()
	a := s.asn.status()
	r := s.risk.status()
	v.Files = []fileTile{
		newFileTile(baseName(s.geo.path, "ip2geo MMDB"), g, now),
		newFileTile(baseName(s.asn.path, "ip2asn MMDB"), a, now),
		newFileTile(baseName(s.risk.path, "ip2risk MMDB"), r, now),
	}
	st, d := s.asnf.status()
	v.SQLite = newFileTile(baseName(s.asnf.path, "ASN SQLite"), st, now)
	v.ASN = []asnCell{{"Networks", unknown()}, {"Organizations", unknown()}, {"Prefixes", unknown()}, {"Load time", unknown()}}
	if d != nil {
		v.ASN[0].Num = stat{N: fmtInt(int64(len(d.nets)))}
		v.ASN[1].Num = stat{N: fmtInt(int64(len(d.orgs)))}
		v.ASN[2].Num = stat{N: fmtInt(int64(d.idx.size()))}
		v.ASN[3].Num = loadTime(d.loadedIn)
	}

	sc := *s.scores.Load()
	v.City, v.Country, v.Coverage = pctStat(sc.City), pctStat(sc.Country), pctStat(sc.Coverage)
	var note []string
	if sc.Probes >= 0 {
		note = append(note, fmtInt(sc.Probes)+" devices")
	}
	if !sc.Built.IsZero() {
		note = append(note, "built "+ageText(sc.Built, now))
	}
	v.CityNote, v.NoteNone = dash, true
	if len(note) > 0 {
		v.CityNote, v.NoteNone = strings.Join(note, " · "), false
	}
	if d != nil && d.chart != "" {
		v.Chart = d.chart
	}

	dns := service{"DNS beacon", "off", "none"}
	red := service{"Redis", dash, "none"}
	v.Beacons = unknown()
	if s.zone != "" {
		dns = service{"DNS beacon", "on", "ok"}
		red = service{"Redis", "unreachable", "none"}
		v.Zone = s.zone
		if s.redis != nil && !redisDown && s.redis.ping() {
			red = service{"Redis", "ok", "ok"}
			if val, found, err := s.redis.hget(beaconStatsKey, "unique"); err == nil {
				if n, ok := parseCount(val); ok && found {
					v.Beacons = stat{N: fmtInt(n)}
				} else if !found {
					v.Beacons = stat{N: "0"}
				}
			}
		}
	}
	sh := service{"Share", "off", "none"}
	if s.shareOn() {
		sh = service{"Share", "on", "ok"}
	}
	v.Services = []service{dns, red, sh}
	return v
}

func (s *server) serveStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	v := &asnView{pageBase: s.asnBase("Status · openipdata.org", true), Status: s.statusData()}
	body, err := s.renderASN(v) // rendered here, nothing is written under a lock
	if err != nil {
		plain(w, http.StatusInternalServerError, "error\n")
		return
	}
	if v.ChartJS != "" {
		pageHeaders(w.Header(), withChartCSP(s.csp))
	} else {
		pageHeaders(w.Header(), s.csp)
	}
	writeBody(w, r, http.StatusOK, "text/html; charset=utf-8", body)
}
