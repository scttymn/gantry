// Package ws is the app's WebSocket server: sockets in rooms, a message
// sent to a room compiled once for all of them, and pushes of the latest
// state coalesced to one per interval.
//
//	hub := ws.New(ws.Options{ClientIP: web.ClientIP, MaxClientsPerIP: 64})
//	server.RegisterOnShutdown(hub.Close)
//	rt.Handle("GET /rooms/{code}/socket", func(w http.ResponseWriter, r *http.Request) error {
//		_ = hub.Accept(w, r, "room:"+r.PathValue("code"), "", ws.Handler{
//			OnMessage: func(c *ws.Client, msg []byte) { hub.Broadcast(c.Room, msg, c.ID) },
//		})
//		return nil
//	})
//	hub.BroadcastLatest("room:"+code, "board", time.Second, frame)
//
// The last line sends the room the latest board at most once a second,
// however often it changes.
//
// Mount the socket on the Router. Handler's middleware leaves the upgrade
// alone, and Proxies records the visitor's address, so ClientIP: web.ClientIP
// is the address a trusted proxy named (CF-Connecting-IP behind Cloudflare).
// A mux that skips Router.Handler never runs Proxies, and web.ClientIP is
// then the proxy's own address.
//
// On Linux, macOS and FreeBSD one poller (epoll, kqueue) watches every plain
// TCP socket and a few workers read and write them, so a socket costs no
// goroutine; a socket elsewhere, or over TLS the server ends itself, has a
// reader of its own. A client that falls
// SendBuffer frames behind is closed, or with DropOldest loses its oldest
// frame. Rooms and coalescing are in this process's memory; a gantry app is
// one process.
package ws

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultMaxMessageBytes int64 = 16 << 10
	readOnlyMaxBytes       int64 = 1024
	defaultSendBuffer            = 16
	defaultMaxClients            = 100_000
	defaultPing                  = 30 * time.Second
	defaultPongTimeout           = 10 * time.Second
	defaultWriteTimeout          = 5 * time.Second
	defaultShutdownTimeout       = 5 * time.Second
	roomShards                   = 64
	wheelBuckets                 = 30
	maxWheelScan                 = time.Second
	minWheelTick                 = 10 * time.Millisecond
	wheelChecksPerTimeout        = 4
)

// The errors AcceptWith and Client.Join return when a limit or Close turns
// a client away.
var (
	ErrClosed   = errors.New("ws: hub closed")
	ErrRoomFull = errors.New("ws: room full")
	ErrHubFull  = errors.New("ws: hub full")
	ErrIPFull   = errors.New("ws: ip connection limit reached")
)

// Options are a hub's settings; each zero value takes its default.
type Options struct {
	// the largest message a client may send: 16 KiB (1 KiB for a client
	// with neither OnMessage nor OnBinary)
	MaxMessageBytes int64
	// messages a second a client may send before it's closed: no limit
	MaxMessagesPerSec int
	// frames queued for a client before it's too slow to keep: 16
	SendBuffer int
	// sockets the hub holds: 100,000; negative for no limit
	MaxClients int
	// sockets one address may hold: no limit when 0. 64 is typical behind
	// a proxy. ClientIP names the address.
	MaxClientsPerIP int
	// ClientIP is the address MaxClientsPerIP counts a request under: the
	// peer's when nil. Behind a proxy, as a deployed app is, every peer is
	// the proxy: pass web.ClientIP, and mount the socket on the Router so
	// Proxies has recorded the visitor's address.
	ClientIP func(*http.Request) string
	// clients a room holds: no limit
	MaxRoomClients int
	// how long a client may be quiet before it's pinged: 30 s; negative for
	// no pings
	Ping time.Duration
	// how long a pinged client has to answer: 10 s
	PongTimeout time.Duration
	// how long a write may wait on a client before it's closed: 5 s
	WriteTimeout time.Duration
	// how long Close waits for clients to go: 5 s
	ShutdownTimeout time.Duration
	// goroutines reading sockets, and as many writing them: 4 a CPU
	Workers int
	// the smallest message compressed for a client that asked
	// (permessage-deflate): 512 bytes; negative for none
	CompressMinBytes int
	// DisableCompression turns permessage-deflate down for every client.
	DisableCompression bool
	// DropOldest drops a slow client's oldest queued frame, rather than the
	// client: for clients that only need the latest state.
	DropOldest bool
	// OriginPatterns are the browser origins allowed besides the request's
	// own host, by host: "app.example.com", "*.example.com", or "*" for
	// any; a URL's scheme is ignored. A request without an Origin (not a
	// browser's) is allowed.
	OriginPatterns []string
}

