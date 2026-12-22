package anytls

import (
	"context"
	"errors"
	"net"
	"testing"

	"github.com/sagernet/sing-box/log"

	anytls "github.com/anytls/sing-anytls"
	"github.com/stretchr/testify/require"
)

func idleSuspendTestOutbound(t *testing.T) *Outbound {
	t.Helper()
	client, err := anytls.NewClient(context.Background(), anytls.ClientConfig{
		DialOut: func(context.Context) (net.Conn, error) { return nil, errors.New("no server") },
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	return &Outbound{logger: log.NewNOPFactory().Logger(), client: client}
}

func TestKeepIdleConnectionsSuspendsPool(t *testing.T) {
	t.Parallel()
	h := idleSuspendTestOutbound(t)
	require.False(t, h.client.IdleSuspended())
	h.SetKeepIdleConnections(false)
	require.True(t, h.client.IdleSuspended())
	h.SetKeepIdleConnections(false)
	require.True(t, h.client.IdleSuspended())
	h.SetKeepIdleConnections(true)
	require.False(t, h.client.IdleSuspended())
	h.CloseIdleConnections()
}

// A state set before the client starts applies when it does.
func TestKeepIdleConnectionsBeforeStart(t *testing.T) {
	t.Parallel()
	h := idleSuspendTestOutbound(t)
	client := h.client
	h.client = nil
	h.SetKeepIdleConnections(false)
	h.client = client
	h.applyIdleSuspend()
	require.True(t, client.IdleSuspended())
}
