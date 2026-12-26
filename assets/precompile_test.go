package assets

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
)

const script = `// Says hello.
export function greet ( name ) {
	const greeting = "Hello, " + name + "!"
	return greeting
}
`

func built(t *testing.T, fsys fstest.MapFS, dir string) fstest.MapFS {
	t.Helper()
	out := fstest.MapFS{}
	for k, v := range fsys {
		out[k] = v
	}
	filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			rel, _ := filepath.Rel(dir, path)
			b, _ := os.ReadFile(path)
			out["built/"+filepath.ToSlash(rel)] = &fstest.MapFile{Data: b}
		}
		return err
	})
	return out
}

func served(t *testing.T, a *Assets, name string) string {
	t.Helper()
	w := httptest.NewRecorder()
	a.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, a.Path(name), nil))
	if w.Code != 200 {
		t.Fatalf("%s: %d", name, w.Code)
	}
	return w.Body.String()
}

func TestPrecompileScripts(t *testing.T) {
	src := fstest.MapFS{"js/greet.js": {Data: []byte(script)}, "css/site.css": {Data: []byte("body{}")}}
	a, err := New(src)
	if err != nil {
		t.Fatal(err)
	}
	if got := served(t, a, "greet.js"); got != script {
		t.Errorf("before a build, served %q", got)
	}
	plain := a.Path("greet.js")
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "js"), 0o755)
	os.WriteFile(filepath.Join(dir, "js", "0123456789abcdef.js"), []byte("old"), 0o644)
	if _, err := a.Precompile(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "js", "0123456789abcdef.js")); err == nil {
		t.Error("a gone source's minified copy kept")
	}
	b, err := New(built(t, src, dir))
	if err != nil {
		t.Fatal(err)
	}
	got := served(t, b, "greet.js")
	if len(got) >= len(script) || strings.Contains(got, "Says hello") || !strings.Contains(got, `"Hello, "`) || !strings.Contains(got, "export function greet") {
		t.Errorf("minified: %q", got)
	}
	if b.Path("greet.js") == plain {
		t.Error("the minified script kept the source's fingerprint")
	}
	if m := b.ImportMap(Pin("greet", "greet.js"), PinGantry()); m.Imports()["greet"] != b.Path("greet.js") || !strings.HasPrefix(m.Imports()["@gantry/ws"], "/assets/gantry/ws-") {
		t.Errorf("the import map: %v", m.Imports())
	} else {
		rec := httptest.NewRecorder()
		b.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, m.Imports()["@gantry/ws"], nil))
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), "connectWebSocket") {
			t.Errorf("precompiled assets serving @gantry/ws: %d", rec.Code)
		}
	}
	if len(b.byName) != 2 {
		t.Errorf("the build's files became assets: %d", len(b.byName))
	}

	edited := built(t, src, dir)
	edited["js/greet.js"] = &fstest.MapFile{Data: []byte(script + "export const version = 2\n")}
	c, err := New(edited)
	if err != nil {
		t.Fatal(err)
	}
	if got := served(t, c, "greet.js"); !strings.Contains(got, "version = 2") || !strings.Contains(got, "Says hello") {
		t.Errorf("an edited script: %q", got)
	}
}

func TestPrecompileKeepsLicenses(t *testing.T) {
	const license = "/*!\nLib 1.0\nCopyright (c) Someone\nPermission is hereby granted\n*/"
	src := fstest.MapFS{"js/vendor/lib.js": {Data: []byte("// lib@1.0 downloaded from https://example.com\n\n" + license + "\nexport const lib = 1 + 2\n")}}
	a, err := New(src)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if _, err := a.Precompile(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	b, err := New(built(t, src, dir))
	if err != nil {
		t.Fatal(err)
	}
	if got := served(t, b, "vendor/lib.js"); !strings.Contains(got, "Copyright (c) Someone\nPermission is hereby granted") || strings.Contains(got, "downloaded from") {
		t.Errorf("minified: %q", got)
	}
}

func TestPrecompilePictures(t *testing.T) {
	a, im := pictures(t)
	dir := t.TempDir()
	made, err := a.Precompile(context.Background(), dir)
	if err != nil || made != 2*(4+1) {
		t.Fatalf("made %d (%v)", made, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "images", im.byName["hero.png"].key, "160w-q80.webp")); err != nil {
		t.Error(err)
	}
	b, err := New(built(t, fstest.MapFS{
		"images/hero.png":     {Data: pngOf(t, 500, 300)},
		"images/maps/pin.png": {Data: pngOf(t, 100, 100)},
	}, dir))
	if err != nil {
		t.Fatal(err)
	}
	if !b.Images(nil).Precompiled() {
		t.Error("the build's copies weren't found")
	}
}

func TestPrecompileSkipsAlreadyMinified(t *testing.T) {
	var alreadyMin strings.Builder
	for i := range 300 {
		alreadyMin.WriteString("export const v")
		alreadyMin.WriteString(strings.Repeat("a", 1+i%3))
		alreadyMin.WriteString(string(rune('0' + i%10)))
		alreadyMin.WriteString("=")
		alreadyMin.WriteString(string(rune('0' + i%10)))
		alreadyMin.WriteString(";")
	}
	vendorBytes := []byte(alreadyMin.String())
	if len(vendorBytes) < minShrinkSize {
		t.Fatalf("fixture too small: %d", len(vendorBytes))
	}
	unminified := []byte(strings.Repeat("// comment line to remove\nexport function f() { return 1 + 2; }\n", 100))

	src := fstest.MapFS{
		"js/vendor/min.js": {Data: vendorBytes},
		"js/app.js":        {Data: unminified},
	}
	a, err := New(src)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if _, err := a.Precompile(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "js", sourceHash(vendorBytes)+".js")); err == nil {
		t.Error("already-minified vendor bundle wrote a redundant built/js copy")
	}
	if _, err := os.Stat(filepath.Join(dir, "js", sourceHash(unminified)+".js")); err != nil {
		t.Errorf("unminified script missing built/js copy: %v", err)
	}
}
