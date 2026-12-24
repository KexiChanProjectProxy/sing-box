package tunnel

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"math/big"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	E "github.com/sagernet/sing/common/exceptions"
	"github.com/sagernet/sing/common/logger"
	M "github.com/sagernet/sing/common/metadata"
)

type ClientConfig struct {
	// Dial makes a session's link and keys: the anytls upgrade and the
	// handover. The client runs the hello exchange itself.
	Dial func(ctx context.Context) (Link, *Keys, error)
	// Sessions is how many sessions the client keeps; flows spread over
	// them and move to another when one dies. Zero is 2.
	Sessions int
	// MaxLifetime replaces a session this old (less up to LifetimeJitter),
	// first opening its replacement. Zero keeps sessions until they die.
	MaxLifetime    time.Duration
	LifetimeJitter time.Duration
	Session        SessionConfig
	Logger         logger.ContextLogger
}

const (
	DefaultSessions  = 2
	maintainInterval = time.Second
	retryMin         = time.Second
	retryMax         = time.Minute
	// waitSession bounds how long ListenPacket waits for a first session.
	waitSession = 5 * time.Second
	// demandHold keeps a suspended client's sessions this long after the
	// last request for one.
	demandHold = 30 * time.Second
)

// Client keeps a pool of sessions to one server and carries UDP flows over
// them.
type Client struct {
	ctx    context.Context
	cancel context.CancelFunc
	config ClientConfig

	access   sync.Mutex
	sessions []*clientSession
	flows    map[uint64]*clientFlow
	changed  chan struct{} // closed and replaced when sessions change
	dialing  bool
	// suspended keeps sessions only while flows use them or one was asked
	// for lately, for an outbound nothing references.
	suspended bool
	demandAt  time.Time
	failures  int
	retryAt   time.Time
	lastErr   error

	wake chan struct{}
	// dials counts the dialSession goroutines, which Close waits for: a
	// dial still running would use what the caller frees after Close.
	dials sync.WaitGroup
}

type clientSession struct {
	*Session
	createdAt time.Time
	retireAt  time.Time
	flows     atomic.Int32
	dead      atomic.Bool
}

func NewClient(ctx context.Context, config ClientConfig) *Client {
	if config.Sessions <= 0 {
		config.Sessions = DefaultSessions
	}
	if config.LifetimeJitter >= config.MaxLifetime {
		config.LifetimeJitter = config.MaxLifetime / 2
	}
	config.Session.setDefaults()
	ctx, cancel := context.WithCancel(ctx)
	c := &Client{
		ctx:     ctx,
		cancel:  cancel,
		config:  config,
		flows:   make(map[uint64]*clientFlow),
		changed: make(chan struct{}),
		wake:    make(chan struct{}, 1),
	}
	go c.maintainLoop()
	return c
}

func (c *Client) Close() error {
	c.cancel()
	// maintain adds dials under access, and none once ctx is done.
	c.access.Lock()
	c.access.Unlock()
	c.dials.Wait()
	c.access.Lock()
	sessions := c.sessions
	c.sessions = nil
	flows := c.flows
	c.flows = make(map[uint64]*clientFlow)
	c.signalLocked()
	c.access.Unlock()
	for _, flow := range flows {
		flow.queue.close()
	}
	var wg sync.WaitGroup
	for _, s := range sessions {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.Close()
			// One already closing, such as a retiring one, returns at once.
			<-s.Done()
		}()
	}
	wg.Wait()
	return nil
}

// SetSuspended suspends or resumes the pool. A suspended client dials only
// when a flow needs a session, and closes its sessions once no flow has used
// one for a while.
func (c *Client) SetSuspended(suspended bool) {
	c.access.Lock()
	c.suspended = suspended
	c.access.Unlock()
	c.poke()
}

// idleLocked reports whether a suspended client should hold no sessions.
func (c *Client) idleLocked(now time.Time) bool {
	return c.suspended && len(c.flows) == 0 && now.Sub(c.demandAt) > demandHold
}

func (c *Client) poke() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

// Available reports whether a session is up, or none has failed yet.
func (c *Client) Available() bool {
	c.access.Lock()
	defer c.access.Unlock()
	return c.liveLocked() > 0 || c.failures == 0
}

func (c *Client) liveLocked() int {
	n := 0
	for _, s := range c.sessions {
		if !s.dead.Load() {
			n++
		}
	}
	return n
}