// Handler is what a client's events run. A client's run one at a time, on
// the hub's workers, so one that blocks holds a worker: enqueue a job for
// slow work.
type Handler struct {
	// once the client is in its room
	OnJoin func(c *Client)
	// each text message, and each binary one when OnBinary is nil
	OnMessage func(c *Client, msg []byte)
	// each binary message
	OnBinary func(c *Client, msg []byte)
	// once the client has gone, however it went
	OnLeave func(c *Client)
}

// AcceptOptions are one client's settings; each zero value takes the hub's.
// A negative MaxRoomClients is no limit for its room.
type AcceptOptions struct {
	// the room the client joins: none if ""
	Room string
	// the client's ID, for SendTo and DisconnectPrefix: random if ""
	ClientID          string
	MaxRoomClients    int
	DropOldest        bool
	MaxMessageBytes   int64
	MaxMessagesPerSec int
	Handler           Handler
}

// Stats are the hub's counts: its clients and rooms now, and the rest since
// New.
type Stats struct {
	Clients     int64
	Rooms       int64
	MessagesIn  int64
	MessagesOut int64
	BytesOut    int64
	// clients closed for falling SendBuffer frames behind
	DroppedSlow int64
	// frames DropOldest dropped
	DroppedOldest int64
	// upgrades a limit refused
	RejectedLimit int64
}

type hubStatsAtomic struct {
	clients       atomic.Int64
	rooms         atomic.Int64
	messagesIn    atomic.Int64
	messagesOut   atomic.Int64
	bytesOut      atomic.Int64
	droppedSlow   atomic.Int64
	droppedOldest atomic.Int64
	rejectedLimit atomic.Int64
}

type roomState struct {
	clients []*Client
	index   map[*Client]int
}

type roomShard struct {
	mu    sync.RWMutex
	rooms map[string]*roomState
}

type workQueue struct {
	mu     sync.Mutex
	cond   *sync.Cond
	items  []*Client
	head   int
	closed bool
}

func newWorkQueue() *workQueue {
	q := &workQueue{}
	q.cond = sync.NewCond(&q.mu)
	return q
}

func (q *workQueue) push(c *Client) {
	q.mu.Lock()
	if !q.closed {
		q.items = append(q.items, c)
		q.cond.Signal()
	}
	q.mu.Unlock()
}

func (q *workQueue) pop() (*Client, bool) {
	q.mu.Lock()
	for q.head >= len(q.items) && !q.closed {
		q.cond.Wait()
	}
	if q.head >= len(q.items) && q.closed {
		q.mu.Unlock()
		return nil, false
	}
	c := q.items[q.head]
	q.items[q.head] = nil
	q.head++
	if q.head > 64 && q.head*2 >= len(q.items) {
		n := copy(q.items, q.items[q.head:])
		q.items = q.items[:n]
		q.head = 0
	}
	q.mu.Unlock()
	return c, true
}

func (q *workQueue) close() {
	q.mu.Lock()
	q.closed = true
	q.cond.Broadcast()
	q.mu.Unlock()
}

type coalesceEntry struct {
	build func() *Frame
	timer *time.Timer
}

// Hub is the app's sockets and the rooms they're in.
type Hub struct {
	o           Options
	shards      [roomShards]roomShard
	stats       hubStatsAtomic
	nextCID     atomic.Uint64
	closed      atomic.Bool
	stateMu     sync.Mutex
	inFlight    int
	active      int
	drainedCh   chan struct{}
	bgWg        sync.WaitGroup
	stopCh      chan struct{}
	stopOnce    sync.Once
	readBufPool sync.Pool

	ipMu     sync.Mutex
	ipCounts map[string]int

	fdMu sync.RWMutex
	byFD map[int]*Client

	poller   poller
	pollStop atomic.Bool
	wakeR    int
	wakeW    int

	readQ  *workQueue
	writeQ *workQueue

	wheelMu sync.Mutex
	wheel   [wheelBuckets]map[*Client]struct{}

	coalesceMu sync.Mutex
	coalesce   map[string]*coalesceEntry
}

