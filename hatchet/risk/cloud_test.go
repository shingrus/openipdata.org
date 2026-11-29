package risk

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func providerByID(id string) cloudProvider {
	for _, p := range cloudProviders {
		if p.id == id {
			return p
		}
	}
	panic(id)
}

func parseText(t *testing.T, id, body string) *cloudSet {
	t.Helper()
	s, err := providerByID(id).parse([]io.Reader{strings.NewReader(body)})
	if err != nil {
		t.Fatalf("%s: %v", id, err)
	}
	return s
}

func TestParseAWS(t *testing.T) {
	s := parseText(t, "aws", `{"prefixes":[{"ip_prefix":"3.5.140.0/22","region":"ap-northeast-2","service":"AMAZON"},{"ip_prefix":"3.5.140.0/22","region":"ap-northeast-2","service":"S3"},{"ip_prefix":"13.248.0.0/20","region":"GLOBAL"},{"ip_prefix":"10.0.0.0/8","region":"x"},{"ip_prefix":"3.5.140.1/22","region":"x"},{"ip_prefix":"1.0.0.0/7","region":"x"},{"ip_prefix":"5.5.5.0/24","region":"Bad Region!"}],"ipv6_prefixes":[{"ipv6_prefix":"2600:1f00::/24","region":"us-east-1"}]}`)
	got := map[string]string{}
	for _, c := range s.list {
		got[c.prefix.String()] = c.region
	}
	want := map[string]string{"3.5.140.0/22": "ap-northeast-2", "13.248.0.0/20": "", "5.5.5.0/24": "", "2600:1f00::/24": "us-east-1"}
	if fmt.Sprint(got) != fmt.Sprint(want) || s.bad != 3 {
		t.Errorf("got %v bad %d", got, s.bad)
	}
}

func TestParseGoogleAzureOracleFastly(t *testing.T) {
	g := parseText(t, "google", `{"prefixes":[{"ipv4Prefix":"34.80.0.0/15","scope":"asia-east1"},{"ipv6Prefix":"2600:1900::/35","scope":"global"}]}`)
	if len(g.list) != 2 || g.list[0].region != "asia-east1" || g.list[1].region != "" {
		t.Errorf("google %+v", g.list)
	}
	a := parseText(t, "azure", `{"values":[{"name":"AzureCloud","properties":{"addressPrefixes":["13.64.0.0/16"]}},{"name":"AzureCloud.westeurope","properties":{"region":"westeurope","addressPrefixes":["20.50.0.0/16"]}},{"name":"AzureCloud.eastus","properties":{"addressPrefixes":["20.60.0.0/16"]}},{"name":"Storage.eastus","properties":{"addressPrefixes":["20.70.0.0/16"]}},{"name":"AzureCloudX","properties":{"addressPrefixes":["20.80.0.0/16"]}}]}`)
	if len(a.list) != 3 || a.list[0].region != "" || a.list[1].region != "westeurope" || a.list[2].region != "eastus" {
		t.Errorf("azure %+v", a.list)
	}
	o := parseText(t, "oracle", `{"regions":[{"region":"eu-frankfurt-1","cidrs":[{"cidr":"130.61.0.0/16","tags":["OCI"]}]}]}`)
	if len(o.list) != 1 || o.list[0].region != "eu-frankfurt-1" {
		t.Errorf("oracle %+v", o.list)
	}
	f := parseText(t, "fastly", `{"addresses":["23.235.32.0/20"],"ipv6_addresses":["2a04:4e40::/32"]}`)
	if len(f.list) != 2 || f.list[0].region != "" {
		t.Errorf("fastly %+v", f.list)
	}
}

func TestParseLinesAndVultr(t *testing.T) {
	s := parseText(t, "linode", "# comment\n\n172.104.0.0/15,US,US-NJ,Newark,\n2a01:7e00::/32,DE,,,\nbad,US\n10.0.0.0/8,US\n")
	if len(s.list) != 2 || s.bad != 2 {
		t.Errorf("lines %+v bad %d", s.list, s.bad)
	}
	v := parseText(t, "vultr", "45.32.0.0/16\n45.63.0.0/18\n")
	if len(v.list) != 2 {
		t.Errorf("vultr text %+v", v.list)
	}
	j := parseText(t, "vultr", `{"subnets":[{"subnet":"45.32.0.0/16"},{"subnet":"x"}]}`)
	if len(j.list) != 1 || j.bad != 1 {
		t.Errorf("vultr json %+v", j)
	}
	c := providerByID("cloudflare")
	cs, err := c.parse([]io.Reader{strings.NewReader("173.245.48.0/20\n"), strings.NewReader("2400:cb00::/32\n")})
	if err != nil || len(cs.list) != 2 {
		t.Errorf("cloudflare %v %v", cs, err)
	}
}

