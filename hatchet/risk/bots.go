package risk

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"html"
	"io"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"time"

	"openipdata.org/hatchet/download"
	"openipdata.org/hatchet/ipdata"
)

// Known bots: the address ranges that verified crawlers and fetchers publish themselves. A known
// bot is not a risk: the builder keeps its slug and kind and drops the hosting and unannounced
// reasons of the record. Every file is untrusted.

const (
	maxBotFile      = 4 << 20
	maxBotPrefixes  = 50000
	botFetchTimeout = 60 * time.Second
	botBudget       = 5 * time.Minute // all bot fetches together
	botCheckEvery   = 12 * time.Hour  // a file confirmed this recently is not fetched again
	botMaxAge       = 72 * time.Hour  // a saved copy this young stands in for a failed or bad fetch
)

// botSource is one published range file. kind is crawler or user (a fetch a person triggered).
type botSource struct {
	slug, kind, url string
	html            bool // the JSON is embedded in a page (see parseBotPage)
}

// botSources is the fixed list; the builder keeps a copy of the slugs and kinds
// (mmdbbuilder riskBots) and the site of the slugs, kinds and display names; tests pin them.
var botSources = []botSource{
	{"googlebot", "crawler", "https://developers.google.com/search/apis/ipranges/googlebot.json", false},
	{"google-special", "crawler", "https://developers.google.com/search/apis/ipranges/special-crawlers.json", false},
	{"google-fetcher", "user", "https://developers.google.com/search/apis/ipranges/user-triggered-fetchers-google.json", false},
	{"bingbot", "crawler", "https://www.bing.com/toolbox/bingbot.json", false},
	{"gptbot", "crawler", "https://openai.com/gptbot.json", false},
	{"oai-searchbot", "crawler", "https://openai.com/searchbot.json", false},
	{"oai-adsbot", "crawler", "https://openai.com/adsbot.json", false},
	{"chatgpt-user", "user", "https://openai.com/chatgpt-user.json", false},
	{"applebot", "crawler", "https://search.developer.apple.com/applebot.json", false},
	{"perplexitybot", "crawler", "https://www.perplexity.ai/perplexitybot.json", false},
	{"perplexity-user", "user", "https://www.perplexity.ai/perplexity-user.json", false},
	{"duckduckbot", "crawler", "https://duckduckgo.com/duckduckbot.json", false},
	{"claudebot", "crawler", "https://claude.com/crawling/bots.json", false},
	{"ccbot", "crawler", "https://index.commoncrawl.org/ccbot.json", false},
	{"ahrefsbot", "crawler", "https://api.ahrefs.com/v3/public/crawler-ip-ranges", false},
	{"mojeekbot", "crawler", "https://www.mojeek.com/mojeekbot.json", false},
	{"seznambot", "crawler", "https://search.seznam.cz/ipranges/seznambot.json", false},
	{"yahoo-crawler", "crawler", "https://s.yimg.com/bo/crawling/ipranges/common-crawlers.json", false},
	{"mistralai-index", "crawler", "https://mistral.ai/mistralai-index-ips.json", false},
	{"mistralai-user", "user", "https://mistral.ai/mistralai-user-ips.json", false},
	{"amazonbot", "crawler", "https://developer.amazon.com/amazonbot/ip-addresses/", true},
	{"amzn-user", "user", "https://developer.amazon.com/amazonbot/live-ip-addresses/", true},
	{"amzn-searchbot", "crawler", "https://developer.amazon.com/amazonbot/searchbot-ip-addresses/", true},
}

var errNotBotFile = errors.New("not the bot's file")

// botSet holds the valid prefixes of one file, each once.
type botSet struct {
	seen map[netip.Prefix]bool
	list []netip.Prefix
	bad  int
}

// add checks one range: masked, public in whole, IPv4 /16 to /32 or IPv6 /32 to /128. A plain
// address is its own /32 or /128.
func (s *botSet) add(text string, addr bool) {
	var p netip.Prefix
	if addr {
		a, err := netip.ParseAddr(text)
		if err != nil {
			s.bad++
			return
		}
		p = netip.PrefixFrom(a, a.BitLen())
	} else {
		var err error
		if p, err = netip.ParsePrefix(text); err != nil {
			s.bad++
			return
		}
	}
	lo := 16
	if p.Addr().Is6() {
		lo = 32
	}
	if p != p.Masked() || p.Addr().Is4In6() || p.Bits() < lo || !ipdata.PublicPrefix(p) {
		s.bad++
		return
	}
	if !s.seen[p] {
		s.seen[p] = true
		s.list = append(s.list, p)
	}
}

