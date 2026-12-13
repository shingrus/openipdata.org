package rdns

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"openipdata.org/hatchet/schema"
)

// TestCustomerNamesFileMatchesFullRead runs the real statements of the saved customer names
// (customercache.go) against Postgres: after a full read saved the file and the table changed, the
// incremental read must give exactly what a full read gives, at every page size.
func TestCustomerNamesFileMatchesFullRead(t *testing.T) {
	ctx, conn := customerTestDB(t)
	if err := schema.EnsureRDNS(ctx, conn); err != nil {
		t.Fatal(err)
	}
	insert := func(prefix, age string, names ...string) {
		t.Helper()
		hosts := make([]string, len(names))
		for k := range names {
			hosts[k] = fmt.Sprintf("%s%d", prefix[:len(prefix)-len("0/24")], 200-k*7)
		}
		if _, err := conn.Exec(ctx, `INSERT INTO public.customer_name_networks VALUES ($1::cidr, 'US', $2::inet[], $3::text[], now() - $4::text::interval)
			ON CONFLICT (prefix) DO UPDATE SET hosts = excluded.hosts, names = excluded.names, sampled_at = excluded.sampled_at`,
			prefix, hosts, names, age); err != nil {
			t.Fatal(err)
		}
	}
	// 40 /24s sampled days ago in shuffled address order, 12 that share one sampled_at (they span
	// pages), one that leaves the 200-day window during the test and one already outside it.
	for i := 0; i < 40; i++ {
		insert(fmt.Sprintf("30.%d.%d.0/24", i%4, 250-i*5), fmt.Sprintf("%d days", 2+i%30), fmt.Sprintf("a%d.den.isp.net", i), "", fmt.Sprintf("b%d.den.isp.net", i))
	}
	if _, err := conn.Exec(ctx, `INSERT INTO public.customer_name_networks
		SELECT ('31.0.' || n || '.0/24')::cidr, 'DE', ARRAY[('31.0.' || n || '.9')::inet], ARRAY['h' || n || '.fra.isp.net'], now() - interval '3 hours'
		FROM generate_series(1, 12) n`); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `INSERT INTO public.customer_name_networks VALUES ('32.0.0.0/24', 'FR', ARRAY['32.0.0.1']::inet[], ARRAY['x.par.isp.net'], now() - interval '200 days' + interval '2 seconds')`); err != nil {
		t.Fatal(err)
	}
	insert("32.0.1.0/24", "201 days", "old.par.isp.net")

	src := pgCustomerSource{conn: conn, window: customerWindow}
	path := filepath.Join(t.TempDir(), customerCacheFile)
	first, st, err := loadCustomerNets(ctx, src, path, time.Now(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !st.Full || st.FullReason != customerFullNoFile || st.Read != 53 || len(first) != 53 {
		t.Fatalf("first read: %+v, %d /24s", st, len(first))
	}
	if want, err := readCustomerNets(ctx, conn, customerWindow); err != nil || !reflect.DeepEqual(first, want) {
		t.Fatalf("first read differs from the full read: %v", err)
	}
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	// The table changes: new /24s (one before every saved address, 9 with one sampled_at), a /24
	// sampled again with other names, one sampled again without a name, one committed late (its
	// sampled_at is before the newest already read, inside the overlap), and the 200-day row ages out.
	time.Sleep(2500 * time.Millisecond)
	insert("29.0.0.0/24", "0 seconds", "new.sea.isp.net")
	if _, err := conn.Exec(ctx, `INSERT INTO public.customer_name_networks
		SELECT ('33.0.' || n || '.0/24')::cidr, 'DE', ARRAY[('33.0.' || n || '.9')::inet], ARRAY['n' || n || '.muc.isp.net'], now()
		FROM generate_series(1, 9) n`); err != nil {
		t.Fatal(err)
	}
	insert("30.0.250.0/24", "0 seconds", "c.slc.isp.net", "d.slc.isp.net")
	insert("30.1.245.0/24", "0 seconds", "", "")
	insert("31.0.200.0/24", "3 hours 20 minutes", "late.fra.isp.net")

	want, err := readCustomerNets(ctx, conn, customerWindow)
	if err != nil {
		t.Fatal(err)
	}
	if len(want) != 53-1-1+1+9+1 {
		t.Fatalf("test data: %d /24s in the full read", len(want))
	}
	old := customerPageRows
	defer func() { customerPageRows = old }()
	for _, page := range []int{1, 2, 3, 7, 20000} {
		customerPageRows = page
		if err := os.WriteFile(path, saved, 0o640); err != nil {
			t.Fatal(err)
		}
		got, st, err := loadCustomerNets(ctx, src, path, time.Now(), nil)
		if err != nil {
			t.Fatal(err)
		}
		// 13 new or changed rows and the 12 rows of the overlap hour before the newest row read.
		if st.Full || st.Read != 13+12 {
			t.Fatalf("page %d: %+v", page, st)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("page %d: the incremental read differs from the full read (%d vs %d /24s)", page, len(got), len(want))
		}
		// The file it saved gives the same again, with nothing new but the overlap.
		again, st, err := loadCustomerNets(ctx, src, path, time.Now(), nil)
		if err != nil || st.Full || !reflect.DeepEqual(again, want) {
			t.Fatalf("page %d: second incremental read: %+v %v", page, st, err)
		}
	}
}

// TestCustomerNamesFullReadContinuesOnPostgres stops a full read after three pages (a cancelled
// context, as a timeout would), changes the table, and lets the next call continue from the saved
// partial file with the real statements: the result must be what a full read gives.
func TestCustomerNamesFullReadContinuesOnPostgres(t *testing.T) {
	ctx, conn := customerTestDB(t)
	if err := schema.EnsureRDNS(ctx, conn); err != nil {
		t.Fatal(err)
	}
	put := func(prefix, name string) {
		t.Helper()
		if _, err := conn.Exec(ctx, upsertSampledSQL, prefix, "US", []string{prefix[:len(prefix)-len("0/24")] + "9"}, []string{name}); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 60; i++ {
		put(fmt.Sprintf("30.%d.%d.0/24", i/20, 10+i*3), fmt.Sprintf("h%d.den.isp.net", i))
	}
	old := customerPageRows
	defer func() { customerPageRows = old }()
	customerPageRows = 7

	src := pgCustomerSource{conn: conn, window: customerWindow}
	dir := t.TempDir()
	path, partial := filepath.Join(dir, customerCacheFile), filepath.Join(dir, customerPartialFile)
	stopCtx, stop := context.WithCancel(ctx)
	defer stop()
	_, st, err := loadCustomerNets(stopCtx, stopAfterPages{src, 3, stop}, path, time.Now(), nil)
	if err == nil || st.Read != 21 {
		t.Fatalf("stopped read: %+v %v", st, err)
	}
	if _, err := os.Stat(partial); err != nil {
		t.Fatalf("no partial file: %v", err)
	}
	if _, err := os.Stat(path); err == nil {
		t.Fatal("a main file was written by a failed full read")
	}

	// Between the attempts: a /24 already read gets another name, a new /24 sorts before the
	// cursor, another after it.
	put("30.0.10.0/24", "again.slc.isp.net")
	put("29.0.0.0/24", "new.sea.isp.net")
	put("31.0.0.0/24", "new.bos.isp.net")
	want, err := readCustomerNets(ctx, conn, customerWindow)
	if err != nil || len(want) != 62 {
		t.Fatalf("full read: %d /24s %v", len(want), err)
	}
	got, st, err := loadCustomerNets(ctx, src, path, time.Now(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !st.Full || st.Resumed != 21 {
		t.Fatalf("continued read: %+v", st)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("the continued full read differs from a full read (%d vs %d /24s)", len(got), len(want))
	}
	if _, err := os.Stat(partial); err == nil {
		t.Fatal("the partial file is still there")
	}
	// The file it saved serves the next rebuild incrementally.
	again, st, err := loadCustomerNets(ctx, src, path, time.Now(), nil)
	if err != nil || st.Full || !reflect.DeepEqual(again, want) {
		t.Fatalf("incremental read after it: %+v %v", st, err)
	}
}

// stopAfterPages cancels the context after n pages of a full read, so the read fails before the next page.
type stopAfterPages struct {
	pgCustomerSource
	n    int
	stop context.CancelFunc
}

func (s stopAfterPages) full(ctx context.Context, cutoff time.Time, after string, add func([]customerRow)) error {
	pages := 0
	return s.pgCustomerSource.full(ctx, cutoff, after, func(rows []customerRow) {
		add(rows)
		if pages++; pages == s.n {
			s.stop()
		}
	})
}
