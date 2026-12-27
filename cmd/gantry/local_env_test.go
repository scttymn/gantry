package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/scttymn/gantry/internal/pins"
	"github.com/scttymn/gantry/testkit"
)

const sqliteCDefines = "-DSQLITE_SOUNDEX -DSQLITE_LIKE_DOESNT_MATCH_BLOBS -DSQLITE_ENABLE_OFFSET_SQL_FUNC -DSQLITE_ENABLE_DBPAGE_VTAB -DSQLITE_ENABLE_GEOPOLY"

func unsetLocalGoEnv(t *testing.T) {
	t.Helper()
	t.Setenv("GOENV", "off")
	for _, key := range []string{"CGO_ENABLED", "CGO_CFLAGS", "GOFLAGS"} {
		t.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}
}

func expectedDefaultLocalGoEnv() []string {
	return []string{
		"CGO_ENABLED=1",
		"CGO_CFLAGS=" + pins.SQLiteCFlags,
		"GOFLAGS=-tags=" + pins.SQLiteTags,
	}
}

func TestLocalGoEnv(t *testing.T) {
	cases := []struct {
		name        string
		base        []string
		wantCFlags  string
		wantGoFlags string
	}{
		{
			name:        "empty env",
			base:        nil,
			wantCFlags:  pins.SQLiteCFlags,
			wantGoFlags: "-tags=" + pins.SQLiteTags,
		},
		{
			name:        "existing GOFLAGS without tags",
			base:        []string{"GOFLAGS=-buildvcs=false -race"},
			wantCFlags:  pins.SQLiteCFlags,
			wantGoFlags: "-buildvcs=false -race -tags=" + pins.SQLiteTags,
		},
		{
			name:        "existing GOFLAGS with -tags=foo",
			base:        []string{"GOFLAGS=-tags=foo"},
			wantCFlags:  pins.SQLiteCFlags,
			wantGoFlags: "-tags=foo," + pins.SQLiteTags,
		},
		{
			name:        "existing GOFLAGS with --tags=foo,bar and other flags",
			base:        []string{"GOFLAGS=-race --tags=foo,bar -mod=readonly"},
			wantCFlags:  pins.SQLiteCFlags,
			wantGoFlags: "-race -mod=readonly -tags=foo,bar," + pins.SQLiteTags,
		},
		{
			name:        "existing GOFLAGS with -tags space value",
			base:        []string{"GOFLAGS=-race -tags foo -v"},
			wantCFlags:  pins.SQLiteCFlags,
			wantGoFlags: "-race -v -tags=foo," + pins.SQLiteTags,
		},
		{
			name:        "existing GOFLAGS with --tags space value",
			base:        []string{"GOFLAGS=--tags foo,bar"},
			wantCFlags:  pins.SQLiteCFlags,
			wantGoFlags: "-tags=foo,bar," + pins.SQLiteTags,
		},
		{
			name:        "existing GOFLAGS with quoted flags and space-separated tags",
			base:        []string{`GOFLAGS='-ldflags=-s -w' '-tags=foo bar'`},
			wantCFlags:  pins.SQLiteCFlags,
			wantGoFlags: `'-ldflags=-s -w' -tags=foo,bar,` + pins.SQLiteTags,
		},
		{
			name:        "existing GOFLAGS with overlapping sqlite tags deduplicates",
			base:        []string{"GOFLAGS=-tags=foo,nodynamic,sqlite_fts5"},
			wantCFlags:  pins.SQLiteCFlags,
			wantGoFlags: "-tags=foo,nodynamic,sqlite_fts5,timetzdata,netgo,osusergo,sqlite_omit_load_extension,sqlite_math_functions,sqlite_dbstat,sqlite_stat4",
		},
		{
			name:        "existing GOFLAGS with dangling -tags before another flag",
			base:        []string{"GOFLAGS=-tags -race"},
			wantCFlags:  pins.SQLiteCFlags,
			wantGoFlags: "-race -tags=" + pins.SQLiteTags,
		},
		{
			name:        "existing GOFLAGS with multiple tags flags",
			base:        []string{"GOFLAGS=-tags=foo -tags=bar"},
			wantCFlags:  pins.SQLiteCFlags,
			wantGoFlags: "-tags=foo,bar," + pins.SQLiteTags,
		},
		{
			name:        "toolchain GOFLAGS already has sqlite tags",
			base:        []string{"GOFLAGS=-buildvcs=false -tags=" + pins.SQLiteTags},
			wantCFlags:  pins.SQLiteCFlags,
			wantGoFlags: "-buildvcs=false -tags=" + pins.SQLiteTags,
		},
		{
			name:        "existing CGO_ENABLED=0 is overridden",
			base:        []string{"CGO_ENABLED=0", "PATH=/usr/bin", "GOCACHE=" + t.TempDir()},
			wantCFlags:  pins.SQLiteCFlags,
			wantGoFlags: "-tags=" + pins.SQLiteTags,
		},
		{
			name:        "existing custom CGO_CFLAGS preserved with sqlite flags appended",
			base:        []string{"CGO_CFLAGS=-I/opt/homebrew/include"},
			wantCFlags:  "-I/opt/homebrew/include " + sqliteCDefines,
			wantGoFlags: "-tags=" + pins.SQLiteTags,
		},
		{
			name:        "existing CGO_CFLAGS with -O0 -g keeps optimization level",
			base:        []string{"CGO_CFLAGS=-O0 -g"},
			wantCFlags:  "-O0 -g " + sqliteCDefines,
			wantGoFlags: "-tags=" + pins.SQLiteTags,
		},
		{
			name:        "existing CGO_CFLAGS with -O3 keeps optimization level",
			base:        []string{"CGO_CFLAGS=-O3"},
			wantCFlags:  "-O3 " + sqliteCDefines,
			wantGoFlags: "-tags=" + pins.SQLiteTags,
		},
		{
			name:        "whitespace-only CGO_CFLAGS uses full pinned flags",
			base:        []string{"CGO_CFLAGS=   "},
			wantCFlags:  pins.SQLiteCFlags,
			wantGoFlags: "-tags=" + pins.SQLiteTags,
		},
		{
			name:        "existing CGO_CFLAGS already matching pins is unchanged",
			base:        []string{"CGO_CFLAGS=" + pins.SQLiteCFlags},
			wantCFlags:  pins.SQLiteCFlags,
			wantGoFlags: "-tags=" + pins.SQLiteTags,
		},
		{
			name:        "existing partial CGO_CFLAGS appends only missing flags",
			base:        []string{"CGO_CFLAGS=-O2 -g -DSQLITE_SOUNDEX"},
			wantCFlags:  "-O2 -g -DSQLITE_SOUNDEX -DSQLITE_LIKE_DOESNT_MATCH_BLOBS -DSQLITE_ENABLE_OFFSET_SQL_FUNC -DSQLITE_ENABLE_DBPAGE_VTAB -DSQLITE_ENABLE_GEOPOLY",
			wantGoFlags: "-tags=" + pins.SQLiteTags,
		},
		{
			name:        "duplicate env entries use last value",
			base:        []string{"GOFLAGS=-tags=old", "GOFLAGS=-tags=new", "CGO_CFLAGS=-I/old", "CGO_CFLAGS=-I/new"},
			wantCFlags:  "-I/new " + sqliteCDefines,
			wantGoFlags: "-tags=new," + pins.SQLiteTags,
		},
	}

	dir := t.TempDir()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := localGoEnv(dir, tc.base)
			if err != nil {
				t.Fatalf("localGoEnv(%q): %v", tc.base, err)
			}
			want := []string{
				"CGO_ENABLED=1",
				"CGO_CFLAGS=" + tc.wantCFlags,
				"GOFLAGS=" + tc.wantGoFlags,
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("localGoEnv(%q)\n got: %q\nwant: %q", tc.base, got, want)
			}
			again, err := localGoEnv(dir, got)
			if err != nil {
				t.Fatalf("second localGoEnv(%q): %v", got, err)
			}
			if !reflect.DeepEqual(again, got) {
				t.Errorf("localGoEnv is not idempotent:\nfirst:  %q\nsecond: %q", got, again)
			}
		})
	}
}

