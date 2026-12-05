package group

import (
	"context"
	"testing"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/common/urltest"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common/json"
	"github.com/sagernet/sing/common/json/badoption"
	"github.com/sagernet/sing/service"
	"github.com/sagernet/sing/service/pause"

	"github.com/stretchr/testify/require"
)

// withSettings publishes settings on a group built by a test.
func withSettings(lb *LoadBalance, settings loadBalanceSettings) *LoadBalance {
	lb.settings.Store(&settings)
	return lb
}

// testSettings returns the group's settings for a test to change in place,
// before the group is used concurrently.
func (l *LoadBalance) testSettings() *loadBalanceSettings {
	settings := l.settings.Load()
	if settings == nil {
		settings = &loadBalanceSettings{}
		l.settings.Store(settings)
	}
	return settings
}

func newRuntimeTestGroup(t *testing.T, options option.LoadBalanceOutboundOptions) *LoadBalance {
	t.Helper()
	outbound, err := NewLoadBalance(context.Background(), nil, log.NewNOPFactory().Logger(), "lb", options)
	require.NoError(t, err)
	return outbound.(*LoadBalance)
}

func patchOf(t *testing.T, content string) map[string]json.RawMessage {
	t.Helper()
	var patch map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(content), &patch))
	return patch
}

func TestLoadBalanceRuntimeOptionsReportDefaults(t *testing.T) {
	t.Parallel()
	lb := newRuntimeTestGroup(t, option.LoadBalanceOutboundOptions{PrimaryOutbounds: []string{"a", "b"}})
	options := lb.RuntimeOptions().(option.LoadBalanceRuntimeOptions)
	require.Equal(t, defaultURLTestLink, options.URL)
	require.Equal(t, badoption.Duration(C.DefaultURLTestInterval), options.Interval)
	require.Equal(t, badoption.Duration(C.DefaultURLTestIdleTimeout), options.IdleTimeout)
	require.Equal(t, badoption.Duration(C.TCPTimeout), options.Timeout)
	require.Equal(t, defaultLoadBalanceTolerance, options.Tolerance)
	require.Equal(t, map[string]float64{"latency": 1}, options.Sorter)
	require.Equal(t, 0, options.TopN.Primary)
	require.Equal(t, "consistent_hash", options.Strategy)
	require.Equal(t, defaultVirtualNodes, options.Hash.VirtualNodes)
	require.Equal(t, "random", options.Hash.OnEmptyKey)
	require.Equal(t, "error", options.EmptyPoolAction)
	require.Equal(t, option.LatencyModeURLTest, options.LatencyMode)
	require.Equal(t, option.PeriodicProbeAll, options.PeriodicProbe)
	// The latency only sorter it reports ranks like no sorter at all.
	require.True(t, lb.memberSorter().isDefault)
}

func TestLoadBalanceRuntimeOptionsReportWeightedDelayAsSorter(t *testing.T) {
	t.Parallel()
	lb := newRuntimeTestGroup(t, option.LoadBalanceOutboundOptions{
		PrimaryOutbounds: []string{"a"},
		WeightedDelay:    &option.LoadBalanceWeightedDelayOptions{},
	})
	options := lb.RuntimeOptions().(option.LoadBalanceRuntimeOptions)
	require.Equal(t, map[string]float64{"latency": 0.5, "latency_avg_5m": 0.5}, options.Sorter)
	// Patching any field keeps the translated sorter valid.
	apply, err := lb.PrepareRuntimeOptions(patchOf(t, `{"tolerance": 20}`))
	require.NoError(t, err)
	require.NoError(t, apply())
	require.Equal(t, uint16(20), lb.cfg().tolerance)
	require.True(t, lb.memberSorter().usesLatencyWindow)
}

func TestLoadBalanceRuntimeOptionsPatch(t *testing.T) {
	t.Parallel()
	lb := newRuntimeTestGroup(t, option.LoadBalanceOutboundOptions{
		PrimaryOutbounds: []string{"a", "b"},
		Hash:             &option.LoadBalanceHashOptions{KeyParts: []string{"src_ip"}},
		LatencyOffset:    map[string]int32{"a": 10},
	})
	apply, err := lb.PrepareRuntimeOptions(patchOf(t, `{
		"strategy": "random",
		"top_n": {"primary": 1},
		"interval": "30s",
		"periodic_probe": "pool",
		"latency_offset": {"b": -5},
		"sorter": {"latency_avg_1m": 1},
		"prefer_domain": true
	}`))
	require.NoError(t, err)
	// Nothing changes before apply.
	require.Equal(t, "", lb.cfg().strategy)
	require.NoError(t, apply())
	settings := lb.cfg()
	require.Equal(t, "random", settings.strategy)
	require.Equal(t, 1, settings.topNPrimary)
	require.Equal(t, 30*time.Second, settings.interval)
	require.Equal(t, option.PeriodicProbePool, settings.periodicProbe)
	require.Equal(t, map[string]int32{"b": -5}, settings.latencyOffset, "a map replaces the old one whole")
	require.True(t, settings.memberSorter().usesLatencyWindow)
	require.True(t, lb.PreferDomain())
	// Fields not sent keep their value.
	require.Equal(t, []string{"src_ip"}, settings.hash.KeyParts)
	lb.observeDelay("a", 50)
	require.NotNil(t, lb.latencyRecorderIfExists("a"), "a sorter reading the window gets one")

	// null resets a field to its default.
	apply, err = lb.PrepareRuntimeOptions(patchOf(t, `{"strategy": null, "latency_offset": null}`))
	require.NoError(t, err)
	require.NoError(t, apply())
	require.Equal(t, "consistent_hash", lb.RuntimeOptions().(option.LoadBalanceRuntimeOptions).Strategy)
	require.Empty(t, lb.cfg().latencyOffset)
}

