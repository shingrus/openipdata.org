package risk

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"openipdata.org/hatchet/schema"
)

func TestCacheKey(t *testing.T) {
	a := time.Date(2026, 11, 28, 23, 59, 0, 0, time.UTC)
	if cacheKey("v", a) != cacheKey("v", a.Add(-time.Hour)) {
		t.Error("same UTC day must give the same key")
	}
	if cacheKey("v", a) == cacheKey("v", a.Add(2*time.Minute)) {
		t.Error("a new UTC day must give a new key")
	}
	if cacheKey("v", a) == cacheKey("w", a) {
		t.Error("a new version must give a new key")
	}
	// the day is taken in UTC whatever the location of the time
	loc := time.FixedZone("x", 5*3600)
	if cacheKey("v", a) != cacheKey("v", a.In(loc)) {
		t.Error("key must not depend on the location")
	}
}

func TestConnSlot(t *testing.T) {
	at := func(h, m int) time.Time { return time.Date(2026, 12, 6, h, m, 0, 0, time.UTC) }
	for _, c := range []struct {
		a, b time.Time
		same bool
	}{
		{at(0, 0), at(5, 59), true}, {at(5, 59), at(6, 0), false}, {at(6, 33), at(11, 33), true},
		{at(12, 0), at(18, 0), false}, {at(18, 33), at(23, 59), true}, {at(23, 59), at(23, 59).Add(time.Minute), false},
	} {
		if (connSlot(c.a) == connSlot(c.b)) != c.same {
			t.Errorf("%v / %v: same slot %v, want %v", c.a, c.b, !c.same, c.same)
		}
	}
	loc := time.FixedZone("x", 5*3600)
	if connSlot(at(4, 0)) != connSlot(at(4, 0).In(loc)) {
		t.Error("the slot depends on the time zone")
	}
}

func TestCloneConnIsIndependent(t *testing.T) {
	r := connResult{kinds: map[string]int{"mobile": 1}}
	c := cloneConn(r)
	c.kinds["mobile"]++
	if r.kinds["mobile"] != 1 {
		t.Error("cloneConn shares the kinds map")
	}
}

func TestNetworksCache(t *testing.T) {
	resetCaches()
	t.Cleanup(resetCaches)
	conn, _ := testConn(t)
	ctx := context.Background()
	if err := schema.Ensure(ctx, conn); err != nil {
		t.Fatal(err)
	}
	insertASN(t, conn, 1, `{"metadata":{"category":"hosting"},"prefixes":{"ipv4":["20.0.0.0/24"]}}`, "now()")

	d1, cached, err := readNetworksCached(ctx, conn, testNow, noUsers)
	if err != nil || cached || len(d1.Prefixes) != 1 {
		t.Fatalf("first run: cached %v err %v", cached, err)
	}
	d2, cached, err := readNetworksCached(ctx, conn, testNow.Add(time.Hour), noUsers)
	if err != nil || !cached || len(d2.Prefixes) != 1 || d2.Networks != d1.Networks {
		t.Fatalf("second run: cached %v err %v", cached, err)
	}

	// a new UTC day reads again
	if _, cached, err = readNetworksCached(ctx, conn, testNow.Add(24*time.Hour), noUsers); err != nil || cached {
		t.Fatalf("new day: cached %v err %v", cached, err)
	}

	// a new row (newer seen_at) reads again and the result has it
	insertASN(t, conn, 2, `{"metadata":{"category":"isp"},"prefixes":{"ipv4":["20.1.0.0/24"]}}`, "now() + interval '1 minute'")
	d3, cached, err := readNetworksCached(ctx, conn, testNow.Add(24*time.Hour), noUsers)
	if err != nil || cached || len(d3.Prefixes) != 2 || d3.Networks != 2 {
		t.Fatalf("after insert: cached %v err %v prefixes %d", cached, err, len(d3.Prefixes))
	}
	// a changed row with a newer seen_at reads again
	if _, err := conn.Exec(ctx, `UPDATE public.asn SET json = $1, seen_at = now() + interval '2 minutes' WHERE asn = 1`,
		`{"metadata":{"category":"isp"},"prefixes":{"ipv4":["20.0.0.0/24","20.2.0.0/24"]}}`); err != nil {
		t.Fatal(err)
	}
	d4, cached, err := readNetworksCached(ctx, conn, testNow.Add(24*time.Hour), noUsers)
	if err != nil || cached || len(d4.Prefixes) != 3 || d4.HostingNetworks != 0 {
		t.Fatalf("after update: cached %v err %v prefixes %d", cached, err, len(d4.Prefixes))
	}
	if _, cached, _ = readNetworksCached(ctx, conn, testNow.Add(24*time.Hour), noUsers); !cached {
		t.Error("unchanged data must come from the cache")
	}

	// an error never stores and never serves
	resetCaches()
	dead, cancel := context.WithCancel(ctx)
	cancel()
	if _, cached, err = readNetworksCached(dead, conn, testNow, noUsers); err == nil || cached {
		t.Fatalf("cancelled: cached %v err %v", cached, err)
	}
	if netsCache.data != nil {
		t.Error("a failed read was stored")
	}
}