func TestParseBadBodies(t *testing.T) {
	for _, id := range []string{"aws", "google", "azure", "oracle", "fastly"} {
		for _, body := range []string{"<html>", `{"prefixes":"x"}`, `{"prefixes":[{"ip_prefix":5}]}`, `{"values":{}}`, `{"regions":{}}`, `{"addresses":"x"}`} {
			if s, err := providerByID(id).parse([]io.Reader{strings.NewReader(body)}); err == nil && len(s.list) > 0 {
				t.Errorf("%s accepted %q", id, body)
			}
		}
	}
	if _, err := providerByID("aws").parse([]io.Reader{strings.NewReader(`{"prefixes":[{"ip_prefix":5}]}`)}); err == nil {
		t.Error("wrong JSON type accepted")
	}
}

func TestMinimumPrefixes(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "f")
	os.WriteFile(path, []byte("173.245.48.0/20\n103.21.244.0/22\n"), 0o640)
	if _, err := parseCloudFiles(providerByID("cloudflare"), []string{path}); err != errNotCloudFile {
		t.Errorf("err %v", err)
	}
	want := map[string]int{"aws": 1000, "azure": 1000, "google": 200, "oracle": 300, "cloudflare": 5, "fastly": 5, "linode": 1000, "digitalocean": 500, "vultr": 200, "huawei": 50, "hostinger": 50}
	for id, n := range want {
		if providerByID(id).min != n {
			t.Errorf("%s min %d", id, providerByID(id).min)
		}
	}
}

func TestAzureLinkRegex(t *testing.T) {
	good := `<a href="https://download.microsoft.com/download/7/1/d/71d86715-5596-4529-9b13-da13a5de5b63/ServiceTags_Public_20261123.json">x</a>`
	if got := azureLink.FindString(good); !strings.HasSuffix(got, "ServiceTags_Public_20261123.json") {
		t.Errorf("good %q", got)
	}
	for _, bad := range []string{`https://evil.example/download/a/ServiceTags_Public_1.json`, `https://download.microsoft.com/download/a/ServiceTags_Public_x.json`, `http://download.microsoft.com/download/a/ServiceTags_Public_1.json`, `https://download.microsoft.com.evil/download/a/ServiceTags_Public_1.json`} {
		if azureLink.MatchString(bad) {
			t.Errorf("matched %q", bad)
		}
	}
}

func awsBody(n int) string {
	var b strings.Builder
	b.WriteString(`{"prefixes":[`)
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, `{"ip_prefix":"20.%d.%d.0/24","region":"us-east-1"}`, i/250, i%250)
	}
	b.WriteString(`]}`)
	return b.String()
}

