package main

import (
	"net/netip"
	"path/filepath"
)

// kosovoPrefixes is the fixed table of the -kosovo rule. RIPE labels the networks of these
// holders AL (Albania); ISO 3166 has no code for Kosovo, and XK is the user-assigned code used
// everywhere (validCountries accepts it). The holders' RIPE organisation objects give an address
// in Kosovo. 27 holders, 53 IPv4 prefixes (178,624 addresses), read 2026-12-04 from the RIPE
// inetnum dump (org: attribute) and one whois query per organisation. A hosting company with a
// Kosovo address whose networks are used in Albania is left out on purpose. A change to the table
// needs a new measurement.
var kosovoPrefixes = mustPrefixes([]string{
	"5.206.232.0/21",   // TelKos L.L.C
	"36.255.120.0/22",  // RS Computers L.L.C
	"37.26.64.0/21",    // TelKos L.L.C
	"37.35.64.0/21",    // ARTMOTION SH.P.K.
	"46.19.224.0/21",   // Kujtesa Net Sh.p.k.
	"46.99.0.0/16",     // IPKO Telecommunications LLC
	"77.83.120.0/22",   // FiberConn (SH.P.K)
	"77.247.248.0/21",  // DOTNET SH.P.K
	"80.80.160.0/20",   // IPKO Telecommunications LLC
	"82.114.64.0/19",   // Kujtesa Net Sh.p.k.
	"84.22.32.0/19",    // ARTMOTION SH.P.K.
	"87.238.208.0/21",  // TelKos L.L.C
	"91.187.96.0/19",   // IPKO Telecommunications LLC
	"91.239.145.0/24",  // Ministry of Internal Affairs (Kosovo)
	"93.115.6.0/24",    // Negenet shpk
	"93.115.108.0/24",  // Negenet shpk
	"94.100.48.0/20",   // TEL COMMUNICATIONS L.L.C.
	"95.86.40.0/22",    // TelKos L.L.C
	"95.86.56.0/22",    // TelKos L.L.C
	"135.136.25.0/25",  // M247 Europe - Kosovo
	"147.78.160.0/22",  // TelKos L.L.C
	"178.132.216.0/21", // Kujtesa Net Sh.p.k.
	"178.175.0.0/17",   // Telekomi i Kosoves SH.A.
	"185.24.32.0/22",   // COMNET Sh.p.k
	"185.47.188.0/22",  // Telekomi i Kosoves SH.A.
	"185.67.176.0/22",  // Kujtesa Net Sh.p.k.
	"185.77.20.0/24",   // Arben Smani trading as OPENTEL
	"185.78.224.0/22",  // IPKO Telecommunications LLC
	"185.114.112.0/22", // "ProCredit Bank" Sh.a
	"185.144.112.0/24", // One Network L.L.C
	"185.171.60.0/22",  // TelKos L.L.C
	"185.173.204.0/22", // ARTMOTION SH.P.K.
	"185.174.208.0/22", // TelKos L.L.C
	"185.177.28.0/22",  // DOTNET SH.P.K
	"185.179.28.0/22",  // TelKos L.L.C
	"185.182.158.0/24", // Ministry of Economy of Republic of Kosovo
	"185.184.217.0/24", // INFOGIS SH.P.K.
	"185.186.80.0/22",  // TelKos L.L.C
	"185.188.248.0/24", // Kujtim Leku trading as N.T.SH. "SKY - NET"
	"185.190.132.0/22", // Kujtesa Net Sh.p.k.
	"185.191.164.0/22", // TelKos L.L.C
	"185.205.168.0/22", // Raiffeisen Bank Kosovo JSC
	"185.216.15.0/24",  // Kolegji Nderkombetar per Biznes dhe Teknologji - UBT SH.P.K
	"185.222.138.0/24", // Max tv SH. P. K
	"185.248.172.0/22", // IPKO Telecommunications LLC
	"185.254.116.0/23", // OPTIMUM Telecommunications LLC
	"193.163.91.0/24",  // Edu Invest SH.P.K.
	"193.176.125.0/24", // Max tv SH. P. K
	"194.32.121.0/24",  // ATM Fiber SH.P.K
	"194.117.55.64/26", // ARKEP
	"195.200.234.0/24", // One Network L.L.C
	"212.6.49.0/24",    // Tech Expert SH.P.K
	"213.163.96.0/19",  // Telekomi i Kosoves SH.A.
})

func mustPrefixes(list []string) []netip.Prefix {
	out := make([]netip.Prefix, len(list))
	for i, s := range list {
		out[i] = netip.MustParsePrefix(s)
	}
	return out
}

// kosovoOn is the value of -kosovo, set by main. It is a package variable because buildGeoNames
// has many callers (like rttMoveKm).
var kosovoOn bool

// kosovoKeepsOwn are the layer files that are operators' own statements: their rows keep their
// own country.
var kosovoKeepsOwn = map[string]bool{
	"70-geofeeds.csv.gz":        true,
	"39-github-geofeeds.csv.gz": true,
	"38-asn-geofeed.csv.gz":     true,
	"68-cloud-regions.csv.gz":   true,
}

// kosovoMoves reports whether a row (country after the territory step, parsed prefix, layer file
// path) is relabelled XK: IPv4, country AL, lying entirely inside one table prefix, and not in an
// operator-statement layer. A broader row is never changed.
func kosovoMoves(code string, p netip.Prefix, path string) bool {
	if !kosovoOn || code != "AL" || !p.Addr().Is4() || kosovoKeepsOwn[filepath.Base(path)] {
		return false
	}
	for _, t := range kosovoPrefixes {
		if t.Bits() <= p.Bits() && t.Contains(p.Addr()) {
			return true
		}
	}
	return false
}

// kosovoCity returns the city and region a relabelled row keeps: the city only when GeoNames
// places it in XK (after the same name cleanup as the build), else both are empty (RIPE's
// placeholder location of these holders decodes to a city in Albania).
func kosovoCity(index geoNames, cleaner *cityCleaner, city, region string) (string, string) {
	if index != nil {
		c := city
		if cleaner != nil {
			c, _ = cleaner.clean("XK", c)
		}
		if c = cleanCity(c); c != "" {
			if _, ok := index.place("XK", c); ok {
				return city, region
			}
		}
	}
	return "", ""
}