// New is a hub with no clients, its workers started; Close stops them.
func New(opts Options) *Hub {
	if opts.MaxMessageBytes <= 0 {
		opts.MaxMessageBytes = defaultMaxMessageBytes
	}
	if opts.SendBuffer <= 0 {
		opts.SendBuffer = defaultSendBuffer
	}
	if opts.MaxClients == 0 {
		opts.MaxClients = defaultMaxClients
	}
	if opts.Ping == 0 {
		opts.Ping = defaultPing
	}
	if opts.PongTimeout <= 0 {
		opts.PongTimeout = defaultPongTimeout
	}
	if opts.WriteTimeout <= 0 {
		opts.WriteTimeout = defaultWriteTimeout
	}
	if opts.ShutdownTimeout <= 0 {
		opts.ShutdownTimeout = defaultShutdownTimeout
	}
	if opts.Workers <= 0 {
		opts.Workers = max(4, runtime.NumCPU()*4)
	}
	if opts.CompressMinBytes == 0 {
		opts.CompressMinBytes = defaultCompressMinSize
	}
	if opts.DisableCompression {
		opts.CompressMinBytes = -1
	}

	h := &Hub{
		o:        opts,
		stopCh:   make(chan struct{}),
		ipCounts: make(map[string]int),
		byFD:     make(map[int]*Client),
		wakeR:    -1,
		wakeW:    -1,
		readQ:    newWorkQueue(),
		writeQ:   newWorkQueue(),
		coalesce: make(map[string]*coalesceEntry),
		readBufPool: sync.Pool{
			New: func() any {
				b := make([]byte, 4096)
				return &b
			},
		},
	}
	for i := range h.shards {
		h.shards[i].rooms = make(map[string]*roomState)
	}
	for i := range h.wheel {
		h.wheel[i] = make(map[*Client]struct{})
	}

	if p, err := newPoller(); err == nil && p != nil {
		if rfd, wfd, pipeErr := makeWakePipe(); pipeErr == nil {
			if p.AddRead(rfd) == nil {
				h.poller = p
				h.wakeR = rfd
				h.wakeW = wfd
				h.bgWg.Add(1)
				go h.pollLoop()
			} else {
				closeFD(rfd)
				closeFD(wfd)
				_ = p.Close()
			}
		} else {
			_ = p.Close()
		}
	}

	for i := 0; i < opts.Workers; i++ {
		h.bgWg.Add(2)
		go h.readWorker()
		go h.writeWorker()
	}

	h.bgWg.Add(1)
	go h.wheelLoop()

	return h
}

// Accept is AcceptWith for a client in room (none if ""), with clientID
// (random if "") and handler.
func (h *Hub) Accept(w http.ResponseWriter, r *http.Request, room, clientID string, handler Handler) error {
	return h.AcceptWith(w, r, AcceptOptions{
		Room:     room,
		ClientID: clientID,
		Handler:  handler,
	})
}

