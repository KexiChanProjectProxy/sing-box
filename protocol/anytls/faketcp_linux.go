//go:build (386 || amd64 || arm || arm64 || loong64 || mips64le || mipsle || ppc64le || riscv64) && linux

package anytls

import (
	"context"
	"crypto/sha256"
	"net"
	"slices"
	"sync/atomic"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/common/faketcp"
	"github.com/sagernet/sing-box/common/faketcp/tunnel"
	"github.com/sagernet/sing-box/option"
	tun "github.com/sagernet/sing-tun"
	"github.com/sagernet/sing/common"
	"github.com/sagernet/sing/common/auth"
	"github.com/sagernet/sing/common/control"
	E "github.com/sagernet/sing/common/exceptions"
	"github.com/sagernet/sing/common/logger"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/common/x/list"
	"github.com/sagernet/sing/service"
)

func fakeTCPDataplane(logger logger.ContextLogger, interfaces []string, mode faketcp.XDPMode) (*faketcp.Dataplane, error) {
	dataplane, err := faketcp.Acquire()
	if err != nil {
		return nil, E.Cause(err, "faketcp")
	}
	for _, name := range interfaces {
		err = attach(logger, dataplane, name, mode)
		if err != nil {
			dataplane.Release()
			return nil, E.Cause(err, "faketcp")
		}
	}
	return dataplane, nil
}

func attach(logger logger.ContextLogger, dataplane *faketcp.Dataplane, name string, mode faketcp.XDPMode) error {
	used, err := dataplane.Attach(name, mode)
	if err != nil {
		return err
	}
	if used == faketcp.XDPModeGeneric {
		logger.Warn("faketcp: ", name, " runs generic XDP, which needs GRO off: ethtool -K ", name, " gro off")
	}
	return nil
}

// takeOver registers the TCP socket under conn with the dataplane, on the
// interface that holds its local address. Without configured interfaces the
// programs are attached to it; with them it must be one of them.
func takeOver(logger logger.ContextLogger, dataplane *faketcp.Dataplane, conn net.Conn, interfaces []string, mode faketcp.XDPMode) (*faketcp.Flow, error) {
	tcpConn, isTCP := common.Cast[*net.TCPConn](conn)
	if !isTCP {
		return nil, E.New("faketcp: the connection is not a direct TCP connection")
	}
	// The socket's own interface if it is bound to one (bind_interface),
	// which is where its packets go, or else the one holding its address.
	device := faketcp.BoundDevice(tcpConn)
	if device == "" {
		var err error
		device, err = faketcp.InterfaceFor(M.AddrPortFromNet(tcpConn.LocalAddr()).Addr())
		if err != nil {
			return nil, err
		}
	}
	if len(interfaces) == 0 {
		err := attach(logger, dataplane, device, mode)
		if err != nil {
			return nil, err
		}
	} else if !slices.Contains(interfaces, device) {
		return nil, E.New("faketcp: the connection uses ", device, ", which is not in interface")
	}
	return dataplane.NewFlow(tcpConn, device)
}

type fakeTCPServer struct {
	inbound   *Inbound
	options   option.AnyTLSInboundFakeTCPOptions
	mode      faketcp.XDPMode
	dataplane *faketcp.Dataplane
	server    *tunnel.Server
}

func newFakeTCPServer(inbound *Inbound, options option.AnyTLSInboundFakeTCPOptions) (*fakeTCPServer, error) {
	s := &fakeTCPServer{inbound: inbound, options: options, mode: faketcp.XDPMode(options.XDPMode)}
	switch s.mode {
	case faketcp.XDPModeAuto, faketcp.XDPModeNative, faketcp.XDPModeGeneric:
	default:
		return nil, E.New("faketcp: unknown xdp_mode ", options.XDPMode)
	}
	s.server = tunnel.NewServer(tunnel.ServerConfig{
		Route:           s.route,
		FlowIdleTimeout: options.FlowIdleTimeout.Build(),
		Session:         tunnel.SessionConfig{Logger: inbound.logger},
		Logger:          inbound.logger,
	})
	return s, nil
}

func (s *fakeTCPServer) start() error {
	dataplane, err := fakeTCPDataplane(s.inbound.logger, s.options.Interface, s.mode)
	if err != nil {
		return err
	}
	s.dataplane = dataplane
	return nil
}

func (s *fakeTCPServer) close() error {
	s.server.Close()
	if s.dataplane != nil {
		s.dataplane.Release()
	}
	return nil
}