func TestReadCloud(t *testing.T) {
	var azureJSON strings.Builder
	azureJSON.WriteString(`{"values":[{"name":"AzureCloud.westeurope","properties":{"region":"westeurope","addressPrefixes":[`)
	for i := 0; i < 1000; i++ {
		if i > 0 {
			azureJSON.WriteString(",")
		}
		fmt.Fprintf(&azureJSON, `"40.%d.%d.0/24"`, i/250, i%250)
	}
	azureJSON.WriteString(`]}}]}`)
	var srv *httptest.Server
	azureLinkOn := true
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/aws":
			w.Write([]byte(awsBody(1000)))
		case "/azure-page":
			if azureLinkOn {
				fmt.Fprintf(w, `<a href="https://download.microsoft.com/download/a/b/ServiceTags_Public_1.json">x</a> %s`, "")
			} else {
				w.Write([]byte("<html>no link</html>"))
			}
		case "/azure.json":
			w.Write([]byte(azureJSON.String()))
		case "/oracle":
			w.Write([]byte("<html>"))
		case "/cf4":
			w.Write([]byte("173.245.48.0/20\n103.21.244.0/22\n103.22.200.0/22\n103.31.4.0/22\n104.16.0.0/13\n"))
		case "/cf6":
			w.Write([]byte("2400:cb00::/32\n"))
		default:
			http.Error(w, "x", 500)
		}
	}))
	defer srv.Close()
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	p := &Pipeline{DataDir: t.TempDir(), Now: func() time.Time { return now }, Client: &http.Client{Transport: rewriteTransport{srv.URL}}}
	p.CloudURLs = map[string][]string{
		"aws":        {srv.URL + "/aws"},
		"azure":      {srv.URL + "/azure-page"},
		"oracle":     {srv.URL + "/oracle"},
		"cloudflare": {srv.URL + "/cf4", srv.URL + "/cf6"},
		"fastly":     {srv.URL + "/fastly"},
	}
	res, err := p.readCloud(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.ByID["aws"] != 1000 || res.ByID["azure"] != 1000 || res.ByID["cloudflare"] != 6 || res.Regions["aws"] != 1 {
		t.Errorf("%+v", res.ByID)
	}
	if !slices.Equal(res.Skipped, []string{"oracle: not the file", "fastly: fetch failed"}) {
		t.Errorf("skipped %v", res.Skipped)
	}
	values := map[string]bool{}
	for _, r := range res.Rows {
		if r.kind != "cloud" {
			t.Fatalf("kind %q", r.kind)
		}
		values[r.value] = true
	}
	if !values["aws/us-east-1"] || !values["azure/westeurope"] || !values["cloudflare"] || len(res.Rows) != 2006 {
		t.Errorf("values %v rows %d", values, len(res.Rows))
	}
	if _, err := os.Stat(p.cloudPath("oracle", 0)); err == nil {
		t.Error("bad oracle copy kept")
	}
	// the page has no link: the saved Azure copy stands in while young, then it is left out
	azureLinkOn = false
	later := now.Add(13 * time.Hour)
	p.Now = func() time.Time { return later }
	res, _ = p.readCloud(context.Background())
	if res.ByID["azure"] != 1000 || slices.Contains(res.Skipped, "azure: fetch failed") {
		t.Errorf("saved azure: %v %v", res.ByID, res.Skipped)
	}
	p.Now = func() time.Time { return now.Add(relayMaxAge + time.Hour) }
	res, _ = p.readCloud(context.Background())
	if res.ByID["azure"] != 0 || !slices.Contains(res.Skipped, "azure: fetch failed") {
		t.Errorf("old azure: %v %v", res.ByID, res.Skipped)
	}
}

// rewriteTransport sends the https link of the Azure test page to the test server.
type rewriteTransport struct{ base string }

func (t rewriteTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host == "download.microsoft.com" {
		r2 := r.Clone(r.Context())
		u := *r.URL
		u2, _ := http.NewRequest("GET", t.base+"/azure.json", nil)
		u.Scheme, u.Host, u.Path = u2.URL.Scheme, u2.URL.Host, "/azure.json"
		r2.URL = &u
		return http.DefaultTransport.RoundTrip(r2)
	}
	return http.DefaultTransport.RoundTrip(r)
}

// The builder keeps a copy of this order (mmdbbuilder cloudProviderOrder); TestCloudProviderOrder
// there pins the same list.
func TestCloudProviderOrder(t *testing.T) {
	var ids []string
	for _, p := range cloudProviders {
		ids = append(ids, p.id)
	}
	want := "aws google azure oracle cloudflare fastly linode digitalocean vultr huawei hostinger"
	if strings.Join(ids, " ") != want {
		t.Errorf("order %v", ids)
	}
}

func TestAzureRegionOrder(t *testing.T) {
	for _, body := range []string{
		`{"values":[{"name":"AzureCloud","properties":{"addressPrefixes":["13.64.0.0/16"]}},{"name":"AzureCloud.westeurope","properties":{"addressPrefixes":["13.64.0.0/16"]}},{"name":"AzureCloud.eastus","properties":{"addressPrefixes":["13.64.0.0/16"]}}]}`,
		`{"values":[{"name":"AzureCloud.westeurope","properties":{"addressPrefixes":["13.64.0.0/16"]}},{"name":"AzureCloud","properties":{"addressPrefixes":["13.64.0.0/16"]}},{"name":"AzureCloud.eastus","properties":{"addressPrefixes":["13.64.0.0/16"]}}]}`,
	} {
		a := parseText(t, "azure", body)
		if len(a.list) != 1 || a.list[0].region != "westeurope" {
			t.Errorf("%+v", a.list)
		}
	}
}