// AcceptWith upgrades the request to a WebSocket, puts the client in its
// room and runs OnJoin. It answers the request itself however it ends: an
// HTTP error before the upgrade (403 for an origin not allowed, 429 for a
// full room or address, 503 for a full or closed hub), a close frame
// after. The error says why, for a log: the handler returns nil. It
// returns once the client has joined when the poller watches its socket
// (see the package doc), and otherwise once the client has gone.
func (h *Hub) AcceptWith(w http.ResponseWriter, r *http.Request, opts AcceptOptions) error {
	if !h.beginAccept() {
		http.Error(w, "server shutting down", http.StatusServiceUnavailable)
		return ErrClosed
	}
	inFlight := true
	defer func() {
		if inFlight {
			h.abortAccept()
		}
	}()

	room := opts.Room
	if room != "" {
		limit := h.resolveRoomLimit(opts.MaxRoomClients)
		if limit > 0 && h.RoomCount(room) >= limit {
			h.stats.rejectedLimit.Add(1)
			http.Error(w, "room full", http.StatusTooManyRequests)
			return ErrRoomFull
		}
	}

	if h.o.MaxClients > 0 && h.stats.clients.Load() >= int64(h.o.MaxClients) {
		h.stats.rejectedLimit.Add(1)
		http.Error(w, "server busy", http.StatusServiceUnavailable)
		return ErrHubFull
	}

	ip := h.extractIP(r)
	if !h.reserveClientQuota(ip) {
		h.stats.rejectedLimit.Add(1)
		http.Error(w, "too many connections", http.StatusTooManyRequests)
		return ErrIPFull
	}

	conn, buffered, deflate, err := upgradeHTTP(w, r, h.o.OriginPatterns, !h.o.DisableCompression)
	if err != nil {
		h.releaseReservedQuota(ip)
		return err
	}

	maxMsg := opts.MaxMessageBytes
	if maxMsg <= 0 {
		maxMsg = h.o.MaxMessageBytes
	}
	if opts.Handler.OnMessage == nil && opts.Handler.OnBinary == nil && readOnlyMaxBytes < maxMsg {
		maxMsg = readOnlyMaxBytes
	}

	rateLimit := opts.MaxMessagesPerSec
	if rateLimit <= 0 {
		rateLimit = h.o.MaxMessagesPerSec
	}

	clientID := opts.ClientID
	if clientID == "" {
		clientID = newClientID()
	}

	fd := extractSocketFD(conn)
	if h.poller == nil {
		fd = -1
	}

	nowNs := time.Now().UnixNano()
	seq := h.nextCID.Add(1)
	c := &Client{
		ID:          clientID,
		Room:        room,
		hub:         h,
		ip:          ip,
		conn:        conn,
		fd:          fd,
		handler:     opts.Handler,
		deflate:     deflate,
		dropOldest:  opts.DropOldest || h.o.DropOldest,
		maxMsgBytes: maxMsg,
		rateLimit:   rateLimit,
		wheelBucket: int(seq % wheelBuckets),
		ring:        make([]*Frame, h.o.SendBuffer),
	}
	c.lastRecvNs.Store(nowNs)

	c.cbMu.Lock()
	cbLocked := true
	unlockCB := func() {
		if cbLocked {
			cbLocked = false
			c.cbMu.Unlock()
		}
	}
	defer unlockCB()

	if err := h.commitAccept(c, room, opts.MaxRoomClients); err != nil {
		unlockCB()
		code := StatusTryAgainLater
		if errors.Is(err, ErrClosed) {
			code = StatusGoingAway
		}
		refuseUpgraded(conn, code, err)
		h.releaseReservedQuota(ip)
		return err
	}
	inFlight = false

	var initMsgs []inboundMsg
	var initAction readAction
	if len(buffered) > 0 {
		initMsgs, initAction = c.parseInitialBuffer(buffered)
	}
	if initAction.close {
		if c.handler.OnJoin != nil {
			c.handler.OnJoin(c)
		}
		c.dispatchInitialMessages(initMsgs)
		unlockCB()
		c.finalizeClose(initAction.code, initAction.reason, initAction.sendClose)
		return nil
	}

	if c.fd >= 0 {
		var addErr error
		alreadyClosed := false
		c.rdMu.Lock()
		if c.isClosed() || h.closed.Load() {
			alreadyClosed = true
		} else {
			h.fdMu.Lock()
			h.byFD[c.fd] = c
			h.fdMu.Unlock()
			addErr = h.poller.AddRead(c.fd)
			if addErr != nil {
				h.removeFD(c.fd)
			}
		}
		c.rdMu.Unlock()

		if addErr != nil {
			if c.handler.OnJoin != nil {
				c.handler.OnJoin(c)
			}
			unlockCB()
			if h.closed.Load() {
				c.finalizeClose(StatusGoingAway, "server shutting down", true)
			} else {
				c.finalizeClose(StatusInternalError, "poller error", true)
			}
			return addErr
		}
		if c.handler.OnJoin != nil {
			c.handler.OnJoin(c)
		}
		c.dispatchInitialMessages(initMsgs)
		unlockCB()
		if alreadyClosed {
			c.finalizeClose(StatusGoingAway, "server shutting down", true)
		}
		return nil
	}

	if c.handler.OnJoin != nil {
		c.handler.OnJoin(c)
	}
	c.dispatchInitialMessages(initMsgs)
	unlockCB()
	if !c.isClosed() {
		c.runFallbackReader(nil)
	}
	return nil
}

func (h *Hub) beginAccept() bool {
	h.stateMu.Lock()
	if h.closed.Load() {
		h.stateMu.Unlock()
		return false
	}
	h.inFlight++
	h.stateMu.Unlock()
	return true
}

func (h *Hub) abortAccept() {
	h.stateMu.Lock()
	h.inFlight--
	if h.drainedCh != nil && h.inFlight == 0 && h.active == 0 {
		close(h.drainedCh)
		h.drainedCh = nil
	}
	h.stateMu.Unlock()
}

func (h *Hub) commitAccept(c *Client, room string, maxRoomClients int) error {
	h.stateMu.Lock()
	if h.closed.Load() {
		h.stateMu.Unlock()
		return ErrClosed
	}
	if room != "" {
		if err := h.joinRoom(c, room, maxRoomClients); err != nil {
			h.stateMu.Unlock()
			return err
		}
	}
	h.wheelAdd(c)
	h.active++
	h.inFlight--
	h.stateMu.Unlock()
	return nil
}

func (h *Hub) clientDone() {
	h.stateMu.Lock()
	h.active--
	if h.drainedCh != nil && h.inFlight == 0 && h.active == 0 {
		close(h.drainedCh)
		h.drainedCh = nil
	}
	h.stateMu.Unlock()
}

func refuseUpgraded(conn net.Conn, code StatusCode, err error) {
	_ = conn.SetWriteDeadline(time.Now().Add(200 * time.Millisecond))
	_, _ = conn.Write(compileCloseFrame(code, err.Error()))
	_ = conn.Close()
}

