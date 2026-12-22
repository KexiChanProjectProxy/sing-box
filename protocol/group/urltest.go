package group

import (
	"context"
	"io"
	"maps"
	"net"
	"slices"
	"sync"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/adapter/outbound"
	"github.com/sagernet/sing-box/common/interrupt"
	"github.com/sagernet/sing-box/common/urltest"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common"
	"github.com/sagernet/sing/common/batch"
	E "github.com/sagernet/sing/common/exceptions"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/common/x/list"
	"github.com/sagernet/sing/service"
	"github.com/sagernet/sing/service/pause"
)

func RegisterURLTest(registry *outbound.Registry) {
	outbound.Register[option.URLTestOutboundOptions](registry, C.TypeURLTest, NewURLTest)
}

var (
	_ adapter.OutboundGroup            = (*URLTest)(nil)
	_ adapter.InterfaceUpdateListener  = (*URLTest)(nil)
	_ adapter.OutboundWithPreferDomain = (*URLTest)(nil)
	_ adapter.Referrer                 = (*URLTest)(nil)
	_ adapter.ConnectionSelectingGroup = (*URLTest)(nil)
)

type URLTest struct {
	outbound.Adapter
	ctx                          context.Context
	outbound                     adapter.OutboundManager
	logger                       log.StructuredLogger
	tags                         []string
	link                         string
	interval                     time.Duration
	tolerance                    uint16
	idleTimeout                  time.Duration
	group                        *URLTestGroup
	checkAccess                  sync.Mutex
	interruptExternalConnections bool
	preferDomain                 bool
	overrideIP                   *option.OverrideIPOptions
	sessionLatency               bool
	latencyOffset                map[string]int32
}

func NewURLTest(ctx context.Context, router adapter.Router, logger log.StructuredLogger, tag string, options option.URLTestOutboundOptions) (adapter.Outbound, error) {
	if err := option.CheckDestinationOverride(options.PreferDomain, options.OverrideIP); err != nil {
		return nil, err
	}
	if err := option.CheckLatencyMode(options.LatencyMode); err != nil {
		return nil, err
	}
	outbound := &URLTest{
		Adapter:                      outbound.NewAdapter(C.TypeURLTest, tag, []string{N.NetworkTCP, N.NetworkUDP}, options.Outbounds),
		ctx:                          ctx,
		outbound:                     service.FromContext[adapter.OutboundManager](ctx),
		logger:                       logger,
		tags:                         options.Outbounds,
		link:                         options.URL,
		interval:                     time.Duration(options.Interval),
		tolerance:                    options.Tolerance,
		idleTimeout:                  time.Duration(options.IdleTimeout),
		interruptExternalConnections: options.InterruptExistConnections,
		preferDomain:                 options.PreferDomain,
		overrideIP:                   options.OverrideIP,
		sessionLatency:               options.LatencyMode == option.LatencyModeSession,
		latencyOffset:                options.LatencyOffset,
	}
	if len(outbound.tags) == 0 {
		return nil, E.New("missing tags")
	}
	if err := option.CheckLatencyOffset(options.LatencyOffset, options.Outbounds); err != nil {
		return nil, err
	}
	for i, tag := range outbound.tags {
		if slices.Contains(outbound.tags[:i], tag) {
			return nil, E.New("duplicate tag: ", tag)
		}
	}
	return outbound, nil
}

func (s *URLTest) PreferDomain() bool {
	return s.preferDomain
}

func (s *URLTest) OverrideIP() *option.OverrideIPOptions {
	return s.overrideIP
}

func (s *URLTest) Start(stage adapter.StartStage, scope *adapter.Scope) error {
	switch stage {
	case adapter.StartStateStart:
		outbounds := make([]adapter.Outbound, 0, len(s.tags))
		for i, tag := range s.tags {
			detour, loaded := s.outbound.Outbound(tag)
			if !loaded {
				return E.New("outbound ", i, " not found: ", tag)
			}
			outbounds = append(outbounds, detour)
		}
		group, err := NewURLTestGroup(s.ctx, s.outbound, s.logger, outbounds, s.link, s.interval, s.tolerance, s.idleTimeout, s.interruptExternalConnections)
		if err != nil {
			return err
		}
		group.sessionLatency = s.sessionLatency
		group.latencyOffset = s.latencyOffset
		s.group = group
	case adapter.StartStateStarted:
		s.group.PostStart()
		scope.Add(s.group.Close)
	}
	return nil
}

