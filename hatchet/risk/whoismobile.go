package risk

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"openipdata.org/hatchet/download"
	"openipdata.org/hatchet/ipdata"
	"openipdata.org/hatchet/outputs"
)

// The whois mobile source (information only, never part of the score): the network names in the
// inetnum dumps of RIPE, APNIC and AFRINIC give the `mobile` connection kind to /24s whose
// customer names (the PTR source) say nothing. LACNIC's dump has no free text and ARIN has no
// dump. The rule was measured on 2026-12-04 on the real dumps (see docs/decisions/risk.md).
const (
	whoisMaxFile     = 1 << 30
	whoisCheckEvery  = 24 * time.Hour      // a dump confirmed this recently is not asked again
	whoisMaxAge      = 14 * 24 * time.Hour // a saved copy this young stands in for a failed fetch
	whoisCacheMaxAge = 14 * 24 * time.Hour

	whoisMaxLine    = 4096     // a longer line is skipped
	whoisMaxDescr   = 2048     // bytes of descr text read per object
	whoisMaxObjects = 20000000 // more inetnum objects in one file: not the file

	whoisMinSize       = 256     // smaller objects are ignored
	whoisMaxSize       = 4194304 // larger objects are ignored
	whoisMobileMaxSize = 65536   // a larger object owns its /24s but is never mobile

)

// Fewer objects or mobile /24s than these: not the data (variables so a test can lower them).
var (
	whoisMinObjects = 2000000
	whoisMinMobile  = 20000
)

var whoisDumps = []struct{ id, url string }{
	{"ripe", "https://ftp.ripe.net/ripe/dbase/split/ripe.db.inetnum.gz"},
	{"apnic", "https://ftp.apnic.net/apnic/whois/apnic.db.inetnum.gz"},
	{"afrinic", "https://ftp.afrinic.net/dbase/afrinic.db.gz"},
}

// Word flags.
const (
	wMob       = 1 << iota // a netname word: any mobile word
	wMobDescr              // a descr word: a mobile word other than "mobile" (mostly a company name)
	wFix                   // a fixed-line or hosting word
	wBroadband             // "broadband"
	wMobileMbb             // "mobile" or "mbb"
)

var whoisWords = func() map[string]uint8 {
	m := map[string]uint8{}
	for _, w := range strings.Fields("mobile lte 4g 5g 3g 2g gprs umts cellular gsm apn ggsn mbb wap epc pgw") {
		f := uint8(wMob)
		if w != "mobile" {
			f |= wMobDescr
		}
		if w == "mobile" || w == "mbb" {
			f |= wMobileMbb
		}
		m[w] = f
	}
	for _, w := range strings.Fields("dsl adsl vdsl xdsl ftth fttx fttb fiber fibre cable fixed wimax wifi hosting server servers datacenter colo colocation vps cloud") {
		m[w] |= wFix
	}
	m["broadband"] |= wBroadband
	return m
}()

// errNotWhoisFile is returned for a file that is not an inetnum dump.
var errNotWhoisFile = errors.New("not an inetnum dump")

// whoisObj is one used object: the /24s from start>>8 to (start+size-1)>>8.
type whoisObj struct {
	start, size uint32
	mobile      bool
	registry    uint8
}

// objScan holds what is known of the object being read.
type objScan struct {
	active, skip, bad  bool // an attribute was seen; not an inetnum; the range does not parse
	start, end         uint32
	netMob, descrMob   bool
	fix, broad, mobMbb bool
	descrBytes         int
	key                uint8 // of the last attribute, for continuation lines
}

const (
	keyOther = iota
	keyNetname
	keyDescr
)

