package ws

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// DialOptions are Dial's settings; each zero value takes its default.
type DialOptions struct {
	// headers the handshake sends too: Origin, Cookie
	HTTPHeader http.Header
	// Compression asks the server for permessage-deflate.
	Compression bool
	// the TLS settings for wss: the system's roots
	TLSConfig *tls.Config
	// the largest message Read takes: 4 MiB
	MaxMessageBytes int64
}

// Conn is a client's connection, from Dial. Read and Write may run at
// once.
type Conn struct {
	conn    net.Conn
	br      *bufio.Reader
	deflate bool
	maxMsg  int64
	wmu     sync.Mutex
	rmu     sync.Mutex
	fragOp  Opcode
	fragCmp bool
	fragBuf []byte
	closed  atomic.Bool
}

// DialError is a handshake the server refused, with its status.
type DialError struct {
	StatusCode int
	Message    string
}

// Error says the status.
func (e *DialError) Error() string {
	return fmt.Sprintf("ws: handshake failed with status %d: %s", e.StatusCode, e.Message)
}

// Dial connects to a WebSocket server at a ws:// or wss:// URL, with ctx
// bounding the handshake. A server that refuses is a *DialError.
func Dial(ctx context.Context, rawURL string, opts *DialOptions) (*Conn, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	scheme := "http"
	switch strings.ToLower(u.Scheme) {
	case "ws":
		scheme = "http"
	case "wss":
		scheme = "https"
	case "http", "https":
		scheme = strings.ToLower(u.Scheme)
	default:
		return nil, fmt.Errorf("ws: unsupported scheme %q", u.Scheme)
	}
	httpURL := *u
	httpURL.Scheme = scheme

	var keyBytes [16]byte
	if _, err := rand.Read(keyBytes[:]); err != nil {
		return nil, err
	}
	key := base64.StdEncoding.EncodeToString(keyBytes[:])

	hostPort := u.Host
	if u.Port() == "" {
		hostPort = net.JoinHostPort(u.Hostname(), map[string]string{"http": "80", "https": "443"}[scheme])
	}

	var nc net.Conn
	if scheme == "https" {
		dialer := tls.Dialer{}
		if opts != nil {
			dialer.Config = opts.TLSConfig
		}
		nc, err = dialer.DialContext(ctx, "tcp", hostPort)
	} else {
		var dialer net.Dialer
		nc, err = dialer.DialContext(ctx, "tcp", hostPort)
	}
	if err != nil {
		return nil, err
	}

	reqPath := u.RequestURI()
	var req strings.Builder
	req.WriteString("GET " + reqPath + " HTTP/1.1\r\n")
	req.WriteString("Host: " + u.Host + "\r\n")
	req.WriteString("Upgrade: websocket\r\n")
	req.WriteString("Connection: Upgrade\r\n")
	req.WriteString("Sec-WebSocket-Key: " + key + "\r\n")
	req.WriteString("Sec-WebSocket-Version: 13\r\n")
	if opts != nil && opts.Compression {
		req.WriteString("Sec-WebSocket-Extensions: permessage-deflate; client_no_context_takeover\r\n")
	}
	if opts != nil && opts.HTTPHeader != nil {
		for k, vals := range opts.HTTPHeader {
			for _, v := range vals {
				req.WriteString(k + ": " + v + "\r\n")
			}
		}
	}
	req.WriteString("\r\n")

	if deadline, ok := ctx.Deadline(); ok {
		_ = nc.SetDeadline(deadline)
	}
	if _, err := io.WriteString(nc, req.String()); err != nil {
		_ = nc.Close()
		return nil, err
	}

	br := bufio.NewReader(nc)
	httpReq, _ := http.NewRequest(http.MethodGet, httpURL.String(), nil)
	resp, err := http.ReadResponse(br, httpReq)
	if err != nil {
		_ = nc.Close()
		return nil, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		_ = nc.Close()
		_ = resp.Body.Close()
		return nil, &DialError{StatusCode: resp.StatusCode, Message: resp.Status}
	}
	_ = resp.Body.Close()
	_ = nc.SetDeadline(time.Time{})
	if resp.Header.Get("Sec-WebSocket-Accept") != computeAcceptKey(key) {
		_ = nc.Close()
		return nil, errProtocol
	}

	maxMsg := int64(defaultMaxDecompBytes)
	if opts != nil && opts.MaxMessageBytes > 0 {
		maxMsg = opts.MaxMessageBytes
	}
	return &Conn{
		conn:    nc,
		br:      br,
		deflate: clientOffersDeflate(resp.Header),
		maxMsg:  maxMsg,
	}, nil
}

