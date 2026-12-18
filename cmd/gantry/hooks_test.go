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
	ignore, _ := os.ReadFile(filepath.Join(root, "shop", ".dockerignore"))
	if !strings.Contains("\n"+string(ignore), "\n.githooks\n") {
		t.Errorf(".dockerignore doesn't leave out .githooks, so editing the hook rebuilds the image's COPY . . layer:\n%s", ignore)
	}
}

func TestHooksInstall(t *testing.T) {
	for _, tc := range []struct {
		name string
		arg  func(t *testing.T, root string) string
	}{
		{"from a path", func(t *testing.T, root string) string { return root }},
		{"from the app's folder, as bin/gantry runs it", func(t *testing.T, root string) string {
			t.Chdir(root)
			return "."
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := hooksApp(t)
			arg := tc.arg(t, root)
			code, out, stderr := gantry(t, arg, "hooks", "install")
			if code != 0 {
				t.Fatalf("exit %d: %s", code, stderr)
			}
			path := filepath.Join(root, ".githooks", "pre-push")
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if got, _ := os.ReadFile(path); string(got) != string(scaffoldedHook(t)) || info.Mode().Perm() != 0o755 {
				t.Errorf("wrote %v\n%s\nwant gantry new's hook, executable: git skips a hook it can't run", info.Mode().Perm(), got)
			}
			if got := hooksPathOf(t, root); got != ".githooks" {
				t.Errorf("core.hooksPath is %q, want .githooks", got)
			}
			for _, want := range []string{"wrote .githooks/pre-push", "run git config core.hooksPath .githooks", "A git push now runs", "git push --no-verify", "each clone runs bin/gantry hooks install once"} {
				if !strings.Contains(out, want) {
					t.Errorf("no %q in\n%s", want, out)
				}
			}

			code, out, stderr = gantry(t, arg, "hooks", "install")
			if code != 0 || !strings.Contains(out, "kept .githooks/pre-push, which is there already\n") || strings.Contains(out, "run git config") {
				t.Errorf("again: exit %d\n%s%s", code, out, stderr)
			}
		})
	}
}

