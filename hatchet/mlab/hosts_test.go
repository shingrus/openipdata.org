package mlab

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const airportsHeader = "id,ident,type,name,latitude_deg,longitude_deg,elevation_ft,continent,iso_country,iso_region,municipality,scheduled_service,gps_code,iata_code\n"

// airRow is one line of airports.csv.
func airRow(typ string, lat, lon any, country, muni, sched, iata string) string {
	return fmt.Sprintf("1,X,%s,Name,%v,%v,0,EU,%s,%s-X,%s,%s,,%s\n", typ, lat, lon, country, country, muni, sched, iata)
}

// gnAt is a line of cities1000.txt with a position and a population.
func gnAt(id int, name, ascii, country string, lat, lon float64, pop int) string {
	return fmt.Sprintf("%d\t%s\t%s\t\t%v\t%v\tP\tPPL\t%s\t\t00\t\t\t\t%d", id, name, ascii, lat, lon, country, pop)
}

type hostEnv struct {
	*siteEnv
	airSrv    *httptest.Server
	airBody   string
	airStatus int
	airHits   int
}

func newHostEnv(t *testing.T) *hostEnv {
	t.Helper()
	h := &hostEnv{siteEnv: newSiteEnv(t), airStatus: 200}
	h.body = geoNamesZip(t,
		gnAt(10, "Chicago", "Chicago", "US", 41.88, -87.63, 2700000),
		gnAt(11, "Atlanta", "Atlanta", "US", 33.75, -84.39, 500000),
		gnAt(12, "Berlin", "Berlin", "DE", 52.52, 13.40, 3600000),
		gnAt(13, "Amsterdam", "Amsterdam", "NL", 52.37, 4.89, 800000),
		gnAt(14, "Rio de Janeiro", "Rio de Janeiro", "BR", -22.9, -43.2, 6000000),
		gnAt(20, "Bigtown", "Bigtown", "FR", 10.10, 10.10, 5000),
		gnAt(21, "Bigger Town", "Biggertown", "FR", 10.20, 10.10, 9000),
		gnAt(22, "Faraway", "Faraway", "FR", 11.0, 11.0, 1000000),
		gnAt(31, "Alpha", "Alpha", "FR", 20.0, 20.0, 7000),
		gnAt(30, "Bravo", "Bravo", "FR", 20.01, 20.0, 7000),
		gnAt(40, "Wrongland", "Wrongland", "DE", 10.1, 10.1, 99999999),
	)
	h.airBody = airportsHeader +
		airRow("small_airport", 41.9, -87.9, "US", "Elsewhere", "no", "ORD") +
		airRow("large_airport", 41.97, -87.9, "US", "Chicago", "yes", "ORD") +
		airRow("medium_airport", 33.64, -84.43, "US", "Atlanta", "yes", "ATL") +
		airRow("large_airport", 52.31, 4.76, "NL", "Amsterdam", "yes", "AMS") +
		airRow("large_airport", -22.8, -43.25, "BR", "Rio De Janeiro", "yes", "RIO") +
		airRow("large_airport", 10.15, 10.10, "FR", "Smallville", "yes", "SML") + // not in GeoNames: the nearest place
		airRow("large_airport", 20.005, 20.0, "FR", "Nowhere", "yes", "FRA") + // two places tie
		airRow("large_airport", 50.0, 50.0, "DE", "Nothing", "yes", "NON") // no place within 40 km
	h.airSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.airHits++
		if h.airStatus != 200 {
			http.Error(w, "no", h.airStatus)
			return
		}
		w.Write([]byte(h.airBody))
	}))
	t.Cleanup(h.airSrv.Close)
	h.p.airURL = h.airSrv.URL
	return h
}

const hostMixedRows = "" +
	"20.1.1,ORD123456,US,Zzyzx,2,1,2.0\n" + // wrong label: placed at the airport's municipality
	"20.1.2,sml1916,DE,Wrongplace,2,1,2.0\n" + // municipality unknown: the most populous place within 40 km
	"20.1.3,\"FRA396982 \",DE,Berlin,2,1,2.0\n" + // two places tie: the smaller id; case and space
	"20.1.4,non12345,US,Chicago,2,1,2.0\n" + // no place within 40 km: dropped
	"20.1.5,zzz1234,US,Chicago,2,1,2.0\n" + // unknown code: dropped
	"20.1.6,rio99999,US,Chicago,2,1,2.0\n" + // written as the airport table has it
	"20.2.1,lga03,US,Chicago,2,1,3.0\n" +
	"20.2.2,ams10a,NL,Amsterdam,2,1,3.0\n" +
	"20.2.3,,DE,Berlin,2,1,3.0\n" +
	"20.2.4,weird-name,US,Atlanta,2,1,3.0\n"

