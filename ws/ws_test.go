package ws

import (
	"bufio"
	"bytes"
	"context"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func dialTestWS(t *testing.T, baseURL, path string, opts *DialOptions) *Conn {
	t.Helper()
	wsURL := "ws" + strings.TrimPrefix(baseURL, "http") + path
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	conn, err := Dial(ctx, wsURL, opts)
	if err != nil {
		t.Fatalf("dial %s: %v", wsURL, err)
	}
	return conn
}

func refusedWith(err error) int {
	var refused *DialError
	if errors.As(err, &refused) {
		return refused.StatusCode
	}
	return 0
}

func TestRFCVectorsAndFraming(t *testing.T) {
	gotKey := computeAcceptKey("dGhlIHNhbXBsZSBub25jZQ==")
	wantKey := "s3pPLMBiTxaQ9kYGzzhZRbK+xOo="
	if gotKey != wantKey {
		t.Fatalf("accept key = %q, want %q", gotKey, wantKey)
	}

	rfcMaskedHello := []byte{0x81, 0x85, 0x37, 0xfa, 0x21, 0x3d, 0x7f, 0x9f, 0x4d, 0x51, 0x58}
	pf, consumed, needMore, err := parseWireFrame(rfcMaskedHello, true, 1024)
	if err != nil || needMore || consumed != len(rfcMaskedHello) {
		t.Fatalf("parse RFC Hello = (%+v, %d, %v, %v)", pf, consumed, needMore, err)
	}
	if pf.op != OpText || !pf.fin || string(pf.payload) != "Hello" {
		t.Fatalf("decoded RFC Hello = op=%v fin=%v payload=%q", pf.op, pf.fin, string(pf.payload))
	}

	rfcDeflateWire := []byte{0xc1, 0x07, 0xf2, 0x48, 0xcd, 0xc9, 0xc9, 0x07, 0x00}
	sp, _, needMore, err := parseWireFrame(rfcDeflateWire, false, 1024)
	if err != nil || needMore || !sp.rsv1 || sp.op != OpText {
		t.Fatalf("parse RFC 7692 frame failed: (%+v, %v, %v)", sp, needMore, err)
	}
	plain, err := decompressDeflate(sp.payload, 1024)
	if err != nil || string(plain) != "Hello" {
		t.Fatalf("decompress RFC 7692 payload = (%q, %v), want Hello", string(plain), err)
	}
	recompiled := compileWireFrame(OpText, sp.payload, true)
	if !bytes.Equal(recompiled, rfcDeflateWire) {
		t.Fatalf("recompiled RFC 7692 wire = %x, want %x", recompiled, rfcDeflateWire)
	}

	rep := strings.Repeat(`{"x":123,"type":"unit_move"},`, 40)
	frame := NewFrame(OpText, []byte(rep), 512)
	compWire := frame.wireBytes(true)
	rawWire := frame.wireBytes(false)
	if len(compWire) >= len(rawWire)/2 {
		t.Fatalf("expected strong stateless compression: comp=%d raw=%d", len(compWire), len(rawWire))
	}
	if (compWire[0] & 0x40) == 0 {
		t.Fatalf("expected RSV1 bit set on compressed wire frame")
	}

	unmaskedClient := []byte{0x81, 0x05, 'H', 'e', 'l', 'l', 'o'}
	if _, _, _, err := parseWireFrame(unmaskedClient, true, 1024); !errors.Is(err, errProtocol) {
		t.Fatalf("expected errProtocol on unmasked client frame, got %v", err)
	}

	highBitLen := []byte{0x82, 0xFF, 0x80, 0, 0, 0, 0, 0, 0, 1, 0, 0, 0, 0}
	if _, _, _, err := parseWireFrame(highBitLen, true, 1<<20); !errors.Is(err, errProtocol) {
		t.Fatalf("expected errProtocol on high-bit 64-bit length, got %v", err)
	}
}

func TestHubBroadcastMultiRoomExcludeAndCleanup(t *testing.T) {
	hub := New(Options{Ping: -1})
	defer hub.Close()

	var joins, leaves atomic.Int32
	var joinedClients sync.Map
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		room := r.URL.Query().Get("room")
		cid := r.URL.Query().Get("id")
		_ = hub.Accept(w, r, room, cid, Handler{
			OnJoin: func(c *Client) {
				joins.Add(1)
				joinedClients.Store(c.ID, c)
			},
			OnLeave: func(c *Client) {
				leaves.Add(1)
			},
			OnMessage: func(c *Client, msg []byte) {
				hub.Broadcast(c.Room, msg, c.ID)
			},
			OnBinary: func(c *Client, msg []byte) {
				hub.BroadcastBinary(c.Room, msg, c.ID)
			},
		})
	}))
	defer srv.Close()

	c1 := dialTestWS(t, srv.URL, "/?room=match1&id=p1", &DialOptions{Compression: true})
	c2 := dialTestWS(t, srv.URL, "/?room=match1&id=p2", &DialOptions{Compression: false})
	if !c1.deflate {
		t.Fatalf("expected permessage-deflate negotiated by default")
	}

	deadline := time.Now().Add(2 * time.Second)
	for hub.RoomCount("match1") != 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if hub.RoomCount("match1") != 2 || hub.TotalClients() != 2 {
		t.Fatalf("room count = %d total = %d, want 2/2", hub.RoomCount("match1"), hub.TotalClients())
	}

	v, ok := joinedClients.Load("p1")
	if !ok {
		t.Fatal("missing p1 client")
	}
	p1Client := v.(*Client)
	if err := p1Client.Join("alerts"); err != nil {
		t.Fatalf("p1 join alerts: %v", err)
	}
	if hub.RoomCount("alerts") != 1 {
		t.Fatalf("alerts count = %d, want 1", hub.RoomCount("alerts"))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := c1.Write(ctx, OpText, []byte(`{"move":"a1"}`)); err != nil {
		t.Fatalf("c1 write: %v", err)
	}
	op, got, err := c2.Read(ctx)
	if err != nil || op != OpText || string(got) != `{"move":"a1"}` {
		t.Fatalf("c2 got (%v, %q, %v)", op, string(got), err)
	}

	binData := []byte{1, 2, 3, 4, 5, 6}
	if err := c2.Write(ctx, OpBinary, binData); err != nil {
		t.Fatalf("c2 write binary: %v", err)
	}
	op, got, err = c1.Read(ctx)
	if err != nil || op != OpBinary || !bytes.Equal(got, binData) {
		t.Fatalf("c1 got binary (%v, %x, %v)", op, got, err)
	}

	bigPayload := map[string]any{
		"type": "sync",
		"turn": 3,
		"blob": strings.Repeat("abcdef0123456789", 64),
	}
	n, err := hub.BroadcastJSON("match1", bigPayload, "")
	if err != nil || n != 2 {
		t.Fatalf("BroadcastJSON = (%d, %v), want (2, nil)", n, err)
	}
	for _, conn := range []*Conn{c1, c2} {
		_, b, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("read broadcast: %v", err)
		}
		if !strings.Contains(string(b), `"turn":3`) {
			t.Fatalf("unexpected broadcast payload: %s", string(b))
		}
	}

	if hub.Broadcast("alerts", []byte(`{"alert":"ready"}`), "") != 1 {
		t.Fatal("expected alerts broadcast to reach p1")
	}
	_, b, err := c1.Read(ctx)
	if err != nil || !strings.Contains(string(b), `"alert":"ready"`) {
		t.Fatalf("p1 read alerts = (%q, %v)", string(b), err)
	}

	_ = c1.Close(StatusNormalClosure, "bye")
	_ = c2.Close(StatusNormalClosure, "bye")
	deadline = time.Now().Add(2 * time.Second)
	for (hub.TotalClients() != 0 || leaves.Load() != 2) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if hub.Stats().Rooms != 0 || joins.Load() != 2 || leaves.Load() != 2 {
		t.Fatalf("cleanup mismatch: stats=%+v joins=%d leaves=%d", hub.Stats(), joins.Load(), leaves.Load())
	}
}