// handle answers a client's upgrade. The offer is checked and the keys
// derived before the connection is touched, so that a bad offer is refused
// on an intact session. The flow starts its handover before the answer is
// sent, so that whatever the client sends after reading it is captured
// rather than reaching the stream.
func (s *fakeTCPServer) handle(ctx context.Context, conn net.Conn, passwordSha256 [32]byte, offerBytes []byte) ([]byte, func(bool), error) {
	offer, err := tunnel.ParseOffer(offerBytes)
	if err != nil {
		return nil, nil, err
	}
	user, _ := auth.UserFromContext[string](ctx)
	client := tunnel.ClientID(user, passwordSha256)
	unreserve, err := s.server.Reserve(client)
	if err != nil {
		return nil, nil, err
	}
	key, err := tunnel.NewKeyPair()
	if err != nil {
		unreserve()
		return nil, nil, err
	}
	keys, err := tunnel.DeriveKeys(key, offer.Public, passwordSha256, offer.Public, key.Public(), false)
	if err != nil {
		unreserve()
		return nil, nil, err
	}
	flow, err := takeOver(s.inbound.logger, s.dataplane, conn, s.options.Interface, s.mode)
	if err != nil {
		unreserve()
		return nil, nil, err
	}
	err = flow.BeginHandover()
	if err != nil {
		// Never frozen: the session keeps using conn for the refusal.
		flow.Close()
		unreserve()
		return nil, nil, err
	}
	run := func(accepted bool) {
		// The client's session count includes flows still guarding their
		// tuple after closing.
		defer func() {
			go func() {
				<-flow.Released()
				unreserve()
			}()
		}()
		if !accepted {
			// The answer was not sent; the session closes conn.
			flow.Close()
			return
		}
		// conn is the handler's now: whatever ends the session, the flow
		// closes the socket.
		flow.Own()
		logger := s.inbound.logger
		logger.DebugContext(ctx, "faketcp: session from ", conn.RemoteAddr())
		err := s.server.Serve(ctx, flow, keys, client, offer.Heartbeat)
		if err != nil {
			logger.DebugContext(ctx, "faketcp: session ended: ", err)
		}
	}
	return tunnel.Answer{Public: key.Public()}.Marshal(), run, nil
}

// route carries a flow, which outlives the session that opened it: ctx is
// the flow's.
func (s *fakeTCPServer) route(ctx context.Context, conn N.PacketConn, destination M.Socksaddr, onClose N.CloseHandlerFunc) {
	var metadata adapter.InboundContext
	if sessionMetadata := adapter.ContextFrom(ctx); sessionMetadata != nil {
		metadata.Source = sessionMetadata.Source
	}
	metadata.Inbound = s.inbound.Tag()
	metadata.InboundType = s.inbound.Type()
	//nolint:staticcheck
	metadata.InboundDetour = s.inbound.listener.ListenOptions().Detour
	metadata.Destination = destination
	if userName, _ := auth.UserFromContext[string](ctx); userName != "" {
		metadata.User = userName
	}
	ctx = adapter.WithContext(ctx, &metadata)
	adapter.LogInboundPacket(s.inbound.logger, ctx, metadata)
	s.inbound.router.RoutePacketConnectionEx(ctx, conn, metadata, onClose)
}

type fakeTCPClient struct {
	outbound   *Outbound
	options    option.AnyTLSOutboundFakeTCPOptions
	mode       faketcp.XDPMode
	dataplane  *faketcp.Dataplane
	password   [32]byte
	client     atomic.Pointer[tunnel.Client]
	suspended  atomic.Bool
	noFallback bool

	monitor          tun.DefaultInterfaceMonitor
	monitorCallback  *list.Element[tun.DefaultInterfaceUpdateCallback]
	defaultInterface *control.Interface
}

func newFakeTCPClient(outbound *Outbound, options option.AnyTLSOutboundFakeTCPOptions, password string) (*fakeTCPClient, error) {
	c := &fakeTCPClient{
		outbound:   outbound,
		options:    options,
		mode:       faketcp.XDPMode(options.XDPMode),
		password:   sha256.Sum256([]byte(password)),
		noFallback: options.NoFallback,
	}
	switch c.mode {
	case faketcp.XDPModeAuto, faketcp.XDPModeNative, faketcp.XDPModeGeneric:
	default:
		return nil, E.New("faketcp: unknown xdp_mode ", options.XDPMode)
	}
	if options.LifetimeJitter > 0 && options.LifetimeJitter >= options.MaxLifetime {
		return nil, E.New("faketcp: lifetime_jitter must be less than max_lifetime")
	}
	return c, nil
}

