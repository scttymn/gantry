package ws

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

// Client is one socket.
type Client struct {
	// AcceptOptions.ClientID, or a random one
	ID string
	// the room it was accepted into; Rooms has every room it's in now
	Room string

	hub         *Hub
	ip          string
	conn        net.Conn
	fd          int
	handler     Handler
	deflate     bool
	dropOldest  bool
	maxMsgBytes int64
	rateLimit   int
	rateTokens  float64
	rateLastNs  int64
	wheelBucket int

	lastRecvNs atomic.Int64
	pingSentNs atomic.Int64

	rdMu      sync.Mutex
	readStash []byte
	fragOp    Opcode
	fragComp  bool
	fragBuf   bytes.Buffer

	cbMu sync.Mutex

	wrMu       sync.Mutex
	pending    []byte
	writeSince atomic.Int64

	mu             sync.Mutex
	rooms          []string
	ring           []*Frame
	head           int
	count          int
	writeScheduled bool
	closing        bool
	closed         bool
	closeCode      StatusCode
	closeReason    string

	closeOnce sync.Once
	wgOnce    sync.Once
}

// IP is the address MaxClientsPerIP counts the client under.
func (c *Client) IP() string {
	return c.ip
}

// Rooms are the rooms the client is in.
func (c *Client) Rooms() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, len(c.rooms))
	copy(out, c.rooms)
	return out
}

// Join puts the client in room too: ErrRoomFull at the hub's
// MaxRoomClients, ErrClosed once the hub is.
func (c *Client) Join(room string) error {
	return c.hub.joinRoom(c, room, 0)
}

// Leave takes the client out of room.
func (c *Client) Leave(room string) {
	c.hub.leaveRoom(c, room)
}

// Send queues data as text for the client, and says whether it did: not
// once the client is closing, nor when it's SendBuffer frames behind, which
// closes it (1013) unless DropOldest.
func (c *Client) Send(data []byte) bool {
	return c.SendFrame(NewFrame(OpText, data, c.hub.o.CompressMinBytes))
}

// SendBinary is Send for binary data.
func (c *Client) SendBinary(data []byte) bool {
	return c.SendFrame(NewFrame(OpBinary, data, c.hub.o.CompressMinBytes))
}

// SendJSON is Send for v as JSON; its error is the encoding's.
func (c *Client) SendJSON(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	c.Send(b)
	return nil
}

// SendFrame is Send for a frame made once, as for many clients.
func (c *Client) SendFrame(f *Frame) bool {
	if f == nil {
		return false
	}
	return c.enqueue(f, true)
}

func (c *Client) enqueue(f *Frame, allowDrop bool) bool {
	c.mu.Lock()
	if c.closed || c.closing {
		c.mu.Unlock()
		return false
	}
	capRing := len(c.ring)
	if c.count >= capRing {
		if allowDrop && c.dropOldest && capRing > 0 {
			c.ring[c.head] = f
			c.head = (c.head + 1) % capRing
			c.hub.stats.droppedOldest.Add(1)
			needSchedule := !c.writeScheduled
			if needSchedule {
				c.writeScheduled = true
			}
			c.mu.Unlock()
			if needSchedule {
				c.hub.scheduleWrite(c)
			}
			return true
		}
		c.closing = true
		c.closeCode = StatusTryAgainLater
		c.closeReason = "slow consumer"
		c.mu.Unlock()
		c.hub.stats.droppedSlow.Add(1)
		go c.finalizeClose(StatusTryAgainLater, "slow consumer", true)
		return false
	}
	idx := (c.head + c.count) % capRing
	c.ring[idx] = f
	c.count++
	needSchedule := !c.writeScheduled
	if needSchedule {
		c.writeScheduled = true
	}
	c.mu.Unlock()
	if needSchedule {
		c.hub.scheduleWrite(c)
	}
	return true
}

// Close closes the client with code (1000 if 0) and reason, dropping what's
// queued for it.
func (c *Client) Close(code StatusCode, reason string) {
	if code == 0 {
		code = StatusNormalClosure
	}
	c.kick(code, reason)
}

func (c *Client) closeAfterFlush(code StatusCode, reason string) {
	if code == 0 {
		code = StatusNormalClosure
	}
	f := newControlFrame(OpClose, compileCloseFrame(code, reason))
	c.mu.Lock()
	if c.closed || c.closing {
		c.mu.Unlock()
		return
	}
	c.closing = true
	c.closeCode = code
	c.closeReason = reason
	capRing := len(c.ring)
	if c.count < capRing {
		idx := (c.head + c.count) % capRing
		c.ring[idx] = f
		c.count++
		needSchedule := !c.writeScheduled
		if needSchedule {
			c.writeScheduled = true
		}
		c.mu.Unlock()
		if needSchedule {
			c.hub.scheduleWrite(c)
		}
		return
	}
	c.mu.Unlock()
	go c.finalizeClose(code, reason, true)
}

