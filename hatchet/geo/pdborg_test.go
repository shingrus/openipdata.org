package geo

import (
	"context"
	"encoding/csv"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"openipdata.org/hatchet/schema"
)

// The organization query is the plain one plus the org city for three network types only; the
// plain query (used before sync-peeringdb has created the org_* columns) never reads them.
func TestPDBOrgQuery(t *testing.T) {
	for _, part := range []string{
		"g.info_type IN ('Cable/DSL/ISP', 'NSP', 'Educational/Research')",
		"btrim(coalesce(g.org_city, '')) <> ''",
		"upper(btrim(coalesce(g.org_country, ''))) = upper(btrim(g.country))",
		"lower(btrim(g.org_city)) <> lower(btrim(g.city))",
		"upper(btrim(g.country)) = 'US'",
		"~ '^[A-Z]{2}$'",
		"g.dominance >= 0.4",
		"a.seen_at > now() - interval '7 days'",
	} {
		if !strings.Contains(pdbOrgQuery, part) {
			t.Errorf("pdbOrgQuery lacks %q:\n%s", part, pdbOrgQuery)
		}
	}
	if strings.Contains(pdbQuery, "org_") {
		t.Errorf("pdbQuery reads the org columns:\n%s", pdbQuery)
	}
	for _, bad := range []string{"INSERT", "UPDATE", "ALTER", "DELETE"} {
		if strings.Contains(pdbOrgQuery, bad) {
			t.Errorf("pdbOrgQuery contains %s", bad)
		}
	}
}

