package locationfixes

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"openipdata.org/hatchet/ipdata"
)

var (
	errNotPage = errors.New("not a page")
	errTooMany = errors.New("too many rows")
)

// Reasons a row is bad; the counts by reason are in the task output. A row is never echoed.
const (
	badShape    = "shape"    // the row is not an object of the expected types
	badID       = "id"       // stream id
	badSource   = "source"   // not browser or form
	badPrefix   = "prefix"   // not canonical, not public, or a length not allowed
	badFields   = "fields"   // fields that do not belong to the source, or missing ones
	badPosition = "position" // lat, lon or acc out of range or in a wrong form
	badCountry  = "country"  // not two capital letters
	badText     = "text"     // too long, control characters, invalid UTF-8
	badASN      = "asn"
	badRisk     = "risk"
	badTime     = "time"
	badAddress  = "address in text" // an address, or an invisible format character, in city, note or geo_city
)

var (
	idPattern = regexp.MustCompile(`^[0-9]{1,15}-[0-9]{1,10}$`)
	// flagPattern is a risk flag name; any such name is kept, "unknown" (the site could not
	// read a collector behind tor, vpn, relay, hosting or cloud) included.
	flagPattern = regexp.MustCompile(`^[a-z_]{1,32}$`)
	// A coordinate has at most 2 decimals and no exponent.
	coordPattern = regexp.MustCompile(`^-?[0-9]{1,3}(\.[0-9]{1,2})?$`)
	accPattern   = regexp.MustCompile(`^[0-9]{1,6}$`)
	asnPattern   = regexp.MustCompile(`^[0-9]{1,10}$`)
)

// Row is one good location report, ready for the table.
type Row struct {
	ID         string
	Source     string // browser or form
	Prefix     netip.Prefix
	Own        bool
	Lat, Lon   *float64
	Accuracy   *int32
	Country    *string
	City       *string
	Note       *string
	GeoCountry *string
	GeoCity    *string
	ASN        *int64
	Risk       []string
	At         time.Time
}

// Page is one parsed answer of the feed.
type Page struct {
	Rows  []Row          // the good rows
	Total int            // rows read
	Bad   map[string]int // bad rows by reason
	More  bool
	// LastID is the id of the last row of the page whose id is well formed, "" when none is.
	LastID string
}

// rawRow is the JSON of one row. It pairs with fixRow in site/fixes.go: change both together
// (field names, the id pattern and the limits of docs/decisions/location-fixes.md, "A row").
type rawRow struct {
	ID         *string         `json:"id"`
	Source     *string         `json:"source"`
	Prefix     *string         `json:"prefix"`
	Own        *bool           `json:"own"`
	Lat        json.RawMessage `json:"lat"`
	Lon        json.RawMessage `json:"lon"`
	Acc        json.RawMessage `json:"acc"`
	Country    *string         `json:"country"`
	City       *string         `json:"city"`
	Note       *string         `json:"note"`
	GeoCountry *string         `json:"geo_country"`
	GeoCity    *string         `json:"geo_city"`
	ASN        json.RawMessage `json:"asn"`
	Risk       []string        `json:"risk"`
	At         *string         `json:"at"`
}

// parsePage reads {"rows":[...],"more":bool} as a stream (other keys are ignored). A bad row is
// counted by reason and dropped, never echoed. More than maxRows rows is errTooMany.
func parsePage(r io.Reader, now time.Time) (*Page, error) {
	dec := json.NewDecoder(r)
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, notPageOr(err)
	}
	page := &Page{Bad: map[string]int{}}
	foundRows, foundMore := false, false
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, notPageOr(err)
		}
		key, _ := keyTok.(string)
		switch {
		case key == "rows" && !foundRows:
			foundRows = true
			if tok, err := dec.Token(); err != nil || tok != json.Delim('[') {
				return nil, notPageOr(err)
			}
			for dec.More() {
				var raw json.RawMessage
				if err := dec.Decode(&raw); err != nil {
					return nil, notPageOr(err)
				}
				page.Total++
				if page.Total > maxRows {
					return page, errTooMany
				}
				row, reason := checkRow(raw, now)
				if id := rowID(raw); id != "" {
					page.LastID = id
				}
				if reason != "" {
					page.Bad[reason]++
					continue
				}
				page.Rows = append(page.Rows, row)
			}
			if _, err := dec.Token(); err != nil { // the closing bracket
				return nil, notPageOr(err)
			}
		case key == "more" && !foundMore:
			var more bool
			if err := dec.Decode(&more); err != nil {
				return nil, notPageOr(err)
			}
			foundMore, page.More = true, more
		default:
			var skip json.RawMessage
			if err := dec.Decode(&skip); err != nil {
				return nil, notPageOr(err)
			}
		}
	}
	if _, err := dec.Token(); err != nil { // the closing brace
		return nil, notPageOr(err)
	}
	if !foundRows || !foundMore {
		return nil, errNotPage
	}
	return page, nil
}

