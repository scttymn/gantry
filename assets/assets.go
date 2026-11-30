// Package assets serves an app's stylesheets, scripts, fonts and images
// under names that carry a fingerprint of their content (site-1a2b3c4d.css),
// cached for a year: a changed file is a new name. Stylesheets' url()s are
// rewritten to the fingerprinted names, so a new font is a new stylesheet
// too, and stylesheets are minified. Text files are gzipped once, at start.
//
// An app embeds its assets folder and hands it to New:
//
//	assets/
//	  css/site.css         → Path("site.css")
//	  fonts/oswald.woff2   → Path("oswald.woff2")
//	  images/maps/a.png    → Path("maps/a.png")
//	  public/robots.txt    → served at /robots.txt
//	  built/…              → what the build made (Precompile): the pictures'
//	                         copies, and each script minified
//
// A file is named by its path under its top folder, as Rails' Propshaft
// names them, so a stylesheet refers to a font as url("oswald.woff2") (or
// url("/oswald.woff2")).
// Files in public/ are served at the site's root instead, for the names
// browsers and crawlers ask for (robots.txt, app icons).
package assets

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/tdewolff/minify/v2"
	cssmin "github.com/tdewolff/minify/v2/css"

	"github.com/scttymn/gantry/compress"
)

// Year is how long fingerprinted files are cached: Rails' 1.year.
const Year = 31556952

type asset struct {
	body        []byte // populated only for transformed in-memory assets (CSS, Styles bundles)
	fsPath      string // path inside Assets.fsys when uncompressed bytes stay in fsys
	size        int64
	gzipped     []byte
	digested    string
	contentType string
}

type builtCopy struct {
	fsPath string
	size   int64
}

// Assets is an app's files, digested.
type Assets struct {
	fsys     fs.FS
	byName   map[string]*asset
	byDigest map[string]*asset
	public   map[string]*asset
	images   *Images
	copies   map[string]map[string]builtCopy
}

var cssURL = regexp.MustCompile(`url\(\s*["']?([^"')]+?)["']?\s*\)`)

type pendingFile struct {
	name, fsPath string
}

