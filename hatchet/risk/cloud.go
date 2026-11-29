package risk

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"openipdata.org/hatchet/download"
	"openipdata.org/hatchet/ipdata"
)

// Cloud and hosting ranges from the providers' own published files. Information only: the
// builder's `cloud` rows never change the score. Every file is untrusted.

const (
	maxCloudFile  = 32 << 20
	maxCloudPage  = 2 << 20
	maxCloudLines = 2000000
	azurePageURL  = "https://www.microsoft.com/en-us/download/details.aspx?id=56519"
)

// azureLink finds the weekly Service Tags file on the download page.
var azureLink = regexp.MustCompile(`https://download\.microsoft\.com/download/[A-Za-z0-9/_.-]{1,200}/ServiceTags_Public_[0-9]{1,12}\.json`)

var cloudRegion = regexp.MustCompile(`^[a-z0-9-]{1,48}$`)

// cloudPrefix is one valid range of a provider with its region ("" = none).
type cloudPrefix struct {
	prefix netip.Prefix
	region string
}

// cloudProvider describes one source. parse gets one reader per URL, in order.
type cloudProvider struct {
	id    string
	urls  []string
	min   int // fewer valid prefixes: not the file
	parse func(bodies []io.Reader) (*cloudSet, error)
}

// cloudProviders is the fixed list; the order is also the builder's tie order.
var cloudProviders = []cloudProvider{
	{"aws", []string{"https://ip-ranges.amazonaws.com/ip-ranges.json"}, 1000, parseAWS},
	{"google", []string{"https://www.gstatic.com/ipranges/cloud.json"}, 200, parseGoogle},
	{"azure", nil, 1000, parseAzure}, // URL found on azurePageURL
	{"oracle", []string{"https://docs.oracle.com/en-us/iaas/tools/public_ip_ranges.json"}, 300, parseOracle},
	{"cloudflare", []string{"https://www.cloudflare.com/ips-v4", "https://www.cloudflare.com/ips-v6"}, 5, parseLines},
	{"fastly", []string{"https://api.fastly.com/public-ip-list"}, 5, parseFastly},
	{"linode", []string{"https://geoip.linode.com/"}, 1000, parseLines},
	{"digitalocean", []string{"https://www.digitalocean.com/geo/google.csv"}, 500, parseLines},
	{"vultr", []string{"https://geofeed.constant.com/?text"}, 200, parseVultr},
	{"huawei", []string{"https://res-static.hc-cdn.cn/cloudbu-site/china/zh-cn/IP-location/google-geo-feed.csv"}, 50, parseLines},
	{"hostinger", []string{"https://raw.githubusercontent.com/hostinger/geofeed/main/geofeed.csv"}, 50, parseLines},
}

var errNotCloudFile = errors.New("not the provider's file")

// cloudSet collects the valid prefixes of one provider, each prefix once (the first wins).
type cloudSet struct {
	seen    map[netip.Prefix]int // index in list
	list    []cloudPrefix
	regions map[string]bool
	bad     int
}

func newCloudSet() *cloudSet {
	return &cloudSet{seen: map[netip.Prefix]int{}, regions: map[string]bool{}}
}

// add checks one range: masked, public in whole, IPv4 /8 to /32 or IPv6 /16 to /128.
func (s *cloudSet) add(text, region string) {
	p, err := netip.ParsePrefix(strings.TrimSpace(text))
	if err != nil || p != p.Masked() || p.Addr().Is4In6() || !ipdata.PublicPrefix(p) {
		s.bad++
		return
	}
	lo := 8
	if p.Addr().Is6() {
		lo = 16
	}
	if p.Bits() < lo {
		s.bad++
		return
	}
	region = strings.ToLower(strings.TrimSpace(region))
	if !cloudRegion.MatchString(region) {
		region = ""
	}
	if i, dup := s.seen[p]; dup {
		// an entry with a region fills in a region-less one; the first region stays
		if region != "" && s.list[i].region == "" {
			s.list[i].region = region
			s.regions[region] = true
		}
		return
	}
	s.seen[p] = len(s.list)
	if region != "" {
		s.regions[region] = true
	}
	s.list = append(s.list, cloudPrefix{p, region})
}