func TestHubLimitsRateLimitAndOrigin(t *testing.T) {
	hub := New(Options{
		MaxClients:         3,
		MaxClientsPerIP:    2,
		MaxMessagesPerSec:  2,
		DisableCompression: true,
		Ping:               -1,
		ClientIP: func(r *http.Request) string {
			if ip := r.Header.Get("X-Real-IP"); ip != "" {
				return ip
			}
			return "127.0.0.1"
		},
	})
	defer hub.Close()

	var droppedRate atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		room := r.URL.Query().Get("room")
		_ = hub.AcceptWith(w, r, AcceptOptions{
			Room:           room,
			MaxRoomClients: 2,
			Handler: Handler{
				OnMessage: func(c *Client, msg []byte) {},
				OnLeave: func(c *Client) {
					if strings.Contains(c.closeReason, "rate") {
						droppedRate.Store(true)
					}
				},
			},
		})
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/?room=r1"
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	badOrigin := http.Header{}
	badOrigin.Set("Origin", "https://evil.example")
	if _, err := Dial(ctx, wsURL, &DialOptions{HTTPHeader: badOrigin}); refusedWith(err) != http.StatusForbidden {
		t.Fatalf("expected 403 on cross-origin WS, got %v", err)
	}

	h1 := http.Header{}
	h1.Set("X-Real-IP", "10.0.0.1")
	c1, err := Dial(ctx, wsURL, &DialOptions{HTTPHeader: h1})
	if err != nil {
		t.Fatalf("c1 dial: %v", err)
	}
	defer c1.Close(StatusNormalClosure, "")

	c2, err := Dial(ctx, wsURL, &DialOptions{HTTPHeader: h1})
	if err != nil {
		t.Fatalf("c2 dial: %v", err)
	}
	defer c2.Close(StatusNormalClosure, "")

	if _, err := Dial(ctx, wsURL, &DialOptions{HTTPHeader: h1}); refusedWith(err) != http.StatusTooManyRequests {
		t.Fatalf("expected 429 from MaxClientsPerIP / MaxRoomClients, got %v", err)
	}

	h2 := http.Header{}
	h2.Set("X-Real-IP", "10.0.0.2")
	c3, err := Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/?room=r2", &DialOptions{HTTPHeader: h2})
	if err != nil {
		t.Fatalf("c3 dial: %v", err)
	}
	defer c3.Close(StatusNormalClosure, "")

	h3 := http.Header{}
	h3.Set("X-Real-IP", "10.0.0.3")
	if _, err := Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/?room=r3", &DialOptions{HTTPHeader: h3}); refusedWith(err) != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 from MaxClients, got %v", err)
	}

	for i := 0; i < 6; i++ {
		_ = c1.Write(ctx, OpText, []byte("spam"))
	}
	deadline := time.Now().Add(2 * time.Second)
	for !droppedRate.Load() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !droppedRate.Load() {
		t.Fatal("expected inbound rate limiter to disconnect spammer")
	}
}

func TestHubSlowConsumerBackpressureAndCoalesceCloseRoom(t *testing.T) {
	hub := New(Options{
		SendBuffer:       2,
		CompressMinBytes: -1,
		Ping:             -1,
	})
	defer hub.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mode := r.URL.Query().Get("drop") == "1"
		_ = hub.AcceptWith(w, r, AcceptOptions{
			Room:       r.URL.Query().Get("room"),
			DropOldest: mode,
		})
	}))
	defer srv.Close()

	cDrop := dialTestWS(t, srv.URL, "/?room=drop_room&drop=1", nil)
	defer cDrop.CloseNow()

	deadline := time.Now().Add(time.Second)
	for hub.RoomCount("drop_room") != 1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}

	for i := 0; i < 20; i++ {
		hub.Broadcast("drop_room", []byte{byte('0' + i%10)}, "")
	}
	if hub.RoomCount("drop_room") != 1 {
		t.Fatalf("DropOldest client should stay connected")
	}

	for i := 0; i < 5; i++ {
		hub.BroadcastLatest("drop_room", "k", 40*time.Millisecond, NewTextFrame([]byte("latest-val")))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	gotLatest := false
	for i := 0; i < 25; i++ {
		_, b, err := cDrop.Read(ctx)
		if err != nil {
			break
		}
		if string(b) == "latest-val" {
			gotLatest = true
			break
		}
	}
	if !gotLatest {
		t.Fatal("expected coalesced BroadcastLatest frame")
	}

	hub.Broadcast("drop_room", []byte("final-msg"), "")
	if n := hub.CloseRoom("drop_room", StatusNormalClosure, "done"); n != 1 {
		t.Fatalf("CloseRoom = %d, want 1", n)
	}
	sawFinal := false
	for {
		_, b, err := cDrop.Read(ctx)
		if err != nil {
			break
		}
		if string(b) == "final-msg" {
			sawFinal = true
		}
	}
	if !sawFinal {
		t.Fatal("expected final-msg to flush before CloseRoom closed connection")
	}
}

func TestHubSlowConsumerKicksWith1013AndShutdown(t *testing.T) {
	hub := New(Options{
		SendBuffer:       1,
		CompressMinBytes: -1,
		Ping:             -1,
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = hub.Accept(w, r, "strict", "", Handler{})
	}))
	defer srv.Close()

	c1 := dialTestWS(t, srv.URL, "/", nil)
	defer c1.CloseNow()

	deadline := time.Now().Add(time.Second)
	for hub.RoomCount("strict") != 1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}

	payload := bytes.Repeat([]byte("z"), 64*1024)
	for i := 0; i < 64 && hub.RoomCount("strict") == 1; i++ {
		hub.Broadcast("strict", payload, "")
	}
	deadline = time.Now().Add(2 * time.Second)
	for hub.Stats().DroppedSlow == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if hub.Stats().DroppedSlow == 0 {
		t.Fatalf("expected DroppedSlow > 0 on saturated slow consumer, stats=%+v", hub.Stats())
	}

	hub.Close()
	if hub.TotalClients() != 0 {
		t.Fatalf("expected 0 clients after Close(), got %d", hub.TotalClients())
	}

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/"
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := Dial(ctx, wsURL, nil); refusedWith(err) != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 after Close(), got %v", err)
	}
}

