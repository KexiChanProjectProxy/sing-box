package group

import (
	"context"
	"io"
	"math/rand"
	"net"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/adapter/outbound"
	"github.com/sagernet/sing-box/common/interrupt"
	"github.com/sagernet/sing-box/common/transportstats"
	"github.com/sagernet/sing-box/common/urltest"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing-box/route"
	"github.com/sagernet/sing/common"
	E "github.com/sagernet/sing/common/exceptions"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/service"
)

func RegisterLoadBalance(registry *outbound.Registry) {
	outbound.Register(registry, C.TypeLoadBalance, NewLoadBalance)
}

var (
	_ adapter.OutboundGroup            = (*LoadBalance)(nil)
	_ adapter.URLTestGroup             = (*LoadBalance)(nil)
	_ adapter.OutboundWithPreferDomain = (*LoadBalance)(nil)
	_ adapter.ConnectionSelectingGroup = (*LoadBalance)(nil)
	_ adapter.Referrer                 = (*LoadBalance)(nil)
)

type LoadBalance struct {
	outbound.Adapter
	ctx              context.Context
	outbound         adapter.OutboundManager
	logger           log.StructuredLogger
	tags             []string
	primaryTags      []string
	backupTags       []string
	primaryOutbounds map[string]adapter.Outbound
	backupOutbounds  map[string]adapter.Outbound
	// settings holds every option but the members; see cfg.
	settings atomic.Pointer[loadBalanceSettings]
	// settingsAccess serialises runtime updates of settings.
	settingsAccess sync.Mutex
	interruptGroup *interrupt.Group
	history        *urltest.HistoryStorage
	group          *URLTestGroup
	snapshot       atomic.Pointer[CandidateSnapshot]
	// hashRing keeps the consistent hash ring between connections.
	hashRing hashRingCache
	// rebuildMu serialises snapshot rebuilds, which read the current snapshot
	// and store a successor derived from it.
	rebuildMu      sync.Mutex
	latencyStats   map[string]*transportstats.Recorder
	latencyStatsMu sync.Mutex
	// latencyRecorderFactory overrides how history recorders are built, so that
	// tests can drive the window with their own clock. nil uses the wall clock.
	latencyRecorderFactory func() *transportstats.Recorder
	// statsEnabled is set once the sorter reads transport statistics.
	statsEnabled atomic.Bool
	// clock overrides the time enable_time is read at, for tests. nil reads
	// the wall clock.
	clock func() time.Time
	// scheduleKey names the members enable_time disabled when the published
	// snapshot was built; it is guarded by rebuildMu.
	scheduleKey string
	// scheduleMu serialises reconcileSchedule, and guards memberDisabled,
	// the state last applied to each member, and scheduleClosed.
	scheduleMu     sync.Mutex
	memberDisabled map[string]bool
	scheduleClosed bool
	// scheduleWake wakes the schedule loop after a runtime change.
	scheduleWake chan struct{}
	// settling counts the enable_time changes whose health check has not
	// finished; pool changes meanwhile interrupt nothing.
	settling atomic.Int64
	// checkMembers overrides how those members are checked, for tests. nil
	// uses the health check group.
	checkMembers func(ctx context.Context, outbounds []adapter.Outbound)
	// checkAccess guards the queue of members waiting for that check, the
	// settling holds it releases, and whether its worker runs.
	checkAccess  sync.Mutex
	checkQueue   map[string]adapter.Outbound
	checkHolds   int64
	checkRunning bool
	// publishedKey is scheduleKey, readable by the groups above this one
	// without rebuildMu.
	publishedKey atomic.Pointer[string]
	// changePending is set when the published pool was built while a
	// schedule change was pending, so that the next rebuild counts as part
	// of it. Written with rebuildMu held.
	changePending atomic.Bool
	// appliedKey is the disabled key reconcileSchedule last applied.
	appliedKey atomic.Pointer[string]
	// reconciledPool holds the members in the pool when reconcileSchedule
	// last ran; guarded by scheduleMu.
	reconciledPool map[string]bool
	// checkCtx is the context of those checks, which closeSchedule cancels.
	checkCtx    context.Context
	checkCancel context.CancelFunc
}

func NewLoadBalance(ctx context.Context, router adapter.Router, logger log.StructuredLogger, tag string, options option.LoadBalanceOutboundOptions) (adapter.Outbound, error) {
	settings, err := newLoadBalanceSettings(options)
	if err != nil {
		return nil, err
	}
	allOutbounds := append(options.PrimaryOutbounds, options.BackupOutbounds...)
	if common.Contains(allOutbounds, tag) {
		return nil, E.New("loadbalance tag ", tag, " appears in primary_outbounds or backup_outbounds (self-reference)")
	}
	allTags := append(options.PrimaryOutbounds, options.BackupOutbounds...)
	lb := &LoadBalance{
		Adapter:          outbound.NewAdapter(C.TypeLoadBalance, tag, []string{N.NetworkTCP, N.NetworkUDP}, allTags),
		ctx:              ctx,
		outbound:         service.FromContext[adapter.OutboundManager](ctx),
		logger:           logger,
		tags:             allTags,
		primaryTags:      options.PrimaryOutbounds,
		backupTags:       options.BackupOutbounds,
		primaryOutbounds: make(map[string]adapter.Outbound),
		backupOutbounds:  make(map[string]adapter.Outbound),
		interruptGroup:   interrupt.NewGroup(),
		memberDisabled:   make(map[string]bool),
		scheduleWake:     make(chan struct{}, 1),
	}
	lb.settings.Store(settings)
	if settings.sorter.usesLatencyWindow {
		lb.latencyStats = make(map[string]*transportstats.Recorder)
	}
	if options.WeightedDelay != nil {
		logger.WarnEvent("loadbalance.weighted_delay.deprecated",
			"weighted_delay is deprecated, use sorter instead",
			log.String("tag", tag))
	}
	lb.warnCoarseProbeInterval(logger, tag)
	return lb, nil
}