// 30-pdb rows with the organization city, against a throwaway database (OPENIPDATA_TEST_PGSQL).
func TestPDBOrgCityPostgres(t *testing.T) {
	baseDSN := os.Getenv("OPENIPDATA_TEST_PGSQL")
	if baseDSN == "" {
		t.Skip("set OPENIPDATA_TEST_PGSQL to run disposable Postgres integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	admin, err := pgx.Connect(ctx, baseDSN)
	if err != nil {
		t.Fatal(schema.HideDSN(err))
	}
	name := fmt.Sprintf("geo_pdborg_it_%d", time.Now().UnixNano())
	if _, err = admin.Exec(ctx, `CREATE DATABASE `+name); err != nil {
		admin.Close(ctx)
		t.Fatal(err)
	}
	u, err := url.Parse(baseDSN)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	t.Cleanup(func() {
		admin.Exec(context.Background(), `DROP DATABASE `+name+` WITH (FORCE)`)
		admin.Close(context.Background())
	})
	conn, err := pgx.Connect(ctx, u.String())
	if err != nil {
		t.Fatal(schema.HideDSN(err))
	}
	defer conn.Close(ctx)
	pfx := func(n int) string { return fmt.Sprintf(`{"prefixes":{"ipv4":["10.%d.0.0/24"]}}`, n) }
	setup := []string{
		`CREATE TABLE public.asn (asn bigint PRIMARY KEY, country text, json text NOT NULL DEFAULT '', seen_at timestamptz)`,
		`CREATE TABLE public.asn_geo_pdb (asn bigint PRIMARY KEY, country text, city text, dominance double precision,
			info_type text, org_city text, org_country text, org_state text)`,
	}
	cases := []struct {
		asn                                               int
		country, city, typ, orgCity, orgCountry, orgState string
	}{
		{1, "US", "Ashburn", "Cable/DSL/ISP", "Dayton", "us", " oh "},      // org city and state
		{2, "US", "Ashburn", "NSP", "Dayton", "US", "Ohio"},                // state not 2 letters: city only
		{3, "DE", "Frankfurt", "Educational/Research", "Jena", "DE", "TH"}, // state ignored outside the US
		{4, "DE", "Frankfurt", "Content", "Jena", "DE", ""},                // other type
		{5, "DE", "Frankfurt", "NSP", "Jena", "AT", ""},                    // org in another country
		{6, "DE", "Frankfurt", "NSP", "frankfurt", "DE", ""},               // same city
		{7, "DE", "Frankfurt", "NSP", "  ", "DE", ""},                      // blank org city
	}
	for _, c := range cases {
		setup = append(setup,
			fmt.Sprintf(`INSERT INTO public.asn VALUES (%d, '%s', '%s', now())`, c.asn, c.country, pfx(c.asn)),
			fmt.Sprintf(`INSERT INTO public.asn_geo_pdb VALUES (%d, '%s', '%s', 1, '%s', '%s', '%s', '%s')`,
				c.asn, c.country, c.city, c.typ, c.orgCity, c.orgCountry, c.orgState))
	}
	// NULL org columns, and a row below the dominance bar.
	setup = append(setup,
		`INSERT INTO public.asn VALUES (9, 'DE', '`+pfx(9)+`', now()), (10, 'DE', '`+pfx(10)+`', now())`,
		`INSERT INTO public.asn_geo_pdb VALUES (9, 'DE', 'Frankfurt', 1, 'NSP', NULL, NULL, NULL), (10, 'DE', 'Frankfurt', 0.3, 'NSP', 'Jena', 'DE', NULL)`)
	for _, stmt := range setup {
		if _, err = conn.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	run := func(reduced, whole string) (string, int) {
		var sb strings.Builder
		w := csv.NewWriter(&sb)
		_, _, _, org, err := writeASNPrefixRows(ctx, conn, reduced, whole, 0, w)
		if err != nil {
			t.Fatal(err)
		}
		w.Flush()
		return sb.String(), org
	}
	got, org := run(pdbOrgQuery, pdbOrgWholeQuery)
	want := strings.Join([]string{
		"10.1.0.0/24,US,OH,Dayton,",
		"10.2.0.0/24,US,,Dayton,",
		"10.3.0.0/24,DE,,Jena,",
		"10.4.0.0/24,DE,,Frankfurt,",
		"10.5.0.0/24,DE,,Frankfurt,",
		"10.6.0.0/24,DE,,Frankfurt,",
		"10.7.0.0/24,DE,,Frankfurt,",
		"10.9.0.0/24,DE,,Frankfurt,",
	}, "\n") + "\n"
	if got != want || org != 3 {
		t.Fatalf("org rows (%d ASNs with the org city):\n%s\nwant:\n%s", org, got, want)
	}
	// The plain query ignores the org columns: the presence city for every row, no region.
	plain, org := run(pdbQuery, pdbWholeQuery)
	if org != 0 || strings.Contains(plain, "Dayton") || strings.Contains(plain, "Jena") || strings.Contains(plain, ",OH,") {
		t.Fatalf("plain rows:\n%s", plain)
	}

	// pdbQueries: the org queries with the three columns, the plain ones where any is missing.
	reduced, whole, orgColumns, err := pdbQueries(ctx, conn)
	if err != nil || !orgColumns || reduced != pdbOrgQuery || whole != pdbOrgWholeQuery {
		t.Fatalf("with the org columns: orgColumns %t, err %v", orgColumns, err)
	}
	old := name + "_old"
	if _, err = admin.Exec(ctx, `CREATE DATABASE `+old); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Exec(context.Background(), `DROP DATABASE `+old+` WITH (FORCE)`) })
	u.Path = "/" + old
	oldConn, err := pgx.Connect(ctx, u.String())
	if err != nil {
		t.Fatal(schema.HideDSN(err))
	}
	defer oldConn.Close(ctx)
	for _, cols := range []string{"", ", org_city text, org_country text"} { // none, and only two of the three
		if _, err = oldConn.Exec(ctx, `DROP TABLE IF EXISTS public.asn_geo_pdb`); err != nil {
			t.Fatal(err)
		}
		if _, err = oldConn.Exec(ctx, `CREATE TABLE public.asn_geo_pdb (asn bigint PRIMARY KEY, country text, city text, dominance double precision, info_type text`+cols+`)`); err != nil {
			t.Fatal(err)
		}
		reduced, whole, orgColumns, err = pdbQueries(ctx, oldConn)
		if err != nil || orgColumns || reduced != pdbQuery || whole != pdbWholeQuery {
			t.Fatalf("without all the org columns (%q): orgColumns %t, err %v", cols, orgColumns, err)
		}
	}
}