func TestLoadBalanceRuntimeOptionsRejectInvalid(t *testing.T) {
	t.Parallel()
	lb := newRuntimeTestGroup(t, option.LoadBalanceOutboundOptions{PrimaryOutbounds: []string{"a"}})
	before := lb.cfg()
	for _, patch := range []string{
		`{"primary_outbounds": ["b"]}`,
		`{"backup_outbounds": ["b"]}`,
		`{"weighted_delay": {}}`,
		`{"strategy": "round_robin"}`,
		`{"periodic_probe": "sometimes"}`,
		`{"latency_offset": {"z": 1}}`,
		`{"sorter": {"nope": 1}}`,
		`{"interval": "1h", "idle_timeout": "30m"}`,
		`{"prefer_domain": true, "override_ip": {"server": "x"}}`,
		`{"no_such_field": 1}`,
		`{"tolerance": "ten"}`,
		`{"interval": "-1s"}`,
		`{"timeout": "-1s"}`,
		`{"idle_timeout": "-1s"}`,
		`{"top_n": {"primary": -1}}`,
		`{"top_n": {"primry": 1}}`,
		`{"hash": {"key_part": ["src_ip"]}}`,
	} {
		_, err := lb.PrepareRuntimeOptions(patchOf(t, patch))
		require.Error(t, err, patch)
	}
	require.Same(t, before, lb.cfg())
}

func TestURLTestGroupPeriodicProbeOff(t *testing.T) {
	t.Parallel()
	ctx := service.ContextWithPtr(pause.WithDefaultManager(context.Background()), urltest.NewHistoryStorage())
	recorder := &dialRecorder{}
	group, err := NewURLTestGroup(ctx, nil, log.NewNOPFactory().Logger(),
		[]adapter.Outbound{&failStub{tag: "a", fail: true, recorder: recorder}}, "http://127.0.0.1:1/", time.Minute, 0, 0, false)
	require.NoError(t, err)
	group.periodicProbe = option.PeriodicProbeOff
	group.PostStart()
	group.Touch()
	group.access.Lock()
	require.Nil(t, group.ticker, "no ticker while periodic probing is off")
	group.access.Unlock()

	require.NoError(t, group.SetProbeOptions("", time.Minute, 0, option.PeriodicProbeAll))
	group.Touch()
	group.access.Lock()
	require.NotNil(t, group.ticker, "the next connection starts the ticker")
	group.access.Unlock()

	require.NoError(t, group.SetProbeOptions("", time.Minute, 0, option.PeriodicProbeOff))
	group.access.Lock()
	require.Nil(t, group.ticker, "turning probing off stops the ticker")
	group.access.Unlock()
	require.Error(t, group.SetProbeOptions("", time.Hour, time.Minute, option.PeriodicProbeAll))
	require.NoError(t, group.Close())

	// A periodic round probes nothing, a forced one every member.
	_, _ = group.urlTest(context.Background(), false)
	require.Equal(t, "", recorder.got())
	_, _ = group.urlTest(context.Background(), true)
	require.Equal(t, "a", recorder.got())
}

func TestLoadBalancePeriodicProbePoolOnly(t *testing.T) {
	t.Parallel()
	f := newFailoverFixture([]memberSpec{{tag: "a", delay: 10}, {tag: "b", delay: 20}, {tag: "c", delay: 30}}, nil)
	lb := f.lb
	lb.testSettings().topNPrimary = 1
	lb.testSettings().periodicProbe = option.PeriodicProbePool
	lb.rebuildSnapshot()
	group := &URLTestGroup{
		outbounds:     []adapter.Outbound{f.stubs["a"], f.stubs["b"], f.stubs["c"]},
		history:       lb.history,
		logger:        lb.logger,
		periodicProbe: option.PeriodicProbePool,
		probeScope:    lb.poolOutbounds,
	}
	targets := group.periodicTargets()
	require.Len(t, targets, 1)
	require.Equal(t, "a", targets[0].Tag())
	lb.snapshot.Store(&CandidateSnapshot{})
	require.Len(t, group.periodicTargets(), 3, "an empty pool probes every member")
	group.periodicProbe = option.PeriodicProbeAll
	require.Len(t, group.periodicTargets(), 3)
}

