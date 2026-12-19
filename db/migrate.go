package db

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgconn"
)

// Migrate applies the migrations in fsys that haven't run, recording them in
// table. gantry's own packages and the app each keep their own table
// ("gantry_auth_migrations", "app_migrations"), so their numbering never
// collides. (Not "schema_migrations": that's Rails', and an app moved from
// Rails still has it.) A migration that fails is an error, and the process should stop:
// its health check then never passes, and the old version keeps serving.
//
// Migrations are files named 20260929120000_create_posts.sql (or
// 00001_create_posts.sql) at fsys's root (pass fs.Sub of an embedded folder):
// a "-- migrate:up" line and the SQL that makes the change, then a
// "-- migrate:down" line and the SQL that undoes it. A section runs as one
// script, in a transaction with the migration's record, so a migration is
// applied whole or not at all; a failing one's error names its file, and on
// Postgres the line. "-- +goose Up" and "-- +goose Down" mark the sections
// too, in files written before gantry ran its own migrations. No migrations
// at all is fine. As Rails, any pending migration runs, older than the
// newest applied or not, so a branch's migration merged after main's still
// runs.
//
// Processes migrating one database at once take turns, and each migration
// runs once. A table goose made (one with a version_id column) is renamed
// table+"_goose" and kept, and the migrations it has as applied are copied
// into a new table, in the order they ran.
func (d *DB) Migrate(ctx context.Context, fsys fs.FS, table string) error {
	files, err := readMigrations(fsys)
	if err != nil {
		return fmt.Errorf("migrations (%s): %w", table, err)
	}
	if len(files) == 0 {
		return nil
	}
	if err := d.prepareMigrations(ctx, table, files); err != nil {
		return fmt.Errorf("migrations (%s): %w", table, err)
	}
	applied, err := d.applied(ctx, d.Write, table)
	if err != nil {
		return fmt.Errorf("migrations (%s): %w", table, err)
	}
	for _, f := range files {
		if _, ok := applied[f.version]; ok {
			continue
		}
		if err := d.migrationStep(ctx, table, func(tx *Tx) error { return apply(ctx, tx, table, f) }); err != nil {
			return fmt.Errorf("migrations (%s): %w", table, err)
		}
	}
	if d.Engine == SQLite {
		if _, err := d.Write.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
			return fmt.Errorf("migrations (%s): the log after them: %w", table, err)
		}
	}
	return nil
}

// IrreversibleError is a rollback reaching a migration whose down section
// does nothing though its up does something (Rails' IrreversibleMigration). It, and everything before
// it, stays applied.
type IrreversibleError struct{ Name string }

func (e *IrreversibleError) Error() string {
	return fmt.Sprintf("migration %s can't be undone: its down section is empty", e.Name)
}

// Rollback undoes the last steps migrations applied, the most recently
// applied first, and returns their file names. It stops, with an
// *IrreversibleError, at one whose down section is empty, before running
// it. Nothing applied is nothing to do.
func (d *DB) Rollback(ctx context.Context, fsys fs.FS, table string, steps int) ([]string, error) {
	files, err := readMigrations(fsys)
	if err != nil {
		return nil, fmt.Errorf("migrations (%s): %w", table, err)
	}
	if len(files) == 0 || steps <= 0 {
		return nil, nil
	}
	if err := d.prepareMigrations(ctx, table, files); err != nil {
		return nil, fmt.Errorf("migrations (%s): %w", table, err)
	}
	var done []string
	for range steps {
		var undone string
		err := d.migrationStep(ctx, table, func(tx *Tx) error {
			var err error
			undone, err = undoLast(ctx, tx, table, files)
			return err
		})
		if err != nil || undone == "" {
			return done, err
		}
		done = append(done, undone)
	}
	return done, nil
}

// Migration is one migration file, and whether it has run.
type Migration struct {
	Version int64
	// the file's name
	Name    string
	Applied bool
	// zero while pending
	AppliedAt time.Time
}

// Status is every migration in fsys, oldest version first. It only reads,
// on the read pool, and changes nothing, a table goose made included.
func (d *DB) Status(ctx context.Context, fsys fs.FS, table string) ([]Migration, error) {
	files, err := readMigrations(fsys)
	if err != nil {
		return nil, fmt.Errorf("migrations (%s): %w", table, err)
	}
	if len(files) == 0 {
		return nil, nil
	}
	applied, err := d.applied(ctx, d.Read, table)
	if err != nil {
		return nil, fmt.Errorf("migrations (%s): %w", table, err)
	}
	out := make([]Migration, len(files))
	for i, f := range files {
		at, ok := applied[f.version]
		out[i] = Migration{Version: f.version, Name: f.name, Applied: ok, AppliedAt: at}
	}
	return out, nil
}

type migrationFile struct {
	version  int64
	name     string
	up, down section
}

type section struct {
	sql       string
	firstLine int
}

