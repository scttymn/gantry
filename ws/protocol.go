package ws

import (
	"bufio"
	"bytes"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/klauspost/compress/flate"
)

// StatusCode is why a connection closed, in its close frame (RFC 6455,
// 7.4.1).
type StatusCode uint16

const (
	StatusNormalClosure           StatusCode = 1000
	StatusGoingAway               StatusCode = 1001
	StatusProtocolError           StatusCode = 1002
	StatusUnsupportedData         StatusCode = 1003
	StatusInvalidFramePayloadData StatusCode = 1007
	StatusPolicyViolation         StatusCode = 1008
	StatusMessageTooBig           StatusCode = 1009
	StatusInternalError           StatusCode = 1011
	StatusTryAgainLater           StatusCode = 1013
)

// Opcode is what a frame carries (RFC 6455, 5.2).
type Opcode byte

const (
	OpContinuation Opcode = 0x0
	OpText         Opcode = 0x1
	OpBinary       Opcode = 0x2
	OpClose        Opcode = 0x8
	OpPing         Opcode = 0x9
	OpPong         Opcode = 0xA
)

const (
	wsGUID                 = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	defaultCompressMinSize = 512
	defaultMaxDecompBytes  = 4 << 20
)

var (
	errProtocol      = errors.New("ws: protocol error")
	errMessageTooBig = errors.New("ws: message too big")

	staticPingFrame = []byte{0x89, 0x00}
	deflateTail     = [4]byte{0x00, 0x00, 0xFF, 0xFF}
	deflateReadTail = [9]byte{0x00, 0x00, 0xFF, 0xFF, 0x01, 0x00, 0x00, 0xFF, 0xFF}

	flateWriterPool = sync.Pool{
		New: func() any {
			w, _ := flate.NewWriter(io.Discard, flate.BestSpeed)
			return w
		},
	}
	flateReaderPool sync.Pool
)

// Frame is a message compiled once to what's sent, plain and compressed,
// for any number of clients.
type Frame struct {
	op      Opcode
	payload []byte
	comp    []byte
	hasComp bool
	raw     []byte
	rawOnce sync.Once
	direct  []byte
}

// NewTextFrame is data as a text frame, compressed from 512 bytes.
func NewTextFrame(data []byte) *Frame {
	return NewFrame(OpText, data, defaultCompressMinSize)
}

// NewBinaryFrame is data as a binary frame, compressed from 512 bytes.
func NewBinaryFrame(data []byte) *Frame {
	return NewFrame(OpBinary, data, defaultCompressMinSize)
}

// NewJSONFrame is v as JSON in a text frame, compressed from 512 bytes.
func NewJSONFrame(v any) (*Frame, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return NewFrame(OpText, b, defaultCompressMinSize), nil
}

// NewFrame is a copy of data as an op frame, compressed for clients that
// asked when it's compressMinBytes or longer (never if that's 0 or less)
// and compressing makes it smaller.
func NewFrame(op Opcode, data []byte, compressMinBytes int) *Frame {
	cp := make([]byte, len(data))
	copy(cp, data)
	f := &Frame{op: op, payload: cp}
	if compressMinBytes > 0 && len(cp) >= compressMinBytes {
		if cPayload, ok := compressDeflate(cp); ok {
			f.comp = compileWireFrame(op, cPayload, true)
			f.hasComp = true
			return f
		}
	}
	f.raw = compileWireFrame(op, cp, false)
	return f
}

func newControlFrame(op Opcode, data []byte) *Frame {
	return &Frame{op: op, direct: data}
}

func (f *Frame) wireBytes(deflate bool) []byte {
	if f.direct != nil {
		return f.direct
	}
	if deflate && f.comp != nil {
		return f.comp
	}
	if !f.hasComp {
		return f.raw
	}
	f.rawOnce.Do(func() {
		f.raw = compileWireFrame(f.op, f.payload, false)
	})
	return f.raw
}

func compileWireFrame(op Opcode, payload []byte, compressed bool) []byte {
	n := len(payload)
	hdrLen := 2
	if n >= 126 && n <= 65535 {
		hdrLen = 4
	} else if n > 65535 {
		hdrLen = 10
	}
	out := make([]byte, hdrLen+n)
	b0 := byte(0x80) | (byte(op) & 0x0F)
	if compressed {
		b0 |= 0x40
	}
	out[0] = b0
	switch {
	case n < 126:
		out[1] = byte(n)
	case n <= 65535:
		out[1] = 126
		binary.BigEndian.PutUint16(out[2:4], uint16(n))
	default:
		out[1] = 127
		binary.BigEndian.PutUint64(out[2:10], uint64(n))
	}
	copy(out[hdrLen:], payload)
	return out
}

