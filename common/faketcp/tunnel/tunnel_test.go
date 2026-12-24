package tunnel

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sagernet/sing-box/common/faketcp"
	"github.com/sagernet/sing/common/buf"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
)

func TestRecords(t *testing.T) {
	client, server := testKeys(t)
	seal := func(k *Keys, plaintext []byte) []byte {
		record := make([]byte, Overhead+len(plaintext))
		copy(record[counterLen:], plaintext)
		k.send.seal(record)
		return record
	}
	var records [][]byte
	for i := 0; i < 5; i++ {
		records = append(records, seal(client, []byte{byte(i), 'x'}))
	}
	// Out of order is fine, each record once.
	for _, i := range []int{3, 0, 4, 1, 2} {
		pt, err := server.recv.open(append([]byte(nil), records[i]...))
		if err != nil || pt[0] != byte(i) {
			t.Fatalf("record %d: %v %v", i, pt, err)
		}
	}
	if _, err := server.recv.open(append([]byte(nil), records[2]...)); !errors.Is(err, errReplay) {
		t.Fatalf("replay: %v", err)
	}
	tampered := seal(client, []byte("hello"))
	tampered[len(tampered)-1] ^= 1
	if _, err := server.recv.open(tampered); !errors.Is(err, errAuth) {
		t.Fatalf("tampered: %v", err)
	}
	// The client's own records do not open with the client's receive key.
	if _, err := client.recv.open(seal(client, []byte("x"))); err == nil {
		t.Fatal("record opened with the wrong direction's key")
	}
	// A different password derives different keys.
	ck, _ := NewKeyPair()
	sk, _ := NewKeyPair()
	c1, _ := DeriveKeys(ck, sk.Public(), testPassword, ck.Public(), sk.Public(), true)
	s2, _ := DeriveKeys(sk, ck.Public(), [32]byte{1}, ck.Public(), sk.Public(), false)
	if _, err := s2.recv.open(seal(c1, []byte("x"))); err == nil {
		t.Fatal("record opened with another password's key")
	}
	// The counter does not show: consecutive records start differently.
	a, b := seal(client, []byte("aaaaaaaaaaaaaaaa")), seal(client, []byte("aaaaaaaaaaaaaaaa"))
	if bytes.Equal(a[:6], b[:6]) {
		t.Fatal("counters look unmasked")
	}
}

func TestReplayWindow(t *testing.T) {
	var w replayWindow
	accept := func(n uint64) bool {
		if !w.check(n) {
			return false
		}
		w.update(n)
		return true
	}
	if !accept(10) || accept(10) || !accept(5) || accept(5) {
		t.Fatal("basic")
	}
	if !accept(10 + windowSize) {
		t.Fatal("window slide")
	}
	if accept(10) || accept(5) {
		t.Fatal("too old accepted")
	}
	if !accept(11 + windowSize/2) {
		t.Fatal("inside the window")
	}
	if !accept(1 << 40) {
		t.Fatal("jump")
	}
	if accept(10 + windowSize) {
		t.Fatal("old after jump")
	}
}

func TestOfferAnswer(t *testing.T) {
	k, _ := NewKeyPair()
	o, err := ParseOffer(Offer{Public: k.Public(), Heartbeat: 7 * time.Second}.Marshal())
	if err != nil || !bytes.Equal(o.Public, k.Public()) || o.Heartbeat != 7*time.Second {
		t.Fatal(o, err)
	}
	a, err := ParseAnswer(Answer{Public: k.Public()}.Marshal())
	if err != nil || !bytes.Equal(a.Public, k.Public()) {
		t.Fatal(a, err)
	}
	if _, err := ParseOffer([]byte{2}); err == nil {
		t.Fatal("bad offer parsed")
	}
}

type testEnv struct {
	t       *testing.T
	server  *Server
	client  *Client
	access  sync.Mutex
	links   []*mockLink // client ends, in dial order
	routes  atomic.Int32
	serving sync.WaitGroup
	dialErr atomic.Pointer[error]
	path    func(l *mockLink) func(*faketcp.Segment) bool
}

func fastSession() SessionConfig {
	return SessionConfig{
		Heartbeat:        100 * time.Millisecond,
		DeadAfter:        400 * time.Millisecond,
		SuspectTimeout:   200 * time.Millisecond,
		HandshakeTimeout: 500 * time.Millisecond,
	}
}