// New reads every file in fsys (see the package doc). Two files with the
// same name under different top folders are an error.
func New(fsys fs.FS) (*Assets, error) {
	a := &Assets{
		fsys:     fsys,
		byName:   map[string]*asset{},
		byDigest: map[string]*asset{},
		public:   map[string]*asset{},
		copies:   map[string]map[string]builtCopy{},
	}
	minified := map[string]string{}
	var css, js []pendingFile
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.HasPrefix(path.Base(p), ".") {
			return err
		}
		top, name, ok := strings.Cut(p, "/")
		if !ok {
			return nil
		}
		if top == "public" {
			f, err := a.digestFromFS(name, p)
			if err != nil {
				return err
			}
			a.public[name] = f
			return nil
		}
		if top == "built" {
			kind, rest, _ := strings.Cut(name, "/")
			switch key, copyName, ok := strings.Cut(rest, "/"); {
			case kind == "images" && ok && !strings.Contains(copyName, "/"):
				info, err := d.Info()
				if err != nil {
					return err
				}
				if a.copies[key] == nil {
					a.copies[key] = map[string]builtCopy{}
				}
				a.copies[key][copyName] = builtCopy{fsPath: p, size: info.Size()}
			case kind == "js" && !ok:
				minified[strings.TrimSuffix(rest, ".js")] = p
			}
			return nil
		}
		if _, dup := a.byName[name]; dup {
			return fmt.Errorf("assets: two files named %s", name)
		}
		switch path.Ext(name) {
		case ".css":
			a.byName[name] = &asset{fsPath: p}
			css = append(css, pendingFile{name: name, fsPath: p})
		case ".js":
			a.byName[name] = &asset{fsPath: p}
			js = append(js, pendingFile{name: name, fsPath: p})
		default:
			f, err := a.digestFromFS(name, p)
			if err != nil {
				return err
			}
			a.byName[name] = f
			a.byDigest[f.digested] = f
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, entry := range js {
		sum, _, err := hashFile(fsys, entry.fsPath)
		if err != nil {
			return nil, err
		}
		servePath := entry.fsPath
		if minPath, ok := minified[hex.EncodeToString(sum[:])[:16]]; ok {
			servePath = minPath
		}
		f, err := a.digestFromFS(entry.name, servePath)
		if err != nil {
			return nil, err
		}
		a.byName[entry.name] = f
		a.byDigest[f.digested] = f
	}
	sort.Slice(css, func(i, j int) bool { return css[i].name < css[j].name })
	minifier := minify.New()
	minifier.AddFunc("text/css", cssmin.Minify)
	for _, entry := range css {
		raw, err := fs.ReadFile(fsys, entry.fsPath)
		if err != nil {
			return nil, err
		}
		body := cssURL.ReplaceAllFunc(raw, func(m []byte) []byte {
			ref := strings.TrimPrefix(string(cssURL.FindSubmatch(m)[1]), "/")
			if target, ok := a.byName[ref]; ok && target.digested != "" {
				return []byte(`url("/assets/` + target.digested + `")`)
			}
			return m
		})
		min, err := minifier.Bytes("text/css", body)
		if err != nil {
			return nil, fmt.Errorf("assets: minify %s: %w", entry.name, err)
		}
		f := a.digestBytes(entry.name, min)
		a.byName[entry.name] = f
		a.byDigest[f.digested] = f
	}
	return a, nil
}

// MustNew is New for a package-level var: a broken asset stops the app at
// start.
func MustNew(fsys fs.FS) *Assets {
	a, err := New(fsys)
	if err != nil {
		panic(err)
	}
	return a
}

func contentTypeFor(ext string) string {
	if ext == ".woff2" {
		return "font/woff2"
	}
	return mime.TypeByExtension(ext)
}

func hashFile(fsys fs.FS, p string) (sum [sha256.Size]byte, size int64, err error) {
	f, err := fsys.Open(p)
	if err != nil {
		return sum, 0, err
	}
	defer f.Close()
	h := sha256.New()
	size, err = io.Copy(h, f)
	if err != nil {
		return sum, 0, err
	}
	h.Sum(sum[:0])
	return sum, size, nil
}

func (a *Assets) digestFromFS(name, fsPath string) (*asset, error) {
	ext := path.Ext(name)
	ct := contentTypeFor(ext)
	var sum [sha256.Size]byte
	var size int64
	var gz []byte
	if compress.Compressible(ct) {
		body, err := fs.ReadFile(a.fsys, fsPath)
		if err != nil {
			return nil, err
		}
		sum = sha256.Sum256(body)
		size = int64(len(body))
		gz = compress.Bytes(body)
	} else {
		var err error
		sum, size, err = hashFile(a.fsys, fsPath)
		if err != nil {
			return nil, err
		}
	}
	return &asset{
		fsPath:      fsPath,
		size:        size,
		gzipped:     gz,
		digested:    strings.TrimSuffix(name, ext) + "-" + hex.EncodeToString(sum[:])[:8] + ext,
		contentType: ct,
	}, nil
}

func (a *Assets) digestBytes(name string, body []byte) *asset {
	sum := sha256.Sum256(body)
	ext := path.Ext(name)
	ct := contentTypeFor(ext)
	var gz []byte
	if compress.Compressible(ct) {
		gz = compress.Bytes(body)
	}
	return &asset{
		body:        body,
		size:        int64(len(body)),
		gzipped:     gz,
		digested:    strings.TrimSuffix(name, ext) + "-" + hex.EncodeToString(sum[:])[:8] + ext,
		contentType: ct,
	}
}

func (a *Assets) readAsset(f *asset) []byte {
	if f.body != nil {
		return f.body
	}
	body, err := fs.ReadFile(a.fsys, f.fsPath)
	if err != nil {
		panic(fmt.Sprintf("assets: read %s: %v", f.fsPath, err))
	}
	return body
}

// Path is an asset's URL, "/assets/site-1a2b3c4d.css". An unknown name is a
// programming error, so it panics: the page that uses it fails in its tests.
func (a *Assets) Path(name string) string {
	f, ok := a.byName[name]
	if !ok {
		panic("no asset " + name)
	}
	return "/assets/" + f.digested
}

// Read is an asset's contents (a stylesheet's after rewriting), to put
// inside a page.
func (a *Assets) Read(name string) []byte {
	f, ok := a.byName[name]
	if !ok {
		panic("no asset " + name)
	}
	return a.readAsset(f)
}

// PublicPath is a root file's URL with a version of its content:
// "/app-icon.png?v=1b4fbb56".
func (a *Assets) PublicPath(name string) string {
	f, ok := a.public[name]
	if !ok {
		panic("no public file " + name)
	}
	ext := path.Ext(name)
	return "/" + name + "?v=" + strings.TrimSuffix(strings.TrimPrefix(f.digested, strings.TrimSuffix(name, ext)+"-"), ext)
}

// Public is a root file's contents (public/404.html is "404.html"), and
// whether there's one: what the router reads its error pages from
// (web.Router.Public).
func (a *Assets) Public(name string) ([]byte, bool) {
	f, ok := a.public[name]
	if !ok {
		return nil, false
	}
	return a.readAsset(f), true
}

// Handler serves /assets/<digested name>. Anything else is 404.
func (a *Assets) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f, ok := a.byDigest[strings.TrimPrefix(r.URL.Path, "/assets/")]
		if !ok || !strings.HasPrefix(r.URL.Path, "/assets/") {
			http.NotFound(w, r)
			return
		}
		a.serve(w, r, f)
	})
}