func (h *Hub) resolveRoomLimit(override int) int {
	if override < 0 {
		return 0
	}
	if override > 0 {
		return override
	}
	return h.o.MaxRoomClients
}

func (h *Hub) extractIP(r *http.Request) string {
	if h.o.ClientIP != nil {
		if ip := strings.TrimSpace(h.o.ClientIP(r)); ip != "" {
			return ip
		}
	}
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err == nil && host != "" {
		return host
	}
	return strings.TrimSpace(r.RemoteAddr)
}

func (h *Hub) reserveClientQuota(ip string) bool {
	if h.o.MaxClientsPerIP > 0 && ip != "" {
		h.ipMu.Lock()
		if h.ipCounts[ip] >= h.o.MaxClientsPerIP {
			h.ipMu.Unlock()
			return false
		}
		h.ipCounts[ip]++
		h.ipMu.Unlock()
	}
	for {
		cur := h.stats.clients.Load()
		if h.o.MaxClients > 0 && cur >= int64(h.o.MaxClients) {
			h.releaseIPQuota(ip)
			return false
		}
		if h.stats.clients.CompareAndSwap(cur, cur+1) {
			return true
		}
	}
}

func (h *Hub) releaseIPQuota(ip string) {
	if h.o.MaxClientsPerIP <= 0 || ip == "" {
		return
	}
	h.ipMu.Lock()
	if n := h.ipCounts[ip]; n <= 1 {
		delete(h.ipCounts, ip)
	} else {
		h.ipCounts[ip] = n - 1
	}
	h.ipMu.Unlock()
}

func (h *Hub) releaseReservedQuota(ip string) {
	h.stats.clients.Add(-1)
	h.releaseIPQuota(ip)
}

func (h *Hub) releaseClientQuota(c *Client) {
	h.releaseReservedQuota(c.ip)
}

func shardFor(room string) int {
	var h uint32 = 2166136261
	for i := 0; i < len(room); i++ {
		h ^= uint32(room[i])
		h *= 16777619
	}
	return int(h & (roomShards - 1))
}

func (h *Hub) joinRoom(c *Client, room string, maxOverride int) error {
	if room == "" {
		return nil
	}
	s := &h.shards[shardFor(room)]
	s.mu.Lock()
	if h.closed.Load() {
		s.mu.Unlock()
		return ErrClosed
	}
	c.mu.Lock()
	if c.closed || c.closing {
		c.mu.Unlock()
		s.mu.Unlock()
		return ErrClosed
	}
	rs := s.rooms[room]
	limit := h.resolveRoomLimit(maxOverride)
	if rs != nil && limit > 0 && len(rs.clients) >= limit {
		if _, already := rs.index[c]; !already {
			c.mu.Unlock()
			s.mu.Unlock()
			return ErrRoomFull
		}
	}
	if rs == nil {
		rs = &roomState{index: make(map[*Client]int, 4)}
		s.rooms[room] = rs
		h.stats.rooms.Add(1)
	}
	if _, exists := rs.index[c]; !exists {
		rs.index[c] = len(rs.clients)
		rs.clients = append(rs.clients, c)
	}
	found := false
	for _, r := range c.rooms {
		if r == room {
			found = true
			break
		}
	}
	if !found {
		c.rooms = append(c.rooms, room)
	}
	c.mu.Unlock()
	s.mu.Unlock()
	return nil
}

func (h *Hub) leaveRoom(c *Client, room string) {
	if room == "" {
		return
	}
	s := &h.shards[shardFor(room)]
	s.mu.Lock()
	if rs, ok := s.rooms[room]; ok {
		h.removeFromRoomStateLocked(s, room, rs, c)
	}
	s.mu.Unlock()

	c.mu.Lock()
	for i, r := range c.rooms {
		if r == room {
			last := len(c.rooms) - 1
			c.rooms[i] = c.rooms[last]
			c.rooms = c.rooms[:last]
			break
		}
	}
	c.mu.Unlock()
}

func (h *Hub) removeClientFromAllRooms(c *Client) {
	c.mu.Lock()
	rooms := c.rooms
	c.rooms = nil
	c.mu.Unlock()

	for _, room := range rooms {
		s := &h.shards[shardFor(room)]
		s.mu.Lock()
		if rs, ok := s.rooms[room]; ok {
			h.removeFromRoomStateLocked(s, room, rs, c)
		}
		s.mu.Unlock()
	}
}