// tokens classifies the words of text (ASCII letters and digits; any other byte separates).
func (o *objScan) tokens(text []byte, key uint8) {
	if key == keyDescr {
		if room := whoisMaxDescr - o.descrBytes; len(text) > room {
			text = text[:max(room, 0)]
		}
		o.descrBytes += len(text)
	}
	var tok [16]byte
	n, long := 0, false
	flush := func() {
		if n > 0 && !long {
			f := whoisWords[string(tok[:n])]
			if key == keyNetname && f&wMob != 0 {
				o.netMob = true
			}
			if key == keyDescr && f&wMobDescr != 0 {
				o.descrMob = true
			}
			o.fix = o.fix || f&wFix != 0
			o.broad = o.broad || f&wBroadband != 0
			o.mobMbb = o.mobMbb || f&wMobileMbb != 0
		}
		n, long = 0, false
	}
	for _, c := range text {
		switch {
		case c >= 'A' && c <= 'Z':
			c += 'a' - 'A'
			fallthrough
		case c >= 'a' && c <= 'z' || c >= '0' && c <= '9':
			if n < len(tok) {
				tok[n] = c
				n++
			} else {
				long = true
			}
		default:
			flush()
		}
	}
	flush()
}

func (o *objScan) mobile() bool {
	return (o.netMob || o.descrMob) && !o.fix && !(o.broad && !o.mobMbb)
}

// parseV4 reads a dotted IPv4 address from ASCII text (no allocation).
func parseV4(b []byte) (uint32, bool) {
	var v uint32
	parts := 0
	for len(b) > 0 || parts < 4 {
		i := 0
		n := 0
		for i < len(b) && b[i] >= '0' && b[i] <= '9' && i < 4 {
			n = n*10 + int(b[i]-'0')
			i++
		}
		if i == 0 || n > 255 {
			return 0, false
		}
		v = v<<8 | uint32(n)
		parts++
		b = b[i:]
		if parts == 4 {
			return v, len(b) == 0
		}
		if len(b) == 0 || b[0] != '.' {
			return 0, false
		}
		b = b[1:]
	}
	return v, false
}

// parseInetnum reads "a.b.c.d - e.f.g.h".
func parseInetnum(v []byte) (start, end uint32, ok bool) {
	a, b, found := bytes.Cut(v, []byte("-"))
	if !found {
		return 0, 0, false
	}
	start, ok1 := parseV4(bytes.TrimSpace(a))
	end, ok2 := parseV4(bytes.TrimSpace(b))
	return start, end, ok1 && ok2 && start <= end
}

// whoisScan is what scanInetnums counted.
type whoisScan struct {
	Objects  int // inetnum objects with a valid range
	BadRange int
	LongLine int
}

// scanInetnums reads an RPSL dump as a stream: objects are separated by blank lines, lines that
// start with # or % are comments, only objects whose first attribute is inetnum count (the AFRINIC
// file holds every type). fn gets the range and whether the words say mobile, for every object
// with a valid range. All of it is untrusted: a line over whoisMaxLine bytes is skipped, a bad
// object only counts, more than whoisMaxObjects objects is errNotWhoisFile. The text is never kept.
func scanInetnums(r io.Reader, tick func(), fn func(start, end uint32, mobile bool)) (res whoisScan, err error) {
	br := bufio.NewReaderSize(r, 64<<10)
	var o objScan
	end := func() error {
		if o.active && !o.skip {
			if o.bad {
				res.BadRange++
			} else {
				res.Objects++
				if res.Objects > whoisMaxObjects {
					return errNotWhoisFile
				}
				fn(o.start, o.end, o.mobile())
				if res.Objects%100000 == 0 && tick != nil {
					tick()
				}
			}
		}
		o = objScan{}
		return nil
	}
	for {
		line, rerr := br.ReadSlice('\n')
		tooLong := false
		for rerr == bufio.ErrBufferFull { // read the rest of a long line away
			tooLong = true
			_, rerr = br.ReadSlice('\n')
		}
		if rerr != nil && rerr != io.EOF {
			return res, rerr
		}
		if len(line) > whoisMaxLine {
			tooLong = true
		}
		line = bytes.TrimRight(line, "\r\n")
		switch {
		case tooLong:
			res.LongLine++
			o.key = keyOther
		case len(bytes.TrimSpace(line)) == 0:
			if err := end(); err != nil {
				return res, err
			}
		case line[0] == '#' || line[0] == '%':
		case line[0] == ' ' || line[0] == '\t' || line[0] == '+':
			if o.active && !o.skip && o.key != keyOther {
				o.tokens(line[1:], o.key)
			}
		default:
			k, v, ok := bytes.Cut(line, []byte(":"))
			if !ok {
				o.key = keyOther
				break
			}
			k = bytes.TrimSpace(k)
			if !o.active {
				o.active = true
				if !bytes.EqualFold(k, []byte("inetnum")) {
					o.skip = true
					break
				}
				var good bool
				o.start, o.end, good = parseInetnum(v)
				o.bad = !good
				o.key = keyOther
				break
			}
			o.key = keyOther
			if o.skip {
				break
			}
			switch {
			case bytes.EqualFold(k, []byte("netname")):
				o.key = keyNetname
			case bytes.EqualFold(k, []byte("descr")):
				o.key = keyDescr
			}
			if o.key != keyOther {
				o.tokens(v, o.key)
			}
		}
		if rerr == io.EOF {
			break
		}
	}
	if err := end(); err != nil { // a torn last object counts as read
		return res, err
	}
	return res, nil
}

