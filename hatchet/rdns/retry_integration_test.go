package rdns

import (
	"context"
	"fmt"
	"net/netip"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"openipdata.org/hatchet/ipdata"
	"openipdata.org/hatchet/schema"
)

// oldRetryFailedNamesQuery is the single statement retryFailedIPs ran until 2026-12-06 (the reference).
const oldRetryFailedNamesQuery = `WITH due AS MATERIALIZED (
SELECT n.ip, COALESCE(n.tried_at, n.resolved_at) AS last_tried_at FROM public.ip_ptr_names n
	WHERE (n.error_count > 0 OR (n.status = 'error' AND n.error_count IS NULL))
	  AND COALESCE(n.tried_at, n.resolved_at) <= now() - make_interval(secs => $2::int)
	  AND COALESCE(n.tried_at, n.resolved_at) <= now() - make_interval(secs => CASE
	    WHEN n.error_count >= 3 THEN $4::int WHEN n.error_count = 2 THEN $3::int ELSE $2::int END)
), candidates AS (
	SELECT unnest(t.candidates) AS ip FROM (
		SELECT DISTINCT ON (prefix, target_kind) prefix, target_kind, candidates
		FROM public.network_traces
		WHERE traced_at > now() - interval '` + locateWindow + `'
		ORDER BY prefix, target_kind, traced_at DESC
	) t
	UNION
	SELECT router_ip FROM public.rdns_geo_layer
	WHERE scope = 'traced' AND router_ip IS NOT NULL AND method IS DISTINCT FROM 'candidate_rule'
)
SELECT host(d.ip) FROM due d
JOIN candidates c ON c.ip = d.ip
WHERE NOT (d.ip = ANY($5::text[]::inet[]))
ORDER BY d.last_tried_at, d.ip
LIMIT $1`

func oldRetryFailedIPs(ctx context.Context, conn *pgx.Conn, limit int, asked []netip.Addr) ([]netip.Addr, error) {
	secs := func(n int) int { return int(errorBackoff(n).Seconds()) }
	skip := make([]string, len(asked))
	for i, ip := range asked {
		skip[i] = ip.String()
	}
	rows, err := conn.Query(ctx, oldRetryFailedNamesQuery, limit, secs(1), secs(2), secs(3), skip)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ips []netip.Addr
	for rows.Next() {
		var text string
		if err := rows.Scan(&text); err != nil {
			return nil, err
		}
		if ip, err := netip.ParseAddr(text); err == nil && ipdata.PublicV4(ip.Unmap()) {
			ips = append(ips, ip.Unmap())
		}
	}
	return ips, rows.Err()
}

