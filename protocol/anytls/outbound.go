package anytls

import (
	"context"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/adapter/outbound"
	"github.com/sagernet/sing-box/common/dialer"
	"github.com/sagernet/sing-box/common/tls"
	"github.com/sagernet/sing-box/common/transportstats"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common"
	"github.com/sagernet/sing/common/bufio"
	E "github.com/sagernet/sing/common/exceptions"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/common/uot"

	anytls "github.com/anytls/sing-anytls"
)

func RegisterOutbound(registry *outbound.Registry) {
	outbound.Register[option.AnyTLSOutboundOptions](registry, C.TypeAnyTLS, NewOutbound)
}

var _ adapter.OutboundWithMultiplex = (*Outbound)(nil)

type Outbound struct {
	outbound.Adapter
	ctx           context.Context
	dialer        tls.Dialer
	server        M.Socksaddr
	tlsConfig     tls.Config
	clientOptions anytls.ClientConfig
	client        *anytls.Client
	uotClient     *uot.Client
	logger        log.StructuredLogger
	// forwardSource sends each connection's source to the server.
	forwardSource bool

	stats                 *transportstats.Collector
	conns                 connTracker
	localStatsUnavailable bool
	serverStatsRequested  atomic.Bool
	statsStart            sync.Once
	statsAccess           sync.Mutex
	statsCancel           context.CancelFunc
	serverReports         serverReports

	// dropIdle is set while nothing references the outbound, which suspends
	// its idle session pool; see SetKeepIdleConnections. It is guarded by
	// idleAccess.
	dropIdle   bool
	idleAccess sync.Mutex

	// fakeTCP carries UDP over faketcp connections, and is nil unless
	// faketcp is enabled.
	fakeTCP *fakeTCPClient
}

func NewOutbound(ctx context.Context, router adapter.Router, logger log.StructuredLogger, tag string, options option.AnyTLSOutboundOptions) (adapter.Outbound, error) {
	outbound := &Outbound{
		Adapter: outbound.NewAdapterWithDialerOptions(C.TypeAnyTLS, tag, []string{N.NetworkTCP, N.NetworkUDP}, options.DialerOptions),
		ctx:     ctx,
		server:  options.ServerOptions.Build(),
		logger:  logger,
		stats:   transportstats.NewCollector(),

		forwardSource: options.ForwardSource,
	}
	if options.TLS == nil || !options.TLS.Enabled {
		return nil, C.ErrTLSRequired
	}
	// TCP Fast Open is incompatible with anytls because TFO creates a lazy connection
	// that only establishes on first write. The lazy connection returns an empty address
	// before establishment, but anytls SOCKS wrapper tries to access the remote address
	// during handshake, causing a null pointer dereference crash.
	if options.DialerOptions.TCPFastOpen {
		return nil, E.New("tcp_fast_open is not supported with anytls outbound")
	}

	tlsConfig, err := tls.NewClient(ctx, logger, options.Server, common.PtrValueOrDefault(options.TLS))
	if err != nil {
		return nil, err
	}
	outbound.tlsConfig = tlsConfig

	outboundDialer, err := dialer.NewWithOptions(dialer.Options{
		Context:        ctx,
		Options:        options.DialerOptions,
		RemoteIsDomain: options.ServerUnix == "" && options.ServerIsDomain(),
		ServerUnix:     options.ServerUnix,
	})
	if err != nil {
		return nil, err
	}

	outbound.dialer = tls.NewDialer(outboundDialer, tlsConfig)

	outbound.clientOptions = anytls.ClientConfig{
		Password:                    options.Password,
		IdleSessionCheckInterval:    options.IdleSessionCheckInterval.Build(),
		IdleSessionTimeout:          options.IdleSessionTimeout.Build(),
		MinIdleSession:              options.MinIdleSession,
		EnsureIdleSession:           options.EnsureIdleSession,
		Heartbeat:                   options.Heartbeat.Build(),
		MinIdleSessionForAge:        options.MinIdleSessionForAge,
		MaxConnectionLifetime:       options.MaxConnectionLifetime.Build(),
		ConnectionLifetimeJitter:    options.ConnectionLifetimeJitter.Build(),
		EnsureIdleSessionCreateRate: options.EnsureIdleSessionCreateRate,
		ClientMetadata:              options.ClientMetadata,
		CloseAfterIdle:              options.CloseAfterIdle.Build(),
		CloseAfterLifetime:          options.CloseAfterLifetime.Build(),
		DialOut:                     outbound.dialOut,
		Logger:                      logger,
	}
	if options.FakeTCP != nil && options.FakeTCP.Enabled {
		if options.DialerOptions.Detour != "" {
			return nil, E.New("faketcp: not supported with a detour, which owns the TCP socket")
		}
		if options.TLS.KernelTx || options.TLS.KernelRx {
			return nil, E.New("faketcp: not supported with kernel TLS, which owns the TCP socket's stream")
		}
		outbound.fakeTCP, err = newFakeTCPClient(outbound, *options.FakeTCP, options.Password)
		if err != nil {
			return nil, err
		}
	}
	// With a detour the socket under the TLS connection belongs to another
	// outbound's transport, so its TCP_INFO would describe that hop instead.
	outbound.localStatsUnavailable = options.DialerOptions.Detour != ""
	return outbound, nil
}