// warnCoarseProbeInterval reports a probe interval too coarse for the latency
// windows the sorter averages over. With an interval more than half the window,
// the window holds at most two samples, or none, in which case the latest delay
// is read instead, so the key behaves much like the latest delay.
func (l *LoadBalance) warnCoarseProbeInterval(logger log.StructuredLogger, tag string) {
	window := l.memberSorter().narrowestLatencyWindow
	if window == 0 {
		return
	}
	interval := l.probeInterval()
	if interval*2 <= window {
		return
	}
	logger.WarnEvent("loadbalance.sorter.coarse_interval",
		"probe interval is too coarse for the sorter's latency window, which holds too few samples for a meaningful average",
		log.String("tag", tag),
		log.Duration("interval", interval),
		log.Duration("window", window))
}

func (l *LoadBalance) Start(stage adapter.StartStage, scope *adapter.Scope) error {
	switch stage {
	case adapter.StartStateStart:
		return l.start()
	case adapter.StartStateStarted:
		l.group.PostStart()
		scope.Add(l.group.Close)
		done := make(chan struct{})
		go l.scheduleLoop(done)
		scope.Add(func() error {
			close(done)
			l.closeSchedule()
			return nil
		})
	}
	return nil
}

func (l *LoadBalance) start() error {
	outbounds := make([]adapter.Outbound, 0, len(l.tags))
	for i, tag := range l.primaryTags {
		detour, loaded := l.outbound.Outbound(tag)
		if !loaded {
			return E.New("primary outbound ", i, " not found: ", tag)
		}
		l.primaryOutbounds[tag] = detour
		outbounds = append(outbounds, detour)
	}
	for i, tag := range l.backupTags {
		detour, loaded := l.outbound.Outbound(tag)
		if !loaded {
			return E.New("backup outbound ", i, " not found: ", tag)
		}
		l.backupOutbounds[tag] = detour
		outbounds = append(outbounds, detour)
	}
	settings := l.cfg()
	group, err := NewURLTestGroup(l.ctx, l.outbound, l.logger, outbounds, settings.url, settings.interval, 0, settings.idleTimeout, false)
	if err != nil {
		return err
	}
	group.periodicProbe = settings.periodicProbe
	group.probeScope = l.poolOutbounds
	group.updateCallback = l.rebuildSnapshot
	group.dataPathLatency = true
	group.memberProbe = l.memberProbe
	group.afterProbe = func(tag string, delay uint16, ok bool) {
		if !ok {
			l.resetWindow(tag)
			return
		}
		l.observeDelay(tag, delay)
	}
	l.group = group
	l.history = group.history
	group.memberEligible = l.memberEnabled
	l.enableTransportStats()
	l.reconcileSchedule(true)
	return nil
}

// maxGroupDepth bounds how far the group walks into nested groups, so that a
// configuration cycle cannot hang startup or scoring.
const maxGroupDepth = 16

// enableTransportStats asks every outbound reachable from this group to start
// collecting the directions the sorter ranks on. It descends into nested groups,
// because a nested member carries traffic through one of its own members and it
// is that outbound which owns the connection being measured.
//
// Members are already started by the time a group starts, so enabling is
// expected to take effect on the connections an outbound opens from now on.
func (l *LoadBalance) enableTransportStats() {
	directions := l.memberSorter().directions
	if len(directions) == 0 {
		return
	}
	l.statsEnabled.Store(true)
	seen := make(map[string]int)
	var enabled int
	for _, outbounds := range []map[string]adapter.Outbound{l.primaryOutbounds, l.backupOutbounds} {
		for _, detour := range outbounds {
			enabled += l.enableTransportStatsOn(detour, directions, seen, 0)
		}
	}
	if enabled == 0 {
		l.logger.WarnEvent("loadbalance.sorter.unsupported",
			"sorter reads transport statistics but no member reports them",
			log.String("tag", l.Tag()))
	}
}

// enableTransportStatsOn enables collection on detour, or on every outbound it
// resolves to when it is a group, and returns how many were enabled.
//
// seen records the shallowest depth each outbound was visited at. An outbound
// reached again at a shallower depth is walked again, because the earlier visit
// may have been cut short by maxGroupDepth before reaching its members.
func (l *LoadBalance) enableTransportStatsOn(detour adapter.Outbound, directions []adapter.TransportStatsDirection, seen map[string]int, depth int) int {
	if detour == nil || depth >= maxGroupDepth {
		return 0
	}
	previousDepth, visited := seen[detour.Tag()]
	if visited && previousDepth <= depth {
		return 0
	}
	seen[detour.Tag()] = depth
	if member, isStatsMember := detour.(adapter.OutboundWithTransportStats); isStatsMember {
		if visited {
			// Already enabled on the deeper visit; enabling is idempotent but the
			// count must not include it twice.
			return 0
		}
		for _, direction := range directions {
			member.EnableTransportStats(direction)
		}
		return 1
	}
	group, isGroup := detour.(adapter.OutboundGroup)
	if !isGroup || l.outbound == nil {
		return 0
	}
	var enabled int
	for _, tag := range group.All() {
		if nested, loaded := l.outbound.Outbound(tag); loaded {
			enabled += l.enableTransportStatsOn(nested, directions, seen, depth+1)
		}
	}
	return enabled
}

// resolveStatsMember follows a member down to the outbound currently carrying
// its traffic and returns it when its protocol reports transport statistics.
//
// A nested group is resolved through its current selection. For a selector or
// urltest that is exactly the outbound the traffic uses. A nested loadbalance
// spreads its traffic over a whole pool, so its best ranked member stands in
// for the pool and the statistics describe only that part of it.
func (l *LoadBalance) resolveStatsMember(detour adapter.Outbound) adapter.OutboundWithTransportStats {
	for depth := 0; depth < maxGroupDepth; depth++ {
		if detour == nil {
			return nil
		}
		if member, isStatsMember := detour.(adapter.OutboundWithTransportStats); isStatsMember {
			return member
		}
		group, isGroup := detour.(adapter.OutboundGroup)
		if !isGroup || l.outbound == nil {
			return nil
		}
		next := group.Selected(N.NetworkTCP)
		if next == nil || next == detour {
			return nil
		}
		detour = next
	}
	return nil
}

