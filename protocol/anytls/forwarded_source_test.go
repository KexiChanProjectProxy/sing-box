package anytls

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/adapter/inbound"
	"github.com/sagernet/sing-box/common/listener"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/log"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"

	anytls "github.com/anytls/sing-anytls"
	"github.com/anytls/sing-anytls/padding"
	"github.com/stretchr/testify/require"
)

// capturingRouter records the metadata of each connection it is given.
type capturingRouter chan adapter.InboundContext

func (r capturingRouter) RouteConnection(context.Context, net.Conn, adapter.InboundContext) error {
	return nil
}

func (r capturingRouter) RoutePacketConnection(context.Context, N.PacketConn, adapter.InboundContext) error {
	return nil
}

func (r capturingRouter) RouteConnectionEx(_ context.Context, conn net.Conn, metadata adapter.InboundContext, _ N.CloseHandlerFunc) {
	conn.Close()
	r <- metadata
}

func (r capturingRouter) RoutePacketConnectionEx(_ context.Context, conn N.PacketConn, metadata adapter.InboundContext, _ N.CloseHandlerFunc) {
	conn.Close()
	r <- metadata
}

// forwardedSourcePair returns an outbound whose client reaches an AnyTLS
// inbound over net.Pipe, and the metadata the inbound routes. The server
// sees every connection come from peer.
func forwardedSourcePair(t *testing.T, accept, forward bool, peer M.Socksaddr) (*Outbound, capturingRouter) {
	t.Helper()
	routed := make(capturingRouter, 4)
	h := &Inbound{
		Adapter: inbound.NewAdapter(C.TypeAnyTLS, "anytls-in"),
		router:  routed,
		logger:  log.NewNOPFactory().Logger(),
	}
	h.listener = listener.New(listener.Options{Context: context.Background(), Logger: h.logger})
	service, err := anytls.NewService(anytls.ServiceConfig{
		Users:                 []anytls.User{{Name: "relay", Password: "secret"}},
		PaddingScheme:         padding.DefaultPaddingScheme,
		Handler:               (*inboundHandler)(h),
		Logger:                h.logger,
		AcceptForwardedSource: accept,
	})
	require.NoError(t, err)
	client, err := anytls.NewClient(context.Background(), anytls.ClientConfig{
		Password: "secret",
		Logger:   log.NewNOPFactory().Logger(),
		DialOut: func(ctx context.Context) (net.Conn, error) {
			clientConn, serverConn := net.Pipe()
			go func() {
				_ = service.NewConnection(context.Background(), serverConn, peer, nil)
				serverConn.Close()
			}()
			return clientConn, nil
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() { client.Close() })
	return &Outbound{client: client, logger: h.logger, forwardSource: forward}, routed
}

func TestForwardedSourceThroughRelay(t *testing.T) {
	peer := M.ParseSocksaddr("192.0.2.1:40000")
	user := M.ParseSocksaddr("203.0.113.7:51234")
	upstream := M.ParseSocksaddr("198.51.100.9:6000")
	destination := M.ParseSocksaddr("example.com:443")
	for _, test := range []struct {
		name            string
		accept, forward bool
		metadata        adapter.InboundContext
		want            M.Socksaddr
	}{
		{"own source", true, true, adapter.InboundContext{Source: user}, user},
		// A relay behind another relay passes on the source it trusted.
		{"trusted forwarded source", true, true, adapter.InboundContext{
			Source: upstream, ForwardedSource: user, ForwardedSourceTrusted: true,
		}, user},
		// It does not pass on a source no rule trusted.
		{"untrusted forwarded source", true, true, adapter.InboundContext{
			Source: upstream, ForwardedSource: user,
		}, upstream},
		{"forward_source off", true, false, adapter.InboundContext{Source: user}, M.Socksaddr{}},
		{"server does not accept", false, true, adapter.InboundContext{Source: user}, M.Socksaddr{}},
		{"no metadata", true, true, adapter.InboundContext{}, M.Socksaddr{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			outbound, routed := forwardedSourcePair(t, test.accept, test.forward, peer)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			metadata := test.metadata
			conn, err := outbound.createProxy(adapter.WithContext(ctx, &metadata), destination)
			require.NoError(t, err)
			defer conn.Close()
			select {
			case got := <-routed:
				require.Equal(t, peer, got.Source)
				require.Equal(t, test.want, got.ForwardedSource)
				require.False(t, got.ForwardedSourceTrusted)
				require.Equal(t, "relay", got.User)
				require.Equal(t, destination, got.Destination)
			case <-ctx.Done():
				t.Fatal("inbound routed nothing")
			}
		})
	}
}

func TestClientSource(t *testing.T) {
	source := M.ParseSocksaddr("192.0.2.1:40000")
	forwarded := M.ParseSocksaddr("203.0.113.7:51234")
	metadata := adapter.InboundContext{Source: source, ForwardedSource: forwarded}
	require.Equal(t, source, metadata.ClientSource())
	require.False(t, metadata.TrustedForwardedSource().IsValid())
	metadata.ForwardedSourceTrusted = true
	require.Equal(t, forwarded, metadata.ClientSource())
	require.Equal(t, forwarded, metadata.TrustedForwardedSource())
	metadata.ForwardedSource = M.Socksaddr{}
	require.Equal(t, source, metadata.ClientSource())
}
