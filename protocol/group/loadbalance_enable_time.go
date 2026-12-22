package group

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
)

// memberSchedule is a loadbalance's enable_time: the daily windows in which
// each listed member takes new connections. A nil schedule enables every
// member all day.
type memberSchedule struct {
	location *time.Location
	ranges   map[string][]option.EnableTimeRange
}

func newMemberSchedule(options option.LoadBalanceOutboundOptions) (*memberSchedule, error) {
	ranges, err := option.ParseEnableTime(options.EnableTime, slices.Concat(options.PrimaryOutbounds, options.BackupOutbounds))
	if err != nil || len(ranges) == 0 {
		return nil, err
	}
	location, err := option.LoadEnableTimeZone(options.EnableTimeZone)
	if err != nil {
		return nil, err
	}
	return &memberSchedule{location: location, ranges: ranges}, nil
}

// enabled reports whether tag takes new connections at now. A member without
// enable_time always does.
func (s *memberSchedule) enabled(tag string, now time.Time) bool {
	if s == nil {
		return true
	}
	ranges, scheduled := s.ranges[tag]
	if !scheduled {
		return true
	}
	local := now.In(s.location)
	minute := local.Hour()*60 + local.Minute()
	for _, r := range ranges {
		if r.Contains(minute) {
			return true
		}
	}
	return false
}

// nextChange returns the first window boundary after now, or the zero time
// without a schedule. A boundary may leave every member's state unchanged, as
// where two windows of a member meet.
// wallClock reads t's date and time of day as if in UTC, so that wall clock
// times compare without their offsets.
func wallClock(t time.Time) time.Time {
	year, month, day := t.Date()
	return time.Date(year, month, day, t.Hour(), t.Minute(), t.Second(), 0, time.UTC)
}

// boundaryInstants returns the instants at which the schedule's clock reads
// wall, a wall clock time given in UTC. A daylight saving change can repeat
// it, which gives two instants, or skip it, which gives the instant the clock
// jumps past it, when a member's state flips.
func (s *memberSchedule) boundaryInstants(wall time.Time) []time.Time {
	year, month, day := wall.Date()
	guess := time.Date(year, month, day, wall.Hour(), wall.Minute(), 0, 0, s.location)
	var instants []time.Time
	// Offsets change by multiples of half an hour.
	for step := -4; step <= 4; step++ {
		instant := guess.Add(time.Duration(step) * 30 * time.Minute)
		if wallClock(instant.In(s.location)).Equal(wall) {
			instants = append(instants, instant)
		}
	}
	if len(instants) > 0 {
		return instants
	}
	// Skipped: find the first second whose wall clock is past it.
	low, high := guess.Add(-3*time.Hour), guess.Add(3*time.Hour)
	for high.Sub(low) > time.Second {
		middle := low.Add(high.Sub(low) / 2)
		if wallClock(middle.In(s.location)).Before(wall) {
			low = middle
		} else {
			high = middle
		}
	}
	return []time.Time{high.Truncate(time.Second)}
}

func (s *memberSchedule) nextChange(now time.Time) time.Time {
	if s == nil {
		return time.Time{}
	}
	local := now.In(s.location)
	year, month, day := local.Date()
	var next time.Time
	// Boundaries are wall clock times, built per day so that a daylight
	// saving change moves them with the clock. Two days ahead covers a
	// boundary at 24:00 and a window that wraps past midnight.
	for offset := 0; offset <= 2; offset++ {
		for _, ranges := range s.ranges {
			for _, r := range ranges {
				for _, minute := range [2]int{r.Start, r.End} {
					for _, instant := range s.boundaryInstants(time.Date(year, month, day+offset, 0, minute, 0, 0, time.UTC)) {
						if instant.After(now) && (next.IsZero() || instant.Before(next)) {
							next = instant
						}
					}
				}
			}
		}
	}
	return next
}

// disabledKey names the members disabled at now, so that a rebuild can tell
// whether the schedule changed since the published pool was built.
func (s *memberSchedule) disabledKey(tags []string, now time.Time) string {
	if s == nil {
		return ""
	}
	var disabled []string
	for _, tag := range tags {
		if !s.enabled(tag, now) {
			disabled = append(disabled, tag)
		}
	}
	return strings.Join(disabled, "\x00")
}

// timeNow is the clock enable_time is read on, which tests replace.
func (l *LoadBalance) timeNow() time.Time {
	if l.clock != nil {
		return l.clock()
	}
	return time.Now()
}

// memberEnabled reports whether tag takes new connections now.
func (l *LoadBalance) memberEnabled(tag string) bool {
	return l.cfg().schedule.enabled(tag, l.timeNow())
}

// scheduleRecheckInterval bounds how long the schedule loop sleeps, so that a
// wall clock that jumps, as after a manual change or a suspended device, is
// caught up with within this long.
const scheduleRecheckInterval = time.Minute