func (c *Client) kick(code StatusCode, reason string) {
	c.mu.Lock()
	if c.closed || c.closing {
		c.mu.Unlock()
		return
	}
	c.closing = true
	c.closeCode = code
	c.closeReason = reason
	c.mu.Unlock()
	go c.finalizeClose(code, reason, true)
}

func (c *Client) finalizeClose(code StatusCode, reason string, sendCloseFrame bool) {
	c.closeOnce.Do(func() {
		c.mu.Lock()
		c.closed = true
		c.closing = true
		if c.closeCode == 0 {
			c.closeCode = code
			c.closeReason = reason
		}
		c.count = 0
		for i := range c.ring {
			c.ring[i] = nil
		}
		c.mu.Unlock()

		c.hub.removeClientFromAllRooms(c)
		c.hub.wheelRemove(c)

		c.rdMu.Lock()
		c.wrMu.Lock()
		if c.fd >= 0 {
			c.hub.removeFD(c.fd)
			if c.hub.poller != nil {
				c.hub.poller.Remove(c.fd)
			}
		}
		if sendCloseFrame && code != 0 {
			cf := compileCloseFrame(code, reason)
			if c.fd >= 0 && len(c.pending) == 0 {
				_, _, _ = writeFD(c.fd, cf)
			} else if c.fd < 0 && len(c.pending) == 0 {
				_ = c.conn.SetWriteDeadline(time.Now().Add(200 * time.Millisecond))
				_, _ = c.conn.Write(cf)
			}
		}
		c.pending = nil
		_ = c.conn.Close()
		c.wrMu.Unlock()
		c.rdMu.Unlock()

		c.hub.releaseClientQuota(c)
		if c.handler.OnLeave != nil {
			c.cbMu.Lock()
			c.handler.OnLeave(c)
			c.cbMu.Unlock()
		}
		c.wgOnce.Do(func() {
			c.hub.clientDone()
		})
	})
}

func (c *Client) isClosed() bool {
	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	return closed
}

func (c *Client) flushWrites() {
	if c.fd < 0 {
		c.flushConnWrites()
		return
	}
	c.wrMu.Lock()
	defer c.wrMu.Unlock()

	for {
		if len(c.pending) > 0 {
			n, wouldBlock, err := writeFD(c.fd, c.pending)
			if n < 0 {
				n = 0
			}
			if n > 0 {
				c.hub.stats.bytesOut.Add(int64(n))
				c.pending = c.pending[n:]
			}
			if len(c.pending) > 0 {
				if err == nil && (wouldBlock || n > 0) {
					if c.writeSince.Load() == 0 {
						c.writeSince.Store(time.Now().UnixNano())
					}
					c.mu.Lock()
					c.writeScheduled = false
					closed := c.closed
					c.mu.Unlock()
					if !closed && c.hub.poller != nil {
						if armErr := c.hub.poller.ArmWrite(c.fd); armErr != nil {
							go c.finalizeClose(StatusGoingAway, "write closed", false)
						}
					}
					return
				}
				c.mu.Lock()
				c.writeScheduled = false
				c.mu.Unlock()
				go c.finalizeClose(StatusGoingAway, "write error", false)
				return
			}
			c.writeSince.Store(0)
		}

		c.mu.Lock()
		if c.closed {
			c.writeScheduled = false
			c.mu.Unlock()
			return
		}
		if c.count == 0 {
			c.writeScheduled = false
			c.mu.Unlock()
			return
		}
		var batchBuf [8]*Frame
		batch := batchBuf[:0]
		for len(batch) < cap(batch) && c.count > 0 {
			f := c.ring[c.head]
			c.ring[c.head] = nil
			c.head = (c.head + 1) % len(c.ring)
			c.count--
			if f != nil {
				batch = append(batch, f)
			}
		}
		c.mu.Unlock()

		for idx, f := range batch {
			wire := f.wireBytes(c.deflate)
			n, wouldBlock, err := writeFD(c.fd, wire)
			if n < 0 {
				n = 0
			}
			if n > 0 {
				c.hub.stats.bytesOut.Add(int64(n))
			}
			if n < len(wire) {
				if err == nil && (wouldBlock || n > 0) {
					if idx+1 < len(batch) {
						remSize := len(wire) - n
						for _, rest := range batch[idx+1:] {
							remSize += len(rest.wireBytes(c.deflate))
						}
						rem := make([]byte, 0, remSize)
						rem = append(rem, wire[n:]...)
						for _, rest := range batch[idx+1:] {
							rem = append(rem, rest.wireBytes(c.deflate)...)
						}
						c.pending = rem
					} else {
						c.pending = wire[n:]
					}
					c.writeSince.Store(time.Now().UnixNano())
					c.mu.Lock()
					c.writeScheduled = false
					closed := c.closed
					c.mu.Unlock()
					if !closed && c.hub.poller != nil {
						if armErr := c.hub.poller.ArmWrite(c.fd); armErr != nil {
							go c.finalizeClose(StatusGoingAway, "write closed", false)
						}
					}
					return
				}
				c.mu.Lock()
				c.writeScheduled = false
				c.mu.Unlock()
				go c.finalizeClose(StatusGoingAway, "write error", false)
				return
			}
			c.hub.stats.messagesOut.Add(1)
			if f.op == OpClose {
				c.mu.Lock()
				code, reason := c.closeCode, c.closeReason
				c.mu.Unlock()
				go c.finalizeClose(code, reason, false)
				return
			}
		}
	}
}