func (h *Hub) removeFromRoomStateLocked(s *roomShard, room string, rs *roomState, c *Client) {
	idx, ok := rs.index[c]
	if !ok {
		return
	}
	last := len(rs.clients) - 1
	if idx != last {
		moved := rs.clients[last]
		rs.clients[idx] = moved
		rs.index[moved] = idx
	}
	rs.clients[last] = nil
	rs.clients = rs.clients[:last]
	delete(rs.index, c)
	if len(rs.clients) == 0 {
		delete(s.rooms, room)
		h.stats.rooms.Add(-1)
	}
}

// Broadcast sends data as text to every client in room but excludeID's,
// compiled once for them all, and says how many it was queued for.
func (h *Hub) Broadcast(room string, data []byte, excludeID string) int {
	if h.RoomCount(room) == 0 {
		return 0
	}
	return h.BroadcastFrame(room, NewFrame(OpText, data, h.o.CompressMinBytes), excludeID)
}

// BroadcastBinary is Broadcast for binary data.
func (h *Hub) BroadcastBinary(room string, data []byte, excludeID string) int {
	if h.RoomCount(room) == 0 {
		return 0
	}
	return h.BroadcastFrame(room, NewFrame(OpBinary, data, h.o.CompressMinBytes), excludeID)
}

// BroadcastJSON is Broadcast for v as JSON.
func (h *Hub) BroadcastJSON(room string, v any, excludeID string) (int, error) {
	if h.RoomCount(room) == 0 {
		return 0, nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return 0, err
	}
	return h.BroadcastFrame(room, NewFrame(OpText, b, h.o.CompressMinBytes), excludeID), nil
}

// BroadcastFrame sends f to every client in room but excludeID's, and says
// how many it was queued for.
func (h *Hub) BroadcastFrame(room string, f *Frame, excludeID string) int {
	if f == nil || room == "" {
		return 0
	}
	s := &h.shards[shardFor(room)]
	s.mu.RLock()
	rs := s.rooms[room]
	if rs == nil || len(rs.clients) == 0 {
		s.mu.RUnlock()
		return 0
	}
	sent := 0
	for _, c := range rs.clients {
		if excludeID != "" && c.ID == excludeID {
			continue
		}
		if c.SendFrame(f) {
			sent++
		}
	}
	s.mu.RUnlock()
	return sent
}

// BroadcastLatest sends f to room interval after the first call for its
// key, or the frame of the last call before then: a room gets at most one
// frame a key each interval, the latest. It's for state a client re-syncs
// when it reconnects (a board, a feed, a count), which a deploy can lose
// without harm, so it needs no job. With no interval, or no one in room,
// it sends now.
func (h *Hub) BroadcastLatest(room, key string, interval time.Duration, f *Frame) {
	if f == nil {
		return
	}
	h.BroadcastLatestFunc(room, key, interval, func() *Frame { return f })
}

// BroadcastLatestFunc is BroadcastLatest with the frame built when it's
// sent, by the last call's build: a burst of changes builds it once.
func (h *Hub) BroadcastLatestFunc(room, key string, interval time.Duration, build func() *Frame) {
	if room == "" || build == nil {
		return
	}
	if interval <= 0 || h.RoomCount(room) == 0 {
		h.BroadcastFrame(room, build(), "")
		return
	}
	ck := room + "\x00" + key
	h.coalesceMu.Lock()
	if h.closed.Load() {
		h.coalesceMu.Unlock()
		return
	}
	if entry, ok := h.coalesce[ck]; ok {
		entry.build = build
		h.coalesceMu.Unlock()
		return
	}
	entry := &coalesceEntry{build: build}
	entry.timer = time.AfterFunc(interval, func() {
		h.coalesceMu.Lock()
		cur, ok := h.coalesce[ck]
		var flushBuild func() *Frame
		if ok && cur == entry {
			flushBuild = cur.build
			delete(h.coalesce, ck)
		}
		closed := h.closed.Load()
		h.coalesceMu.Unlock()
		if !closed && flushBuild != nil {
			h.BroadcastFrame(room, flushBuild(), "")
		}
	})
	h.coalesce[ck] = entry
	h.coalesceMu.Unlock()
}

// SendTo sends data as text to the client in room with clientID, and says
// whether it was queued.
func (h *Hub) SendTo(room, clientID string, data []byte) bool {
	if room == "" || clientID == "" {
		return false
	}
	s := &h.shards[shardFor(room)]
	s.mu.RLock()
	rs := s.rooms[room]
	if rs == nil {
		s.mu.RUnlock()
		return false
	}
	var target *Client
	for _, c := range rs.clients {
		if c.ID == clientID {
			target = c
			break
		}
	}
	s.mu.RUnlock()
	if target == nil {
		return false
	}
	return target.Send(data)
}

