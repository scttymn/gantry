package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const (
	hooksDir    = ".githooks"
	prePushHook = hooksDir + "/pre-push"
)

func hooksCommand(root string, args []string, out, _ io.Writer) error {
	if len(args) > 0 && helpFlag(args[0]) {
		return flag.ErrHelp
	}
	if len(args) != 1 || args[0] != "install" {
		return usageError{}
	}
	return installHooks(root, out)
}

func installHooks(root string, out io.Writer) error {
	if _, err := os.Stat(filepath.Join(root, "bin", "gantry")); err != nil {
		return errors.New("no bin/gantry here: run gantry at the app's root")
	}
	top, err := git(root, "rev-parse", "--show-toplevel")
	if err != nil {
		return errors.New("the app isn't in a git repository: git init first")
	}
	if !sameDir(top, root) {
		return fmt.Errorf("the app isn't at the top of its git repository (%s): add bin/gantry check --strict and bin/gantry test, run in the app's folder, to that repository's pre-push hook instead", top)
	}
	hooksPath, _ := git(root, "config", "--get", "core.hooksPath")
	if hooksPath != "" && !sameDir(underRoot(top, hooksPath), filepath.Join(top, hooksDir)) {
		return fmt.Errorf("git runs the hooks in %s (core.hooksPath), not %s: add bin/gantry check --strict and bin/gantry test to the pre-push hook there instead", hooksPath, hooksDir)
	}
	if hooksPath == "" {
		active, err := activeHooks(root)
		if err != nil {
			return err
		}
		if len(active) > 0 {
			return fmt.Errorf("git runs %s now, and core.hooksPath %s would stop them: move them to %s/, then run this again", strings.Join(active, ", "), hooksDir, hooksDir)
		}
	}

	path := filepath.Join(top, filepath.FromSlash(prePushHook))
	runnable := true
	switch info, err := os.Stat(path); {
	case err == nil && info.Mode()&0o111 == 0:
		runnable = false
		fmt.Fprintf(out, "  kept %s, which is there already, but it isn't executable, so git won't run it\n", prePushHook)
	case err == nil:
		fmt.Fprintf(out, "  kept %s, which is there already\n", prePushHook)
	case errors.Is(err, fs.ErrNotExist):
		body, err := fs.ReadFile(templates, "templates/new/githooks/pre-push")
		if err != nil {
			return err
		}
		if err := write(path, body); err != nil {
			return err
		}
		fmt.Fprintf(out, "  wrote %s\n", prePushHook)
	default:
		return err
	}
	if hooksPath == "" {
		fmt.Fprintf(out, "  run git config core.hooksPath %s\n", hooksDir)
		if _, err := git(root, "config", "core.hooksPath", hooksDir); err != nil {
			return fmt.Errorf("git config core.hooksPath %s failed (%v)", hooksDir, err)
		}
	}
	if !runnable {
		fmt.Fprintf(out, "\nA git push checks nothing until %s is executable: chmod +x it and commit that. core.hooksPath is this clone's, so each clone runs bin/gantry hooks install once.\n", prePushHook)
		return nil
	}
	fmt.Fprintf(out, "\nA git push now runs bin/gantry check --strict and bin/gantry test first, and stops when either fails; git push --no-verify skips them. Commit %s; core.hooksPath is this clone's, so each clone runs bin/gantry hooks install once.\n", prePushHook)
	return nil
}

func git(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

func sameDir(a, b string) bool {
	return realPath(a) == realPath(b)
}

func realPath(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved
	}
	parent := filepath.Dir(abs)
	if parent == abs {
		return abs
	}
	return filepath.Join(realPath(parent), filepath.Base(abs))
}

func underRoot(root, path string) string {
	if filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(root, path)
}

func activeHooks(root string) ([]string, error) {
	dir, err := git(root, "rev-parse", "--git-path", "hooks")
	if err != nil {
		return nil, fmt.Errorf("git rev-parse --git-path hooks failed (%v)", err)
	}
	dir = underRoot(root, dir)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var active []string
	for _, e := range entries {
		info, err := os.Stat(filepath.Join(dir, e.Name()))
		if err != nil || !info.Mode().IsRegular() || info.Mode()&0o111 == 0 || strings.HasSuffix(e.Name(), ".sample") {
			continue
		}
		rel, _ := filepath.Rel(root, filepath.Join(dir, e.Name()))
		active = append(active, filepath.ToSlash(rel))
	}
	return active, nil
}
