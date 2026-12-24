//go:build !((386 || amd64 || arm || arm64 || loong64 || mips64le || mipsle || ppc64le || riscv64) && linux)

package anytls

import (
	"context"
	"net"

	"github.com/sagernet/sing-box/option"
	E "github.com/sagernet/sing/common/exceptions"
	M "github.com/sagernet/sing/common/metadata"
)

var errFakeTCPUnsupported = E.New("faketcp: only supported on Linux")

type fakeTCPServer struct{}

func newFakeTCPServer(*Inbound, option.AnyTLSInboundFakeTCPOptions) (*fakeTCPServer, error) {
	return nil, errFakeTCPUnsupported
}

func (s *fakeTCPServer) start() error { return errFakeTCPUnsupported }

func (s *fakeTCPServer) close() error { return nil }

func (s *fakeTCPServer) handle(context.Context, net.Conn, [32]byte, []byte) ([]byte, func(bool), error) {
	return nil, nil, errFakeTCPUnsupported
}

type fakeTCPClient struct{}

func newFakeTCPClient(*Outbound, option.AnyTLSOutboundFakeTCPOptions, string) (*fakeTCPClient, error) {
	return nil, errFakeTCPUnsupported
}

func (c *fakeTCPClient) start(context.Context) error { return errFakeTCPUnsupported }

func (c *fakeTCPClient) close() error { return nil }

func (c *fakeTCPClient) setSuspended(bool) {}

func (c *fakeTCPClient) listenPacket(context.Context, M.Socksaddr) (net.PacketConn, bool, error) {
	return nil, false, nil
}
