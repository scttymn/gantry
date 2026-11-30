package assets

import (
	"context"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/tdewolff/minify/v2"
	jsmin "github.com/tdewolff/minify/v2/js"
)

// minShrinkSize is the threshold above which already-minified scripts (less
// than 2% reduction) skip writing a redundant built/js/ copy.
const minShrinkSize = 4 << 10

// Precompile is what the build does to the assets before go build embeds
// them (Rails' assets:precompile), into dir (assets/built): each script
// minified, into js/, found again by its source's hash, so a script edited
// since isn't shadowed; and, when Images was called, every picture's copies
// into images/, only those missing (WebP alone on a machine that would make
// AVIF at a crawl: images.AVIFSlow says why). Whatever an earlier build left for
// sources that are gone is removed. Without it (development, tests) the
// scripts are served as they are and a copy is made when first asked for.
// made is how many copies it made.
func (a *Assets) Precompile(ctx context.Context, dir string) (made int, err error) {
	if err := a.minifyScripts(filepath.Join(dir, "js")); err != nil {
		return 0, err
	}
	if a.images == nil {
		return 0, nil
	}
	return a.images.Precompile(ctx, filepath.Join(dir, "images"))
}

func (a *Assets) minifyScripts(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	var paths []string
	err := fs.WalkDir(a.fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.HasPrefix(path.Base(p), ".") {
			return err
		}
		top, name, ok := strings.Cut(p, "/")
		if !ok || top == "public" || top == "built" {
			return nil
		}
		if path.Ext(name) == ".js" {
			paths = append(paths, p)
		}
		return nil
	})
	if err != nil {
		return err
	}
	sort.Strings(paths)
	m := minify.New()
	m.AddFunc("text/javascript", jsmin.Minify)
	keep := map[string]bool{}
	for _, p := range paths {
		src, err := fs.ReadFile(a.fsys, p)
		if err != nil {
			return err
		}
		origLen := len(src)
		file := sourceHash(src) + ".js"
		out, err := m.Bytes("text/javascript", src)
		if err != nil {
			continue
		}
		if len(out) >= origLen || (origLen >= minShrinkSize && len(out) >= origLen*98/100) {
			continue
		}
		keep[file] = true
		if err := os.WriteFile(filepath.Join(dir, file), out, 0o644); err != nil {
			return err
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !keep[e.Name()] && strings.HasSuffix(e.Name(), ".js") {
			if err := os.Remove(filepath.Join(dir, e.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}