func (s *URLTest) All() []string {
	return s.tags
}

func (s *URLTest) Selected(network string) adapter.Outbound {
	// In session latency mode a connection takes the lowest member at that
	// moment, without the tolerance that keeps the periodic selection.
	if s.sessionLatency {
		if outbound, _, _ := s.group.selectLowest(network); outbound != nil {
			return outbound
		}
	}
	var outbound adapter.Outbound
	if network == N.NetworkUDP {
		outbound = s.group.selectedOutboundUDP.Load()
	} else {
		outbound = s.group.selectedOutboundTCP.Load()
	}
	if outbound == nil {
		outbound, _ = s.group.Select(network)
	}
	return outbound
}

// SelectsPerConnection reports whether the group is in session latency mode,
// where DialContext picks the member for each connection.
func (s *URLTest) SelectsPerConnection() bool {
	return s.sessionLatency
}

func (s *URLTest) AttachConnection(closer io.Closer) func() {
	s.group.Touch()
	return s.group.interruptGroup.Add(closer, true)
}

func (s *URLTest) References() []string {
	group := s.group
	if group == nil {
		return nil
	}
	// In session latency mode every connection may pick any member.
	if s.sessionLatency {
		return s.tags
	}
	var references []string
	selectedTCP := group.selectedOutboundTCP.Load()
	selectedUDP := group.selectedOutboundUDP.Load()
	if selectedTCP != nil {
		references = append(references, selectedTCP.Tag())
	}
	if selectedUDP != nil && selectedUDP != selectedTCP {
		references = append(references, selectedUDP.Tag())
	}
	return references
}

func (s *URLTest) URLTest(ctx context.Context) (map[string]uint16, error) {
	return s.group.URLTest(ctx)
}

func (s *URLTest) CheckOutbounds() {
	s.group.CheckOutbounds(s.ctx, true)
}

func (s *URLTest) PerformUpdateCheck() {
	s.group.performUpdateCheck()
}

func (s *URLTest) InterfaceUpdated(ctx context.Context) {
	group := s.group
	if group == nil {
		return
	}
	if group.pause.IsDevicePaused() || group.pause.IsNetworkPaused() {
		return
	}
	go func() {
		s.checkAccess.Lock()
		defer s.checkAccess.Unlock()
		if ctx.Err() != nil {
			return
		}
		group.CheckOutbounds(ctx, true)
	}()
}

func (s *URLTest) DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
	s.group.Touch()
	if s.preferDomain || adapter.PreferDomainFromContext(ctx) {
		ctx = adapter.ContextWithPreferDomain(ctx, true)
	}
	ctx = withOverrideIPContext(ctx, s.overrideIP)
	var outbound adapter.Outbound
	switch N.NetworkName(network) {
	case N.NetworkTCP:
		outbound = s.group.selectedOutboundTCP.Load()
	case N.NetworkUDP:
		outbound = s.group.selectedOutboundUDP.Load()
	default:
		return nil, E.Extend(N.ErrUnknownNetwork, network)
	}
	if s.group.sessionLatency {
		outbound = s.selectForConnection(ctx, N.NetworkName(network))
	} else if outbound == nil {
		outbound, _ = s.group.Select(network)
	}
	if outbound == nil {
		return nil, E.New("missing supported outbound")
	}
	conn, err := outbound.DialContext(ctx, network, destination)
	if err == nil {
		return s.group.interruptGroup.NewConn(conn, interrupt.IsExternalConnectionFromContext(ctx)), nil
	}
	s.logger.ErrorEventContext(ctx, "urltest.error", "urltest error", log.Err(err), log.String("tag", outbound.Tag()))

	s.group.history.DeleteURLTestHistory(RealTag(outbound, N.NetworkName(network)))
	return nil, err
}

