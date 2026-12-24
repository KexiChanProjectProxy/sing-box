package tunnel

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sagernet/sing-box/common/faketcp"
	"github.com/sagernet/sing/common/buf"
	E "github.com/sagernet/sing/common/exceptions"
	"github.com/sagernet/sing/common/logger"
)

// Link is a taken-over connection: segments in and out of the dataplane.
// *faketcp.Flow implements it.
type Link interface {
	// HeaderLen is the space WriteSegment needs in front of the payload.
	HeaderLen() int
	// MSS is the largest segment payload.
	MSS() int
	// WriteSegment sends dg[HeaderLen():] as a segment with flags (ACK is
	// always set).
	WriteSegment(dg []byte, flags uint8) error
	ReadSegment(buf []byte) (faketcp.Segment, error)
	// Accept acknowledges an authenticated segment.
	Accept(seg *faketcp.Segment)
	SetReadDeadline(t time.Time) error
	Close() error
}

// ReceiveLink knows the largest payload the peer may send, which can be more
// than MSS, what this side sends.
type ReceiveLink interface {
	ReceiveMSS() int
}

// BatchLink moves several segments per system call; *faketcp.Flow
// implements it. A session uses it when its link does.
type BatchLink interface {
	WriteSegments(dgs [][]byte, flags []uint8) error
	ReadSegments(bufs [][]byte, segments []faketcp.Segment) (int, error)
}

// HandoverLink is a server's link that still waits for the client's first
// segment; Establish takes the socket over once it has arrived.
type HandoverLink interface {
	Link
	Establish() error
}

// Message types. Session handles the ones below 0x10; the rest belong to
// flows and are passed to the session's handler.
const (
	msgHello    = 0x01
	msgHelloAck = 0x02
	msgPing     = 0x03
	msgPong     = 0x04
	msgClose    = 0x05

	msgOpen        = 0x10 // [flow 8][address][payload], client to server
	msgData        = 0x11 // [flow 8][payload], to or from the flow's destination
	msgDataAddr    = 0x12 // [flow 8][address][payload]
	msgFlowAck     = 0x13 // [flow 8], server to client: the flow is open
	msgFlowClose   = 0x14 // [flow 8]
	msgFlowUnknown = 0x15 // [flow 8], server to client: open it again
)

type SessionConfig struct {
	// Heartbeat is how often the client pings. A server uses the client's.
	Heartbeat time.Duration
	// DeadAfter closes a session from which nothing authenticated has
	// arrived for this long. Zero is three heartbeats and two seconds.
	DeadAfter time.Duration
	// SuspectTimeout closes a session that received an RST and then
	// nothing authenticated for this long.
	SuspectTimeout time.Duration
	// AckBytes and AckInterval pace the pure ACKs a receiver sends when it
	// has nothing else to send, so that the sender stays inside the window
	// a middlebox tracks.
	AckBytes    int
	AckInterval time.Duration
	// HandshakeTimeout bounds the hello exchange after the handover.
	HandshakeTimeout time.Duration
	Logger           logger.ContextLogger
}

const (
	DefaultHeartbeat        = 10 * time.Second
	DefaultSuspectTimeout   = 2 * time.Second
	DefaultAckBytes         = 64 << 10
	DefaultAckInterval      = 20 * time.Millisecond
	DefaultHandshakeTimeout = 3 * time.Second
	helloInterval           = 200 * time.Millisecond
	closeLinger             = time.Second
)

func (c *SessionConfig) setDefaults() {
	if c.Heartbeat <= 0 {
		c.Heartbeat = DefaultHeartbeat
	}
	if c.DeadAfter <= 0 {
		c.DeadAfter = 3*c.Heartbeat + 2*time.Second
	}
	if c.SuspectTimeout <= 0 {
		c.SuspectTimeout = DefaultSuspectTimeout
	}
	if c.AckBytes <= 0 {
		c.AckBytes = DefaultAckBytes
	}
	if c.AckInterval <= 0 {
		c.AckInterval = DefaultAckInterval
	}
	if c.HandshakeTimeout <= 0 {
		c.HandshakeTimeout = DefaultHandshakeTimeout
	}
}

