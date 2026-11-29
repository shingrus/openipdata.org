package ipsum

import (
	"bufio"
	"fmt"
	"io"
	"net/netip"
	"strconv"
	"strings"

	"openipdata.org/hatchet/ipdata"
)

const (
	maxLine  = 128
	maxLines = 1000000
)

// List is the parsed file.
type List struct {
	// Addrs maps each public IPv4 address with minLists or more lists to its count.
	Addrs map[netip.Addr]int
	// BelowMin counts valid addresses with fewer lists (not kept, not bad).
	BelowMin int
	// Bad counts lines by reason: too_long, fields, address, count, not_public, not_ipv4.
	Bad map[string]int
}

func unusable(why string) error { return fmt.Errorf("%w: %s", ErrUnusable, why) }

// parseList reads the file as a stream. Lines starting with # and blank lines are skipped; a
// data line is an address, white space and the number of blocklists. Anything else is bad and
// counted by reason, never echoed. An address must be public IPv4; a count must be 1 to maxLists.
// More than maxLines lines, or fewer than minAddrs addresses with minLists or more, is
// ErrUnusable. A repeated address keeps its highest count.
func parseList(r io.Reader) (*List, error) {
	l := &List{Addrs: map[netip.Addr]int{}, Bad: map[string]int{}}
	br := bufio.NewReaderSize(r, 4096)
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
			return l, unusable("too many lines")
		}
		if tooLong {
			l.Bad["too_long"]++
		} else if text := strings.TrimSpace(string(line)); text != "" && text[0] != '#' {
			l.add(text)
		}
		if err == io.EOF {
			break
		}
	}
	if len(l.Addrs) < minAddrs {
		return l, unusable("too few addresses")
	}
	return l, nil
}

func (l *List) add(text string) {
	f := strings.Fields(text)
	if len(f) != 2 {
		l.Bad["fields"]++
		return
	}
	addr, err := netip.ParseAddr(f[0])
	if err != nil || addr.Zone() != "" {
		l.Bad["address"]++
		return
	}
	n, err := strconv.Atoi(f[1])
	if err != nil || n < 1 || n > maxLists {
		l.Bad["count"]++
		return
	}
	addr = addr.Unmap()
	switch {
	case !addr.Is4():
		l.Bad["not_ipv4"]++
	case !ipdata.PublicAddr(addr):
		l.Bad["not_public"]++
	case n < minLists:
		l.BelowMin++
	default:
		if n > l.Addrs[addr] {
			l.Addrs[addr] = n
		}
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