// A check on demand probes a member even when its result is recent, which
// other checks reuse.
func TestLoadBalanceForcedCheckProbesFreshMembers(t *testing.T) {
	t.Parallel()
	lb := withSettings(&LoadBalance{history: urltest.NewHistoryStorage()}, loadBalanceSettings{interval: time.Hour})
	leaf := &seedStub{tag: "a"}
	lb.history.StoreURLTestHistory("a", &adapter.URLTestHistory{Time: time.Now(), Delay: 50})
	_, _, action := lb.memberProbe(leaf, false)
	require.Equal(t, probeUseCache, action)
	_, _, action = lb.memberProbe(leaf, true)
	require.Equal(t, probeHTTP, action)
}

// A check requested on demand waits for a running check instead of returning
// nothing, while periodic and forced checks skip their round.
func TestURLTestGroupOnDemandCheckWaits(t *testing.T) {
	t.Parallel()
	recorder := &dialRecorder{}
	group := &URLTestGroup{
		outbounds: []adapter.Outbound{&failStub{tag: "a", fail: true, recorder: recorder}},
		history:   urltest.NewHistoryStorage(),
		logger:    log.NewNOPFactory().Logger(),
		link:      "http://127.0.0.1:1/",
		interval:  time.Hour,
	}
	group.checkAccess.Lock()
	done := make(chan struct{})
	go func() {
		_, _ = group.URLTest(context.Background())
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("forced check ran while another check held the group")
	case <-time.After(50 * time.Millisecond):
	}
	_, _ = group.urlTest(context.Background(), false)
	_, _ = group.urlTest(context.Background(), true)
	require.Equal(t, "", recorder.got(), "periodic and forced checks skip a busy group")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := group.URLTest(ctx)
	require.ErrorIs(t, err, context.Canceled, "waiting ends with the request")
	group.checkAccess.Unlock()
	<-done
	require.Equal(t, "a", recorder.got())
}

func TestLoadBalanceRuntimeOptionsEncodeEveryField(t *testing.T) {
	t.Parallel()
	lb := newRuntimeTestGroup(t, option.LoadBalanceOutboundOptions{PrimaryOutbounds: []string{"a"}})
	content, err := json.Marshal(lb.RuntimeOptions())
	require.NoError(t, err)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(content, &fields))
	for _, name := range []string{"interrupt_exist_connections", "prefer_domain", "override_ip", "latency_offset", "top_n", "hash"} {
		require.Contains(t, fields, name)
	}
	require.NotContains(t, fields, "primary_outbounds")
	require.JSONEq(t, `{"primary": 0}`, string(fields["top_n"]))
	require.JSONEq(t, `{"key_parts": [], "virtual_nodes": 100, "on_empty_key": "random", "key_salt": ""}`, string(fields["hash"]))
}

// An update before the first health result keeps the unmeasured startup
// seed, which ranking would otherwise empty.
func TestLoadBalanceRuntimeOptionsKeepStartupSeed(t *testing.T) {
	t.Parallel()
	f := newFailoverFixture([]memberSpec{{tag: "a"}, {tag: "b"}}, nil)
	lb := f.lb
	lb.group = &URLTestGroup{history: lb.history, logger: lb.logger}
	lb.testSettings().options = option.LoadBalanceOutboundOptions{PrimaryOutbounds: []string{"a", "b"}}
	lb.seedInitialSnapshot()
	apply, err := lb.PrepareRuntimeOptions(patchOf(t, `{"strategy": "random"}`))
	require.NoError(t, err)
	require.NoError(t, apply())
	require.Len(t, lb.snapshot.Load().Candidates, 2)

	storeDelay(lb.history, "a", 10)
	lb.rebuildSnapshot()
	apply, err = lb.PrepareRuntimeOptions(patchOf(t, `{"top_n": {"primary": 1}}`))
	require.NoError(t, err)
	require.NoError(t, apply())
	require.Len(t, lb.snapshot.Load().Candidates, 1, "measured pools are ranked again")
}

func TestURLTestGroupNoTickerAfterClose(t *testing.T) {
	t.Parallel()
	ctx := service.ContextWithPtr(pause.WithDefaultManager(context.Background()), urltest.NewHistoryStorage())
	group, err := NewURLTestGroup(ctx, nil, log.NewNOPFactory().Logger(), nil, "", time.Minute, 0, 0, false)
	require.NoError(t, err)
	group.periodicProbe = option.PeriodicProbeOff
	group.PostStart()
	require.NoError(t, group.Close())
	require.NoError(t, group.SetProbeOptions("", time.Minute, 0, option.PeriodicProbeAll))
	group.Touch()
	group.access.Lock()
	defer group.access.Unlock()
	require.Nil(t, group.ticker)
}
