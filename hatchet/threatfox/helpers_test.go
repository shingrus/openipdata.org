package threatfox

import (
	"archive/zip"
	"context"
	"fmt"
	"io"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"openipdata.org/hatchet/schema"
)

func makeZipTo(t *testing.T, w io.Writer, files map[string]string) {
	t.Helper()
	zw := zip.NewWriter(w)
	for name, body := range files {
		f, _ := zw.Create(name)
		f.Write([]byte(body))
	}
	zw.Close()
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
	name := fmt.Sprintf("tf_it_%d", time.Now().UnixNano())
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