// selectForConnection chooses the member for one connection in session latency
// mode: the lowest latency right now, with no tolerance towards the member
// chosen before. It falls back to the group's usual choice when no member has
// a latency.
func (s *URLTest) selectForConnection(ctx context.Context, network string) adapter.Outbound {
	outbound, delay, source := s.group.selectLowest(network)
	if outbound == nil {
		outbound, _ = s.group.Select(network)
		return outbound
	}
	fields := []log.Field{log.String("tag", outbound.Tag()), log.Int64("latency_ms", int64(delay)), log.String("source", source)}
	if offset := s.group.latencyOffset[outbound.Tag()]; offset != 0 {
		fields = append(fields, log.Int64("latency_offset_ms", int64(offset)))
	}
	s.logger.DebugEventContext(ctx, "urltest.select", "urltest member selected", fields...)
	return outbound
}

func (s *URLTest) ListenPacket(ctx context.Context, destination M.Socksaddr) (net.PacketConn, error) {
	s.group.Touch()
	if s.preferDomain || adapter.PreferDomainFromContext(ctx) {
		ctx = adapter.ContextWithPreferDomain(ctx, true)
	}
	ctx = withOverrideIPContext(ctx, s.overrideIP)
	outbound := s.group.selectedOutboundUDP.Load()
	if s.group.sessionLatency {
		outbound = s.selectForConnection(ctx, N.NetworkUDP)
	} else if outbound == nil {
		outbound, _ = s.group.Select(N.NetworkUDP)
	}
	if outbound == nil {
		return nil, E.New("missing supported outbound")
	}
	conn, err := outbound.ListenPacket(ctx, destination)
	if err == nil {
		return s.group.interruptGroup.NewPacketConn(conn, interrupt.IsExternalConnectionFromContext(ctx)), nil
	}
	s.logger.ErrorEventContext(ctx, "urltest.error", "urltest error", log.Err(err), log.String("tag", outbound.Tag()))

	s.group.history.DeleteURLTestHistory(RealTag(outbound, N.NetworkUDP))
	return nil, err
}

type probeAction int

const (
	probeHTTP probeAction = iota
	probeUseCache
	probeSkip
)

// urlTestHistoryFresh reports whether a stored result is recent enough to be
// reused instead of probing the member again.
//
// Periodic checks run once per interval, and a result is stored when its
// probe finishes, so at the next tick it is slightly younger than one
// interval. Comparing against the whole interval therefore skipped every
// other tick and re-probed each member only every two intervals. Half an
// interval still lets checks that run close together, such as groups sharing
// members, reuse each other's results.
func urlTestHistoryFresh(history *adapter.URLTestHistory, interval time.Duration) bool {
	return history != nil && time.Since(history.Time) < interval/2
}

type URLTestGroup struct {
	ctx           context.Context
	outbound      adapter.OutboundManager
	pause         pause.Manager
	pauseCallback *list.Element[pause.Callback]
	logger        log.StructuredLogger
	outbounds     []adapter.Outbound
	// optionsAccess guards link, interval, idleTimeout, periodicProbe and
	// probeScope, which a loadbalance group can change while it runs.
	optionsAccess sync.RWMutex
	link          string
	interval      time.Duration
	tolerance     uint16
	idleTimeout   time.Duration
	// periodicProbe is which members the periodic checks probe: "" or
	// option.PeriodicProbeAll for every member, option.PeriodicProbePool for
	// those probeScope returns, and option.PeriodicProbeOff for none, which
	// also skips the check at start. A forced check always probes every member.
	periodicProbe string
	probeScope    func() []adapter.Outbound
	history       *urltest.HistoryStorage
	// checkAccess is held by a running check. A periodic or forced check
	// skips its round when another check runs; an on-demand one (URLTest)
	// waits for it.
	checkAccess                  sync.Mutex
	selectedOutboundTCP          common.TypedValue[adapter.Outbound]
	selectedOutboundUDP          common.TypedValue[adapter.Outbound]
	interruptGroup               *interrupt.Group
	interruptExternalConnections bool
	// sessionLatency ranks members on their live session latency, falling
	// back to URL test results, and chooses a member per connection.
	sessionLatency bool
	// latencyOffset is the configured latency_offset, keyed by member tag. It
	// shifts the latency members are compared on, never the stored results.
	latencyOffset   map[string]int32
	updateCallback  func()
	dataPathLatency bool
	memberProbe     func(detour adapter.Outbound, force bool) (uint16, time.Time, probeAction)
	afterProbe      func(memberTag string, delay uint16, ok bool)
	// memberEligible, when set, is asked again right before a periodic probe
	// dials a member, which may wait for a free slot after it was queued.
	memberEligible func(memberTag string) bool
	access         sync.Mutex
	updateAccess   sync.Mutex
	ticker         *time.Ticker
	// loopStop stops the loopCheck goroutine of the current ticker.
	loopStop chan struct{}
	started  bool
	// closed is set by Close, after which no ticker starts again.
	closed     bool
	lastActive common.TypedValue[time.Time]
}