func (c *Client) flushConnWrites() {
	c.wrMu.Lock()
	defer c.wrMu.Unlock()

	for {
		c.mu.Lock()
		if c.closed || c.count == 0 {
			c.writeScheduled = false
			c.mu.Unlock()
			return
		}
		f := c.ring[c.head]
		c.ring[c.head] = nil
		c.head = (c.head + 1) % len(c.ring)
		c.count--
		c.mu.Unlock()

		if f == nil {
			continue
		}
		wire := f.wireBytes(c.deflate)
		_ = c.conn.SetWriteDeadline(time.Now().Add(c.hub.o.WriteTimeout))
		n, err := c.conn.Write(wire)
		if n > 0 {
			c.hub.stats.bytesOut.Add(int64(n))
		}
		if err != nil {
			c.mu.Lock()
			c.writeScheduled = false
			c.mu.Unlock()
			go c.finalizeClose(StatusGoingAway, "write timeout", false)
			return
		}
		c.hub.stats.messagesOut.Add(1)
		if f.op == OpClose {
			c.mu.Lock()
			code, reason := c.closeCode, c.closeReason
			c.mu.Unlock()
			go c.finalizeClose(code, reason, false)
			return
		}
	}
}

func (c *Client) onReadable() {
	c.rdMu.Lock()
	if c.isClosed() {
		c.rdMu.Unlock()
		return
	}

	tmpPtr := c.hub.readBufPool.Get().(*[]byte)
	tmp := *tmpPtr
	defer c.hub.readBufPool.Put(tmpPtr)

	buf := c.readStash
	c.readStash = nil

	var msgs []inboundMsg
	var closeCode StatusCode
	var closeReason string
	var needSendClose bool
	var shouldClose bool

	for {
		n, wouldBlock, err := readFD(c.fd, tmp)
		if n > 0 {
			c.lastRecvNs.Store(time.Now().UnixNano())
			c.pingSentNs.Store(0)
			if len(buf) == 0 {
				buf = append([]byte(nil), tmp[:n]...)
			} else {
				buf = append(buf, tmp[:n]...)
			}
			var action readAction
			buf, action = c.consumeBuffer(buf, &msgs)
			if action.close {
				shouldClose = true
				closeCode = action.code
				closeReason = action.reason
				needSendClose = action.sendClose
				break
			}
		}
		if err != nil {
			shouldClose = true
			closeCode = StatusGoingAway
			break
		}
		if wouldBlock {
			break
		}
		if n == 0 {
			shouldClose = true
			closeCode = StatusNormalClosure
			break
		}
		if n < len(tmp) {
			break
		}
		if len(buf) > int(c.maxMsgBytes)+16 {
			shouldClose = true
			closeCode = StatusMessageTooBig
			needSendClose = true
			break
		}
	}

	if !shouldClose && len(buf) > 0 {
		c.readStash = buf
	}
	c.rdMu.Unlock()

	if len(msgs) > 0 && (c.handler.OnMessage != nil || c.handler.OnBinary != nil) {
		c.cbMu.Lock()
		for _, m := range msgs {
			c.dispatchInbound(m)
		}
		c.cbMu.Unlock()
	}

	if !shouldClose && c.hub.poller != nil {
		c.rdMu.Lock()
		if !c.isClosed() {
			if err := c.hub.poller.ArmRead(c.fd); err != nil {
				shouldClose = true
				closeCode = StatusGoingAway
			}
		}
		c.rdMu.Unlock()
	}

	if shouldClose {
		c.finalizeClose(closeCode, closeReason, needSendClose)
	}
}

