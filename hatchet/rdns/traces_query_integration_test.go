package rdns

import (
	"context"
	"fmt"
	"math/rand"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"openipdata.org/hatchet/schema"
)

// oldTracesQuery is buildTracesQuery as it was until 2026-12-06 (the reference): the window
// functions sorted whole rows with their arrays.
func oldTracesQuery(withHops bool) string {
	col, inner := "", ""
	if withHops {
		inner = " hop_ips,"
		col = ",\n\t\tARRAY(SELECT host(h) FROM unnest(hop_ips) WITH ORDINALITY AS u(h, n) ORDER BY n)"
	}
	return `SELECT prefix::text, target_kind, host(target),
		ARRAY(SELECT host(c) FROM unnest(candidates) WITH ORDINALITY AS u(c, n) ORDER BY n), traced_at` + col + `
	FROM (
		SELECT prefix, target_kind, target, candidates,` + inner + ` traced_at,
		       row_number() OVER (PARTITION BY prefix, target_kind ORDER BY traced_at DESC) AS n,
		       max(traced_at) OVER (PARTITION BY prefix) AS newest
		FROM public.network_traces
		WHERE traced_at > now() - $1::text::interval) t
	WHERE n = 1 AND traced_at > newest - interval '1 hour'
	ORDER BY prefix, target_kind`
}

type tracesQueryRow struct {
	Prefix, Kind, Target string
	Cands, Hops          []string
	At                   time.Time
}

func readTraceRows(ctx context.Context, conn *pgx.Conn, q, window string, withHops bool) ([]tracesQueryRow, error) {
	rows, err := conn.Query(ctx, q, window)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []tracesQueryRow
	for rows.Next() {
		var r tracesQueryRow
		dest := []any{&r.Prefix, &r.Kind, &r.Target, &r.Cands, &r.At}
		if withHops {
			dest = append(dest, &r.Hops)
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func TestTracesQueryMatchesOldQueryIntegration(t *testing.T) {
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
	rng := rand.New(rand.NewSource(7))
	randIPs := func(n int) string {
		if n < 0 {
			return "NULL"
		}
		s := "ARRAY["
		for i := 0; i < n; i++ {
			if i > 0 {
				s += ","
			}
			s += fmt.Sprintf("'%d.%d.%d.%d'", 20+rng.Intn(200), rng.Intn(256), rng.Intn(256), 1+rng.Intn(254))
		}
		return s + "]::inet[]"
	}
	kinds := []string{"visitor", "gateway", "random"}
	for p := 0; p < 60; p++ {
		prefix := fmt.Sprintf("30.%d.%d.0/24", p/10, p)
		// A few rounds per prefix, minutes to days apart; each kind present in some of them.
		for round := 0; round < 1+p%4; round++ {
			base := time.Duration(round*(p%3+1)) * 20 * time.Minute
			if p%5 == 0 {
				base = time.Duration(round) * 50 * time.Hour // rounds far apart
			}
			if p%7 == 0 {
				base += 190 * 24 * time.Hour // outside both windows
			}
			for ki, k := range kinds {
				if (p+round+ki)%3 == 0 {
					continue
				}
				off := base + time.Duration(rng.Intn(70))*time.Minute + time.Duration(rng.Intn(1000))*time.Millisecond
				cands, hops := randIPs(rng.Intn(6)-1), randIPs(rng.Intn(9)-1)
				if _, err := conn.Exec(ctx, fmt.Sprintf(`INSERT INTO public.network_traces (prefix, target_kind, target, traced_at, hops, candidates, hop_ips)
					VALUES ($1::cidr, $2, '30.0.0.%d', now() - $3::bigint * interval '1 millisecond', '[]', %s, %s)`, 1+ki, cands, hops),
					prefix, k, off.Milliseconds()); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	for _, window := range []string{"7 days", "180 days"} {
		for _, withHops := range []bool{false, true} {
			want, err := readTraceRows(ctx, conn, oldTracesQuery(withHops), window, withHops)
			if err != nil {
				t.Fatal(err)
			}
			got, err := readTraceRows(ctx, conn, buildTracesQuery(withHops), window, withHops)
			if err != nil {
				t.Fatal(err)
			}
			if len(want) < 15 {
				t.Fatalf("%s hops=%v: test data too small: %d rows", window, withHops, len(want))
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("%s hops=%v: new query differs from old (%d vs %d rows)", window, withHops, len(got), len(want))
			}
		}
	}
}