// Errors that end a session.
var (
	ErrHandshakeTimeout = E.New("faketcp: no hello from the peer; the path may not carry faketcp")
	ErrPeerDead         = E.New("faketcp: nothing from the peer")
	ErrReset            = E.New("faketcp: reset and then nothing from the peer")
	ErrPeerClosed       = E.New("faketcp: closed by the peer")
	ErrTooLarge         = E.New("faketcp: message larger than the segment size")
	ErrKeysExhausted    = E.New("faketcp: session sent as many records as its keys allow")
)

// MaxRecords is the most records a session seals under its keys; a client
// replaces its sessions well before, at RetireRecords.
const (
	MaxRecords    = 1 << 30
	RetireRecords = 1 << 28
)

// SessionStats are a session's counters.
type SessionStats struct {
	RxRecords, TxRecords uint64
	// RxRejected counts segments that did not authenticate: injected,
	// replayed, or the stream's leftovers.
	RxRejected uint64
	RxResets   uint64
	RTT        time.Duration
}

// Session is one taken-over connection with its keys.
type Session struct {
	link     Link
	keys     *Keys
	config   SessionConfig
	isClient bool
	hlen     int

	// handler receives flow messages on the receive goroutine; body is only
	// valid during the call.
	handler func(typ byte, body []byte)
	onClose func(err error)

	// Segments go out through one writer goroutine, which sends whatever
	// has queued up in one system call. sealLock orders the record
	// counters.
	sealLock   sync.Mutex
	sendQueue  chan outgoing
	stopping   chan struct{}
	writerDone chan struct{}
	lastTx     atomic.Int64
	unacked    atomic.Int64

	lastRx       atomic.Int64
	suspectSince atomic.Int64
	pingID       atomic.Uint64
	pingSent     atomic.Int64
	rtt          atomic.Int64

	closing atomic.Bool
	// started is set once Start has run the writer; a session closed
	// before that has nothing to flush or wait for.
	started    atomic.Bool
	finSent    atomic.Bool
	peerClose  atomic.Bool
	done       chan struct{}
	finishOnce sync.Once
	err        error

	rxRecords, txRecords, rxRejected, rxResets atomic.Uint64
}

func NewSession(link Link, keys *Keys, isClient bool, config SessionConfig) *Session {
	config.setDefaults()
	return &Session{
		link:       link,
		keys:       keys,
		config:     config,
		isClient:   isClient,
		hlen:       link.HeaderLen(),
		done:       make(chan struct{}),
		sendQueue:  make(chan outgoing, sendQueueSize),
		stopping:   make(chan struct{}),
		writerDone: make(chan struct{}),
	}
}

const (
	sendQueueSize = 1024
	batchSize     = 64
)

type outgoing struct {
	dg    []byte
	flags uint8
}

var epoch = time.Now()

func monoNow() int64 {
	return int64(time.Since(epoch))
}

// Start runs the hello exchange, which proves the path carries the
// segments both ways, and then starts the session's goroutines. handler
// gets flow messages; onClose is called once when the session ends.
func (s *Session) Start(ctx context.Context, handler func(typ byte, body []byte), onClose func(err error)) error {
	s.handler = handler
	s.onClose = onClose
	s.started.Store(true)
	go s.writeLoop()
	var err error
	if s.isClient {
		err = s.clientHello(ctx)
	} else {
		err = s.serverHello(ctx)
	}
	if err != nil {
		s.kill(err)
		return err
	}
	s.link.SetReadDeadline(time.Time{})
	now := monoNow()
	s.lastRx.Store(now)
	s.pingSent.Store(0)
	go s.receiveLoop()
	go s.timerLoop()
	return nil
}