func compileClientWireFrame(op Opcode, payload []byte, compressed bool, mask [4]byte) []byte {
	n := len(payload)
	hdrLen := 2
	if n >= 126 && n <= 65535 {
		hdrLen = 4
	} else if n > 65535 {
		hdrLen = 10
	}
	out := make([]byte, hdrLen+4+n)
	b0 := byte(0x80) | (byte(op) & 0x0F)
	if compressed {
		b0 |= 0x40
	}
	out[0] = b0
	switch {
	case n < 126:
		out[1] = 0x80 | byte(n)
	case n <= 65535:
		out[1] = 0x80 | 126
		binary.BigEndian.PutUint16(out[2:4], uint16(n))
	default:
		out[1] = 0x80 | 127
		binary.BigEndian.PutUint64(out[2:10], uint64(n))
	}
	copy(out[hdrLen:hdrLen+4], mask[:])
	dst := out[hdrLen+4:]
	copy(dst, payload)
	xorMask(dst, mask)
	return out
}

func isValidWireCloseCode(code StatusCode) bool {
	return (code >= 1000 && code <= 1003) || (code >= 1007 && code <= 1014) || (code >= 3000 && code <= 4999)
}

func compileCloseFrame(code StatusCode, reason string) []byte {
	if code == 0 {
		return []byte{0x88, 0x00}
	}
	if !isValidWireCloseCode(code) {
		code = StatusNormalClosure
		reason = ""
	}
	rb := []byte(reason)
	if len(rb) > 123 {
		rb = rb[:123]
		for len(rb) > 0 && !utf8.Valid(rb) {
			rb = rb[:len(rb)-1]
		}
	}
	out := make([]byte, 4+len(rb))
	out[0] = 0x80 | byte(OpClose)
	out[1] = byte(2 + len(rb))
	binary.BigEndian.PutUint16(out[2:4], uint16(code))
	copy(out[4:], rb)
	return out
}

func compressDeflate(payload []byte) ([]byte, bool) {
	var buf bytes.Buffer
	buf.Grow(len(payload)/2 + 16)
	zw := flateWriterPool.Get().(*flate.Writer)
	zw.Reset(&buf)
	if _, err := zw.Write(payload); err != nil {
		zw.Reset(io.Discard)
		flateWriterPool.Put(zw)
		return nil, false
	}
	if err := zw.Flush(); err != nil {
		zw.Reset(io.Discard)
		flateWriterPool.Put(zw)
		return nil, false
	}
	zw.Reset(io.Discard)
	flateWriterPool.Put(zw)
	b := buf.Bytes()
	if len(b) < 4 || !bytes.Equal(b[len(b)-4:], deflateTail[:]) {
		return nil, false
	}
	b = b[:len(b)-4]
	if len(b) >= len(payload) {
		return nil, false
	}
	out := make([]byte, len(b))
	copy(out, b)
	return out, true
}

func decompressDeflate(payload []byte, maxBytes int64) ([]byte, error) {
	if maxBytes <= 0 {
		maxBytes = defaultMaxDecompBytes
	}
	r := multiByteReader{a: payload, b: deflateReadTail[:]}
	var zr io.ReadCloser
	if v := flateReaderPool.Get(); v != nil {
		zr = v.(io.ReadCloser)
		if err := zr.(flate.Resetter).Reset(&r, nil); err != nil {
			zr.Close()
			zr = flate.NewReader(&r)
		}
	} else {
		zr = flate.NewReader(&r)
	}
	defer flateReaderPool.Put(zr)

	out := bytes.NewBuffer(make([]byte, 0, min(len(payload)*2+32, int(maxBytes))))
	lr := io.LimitReader(zr, maxBytes+1)
	if _, err := out.ReadFrom(lr); err != nil {
		return nil, errProtocol
	}
	if int64(out.Len()) > maxBytes {
		return nil, errMessageTooBig
	}
	res := make([]byte, out.Len())
	copy(res, out.Bytes())
	return res, nil
}

type multiByteReader struct {
	a, b []byte
	pos  int
}