// DisconnectPrefix closes every client in room whose ID starts with
// clientIDPrefix (a user's tabs, by IDs that start with theirs), and says
// how many.
func (h *Hub) DisconnectPrefix(room, clientIDPrefix string) int {
	if room == "" || clientIDPrefix == "" {
		return 0
	}
	s := &h.shards[shardFor(room)]
	s.mu.RLock()
	rs := s.rooms[room]
	if rs == nil {
		s.mu.RUnlock()
		return 0
	}
	var targets []*Client
	for _, c := range rs.clients {
		if strings.HasPrefix(c.ID, clientIDPrefix) {
			targets = append(targets, c)
		}
	}
	s.mu.RUnlock()
	for _, c := range targets {
		c.Close(StatusPolicyViolation, "removed from room")
	}
	return len(targets)
}

// CloseRoom closes every client in room with code (1000 if 0) and reason,
// once what's queued for it is sent, and says how many.
func (h *Hub) CloseRoom(room string, code StatusCode, reason string) int {
	if room == "" {
		return 0
	}
	if code == 0 {
		code = StatusNormalClosure
	}
	s := &h.shards[shardFor(room)]
	s.mu.RLock()
	rs := s.rooms[room]
	if rs == nil {
		s.mu.RUnlock()
		return 0
	}
	targets := make([]*Client, len(rs.clients))
	copy(targets, rs.clients)
	s.mu.RUnlock()
	for _, c := range targets {
		c.closeAfterFlush(code, reason)
	}
	return len(targets)
}

// RoomCount is how many clients are in room.
func (h *Hub) RoomCount(room string) int {
	if room == "" {
		return 0
	}
	s := &h.shards[shardFor(room)]
	s.mu.RLock()
	rs := s.rooms[room]
	n := 0
	if rs != nil {
		n = len(rs.clients)
	}
	s.mu.RUnlock()
	return n
}

// TotalClients is how many sockets the hub holds.
func (h *Hub) TotalClients() int {
	return int(h.stats.clients.Load())
}

// Stats are the hub's counts now.
func (h *Hub) Stats() Stats {
	return Stats{
		Clients:       h.stats.clients.Load(),
		Rooms:         h.stats.rooms.Load(),
		MessagesIn:    h.stats.messagesIn.Load(),
		MessagesOut:   h.stats.messagesOut.Load(),
		BytesOut:      h.stats.bytesOut.Load(),
		DroppedSlow:   h.stats.droppedSlow.Load(),
		DroppedOldest: h.stats.droppedOldest.Load(),
		RejectedLimit: h.stats.rejectedLimit.Load(),
	}
}

// Close closes every client (1001), waits up to ShutdownTimeout for them to
// go, and stops the workers; Accept refuses clients after it. An upgraded
// connection isn't the server's any more, so Shutdown doesn't close it:
// register Close with server.RegisterOnShutdown.
func (h *Hub) Close() {
	h.stateMu.Lock()
	if h.closed.Load() {
		h.stateMu.Unlock()
		return
	}
	h.closed.Store(true)
	var drained chan struct{}
	if h.inFlight > 0 || h.active > 0 {
		drained = make(chan struct{})
		h.drainedCh = drained
	}
	h.stateMu.Unlock()

	h.stopOnce.Do(func() {
		close(h.stopCh)
	})

	h.coalesceMu.Lock()
	for k, e := range h.coalesce {
		e.timer.Stop()
		delete(h.coalesce, k)
	}
	h.coalesceMu.Unlock()

	h.wheelMu.Lock()
	var clients []*Client
	for i := range h.wheel {
		for c := range h.wheel[i] {
			clients = append(clients, c)
		}
	}
	h.wheelMu.Unlock()
	for _, c := range clients {
		c.Close(StatusGoingAway, "server shutting down")
	}

	if drained != nil {
		timer := time.NewTimer(h.o.ShutdownTimeout)
		select {
		case <-drained:
			timer.Stop()
		case <-timer.C:
			h.wheelMu.Lock()
			var remaining []*Client
			for i := range h.wheel {
				for c := range h.wheel[i] {
					remaining = append(remaining, c)
				}
			}
			h.wheelMu.Unlock()
			for _, c := range remaining {
				go c.finalizeClose(StatusGoingAway, "server shutting down", true)
			}
		}
	}

	h.pollStop.Store(true)
	if h.wakeW >= 0 {
		closeFD(h.wakeW)
		h.wakeW = -1
	}

	h.readQ.close()
	h.writeQ.close()
	h.bgWg.Wait()

	if h.poller != nil {
		_ = h.poller.Close()
	}
	if h.wakeR >= 0 {
		closeFD(h.wakeR)
		h.wakeR = -1
	}
}

func (h *Hub) getByFD(fd int) *Client {
	h.fdMu.RLock()
	c := h.byFD[fd]
	h.fdMu.RUnlock()
	return c
}