func newTestEnv(t *testing.T, sessions int) *testEnv {
	return newTestEnvWith(t, sessions, ServerConfig{})
}

func newTestEnvWith(t *testing.T, sessions int, config ServerConfig) *testEnv {
	env := &testEnv{t: t}
	route := config.Route
	env.server = NewServer(ServerConfig{
		MaxSessions: config.MaxSessions,
		MaxFlows:    config.MaxFlows,
		Session:     fastSession(),
		Route: func(ctx context.Context, conn N.PacketConn, destination M.Socksaddr, onClose N.CloseHandlerFunc) {
			env.routes.Add(1)
			if route != nil {
				route(ctx, conn, destination, onClose)
				return
			}
			// An echo server: every datagram goes back from where it went.
			for {
				buffer := buf.NewPacket()
				addr, err := conn.ReadPacket(buffer)
				if err != nil {
					buffer.Release()
					onClose(err)
					return
				}
				conn.WritePacket(buffer, addr)
			}
		},
	})
	env.client = NewClient(context.Background(), ClientConfig{
		Sessions: sessions,
		Session:  fastSession(),
		Dial: func(ctx context.Context) (Link, *Keys, error) {
			if err := env.dialErr.Load(); err != nil {
				return nil, nil, *err
			}
			c, s := newMockPair()
			s.handover = true
			if env.path != nil {
				c.setPath(env.path(c))
				s.setPath(env.path(s))
			}
			ck, sk := testKeys(t)
			env.access.Lock()
			env.links = append(env.links, c)
			env.access.Unlock()
			env.serving.Add(1)
			go func() {
				defer env.serving.Done()
				env.server.Serve(context.Background(), handoverLink{s}, sk, "user", fastSession().Heartbeat)
			}()
			return c, ck, nil
		},
	})
	t.Cleanup(func() {
		env.client.Close()
		env.access.Lock()
		for _, l := range env.links {
			l.Close()
			l.peer.Close()
		}
		env.access.Unlock()
		env.serving.Wait()
	})
	return env
}

func (env *testEnv) link(i int) *mockLink {
	env.access.Lock()
	defer env.access.Unlock()
	return env.links[i]
}

var (
	echoAddr  = M.SocksaddrFrom(netip.MustParseAddr("192.0.2.1"), 53)
	otherAddr = M.SocksaddrFrom(netip.MustParseAddr("2001:db8::1"), 3478)
)

func roundTrip(t *testing.T, conn net.PacketConn, to M.Socksaddr, payload []byte, timeout time.Duration) (M.Socksaddr, bool) {
	t.Helper()
	_, err := conn.WriteTo(payload, to.UDPAddr())
	if err != nil {
		t.Fatal(err)
	}
	conn.SetReadDeadline(time.Now().Add(timeout))
	defer conn.SetReadDeadline(time.Time{})
	b := make([]byte, 2048)
	for {
		n, addr, err := conn.ReadFrom(b)
		if err != nil {
			return M.Socksaddr{}, false
		}
		if bytes.Equal(b[:n], payload) {
			return M.SocksaddrFromNet(addr).Unwrap(), true
		}
	}
}