func TestHubZipBombProtection(t *testing.T) {
	hub := New(Options{
		MaxMessageBytes: 128,
		Ping:            -1,
	})
	defer hub.Close()

	var gotErr atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = hub.Accept(w, r, "zip", "", Handler{
			OnLeave: func(c *Client) {
				if c.closeCode == StatusMessageTooBig {
					gotErr.Store(true)
				}
			},
		})
	}))
	defer srv.Close()

	c1 := dialTestWS(t, srv.URL, "/", &DialOptions{Compression: true})
	defer c1.CloseNow()

	deadline := time.Now().Add(time.Second)
	for hub.RoomCount("zip") != 1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}

	bomb, ok := compressDeflate(bytes.Repeat([]byte("A"), 2048))
	if !ok {
		t.Fatal("expected bomb to compress")
	}
	wire := compileClientWireFrame(OpText, bomb, true, [4]byte{1, 2, 3, 4})
	_ = c1.writeRawFrame(wire)

	deadline = time.Now().Add(2 * time.Second)
	for !gotErr.Load() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !gotErr.Load() {
		t.Fatal("expected StatusMessageTooBig when decompressed payload exceeds limit")
	}
}

func TestServerRejectsForbiddenCloseCode(t *testing.T) {
	hub := New(Options{MaxRoomClients: 8})
	defer hub.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = hub.Accept(w, r, "r", "", Handler{})
	}))
	defer srv.Close()

	c1 := dialTestWS(t, srv.URL, "/", nil)
	defer c1.CloseNow()

	var badCode [2]byte
	binary.BigEndian.PutUint16(badCode[:], 1005)
	_ = c1.writeRawFrame(compileClientWireFrame(OpClose, badCode[:], false, [4]byte{1, 2, 3, 4}))

	_ = c1.conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	tmp := make([]byte, 128)
	n, err := c1.conn.Read(tmp)
	if err != nil && !errors.Is(err, io.EOF) {
		t.Fatalf("read server close frame: %v", err)
	}
	pf, _, needMore, perr := parseWireFrame(tmp[:n], false, 1024)
	if perr != nil || needMore || pf.op != OpClose || len(pf.payload) < 2 {
		t.Fatalf("expected close frame response, got op=%v needMore=%v err=%v len=%d", pf.op, needMore, perr, len(pf.payload))
	}
	gotCode := StatusCode(binary.BigEndian.Uint16(pf.payload[:2]))
	if gotCode != StatusProtocolError {
		t.Fatalf("close code = %d, want StatusProtocolError (1002)", gotCode)
	}
}

func TestServerClosesInvalidUTF8TextWith1007(t *testing.T) {
	mask := [4]byte{1, 2, 3, 4}
	invalid := []byte{0xf7, 0xbf, 0xbf, 0xbf}
	firstFragment := compileClientWireFrame(OpText, []byte("ok"), false, mask)
	firstFragment[0] &^= 0x80
	cases := []struct {
		name   string
		frames [][]byte
	}{
		{"single frame", [][]byte{compileClientWireFrame(OpText, invalid, false, mask)}},
		{"fragmented", [][]byte{
			firstFragment,
			compileClientWireFrame(OpContinuation, invalid, false, mask),
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hub := New(Options{})
			defer hub.Close()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = hub.Accept(w, r, "", "", Handler{OnMessage: func(*Client, []byte) {}})
			}))
			defer srv.Close()

			c := dialTestWS(t, srv.URL, "/", nil)
			defer c.CloseNow()
			for _, f := range tc.frames {
				if err := c.writeRawFrame(f); err != nil {
					t.Fatalf("write frame: %v", err)
				}
			}

			_ = c.conn.SetReadDeadline(time.Now().Add(2 * time.Second))
			tmp := make([]byte, 128)
			n, err := c.conn.Read(tmp)
			if err != nil && !errors.Is(err, io.EOF) {
				t.Fatalf("read server close frame: %v", err)
			}
			pf, _, needMore, perr := parseWireFrame(tmp[:n], false, 1024)
			if perr != nil || needMore || pf.op != OpClose || len(pf.payload) < 2 {
				t.Fatalf("expected close frame, got op=%v needMore=%v err=%v len=%d", pf.op, needMore, perr, len(pf.payload))
			}
			if got := StatusCode(binary.BigEndian.Uint16(pf.payload[:2])); got != StatusInvalidFramePayloadData {
				t.Fatalf("close code = %d, want StatusInvalidFramePayloadData (1007)", got)
			}
		})
	}
}

func TestInboundMessageStrictOrder(t *testing.T) {
	hub := New(Options{MaxRoomClients: 8, MaxMessagesPerSec: 10_000, Workers: 4})
	defer hub.Close()

	const count = 60
	var mu sync.Mutex
	var got []string
	done := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = hub.Accept(w, r, "r", "", Handler{
			OnMessage: func(_ *Client, data []byte) {
				time.Sleep(150 * time.Microsecond)
				mu.Lock()
				got = append(got, string(data))
				n := len(got)
				mu.Unlock()
				if n == count {
					close(done)
				}
			},
		})
	}))
	defer srv.Close()

	conn := dialTestWS(t, srv.URL, "/", nil)
	defer conn.CloseNow()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for i := 0; i < count; i++ {
		if err := conn.Write(ctx, OpText, []byte(fmt.Sprintf("m-%02d", i))); err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
	}

	select {
	case <-done:
	case <-ctx.Done():
		t.Fatalf("timeout waiting for %d ordered messages; got %d", count, len(got))
	}

	for i := 0; i < count; i++ {
		want := fmt.Sprintf("m-%02d", i)
		if got[i] != want {
			t.Fatalf("msg[%d] = %q, want %q", i, got[i], want)
		}
	}
}

func TestFinalMessageBeforeEOFAndDisconnect(t *testing.T) {
	hub := New(Options{MaxRoomClients: 8})
	defer hub.Close()

	received := make(chan string, 2)
	left := make(chan struct{}, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = hub.Accept(w, r, "r", "", Handler{
			OnMessage: func(_ *Client, data []byte) {
				received <- string(data)
			},
			OnLeave: func(_ *Client) {
				select {
				case left <- struct{}{}:
				default:
				}
			},
		})
	}))
	defer srv.Close()

	conn := dialTestWS(t, srv.URL, "/", nil)
	defer conn.CloseNow()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := conn.Write(ctx, OpText, []byte("final-payload")); err != nil {
		t.Fatalf("write final payload: %v", err)
	}
	if cw, ok := conn.conn.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
	} else {
		_ = conn.CloseNow()
	}

	select {
	case msg := <-received:
		if msg != "final-payload" {
			t.Fatalf("msg = %q, want final-payload", msg)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for final-payload before disconnect")
	}

	select {
	case <-left:
	case <-ctx.Done():
		t.Fatal("timed out waiting for OnLeave after EOF")
	}
}