func NewURLTestGroup(ctx context.Context, outboundManager adapter.OutboundManager, logger log.StructuredLogger, outbounds []adapter.Outbound, link string, interval time.Duration, tolerance uint16, idleTimeout time.Duration, interruptExternalConnections bool) (*URLTestGroup, error) {
	if interval == 0 {
		interval = C.DefaultURLTestInterval
	}
	if tolerance == 0 {
		tolerance = 50
	}
	if idleTimeout == 0 {
		idleTimeout = C.DefaultURLTestIdleTimeout
	}
	if interval > idleTimeout {
		return nil, E.New("interval must be less or equal than idle_timeout")
	}
	history := service.PtrFromContext[urltest.HistoryStorage](ctx)
	if history == nil {
		return nil, E.New("missing URL test history storage")
	}
	return &URLTestGroup{
		ctx:                          ctx,
		outbound:                     outboundManager,
		logger:                       logger,
		outbounds:                    outbounds,
		link:                         link,
		interval:                     interval,
		tolerance:                    tolerance,
		idleTimeout:                  idleTimeout,
		history:                      history,
		pause:                        service.FromContext[pause.Manager](ctx),
		interruptGroup:               interrupt.NewGroup(),
		interruptExternalConnections: interruptExternalConnections,
	}, nil
}

func (g *URLTestGroup) PostStart() {
	g.access.Lock()
	defer g.access.Unlock()
	g.started = true
	g.lastActive.Store(time.Now())
	if g.periodicOff() {
		return
	}
	go g.CheckOutbounds(g.ctx, false)
}

// probeOptions returns the options a check runs with.
func (g *URLTestGroup) probeOptions() (link string, interval time.Duration, idleTimeout time.Duration) {
	g.optionsAccess.RLock()
	defer g.optionsAccess.RUnlock()
	return g.link, g.interval, g.idleTimeout
}

func (g *URLTestGroup) periodicOff() bool {
	g.optionsAccess.RLock()
	defer g.optionsAccess.RUnlock()
	return g.periodicProbe == option.PeriodicProbeOff
}

// periodicTargets returns the members a periodic check probes.
func (g *URLTestGroup) periodicTargets() []adapter.Outbound {
	g.optionsAccess.RLock()
	mode, scope := g.periodicProbe, g.probeScope
	g.optionsAccess.RUnlock()
	switch mode {
	case option.PeriodicProbeOff:
		return nil
	case option.PeriodicProbePool:
		if scope != nil {
			// An empty pool would never be probed again, so every member is.
			if pool := scope(); len(pool) > 0 {
				return pool
			}
		}
	}
	return g.outbounds
}

// SetProbeOptions changes the options of the periodic checks while the group
// runs. A new interval restarts a running ticker at once, and turning periodic
// checks off stops it; turning them on starts the ticker at the next
// connection through the group, as after an idle period. A check already
// running finishes with the options it started with.
func (g *URLTestGroup) SetProbeOptions(link string, interval time.Duration, idleTimeout time.Duration, periodicProbe string) error {
	if interval == 0 {
		interval = C.DefaultURLTestInterval
	}
	if idleTimeout == 0 {
		idleTimeout = C.DefaultURLTestIdleTimeout
	}
	if interval > idleTimeout {
		return E.New("interval must be less or equal than idle_timeout")
	}
	g.access.Lock()
	defer g.access.Unlock()
	g.optionsAccess.Lock()
	previousInterval := g.interval
	g.link, g.interval, g.idleTimeout, g.periodicProbe = link, interval, idleTimeout, periodicProbe
	g.optionsAccess.Unlock()
	if g.ticker == nil {
		return nil
	}
	if periodicProbe == option.PeriodicProbeOff {
		g.stopLoop()
		return nil
	}
	if interval != previousInterval {
		// The old callback goes first, so that a wake cannot reset the
		// ticker to the old interval afterwards.
		g.pause.UnregisterCallback(g.pauseCallback)
		g.ticker.Reset(interval)
		g.pauseCallback = pause.RegisterTicker(g.pause, g.ticker, interval, nil)
	}
	return nil
}

