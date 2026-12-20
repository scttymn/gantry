package main

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/scttymn/gantry/db"
	"github.com/scttymn/gantry/internal/pins"
	"github.com/scttymn/gantry/testkit"
)

func TestDevelopmentChecks(t *testing.T) {
	root := t.TempDir()
	files := map[string]string{
		"app/editor.html":         "<!doctype html>\n<script src=\"/menu-assets/editor.js?v=1\"></script>\n<link rel=\"stylesheet\" href=\"editor.css\">",
		"app/editor.js":           "import \"./menu.js\"\nconst form = document.querySelector('form');",
		"app/safe.templ":          `<script src={ assets.Path("editor.js") }></script><script src="https://cdn.example/app.js"></script><script src="//cdn.example/app.js"></script><script src="/assets/app-abcd1234.js"></script><script src='{{asset "editor.js"}}'></script>`,
		"assets/js/vendor/lib.js": `document.querySelector("form")`,
		"assets/built/editor.js":  `document.querySelector("form")`,
	}
	for name, body := range files {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
	}
	warnings, err := checkDevelopment(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(warnings) != 3 {
		t.Fatalf("warnings: %+v", warnings)
	}
	if warnings[0].Line != 2 || warnings[1].Line != 3 || warnings[2].Rule != "form-scope" {
		t.Fatalf("locations: %+v", warnings)
	}
	var out bytes.Buffer
	if got := run([]string{"check", "--strict"}, root, &out, &out); got != 1 {
		t.Fatalf("strict exit=%d: %s", got, out.String())
	}
	if got := run([]string{"check"}, root, &out, &out); got != 0 {
		t.Fatalf("advisory exit=%d", got)
	}
	if !strings.Contains(out.String(), "app/editor.js:2") {
		t.Fatal(out.String())
	}
	if got := run([]string{"check"}, t.TempDir(), &out, &out); got != 0 {
		t.Fatal(got)
	}
}

func TestStrictFollowsCachedResources(t *testing.T) {
	root := t.TempDir()
	repo, _ := filepath.Abs("../..")
	if code, _, stderr := gantry(t, root, "new", "shop", "--db", "sqlite", "--module", "example.com/shop", "--skip-houston", "--gantry", repo); code != 0 {
		t.Fatalf("gantry new: exit %d: %s", code, stderr)
	}
	dir := filepath.Join(root, "shop")
	code, out, stderr := gantry(t, dir, "g", "resource", "posts", "title:string")
	if code != 0 {
		t.Fatalf("gantry g resource: exit %d: %s", code, stderr)
	}
	wire(t, dir, out)
	d := testkit.DB(t, func(ctx context.Context, d *db.DB) error {
		return d.Migrate(ctx, os.DirFS(filepath.Join(dir, "db", "migrations")), "app_migrations")
	})
	schema, err := d.Schema(t.Context(), "app_migrations")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "db", "schema.sql"), []byte(schema), 0o644); err != nil {
		t.Fatal(err)
	}
	generateSources(t, dir)
	if code, out, _ := gantry(t, dir, "check", "--strict", "--local"); code != 0 {
		t.Fatalf("the routed resource fails Strict before it's cached: exit %d\n%s", code, out)
	}
	edit(t, filepath.Join(dir, "app", "routes.go"), "}}, nil)", "}}, rt.Cache.Handler)")
	code, out, _ = gantry(t, dir, "check", "--strict", "--local")
	if code != 1 {
		t.Fatalf("check --strict = %d with the resource behind the page cache, want 1\n%s", code, out)
	}
	for _, want := range []string{"cached-scope", "cache-set-cookie", "posts.Controller.Index → resource.Controller.Render → web.Flash.Take at app/shared/resource/resource.go:"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in\n%s", want, out)
		}
	}
}

func TestCheckWithoutFeatureMap(t *testing.T) {
	dir := shopApp(t, "sqlite")
	generateSources(t, dir)
	for _, f := range []string{"test/features.yaml", "app/features_test.go"} {
		if err := os.Remove(filepath.Join(dir, f)); err != nil {
			t.Fatal(err)
		}
	}
	if code, out, stderr := gantry(t, dir, "check", "--strict", "--local"); code != 0 || !strings.Contains(out, "0 violation(s), 0 advisory finding(s)") {
		t.Errorf("an app made before the feature map: check --strict --local exit %d\n%s%s", code, out, stderr)
	}
	steps(t, "")
	if code, _, stderr := gantry(t, dir, "verify"); code != 1 || !strings.Contains(stderr, "no test/features.yaml") {
		t.Errorf("verify, with no feature map: exit %d: %s", code, stderr)
	}
}

func TestCheckJSON(t *testing.T) {
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, "app"), 0o755)
	os.WriteFile(filepath.Join(root, "app", "editor.html"), []byte("<!doctype html>\n<script src=\"/menu-assets/editor.js?v=1\"></script>"), 0o644)
	os.WriteFile(filepath.Join(root, "app", "editor.js"), []byte("import \"./menu.js\"\nconst form = document.querySelector('form');"), 0o644)
	var out, errOut bytes.Buffer
	if code := run([]string{"check", "--json", "--strict"}, root, &out, &errOut); code != 1 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	var report struct {
		Violations int `json:"violations"`
		Advisories int `json:"advisories"`
		Findings   []struct {
			File     string `json:"file"`
			Line     int    `json:"line"`
			Rule     string `json:"rule"`
			Severity string `json:"severity"`
			Message  string `json:"message"`
		} `json:"findings"`
	}
	d := json.NewDecoder(&out)
	d.DisallowUnknownFields()
	if err := d.Decode(&report); err != nil {
		t.Fatal(err)
	}
	if report.Violations != 1 || report.Advisories != 1 || len(report.Findings) != 2 {
		t.Fatalf("%+v", report)
	}
	if f := report.Findings[0]; f.File != "app/editor.html" || f.Line != 2 || f.Severity != "error" || f.Rule == "" || f.Message == "" {
		t.Errorf("%+v", f)
	}
	if f := report.Findings[1]; f.Rule != "form-scope" || f.Severity != "advice" {
		t.Errorf("%+v", f)
	}

	out.Reset()
	if code := run([]string{"check", "--json"}, t.TempDir(), &out, &errOut); code != 0 || strings.TrimSpace(out.String()) != `{"violations":0,"advisories":0,"findings":[]}` {
		t.Errorf("exit %d: %s", code, out.String())
	}

	out.Reset()
	if code := run([]string{"check", "--rules", "--json"}, root, &out, &errOut); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	var rules []map[string]string
	if err := json.Unmarshal(out.Bytes(), &rules); err != nil || len(rules) == 0 || rules[0]["id"] == "" || rules[0]["severity"] == "" || rules[0]["purpose"] == "" || rules[0]["guidance"] == "" || len(rules[0]) != 4 {
		t.Errorf("%v: %s", err, out.String())
	}
}

func TestDevChecksDoNotBlockHouston(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "editor.js"), []byte(`document.querySelector('form')`), 0644); err != nil {
		t.Fatal(err)
	}
	calls := steps(t, "")
	code, _, stderr := gantry(t, root, "dev")
	if code != 0 || len(*calls) != 1 || !strings.Contains(stderr, "form-scope") {
		t.Fatalf("code=%d calls=%v stderr=%s", code, *calls, stderr)
	}
}