func TestLocalGoEnvReadsGOENV(t *testing.T) {
	goenvPath := filepath.Join(t.TempDir(), "goenv")
	if err := os.WriteFile(goenvPath, []byte("GOFLAGS=-tags=mytag\nCGO_CFLAGS=-I/opt/x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	base := []string{"GOENV=" + goenvPath}
	got, err := localGoEnv(dir, base)
	if err != nil {
		t.Fatalf("localGoEnv(%q): %v", base, err)
	}
	want := []string{
		"CGO_ENABLED=1",
		"CGO_CFLAGS=-I/opt/x " + sqliteCDefines,
		"GOFLAGS=-tags=mytag," + pins.SQLiteTags,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("localGoEnv(%q)\n got: %q\nwant: %q", base, got, want)
	}
	again, err := localGoEnv(dir, slices.Concat(base, got))
	if err != nil {
		t.Fatalf("second localGoEnv: %v", err)
	}
	if !reflect.DeepEqual(again, got) {
		t.Errorf("localGoEnv is not idempotent:\nfirst:  %q\nsecond: %q", got, again)
	}

	override := []string{"GOENV=" + goenvPath, "GOFLAGS=-tags=override"}
	gotOverride, err := localGoEnv(dir, override)
	if err != nil {
		t.Fatalf("localGoEnv(%q): %v", override, err)
	}
	wantOverride := []string{
		"CGO_ENABLED=1",
		"CGO_CFLAGS=-I/opt/x " + sqliteCDefines,
		"GOFLAGS=-tags=override," + pins.SQLiteTags,
	}
	if !reflect.DeepEqual(gotOverride, wantOverride) {
		t.Fatalf("localGoEnv(%q)\n got: %q\nwant: %q", override, gotOverride, wantOverride)
	}
}

func TestLocalGoEnvError(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	if _, err := localGoEnv(missing, nil); err == nil {
		t.Fatal("localGoEnv in nonexistent dir succeeded, want error")
	}
}

func TestMergeCGOFlagsEmpty(t *testing.T) {
	for _, in := range []string{"", "   \t\n"} {
		if got := mergeCGOFlags(in); got != pins.SQLiteCFlags {
			t.Errorf("mergeCGOFlags(%q) = %q, want %q", in, got, pins.SQLiteCFlags)
		}
	}
}

func TestLocalCommandsWithoutAmbientSQLiteEnv(t *testing.T) {
	if testing.Short() {
		t.Skip("-short")
	}
	if _, err := exec.LookPath("templ"); err != nil {
		t.Skip("templ isn't installed: run it in the toolchain (bin/go)")
	}
	repo, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	if code, _, stderr := gantry(t, root, "new", "shop", "--skip-houston", "--gantry", repo, "--module", "example.com/shop"); code != 0 {
		t.Fatal(stderr)
	}
	dir := filepath.Join(root, "shop")
	mod, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), append(mod, "\nreplace github.com/scttymn/gantry => "+repo+"\n"...), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, step := range [][]string{{"templ", "generate"}, {"go", "mod", "tidy"}} {
		cmd := exec.Command(step[0], step[1:]...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v\n%s", strings.Join(step, " "), err, out)
		}
	}

	t.Setenv("DATA_DIR", t.TempDir())

	t.Run("unset cgo and goflags", func(t *testing.T) {
		unsetLocalGoEnv(t)

		if code, out, stderr := gantry(t, dir, "test", "--local"); code != 0 {
			t.Fatalf("test --local: exit %d\nout: %s\nstderr: %s", code, out, stderr)
		}

		code, out, stderr := gantry(t, dir, "verify", "--json", "--local")
		if code != 0 {
			t.Fatalf("verify --json --local: exit %d\nout: %s\nstderr: %s", code, out, stderr)
		}
		var report testkit.VerifyReport
		if err := json.Unmarshal([]byte(out), &report); err != nil || !report.Passed {
			t.Fatalf("verify --json --local report=%q err=%v", out, err)
		}

		if code, out, stderr := gantry(t, dir, "verify", "--local"); code != 0 {
			t.Fatalf("verify --local: exit %d\nout: %s\nstderr: %s", code, out, stderr)
		}

		code, out, stderr = gantry(t, dir, "routes", "--diagram", "--local")
		if code != 0 || !strings.Contains(out, "GET /{$}") {
			t.Fatalf("routes --diagram --local: exit %d\nout: %s\nstderr: %s", code, out, stderr)
		}

		if code, out, stderr := gantry(t, dir, "routes", "--json", "--local"); code != 0 {
			t.Fatalf("routes --json --local: exit %d\nout: %s\nstderr: %s", code, out, stderr)
		}
	})

	t.Run("overrides CGO_ENABLED=0 and merges user GOFLAGS", func(t *testing.T) {
		unsetLocalGoEnv(t)
		t.Setenv("CGO_ENABLED", "0")
		t.Setenv("GOFLAGS", "-buildvcs=false -tags=custom")

		code, out, stderr := gantry(t, dir, "verify", "--json", "--local")
		if code != 0 {
			t.Fatalf("verify --json --local with CGO_ENABLED=0 and custom GOFLAGS: exit %d\nout: %s\nstderr: %s", code, out, stderr)
		}
		var report testkit.VerifyReport
		if err := json.Unmarshal([]byte(out), &report); err != nil || !report.Passed {
			t.Fatalf("verify --json --local report=%q err=%v", out, err)
		}
	})
}