// now is the tag of the member a new connection would most likely use: the
// best candidate, or the first configured member before any are scored.
func (l *LoadBalance) now() string {
	snapshot := l.snapshot.Load()
	// A member enable_time disabled since the pool was published is skipped,
	// and with every member disabled it is empty.
	if snapshot != nil {
		for _, candidate := range snapshot.Candidates {
			if l.memberEnabled(candidate.Tag) {
				return candidate.Tag
			}
		}
	}
	for _, tags := range [][]string{l.primaryTags, l.backupTags} {
		for _, tag := range tags {
			if l.memberEnabled(tag) {
				return tag
			}
		}
	}
	return ""
}

func (l *LoadBalance) All() []string {
	return l.tags
}

// Selected reports the member a new connection would most likely use. The
// group picks a member for each connection when it dials, so routing does
// not resolve it to this member; see SelectsPerConnection.
func (l *LoadBalance) Selected(network string) adapter.Outbound {
	selected, _ := l.selected(network, make(map[selectionKey]selection))
	return selected
}

// selection is what a nested loadbalance selected for a network within one
// Selected call.
type selection struct {
	outbound adapter.Outbound
	ok       bool
}

// selectionKey names a nested loadbalance asked for a network.
type selectionKey struct {
	group   *LoadBalance
	network string
}

// selected is Selected that also reports whether the member carries network,
// rather than being only the fallback. memo holds the answer of every nested
// loadbalance already asked within the same call, so that groups shared by
// several paths are asked once.
func (l *LoadBalance) selected(network string, memo map[selectionKey]selection) (adapter.Outbound, bool) {
	key := selectionKey{l, network}
	if answer, done := memo[key]; done {
		return answer.outbound, answer.ok
	}
	memo[key] = selection{}
	outbound, ok := l.selectedUncached(network, memo)
	memo[key] = selection{outbound, ok}
	return outbound, ok
}

func (l *LoadBalance) selectedUncached(network string, memo map[selectionKey]selection) (adapter.Outbound, bool) {
	// The best ranked candidate that can carry the network, so a TUN flow
	// such as ping is not sent to a member without it.
	// A member enable_time disabled since the pool was published is
	// skipped, and with every member disabled there is none.
	if snapshot := l.snapshot.Load(); snapshot != nil {
		for _, candidate := range snapshot.Candidates {
			if l.memberEnabled(candidate.Tag) && selectable(candidate.Outbound, network, memo) {
				return candidate.Outbound, true
			}
		}
	}
	// Before any are ranked, or with none of the pool able to: the first
	// enabled member that can, else the first enabled one that is not a
	// nested group selecting nothing.
	var fallback adapter.Outbound
	for _, members := range []struct {
		tags      []string
		outbounds map[string]adapter.Outbound
	}{{l.primaryTags, l.primaryOutbounds}, {l.backupTags, l.backupOutbounds}} {
		for _, tag := range members.tags {
			detour := members.outbounds[tag]
			if detour == nil || !l.memberEnabled(tag) {
				continue
			}
			if selectable(detour, network, memo) {
				return detour, true
			}
			if _, isGroup := detour.(adapter.OutboundGroup); !isGroup && fallback == nil {
				fallback = detour
			}
		}
	}
	return fallback, false
}

// selectable reports whether detour can take a flow of network now: a member
// that carries it, or a nested group whose current selection, followed down
// through further groups, ends at one.
func selectable(detour adapter.Outbound, network string, memo map[selectionKey]selection) bool {
	for depth := 0; depth < maxGroupDepth; depth++ {
		switch group := detour.(type) {
		case *LoadBalance:
			_, ok := group.selected(network, memo)
			return ok
		case adapter.OutboundGroup:
			detour = group.Selected(network)
			if detour == nil {
				return false
			}
			continue
		}
		return carriesNetwork(detour, network)
	}
	return false
}

// emptyNested reports whether detour is a nested group that selects no member
// for TCP or UDP now, followed down through further groups, as a loadbalance
// whose members are all outside their enable_time windows; a seed leaves it
// out.
func emptyNested(detour adapter.Outbound, memo map[selectionKey]selection) bool {
	if _, isGroup := detour.(adapter.OutboundGroup); !isGroup {
		return false
	}
	return !selectable(detour, N.NetworkTCP, memo) && !selectable(detour, N.NetworkUDP, memo)
}

// carriesNetwork reports whether detour handles network. A nested group
// counts, since its own selection decides.
func carriesNetwork(detour adapter.Outbound, network string) bool {
	if detour == nil {
		return false
	}
	if _, isGroup := detour.(adapter.OutboundGroup); isGroup {
		return true
	}
	return common.Contains(detour.Network(), network)
}

func (l *LoadBalance) SelectsPerConnection() bool {
	return true
}

func (l *LoadBalance) AttachConnection(closer io.Closer) func() {
	l.group.Touch()
	return l.interruptGroup.Add(closer, true)
}

func (l *LoadBalance) PreferDomain() bool {
	return l.cfg().preferDomain
}

func (l *LoadBalance) OverrideIP() *option.OverrideIPOptions {
	return l.cfg().overrideIP
}

func (l *LoadBalance) DialContext(ctx context.Context, network string, destination M.Socksaddr) (net.Conn, error) {
	networkName := N.NetworkName(network)
	if networkName != N.NetworkTCP && networkName != N.NetworkUDP {
		return nil, E.Extend(N.ErrUnknownNetwork, network)
	}
	l.group.Touch()
	metadata := loadBalanceMetadata(ctx)
	metadata.Network = networkName
	metadata.Destination = destination
	selected, found, err := l.pickCandidate(metadata)
	if err != nil {
		return nil, err
	}
	ctx = l.memberDialContext(ctx)
	var conn net.Conn
	_, err = l.walk(ctx, selected, found, networkName, func(ctx context.Context, detour adapter.Outbound) error {
		var dialErr error
		conn, dialErr = detour.DialContext(ctx, network, destination)
		return dialErr
	})
	if err != nil {
		return nil, err
	}
	return l.interruptGroup.NewConn(conn, interrupt.IsExternalConnectionFromContext(ctx)), nil
}