func (g *URLTestGroup) Touch() {
	if !g.started {
		return
	}
	g.access.Lock()
	defer g.access.Unlock()
	now := time.Now()
	if g.ticker != nil || g.closed || g.periodicOff() {
		g.lastActive.Store(now)
		return
	}
	_, interval, _ := g.probeOptions()
	// A group idle for longer than an interval checks at once; one that
	// was busy while periodic checks were off waits for the first tick.
	checkNow := now.Sub(g.lastActive.Load()) > interval
	g.lastActive.Store(now)
	ticker := time.NewTicker(interval)
	stop := make(chan struct{})
	g.ticker = ticker
	g.loopStop = stop
	g.pauseCallback = pause.RegisterTicker(g.pause, ticker, interval, nil)
	go g.loopCheck(ticker, stop, checkNow)
}

// stopLoop stops the ticker and its loopCheck goroutine. g.access must be held.
func (g *URLTestGroup) stopLoop() {
	if g.ticker == nil {
		return
	}
	g.ticker.Stop()
	g.ticker = nil
	g.pause.UnregisterCallback(g.pauseCallback)
	g.pauseCallback = nil
	close(g.loopStop)
	g.loopStop = nil
}

func (g *URLTestGroup) Close() error {
	g.access.Lock()
	defer g.access.Unlock()
	g.closed = true
	g.stopLoop()
	return nil
}

// selectLowest returns the member with the lowest latency plus latency_offset
// for network, read live in session latency mode, or nil when no member has a
// latency. The returned delay is the measured one, without the offset.
func (g *URLTestGroup) selectLowest(network string) (adapter.Outbound, uint16, string) {
	var (
		best      adapter.Outbound
		bestDelay uint16
		bestRank  int64
		bestFrom  string
	)
	for _, detour := range g.outbounds {
		if !common.Contains(detour.Network(), network) {
			continue
		}
		delay, source, ok := memberLatency(g.outbound, g.history, detour, g.sessionLatency)
		if !ok {
			continue
		}
		rank := offsetLatency(delay, g.latencyOffset[detour.Tag()])
		if best == nil || rank < bestRank {
			best, bestDelay, bestRank, bestFrom = detour, delay, rank, source
		}
	}
	return best, bestDelay, bestFrom
}

func (g *URLTestGroup) Select(network string) (adapter.Outbound, bool) {
	if g.sessionLatency {
		if outbound, _, _ := g.selectLowest(network); outbound != nil {
			return outbound, true
		}
	}
	// minDelay is the incumbent's delay plus its latency_offset, and only
	// means something while hasMin is set: a zero measured delay leaves it
	// unset, so any member can take over, as before offsets existed.
	var (
		minDelay    int64
		hasMin      bool
		minOutbound adapter.Outbound
	)
	consider := func(detour adapter.Outbound, delay uint16) {
		minOutbound = detour
		minDelay = offsetLatency(delay, g.latencyOffset[detour.Tag()])
		hasMin = delay != 0
	}
	switch network {
	case N.NetworkTCP:
		if selected := g.selectedOutboundTCP.Load(); selected != nil {
			if history := g.history.LoadURLTestHistory(RealTag(selected, N.NetworkTCP)); history != nil {
				consider(selected, history.Delay)
			}
		}
	case N.NetworkUDP:
		if selected := g.selectedOutboundUDP.Load(); selected != nil {
			if history := g.history.LoadURLTestHistory(RealTag(selected, N.NetworkUDP)); history != nil {
				consider(selected, history.Delay)
			}
		}
	}
	for _, detour := range g.outbounds {
		if !common.Contains(detour.Network(), network) {
			continue
		}
		history := g.history.LoadURLTestHistory(RealTag(detour, network))
		if history == nil {
			continue
		}
		if !hasMin || minDelay > offsetLatency(history.Delay, g.latencyOffset[detour.Tag()])+int64(g.tolerance) {
			consider(detour, history.Delay)
		}
	}
	if minOutbound == nil {
		for _, detour := range g.outbounds {
			if !common.Contains(detour.Network(), network) {
				continue
			}
			return detour, false
		}
		return nil, false
	}
	return minOutbound, true
}