// scheduleLoop applies enable_time at every window boundary until done
// closes. A runtime change of the options wakes it to wait for the new
// schedule's boundaries. Without enable_time it only waits for such a change.
func (l *LoadBalance) scheduleLoop(done <-chan struct{}) {
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	defer timer.Stop()
	for {
		// First of all, so that a boundary passed since start, before the
		// loop ran, is applied at once.
		applied := l.reconcileSchedule(false)
		var timerC <-chan time.Time
		if schedule := l.cfg().schedule; schedule != nil || l.hasNestedGroup() {
			// A nested group's schedule is followed at this interval.
			// The next boundary counts from the time reconcileSchedule
			// applied, so that one passed while it ran is not skipped.
			now := l.timeNow()
			wait := scheduleRecheckInterval
			if next := schedule.nextChange(applied); !next.IsZero() && next.Sub(now) < wait {
				wait = max(next.Sub(now), 0)
			}
			timer.Reset(wait)
			timerC = timer.C
		}
		select {
		case <-done:
			return
		case <-l.scheduleWake:
			// A tick left over from before the stop only adds a
			// reconcile, which changes nothing.
			timer.Stop()
		case <-timerC:
		}
	}
}

// hasNestedGroup reports whether a member is a group, whose nested
// loadbalance groups can change the pool by their own schedules.
func (l *LoadBalance) hasNestedGroup() bool {
	for _, outbounds := range []map[string]adapter.Outbound{l.primaryOutbounds, l.backupOutbounds} {
		for _, detour := range outbounds {
			if _, isGroup := detour.(adapter.OutboundGroup); isGroup {
				return true
			}
		}
	}
	return false
}

// wakeSchedule makes the schedule loop recompute its next boundary.
func (l *LoadBalance) wakeSchedule() {
	select {
	case l.scheduleWake <- struct{}{}:
	default:
	}
}

// References names the members a new connection may use: those enable_time
// enables now. The reference manager keeps the idle connections of
// referenced outbounds only, so a member outside its windows drops them
// unless something else, such as a route, a selector or another group, still
// references it.
//
// It reports the states reconcileSchedule last applied, so that the reference
// manager, which runs after that call, agrees with it even when the wall
// clock steps back in between.
func (l *LoadBalance) References() []string {
	settings := l.cfg()
	if settings.schedule == nil {
		return l.tags
	}
	now := l.timeNow()
	l.scheduleMu.Lock()
	defer l.scheduleMu.Unlock()
	references := make([]string, 0, len(l.tags))
	for _, tag := range l.tags {
		disabled, known := l.memberDisabled[tag]
		if !known {
			disabled = !settings.schedule.enabled(tag, now)
		}
		if !disabled {
			references = append(references, tag)
		}
	}
	return references
}

// reconcileSchedule brings the group in line with enable_time at the current
// time. When a member's state changed since the last call it:
//
//   - holds off interrupts until the health check below has finished, so
//     that neither the pool change at the boundary nor the first results
//     that follow it interrupt connections;
//   - republishes the pool;
//   - tells the reference manager, which drops or keeps the idle connections
//     of the members accordingly; see References;
//   - health checks the members it enabled, whose stored delay may be old,
//     and the enabled members missing from the pool, such as backups taking
//     over, unless periodic probes are off.
//
// force republishes the pool even when no member changed, as after a runtime
// change of the options. The first call, at start, only records the members'
// states: the startup health check measures them. It returns the time it
// applied.
func (l *LoadBalance) reconcileSchedule(force bool) (now time.Time) {
	l.scheduleMu.Lock()
	defer l.scheduleMu.Unlock()
	now = l.timeNow()
	if l.scheduleClosed {
		return
	}
	settings := l.cfg()
	if l.memberDisabled == nil {
		l.memberDisabled = make(map[string]bool)
	}
	var (
		changed      bool
		newlyEnabled = make(map[string]bool)
	)
	for _, tag := range l.tags {
		disabled := !settings.schedule.enabled(tag, now)
		previous, known := l.memberDisabled[tag]
		if known && previous == disabled {
			continue
		}
		l.memberDisabled[tag] = disabled
		if known {
			changed = true
			if !disabled {
				newlyEnabled[tag] = true
			}
		} else if !disabled {
			continue
		}
		event, message := "loadbalance.enable_time.disabled", "member disabled outside its enable_time"
		if !disabled {
			event, message = "loadbalance.enable_time.enabled", "member enabled by its enable_time"
		}
		l.logger.InfoEvent(event, message, log.String("tag", l.Tag()), log.String("member", tag))
	}
	applied := settings.schedule.disabledKey(l.tags, now)
	l.appliedKey.Store(&applied)
	if changed {
		l.settling.Add(1)
	}
	// The pool when the last reconcile ran and now: a member missing from
	// it that the refresh puts in the pool, such as a backup taking over on
	// an old delay, is checked too, also when a health check's rebuild
	// racing this call added it.
	// A member is taken as pooled only when it was in the pool both then
	// and now, so that one a racing rebuild added and one that left the
	// pool since are both checked.
	pooled := l.pooledTags()
	if l.reconciledPool != nil {
		for tag := range pooled {
			if !l.reconciledPool[tag] {
				delete(pooled, tag)
			}
		}
	}
	defer func() {
		l.reconciledPool = l.pooledTags()
	}()
	if changed || force {
		l.refreshPool(settings, now)
	} else {
		l.refreshIfNestedChanged(settings, now)
	}
	if !changed {
		return
	}
	if l.history != nil {
		l.history.NotifyUpdated()
	}
	targets := l.checkTargets(settings, now, pooled, newlyEnabled)
	check := l.checkMembers
	if check == nil && l.group != nil {
		check = l.group.CheckMembers
	}
	if check == nil || len(targets) == 0 || settings.periodicProbe == option.PeriodicProbeOff {
		l.settling.Add(-1)
		return
	}
	l.queueCheck(check, targets)
	return
}

