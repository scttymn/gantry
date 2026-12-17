package main

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func hooksApp(t *testing.T) string {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	root := t.TempDir()
	put(t, root, map[string]string{"bin/gantry": "#!/bin/sh\n"})
	runGit(t, root, "init", "-q")
	return root
}

func hooksPathOf(t *testing.T, root string) string {
	t.Helper()
	out, _ := exec.Command("git", "-C", root, "config", "--get", "core.hooksPath").Output()
	return strings.TrimSpace(string(out))
}

func scaffoldedHook(t *testing.T) []byte {
	t.Helper()
	body, err := fs.ReadFile(templates, "templates/new/githooks/pre-push")
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func TestPrePushHook(t *testing.T) {
	hook := string(scaffoldedHook(t))
	lines := strings.Split(hook, "\n")
	if lines[0] != "#!/bin/sh" {
		t.Errorf("first line %q, want #!/bin/sh", lines[0])
	}
	for i, line := range lines[1:] {
		if strings.Contains(line, "#") {
			t.Errorf("line %d has a comment, which an app's check --strict forbids: %q", i+2, line)
		}
	}
	for _, want := range []string{"set -eu\n", "bin/gantry check --strict </dev/null\n", "bin/gantry test </dev/null\n"} {
		if !strings.Contains(hook, want) {
			t.Errorf("no %q in\n%s", want, hook)
		}
	}
	if strings.Index(hook, "bin/gantry check --strict") > strings.Index(hook, "bin/gantry test") {
		t.Errorf("the hook runs the tests before the strict check, which fails in seconds rather than minutes:\n%s", hook)
	}
}

func TestNewWritesPrePushHook(t *testing.T) {
	root := t.TempDir()
	if code, _, stderr := gantry(t, root, "new", "shop", "--skip-houston"); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	path := filepath.Join(root, "shop", ".githooks", "pre-push")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o755 {
		t.Errorf("%s is %v, want executable (0755): git skips a hook it can't run", path, info.Mode().Perm())
	}
	if got, _ := os.ReadFile(path); string(got) != string(scaffoldedHook(t)) {
		t.Errorf("gantry new wrote\n%s\nwant the template", got)
	}
}

func TestHooksInstall(t *testing.T) {
	root := hooksApp(t)
	code, out, stderr := gantry(t, root, "hooks", "install")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	path := filepath.Join(root, ".githooks", "pre-push")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(path); string(got) != string(scaffoldedHook(t)) || info.Mode().Perm() != 0o755 {
		t.Errorf("wrote %v\n%s\nwant gantry new's hook, executable", info.Mode().Perm(), got)
	}
	if got := hooksPathOf(t, root); got != ".githooks" {
		t.Errorf("core.hooksPath is %q, want .githooks", got)
	}
	for _, want := range []string{"wrote .githooks/pre-push", "run git config core.hooksPath .githooks", "git push --no-verify", "each clone runs bin/gantry hooks install once"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in\n%s", want, out)
		}
	}

	if code, out, stderr := gantry(t, root, "hooks", "install"); code != 0 || !strings.Contains(out, "kept .githooks/pre-push") || strings.Contains(out, "run git config") {
		t.Errorf("again: exit %d\n%s%s", code, out, stderr)
	}
}

func TestHooksInstallKeepsTheAppsHook(t *testing.T) {
	root := hooksApp(t)
	mine := "#!/bin/sh\nexec make check\n"
	put(t, root, map[string]string{".githooks/pre-push": mine})
	os.Chmod(filepath.Join(root, ".githooks", "pre-push"), 0o755)
	code, out, stderr := gantry(t, root, "hooks", "install")
	if code != 0 || !strings.Contains(out, "kept .githooks/pre-push") || strings.Contains(out, "isn't executable") {
		t.Errorf("exit %d\n%s%s", code, out, stderr)
	}
	if got, _ := os.ReadFile(filepath.Join(root, ".githooks", "pre-push")); string(got) != mine {
		t.Errorf("replaced the app's own hook with\n%s", got)
	}
	if got := hooksPathOf(t, root); got != ".githooks" {
		t.Errorf("core.hooksPath is %q, want .githooks, so git runs the app's hook", got)
	}

	root = hooksApp(t)
	put(t, root, map[string]string{".githooks/pre-push": mine})
	os.Chmod(filepath.Join(root, ".githooks", "pre-push"), 0o644)
	if code, out, _ := gantry(t, root, "hooks", "install"); code != 0 || !strings.Contains(out, "isn't executable, so git won't run it") {
		t.Errorf("a hook git won't run: exit %d\n%s", code, out)
	}
}

func TestHooksInstallRefuses(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, root string) string
		want  string
	}{
		{"another hooks path", func(t *testing.T, root string) string {
			runGit(t, root, "config", "core.hooksPath", ".husky")
			return root
		}, "git runs the hooks in .husky (core.hooksPath), not .githooks"},
		{"a hook in .git/hooks", func(t *testing.T, root string) string {
			put(t, root, map[string]string{".git/hooks/pre-commit": "#!/bin/sh\n"})
			os.Chmod(filepath.Join(root, ".git", "hooks", "pre-commit"), 0o755)
			return root
		}, "git runs .git/hooks/pre-commit now, and core.hooksPath .githooks would stop them"},
		{"an app below the repository's top", func(t *testing.T, root string) string {
			app := filepath.Join(root, "apps", "shop")
			put(t, app, map[string]string{"bin/gantry": "#!/bin/sh\n"})
			return app
		}, "the app isn't at the top of its git repository"},
		{"no git repository", func(t *testing.T, root string) string {
			os.RemoveAll(filepath.Join(root, ".git"))
			t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(root))
			return root
		}, "git init first"},
		{"not an app", func(t *testing.T, root string) string {
			os.Remove(filepath.Join(root, "bin", "gantry"))
			return root
		}, "no bin/gantry here"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := hooksApp(t)
			dir := tc.setup(t, root)
			before := hooksPathOf(t, root)
			code, _, stderr := gantry(t, dir, "hooks", "install")
			if code != 1 || !strings.Contains(stderr, tc.want) {
				t.Errorf("exit %d, want 1 and %q in\n%s", code, tc.want, stderr)
			}
			if _, err := os.Stat(filepath.Join(dir, ".githooks")); err == nil {
				t.Error("wrote .githooks anyway")
			}
			if got := hooksPathOf(t, root); got != before {
				t.Errorf("core.hooksPath went from %q to %q", before, got)
			}
		})
	}
}

func TestHooksInstallSampleHooks(t *testing.T) {
	root := hooksApp(t)
	put(t, root, map[string]string{".git/hooks/pre-push.sample": "#!/bin/sh\n", ".git/hooks/notes.txt": "not a hook\n"})
	os.Chmod(filepath.Join(root, ".git", "hooks", "pre-push.sample"), 0o755)
	if code, out, stderr := gantry(t, root, "hooks", "install"); code != 0 {
		t.Errorf("git's samples and files it can't run aren't hooks, yet: exit %d\n%s%s", code, out, stderr)
	}
}