func TestNewAppDevelopmentDefaults(t *testing.T) {
	root := t.TempDir()
	code, _, stderr := gantry(t, root, "new", "shop", "--skip-houston")
	if code != 0 {
		t.Fatal(stderr)
	}
	dir := filepath.Join(root, "shop")
	data, err := os.ReadFile(filepath.Join(dir, "app/shared/layout/layout.templ"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "DevelopmentPage") {
		t.Fatal("generated views should not need a diagnostics hook")
	}

}

func TestStrictFailsOnAdvice(t *testing.T) {
	fs, _, _, _, _, _ := checkFlags()
	if got := fs.Lookup("strict").Usage; got != "fail on a violation or advisory finding" {
		t.Errorf("--strict usage = %q, want %q", got, "fail on a violation or advisory finding")
	}

	var out, errOut bytes.Buffer
	if code := run([]string{"check", "--strict"}, t.TempDir(), &out, &errOut); code != 0 || !strings.Contains(out.String(), "gantry check: 0 violation(s), 0 advisory finding(s)") {
		t.Fatalf("clean --strict: exit %d\n%s%s", code, out.String(), errOut.String())
	}
	out.Reset()
	errOut.Reset()
	if code := run([]string{"check", "--strict", "--json"}, t.TempDir(), &out, &errOut); code != 0 || strings.TrimSpace(out.String()) != `{"violations":0,"advisories":0,"findings":[]}` {
		t.Fatalf("clean --strict --json: exit %d\n%s%s", code, out.String(), errOut.String())
	}

	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "editor.js"), []byte(`document.querySelector('form')`), 0644); err != nil {
		t.Fatal(err)
	}

	out.Reset()
	errOut.Reset()
	if code := run([]string{"check", "--strict"}, root, &out, &errOut); code != 1 {
		t.Errorf("advisory --strict: exit %d, want 1\n%s%s", code, out.String(), errOut.String())
	}
	if !strings.Contains(out.String(), "advice [form-scope]") || !strings.Contains(out.String(), "gantry check: 0 violation(s), 1 advisory finding(s)") {
		t.Errorf("advisory --strict output:\n%s", out.String())
	}

	out.Reset()
	errOut.Reset()
	if code := run([]string{"check"}, root, &out, &errOut); code != 0 {
		t.Errorf("advisory plain check: exit %d, want 0\n%s%s", code, out.String(), errOut.String())
	}
	if !strings.Contains(out.String(), "advice [form-scope]") || !strings.Contains(out.String(), "gantry check: 0 violation(s), 1 advisory finding(s)") {
		t.Errorf("advisory plain check output:\n%s", out.String())
	}

	out.Reset()
	errOut.Reset()
	if code := run([]string{"check", "--strict", "--json"}, root, &out, &errOut); code != 1 {
		t.Errorf("advisory --strict --json: exit %d, want 1\n%s%s", code, out.String(), errOut.String())
	}
	var report checkReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("advisory --strict --json decode: %v\n%s", err, out.String())
	}
	if report.Violations != 0 || report.Advisories != 1 || len(report.Findings) != 1 || report.Findings[0].Rule != "form-scope" || report.Findings[0].Severity != "advice" {
		t.Errorf("advisory --strict --json report = %+v", report)
	}

	out.Reset()
	errOut.Reset()
	if code := run([]string{"check", "--json"}, root, &out, &errOut); code != 0 {
		t.Errorf("advisory --json: exit %d, want 0\n%s%s", code, out.String(), errOut.String())
	}

	if err := os.WriteFile(filepath.Join(root, ".gantry-check.json"), []byte(`{"requireIssue":true,"exceptions":[{"rule":"form-scope","file":"editor.js","reason":"Standalone form page (#170)."}]}`), 0644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errOut.Reset()
	if code := run([]string{"check", "--strict"}, root, &out, &errOut); code != 0 || !strings.Contains(out.String(), "gantry check: 0 violation(s), 0 advisory finding(s)") {
		t.Errorf("excepted advisory --strict: exit %d\n%s%s", code, out.String(), errOut.String())
	}
	out.Reset()
	errOut.Reset()
	if code := run([]string{"check", "--strict", "--json"}, root, &out, &errOut); code != 0 || strings.TrimSpace(out.String()) != `{"violations":0,"advisories":0,"findings":[]}` {
		t.Errorf("excepted advisory --strict --json: exit %d\n%s%s", code, out.String(), errOut.String())
	}

	migRoot := t.TempDir()
	if err := os.MkdirAll(filepath.Join(migRoot, "db", "migrations"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(migRoot, "db", "migrations", "00001_init.sql"), []byte("-- +goose Up\nCREATE TABLE items (id integer);\n-- +goose Down\nDROP TABLE items;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errOut.Reset()
	if code := run([]string{"check", "--strict"}, migRoot, &out, &errOut); code != 1 || !strings.Contains(out.String(), "advice [migration-markers]") {
		t.Errorf("migration-markers --strict: exit %d\n%s%s", code, out.String(), errOut.String())
	}
	out.Reset()
	errOut.Reset()
	if code := run([]string{"check"}, migRoot, &out, &errOut); code != 0 {
		t.Errorf("migration-markers plain check: exit %d\n%s%s", code, out.String(), errOut.String())
	}
	if err := os.WriteFile(filepath.Join(migRoot, ".gantry-check.json"), []byte(`{"requireIssue":true,"exceptions":[{"rule":"migration-markers","file":"db/migrations/00001_init.sql","reason":"Migrating markers in #170."}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errOut.Reset()
	if code := run([]string{"check", "--strict"}, migRoot, &out, &errOut); code != 0 || !strings.Contains(out.String(), "gantry check: 0 violation(s), 0 advisory finding(s)") {
		t.Errorf("excepted migration-markers --strict: exit %d\n%s%s", code, out.String(), errOut.String())
	}
}

func TestStrictLocalFailsOnAdvice(t *testing.T) {
	made := "// Code generated by templ - DO NOT EDIT.\n\n// templ: version: " + pins.Templ + "\n\npackage posts\n"
	root := t.TempDir()
	for name, body := range map[string]string{
		"sqlc.yaml":                "version: \"2\"\nsql:\n  - engine: sqlite\n    schema: db/schema.sql\n    queries: app/models/*.sql\n",
		"app/posts/index.templ":    "package posts\n",
		"app/posts/index_templ.go": made,
		"editor.js":                `document.querySelector('form')`,
	} {
		p := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	steps(t, "")
	runQuietlyIn = func(dir, name string, args ...string) ([]byte, error) {
		if name == "templ" {
			return nil, os.WriteFile(filepath.Join(dir, "app", "posts", "index_templ.go"), []byte(made), 0o644)
		}
		return nil, nil
	}

	code, out, stderr := gantry(t, root, "check", "--strict", "--local")
	if code != 1 {
		t.Errorf("advisory --strict --local: exit %d, want 1\n%s%s", code, out, stderr)
	}
	for _, want := range []string{"advice [form-scope]", "gantry check: 0 violation(s), 1 advisory finding(s)", "gantry check: 0 stale generated file(s)"} {
		if !strings.Contains(out, want) {
			t.Errorf("advisory --strict --local missing %q in\n%s", want, out)
		}
	}

	if code, out, stderr := gantry(t, root, "check", "--local"); code != 0 || !strings.Contains(out, "advice [form-scope]") || !strings.Contains(out, "0 stale generated file(s)") {
		t.Errorf("advisory --local: exit %d\n%s%s", code, out, stderr)
	}
	if code, out, stderr := gantry(t, root, "check", "--strict"); code != 1 || !strings.Contains(out, "advice [form-scope]") || !strings.Contains(out, "generated files were not checked") {
		t.Errorf("advisory --strict with skipped generated check: exit %d\n%s%s", code, out, stderr)
	}

	if err := os.WriteFile(filepath.Join(root, ".gantry-check.json"), []byte(`{"requireIssue":true,"exceptions":[{"rule":"form-scope","file":"editor.js","reason":"Standalone form page (#170)."}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, out, stderr := gantry(t, root, "check", "--strict", "--local"); code != 0 || !strings.Contains(out, "0 violation(s), 0 advisory finding(s)") || !strings.Contains(out, "0 stale generated file(s)") {
		t.Errorf("excepted advisory --strict --local: exit %d\n%s%s", code, out, stderr)
	}

	if err := os.WriteFile(filepath.Join(root, "app", "posts", "index_templ.go"), []byte(made+"// stale\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, out, stderr := gantry(t, root, "check", "--strict", "--local"); code != 1 || !strings.Contains(out, "1 stale generated file(s)") {
		t.Errorf("stale generated --strict --local: exit %d\n%s%s", code, out, stderr)
	}
	if code, out, stderr := gantry(t, root, "check", "--local"); code != 1 || !strings.Contains(out, "1 stale generated file(s)") {
		t.Errorf("stale generated --local: exit %d\n%s%s", code, out, stderr)
	}
}

func TestStrictSurfacesGeneratedError(t *testing.T) {
	made := "// Code generated by templ - DO NOT EDIT.\n\n// templ: version: " + pins.Templ + "\n\npackage posts\n"
	cases := []struct {
		name        string
		findingFile string
		findingBody string
		wantFinding string
		wantSummary string
	}{
		{
			name:        "advisory",
			findingFile: "editor.js",
			findingBody: `document.querySelector('form')`,
			wantFinding: "advice [form-scope]",
			wantSummary: "gantry check: 0 violation(s), 1 advisory finding(s)",
		},
		{
			name:        "violation",
			findingFile: "app/editor.html",
			findingBody: "<!doctype html>\n<script src=\"/menu-assets/editor.js?v=1\"></script>",
			wantFinding: "error [asset-url]",
			wantSummary: "gantry check: 1 violation(s), 0 advisory finding(s)",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			for name, body := range map[string]string{
				"compose.yml":              "name: shop\nservices:\n  app:\n    build: { context: ., target: dev }\n",
				"sqlc.yaml":                "version: \"2\"\nsql:\n  - engine: sqlite\n    schema: db/schema.sql\n    queries: app/models/*.sql\n",
				"app/posts/index.templ":    "package posts\n",
				"app/posts/index_templ.go": made,
				tc.findingFile:             tc.findingBody,
			} {
				p := filepath.Join(root, filepath.FromSlash(name))
				if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			t.Run("local tool error", func(t *testing.T) {
				steps(t, "")
				runQuietlyIn = func(dir, name string, args ...string) ([]byte, error) {
					return []byte("templ parse error\n"), errors.New("exit status 1")
				}

				code, out, stderr := gantry(t, root, "check", "--strict", "--local")
				if code != 1 {
					t.Errorf("exit %d, want 1\nstdout:\n%s\nstderr:\n%s", code, out, stderr)
				}
				for _, want := range []string{tc.wantFinding, tc.wantSummary, "templ parse error"} {
					if !strings.Contains(out, want) {
						t.Errorf("stdout missing %q:\n%s", want, out)
					}
				}
				if want := "gantry: templ generate failed in a copy of the app (exit status 1)"; !strings.Contains(stderr, want) {
					t.Errorf("stderr = %q, want %q", stderr, want)
				}
			})

			t.Run("container tool error", func(t *testing.T) {
				steps(t, "")
				runQuietlyIn = func(dir, name string, args ...string) ([]byte, error) {
					return []byte("container templ error\n"), errors.New("exit status 1")
				}

				code, out, stderr := gantry(t, root, "check", "--strict")
				if code != 1 {
					t.Errorf("exit %d, want 1\nstdout:\n%s\nstderr:\n%s", code, out, stderr)
				}
				for _, want := range []string{tc.wantFinding, tc.wantSummary, "container templ error"} {
					if !strings.Contains(out, want) {
						t.Errorf("stdout missing %q:\n%s", want, out)
					}
				}
				if want := "gantry: running templ generate in the app's container via houston exec failed (exit status 1)"; !strings.Contains(stderr, want) {
					t.Errorf("stderr = %q, want %q", stderr, want)
				}
			})

			t.Run("container interrupt", func(t *testing.T) {
				steps(t, "")
				wasNotify := notifyInterrupt
				t.Cleanup(func() { notifyInterrupt = wasNotify })
				var sigCh chan<- os.Signal
				notifyInterrupt = func(c chan<- os.Signal) func() {
					sigCh = c
					return func() {}
				}
				runQuietlyIn = func(dir, name string, args ...string) ([]byte, error) {
					sigCh <- os.Interrupt
					return nil, errExit(130)
				}

				code, out, stderr := gantry(t, root, "check", "--strict")
				if code != 1 {
					t.Errorf("exit %d, want 1\nstdout:\n%s\nstderr:\n%s", code, out, stderr)
				}
				for _, want := range []string{tc.wantFinding, tc.wantSummary} {
					if !strings.Contains(out, want) {
						t.Errorf("stdout missing %q:\n%s", want, out)
					}
				}
				if want := "gantry: interrupted"; !strings.Contains(stderr, want) {
					t.Errorf("stderr = %q, want %q", stderr, want)
				}
			})

			t.Run("stale generated", func(t *testing.T) {
				steps(t, "")
				runQuietlyIn = func(dir, name string, args ...string) ([]byte, error) {
					if name == "templ" {
						return nil, os.WriteFile(filepath.Join(dir, "app", "posts", "index_templ.go"), []byte(made+"// regenerated\n"), 0o644)
					}
					return nil, nil
				}

				code, out, stderr := gantry(t, root, "check", "--strict", "--local")
				if code != 1 {
					t.Errorf("exit %d, want 1\nstdout:\n%s\nstderr:\n%s", code, out, stderr)
				}
				for _, want := range []string{tc.wantFinding, tc.wantSummary, "gantry check: 1 stale generated file(s)"} {
					if !strings.Contains(out, want) {
						t.Errorf("stdout missing %q:\n%s", want, out)
					}
				}
				if stderr != "" {
					t.Errorf("stderr = %q, want empty", stderr)
				}
			})
		})
	}
}

func TestStaleExceptionIsAdvice(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, ".gantry-check.json"), []byte(`{"exceptions":[{"rule":"asset-url","file":"app/gone.html","reason":"Deleted page (#170)."}]}`), 0644); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if code := run([]string{"check"}, root, &out, &out); code != 0 {
		t.Errorf("stale exception plain check: exit %d, want 0\n%s", code, out.String())
	}
	if !strings.Contains(out.String(), ".gantry-check.json: advice [stale-exception]: exception asset-url app/gone.html matched nothing") || !strings.Contains(out.String(), "0 violation(s), 1 advisory finding(s)") {
		t.Errorf("stale exception plain check output:\n%s", out.String())
	}
	out.Reset()
	if code := run([]string{"check", "--strict"}, root, &out, &out); code != 1 {
		t.Errorf("stale exception --strict: exit %d, want 1\n%s", code, out.String())
	}
	if !strings.Contains(out.String(), ".gantry-check.json: advice [stale-exception]: exception asset-url app/gone.html matched nothing") {
		t.Errorf("stale exception --strict output:\n%s", out.String())
	}

	reasonRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(reasonRoot, "editor.js"), []byte(`document.querySelector('form')`), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(reasonRoot, ".gantry-check.json"), []byte(`{"exceptions":[{"rule":"form-scope","file":"editor.js","reason":"Standalone form page."}]}`), 0644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if code := run([]string{"check"}, reasonRoot, &out, &out); code != 0 {
		t.Errorf("exception-reason plain check: exit %d, want 0\n%s", code, out.String())
	}
	if !strings.Contains(out.String(), ".gantry-check.json: advice [exception-reason]:") || !strings.Contains(out.String(), "0 violation(s), 1 advisory finding(s)") {
		t.Errorf("exception-reason plain check output:\n%s", out.String())
	}
	out.Reset()
	if code := run([]string{"check", "--strict"}, reasonRoot, &out, &out); code != 1 {
		t.Errorf("exception-reason --strict: exit %d, want 1\n%s", code, out.String())
	}
	if !strings.Contains(out.String(), ".gantry-check.json: advice [exception-reason]:") {
		t.Errorf("exception-reason --strict output:\n%s", out.String())
	}
}

func TestCheckGenerated(t *testing.T) {
	made := map[string]string{
		"app/posts/index_templ.go": "// Code generated by templ - DO NOT EDIT.\n\n// templ: version: " + pins.Templ + "\n\npackage posts\n",
		"app/models/posts.sql.go":  "// Code generated by sqlc. DO NOT EDIT.\n// versions:\n//   sqlc v1.31.1\n// source: posts.sql\n\npackage models\n",
		"app/models/tables.go":     "// Code generated by sqlc. DO NOT EDIT.\n// versions:\n//   sqlc v1.31.1\n\npackage models\n",
	}
	root := t.TempDir()
	for name, body := range map[string]string{
		"sqlc.yaml":             "version: \"2\"\nsql:\n  - engine: sqlite\n    schema: db/schema.sql\n    queries: app/models/*.sql\n",
		"db/schema.sql":         "CREATE TABLE posts (id integer);\n",
		"app/models/posts.sql":  "-- name: ListPosts :many\nSELECT * FROM posts;\n",
		"app/posts/index.templ": "package posts\n",
		".git/HEAD":             "ref: refs/heads/main\n",
	} {
		os.MkdirAll(filepath.Join(root, filepath.Dir(name)), 0o755)
		os.WriteFile(filepath.Join(root, name), []byte(body), 0o644)
	}
	for name, body := range made {
		os.WriteFile(filepath.Join(root, name), []byte(body), 0o644)
	}
	ran := steps(t, "")
	runQuietlyIn = func(dir, name string, args ...string) ([]byte, error) {
		*ran = append(*ran, append([]string{name}, args...))
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			t.Errorf("%s ran in a copy with .git", name)
		}
		for file, source := range map[string]string{
			"app/posts/index_templ.go": "app/posts/index.templ",
			"app/models/posts.sql.go":  "app/models/posts.sql",
			"app/models/tables.go":     "db/schema.sql",
		} {
			if _, err := os.Stat(filepath.Join(dir, source)); err == nil && strings.HasSuffix(file, "_templ.go") == (name == "templ") {
				os.WriteFile(filepath.Join(dir, file), []byte(made[file]), 0o644)
			}
		}
		return nil, nil
	}
	check := func() (int, string) {
		t.Helper()
		*ran = nil
		code, out, stderr := gantry(t, root, "check", "--generated", "--local")
		return code, out + stderr
	}

	if code, out := check(); code != 0 || !strings.Contains(out, "0 stale") || len(*ran) != 2 {
		t.Fatalf("fresh: exit %d, ran %q\n%s", code, *ran, out)
	}

	os.WriteFile(filepath.Join(root, "app/posts/index_templ.go"), []byte(made["app/posts/index_templ.go"]+"// by hand\n"), 0o644)
	os.WriteFile(filepath.Join(root, "app/models/posts.sql.go"), []byte(made["app/models/posts.sql.go"]+"// by hand\n"), 0o644)
	os.Remove(filepath.Join(root, "app/models/tables.go"))
	code, out := check()
	for _, want := range []string{
		"app/posts/index_templ.go differs from templ generate of app/posts/index.templ; edit app/posts/index.templ",
		"app/models/posts.sql.go differs from sqlc generate of app/models/posts.sql; edit app/models/posts.sql",
		"app/models/tables.go is missing: sqlc generate makes it from db/schema.sql",
		"3 stale",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("hand edits: no %q in\n%s", want, out)
		}
	}
	if code != 1 {
		t.Errorf("hand edits: exit %d, want 1", code)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "app/posts/index_templ.go")); !strings.HasSuffix(string(b), "// by hand\n") {
		t.Error("the app's own file was regenerated")
	}

	os.Remove(filepath.Join(root, "app/models/posts.sql"))
	os.Remove(filepath.Join(root, "app/models/posts.sql.go"))
	os.WriteFile(filepath.Join(root, "app/posts/index_templ.go"), []byte(made["app/posts/index_templ.go"]), 0o644)
	if code, out := check(); code != 0 || len(*ran) != 1 || (*ran)[0][0] != "templ" {
		t.Errorf("no queries: exit %d, ran %q\n%s", code, *ran, out)
	}

	os.WriteFile(filepath.Join(root, "app/models/posts.sql.go"), []byte(made["app/models/posts.sql.go"]), 0o644)
	os.Remove(filepath.Join(root, "app/posts/index.templ"))
	code, out = check()
	for _, want := range []string{
		"app/models/posts.sql.go isn't made by sqlc generate any more: delete it, or restore app/models/posts.sql",
		"app/posts/index_templ.go isn't made by templ generate any more: delete it, or restore app/posts/index.templ",
		"2 stale",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("orphans: no %q in\n%s", want, out)
		}
	}
	if code != 1 {
		t.Errorf("orphans: exit %d, want 1", code)
	}
	os.Remove(filepath.Join(root, "app/models/posts.sql.go"))
	os.WriteFile(filepath.Join(root, "app/posts/index.templ"), []byte("package posts\n"), 0o644)

	os.WriteFile(filepath.Join(root, "app/posts/index_templ.go"), []byte(strings.Replace(made["app/posts/index_templ.go"], pins.Templ, "v0.3.900", 1)), 0o644)
	code, out = check()
	if want := "app/posts/index_templ.go was made by templ v0.3.900, and the templ here is " + pins.Templ + ": check with the app's, the version its Dockerfile installs"; code != 1 || !strings.Contains(out, want) || strings.Contains(out, "edit app/posts/index.templ") {
		t.Errorf("another templ: exit %d, want 1 and %q, not an edit, in\n%s", code, want, out)
	}
	os.WriteFile(filepath.Join(root, "app/posts/index_templ.go"), []byte(made["app/posts/index_templ.go"]), 0o644)

	lookPath = func(name string) (string, error) { return "", exec.ErrNotFound }
	if code, out := check(); code != 1 || !strings.Contains(out, "templ isn't installed") {
		t.Errorf("no templ: exit %d\n%s", code, out)
	}
}

func generateSources(t *testing.T, dir string) {
	t.Helper()
	for _, tool := range []string{"templ", "sqlc"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " isn't installed: run it in the toolchain (bin/go)")
		}
	}
	tools := []string{"templ"}
	if hasQueries(dir) {
		tools = []string{"sqlc", "templ"}
	}
	for _, tool := range tools {
		cmd := exec.Command(tool, "generate")
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s generate: %v\n%s", tool, err, out)
		}
	}
}