func (s section) does() bool {
	for line := range strings.Lines(s.sql) {
		if isStatement(line) {
			return true
		}
	}
	return false
}

func isStatement(line string) bool {
	line = strings.TrimSpace(line)
	return line != "" && !strings.HasPrefix(line, "--")
}

func (f migrationFile) reversible() bool { return f.down.does() || !f.up.does() }

type direction int

const (
	preamble direction = iota
	up
	down
)

var markers = map[string]direction{
	"-- migrate:up":   up,
	"-- migrate:down": down,
	"-- +goose Up":    up,
	"-- +goose Down":  down,
}

var versioned = regexp.MustCompile(`^(\d+)_`)

func readMigrations(fsys fs.FS) ([]migrationFile, error) {
	names, err := fs.Glob(fsys, "*.sql")
	if err != nil {
		return nil, err
	}
	files := make([]migrationFile, 0, len(names))
	for _, name := range names {
		text, err := fs.ReadFile(fsys, name)
		if err != nil {
			return nil, err
		}
		f, err := parseMigration(name, string(text))
		if err != nil {
			return nil, fmt.Errorf("migration %s: %w", name, err)
		}
		files = append(files, f)
	}
	slices.SortFunc(files, func(a, b migrationFile) int { return cmp.Compare(a.version, b.version) })
	for i := 1; i < len(files); i++ {
		if files[i].version == files[i-1].version {
			return nil, fmt.Errorf("migrations %s and %s have one version, %d", files[i-1].name, files[i].name, files[i].version)
		}
	}
	return files, nil
}

func parseMigration(name, text string) (migrationFile, error) {
	m := versioned.FindStringSubmatch(name)
	if m == nil {
		return migrationFile{}, errors.New("its name isn't a version, an underscore and a name, as 20260929120000_create_posts.sql")
	}
	version, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil || version < 1 {
		return migrationFile{}, fmt.Errorf("its version, %s, is 0 or too big", m[1])
	}
	var sections [3]strings.Builder
	var firstLines [3]int
	at, n := preamble, 0
	for line := range strings.Lines(text) {
		n++
		next, marker := markers[strings.TrimRight(line, " \t\r\n")]
		switch {
		case marker && next != at+1:
			return migrationFile{}, fmt.Errorf("line %d: %s is out of place: a migration is a -- migrate:up line, then a -- migrate:down line", n, strings.TrimSpace(line))
		case marker:
			at, firstLines[next] = next, n+1
		case at == preamble && isStatement(line):
			return migrationFile{}, fmt.Errorf("line %d: SQL before the -- migrate:up line", n)
		default:
			sections[at].WriteString(line)
		}
	}
	if at == preamble {
		return migrationFile{}, errors.New("no -- migrate:up line")
	}
	return migrationFile{
		version: version,
		name:    name,
		up:      section{sql: sections[up].String(), firstLine: firstLines[up]},
		down:    section{sql: sections[down].String(), firstLine: firstLines[down]},
	}, nil
}