func (h *Hub) removeFD(fd int) {
	h.fdMu.Lock()
	delete(h.byFD, fd)
	h.fdMu.Unlock()
}

func (h *Hub) scheduleWrite(c *Client) {
	h.writeQ.push(c)
}

func (h *Hub) pollLoop() {
	defer h.bgWg.Done()
	events := make([]pollEvent, 256)
	for {
		n, err := h.poller.Wait(events, 250)
		if err != nil {
			if h.pollStop.Load() {
				return
			}
			continue
		}
		for i := 0; i < n; i++ {
			ev := events[i]
			if ev.fd == h.wakeR {
				return
			}
			c := h.getByFD(ev.fd)
			if c == nil {
				continue
			}
			if (ev.flags & evRead) != 0 {
				h.readQ.push(c)
			} else if (ev.flags & evErr) != 0 {
				go c.finalizeClose(StatusGoingAway, "socket hangup", false)
				continue
			}
			if (ev.flags & evWrite) != 0 {
				h.writeQ.push(c)
			}
		}
		if h.pollStop.Load() {
			return
		}
	}
}

func (h *Hub) readWorker() {
	defer h.bgWg.Done()
	for {
		c, ok := h.readQ.pop()
		if !ok {
			return
		}
		c.onReadable()
	}
}

func (h *Hub) writeWorker() {
	defer h.bgWg.Done()
	for {
		c, ok := h.writeQ.pop()
		if !ok {
			return
		}
		c.flushWrites()
	}
}

func (h *Hub) wheelAdd(c *Client) {
	h.wheelMu.Lock()
	h.wheel[c.wheelBucket][c] = struct{}{}
	h.wheelMu.Unlock()
}

func (h *Hub) wheelRemove(c *Client) {
	h.wheelMu.Lock()
	delete(h.wheel[c.wheelBucket], c)
	h.wheelMu.Unlock()
}

func wheelScanPeriod(ping, pongTimeout, writeTimeout time.Duration) time.Duration {
	scan := maxWheelScan
	for _, d := range []time.Duration{ping, pongTimeout, writeTimeout} {
		if d <= 0 {
			continue
		}
		part := d / wheelChecksPerTimeout
		if part < minWheelTick {
			part = minWheelTick
		}
		if part < scan {
			scan = part
		}
	}
	return scan
}

func wheelTickAndStride(scan time.Duration) (time.Duration, int) {
	tick := scan / wheelBuckets
	stride := 1
	if tick < minWheelTick {
		tick = minWheelTick
		stride = int((int64(wheelBuckets)*int64(tick) + int64(scan) - 1) / int64(scan))
		if stride < 1 {
			stride = 1
		}
		if stride > wheelBuckets {
			stride = wheelBuckets
		}
	}
	if tick <= 0 {
		tick = minWheelTick
	}
	return tick, stride
}

func (h *Hub) wheelLoop() {
	defer h.bgWg.Done()
	tick, stride := wheelTickAndStride(wheelScanPeriod(h.o.Ping, h.o.PongTimeout, h.o.WriteTimeout))
	ticker := time.NewTicker(tick)
	defer ticker.Stop()
	bucket := 0
	pingFrame := newControlFrame(OpPing, staticPingFrame)
	for {
		select {
		case <-h.stopCh:
			return
		case now := <-ticker.C:
			nowNs := now.UnixNano()
			writeTimeoutNs := int64(h.o.WriteTimeout)
			pingNs := int64(h.o.Ping)
			pongTimeoutNs := int64(h.o.PongTimeout)

			for i := 0; i < stride; i++ {
				h.wheelMu.Lock()
				var list []*Client
				b := h.wheel[bucket]
				if len(b) > 0 {
					list = make([]*Client, 0, len(b))
					for c := range b {
						list = append(list, c)
					}
				}
				h.wheelMu.Unlock()

				for _, c := range list {
					ws := c.writeSince.Load()
					if ws > 0 && nowNs-ws > writeTimeoutNs {
						go c.finalizeClose(StatusGoingAway, "write timeout", true)
						continue
					}
					if pingNs <= 0 {
						continue
					}
					ps := c.pingSentNs.Load()
					if ps > 0 {
						if nowNs-ps > pongTimeoutNs {
							go c.finalizeClose(StatusGoingAway, "ping timeout", true)
						}
						continue
					}
					lr := c.lastRecvNs.Load()
					if nowNs-lr >= pingNs {
						c.pingSentNs.Store(nowNs)
						c.enqueue(pingFrame, false)
					}
				}
				bucket = (bucket + 1) % wheelBuckets
			}
		}
	}
}