func (c *Client) maintainLoop() {
	ticker := time.NewTicker(maintainInterval)
	defer ticker.Stop()
	for {
		c.maintain()
		select {
		case <-c.ctx.Done():
			return
		case <-ticker.C:
		case <-c.wake:
		}
	}
}

// maintain keeps Sessions sessions that are not due for retirement, and
// retires the old ones once their replacement is up.
func (c *Client) maintain() {
	now := time.Now()
	c.access.Lock()
	var fresh, retiring []*clientSession
	for _, s := range c.sessions {
		if s.dead.Load() {
			continue
		}
		if s.due(now) {
			retiring = append(retiring, s)
		} else {
			fresh = append(fresh, s)
		}
	}
	idle := c.idleLocked(now)
	need := !idle && len(fresh) < c.config.Sessions && !c.dialing && !now.Before(c.retryAt) && c.ctx.Err() == nil
	if need {
		c.dialing = true
		c.dials.Add(1)
	}
	// A retiring session goes once its replacements are up; until then it
	// still carries its flows.
	var retire []*clientSession
	if idle {
		retire = append(fresh, retiring...)
	} else if len(fresh) >= c.config.Sessions {
		retire = retiring
	}
	c.access.Unlock()

	for _, s := range retire {
		c.retire(s)
	}
	if need {
		go c.dialSession()
	}
}

func (c *Client) dialSession() {
	defer c.dials.Done()
	ctx, cancel := context.WithTimeout(c.ctx, 2*c.config.Session.HandshakeTimeout+5*time.Second)
	defer cancel()
	s, err := c.newSession(ctx)
	c.access.Lock()
	c.dialing = false
	if err != nil {
		c.failures++
		backoff := retryMin << min(c.failures-1, 6)
		if backoff > retryMax {
			backoff = retryMax
		}
		c.retryAt = time.Now().Add(backoff)
		c.lastErr = err
		c.signalLocked()
		c.access.Unlock()
		if c.config.Logger != nil && c.ctx.Err() == nil {
			c.config.Logger.WarnContext(c.ctx, "faketcp: session failed: ", err, "; retry in ", backoff)
		}
		return
	}
	if c.ctx.Err() != nil {
		c.access.Unlock()
		s.Close()
		return
	}
	c.failures = 0
	c.lastErr = nil
	c.sessions = append(c.sessions, s)
	c.signalLocked()
	c.access.Unlock()
	if c.config.Logger != nil {
		c.config.Logger.DebugContext(c.ctx, "faketcp: session up")
	}
	c.poke()
}

// signalLocked wakes the goroutines waiting for sessions to change. The
// caller holds access.
func (c *Client) signalLocked() {
	close(c.changed)
	c.changed = make(chan struct{})
}

func (c *Client) newSession(ctx context.Context) (*clientSession, error) {
	link, keys, err := c.config.Dial(ctx)
	if err != nil {
		return nil, err
	}
	session := NewSession(link, keys, true, c.config.Session)
	cs := &clientSession{Session: session, createdAt: time.Now()}
	if c.config.MaxLifetime > 0 {
		lifetime := c.config.MaxLifetime
		if c.config.LifetimeJitter > 0 {
			j, _ := rand.Int(rand.Reader, big.NewInt(int64(c.config.LifetimeJitter)))
			lifetime -= time.Duration(j.Int64())
		}
		cs.retireAt = cs.createdAt.Add(lifetime)
	}
	err = session.Start(ctx, func(typ byte, body []byte) {
		c.handle(cs, typ, body)
	}, func(err error) {
		c.sessionClosed(cs, err)
	})
	if err != nil {
		return nil, err
	}
	return cs, nil
}

// due reports whether the session should be replaced: it is past its
// lifetime, or has used most of what its keys allow.
func (s *clientSession) due(now time.Time) bool {
	if !s.retireAt.IsZero() && now.After(s.retireAt) {
		return true
	}
	stats := s.Stats()
	return stats.TxRecords >= RetireRecords || stats.RxRecords >= RetireRecords
}

// retire moves the session's flows to the others and closes it.
func (c *Client) retire(s *clientSession) {
	s.dead.Store(true)
	c.detachFlows(s)
	go s.Close()
}