func (g *URLTestGroup) loopCheck(ticker *time.Ticker, closeChan <-chan struct{}, checkNow bool) {
	if checkNow {
		g.CheckOutbounds(g.ctx, false)
	}
	for {
		select {
		case <-closeChan:
			return
		case <-ticker.C:
		}
		if _, _, idleTimeout := g.probeOptions(); time.Since(g.lastActive.Load()) > idleTimeout {
			g.access.Lock()
			if g.ticker == ticker {
				g.stopLoop()
			}
			g.access.Unlock()
			return
		}
		g.CheckOutbounds(g.ctx, false)
	}
}

func (g *URLTestGroup) CheckOutbounds(ctx context.Context, force bool) {
	_, _ = g.urlTest(ctx, force)
}

// URLTest runs a check on demand, as the Clash API requests it: every member
// is probed at once, even one measured recently. A running check is waited
// for first, for as long as ctx allows.
func (g *URLTestGroup) URLTest(ctx context.Context) (map[string]uint16, error) {
	for !g.checkAccess.TryLock() {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(checkWaitInterval):
		}
	}
	return g.runCheck(ctx, g.outbounds, true, true)
}

// CheckMembers probes outbounds, members of the group, waiting for a running
// check first for as long as ctx allows, and ranks the group again. Results
// measured within half an interval are reused. A loadbalance uses it to
// measure the members an enable_time change brought into play, which its
// periodic checks may not reach.
func (g *URLTestGroup) CheckMembers(ctx context.Context, outbounds []adapter.Outbound) {
	for !g.checkAccess.TryLock() {
		if g.isClosed() {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(checkWaitInterval):
		}
	}
	// Checked once the running check is done, which this one waited for:
	// periodic probes may have been turned off meanwhile.
	if g.isClosed() || g.periodicOff() {
		g.checkAccess.Unlock()
		return
	}
	_, _ = g.runCheck(ctx, outbounds, false, false)
}

func (g *URLTestGroup) isClosed() bool {
	g.access.Lock()
	defer g.access.Unlock()
	return g.closed
}

// checkWaitInterval is how often URLTest retries a group whose check is
// running.
const checkWaitInterval = 20 * time.Millisecond

// urlTest runs a check unless one is running, in which case it returns an
// empty result. A periodic check (force unset) probes the members
// periodic_probe selects and reuses results measured within half an interval.
// A forced check probes every member, but a loadbalance still reuses a nested
// group's delay and a result its members measured within half an interval.
func (g *URLTestGroup) urlTest(ctx context.Context, force bool) (map[string]uint16, error) {
	if !g.checkAccess.TryLock() {
		return make(map[string]uint16), nil
	}
	outbounds := g.outbounds
	if !force {
		outbounds = g.periodicTargets()
	}
	return g.runCheck(ctx, outbounds, force, false)
}

// runCheck probes outbounds with checkAccess held, and releases it.
func (g *URLTestGroup) runCheck(ctx context.Context, outbounds []adapter.Outbound, force bool, onDemand bool) (map[string]uint16, error) {
	defer g.checkAccess.Unlock()
	concurrency := 0
	if onDemand {
		concurrency = len(outbounds)
	}
	link, interval, _ := g.probeOptions()
	hooks := urlTestHooks{
		dataPathLatency: g.dataPathLatency,
		memberProbe:     g.memberProbe,
		afterProbe:      g.afterProbe,
		concurrency:     concurrency,
		bypassCache:     onDemand,
	}
	if !onDemand {
		hooks.eligible = g.memberEligible
	}
	result := urlTestOutbounds(ctx, g.outbound, g.history, g.logger, outbounds, link, interval, force, hooks)
	g.performUpdateCheck()
	if g.updateCallback != nil {
		g.updateCallback()
	}
	return result, nil
}

type urlTestResult struct {
	delay uint16
	err   error
}

// urlTestHooks lets a group outbound (loadbalance) decide per member whether
// to probe, reuse a cached delay or skip it, and observe each probe outcome.
type urlTestHooks struct {
	dataPathLatency bool
	memberProbe     func(detour adapter.Outbound, force bool) (uint16, time.Time, probeAction)
	afterProbe      func(memberTag string, delay uint16, ok bool)
	// concurrency is how many members are probed at once, 10 when zero.
	concurrency int
	// bypassCache makes memberProbe probe a member measured recently.
	bypassCache bool
	// eligible, when set, skips a queued probe of a member it rejects.
	eligible func(memberTag string) bool
}

