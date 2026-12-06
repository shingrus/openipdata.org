package risk

import (
	"context"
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

	d1, cached, err := readNetworksCached(ctx, conn, testNow)
	if err != nil || cached || len(d1.Prefixes) != 1 {
		t.Fatalf("first run: cached %v err %v", cached, err)
	}
	d2, cached, err := readNetworksCached(ctx, conn, testNow.Add(time.Hour))
	if err != nil || !cached || len(d2.Prefixes) != 1 || d2.Networks != d1.Networks {
		t.Fatalf("second run: cached %v err %v", cached, err)
	}

	// a new UTC day reads again
	if _, cached, err = readNetworksCached(ctx, conn, testNow.Add(24*time.Hour)); err != nil || cached {
		t.Fatalf("new day: cached %v err %v", cached, err)
	}

	// a new row (newer seen_at) reads again and the result has it
	insertASN(t, conn, 2, `{"metadata":{"category":"isp"},"prefixes":{"ipv4":["20.1.0.0/24"]}}`, "now() + interval '1 minute'")
	d3, cached, err := readNetworksCached(ctx, conn, testNow.Add(24*time.Hour))
	if err != nil || cached || len(d3.Prefixes) != 2 || d3.Networks != 2 {
		t.Fatalf("after insert: cached %v err %v prefixes %d", cached, err, len(d3.Prefixes))
	}
	// a changed row with a newer seen_at reads again
	if _, err := conn.Exec(ctx, `UPDATE public.asn SET json = $1, seen_at = now() + interval '2 minutes' WHERE asn = 1`,
		`{"metadata":{"category":"isp"},"prefixes":{"ipv4":["20.0.0.0/24","20.2.0.0/24"]}}`); err != nil {
		t.Fatal(err)
	}
	d4, cached, err := readNetworksCached(ctx, conn, testNow.Add(24*time.Hour))
	if err != nil || cached || len(d4.Prefixes) != 3 || d4.HostingNetworks != 0 {
		t.Fatalf("after update: cached %v err %v prefixes %d", cached, err, len(d4.Prefixes))
	}
	if _, cached, _ = readNetworksCached(ctx, conn, testNow.Add(24*time.Hour)); !cached {
		t.Error("unchanged data must come from the cache")
	}

	// an error never stores and never serves
	resetCaches()
	dead, cancel := context.WithCancel(ctx)
	cancel()
	if _, cached, err = readNetworksCached(dead, conn, testNow); err == nil || cached {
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
	// the missing table is not cached
	if _, _, ok, cached, err := readConnectionCached(ctx, conn, testNow); err != nil || ok || cached {
		t.Fatalf("missing table: ok %v cached %v err %v", ok, cached, err)
	}
	if err := schema.EnsureRDNS(ctx, conn); err != nil {
		t.Fatal(err)
	}
	if _, _, ok, cached, err := readConnectionCached(ctx, conn, testNow); err != nil || ok || cached {
		t.Fatalf("no rows: ok %v cached %v err %v", ok, cached, err)
	}
	ins := `INSERT INTO public.customer_name_networks (prefix, country, hosts, names, sampled_at) VALUES ($1, 'US', ARRAY['8.8.8.2']::inet[], $2, $3)`
	if _, err := conn.Exec(ctx, ins, "8.8.8.0/24", []string{"dyn-1.x.net"}, testNow.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	r1, bad1, ok, cached, err := readConnectionCached(ctx, conn, testNow)
	if err != nil || !ok || cached || len(r1.rows) != 1 {
		t.Fatalf("first run: ok %v cached %v err %v", ok, cached, err)
	}
	// the caller changes the kinds map (Collect does); the cache must not follow
	r1.kinds["mobile"] += 5
	r2, bad2, ok, cached, err := readConnectionCached(ctx, conn, testNow.Add(time.Hour))
	if err != nil || !ok || !cached || len(r2.rows) != 1 || bad2 != bad1 || r2.kinds["mobile"] != 0 || r2.kinds["residential"] != 1 {
		t.Fatalf("second run: ok %v cached %v err %v res %+v", ok, cached, err, r2)
	}
	// a new UTC day reads again
	if _, _, _, cached, err = readConnectionCached(ctx, conn, testNow.Add(24*time.Hour)); err != nil || cached {
		t.Fatalf("new day: cached %v err %v", cached, err)
	}
	// a row with a newer sampled_at reads again and the result has it
	if _, err := conn.Exec(ctx, ins, "8.8.10.0/24", []string{"mobile-1.x.net"}, testNow); err != nil {
		t.Fatal(err)
	}
	r3, _, ok, cached, err := readConnectionCached(ctx, conn, testNow.Add(24*time.Hour))
	if err != nil || !ok || cached || len(r3.rows) != 2 || r3.kinds["mobile"] != 1 {
		t.Fatalf("after insert: ok %v cached %v err %v res %+v", ok, cached, err, r3)
	}
	// an error never stores
	resetCaches()
	dead, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, _, _, err = readConnectionCached(dead, conn, testNow); err == nil {
		t.Fatal("cancelled read must fail")
	}
	if connCache.key != "" {
		t.Error("a failed read was stored")
	}
}