func (d *DB) migrationStep(ctx context.Context, table string, step func(*Tx) error) error {
	for {
		began := false
		err := d.Tx(ctx, func(tx *Tx) error {
			began = true
			if d.Engine == Postgres {
				if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "gantry:migrations:"+table); err != nil {
					return err
				}
			}
			return step(tx)
		})
		if began || !isBusy(err) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

const sqliteBusyCode = 5

func isBusy(err error) bool {
	code, ok := sqliteCode(err)
	return ok && code&0xff == sqliteBusyCode
}

type tableShape int

const (
	noTable tableShape = iota
	gooseTable
	gantryTable
)

func (d *DB) shapeOf(ctx context.Context, q Querier, table string) (tableShape, error) {
	query := `SELECT name FROM pragma_table_info($1)`
	if d.Engine == Postgres {
		query = `SELECT column_name FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = $1`
	}
	rows, err := q.QueryContext(ctx, query, table)
	if err != nil {
		return noTable, err
	}
	defer rows.Close()
	shape := noTable
	for rows.Next() {
		var column string
		if err := rows.Scan(&column); err != nil {
			return noTable, err
		}
		if column == "version_id" {
			shape = gooseTable
		} else if shape == noTable {
			shape = gantryTable
		}
	}
	return shape, rows.Err()
}

func (d *DB) prepareMigrations(ctx context.Context, table string, files []migrationFile) error {
	return d.migrationStep(ctx, table, func(tx *Tx) error {
		shape, err := d.shapeOf(ctx, tx, table)
		switch {
		case err != nil || shape == gantryTable:
			return err
		case shape == noTable:
			return d.createMigrationsTable(ctx, tx, table)
		}
		return d.convertGooseTable(ctx, tx, table, files)
	})
}

func (d *DB) createMigrationsTable(ctx context.Context, tx *Tx, table string) error {
	stamp := "timestamp"
	if d.Engine == Postgres {
		stamp = "timestamptz"
	}
	_, err := tx.ExecContext(ctx, `CREATE TABLE `+table+` (version bigint PRIMARY KEY, name text NOT NULL, applied_at `+stamp+` NOT NULL, position bigint NOT NULL UNIQUE)`)
	return err
}

func gooseApplied(table string) string {
	return ` FROM ` + table + ` g WHERE g.version_id <> 0 AND g.is_applied AND g.id = (SELECT MAX(h.id) FROM ` + table + ` h WHERE h.version_id = g.version_id)`
}

func (d *DB) convertGooseTable(ctx context.Context, tx *Tx, table string, files []migrationFile) error {
	old := table + "_goose"
	if _, err := tx.ExecContext(ctx, `ALTER TABLE `+table+` RENAME TO `+old); err != nil {
		return fmt.Errorf("renaming goose's table to %s: %w", old, err)
	}
	if d.Engine == Postgres {
		var keyed bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_constraint c JOIN pg_class r ON r.oid = c.conrelid JOIN pg_namespace n ON n.oid = r.relnamespace WHERE n.nspname = current_schema() AND r.relname = $1 AND c.contype = 'p' AND c.conname = $2)`, old, table+"_pkey").Scan(&keyed); err != nil {
			return err
		}
		if keyed {
			if _, err := tx.ExecContext(ctx, `ALTER TABLE `+old+` RENAME CONSTRAINT `+table+`_pkey TO `+old+`_pkey`); err != nil {
				return fmt.Errorf("renaming goose's table's primary key to %s_pkey: %w", old, err)
			}
		}
	}
	if err := d.createMigrationsTable(ctx, tx, table); err != nil {
		return err
	}
	tstamp := "g.tstamp"
	if d.Engine == Postgres {
		tstamp = "g.tstamp AT TIME ZONE 'UTC'"
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO `+table+` (version, name, applied_at, position) SELECT g.version_id, 'unknown', COALESCE(`+tstamp+`, CURRENT_TIMESTAMP), g.id`+gooseApplied(old)); err != nil {
		return fmt.Errorf("copying %s: %w", old, err)
	}
	for _, f := range files {
		if _, err := tx.ExecContext(ctx, `UPDATE `+table+` SET name = $1 WHERE version = $2`, f.name, f.version); err != nil {
			return err
		}
	}
	return nil
}

func (d *DB) applied(ctx context.Context, q Querier, table string) (map[int64]time.Time, error) {
	shape, err := d.shapeOf(ctx, q, table)
	if err != nil || shape == noTable {
		return nil, err
	}
	query := `SELECT version, applied_at FROM ` + table
	if shape == gooseTable {
		query = `SELECT g.version_id, g.tstamp` + gooseApplied(table)
	}
	rows, err := q.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	applied := map[int64]time.Time{}
	for rows.Next() {
		var version int64
		var at sql.NullTime
		if err := rows.Scan(&version, &at); err != nil {
			return nil, err
		}
		applied[version] = at.Time
	}
	return applied, rows.Err()
}

func apply(ctx context.Context, tx *Tx, table string, f migrationFile) error {
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+table+` WHERE version = $1`, f.version).Scan(&n); err != nil || n > 0 {
		return err
	}
	if err := run(ctx, tx, f.name, f.up); err != nil {
		return err
	}
	var position int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(position), 0) + 1 FROM `+table).Scan(&position); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO `+table+` (version, name, applied_at, position) VALUES ($1, $2, CURRENT_TIMESTAMP, $3)`, f.version, f.name, position)
	return err
}

func undoLast(ctx context.Context, tx *Tx, table string, files []migrationFile) (string, error) {
	var version int64
	var name string
	err := tx.QueryRowContext(ctx, `SELECT version, name FROM `+table+` ORDER BY position DESC LIMIT 1`).Scan(&version, &name)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	i := slices.IndexFunc(files, func(f migrationFile) bool { return f.version == version })
	if i < 0 {
		return "", fmt.Errorf("migration %d (%s) was applied but its file is gone", version, name)
	}
	f := files[i]
	if !f.reversible() {
		return "", &IrreversibleError{Name: f.name}
	}
	if err := run(ctx, tx, f.name, f.down); err != nil {
		return "", fmt.Errorf("rolling back %w", err)
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE version = $1`, version)
	return f.name, err
}

func run(ctx context.Context, tx *Tx, name string, s section) error {
	if !s.does() {
		return nil
	}
	_, err := tx.ExecContext(ctx, s.sql)
	var pg *pgconn.PgError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &pg) && pg.Position > 0:
		return fmt.Errorf("%s line %d: %w", name, s.firstLine+linesBefore(s.sql, int(pg.Position)), err)
	}
	return fmt.Errorf("%s: %w", name, err)
}

func linesBefore(text string, position int) int {
	n := 0
	for range position - 1 {
		r, size := utf8.DecodeRuneInString(text)
		if size == 0 {
			break
		}
		if r == '\n' {
			n++
		}
		text = text[size:]
	}
	return n
}
