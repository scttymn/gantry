// Package pins is the versions gantry and its apps build with. gantry new
// writes them into an app; the copies kept by hand elsewhere (the
// Dockerfile, the workflows, bin/bench, bin/ci, CONTRIBUTING.md) are held to these
// by its test.
package pins

const (
	// Go is go.mod's go line, which a new app's go.mod and go.work have too.
	Go = "1.27.5"
	// Templ is go.mod's templ, so an app generates with the one gantry builds with.
	Templ = "v0.3.1118"
	// GolangciLint is the golangci-lint release CI and generated apps' CI run.
	GolangciLint = "v2.16.0"
	// GolangImage is the toolchain stage's base: gantry's (bin/go) and an app's.
	// The images are tag@digest, the multi-arch index's: the digest is what's
	// pulled. They're bumped by hand, with their copies (CONTRIBUTING.md).
	GolangImage = "golang:1.27-bookworm@sha256:d545147393d9f53226bb60624f0f53a6173493c9d3eb456ec800e15b9152036e"
	// SqlcImage is where the toolchain stage copies sqlc from.
	SqlcImage = "sqlc/sqlc:1.32.0@sha256:49581261b60f244c19f4f60396036fa3f488b6c859ef3a1c07015fe4f1b08ca0"
	// PostgresImage is a Postgres app's database, and the workflows' for
	// gantry's tests; psql and pg_dump are its major's.
	PostgresImage = "postgres:17@sha256:00bac32e99d4924150fa2a55aa5ae7ef0cea493b04f9484af55219ca20152a57"
	// TemurinImage is the multi-arch JRE image bin/tlc runs TLC in.
	TemurinImage = "eclipse-temurin:21-jre-alpine@sha256:5d7689f47d670aca766b9503a70bccc2d73b4eb9221ae8f714ae958313c4ce70"
	// TLAVersion is the TLA+ tools release (tla2tools.jar) bin/tlc checks specs with.
	TLAVersion = "v1.7.4"
	// TLASHA256 is tla2tools.jar's SHA-256 digest for TLAVersion.
	TLASHA256 = "936a262061c914694dfd669a543be24573c45d5aa0ff20a8b96b23d01e050e88"
	// SQLiteCFlags is CGO_CFLAGS for SQLite compiled from C: Go's own, and the options SQLiteTags don't give.
	SQLiteCFlags = "-O2 -g -DSQLITE_SOUNDEX -DSQLITE_LIKE_DOESNT_MATCH_BLOBS -DSQLITE_ENABLE_OFFSET_SQL_FUNC -DSQLITE_ENABLE_DBPAGE_VTAB -DSQLITE_ENABLE_GEOPOLY"
	// SQLiteTags is an app's build tags: the sqlite_ ones select db's C build (db/sqlite_c.go), the rest a static binary's.
	SQLiteTags = "nodynamic,timetzdata,netgo,osusergo,sqlite_omit_load_extension,sqlite_fts5,sqlite_math_functions,sqlite_dbstat,sqlite_stat4"
)