func decodeJSON(r io.Reader, v any) error {
	return json.NewDecoder(r).Decode(v)
}

func parseAWS(b []io.Reader) (*cloudSet, error) {
	var d struct {
		Prefixes []struct {
			IPPrefix string `json:"ip_prefix"`
			Region   string `json:"region"`
		} `json:"prefixes"`
		V6 []struct {
			IPPrefix string `json:"ipv6_prefix"`
			Region   string `json:"region"`
		} `json:"ipv6_prefixes"`
	}
	if err := decodeJSON(b[0], &d); err != nil {
		return nil, err
	}
	s := newCloudSet()
	reg := func(r string) string {
		if strings.EqualFold(r, "global") {
			return ""
		}
		return r
	}
	for _, e := range d.Prefixes {
		s.add(e.IPPrefix, reg(e.Region))
	}
	for _, e := range d.V6 {
		s.add(e.IPPrefix, reg(e.Region))
	}
	return s, nil
}

func parseGoogle(b []io.Reader) (*cloudSet, error) {
	var d struct {
		Prefixes []struct {
			V4    string `json:"ipv4Prefix"`
			V6    string `json:"ipv6Prefix"`
			Scope string `json:"scope"`
		} `json:"prefixes"`
	}
	if err := decodeJSON(b[0], &d); err != nil {
		return nil, err
	}
	s := newCloudSet()
	for _, e := range d.Prefixes {
		region := e.Scope
		if strings.EqualFold(region, "global") {
			region = ""
		}
		if e.V4 != "" {
			s.add(e.V4, region)
		}
		if e.V6 != "" {
			s.add(e.V6, region)
		}
	}
	return s, nil
}

func parseAzure(b []io.Reader) (*cloudSet, error) {
	var d struct {
		Values []struct {
			Name       string `json:"name"`
			Properties struct {
				Region   string   `json:"region"`
				Prefixes []string `json:"addressPrefixes"`
			} `json:"properties"`
		} `json:"values"`
	}
	if err := decodeJSON(b[0], &d); err != nil {
		return nil, err
	}
	s := newCloudSet()
	for _, v := range d.Values {
		region := ""
		switch {
		case v.Name == "AzureCloud":
		case strings.HasPrefix(v.Name, "AzureCloud."):
			region = v.Properties.Region
			if region == "" {
				region = strings.TrimPrefix(v.Name, "AzureCloud.")
			}
		default:
			continue
		}
		for _, p := range v.Properties.Prefixes {
			s.add(p, region)
		}
	}
	return s, nil
}

func parseOracle(b []io.Reader) (*cloudSet, error) {
	var d struct {
		Regions []struct {
			Region string `json:"region"`
			Cidrs  []struct {
				Cidr string `json:"cidr"`
			} `json:"cidrs"`
		} `json:"regions"`
	}
	if err := decodeJSON(b[0], &d); err != nil {
		return nil, err
	}
	s := newCloudSet()
	for _, r := range d.Regions {
		for _, c := range r.Cidrs {
			s.add(c.Cidr, r.Region)
		}
	}
	return s, nil
}

func parseFastly(b []io.Reader) (*cloudSet, error) {
	var d struct {
		V4 []string `json:"addresses"`
		V6 []string `json:"ipv6_addresses"`
	}
	if err := decodeJSON(b[0], &d); err != nil {
		return nil, err
	}
	s := newCloudSet()
	for _, p := range append(d.V4, d.V6...) {
		s.add(p, "")
	}
	return s, nil
}