// whoisResult is what the whois source gave. Nets holds the public IPv4 /24s (index = address >> 8)
// that a mobile object owns, ascending.
type whoisResult struct {
	Nets          []uint32
	Objects       int    // inetnum objects with a valid range, all dumps
	Used          int    // of those, 256 to 4,194,304 addresses
	MobileObjects int    // used objects that are mobile and own at least one /24
	Raw           int    // mobile /24s before the public check
	ByRegistry    [3]int // Raw per dump, in whoisDumps order
	Status        string // downloaded, cached, saved copy, recent, cache or skipped
}

// whoisOwners paints the /24s with the smallest object that covers them (objects of all dumps in
// one painting) and returns the /24s whose owner is mobile.
func whoisOwners(objs []whoisObj) (res whoisResult) {
	// Painting order: size descending, then start ascending, so the later one (the smaller, and
	// among equal sizes the larger start) wins. For the very same range, the mobile one is painted
	// first, so a non-mobile duplicate wins.
	slices.SortFunc(objs, func(a, b whoisObj) int {
		switch {
		case a.size != b.size:
			return int(int64(b.size) - int64(a.size))
		case a.start != b.start:
			if a.start < b.start {
				return -1
			}
			return 1
		case a.mobile != b.mobile:
			if a.mobile {
				return -1
			}
			return 1
		}
		return int(a.registry) - int(b.registry)
	})
	owner := make([]uint32, 1<<24) // object index + 1; 64 MB
	for i, o := range objs {
		last := uint32((uint64(o.start) + uint64(o.size) - 1) >> 8)
		for s := o.start >> 8; s <= last; s++ {
			owner[s] = uint32(i) + 1
		}
	}
	owns := make([]bool, len(objs))
	for s, ow := range owner {
		if ow == 0 || !objs[ow-1].mobile {
			continue
		}
		o := objs[ow-1]
		owns[ow-1] = true
		res.Raw++
		res.ByRegistry[o.registry]++
		if ipdata.PublicV4(netip.AddrFrom4([4]byte{byte(s >> 16), byte(s >> 8), byte(s), 0})) {
			res.Nets = append(res.Nets, uint32(s))
		}
	}
	for _, v := range owns {
		if v {
			res.MobileObjects++
		}
	}
	return res
}

// whoisFile is one dump on disk.
type whoisFile struct {
	path     string
	size     int64
	mtime    int64
	registry uint8
}

func (p *Pipeline) whoisPath(id string) string {
	return filepath.Join(p.dir(), "downloads", "whois-"+id+".gz")
}
func (p *Pipeline) whoisCachePath() string { return filepath.Join(p.dir(), "whois-mobile.cache") }

// whoisKey identifies the three dumps by size and modification time (download.File sets the
// modification time to the server's Last-Modified).
func whoisKey(files []whoisFile) string {
	h := sha256.New()
	for _, f := range files {
		fmt.Fprintf(h, "%d:%d:%d\n", f.registry, f.size, f.mtime)
	}
	return hex.EncodeToString(h.Sum(nil))[:32]
}

const whoisCacheMagic = "whoismobile1"

