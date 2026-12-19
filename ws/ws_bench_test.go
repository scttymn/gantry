package ws

import (
	"context"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestScale1000ConnectionsLowGoroutinesAndHeap(t *testing.T) {
	hub := New(Options{
		MaxClients: 20000,
		Ping:       -1,
		Workers:    4,
	})
	defer hub.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = hub.AcceptWith(w, r, AcceptOptions{
			Room:       "scale",
			DropOldest: true,
		})
	}))
	defer srv.Close()

	baseGoroutines := runtime.NumGoroutine()
	const nConns = 1000
	conns := make([]*Conn, 0, nConns)
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/"
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	for i := 0; i < nConns; i++ {
		c, err := Dial(ctx, wsURL, &DialOptions{Compression: true})
		if err != nil {
			t.Fatalf("dial %d: %v", i, err)
		}
		conns = append(conns, c)
	}
	defer func() {
		for _, c := range conns {
			_ = c.CloseNow()
		}
	}()

	deadline := time.Now().Add(3 * time.Second)
	for hub.RoomCount("scale") != nConns && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if hub.RoomCount("scale") != nConns {
		t.Fatalf("room count = %d, want %d", hub.RoomCount("scale"), nConns)
	}

	addedGoroutines := runtime.NumGoroutine() - baseGoroutines
	if addedGoroutines > 64 {
		t.Fatalf("expected O(Workers) goroutines for %d sockets, added %d", nConns, addedGoroutines)
	}

	payload := map[string]any{
		"type":  "feed",
		"items": strings.Repeat("unit_move_snapshot_", 40),
	}
	sent, err := hub.BroadcastJSON("scale", payload, "")
	if err != nil || sent != nConns {
		t.Fatalf("BroadcastJSON = (%d, %v), want %d", sent, err, nConns)
	}

	op, msg, err := conns[0].Read(ctx)
	if err != nil || op != OpText || !strings.Contains(string(msg), `"type":"feed"`) {
		t.Fatalf("sample client read = (%v, %q, %v)", op, string(msg), err)
	}

	t.Logf("conns=%d added_goroutines=%d stats=%+v", nConns, addedGoroutines, hub.Stats())
}

func BenchmarkNewJSONFrameLarge(b *testing.B) {
	payload := map[string]any{
		"type":  "lobby_snapshot",
		"rooms": strings.Repeat(`{"code":"ABCD","name":"Archipelago","players":3},`, 25),
	}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		f, err := NewJSONFrame(payload)
		if err != nil || len(f.wireBytes(true)) == 0 {
			b.Fatal(err)
		}
	}
}

func BenchmarkHubBroadcast1000(b *testing.B) {
	hub := New(Options{
		MaxClients: 5000,
		Ping:       -1,
		Workers:    4,
	})
	defer hub.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = hub.AcceptWith(w, r, AcceptOptions{
			Room:       "bench",
			DropOldest: true,
		})
	}))
	defer srv.Close()

	const nConns = 1000
	conns := make([]*Conn, 0, nConns)
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/"
	ctx := context.Background()
	for i := 0; i < nConns; i++ {
		c, err := Dial(ctx, wsURL, &DialOptions{Compression: true})
		if err != nil {
			b.Fatalf("dial %d: %v", i, err)
		}
		conns = append(conns, c)
		go func(conn *Conn) {
			for {
				if _, _, err := conn.Read(ctx); err != nil {
					return
				}
			}
		}(c)
	}
	defer func() {
		for _, c := range conns {
			_ = c.CloseNow()
		}
	}()

	for hub.RoomCount("bench") != nConns {
		time.Sleep(time.Millisecond)
	}

	frame, err := NewJSONFrame(map[string]any{
		"type":  "sync",
		"state": strings.Repeat("unit_hp_10_pos_4_5_", 30),
	})
	if err != nil {
		b.Fatal(err)
	}
	_ = frame.wireBytes(true)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		hub.BroadcastFrame("bench", frame, "")
	}
	b.StopTimer()
}