func TestCheckCatchesStaleGenerated(t *testing.T) {
	dir := shopApp(t, "sqlite")
	generate(t, dir, "posts", "title:string")
	d := testkit.DB(t, func(ctx context.Context, d *db.DB) error {
		return d.Migrate(ctx, os.DirFS(filepath.Join(dir, "db", "migrations")), "app_migrations")
	})
	schema, err := d.Schema(t.Context(), "app_migrations")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "db", "schema.sql"), []byte(schema), 0o644); err != nil {
		t.Fatal(err)
	}
	generateSources(t, dir)

	for _, args := range [][]string{{"check", "--local"}, {"check", "--strict", "--local"}, {"check", "--generated", "--local"}} {
		if code, out, stderr := gantry(t, dir, args...); code != 0 {
			t.Fatalf("fresh gantry %s: exit %d\n%s%s", strings.Join(args, " "), code, out, stderr)
		}
	}

	schemaPath := filepath.Join(dir, "db", "schema.sql")
	if err := os.WriteFile(schemaPath, []byte(schema+"\nCREATE TABLE auth_email_changes (id integer);\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"check", "--local"}, {"check", "--strict", "--local"}} {
		code, out, stderr := gantry(t, dir, args...)
		if code != 1 {
			t.Errorf("stale schema: gantry %s exit %d, want 1\n%s%s", strings.Join(args, " "), code, out, stderr)
		}
		if !strings.Contains(out, "app/models/tables.go") {
			t.Errorf("stale schema: gantry %s has no tables.go in\n%s%s", strings.Join(args, " "), out, stderr)
		}
	}
	if code, out, stderr := gantry(t, dir, "check", "--generated", "--local"); code != 1 || !strings.Contains(out, "app/models/tables.go") {
		t.Errorf("stale schema: check --generated --local exit %d\n%s%s", code, out, stderr)
	}

	if err := os.WriteFile(schemaPath, []byte(schema), 0o644); err != nil {
		t.Fatal(err)
	}
	generateSources(t, dir)
	if code, out, stderr := gantry(t, dir, "check", "--strict", "--local"); code != 0 {
		t.Fatalf("schema restored: exit %d\n%s%s", code, out, stderr)
	}

	templPath := filepath.Join(dir, "app", "posts", "index.templ")
	body, err := os.ReadFile(templPath)
	if err != nil {
		t.Fatal(err)
	}
	edited := strings.Replace(string(body), `"Title"`, `"Headline"`, 1)
	if edited == string(body) {
		t.Fatalf("index.templ has no Title column to edit:\n%s", body)
	}
	if err := os.WriteFile(templPath, []byte(edited), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"check", "--local"}, {"check", "--strict", "--local"}} {
		code, out, stderr := gantry(t, dir, args...)
		if code != 1 {
			t.Errorf("stale templ: gantry %s exit %d, want 1\n%s%s", strings.Join(args, " "), code, out, stderr)
		}
		if !strings.Contains(out, "app/posts/index_templ.go") {
			t.Errorf("stale templ: gantry %s has no index_templ.go in\n%s%s", strings.Join(args, " "), out, stderr)
		}
	}

	generateSources(t, dir)
	for _, args := range [][]string{{"check", "--local"}, {"check", "--strict", "--local"}, {"check", "--generated", "--local"}} {
		if code, out, stderr := gantry(t, dir, args...); code != 0 {
			t.Errorf("regenerated gantry %s: exit %d\n%s%s", strings.Join(args, " "), code, out, stderr)
		}
	}
}