// writeWhoisCache stores the result: one text line (magic, key, counts), then the /24 indexes
// as big-endian uint32. .tmp plus rename.
func writeWhoisCache(path, key string, r whoisResult) error {
	var b bytes.Buffer
	fmt.Fprintf(&b, "%s %s %d %d %d %d %d %d %d %d\n", whoisCacheMagic, key, r.Objects, r.Used, r.MobileObjects, r.Raw,
		r.ByRegistry[0], r.ByRegistry[1], r.ByRegistry[2], len(r.Nets))
	buf := make([]byte, 4*len(r.Nets))
	for i, n := range r.Nets {
		binary.BigEndian.PutUint32(buf[4*i:], n)
	}
	b.Write(buf)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b.Bytes(), 0o640); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// readWhoisCache returns the cached result when the file is younger than maxAge and, when key is
// not empty, was made for it. ok is false for anything else (a damaged file included).
func readWhoisCache(path, key string, now time.Time, maxAge time.Duration) (r whoisResult, ok bool) {
	info, err := os.Stat(path)
	if err != nil {
		return r, false
	}
	if age := now.Sub(info.ModTime()); age < 0 || age >= maxAge {
		return r, false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return r, false
	}
	head, body, found := bytes.Cut(data, []byte("\n"))
	f := strings.Fields(string(head))
	if !found || len(f) != 10 || f[0] != whoisCacheMagic || (key != "" && f[1] != key) {
		return r, false
	}
	var nums [8]int
	for i := range nums {
		if nums[i], err = strconv.Atoi(f[2+i]); err != nil || nums[i] < 0 {
			return r, false
		}
	}
	if len(body) != 4*nums[7] {
		return r, false
	}
	r = whoisResult{Objects: nums[0], Used: nums[1], MobileObjects: nums[2], Raw: nums[3], ByRegistry: [3]int{nums[4], nums[5], nums[6]}}
	r.Nets = make([]uint32, nums[7])
	for i := range r.Nets {
		r.Nets[i] = binary.BigEndian.Uint32(body[4*i:])
	}
	return r, true
}

// parseWhois reads the three dumps and returns the mobile /24s. A file that is not a dump is
// errNotWhoisFile; the totals must reach the sanity minimums.
func (p *Pipeline) parseWhois(ctx context.Context, files []whoisFile) (whoisResult, error) {
	var objs []whoisObj
	objects := 0
	pace := &outputs.Pace{Every: outputs.ProgressEvery}
	for _, wf := range files {
		f, err := os.Open(wf.path)
		if err != nil {
			return whoisResult{}, err
		}
		gz, err := gzip.NewReader(f)
		if err != nil {
			f.Close()
			return whoisResult{}, errNotWhoisFile
		}
		reg := wf.registry
		scan, err := scanInetnums(gz, func() {
			if pace.Due() {
				p.log("collect: connection whois: %d objects read", objects+len(objs))
			}
		}, func(start, end uint32, mobile bool) {
			size := uint64(end) - uint64(start) + 1
			if size < whoisMinSize || size > whoisMaxSize {
				return
			}
			objs = append(objs, whoisObj{start: start, size: uint32(size), mobile: mobile && size <= whoisMobileMaxSize, registry: reg})
		})
		f.Close()
		if ctx.Err() != nil {
			return whoisResult{}, ctx.Err()
		}
		if err != nil {
			if errors.Is(err, errNotWhoisFile) {
				return whoisResult{}, err
			}
			return whoisResult{}, errNotWhoisFile // a broken gzip stream
		}
		objects += scan.Objects
	}
	if objects < whoisMinObjects {
		return whoisResult{}, errNotWhoisFile
	}
	used := len(objs)
	res := whoisOwners(objs)
	res.Objects, res.Used = objects, used
	if len(res.Nets) < whoisMinMobile {
		return whoisResult{}, errNotWhoisFile
	}
	return res, nil
}

var statusRank = map[string]int{"recent": 0, download.Cached: 1, "saved copy": 2, download.Downloaded: 3}

