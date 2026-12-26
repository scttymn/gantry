package assets

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
)

var scripts = fstest.MapFS{
	"js/application.js":                      {Data: []byte(`import "@hotwired/turbo"`)},
	"js/controllers/hello_controller.js":     {Data: []byte(`export default class {}`)},
	"js/controllers/admin/tab_controller.js": {Data: []byte(`export default class {}`)},
	"js/controllers/index.js":                {Data: []byte(`// the folder`)},
	"js/controllers/notes.txt":               {Data: []byte(`not a module`)},
	"js/other/x.js":                          {Data: []byte(`x`)},
	"vendor/@hotwired--turbo.js":             {Data: []byte(`export const Turbo = {}`)},
	"js/vendor/@hotwired--stimulus.js":       {Data: []byte(`export class Application {}`)},
	"js/vendor/lodash.js":                    {Data: []byte(`export default {}`)},
	"js/vendor/index.js":                     {Data: []byte(`// a package named index`)},
}

func TestImportMap(t *testing.T) {
	a, err := New(scripts)
	if err != nil {
		t.Fatal(err)
	}
	m := a.ImportMap(Pin("application", "application.js"), Pin("@hotwired/turbo", "@hotwired--turbo.js"), PinAll("controllers/"), PinVendor("vendor"))
	want := map[string]string{
		"application":                      a.Path("application.js"),
		"@hotwired/turbo":                  a.Path("@hotwired--turbo.js"),
		"controllers":                      a.Path("controllers/index.js"),
		"controllers/hello_controller":     a.Path("controllers/hello_controller.js"),
		"controllers/admin/tab_controller": a.Path("controllers/admin/tab_controller.js"),
		"@hotwired/stimulus":               a.Path("vendor/@hotwired--stimulus.js"),
		"lodash":                           a.Path("vendor/lodash.js"),
		"index":                            a.Path("vendor/index.js"),
	}
	if got := m.Imports(); len(got) != len(want) {
		t.Errorf("imports: %v", got)
	}
	for name, url := range want {
		if m.Imports()[name] != url || !regexp.MustCompile(`^/assets/.+-[0-9a-f]{8}\.js$`).MatchString(url) {
			t.Errorf("%s: %q, want %q", name, m.Imports()[name], url)
		}
	}

	var b strings.Builder
	m.Tag().Render(context.Background(), &b)
	page := b.String()
	mapJSON := regexp.MustCompile(`^<script type="importmap">(.*?)</script>`).FindStringSubmatch(page)
	if mapJSON == nil {
		t.Fatalf("no import map first: %s", page)
	}
	var parsed struct{ Imports map[string]string }
	if err := json.Unmarshal([]byte(mapJSON[1]), &parsed); err != nil || len(parsed.Imports) != len(want) {
		t.Errorf("the map: %v %v", parsed, err)
	}
	preloads := regexp.MustCompile(`<link rel="modulepreload" href="([^"]+)">`).FindAllStringSubmatch(page, -1)
	if len(preloads) != 8 || preloads[0][1] != want["application"] || preloads[1][1] != want["@hotwired/turbo"] {
		t.Errorf("preloads: %v", preloads)
	}
	if !strings.HasSuffix(page, `<script type="module">import "application"</script>`) {
		t.Errorf("the entry: %s", page)
	}
	b.Reset()
	m.Tag("admin").Render(context.Background(), &b)
	if !strings.HasSuffix(b.String(), `<script type="module">import "admin"</script>`) {
		t.Errorf("another entry: %s", b.String())
	}

	hash := func(s string) string {
		sum := sha256.Sum256([]byte(s))
		return "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
	}
	if got := m.Hashes(); got != hash(mapJSON[1])+" "+hash(`import "application"`) {
		t.Errorf("hashes: %s", got)
	}
	if got := m.Hashes("admin"); !strings.HasSuffix(got, hash(`import "admin"`)) {
		t.Errorf("another entry's hashes: %s", got)
	}

	w := httptest.NewRecorder()
	a.Handler().ServeHTTP(w, httptest.NewRequest("GET", want["application"], nil))
	if w.Code != 200 || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/javascript") || w.Body.String() != `import "@hotwired/turbo"` {
		t.Errorf("served: %d %s %q", w.Code, w.Header().Get("Content-Type"), w.Body)
	}
}

func TestImportMapEscapes(t *testing.T) {
	a, _ := New(scripts)
	m := a.ImportMap(Pin("</script><script>alert(1)</script>", "application.js"))
	var b strings.Builder
	m.Tag().Render(context.Background(), &b)
	if strings.Contains(b.String(), "<script>alert") {
		t.Errorf("%s", b.String())
	}
}

