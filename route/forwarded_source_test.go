package route

import (
	"context"
	"testing"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/log"
	R "github.com/sagernet/sing-box/route/rule"
	M "github.com/sagernet/sing/common/metadata"

	"github.com/stretchr/testify/require"
)

// sourceRule matches the connections whose source is source, and runs action.
type sourceRule struct {
	source M.Socksaddr
	action adapter.RuleAction
}

func (r sourceRule) Match(metadata *adapter.InboundContext) bool {
	return metadata.Source == r.source
}
func (r sourceRule) String() string             { return "source" }
func (r sourceRule) Start() error               { return nil }
func (r sourceRule) Close() error               { return nil }
func (r sourceRule) Type() string               { return "default" }
func (r sourceRule) Action() adapter.RuleAction { return r.action }

func TestTrustForwardedSource(t *testing.T) {
	relay := M.ParseSocksaddr("192.0.2.1:40000")
	user := M.ParseSocksaddr("203.0.113.7:51234")
	router := &Router{
		logger: log.NewNOPFactory().Logger(),
		rules: []adapter.Rule{
			sourceRule{relay, &R.RuleActionRouteOptions{TrustForwardedSource: true}},
			// The rules after it still match the connection's own source,
			// not the forwarded one.
			sourceRule{user, &R.RuleActionRoute{Outbound: "wrong"}},
			sourceRule{relay, &R.RuleActionRoute{Outbound: "direct"}},
		},
	}
	for _, test := range []struct {
		name        string
		metadata    adapter.InboundContext
		wantTrusted bool
	}{
		{"from the relay", adapter.InboundContext{Source: relay, ForwardedSource: user}, true},
		{"without a forwarded source", adapter.InboundContext{Source: relay}, false},
		{"from elsewhere", adapter.InboundContext{Source: M.ParseSocksaddr("198.51.100.1:1"), ForwardedSource: user}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			metadata := test.metadata
			metadata.Destination = M.ParseSocksaddr("example.com:443")
			// Known already, so that no DNS router is needed for it.
			metadata.Domain = "example.com"
			selected, _, _, _, err := router.matchRule(context.Background(), &metadata, nil, nil)
			require.NoError(t, err)
			require.Equal(t, test.wantTrusted, metadata.ForwardedSourceTrusted)
			if test.metadata.Source == relay {
				require.Equal(t, "direct", selected.Action().(*R.RuleActionRoute).Outbound)
			}
		})
	}
}
