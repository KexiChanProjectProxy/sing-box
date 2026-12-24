package tunnel

import (
	"context"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sagernet/sing/common/buf"
	E "github.com/sagernet/sing/common/exceptions"
	"github.com/sagernet/sing/common/logger"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
)

type ServerConfig struct {
	// Route carries a new flow to its destination. ctx has the values of
	// the session that opened the flow, which carry the user, and is
	// cancelled when the flow closes, not when that session ends. It may
	// block; it is called on its own goroutine, conn is closed when onClose
	// runs, and the flow counts against MaxFlows until then.
	Route func(ctx context.Context, conn N.PacketConn, destination M.Socksaddr, onClose N.CloseHandlerFunc)
	// FlowIdleTimeout forgets a flow that carried nothing for this long.
	// Zero is DefaultFlowIdleTimeout.
	FlowIdleTimeout time.Duration
	// MaxSessions and MaxFlows bound what one client (one user and
	// password) holds. Zero is DefaultMaxSessions and DefaultMaxFlows.
	MaxSessions int
	MaxFlows    int
	Session     SessionConfig
	Logger      logger.ContextLogger
}

const (
	DefaultFlowIdleTimeout = 5 * time.Minute
	DefaultMaxSessions     = 32
	DefaultMaxFlows        = 1024
	// maxQueued bounds the bytes a client's flows hold for their routes
	// to read; more are dropped.
	maxQueued = 32 << 20
	// A client's heartbeat sets how long the server waits for it; it is
	// kept within these bounds.
	MinHeartbeat = time.Second
	MaxHeartbeat = 2 * time.Minute
)

// ErrTooManySessions refuses a client's upgrade past MaxSessions.
var ErrTooManySessions = E.New("faketcp: too many sessions for this user")

// Server carries the flows of every session it serves. Flows belong to a
// user, not to a session, so a client can move a flow to another of its
// sessions and keep the flow's outbound socket.
type Server struct {
	config ServerConfig

	access    sync.Mutex
	flows     map[flowKey]*serverFlow
	userFlows map[string]int
	// queued is each client's byte budget, shared by its flows' queues.
	queued map[string]*atomic.Int64
	// reserved counts each client's sessions, from Reserve to the end of
	// Serve.
	reserved map[string]int
	sessions map[*Session]struct{}
	closed   bool
}

// A client is its credentials: user names are optional and need not be
// unique, so the password hash is part of the key.
type flowKey struct {
	client string
	id     uint64
}

func NewServer(config ServerConfig) *Server {
	if config.FlowIdleTimeout <= 0 {
		config.FlowIdleTimeout = DefaultFlowIdleTimeout
	}
	if config.MaxSessions <= 0 {
		config.MaxSessions = DefaultMaxSessions
	}
	if config.MaxFlows <= 0 {
		config.MaxFlows = DefaultMaxFlows
	}
	config.Session.setDefaults()
	return &Server{
		config:    config,
		flows:     make(map[flowKey]*serverFlow),
		userFlows: make(map[string]int),
		queued:    make(map[string]*atomic.Int64),
		reserved:  make(map[string]int),
		sessions:  make(map[*Session]struct{}),
	}
}

// ClientID identifies a client by its user name and password hash.
func ClientID(user string, passwordSha256 [32]byte) string {
	return string(passwordSha256[:]) + user
}

// Reserve takes one of the client's sessions, before its connection is
// taken over. The caller gives it back with the returned function, once,
// when the upgrade fails or Serve has returned.
func (s *Server) Reserve(client string) (func(), error) {
	s.access.Lock()
	defer s.access.Unlock()
	if s.closed {
		return nil, os.ErrClosed
	}
	if s.reserved[client] >= s.config.MaxSessions {
		return nil, ErrTooManySessions
	}
	s.reserved[client]++
	var once sync.Once
	return func() {
		once.Do(func() {
			s.access.Lock()
			defer s.access.Unlock()
			if s.reserved[client]--; s.reserved[client] <= 0 {
				delete(s.reserved, client)
			}
		})
	}, nil
}