func TestReadCloudBudgetAndInterval(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path == "/slow" {
			select {
			case <-time.After(3 * time.Second):
			case <-r.Context().Done():
			}
			return
		}
		w.Write([]byte("173.245.48.0/20\n103.21.244.0/22\n103.22.200.0/22\n103.31.4.0/22\n104.16.0.0/13\n"))
	}))
	defer srv.Close()
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	p := &Pipeline{DataDir: t.TempDir(), Now: func() time.Time { return now }, CloudBudget: 300 * time.Millisecond}
	p.CloudURLs = map[string][]string{"aws": {srv.URL + "/slow"}, "cloudflare": {srv.URL + "/cf"}}
	res, err := p.readCloud(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(res.Skipped, []string{"aws: time budget", "cloudflare: time budget"}) {
		t.Errorf("skipped %v", res.Skipped)
	}
	// with a budget, the quick provider is read; the next run within 12 hours makes no request
	p.CloudBudget = 0
	p.CloudURLs = map[string][]string{"cloudflare": {srv.URL + "/cf"}}
	if res, err = p.readCloud(context.Background()); err != nil || res.ByID["cloudflare"] != 5 {
		t.Fatalf("%v %v", res, err)
	}
	before := hits.Load()
	if res, err = p.readCloud(context.Background()); err != nil || res.ByID["cloudflare"] != 5 || hits.Load() != before {
		t.Errorf("fresh copy fetched again: hits %d -> %d", before, hits.Load())
	}
	now = now.Add(13 * time.Hour)
	if _, err = p.readCloud(context.Background()); err != nil || hits.Load() == before {
		t.Errorf("stale copy not fetched: %v", err)
	}
}

func TestReadCloudSavedCopyAfterBudget(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("173.245.48.0/20\n103.21.244.0/22\n103.22.200.0/22\n103.31.4.0/22\n104.16.0.0/13\n"))
	}))
	defer srv.Close()
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	p := &Pipeline{DataDir: t.TempDir(), Now: func() time.Time { return now }}
	p.CloudURLs = map[string][]string{"cloudflare": {srv.URL + "/cf"}}
	if res, err := p.readCloud(context.Background()); err != nil || res.ByID["cloudflare"] != 5 {
		t.Fatalf("%v %v", res, err)
	}
	now = now.Add(13 * time.Hour)
	p.CloudBudget = time.Nanosecond
	res, err := p.readCloud(context.Background())
	if err != nil || res.ByID["cloudflare"] != 5 || len(res.Skipped) != 0 {
		t.Errorf("%v %v", res, err)
	}
	// a stamp from the future is not fresh
	path := p.cloudPath("cloudflare", 0)
	if !p.fresh(path, 24*time.Hour) {
		t.Error("stamp not fresh")
	}
	now = now.Add(-48 * time.Hour)
	if p.fresh(path, 24*time.Hour) {
		t.Error("future stamp is fresh")
	}
}

type failAfterTransport struct{ wait time.Duration }

func (f failAfterTransport) RoundTrip(*http.Request) (*http.Response, error) {
	time.Sleep(f.wait)
	return nil, fmt.Errorf("boom")
}

func TestFreshNeedsStampAndBudgetFallback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("173.245.48.0/20\n103.21.244.0/22\n103.22.200.0/22\n103.31.4.0/22\n104.16.0.0/13\n"))
	}))
	defer srv.Close()
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	p := &Pipeline{DataDir: t.TempDir(), Now: func() time.Time { return now }}
	p.CloudURLs = map[string][]string{"cloudflare": {srv.URL + "/cf"}}
	if res, err := p.readCloud(context.Background()); err != nil || res.ByID["cloudflare"] != 5 {
		t.Fatalf("%v %v", res, err)
	}
	// a data file without its stamp is not fresh and the provider is fetched again
	path := p.cloudPath("cloudflare", 0)
	os.Remove(path + ".checked")
	if p.fresh(path, 24*time.Hour) {
		t.Error("no stamp is fresh")
	}
	if res, err := p.readCloud(context.Background()); err != nil || res.ByID["cloudflare"] != 5 || !p.fresh(path, time.Hour) {
		t.Fatalf("%v %v", res, err)
	}
	// an ordinary error as the budget expires still lets the saved copy stand in
	now = now.Add(13 * time.Hour)
	p.CloudBudget = 50 * time.Millisecond
	p.Client = &http.Client{Transport: failAfterTransport{150 * time.Millisecond}}
	res, err := p.readCloud(context.Background())
	if err != nil || res.ByID["cloudflare"] != 5 || len(res.Skipped) != 0 {
		t.Errorf("%v %v", res, err)
	}
}