// parseBotFile reads `{"prefixes":[{"ipv4Prefix"|"ipv6Prefix"}]}` (the format of every source but
// Ahrefs' older one, `{"ips":[{"ip_address"}]}`, which is read too). More than maxBotPrefixes
// entries, a wrong JSON type, or no valid prefix is errNotBotFile or the decoder's error.
func parseBotFile(r io.Reader) (*botSet, error) {
	var d struct {
		Prefixes []struct {
			V4 string `json:"ipv4Prefix"`
			V6 string `json:"ipv6Prefix"`
			IP string `json:"ip_prefix"`
		} `json:"prefixes"`
		IPs []struct {
			IP string `json:"ip_address"`
		} `json:"ips"`
	}
	if err := json.NewDecoder(io.LimitReader(r, maxBotFile+1)).Decode(&d); err != nil {
		return nil, err
	}
	if len(d.Prefixes)+len(d.IPs) > maxBotPrefixes {
		return nil, errNotBotFile
	}
	s := &botSet{seen: map[netip.Prefix]bool{}}
	for _, e := range d.Prefixes {
		for _, v := range []string{e.V4, e.V6, e.IP} {
			if v != "" {
				s.add(v, !strings.Contains(v, "/")) // Amazon's pages give a bare address
			}
		}
	}
	for _, e := range d.IPs {
		s.add(e.IP, true)
	}
	if len(s.list) == 0 {
		return nil, errNotBotFile
	}
	return s, nil
}

const botPageMarker = `<code class="container">`

// parseBotPage reads a page that holds the JSON once as text inside <code class="container">
// (Amazon's): the text up to the next </code>, HTML-unescaped, goes to parseBotFile. No marker,
// no closing tag or a bad JSON is errNotBotFile or the decoder's error.
func parseBotPage(r io.Reader) (*botSet, error) {
	b, err := io.ReadAll(io.LimitReader(r, maxBotFile+1))
	if err != nil {
		return nil, err
	}
	text := string(b)
	_, rest, ok := strings.Cut(text, botPageMarker)
	if !ok {
		return nil, errNotBotFile
	}
	body, _, ok := strings.Cut(rest, "</code>")
	if !ok {
		return nil, errNotBotFile
	}
	return parseBotFile(strings.NewReader(html.UnescapeString(body)))
}

// botResult is what the sources gave.
type botResult struct {
	Rows    []inputRow
	BySlug  map[string]int
	LeftOut []string // slugs not used this run
	Bad     int      // entries that were not valid prefixes, over the used files
}

func (p *Pipeline) botPath(slug string) string {
	return filepath.Join(p.dir(), "downloads", "bot-"+slug+".json")
}

// readBots fetches and parses every source. A problem with one only leaves it out (one warning);
// only cancellation and local file errors are returned. A file confirmed within 12 hours is not
// fetched again. A failed fetch, or a file that has no prefix or fewer than half the prefixes of
// the saved copy, falls back to the saved copy while it was confirmed less than 3 days ago.
func (p *Pipeline) readBots(ctx context.Context) (botResult, error) {
	res := botResult{BySlug: map[string]int{}}
	if err := os.MkdirAll(filepath.Join(p.dir(), "downloads"), 0o750); err != nil {
		return res, err
	}
	base := p.Client
	if base == nil {
		base = &http.Client{}
	}
	c := *base
	c.Timeout = botFetchTimeout
	client := download.Capped(&c, maxBotFile)
	budget := p.BotBudget
	if budget == 0 {
		budget = botBudget
	}
	bctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	for _, src := range botSources {
		url := src.url
		if p.BotURLs != nil {
			var ok bool
			if url, ok = p.BotURLs[src.slug]; !ok {
				continue
			}
		}
		set, reason, err := p.readBot(ctx, bctx, client, src, url)
		if err != nil {
			return res, err
		}
		if set == nil {
			res.LeftOut = append(res.LeftOut, src.slug)
			p.log("collect: bots: %s is left out: %s", src.slug, reason)
			continue
		}
		for _, pf := range set.list {
			res.Rows = append(res.Rows, inputRow{prefix: pf, kind: "bot", value: src.slug})
		}
		res.BySlug[src.slug] = len(set.list)
		res.Bad += set.bad
	}
	return res, nil
}