// notPageOr returns a read error as it is (a size limit or a network error) and any syntax
// error as errNotPage.
func notPageOr(err error) error {
	if err == nil {
		return errNotPage
	}
	var se *json.SyntaxError
	var ute *json.UnmarshalTypeError
	if errors.As(err, &se) || errors.As(err, &ute) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		return errNotPage
	}
	return err
}

// rowID returns the id of a raw row when it is well formed, else "".
func rowID(raw json.RawMessage) string {
	var v struct {
		ID *string `json:"id"`
	}
	if json.Unmarshal(raw, &v) != nil || v.ID == nil || !idPattern.MatchString(*v.ID) {
		return ""
	}
	return *v.ID
}

// checkRow validates one row against the rules of "A row" in docs/decisions/location-fixes.md.
// The reason is empty for a good row.
func checkRow(raw json.RawMessage, now time.Time) (Row, string) {
	var row Row
	var in rawRow
	if len(bytes.TrimSpace(raw)) == 0 || bytes.TrimSpace(raw)[0] != '{' || json.Unmarshal(raw, &in) != nil {
		return row, badShape
	}
	if in.ID == nil || !idPattern.MatchString(*in.ID) {
		return row, badID
	}
	row.ID = *in.ID
	if in.Source == nil || *in.Source != "browser" && *in.Source != "form" {
		return row, badSource
	}
	row.Source = *in.Source
	browser := row.Source == "browser"

	prefix, ok := parsePrefix(in.Prefix, browser)
	if !ok {
		return row, badPrefix
	}
	row.Prefix = prefix
	row.Own = in.Own != nil && *in.Own

	lat, latOK := absentOrCoord(in.Lat, 90)
	lon, lonOK := absentOrCoord(in.Lon, 180)
	acc, accOK := absentOrAcc(in.Acc)
	if !latOK || !lonOK || !accOK {
		return row, badPosition
	}
	hasPos := lat != nil || lon != nil || acc != nil
	if browser {
		if lat == nil || lon == nil || acc == nil {
			return row, badFields
		}
		if *lat == 0 && *lon == 0 {
			return row, badPosition
		}
		if !row.Own || in.Country != nil || in.City != nil || in.Note != nil {
			return row, badFields
		}
	} else if hasPos || in.Country == nil {
		return row, badFields
	}
	row.Lat, row.Lon, row.Accuracy = lat, lon, acc

	if in.Country != nil && !validCountry(*in.Country) || in.GeoCountry != nil && !validCountry(*in.GeoCountry) {
		return row, badCountry
	}
	row.Country, row.GeoCountry = in.Country, in.GeoCountry
	var ok1, ok2, ok3 bool
	row.City, ok1 = textOrAbsent(in.City, 80)
	row.Note, ok2 = textOrAbsent(in.Note, 200)
	row.GeoCity, ok3 = textOrAbsent(in.GeoCity, 200)
	if !ok1 || !ok2 || !ok3 {
		return row, badText
	}
	// A second line of defence: the site keeps addresses out of these texts, and so does the worker.
	for _, t := range []*string{row.City, row.Note, row.GeoCity} {
		if t != nil && hasAddress(*t) {
			return row, badAddress
		}
	}
	if len(in.ASN) > 0 && string(in.ASN) != "null" {
		if !asnPattern.Match(in.ASN) {
			return row, badASN
		}
		n, err := strconv.ParseInt(string(in.ASN), 10, 64)
		if err != nil || n < 1 || n > 4294967295 {
			return row, badASN
		}
		row.ASN = &n
	}
	if len(in.Risk) > 16 {
		return row, badRisk
	}
	for i, f := range in.Risk {
		if !flagPattern.MatchString(f) || i > 0 && in.Risk[i-1] >= f { // sorted, no duplicates
			return row, badRisk
		}
	}
	if len(in.Risk) > 0 {
		row.Risk = in.Risk
	}
	if in.At == nil {
		return row, badTime
	}
	at, err := time.Parse(time.RFC3339, *in.At)
	if err != nil || at.After(now.Add(maxFuture)) {
		return row, badTime
	}
	row.At = at.UTC()
	return row, ""
}