type urlTestBatch struct {
	ctx      context.Context
	outbound adapter.OutboundManager
	history  *urltest.HistoryStorage
	logger   log.StructuredLogger
	batch    *batch.Batch[any]
	hooks    urlTestHooks
	checked  map[string]bool
	groups   []adapter.OutboundGroup
	access   sync.Mutex
	result   map[string]uint16
}

func URLTestOutbounds(ctx context.Context, outboundManager adapter.OutboundManager, history *urltest.HistoryStorage, logger log.StructuredLogger, outbounds []adapter.Outbound, link string, interval time.Duration, force bool) map[string]uint16 {
	return urlTestOutbounds(ctx, outboundManager, history, logger, outbounds, link, interval, force, urlTestHooks{})
}

func urlTestOutbounds(ctx context.Context, outboundManager adapter.OutboundManager, history *urltest.HistoryStorage, logger log.StructuredLogger, outbounds []adapter.Outbound, link string, interval time.Duration, force bool, hooks urlTestHooks) map[string]uint16 {
	concurrency := hooks.concurrency
	if concurrency < 10 {
		concurrency = 10
	}
	b, _ := batch.New(ctx, batch.WithConcurrencyNum[any](concurrency))
	testBatch := &urlTestBatch{
		ctx:      ctx,
		outbound: outboundManager,
		history:  history,
		logger:   logger,
		batch:    b,
		hooks:    hooks,
		checked:  make(map[string]bool),
		result:   make(map[string]uint16),
	}
	testBatch.test(outbounds, link, interval, force)
	b.Wait()
	for _, outboundGroup := range testBatch.groups {
		groupHistory := history.LoadURLTestHistory(RealTag(outboundGroup, N.NetworkTCP))
		if groupHistory != nil {
			testBatch.result[outboundGroup.Tag()] = groupHistory.Delay
		}
	}
	return testBatch.result
}

func (b *urlTestBatch) test(outbounds []adapter.Outbound, link string, interval time.Duration, force bool) {
	now := time.Now()
	for _, detour := range outbounds {
		tag := detour.Tag()
		if b.checked[tag] {
			continue
		}
		if b.hooks.memberProbe != nil {
			delay, measuredAt, action := b.hooks.memberProbe(detour, b.hooks.bypassCache)
			switch action {
			case probeUseCache:
				// Keep the time the reused result was measured, so that
				// reusing it does not make it look fresh for another
				// interval.
				if measuredAt.IsZero() {
					measuredAt = now
				}
				b.history.StoreURLTestHistory(tag, &adapter.URLTestHistory{
					Time:  measuredAt,
					Delay: delay,
				})
				b.logger.DebugEvent("urltest.result", "urltest result", log.String("tag", tag), log.Int64("latency_ms", int64(delay)))
				b.access.Lock()
				b.result[tag] = delay
				b.access.Unlock()
				if b.hooks.afterProbe != nil {
					b.hooks.afterProbe(tag, delay, true)
				}
				continue
			case probeSkip:
				continue
			}
			// The member decides what to probe: test the outbound it currently
			// routes through instead of recursing into nested groups.
			target, loaded := b.outbound.Outbound(RealTag(detour, N.NetworkTCP))
			if !loaded {
				continue
			}
			b.testOutboundVia(tag, detour, target, link, interval, force)
			continue
		}
		switch nested := detour.(type) {
		case *URLTest:
			b.checked[tag] = true
			b.groups = append(b.groups, nested)
			b.batch.Go(tag, func() (any, error) {
				nestedResult, _ := nested.group.urlTest(b.ctx, force)
				b.access.Lock()
				maps.Copy(b.result, nestedResult)
				b.access.Unlock()
				return nil, nil
			})
		case *LoadBalance:
			b.checked[tag] = true
			b.groups = append(b.groups, nested)
			nestedGroup := nested.group
			if nestedGroup == nil {
				continue
			}
			b.batch.Go(tag, func() (any, error) {
				nestedResult, _ := nestedGroup.urlTest(b.ctx, force)
				b.access.Lock()
				maps.Copy(b.result, nestedResult)
				b.access.Unlock()
				return nil, nil
			})
		case adapter.OutboundGroup:
			b.checked[tag] = true
			b.groups = append(b.groups, nested)
			b.test(common.FilterNotNil(common.Map(nested.All(), func(it string) adapter.Outbound {
				member, _ := b.outbound.Outbound(it)
				return member
			})), link, interval, force)
		default:
			b.testOutbound(tag, detour, link, interval, force)
		}
	}
}