func TestRetryFailedIPsMatchesOldQueryIntegration(t *testing.T) {
	dsn := newTestDB(t)
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(schema.HideDSN(err))
	}
	defer conn.Close(ctx)
	if err := schema.EnsureRDNS(ctx, conn); err != nil {
		t.Fatal(err)
	}
	ex := func(q string, args ...any) {
		t.Helper()
		if _, err := conn.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	name := func(i int) string {
		if i%50 == 7 {
			return fmt.Sprintf("10.0.0.%d", 1+i%200) // private: dropped by the filter, still in the old list
		}
		return fmt.Sprintf("40.0.%d.%d", i/200, 1+i%200)
	}
	// 300 names: the kind of row decided by i; the try times repeat (one fixed base time, not now()
	// per INSERT), so ties are broken by address, also across page boundaries.
	const n = 300
	base := time.Now().UTC().Truncate(time.Second)
	for i := 0; i < n; i++ {
		ip := name(i)
		age := fmt.Sprintf("%d days", 10+i%5) // due
		if i%9 == 0 {
			age = "1 minute" // not due
		}
		switch i % 6 {
		case 0, 1: // error counts 1, 2, 3
			ex(`INSERT INTO public.ip_ptr_names (ip, ptr, status, resolved_at, tried_at, error_count) VALUES ($1, NULL, 'error', $4::timestamptz - interval '60 days', $4::timestamptz - $2::text::interval, $3) ON CONFLICT DO NOTHING`, ip, age, 1+i%3, base)
		case 2: // legacy: status error, NULL count, no tried_at
			ex(`INSERT INTO public.ip_ptr_names (ip, ptr, status, resolved_at, error_count) VALUES ($1, NULL, 'error', $3::timestamptz - $2::text::interval, NULL) ON CONFLICT DO NOTHING`, ip, age, base)
		case 3: // count 3 tried 3 days ago: not due (7 days backoff)
			ex(`INSERT INTO public.ip_ptr_names (ip, ptr, status, resolved_at, tried_at, error_count) VALUES ($1, NULL, 'error', now(), now() - interval '3 days', 3) ON CONFLICT DO NOTHING`, ip)
		default: // ok
			ex(`INSERT INTO public.ip_ptr_names (ip, ptr, status, resolved_at, tried_at, error_count) VALUES ($1, 'a.b.c', 'ok', now() - interval '60 days', now() - interval '60 days', 0) ON CONFLICT DO NOTHING`, ip)
		}
	}
	// Traces: a name counts when the newest trace of its (prefix, kind) in the window lists it
	// among the candidates; older traces, traces outside the window and hop_ips do not count.
	const insertTrace = `INSERT INTO public.network_traces (prefix, target_kind, target, traced_at, hops, candidates, hop_ips) VALUES ($1, $2, '50.0.0.1', now() - $3::text::interval, '[]', $4::text[]::inet[], $5::text[]::inet[])`
	for i := 0; i < n; i++ {
		prefix := fmt.Sprintf("50.%d.%d.0/24", i/100, i%100)
		other := fmt.Sprintf("40.0.0.%d", 1+(i+1)%200)
		switch i % 8 {
		case 0, 1, 2: // the newest trace names it; an older one names another
			ex(insertTrace, prefix, "visitor", "1 day", []string{"9.9.9.9", name(i)}, nil)
			ex(insertTrace, prefix, "visitor", "5 days", []string{other}, nil)
		case 3: // only an older trace names it
			ex(insertTrace, prefix, "gateway", "3 days", []string{name(i)}, nil)
			ex(insertTrace, prefix, "gateway", "1 day", []string{"9.9.9.8"}, nil)
		case 4: // the only trace is outside the window
			ex(insertTrace, prefix, "random", "200 days", []string{name(i)}, nil)
		case 5: // named by hop_ips only, candidates NULL
			ex(insertTrace, prefix, "random", "1 day", nil, []string{name(i)})
		case 6: // another kind of the same prefix is newer: each (prefix, kind) is judged alone
			ex(insertTrace, prefix, "visitor", "30 days", []string{name(i)}, nil)
			ex(insertTrace, prefix, "random", "1 day", []string{"9.9.9.7"}, nil)
		case 7: // an unsorted multi-element array with the name last
			ex(insertTrace, prefix, "visitor", "2 days", []string{"200.1.1.1", "9.9.9.1", name(i)}, nil)
		}
	}
	// rdns_geo_layer: traced rows with and without a router, candidate_rule, other scopes.
	for i := 0; i < n; i++ {
		prefix := fmt.Sprintf("60.%d.%d.0/24", i/100, i%100)
		switch i % 9 {
		case 0: // traced, a rule router: counts
			ex(`INSERT INTO public.rdns_geo_layer (prefix, scope, country, city, router_ip, method) VALUES ($1, 'traced', 'DE', 'Berlin', $2, 'rdns_rule')`, prefix, name(i))
		case 1: // traced, NULL method: counts
			ex(`INSERT INTO public.rdns_geo_layer (prefix, scope, country, city, router_ip) VALUES ($1, 'traced', 'DE', 'Berlin', $2)`, prefix, name(i))
		case 2: // candidate_rule: does not count
			ex(`INSERT INTO public.rdns_geo_layer (prefix, scope, country, city, router_ip, method) VALUES ($1, 'traced', 'DE', 'Berlin', $2, 'candidate_rule')`, prefix, name(i))
		case 3: // wide scope: does not count
			ex(`INSERT INTO public.rdns_geo_layer (prefix, scope, country, city, router_ip, method) VALUES ($1, 'wide', 'DE', 'Berlin', $2, 'rdns_rule')`, prefix, name(i))
		case 4: // traced without a router
			ex(`INSERT INTO public.rdns_geo_layer (prefix, scope, country, city, method) VALUES ($1, 'traced', 'DE', 'Berlin', 'rdns_rule')`, prefix)
		}
	}
	ex(`ANALYZE`)

	oldChunk := retryChunk
	defer func() { retryChunk = oldChunk }()
	var asked []netip.Addr
	for k := 1; k < 80; k += 3 {
		asked = append(asked, netip.MustParseAddr(fmt.Sprintf("40.0.0.%d", k)))
	}
	all, err := oldRetryFailedIPs(ctx, conn, 100000, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) < 30 {
		t.Fatalf("test data off: %d referenced due names", len(all))
	}
	for _, chunk := range []int{7, 2000} {
		retryChunk = chunk
		for _, a := range [][]netip.Addr{nil, asked} {
			// The old statement limited before the public filter, the new one after it: compare
			// with the filtered full list cut at the limit.
			full, err := oldRetryFailedIPs(ctx, conn, 100000, a)
			if err != nil {
				t.Fatal(err)
			}
			for _, limit := range []int{0, 1, 5, 7, 8, 20, len(full) - 1, len(full), len(full) + 10, 100000} {
				want := full
				if limit <= 0 {
					want = nil
				} else if limit < len(want) {
					want = want[:limit]
				}
				got, err := retryFailedIPs(ctx, conn, limit, a)
				if err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(got, want) {
					t.Errorf("chunk %d asked %d limit %d: got %d ips, want %d (or the order differs)", chunk, len(a), limit, len(got), len(want))
				}
			}
		}
	}
	// Nothing due any more: nothing.
	ex(`UPDATE public.ip_ptr_names SET tried_at = now(), resolved_at = now()`)
	if got, err := retryFailedIPs(ctx, conn, 10, nil); err != nil || len(got) != 0 {
		t.Errorf("nothing due: %v %v", got, err)
	}
}
