package web

import (
	"bytes"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestTiming(t *testing.T) {
	for _, mode := range []string{"write", "empty", "flush", "status"} {
		t.Run(mode, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h := Timing(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Add("Server-Timing", "db;dur=1")
				switch mode {
				case "write":
					w.Write([]byte("hello"))
				case "flush":
					if err := http.NewResponseController(w).Flush(); err != nil {
						t.Fatal(err)
					}
					w.Write([]byte("stream"))
				case "status":
					w.WriteHeader(422)
				}
			}), nil)
			h.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
			values := rec.Result().Header.Values("Server-Timing")
			if len(values) != 2 || values[0] != "db;dur=1" || !strings.HasPrefix(values[1], "gantry;dur=") {
				t.Fatal(values)
			}
			if mode == "status" && rec.Code != 422 {
				t.Fatal(rec.Code)
			}
			if mode == "flush" && !rec.Flushed {
				t.Fatal("stream was not flushed")
			}
		})
	}
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestDevelopmentRouterLeavesATakenOverConnectionAlone(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("GANTRY_ENV", "development")
	t.Setenv("GANTRY_DEV_RELOAD", "false")
	rt := NewRouter(slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	rt.Handle("GET /socket", func(w http.ResponseWriter, r *http.Request) error {
		conn, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return err
		}
		defer conn.Close()
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
		return rw.Flush()
	})
	routes := rt.Handler()
	served := make(chan struct{})
	var logs lockedBuffer
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(served)
		routes.ServeHTTP(w, r)
	}))
	srv.Config.ErrorLog = log.New(&logs, "", 0)
	srv.Start()
	defer srv.Close()

	req, err := http.NewRequest(http.MethodGet, srv.URL+"/socket", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	<-served
	if resp.StatusCode != http.StatusSwitchingProtocols || logs.String() != "" {
		t.Fatalf("status %d, server log %q", resp.StatusCode, logs.String())
	}
}