func TestConnectionCache(t *testing.T) {
	resetCaches()
	t.Cleanup(resetCaches)
	conn, _ := testConn(t)
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), connFileName)
	rcc := func(c context.Context, now time.Time) (connOutcome, error) {
		return readConnectionCached(c, pgConnSource{conn: conn}, path, now, nil)
	}
	// the missing table is not cached
	if out, err := rcc(ctx, testNow); err != nil || out.ok || out.cached {
		t.Fatalf("missing table: %+v err %v", out, err)
	}
	if err := schema.EnsureRDNS(ctx, conn); err != nil {
		t.Fatal(err)
	}
	if out, err := rcc(ctx, testNow); err != nil || out.ok || out.cached || out.stale {
		t.Fatalf("no rows: %+v err %v", out, err)
	}
	ins := `INSERT INTO public.customer_name_networks (prefix, country, hosts, names, sampled_at) VALUES ($1, 'US', ARRAY['8.8.8.2']::inet[], $2, $3)`
	if _, err := conn.Exec(ctx, ins, "8.8.8.0/24", []string{"dyn-1.x.net"}, testNow.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	r1, err := rcc(ctx, testNow)
	if err != nil || !r1.ok || r1.cached || r1.stale || len(r1.res.rows) != 1 || r1.read != 1 || !r1.readUntil.Equal(testNow.Add(-time.Hour)) {
		t.Fatalf("first run: %+v err %v", r1, err)
	}
	// the caller changes the kinds map (Collect does); the cache must not follow
	r1.res.kinds["mobile"] += 5
	r2, err := rcc(ctx, testNow.Add(time.Hour))
	if err != nil || !r2.ok || !r2.cached || len(r2.res.rows) != 1 || r2.bad != r1.bad || r2.res.kinds["mobile"] != 0 || r2.res.kinds["residential"] != 1 || r2.read != 0 {
		t.Fatalf("second run: %+v err %v", r2, err)
	}
	// a new row within the same 6-hour slot waits for the next slot
	if _, err := conn.Exec(ctx, ins, "8.8.10.0/24", []string{"mobile-1.x.net"}, testNow); err != nil {
		t.Fatal(err)
	}
	r3, err := rcc(ctx, testNow.Add(3*time.Hour+59*time.Minute))
	if err != nil || !r3.ok || !r3.cached || len(r3.res.rows) != 1 {
		t.Fatalf("same slot: %+v err %v", r3, err)
	}
	// the next slot (00 UTC of the next day) reads only what is new (the overlap included) and has it
	r4, err := rcc(ctx, testNow.Add(4*time.Hour))
	if err != nil || !r4.ok || r4.cached || r4.stale || len(r4.res.rows) != 2 || r4.res.kinds["mobile"] != 1 || r4.read != 2 {
		t.Fatalf("next slot: %+v err %v", r4, err)
	}

	// The table fails to be read (a view in its place that raises an error): the saved file, read to
	// the end before, stands in as stale and the slot is not marked done; without the file the
	// result of the earlier slot in the process does; with neither the flag is skipped. Never an error.
	for _, q := range []string{
		`ALTER TABLE public.customer_name_networks RENAME TO customer_name_networks_real`,
		`CREATE VIEW public.customer_name_networks AS SELECT prefix, country, hosts,
			names || ARRAY[(1 / (length(prefix::text) - length(prefix::text)))::text] AS names, sampled_at FROM public.customer_name_networks_real`,
	} {
		if _, err := conn.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	key := connCache.key
	next := testNow.Add(10 * time.Hour)
	f1, err := rcc(ctx, next)
	if err != nil || !f1.ok || !f1.stale || f1.cached || len(f1.res.rows) != 2 || connCache.key != key {
		t.Fatalf("failed read with a file: %+v err %v key %q", f1, err, connCache.key)
	}
	os.Remove(path)
	f2, err := rcc(ctx, next)
	if err != nil || !f2.ok || !f2.stale || len(f2.res.rows) != 2 || connCache.key != key {
		t.Fatalf("failed read, earlier slot: %+v err %v", f2, err)
	}
	resetCaches()
	f3, err := rcc(ctx, next)
	if err != nil || f3.ok || f3.stale {
		t.Fatalf("failed read, nothing: %+v err %v", f3, err)
	}
	if _, err := os.Stat(path); err == nil {
		t.Error("a read that got nothing wrote a file")
	}

	// a cancelled context is an error and stores nothing
	resetCaches()
	dead, cancel := context.WithCancel(ctx)
	cancel()
	if _, err = rcc(dead, testNow); err == nil {
		t.Fatal("cancelled read must fail")
	}
	if connCache.key != "" {
		t.Error("a failed read was stored")
	}
}