func (h *Outbound) Start(stage adapter.StartStage, scope *adapter.Scope) error {
	if stage == adapter.StartStatePostStart && h.fakeTCP != nil {
		// Its pool dials at once, so it waits for DNS and the rest of the
		// box; UDP before then takes anytls streams.
		return h.fakeTCP.start(h.ctx)
	}
	if stage != adapter.StartStateInitialize {
		return nil
	}
	client, err := anytls.NewClient(h.ctx, h.clientOptions)
	if err != nil {
		return err
	}
	h.statsAccess.Lock()
	h.client = client
	h.statsAccess.Unlock()
	client.SetSelectHandler(h.logSelectedSession)
	h.applyServerStatsHandler()
	h.applyIdleSuspend()
	scope.Add(h.closeClient)
	h.uotClient = &uot.Client{
		Dialer:  anytlsDialer(h.createProxy),
		Version: uot.Version,
	}
	return nil
}

type anytlsDialer func(ctx context.Context, destination M.Socksaddr) (net.Conn, error)

func (d anytlsDialer) DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
	return d(ctx, destination)
}

func (d anytlsDialer) ListenPacket(ctx context.Context, destination M.Socksaddr) (net.PacketConn, error) {
	return nil, os.ErrInvalid
}

// createProxy opens a stream to destination, telling the server where the
// connection came from when forward_source is set: the source a rule trusted
// when the connection came through another relay, and its own source
// otherwise.
func (h *Outbound) createProxy(ctx context.Context, destination M.Socksaddr) (net.Conn, error) {
	var source M.Socksaddr
	if h.forwardSource {
		if metadata := adapter.ContextFrom(ctx); metadata != nil {
			source = metadata.ClientSource()
		}
	}
	return h.client.CreateProxyFrom(ctx, source, destination)
}

func (h *Outbound) dialOut(ctx context.Context) (net.Conn, error) {
	conn, err := h.dialer.DialTLSContext(adapter.ContextForMultiplexSession(ctx), h.server)
	if err != nil {
		return nil, err
	}
	if hook := dialHookFromContext(ctx); hook != nil {
		err = hook(conn)
		if err != nil {
			conn.Close()
			return nil, err
		}
	}
	return h.conns.track(conn), nil
}

var _ adapter.OutboundWithSessionLatency = (*Outbound)(nil)

// SessionLatency is the smoothed latency of the idle session a new connection
// would be placed on, the lowest among measured idle sessions.
func (h *Outbound) SessionLatency() (time.Duration, bool) {
	h.statsAccess.Lock()
	client := h.client
	h.statsAccess.Unlock()
	if client == nil {
		return 0, false
	}
	return client.IdleLatency()
}

func (h *Outbound) MultiplexEnabled() bool {
	return true
}

func (h *Outbound) DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
	ctx, metadata := adapter.ExtendContext(ctx)
	metadata.Outbound = h.Tag()
	metadata.Destination = destination
	switch N.NetworkName(network) {
	case N.NetworkTCP:
		adapter.LogOutboundConnection(h.logger, ctx, destination)
		if adapter.KeepSessionFromContext(ctx) {
			// A latency test warms a session and times the next stream on
			// it, which a suspended pool must keep for it.
			ctx = anytls.ContextWithKeepSession(ctx)
		}
		return h.createProxy(ctx, destination)
	case N.NetworkUDP:
		adapter.LogOutboundPacket(h.logger, ctx, destination)
		if h.fakeTCP != nil {
			conn, handled, err := h.fakeTCP.listenPacket(ctx, destination)
			if handled {
				if err != nil {
					return nil, err
				}
				// A Socksaddr keeps a domain name, which UDPAddr would lose.
				return bufio.NewBindPacketConn(conn, destination), nil
			}
		}
		return h.uotClient.DialContext(ctx, network, destination)
	}
	return nil, os.ErrInvalid
}

func (h *Outbound) ListenPacket(ctx context.Context, destination M.Socksaddr) (net.PacketConn, error) {
	ctx, metadata := adapter.ExtendContext(ctx)
	metadata.Outbound = h.Tag()
	metadata.Destination = destination
	adapter.LogOutboundPacket(h.logger, ctx, destination)
	if h.fakeTCP != nil {
		conn, handled, err := h.fakeTCP.listenPacket(ctx, destination)
		if handled {
			return conn, err
		}
	}
	return h.uotClient.ListenPacket(ctx, destination)
}

// closeClient stops the server statistics stream and closes the client. It
// runs when the outbound's scope closes.
func (h *Outbound) closeClient() error {
	h.statsAccess.Lock()
	if h.statsCancel != nil {
		h.statsCancel()
	}
	h.statsAccess.Unlock()
	if h.fakeTCP != nil {
		h.fakeTCP.close()
	}
	return common.Close(common.PtrOrNil(h.client))
}