// pooledTags returns the members in the published pool.
func (l *LoadBalance) pooledTags() map[string]bool {
	pooled := make(map[string]bool)
	if snapshot := l.snapshot.Load(); snapshot != nil {
		for _, candidate := range snapshot.Candidates {
			pooled[candidate.Tag] = true
		}
	}
	return pooled
}

// queueCheck adds targets to the members a single worker checks, starting it
// when none runs, so that checks of overlapping changes merge instead of
// piling up. The worker releases the settling hold of every change it took,
// once nothing is left to check.
func (l *LoadBalance) queueCheck(check func(context.Context, []adapter.Outbound), targets []adapter.Outbound) {
	l.checkAccess.Lock()
	defer l.checkAccess.Unlock()
	if l.checkQueue == nil {
		l.checkQueue = make(map[string]adapter.Outbound)
	}
	for _, target := range targets {
		l.checkQueue[target.Tag()] = target
	}
	l.checkHolds++
	if l.checkRunning {
		return
	}
	l.checkRunning = true
	if l.checkCtx == nil {
		base := l.ctx
		if base == nil {
			base = context.Background()
		}
		// Cancelled by closeSchedule, so that checks queued before the
		// group closed do not dial its members afterwards.
		l.checkCtx, l.checkCancel = context.WithCancel(base)
	}
	ctx := l.checkCtx
	go func() {
		for {
			l.checkAccess.Lock()
			if len(l.checkQueue) == 0 {
				l.settling.Add(-l.checkHolds)
				l.checkHolds = 0
				l.checkRunning = false
				l.checkAccess.Unlock()
				return
			}
			batch := make([]adapter.Outbound, 0, len(l.checkQueue))
			for _, tag := range l.tags {
				if target, queued := l.checkQueue[tag]; queued {
					batch = append(batch, target)
				}
			}
			clear(l.checkQueue)
			l.checkAccess.Unlock()
			// Not after the group closed, nor once periodic probes were
			// turned off at runtime.
			if ctx.Err() == nil && l.cfg().periodicProbe != option.PeriodicProbeOff {
				check(ctx, batch)
			}
		}
	}()
}

// checkTargets returns the members enabled at now that pooled, the pool
// before the change, did not hold, and those in newlyEnabled.
func (l *LoadBalance) checkTargets(settings *loadBalanceSettings, now time.Time, pooled map[string]bool, newlyEnabled map[string]bool) []adapter.Outbound {
	var targets []adapter.Outbound
	for _, tag := range l.tags {
		if (pooled[tag] && !newlyEnabled[tag]) || !settings.schedule.enabled(tag, now) {
			continue
		}
		detour := l.primaryOutbounds[tag]
		if detour == nil {
			detour = l.backupOutbounds[tag]
		}
		if detour != nil {
			targets = append(targets, detour)
		}
	}
	return targets
}

// refreshIfNestedChanged rebuilds the pool when a nested group's schedule
// changed since it was built, as a nested loadbalance whose last member left
// its window, so that the parent stops picking it before its next health
// check.
func (l *LoadBalance) refreshIfNestedChanged(settings *loadBalanceSettings, now time.Time) {
	l.rebuildMu.Lock()
	defer l.rebuildMu.Unlock()
	snap := l.snapshot.Load()
	if snap == nil {
		return
	}
	if key, _ := l.scheduleState(settings, now); key == l.scheduleKey && !l.changePending.Load() {
		return
	}
	if snap.Seed {
		// Seeded again, without a nested group that selects nothing.
		l.seedLocked(settings, now)
		return
	}
	l.rebuildLocked(settings, now)
}

