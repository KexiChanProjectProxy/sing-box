package group

import (
	"maps"
	"slices"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/common/transportstats"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/option"
	E "github.com/sagernet/sing/common/exceptions"
	"github.com/sagernet/sing/common/json"
	"github.com/sagernet/sing/common/json/badoption"
)

var _ adapter.OutboundWithRuntimeOptions = (*LoadBalance)(nil)

// defaultURLTestLink is the URL probes use when none is configured.
const defaultURLTestLink = "https://www.gstatic.com/generate_204"

// loadBalanceSettings holds every option of the group except its members.
// It is immutable once published, and a runtime update replaces it whole, so
// that a connection reads one consistent set of options.
type loadBalanceSettings struct {
	// options is the effective configuration, defaults filled in, as the
	// Clash API reports it.
	options                      option.LoadBalanceOutboundOptions
	url                          string
	interval                     time.Duration
	timeout                      time.Duration
	idleTimeout                  time.Duration
	tolerance                    uint16
	topNPrimary                  int
	strategy                     string
	hash                         *option.LoadBalanceHashOptions
	emptyPoolAction              string
	interruptExternalConnections bool
	preferDomain                 bool
	overrideIP                   *option.OverrideIPOptions
	sorter                       *sorter
	// sessionLatency ranks members on their live session latency, falling
	// back to URL test results, and ranks again for every connection.
	sessionLatency bool
	// latencyOffset is the configured latency_offset, keyed by member tag.
	latencyOffset map[string]int32
	periodicProbe string
	// schedule is the parsed enable_time, nil when no member has one.
	schedule *memberSchedule
}

// zeroLoadBalanceSettings stands in for a group built without settings, as
// unit tests build it.
var zeroLoadBalanceSettings loadBalanceSettings

// newLoadBalanceSettings validates options as configuration parsing does and
// builds the group's settings from them.
func newLoadBalanceSettings(options option.LoadBalanceOutboundOptions) (*loadBalanceSettings, error) {
	err := options.Check()
	if err != nil {
		return nil, err
	}
	interval := time.Duration(options.Interval)
	if interval == 0 {
		interval = C.DefaultURLTestInterval
	}
	idleTimeout := time.Duration(options.IdleTimeout)
	if idleTimeout == 0 {
		idleTimeout = C.DefaultURLTestIdleTimeout
	}
	if interval > idleTimeout {
		return nil, E.New("interval must be less or equal than idle_timeout")
	}
	weights := options.SorterWeights()
	sorterWeights := weights
	if len(weights) == 1 && weights["latency"] == 1 {
		// The same ranking as no sorter, which also leaves the scores unlogged.
		sorterWeights = nil
	}
	memberSorter, err := newSorter(sorterWeights)
	if err != nil {
		return nil, err
	}
	schedule, err := newMemberSchedule(options)
	if err != nil {
		return nil, err
	}
	settings := &loadBalanceSettings{
		url:                          options.URL,
		interval:                     interval,
		timeout:                      time.Duration(options.Timeout),
		idleTimeout:                  idleTimeout,
		tolerance:                    options.Tolerance,
		strategy:                     options.Strategy,
		hash:                         options.Hash,
		emptyPoolAction:              options.EmptyPoolAction,
		interruptExternalConnections: options.InterruptExistConnections,
		preferDomain:                 options.PreferDomain,
		overrideIP:                   options.OverrideIP,
		sorter:                       memberSorter,
		sessionLatency:               options.LatencyMode == option.LatencyModeSession,
		latencyOffset:                options.LatencyOffset,
		periodicProbe:                options.PeriodicProbe,
		schedule:                     schedule,
	}
	if settings.timeout == 0 {
		settings.timeout = C.TCPTimeout
	}
	if settings.tolerance == 0 {
		settings.tolerance = defaultLoadBalanceTolerance
	}
	if options.TopN != nil {
		settings.topNPrimary = options.TopN.Primary
	}
	if settings.periodicProbe == "" {
		settings.periodicProbe = option.PeriodicProbeAll
	}

	effective := options
	if effective.URL == "" {
		effective.URL = defaultURLTestLink
	}
	effective.Interval = badoption.Duration(interval)
	effective.IdleTimeout = badoption.Duration(idleTimeout)
	effective.Timeout = badoption.Duration(settings.timeout)
	effective.Tolerance = settings.tolerance
	if weights == nil {
		weights = map[string]float64{"latency": 1}
	}
	effective.Sorter = weights
	effective.WeightedDelay = nil
	effective.TopN = &option.LoadBalanceTopNOptions{Primary: settings.topNPrimary}
	if effective.Strategy == "" {
		effective.Strategy = "consistent_hash"
	}
	hash := option.LoadBalanceHashOptions{}
	if options.Hash != nil {
		hash = *options.Hash
	}
	if hash.VirtualNodes <= 0 {
		hash.VirtualNodes = defaultVirtualNodes
	}
	if hash.OnEmptyKey == "" {
		hash.OnEmptyKey = "random"
	}
	effective.Hash = &hash
	if effective.EmptyPoolAction == "" {
		effective.EmptyPoolAction = "error"
	}
	if effective.LatencyMode == "" {
		effective.LatencyMode = option.LatencyModeURLTest
	}
	effective.LatencyOffset = maps.Clone(options.LatencyOffset)
	effective.PeriodicProbe = settings.periodicProbe
	if effective.EnableTimeZone == "" {
		effective.EnableTimeZone = "Local"
	}
	settings.options = effective
	return settings, nil
}