func (s *Session) clientHello(ctx context.Context) error {
	deadline := time.Now().Add(s.config.HandshakeTimeout)
	buf := make([]byte, 65536)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		err := s.WriteMessage(msgHello)
		if err != nil {
			return err
		}
		s.link.SetReadDeadline(time.Now().Add(helloInterval))
		for {
			typ, _, err := s.readRecord(buf)
			if err != nil {
				if errors.Is(err, os.ErrDeadlineExceeded) {
					break
				}
				return err
			}
			if typ == msgHelloAck {
				return nil
			}
		}
	}
	return ErrHandshakeTimeout
}

func (s *Session) serverHello(ctx context.Context) error {
	deadline := time.Now().Add(s.config.HandshakeTimeout)
	s.link.SetReadDeadline(deadline)
	buf := make([]byte, 65536)
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		typ, _, err := s.readRecord(buf)
		if err != nil {
			if errors.Is(err, os.ErrDeadlineExceeded) {
				return ErrHandshakeTimeout
			}
			return err
		}
		if typ == msgHello {
			break
		}
	}
	if handover, isHandover := s.link.(HandoverLink); isHandover {
		err := handover.Establish()
		if err != nil {
			return err
		}
	}
	return s.WriteMessage(msgHelloAck)
}

// readRecord reads until a segment authenticates and returns its message.
func (s *Session) readRecord(buf []byte) (byte, []byte, error) {
	for {
		seg, err := s.link.ReadSegment(buf)
		if err != nil {
			return 0, nil, err
		}
		if typ, body, ok := s.process(&seg); ok {
			return typ, body, nil
		}
	}
}

// process handles a received segment: pure ACKs, resets and FINs here,
// and records are opened and acknowledged. ok is set for a record, whose
// message is returned.
func (s *Session) process(seg *faketcp.Segment) (typ byte, body []byte, ok bool) {
	if len(seg.Payload) == 0 {
		if seg.Flags&faketcp.FlagRST != 0 {
			s.onReset()
		} else if seg.Flags&faketcp.FlagFIN != 0 {
			s.onFIN(seg)
		}
		return 0, nil, false
	}
	plaintext, err := s.keys.recv.open(seg.Payload)
	if err != nil || len(plaintext) == 0 {
		s.rxRejected.Add(1)
		return 0, nil, false
	}
	s.link.Accept(seg)
	s.rxRecords.Add(1)
	s.lastRx.Store(monoNow())
	s.suspectSince.Store(0)
	if s.unacked.Add(int64(len(seg.Payload))) >= int64(s.config.AckBytes) {
		s.pureAck()
	}
	return plaintext[0], plaintext[1:], true
}

func (s *Session) receiveLoop() {
	batch, isBatch := s.link.(BatchLink)
	if !isBatch {
		buf := make([]byte, 65536)
		for {
			typ, body, err := s.readRecord(buf)
			if err != nil {
				s.finish(err)
				return
			}
			s.dispatch(typ, body)
		}
	}
	mss := s.link.MSS()
	if receive, isReceive := s.link.(ReceiveLink); isReceive {
		mss = max(mss, receive.ReceiveMSS())
	}
	// The peer's options may be longer than ours.
	size := mss + s.hlen + 64
	bufs := make([][]byte, batchSize)
	for i := range bufs {
		bufs[i] = make([]byte, size)
	}
	segments := make([]faketcp.Segment, batchSize)
	for {
		n, err := batch.ReadSegments(bufs, segments)
		if err != nil {
			s.finish(err)
			return
		}
		for i := 0; i < n; i++ {
			if typ, body, ok := s.process(&segments[i]); ok {
				s.dispatch(typ, body)
			}
		}
	}
}