func TestCheckWithoutGeneratorTools(t *testing.T) {
	dir := shopApp(t, "sqlite")
	lookPath = func(string) (string, error) { return "", exec.ErrNotFound }
	t.Cleanup(func() { lookPath = exec.LookPath })
	for _, args := range [][]string{{"check", "--local"}, {"check", "--strict", "--local"}} {
		code, out, stderr := gantry(t, dir, args...)
		if code != 0 {
			t.Errorf("no tools: gantry %s exit %d, want 0\n%s%s", strings.Join(args, " "), code, out, stderr)
		}
		if !strings.Contains(out+stderr, "templ isn't installed") || !strings.Contains(out+stderr, "generated files were not checked") {
			t.Errorf("no tools: gantry %s has no skip message in\n%s%s", strings.Join(args, " "), out, stderr)
		}
	}
	if code, out, stderr := gantry(t, dir, "check", "--generated", "--local"); code != 1 || !strings.Contains(out+stderr, "templ isn't installed") {
		t.Errorf("no tools: check --generated --local exit %d\n%s%s", code, out, stderr)
	}
}

func TestCheckYAMLListQueries(t *testing.T) {
	dir := shopApp(t, "sqlite")
	generate(t, dir, "posts", "title:string")
	d := testkit.DB(t, func(ctx context.Context, d *db.DB) error {
		return d.Migrate(ctx, os.DirFS(filepath.Join(dir, "db", "migrations")), "app_migrations")
	})
	schema, err := d.Schema(t.Context(), "app_migrations")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "db", "schema.sql"), []byte(schema), 0o644); err != nil {
		t.Fatal(err)
	}
	yaml := "version: \"2\"\nsql:\n  - engine: sqlite\n    schema: db/schema.sql\n    queries:\n      - app/models/posts.sql\n    gen:\n      go:\n        package: models\n        out: app/models\n        sql_package: database/sql\n        output_db_file_name: queries.go\n        output_models_file_name: tables.go\n        emit_empty_slices: true\n"
	if err := os.WriteFile(filepath.Join(dir, "sqlc.yaml"), []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	generateSources(t, dir)
	if !hasQueries(dir) {
		t.Fatal("YAML list queries were not seen")
	}
	for _, args := range [][]string{{"check", "--local"}, {"check", "--strict", "--local"}, {"check", "--generated", "--local"}} {
		if code, out, stderr := gantry(t, dir, args...); code != 0 {
			t.Errorf("YAML list: gantry %s exit %d\n%s%s", strings.Join(args, " "), code, out, stderr)
		}
	}
}

