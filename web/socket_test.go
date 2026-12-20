package web

import (
	"context"
	"errors"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/scttymn/gantry/ws"
)

func TestWebSocketThroughRouter(t *testing.T) {
	for _, env := range []string{"production", "development"} {
		t.Run(env, func(t *testing.T) {
			if env == "development" {
				t.Chdir(t.TempDir())
				t.Setenv("GANTRY_ENV", "development")
				t.Setenv("GANTRY_DEV_RELOAD", "false")
			}

			hub := ws.New(ws.Options{
				ClientIP:           ClientIP,
				MaxClientsPerIP:    1,
				Ping:               -1,
				DisableCompression: true,
			})
			t.Cleanup(hub.Close)

			seen := make(chan string, 4)
			rt := NewRouter(slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
			rt.Proxies = Proxies{ClientIP: "CF-Connecting-IP"}
			rt.Security = Security{CSP: "default-src 'self'", HSTS: time.Hour}
			rt.Handle("GET /ws/echo", func(w http.ResponseWriter, r *http.Request) error {
				seen <- ClientIP(r)
				_ = hub.Accept(w, r, "lobby", "", ws.Handler{
					OnMessage: func(c *ws.Client, msg []byte) {
						hub.Broadcast(c.Room, msg, "")
					},
				})
				return nil
			})

			var logs lockedBuffer
			srv := httptest.NewUnstartedServer(rt.Handler())
			srv.Config.ErrorLog = log.New(&logs, "", 0)
			srv.Config.ReadTimeout = 2 * time.Second
			srv.Config.WriteTimeout = 2 * time.Second
			srv.Start()
			t.Cleanup(srv.Close)

			conn := dialRouterWS(t, srv.URL, "203.0.113.9")
			t.Cleanup(func() { _ = conn.Close(ws.StatusNormalClosure, "bye") })

			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if err := conn.Write(ctx, ws.OpText, []byte("hello")); err != nil {
				t.Fatal(err)
			}
			_, msg, err := conn.Read(ctx)
			if err != nil || string(msg) != "hello" {
				t.Fatalf("echo %q, %v", msg, err)
			}
			if got := <-seen; got != "203.0.113.9" {
				t.Fatalf("ClientIP = %q, want 203.0.113.9", got)
			}

			other := dialRouterWS(t, srv.URL, "203.0.113.10")
			t.Cleanup(func() { _ = other.Close(ws.StatusNormalClosure, "bye") })

			_, err = dialRouterWSErr(t, srv.URL, "203.0.113.9")
			var refused *ws.DialError
			if !errors.As(err, &refused) || refused.StatusCode != http.StatusTooManyRequests {
				t.Fatalf("same client IP: %v", err)
			}
			if logs.String() != "" {
				t.Fatalf("server log %q", logs.String())
			}
		})
	}
}

func dialRouterWS(t *testing.T, base, clientIP string) *ws.Conn {
	t.Helper()
	conn, err := dialRouterWSErr(t, base, clientIP)
	if err != nil {
		t.Fatal(err)
	}
	return conn
}

func dialRouterWSErr(t *testing.T, base, clientIP string) (*ws.Conn, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return ws.Dial(ctx, "ws"+base[len("http"):]+"/ws/echo", &ws.DialOptions{
		HTTPHeader: http.Header{
			"CF-Connecting-IP": {clientIP},
			"Accept-Encoding":  {"gzip"},
			"Origin":           {base},
		},
	})
}