func TestSlowClientFullBufferNoPanicAndRemainsReadable(t *testing.T) {
	hub := New(Options{
		MaxRoomClients:     8,
		SendBuffer:         512,
		MaxMessageBytes:    1024,
		WriteTimeout:       10 * time.Second,
		DisableCompression: true,
	})
	defer hub.Close()

	inbound := make(chan string, 4)
	joined := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = hub.Accept(w, r, "slow", "c-slow", Handler{
			OnJoin: func(_ *Client) {
				select {
				case joined <- struct{}{}:
				default:
				}
			},
			OnMessage: func(_ *Client, data []byte) {
				inbound <- string(data)
			},
		})
	}))
	defer srv.Close()

	conn := dialTestWS(t, srv.URL, "/", nil)
	defer conn.CloseNow()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	select {
	case <-joined:
	case <-ctx.Done():
		t.Fatal("timeout waiting for client join")
	}

	const burstCount = 256
	payload := bytes.Repeat([]byte("X"), 64*1024)
	for i := 0; i < burstCount; i++ {
		hub.BroadcastBinary("slow", payload, "")
	}

	time.Sleep(50 * time.Millisecond)

	for i := 0; i < burstCount; i++ {
		op, got, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("read burst frame %d/%d: %v (stats=%+v)", i, burstCount, err, hub.Stats())
		}
		if op != OpBinary || len(got) != len(payload) {
			t.Fatalf("burst frame %d = op=%v len=%d, want OpBinary len=%d", i, op, len(got), len(payload))
		}
	}

	if err := conn.Write(ctx, OpText, []byte("still-readable")); err != nil {
		t.Fatalf("write still-readable: %v", err)
	}
	select {
	case msg := <-inbound:
		if msg != "still-readable" {
			t.Fatalf("inbound = %q, want still-readable", msg)
		}
	case <-ctx.Done():
		t.Fatal("timeout waiting for still-readable after EPOLLOUT flush (read lost on epoll?)")
	}
}

func TestHubBroadcastLatestFuncBuildsOnceAtFlush(t *testing.T) {
	hub := New(Options{CompressMinBytes: -1, Ping: -1})
	defer hub.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = hub.AcceptWith(w, r, AcceptOptions{Room: "lazy_room"})
	}))
	defer srv.Close()

	conn := dialTestWS(t, srv.URL, "/", nil)
	defer conn.CloseNow()
	deadline := time.Now().Add(time.Second)
	for hub.RoomCount("lazy_room") != 1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}

	var builds atomic.Int32
	latest := "v0"
	var mu sync.Mutex
	for i := 1; i <= 5; i++ {
		mu.Lock()
		latest = fmt.Sprintf("v%d", i)
		mu.Unlock()
		hub.BroadcastLatestFunc("lazy_room", "k", 40*time.Millisecond, func() *Frame {
			builds.Add(1)
			mu.Lock()
			defer mu.Unlock()
			return NewTextFrame([]byte(latest))
		})
	}
	if n := builds.Load(); n != 0 {
		t.Fatalf("builder ran %d times before the flush, want 0", n)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, b, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read coalesced frame: %v", err)
	}
	if string(b) != "v5" {
		t.Fatalf("coalesced frame = %q, want v5", b)
	}
	if n := builds.Load(); n != 1 {
		t.Fatalf("builder ran %d times, want 1", n)
	}
}

func echoServer(t *testing.T, hub *Hub, tls bool) *httptest.Server {
	t.Helper()
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = hub.Accept(w, r, "", "", Handler{OnMessage: func(c *Client, msg []byte) { c.Send(msg) }})
	})
	srv := httptest.NewUnstartedServer(handler)
	if tls {
		srv.StartTLS()
	} else {
		srv.Start()
	}
	t.Cleanup(func() { hub.Close(); srv.Close() })
	return srv
}

func TestDialSpeaksTLSForWSS(t *testing.T) {
	srv := echoServer(t, New(Options{Ping: -1}), true)
	wssURL := "wss" + strings.TrimPrefix(srv.URL, "https") + "/"
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	var untrusted x509.UnknownAuthorityError
	if _, err := Dial(ctx, wssURL, nil); !errors.As(err, &untrusted) {
		t.Fatalf("dial with the system's roots = %v, want the test server's certificate refused", err)
	}

	c, err := Dial(ctx, wssURL, &DialOptions{TLSConfig: srv.Client().Transport.(*http.Transport).TLSClientConfig})
	if err != nil {
		t.Fatalf("dial trusting the test server: %v", err)
	}
	defer c.CloseNow()
	if err := c.Write(ctx, OpText, []byte("hello")); err != nil {
		t.Fatal(err)
	}
	if op, msg, err := c.Read(ctx); err != nil || op != OpText || string(msg) != "hello" {
		t.Fatalf("echo over wss = (%v, %q, %v), want hello", op, msg, err)
	}
}

func TestDialReadRefusesAMessageOverItsLimit(t *testing.T) {
	srv := echoServer(t, New(Options{Ping: -1, DisableCompression: true, MaxMessageBytes: 4096}), false)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	big := bytes.Repeat([]byte("a"), 2048)

	roomy := dialTestWS(t, srv.URL, "/", &DialOptions{MaxMessageBytes: 2048})
	defer roomy.CloseNow()
	if err := roomy.Write(ctx, OpText, big); err != nil {
		t.Fatal(err)
	}
	if _, msg, err := roomy.Read(ctx); err != nil || len(msg) != len(big) {
		t.Fatalf("a message at the limit: %d bytes, %v", len(msg), err)
	}

	tight := dialTestWS(t, srv.URL, "/", &DialOptions{MaxMessageBytes: 2047})
	defer tight.CloseNow()
	if err := tight.Write(ctx, OpText, big); err != nil {
		t.Fatal(err)
	}
	if _, msg, err := tight.Read(ctx); !errors.Is(err, errMessageTooBig) {
		t.Fatalf("a message over the limit: %d bytes, %v; want errMessageTooBig", len(msg), err)
	}
}

func TestOriginIsTheHostOrAnAllowedPattern(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	for _, c := range []struct {
		patterns []string
		origin   string
		allowed  bool
	}{
		{nil, "", true},
		{nil, "http://HOST", true},
		{nil, "https://elsewhere.example", false},
		{[]string{"*.example.com"}, "https://app.example.com", true},
		{[]string{"*.example.com"}, "https://example.com.evil.test", false},
		{[]string{"https://example.com"}, "https://example.com", true},
		{[]string{"*.example.com"}, "http://HOST", true},
	} {
		srv := echoServer(t, New(Options{Ping: -1, OriginPatterns: c.patterns}), false)
		h := http.Header{}
		if c.origin != "" {
			h.Set("Origin", strings.ReplaceAll(c.origin, "HOST", strings.TrimPrefix(srv.URL, "http://")))
		}
		conn, err := Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/", &DialOptions{HTTPHeader: h})
		if c.allowed && err != nil || !c.allowed && refusedWith(err) != http.StatusForbidden {
			t.Errorf("patterns %q, origin %q: err %v, allowed %v", c.patterns, c.origin, err, c.allowed)
		}
		if conn != nil {
			conn.CloseNow()
		}
	}
}

func upgradeRequest(host, origin string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Host = host
	r.Header.Set("Connection", "Upgrade")
	r.Header.Set("Upgrade", "websocket")
	r.Header.Set("Sec-WebSocket-Version", "13")
	r.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	if origin != "" {
		r.Header.Set("Origin", origin)
	}
	return r
}

