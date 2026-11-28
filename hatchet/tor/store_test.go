package tor

import (
	"context"
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"openipdata.org/hatchet/schema"
)

// Connection strings pgx cannot parse well enough to redact the password.
func TestConnectErrorHidesDSN(t *testing.T) {
	for _, dsn := range []string{"s3cr3t-password", "host=h pass=s3cr3t-password x"} {
		p := &Pipeline{DataDir: t.TempDir(), PGSQL: dsn}
		_, err := p.Sync(context.Background())
		if err == nil || strings.Contains(err.Error(), "s3cr3t") {
			t.Errorf("%q: err = %v", dsn, err)
		}
	}
}

// testConn makes a throwaway database on the server of OPENIPDATA_TEST_PGSQL.
func testConn(t *testing.T) (*pgx.Conn, string) {
	t.Helper()
	base := os.Getenv("OPENIPDATA_TEST_PGSQL")
	if base == "" {
		t.Skip("set OPENIPDATA_TEST_PGSQL to run disposable Postgres integration tests")
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatal(schema.HideDSN(err))
	}
	name := fmt.Sprintf("tor_it_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, `CREATE DATABASE `+name); err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	dsn := u.String()
	t.Cleanup(func() {
		admin.Exec(context.Background(), `DROP DATABASE `+name+` WITH (FORCE)`)
		admin.Close(context.Background())
	})
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(schema.HideDSN(err))
	}
	t.Cleanup(func() { conn.Close(context.Background()) })
	return conn, dsn
}

func mkList(at time.Time, addrs map[string]bool) *List {
	l := &List{Published: at, Addrs: map[netip.Addr]bool{}}
	for s, exit := range addrs {
		l.Addrs[netip.MustParseAddr(s)] = exit
	}
	return l
}

type torRow struct {
	first, last time.Time
	exit        *time.Time
}

func readRows(t *testing.T, conn *pgx.Conn) map[string]torRow {
	t.Helper()
	rows, err := conn.Query(context.Background(), `SELECT host(ip), first_seen_at, last_seen_at, exit_seen_at FROM public.tor_relays`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]torRow{}
	for rows.Next() {
		var ip string
		var r torRow
		if err := rows.Scan(&ip, &r.first, &r.last, &r.exit); err != nil {
			t.Fatal(err)
		}
		out[ip] = r
	}
	return out
}

func TestStore(t *testing.T) {
	conn, _ := testConn(t)
	ctx := context.Background()
	if err := schema.EnsureTor(ctx, conn); err != nil {
		t.Fatal(err)
	}
	t1 := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	list := mkList(t1, map[string]bool{"45.1.1.1": true, "45.1.1.2": false, "2a00:1::5": false})

	st, err := store(ctx, conn, list)
	if err != nil || st.Inserted != 3 || st.Updated != 0 || st.Pruned != 0 || st.Stored != 3 {
		t.Fatalf("first store: %+v %v", st, err)
	}
	rows := readRows(t, conn)
	if r := rows["45.1.1.1"]; !r.first.Equal(t1) || !r.last.Equal(t1) || r.exit == nil || !r.exit.Equal(t1) {
		t.Errorf("exit row: %+v", r)
	}
	if r := rows["45.1.1.2"]; r.exit != nil {
		t.Errorf("non-exit has exit_seen_at: %+v", r)
	}

	// the same list again changes nothing
	st, err = store(ctx, conn, list)
	if err != nil || st.Inserted != 0 || st.Updated != 0 || st.Stored != 3 {
		t.Fatalf("second store: %+v %v", st, err)
	}

	// a later list: 45.1.1.1 is no longer an exit, 45.1.1.2 becomes one, one address is new
	t2 := t1.Add(2 * time.Hour)
	st, err = store(ctx, conn, mkList(t2, map[string]bool{"45.1.1.1": false, "45.1.1.2": true, "45.1.1.3": false}))
	if err != nil || st.Inserted != 1 || st.Updated != 2 || st.Stored != 4 {
		t.Fatalf("third store: %+v %v", st, err)
	}
	rows = readRows(t, conn)
	if r := rows["45.1.1.1"]; !r.first.Equal(t1) || !r.last.Equal(t2) || r.exit == nil || !r.exit.Equal(t1) {
		t.Errorf("exit time lost: %+v", r)
	}
	if r := rows["45.1.1.2"]; r.exit == nil || !r.exit.Equal(t2) {
		t.Errorf("new exit: %+v", r)
	}
	if r := rows["2a00:1::5"]; !r.last.Equal(t1) {
		t.Errorf("missing address was touched: %+v", r)
	}

	// an older list never moves a time back
	st, err = store(ctx, conn, mkList(t1, map[string]bool{"45.1.1.1": true}))
	if err != nil || st.Inserted != 0 || st.Updated != 0 {
		t.Fatalf("older list: %+v %v", st, err)
	}

	// 90 days later only the addresses of that list stay
	t3 := t2.Add(pruneAfter + time.Hour)
	st, err = store(ctx, conn, mkList(t3, map[string]bool{"45.1.1.3": false}))
	if err != nil || st.Pruned != 3 || st.Stored != 1 {
		t.Fatalf("prune: %+v %v", st, err)
	}
	if _, ok := readRows(t, conn)["45.1.1.3"]; !ok {
		t.Error("current address pruned")
	}
}