func TestImportMapUnknownFile(t *testing.T) {
	a, _ := New(scripts)
	defer func() {
		if recover() == nil {
			t.Error("a pin of a missing file didn't panic")
		}
	}()
	a.ImportMap(Pin("missing", "missing.js"))
}

func TestPinGantry(t *testing.T) {
	a, err := New(scripts)
	if err != nil {
		t.Fatal(err)
	}
	m := a.ImportMap(Pin("application", "application.js"), PinGantry())
	wsURL := m.Imports()["@gantry/ws"]
	if !regexp.MustCompile(`^/assets/gantry/ws-[0-9a-f]{8}\.js$`).MatchString(wsURL) {
		t.Fatalf("@gantry/ws URL = %q, want fingerprinted /assets/gantry/ws-<8hex>.js", wsURL)
	}

	wantSrc, err := os.ReadFile("js/ws.js")
	if err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	a.Handler().ServeHTTP(rec, httptest.NewRequest("GET", wsURL, nil))
	if rec.Code != 200 || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/javascript") ||
		rec.Header().Get("Cache-Control") != "public, max-age=31556952, immutable" ||
		!bytes.Equal(rec.Body.Bytes(), wantSrc) {
		t.Fatalf("GET %s: code=%d ct=%q cc=%q len=%d wantLen=%d", wsURL, rec.Code, rec.Header().Get("Content-Type"), rec.Header().Get("Cache-Control"), rec.Body.Len(), len(wantSrc))
	}

	gzReq := httptest.NewRequest("GET", wsURL, nil)
	gzReq.Header.Set("Accept-Encoding", "gzip")
	gzRec := httptest.NewRecorder()
	a.Handler().ServeHTTP(gzRec, gzReq)
	if gzRec.Code != 200 || gzRec.Header().Get("Content-Encoding") != "gzip" || !strings.Contains(gzRec.Header().Get("Vary"), "Accept-Encoding") {
		t.Fatalf("gzip GET %s: code=%d enc=%q vary=%q", wsURL, gzRec.Code, gzRec.Header().Get("Content-Encoding"), gzRec.Header().Get("Vary"))
	}
	zr, err := gzip.NewReader(gzRec.Body)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	if body, err := io.ReadAll(zr); err != nil || !bytes.Equal(body, wantSrc) {
		t.Fatalf("gzipped body mismatch: err=%v len=%d want=%d", err, len(body), len(wantSrc))
	}

	bad := httptest.NewRecorder()
	a.Handler().ServeHTTP(bad, httptest.NewRequest("GET", "/assets/gantry/ws-00000000.js", nil))
	if bad.Code != 404 {
		t.Errorf("wrong digest: %d, want 404", bad.Code)
	}

	var page strings.Builder
	if err := m.Tag().Render(context.Background(), &page); err != nil {
		t.Fatal(err)
	}
	html := page.String()
	mapJSON := regexp.MustCompile(`^<script type="importmap">(.*?)</script>`).FindStringSubmatch(html)
	if mapJSON == nil {
		t.Fatalf("no importmap in %s", html)
	}
	if !strings.Contains(html, `<link rel="modulepreload" href="`+wsURL+`">`) {
		t.Errorf("no modulepreload for %s in %s", wsURL, html)
	}
	hash := func(s string) string {
		sum := sha256.Sum256([]byte(s))
		return "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
	}
	if got, want := m.Hashes(), hash(mapJSON[1])+" "+hash(`import "application"`); got != want {
		t.Errorf("Hashes() = %s, want %s", got, want)
	}

	overridden := a.ImportMap(PinGantry(), Pin("@gantry/ws", "application.js"))
	if overridden.Imports()["@gantry/ws"] != a.Path("application.js") {
		t.Errorf("override failed: got %q, want %q", overridden.Imports()["@gantry/ws"], a.Path("application.js"))
	}
}

func TestImportMapPinGantryConcurrent(t *testing.T) {
	a, err := New(scripts)
	if err != nil {
		t.Fatal(err)
	}
	h := a.Handler()
	appURL := a.Path("application.js")

	const workers = 8
	const iters = 100
	var wg sync.WaitGroup
	wg.Add(workers * 2)
	for range workers {
		go func() {
			defer wg.Done()
			for range iters {
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, httptest.NewRequest("GET", appURL, nil))
				if rec.Code != 200 {
					t.Errorf("GET %s = %d", appURL, rec.Code)
					return
				}
			}
		}()
		go func() {
			defer wg.Done()
			for range iters {
				m := a.ImportMap(Pin("application", "application.js"), PinGantry())
				wsURL := m.Imports()["@gantry/ws"]
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, httptest.NewRequest("GET", wsURL, nil))
				if rec.Code != 200 {
					t.Errorf("GET %s = %d", wsURL, rec.Code)
					return
				}
			}
		}()
	}
	wg.Wait()
}