func TestFlowEcho(t *testing.T) {
	env := newTestEnv(t, 2)
	conn, err := env.client.ListenPacket(context.Background(), echoAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	from, ok := roundTrip(t, conn, echoAddr, []byte("hello"), time.Second)
	if !ok || from != echoAddr {
		t.Fatalf("echo from %v ok=%v", from, ok)
	}
	// Another destination on the same flow is carried with its address.
	from, ok = roundTrip(t, conn, otherAddr, []byte("other"), time.Second)
	if !ok || from != otherAddr {
		t.Fatalf("echo from %v ok=%v, want %v", from, ok, otherAddr)
	}
	for i := 0; i < 50; i++ {
		if _, ok := roundTrip(t, conn, echoAddr, []byte{byte(i), 1, 2, 3}, time.Second); !ok {
			t.Fatalf("round trip %d lost", i)
		}
	}
	if n := env.routes.Load(); n != 1 {
		t.Fatalf("routed %d times, want 1", n)
	}
	// The client opened its flow once, then sent data only.
	conn.Close()
	waitFor(t, time.Second, "server to forget the flow", func() bool { return env.server.FlowCount() == 0 })
}

func TestServerEstablishesBeforeReplying(t *testing.T) {
	env := newTestEnv(t, 1)
	waitFor(t, 2*time.Second, "a session", func() bool { return env.client.Available() && env.client.pick() != nil })
	server := env.link(0).peer
	if n := server.established.Load(); n != 1 {
		t.Fatalf("Establish called %d times", n)
	}
}

func TestOversizedDatagramIsDropped(t *testing.T) {
	env := newTestEnv(t, 1)
	conn, err := env.client.ListenPacket(context.Background(), echoAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	max := env.client.MaxDatagram()
	if max <= 0 || max > 1448 {
		t.Fatalf("MaxDatagram %d", max)
	}
	roundTrip(t, conn, echoAddr, []byte("open"), time.Second)
	if _, ok := roundTrip(t, conn, echoAddr, make([]byte, max), time.Second); !ok {
		t.Fatal("largest datagram lost")
	}
	big := bytes.Repeat([]byte{7}, max+1)
	if n, err := conn.WriteTo(big, echoAddr.UDPAddr()); err != nil || n != len(big) {
		t.Fatalf("oversized write: %d %v", n, err)
	}
	if f := conn.(*clientFlow); f.dropped.Load() != 1 {
		t.Fatalf("dropped %d", f.dropped.Load())
	}
}

func TestFlowMovesWhenSessionDies(t *testing.T) {
	env := newTestEnv(t, 2)
	conn, err := env.client.ListenPacket(context.Background(), echoAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, ok := roundTrip(t, conn, echoAddr, []byte("before"), time.Second); !ok {
		t.Fatal("echo lost")
	}
	waitFor(t, 2*time.Second, "two sessions", func() bool {
		env.client.access.Lock()
		defer env.client.access.Unlock()
		return env.client.liveLocked() == 2
	})
	// The path of the flow's session goes silent both ways, as when a
	// middlebox loses its state.
	flow := conn.(*clientFlow)
	s := flow.session.Load()
	env.access.Lock()
	for _, l := range env.links {
		if l == s.link.(*mockLink) {
			l.setPath(func(*faketcp.Segment) bool { return false })
			l.peer.setPath(func(*faketcp.Segment) bool { return false })
		}
	}
	env.access.Unlock()
	waitFor(t, 2*time.Second, "the session to be declared dead", func() bool { return s.dead.Load() })
	if !errors.Is(s.Err(), ErrPeerDead) {
		t.Fatalf("session ended with %v", s.Err())
	}
	if _, ok := roundTrip(t, conn, echoAddr, []byte("after"), time.Second); !ok {
		t.Fatal("echo lost after the move")
	}
	if flow.session.Load() == s {
		t.Fatal("flow still on the dead session")
	}
	// Same flow on the server: routed once.
	if n := env.routes.Load(); n != 1 {
		t.Fatalf("routed %d times, want 1", n)
	}
	// The pool replaces the dead session.
	waitFor(t, 3*time.Second, "a replacement", func() bool {
		env.client.access.Lock()
		defer env.client.access.Unlock()
		return env.client.liveLocked() == 2
	})
}

func TestInjectedResetIsIgnored(t *testing.T) {
	env := newTestEnv(t, 1)
	conn, err := env.client.ListenPacket(context.Background(), echoAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	roundTrip(t, conn, echoAddr, []byte("x"), time.Second)
	s := conn.(*clientFlow).session.Load()
	link := s.link.(*mockLink)
	link.deliver(faketcp.Segment{Flags: faketcp.FlagRST | faketcp.FlagACK})
	link.deliver(faketcp.Segment{Flags: faketcp.FlagFIN | faketcp.FlagACK})
	time.Sleep(3 * fastSession().SuspectTimeout)
	if s.dead.Load() {
		t.Fatalf("session died after an injected reset: %v", s.Err())
	}
	if s.Stats().RxResets != 2 {
		t.Fatalf("resets %d", s.Stats().RxResets)
	}
	if _, ok := roundTrip(t, conn, echoAddr, []byte("y"), time.Second); !ok {
		t.Fatal("echo lost")
	}
}

func TestResetThenSilenceKills(t *testing.T) {
	env := newTestEnv(t, 1)
	conn, err := env.client.ListenPacket(context.Background(), echoAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	s := conn.(*clientFlow).bind()
	link := s.link.(*mockLink)
	link.setPath(func(*faketcp.Segment) bool { return false })
	start := time.Now()
	link.deliver(faketcp.Segment{Flags: faketcp.FlagRST | faketcp.FlagACK})
	<-s.Done()
	if !errors.Is(s.Err(), ErrReset) {
		t.Fatalf("ended with %v", s.Err())
	}
	if d := time.Since(start); d > fastSession().DeadAfter {
		t.Fatalf("took %v: the reset did not shorten the wait", d)
	}
	if link.countFlags(faketcp.FlagRST|faketcp.FlagACK) == 0 {
		t.Fatal("no RST sent when killing the session")
	}
}

func TestGracefulClose(t *testing.T) {
	env := newTestEnv(t, 1)
	waitFor(t, 2*time.Second, "a session", func() bool { return env.client.pick() != nil })
	s := env.client.pick()
	client := s.link.(*mockLink)
	server := client.peer
	s.Close()
	if s.Err() != nil {
		t.Fatalf("closer ended with %v", s.Err())
	}
	waitFor(t, time.Second, "server end closed", func() bool {
		select {
		case <-server.closed:
			return true
		default:
			return false
		}
	})
	if client.countFlags(faketcp.FlagFIN|faketcp.FlagACK) != 1 || server.countFlags(faketcp.FlagFIN|faketcp.FlagACK) != 1 {
		t.Fatal("FIN not exchanged both ways")
	}
	if client.countFlags(faketcp.FlagRST|faketcp.FlagACK) != 0 {
		t.Fatal("RST on a graceful close")
	}
}

func TestHandshakeFailureMakesUnavailable(t *testing.T) {
	server := NewServer(ServerConfig{Session: fastSession(), Route: func(context.Context, N.PacketConn, M.Socksaddr, N.CloseHandlerFunc) {}})
	var serving sync.WaitGroup
	defer serving.Wait()
	client := NewClient(context.Background(), ClientConfig{
		Sessions: 1,
		Session:  fastSession(),
		Dial: func(ctx context.Context) (Link, *Keys, error) {
			c, s := newMockPair()
			// A transparent proxy in the path: nothing of ours arrives.
			c.setPath(func(*faketcp.Segment) bool { return false })
			ck, sk := testKeys(t)
			serving.Add(1)
			go func() {
				defer serving.Done()
				server.Serve(context.Background(), handoverLink{s}, sk, "user", 0)
			}()
			return c, ck, nil
		},
	})
	defer client.Close()
	_, err := client.ListenPacket(context.Background(), echoAddr)
	if err == nil || !strings.Contains(err.Error(), ErrUnavailable.Error()) {
		t.Fatalf("ListenPacket: %v", err)
	}
	if client.Available() {
		t.Fatal("available after a failed handshake")
	}
}

func TestPureAckPacing(t *testing.T) {
	env := newTestEnv(t, 1)
	conn, err := env.client.ListenPacket(context.Background(), echoAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	roundTrip(t, conn, echoAddr, []byte("x"), time.Second)
	s := conn.(*clientFlow).session.Load()
	client := s.link.(*mockLink)
	before := client.countFlags(faketcp.FlagACK)
	// Only the server sends: the client must acknowledge with pure ACKs.
	var server *Session
	env.server.access.Lock()
	for _, f := range env.server.flows {
		server = f.session.Load()
	}
	env.server.access.Unlock()
	// A message type the client ignores, so it has nothing to answer.
	payload := make([]byte, 1000)
	const n = 400
	for i := 0; i < n; i++ {
		if err := server.WriteMessage(0x7f, payload); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(5 * DefaultAckInterval)
	acks := client.countFlags(faketcp.FlagACK) - before
	if want := int64(n * 1000 / DefaultAckBytes); acks < want {
		t.Fatalf("receiver sent %d pure ACKs for %d bytes, want at least %d", acks, n*1000, want)
	}
}

func TestLossyPath(t *testing.T) {
	env := newTestEnv(t, 2)
	env.path = func(l *mockLink) func(*faketcp.Segment) bool { return lossy(l, 0.05, 0.2) }
	// The first sessions dialed before path was set; force new ones.
	env.client.Close()
	env.client = NewClient(context.Background(), ClientConfig{
		Sessions: 2,
		Session:  fastSession(),
		Dial:     env.client.config.Dial,
	})
	defer env.client.Close()
	conn, err := env.client.ListenPacket(context.Background(), echoAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ok := 0
	for i := 0; i < 200; i++ {
		if _, got := roundTrip(t, conn, echoAddr, []byte{byte(i), byte(i >> 8), 9}, 50*time.Millisecond); got {
			ok++
		}
	}
	// Each round trip crosses the path twice: about 0.95^2 arrive.
	if ok < 150 {
		t.Fatalf("only %d/200 round trips", ok)
	}
}

// A new flow's first datagram is the largest one: it does not fit in the
// open with the address, and goes on its own after it.
func TestFirstDatagramAtMaxSize(t *testing.T) {
	env := newTestEnv(t, 1)
	conn, err := env.client.ListenPacket(context.Background(), echoAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	max := env.client.MaxDatagram()
	if _, ok := roundTrip(t, conn, echoAddr, bytes.Repeat([]byte{9}, max), time.Second); !ok {
		t.Fatal("first datagram of the largest size lost")
	}
	if f := conn.(*clientFlow); f.dropped.Load() != 0 {
		t.Fatalf("dropped %d", f.dropped.Load())
	}
}

func TestServerFlowLimit(t *testing.T) {
	env := newTestEnvWith(t, 1, ServerConfig{MaxFlows: 2})
	var conns []net.PacketConn
	for i := 0; i < 3; i++ {
		conn, err := env.client.ListenPacket(context.Background(), echoAddr)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		conns = append(conns, conn)
	}
	for i, conn := range conns[:2] {
		if _, ok := roundTrip(t, conn, echoAddr, []byte{byte(i)}, time.Second); !ok {
			t.Fatalf("flow %d lost", i)
		}
	}
	if _, ok := roundTrip(t, conns[2], echoAddr, []byte("third"), 300*time.Millisecond); ok {
		t.Fatal("flow past the limit was carried")
	}
	if n := env.server.FlowCount(); n != 2 {
		t.Fatalf("server carries %d flows", n)
	}
	// Room again once one closes.
	conns[0].Close()
	waitFor(t, time.Second, "the server to forget a flow", func() bool { return env.server.FlowCount() == 1 })
	waitFor(t, 2*time.Second, "the third flow", func() bool {
		_, ok := roundTrip(t, conns[2], echoAddr, []byte("third"), 200*time.Millisecond)
		return ok
	})
}

func TestReserve(t *testing.T) {
	server := NewServer(ServerConfig{MaxSessions: 2})
	a := ClientID("", [32]byte{1})
	b := ClientID("", [32]byte{2})
	r1, err := server.Reserve(a)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = server.Reserve(a); err != nil {
		t.Fatal(err)
	}
	if _, err = server.Reserve(a); !errors.Is(err, ErrTooManySessions) {
		t.Fatalf("third session: %v", err)
	}
	// Another password is another client, even with the same name.
	if _, err = server.Reserve(b); err != nil {
		t.Fatal(err)
	}
	r1()
	r1()
	if _, err = server.Reserve(a); err != nil {
		t.Fatalf("after a release: %v", err)
	}
	if _, err = server.Reserve(a); !errors.Is(err, ErrTooManySessions) {
		t.Fatalf("a double release gave back two sessions: %v", err)
	}
}

func TestServerClose(t *testing.T) {
	env := newTestEnv(t, 1)
	conn, err := env.client.ListenPacket(context.Background(), echoAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, ok := roundTrip(t, conn, echoAddr, []byte("hi"), time.Second); !ok {
		t.Fatal("echo lost")
	}
	env.server.Close()
	if n := env.server.FlowCount(); n != 0 {
		t.Fatalf("%d flows after Close", n)
	}
	waitFor(t, 2*time.Second, "the session to end", func() bool {
		select {
		case <-env.link(0).peer.closed:
			return true
		default:
			return false
		}
	})
	if _, err := env.server.Reserve("x"); err == nil {
		t.Fatal("Reserve after Close")
	}
}

// The highest counters neither hang the window nor open.
func TestReplayWindowEdges(t *testing.T) {
	var w replayWindow
	done := make(chan struct{})
	go func() {
		w.update(^uint64(0))
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("update hangs at the largest counter")
	}
	client, server := testKeys(t)
	record := make([]byte, Overhead+1)
	client.send.counter = maxCounter
	client.send.seal(record)
	if _, err := server.recv.open(record); !errors.Is(err, errReplay) {
		t.Fatalf("record at maxCounter: %v", err)
	}
}

// A route still connecting holds its place in MaxFlows after its flow is
// closed, until the flow's context, cancelled by the close, ends it.
func TestRouteEndsWithFlow(t *testing.T) {
	cancelled := make(chan struct{}, 4)
	release := make(chan struct{})
	env := newTestEnvWith(t, 1, ServerConfig{
		MaxFlows: 1,
		Route: func(ctx context.Context, conn N.PacketConn, destination M.Socksaddr, onClose N.CloseHandlerFunc) {
			// Like a dial that takes long, and gives up with its context.
			<-ctx.Done()
			cancelled <- struct{}{}
			<-release
			onClose(ctx.Err())
		},
	})
	first, err := env.client.ListenPacket(context.Background(), echoAddr)
	if err != nil {
		t.Fatal(err)
	}
	first.WriteTo([]byte("open"), echoAddr.UDPAddr())
	waitFor(t, time.Second, "the first flow", func() bool { return env.server.FlowCount() == 1 })
	first.Close()
	select {
	case <-cancelled:
	case <-time.After(time.Second):
		t.Fatal("closing the flow did not cancel its route")
	}
	waitFor(t, time.Second, "the server to forget the flow", func() bool { return env.server.FlowCount() == 0 })

	// The route has not ended: a second flow is still past the limit.
	second, err := env.client.ListenPacket(context.Background(), echoAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	second.WriteTo([]byte("open"), echoAddr.UDPAddr())
	time.Sleep(200 * time.Millisecond)
	if n := env.server.FlowCount(); n != 0 {
		t.Fatalf("a flow was opened while the first route ran: %d", n)
	}
	close(release)
	waitFor(t, 2*time.Second, "the second flow", func() bool {
		second.WriteTo([]byte("open"), echoAddr.UDPAddr())
		return env.server.FlowCount() == 1
	})
}

// A suspended client closes its sessions when no flow uses them, and opens
// one again when a flow needs it.
func TestSuspendedClient(t *testing.T) {
	env := newTestEnv(t, 2)
	waitFor(t, 2*time.Second, "two sessions", func() bool {
		env.client.access.Lock()
		defer env.client.access.Unlock()
		return env.client.liveLocked() == 2
	})
	env.client.access.Lock()
	env.client.demandAt = time.Time{}
	env.client.access.Unlock()
	env.client.SetSuspended(true)
	waitFor(t, 2*time.Second, "the sessions to close", func() bool {
		env.client.access.Lock()
		defer env.client.access.Unlock()
		return env.client.liveLocked() == 0
	})
	conn, err := env.client.ListenPacket(context.Background(), echoAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, ok := roundTrip(t, conn, echoAddr, []byte("again"), 2*time.Second); !ok {
		t.Fatal("no session for a flow of a suspended client")
	}
}

func TestQueueBudget(t *testing.T) {
	budget := new(atomic.Int64)
	a, b := newPacketQueue(), newPacketQueue()
	for _, q := range []*packetQueue{a, b} {
		q.budget = budget
		q.budgetLimit = 1000
	}
	payload := make([]byte, 400)
	if !a.push(payload, echoAddr) || !b.push(payload, echoAddr) {
		t.Fatal("pushes within the budget failed")
	}
	if a.push(payload, echoAddr) {
		t.Fatal("push past the shared budget")
	}
	if _, err := a.pop(); err != nil {
		t.Fatal(err)
	}
	if !a.push(payload, echoAddr) {
		t.Fatal("push after a pop failed")
	}
	a.close()
	b.close()
	if n := budget.Load(); n != 0 {
		t.Fatalf("%d bytes counted after close", n)
	}
}

// A session closed before Start neither stalls Close nor runs after it.
func TestCloseBeforeStart(t *testing.T) {
	_, server := newMockPair()
	_, keys := testKeys(t)
	session := NewSession(server, keys, false, fastSession())
	closed := make(chan struct{})
	go func() {
		session.Close()
		close(closed)
	}()
	time.Sleep(50 * time.Millisecond)
	begin := time.Now()
	if err := session.Start(context.Background(), nil, nil); err == nil {
		t.Fatal("Start after Close succeeded")
	}
	<-closed
	if d := time.Since(begin); d > 500*time.Millisecond {
		t.Fatalf("Close took %v", d)
	}
	<-session.Done()
}