func (s *Session) dispatch(typ byte, body []byte) {
	switch typ {
	case msgHello:
		// The client resends hellos until one answer arrives.
		if !s.isClient {
			s.WriteMessage(msgHelloAck)
		}
	case msgHelloAck:
	case msgPing:
		if len(body) >= 8 {
			s.WriteMessage(msgPong, body[:8])
		}
	case msgPong:
		if len(body) >= 8 && binary.BigEndian.Uint64(body) == s.pingID.Load() {
			if sent := s.pingSent.Swap(0); sent != 0 {
				s.rtt.Store(monoNow() - sent)
			}
		}
	case msgClose:
		s.peerClose.Store(true)
		s.sendFIN()
		// The peer's FIN normally finishes the session; it may be lost
		// or overtake the close message.
		time.AfterFunc(closeLinger, func() { s.finish(nil) })
	default:
		if s.handler != nil {
			s.handler(typ, body)
		}
	}
}

func (s *Session) timerLoop() {
	ticker := time.NewTicker(s.config.AckInterval)
	defer ticker.Stop()
	var lastPing int64
	for {
		select {
		case <-s.done:
			return
		case <-ticker.C:
		}
		now := monoNow()
		if s.unacked.Load() > 0 && now-s.lastTx.Load() >= int64(s.config.AckInterval) {
			s.pureAck()
		}
		if s.isClient && now-lastPing >= int64(s.config.Heartbeat) {
			lastPing = now
			s.Ping()
		}
		if suspect := s.suspectSince.Load(); suspect != 0 && now-suspect >= int64(s.config.SuspectTimeout) {
			s.kill(ErrReset)
			return
		}
		if now-s.lastRx.Load() >= int64(s.config.DeadAfter) {
			s.kill(ErrPeerDead)
			return
		}
	}
}

// Ping sends a ping, whose answer measures the round trip and shows the
// path is alive.
func (s *Session) Ping() {
	id := s.pingID.Add(1)
	var body [8]byte
	binary.BigEndian.PutUint64(body[:], id)
	s.pingSent.Store(monoNow())
	s.WriteMessage(msgPing, body[:])
}

// onReset handles an RST, which is not authenticated: a censor can inject
// one. The session goes on if the peer still answers.
func (s *Session) onReset() {
	s.rxResets.Add(1)
	if s.suspectSince.CompareAndSwap(0, monoNow()) {
		s.config.logf("faketcp: reset received, checking the path")
		s.Ping()
	}
}

// onFIN handles a FIN. It is only believed after the peer's authenticated
// close message; otherwise it is treated like an RST.
func (s *Session) onFIN(seg *faketcp.Segment) {
	if !s.peerClose.Load() && !s.closing.Load() {
		s.onReset()
		return
	}
	s.link.Accept(seg)
	s.pureAck()
	s.sendFIN()
	s.finish(nil)
}

// MaxPlaintext is the largest message body (after the type byte) that
// fits a segment.
func (s *Session) MaxPlaintext() int {
	return s.link.MSS() - Overhead - 1
}

// WriteMessage encrypts and sends one message: the type, then parts.
// It blocks while the send queue is full.
func (s *Session) WriteMessage(typ byte, parts ...[]byte) error {
	size := 1
	for _, part := range parts {
		size += len(part)
	}
	if size+Overhead > s.link.MSS() {
		return ErrTooLarge
	}
	dg := buf.Get(s.hlen + Overhead + size)
	plaintext := dg[s.hlen+counterLen:]
	plaintext[0] = typ
	offset := 1
	for _, part := range parts {
		offset += copy(plaintext[offset:], part)
	}
	s.sealLock.Lock()
	if s.keys.send.counter >= MaxRecords {
		s.sealLock.Unlock()
		buf.Put(dg)
		go s.kill(ErrKeysExhausted)
		return ErrKeysExhausted
	}
	s.keys.send.seal(dg[s.hlen:])
	s.sealLock.Unlock()
	err := s.enqueue(outgoing{dg: dg, flags: faketcp.FlagPSH})
	if err != nil {
		return err
	}
	s.txRecords.Add(1)
	return nil
}

func (s *Session) enqueue(o outgoing) error {
	select {
	case <-s.stopping:
		buf.Put(o.dg)
		return os.ErrClosed
	default:
	}
	select {
	case s.sendQueue <- o:
		s.unacked.Store(0)
		s.lastTx.Store(monoNow())
		return nil
	case <-s.stopping:
		buf.Put(o.dg)
		return os.ErrClosed
	}
}