func TestOriginBehindAProxyThatEndsTLS(t *testing.T) {
	hub := New(Options{Ping: -1})
	defer hub.Close()
	for _, c := range []struct {
		host, origin string
		allowed      bool
	}{
		{"example.com:443", "https://example.com", true},
		{"example.com", "https://example.com:443", true},
		{"example.com:443", "https://elsewhere.example", false},
	} {
		rec := httptest.NewRecorder()
		_ = hub.Accept(rec, upgradeRequest(c.host, c.origin), "", "", Handler{})
		if refused := rec.Code == http.StatusForbidden; refused == c.allowed {
			t.Errorf("host %q, origin %q: answered %d, allowed %v", c.host, c.origin, rec.Code, c.allowed)
		}
	}
}

func TestAcceptAnswersAConnectionItCannotTake(t *testing.T) {
	hub := New(Options{Ping: -1, MaxClientsPerIP: 1})
	defer hub.Close()
	for range 2 {
		rec := httptest.NewRecorder()
		err := hub.Accept(rec, upgradeRequest("example.com", ""), "", "", Handler{})
		if err == nil || rec.Code != http.StatusInternalServerError {
			t.Fatalf("a writer that can't hijack: err %v, answered %d; want an error and 500", err, rec.Code)
		}
	}
}

func TestDialReadTakesAPingInsideAMessageAtItsLimit(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	frame := func(b0 byte, payload []byte) []byte {
		if len(payload) < 126 {
			return append([]byte{b0, byte(len(payload))}, payload...)
		}
		return append([]byte{b0, 126, byte(len(payload) >> 8), byte(len(payload))}, payload...)
	}
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		req, err := http.ReadRequest(bufio.NewReader(conn))
		if err != nil {
			return
		}
		var out []byte
		out = append(out, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: "+computeAcceptKey(req.Header.Get("Sec-WebSocket-Key"))+"\r\n\r\n"...)
		out = append(out, frame(0x01, bytes.Repeat([]byte("a"), 2000))...)
		out = append(out, frame(0x89, bytes.Repeat([]byte("p"), 100))...)
		out = append(out, frame(0x80, bytes.Repeat([]byte("a"), 48))...)
		if _, err := conn.Write(out); err != nil {
			return
		}
		_, _ = io.Copy(io.Discard, conn)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	c, err := Dial(ctx, "ws://"+ln.Addr().String()+"/", &DialOptions{MaxMessageBytes: 2048})
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	if op, msg, err := c.Read(ctx); err != nil || op != OpText || len(msg) != 2048 {
		t.Fatalf("a 2048-byte message with a ping inside: op %v, %d bytes, %v", op, len(msg), err)
	}
}

func TestConnClosesWhileAnotherGoroutineReads(t *testing.T) {
	srv := echoServer(t, New(Options{Ping: -1}), false)
	c := dialTestWS(t, srv.URL, "/", nil)
	read := make(chan error, 1)
	go func() {
		_, _, err := c.Read(context.Background())
		read <- err
	}()
	if err := c.Close(StatusNormalClosure, ""); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-read:
		if err == nil {
			t.Fatal("Read returned a message after Close")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Read still waits after Close")
	}
}

type hijackWrapWriter struct {
	http.ResponseWriter
	onHijack func(net.Conn) net.Conn
}

func (w *hijackWrapWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err != nil {
		return nil, nil, err
	}
	if w.onHijack != nil {
		conn = w.onHijack(conn)
	}
	return conn, rw, nil
}

type hookConn struct {
	net.Conn
	afterFirstWrite func()
	onClose         func()
	firstWriteOnce  sync.Once
	closeOnce       sync.Once
}

func (c *hookConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	c.firstWriteOnce.Do(func() {
		if c.afterFirstWrite != nil {
			c.afterFirstWrite()
		}
	})
	return n, err
}

func (c *hookConn) Close() error {
	err := c.Conn.Close()
	c.closeOnce.Do(func() {
		if c.onClose != nil {
			c.onClose()
		}
	})
	return err
}

func readCloseCode(t *testing.T, c *Conn, timeout time.Duration) (StatusCode, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	op, payload, err := c.Read(ctx)
	if !errors.Is(err, io.EOF) || op != OpClose {
		return 0, fmt.Errorf("Read = (op=%v, payload=%x, err=%v), want (OpClose, _, io.EOF)", op, payload, err)
	}
	if len(payload) < 2 {
		return 0, fmt.Errorf("close frame payload len = %d, want >= 2", len(payload))
	}
	return StatusCode(binary.BigEndian.Uint16(payload[:2])), nil
}

func TestHubCloseWaitsForInFlightUpgradeCloseFrame(t *testing.T) {
	for _, tc := range []struct {
		name string
		room string
	}{
		{"roomed", "room-a"},
		{"unroomed", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hub := New(Options{Ping: -1, ShutdownTimeout: 2 * time.Second})
			defer hub.Close()

			wrote101 := make(chan struct{})
			unblockWrite := make(chan struct{})
			acceptDone := make(chan error, 1)

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hw := &hijackWrapWriter{
					ResponseWriter: w,
					onHijack: func(conn net.Conn) net.Conn {
						return &hookConn{
							Conn: conn,
							afterFirstWrite: func() {
								close(wrote101)
								<-unblockWrite
							},
						}
					},
				}
				acceptDone <- hub.Accept(hw, r, tc.room, "", Handler{})
			}))
			defer srv.Close()

			wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/"
			dialDone := make(chan struct {
				conn *Conn
				err  error
			}, 1)
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				c, err := Dial(ctx, wsURL, nil)
				dialDone <- struct {
					conn *Conn
					err  error
				}{c, err}
			}()

			select {
			case <-wrote101:
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for 101 write")
			}

			var clientConn *Conn
			select {
			case res := <-dialDone:
				if res.err != nil {
					t.Fatalf("dial failed after 101: %v", res.err)
				}
				clientConn = res.conn
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for client Dial to finish")
			}
			defer clientConn.CloseNow()

			hubClosed := make(chan struct{})
			go func() {
				hub.Close()
				close(hubClosed)
			}()

			select {
			case <-hubClosed:
				close(unblockWrite)
				t.Fatal("Hub.Close() returned while an upgraded client was still in flight without a close frame")
			case <-time.After(60 * time.Millisecond):
			}

			close(unblockWrite)

			select {
			case <-hubClosed:
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for Hub.Close() after unblocking upgrade")
			}

			if got := hub.TotalClients(); got != 0 {
				t.Fatalf("TotalClients after Hub.Close() = %d, want 0", got)
			}
			if got := hub.Stats().Rooms; got != 0 {
				t.Fatalf("Rooms after Hub.Close() = %d, want 0", got)
			}

			code, err := readCloseCode(t, clientConn, time.Second)
			if err != nil {
				t.Fatalf("upgraded client missed close frame: %v", err)
			}
			if code != StatusGoingAway {
				t.Fatalf("close code = %d, want StatusGoingAway (1001)", code)
			}

			select {
			case err := <-acceptDone:
				if !errors.Is(err, ErrClosed) {
					t.Fatalf("AcceptWith err = %v, want ErrClosed", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for AcceptWith to return")
			}
		})
	}
}