func (l *LoadBalance) ListenPacket(ctx context.Context, destination M.Socksaddr) (net.PacketConn, error) {
	l.group.Touch()
	metadata := loadBalanceMetadata(ctx)
	metadata.Network = N.NetworkUDP
	metadata.Destination = destination
	selected, found, err := l.pickCandidate(metadata)
	if err != nil {
		return nil, err
	}
	ctx = l.memberDialContext(ctx)
	var conn net.PacketConn
	_, err = l.walk(ctx, selected, found, N.NetworkUDP, func(ctx context.Context, detour adapter.Outbound) error {
		var listenErr error
		conn, listenErr = detour.ListenPacket(ctx, destination)
		return listenErr
	})
	if err != nil {
		return nil, err
	}
	return l.interruptGroup.NewPacketConn(conn, interrupt.IsExternalConnectionFromContext(ctx)), nil
}

func (l *LoadBalance) memberDialContext(ctx context.Context) context.Context {
	settings := l.cfg()
	if settings.preferDomain || adapter.PreferDomainFromContext(ctx) {
		ctx = adapter.ContextWithPreferDomain(ctx, true)
	}
	return withOverrideIPContext(ctx, settings.overrideIP)
}

// walk dials the strategy's first choice, then every remaining configured
// primary and backup ordered by last measured delay, until one succeeds.
// Global state (snapshot, hash ring, interrupt group) is left untouched.
func (l *LoadBalance) walk(ctx context.Context, selected Candidate, found bool, network string, dial func(context.Context, adapter.Outbound) error) (Candidate, error) {
	var selectedPtr *Candidate
	if found {
		selectedPtr = &selected
	}
	attempts := l.failoverAttempts(selectedPtr, network)
	used, tried, err := l.dialAttempts(ctx, attempts, dial)
	if err != nil {
		if len(tried) > 1 {
			l.logger.ErrorEventContext(ctx, "loadbalance.failover.exhausted", "loadbalance fail-over exhausted",
				log.String("selected", selected.Tag),
				log.String("tried", strings.Join(tried, ",")),
				log.Err(err))
		}
		return Candidate{}, err
	}
	if !found || used.Tag != selected.Tag {
		l.logger.InfoEventContext(ctx, "loadbalance.failover", "loadbalance fail-over",
			log.String("selected", selected.Tag),
			log.String("used", used.Tag),
			log.String("tried", strings.Join(tried, ",")))
	}
	return used, nil
}

// failoverAttempts builds the frozen per-connection attempt order: selected
// first, then untried primaries by last raw delay, then untried backups by last
// raw delay. Members that do not support network, and members outside their
// enable_time, are skipped; the latter also covers a selection made from a
// pool published just before a window closed.
func (l *LoadBalance) failoverAttempts(selected *Candidate, network string) []Candidate {
	settings := l.cfg()
	offsets := settings.latencyOffset
	now := l.timeNow()
	tried := make(map[string]struct{}, len(l.tags))
	for _, tag := range l.tags {
		if !settings.schedule.enabled(tag, now) {
			tried[tag] = struct{}{}
		}
	}
	attempts := make([]Candidate, 0, len(l.primaryTags)+len(l.backupTags))
	if selected != nil && selected.Outbound != nil && common.Contains(selected.Outbound.Network(), network) {
		if _, disabled := tried[selected.Tag]; !disabled {
			attempts = append(attempts, *selected)
			tried[selected.Tag] = struct{}{}
		}
	}
	attempts = append(attempts, l.poolByLastDelay(l.primaryTags, l.primaryOutbounds, true, network, tried, offsets)...)
	attempts = append(attempts, l.poolByLastDelay(l.backupTags, l.backupOutbounds, false, network, tried, offsets)...)
	return attempts
}

func (l *LoadBalance) poolByLastDelay(tags []string, outbounds map[string]adapter.Outbound, isPrimary bool, network string, tried map[string]struct{}, offsets map[string]int32) []Candidate {
	var measured, unmeasured []Candidate
	for _, tag := range tags {
		if _, done := tried[tag]; done {
			continue
		}
		detour := outbounds[tag]
		if detour == nil || !common.Contains(detour.Network(), network) {
			continue
		}
		tried[tag] = struct{}{}
		candidate := Candidate{Tag: tag, Outbound: detour, IsPrimary: isPrimary, Offset: offsets[tag]}
		if delay, ok := l.liveMemberDelay(tag, detour); ok && delay != 0 {
			candidate.Latency = delay
			measured = append(measured, candidate)
		} else {
			unmeasured = append(unmeasured, candidate)
		}
	}
	sortCandidatesByLatency(measured)
	sortCandidatesByLatency(unmeasured)
	return append(measured, unmeasured...)
}

// dialAttempts tries each candidate once, in order. It returns the successful
// candidate and the tags attempted (including the successful one).
func (l *LoadBalance) dialAttempts(ctx context.Context, attempts []Candidate, dial func(context.Context, adapter.Outbound) error) (Candidate, []string, error) {
	if len(attempts) == 0 {
		return Candidate{}, nil, l.emptyPoolError()
	}
	tried := make([]string, 0, len(attempts))
	var lastErr error
	for _, candidate := range attempts {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return Candidate{}, tried, ctxErr
		}
		if !l.memberEnabled(candidate.Tag) {
			// Its window closed while an earlier attempt was dialing.
			continue
		}
		tried = append(tried, candidate.Tag)
		err := dial(ctx, candidate.Outbound)
		if err == nil {
			return candidate, tried, nil
		}
		realTag := l.realTag(candidate.Outbound)
		l.logger.ErrorEventContext(ctx, "urltest.error", "urltest error", log.Err(err), log.String("tag", realTag))
		l.history.DeleteURLTestHistory(realTag)
		l.resetWindow(candidate.Tag)
		lastErr = err
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return Candidate{}, tried, ctxErr
	}
	if lastErr == nil {
		return Candidate{}, tried, l.emptyPoolError()
	}
	return Candidate{}, tried, lastErr
}

func (l *LoadBalance) URLTest(ctx context.Context) (map[string]uint16, error) {
	return l.group.URLTest(ctx)
}

func (l *LoadBalance) CheckOutbounds() {
	l.group.CheckOutbounds(l.ctx, true)
}

func (l *LoadBalance) PerformUpdateCheck() {
	l.rebuildSnapshot()
}