// PublicHandler serves the root files, cached for a year as Rails' public
// file server does: pages link them with ?v=.
func (a *Assets) PublicHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f, ok := a.public[strings.TrimPrefix(r.URL.Path, "/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		a.serve(w, r, f)
	})
}

// PublicNames are the root files, for routing each one.
func (a *Assets) PublicNames() []string {
	var out []string
	for name := range a.public {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// Routes is what an app mounts: /assets/, the pictures' copies when Images
// was called, and each root file.
func (a *Assets) Routes(mount func(pattern string, h http.Handler)) {
	mount("GET /assets/", a.Handler())
	if a.images != nil {
		mount("GET "+ImagesPrefix, a.images)
	}
	for _, name := range a.PublicNames() {
		mount("GET /"+name, a.PublicHandler())
	}
}

func (a *Assets) serve(w http.ResponseWriter, r *http.Request, f *asset) {
	h := w.Header()
	h.Set("Content-Type", f.contentType)
	h.Set("Cache-Control", "public, max-age="+strconv.Itoa(Year)+", immutable")
	if f.gzipped != nil {
		h.Add("Vary", "Accept-Encoding")
		if compress.Accepts(r) && r.Header.Get("Range") == "" {
			h.Set("Content-Encoding", "gzip")
			h.Set("Content-Length", strconv.Itoa(len(f.gzipped)))
			if r.Method == http.MethodHead {
				return
			}
			w.Write(f.gzipped)
			return
		}
	}
	if f.body != nil {
		h.Set("Content-Length", strconv.Itoa(len(f.body)))
		if r.Method == http.MethodHead {
			return
		}
		w.Write(f.body)
		return
	}
	a.serveFS(w, r, f.fsPath, f.size)
}

func (a *Assets) serveFS(w http.ResponseWriter, r *http.Request, fsPath string, size int64) {
	if r.Method == http.MethodHead {
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
		return
	}
	file, err := a.fsys.Open(fsPath)
	if err != nil {
		http.Error(w, "asset read error", http.StatusInternalServerError)
		return
	}
	defer file.Close()
	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	_, _ = io.Copy(w, file) // client gone, like ResponseWriter.Write
}

func sourceHash(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])[:16]
}
