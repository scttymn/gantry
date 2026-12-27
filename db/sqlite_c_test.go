//go:build cgo && sqlite_fts5 && sqlite_math_functions && sqlite_dbstat && sqlite_stat4

package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestSQLiteCValuesAndTimes(t *testing.T) {
	d := sqliteOne(t)
	mustExec(t, d, `CREATE TABLE kinds (id integer PRIMARY KEY, n integer, f real, s text, b blob, ok boolean,
		at datetime, d date, ts timestamp, dec decimal(10,2), any)`)
	paris := time.FixedZone("Paris", 2*60*60)
	at := time.Date(2026, 10, 13, 12, 30, 0, 123456789, paris)
	for _, row := range [][]any{
		{1, int64(7), 1.5, "text", []byte{0, 1, 2}, true, at, at, at, "12.50", "x"},
		{2, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil},
		{3, int64(-1), 0.0, "", []byte{}, false, at.UTC(), "2026-10-13", "2026-10-13T12:30:00Z", 0, []byte(nil)},
		{4, int64(1 << 62), 1e300, "ünïcødé", []byte("blob"), int64(2), "2026-10-13 12:30", "2026-10-13T12:30", at.String(), 1.25, 3},
		{5, int64(0), -0.5, "not a time", nil, int64(0), "not a time", "", "2026-10-13 12:30:00.5", "x", nil},
		{6, int64(1), 0.0, "", nil, int64(1), at.UTC().String() + " m=+0.001", "2026-10-13", "2026-10-13 10:30:00.123456789 +0000 UTC", 0, nil},
	} {
		mustExec(t, d, `INSERT OR REPLACE INTO kinds VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, row...)
	}

	got := queryAnswer(d, `SELECT * FROM kinds ORDER BY id`)
	if got.Err != "" {
		t.Fatalf("select kinds: %s", got.Err)
	}
	wantRows := [][]any{
		{int64(1), int64(7), 1.5, "text", []byte{0, 1, 2}, int64(1), at.UTC(), at.UTC(), at.UTC(), 12.5, "x"},
		{int64(2), nil, nil, nil, nil, nil, nil, nil, nil, nil, nil},
		{int64(3), int64(-1), 0.0, "", []byte{}, int64(0), at.UTC(), time.Date(2026, 10, 13, 0, 0, 0, 0, time.UTC), time.Date(2026, 10, 13, 12, 30, 0, 0, time.UTC), int64(0), nil},
		{int64(4), int64(1 << 62), 1e300, "ünïcødé", []byte("blob"), int64(2), time.Date(2026, 10, 13, 12, 30, 0, 0, time.UTC), time.Date(2026, 10, 13, 12, 30, 0, 0, time.UTC), at.String(), 1.25, int64(3)},
		{int64(5), int64(0), -0.5, "not a time", nil, int64(0), "not a time", "", time.Date(2026, 10, 13, 12, 30, 0, 500000000, time.UTC), "x", nil},
		{int64(6), int64(1), 0.0, "", nil, int64(1), at.UTC(), time.Date(2026, 10, 13, 0, 0, 0, 0, time.UTC), at.UTC(), int64(0), nil},
	}
	if !reflect.DeepEqual(got.Rows, wantRows) {
		t.Fatalf("rows mismatch:\ngot:  %#v\nwant: %#v", got.Rows, wantRows)
	}

	var kind string
	if err := d.QueryRow(`SELECT typeof(at) FROM kinds WHERE id = 1`).Scan(&kind); err != nil || kind != "text" {
		t.Errorf("typeof(at) = %q, %v; want text", kind, err)
	}

	var count int64
	var sum float64
	var concat string
	if err := d.QueryRow(`SELECT count(*), sum(f), group_concat(s) FROM kinds`).Scan(&count, &sum, &concat); err != nil {
		t.Fatal(err)
	}
	if count != 6 || sum != 1e300 || concat != "text,,ünïcødé,not a time," {
		t.Errorf("aggregates = (%d, %g, %q)", count, sum, concat)
	}
}

func TestSQLiteCParameters(t *testing.T) {
	d := sqliteOne(t)

	var a int64
	var b string
	if err := d.QueryRow(`SELECT ?, ?`, 1, "two").Scan(&a, &b); err != nil || a != 1 || b != "two" {
		t.Errorf("positional ?: (%d, %q, %v)", a, b, err)
	}

	var joined string
	if err := d.QueryRow(`SELECT $2 || $1 || $2`, "b", "a").Scan(&joined); err != nil || joined != "aba" {
		t.Errorf("$2 || $1 || $2 = %q, %v; want aba", joined, err)
	}

	var first, second string
	if err := d.QueryRow(`SELECT ?2, ?1`, "b", "a").Scan(&first, &second); err != nil || first != "a" || second != "b" {
		t.Errorf("?2, ?1 = (%q, %q, %v); want (a, b)", first, second, err)
	}

	var x, y, z int64
	if err := d.QueryRow(`SELECT :x, @y, $z`, sql.Named("x", 1), sql.Named("y", 2), sql.Named("z", 3)).Scan(&x, &y, &z); err != nil || x != 1 || y != 2 || z != 3 {
		t.Errorf("named params = (%d, %d, %d, %v); want (1, 2, 3)", x, y, z, err)
	}

	if err := d.QueryRow(`SELECT ?, ?`, 1).Scan(&a, &b); err == nil || !strings.Contains(err.Error(), "missing argument") {
		t.Errorf("missing positional arg: %v", err)
	}

	if err := d.QueryRow(`SELECT :missing`, sql.Named("x", 1)).Scan(&a); err == nil || !strings.Contains(err.Error(), `missing named argument "missing"`) {
		t.Errorf("missing named arg: %v", err)
	}

	if err := d.QueryRow(`SELECT ?`, 1, 2).Scan(&a); err != nil || a != 1 {
		t.Errorf("extra positional arg = (%d, %v); want (1, nil)", a, err)
	}

	if err := d.QueryRow(`SELECT $1`, sql.Named("x", 1)).Scan(&a); err != nil || a != 1 {
		t.Errorf("ordinal named arg = (%d, %v); want (1, nil)", a, err)
	}

	if _, err := d.Exec(`SELECT ?`, struct{}{}); err == nil {
		t.Error("invalid driver.Value type should fail")
	}
}

func TestSQLiteCScriptsAndEmptySQL(t *testing.T) {
	d := sqliteOne(t)
	mustExec(t, d, `CREATE TABLE things (id integer PRIMARY KEY, name text NOT NULL UNIQUE)`)

	mustExec(t, d, `INSERT INTO things (name) VALUES (?1 || 'a'); INSERT INTO things (name) VALUES (?1 || 'b')`, "t")

	var count int64
	if err := d.QueryRow(`INSERT INTO things (name) VALUES (?1 || 'c'); SELECT count(*) FROM things`, "t").Scan(&count); err != nil || count != 3 {
		t.Fatalf("insert+select script = (%d, %v); want 3", count, err)
	}

	var n int64
	if err := d.QueryRow(`SELECT 1; SELECT 2`).Scan(&n); err != nil || n != 2 {
		t.Errorf("SELECT 1; SELECT 2 = (%d, %v); want 2", n, err)
	}

	if got := queryAnswer(d, `SELECT 1 AS one; DELETE FROM things WHERE name = 'nobody'`); got.Err != "" || len(got.Rows) != 0 {
		t.Errorf("SELECT then trailing DELETE = %+v; want no rows", got)
	}

	if got := queryAnswer(d, `SELECT 1 AS one; DELETE FROM things WHERE name = 'nobody'; `); got.Err != "" || !reflect.DeepEqual(got.Rows, [][]any{{int64(1)}}) {
		t.Errorf("SELECT then DELETE with trailing space = %+v; want [[1]]", got)
	}

	if got := queryAnswer(d, `DELETE FROM things WHERE name = 'nobody'; SELECT 2 AS two; -- the end`); got.Err != "" || !reflect.DeepEqual(got.Rows, [][]any{{int64(2)}}) {
		t.Errorf("DELETE then SELECT with trailing comment = %+v; want [[2]]", got)
	}

	if got := queryAnswer(d, `DELETE FROM things WHERE name = 'nobody'; DELETE FROM things WHERE name = 'no one'`); got.Err != "" || len(got.Rows) != 0 {
		t.Errorf("two DELETEs as query = %+v; want no rows", got)
	}

	res, err := d.Exec(`UPDATE things SET name = name || '!' WHERE name LIKE ?; -- the end`, "t%")
	if err != nil {
		t.Fatal(err)
	}
	if affected, err := res.RowsAffected(); err != nil || affected != 3 {
		t.Errorf("UPDATE affected = (%d, %v); want 3", affected, err)
	}

	if got := queryAnswer(d, `SELECT name FROM things ORDER BY id`); got.Err != "" || !reflect.DeepEqual(got.Rows, [][]any{{"ta!"}, {"tb!"}, {"tc!"}}) {
		t.Errorf("names after update = %+v", got)
	}

	for _, empty := range []string{"", "   ", "-- only a comment"} {
		if _, err := d.Exec(empty); err != nil {
			t.Errorf("Exec(%q): %v", empty, err)
		}
		if got := queryAnswer(d, empty); got.Err != "" || len(got.Rows) != 0 {
			t.Errorf("Query(%q) = %+v; want no rows and no error", empty, got)
		}
	}
}

func TestSQLiteCQueryExecutesWithoutReadingRows(t *testing.T) {
	d := sqliteOne(t)
	mustExec(t, d, `CREATE TABLE things (id integer PRIMARY KEY, name text NOT NULL UNIQUE)`)

	rows, err := d.QueryContext(t.Context(), `INSERT INTO things (name) VALUES ('asked') ON CONFLICT DO NOTHING`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}

	var count int
	if err := d.QueryRow(`SELECT count(*) FROM things WHERE name = 'asked'`).Scan(&count); err != nil || count != 1 {
		t.Errorf("count = (%d, %v); want 1", count, err)
	}
}

func TestSQLiteCErrors(t *testing.T) {
	d := sqliteOne(t)
	mustExec(t, d, `CREATE TABLE things (id integer PRIMARY KEY, name text NOT NULL UNIQUE)`)
	mustExec(t, d, `INSERT INTO things (name) VALUES ('ta!')`)

	for _, tc := range []struct {
		name  string
		query string
		code  int
	}{
		{"unique violation", `INSERT INTO things (name) VALUES ('ta!')`, sqliteConstraintUnique},
		{"datatype mismatch", `INSERT INTO things (id, name) VALUES ('one', 'x')`, 20},
		{"missing column", `SELECT nope FROM things`, 1},
		{"missing table", `SELECT * FROM nowhere`, 1},
		{"syntax error", `SELEC 1`, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := d.Exec(tc.query)
			if err == nil {
				t.Fatalf("%s unexpectedly succeeded", tc.query)
			}
			var coded interface{ Code() int }
			if !errors.As(err, &coded) || coded.Code() != tc.code {
				t.Errorf("%s: got %v; want Code() %d", tc.query, err, tc.code)
			}
		})
	}
}

func TestSQLiteCUncounted(t *testing.T) {
	if !sqliteUncounted {
		t.Fatal("SQLite was started before gantry's db could tell it not to count its allocations")
	}
}

func TestSQLiteCRunAgain(t *testing.T) {
	d := sqliteOne(t)
	ctx := context.Background()
	conn, err := d.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	st, err := conn.PrepareContext(ctx, `SELECT ? FROM (SELECT 1 UNION ALL SELECT 2)`)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	first, err := st.QueryContext(ctx, strings.Repeat("x", 1<<16))
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	var v string
	if !first.Next() || first.Scan(&v) != nil || len(v) != 1<<16 {
		t.Fatalf("the first run's first row: %d bytes, %v", len(v), first.Err())
	}
	if err := st.QueryRowContext(ctx, "again").Scan(&v); err != nil || v != "again" {
		t.Fatalf("run again: %q, %v", v, err)
	}
	if first.Next() || !errors.Is(first.Err(), errRunAgain) {
		t.Errorf("the first run's rows, after a second run: %v; want %v", first.Err(), errRunAgain)
	}
}

func TestSQLiteCCompileOptions(t *testing.T) {
	d := sqliteOne(t)
	rows, err := d.Query(`PRAGMA compile_options`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	have := map[string]bool{}
	for rows.Next() {
		var o string
		if err := rows.Scan(&o); err != nil {
			t.Fatal(err)
		}
		have[o] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	required := append([]string{"OMIT_LOAD_EXTENSION"}, sqliteCOptions...)
	for _, o := range required {
		if !have[o] {
			t.Errorf("C SQLite build is missing required compile option %s", o)
		}
	}
}

func cConnFor(t *testing.T) *cConn {
	t.Helper()
	c, _ := sqliteConnector(filepath.Join(t.TempDir(), "test.sqlite3"), false)
	dc, err := c.Connect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dc.Close() })
	return dc.(*cConn)
}

func TestSQLiteCStmtClosedUnderRows(t *testing.T) {
	c := cConnFor(t)
	ctx := context.Background()
	st, err := c.PrepareContext(ctx, `SELECT 1 UNION ALL SELECT 2`)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := st.(*cStmt).QueryContext(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	if err := rows.Next(make([]driver.Value, 1)); !errors.Is(err, errStmtClosed) {
		t.Errorf("Next after its statement closed: %v; want %v", err, errStmtClosed)
	}
	if err := rows.Close(); err != nil {
		t.Errorf("Close after its statement closed: %v", err)
	}
}

func TestSQLiteCRunAgainKeepsItsError(t *testing.T) {
	c := cConnFor(t)
	ctx := context.Background()
	for _, q := range []string{
		`CREATE TABLE parents (id integer PRIMARY KEY)`,
		`CREATE TABLE children (id integer PRIMARY KEY, parent integer REFERENCES parents (id) DEFERRABLE INITIALLY DEFERRED)`,
	} {
		if _, err := c.ExecContext(ctx, q, nil); err != nil {
			t.Fatal(err)
		}
	}
	st, err := c.PrepareContext(ctx, `INSERT INTO children (parent) VALUES (?) RETURNING id`)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	first, err := st.(*cStmt).QueryContext(ctx, []driver.NamedValue{{Ordinal: 1, Value: int64(7)}})
	if err != nil {
		t.Fatal(err)
	}
	second, err := st.(*cStmt).QueryContext(ctx, []driver.NamedValue{{Ordinal: 1, Value: nil}})
	if err != nil {
		t.Fatal(err)
	}
	if err := second.Close(); err != nil {
		t.Errorf("the second run, whose parent is NULL: %v", err)
	}
	if err := first.Close(); err == nil || !strings.Contains(err.Error(), "FOREIGN KEY") {
		t.Errorf("the first run, its parent missing, cut off: %v; want its FOREIGN KEY error", err)
	}
}

func TestSQLiteCScriptFailsOnAnEarlierStatement(t *testing.T) {
	d := sqliteOne(t)
	mustExec(t, d, `CREATE TABLE parents (id integer PRIMARY KEY)`)
	mustExec(t, d, `CREATE TABLE children (id integer PRIMARY KEY, parent integer REFERENCES parents (id) DEFERRABLE INITIALLY DEFERRED)`)
	var one int
	err := d.QueryRow(`INSERT INTO children (parent) VALUES (7) RETURNING id; SELECT 1`).Scan(&one)
	if err == nil || !strings.Contains(err.Error(), "FOREIGN KEY") {
		t.Errorf("a script whose first statement's write is refused: %d, %v", one, err)
	}
}

func TestSQLiteAContextEndingAsAWriteFinishesReportsWhatHappened(t *testing.T) {
	d := sqliteOne(t)
	mustExec(t, d, `CREATE TABLE n (i integer PRIMARY KEY)`)
	var failed, wrote int
	for i := range 2000 {
		ctx, cancel := context.WithCancel(context.Background())
		end := time.AfterFunc(time.Duration(i%40)*time.Microsecond, cancel)
		_, err := d.ExecContext(ctx, `INSERT INTO n VALUES (?)`, i)
		end.Stop()
		cancel()
		var there int
		if qerr := d.QueryRow(`SELECT count(*) FROM n WHERE i = ?`, i).Scan(&there); qerr != nil {
			t.Fatalf("insert %d: the connection after it: %v", i, qerr)
		}
		if err != nil && there == 1 {
			t.Fatalf("insert %d reported %v, but its row is there", i, err)
		}
		if err == nil && there == 0 {
			t.Fatalf("insert %d reported success, but its row isn't there", i)
		}
		if err != nil {
			failed++
		} else {
			wrote++
		}
	}
	t.Logf("%d inserts failed with their context, %d wrote", failed, wrote)
	for i := range 2000 {
		ctx, cancel := context.WithCancel(context.Background())
		end := time.AfterFunc(time.Duration(i%40)*time.Microsecond, cancel)
		tx, err := d.BeginTx(ctx, nil)
		end.Stop()
		cancel()
		if err == nil {
			tx.Rollback()
		}
		next, err := d.BeginTx(context.Background(), nil)
		if err != nil {
			t.Fatalf("begin %d: the next transaction on the connection: %v", i, err)
		}
		next.Rollback()
	}
}