func (l *LoadBalance) selectCandidate(metadata adapter.InboundContext) (Candidate, error) {
	candidate, found, err := l.pickCandidate(metadata)
	if err != nil {
		return Candidate{}, err
	}
	if !found {
		return Candidate{}, l.emptyPoolError()
	}
	return candidate, nil
}

// pickCandidate returns the strategy's first choice. found is false (with a nil
// error) when the snapshot is empty and empty_pool_action is error; strategy
// errors such as an empty hash key are returned as errors.
func (l *LoadBalance) pickCandidate(metadata adapter.InboundContext) (Candidate, bool, error) {
	settings := l.cfg()
	snapshot := l.snapshot.Load()
	if settings.sessionLatency {
		if live := l.liveSnapshot(snapshot); live != nil {
			snapshot = live
		}
	}
	if snapshot == nil || len(snapshot.Candidates) == 0 {
		if settings.emptyPoolAction == "random" {
			candidate, err := l.selectEmptyPoolFallback()
			if err != nil {
				return Candidate{}, false, nil
			}
			return candidate, true, nil
		}
		return Candidate{}, false, nil
	}
	if settings.strategy == "random" {
		candidate, err := SelectRandomFromSnapshot(snapshot)
		if err != nil {
			return Candidate{}, false, E.Cause(err, "loadbalance")
		}
		return candidate, true, nil
	}
	hash := settings.hash
	key := computeHashKey(hash, metadata)
	onEmptyKey := "random"
	virtualNodes := 0
	keySalt := ""
	if hash != nil {
		if hash.OnEmptyKey != "" {
			onEmptyKey = hash.OnEmptyKey
		}
		virtualNodes = hash.VirtualNodes
		keySalt = hash.KeySalt
	}
	candidate, err := selectFromSnapshot(&l.hashRing, snapshot, key, onEmptyKey, virtualNodes, keySalt)
	if err != nil {
		return Candidate{}, false, E.Cause(err, "loadbalance")
	}
	return candidate, true, nil
}

func (l *LoadBalance) computeHashKey(metadata adapter.InboundContext) string {
	return computeHashKey(l.cfg().hash, metadata)
}

func computeHashKey(hash *option.LoadBalanceHashOptions, metadata adapter.InboundContext) string {
	if hash == nil || len(hash.KeyParts) == 0 {
		return ""
	}
	parts := make([]string, 0, len(hash.KeyParts))
	for _, part := range hash.KeyParts {
		derived := route.DeriveHashKeyPart(metadata, part)
		if derived != "" {
			parts = append(parts, derived)
		}
	}
	return strings.Join(parts, "|")
}

// rebuildSnapshot re-ranks the members and republishes the candidate pool.
//
// A pool change interrupts the group's connections as
// interrupt_exist_connections says, except when enable_time disabled or
// enabled a member since the published pool was built: a member leaving its
// window serves its connections to the end, and the others keep theirs.
//
// It reads the previous snapshot, derives the next one from it and stores the
// result, so concurrent rebuilds are serialised: the Clash API can call it
// through PerformUpdateCheck while a health check round is calling it, and
// without this they could duplicate a generation, clobber each other's pool, or
// interrupt live connections twice.
func (l *LoadBalance) rebuildSnapshot() {
	l.rebuildMu.Lock()
	defer l.rebuildMu.Unlock()
	l.rebuildLocked(l.cfg(), l.timeNow())
}

// refreshPool publishes the pool for settings at now: the startup seed again
// while no health result has replaced it, a ranked pool otherwise.
func (l *LoadBalance) refreshPool(settings *loadBalanceSettings, now time.Time) {
	l.rebuildMu.Lock()
	defer l.rebuildMu.Unlock()
	if snap := l.snapshot.Load(); snap == nil || snap.Seed {
		l.seedLocked(settings, now)
		return
	}
	l.rebuildLocked(settings, now)
}

// rebuildLocked is rebuildSnapshot with rebuildMu held, reading one set of
// settings and one time throughout, so that the interrupt decision and the
// pool it publishes agree.
func (l *LoadBalance) rebuildLocked(settings *loadBalanceSettings, now time.Time) {
	scheduleKey, settling, pending := l.scheduleStateDetail(settings, now)
	snap := l.snapshot.Load()
	var previous []Candidate
	if snap != nil {
		previous = snap.Candidates
	}
	candidates := l.computeCandidates(settings, now, previous, false)
	// Nested groups read their own clock and settle on their own: a window
	// boundary or a settle landing while the members were ranked shows in
	// a second read, and counts as a schedule change too.
	afterKey, afterSettling, afterPending := l.scheduleStateDetail(settings, l.timeNow())
	// A rebuild after one made while a change was pending counts as part
	// of that change too.
	scheduleChanged := scheduleKey != l.scheduleKey || afterKey != scheduleKey || l.changePending.Load()
	settling = settling || afterSettling
	pending = pending || afterPending || afterKey != scheduleKey
	if len(candidates) == 0 && snap != nil && (snap.Seed || snapshotAllZeroLatency(snap)) && l.hasPendingSelfTestingMember(settings, now) {
		return
	}
	// The key the candidates were ranked under, recorded once the pool is
	// published, so that a group above never reads it with the pool before.
	// While a change is pending, such as a nested group's check after its
	// window opened, the next rebuild, which its result fills, counts as
	// part of the change.
	defer func() {
		l.changePending.Store(pending)
		l.setScheduleKey(scheduleKey)
	}()
	if snap != nil && sameCandidateSet(snap.Candidates, candidates) {
		l.snapshot.Store(&CandidateSnapshot{
			Candidates: candidates,
			Generation: snap.Generation,
			// An empty seed, every member disabled, stays a seed while no
			// member has a health result, so that a window opening
			// publishes the members unmeasured rather than an empty
			// pool. Once one has, the pool is ranked from results.
			Seed: snap.Seed && len(candidates) == 0 && !l.anyMemberMeasured(),
		})
		return
	}
	generation := uint64(1)
	if snap != nil {
		generation = snap.Generation + 1
	}
	l.snapshot.Store(&CandidateSnapshot{
		Candidates: candidates,
		Generation: generation,
	})
	if snap != nil && !scheduleChanged && !settling {
		l.interruptGroup.Interrupt(settings.interruptExternalConnections)
	}
}