func (s *Session) writeControl(flags uint8) {
	s.enqueue(outgoing{dg: buf.Get(s.hlen), flags: flags})
}

// writeLoop sends the queue, as many segments per system call as have
// queued up. Once the session stops it sends what is left and returns.
func (s *Session) writeLoop() {
	defer close(s.writerDone)
	batch, isBatch := s.link.(BatchLink)
	dgs := make([][]byte, 0, batchSize)
	flags := make([]uint8, 0, batchSize)
	for {
		var first outgoing
		stopped := false
		select {
		case first = <-s.sendQueue:
		case <-s.stopping:
			stopped = true
			select {
			case first = <-s.sendQueue:
			default:
				return
			}
		}
		dgs = append(dgs[:0], first.dg)
		flags = append(flags[:0], first.flags)
	collect:
		for len(dgs) < batchSize {
			select {
			case o := <-s.sendQueue:
				dgs = append(dgs, o.dg)
				flags = append(flags, o.flags)
			default:
				break collect
			}
		}
		if isBatch {
			batch.WriteSegments(dgs, flags)
		} else {
			for i, dg := range dgs {
				s.link.WriteSegment(dg, flags[i])
			}
		}
		for _, dg := range dgs {
			buf.Put(dg)
		}
		if stopped {
			// Keep draining until the queue is empty.
			continue
		}
	}
}

func (s *Session) pureAck() {
	s.writeControl(0)
}

func (s *Session) sendFIN() {
	if s.finSent.CompareAndSwap(false, true) {
		s.writeControl(faketcp.FlagFIN)
	}
}

// Close ends the session gracefully: a close message, then a FIN exchange
// so that middleboxes drop their state for the connection.
func (s *Session) Close() error {
	if !s.closing.CompareAndSwap(false, true) {
		return nil
	}
	if !s.started.Load() {
		// Start fails at once on a closed link and finishes the session.
		s.link.Close()
		select {
		case <-s.done:
		case <-time.After(closeLinger):
			s.finish(nil)
		}
		return nil
	}
	s.WriteMessage(msgClose)
	s.sendFIN()
	select {
	case <-s.done:
	case <-time.After(closeLinger):
		s.finish(nil)
	}
	return nil
}

// ErrPathChanged ends sessions whose network path changed under them.
var ErrPathChanged = E.New("faketcp: the network path changed")

// Abort ends the session at once with an RST, as when its path is known to
// be gone.
func (s *Session) Abort(err error) {
	s.kill(err)
}

// kill ends the session at once, with an RST.
func (s *Session) kill(err error) {
	s.writeControl(faketcp.FlagRST)
	s.finish(err)
}

func (s *Session) finish(err error) {
	s.finishOnce.Do(func() {
		if err == nil && s.peerClose.Load() && !s.closing.Load() {
			err = ErrPeerClosed
		}
		s.err = err
		// The writer sends what is queued, a final RST or FIN among it,
		// before the link closes.
		close(s.stopping)
		if s.started.Load() {
			select {
			case <-s.writerDone:
			case <-time.After(closeLinger):
			}
		}
		close(s.done)
		s.link.Close()
		if s.onClose != nil {
			s.onClose(err)
		}
	})
}

// Done is closed when the session has ended.
func (s *Session) Done() <-chan struct{} {
	return s.done
}

// Err is why the session ended, nil for a graceful close by this side.
func (s *Session) Err() error {
	<-s.done
	return s.err
}

func (s *Session) Stats() SessionStats {
	return SessionStats{
		RxRecords:  s.rxRecords.Load(),
		TxRecords:  s.txRecords.Load(),
		RxRejected: s.rxRejected.Load(),
		RxResets:   s.rxResets.Load(),
		RTT:        time.Duration(s.rtt.Load()),
	}
}

func (c *SessionConfig) logf(format string) {
	if c.Logger != nil {
		c.Logger.Debug(format)
	}
}