func (m *multiByteReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	total := 0
	if m.pos < len(m.a) {
		n := copy(p, m.a[m.pos:])
		m.pos += n
		total += n
		if total == len(p) {
			return total, nil
		}
	}
	bPos := m.pos - len(m.a)
	if bPos < len(m.b) {
		n := copy(p[total:], m.b[bPos:])
		m.pos += n
		total += n
		return total, nil
	}
	if total == 0 {
		return 0, io.EOF
	}
	return total, nil
}

type parsedFrame struct {
	fin        bool
	rsv1       bool
	rsv23      bool
	op         Opcode
	masked     bool
	payload    []byte
	headerLen  int
	payloadLen int64
}

func parseWireFrame(buf []byte, requireMask bool, maxPayload int64) (parsedFrame, int, bool, error) {
	if len(buf) < 2 {
		return parsedFrame{}, 0, true, nil
	}
	b0, b1 := buf[0], buf[1]
	f := parsedFrame{
		fin:    (b0 & 0x80) != 0,
		rsv1:   (b0 & 0x40) != 0,
		rsv23:  (b0 & 0x30) != 0,
		op:     Opcode(b0 & 0x0F),
		masked: (b1 & 0x80) != 0,
	}
	if f.rsv23 {
		return f, 0, false, errProtocol
	}
	if requireMask && !f.masked {
		return f, 0, false, errProtocol
	}
	if !requireMask && f.masked {
		return f, 0, false, errProtocol
	}

	isControl := (f.op & 0x08) != 0
	if isControl && !f.fin {
		return f, 0, false, errProtocol
	}

	hdrLen := 2
	plen := int64(b1 & 0x7F)
	switch plen {
	case 126:
		if isControl {
			return f, 0, false, errProtocol
		}
		if len(buf) < 4 {
			return f, 0, true, nil
		}
		plen = int64(binary.BigEndian.Uint16(buf[2:4]))
		hdrLen = 4
	case 127:
		if isControl {
			return f, 0, false, errProtocol
		}
		if len(buf) < 10 {
			return f, 0, true, nil
		}
		u := binary.BigEndian.Uint64(buf[2:10])
		if (u & (1 << 63)) != 0 {
			return f, 0, false, errProtocol
		}
		if u > uint64(maxPayload) && maxPayload > 0 {
			return f, 0, false, errMessageTooBig
		}
		plen = int64(u)
		hdrLen = 10
	}
	if isControl && plen > 125 {
		return f, 0, false, errProtocol
	}
	if maxPayload > 0 && plen > maxPayload {
		return f, 0, false, errMessageTooBig
	}

	var mask [4]byte
	if f.masked {
		if len(buf) < hdrLen+4 {
			return f, 0, true, nil
		}
		copy(mask[:], buf[hdrLen:hdrLen+4])
		hdrLen += 4
	}
	total := hdrLen + int(plen)
	if len(buf) < total {
		return f, 0, true, nil
	}
	f.headerLen = hdrLen
	f.payloadLen = plen
	payload := make([]byte, int(plen))
	copy(payload, buf[hdrLen:total])
	if f.masked {
		xorMask(payload, mask)
	}
	f.payload = payload
	return f, total, false, nil
}

func xorMask(b []byte, mask [4]byte) {
	if len(b) == 0 {
		return
	}
	m32 := uint32(mask[0])<<24 | uint32(mask[1])<<16 | uint32(mask[2])<<8 | uint32(mask[3])
	_ = m32
	i := 0
	for ; i+4 <= len(b); i += 4 {
		b[i] ^= mask[0]
		b[i+1] ^= mask[1]
		b[i+2] ^= mask[2]
		b[i+3] ^= mask[3]
	}
	for ; i < len(b); i++ {
		b[i] ^= mask[i&3]
	}
}

func computeAcceptKey(key string) string {
	h := sha1.New()
	_, _ = io.WriteString(h, key)
	_, _ = io.WriteString(h, wsGUID)
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

func hasToken(values []string, token string) bool {
	for _, v := range values {
		for _, part := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return true
			}
		}
	}
	return false
}

func clientOffersDeflate(h http.Header) bool {
	for _, v := range h.Values("Sec-WebSocket-Extensions") {
		for _, ext := range strings.Split(v, ",") {
			name, _, _ := strings.Cut(ext, ";")
			if strings.EqualFold(strings.TrimSpace(name), "permessage-deflate") {
				return true
			}
		}
	}
	return false
}