// computeCandidates ranks the members and returns the pool: the top primaries,
// kept within tolerance of previous, or the backups when no primary is
// healthy. quiet leaves out the per-member score events, for rankings made
// per connection.
func (l *LoadBalance) computeCandidates(settings *loadBalanceSettings, now time.Time, previous []Candidate, quiet bool) []Candidate {
	primaryCandidates := l.healthyCandidates(settings, now, l.primaryTags, l.primaryOutbounds, true, quiet)
	if len(primaryCandidates) > 0 {
		return selectTopNWithTolerance(primaryCandidates, settings.topNPrimary, settings.tolerance, previous)
	}
	return l.healthyCandidates(settings, now, l.backupTags, l.backupOutbounds, false, quiet)
}

// liveSnapshot ranks the members again for one connection in session latency
// mode, so that the pool follows the live latency of each member's connections
// between health checks. It is neither published nor counted as a pool
// change, and returns nil when no member is healthy, leaving the published
// snapshot to decide.
func (l *LoadBalance) liveSnapshot(published *CandidateSnapshot) *CandidateSnapshot {
	var previous []Candidate
	var generation uint64
	if published != nil {
		previous = published.Candidates
		generation = published.Generation
	}
	candidates := l.computeCandidates(l.cfg(), l.timeNow(), previous, true)
	if len(candidates) == 0 {
		return nil
	}
	return &CandidateSnapshot{Candidates: candidates, Generation: generation}
}

// seedInitialSnapshot publishes the unmeasured startup pool: every enabled
// primary, or every enabled backup when no primary is enabled. It is
// published again when enable_time changes before the first health result.
func (l *LoadBalance) seedInitialSnapshot() {
	l.rebuildMu.Lock()
	defer l.rebuildMu.Unlock()
	l.seedLocked(l.cfg(), l.timeNow())
}

func (l *LoadBalance) seedLocked(settings *loadBalanceSettings, now time.Time) {
	schedule := settings.schedule
	key, _, pending := l.scheduleStateDetail(settings, now)
	// As in rebuildLocked, recorded once the pool is published.
	defer func() {
		l.changePending.Store(pending)
		l.setScheduleKey(key)
	}()
	memo := make(map[selectionKey]selection)
	candidates := make([]Candidate, 0, len(l.primaryTags))
	for _, tag := range l.primaryTags {
		if !schedule.enabled(tag, now) || emptyNested(l.primaryOutbounds[tag], memo) {
			continue
		}
		if detour := l.primaryOutbounds[tag]; detour != nil {
			candidates = append(candidates, Candidate{
				Tag:       tag,
				Outbound:  detour,
				IsPrimary: true,
			})
		}
	}
	if len(candidates) == 0 {
		for _, tag := range l.backupTags {
			if !schedule.enabled(tag, now) || emptyNested(l.backupOutbounds[tag], memo) {
				continue
			}
			if detour := l.backupOutbounds[tag]; detour != nil {
				candidates = append(candidates, Candidate{
					Tag:      tag,
					Outbound: detour,
				})
			}
		}
	}
	previous := l.snapshot.Load()
	generation := uint64(1)
	if previous != nil {
		if previous.Seed && sameCandidateSet(previous.Candidates, candidates) {
			return
		}
		generation = previous.Generation + 1
	}
	l.snapshot.Store(&CandidateSnapshot{
		Candidates: candidates,
		Generation: generation,
		Seed:       true,
	})
}

func (l *LoadBalance) healthyCandidates(settings *loadBalanceSettings, now time.Time, tags []string, outbounds map[string]adapter.Outbound, isPrimary bool, quiet bool) []Candidate {
	candidates := make([]Candidate, 0, len(tags))
	for _, tag := range tags {
		detour := outbounds[tag]
		if detour == nil || !settings.schedule.enabled(tag, now) {
			continue
		}
		delay, ok := l.liveMemberDelayWith(settings, tag, detour)
		if !ok || delay == 0 || (settings.timeout > 0 && time.Duration(delay)*time.Millisecond >= settings.timeout) {
			l.resetWindow(tag)
			continue
		}
		candidates = append(candidates, Candidate{
			Tag:       tag,
			Outbound:  detour,
			Latency:   delay,
			Offset:    settings.latencyOffset[tag],
			IsPrimary: isPrimary,
		})
	}
	l.scoreCandidates(settings, candidates, quiet)
	sortCandidatesByScore(candidates)
	return candidates
}

const defaultLoadBalanceTolerance uint16 = 10

// memberSorter returns the group's sorter, falling back to the latency only
// ranking so that a zero valued LoadBalance behaves like an unconfigured one.
func (l *LoadBalance) memberSorter() *sorter {
	return l.cfg().memberSorter()
}

func (s *loadBalanceSettings) memberSorter() *sorter {
	if s.sorter == nil {
		return latencyOnlySorter
	}
	return s.sorter
}

// scoreCandidates fills in Score on every candidate from the configured sorter.
func (l *LoadBalance) scoreCandidates(settings *loadBalanceSettings, candidates []Candidate, quiet bool) {
	breakdowns := settings.memberSorter().score(candidates, func(candidate Candidate) metricSource {
		source := metricSource{
			latency:       candidate.Latency,
			latencyWindow: l.latencyRecorderIfExists(candidate.Tag),
		}
		if l.statsEnabled.Load() {
			if member := l.resolveStatsMember(candidate.Outbound); member != nil {
				source.client = member.TransportStats(adapter.TransportStatsClient)
				source.server = member.TransportStats(adapter.TransportStatsServer)
			}
		}
		return source
	})
	applyLatencyOffsets(candidates, breakdowns)
	if !quiet {
		l.logScores(settings, breakdowns)
	}
}