func (c *Client) runFallbackReader(initial []byte) {
	if len(initial) > 0 {
		c.rdMu.Lock()
		c.readStash = initial
		c.rdMu.Unlock()
	}
	tmp := make([]byte, 4096)
	for {
		c.rdMu.Lock()
		if len(c.readStash) > 0 {
			var msgs []inboundMsg
			buf, action := c.consumeBuffer(c.readStash, &msgs)
			c.readStash = nil
			if !action.close && len(buf) > 0 {
				c.readStash = buf
			}
			c.rdMu.Unlock()
			if len(msgs) > 0 && (c.handler.OnMessage != nil || c.handler.OnBinary != nil) {
				c.cbMu.Lock()
				for _, m := range msgs {
					c.dispatchInbound(m)
				}
				c.cbMu.Unlock()
			}
			if action.close {
				c.finalizeClose(action.code, action.reason, action.sendClose)
				return
			}
		} else {
			c.rdMu.Unlock()
		}

		n, err := c.conn.Read(tmp)
		if n > 0 {
			c.lastRecvNs.Store(time.Now().UnixNano())
			c.pingSentNs.Store(0)
			c.rdMu.Lock()
			buf := append(c.readStash, tmp[:n]...)
			var msgs []inboundMsg
			buf, action := c.consumeBuffer(buf, &msgs)
			if !action.close && len(buf) > 0 {
				c.readStash = buf
			} else {
				c.readStash = nil
			}
			c.rdMu.Unlock()
			if len(msgs) > 0 && (c.handler.OnMessage != nil || c.handler.OnBinary != nil) {
				c.cbMu.Lock()
				for _, m := range msgs {
					c.dispatchInbound(m)
				}
				c.cbMu.Unlock()
			}
			if action.close {
				c.finalizeClose(action.code, action.reason, action.sendClose)
				return
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				c.finalizeClose(StatusNormalClosure, "", false)
			} else {
				c.finalizeClose(StatusGoingAway, "", false)
			}
			return
		}
	}
}

func (c *Client) dispatchInbound(m inboundMsg) {
	if m.op == OpBinary {
		if c.handler.OnBinary != nil {
			c.handler.OnBinary(c, m.data)
		} else if c.handler.OnMessage != nil {
			c.handler.OnMessage(c, m.data)
		}
	} else if c.handler.OnMessage != nil {
		c.handler.OnMessage(c, m.data)
	}
}

type inboundMsg struct {
	op   Opcode
	data []byte
}

type readAction struct {
	close     bool
	sendClose bool
	code      StatusCode
	reason    string
}

func (c *Client) parseInitialBuffer(buf []byte) ([]inboundMsg, readAction) {
	if len(buf) == 0 {
		return nil, readAction{}
	}
	c.rdMu.Lock()
	if c.isClosed() {
		c.rdMu.Unlock()
		return nil, readAction{}
	}
	var msgs []inboundMsg
	rem, action := c.consumeBuffer(buf, &msgs)
	if !action.close && len(rem) > 0 {
		c.readStash = rem
	}
	c.rdMu.Unlock()
	return msgs, action
}

func (c *Client) dispatchInitialMessages(msgs []inboundMsg) {
	if len(msgs) > 0 && (c.handler.OnMessage != nil || c.handler.OnBinary != nil) {
		for _, m := range msgs {
			c.dispatchInbound(m)
		}
	}
}