// Write sends data as one op message, by ctx's deadline.
func (c *Conn) Write(ctx context.Context, op Opcode, data []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if c.closed.Load() {
		return net.ErrClosed
	}
	var mask [4]byte
	_, _ = rand.Read(mask[:])
	payload := data
	compressed := false
	if c.deflate && (op == OpText || op == OpBinary) && len(data) >= defaultCompressMinSize {
		if comp, ok := compressDeflate(data); ok {
			payload = comp
			compressed = true
		}
	}
	wire := compileClientWireFrame(op, payload, compressed, mask)
	if deadline, ok := ctx.Deadline(); ok {
		_ = c.conn.SetWriteDeadline(deadline)
		defer func() { _ = c.conn.SetWriteDeadline(time.Time{}) }()
	}
	_, err := c.conn.Write(wire)
	return err
}

func (c *Conn) writeRawFrame(wire []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if c.closed.Load() {
		return net.ErrClosed
	}
	_, err := c.conn.Write(wire)
	return err
}

// Read is the next message, by ctx's deadline, answering pings on the way.
// A close frame is OpClose, its payload and io.EOF.
func (c *Conn) Read(ctx context.Context) (Opcode, []byte, error) {
	c.rmu.Lock()
	defer c.rmu.Unlock()
	if c.closed.Load() {
		return 0, nil, net.ErrClosed
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = c.conn.SetReadDeadline(deadline)
		defer func() { _ = c.conn.SetReadDeadline(time.Time{}) }()
	}
	for {
		hdr, err := readExactConn(c.br, 2)
		if err != nil {
			return 0, nil, err
		}
		b0, b1 := hdr[0], hdr[1]
		fin := (b0 & 0x80) != 0
		rsv1 := (b0 & 0x40) != 0
		op := Opcode(b0 & 0x0F)
		masked := (b1 & 0x80) != 0
		plen := int64(b1 & 0x7F)
		switch plen {
		case 126:
			ext, err := readExactConn(c.br, 2)
			if err != nil {
				return 0, nil, err
			}
			plen = int64(binary.BigEndian.Uint16(ext))
		case 127:
			ext, err := readExactConn(c.br, 8)
			if err != nil {
				return 0, nil, err
			}
			plen = int64(binary.BigEndian.Uint64(ext))
		}
		if plen < 0 || plen > c.maxMsg || op == OpContinuation && int64(len(c.fragBuf))+plen > c.maxMsg {
			return 0, nil, errMessageTooBig
		}
		var mask [4]byte
		if masked {
			m, err := readExactConn(c.br, 4)
			if err != nil {
				return 0, nil, err
			}
			copy(mask[:], m)
		}
		payload, err := readExactConn(c.br, int(plen))
		if err != nil {
			return 0, nil, err
		}
		if masked {
			xorMask(payload, mask)
		}

		switch op {
		case OpPing:
			_ = c.Write(ctx, OpPong, payload)
			continue
		case OpPong:
			continue
		case OpClose:
			return OpClose, payload, io.EOF
		case OpContinuation:
			c.fragBuf = append(c.fragBuf, payload...)
			if !fin {
				continue
			}
			full := append([]byte(nil), c.fragBuf...)
			fop := c.fragOp
			fcmp := c.fragCmp
			c.fragOp = 0
			c.fragCmp = false
			c.fragBuf = nil
			if fcmp {
				full, err = decompressDeflate(full, c.maxMsg)
				if err != nil {
					return 0, nil, err
				}
			}
			return fop, full, nil
		default:
			if !fin {
				c.fragOp = op
				c.fragCmp = rsv1
				c.fragBuf = append(c.fragBuf[:0], payload...)
				continue
			}
			if rsv1 {
				payload, err = decompressDeflate(payload, c.maxMsg)
				if err != nil {
					return 0, nil, err
				}
			}
			return op, payload, nil
		}
	}
}

// Close sends a close frame with code and reason, and closes the
// connection.
func (c *Conn) Close(code StatusCode, reason string) error {
	c.wmu.Lock()
	if c.closed.Swap(true) {
		c.wmu.Unlock()
		return nil
	}
	var mask [4]byte
	_, _ = rand.Read(mask[:])
	rb := []byte(reason)
	if len(rb) > 123 {
		rb = rb[:123]
	}
	payload := make([]byte, 2+len(rb))
	binary.BigEndian.PutUint16(payload[:2], uint16(code))
	copy(payload[2:], rb)
	wire := compileClientWireFrame(OpClose, payload, false, mask)
	_ = c.conn.SetWriteDeadline(time.Now().Add(200 * time.Millisecond))
	_, _ = c.conn.Write(wire)
	err := c.conn.Close()
	c.wmu.Unlock()
	return err
}

// CloseNow closes the connection without a close frame.
func (c *Conn) CloseNow() error {
	c.wmu.Lock()
	if c.closed.Swap(true) {
		c.wmu.Unlock()
		return nil
	}
	err := c.conn.Close()
	c.wmu.Unlock()
	return err
}