func TestHubCloseConcurrentAcceptStress(t *testing.T) {
	runPass := func(t *testing.T, useTLS bool, iterations int) {
		t.Helper()
		const numClients = 64

		for iter := 0; iter < iterations; iter++ {
			hub := New(Options{
				Ping:            -1,
				ShutdownTimeout: 3 * time.Second,
			})

			var joins, leaves atomic.Int32
			var entered atomic.Int32
			var handlerWG sync.WaitGroup
			var joinOrderErr atomic.Bool
			var joinedMap sync.Map

			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				handlerWG.Add(1)
				defer handlerWG.Done()
				entered.Add(1)
				room := r.URL.Query().Get("room")
				_ = hub.Accept(w, r, room, "", Handler{
					OnJoin: func(c *Client) {
						joins.Add(1)
						joinedMap.Store(c, true)
					},
					OnLeave: func(c *Client) {
						leaves.Add(1)
						if _, ok := joinedMap.Load(c); !ok {
							joinOrderErr.Store(true)
						}
					},
				})
			})

			srv := httptest.NewUnstartedServer(handler)
			if useTLS {
				srv.StartTLS()
			} else {
				srv.Start()
			}

			var dialOpts *DialOptions
			scheme := "ws"
			base := strings.TrimPrefix(srv.URL, "http")
			if useTLS {
				scheme = "wss"
				base = strings.TrimPrefix(srv.URL, "https")
				dialOpts = &DialOptions{
					TLSConfig: srv.Client().Transport.(*http.Transport).TLSClientConfig,
				}
			}

			start := make(chan struct{})
			type clientResult struct {
				upgraded bool
				conn     *Conn
				dialErr  error
			}
			results := make([]clientResult, numClients)
			var dialWG sync.WaitGroup

			for i := 0; i < numClients; i++ {
				dialWG.Add(1)
				go func(idx int) {
					defer dialWG.Done()
					room := ""
					if idx%2 == 0 {
						room = fmt.Sprintf("room-%d", idx%4)
					}
					wsURL := fmt.Sprintf("%s%s/?room=%s", scheme, base, room)
					<-start
					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					c, err := Dial(ctx, wsURL, dialOpts)
					results[idx] = clientResult{
						upgraded: err == nil,
						conn:     c,
						dialErr:  err,
					}
				}(i)
			}

			close(start)

			target := int32((iter % 5) * 8)
			waitUntil := time.Now().Add(500 * time.Millisecond)
			for entered.Load() < target && time.Now().Before(waitUntil) {
				time.Sleep(100 * time.Microsecond)
			}
			hub.Close()

			if got := hub.TotalClients(); got != 0 {
				t.Fatalf("iter %d: TotalClients after Hub.Close() = %d, want 0", iter, got)
			}
			if got := hub.Stats().Rooms; got != 0 {
				t.Fatalf("iter %d: Rooms after Hub.Close() = %d, want 0", iter, got)
			}

			dialWG.Wait()

			var upgradedCount, rejectedCount int
			for i, res := range results {
				if res.upgraded {
					upgradedCount++
					code, err := readCloseCode(t, res.conn, 2*time.Second)
					_ = res.conn.CloseNow()
					if err != nil {
						t.Fatalf("iter %d client %d (roomed=%v): missed close frame: %v", iter, i, i%2 == 0, err)
					}
					if code != StatusGoingAway {
						t.Fatalf("iter %d client %d (roomed=%v): close code = %d, want StatusGoingAway (1001)", iter, i, i%2 == 0, code)
					}
				} else {
					rejectedCount++
					if status := refusedWith(res.dialErr); status != http.StatusServiceUnavailable {
						t.Fatalf("iter %d client %d: unexpected non-503 rejection: %v", iter, i, res.dialErr)
					}
				}
			}

			handlerWG.Wait()
			srv.Close()

			if joins.Load() != leaves.Load() {
				t.Fatalf("iter %d: OnJoin (%d) != OnLeave (%d)", iter, joins.Load(), leaves.Load())
			}
			if joinOrderErr.Load() {
				t.Fatalf("iter %d: OnLeave ran before OnJoin", iter)
			}
			if upgradedCount+rejectedCount != numClients {
				t.Fatalf("iter %d: accounted %d/%d clients", iter, upgradedCount+rejectedCount, numClients)
			}
		}
	}

	t.Run("poller", func(t *testing.T) {
		runPass(t, false, 10)
	})
	t.Run("tls-fallback", func(t *testing.T) {
		runPass(t, true, 4)
	})
}

func TestHubCloseShutdownTimeoutWithStalledUpgrade(t *testing.T) {
	t.Run("stalled after 101 write", func(t *testing.T) {
		const timeout = 80 * time.Millisecond
		hub := New(Options{Ping: -1, ShutdownTimeout: timeout})

		stalled := make(chan struct{})
		release := make(chan struct{})
		connClosed := make(chan struct{})
		acceptDone := make(chan error, 1)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hw := &hijackWrapWriter{
				ResponseWriter: w,
				onHijack: func(conn net.Conn) net.Conn {
					return &hookConn{
						Conn: conn,
						afterFirstWrite: func() {
							close(stalled)
							<-release
						},
						onClose: func() {
							close(connClosed)
						},
					}
				},
			}
			acceptDone <- hub.Accept(hw, r, "stalled", "", Handler{})
		}))
		defer srv.Close()

		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/"
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		clientConn, err := Dial(ctx, wsURL, nil)
		if err != nil {
			t.Fatalf("dial failed: %v", err)
		}
		defer clientConn.CloseNow()

		select {
		case <-stalled:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for stalled upgrade")
		}

		start := time.Now()
		hub.Close()
		elapsed := time.Since(start)
		if elapsed < timeout/2 {
			t.Fatalf("Hub.Close() returned too early (%v), expected it to wait up to ShutdownTimeout (%v)", elapsed, timeout)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("Hub.Close() hung past ShutdownTimeout (%v): took %v", timeout, elapsed)
		}

		close(release)

		select {
		case err := <-acceptDone:
			if !errors.Is(err, ErrClosed) {
				t.Fatalf("AcceptWith after timeout = %v, want ErrClosed", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for stalled AcceptWith to exit")
		}

		select {
		case <-connClosed:
		case <-time.After(2 * time.Second):
			t.Fatal("hijacked connection was leaked instead of closed")
		}

		code, err := readCloseCode(t, clientConn, 2*time.Second)
		if err != nil {
			t.Fatalf("stalled client did not receive close frame after unblock: %v", err)
		}
		if code != StatusGoingAway {
			t.Fatalf("close code = %d, want StatusGoingAway (1001)", code)
		}

		if got := hub.TotalClients(); got != 0 {
			t.Fatalf("TotalClients after stalled AcceptWith exited = %d, want 0", got)
		}
	})

	t.Run("stalled inside hijack", func(t *testing.T) {
		const timeout = 80 * time.Millisecond
		hub := New(Options{Ping: -1, ShutdownTimeout: timeout})

		stalled := make(chan struct{})
		release := make(chan struct{})
		connClosed := make(chan struct{})
		acceptDone := make(chan error, 1)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hw := &hijackWrapWriter{
				ResponseWriter: w,
				onHijack: func(conn net.Conn) net.Conn {
					close(stalled)
					<-release
					return &hookConn{
						Conn: conn,
						onClose: func() {
							close(connClosed)
						},
					}
				},
			}
			acceptDone <- hub.Accept(hw, r, "", "", Handler{})
		}))
		defer srv.Close()

		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/"
		dialDone := make(chan struct {
			conn *Conn
			err  error
		}, 1)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			c, err := Dial(ctx, wsURL, nil)
			dialDone <- struct {
				conn *Conn
				err  error
			}{c, err}
		}()

		select {
		case <-stalled:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for hijack stall")
		}

		start := time.Now()
		hub.Close()
		elapsed := time.Since(start)
		if elapsed < timeout/2 {
			t.Fatalf("Hub.Close() returned too early (%v), expected it to wait up to ShutdownTimeout (%v)", elapsed, timeout)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("Hub.Close() hung past ShutdownTimeout (%v): took %v", timeout, elapsed)
		}

		close(release)

		select {
		case err := <-acceptDone:
			if !errors.Is(err, ErrClosed) {
				t.Fatalf("AcceptWith after hijack stall = %v, want ErrClosed", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for stalled AcceptWith to exit")
		}

		select {
		case <-connClosed:
		case <-time.After(2 * time.Second):
			t.Fatal("hijacked connection was leaked instead of closed")
		}

		select {
		case res := <-dialDone:
			if res.err != nil {
				t.Fatalf("dial failed: %v", res.err)
			}
			defer res.conn.CloseNow()
			code, err := readCloseCode(t, res.conn, 2*time.Second)
			if err != nil {
				t.Fatalf("client did not receive close frame: %v", err)
			}
			if code != StatusGoingAway {
				t.Fatalf("close code = %d, want StatusGoingAway (1001)", code)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for client dial")
		}

		if got := hub.TotalClients(); got != 0 {
			t.Fatalf("TotalClients after stalled AcceptWith exited = %d, want 0", got)
		}
	})
}