// testOutbound probes target and reports the result under tag. History is
// keyed by the outbound actually probed.
func (b *urlTestBatch) testOutbound(tag string, target adapter.Outbound, link string, interval time.Duration, force bool) {
	b.testOutboundVia(tag, nil, target, link, interval, force)
}

// testOutboundVia is testOutbound for a target resolved through via, a member
// that routes through it. A probe that waited for its turn is dropped when via
// no longer routes through target, as when a nested loadbalance's member left
// its enable_time window meanwhile.
func (b *urlTestBatch) testOutboundVia(tag string, via adapter.Outbound, target adapter.Outbound, link string, interval time.Duration, force bool) {
	targetTag := target.Tag()
	if b.checked[targetTag] {
		return
	}
	history := b.history.LoadURLTestHistory(targetTag)
	if !force && urlTestHistoryFresh(history, interval) {
		return
	}
	b.checked[tag] = true
	b.checked[targetTag] = true
	b.batch.Go(targetTag, func() (any, error) {
		if b.hooks.eligible != nil && !b.hooks.eligible(tag) {
			return nil, nil
		}
		if via != nil && b.hooks.eligible != nil && RealTag(via, N.NetworkTCP) != targetTag {
			return nil, nil
		}
		testCtx, cancel := context.WithTimeout(b.ctx, C.TCPTimeout)
		defer cancel()
		testChan := make(chan urlTestResult, 1)
		go func() {
			var (
				delay   uint16
				testErr error
			)
			if b.hooks.dataPathLatency {
				delay, testErr = urltest.URLTestDataPath(testCtx, link, target)
			} else {
				delay, testErr = urltest.URLTest(testCtx, link, target)
			}
			testChan <- urlTestResult{delay, testErr}
		}()
		var testResult urlTestResult
		select {
		case testResult = <-testChan:
		case <-testCtx.Done():
			testResult.err = testCtx.Err()
		}
		if testResult.err != nil {
			if b.ctx.Err() != nil {
				return nil, nil
			}
			b.logger.DebugEvent("urltest.error", "urltest error", log.Err(testResult.err), log.String("tag", tag))
			b.history.DeleteURLTestHistory(targetTag)
			if b.hooks.afterProbe != nil {
				b.hooks.afterProbe(tag, 0, false)
			}
		} else {
			b.logger.DebugEvent("urltest.result", "urltest result", log.String("tag", tag), log.Int64("latency_ms", int64(testResult.delay)))
			b.history.StoreURLTestHistory(targetTag, &adapter.URLTestHistory{
				Time:  time.Now(),
				Delay: testResult.delay,
			})
			b.access.Lock()
			b.result[tag] = testResult.delay
			b.access.Unlock()
			if b.hooks.afterProbe != nil {
				b.hooks.afterProbe(tag, testResult.delay, true)
			}
		}
		return nil, nil
	})
}

func (g *URLTestGroup) performUpdateCheck() {
	g.updateAccess.Lock()
	defer g.updateAccess.Unlock()
	var (
		updated  bool
		selected bool
	)
	if outbound, exists := g.Select(N.NetworkTCP); outbound != nil && (g.selectedOutboundTCP.Load() == nil || (exists && outbound != g.selectedOutboundTCP.Load())) {
		if g.selectedOutboundTCP.Load() != nil {
			updated = true
		}
		g.selectedOutboundTCP.Store(outbound)
		selected = true
	}
	if outbound, exists := g.Select(N.NetworkUDP); outbound != nil && (g.selectedOutboundUDP.Load() == nil || (exists && outbound != g.selectedOutboundUDP.Load())) {
		if g.selectedOutboundUDP.Load() != nil {
			updated = true
		}
		g.selectedOutboundUDP.Store(outbound)
		selected = true
	}
	if updated {
		g.interruptGroup.Interrupt(g.interruptExternalConnections)
	}
	if selected {
		g.history.NotifyUpdated()
	}
}