// logScores explains each member's score, which is how a weight is tuned. The
// default sorter scores the raw delay, so it has nothing to explain unless a
// latency_offset shifts it.
func (l *LoadBalance) logScores(settings *loadBalanceSettings, breakdowns []breakdown) {
	if l.logger == nil || (settings.memberSorter().isDefault && len(settings.latencyOffset) == 0) || len(breakdowns) == 0 {
		return
	}
	for _, member := range breakdowns {
		fields := make([]log.Field, 0, len(member.Contributions)*2+2)
		fields = append(fields, log.String("tag", member.Tag), log.Float64("score", member.Score))
		for _, item := range member.Contributions {
			fields = append(fields, log.Float64(item.Key, item.Weighted))
			if !item.Measured {
				fields = append(fields, log.Bool(item.Key+".estimated", true))
			}
		}
		l.logger.DebugEvent("loadbalance.score", "loadbalance member score", fields...)
	}
}

// sortCandidatesByScore orders candidates for ranking: best score first, then
// lowest delay with its offset, then by tag so that the order is stable across rebuilds.
//
// The delay tie-break matters whenever a sorter cannot tell two members apart.
// A metric no member reports contributes the same pool average to every score,
// so a sorter built only from unreportable keys would otherwise leave the tag
// deciding the order and ignore latency entirely.
func sortCandidatesByScore(candidates []Candidate) {
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].Score != candidates[j].Score {
			return candidates[i].Score < candidates[j].Score
		}
		if candidates[i].rankLatency() != candidates[j].rankLatency() {
			return candidates[i].rankLatency() < candidates[j].rankLatency()
		}
		return candidates[i].Tag < candidates[j].Tag
	})
}

// sortCandidatesByLatency orders candidates by measured delay plus their
// latency_offset. Fail-over uses it rather than the sorter, so that a dial
// that is already failing falls back on the simplest signal available, while
// still honouring the configured preference between members.
func sortCandidatesByLatency(candidates []Candidate) {
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].rankLatency() != candidates[j].rankLatency() {
			return candidates[i].rankLatency() < candidates[j].rankLatency()
		}
		return candidates[i].Tag < candidates[j].Tag
	})
}

// worstCandidateIndex returns the candidate an incumbent set would give up
// first, using the same ordering as sortCandidatesByScore.
func worstCandidateIndex(candidates []Candidate) int {
	worst := 0
	for i := 1; i < len(candidates); i++ {
		if rankAfter(candidates[i], candidates[worst]) {
			worst = i
		}
	}
	return worst
}

// outranksBeyondTolerance reports whether next is better than incumbent by more
// than tolerance, which is what it takes to displace an incumbent.
//
// Scores are compared first. When they tie, which happens whenever the sorter
// cannot tell the two apart, the delay with its offset decides with the same
// tolerance, so that a slow incumbent cannot hold its place just because
// nothing the sorter reads distinguishes it. With the default sorter scores
// equal the delay plus its offset, so the second branch never changes the
// outcome there.
func outranksBeyondTolerance(next, incumbent Candidate, tolerance uint16) bool {
	if incumbent.Score != next.Score {
		return incumbent.Score > next.Score+float64(tolerance)
	}
	return incumbent.rankLatency() > next.rankLatency()+int64(tolerance)
}

// rankAfter reports whether candidate ranks worse than other.
func rankAfter(candidate, other Candidate) bool {
	if candidate.Score != other.Score {
		return candidate.Score > other.Score
	}
	if candidate.rankLatency() != other.rankLatency() {
		return candidate.rankLatency() > other.rankLatency()
	}
	return candidate.Tag > other.Tag
}

func selectTopNWithTolerance(healthy []Candidate, n int, tolerance uint16, previous []Candidate) []Candidate {
	if len(healthy) == 0 {
		return nil
	}
	if n <= 0 || n >= len(healthy) {
		return healthy
	}
	if len(previous) == 0 {
		return healthy[:n]
	}
	previousSet := make(map[string]struct{}, len(previous))
	for _, candidate := range previous {
		previousSet[candidate.Tag] = struct{}{}
	}
	selected := make([]Candidate, 0, n)
	selectedSet := make(map[string]struct{}, n)
	for _, candidate := range healthy {
		if _, ok := previousSet[candidate.Tag]; !ok {
			continue
		}
		selected = append(selected, candidate)
		selectedSet[candidate.Tag] = struct{}{}
		if len(selected) == n {
			break
		}
	}
	for _, next := range healthy {
		if _, ok := selectedSet[next.Tag]; ok {
			continue
		}
		if len(selected) < n {
			selected = append(selected, next)
			selectedSet[next.Tag] = struct{}{}
			continue
		}
		worst := worstCandidateIndex(selected)
		if outranksBeyondTolerance(next, selected[worst], tolerance) {
			delete(selectedSet, selected[worst].Tag)
			selected[worst] = next
			selectedSet[next.Tag] = struct{}{}
			continue
		}
		break
	}
	sortCandidatesByScore(selected)
	return selected
}

func (l *LoadBalance) emptyPoolError() error {
	return E.New("loadbalance: empty candidate pool")
}

func (l *LoadBalance) selectEmptyPoolFallback() (Candidate, error) {
	if l.cfg().emptyPoolAction == "random" {
		var candidates []Candidate
		for _, tag := range l.primaryTags {
			if !l.memberEnabled(tag) {
				continue
			}
			if detour, ok := l.primaryOutbounds[tag]; ok {
				candidates = append(candidates, Candidate{
					Tag:       tag,
					Outbound:  detour,
					IsPrimary: true,
				})
			}
		}
		for _, tag := range l.backupTags {
			if !l.memberEnabled(tag) {
				continue
			}
			if detour, ok := l.backupOutbounds[tag]; ok {
				candidates = append(candidates, Candidate{
					Tag:       tag,
					Outbound:  detour,
					IsPrimary: false,
				})
			}
		}
		if len(candidates) > 0 {
			return candidates[rand.Intn(len(candidates))], nil
		}
	}
	return Candidate{}, l.emptyPoolError()
}

func sameCandidateSet(previous []Candidate, next []Candidate) bool {
	if len(previous) != len(next) {
		return false
	}
	previousSet := make(map[string]bool, len(previous))
	for _, candidate := range previous {
		previousSet[candidate.Tag] = candidate.IsPrimary
	}
	for _, candidate := range next {
		isPrimary, exists := previousSet[candidate.Tag]
		if !exists || isPrimary != candidate.IsPrimary {
			return false
		}
	}
	return true
}