// scheduleState names the members disabled at now, and for each nested
// loadbalance member, however deep and through whatever groups, the schedule
// its published pool was built under, so that a rebuild can tell whether a
// schedule, its own or a nested group's, changed since the published pool
// was built. settling reports whether this group or a nested one is still
// settling after such a change. Each nested group is visited once, however
// many paths lead to it.
func (l *LoadBalance) scheduleState(settings *loadBalanceSettings, now time.Time) (key string, settling bool) {
	key, settling, _ = l.scheduleStateDetail(settings, now)
	return
}

// scheduleStateDetail is scheduleState that also reports whether a change is
// pending that a pool built now does not account for: a boundary this group's
// clock passed that reconcileSchedule has not applied yet, or a nested group
// settling or not rebuilt yet for a change below it.
func (l *LoadBalance) scheduleStateDetail(settings *loadBalanceSettings, now time.Time) (key string, settling bool, pending bool) {
	return l.scheduleStateMemo(settings, now, make(map[*LoadBalance]*nestedPoolState))
}

// nestedPoolState is what a nested loadbalance tells the groups above it: the
// schedule key of its published pool, and whether that pool is settling or
// stale, built before a schedule change below or within it.
type nestedPoolState struct {
	key     string
	pending bool
}

func (l *LoadBalance) scheduleStateMemo(settings *loadBalanceSettings, now time.Time, memo map[*LoadBalance]*nestedPoolState) (key string, settling bool, pending bool) {
	var builder strings.Builder
	own := settings.schedule.disabledKey(l.tags, now)
	builder.WriteString(own)
	if l.settling.Load() != 0 {
		settling = true
	}
	if applied := l.appliedKey.Load(); applied != nil && *applied != own {
		// The clock passed a boundary, or the options changed, before
		// reconcileSchedule applied it.
		settling, pending = true, true
	}
	visited := make(map[adapter.Outbound]bool)
	var visit func(tag string, detour adapter.Outbound, depth int)
	visit = func(tag string, detour adapter.Outbound, depth int) {
		if detour == nil || detour == adapter.Outbound(l) || visited[detour] || depth > maxGroupDepth {
			return
		}
		visited[detour] = true
		switch nested := detour.(type) {
		case *LoadBalance:
			state := nested.poolState(now, memo)
			builder.WriteString("\x01")
			builder.WriteString(tag)
			builder.WriteString("{")
			builder.WriteString(state.key)
			builder.WriteString("}")
			if state.pending {
				settling, pending = true, true
			}
		case adapter.OutboundGroup:
			// A selector or urltest is walked through to the loadbalance
			// groups below it.
			if l.outbound == nil {
				return
			}
			for _, member := range nested.All() {
				if outbound, loaded := l.outbound.Outbound(member); loaded {
					visit(member, outbound, depth+1)
				}
			}
		}
	}
	for _, tag := range l.tags {
		detour := l.primaryOutbounds[tag]
		if detour == nil {
			detour = l.backupOutbounds[tag]
		}
		visit(tag, detour, 1)
	}
	// Digested, so that a key stays small however many nested keys it
	// takes in.
	digest := sha256.Sum256([]byte(builder.String()))
	return hex.EncodeToString(digest[:16]), settling, pending
}

// poolState reports this group's nestedPoolState to a group above it. The
// pool is pending while it settles, and while the schedule it would be built
// under now differs from the one it was built under: a boundary passed that
// its loop has not applied yet, or a nested group's pool that changed since.
func (l *LoadBalance) poolState(now time.Time, memo map[*LoadBalance]*nestedPoolState) nestedPoolState {
	if state, done := memo[l]; done {
		if state == nil {
			// Reached again through a cycle; outbound cycles are
			// rejected at startup.
			return nestedPoolState{}
		}
		return *state
	}
	memo[l] = nil
	current, settling, _ := l.scheduleStateMemo(l.cfg(), now, memo)
	state := nestedPoolState{key: current, pending: settling || l.changePending.Load()}
	if published := l.publishedKey.Load(); published != nil {
		state.key = *published
		if *published != current {
			state.pending = true
		}
	}
	memo[l] = &state
	return state
}

// setScheduleKey records the schedule key of the published pool, with
// rebuildMu held.
func (l *LoadBalance) setScheduleKey(key string) {
	l.scheduleKey = key
	l.publishedKey.Store(&key)
}

// closeSchedule stops reconciling, as the group closes.
func (l *LoadBalance) closeSchedule() {
	l.scheduleMu.Lock()
	l.scheduleClosed = true
	l.scheduleMu.Unlock()
	// No check is queued once scheduleClosed is set, see reconcileSchedule.
	l.checkAccess.Lock()
	if l.checkCancel != nil {
		l.checkCancel()
	}
	l.checkAccess.Unlock()
}
