package db

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/scttymn/gantry/internal/testenv"
)

func engines(t *testing.T, test func(t *testing.T, engine Engine)) {
	for _, engine := range []Engine{SQLite, Postgres} {
		t.Run(string(engine), func(t *testing.T) { test(t, engine) })
	}
}

func freshURL(t *testing.T, engine Engine) string {
	t.Helper()
	if engine == SQLite {
		return "sqlite://" + filepath.Join(t.TempDir(), "test.sqlite3")
	}
	server := testenv.Postgres(t)
	admin := openURL(t, server)
	name := "gantry_db_test_" + strings.ToLower(rand.Text()[:12])
	if _, err := admin.Write.Exec(`CREATE DATABASE ` + name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Write.Exec(`DROP DATABASE IF EXISTS ` + name + ` WITH (FORCE)`) })
	u, err := url.Parse(server)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	return u.String()
}

func openURL(t *testing.T, url string) *DB {
	t.Helper()
	d, err := Open(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

func fresh(t *testing.T, engine Engine) *DB {
	t.Helper()
	return openURL(t, freshURL(t, engine))
}

var postsMigration = &fstest.MapFile{Data: []byte(`-- migrate:up
CREATE TABLE posts (id integer PRIMARY KEY, title text NOT NULL, created_at timestamp NOT NULL);
-- migrate:down
DROP TABLE posts;
`)}

var tagsMigration = &fstest.MapFile{Data: []byte(`-- migrate:up
CREATE TABLE tags (id integer PRIMARY KEY, name text NOT NULL);
-- migrate:down
DROP TABLE tags;
`)}

func twoMigrations() fstest.MapFS {
	return fstest.MapFS{"00001_create_posts.sql": postsMigration, "20260929120000_create_tags.sql": tagsMigration}
}

func exists(d *DB, table string) bool {
	_, err := d.Read.Exec(`SELECT 1 FROM ` + table)
	return err == nil
}

func TestRollback(t *testing.T) {
	ctx := context.Background()
	engines(t, func(t *testing.T, engine Engine) {
		t.Run("undoes the last migration, then the one before", func(t *testing.T) {
			d := fresh(t, engine)
			if err := d.Migrate(ctx, twoMigrations(), "app_migrations"); err != nil {
				t.Fatal(err)
			}
			done, err := d.Rollback(ctx, twoMigrations(), "app_migrations", 1)
			if err != nil || len(done) != 1 || done[0] != "20260929120000_create_tags.sql" {
				t.Fatalf("rolled back %q, err %v", done, err)
			}
			if exists(d, "tags") || !exists(d, "posts") {
				t.Fatal("rolled back the wrong one")
			}
			if done, err := d.Rollback(ctx, twoMigrations(), "app_migrations", 1); err != nil || len(done) != 1 || exists(d, "posts") {
				t.Fatalf("second: %q, %v", done, err)
			}
			if done, err := d.Rollback(ctx, twoMigrations(), "app_migrations", 1); err != nil || len(done) != 0 {
				t.Fatalf("nothing left to roll back: %q, %v", done, err)
			}
		})
		t.Run("steps", func(t *testing.T) {
			d := fresh(t, engine)
			d.Migrate(ctx, twoMigrations(), "app_migrations")
			if done, err := d.Rollback(ctx, twoMigrations(), "app_migrations", 2); err != nil || len(done) != 2 || exists(d, "posts") || exists(d, "tags") {
				t.Fatalf("%q, %v", done, err)
			}
		})
		t.Run("no steps does nothing, and touches no table", func(t *testing.T) {
			d := fresh(t, engine)
			makeGooseTable(t, d, gooseRow{0, true, ""}, gooseRow{1, true, ""})
			d.Write.Exec(`CREATE TABLE posts (id integer PRIMARY KEY)`)
			for _, steps := range []int{0, -1} {
				if done, err := d.Rollback(ctx, twoMigrations(), "app_migrations", steps); err != nil || len(done) != 0 {
					t.Fatalf("%d steps: %q, %v", steps, done, err)
				}
			}
			if exists(d, "app_migrations_goose") || !exists(d, "posts") {
				t.Fatal("it changed goose's table")
			}
			other := fresh(t, engine)
			if done, err := other.Rollback(ctx, twoMigrations(), "app_migrations", 0); err != nil || len(done) != 0 || exists(other, "app_migrations") {
				t.Fatalf("on a new database: %q, %v", done, err)
			}
		})
		t.Run("a migration that does nothing either way rolls back", func(t *testing.T) {
			d := fresh(t, engine)
			empty := fstest.MapFS{"00001_start.sql": {Data: []byte("-- The first.\n-- migrate:up\n\n-- migrate:down\n")}}
			d.Migrate(ctx, empty, "app_migrations")
			if done, err := d.Rollback(ctx, empty, "app_migrations", 1); err != nil || len(done) != 1 {
				t.Fatalf("%q, %v", done, err)
			}
		})
		t.Run("a migration with no down section stops it, changing nothing", func(t *testing.T) {
			d := fresh(t, engine)
			oneWay := fstest.MapFS{
				"00001_create_posts.sql": postsMigration,
				"00002_backfill.sql":     {Data: []byte("-- migrate:up\nINSERT INTO posts (id, title, created_at) VALUES (1, 'x', '2026-01-01');\n-- migrate:down\n-- nothing to undo\n")},
			}
			d.Migrate(ctx, oneWay, "app_migrations")
			done, err := d.Rollback(ctx, oneWay, "app_migrations", 2)
			var irreversible *IrreversibleError
			if !errors.As(err, &irreversible) || irreversible.Name != "00002_backfill.sql" || len(done) != 0 {
				t.Fatalf("%q, %v", done, err)
			}
			st, _ := d.Status(ctx, oneWay, "app_migrations")
			if !st[1].Applied {
				t.Fatal("the irreversible migration was forgotten")
			}
		})
		t.Run("a file with no down line is irreversible, unless its up does nothing", func(t *testing.T) {
			d := fresh(t, engine)
			files := fstest.MapFS{
				"00001_create_posts.sql": {Data: []byte("-- migrate:up\nCREATE TABLE posts (id integer PRIMARY KEY);\n")},
				"00002_nothing.sql":      {Data: []byte("-- migrate:up\n-- nothing yet\n")},
			}
			if err := d.Migrate(ctx, files, "app_migrations"); err != nil {
				t.Fatal(err)
			}
			done, err := d.Rollback(ctx, files, "app_migrations", 2)
			var irreversible *IrreversibleError
			if !errors.As(err, &irreversible) || irreversible.Name != "00001_create_posts.sql" || !slices.Equal(done, []string{"00002_nothing.sql"}) || !exists(d, "posts") {
				t.Fatalf("%q, %v", done, err)
			}
		})
	})
}

func TestStatus(t *testing.T) {
	ctx := context.Background()
	engines(t, func(t *testing.T, engine Engine) {
		d := fresh(t, engine)
		d.Migrate(ctx, fstest.MapFS{"00001_create_posts.sql": postsMigration}, "app_migrations")
		st, err := d.Status(ctx, twoMigrations(), "app_migrations")
		if err != nil || len(st) != 2 {
			t.Fatalf("%+v, %v", st, err)
		}
		if st[0].Version != 1 || st[0].Name != "00001_create_posts.sql" || !st[0].Applied || st[0].AppliedAt.IsZero() {
			t.Errorf("first: %+v", st[0])
		}
		if st[1].Version != 20260929120000 || st[1].Applied || !st[1].AppliedAt.IsZero() {
			t.Errorf("second: %+v", st[1])
		}
	})
}

func TestMigrateOutOfOrder(t *testing.T) {
	ctx := context.Background()
	engines(t, func(t *testing.T, engine Engine) {
		d := fresh(t, engine)
		newer := fstest.MapFS{"20260929120000_create_tags.sql": tagsMigration}
		if err := d.Migrate(ctx, newer, "app_migrations"); err != nil {
			t.Fatal(err)
		}
		if err := d.Migrate(ctx, twoMigrations(), "app_migrations"); err != nil || !exists(d, "posts") {
			t.Fatalf("the older migration didn't run: %v", err)
		}
		if done, err := d.Rollback(ctx, twoMigrations(), "app_migrations", 1); err != nil || !slices.Equal(done, []string{"00001_create_posts.sql"}) {
			t.Fatalf("rolling back takes the most recently applied, the older version: %q, %v", done, err)
		}
	})
}

func TestMigrationFiles(t *testing.T) {
	ctx := context.Background()
	t.Run("only .sql files at the root are migrations", func(t *testing.T) {
		d := openTemp(t)
		files := fstest.MapFS{
			"00001_create_posts.sql": postsMigration,
			"README.md":              {Data: []byte("not a migration")},
			"00002_tags.go":          {Data: []byte("package migrations")},
			"old/00003_tags.sql":     tagsMigration,
		}
		if err := d.Migrate(ctx, files, "app_migrations"); err != nil {
			t.Fatal(err)
		}
		st, err := d.Status(ctx, files, "app_migrations")
		if err != nil || len(st) != 1 || st[0].Name != "00001_create_posts.sql" || exists(d, "tags") {
			t.Fatalf("%+v, %v", st, err)
		}
	})
	t.Run("a script runs whole: a trigger's body isn't split at its semicolons", func(t *testing.T) {
		engines(t, func(t *testing.T, engine Engine) {
			d := fresh(t, engine)
			trigger := "CREATE TRIGGER posts_count AFTER INSERT ON posts BEGIN UPDATE counts SET n = n + 1; UPDATE counts SET n = n * 10; END;"
			if engine == Postgres {
				trigger = "CREATE FUNCTION count_post() RETURNS trigger LANGUAGE plpgsql AS $$\nBEGIN\n  UPDATE counts SET n = n + 1;\n  UPDATE counts SET n = n * 10;\n  RETURN NEW;\nEND;\n$$;\nCREATE TRIGGER posts_count AFTER INSERT ON posts FOR EACH ROW EXECUTE FUNCTION count_post();"
			}
			files := fstest.MapFS{"00001_counts.sql": {Data: []byte("-- migrate:up\nCREATE TABLE posts (id integer PRIMARY KEY);\nCREATE TABLE counts (n integer NOT NULL);\nINSERT INTO counts (n) VALUES (0);\n" + trigger + "\n-- migrate:down\nDROP TABLE posts;\nDROP TABLE counts;\n")}}
			if err := d.Migrate(ctx, files, "app_migrations"); err != nil {
				t.Fatal(err)
			}
			d.Write.Exec(`INSERT INTO posts (id) VALUES (1)`)
			var n int
			if err := d.Read.QueryRow(`SELECT n FROM counts`).Scan(&n); err != nil || n != 10 {
				t.Fatalf("the trigger made %d, err %v; want 10", n, err)
			}
		})
	})
	t.Run("a line of any length", func(t *testing.T) {
		d := openTemp(t)
		long := strings.Repeat("x", 1<<20)
		files := fstest.MapFS{"00001_long.sql": {Data: []byte("-- migrate:up\nCREATE TABLE notes (body text NOT NULL);\nINSERT INTO notes (body) VALUES ('" + long + "');\n-- migrate:down\nDROP TABLE notes;\n")}}
		if err := d.Migrate(ctx, files, "app_migrations"); err != nil {
			t.Fatal(err)
		}
		var n int
		d.Read.QueryRow(`SELECT length(body) FROM notes`).Scan(&n)
		if done, err := d.Rollback(ctx, files, "app_migrations", 1); n != len(long) || err != nil || len(done) != 1 {
			t.Fatalf("length %d, rolled back %q, %v", n, done, err)
		}
	})
	t.Run("goose's markers still work", func(t *testing.T) {
		d := openTemp(t)
		files := fstest.MapFS{"00001_create_tags.sql": {Data: []byte("-- +goose Up\r\n-- +goose StatementBegin\r\nCREATE TABLE tags (id integer PRIMARY KEY);\r\nCREATE INDEX tags_id ON tags (id);\r\n-- +goose StatementEnd\r\n-- +goose Down\r\nDROP TABLE tags;\r\n")}}
		if err := d.Migrate(ctx, files, "app_migrations"); err != nil || !exists(d, "tags") {
			t.Fatal(err)
		}
		if done, err := d.Rollback(ctx, files, "app_migrations", 1); err != nil || len(done) != 1 || exists(d, "tags") {
			t.Fatalf("%q, %v", done, err)
		}
	})
	for _, c := range []struct {
		why   string
		files fstest.MapFS
		names []string
	}{
		{"two files with one version", fstest.MapFS{"00001_create_posts.sql": postsMigration, "1_create_tags.sql": tagsMigration}, []string{"00001_create_posts.sql", "1_create_tags.sql"}},
		{"a name without a version", fstest.MapFS{"create_posts.sql": postsMigration}, []string{"create_posts.sql"}},
		{"version 0", fstest.MapFS{"00000_create_posts.sql": postsMigration}, []string{"00000_create_posts.sql"}},
		{"no up line", fstest.MapFS{"00001_create_posts.sql": {Data: []byte("CREATE TABLE posts (id integer);\n")}}, []string{"00001_create_posts.sql"}},
		{"SQL before the up line", fstest.MapFS{"00001_create_posts.sql": {Data: []byte("-- posts\nCREATE TABLE posts (id integer);\n-- migrate:up\n")}}, []string{"00001_create_posts.sql", "line 2"}},
		{"the down line first", fstest.MapFS{"00001_create_posts.sql": {Data: []byte("-- migrate:down\nDROP TABLE posts;\n-- migrate:up\nCREATE TABLE posts (id integer);\n")}}, []string{"00001_create_posts.sql", "line 1"}},
		{"a second up line", fstest.MapFS{"00001_create_posts.sql": {Data: []byte("-- migrate:up\nCREATE TABLE posts (id integer);\n-- migrate:up\n")}}, []string{"00001_create_posts.sql", "line 3"}},
	} {
		t.Run(c.why+" is an error, and runs nothing", func(t *testing.T) {
			d := openTemp(t)
			files := c.files
			files["00002_create_tags.sql"] = tagsMigration
			err := d.Migrate(ctx, files, "app_migrations")
			_, statusErr := d.Status(ctx, files, "app_migrations")
			_, rollbackErr := d.Rollback(ctx, files, "app_migrations", 1)
			for _, err := range []error{err, statusErr, rollbackErr} {
				if err == nil {
					t.Fatal("no error")
				}
				for _, name := range c.names {
					if !strings.Contains(err.Error(), name) {
						t.Errorf("%v doesn't say %s", err, name)
					}
				}
			}
			if exists(d, "tags") || exists(d, "app_migrations") {
				t.Fatal("it ran")
			}
		})
	}
}

func TestMigrationErrorsSayWhere(t *testing.T) {
	ctx := context.Background()
	engines(t, func(t *testing.T, engine Engine) {
		d := fresh(t, engine)
		files := fstest.MapFS{
			"00001_create_posts.sql": postsMigration,
			"00002_bad.sql":          {Data: []byte("-- Adds tags.\n-- migrate:up\nCREATE TABLE tags (id integer, label text DEFAULT 'é');\n-- " + strings.Repeat("é", 30) + "\nSELECT nope FROM tags;\n-- migrate:down\nDROP TABLE tags;\n")},
		}
		err := d.Migrate(ctx, files, "app_migrations")
		want := "app_migrations"
		if engine == Postgres {
			want = "00002_bad.sql line 5"
		}
		if err == nil || !strings.Contains(err.Error(), "00002_bad.sql") || !strings.Contains(err.Error(), want) {
			t.Fatalf("err %v; want it to name the file (and on Postgres the line: %s)", err, want)
		}
		if st, _ := d.Status(ctx, files, "app_migrations"); !st[0].Applied || st[1].Applied || exists(d, "tags") {
			t.Fatalf("the failing migration left something behind: %+v", st)
		}
		files["00002_bad.sql"] = &fstest.MapFile{Data: []byte("-- migrate:up\nCREATE TABLE tags (id integer);\n-- migrate:down\nDROP TABLE tagz;\n")}
		d.Migrate(ctx, files, "app_migrations")
		_, err = d.Rollback(ctx, files, "app_migrations", 1)
		if err == nil || !strings.Contains(err.Error(), "rolling back 00002_bad.sql") || !exists(d, "tags") {
			t.Fatalf("a failing down: %v", err)
		}
	})
}

func makeGooseTable(t *testing.T, d *DB, rows ...gooseRow) {
	t.Helper()
	ddl := `CREATE TABLE app_migrations (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		version_id INTEGER NOT NULL,
		is_applied INTEGER NOT NULL,
		tstamp TIMESTAMP DEFAULT (datetime('now'))
	)`
	if d.Engine == Postgres {
		ddl = `CREATE TABLE app_migrations (
		id integer PRIMARY KEY GENERATED BY DEFAULT AS IDENTITY,
		version_id bigint NOT NULL,
		is_applied boolean NOT NULL,
		tstamp timestamp NOT NULL DEFAULT now()
	)`
	}
	if _, err := d.Write.Exec(ddl); err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		var err error
		switch r.at {
		case "":
			_, err = d.Write.Exec(`INSERT INTO app_migrations (version_id, is_applied) VALUES ($1, $2)`, r.version, r.applied)
		case "NULL":
			_, err = d.Write.Exec(`INSERT INTO app_migrations (version_id, is_applied, tstamp) VALUES ($1, $2, NULL)`, r.version, r.applied)
		default:
			_, err = d.Write.Exec(`INSERT INTO app_migrations (version_id, is_applied, tstamp) VALUES ($1, $2, $3)`, r.version, r.applied, r.at)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
}

type gooseRow struct {
	version int64
	applied bool
	at      string
}

func create(name string) *fstest.MapFile {
	return &fstest.MapFile{Data: []byte("-- migrate:up\nCREATE TABLE " + name + " (id integer PRIMARY KEY);\n-- migrate:down\nDROP TABLE " + name + ";\n")}
}

func abcd() fstest.MapFS {
	return fstest.MapFS{"00001_a.sql": create("a"), "00002_b.sql": create("b"), "00003_c.sql": create("c"), "00004_d.sql": create("d")}
}

type state struct {
	applied []bool
	at      []time.Time
}

func statusOf(t *testing.T, d *DB) state {
	t.Helper()
	st, err := d.Status(context.Background(), abcd(), "app_migrations")
	if err != nil {
		t.Fatal(err)
	}
	var s state
	for _, m := range st {
		s.applied, s.at = append(s.applied, m.Applied), append(s.at, m.AppliedAt)
	}
	return s
}

func rollAll(t *testing.T, d *DB) []string {
	t.Helper()
	done, err := d.Rollback(context.Background(), abcd(), "app_migrations", 10)
	if err != nil {
		t.Fatal(err)
	}
	return done
}

const documentedGooseRollback = `BEGIN;
DELETE FROM app_migrations_goose WHERE version_id <> 0;
INSERT INTO app_migrations_goose (version_id, is_applied) SELECT version, true FROM app_migrations ORDER BY position;
DROP TABLE app_migrations;
ALTER TABLE app_migrations_goose RENAME TO app_migrations;
COMMIT;
`

func gooseVersions(t *testing.T, d *DB) []int64 {
	t.Helper()
	rows, err := d.Read.Query(`SELECT version_id FROM app_migrations ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var versions []int64
	for rows.Next() {
		var v int64
		if err := rows.Scan(&v); err != nil {
			t.Fatal(err)
		}
		versions = append(versions, v)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return versions
}

func TestUpgradeFromGoose(t *testing.T) {
	ctx := context.Background()
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	engines(t, func(t *testing.T, engine Engine) {
		t.Run("the history carries over, in the order it ran", func(t *testing.T) {
			d := fresh(t, engine)
			makeGooseTable(t, d, gooseRow{0, true, ""}, gooseRow{1, true, "2026-01-02 03:04:05"}, gooseRow{3, true, ""}, gooseRow{2, true, ""})
			d.Write.Exec(`CREATE TABLE a (id integer PRIMARY KEY); CREATE TABLE b (id integer PRIMARY KEY); CREATE TABLE c (id integer PRIMARY KEY)`)
			before := statusOf(t, d)
			if !slices.Equal(before.applied, []bool{true, true, true, false}) || !before.at[0].Equal(at) || before.at[2].IsZero() {
				t.Fatalf("status of goose's table: %+v", before)
			}
			if exists(d, "app_migrations_goose") {
				t.Fatal("Status changed the table")
			}
			if err := d.Migrate(ctx, abcd(), "app_migrations"); err != nil || !exists(d, "d") {
				t.Fatal(err)
			}
			after := statusOf(t, d)
			if !slices.Equal(after.applied, []bool{true, true, true, true}) || !after.at[0].Equal(at) || !after.at[1].Equal(before.at[1]) {
				t.Fatalf("after: %+v; before: %+v", after, before)
			}
			var kept int
			if err := d.Read.QueryRow(`SELECT COUNT(*) FROM app_migrations_goose`).Scan(&kept); err != nil || kept != 4 {
				t.Fatalf("goose's table: %d rows, %v", kept, err)
			}
			if done := rollAll(t, d); !slices.Equal(done, []string{"00004_d.sql", "00002_b.sql", "00003_c.sql", "00001_a.sql"}) {
				t.Fatalf("rolled back %q", done)
			}
			if err := d.Migrate(ctx, abcd(), "app_migrations"); err != nil || !exists(d, "a") {
				t.Fatal(err)
			}
			if _, err := exec.LookPath("pg_dump"); engine == SQLite || err == nil {
				s, err := d.Schema(ctx, "app_migrations")
				if err != nil || strings.Contains(s, "app_migrations") || !strings.Contains(s, "TABLE d (") && !strings.Contains(s, "TABLE public.d (") {
					t.Fatalf("schema: %v\n%s", err, s)
				}
			}
		})
		t.Run("a rollback converts it too", func(t *testing.T) {
			d := fresh(t, engine)
			makeGooseTable(t, d, gooseRow{0, true, ""}, gooseRow{1, true, ""}, gooseRow{2, true, ""})
			d.Write.Exec(`CREATE TABLE a (id integer PRIMARY KEY); CREATE TABLE b (id integer PRIMARY KEY)`)
			if done, err := d.Rollback(ctx, abcd(), "app_migrations", 1); err != nil || !slices.Equal(done, []string{"00002_b.sql"}) || exists(d, "b") || !exists(d, "app_migrations_goose") {
				t.Fatalf("%q, %v", done, err)
			}
		})
		t.Run("the documented SQL puts goose's table back as it stands", func(t *testing.T) {
			d := fresh(t, engine)
			makeGooseTable(t, d, gooseRow{0, true, ""}, gooseRow{2, true, ""}, gooseRow{1, true, ""})
			d.Write.Exec(`CREATE TABLE a (id integer PRIMARY KEY); CREATE TABLE b (id integer PRIMARY KEY)`)
			if err := d.Migrate(ctx, abcd(), "app_migrations"); err != nil {
				t.Fatal(err)
			}
			if done, err := d.Rollback(ctx, abcd(), "app_migrations", 1); err != nil || !slices.Equal(done, []string{"00004_d.sql"}) {
				t.Fatalf("%q, %v", done, err)
			}
			if _, err := d.Write.Exec(documentedGooseRollback); err != nil {
				t.Fatal(err)
			}
			if exists(d, "app_migrations_goose") {
				t.Fatal("goose's table wasn't renamed back")
			}
			if versions := gooseVersions(t, d); !slices.Equal(versions, []int64{0, 2, 1, 3}) {
				t.Fatalf("goose's table, in the order it has them: %v; want its version 0, then the applied ones in the order they ran", versions)
			}
			if back := statusOf(t, d); !slices.Equal(back.applied, []bool{true, true, true, false}) {
				t.Fatalf("goose's table after the SQL: %+v", back)
			}
			if done := rollAll(t, d); !slices.Equal(done, []string{"00003_c.sql", "00001_a.sql", "00002_b.sql"}) {
				t.Fatalf("upgraded again, rolled back %q", done)
			}
		})
		t.Run("a messy history: repeats, a rolled-back version, version 0s, no times", func(t *testing.T) {
			d := fresh(t, engine)
			untimed := "NULL"
			if engine == Postgres {
				untimed = ""
			}
			makeGooseTable(t, d,
				gooseRow{0, true, ""},
				gooseRow{1, true, ""},
				gooseRow{2, true, ""},
				gooseRow{2, false, ""},
				gooseRow{1, true, ""},
				gooseRow{0, true, ""},
				gooseRow{3, true, untimed},
			)
			d.Write.Exec(`CREATE TABLE a (id integer PRIMARY KEY); CREATE TABLE c (id integer PRIMARY KEY)`)
			if before := statusOf(t, d); !slices.Equal(before.applied, []bool{true, false, true, false}) {
				t.Fatalf("status of goose's table: %+v", before)
			}
			if err := d.Migrate(ctx, abcd(), "app_migrations"); err != nil || !exists(d, "b") || !exists(d, "d") {
				t.Fatal(err)
			}
			if after := statusOf(t, d); !slices.Equal(after.applied, []bool{true, true, true, true}) || after.at[2].IsZero() {
				t.Fatalf("after: %+v", after)
			}
			if done := rollAll(t, d); !slices.Equal(done, []string{"00004_d.sql", "00002_b.sql", "00003_c.sql", "00001_a.sql"}) {
				t.Fatalf("rolled back %q", done)
			}
		})
		t.Run("times carry over in any session time zone", func(t *testing.T) {
			u, err := url.Parse(freshURL(t, engine))
			if err != nil {
				t.Fatal(err)
			}
			if engine == Postgres {
				q := u.Query()
				q.Set("timezone", "America/New_York")
				u.RawQuery = q.Encode()
			}
			d := openURL(t, u.String())
			var zone string
			if engine == Postgres {
				if err := d.Read.QueryRow(`SHOW TimeZone`).Scan(&zone); err != nil || zone != "America/New_York" {
					t.Fatalf("the session's time zone is %q, %v", zone, err)
				}
			}
			makeGooseTable(t, d, gooseRow{0, true, ""}, gooseRow{1, true, "2026-01-02 03:04:05"}, gooseRow{2, true, ""})
			d.Write.Exec(`CREATE TABLE a (id integer PRIMARY KEY); CREATE TABLE b (id integer PRIMARY KEY)`)
			before := statusOf(t, d)
			if err := d.Migrate(ctx, abcd(), "app_migrations"); err != nil {
				t.Fatal(err)
			}
			after := statusOf(t, d)
			if !before.at[0].Equal(at) || !after.at[0].Equal(at) || before.at[1].IsZero() || !after.at[1].Equal(before.at[1]) {
				t.Fatalf("after: %v; before: %v; want %v first", after.at, before.at, at)
			}
		})
		t.Run("a version whose file is gone", func(t *testing.T) {
			d := fresh(t, engine)
			makeGooseTable(t, d, gooseRow{0, true, ""}, gooseRow{1, true, ""}, gooseRow{9, true, ""})
			d.Write.Exec(`CREATE TABLE a (id integer PRIMARY KEY)`)
			done, err := d.Rollback(ctx, abcd(), "app_migrations", 1)
			if err == nil || !strings.Contains(err.Error(), "migration 9 (unknown) was applied but its file is gone") || len(done) != 0 || !exists(d, "a") {
				t.Fatalf("%q, %v", done, err)
			}
		})
	})
}

func TestUpgradeFromGooseAgainKeepsToItsSchema(t *testing.T) {
	ctx := context.Background()
	u, err := url.Parse(freshURL(t, Postgres))
	if err != nil {
		t.Fatal(err)
	}
	public := openURL(t, u.String())
	if _, err := public.Write.Exec(`CREATE SCHEMA tenant`); err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("search_path", "tenant,public")
	u.RawQuery = q.Encode()
	tenant := openURL(t, u.String())
	var schema string
	if err := tenant.Read.QueryRow(`SELECT current_schema()`).Scan(&schema); err != nil || schema != "tenant" {
		t.Fatalf("the tenant pool's schema is %q, %v", schema, err)
	}
	for _, d := range []*DB{public, tenant} {
		makeGooseTable(t, d, gooseRow{0, true, ""}, gooseRow{1, true, ""}, gooseRow{2, true, ""})
		d.Write.Exec(`CREATE TABLE a (id integer PRIMARY KEY); CREATE TABLE b (id integer PRIMARY KEY)`)
		if err := d.Migrate(ctx, abcd(), "app_migrations"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tenant.Write.Exec(documentedGooseRollback); err != nil {
		t.Fatal(err)
	}
	if err := tenant.Migrate(ctx, abcd(), "app_migrations"); err != nil {
		t.Fatalf("upgrading again: %v", err)
	}
	rows, err := public.Read.Query(`SELECT n.nspname || '.' || r.relname || ' ' || c.conname FROM pg_constraint c JOIN pg_class r ON r.oid = c.conrelid JOIN pg_namespace n ON n.oid = r.relnamespace WHERE c.contype = 'p' AND r.relname LIKE 'app_migrations%' ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var keys []string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			t.Fatal(err)
		}
		keys = append(keys, key)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"public.app_migrations app_migrations_pkey",
		"public.app_migrations_goose app_migrations_goose_pkey",
		"tenant.app_migrations app_migrations_pkey",
		"tenant.app_migrations_goose app_migrations_goose_pkey",
	}
	if !slices.Equal(keys, want) {
		t.Fatalf("primary keys %q; want %q", keys, want)
	}
	if st := statusOf(t, tenant); !slices.Equal(st.applied, []bool{true, true, true, true}) {
		t.Fatalf("upgraded again: %+v", st)
	}
}

func runsMigrations(n int) fstest.MapFS {
	files := fstest.MapFS{"00001_runs.sql": {Data: []byte("-- migrate:up\nCREATE TABLE runs (version integer NOT NULL, direction text NOT NULL);\nINSERT INTO runs VALUES (1, 'up');\n-- migrate:down\nDROP TABLE runs;\n")}}
	for v := 2; v <= n; v++ {
		files[fmt.Sprintf("%05d_run.sql", v)] = &fstest.MapFile{Data: fmt.Appendf(nil, "-- migrate:up\nINSERT INTO runs VALUES (%d, 'up');\n-- migrate:down\nINSERT INTO runs VALUES (%d, 'down');\n", v, v)}
	}
	return files
}

func together(n int, f func(i int) error) []error {
	out := make([]error, n)
	var start, done sync.WaitGroup
	start.Add(1)
	for i := range n {
		done.Go(func() {
			start.Wait()
			out[i] = f(i)
		})
	}
	start.Done()
	done.Wait()
	return out
}

func runCounts(t *testing.T, d *DB) map[string]int {
	t.Helper()
	rows, err := d.Read.Query(`SELECT version, direction, COUNT(*) FROM runs GROUP BY version, direction`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	counts := map[string]int{}
	for rows.Next() {
		var v, n int
		var direction string
		if err := rows.Scan(&v, &direction, &n); err != nil {
			t.Fatal(err)
		}
		counts[fmt.Sprint(v, direction)] = n
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return counts
}

func contending(t *testing.T, url string, n int) []*DB {
	t.Helper()
	pools := make([]*DB, n)
	for i := range pools {
		pools[i] = openURL(t, url)
		if pools[i].Engine == SQLite {
			if _, err := pools[i].Write.Exec(`PRAGMA busy_timeout = 0`); err != nil {
				t.Fatal(err)
			}
		}
	}
	return pools
}

func TestMigrateConcurrently(t *testing.T) {
	ctx := context.Background()
	const n = 30
	engines(t, func(t *testing.T, engine Engine) {
		for _, from := range []string{"nothing", "goose's table"} {
			t.Run("from "+from, func(t *testing.T) {
				url := freshURL(t, engine)
				pools := contending(t, url, 3)
				if from == "goose's table" {
					makeGooseTable(t, pools[0], gooseRow{0, true, ""}, gooseRow{1, true, ""}, gooseRow{2, true, ""})
					pools[0].Write.Exec(`CREATE TABLE runs (version integer NOT NULL, direction text NOT NULL)`)
					pools[0].Write.Exec(`INSERT INTO runs VALUES (1, 'up'), (2, 'up')`)
				}
				for i, err := range together(len(pools), func(i int) error { return pools[i].Migrate(ctx, runsMigrations(n), "app_migrations") }) {
					if err != nil {
						t.Fatalf("pool %d: %v", i, err)
					}
				}
				counts := runCounts(t, pools[0])
				for v := 1; v <= n; v++ {
					if counts[fmt.Sprint(v, "up")] != 1 {
						t.Errorf("migration %d ran %d times", v, counts[fmt.Sprint(v, "up")])
					}
				}
				if st, err := pools[1].Status(ctx, runsMigrations(n), "app_migrations"); err != nil || slices.ContainsFunc(st, func(m Migration) bool { return !m.Applied }) {
					t.Fatalf("%+v, %v", st, err)
				}
			})
		}
		t.Run("rollbacks", func(t *testing.T) {
			url := freshURL(t, engine)
			pools := contending(t, url, 3)
			if err := pools[0].Migrate(ctx, runsMigrations(n), "app_migrations"); err != nil {
				t.Fatal(err)
			}
			dones := make([][]string, len(pools))
			errs := together(len(pools), func(i int) error {
				var err error
				dones[i], err = pools[i].Rollback(ctx, runsMigrations(n), "app_migrations", 5)
				return err
			})
			var undone []string
			for i, err := range errs {
				if err != nil || len(dones[i]) != 5 {
					t.Fatalf("pool %d: %q, %v", i, dones[i], err)
				}
				undone = append(undone, dones[i]...)
			}
			slices.Sort(undone)
			var want []string
			for v := n - 3*5 + 1; v <= n; v++ {
				want = append(want, fmt.Sprintf("%05d_run.sql", v))
			}
			if !slices.Equal(undone, want) {
				t.Fatalf("rolled back %q; want %q", undone, want)
			}
			counts := runCounts(t, pools[0])
			for v := 1; v <= n; v++ {
				want := 0
				if v > n-3*5 {
					want = 1
				}
				if got := counts[fmt.Sprint(v, "down")]; got != want {
					t.Errorf("migration %d's down ran %d times; want %d", v, got, want)
				}
			}
		})
	})
}

func TestMigrateWaitsForAnotherWriter(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		why              string
		holdFor, timeout time.Duration
		ok               bool
	}{
		{"past SQLite's busy timeout", 6 * time.Second, time.Minute, true},
		{"until its context ends", time.Minute, time.Second, false},
	} {
		t.Run(c.why, func(t *testing.T) {
			t.Parallel()
			url := freshURL(t, SQLite)
			d, other := openURL(t, url), openURL(t, url)
			tx, err := other.Write.Begin()
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			release := time.AfterFunc(c.holdFor, func() { tx.Rollback() })
			defer release.Stop()
			ctx, cancel := context.WithTimeout(ctx, c.timeout)
			defer cancel()
			start := time.Now()
			err = d.Migrate(ctx, twoMigrations(), "app_migrations")
			took := time.Since(start)
			if (err == nil) != c.ok || c.ok && took < c.holdFor || took > min(c.holdFor, c.timeout)+10*time.Second {
				t.Fatalf("after %v: %v", took, err)
			}
			if c.ok && !exists(d, "tags") {
				t.Fatal("it didn't migrate")
			}
			if !c.ok && (!errors.Is(err, context.DeadlineExceeded) || took < c.timeout || took > 4*time.Second || exists(d, "app_migrations")) {
				t.Fatalf("after %v: %v; want its context's error once the context ends, well before SQLite's 5 s busy timeout", took, err)
			}
		})
	}
}

func TestMigrationStepRetriesOnlyABusyBegin(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	url := freshURL(t, SQLite)
	d, other := openURL(t, url), openURL(t, url)
	if _, err := other.Write.Exec(`PRAGMA busy_timeout = 0`); err != nil {
		t.Fatal(err)
	}
	tries := 0
	err := d.migrationStep(ctx, "app_migrations", func(*Tx) error {
		tries++
		_, err := other.Write.ExecContext(ctx, `CREATE TABLE posts (id integer PRIMARY KEY)`)
		return err
	})
	if !isBusy(err) || tries != 1 || ctx.Err() != nil {
		t.Fatalf("%d tries: %v; want the one, and its own busy error", tries, err)
	}
}

func TestSchemaPostgres(t *testing.T) {
	url := testenv.Postgres(t)
	if _, err := exec.LookPath("pg_dump"); err != nil {
		t.Skip("pg_dump isn't installed")
	}
	ctx := context.Background()
	d, err := Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	d.Write.Exec(`DROP TABLE IF EXISTS schema_posts, gantry_schema_test_migrations`)
	pg := fstest.MapFS{"00001_create.sql": {Data: []byte("-- migrate:up\nCREATE TABLE schema_posts (id bigint PRIMARY KEY, title text NOT NULL);\n-- migrate:down\nDROP TABLE schema_posts;\n")}}
	if err := d.Migrate(ctx, pg, "gantry_schema_test_migrations"); err != nil {
		t.Fatal(err)
	}
	d.Write.Exec(`CREATE TABLE IF NOT EXISTS gantry_settings (name text PRIMARY KEY, value text NOT NULL)`)
	s, err := d.Schema(ctx, "gantry_schema_test_migrations")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(s, "CREATE TABLE public.schema_posts") || strings.Contains(s, "gantry_schema_test_migrations") || strings.Contains(s, "gantry_settings") || strings.Contains(s, `\restrict`) || strings.Contains(s, "SET ") {
		t.Fatal(s)
	}
	again, _ := d.Schema(ctx, "gantry_schema_test_migrations")
	if again != s {
		t.Fatal("the schema isn't the same twice, so it would churn in git")
	}
}

func gooseLastApplied(t *testing.T, d *DB, table string) int64 {
	t.Helper()
	var v int64
	err := d.Write.QueryRow(`SELECT version_id FROM `+table+` WHERE version_id <> 0 ORDER BY id DESC LIMIT 1`).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return 0
	}
	if err != nil {
		t.Fatalf("goose lastApplied on %s: %v", table, err)
	}
	return v
}

func gooseListed(t *testing.T, d *DB, table string) []int64 {
	t.Helper()
	rows, err := d.Read.Query(`SELECT version_id, is_applied FROM ` + table + ` ORDER BY id DESC`)
	if err != nil {
		t.Fatalf("goose ListMigrations on %s: %v", table, err)
	}
	defer rows.Close()
	var versions []int64
	for rows.Next() {
		var v int64
		var applied bool
		if err := rows.Scan(&v, &applied); err != nil {
			t.Fatal(err)
		}
		if applied && v != 0 {
			versions = append(versions, v)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return versions
}

func makeGantryVersionTable(t *testing.T, d *DB, table string, versions ...int64) {
	t.Helper()
	stamp := "timestamp"
	if d.Engine == Postgres {
		stamp = "timestamptz"
	}
	if _, err := d.Write.Exec(`CREATE TABLE ` + table + ` (version bigint PRIMARY KEY, name text NOT NULL, applied_at ` + stamp + ` NOT NULL, position bigint NOT NULL UNIQUE)`); err != nil {
		t.Fatal(err)
	}
	for i, v := range versions {
		if _, err := d.Write.Exec(`INSERT INTO `+table+` (version, name, applied_at, position) VALUES ($1, $2, CURRENT_TIMESTAMP, $3)`, v, "unknown", i+1); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMigrationTablesStayReadableByPreV0190(t *testing.T) {
	ctx := context.Background()
	engines(t, func(t *testing.T, engine Engine) {
		for _, table := range []string{"app_migrations", "gantry_jobs_migrations"} {
			t.Run(table, func(t *testing.T) {
				t.Run("fresh database", func(t *testing.T) {
					d := fresh(t, engine)
					if err := d.Migrate(ctx, twoMigrations(), table); err != nil {
						t.Fatal(err)
					}
					if last := gooseLastApplied(t, d, table); last != 20260929120000 {
						t.Fatalf("goose lastApplied %d", last)
					}
					if got := gooseListed(t, d, table); !slices.Equal(got, []int64{20260929120000, 1}) {
						t.Fatalf("goose listed %v", got)
					}
					st, err := d.Status(ctx, twoMigrations(), table)
					if err != nil || len(st) != 2 || !st[0].Applied || !st[1].Applied {
						t.Fatalf("status %+v, %v", st, err)
					}
				})
				t.Run("upgrade from a pre-v0.19.0 goose table", func(t *testing.T) {
					d := fresh(t, engine)
					ddl := `CREATE TABLE ` + table + ` (
						id INTEGER PRIMARY KEY AUTOINCREMENT,
						version_id INTEGER NOT NULL,
						is_applied INTEGER NOT NULL,
						tstamp TIMESTAMP DEFAULT (datetime('now'))
					)`
					if engine == Postgres {
						ddl = `CREATE TABLE ` + table + ` (
							id integer PRIMARY KEY GENERATED BY DEFAULT AS IDENTITY,
							version_id bigint NOT NULL,
							is_applied boolean NOT NULL,
							tstamp timestamp NOT NULL DEFAULT now()
						)`
					}
					if _, err := d.Write.Exec(ddl); err != nil {
						t.Fatal(err)
					}
					if _, err := d.Write.Exec(`INSERT INTO `+table+` (version_id, is_applied) VALUES (0, $1), (1, $1)`, true); err != nil {
						t.Fatal(err)
					}
					if _, err := d.Write.Exec(`CREATE TABLE posts (id integer PRIMARY KEY, title text NOT NULL, created_at timestamp NOT NULL)`); err != nil {
						t.Fatal(err)
					}
					if err := d.Migrate(ctx, twoMigrations(), table); err != nil || !exists(d, "tags") {
						t.Fatalf("upgrade: %v", err)
					}
					if last := gooseLastApplied(t, d, table); last != 20260929120000 {
						t.Fatalf("goose lastApplied %d", last)
					}
					if got := gooseListed(t, d, table); !slices.Equal(got, []int64{20260929120000, 1}) {
						t.Fatalf("goose listed %v", got)
					}
				})
				t.Run("rollback leaves goose able to read remaining versions", func(t *testing.T) {
					d := fresh(t, engine)
					if err := d.Migrate(ctx, twoMigrations(), table); err != nil {
						t.Fatal(err)
					}
					if done, err := d.Rollback(ctx, twoMigrations(), table, 1); err != nil || !slices.Equal(done, []string{"20260929120000_create_tags.sql"}) {
						t.Fatalf("%q, %v", done, err)
					}
					if last := gooseLastApplied(t, d, table); last != 1 {
						t.Fatalf("goose lastApplied %d", last)
					}
					if got := gooseListed(t, d, table); !slices.Equal(got, []int64{1}) {
						t.Fatalf("goose listed %v", got)
					}
				})
				t.Run("upgrade from a v0.19.0 table", func(t *testing.T) {
					d := fresh(t, engine)
					makeGantryVersionTable(t, d, table, 1)
					if _, err := d.Write.Exec(`CREATE TABLE posts (id integer PRIMARY KEY, title text NOT NULL, created_at timestamp NOT NULL)`); err != nil {
						t.Fatal(err)
					}
					if err := d.Migrate(ctx, twoMigrations(), table); err != nil || !exists(d, "tags") {
						t.Fatalf("upgrade: %v", err)
					}
					if last := gooseLastApplied(t, d, table); last != 20260929120000 {
						t.Fatalf("goose lastApplied %d", last)
					}
					if got := gooseListed(t, d, table); !slices.Equal(got, []int64{20260929120000, 1}) {
						t.Fatalf("goose listed %v", got)
					}
					st, err := d.Status(ctx, twoMigrations(), table)
					if err != nil || !st[0].Applied || !st[1].Applied {
						t.Fatalf("status %+v, %v", st, err)
					}
				})
				t.Run("upgrade from a v0.19.0 table that kept goose's copy", func(t *testing.T) {
					d := fresh(t, engine)
					makeGantryVersionTable(t, d, table, 1)
					goose := table + "_goose"
					ddl := `CREATE TABLE ` + goose + ` (
						id INTEGER PRIMARY KEY AUTOINCREMENT,
						version_id INTEGER NOT NULL,
						is_applied INTEGER NOT NULL,
						tstamp TIMESTAMP DEFAULT (datetime('now'))
					)`
					if engine == Postgres {
						ddl = `CREATE TABLE ` + goose + ` (
							id integer PRIMARY KEY GENERATED BY DEFAULT AS IDENTITY,
							version_id bigint NOT NULL,
							is_applied boolean NOT NULL,
							tstamp timestamp NOT NULL DEFAULT now()
						)`
					}
					if _, err := d.Write.Exec(ddl); err != nil {
						t.Fatal(err)
					}
					if _, err := d.Write.Exec(`INSERT INTO `+goose+` (version_id, is_applied) VALUES (0, $1), (1, $1)`, true); err != nil {
						t.Fatal(err)
					}
					if _, err := d.Write.Exec(`CREATE TABLE posts (id integer PRIMARY KEY, title text NOT NULL, created_at timestamp NOT NULL)`); err != nil {
						t.Fatal(err)
					}
					if done, err := d.Rollback(ctx, twoMigrations(), table, 0); err != nil || len(done) != 0 {
						t.Fatalf("zero-step rollback: %q, %v", done, err)
					}
					if err := d.Migrate(ctx, twoMigrations(), table); err != nil || !exists(d, "tags") {
						t.Fatalf("upgrade: %v", err)
					}
					if last := gooseLastApplied(t, d, table); last != 20260929120000 {
						t.Fatalf("goose lastApplied %d", last)
					}
					if exists(d, goose) {
						t.Fatalf("%s still present after the live table is goose-readable", goose)
					}
				})
			})
		}
	})
}