func (c *Client) consumeBuffer(buf []byte, msgs *[]inboundMsg) ([]byte, readAction) {
	for len(buf) > 0 {
		pf, consumed, needMore, err := parseWireFrame(buf, true, c.maxMsgBytes)
		if err != nil {
			code := StatusProtocolError
			if errors.Is(err, errMessageTooBig) {
				code = StatusMessageTooBig
			}
			return nil, readAction{close: true, sendClose: true, code: code}
		}
		if needMore {
			break
		}
		buf = buf[consumed:]

		switch pf.op {
		case OpClose:
			if len(pf.payload) == 1 {
				return nil, readAction{close: true, sendClose: true, code: StatusProtocolError}
			}
			code := StatusNormalClosure
			reason := ""
			if len(pf.payload) >= 2 {
				code = StatusCode(binary.BigEndian.Uint16(pf.payload[:2]))
				reason = string(pf.payload[2:])
				if !isValidWireCloseCode(code) || !utf8.ValidString(reason) {
					return nil, readAction{close: true, sendClose: true, code: StatusProtocolError}
				}
			}
			return nil, readAction{close: true, sendClose: true, code: code, reason: reason}
		case OpPing:
			pong := newControlFrame(OpPong, compileWireFrame(OpPong, pf.payload, false))
			c.enqueue(pong, false)
			continue
		case OpPong:
			c.pingSentNs.Store(0)
			continue
		case OpText, OpBinary, OpContinuation:
			if pf.rsv1 && (!c.deflate || pf.op == OpContinuation) {
				return nil, readAction{close: true, sendClose: true, code: StatusProtocolError}
			}
			if pf.op == OpContinuation {
				if c.fragOp == 0 {
					return nil, readAction{close: true, sendClose: true, code: StatusProtocolError}
				}
				if int64(c.fragBuf.Len()+len(pf.payload)) > c.maxMsgBytes {
					return nil, readAction{close: true, sendClose: true, code: StatusMessageTooBig}
				}
				c.fragBuf.Write(pf.payload)
				if !pf.fin {
					continue
				}
				raw := append([]byte(nil), c.fragBuf.Bytes()...)
				op := c.fragOp
				comp := c.fragComp
				c.fragOp = 0
				c.fragComp = false
				c.fragBuf.Reset()
				if comp {
					dec, decErr := decompressDeflate(raw, c.maxMsgBytes)
					if decErr != nil {
						code := StatusProtocolError
						if errors.Is(decErr, errMessageTooBig) {
							code = StatusMessageTooBig
						}
						return nil, readAction{close: true, sendClose: true, code: code}
					}
					raw = dec
				}
				if op == OpText && !utf8.Valid(raw) {
					return nil, readAction{close: true, sendClose: true, code: StatusInvalidFramePayloadData}
				}
				if !c.allowInboundMsg() {
					return nil, readAction{close: true, sendClose: true, code: StatusPolicyViolation, reason: "rate limit"}
				}
				c.hub.stats.messagesIn.Add(1)
				*msgs = append(*msgs, inboundMsg{op: op, data: raw})
				continue
			}

			if c.fragOp != 0 {
				return nil, readAction{close: true, sendClose: true, code: StatusProtocolError}
			}
			if !pf.fin {
				c.fragOp = pf.op
				c.fragComp = pf.rsv1
				c.fragBuf.Reset()
				c.fragBuf.Write(pf.payload)
				continue
			}

			raw := pf.payload
			if pf.rsv1 {
				dec, decErr := decompressDeflate(raw, c.maxMsgBytes)
				if decErr != nil {
					code := StatusProtocolError
					if errors.Is(decErr, errMessageTooBig) {
						code = StatusMessageTooBig
					}
					return nil, readAction{close: true, sendClose: true, code: code}
				}
				raw = dec
			}
			if pf.op == OpText && !utf8.Valid(raw) {
				return nil, readAction{close: true, sendClose: true, code: StatusInvalidFramePayloadData}
			}
			if !c.allowInboundMsg() {
				return nil, readAction{close: true, sendClose: true, code: StatusPolicyViolation, reason: "rate limit"}
			}
			c.hub.stats.messagesIn.Add(1)
			*msgs = append(*msgs, inboundMsg{op: pf.op, data: raw})
		default:
			return nil, readAction{close: true, sendClose: true, code: StatusProtocolError}
		}
	}
	if len(buf) == 0 {
		return nil, readAction{}
	}
	rem := make([]byte, len(buf))
	copy(rem, buf)
	return rem, readAction{}
}

func (c *Client) allowInboundMsg() bool {
	if c.rateLimit <= 0 {
		return true
	}
	now := time.Now().UnixNano()
	if c.rateLastNs == 0 {
		c.rateLastNs = now
		c.rateTokens = float64(c.rateLimit) - 1
		return true
	}
	elapsed := float64(now-c.rateLastNs) / float64(time.Second)
	c.rateLastNs = now
	c.rateTokens += elapsed * float64(c.rateLimit)
	maxCap := float64(c.rateLimit)
	if c.rateTokens > maxCap {
		c.rateTokens = maxCap
	}
	if c.rateTokens < 1 {
		return false
	}
	c.rateTokens -= 1
	return true
}

func newClientID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	const hexDigits = "0123456789abcdef"
	var out [12]byte
	for i, v := range b {
		out[i*2] = hexDigits[v>>4]
		out[i*2+1] = hexDigits[v&0x0F]
	}
	return string(out[:])
}
