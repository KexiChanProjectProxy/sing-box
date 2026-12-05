package option

import (
	"testing"
	"time"

	"github.com/sagernet/sing/common/json"
	"github.com/sagernet/sing/common/json/badoption"

	"github.com/stretchr/testify/require"
)

func TestPatchOptions(t *testing.T) {
	t.Parallel()
	current := LoadBalanceOutboundOptions{
		PrimaryOutbounds: []string{"a", "b"},
		Interval:         badoption.Duration(time.Minute),
		Sorter:           map[string]float64{"latency": 1, "client_rtt": 1},
		Hash:             &LoadBalanceHashOptions{KeyParts: []string{"src_ip"}, VirtualNodes: 50},
		Strategy:         "random",
	}
	patch := map[string]json.RawMessage{
		"sorter":   json.RawMessage(`{"latency_avg_1m": 2}`),
		"hash":     json.RawMessage(`{"key_salt": "x"}`),
		"strategy": json.RawMessage(`null`),
	}
	patched, err := PatchOptions(current, patch, "primary_outbounds")
	require.NoError(t, err)
	require.Equal(t, []string{"a", "b"}, patched.PrimaryOutbounds)
	require.Equal(t, badoption.Duration(time.Minute), patched.Interval)
	require.Equal(t, map[string]float64{"latency_avg_1m": 2}, patched.Sorter)
	require.Equal(t, &LoadBalanceHashOptions{KeySalt: "x"}, patched.Hash)
	require.Equal(t, "", patched.Strategy)
	// current is left alone.
	require.Equal(t, "random", current.Strategy)
	require.Len(t, current.Sorter, 2)

	_, err = PatchOptions(current, map[string]json.RawMessage{"primary_outbounds": json.RawMessage(`[]`)}, "primary_outbounds")
	require.ErrorContains(t, err, "primary_outbounds")
	_, err = PatchOptions(current, map[string]json.RawMessage{"unknown": json.RawMessage(`1`)})
	require.ErrorContains(t, err, "unknown")
	_, err = PatchOptions(current, map[string]json.RawMessage{"interval": json.RawMessage(`"soon"`)})
	require.Error(t, err)
}

func TestPatchOptionsEmbeddedFields(t *testing.T) {
	t.Parallel()
	_, err := PatchOptions(AnyTLSOutboundOptions{}, map[string]json.RawMessage{"server": json.RawMessage(`"example.com"`)})
	require.NoError(t, err)
}

func TestAnyTLSSessionOptionsCheck(t *testing.T) {
	t.Parallel()
	require.NoError(t, AnyTLSSessionOptions{MinIdleSession: 1}.Check())
	require.ErrorContains(t, AnyTLSSessionOptions{MinIdleSession: -1}.Check(), "min_idle_session")
	require.ErrorContains(t, AnyTLSSessionOptions{Heartbeat: badoption.Duration(-time.Second)}.Check(), "heartbeat")
}
