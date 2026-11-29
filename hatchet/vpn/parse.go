package vpn

import (
	"bufio"
	"errors"
	"io"
	"net/netip"
	"sort"
	"strings"
	"time"

	"openipdata.org/hatchet/ipdata"
)

const (
	maxLine  = 256
	maxLines = 200000
)

// errNotList is returned for a file that is not a list: too many lines, no valid line, or (for
// the X4BNet IPv4 file) too few prefixes.
var errNotList = errors.New("not a VPN list")

// prefixKey is one row: a masked public prefix and the provider slug (empty for X4BNet). seen is
// the seen time of the row (set by read; zero = the run time).
type prefixKey struct {
	prefix   netip.Prefix
	provider string
	seen     time.Time
}

// addresses4 is the number of IPv4 addresses the prefixes cover.
func (l loaded) addresses4() int {
	n := 0
	for _, k := range l.prefixes {
		if k.prefix.Addr().Is4() {
			n += 1 << (32 - k.prefix.Bits())
		}
	}
	return n
}

// parseList reads a list as a stream: one address or CIDR per line; blank lines and lines
// starting with # are skipped; a line over maxLine bytes is bad. A prefix is masked, must be
// public in whole and have a length of IPv4 /12 to /32 or IPv6 /24 to /128 (a bare address is a
// /32 or /128); anything else is bad and counted by reason, never echoed. Each prefix is returned
// once, sorted. More than maxLines lines, or no valid line, is errNotList.
func parseList(r io.Reader, provider string) ([]prefixKey, map[string]int, error) {
	bad := map[string]int{}
	br := bufio.NewReaderSize(r, 4096)
	seen := map[netip.Prefix]bool{}
	var out []prefixKey
	for lines := 0; ; {
		line, tooLong, rerr := readLine(br)
		if rerr != nil && rerr != io.EOF {
			return nil, bad, rerr
		}
		if len(line) == 0 && !tooLong && rerr == io.EOF {
			break
		}
		lines++
		if lines > maxLines {
			return nil, bad, errNotList
		}
		if tooLong {
			bad["too_long"]++
		} else if text := strings.TrimSpace(string(line)); text != "" && text[0] != '#' {
			p, reason := parsePrefix(text)
			switch {
			case reason != "":
				bad[reason]++
			case !seen[p]:
				seen[p] = true
				out = append(out, prefixKey{prefix: p, provider: provider})
			}
		}
		if rerr == io.EOF {
			break
		}
	}
	if len(out) == 0 {
		return nil, bad, errNotList
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i].prefix, out[j].prefix
		if c := a.Addr().Compare(b.Addr()); c != 0 {
			return c < 0
		}
		return a.Bits() < b.Bits()
	})
	return out, bad, nil
}

// readLine reads one line of at most maxLine bytes. A longer line is read to its end and
// reported as tooLong with no content.
func readLine(br *bufio.Reader) (line []byte, tooLong bool, err error) {
	for {
		chunk, rerr := br.ReadSlice('\n')
		if tooLong || len(line)+len(chunk) > maxLine {
			tooLong = true
			line = nil
		} else {
			line = append(line, chunk...)
		}
		if rerr == bufio.ErrBufferFull {
			continue
		}
		return line, tooLong, rerr
	}
}

func parsePrefix(text string) (netip.Prefix, string) {
	var p netip.Prefix
	if strings.Contains(text, "/") {
		var err error
		if p, err = netip.ParsePrefix(text); err != nil {
			return p, "unparsable"
		}
	} else {
		a, err := netip.ParseAddr(text)
		if err != nil {
			return p, "unparsable"
		}
		p = netip.PrefixFrom(a, a.BitLen())
	}
	if p.Addr().Is4In6() || p.Addr().Zone() != "" {
		return p, "unparsable"
	}
	p = p.Masked()
	lo, hi := 12, 32
	if p.Addr().Is6() {
		lo, hi = 24, 128
	}
	if p.Bits() < lo || p.Bits() > hi {
		return p, "length"
	}
	if !ipdata.PublicPrefix(p) {
		return p, "not_public"
	}
	return p, ""
}
