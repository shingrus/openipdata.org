package tor

import (
	"encoding/json"
	"fmt"
	"io"
	"net/netip"
	"time"

	"openipdata.org/hatchet/ipdata"
)

// List is the parsed relay list.
type List struct {
	Published time.Time
	// Relays counts the relays with at least one valid address.
	Relays int
	// Addrs maps each public address to whether it is an exit. Each address is there once.
	Addrs map[netip.Addr]bool
	// Bad counts address items that did not parse or are not public.
	Bad int
}

type relayEntry struct {
	OR    []string `json:"or_addresses"`
	Exit  []string `json:"exit_addresses"`
	Flags []string `json:"flags"`
}

const publishedLayout = "2006-01-02 15:04:05"

func unusable(why string) error { return fmt.Errorf("%w: %s", ErrUnusable, why) }

// parseList reads the Onionoo answer as a stream. The file is untrusted: more than maxRelays
// entries, a damaged document, a bad or future list time, or fewer than minRelays relays with a
// valid address make it unusable. now is only used to judge the list time.
func parseList(r io.Reader, now time.Time) (*List, error) {
	dec := json.NewDecoder(r)
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, unusable("not a JSON object")
	}
	list := &List{Addrs: map[netip.Addr]bool{}}
	var published string
	entries := 0
	for dec.More() {
		keyTok, err := dec.Token()
		key, ok := keyTok.(string)
		if err != nil || !ok {
			return nil, unusable("damaged JSON")
		}
		switch key {
		case "relays_published":
			if err := dec.Decode(&published); err != nil {
				return nil, unusable("bad list time")
			}
		case "relays":
			tok, err := dec.Token()
			if err != nil {
				return nil, unusable("damaged JSON")
			}
			if tok == nil { // "relays": null
				continue
			}
			if tok != json.Delim('[') {
				return nil, unusable("relays is not a list")
			}
			for dec.More() {
				if entries == maxRelays {
					return nil, unusable("too many entries")
				}
				entries++
				var rel relayEntry
				if err := dec.Decode(&rel); err != nil {
					return nil, unusable("damaged relay entry")
				}
				list.add(rel)
			}
			if _, err := dec.Token(); err != nil {
				return nil, unusable("damaged JSON")
			}
		default:
			var skip json.RawMessage
			if err := dec.Decode(&skip); err != nil {
				return nil, unusable("damaged JSON")
			}
		}
	}
	if _, err := dec.Token(); err != nil {
		return nil, unusable("damaged JSON")
	}

	t, err := time.ParseInLocation(publishedLayout, published, time.UTC)
	if err != nil {
		return nil, unusable("bad list time")
	}
	if t.After(now.Add(maxFuture)) {
		return nil, unusable("list time in the future")
	}
	list.Published = t
	if list.Relays < minRelays {
		return nil, unusable("too few relays")
	}
	return list, nil
}

// add records the addresses of one relay: an address is an exit when the relay has the Exit flag
// or the address is in exit_addresses.
func (l *List) add(rel relayEntry) {
	exitFlag := false
	for _, f := range rel.Flags {
		if f == "Exit" {
			exitFlag = true
		}
	}
	valid := 0
	put := func(addr netip.Addr, exit bool) {
		addr = addr.Unmap().WithZone("")
		if !ipdata.PublicAddr(addr) {
			l.Bad++
			return
		}
		valid++
		l.Addrs[addr] = l.Addrs[addr] || exit
	}
	for _, s := range rel.OR {
		ap, err := netip.ParseAddrPort(s)
		if err != nil {
			l.Bad++
			continue
		}
		put(ap.Addr(), exitFlag)
	}
	for _, s := range rel.Exit {
		addr, err := netip.ParseAddr(s)
		if err != nil {
			l.Bad++
			continue
		}
		put(addr, true)
	}
	if valid > 0 {
		l.Relays++
	}
}