func loadBalanceMetadata(ctx context.Context) adapter.InboundContext {
	if metadata := adapter.ContextFrom(ctx); metadata != nil {
		return *metadata
	}
	return adapter.InboundContext{}
}

func (l *LoadBalance) probeInterval() time.Duration {
	if interval := l.cfg().interval; interval > 0 {
		return interval
	}
	return C.DefaultURLTestInterval
}

// memberProbe decides how a health check measures a member. A zero time
// with probeUseCache means the delay is derived now, from a nested group.
// bypassCache, set for a check requested through the Clash API, probes every
// plain member, even one measured recently.
//
// A periodic check skips a member outside its enable_time, so that probing it
// does not open connections it would then keep idle.
func (l *LoadBalance) memberProbe(detour adapter.Outbound, bypassCache bool) (uint16, time.Time, probeAction) {
	if !bypassCache && !l.memberEnabled(detour.Tag()) {
		return 0, time.Time{}, probeSkip
	}
	switch member := detour.(type) {
	case *LoadBalance:
		delay, ok := nestedMinDelay(member, l.history)
		if ok {
			return delay, time.Time{}, probeUseCache
		}
		return 0, time.Time{}, probeSkip
	case *URLTest:
		history := l.history.LoadURLTestHistory(l.realTag(member))
		if history != nil && history.Delay != 0 {
			return history.Delay, time.Time{}, probeUseCache
		}
		return 0, time.Time{}, probeSkip
	default:
		history := l.history.LoadURLTestHistory(l.realTag(detour))
		if !bypassCache && history != nil && history.Delay != 0 && urlTestHistoryFresh(history, l.probeInterval()) {
			return history.Delay, history.Time, probeUseCache
		}
		return 0, time.Time{}, probeHTTP
	}
}

// realTag resolves the outbound a member currently routes through. Without an
// outbound manager (as in unit tests) it falls back to the group's selection.
func (l *LoadBalance) realTag(detour adapter.Outbound) string {
	if l.outbound == nil {
		if group, isGroup := detour.(adapter.OutboundGroup); isGroup {
			if selected := group.Selected(N.NetworkTCP); selected != nil {
				return selected.Tag()
			}
			return ""
		}
		return detour.Tag()
	}
	return RealTag(detour, N.NetworkTCP)
}

func nestedMinDelay(nested *LoadBalance, history *urltest.HistoryStorage) (uint16, bool) {
	snap := nested.snapshot.Load()
	if snap != nil {
		var min uint16
		found := false
		for _, candidate := range snap.Candidates {
			if candidate.Latency == 0 || !nested.memberEnabled(candidate.Tag) {
				continue
			}
			if !found || candidate.Latency < min {
				min = candidate.Latency
				found = true
			}
		}
		if found {
			return min, true
		}
	}
	var min uint16
	found := false
	for _, tag := range nested.tags {
		detour := nested.primaryOutbounds[tag]
		if detour == nil {
			detour = nested.backupOutbounds[tag]
		}
		if detour == nil || !nested.memberEnabled(tag) {
			continue
		}
		stored := history.LoadURLTestHistory(nested.realTag(detour))
		if stored == nil || stored.Delay == 0 {
			continue
		}
		if !found || stored.Delay < min {
			min = stored.Delay
			found = true
		}
	}
	return min, found
}

func (l *LoadBalance) liveMemberDelay(tag string, detour adapter.Outbound) (uint16, bool) {
	return l.liveMemberDelayWith(l.cfg(), tag, detour)
}

// liveMemberDelayWith is liveMemberDelay under settings, so that a ranking
// reads one set of settings throughout.
func (l *LoadBalance) liveMemberDelayWith(settings *loadBalanceSettings, tag string, detour adapter.Outbound) (uint16, bool) {
	switch member := detour.(type) {
	case *LoadBalance:
		return nestedMinDelay(member, l.history)
	case *URLTest:
		history := l.history.LoadURLTestHistory(l.realTag(member))
		if history == nil || history.Delay == 0 {
			return 0, false
		}
		return history.Delay, true
	default:
		if settings.sessionLatency {
			if delay, ok := liveSessionDelay(realOutbound(l.outbound, detour)); ok {
				return delay, true
			}
		}
		history := l.history.LoadURLTestHistory(l.realTag(detour))
		if history == nil || history.Delay == 0 {
			return 0, false
		}
		return history.Delay, true
	}
}

// anyMemberMeasured reports whether any member, enabled now or not, has a
// health result.
func (l *LoadBalance) anyMemberMeasured() bool {
	for _, outbounds := range []map[string]adapter.Outbound{l.primaryOutbounds, l.backupOutbounds} {
		for tag, detour := range outbounds {
			if detour == nil {
				continue
			}
			if _, ok := l.liveMemberDelay(tag, detour); ok {
				return true
			}
		}
	}
	return false
}

func (l *LoadBalance) hasPendingSelfTestingMember(settings *loadBalanceSettings, now time.Time) bool {
	tags := l.primaryTags
	outbounds := l.primaryOutbounds
	hasPrimary := false
	memo := make(map[selectionKey]selection)
	for _, tag := range tags {
		if outbounds[tag] != nil && settings.schedule.enabled(tag, now) && !emptyNested(outbounds[tag], memo) {
			hasPrimary = true
			break
		}
	}
	if !hasPrimary {
		tags = l.backupTags
		outbounds = l.backupOutbounds
	}
	for _, tag := range tags {
		detour := outbounds[tag]
		if detour == nil || !settings.schedule.enabled(tag, now) || emptyNested(detour, memo) {
			// A nested loadbalance its windows emptied is not still
			// testing itself.
			continue
		}
		switch detour.(type) {
		case *LoadBalance, *URLTest:
			if _, ok := l.liveMemberDelay(tag, detour); !ok {
				return true
			}
		}
	}
	return false
}

func snapshotAllZeroLatency(snap *CandidateSnapshot) bool {
	if snap == nil || len(snap.Candidates) == 0 {
		return false
	}
	for _, candidate := range snap.Candidates {
		if candidate.Latency != 0 {
			return false
		}
	}
	return true
}