// cfg returns the group's current settings.
func (l *LoadBalance) cfg() *loadBalanceSettings {
	if settings := l.settings.Load(); settings != nil {
		return settings
	}
	return &zeroLoadBalanceSettings
}

// RuntimeOptions returns the effective value of every option that can
// change, defaults included.
func (l *LoadBalance) RuntimeOptions() any {
	return l.cfg().options.RuntimeOptions()
}

// PrepareRuntimeOptions validates patch against the current options and
// returns a function applying it. See applySettings for when each option
// takes effect.
func (l *LoadBalance) PrepareRuntimeOptions(patch map[string]json.RawMessage) (func() error, error) {
	current := l.cfg().options
	runtime, err := option.PatchOptions(current.RuntimeOptions(), patch, option.LoadBalanceRuntimeFixedOptions...)
	if err != nil {
		return nil, err
	}
	settings, err := newLoadBalanceSettings(current.WithRuntimeOptions(runtime))
	if err != nil {
		return nil, err
	}
	return func() error {
		l.applySettings(settings)
		return nil
	}, nil
}

// applySettings publishes new settings. Options read per connection (strategy,
// hash, empty_pool_action, prefer_domain, override_ip, latency_mode and the
// session latency ranking) apply to the next connection. The candidate pool is
// ranked again at once with the new sorter, tolerance, top_n, timeout and
// latency_offset; when its members change, existing connections are
// interrupted as interrupt_exist_connections says, as after a health check.
// The probe options (url, interval, idle_timeout, periodic_probe) apply from
// the next health check round; see URLTestGroup.SetProbeOptions. enable_time
// and enable_time_zone apply at once, as at a window boundary: the pool
// follows them without interrupting connections, and members' idle
// connections are suspended or resumed.
func (l *LoadBalance) applySettings(settings *loadBalanceSettings) {
	l.settingsAccess.Lock()
	defer l.settingsAccess.Unlock()
	previous := l.cfg()
	l.settings.Store(settings)
	if settings.sorter.usesLatencyWindow {
		l.latencyStatsMu.Lock()
		if l.latencyStats == nil {
			l.latencyStats = make(map[string]*transportstats.Recorder)
		}
		l.latencyStatsMu.Unlock()
	}
	if l.group == nil {
		return
	}
	if !slices.Equal(previous.memberSorter().directions, settings.memberSorter().directions) {
		l.enableTransportStats()
	}
	_ = l.group.SetProbeOptions(settings.url, settings.interval, settings.idleTimeout, settings.periodicProbe)
	// Before the first health result the pool is the unmeasured startup
	// seed, which ranking would empty, so it is seeded again; the first check
	// replaces it.
	l.reconcileSchedule(true)
	l.wakeSchedule()
}

// poolOutbounds returns the members of the current candidate pool, which a
// periodic check probes under periodic_probe "pool".
func (l *LoadBalance) poolOutbounds() []adapter.Outbound {
	snapshot := l.snapshot.Load()
	if snapshot == nil {
		return nil
	}
	outbounds := make([]adapter.Outbound, 0, len(snapshot.Candidates))
	for _, candidate := range snapshot.Candidates {
		outbounds = append(outbounds, candidate.Outbound)
	}
	return outbounds
}