func TestWriteMakesScriptsExecutable(t *testing.T) {
	for path, want := range map[string]os.FileMode{
		"bin/gantry":              0o755,
		"./bin/gantry":            0o755,
		"shop/bin/gantry":         0o755,
		".githooks/pre-push":      0o755,
		"shop/.githooks/pre-push": 0o755,
		"bin/gantry-notes":        0o644,
		"hooks/pre-push":          0o644,
		"shop/README.md":          0o644,
	} {
		t.Run(path, func(t *testing.T) {
			t.Chdir(t.TempDir())
			for _, p := range []string{path, filepath.Join(t.TempDir(), path)} {
				if err := write(p, []byte("#!/bin/sh\n")); err != nil {
					t.Fatal(err)
				}
				info, err := os.Stat(p)
				if err != nil {
					t.Fatal(err)
				}
				if info.Mode().Perm() != want {
					t.Errorf("write(%q) made it %v, want %v", p, info.Mode().Perm(), want)
				}
			}
		})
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
	code, out, _ = gantry(t, root, "hooks", "install")
	if code != 0 || !strings.Contains(out, "isn't executable, so git won't run it") || !strings.Contains(out, "A git push checks nothing until .githooks/pre-push is executable: chmod +x it") {
		t.Errorf("a hook git won't run: exit %d\n%s", code, out)
	}
	if strings.Contains(out, "A git push now runs") {
		t.Errorf("says a push runs the checks, though git skips a hook it can't run:\n%s", out)
	}
	if info, _ := os.Stat(filepath.Join(root, ".githooks", "pre-push")); info.Mode().Perm() != 0o644 {
		t.Errorf("changed the app's own hook to %v", info.Mode().Perm())
	}
}

func TestHooksInstallSymlinkedApp(t *testing.T) {
	for _, tc := range []struct {
		name      string
		hooksPath func(real, link string) string
	}{
		{"core.hooksPath through the real path", func(real, _ string) string { return filepath.Join(real, ".githooks") }},
		{"core.hooksPath through the link", func(_, link string) string { return filepath.Join(link, ".githooks") }},
	} {
		for _, from := range []string{"real", "link"} {
			t.Run(tc.name+", run from the "+from+" path", func(t *testing.T) {
				real := hooksApp(t)
				link := filepath.Join(t.TempDir(), "shop")
				if err := os.Symlink(real, link); err != nil {
					t.Skip(err)
				}
				runGit(t, real, "config", "core.hooksPath", tc.hooksPath(real, link))
				dir := map[string]string{"real": real, "link": link}[from]
				if code, out, stderr := gantry(t, dir, "hooks", "install"); code != 0 || !strings.Contains(out, "wrote .githooks/pre-push") {
					t.Fatalf("core.hooksPath is the app's .githooks, before it's there: exit %d\n%s%s", code, out, stderr)
				}
				if info, err := os.Stat(filepath.Join(real, ".githooks", "pre-push")); err != nil || info.Mode().Perm() != 0o755 {
					t.Errorf("no executable .githooks/pre-push in the app: %v", err)
				}
			})
		}
	}
}

func TestPrePushHookOnAPush(t *testing.T) {
	root := hooksApp(t)
	for k, v := range map[string]string{"GIT_AUTHOR_NAME": "t", "GIT_AUTHOR_EMAIL": "t@example.com", "GIT_COMMITTER_NAME": "t", "GIT_COMMITTER_EMAIL": "t@example.com"} {
		t.Setenv(k, v)
	}
	calls := filepath.Join(t.TempDir(), "calls")
	put(t, root, map[string]string{"bin/gantry": "#!/bin/sh\necho \"$*\" >>" + calls + "\n[ \"$1\" != \"${FAIL:-}\" ]\n"})
	os.Chmod(filepath.Join(root, "bin", "gantry"), 0o755)
	if code, _, stderr := gantry(t, root, "hooks", "install"); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	remote := t.TempDir()
	runGit(t, remote, "init", "-q", "--bare")
	runGit(t, root, "remote", "add", "origin", remote)
	runGit(t, root, "add", ".")
	runGit(t, root, "commit", "-q", "-m", "shop")

	push := func(fail string, args ...string) (string, error) {
		t.Helper()
		os.Remove(calls)
		cmd := exec.Command("git", append([]string{"-C", root, "push", "-q", "origin"}, args...)...)
		cmd.Env = append(os.Environ(), "FAIL="+fail)
		out, err := cmd.CombinedOutput()
		ran, _ := os.ReadFile(calls)
		if err != nil {
			t.Logf("git push %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return string(ran), err
	}
	remoteHas := func(ref string) bool {
		return exec.Command("git", "-C", remote, "rev-parse", "--verify", "-q", ref).Run() == nil
	}

	if ran, err := push("check", "HEAD:refs/heads/main"); err == nil || ran != "check --strict\n" || remoteHas("refs/heads/main") {
		t.Errorf("a failing check: push err %v, ran %q, want it stopped after check --strict", err, ran)
	}
	if ran, err := push("test", "HEAD:refs/heads/main"); err == nil || ran != "check --strict\ntest\n" || remoteHas("refs/heads/main") {
		t.Errorf("a failing test: push err %v, ran %q, want check --strict then test, and no push", err, ran)
	}
	if ran, err := push("", "HEAD:refs/heads/main", "HEAD:refs/heads/topic"); err != nil || ran != "check --strict\ntest\n" || !remoteHas("refs/heads/topic") {
		t.Errorf("a passing push: err %v, ran %q, want check --strict then test, once", err, ran)
	}
	if ran, err := push("check", "--delete", "topic"); err != nil || ran != "" || remoteHas("refs/heads/topic") {
		t.Errorf("deleting a branch pushes no code: err %v, ran %q, want no checks and the branch gone", err, ran)
	}
	runGit(t, root, "commit", "-q", "--allow-empty", "-m", "more")
	runGit(t, root, "push", "-q", "--no-verify", "origin", "HEAD:refs/heads/old")
	if ran, err := push("check", ":refs/heads/old", "HEAD:refs/heads/main"); err == nil || ran != "check --strict\n" || !remoteHas("refs/heads/old") {
		t.Errorf("a delete alongside an update: err %v, ran %q, want the checks to run and stop the push", err, ran)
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