func (c *fakeTCPClient) start(ctx context.Context) error {
	dataplane, err := fakeTCPDataplane(c.outbound.logger, c.options.Interface, c.mode)
	if err != nil {
		return err
	}
	c.dataplane = dataplane
	client := tunnel.NewClient(ctx, tunnel.ClientConfig{
		Dial:           c.dial,
		Sessions:       c.options.Sessions,
		MaxLifetime:    c.options.MaxLifetime.Build(),
		LifetimeJitter: c.options.LifetimeJitter.Build(),
		Session: tunnel.SessionConfig{
			Heartbeat: c.options.Heartbeat.Build(),
			Logger:    c.outbound.logger,
		},
		Logger: c.outbound.logger,
	})
	client.SetSuspended(c.suspended.Load())
	c.client.Store(client)
	if networkManager := service.FromContext[adapter.NetworkManager](ctx); networkManager != nil {
		c.monitor = networkManager.InterfaceMonitor()
	}
	if c.monitor != nil {
		c.defaultInterface = c.monitor.DefaultInterface()
		c.monitorCallback = c.monitor.RegisterCallback(c.interfaceUpdated)
	}
	return nil
}

// interfaceUpdated replaces the sessions when the default interface or its
// addresses change: a session's 4-tuple does not survive that, and its
// heartbeats would take a while to tell.
func (c *fakeTCPClient) interfaceUpdated(defaultInterface *control.Interface, flags int) {
	if defaultInterface == nil {
		return
	}
	last := c.defaultInterface
	c.defaultInterface = defaultInterface
	if last != nil && last.Index == defaultInterface.Index && slices.Equal(last.Addresses, defaultInterface.Addresses) {
		return
	}
	c.outbound.logger.Info("faketcp: default interface changed to ", defaultInterface.Name, ", replacing sessions")
	if client := c.client.Load(); client != nil {
		client.ResetSessions()
	}
}

func (c *fakeTCPClient) close() error {
	if c.monitorCallback != nil {
		c.monitor.UnregisterCallback(c.monitorCallback)
	}
	client := c.client.Swap(nil)
	if client == nil {
		return nil
	}
	err := client.Close()
	c.dataplane.Release()
	return err
}

// setSuspended follows the outbound's reference state: unreferenced, it
// keeps sessions only while flows use them.
func (c *fakeTCPClient) setSuspended(suspended bool) {
	c.suspended.Store(suspended)
	if client := c.client.Load(); client != nil {
		client.SetSuspended(suspended)
	}
}

// dial upgrades a new anytls connection. The flow is registered as soon as
// the TCP connection exists, so the dataplane sees the server's clock
// before the handover; it takes the socket over once the answer is read.
func (c *fakeTCPClient) dial(ctx context.Context) (tunnel.Link, *tunnel.Keys, error) {
	key, err := tunnel.NewKeyPair()
	if err != nil {
		return nil, nil, err
	}
	heartbeat := c.options.Heartbeat.Build()
	if heartbeat <= 0 {
		heartbeat = tunnel.DefaultHeartbeat
	}
	offer := tunnel.Offer{Public: key.Public(), Heartbeat: heartbeat}
	var flow *faketcp.Flow
	ctx = contextWithDialHook(ctx, func(conn net.Conn) error {
		var err error
		flow, err = takeOver(c.outbound.logger, c.dataplane, conn, c.options.Interface, c.mode)
		return err
	})
	conn, answerBytes, err := c.outbound.client.UpgradeFakeTCP(ctx, offer.Marshal())
	if err != nil {
		if flow != nil {
			flow.Close()
		}
		return nil, nil, err
	}
	// The socket is the flow's now; the stream wrapper is never closed, as
	// closing a TLS connection would write on the socket.
	if tracked, isTracked := conn.(*trackedConn); isTracked {
		tracked.tracker.untrack(tracked.id)
	}
	flow.Own()
	answer, err := tunnel.ParseAnswer(answerBytes)
	var keys *tunnel.Keys
	if err == nil {
		keys, err = tunnel.DeriveKeys(key, answer.Public, c.password, key.Public(), answer.Public, true)
	}
	if err == nil {
		err = flow.Establish()
	}
	if err != nil {
		flow.Close()
		return nil, nil, err
	}
	return flow, keys, nil
}

// listenPacket opens a flow, or returns false when the caller should fall
// back to anytls streams.
func (c *fakeTCPClient) listenPacket(ctx context.Context, destination M.Socksaddr) (net.PacketConn, bool, error) {
	client := c.client.Load()
	if client == nil || !client.Available() && !c.noFallback {
		if client == nil && c.noFallback {
			return nil, true, tunnel.ErrUnavailable
		}
		c.outbound.logger.DebugContext(ctx, "faketcp unavailable, using anytls streams")
		return nil, false, nil
	}
	conn, err := client.ListenPacket(ctx, destination)
	if err == nil {
		return conn, true, nil
	}
	if c.noFallback {
		return nil, true, err
	}
	c.outbound.logger.DebugContext(ctx, "faketcp unavailable, using anytls streams: ", err)
	return nil, false, nil
}