func TestSiteLayerHostManaged(t *testing.T) {
	e := newHostEnv(t)
	out, err := e.run(sitesHeader + hostMixedRows)
	if err != nil {
		t.Fatal(err)
	}
	want := "prefix,country,region,city,source\n" +
		"20.1.1.0/24,US,,Chicago,speedtest-site\n" +
		"20.1.2.0/24,FR,,Bigger Town,speedtest-site\n" +
		"20.1.3.0/24,FR,,Bravo,speedtest-site\n" +
		"20.1.6.0/24,BR,,Rio De Janeiro,speedtest-site\n" +
		"20.2.1.0/24,US,,Chicago,speedtest-site\n" +
		"20.2.2.0/24,NL,,Amsterdam,speedtest-site\n" +
		"20.2.3.0/24,DE,,Berlin,speedtest-site\n" +
		"20.2.4.0/24,US,,Atlanta,speedtest-site\n"
	if got := e.layer(); got != want {
		t.Errorf("layer:\n%s\nwant:\n%s", got, want)
	}
	if out.HostSites != 6 || out.HostPlaced != 4 || out.HostDropped != 2 || out.Airports != "downloaded" || out.Rows != 10 || out.Valid != 10 || out.Clients != 8 || out.Located != 8 || out.Bad() != 0 {
		t.Errorf("%+v", out)
	}
	// The reply-time file has the derived places, never the labels of the host-managed rows.
	rtt := e.rtt()
	for _, line := range []string{"20.1.1.0/24,US,Chicago,2", "20.1.2.0/24,FR,Bigger Town,2", "20.1.3.0/24,FR,Bravo,2", "20.1.6.0/24,BR,Rio De Janeiro,2"} {
		if !strings.Contains(rtt, line+"\n") {
			t.Errorf("rtt file lacks %q:\n%s", line, rtt)
		}
	}
	for _, bad := range []string{"Zzyzx", "Wrongplace", "20.1.4", "20.1.5"} {
		if strings.Contains(rtt, bad) {
			t.Errorf("rtt file has %q:\n%s", bad, rtt)
		}
	}
	// Counts only in the logs and the output.
	js, _ := json.Marshal(out)
	all := strings.Join(e.logs, "\n") + string(js)
	for _, secret := range []string{"ORD", "Zzyzx", "Smallville", "Bigger Town", "20.1."} {
		if strings.Contains(all, secret) {
			t.Errorf("%q is in a log line or the output", secret)
		}
	}
}

func TestIsHostSite(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want bool
	}{
		{"pvh1916", true}, {"FRA396982 ", true}, {" isk140204", true}, {"fra174", true},
		{"lga03", false}, {"ams10a", false}, {"", false}, {"weird-name", false}, {"ab1234", false},
		{"abc12", false}, {"abc1234x", false}, {"abc-1234", false}, {"1bc1234", false}, {"abcd123", false},
	} {
		if got := isHostSite([]byte(tc.in)); got != tc.want {
			t.Errorf("isHostSite(%q) = %v", tc.in, got)
		}
	}
}

// Without a site column the export behaves as before, byte for byte; the same rows with M-Lab
// names in a site column give the same files.
func TestSiteLayerNoSiteColumn(t *testing.T) {
	rows := []string{"20.1.1,US,Chicago,2.0", "20.1.2,FR,Paris,3.5", "20.1.3,DE,Berlin,8.0", "20.1.4,US,New York,1.5"}
	a := newSiteEnv(t)
	outA, err := a.run("client24,site_country,site_city,min_rtt\n" + strings.Join(rows, "\n") + "\n")
	if err != nil {
		t.Fatal(err)
	}
	var withSite []string
	for _, r := range rows {
		c := strings.Split(r, ",")
		withSite = append(withSite, strings.Join([]string{c[0], "lga03", c[1], c[2], c[3]}, ","))
	}
	b := newSiteEnv(t)
	outB, err := b.run("client24,site,site_country,site_city,min_rtt\n" + strings.Join(withSite, "\n") + "\n")
	if err != nil {
		t.Fatal(err)
	}
	if a.layer() != b.layer() || a.rtt() != b.rtt() {
		t.Errorf("files differ:\n%s\n%s", a.layer(), b.layer())
	}
	outA.Bytes, outB.Bytes, outA.LayerBytes, outB.LayerBytes, outA.RTTBytes, outB.RTTBytes = 0, 0, 0, 0, 0, 0
	if outA != outB || outA.Airports != "" || outA.HostSites != 0 {
		t.Errorf("%+v\n%+v", outA, outB)
	}
	// No host-managed row: the airport table is never asked for.
	h := newHostEnv(t)
	if _, err := h.run(sitesHeader + "20.1.1,lga03,US,Chicago,2,1,2.0\n"); err != nil || h.airHits != 0 {
		t.Errorf("%v hits %d", err, h.airHits)
	}
	// A header without the site column cannot make a host-managed row.
	h = newHostEnv(t)
	if _, err := h.run("client24,site_country,site_city,min_rtt\n20.1.1,US,Chicago,2.0\n"); err != nil || h.airHits != 0 {
		t.Errorf("%v hits %d", err, h.airHits)
	}
}