func TestCheckGeneratedTools(t *testing.T) {
	for _, tool := range []string{"templ", "sqlc"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " isn't installed: run it in the toolchain (bin/go)")
		}
	}
	dir := shopApp(t, "sqlite")
	generate(t, dir, "posts", "title:string")
	d := testkit.DB(t, func(ctx context.Context, d *db.DB) error {
		return d.Migrate(ctx, os.DirFS(filepath.Join(dir, "db", "migrations")), "app_migrations")
	})
	schema, err := d.Schema(t.Context(), "app_migrations")
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, "db", "schema.sql"), []byte(schema), 0o644)
	for _, tool := range []string{"sqlc", "templ"} {
		cmd := exec.Command(tool, "generate")
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s generate: %v\n%s", tool, err, out)
		}
	}
	if code, out, stderr := gantry(t, dir, "check", "--generated", "--local"); code != 0 {
		t.Fatalf("fresh: exit %d\n%s%s", code, out, stderr)
	}
	for _, file := range []string{"app/posts/index_templ.go", "app/models/posts.sql.go"} {
		b, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil {
			t.Fatal(err)
		}
		os.WriteFile(filepath.Join(dir, file), append(b, "// by hand\n"...), 0o644)
	}
	code, out, _ := gantry(t, dir, "check", "--generated", "--local")
	for _, want := range []string{"edit app/posts/index.templ,", "edit app/models/posts.sql,", "2 stale"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in\n%s", want, out)
		}
	}
	if code != 1 {
		t.Errorf("exit %d, want 1", code)
	}

	for file, stamp := range map[string]*regexp.Regexp{"app/posts/index_templ.go": templStamp, "app/models/posts.sql.go": sqlcStamp} {
		b, _ := os.ReadFile(filepath.Join(dir, file))
		m := stamp.FindSubmatchIndex(b)
		if m == nil {
			t.Fatalf("%s has no version stamp:\n%s", file, b)
		}
		os.WriteFile(filepath.Join(dir, file), append(append(append([]byte{}, b[:m[2]]...), "v0.0.1"...), b[m[3]:]...), 0o644)
	}
	os.Remove(filepath.Join(dir, "app/posts/form.templ"))
	_, out, _ = gantry(t, dir, "check", "--generated", "--local")
	for _, want := range []string{
		"app/posts/index_templ.go was made by templ v0.0.1, and the templ here is v",
		"app/models/posts.sql.go was made by sqlc v0.0.1, and the sqlc here is v",
		"app/posts/form_templ.go isn't made by templ generate any more: delete it, or restore app/posts/form.templ",
		"3 stale",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in\n%s", want, out)
		}
	}
}

func TestRuleCatalog(t *testing.T) {
	var out bytes.Buffer
	if code := run([]string{"check", "--rules"}, t.TempDir(), &out, &out); code != 0 {
		t.Fatal(code, out.String())
	}
	if !strings.Contains(out.String(), "asset-url [error]") || !strings.Contains(out.String(), "cache invalidation") {
		t.Fatal(out.String())
	}
}

