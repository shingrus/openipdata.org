package proxies

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strconv"
	"strings"

	"openipdata.org/hatchet/ipdata"
)

const (
	maxLine  = 512
	maxLines = 300000
)

// errNotList is returned for a file that is not the list it should be (too many lines, or the
// header of a CSV list is missing). A retry would read the same file, so its saved copy is removed.
var errNotList = errors.New("not the list")

// List is the parsed file.
type List struct {
	// Addrs holds each public IPv4 address of the file.
	Addrs map[netip.Addr]struct{}
	// Bad counts lines by reason: too_long, format, scheme, host, port, not_ipv4, not_public.
	Bad map[string]int
}

// csvHeader is the first field of the header line of the CSV list.
const csvHeader = "proxy exit ip"

// schemes are the proxy kinds the URL list writes before the address.
var schemes = map[string]bool{"http": true, "https": true, "socks4": true, "socks5": true}

// parseList reads one file as a stream. Blank lines and lines starting with # are skipped. In the
// CSV format the first other line must be the header; every line after it is "ip" or "ip,comment".
// Anything else is bad and counted by reason, never echoed. More than maxLines lines, or no header
// in a CSV file, is errNotList.
func parseList(r io.Reader, format int) (*List, error) {
	l := &List{Addrs: map[netip.Addr]struct{}{}, Bad: map[string]int{}}
	br := bufio.NewReaderSize(r, 4096)
	header := format != formatCSV // true once the CSV header was seen (always for the others)
	for lines := 0; ; {
		line, tooLong, err := readLine(br)
		if err != nil && err != io.EOF {
			return l, err
		}
		if len(line) == 0 && !tooLong && err == io.EOF {
			break
		}
		lines++
		if lines > maxLines {
			return l, fmt.Errorf("%w: too many lines", errNotList)
		}
		text := strings.TrimSpace(string(line))
		if lines == 1 {
			// a byte order mark before the first line
			text = strings.TrimPrefix(text, "\ufeff")
		}
		switch {
		case tooLong:
			l.Bad["too_long"]++
		case text == "" || text[0] == '#':
		case !header:
			first, _, _ := strings.Cut(text, ",")
			if !strings.EqualFold(strings.TrimSpace(first), csvHeader) {
				return l, fmt.Errorf("%w: no header", errNotList)
			}
			header = true
		default:
			l.add(text, format)
		}
		if err == io.EOF {
			break
		}
	}
	if !header {
		return l, fmt.Errorf("%w: no header", errNotList)
	}
	return l, nil
}

func (l *List) add(text string, format int) {
	var host string
	switch format {
	case formatCSV:
		first, _, _ := strings.Cut(text, ",")
		host = strings.TrimSpace(first)
	default:
		if format == formatURL {
			scheme, rest, ok := strings.Cut(text, "://")
			if !ok || !schemes[strings.ToLower(scheme)] {
				l.Bad["scheme"]++
				return
			}
			text = rest
		}
		h, port, err := net.SplitHostPort(text)
		if err != nil {
			l.Bad["format"]++
			return
		}
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
			l.Bad["port"]++
			return
		}
		host = h
	}
	addr, err := netip.ParseAddr(host)
	if err != nil || addr.Zone() != "" {
		l.Bad["host"]++
		return
	}
	addr = addr.Unmap()
	switch {
	case !addr.Is4():
		l.Bad["not_ipv4"]++
	case !ipdata.PublicAddr(addr):
		l.Bad["not_public"]++
	default:
		l.Addrs[addr] = struct{}{}
	}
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