// parseLines reads one range per line (a CSV geofeed: the first column), skipping blank and
// `#` lines. A line over 1 KB, or more than maxCloudLines lines, makes the file unusable.
func parseLines(bodies []io.Reader) (*cloudSet, error) {
	s := newCloudSet()
	for _, r := range bodies {
		if err := readCloudLines(r, s); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func readCloudLines(r io.Reader, s *cloudSet) error {
	br := bufio.NewReaderSize(r, 4096)
	for lines := 0; ; {
		line, tooLong, err := readLine(br)
		if err != nil && err != io.EOF {
			return err
		}
		if len(line) == 0 && !tooLong && err == io.EOF {
			return nil
		}
		lines++
		if lines > maxCloudLines {
			return errNotCloudFile
		}
		text := strings.TrimSpace(string(line))
		switch {
		case tooLong:
			s.bad++
		case text == "" || strings.HasPrefix(text, "#"):
		default:
			first, _, _ := strings.Cut(text, ",")
			s.add(first, "")
		}
		if err == io.EOF {
			return nil
		}
	}
}

// parseVultr reads the text list; a JSON body (`subnets[].subnet`) is read too.
func parseVultr(b []io.Reader) (*cloudSet, error) {
	br := bufio.NewReaderSize(b[0], 4096)
	if first, _ := br.Peek(1); len(first) == 1 && first[0] == '{' {
		var d struct {
			Subnets []struct {
				Subnet string `json:"subnet"`
			} `json:"subnets"`
		}
		if err := decodeJSON(br, &d); err != nil {
			return nil, err
		}
		s := newCloudSet()
		for _, e := range d.Subnets {
			s.add(e.Subnet, "")
		}
		return s, nil
	}
	return parseLines([]io.Reader{br})
}

// cloudResult is what the providers gave.
type cloudResult struct {
	Rows    []inputRow
	ByID    map[string]int
	Regions map[string]int
	Skipped []string // "<id>: <fixed reason>"
}

func (p *Pipeline) cloudPath(id string, i int) string {
	return filepath.Join(p.dir(), "downloads", fmt.Sprintf("cloud-%s-%d.dat", id, i))
}

const (
	cloudFetchTimeout = 60 * time.Second
	cloudBudget       = 6 * time.Minute // all cloud fetches together
	cloudCheckEvery   = 12 * time.Hour  // a file confirmed this recently is not fetched again
)

// fresh reports whether the file is there and was confirmed less than maxAge ago.
func (p *Pipeline) fresh(path string, maxAge time.Duration) bool {
	if _, err := os.Stat(path); err != nil {
		return false
	}
	info, err := os.Stat(path + ".checked")
	if err != nil {
		return false
	}
	age := p.now().Sub(info.ModTime())
	return age >= 0 && age < maxAge
}

// readCloud fetches and parses every provider. A problem with one only leaves it out (one
// warning); only cancellation and local file errors are returned. A file confirmed within 12
// hours is not fetched again; once the 6-minute budget is spent the rest use a saved copy of
// 7 days or less, else are left out.
func (p *Pipeline) readCloud(ctx context.Context) (cloudResult, error) {
	res := cloudResult{ByID: map[string]int{}, Regions: map[string]int{}}
	if err := os.MkdirAll(filepath.Join(p.dir(), "downloads"), 0o750); err != nil {
		return res, err
	}
	base := p.Client
	if base == nil {
		base = &http.Client{}
	}
	c := *base
	c.Timeout = cloudFetchTimeout
	client := &c
	budget := p.CloudBudget
	if budget == 0 {
		budget = cloudBudget
	}
	bctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	for _, prov := range cloudProviders {
		urls := prov.urls
		if p.CloudURLs != nil {
			var ok bool
			if urls, ok = p.CloudURLs[prov.id]; !ok {
				continue
			}
		}
		skip := func(reason string) {
			res.Skipped = append(res.Skipped, prov.id+": "+reason)
			p.log("collect: cloud: %s is left out: %s", prov.id, reason)
		}
		var paths []string
		if prov.id == "azure" {
			paths = []string{p.cloudPath("azure", 1)}
		} else {
			for i := range urls {
				paths = append(paths, p.cloudPath(prov.id, i))
			}
		}
		allFresh := func(age time.Duration) bool {
			for _, path := range paths {
				if !p.fresh(path, age) {
					return false
				}
			}
			return len(paths) > 0
		}
		failed, budgetHit := false, false
		if !allFresh(cloudCheckEvery) {
			if bctx.Err() != nil {
				failed, budgetHit = true, true
			} else if prov.id == "azure" {
				if err := p.azureFile(bctx, client, urls); err != nil {
					failed = true
					budgetHit = bctx.Err() != nil && errors.Is(err, context.DeadlineExceeded)
					if fatalCloud(ctx, err) {
						return res, err
					}
				}
			} else {
				for i, u := range urls {
					_, err := fetchWithin(bctx, download.Capped(client, maxCloudFile), u, paths[i], p.now(), relayMaxAge, prov.id, p.log)
					if err != nil {
						failed = true
						budgetHit = bctx.Err() != nil && errors.Is(err, context.DeadlineExceeded)
						if fatalCloud(ctx, err) {
							return res, err
						}
						break
					}
				}
			}
			if failed && (budgetHit || bctx.Err() != nil) && ctx.Err() == nil && allFresh(relayMaxAge) {
				p.log("collect: cloud: %s: the time budget is spent, the saved copy stands in", prov.id)
				failed = false
			}
		}
		if failed {
			if budgetHit && ctx.Err() == nil {
				skip("time budget")
			} else {
				skip("fetch failed")
			}
			continue
		}
		set, err := parseCloudFiles(prov, paths)
		if err != nil {
			if ctx.Err() != nil {
				return res, ctx.Err()
			}
			if errors.Is(err, errNotCloudFile) || errors.Is(err, errCloudUnreadable) {
				for _, path := range paths {
					removeRelayCopy(path)
				}
				skip("not the file")
			} else {
				return res, err
			}
			continue
		}
		for _, c := range set.list {
			value := prov.id
			if c.region != "" {
				value += "/" + c.region
			}
			res.Rows = append(res.Rows, inputRow{prefix: c.prefix, kind: "cloud", value: value})
		}
		res.ByID[prov.id] = len(set.list)
		res.Regions[prov.id] = len(set.regions)
	}
	return res, nil
}

var errCloudUnreadable = errors.New("unreadable")

// parseCloudFiles opens the saved files and runs the provider's parser; a bad body or too few
// valid prefixes is errNotCloudFile, a failure to open our own file is returned as it is.
func parseCloudFiles(prov cloudProvider, paths []string) (*cloudSet, error) {
	var readers []io.Reader
	for _, path := range paths {
		f, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		readers = append(readers, f)
	}
	set, err := prov.parse(readers)
	if err != nil {
		return nil, fmt.Errorf("%w", errCloudUnreadable)
	}
	if len(set.list) < prov.min {
		return nil, errNotCloudFile
	}
	return set, nil
}

func fatalCloud(ctx context.Context, err error) bool {
	var le *localError
	return ctx.Err() != nil || errors.As(err, &le)
}

// azureFile finds the current Service Tags link on the download page and fetches that file. When
// the page or the link is not usable, a saved copy under the 7-day rule stands in. An error means
// no usable file.
func (p *Pipeline) azureFile(ctx context.Context, client *http.Client, urls []string) error {
	pageURL := azurePageURL
	if len(urls) > 0 {
		pageURL = urls[0]
	}
	page := p.cloudPath("azure", 0) + ".page"
	file := p.cloudPath("azure", 1)
	if _, err := fetchWithin(ctx, download.Capped(client, maxCloudPage), pageURL, page, p.now(), 0, "azure page", p.log); err == nil {
		defer removeRelayCopy(page)
		if data, err := os.ReadFile(page); err == nil {
			if link := azureLink.Find(data); link != nil {
				_, err := fetchWithin(ctx, download.Capped(client, maxCloudFile), string(link), file, p.now(), relayMaxAge, "azure", p.log)
				return err
			}
		}
	} else if fatalCloud(ctx, err) {
		return err
	}
	if p.fresh(file, relayMaxAge) {
		p.log("collect: cloud: azure: no link found, the saved copy stands in")
		return nil
	}
	return errors.New("no link")
}
