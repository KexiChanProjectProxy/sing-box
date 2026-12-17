package route

import (
	"context"
	"errors"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sagernet/sing-box/adapter"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	R "github.com/sagernet/sing-box/route/rule"
	"github.com/sagernet/sing/common/json"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"

	mDNS "github.com/miekg/dns"
	"github.com/stretchr/testify/require"
)

type mockPTRExchanger struct {
	adapter.DNSRouter
	calls    atomic.Int32
	access   sync.Mutex
	question mDNS.Question
	options  adapter.DNSQueryOptions
	response *mDNS.Msg
	err      error
	// gate, if set, blocks every query until it is closed.
	gate chan struct{}
}

func (m *mockPTRExchanger) Exchange(ctx context.Context, message *mDNS.Msg, options adapter.DNSQueryOptions) (*mDNS.Msg, error) {
	m.calls.Add(1)
	m.access.Lock()
	m.question = message.Question[0]
	m.options = options
	m.access.Unlock()
	if m.gate != nil {
		<-m.gate
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if m.err != nil {
		return nil, m.err
	}
	return m.response, nil
}

type mockFakeIPTransportManager struct {
	adapter.DNSTransportManager
	loaded bool
}

func (m *mockFakeIPTransportManager) Transport(tag string) (adapter.DNSTransport, bool) {
	return nil, m.loaded
}

type mockActionRule struct {
	adapter.Rule
	action adapter.RuleAction
}

func (m *mockActionRule) Action() adapter.RuleAction { return m.action }

func ptrResponse(rcode int, ttl uint32, targets ...string) *mDNS.Msg {
	response := &mDNS.Msg{MsgHdr: mDNS.MsgHdr{Response: true, Rcode: rcode}}
	for _, target := range targets {
		response.Answer = append(response.Answer, &mDNS.PTR{
			Hdr: mDNS.RR_Header{Rrtype: mDNS.TypePTR, Class: mDNS.ClassINET, Ttl: ttl},
			Ptr: target,
		})
	}
	return response
}

func newFakeIPSniffTestRouter(exchanger *mockPTRExchanger) *Router {
	return &Router{
		logger:        log.NewNOPFactory().NewLogger("router"),
		dns:           exchanger,
		dnsTransport:  &mockFakeIPTransportManager{loaded: true},
		fakeIPSniffer: newFakeIPSniffer(),
	}
}

func TestLookupFakeIPDomain(t *testing.T) {
	t.Parallel()
	action := &R.RuleActionFakeIPSniff{Server: "ext", Timeout: time.Second}
	transports := &mockFakeIPTransportManager{loaded: true}

	t.Run("builds uncached PTR query and returns first PTR target", func(t *testing.T) {
		exchanger := &mockPTRExchanger{response: ptrResponse(mDNS.RcodeSuccess, 60, "example.com.", "other.com.")}
		domain, ttl, err := lookupFakeIPDomain(context.Background(), exchanger, transports, action, netip.MustParseAddr("198.18.0.5"))
		require.NoError(t, err)
		require.Equal(t, "example.com", domain)
		require.Equal(t, uint32(60), ttl)
		require.Equal(t, "5.0.18.198.in-addr.arpa.", exchanger.question.Name)
		require.Equal(t, mDNS.TypePTR, exchanger.question.Qtype)
		require.Equal(t, time.Second, exchanger.options.Timeout)
		require.True(t, exchanger.options.DisableCache)
		require.True(t, exchanger.options.DisableOptimisticCache)
	})

	t.Run("IPv6 uses ip6.arpa", func(t *testing.T) {
		exchanger := &mockPTRExchanger{response: ptrResponse(mDNS.RcodeSuccess, 60, "v6.example.com.")}
		domain, _, err := lookupFakeIPDomain(context.Background(), exchanger, transports, action, netip.MustParseAddr("fc00::1"))
		require.NoError(t, err)
		require.Equal(t, "v6.example.com", domain)
		require.Equal(t, "1.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.c.f.ip6.arpa.", exchanger.question.Name)
	})

	t.Run("IPv4-mapped IPv6 queries in-addr.arpa", func(t *testing.T) {
		exchanger := &mockPTRExchanger{response: ptrResponse(mDNS.RcodeSuccess, 60, "example.com.")}
		_, _, err := lookupFakeIPDomain(context.Background(), exchanger, transports, action, netip.MustParseAddr("::ffff:198.18.0.5"))
		require.NoError(t, err)
		require.Equal(t, "5.0.18.198.in-addr.arpa.", exchanger.question.Name)
	})

	t.Run("NXDOMAIN fails", func(t *testing.T) {
		exchanger := &mockPTRExchanger{response: ptrResponse(mDNS.RcodeNameError, 0)}
		_, _, err := lookupFakeIPDomain(context.Background(), exchanger, transports, action, netip.MustParseAddr("198.18.0.5"))
		require.ErrorContains(t, err, "NXDOMAIN")
	})

	t.Run("empty answer fails", func(t *testing.T) {
		exchanger := &mockPTRExchanger{response: ptrResponse(mDNS.RcodeSuccess, 0)}
		_, _, err := lookupFakeIPDomain(context.Background(), exchanger, transports, action, netip.MustParseAddr("198.18.0.5"))
		require.ErrorContains(t, err, "no PTR record")
	})

	t.Run("missing server fails without query", func(t *testing.T) {
		exchanger := &mockPTRExchanger{}
		_, _, err := lookupFakeIPDomain(context.Background(), exchanger, &mockFakeIPTransportManager{}, action, netip.MustParseAddr("198.18.0.5"))
		require.ErrorContains(t, err, "DNS server not found")
		require.Zero(t, exchanger.calls.Load())
	})
}

func TestActionFakeIPSniff(t *testing.T) {
	t.Parallel()
	action := &R.RuleActionFakeIPSniff{Server: "ext", Timeout: time.Second}
	fakeDestination := M.SocksaddrFrom(netip.MustParseAddr("198.18.0.5"), 443)
	newMetadata := func() *adapter.InboundContext {
		return &adapter.InboundContext{Network: N.NetworkTCP, Destination: fakeDestination, IPVersion: 4}
	}

	t.Run("success restores domain", func(t *testing.T) {
		router := newFakeIPSniffTestRouter(&mockPTRExchanger{response: ptrResponse(mDNS.RcodeSuccess, 60, "example.com.")})
		metadata := newMetadata()
		router.actionFakeIPSniff(context.Background(), metadata, action)
		require.True(t, metadata.FakeIP)
		require.True(t, metadata.FakeIPSniffed)
		require.Equal(t, fakeDestination, metadata.OriginDestination)
		require.Equal(t, M.Socksaddr{Fqdn: "example.com", Port: 443}, metadata.Destination)
		require.Equal(t, "example.com", metadata.Domain)
		require.Zero(t, metadata.IPVersion)
	})

	t.Run("success is cached for the PTR TTL", func(t *testing.T) {
		exchanger := &mockPTRExchanger{response: ptrResponse(mDNS.RcodeSuccess, 60, "example.com.")}
		router := newFakeIPSniffTestRouter(exchanger)
		for range 3 {
			metadata := newMetadata()
			router.actionFakeIPSniff(context.Background(), metadata, action)
			require.Equal(t, "example.com", metadata.Domain)
		}
		require.Equal(t, int32(1), exchanger.calls.Load())
	})

	t.Run("zero TTL is not cached", func(t *testing.T) {
		exchanger := &mockPTRExchanger{response: ptrResponse(mDNS.RcodeSuccess, 0, "example.com.")}
		router := newFakeIPSniffTestRouter(exchanger)
		for range 2 {
			metadata := newMetadata()
			router.actionFakeIPSniff(context.Background(), metadata, action)
			require.True(t, metadata.FakeIPSniffed)
		}
		require.Equal(t, int32(2), exchanger.calls.Load())
	})

	t.Run("failure keeps destination and is cached for one second", func(t *testing.T) {
		exchanger := &mockPTRExchanger{err: errors.New("timeout")}
		router := newFakeIPSniffTestRouter(exchanger)
		for range 3 {
			metadata := newMetadata()
			router.actionFakeIPSniff(context.Background(), metadata, action)
			require.False(t, metadata.FakeIP)
			require.False(t, metadata.FakeIPSniffed)
			require.Equal(t, fakeDestination, metadata.Destination)
			require.Equal(t, uint8(4), metadata.IPVersion)
		}
		require.Equal(t, int32(1), exchanger.calls.Load())
		time.Sleep(fakeIPSniffFailureTTL + 100*time.Millisecond)
		router.actionFakeIPSniff(context.Background(), newMetadata(), action)
		require.Equal(t, int32(2), exchanger.calls.Load())
	})

	t.Run("concurrent lookups share one query", func(t *testing.T) {
		exchanger := &mockPTRExchanger{response: ptrResponse(mDNS.RcodeSuccess, 60, "example.com."), gate: make(chan struct{})}
		router := newFakeIPSniffTestRouter(exchanger)
		const connections = 20
		results := make([]*adapter.InboundContext, connections)
		var wg sync.WaitGroup
		for i := range connections {
			results[i] = newMetadata()
			wg.Add(1)
			go func() {
				defer wg.Done()
				router.actionFakeIPSniff(context.Background(), results[i], action)
			}()
		}
		require.Eventually(t, func() bool { return exchanger.calls.Load() == 1 }, time.Second, time.Millisecond)
		time.Sleep(50 * time.Millisecond)
		close(exchanger.gate)
		wg.Wait()
		require.Equal(t, int32(1), exchanger.calls.Load())
		for _, metadata := range results {
			require.Equal(t, "example.com", metadata.Domain)
		}
	})

	t.Run("canceled caller is not cached as failure", func(t *testing.T) {
		exchanger := &mockPTRExchanger{response: ptrResponse(mDNS.RcodeSuccess, 60, "example.com."), gate: make(chan struct{})}
		router := newFakeIPSniffTestRouter(exchanger)
		ctx, cancel := context.WithCancel(context.Background())
		canceled := newMetadata()
		done := make(chan struct{})
		go func() {
			router.actionFakeIPSniff(ctx, canceled, action)
			close(done)
		}()
		require.Eventually(t, func() bool { return exchanger.calls.Load() == 1 }, time.Second, time.Millisecond)
		cancel()
		<-done
		require.False(t, canceled.FakeIPSniffed)
		close(exchanger.gate)
		require.Eventually(t, func() bool {
			metadata := newMetadata()
			router.actionFakeIPSniff(context.Background(), metadata, action)
			return metadata.FakeIPSniffed
		}, time.Second, 10*time.Millisecond)
		require.Equal(t, int32(1), exchanger.calls.Load())
	})

	t.Run("IPv4-mapped address shares the cache entry", func(t *testing.T) {
		exchanger := &mockPTRExchanger{response: ptrResponse(mDNS.RcodeSuccess, 60, "example.com.")}
		router := newFakeIPSniffTestRouter(exchanger)
		router.actionFakeIPSniff(context.Background(), newMetadata(), action)
		mapped := &adapter.InboundContext{Network: N.NetworkTCP, Destination: M.SocksaddrFrom(netip.MustParseAddr("::ffff:198.18.0.5"), 443)}
		router.actionFakeIPSniff(context.Background(), mapped, action)
		require.True(t, mapped.FakeIPSniffed)
		require.Equal(t, int32(1), exchanger.calls.Load())
	})

	t.Run("NAT origin is the address before route overrides", func(t *testing.T) {
		router := newFakeIPSniffTestRouter(&mockPTRExchanger{response: ptrResponse(mDNS.RcodeSuccess, 60, "example.com.")})
		original := M.SocksaddrFrom(netip.MustParseAddr("198.18.0.9"), 443)
		metadata := newMetadata()
		metadata.Network = N.NetworkUDP
		metadata.RouteOriginalDestination = original
		router.actionFakeIPSniff(context.Background(), metadata, action)
		require.Equal(t, original, metadata.OriginDestination)
	})

	t.Run("ICMP is restored", func(t *testing.T) {
		router := newFakeIPSniffTestRouter(&mockPTRExchanger{response: ptrResponse(mDNS.RcodeSuccess, 60, "example.com.")})
		metadata := newMetadata()
		metadata.Network = N.NetworkICMP
		router.actionFakeIPSniff(context.Background(), metadata, action)
		require.True(t, metadata.FakeIPSniffed)
	})

	t.Run("domain destination is skipped", func(t *testing.T) {
		exchanger := &mockPTRExchanger{}
		router := newFakeIPSniffTestRouter(exchanger)
		metadata := &adapter.InboundContext{Network: N.NetworkTCP, Destination: M.Socksaddr{Fqdn: "example.com", Port: 443}}
		router.actionFakeIPSniff(context.Background(), metadata, action)
		require.Zero(t, exchanger.calls.Load())
		require.False(t, metadata.FakeIPSniffed)
	})

	t.Run("sniff is skipped after restore", func(t *testing.T) {
		router := newFakeIPSniffTestRouter(&mockPTRExchanger{})
		metadata := &adapter.InboundContext{FakeIPSniffed: true}
		buffer, packetBuffers, err := router.actionSniff(context.Background(), metadata, &R.RuleActionSniff{}, nil, nil, nil, nil)
		require.NoError(t, err)
		require.Nil(t, buffer)
		require.Nil(t, packetBuffers)
		require.Empty(t, metadata.Protocol)
	})
}

func TestValidateFakeIPSniffServers(t *testing.T) {
	t.Parallel()
	router := &Router{
		dnsTransport: &mockFakeIPTransportManager{loaded: false},
		rules: []adapter.Rule{
			&mockActionRule{action: &R.RuleActionSniff{}},
			&mockActionRule{action: &R.RuleActionFakeIPSniff{Server: "typo"}},
		},
	}
	require.ErrorContains(t, router.validateFakeIPSniffServers(), "rule[1]: fakeip-sniff: DNS server not found: typo")
	router.dnsTransport = &mockFakeIPTransportManager{loaded: true}
	require.NoError(t, router.validateFakeIPSniffServers())
}

func TestFakeIPSniffRuleAction(t *testing.T) {
	t.Parallel()

	var options option.RuleAction
	require.NoError(t, json.Unmarshal([]byte(`{"action":"fakeip-sniff","server":"ext"}`), &options))
	require.Equal(t, C.RuleActionTypeFakeIPSniff, options.Action)
	require.Equal(t, "ext", options.FakeIPSniffOptions.Server)

	action, err := R.NewRuleAction(nil, options)
	require.NoError(t, err)
	require.False(t, adapter.IsFinalAction(action))
	fakeIPSniff := action.(*R.RuleActionFakeIPSniff)
	require.Equal(t, C.FakeIPSniffTimeout, fakeIPSniff.Timeout)

	encoded, err := json.Marshal(options)
	require.NoError(t, err)
	require.JSONEq(t, `{"action":"fakeip-sniff","server":"ext"}`, string(encoded))

	require.Error(t, json.Unmarshal([]byte(`{"action":"fakeip-sniff","server":"ext","unknown":1}`), &options))

	_, err = R.NewRuleAction(nil, option.RuleAction{Action: C.RuleActionTypeFakeIPSniff})
	require.ErrorContains(t, err, "missing DNS server")
}