// parsePrefix reads a canonical, masked prefix: IPv4 8..24 bits or IPv6 19..48 bits (a browser
// row exactly /24 or /48), starting at a public address.
func parsePrefix(text *string, browser bool) (netip.Prefix, bool) {
	if text == nil {
		return netip.Prefix{}, false
	}
	p, err := netip.ParsePrefix(*text)
	if err != nil || p != p.Masked() || p.String() != *text {
		return netip.Prefix{}, false
	}
	a := p.Addr()
	if a.Zone() != "" || a.Is4In6() || !ipdata.PublicAddr(a) {
		return netip.Prefix{}, false
	}
	lo, hi := 8, 24
	if a.Is6() {
		lo, hi = 19, 48
	}
	if browser {
		lo = hi
	}
	if p.Bits() < lo || p.Bits() > hi {
		return netip.Prefix{}, false
	}
	return p, true
}

// absentOrCoord reads an absent (or null) coordinate as nil. ok is false for a value that is
// not a number with at most 2 decimals inside -limit..limit.
func absentOrCoord(raw json.RawMessage, limit float64) (*float64, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, true
	}
	if !coordPattern.Match(raw) {
		return nil, false
	}
	v, err := strconv.ParseFloat(string(raw), 64)
	if err != nil || math.Abs(v) > limit {
		return nil, false
	}
	return &v, true
}

// absentOrAcc reads an absent accuracy as nil; else an integer 1..100000.
func absentOrAcc(raw json.RawMessage) (*int32, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, true
	}
	if !accPattern.Match(raw) {
		return nil, false
	}
	n, err := strconv.Atoi(string(raw))
	if err != nil || n < 1 || n > 100000 {
		return nil, false
	}
	v := int32(n)
	return &v, true
}

func validCountry(s string) bool {
	return len(s) == 2 && s[0] >= 'A' && s[0] <= 'Z' && s[1] >= 'A' && s[1] <= 'Z'
}

// textOrAbsent checks an optional text: at most max runes, valid UTF-8, no control characters.
// An empty text counts as absent.
func textOrAbsent(s *string, max int) (*string, bool) {
	if s == nil || *s == "" {
		return nil, true
	}
	if !utf8.ValidString(*s) || utf8.RuneCountInString(*s) > max {
		return nil, false
	}
	for _, r := range *s {
		if r == utf8.RuneError || unicode.IsControl(r) {
			return nil, false
		}
	}
	return s, true
}

var ipv4Pattern = regexp.MustCompile(`[0-9]{1,3}(\.[0-9]{1,3}){3}`)

// hasAddress reports whether a text holds an IPv4 dotted quad (glued to other text or not), an
// IPv6 address (any stretch of a run of hex digits, colons and dots that netip parses, so
// "cafe2001:db8::1" and "[2001:db8::1]:443" count) or a Unicode format character (category Cf,
// which can hide or reorder text).
func hasAddress(s string) bool {
	if ipv4Pattern.MatchString(s) {
		return true
	}
	for _, r := range s {
		if unicode.Is(unicode.Cf, r) {
			return true
		}
	}
	isRun := func(c byte) bool {
		return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F' || c == ':' || c == '.'
	}
	for i := 0; i < len(s); {
		if !isRun(s[i]) {
			i++
			continue
		}
		j := i
		for j < len(s) && isRun(s[j]) {
			j++
		}
		run := s[i:j]
		i = j
		if strings.Count(run, ":") < 2 {
			continue
		}
		for a := 0; a < len(run); a++ {
			for b := a + 3; b <= len(run) && b-a <= 45; b++ { // 45: the longest IPv6 text
				sub := run[a:b]
				if strings.Count(sub, ":") < 2 || strings.Trim(sub, ":.") == "" {
					continue
				}
				if _, err := netip.ParseAddr(sub); err == nil {
					return true
				}
			}
		}
	}
	return false
}