func (c *Client) sessionClosed(s *clientSession, err error) {
	s.dead.Store(true)
	if err != nil && c.config.Logger != nil && c.ctx.Err() == nil {
		c.config.Logger.InfoContext(c.ctx, "faketcp: session closed: ", err)
	}
	c.access.Lock()
	for i, it := range c.sessions {
		if it == s {
			c.sessions = append(c.sessions[:i], c.sessions[i+1:]...)
			break
		}
	}
	c.signalLocked()
	c.access.Unlock()
	c.detachFlows(s)
	c.poke()
}

// detachFlows unbinds the flows from s; each binds to another session at
// its next write, where it opens itself again.
func (c *Client) detachFlows(s *clientSession) {
	c.access.Lock()
	defer c.access.Unlock()
	for _, flow := range c.flows {
		if flow.session.CompareAndSwap(s, nil) {
			flow.acked.Store(false)
			s.flows.Add(-1)
		}
	}
}

// ResetSessions aborts every session and dials new ones at once, for when
// the network path changed (another default interface or address): the
// old sessions' 4-tuples are gone, and waiting for their heartbeats to fail
// would leave flows without a path.
func (c *Client) ResetSessions() {
	c.access.Lock()
	sessions := append([]*clientSession(nil), c.sessions...)
	c.failures = 0
	c.retryAt = time.Time{}
	c.access.Unlock()
	for _, s := range sessions {
		s.dead.Store(true)
		go s.Abort(ErrPathChanged)
	}
	c.poke()
}

// pick returns the live session with the fewest flows.
func (c *Client) pick() *clientSession {
	c.access.Lock()
	defer c.access.Unlock()
	var best *clientSession
	now := time.Now()
	for _, s := range c.sessions {
		if s.dead.Load() {
			continue
		}
		retiring := s.due(now)
		if best == nil {
			best = s
			continue
		}
		bestRetiring := best.due(now)
		if bestRetiring && !retiring || bestRetiring == retiring && s.flows.Load() < best.flows.Load() {
			best = s
		}
	}
	return best
}

// waitSession waits until a session is up or the dial fails.
func (c *Client) waitSession(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, waitSession)
	defer cancel()
	c.access.Lock()
	c.demandAt = time.Now()
	c.access.Unlock()
	for {
		c.access.Lock()
		live := c.liveLocked()
		failed := c.failures > 0 && !c.dialing
		lastErr := c.lastErr
		changed := c.changed
		c.access.Unlock()
		if live > 0 {
			return nil
		}
		if failed {
			return E.Cause(lastErr, ErrUnavailable.Error())
		}
		c.poke()
		select {
		case <-changed:
		case <-ctx.Done():
			return E.Cause(ctx.Err(), ErrUnavailable.Error())
		}
	}
}

// ListenPacket opens a flow whose default destination is destination. It
// returns an error wrapping ErrUnavailable when no session is up.
func (c *Client) ListenPacket(ctx context.Context, destination M.Socksaddr) (net.PacketConn, error) {
	err := c.waitSession(ctx)
	if err != nil {
		return nil, err
	}
	var idBytes [8]byte
	rand.Read(idBytes[:])
	flow := &clientFlow{
		client:      c,
		id:          binary.BigEndian.Uint64(idBytes[:]),
		destination: destination.Unwrap(),
		queue:       newPacketQueue(),
	}
	c.access.Lock()
	if c.ctx.Err() != nil {
		c.access.Unlock()
		return nil, E.Cause(os.ErrClosed, ErrUnavailable.Error())
	}
	c.flows[flow.id] = flow
	c.access.Unlock()
	return flow, nil
}

func (c *Client) handle(s *clientSession, typ byte, body []byte) {
	id, rest, err := readFlowID(body)
	if err != nil {
		return
	}
	c.access.Lock()
	flow := c.flows[id]
	c.access.Unlock()
	if flow == nil {
		return
	}
	switch typ {
	case msgFlowAck:
		if flow.session.Load() == s {
			flow.acked.Store(true)
		}
	case msgFlowUnknown, msgFlowClose:
		// The server forgot the flow; the next write opens it again.
		flow.acked.Store(false)
	case msgData:
		if flow.session.Load() == s {
			flow.acked.Store(true)
		}
		flow.queue.push(rest, flow.destination)
	case msgDataAddr:
		addr, payload, err := readAddr(rest)
		if err != nil {
			return
		}
		if flow.session.Load() == s {
			flow.acked.Store(true)
		}
		flow.queue.push(payload, addr)
	}
}