func checkOrigin(r *http.Request, patterns []string) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	originHost := normalizeOriginHost(u.Scheme, u.Host)
	if originHost == requestHost(r.Host) {
		return true
	}
	for _, pat := range patterns {
		p := strings.TrimSpace(pat)
		if p == "*" {
			return true
		}
		if strings.HasPrefix(p, "https://") || strings.HasPrefix(p, "http://") {
			if pu, err := url.Parse(p); err == nil {
				p = normalizeOriginHost(pu.Scheme, pu.Host)
			}
		}
		if matchHostPattern(originHost, strings.ToLower(p)) {
			return true
		}
	}
	return false
}

func normalizeOriginHost(scheme, host string) string {
	h := strings.ToLower(strings.TrimSpace(host))
	if strings.EqualFold(scheme, "https") {
		h = strings.TrimSuffix(h, ":443")
	} else if strings.EqualFold(scheme, "http") {
		h = strings.TrimSuffix(h, ":80")
	}
	return h
}

func requestHost(host string) string {
	h := strings.ToLower(strings.TrimSpace(host))
	if strings.HasSuffix(h, ":443") {
		return strings.TrimSuffix(h, ":443")
	}
	return strings.TrimSuffix(h, ":80")
}

func matchHostPattern(host, pattern string) bool {
	if pattern == "*" {
		return true
	}
	if strings.HasPrefix(pattern, "*.") {
		suffix := pattern[1:]
		return len(host) > len(suffix) && strings.HasSuffix(host, suffix)
	}
	return host == pattern || strings.Split(host, ":")[0] == pattern
}

func upgradeHTTP(w http.ResponseWriter, r *http.Request, originPatterns []string, allowDeflate bool) (net.Conn, []byte, bool, error) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return nil, nil, false, errProtocol
	}
	if !hasToken(r.Header.Values("Connection"), "upgrade") || !hasToken(r.Header.Values("Upgrade"), "websocket") {
		http.Error(w, "upgrade required", http.StatusUpgradeRequired)
		return nil, nil, false, errProtocol
	}
	if strings.TrimSpace(r.Header.Get("Sec-WebSocket-Version")) != "13" {
		w.Header().Set("Sec-WebSocket-Version", "13")
		http.Error(w, "unsupported websocket version", http.StatusUpgradeRequired)
		return nil, nil, false, errProtocol
	}
	key := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key"))
	decoded, err := base64.StdEncoding.DecodeString(key)
	if err != nil || len(decoded) != 16 {
		http.Error(w, "bad websocket key", http.StatusBadRequest)
		return nil, nil, false, errProtocol
	}
	if !checkOrigin(r, originPatterns) {
		http.Error(w, "origin not allowed", http.StatusForbidden)
		return nil, nil, false, errProtocol
	}

	deflate := allowDeflate && clientOffersDeflate(r.Header)
	rc := http.NewResponseController(w)
	conn, rw, err := rc.Hijack()
	if err != nil {
		http.Error(w, "this connection can't be upgraded", http.StatusInternalServerError)
		return nil, nil, false, err
	}

	var buffered []byte
	if rw != nil && rw.Reader != nil {
		if n := rw.Reader.Buffered(); n > 0 {
			buffered = make([]byte, n)
			_, _ = io.ReadFull(rw.Reader, buffered)
		}
	}

	accept := computeAcceptKey(key)
	var resp strings.Builder
	resp.Grow(192)
	resp.WriteString("HTTP/1.1 101 Switching Protocols\r\n")
	resp.WriteString("Upgrade: websocket\r\n")
	resp.WriteString("Connection: Upgrade\r\n")
	resp.WriteString("Sec-WebSocket-Accept: ")
	resp.WriteString(accept)
	resp.WriteString("\r\n")
	if deflate {
		resp.WriteString("Sec-WebSocket-Extensions: permessage-deflate; server_no_context_takeover; client_no_context_takeover\r\n")
	}
	resp.WriteString("\r\n")

	if _, err := io.WriteString(conn, resp.String()); err != nil {
		_ = conn.Close()
		return nil, nil, false, err
	}
	return conn, buffered, deflate, nil
}

func readExactConn(r *bufio.Reader, n int) ([]byte, error) {
	b := make([]byte, n)
	_, err := io.ReadFull(r, b)
	return b, err
}