// readWhoisMobile fetches the dumps and returns the mobile /24s. Any problem only skips the
// source (Status skipped, a fixed log line): the cache is used when it is younger than 14 days
// and the dumps cannot be used (a dump with no usable copy counts as such, so a missing registry
// never gives a partial answer); only cancellation and local file errors are returned.
func (p *Pipeline) readWhoisMobile(ctx context.Context) (whoisResult, error) {
	skipped := whoisResult{Status: "skipped"}
	if err := os.MkdirAll(filepath.Join(p.dir(), "downloads"), 0o750); err != nil {
		return skipped, err
	}
	client := p.Client
	if client == nil {
		client = &http.Client{Timeout: 2 * time.Minute} // collect has 20 minutes in all; a slow dump only skips the source this run
	}
	var files []whoisFile
	status, failed := "recent", false
	for i, d := range whoisDumps {
		path := p.whoisPath(d.id)
		url := d.url
		if p.WhoisURLs != nil {
			u, ok := p.WhoisURLs[d.id]
			if !ok {
				return skipped, nil // a test with its own sources: only these, and all three are needed
			}
			url = u
		}
		st := "recent"
		if !p.fresh(path, whoisCheckEvery) {
			var err error
			st, err = fetchWithin(ctx, download.Capped(client, whoisMaxFile), url, path, p.now(), whoisMaxAge, "whois "+d.id, p.log)
			if err != nil {
				if ctx.Err() != nil {
					return skipped, ctx.Err()
				}
				var le *localError
				if errors.As(err, &le) {
					return skipped, err
				}
				p.log("collect: connection whois: fetch of %s failed and no recent saved copy", d.id)
				failed = true
				continue
			}
		}
		if statusRank[st] > statusRank[status] {
			status = st
		}
		info, err := os.Stat(path)
		if err != nil {
			return skipped, err
		}
		files = append(files, whoisFile{path: path, size: info.Size(), mtime: info.ModTime().UnixNano(), registry: uint8(i)})
	}
	useCache := func(key, why string) (whoisResult, bool) {
		if r, ok := readWhoisCache(p.whoisCachePath(), key, p.now(), whoisCacheMaxAge); ok {
			p.log("collect: connection whois: %s, the cached result is used", why)
			r.Status = "cache"
			return r, true
		}
		return skipped, false
	}
	if failed {
		if r, ok := useCache("", "a dump is missing"); ok {
			return r, nil
		}
		p.log("collect: connection whois: skipped, a dump is missing")
		return skipped, nil
	}
	key := whoisKey(files)
	if r, ok := readWhoisCache(p.whoisCachePath(), key, p.now(), whoisCacheMaxAge); ok {
		r.Status = status
		return r, nil
	}
	res, err := p.parseWhois(ctx, files)
	if err != nil {
		if ctx.Err() != nil {
			return skipped, ctx.Err()
		}
		if errors.Is(err, errNotWhoisFile) {
			p.log("collect: connection whois: the dumps are not the data, the source is skipped")
			for _, f := range files {
				removeRelayCopy(f.path)
			}
			return skipped, nil
		}
		return skipped, err // a local read error
	}
	if err := writeWhoisCache(p.whoisCachePath(), key, res); err != nil {
		p.log("collect: connection whois: the cache could not be written")
	}
	res.Status = status
	return res, nil
}

// addWhoisMobile returns a mobile row for every /24 of nets that has no connection row yet (the
// PTR names are the /24's own evidence and win): never two rows for one /24.
func addWhoisMobile(have []inputRow, nets []uint32) []inputRow {
	seen := make([]uint64, 1<<24/64)
	for _, r := range have {
		if r.prefix.Addr().Is4() && r.prefix.Bits() == 24 {
			a := r.prefix.Addr().As4()
			i := uint32(a[0])<<16 | uint32(a[1])<<8 | uint32(a[2])
			seen[i/64] |= 1 << (i % 64)
		}
	}
	var added []inputRow
	for _, n := range nets {
		if seen[n/64]&(1<<(n%64)) != 0 {
			continue
		}
		added = append(added, inputRow{prefix: netip.PrefixFrom(netip.AddrFrom4([4]byte{byte(n >> 16), byte(n >> 8), byte(n), 0}), 24), kind: "connection", value: "mobile"})
	}
	return added
}