// Serve runs one session of client (see ClientID) until it ends. heartbeat
// is the client's, from its offer.
func (s *Server) Serve(ctx context.Context, link Link, keys *Keys, client string, heartbeat time.Duration) error {
	config := s.config.Session
	if heartbeat > 0 {
		config.Heartbeat = min(max(heartbeat, MinHeartbeat), MaxHeartbeat)
		config.DeadAfter = 0
		config.setDefaults()
	}
	session := NewSession(link, keys, false, config)
	s.access.Lock()
	if s.closed {
		s.access.Unlock()
		link.Close()
		return os.ErrClosed
	}
	s.sessions[session] = struct{}{}
	s.access.Unlock()
	defer func() {
		s.access.Lock()
		delete(s.sessions, session)
		s.access.Unlock()
	}()
	err := session.Start(ctx, func(typ byte, body []byte) {
		s.handle(ctx, session, client, typ, body)
	}, nil)
	if err != nil {
		return err
	}
	<-session.Done()
	s.detach(session)
	return session.Err()
}

// Close ends every session and flow.
func (s *Server) Close() error {
	s.access.Lock()
	s.closed = true
	sessions := make([]*Session, 0, len(s.sessions))
	for session := range s.sessions {
		sessions = append(sessions, session)
	}
	flows := make([]*serverFlow, 0, len(s.flows))
	for _, flow := range s.flows {
		flows = append(flows, flow)
	}
	s.access.Unlock()
	for _, flow := range flows {
		flow.Close()
	}
	var wg sync.WaitGroup
	for _, session := range sessions {
		wg.Add(1)
		go func() {
			defer wg.Done()
			session.Close()
		}()
	}
	wg.Wait()
	return nil
}

// detach unbinds the flows from a session that ended. They stay, so the
// client can open them on another session.
func (s *Server) detach(session *Session) {
	s.access.Lock()
	defer s.access.Unlock()
	for _, flow := range s.flows {
		flow.session.CompareAndSwap(session, nil)
	}
}

func (s *Server) handle(ctx context.Context, session *Session, client string, typ byte, body []byte) {
	id, rest, err := readFlowID(body)
	if err != nil {
		return
	}
	key := flowKey{client: client, id: id}
	switch typ {
	case msgOpen:
		destination, payload, err := readAddr(rest)
		if err != nil {
			return
		}
		destination = destination.Unwrap()
		flow, created, full := s.open(ctx, session, key, destination)
		if full {
			session.WriteMessage(msgFlowClose, appendFlowID(nil, id))
			return
		}
		if flow == nil {
			return
		}
		if created {
			go s.config.Route(flow.ctx, flow, destination, func(error) { flow.routeDone() })
		}
		session.WriteMessage(msgFlowAck, appendFlowID(nil, id))
		if len(payload) > 0 {
			flow.queue.push(payload, destination)
		}
	case msgData, msgDataAddr:
		flow, alive := s.use(session, key)
		if !alive {
			return
		}
		if flow == nil {
			session.WriteMessage(msgFlowUnknown, appendFlowID(nil, id))
			return
		}
		destination := flow.destination
		payload := rest
		if typ == msgDataAddr {
			destination, payload, err = readAddr(rest)
			if err != nil {
				return
			}
			destination = destination.Unwrap()
		}
		flow.queue.push(payload, destination)
	case msgFlowClose:
		s.access.Lock()
		flow := s.flows[key]
		s.access.Unlock()
		if flow != nil {
			flow.Close()
		}
	}
}

// open finds or creates the flow and binds it to session, under access so
// that it cannot bind to a session detach has already passed. It reports
// full when the client is at MaxFlows; a flow counts against it until its
// route has ended.
func (s *Server) open(ctx context.Context, session *Session, key flowKey, destination M.Socksaddr) (flow *serverFlow, created, full bool) {
	s.access.Lock()
	defer s.access.Unlock()
	if s.closed || isDone(session) {
		return nil, false, false
	}
	flow = s.flows[key]
	if flow == nil {
		if s.userFlows[key.client] >= s.config.MaxFlows {
			return nil, false, true
		}
		flow = s.newFlow(ctx, key, destination)
		budget := s.queued[key.client]
		if budget == nil {
			budget = new(atomic.Int64)
			s.queued[key.client] = budget
		}
		flow.queue.budget = budget
		flow.queue.budgetLimit = maxQueued
		s.flows[key] = flow
		s.userFlows[key.client]++
		created = true
	}
	flow.use(session)
	return flow, created, false
}

// use binds the client's flow to session. alive is false when the session
// has ended.
func (s *Server) use(session *Session, key flowKey) (flow *serverFlow, alive bool) {
	s.access.Lock()
	defer s.access.Unlock()
	if isDone(session) {
		return nil, false
	}
	flow = s.flows[key]
	if flow != nil {
		flow.use(session)
	}
	return flow, true
}

func isDone(session *Session) bool {
	select {
	case <-session.Done():
		return true
	default:
		return false
	}
}