// clientFlow is one UDP flow, a net.PacketConn.
type clientFlow struct {
	client      *Client
	id          uint64
	destination M.Socksaddr
	queue       *packetQueue
	session     atomic.Pointer[clientSession]
	acked       atomic.Bool
	closed      atomic.Bool
	dropped     atomic.Uint64
}

func (f *clientFlow) bind() *clientSession {
	for {
		s := f.session.Load()
		if s != nil && !s.dead.Load() {
			return s
		}
		next := f.client.pick()
		if next == nil {
			return nil
		}
		if f.session.CompareAndSwap(s, next) {
			if s != nil {
				s.flows.Add(-1)
			}
			next.flows.Add(1)
			f.acked.Store(false)
			if f.closed.Load() && f.session.CompareAndSwap(next, nil) {
				// Close ran meanwhile and saw no session to give back.
				next.flows.Add(-1)
				return nil
			}
			return next
		}
	}
}

func (f *clientFlow) ReadFrom(p []byte) (int, net.Addr, error) {
	packet, err := f.queue.pop()
	if err != nil {
		return 0, nil, err
	}
	n := copy(p, packet.data)
	if packet.addr.IsFqdn() {
		return n, packet.addr, nil
	}
	return n, packet.addr.UDPAddr(), nil
}

func (f *clientFlow) WriteTo(p []byte, addr net.Addr) (int, error) {
	if f.closed.Load() {
		return 0, os.ErrClosed
	}
	destination := f.destination
	if addr != nil {
		if to := M.SocksaddrFromNet(addr); to.IsValid() {
			destination = to.Unwrap()
		}
	}
	s := f.bind()
	if s == nil {
		// Like a datagram sent on a path that is down; the pool is
		// reconnecting.
		f.dropped.Add(1)
		f.client.poke()
		return len(p), nil
	}
	body := make([]byte, 0, 8+M.SocksaddrSerializer.AddrPortLen(f.destination)+M.SocksaddrSerializer.AddrPortLen(destination)+len(p))
	body = appendFlowID(body, f.id)
	toDefault := destination == f.destination
	if !f.acked.Load() {
		body = appendAddr(body, f.destination)
		header := len(body)
		// A datagram to the default destination rides in the open, when
		// the address and the datagram fit together.
		inline := toDefault
		if inline {
			body = append(body, p...)
		}
		err := s.WriteMessage(msgOpen, body)
		if err == ErrTooLarge && inline {
			inline = false
			err = s.WriteMessage(msgOpen, body[:header])
		}
		if err == ErrTooLarge {
			f.dropped.Add(1)
		}
		if err != nil || inline {
			return len(p), nil
		}
		body = appendFlowID(body[:0], f.id)
	}
	typ := byte(msgData)
	if !toDefault {
		typ = msgDataAddr
		body = appendAddr(body, destination)
	}
	body = append(body, p...)
	err := s.WriteMessage(typ, body)
	if err == ErrTooLarge {
		// A datagram larger than the path takes is lost, as on a link with
		// a smaller MTU; applications that care probe for the size.
		f.dropped.Add(1)
	}
	return len(p), nil
}

func (f *clientFlow) Close() error {
	if !f.closed.CompareAndSwap(false, true) {
		return nil
	}
	f.queue.close()
	c := f.client
	c.access.Lock()
	delete(c.flows, f.id)
	c.access.Unlock()
	if s := f.session.Swap(nil); s != nil {
		s.flows.Add(-1)
		if !s.dead.Load() {
			s.WriteMessage(msgFlowClose, appendFlowID(nil, f.id))
		}
	}
	return nil
}

func (f *clientFlow) LocalAddr() net.Addr {
	return &net.UDPAddr{}
}

func (f *clientFlow) SetDeadline(t time.Time) error {
	f.queue.setDeadline(t)
	return nil
}

func (f *clientFlow) SetReadDeadline(t time.Time) error {
	f.queue.setDeadline(t)
	return nil
}

func (f *clientFlow) SetWriteDeadline(time.Time) error {
	return nil
}

// MaxDatagram is the largest datagram a flow to the default destination
// carries on the current sessions, or 0 when none is up.
func (c *Client) MaxDatagram() int {
	s := c.pick()
	if s == nil {
		return 0
	}
	return s.MaxPlaintext() - 8
}