func TestHubCloseInsideOnJoinWithoutOnLeaveReturnsPromptly(t *testing.T) {
	const shutdownTimeout = 2 * time.Second
	hub := New(Options{
		Ping:            -1,
		ShutdownTimeout: shutdownTimeout,
	})
	defer hub.Close()

	elapsedCh := make(chan time.Duration, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = hub.Accept(w, r, "join-close", "", Handler{
			OnJoin: func(_ *Client) {
				start := time.Now()
				hub.Close()
				elapsedCh <- time.Since(start)
			},
		})
	}))
	defer srv.Close()

	conn := dialTestWS(t, srv.URL, "/", nil)
	defer conn.CloseNow()

	select {
	case elapsed := <-elapsedCh:
		if elapsed >= shutdownTimeout/2 {
			t.Fatalf("Hub.Close() inside OnJoin took %v (ShutdownTimeout=%v), want prompt return", elapsed, shutdownTimeout)
		}
	case <-time.After(shutdownTimeout + time.Second):
		t.Fatal("timed out waiting for Hub.Close() inside OnJoin")
	}

	if got := hub.TotalClients(); got != 0 {
		t.Fatalf("TotalClients after Hub.Close() = %d, want 0", got)
	}
	if got := hub.Stats().Rooms; got != 0 {
		t.Fatalf("Rooms after Hub.Close() = %d, want 0", got)
	}

	code, err := readCloseCode(t, conn, 2*time.Second)
	if err != nil {
		t.Fatalf("client did not receive close frame: %v", err)
	}
	if code != StatusGoingAway {
		t.Fatalf("close code = %d, want StatusGoingAway (1001)", code)
	}
}

func TestHubCloseAfterOnJoinPanic(t *testing.T) {
	const shutdownTimeout = 2 * time.Second
	hub := New(Options{
		Ping:            -1,
		ShutdownTimeout: shutdownTimeout,
	})
	defer hub.Close()

	panicked := make(chan any, 1)
	var leaves atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				panicked <- rec
			}
		}()
		_ = hub.Accept(w, r, "panic-room", "", Handler{
			OnJoin: func(_ *Client) {
				panic("boom in OnJoin")
			},
			OnLeave: func(_ *Client) {
				leaves.Add(1)
			},
		})
	}))
	defer srv.Close()

	conn := dialTestWS(t, srv.URL, "/", nil)
	defer conn.CloseNow()

	select {
	case <-panicked:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for OnJoin panic")
	}

	start := time.Now()
	hub.Close()
	elapsed := time.Since(start)
	if elapsed >= shutdownTimeout/2 {
		t.Fatalf("Hub.Close() after OnJoin panic took %v (ShutdownTimeout=%v), want prompt return", elapsed, shutdownTimeout)
	}

	if got := hub.TotalClients(); got != 0 {
		t.Fatalf("TotalClients after Hub.Close() = %d, want 0", got)
	}
	if got := hub.Stats().Rooms; got != 0 {
		t.Fatalf("Rooms after Hub.Close() = %d, want 0", got)
	}
	if got := leaves.Load(); got != 1 {
		t.Fatalf("OnLeave count = %d, want 1", got)
	}

	code, err := readCloseCode(t, conn, 2*time.Second)
	if err != nil {
		t.Fatalf("client did not receive close frame: %v", err)
	}
	if code != StatusGoingAway {
		t.Fatalf("close code = %d, want StatusGoingAway (1001)", code)
	}
}

func TestHubCloseAfterCloseRoomWithStalledWrites(t *testing.T) {
	const shutdownTimeout = 100 * time.Millisecond
	hub := New(Options{
		SendBuffer:         512,
		WriteTimeout:       10 * time.Second,
		DisableCompression: true,
		Ping:               -1,
		ShutdownTimeout:    shutdownTimeout,
	})
	defer hub.Close()

	joined := make(chan *Client, 1)
	var leaves atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = hub.Accept(w, r, "stalled-room", "", Handler{
			OnJoin: func(c *Client) {
				joined <- c
			},
			OnLeave: func(_ *Client) {
				leaves.Add(1)
			},
		})
	}))
	defer srv.Close()

	conn := dialTestWS(t, srv.URL, "/", nil)
	defer conn.CloseNow()

	var client *Client
	select {
	case client = <-joined:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for client join")
	}

	payload := bytes.Repeat([]byte("X"), 64*1024)
	stallDeadline := time.Now().Add(5 * time.Second)
	for client.writeSince.Load() == 0 && time.Now().Before(stallDeadline) {
		if !client.SendBinary(payload) {
			t.Fatal("SendBinary returned false before writes stalled")
		}
		time.Sleep(time.Millisecond)
	}
	if client.writeSince.Load() == 0 {
		t.Fatal("timed out waiting for socket writes to stall")
	}

	if n := hub.CloseRoom("stalled-room", StatusNormalClosure, "closing"); n != 1 {
		t.Fatalf("CloseRoom = %d, want 1", n)
	}
	client.mu.Lock()
	closing, closed := client.closing, client.closed
	client.mu.Unlock()
	if !closing || closed {
		t.Fatalf("expected client in closeAfterFlush state (closing=true, closed=false), got closing=%v closed=%v", closing, closed)
	}

	start := time.Now()
	hub.Close()
	elapsed := time.Since(start)
	if elapsed < shutdownTimeout/2 {
		t.Fatalf("Hub.Close() returned too early (%v), expected it to wait up to ShutdownTimeout (%v)", elapsed, shutdownTimeout)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("Hub.Close() hung past ShutdownTimeout (%v): took %v", shutdownTimeout, elapsed)
	}

	cleanupDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(cleanupDeadline) {
		if hub.TotalClients() == 0 && hub.Stats().Rooms == 0 && leaves.Load() == 1 && client.isClosed() {
			break
		}
		time.Sleep(time.Millisecond)
	}

	if got := hub.TotalClients(); got != 0 {
		t.Fatalf("TotalClients after Hub.Close() = %d, want 0", got)
	}
	if got := hub.Stats().Rooms; got != 0 {
		t.Fatalf("Rooms after Hub.Close() = %d, want 0", got)
	}
	if got := leaves.Load(); got != 1 {
		t.Fatalf("OnLeave count = %d, want 1", got)
	}
	if !client.isClosed() {
		t.Fatal("stalled client was not closed after ShutdownTimeout")
	}
}