func TestStrictFromTheAppsRootFindsCachedHandlersInOtherPackages(t *testing.T) {
	root := t.TempDir()
	for name, body := range map[string]string{
		"go.mod": "module example.com/shop\n",
		"app/routes.go": `package app

import (
	"github.com/scttymn/gantry/web"

	"example.com/shop/app/home"
)

func (a *App) Router() *web.Router {
	rt := web.NewRouter(nil, nil)
	rt.Cached("GET /{$}", home.Controller{}.Show)
	rt.Cached("GET /theme", home.Controller{}.Theme)
	return rt
}
`,
		"app/home/controller.go": `package home

import (
	"net/http"

	"github.com/scttymn/gantry/auth"
)

type Controller struct{}

func (c Controller) Show(w http.ResponseWriter, r *http.Request) error {
	if u, ok := auth.Current(r); ok {
		return render(w, "Hello, "+u.Email)
	}
	return render(w, "Hello")
}

func (c Controller) Theme(w http.ResponseWriter, r *http.Request) error {
	http.SetCookie(w, &http.Cookie{Name: "theme", Value: r.FormValue("theme")})
	return render(w, "Theme")
}
`,
		"app/posts/config.go":  "package posts\n\nimport \"os\"\n\nvar Key = os.Getenv(\"POSTS_KEY\")\n",
		"app/legacy/config.go": "package legacy\n\nimport \"os\"\n\nvar Key = os.Getenv(\"LEGACY_KEY\")\n",
		".gantry-check.json":   `{"exceptions":[{"rule":"env-outside-config","file":"app/legacy/config.go","reason":"moves to config in #1"}]}`,
	} {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(root)
	var out, errOut strings.Builder
	if code := run([]string{"check", "--strict", "--json"}, ".", &out, &errOut); code != 1 {
		t.Fatalf("exit %d, want 1: %s%s", code, out.String(), errOut.String())
	}
	var report struct {
		Findings []checkFinding `json:"findings"`
	}
	if err := json.Unmarshal([]byte(out.String()), &report); err != nil {
		t.Fatal(err, out.String())
	}
	var got []string
	for _, f := range report.Findings {
		got = append(got, f.File+" "+f.Rule)
	}
	for _, want := range []string{"app/routes.go cached-scope", "app/routes.go cache-set-cookie", "app/posts/config.go env-outside-config"} {
		if !slices.Contains(got, want) {
			t.Errorf("no %s in %q", want, got)
		}
	}
	for _, unwanted := range []string{"app/legacy/config.go env-outside-config", ".gantry-check.json stale-exception"} {
		if slices.Contains(got, unwanted) {
			t.Errorf("%s in %q: the exception should hide the one and match", unwanted, got)
		}
	}
}

func writeExecutable(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

func setupContainerTools(t *testing.T, made map[string]string, logFile string) string {
	t.Helper()
	dir := t.TempDir()
	fixtures := filepath.Join(dir, "fixtures")
	for rel, body := range made {
		p := filepath.Join(fixtures, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeExecutable(t, filepath.Join(dir, "templ"), "#!/bin/sh\nset -eu\nprintf 'templ %s\\n' \"$*\" >> "+shellQuote(logFile)+"\nif [ -e .git ]; then echo '.git leaked into container scratch' >&2; exit 97; fi\nif [ -f app/posts/index.templ ]; then\n  mkdir -p app/posts\n  cp "+shellQuote(filepath.Join(fixtures, "app/posts/index_templ.go"))+" app/posts/index_templ.go\nfi\n")
	writeExecutable(t, filepath.Join(dir, "sqlc"), "#!/bin/sh\nset -eu\nprintf 'sqlc %s\\n' \"$*\" >> "+shellQuote(logFile)+"\nif [ -e .git ]; then echo '.git leaked into container scratch' >&2; exit 97; fi\nif [ -f app/models/posts.sql ]; then\n  mkdir -p app/models\n  cp "+shellQuote(filepath.Join(fixtures, "app/models/posts.sql.go"))+" app/models/posts.sql.go\n  cp "+shellQuote(filepath.Join(fixtures, "app/models/tables.go"))+" app/models/tables.go\nfi\n")
	return dir
}

func writeHoustonShim(t *testing.T, binDir, containerPath, logFile string) {
	t.Helper()
	script := "#!/bin/sh\nset -eu\nprintf '%s\\n' \"$*\" >> " + shellQuote(logFile) + "\n[ \"$1\" = \"exec\" ]\nshift\nif [ -d \"$PWD/.gantry\" ]; then\n  bad=$(find \"$PWD/.gantry\" -type f \\( -name '*.go' -o -name '*.templ' -o -name '*.sql' -o -name '*.js' -o -name '*.css' \\))\n  if [ -n \"$bad\" ]; then\n    echo \"watcher file under .gantry: $bad\" >&2\n    exit 98\n  fi\nfi\nPATH=" + shellQuote(containerPath) + "\nexport PATH\nexec \"$@\"\n"
	writeExecutable(t, filepath.Join(binDir, "houston"), script)
}

func writePoisonHostTools(t *testing.T, binDir, markerFile string) {
	t.Helper()
	for _, tool := range []string{"templ", "sqlc"} {
		writeExecutable(t, filepath.Join(binDir, tool), "#!/bin/sh\nprintf '%s %s\\n' "+shellQuote(tool)+" \"$*\" >> "+shellQuote(markerFile)+"\necho \"poison host "+tool+" invoked\" >&2\nexit 99\n")
	}
}

func containerTestApp(t *testing.T, made map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for name, body := range map[string]string{
		"compose.yml":           "name: shop\nservices:\n  app:\n    build: { context: ., target: dev }\n",
		"sqlc.yaml":             "version: \"2\"\nsql:\n  - engine: sqlite\n    schema: db/schema.sql\n    queries: app/models/*.sql\n",
		"db/schema.sql":         "CREATE TABLE posts (id integer);\n",
		"app/models/posts.sql":  "-- name: ListPosts :many\nSELECT * FROM posts;\n",
		"app/posts/index.templ": "package posts\n",
		".git/HEAD":             "ref: refs/heads/main\n",
	} {
		p := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for name, body := range made {
		p := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestCheckContainerNeverInvokesHostTools(t *testing.T) {
	made := map[string]string{
		"app/posts/index_templ.go": "// Code generated by templ - DO NOT EDIT.\n\n// templ: version: " + pins.Templ + "\n\npackage posts\n",
		"app/models/posts.sql.go":  "// Code generated by sqlc. DO NOT EDIT.\n// versions:\n//   sqlc v1.31.1\n// source: posts.sql\n\npackage models\n",
		"app/models/tables.go":     "// Code generated by sqlc. DO NOT EDIT.\n// versions:\n//   sqlc v1.31.1\n\npackage models\n",
	}
	root := containerTestApp(t, made)
	origPath := os.Getenv("PATH")
	poisonDir := t.TempDir()
	markerFile := filepath.Join(t.TempDir(), "poison-called")
	houstonLog := filepath.Join(t.TempDir(), "houston-calls")
	toolsLog := filepath.Join(t.TempDir(), "container-tools")
	containerDir := setupContainerTools(t, made, toolsLog)

	writePoisonHostTools(t, poisonDir, markerFile)
	writeHoustonShim(t, poisonDir, containerDir+string(os.PathListSeparator)+origPath, houstonLog)
	t.Setenv("PATH", poisonDir+string(os.PathListSeparator)+origPath)

	for _, args := range [][]string{{"check"}, {"check", "--strict"}, {"check", "--generated"}} {
		os.Remove(houstonLog)
		code, out, stderr := gantry(t, root, args...)
		if code != 0 || !strings.Contains(out, "0 stale generated file(s)") {
			t.Fatalf("gantry %s: exit %d\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), code, out, stderr)
		}
		if b, err := os.ReadFile(houstonLog); err != nil || !strings.Contains(string(b), "exec sh -c") {
			t.Errorf("gantry %s did not run houston exec: err=%v log=%q", strings.Join(args, " "), err, string(b))
		}
		if b, err := os.ReadFile(markerFile); err == nil {
			t.Fatalf("gantry %s invoked poisoned host tool: %s", strings.Join(args, " "), string(b))
		}
		if _, err := os.Stat(filepath.Join(root, ".gantry")); !os.IsNotExist(err) {
			t.Errorf("gantry %s left .gantry behind when it did not exist beforehand", strings.Join(args, " "))
		}
	}

	if err := os.Remove(filepath.Join(poisonDir, "houston")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", poisonDir)
	for _, args := range [][]string{{"check"}, {"check", "--strict"}} {
		code, out, stderr := gantry(t, root, args...)
		if code != 0 {
			t.Errorf("no houston: gantry %s exit %d, want 0\n%s%s", strings.Join(args, " "), code, out, stderr)
		}
		if !strings.Contains(out+stderr, "houston isn't installed") || !strings.Contains(out+stderr, "generated files were not checked") {
			t.Errorf("no houston: gantry %s missing skip notice in\n%s%s", strings.Join(args, " "), out, stderr)
		}
		if b, err := os.ReadFile(markerFile); err == nil {
			t.Fatalf("no houston: gantry %s invoked poisoned host tool: %s", strings.Join(args, " "), string(b))
		}
	}
	if code, out, stderr := gantry(t, root, "check", "--generated"); code != 1 || !strings.Contains(out+stderr, "houston isn't installed") {
		t.Errorf("no houston: check --generated exit %d\n%s%s", code, out, stderr)
	}
	if b, err := os.ReadFile(markerFile); err == nil {
		t.Fatalf("no houston: check --generated invoked poisoned host tool: %s", string(b))
	}

	writeHoustonShim(t, poisonDir, containerDir+string(os.PathListSeparator)+origPath, houstonLog)
	t.Setenv("PATH", poisonDir+string(os.PathListSeparator)+origPath)
	if err := os.Remove(filepath.Join(root, "compose.yml")); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"check"}, {"check", "--strict"}} {
		code, out, stderr := gantry(t, root, args...)
		if code != 0 {
			t.Errorf("no compose.yml: gantry %s exit %d, want 0\n%s%s", strings.Join(args, " "), code, out, stderr)
		}
		if !strings.Contains(out+stderr, "compose.yml") || !strings.Contains(out+stderr, "generated files were not checked") {
			t.Errorf("no compose.yml: gantry %s missing skip notice in\n%s%s", strings.Join(args, " "), out, stderr)
		}
		if b, err := os.ReadFile(markerFile); err == nil {
			t.Fatalf("no compose.yml: gantry %s invoked poisoned host tool: %s", strings.Join(args, " "), string(b))
		}
	}
	if code, out, stderr := gantry(t, root, "check", "--generated"); code != 1 || !strings.Contains(out+stderr, "compose.yml") {
		t.Errorf("no compose.yml: check --generated exit %d\n%s%s", code, out, stderr)
	}
	if b, err := os.ReadFile(markerFile); err == nil {
		t.Fatalf("no compose.yml: check --generated invoked poisoned host tool: %s", string(b))
	}

	if code, out, stderr := gantry(t, root, "check", "--generated", "--local"); code != 1 || !strings.Contains(out+stderr, "poison host templ invoked") {
		t.Errorf("--local should invoke host templ: exit %d\n%s%s", code, out, stderr)
	}
}

func TestCheckContainerDiagnosticsAndSafety(t *testing.T) {
	made := map[string]string{
		"app/posts/index_templ.go": "// Code generated by templ - DO NOT EDIT.\n\n// templ: version: " + pins.Templ + "\n\npackage posts\n",
		"app/models/posts.sql.go":  "// Code generated by sqlc. DO NOT EDIT.\n// versions:\n//   sqlc v1.31.1\n// source: posts.sql\n\npackage models\n",
		"app/models/tables.go":     "// Code generated by sqlc. DO NOT EDIT.\n// versions:\n//   sqlc v1.31.1\n\npackage models\n",
	}
	root := containerTestApp(t, made)
	keepFile := filepath.Join(root, ".gantry", "bin", "keep")
	if err := os.MkdirAll(filepath.Dir(keepFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keepFile, []byte("keep\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	origPath := os.Getenv("PATH")
	shimDir := t.TempDir()
	houstonLog := filepath.Join(t.TempDir(), "houston-calls")
	toolsLog := filepath.Join(t.TempDir(), "container-tools")
	containerDir := setupContainerTools(t, made, toolsLog)
	writeHoustonShim(t, shimDir, containerDir+string(os.PathListSeparator)+origPath, houstonLog)
	t.Setenv("PATH", shimDir+string(os.PathListSeparator)+origPath)

	assertCleanGantryDir := func() {
		t.Helper()
		if left, _ := filepath.Glob(filepath.Join(root, ".gantry", "*.tar")); len(left) > 0 {
			t.Errorf("temp tar files left behind: %q", left)
		}
		if b, err := os.ReadFile(keepFile); err != nil || string(b) != "keep\n" {
			t.Errorf(".gantry/bin/keep altered: err=%v body=%q", err, string(b))
		}
	}

	check := func() (int, string) {
		t.Helper()
		os.Remove(toolsLog)
		code, out, stderr := gantry(t, root, "check", "--generated")
		assertCleanGantryDir()
		return code, out + stderr
	}

	if code, out := check(); code != 0 || !strings.Contains(out, "0 stale") {
		t.Fatalf("clean: exit %d\n%s", code, out)
	}
	if b, _ := os.ReadFile(toolsLog); string(b) != "templ generate\nsqlc generate\n" {
		t.Errorf("clean ran %q, want templ generate then sqlc generate", string(b))
	}

	os.WriteFile(filepath.Join(root, "app/posts/index_templ.go"), []byte(made["app/posts/index_templ.go"]+"// by hand\n"), 0o644)
	os.WriteFile(filepath.Join(root, "app/models/posts.sql.go"), []byte(made["app/models/posts.sql.go"]+"// by hand\n"), 0o644)
	os.Remove(filepath.Join(root, "app/models/tables.go"))
	code, out := check()
	for _, want := range []string{
		"app/posts/index_templ.go differs from templ generate of app/posts/index.templ; edit app/posts/index.templ",
		"app/models/posts.sql.go differs from sqlc generate of app/models/posts.sql; edit app/models/posts.sql",
		"app/models/tables.go is missing: sqlc generate makes it from db/schema.sql",
		"3 stale",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("hand edits: no %q in\n%s", want, out)
		}
	}
	if code != 1 {
		t.Errorf("hand edits: exit %d, want 1", code)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "app/posts/index_templ.go")); !strings.HasSuffix(string(b), "// by hand\n") {
		t.Error("container check mutated app/posts/index_templ.go")
	}
	if _, err := os.Stat(filepath.Join(root, "app/models/tables.go")); !os.IsNotExist(err) {
		t.Error("container check created missing app/models/tables.go in working tree")
	}

	os.Remove(filepath.Join(root, "app/models/posts.sql"))
	os.Remove(filepath.Join(root, "app/models/posts.sql.go"))
	os.WriteFile(filepath.Join(root, "app/posts/index_templ.go"), []byte(made["app/posts/index_templ.go"]), 0o644)
	if code, out := check(); code != 0 {
		t.Errorf("no queries: exit %d\n%s", code, out)
	}
	if b, _ := os.ReadFile(toolsLog); string(b) != "templ generate\n" {
		t.Errorf("no queries ran %q, want templ generate only", string(b))
	}

	os.WriteFile(filepath.Join(root, "app/models/posts.sql.go"), []byte(made["app/models/posts.sql.go"]), 0o644)
	os.Remove(filepath.Join(root, "app/posts/index.templ"))
	code, out = check()
	for _, want := range []string{
		"app/models/posts.sql.go isn't made by sqlc generate any more: delete it, or restore app/models/posts.sql",
		"app/posts/index_templ.go isn't made by templ generate any more: delete it, or restore app/posts/index.templ",
		"2 stale",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("orphans: no %q in\n%s", want, out)
		}
	}
	if code != 1 {
		t.Errorf("orphans: exit %d, want 1", code)
	}
	os.Remove(filepath.Join(root, "app/models/posts.sql.go"))
	os.WriteFile(filepath.Join(root, "app/posts/index.templ"), []byte("package posts\n"), 0o644)

	os.WriteFile(filepath.Join(root, "app/posts/index_templ.go"), []byte(strings.Replace(made["app/posts/index_templ.go"], pins.Templ, "v0.3.900", 1)), 0o644)
	code, out = check()
	if want := "app/posts/index_templ.go was made by templ v0.3.900, and the app's container has " + pins.Templ + ": rebuild the dev image (restart bin/gantry dev) if the Dockerfile changed, then run bin/gantry exec templ generate and commit it"; code != 1 || !strings.Contains(out, want) || strings.Contains(out, "edit app/posts/index.templ") {
		t.Errorf("version mismatch: exit %d, want 1 and %q in\n%s", code, want, out)
	}
	os.WriteFile(filepath.Join(root, "app/posts/index_templ.go"), []byte(made["app/posts/index_templ.go"]), 0o644)

	writeExecutable(t, filepath.Join(containerDir, "templ"), "#!/bin/sh\necho 'templ parse error: line 3' >&2\nexit 1\n")
	code, out = check()
	if code != 1 || !strings.Contains(out, "templ parse error: line 3") || !strings.Contains(out, "running templ generate in the app's container via houston exec failed") {
		t.Errorf("tool failure: exit %d\n%s", code, out)
	}
}

func TestCheckContainerWithRealTools(t *testing.T) {
	for _, tool := range []string{"templ", "sqlc"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " isn't installed: run it in the toolchain (bin/go)")
		}
	}
	dir := shopApp(t, "sqlite")
	generate(t, dir, "posts", "title:string")
	d := testkit.DB(t, func(ctx context.Context, d *db.DB) error {
		return d.Migrate(ctx, os.DirFS(filepath.Join(dir, "db", "migrations")), "app_migrations")
	})
	schema, err := d.Schema(t.Context(), "app_migrations")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "db", "schema.sql"), []byte(schema), 0o644); err != nil {
		t.Fatal(err)
	}
	generateSources(t, dir)

	origPath := os.Getenv("PATH")
	poisonDir := t.TempDir()
	markerFile := filepath.Join(t.TempDir(), "poison-called")
	houstonLog := filepath.Join(t.TempDir(), "houston-calls")
	writePoisonHostTools(t, poisonDir, markerFile)
	writeHoustonShim(t, poisonDir, origPath, houstonLog)
	t.Setenv("PATH", poisonDir+string(os.PathListSeparator)+origPath)

	for _, args := range [][]string{{"check"}, {"check", "--strict"}, {"check", "--generated"}} {
		if code, out, stderr := gantry(t, dir, args...); code != 0 || !strings.Contains(out, "0 stale") {
			t.Fatalf("fresh container %s: exit %d\n%s%s", strings.Join(args, " "), code, out, stderr)
		}
	}
	if b, err := os.ReadFile(markerFile); err == nil {
		t.Fatalf("poisoned host tool called: %s", string(b))
	}

	schemaPath := filepath.Join(dir, "db", "schema.sql")
	if err := os.WriteFile(schemaPath, []byte(schema+"\nCREATE TABLE notes (id integer);\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, out, stderr := gantry(t, dir, "check", "--strict"); code != 1 || !strings.Contains(out, "app/models/tables.go") {
		t.Errorf("stale schema in container: exit %d\n%s%s", code, out, stderr)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".gantry", "*.tar")); len(left) > 0 {
		t.Errorf("temp tar files left behind: %q", left)
	}
}

func TestContainerGenerateScriptSkipsOutWhenInputRemoved(t *testing.T) {
	root := t.TempDir()
	gantryDir := filepath.Join(root, ".gantry")
	if err := os.MkdirAll(gantryDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "app", "posts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "app", "posts", "index.templ"), []byte("package posts\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	inPath := filepath.Join(gantryDir, "check-1.in.tar")
	outPath := filepath.Join(gantryDir, "check-1.out.tar")
	inFile, err := os.Create(inPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := packApp(root, inFile, nil); err != nil {
		inFile.Close()
		t.Fatal(err)
	}
	if err := inFile.Close(); err != nil {
		t.Fatal(err)
	}

	toolDir := t.TempDir()
	writeExecutable(t, filepath.Join(toolDir, "templ"), "#!/bin/sh\nset -eu\nrm -f "+shellQuote(inPath)+"\nmkdir -p app/posts\nprintf '// Code generated by templ - DO NOT EDIT.\\npackage posts\\n' > app/posts/index_templ.go\n")

	script := containerGenerateScript([][]string{{"templ", "generate"}})
	cmd := exec.Command("sh", "-c", script, "_", ".gantry/check-1.in.tar", ".gantry/check-1.out.tar")
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "PATH="+toolDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	out, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if err == nil || !errors.As(err, &exitErr) || exitErr.ExitCode() != 130 {
		t.Fatalf("expected exit 130 when input tar removed mid-run, got err=%v\n%s", err, out)
	}
	if _, statErr := os.Stat(outPath); !os.IsNotExist(statErr) {
		t.Fatalf("orphaned output tar left behind at %s (statErr=%v)", outPath, statErr)
	}
}

func TestCheckContainerInterruptReturnsClearError(t *testing.T) {
	made := map[string]string{
		"app/posts/index_templ.go": "// Code generated by templ - DO NOT EDIT.\n\n// templ: version: " + pins.Templ + "\n\npackage posts\n",
	}
	root := containerTestApp(t, made)

	for _, tc := range []struct {
		name   string
		runErr error
	}{
		{name: "zero exit without out tar", runErr: nil},
		{name: "nonzero exit on interrupt", runErr: errExit(130)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wasQuiet, wasLook, wasNotify := runQuietlyIn, lookPath, notifyInterrupt
			t.Cleanup(func() {
				runQuietlyIn, lookPath, notifyInterrupt = wasQuiet, wasLook, wasNotify
			})
			lookPath = func(string) (string, error) { return "/usr/local/bin/houston", nil }

			var sigCh chan<- os.Signal
			notifyInterrupt = func(c chan<- os.Signal) func() {
				sigCh = c
				return func() {}
			}
			runQuietlyIn = func(dir, name string, args ...string) ([]byte, error) {
				sigCh <- os.Interrupt
				return nil, tc.runErr
			}

			code, out, stderr := gantry(t, root, "check", "--generated")
			combined := out + stderr
			if code != 1 || !strings.Contains(combined, "interrupted") || strings.Contains(combined, "no such file or directory") {
				t.Fatalf("interrupt (%s): exit %d\n%s", tc.name, code, combined)
			}
			if left, _ := filepath.Glob(filepath.Join(root, ".gantry", "*.tar")); len(left) > 0 {
				t.Errorf("temp tar files left behind: %q", left)
			}
		})
	}

	t.Run("during packing", func(t *testing.T) {
		wasQuiet, wasLook, wasNotify := runQuietlyIn, lookPath, notifyInterrupt
		t.Cleanup(func() {
			runQuietlyIn, lookPath, notifyInterrupt = wasQuiet, wasLook, wasNotify
		})
		lookPath = func(string) (string, error) { return "/usr/local/bin/houston", nil }
		notifyInterrupt = func(c chan<- os.Signal) func() {
			c <- os.Interrupt
			return func() {}
		}
		runQuietlyIn = func(dir, name string, args ...string) ([]byte, error) {
			t.Fatalf("houston exec should not run after interrupt during packing: %s %q", name, args)
			return nil, nil
		}

		code, out, stderr := gantry(t, root, "check", "--generated")
		combined := out + stderr
		if code != 1 || !strings.Contains(combined, "interrupted") {
			t.Fatalf("interrupt during packing: exit %d\n%s", code, combined)
		}
		if _, err := os.Stat(filepath.Join(root, ".gantry")); !os.IsNotExist(err) {
			t.Errorf(".gantry left behind after interrupt during packing: err=%v", err)
		}
	})
}

type interruptOnWrite struct {
	w      io.Writer
	sigCh  chan<- os.Signal
	sent   bool
	writes int
}

func (i *interruptOnWrite) Write(p []byte) (int, error) {
	i.writes++
	if !i.sent {
		i.sent = true
		i.sigCh <- os.Interrupt
	}
	return i.w.Write(p)
}

func TestPackAppStopsOnInterrupt(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"a.txt", "b.txt", "c.txt", "d.txt"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("content-"+name+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	sigCh := make(chan os.Signal, 1)
	var buf bytes.Buffer
	w := &interruptOnWrite{w: &buf, sigCh: sigCh}
	_, err := packApp(root, w, sigCh)
	if !errors.Is(err, errInterrupted) {
		t.Fatalf("packApp err = %v, want %v", err, errInterrupted)
	}
	tr := tar.NewReader(&buf)
	var entries []string
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("read partial tar: %v", err)
		}
		entries = append(entries, hdr.Name)
	}
	if len(entries) >= 4 {
		t.Fatalf("packApp packed all %d files instead of stopping on interrupt: %q", len(entries), entries)
	}
}

func TestContainerGenerateScriptArchivesOnlyGoFiles(t *testing.T) {
	t.Run("only .go files", func(t *testing.T) {
		root := t.TempDir()
		gantryDir := filepath.Join(root, ".gantry")
		if err := os.MkdirAll(gantryDir, 0o755); err != nil {
			t.Fatal(err)
		}
		for rel, body := range map[string]string{
			"compose.yml":           "name: shop\n",
			"README.md":             "# shop\n",
			"notes.go.bak":          "backup\n",
			"sqlc.yaml":             "version: \"2\"\n",
			"app/models/posts.sql":  "SELECT 1;\n",
			"app/posts/index.templ": "package posts\n",
			"app/my dir/helper.go":  "package mydir\n",
		} {
			p := filepath.Join(root, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		inPath := filepath.Join(gantryDir, "check-1.in.tar")
		outPath := filepath.Join(gantryDir, "check-1.out.tar")
		inFile, err := os.Create(inPath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := packApp(root, inFile, nil); err != nil {
			inFile.Close()
			t.Fatal(err)
		}
		if err := inFile.Close(); err != nil {
			t.Fatal(err)
		}

		toolDir := t.TempDir()
		writeExecutable(t, filepath.Join(toolDir, "templ"), "#!/bin/sh\nset -eu\nmkdir -p app/posts\nprintf '// Code generated by templ - DO NOT EDIT.\\npackage posts\\n' > app/posts/index_templ.go\nprintf 'debug output\\n' > app/posts/debug.txt\n")

		script := containerGenerateScript([][]string{{"templ", "generate"}})
		cmd := exec.Command("sh", "-c", script, "_", ".gantry/check-1.in.tar", ".gantry/check-1.out.tar")
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "PATH="+toolDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("containerGenerateScript failed: %v\n%s", err, out)
		}

		f, err := os.Open(outPath)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		tr := tar.NewReader(f)
		var entries []string
		for {
			hdr, err := tr.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("read out.tar: %v", err)
			}
			rel := strings.TrimPrefix(filepath.ToSlash(hdr.Name), "./")
			if !strings.HasSuffix(rel, ".go") {
				t.Errorf("non-.go entry archived in out.tar: %q", hdr.Name)
			}
			entries = append(entries, rel)
		}
		for _, want := range []string{"app/posts/index_templ.go", "app/my dir/helper.go"} {
			if !slices.Contains(entries, want) {
				t.Errorf("out.tar missing %q; got %q", want, entries)
			}
		}
		for _, unwanted := range []string{"compose.yml", "README.md", "notes.go.bak", "sqlc.yaml", "app/models/posts.sql", "app/posts/index.templ", "app/posts/debug.txt"} {
			if slices.Contains(entries, unwanted) {
				t.Errorf("out.tar should not contain %q; got %q", unwanted, entries)
			}
		}
		produced, err := readGeneratedTar(outPath)
		if err != nil {
			t.Fatalf("readGeneratedTar: %v", err)
		}
		if _, ok := produced["app/posts/index_templ.go"]; !ok || len(produced) != 1 {
			t.Fatalf("readGeneratedTar produced keys = %v, want only app/posts/index_templ.go", produced)
		}
	})

	t.Run("zero .go files produces valid empty archive", func(t *testing.T) {
		root := t.TempDir()
		gantryDir := filepath.Join(root, ".gantry")
		if err := os.MkdirAll(gantryDir, 0o755); err != nil {
			t.Fatal(err)
		}
		for rel, body := range map[string]string{
			"compose.yml":           "name: shop\n",
			"README.md":             "# shop\n",
			"app/posts/index.templ": "package posts\n",
		} {
			p := filepath.Join(root, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		inPath := filepath.Join(gantryDir, "check-2.in.tar")
		outPath := filepath.Join(gantryDir, "check-2.out.tar")
		inFile, err := os.Create(inPath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := packApp(root, inFile, nil); err != nil {
			inFile.Close()
			t.Fatal(err)
		}
		if err := inFile.Close(); err != nil {
			t.Fatal(err)
		}

		toolDir := t.TempDir()
		writeExecutable(t, filepath.Join(toolDir, "templ"), "#!/bin/sh\nexit 0\n")

		script := containerGenerateScript([][]string{{"templ", "generate"}})
		cmd := exec.Command("sh", "-c", script, "_", ".gantry/check-2.in.tar", ".gantry/check-2.out.tar")
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "PATH="+toolDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("containerGenerateScript with zero .go files failed: %v\n%s", err, out)
		}

		f, err := os.Open(outPath)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		tr := tar.NewReader(f)
		if hdr, err := tr.Next(); !errors.Is(err, io.EOF) {
			t.Fatalf("expected empty tar archive (io.EOF), got hdr=%v err=%v", hdr, err)
		}
		produced, err := readGeneratedTar(outPath)
		if err != nil {
			t.Fatalf("readGeneratedTar on empty archive: %v", err)
		}
		if len(produced) != 0 {
			t.Fatalf("readGeneratedTar on empty archive returned %d entries, want 0", len(produced))
		}
	})
}

func TestCheckContainerTarExcludesSecretsAndIsPrivate(t *testing.T) {
	made := map[string]string{
		"app/posts/index_templ.go": "// Code generated by templ - DO NOT EDIT.\n\n// templ: version: " + pins.Templ + "\n\npackage posts\n",
	}
	root := containerTestApp(t, made)
	for name, body := range map[string]string{
		".env":                  "SECRET_KEY=supersecret\n",
		".env.local":            "DATABASE_URL=secret\n",
		".houston/state.json":   `{"token":"secret"}`,
		"sub/.env.production":   "API_KEY=secret\n",
		"app/posts/index.templ": "package posts\n",
	} {
		p := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	wasQuiet, wasLook := runQuietlyIn, lookPath
	t.Cleanup(func() {
		runQuietlyIn, lookPath = wasQuiet, wasLook
	})
	lookPath = func(string) (string, error) { return "/usr/local/bin/houston", nil }

	var seenMode os.FileMode
	var tarEntries []string
	runQuietlyIn = func(dir, name string, args ...string) ([]byte, error) {
		if name != "houston" || len(args) < 6 {
			t.Fatalf("unexpected call: %s %q", name, args)
		}
		inRel := args[len(args)-2]
		outRel := args[len(args)-1]
		inPath := filepath.Join(dir, filepath.FromSlash(inRel))
		info, err := os.Stat(inPath)
		if err != nil {
			t.Fatalf("stat %s: %v", inPath, err)
		}
		seenMode = info.Mode().Perm()

		f, err := os.Open(inPath)
		if err != nil {
			t.Fatalf("open %s: %v", inPath, err)
		}
		defer f.Close()
		tr := tar.NewReader(f)
		for {
			hdr, err := tr.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("read tar: %v", err)
			}
			tarEntries = append(tarEntries, hdr.Name)
		}

		outFile, err := os.Create(filepath.Join(dir, filepath.FromSlash(outRel)))
		if err != nil {
			t.Fatal(err)
		}
		tw := tar.NewWriter(outFile)
		for rel, body := range made {
			if err := tw.WriteHeader(&tar.Header{Name: rel, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(body))}); err != nil {
				t.Fatal(err)
			}
			if _, err := tw.Write([]byte(body)); err != nil {
				t.Fatal(err)
			}
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := outFile.Close(); err != nil {
			t.Fatal(err)
		}
		return nil, nil
	}

	code, out, stderr := gantry(t, root, "check", "--generated")
	if code != 0 {
		t.Fatalf("check --generated: exit %d\n%s%s", code, out, stderr)
	}
	if seenMode&0o077 != 0 {
		t.Errorf(".in.tar mode = %04o, want no group/world permissions (0600)", seenMode)
	}
	for _, forbidden := range []string{".env", ".env.local", ".houston/", ".houston/state.json", "sub/.env.production"} {
		if slices.Contains(tarEntries, forbidden) {
			t.Errorf("%q leaked into .in.tar: %q", forbidden, tarEntries)
		}
	}
	if !slices.Contains(tarEntries, "app/posts/index.templ") {
		t.Errorf("app/posts/index.templ missing from .in.tar: %q", tarEntries)
	}

	scratch := t.TempDir()
	if _, err := copyApp(root, scratch); err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{".env", ".env.local", ".houston", "sub/.env.production"} {
		if _, err := os.Stat(filepath.Join(scratch, filepath.FromSlash(forbidden))); !os.IsNotExist(err) {
			t.Errorf("%q leaked into local scratch copy", forbidden)
		}
	}
}

func TestDevRunsStrictWithoutHoustonExec(t *testing.T) {
	made := map[string]string{
		"app/posts/index_templ.go": "// Code generated by templ - DO NOT EDIT.\n\n// templ: version: " + pins.Templ + "\n\npackage posts\n",
	}
	root := containerTestApp(t, made)
	if err := os.WriteFile(filepath.Join(root, "app", "posts", "index_templ.go"), []byte(made["app/posts/index_templ.go"]+"// stale\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "app", "editor.js"), []byte(`document.querySelector('form')`), 0o644); err != nil {
		t.Fatal(err)
	}

	calls := steps(t, "")
	code, _, stderr := gantry(t, root, "dev")
	if code != 0 {
		t.Fatalf("gantry dev: exit %d\n%s", code, stderr)
	}
	if !strings.Contains(stderr, "form-scope") {
		t.Errorf("gantry dev did not report Strict finding in stderr:\n%s", stderr)
	}
	if len(*calls) != 1 || len((*calls)[0]) < 3 || (*calls)[0][1] != "houston" || (*calls)[0][2] != "dev" {
		t.Fatalf("gantry dev calls = %q, want only houston dev (no houston exec)", *calls)
	}
	if strings.Contains(stderr, "stale generated") || strings.Contains(stderr, "generated files were not checked") {
		t.Errorf("gantry dev should not run or mention generated-file checks:\n%s", stderr)
	}
}
