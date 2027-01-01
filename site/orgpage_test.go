package main

// An organization with one network has no page of its own: /asn-<slug>
// redirects to the network page and no page links it.

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"regexp"
	"strings"
	"testing"
	"time"
)

// Two organizations with one network (Solo Net, Lone Net) and one with two
// (Pair Net); they share a prefix, so the prefix page lists more than one.
func oneNetRows() []fixtureRow {
	row := func(asn int64, handle, org, slug string, v4 int64, prefixes ...string) fixtureRow {
		return fixtureRow{asn: asn, handle: handle, org: org, slug: slug, cc: "PT", v4: v4, country: "Portugal", v4Prefixes: prefixes}
	}
	return []fixtureRow{
		row(64500, "SOLO", "Solo Net", "solo-net", 512, "203.0.113.0/24"),
		row(64502, "LONE", "Lone Net", "lone-net", 300, "203.0.113.0/24", "203.0.113.128/25"),
		row(64510, "PAIR-1", "Pair Net", "pair-net", 200, "203.0.113.0/24"),
		row(64511, "PAIR-2", "Pair Net", "pair-net", 100, "198.51.100.0/24"),
	}
}

func TestOneNetworkOrgRedirects(t *testing.T) {
	s := netServer(t, oneNetRows())
	for _, p := range []string{"/asn-solo-net", "/asn-Solo-Net", "/asn-Solo%20Net", "/asn-SOLO---net-"} {
		for _, method := range []string{"GET", "HEAD"} {
			w := get(s, method, p)
			if w.Code != 301 || w.Header().Get("Location") != "/as64500" || w.Header().Get("Cache-Control") != edgeCache {
				t.Errorf("%s %s: %d %q %q", method, p, w.Code, w.Header().Get("Location"), w.Header().Get("Cache-Control"))
			}
		}
	}
	// The prefix list of the organization is not redirected.
	if w := get(s, "GET", "/asn-solo-net/prefixes.txt"); w.Code != 200 || w.Body.String() != "203.0.113.0/24\n" {
		t.Errorf("prefixes.txt: %d %q", w.Code, w.Body.String())
	}
	w := get(s, "GET", "/asn-pair-net")
	if w.Code != 200 || canonOf(w.Body.String()) != "https://openipdata.org/asn-pair-net" {
		t.Errorf("two networks: %d %q", w.Code, canonOf(w.Body.String()))
	}
	// The network's own page: the names, not linked.
	b := get(s, "GET", "/as64500").Body.String()
	for _, x := range []string{"<span>Organization</span><b>Solo Net</b>", "<span>Short name</span><b>SOLO</b>"} {
		if !strings.Contains(b, x) {
			t.Errorf("network page lacks %q", x)
		}
	}
}

func TestNoLinkToOneNetworkOrg(t *testing.T) {
	s := netServer(t, oneNetRows())
	orgURL := regexp.MustCompile(`/asn-([a-z0-9-]+)(/prefixes\.txt)?`)
	linked := map[string]bool{}
	check := func(what, body string) {
		for _, m := range orgURL.FindAllStringSubmatch(body, -1) {
			if m[1] != "pair-net" {
				t.Errorf("%s has %s", what, m[0])
			}
		}
		for _, n := range []string{"/as64500", "/as64502"} {
			if strings.Contains(body, n) {
				linked[n] = true
			}
		}
	}
	for _, p := range []string{"/top-asn-by-ip-address", "/top-asn-by-ipv6", "/top-organizations-by-ip-address", "/list-of-countries-by-ipv4-allocation",
		"/portugal-asn-list", "/as64500", "/as64502", "/as64510", "/asn-pair-net", "/prefix/203.0.113.0/24", "/prefix/203.0.113.128/25", "/?203.0.113.9", "/?q=net"} {
		w := get(s, "GET", p)
		if w.Code != 200 {
			t.Fatalf("%s: %d", p, w.Code)
		}
		check(p, w.Body.String())
	}
	visitor := fromPeer(s, "/", "127.0.0.1:1", "X-Real-IP", "203.0.113.9")
	check("visitor page", visitor.Body.String())
	for name, args := range map[string]string{"lookup_asn": `{"asn":64500}`, "search_networks": `{"query":"net"}`, "list_prefixes": `{"organization":"solo-net"}`} {
		b, err := json.Marshal(mcpSC(t, s, name, args))
		if err != nil {
			t.Fatal(err)
		}
		check("MCP "+name, string(b))
	}
	if got := mcpSC(t, s, "list_prefixes", `{"organization":"solo-net"}`)["url"]; got != "https://openipdata.org/as64500/prefixes.txt" {
		t.Errorf("list_prefixes url %v", got)
	}
	if got := s.orgLink(asnRecord{ASN: "64500"}); got != "/as64500" { // the organization link of the DNS resolver row
		t.Errorf("resolver link %q", got)
	}
	if w := get(s, "GET", "/?q=solo"); w.Code != 302 || w.Header().Get("Location") != "/as64500" {
		t.Errorf("one search result: %d %q", w.Code, w.Header().Get("Location"))
	}
	if len(linked) != 2 {
		t.Errorf("network pages linked: %v", linked)
	}
}

// A report stored before the change holds /asn-<slug> for the resolver and the
// slug of the network.
func TestStoredReportOneNetworkOrg(t *testing.T) {
	sn := &snapshot{IP: "203.0.113.9", Family: 4,
		Network:  netSnap{ASN: 64500, Handle: "SOLO", Slug: "solo-net", Name: "Solo Net"},
		Resolver: &resolverSnap{IP: "203.0.113.50", Name: "LONE", Org: "/asn-lone-net"}}
	links := func(s *server) string {
		var out []string
		for _, r := range s.reportPanel(sn, time.Now()).Rows {
			for _, p := range r.Parts {
				if p.Href != "" {
					out = append(out, fmt.Sprintf("%s %s=%s", r.K, p.Text, p.Href))
				}
			}
		}
		return strings.Join(out, ", ")
	}
	s := netServer(t, oneNetRows())
	s.public = func(netip.Addr) bool { return true }
	for _, x := range []string{"DNS resolver LONE=/as64502", "Organization Solo Net=/as64500"} {
		if got := links(s); !strings.Contains(got, x) {
			t.Errorf("links %q lack %q", got, x)
		}
	}
	// Without the ASN data nothing is known about the organization: the stored link stays.
	if got := links(fixtureServer(t)); !strings.Contains(got, "DNS resolver LONE=/asn-lone-net") {
		t.Errorf("without data: %q", got)
	}
}
