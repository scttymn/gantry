package ws

import (
	"context"
	"encoding/binary"
	"io"
	"testing"
	"time"
)

func readServerOpcode(c *Conn, timeout time.Duration) (Opcode, error) {
	_ = c.conn.SetReadDeadline(time.Now().Add(timeout))
	defer c.conn.SetReadDeadline(time.Time{})
	hdr := make([]byte, 2)
	if _, err := io.ReadFull(c.br, hdr); err != nil {
		return 0, err
	}
	op := Opcode(hdr[0] & 0x0F)
	n := int(hdr[1] & 0x7F)
	switch n {
	case 126:
		ext := make([]byte, 2)
		if _, err := io.ReadFull(c.br, ext); err != nil {
			return 0, err
		}
		n = int(binary.BigEndian.Uint16(ext))
	case 127:
		ext := make([]byte, 8)
		if _, err := io.ReadFull(c.br, ext); err != nil {
			return 0, err
		}
		n = int(binary.BigEndian.Uint64(ext))
	}
	if n > 0 {
		if _, err := io.CopyN(io.Discard, c.br, int64(n)); err != nil {
			return 0, err
		}
	}
	return op, nil
}

func waitForPing(c *Conn, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		op, err := readServerOpcode(c, time.Until(deadline))
		if err != nil {
			return err
		}
		if op == OpPing {
			return nil
		}
	}
	return io.ErrUnexpectedEOF
}

func TestShortPingSendsFramesNearTheInterval(t *testing.T) {
	for _, ping := range []time.Duration{200 * time.Millisecond, 700 * time.Millisecond} {
		t.Run(ping.String(), func(t *testing.T) {
			srv := echoServer(t, New(Options{Ping: ping, PongTimeout: 5 * time.Second}), false)
			c := dialTestWS(t, srv.URL, "/", nil)
			defer c.CloseNow()

			start := time.Now()
			limit := ping + time.Second
			if err := waitForPing(c, limit); err != nil {
				t.Fatalf("Ping=%s: no ping frame on the wire within %s (elapsed %s): %v", ping, limit, time.Since(start), err)
			}
			if elapsed := time.Since(start); elapsed > limit {
				t.Fatalf("Ping=%s: first ping at %s, want within %s", ping, elapsed, limit)
			}
		})
	}
}

func TestDisabledPingSendsNoFrames(t *testing.T) {
	srv := echoServer(t, New(Options{Ping: -1}), false)
	c := dialTestWS(t, srv.URL, "/", nil)
	defer c.CloseNow()

	wait := 800 * time.Millisecond
	op, err := readServerOpcode(c, wait)
	if err == nil && op == OpPing {
		t.Fatal("Ping=-1 sent a ping frame")
	}
}

func TestPingsRepeatNearTheIntervalAfterPong(t *testing.T) {
	ping := 250 * time.Millisecond
	srv := echoServer(t, New(Options{Ping: ping, PongTimeout: 5 * time.Second}), false)
	c := dialTestWS(t, srv.URL, "/", nil)
	defer c.CloseNow()

	limit := ping + time.Second
	if err := waitForPing(c, limit); err != nil {
		t.Fatalf("first ping: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := c.Write(ctx, OpPong, nil); err != nil {
		t.Fatalf("pong: %v", err)
	}

	start := time.Now()
	if err := waitForPing(c, limit); err != nil {
		t.Fatalf("Ping=%s: no second ping within %s (elapsed %s): %v", ping, limit, time.Since(start), err)
	}
}