// readBot returns the prefixes of one source, or nil and a fixed reason.
func (p *Pipeline) readBot(ctx, bctx context.Context, client *http.Client, src botSource, url string) (*botSet, string, error) {
	slug := src.slug
	path := p.botPath(slug)
	if p.fresh(path, botCheckEvery) {
		return p.parseSaved(path, src.html)
	}
	// What the saved copy was, to put it back when the new file is not usable.
	old, _ := os.ReadFile(path)
	oldEtag, _ := os.ReadFile(path + ".etag")
	var oldTime, oldStamp time.Time
	if info, err := os.Stat(path); err == nil {
		oldTime = info.ModTime()
	}
	if info, err := os.Stat(path + ".checked"); err == nil {
		oldStamp = info.ModTime()
	}
	var oldN int
	if len(old) > 0 {
		if s, err := parseBotAs(bytes.NewReader(old), src.html); err == nil {
			oldN = len(s.list)
		}
	}
	if bctx.Err() != nil {
		return p.botSavedOrOut(ctx, src, path, "time budget")
	}
	status, err := fetchWithin(bctx, client, url, path, p.now(), botMaxAge, "bot "+slug, p.log)
	if err != nil {
		if fatalCloud(ctx, err) {
			return nil, "", err
		}
		if bctx.Err() != nil {
			return p.botSavedOrOut(ctx, src, path, "time budget")
		}
		return nil, "fetch failed", nil
	}
	set, perr := p.readSet(path, src.html)
	if perr != nil && !errors.Is(perr, errNotBotFile) && !isDecode(perr) {
		return nil, "", perr // our own file could not be opened
	}
	if perr == nil && (oldN == 0 || len(set.list)*2 >= oldN || p.now().Sub(oldStamp) >= botMaxAge) {
		// a list that shrank is used once the saved copy is too old to stand in
		// (with a young copy it is put back below)
		return set, "", nil
	}
	// The new file is not usable (no prefix, too few, or not the file).
	if status != download.Downloaded {
		removeRelayCopy(path)
		return nil, "not the file", nil
	}
	if oldN > 0 {
		if err := restoreBotCopy(path, old, oldEtag, oldTime, oldStamp); err != nil {
			return nil, "", &localError{err}
		}
		if p.now().Sub(oldStamp) < botMaxAge {
			p.log("collect: bots: %s: the new file is not usable, the saved copy stands in", slug)
			return p.parseSaved(path, src.html)
		}
		return nil, "not the file", nil
	}
	removeRelayCopy(path)
	return nil, "not the file", nil
}

// botSavedOrOut uses the saved copy while it was confirmed within botMaxAge, else leaves the source out.
func (p *Pipeline) botSavedOrOut(ctx context.Context, src botSource, path, reason string) (*botSet, string, error) {
	if ctx.Err() != nil {
		return nil, "", ctx.Err()
	}
	if p.fresh(path, botMaxAge) {
		p.log("collect: bots: %s: the time budget is spent, a saved copy stands in", src.slug)
		return p.parseSaved(path, src.html)
	}
	return nil, reason, nil
}

// parseSaved parses a copy already on disk.
func (p *Pipeline) parseSaved(path string, page bool) (*botSet, string, error) {
	set, err := p.readSet(path, page)
	switch {
	case err == nil:
		return set, "", nil
	case errors.Is(err, errNotBotFile) || isDecode(err):
		removeRelayCopy(path)
		return nil, "not the file", nil
	}
	return nil, "", err
}

// parseBotAs parses a file as JSON or, with page set, as a page that embeds it.
func parseBotAs(r io.Reader, page bool) (*botSet, error) {
	if page {
		return parseBotPage(r)
	}
	return parseBotFile(r)
}

func (p *Pipeline) readSet(path string, page bool) (*botSet, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return parseBotAs(f, page)
}

// isDecode reports a JSON syntax or type error (a bad body, not a local failure).
func isDecode(err error) bool {
	var se *json.SyntaxError
	var te *json.UnmarshalTypeError
	return errors.As(err, &se) || errors.As(err, &te) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF)
}

// restoreBotCopy puts the saved copy, its ETag and its times back.
func restoreBotCopy(path string, data, etag []byte, modTime, stamp time.Time) error {
	tmp := path + ".restore"
	if err := os.WriteFile(tmp, data, 0o640); err != nil {
		return err
	}
	defer os.Remove(tmp)
	if !modTime.IsZero() {
		os.Chtimes(tmp, modTime, modTime)
	}
	os.Remove(path + ".etag")
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	if len(etag) > 0 {
		if err := os.WriteFile(path+".etag", etag, 0o640); err != nil {
			return err
		}
	}
	if stamp.IsZero() {
		os.Remove(path + ".checked")
		return nil
	}
	return os.Chtimes(path+".checked", stamp, stamp)
}