func TestCloseRoomThenHubCloseDeliversQueuedMessages(t *testing.T) {
	const (
		numMsgs         = 200
		shutdownTimeout = 2 * time.Second
		wantCode        = StatusCode(4000)
		wantReason      = "bye"
	)
	hub := New(Options{
		SendBuffer:         512,
		DisableCompression: true,
		Ping:               -1,
		ShutdownTimeout:    shutdownTimeout,
	})
	defer hub.Close()

	joined := make(chan struct{}, 1)
	var leaves atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = hub.Accept(w, r, "drain-room", "", Handler{
			OnJoin: func(_ *Client) {
				joined <- struct{}{}
			},
			OnLeave: func(_ *Client) {
				leaves.Add(1)
			},
		})
	}))
	defer srv.Close()

	conn := dialTestWS(t, srv.URL, "/", nil)
	defer conn.CloseNow()

	select {
	case <-joined:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for client join")
	}

	type readResult struct {
		msgs   []string
		code   StatusCode
		reason string
		err    error
	}
	readDone := make(chan readResult, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var res readResult
		for {
			op, payload, err := conn.Read(ctx)
			if err != nil {
				if errors.Is(err, io.EOF) && op == OpClose {
					if len(payload) < 2 {
						res.err = fmt.Errorf("close frame payload len = %d, want >= 2", len(payload))
					} else {
						res.code = StatusCode(binary.BigEndian.Uint16(payload[:2]))
						res.reason = string(payload[2:])
					}
				} else {
					res.err = fmt.Errorf("Read = (op=%v, err=%v), want OpClose+EOF", op, err)
				}
				readDone <- res
				return
			}
			if op != OpText {
				res.err = fmt.Errorf("unexpected opcode %v", op)
				readDone <- res
				return
			}
			res.msgs = append(res.msgs, string(payload))
		}
	}()

	pad := strings.Repeat("a", 16*1024)
	wantMsgs := make([]string, numMsgs)
	for i := 0; i < numMsgs; i++ {
		msg := fmt.Sprintf("msg-%03d-%s", i, pad)
		wantMsgs[i] = msg
		if n := hub.Broadcast("drain-room", []byte(msg), ""); n != 1 {
			t.Fatalf("Broadcast %d = %d, want 1", i, n)
		}
	}

	if n := hub.CloseRoom("drain-room", wantCode, wantReason); n != 1 {
		t.Fatalf("CloseRoom = %d, want 1", n)
	}
	start := time.Now()
	hub.Close()
	if elapsed := time.Since(start); elapsed >= shutdownTimeout/2 {
		t.Fatalf("Hub.Close() took %v (ShutdownTimeout=%v), expected prompt drain", elapsed, shutdownTimeout)
	}

	var res readResult
	select {
	case res = <-readDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for reader")
	}
	if res.err != nil {
		t.Fatalf("reader error: %v (received %d/%d messages)", res.err, len(res.msgs), numMsgs)
	}
	if len(res.msgs) != numMsgs {
		t.Fatalf("received %d messages, want %d (close code=%d reason=%q)", len(res.msgs), numMsgs, res.code, res.reason)
	}
	for i, want := range wantMsgs {
		if res.msgs[i] != want {
			t.Fatalf("message %d mismatch", i)
		}
	}
	if res.code != wantCode {
		t.Fatalf("close code = %d, want %d", res.code, wantCode)
	}
	if res.reason != wantReason {
		t.Fatalf("close reason = %q, want %q", res.reason, wantReason)
	}
	if got := hub.TotalClients(); got != 0 {
		t.Fatalf("TotalClients after Hub.Close() = %d, want 0", got)
	}
	if got := hub.Stats().Rooms; got != 0 {
		t.Fatalf("Rooms after Hub.Close() = %d, want 0", got)
	}
	if got := leaves.Load(); got != 1 {
		t.Fatalf("OnLeave count = %d, want 1", got)
	}
}

func TestMaxClientsPerIP(t *testing.T) {
	serve := func(t *testing.T, limit int) (*Hub, *httptest.Server) {
		t.Helper()
		hub := New(Options{
			MaxClientsPerIP:    limit,
			DisableCompression: true,
			Ping:               -1,
			ClientIP: func(r *http.Request) string {
				if ip := r.Header.Get("X-Real-IP"); ip != "" {
					return ip
				}
				return "127.0.0.1"
			},
		})
		t.Cleanup(hub.Close)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = hub.Accept(w, r, "", "", Handler{})
		}))
		t.Cleanup(srv.Close)
		return hub, srv
	}
	dial := func(t *testing.T, srv *httptest.Server, ip string) (*Conn, error) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		h := http.Header{}
		h.Set("X-Real-IP", ip)
		return Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/", &DialOptions{HTTPHeader: h})
	}
	mustDial := func(t *testing.T, srv *httptest.Server, ip string) *Conn {
		t.Helper()
		c, err := dial(t, srv, ip)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close(StatusNormalClosure, "") })
		return c
	}

	t.Run("default", func(t *testing.T) {
		_, srv := serve(t, 0)
		for range 65 {
			mustDial(t, srv, "203.0.113.9")
		}
	})

	t.Run("custom", func(t *testing.T) {
		hub, srv := serve(t, 2)
		c1 := mustDial(t, srv, "203.0.113.9")
		mustDial(t, srv, "203.0.113.9")
		if _, err := dial(t, srv, "203.0.113.9"); refusedWith(err) != http.StatusTooManyRequests {
			t.Fatalf("third socket from one IP: %v", err)
		}
		mustDial(t, srv, "203.0.113.10")
		_ = c1.Close(StatusNormalClosure, "")
		deadline := time.Now().Add(2 * time.Second)
		for hub.TotalClients() != 2 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		mustDial(t, srv, "203.0.113.9")
	})

	t.Run("64", func(t *testing.T) {
		_, srv := serve(t, 64)
		for range 64 {
			mustDial(t, srv, "203.0.113.9")
		}
		if _, err := dial(t, srv, "203.0.113.9"); refusedWith(err) != http.StatusTooManyRequests {
			t.Fatalf("65th socket: %v", err)
		}
		mustDial(t, srv, "203.0.113.10")
	})
}