// newFlow makes a flow whose route outlives the session that opened it, and
// ends with the flow.
func (s *Server) newFlow(ctx context.Context, key flowKey, destination M.Socksaddr) *serverFlow {
	flow := &serverFlow{
		server:      s,
		key:         key,
		destination: destination,
		queue:       newPacketQueue(),
	}
	flow.ctx, flow.cancel = context.WithCancel(context.WithoutCancel(ctx))
	flow.lastUsed.Store(monoNow())
	flow.idle = time.AfterFunc(s.config.FlowIdleTimeout, flow.checkIdle)
	return flow
}

func (s *Server) forget(flow *serverFlow) {
	s.access.Lock()
	defer s.access.Unlock()
	if s.flows[flow.key] == flow {
		delete(s.flows, flow.key)
	}
}

// routeDone ends the flow and gives its place back to the client's
// MaxFlows, once its route has ended.
func (f *serverFlow) routeDone() {
	f.routeOnce.Do(func() {
		f.Close()
		s := f.server
		s.access.Lock()
		defer s.access.Unlock()
		if s.userFlows[f.key.client]--; s.userFlows[f.key.client] <= 0 {
			delete(s.userFlows, f.key.client)
			delete(s.queued, f.key.client)
		}
	})
}

// FlowCount is how many flows the server carries.
func (s *Server) FlowCount() int {
	s.access.Lock()
	defer s.access.Unlock()
	return len(s.flows)
}

// serverFlow is one client flow as an N.PacketConn for the router. Replies
// go out on the session the client used last.
type serverFlow struct {
	server      *Server
	key         flowKey
	destination M.Socksaddr
	queue       *packetQueue
	session     atomic.Pointer[Session]
	lastUsed    atomic.Int64
	ctx         context.Context
	cancel      context.CancelFunc
	// idleAccess orders checkIdle's re-arming with Close.
	idleAccess sync.Mutex
	idle       *time.Timer
	closed     bool
	closeOnce  sync.Once
	routeOnce  sync.Once
}

func (f *serverFlow) use(session *Session) {
	f.session.Store(session)
	f.lastUsed.Store(monoNow())
}

func (f *serverFlow) checkIdle() {
	f.idleAccess.Lock()
	if f.closed {
		f.idleAccess.Unlock()
		return
	}
	idle := time.Duration(monoNow() - f.lastUsed.Load())
	if idle < f.server.config.FlowIdleTimeout {
		f.idle.Reset(f.server.config.FlowIdleTimeout - idle)
		f.idleAccess.Unlock()
		return
	}
	f.idleAccess.Unlock()
	f.Close()
}

func (f *serverFlow) ReadPacket(buffer *buf.Buffer) (M.Socksaddr, error) {
	packet, err := f.queue.pop()
	if err != nil {
		return M.Socksaddr{}, err
	}
	_, err = buffer.Write(packet.data)
	return packet.addr, err
}

func (f *serverFlow) WritePacket(buffer *buf.Buffer, source M.Socksaddr) error {
	defer buffer.Release()
	session := f.session.Load()
	if session == nil {
		// The client's session died and it has not moved the flow yet.
		return nil
	}
	f.lastUsed.Store(monoNow())
	body := make([]byte, 0, 8+M.SocksaddrSerializer.AddrPortLen(source)+buffer.Len())
	body = appendFlowID(body, f.key.id)
	typ := byte(msgData)
	source = source.Unwrap()
	if source != f.destination {
		typ = msgDataAddr
		body = appendAddr(body, source)
	}
	body = append(body, buffer.Bytes()...)
	// A datagram that does not fit, or meets a session that just died, is
	// lost like any datagram; the flow itself goes on.
	session.WriteMessage(typ, body)
	return nil
}

func (f *serverFlow) Close() error {
	f.closeOnce.Do(func() {
		f.idleAccess.Lock()
		f.closed = true
		f.idle.Stop()
		f.idleAccess.Unlock()
		f.cancel()
		f.queue.close()
		f.server.forget(f)
		if session := f.session.Load(); session != nil {
			session.WriteMessage(msgFlowClose, appendFlowID(nil, f.key.id))
		}
	})
	return nil
}

func (f *serverFlow) LocalAddr() net.Addr {
	return &net.UDPAddr{}
}

func (f *serverFlow) SetDeadline(t time.Time) error {
	f.queue.setDeadline(t)
	return nil
}

func (f *serverFlow) SetReadDeadline(t time.Time) error {
	f.queue.setDeadline(t)
	return nil
}

func (f *serverFlow) SetWriteDeadline(time.Time) error {
	return nil
}