func TestSiteLayerAirportTable(t *testing.T) {
	csv := sitesHeader + hostMixedRows
	t.Run("no table, no copy", func(t *testing.T) {
		e := newHostEnv(t)
		e.airStatus = 500
		out, err := e.run(csv)
		if err != nil {
			t.Fatal(err)
		}
		if out.Airports != "none" || out.HostSites != 6 || out.HostPlaced != 0 || out.HostDropped != 6 || out.Located != 4 {
			t.Errorf("%+v", out)
		}
		if got := e.layer(); !strings.Contains(got, "20.2.1.0/24,US,,Chicago") || strings.Contains(got, "20.1.") {
			t.Errorf("layer:\n%s", got)
		}
	})
	t.Run("download fails, saved copy", func(t *testing.T) {
		e := newHostEnv(t)
		os.MkdirAll(e.p.dir(), 0o750)
		os.WriteFile(e.p.airportsPath(), []byte(e.airBody), 0o640)
		e.airStatus = 500
		out, err := e.run(csv)
		if err != nil || out.Airports != "saved copy" || out.HostPlaced != 4 || out.Located != 8 {
			t.Fatalf("%+v %v", out, err)
		}
		if !strings.Contains(strings.Join(e.logs, "\n"), "WARNING") {
			t.Error("no warning")
		}
	})
	t.Run("recent copy is not asked again", func(t *testing.T) {
		e := newHostEnv(t)
		if _, err := e.run(csv); err != nil {
			t.Fatal(err)
		}
		out, err := e.run(csv)
		if err != nil || out.Airports != "recent" || e.airHits != 1 || out.HostPlaced != 4 {
			t.Errorf("%+v %v hits %d", out, err, e.airHits)
		}
		// After the gate it is asked again.
		later := e.p.clock().Add(airportsGate + time.Hour)
		e.p.now = func() time.Time { return later }
		out, err = e.run(csv)
		if err != nil || out.Airports == "recent" || e.airHits != 2 {
			t.Errorf("%+v %v hits %d", out, err, e.airHits)
		}
	})
	t.Run("an unreadable table is removed and the rows dropped", func(t *testing.T) {
		e := newHostEnv(t)
		e.airBody = "not,an,airport,table\n1,2,3,4\n"
		out, err := e.run(csv)
		if err != nil || out.Airports != "none" || out.HostDropped != 6 || out.Located != 4 {
			t.Fatalf("%+v %v", out, err)
		}
		if _, err := os.Stat(e.p.airportsPath()); err == nil {
			t.Error("the bad table was not removed")
		}
	})
	t.Run("cancelled", func(t *testing.T) {
		e := newHostEnv(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		os.MkdirAll(e.p.sitesInbox(), 0o750)
		os.WriteFile(filepath.Join(e.p.sitesInbox(), "a.csv"), []byte(csv), 0o640)
		if _, err := e.p.SiteLayer(ctx, "", SiteLayerOptions{}); !errors.Is(err, context.Canceled) {
			t.Errorf("%v", err)
		}
	})
}

func TestReadAirports(t *testing.T) {
	body := airportsHeader +
		airRow("small_airport", 1, 1, "US", "SmallCity", "yes", "AAA") +
		airRow("medium_airport", 2, 2, "US", "MediumCity", "no", "AAA") +
		airRow("large_airport", 3, 3, "US", "LargeCity", "no", "AAA") + // large wins over medium and small
		airRow("heliport", 4, 4, "US", "FirstNo", "no", "BBB") +
		airRow("heliport", 5, 5, "US", "SecondYes", "yes", "BBB") + // scheduled service wins
		airRow("heliport", 6, 6, "US", "ThirdYes", "yes", "BBB") + // then the first in the file
		airRow("large_airport", 7, 7, "FR", "Fine", "no", "CCC") +
		airRow("large_airport", "abc", 7, "FR", "BadLat", "yes", "DDD") + // malformed: coordinates
		airRow("large_airport", 7, 200, "FR", "BadLon", "yes", "EEE") + // out of range
		airRow("large_airport", 7, 7, "FRA", "BadCountry", "yes", "FFF") +
		airRow("large_airport", 7, 7, "FR", "Bad<City", "yes", "GGG") +
		airRow("large_airport", 7, 7, "FR", "", "yes", "HHH") + // no municipality
		airRow("large_airport", 7, 7, "FR", "BadCode", "yes", "IIII") + // not three letters
		"short,row\n" +
		"1,X,large_airport,Name,7,7,0,EU,FR,FR-X,\"Unbalanced,yes,,JJJ\n" // broken quoting runs to the end
	path := filepath.Join(t.TempDir(), "airports.csv")
	os.WriteFile(path, []byte(body), 0o640)
	need := map[string]bool{}
	for _, c := range []string{"AAA", "BBB", "CCC", "DDD", "EEE", "FFF", "GGG", "HHH", "III", "JJJ"} {
		need[c] = true
	}
	got, err := readAirports(context.Background(), path, need)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got["AAA"].muni != "LargeCity" || got["BBB"].muni != "SecondYes" || got["CCC"].country != "FR" {
		t.Errorf("%+v", got)
	}
	// A code that is not asked for is not kept.
	if got, _ := readAirports(context.Background(), path, map[string]bool{"CCC": true}); len(got) != 1 {
		t.Errorf("%+v", got)
	}
	// A table without a needed column is an error.
	os.WriteFile(path, []byte("iata_code,municipality\nAAA,X\n"), 0o640)
	if _, err := readAirports(context.Background(), path, need); err == nil {
		t.Error("no error for a missing column")
	}
}

// A placed host-managed site joins the best-candidate rules like any other: the smaller time
// wins, a tie goes to the smaller country, and a dropped row is no candidate.
func TestSiteLayerMixedFleets(t *testing.T) {
	e := newHostEnv(t)
	out, err := e.run(sitesHeader +
		"20.5.1,lga03,US,Chicago,2,1,3.0\n" +
		"20.5.1,atl1234,US,Zzyzx,2,1,2.0\n" + // the host-managed site is faster: Atlanta
		"20.5.2,zzz1234,US,Chicago,2,1,4.0\n" + // dropped: not a candidate
		"20.5.2,lga03,US,Chicago,2,1,4.9\n" + // so this one gives the city
		"20.5.3,atl1234,US,Zzyzx,2,1,2.0\n" +
		"20.5.3,ams10a,NL,Amsterdam,2,1,2.0\n" + // the same time: NL is before US
		"20.5.4,atl1234,US,Zzyzx,2,1,5.0\n" + // exactly the limit: in
		"20.5.5,atl1234,US,Zzyzx,2,1,5.01\n" + // above it: out
		"20.5.6,atl1234,US,Zzyzx,2,1,12.0\n") // only for the reply-time file
	if err != nil {
		t.Fatal(err)
	}
	want := "prefix,country,region,city,source\n" +
		"20.5.1.0/24,US,,Atlanta,speedtest-site\n" +
		"20.5.2.0/24,US,,Chicago,speedtest-site\n" +
		"20.5.3.0/24,NL,,Amsterdam,speedtest-site\n" +
		"20.5.4.0/24,US,,Atlanta,speedtest-site\n"
	if got := e.layer(); got != want {
		t.Errorf("layer:\n%s\nwant:\n%s", got, want)
	}
	if out.Clients != 6 || out.OverLimit != 2 || out.HostDropped != 1 || out.Located != 4 {
		t.Errorf("%+v", out)
	}
	rtt := e.rtt()
	for _, line := range []string{"20.5.1.0/24,US,Atlanta,2", "20.5.1.0/24,US,Chicago,3", "20.5.6.0/24,US,Atlanta,12"} {
		if !strings.Contains(rtt, line+"\n") {
			t.Errorf("rtt file lacks %q:\n%s", line, rtt)
		}
	}
	if strings.Contains(rtt, "Zzyzx") || strings.Contains(rtt, "20.5.2.0/24,US,Chicago,4\n") {
		t.Errorf("rtt file:\n%s", rtt)
	}
}
