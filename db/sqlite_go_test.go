//go:build !(cgo && sqlite_fts5 && sqlite_math_functions && sqlite_dbstat && sqlite_stat4)

package db

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
)

func TestCachedQueryAllocatesNoMoreThanTheDriver(t *testing.T) {
	ctx := context.Background()
	allocs := func(pool *sql.DB) float64 {
		t.Helper()
		pool.SetMaxOpenConns(1)
		t.Cleanup(func() { pool.Close() })
		if _, err := pool.ExecContext(ctx, things+`; INSERT INTO things (name) VALUES ('a'), ('b')`); err != nil {
			t.Fatal(err)
		}
		return testing.AllocsPerRun(100, func() {
			var id int64
			var name string
			if err := pool.QueryRowContext(ctx, `SELECT id, name FROM things WHERE id = ?`, 2).Scan(&id, &name); err != nil {
				t.Fatal(err)
			}
		})
	}
	c, err := sqliteConnector(filepath.Join(t.TempDir(), "driver.sqlite3"), false)
	if err != nil {
		t.Fatal(err)
	}
	driver := allocs(sql.OpenDB(c))
	cached, err := sqlitePool(filepath.Join(t.TempDir(), "cached.sqlite3"), false)
	if err != nil {
		t.Fatal(err)
	}
	if got := allocs(cached); got > driver {
		t.Errorf("a cached query allocates %v times, the driver alone %v: the cache's rows hide a driver fast path", got, driver)
	}
}
