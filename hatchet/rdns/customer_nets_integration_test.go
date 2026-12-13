package rdns

import (
	"context"
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"openipdata.org/hatchet/schema"
)

// oldCustomerNetsQuery is the single statement readCustomerNets used until 2026-12-06 (the reference).
const oldCustomerNetsQuery = `SELECT c.prefix::text, c.country, host(h.ip), h.ptr
	FROM public.customer_name_networks c
	CROSS JOIN LATERAL unnest(c.hosts, c.names) AS h(ip, ptr)
	WHERE c.sampled_at > now() - $1::text::interval AND h.ptr <> ''
	ORDER BY c.prefix, h.ip`

func oldReadCustomerNets(ctx context.Context, conn *pgx.Conn, window string) ([]customerNet, error) {
	rows, err := conn.Query(ctx, oldCustomerNetsQuery, window)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var nets []customerNet
	for rows.Next() {
		var prefix, country, ip, ptr string
		if err := rows.Scan(&prefix, &country, &ip, &ptr); err != nil {
			return nil, err
		}
		p, perr := netip.ParsePrefix(prefix)
		a, aerr := netip.ParseAddr(ip)
		if perr != nil || aerr != nil {
			continue
		}
		if len(nets) == 0 || nets[len(nets)-1].Prefix != p {
			nets = append(nets, customerNet{Prefix: p, Country: strings.ToUpper(strings.TrimSpace(country))})
		}
		last := &nets[len(nets)-1]
		last.Names = append(last.Names, customerName{IP: a.Unmap(), PTR: ptr})
	}
	return nets, rows.Err()
}

// customerTestDB makes an empty throwaway database on the server of OPENIPDATA_TEST_PGSQL (the test
// is skipped without it) and gives a connection to it.
func customerTestDB(t *testing.T) (context.Context, *pgx.Conn) {
	t.Helper()
	baseDSN := os.Getenv("OPENIPDATA_TEST_PGSQL")
	if baseDSN == "" {
		t.Skip("set OPENIPDATA_TEST_PGSQL to run disposable Postgres integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	admin, err := pgx.Connect(ctx, baseDSN)
	if err != nil {
		t.Fatal(schema.HideDSN(err))
	}
	name := fmt.Sprintf("rdns_nets_it_%d", time.Now().UnixNano())
	if _, err = admin.Exec(ctx, `CREATE DATABASE `+name); err != nil {
		admin.Close(ctx)
		t.Fatal(err)
	}
	t.Cleanup(func() {
		admin.Exec(context.Background(), `DROP DATABASE `+name+` WITH (FORCE)`)
		admin.Close(context.Background())
	})
	dsn := baseDSN
	if strings.Contains(baseDSN, "://") {
		u, err := url.Parse(baseDSN)
		if err != nil {
			t.Fatal(err)
		}
		u.Path = "/" + name
		dsn = u.String()
	} else {
		dsn = baseDSN + " dbname=" + name // the last dbname wins in a key=value string
	}
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(schema.HideDSN(err))
	}
	t.Cleanup(func() { conn.Close(context.Background()) })
	return ctx, conn
}

func TestReadCustomerNetsPagesMatchOldQuery(t *testing.T) {
	ctx, conn := customerTestDB(t)
	var err error

	// A missing table means none.
	if nets, err := readCustomerNets(ctx, conn, customerWindow); err != nil || nets != nil {
		t.Fatalf("missing table: %v %v", nets, err)
	}
	if err = schema.EnsureRDNS(ctx, conn); err != nil {
		t.Fatal(err)
	}

	// 50 /24s: hosts in shuffled order, some empty names, some without any name, some outside the
	// window, and one with names that are not all set.
	for i := 0; i < 50; i++ {
		prefix := fmt.Sprintf("30.%d.%d.0/24", i/10, 200-i*3)
		hosts, names := []string{}, []string{}
		for k := 0; k < 1+i%5; k++ {
			h := (k*37 + i*11) % 250
			hosts = append(hosts, fmt.Sprintf("%s%d", prefix[:strings.LastIndex(prefix, ".")+1], h))
			if (i+k)%4 == 0 {
				names = append(names, "")
			} else {
				names = append(names, fmt.Sprintf("h%d-%d.city%d.isp.net", i, k, i%3))
			}
		}
		age := "1 day"
		if i%9 == 0 {
			age = "201 days"
		}
		country := "de"
		if i%2 == 0 {
			country = " US "
		}
		if _, err := conn.Exec(ctx, `INSERT INTO public.customer_name_networks VALUES ($1::cidr, $2, $3::inet[], $4::text[], now() - $5::text::interval)`,
			prefix, country, hosts, names, age); err != nil {
			t.Fatal(err)
		}
	}
	// A NULL name element and a host/name length difference (the old query dropped the NULL name).
	if _, err := conn.Exec(ctx, `INSERT INTO public.customer_name_networks VALUES ('40.0.0.0/24', 'FR', ARRAY['40.0.0.2','40.0.0.1']::inet[], ARRAY[NULL,'a.par.isp.net'], now())`); err != nil {
		t.Fatal(err)
	}

	want, err := oldReadCustomerNets(ctx, conn, customerWindow)
	if err != nil {
		t.Fatal(err)
	}
	if len(want) < 20 {
		t.Fatalf("test data too small: %d /24s", len(want))
	}
	old := customerPageRows
	defer func() { customerPageRows = old }()
	for _, page := range []int{7, 1, 50, 51, 20000} {
		customerPageRows = page
		got, err := readCustomerNets(ctx, conn, customerWindow)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("page %d: result differs from the old query (%d vs %d /24s)", page, len(got), len(want))
		}
	}
}
