package main

import (
	"archive/tar"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

func generatedTools(root string) [][]string {
	tools := [][]string{{"templ", "generate"}}
	if hasQueries(root) {
		tools = append(tools, []string{"sqlc", "generate"})
	}
	return tools
}

func generatedReady(root string, local bool) error {
	if local {
		return generatedLocalReady(root)
	}
	return generatedContainerReady(root)
}

func generatedContainerReady(root string) error {
	info, err := os.Stat(filepath.Join(root, "compose.yml"))
	if err != nil || info.IsDir() {
		return errors.New("no compose.yml here, for the app's container (use --local to run templ and sqlc on this machine)")
	}
	if _, err := lookPath("houston"); err != nil {
		return errors.New("houston isn't installed (or isn't on PATH): gantry check runs templ and sqlc in the app's container via Houston (use --local to run them on this machine)")
	}
	return nil
}

func generatedLocalReady(root string) error {
	for _, tool := range generatedTools(root) {
		if _, err := lookPath(tool[0]); err != nil {
			return fmt.Errorf("%s isn't installed (or isn't on PATH): gantry check --local runs the app's generators on this machine, the versions its Dockerfile's toolchain installs", tool[0])
		}
	}
	return nil
}

func generatedCheck(root string, local bool, out io.Writer) error {
	if err := generatedReady(root, local); err != nil {
		return err
	}
	tools := generatedTools(root)
	var existing, produced map[string][]byte
	var err error
	if local {
		existing, produced, err = generatedLocalRun(root, tools, out)
	} else {
		existing, produced, err = generatedContainerRun(root, tools, out)
	}
	if err != nil {
		return err
	}
	return compareGenerated(existing, produced, local, out)
}

func generatedLocalRun(root string, tools [][]string, out io.Writer) (existing, produced map[string][]byte, err error) {
	scratch, err := os.MkdirTemp("", "gantry-generated-")
	if err != nil {
		return nil, nil, err
	}
	defer os.RemoveAll(scratch)
	existing, err = copyApp(root, scratch)
	if err != nil {
		return nil, nil, err
	}
	for _, tool := range tools {
		if output, err := runQuietlyIn(scratch, tool[0], tool[1:]...); err != nil {
			_, _ = out.Write(output)
			return nil, nil, fmt.Errorf("%s failed in a copy of the app (%v)", strings.Join(tool, " "), err)
		}
	}
	produced = map[string][]byte{}
	err = filepath.WalkDir(scratch, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		r, _ := filepath.Rel(scratch, p)
		rel := filepath.ToSlash(r)
		made, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if _, ok := parseGenerated(rel, made); ok {
			produced[rel] = made
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return existing, produced, nil
}

var errInterrupted = errors.New("interrupted")

var notifyInterrupt = func(c chan<- os.Signal) func() {
	signal.Notify(c, os.Interrupt)
	return func() { signal.Stop(c) }
}

func isInterrupted(ch <-chan os.Signal) bool {
	if ch == nil {
		return false
	}
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func generatedContainerRun(root string, tools [][]string, out io.Writer) (existing, produced map[string][]byte, err error) {
	interrupted := make(chan os.Signal, 1)
	stopInterrupt := notifyInterrupt(interrupted)
	defer stopInterrupt()

	gantryDir := filepath.Join(root, ".gantry")
	_, statErr := os.Stat(gantryDir)
	createdDir := errors.Is(statErr, fs.ErrNotExist)
	if err := os.MkdirAll(gantryDir, 0o755); err != nil {
		return nil, nil, err
	}
	if createdDir {
		defer os.Remove(gantryDir)
	}
	inFile, err := os.CreateTemp(gantryDir, "check-*.in.tar")
	if err != nil {
		return nil, nil, err
	}
	inPath := inFile.Name()
	outPath := strings.TrimSuffix(inPath, ".in.tar") + ".out.tar"
	defer os.Remove(outPath)
	defer os.Remove(inPath)

	existing, err = packApp(root, inFile, interrupted)
	closeErr := inFile.Close()
	if errors.Is(err, errInterrupted) || isInterrupted(interrupted) {
		return nil, nil, errInterrupted
	}
	if err != nil {
		return nil, nil, err
	}
	if closeErr != nil {
		return nil, nil, closeErr
	}

	inRel := ".gantry/" + filepath.Base(inPath)
	outRel := ".gantry/" + filepath.Base(outPath)
	script := containerGenerateScript(tools)

	output, err := runQuietlyIn(root, "houston", "exec", "sh", "-c", script, "_", inRel, outRel)
	if isInterrupted(interrupted) {
		return nil, nil, errInterrupted
	}
	if err != nil {
		_, _ = out.Write(output)
		return nil, nil, fmt.Errorf("running %s in the app's container via houston exec failed (%v)", joinToolNames(tools), err)
	}
	produced, err = readGeneratedTar(outPath)
	if isInterrupted(interrupted) {
		return nil, nil, errInterrupted
	}
	if err != nil {
		return nil, nil, fmt.Errorf("reading generated files from the app's container: %w", err)
	}
	return existing, produced, nil
}

func containerGenerateScript(tools [][]string) string {
	var b strings.Builder
	b.WriteString("set -eu\n")
	b.WriteString("umask 022\n")
	b.WriteString("in=$1\n")
	b.WriteString("out=$2\n")
	b.WriteString("tmp=$(mktemp -d)\n")
	b.WriteString("cleanup() { rm -rf \"$tmp\"; }\n")
	b.WriteString("trap cleanup EXIT\n")
	b.WriteString("trap 'rm -f \"$out\"; cleanup; exit 130' INT\n")
	b.WriteString("trap 'rm -f \"$out\"; cleanup; exit 143' TERM\n")
	b.WriteString("mkdir \"$tmp/work\"\n")
	b.WriteString("tar -xf \"$in\" -C \"$tmp/work\"\n")
	for _, tool := range tools {
		var quoted []string
		for _, arg := range tool {
			quoted = append(quoted, shellQuote(arg))
		}
		fmt.Fprintf(&b, "(cd \"$tmp/work\" && %s)\n", strings.Join(quoted, " "))
	}
	b.WriteString("(cd \"$tmp/work\" && find . -type f -name '*.go' -print0) > \"$tmp/go.list\"\n")
	b.WriteString("if [ -s \"$tmp/go.list\" ]; then\n")
	b.WriteString("  tar -cf \"$tmp/out.tar\" -C \"$tmp/work\" --null -T \"$tmp/go.list\"\n")
	b.WriteString("else\n")
	b.WriteString("  tar -cf \"$tmp/out.tar\" -T /dev/null\n")
	b.WriteString("fi\n")
	b.WriteString("if [ ! -f \"$in\" ]; then rm -f \"$out\"; exit 130; fi\n")
	b.WriteString("cp \"$tmp/out.tar\" \"$out\"\n")
	b.WriteString("if [ ! -f \"$in\" ]; then rm -f \"$out\"; exit 130; fi\n")
	return b.String()
}

func joinToolNames(tools [][]string) string {
	names := make([]string, 0, len(tools))
	for _, tool := range tools {
		names = append(names, strings.Join(tool, " "))
	}
	return strings.Join(names, " and ")
}

func compareGenerated(existing, produced map[string][]byte, local bool, out io.Writer) error {
	var stale []string
	for rel, made := range produced {
		g, ok := parseGenerated(rel, made)
		if !ok {
			continue
		}
		have, there := existing[rel]
		delete(existing, rel)
		if there && bytes.Equal(have, made) {
			continue
		}
		was, _ := parseGenerated(rel, have)
		switch {
		case !there:
			stale = append(stale, fmt.Sprintf("%s is missing: %s makes it from %s; run bin/gantry exec %s and commit it", rel, g.tool, g.source, g.tool))
		case was.version != "" && was.version != g.version:
			if local {
				stale = append(stale, fmt.Sprintf("%s was made by %s %s, and the %s here is %s: check with the app's, the version its Dockerfile installs", rel, g.name, was.version, g.name, g.version))
			} else {
				stale = append(stale, fmt.Sprintf("%s was made by %s %s, and the app's container has %s: rebuild the dev image (restart bin/gantry dev) if the Dockerfile changed, then run bin/gantry exec %s and commit it", rel, g.name, was.version, g.version, g.tool))
			}
		default:
			stale = append(stale, fmt.Sprintf("%s differs from %s of %s; edit %s, not the generated file, and run bin/gantry exec %s (it replaces generated files)", rel, g.tool, g.source, g.edit, g.tool))
		}
	}
	for rel, have := range existing {
		g, _ := parseGenerated(rel, have)
		stale = append(stale, fmt.Sprintf("%s isn't made by %s any more: delete it, or restore %s", rel, g.tool, g.source))
	}
	sort.Strings(stale)
	for _, s := range stale {
		fmt.Fprintln(out, s)
	}
	fmt.Fprintf(out, "gantry check: %d stale generated file(s)\n", len(stale))
	if len(stale) > 0 {
		return errExit(1)
	}
	return nil
}

type generatedFile struct {
	name    string
	tool    string
	source  string
	edit    string
	version string
}

var (
	templHeader = regexp.MustCompile(`\A// Code generated by templ\b`)
	sqlcHeader  = regexp.MustCompile(`\A// Code generated by sqlc\b`)
	templStamp  = regexp.MustCompile(`(?m)^// templ: version: (\S+)$`)
	sqlcStamp   = regexp.MustCompile(`(?m)^//\s+sqlc (v\S+)$`)
	sqlcSource  = regexp.MustCompile(`(?m)^// source: (\S+)$`)
)

func parseGenerated(rel string, body []byte) (g generatedFile, ok bool) {
	switch {
	case strings.HasSuffix(rel, "_templ.go") || templHeader.Match(body):
		g = generatedFile{name: "templ", tool: "templ generate", source: strings.TrimSuffix(rel, "_templ.go") + ".templ"}
		g.edit = g.source
		if m := templStamp.FindSubmatch(body); m != nil {
			g.version = string(m[1])
		}
	case strings.HasSuffix(rel, ".go") && sqlcHeader.Match(body):
		g = generatedFile{name: "sqlc", tool: "sqlc generate", source: "db/schema.sql and sqlc.yaml", edit: "a migration (bin/gantry db migrate writes db/schema.sql) or sqlc.yaml"}
		if m := sqlcSource.FindSubmatch(body); m != nil {
			g.source = path.Join(path.Dir(rel), string(m[1]))
			g.edit = g.source
		}
		if m := sqlcStamp.FindSubmatch(body); m != nil {
			g.version = string(m[1])
		}
	default:
		return g, false
	}
	return g, true
}

func hasSQLC(root string) bool {
	_, err := os.Stat(filepath.Join(root, "sqlc.yaml"))
	return err == nil
}

func hasQueries(root string) bool {
	data, err := os.ReadFile(filepath.Join(root, "sqlc.yaml"))
	if err != nil {
		return false
	}
	lines := strings.Split(string(data), "\n")
	for i, line := range lines {
		v, ok := strings.CutPrefix(strings.TrimLeft(strings.TrimSpace(line), "- "), "queries:")
		if !ok {
			continue
		}
		for _, pattern := range queryPatterns(v, lines[i+1:]) {
			if queryPatternExists(root, pattern) {
				return true
			}
		}
	}
	return false
}

func queryPatterns(value string, rest []string) []string {
	value = strings.TrimSpace(value)
	if value == "" {
		var patterns []string
		for _, line := range rest {
			item := strings.TrimSpace(line)
			if item == "" || strings.HasPrefix(item, "#") {
				continue
			}
			pattern, ok := strings.CutPrefix(item, "- ")
			if !ok {
				break
			}
			patterns = append(patterns, strings.Trim(strings.TrimSpace(pattern), `"'`))
		}
		return patterns
	}
	if strings.HasPrefix(value, "[") && strings.HasSuffix(value, "]") {
		var patterns []string
		for _, item := range strings.Split(value[1:len(value)-1], ",") {
			if pattern := strings.Trim(strings.TrimSpace(item), `"'`); pattern != "" {
				patterns = append(patterns, pattern)
			}
		}
		return patterns
	}
	return []string{strings.Trim(value, `"'`)}
}

func queryPatternExists(root, pattern string) bool {
	path := filepath.Join(root, filepath.FromSlash(pattern))
	if info, err := os.Stat(path); err == nil && info.IsDir() {
		path = filepath.Join(path, "*.sql")
	}
	found, _ := filepath.Glob(path)
	return len(found) > 0
}

func walkApp(root string, interrupted <-chan os.Signal, visit func(rel string, isDir bool, data []byte) error) (map[string][]byte, error) {
	generated := map[string][]byte{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if isInterrupted(interrupted) {
			return errInterrupted
		}
		rel, _ := filepath.Rel(root, p)
		slashed := filepath.ToSlash(rel)
		if d.IsDir() {
			if slashed == "." {
				return nil
			}
			switch slashed {
			case ".git", ".gantry", ".houston", ".cache", "node_modules", "assets/built":
				return filepath.SkipDir
			}
			return visit(slashed, true, nil)
		}
		if !d.Type().IsRegular() {
			return nil
		}
		if name := d.Name(); name == ".env" || strings.HasPrefix(name, ".env.") {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if _, ok := parseGenerated(slashed, b); ok {
			generated[slashed] = b
			return nil
		}
		return visit(slashed, false, b)
	})
	return generated, err
}

func copyApp(root, dir string) (map[string][]byte, error) {
	return walkApp(root, nil, func(rel string, isDir bool, data []byte) error {
		dst := filepath.Join(dir, filepath.FromSlash(rel))
		if isDir {
			return os.MkdirAll(dst, 0o755)
		}
		return os.WriteFile(dst, data, 0o644)
	})
}

func packApp(root string, w io.Writer, interrupted <-chan os.Signal) (map[string][]byte, error) {
	tw := tar.NewWriter(w)
	generated, err := walkApp(root, interrupted, func(rel string, isDir bool, data []byte) error {
		if isDir {
			return tw.WriteHeader(&tar.Header{
				Name:     rel + "/",
				Typeflag: tar.TypeDir,
				Mode:     0o755,
			})
		}
		if err := tw.WriteHeader(&tar.Header{
			Name:     rel,
			Typeflag: tar.TypeReg,
			Mode:     0o644,
			Size:     int64(len(data)),
		}); err != nil {
			return err
		}
		_, err := tw.Write(data)
		return err
	})
	if err != nil {
		_ = tw.Close()
		return nil, err
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return generated, nil
}

func readGeneratedTar(tarPath string) (map[string][]byte, error) {
	f, err := os.Open(tarPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	tr := tar.NewReader(f)
	produced := map[string][]byte{}
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return produced, nil
		}
		if err != nil {
			return nil, err
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		rel := path.Clean(strings.TrimPrefix(filepath.ToSlash(hdr.Name), "./"))
		if rel == "." || strings.HasPrefix(rel, "/") || strings.HasPrefix(rel, "../") || rel == ".." {
			continue
		}
		body, err := io.ReadAll(tr)
		if err != nil {
			return nil, err
		}
		if _, ok := parseGenerated(rel, body); ok {
			produced[rel] = body
		}
	}
}
