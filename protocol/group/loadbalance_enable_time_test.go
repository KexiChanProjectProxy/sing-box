package group

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/common/urltest"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common/json/badoption"
	M "github.com/sagernet/sing/common/metadata"
	"github.com/sagernet/sing/common/observable"
	"github.com/sagernet/sing/service"
	"github.com/sagernet/sing/service/pause"

	"github.com/stretchr/testify/require"
)

var scheduleZone = time.FixedZone("test", 8*3600)

func at(hour, minute int) time.Time {
	return time.Date(2026, 12, 22, hour, minute, 0, 0, scheduleZone)
}

func testSchedule(t *testing.T, enableTime map[string][]string) *memberSchedule {
	t.Helper()
	members := make([]string, 0, len(enableTime))
	for tag := range enableTime {
		members = append(members, tag)
	}
	schedule, err := newMemberSchedule(option.LoadBalanceOutboundOptions{
		PrimaryOutbounds: members,
		EnableTime:       enableTime,
		EnableTimeZone:   "+08:00",
	})
	require.NoError(t, err)
	return schedule
}

func TestMemberScheduleEnabled(t *testing.T) {
	t.Parallel()
	schedule := testSchedule(t, map[string][]string{
		"day":   {"08:00-12:00", "14:00-18:00"},
		"night": {"22:00-02:00"},
	})
	require.True(t, schedule.enabled("unlisted", at(3, 0)))
	require.True(t, schedule.enabled("day", at(8, 0)))
	require.False(t, schedule.enabled("day", at(12, 0)))
	require.True(t, schedule.enabled("day", at(17, 59)))
	require.False(t, schedule.enabled("day", at(20, 0)))
	require.True(t, schedule.enabled("night", at(23, 30)))
	require.True(t, schedule.enabled("night", at(1, 59)))
	require.False(t, schedule.enabled("night", at(2, 0)))
	// The zone is the schedule's, not the time's.
	require.True(t, schedule.enabled("day", at(9, 0).UTC()))
	var none *memberSchedule
	require.True(t, none.enabled("day", at(3, 0)))
	require.True(t, none.nextChange(at(3, 0)).IsZero())
}

func TestMemberScheduleNextChange(t *testing.T) {
	t.Parallel()
	schedule := testSchedule(t, map[string][]string{
		"day":   {"08:00-12:00"},
		"night": {"22:00-24:00"},
	})
	require.True(t, at(8, 0).Equal(schedule.nextChange(at(3, 0))))
	require.True(t, at(12, 0).Equal(schedule.nextChange(at(8, 0))), "a boundary at now is not next")
	require.True(t, at(22, 0).Equal(schedule.nextChange(at(12, 0))))
	require.True(t, at(24, 0).Equal(schedule.nextChange(at(23, 0))))
	require.True(t, at(24+8, 0).Equal(schedule.nextChange(at(24, 0))))
}

func TestMemberScheduleFollowsDaylightSaving(t *testing.T) {
	t.Parallel()
	location, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skip("no time zone database:", err)
	}
	schedule := &memberSchedule{location: location, ranges: map[string][]option.EnableTimeRange{"a": {{Start: 9 * 60, End: 17 * 60}}}}
	// Clocks went forward at 2026-03-08 02:00 there.
	before := time.Date(2026, 3, 7, 18, 0, 0, 0, location)
	next := schedule.nextChange(before)
	require.True(t, time.Date(2026, 3, 8, 9, 0, 0, 0, location).Equal(next), next)
	require.Equal(t, 9, next.In(location).Hour())
	require.True(t, schedule.enabled("a", next))
}

// scheduleFixture is a failover fixture whose members have enable_time and
// whose clock the test sets.
func scheduleFixture(t *testing.T, enableTime map[string][]string, primary, backup []memberSpec) (*failoverFixture, *testClock) {
	t.Helper()
	f := newFailoverFixture(primary, backup)
	clock := &testClock{now: at(10, 0)}
	f.lb.clock = clock.Now
	settings := f.lb.testSettings()
	settings.schedule = testSchedule(t, enableTime)
	settings.interruptExternalConnections = true
	return f, clock
}

func (c *testClock) set(now time.Time) {
	c.access.Lock()
	defer c.access.Unlock()
	c.now = now
}

func TestEnableTimeLimitsThePool(t *testing.T) {
	t.Parallel()
	f, clock := scheduleFixture(t, map[string][]string{"a": {"08:00-12:00"}},
		[]memberSpec{{tag: "a", delay: 10}, {tag: "b", delay: 20}}, []memberSpec{{tag: "c", delay: 5}})
	f.lb.rebuildSnapshot()
	require.Equal(t, "a,b", attemptTags(f.lb.snapshot.Load().Candidates))

	clock.set(at(13, 0))
	f.lb.rebuildSnapshot()
	require.Equal(t, "b", attemptTags(f.lb.snapshot.Load().Candidates))
	require.Equal(t, "b", f.lb.now())
}

func TestEnableTimeFallsBackToBackups(t *testing.T) {
	t.Parallel()
	f, clock := scheduleFixture(t, map[string][]string{"a": {"08:00-12:00"}},
		[]memberSpec{{tag: "a", delay: 10}}, []memberSpec{{tag: "c", delay: 5}})
	clock.set(at(13, 0))
	f.lb.rebuildSnapshot()
	require.Equal(t, "c", attemptTags(f.lb.snapshot.Load().Candidates))
}

func TestEnableTimeLimitsFailover(t *testing.T) {
	t.Parallel()
	f, clock := scheduleFixture(t, map[string][]string{"a": {"08:00-12:00"}, "c": {"08:00-12:00"}},
		[]memberSpec{{tag: "a", delay: 10}, {tag: "b", delay: 20}}, []memberSpec{{tag: "c", delay: 5}})
	clock.set(at(13, 0))
	// A selection made from a pool published before the window closed is
	// not dialed.
	selected := f.candidate("a")
	require.Equal(t, "b", attemptTags(f.lb.failoverAttempts(&selected, "tcp")))
	used, err := f.dial(context.Background(), &selected)
	require.NoError(t, err)
	require.Equal(t, "b", used.Tag)
}

func TestEnableTimeEmptyPoolRandom(t *testing.T) {
	t.Parallel()
	f, clock := scheduleFixture(t, map[string][]string{"a": {"08:00-12:00"}},
		[]memberSpec{{tag: "a"}, {tag: "b"}}, nil)
	f.lb.testSettings().emptyPoolAction = "random"
	clock.set(at(13, 0))
	for range 20 {
		candidate, err := f.lb.selectEmptyPoolFallback()
		require.NoError(t, err)
		require.Equal(t, "b", candidate.Tag)
	}
}

func TestEnableTimeSeedSkipsDisabled(t *testing.T) {
	t.Parallel()
	f, clock := scheduleFixture(t, map[string][]string{"a": {"08:00-12:00"}},
		[]memberSpec{{tag: "a"}, {tag: "b"}}, nil)
	f.lb.seedInitialSnapshot()
	require.Equal(t, "a,b", attemptTags(f.lb.snapshot.Load().Candidates))
	clock.set(at(13, 0))
	f.lb.seedInitialSnapshot()
	require.Equal(t, "b", attemptTags(f.lb.snapshot.Load().Candidates))
	require.Equal(t, uint64(2), f.lb.snapshot.Load().Generation)
}

func TestEnableTimeSkipsPeriodicProbe(t *testing.T) {
	t.Parallel()
	f, clock := scheduleFixture(t, map[string][]string{"a": {"08:00-12:00"}},
		[]memberSpec{{tag: "a"}, {tag: "b"}}, nil)
	clock.set(at(13, 0))
	_, _, action := f.lb.memberProbe(f.stubs["a"], false)
	require.Equal(t, probeSkip, action)
	_, _, action = f.lb.memberProbe(f.stubs["b"], false)
	require.Equal(t, probeHTTP, action)
	// A check requested through the Clash API still probes it.
	_, _, action = f.lb.memberProbe(f.stubs["a"], true)
	require.Equal(t, probeHTTP, action)
}

type closeRecorder struct {
	access sync.Mutex
	closed bool
}

func (c *closeRecorder) Close() error {
	c.access.Lock()
	defer c.access.Unlock()
	c.closed = true
	return nil
}

func (c *closeRecorder) isClosed() bool {
	c.access.Lock()
	defer c.access.Unlock()
	return c.closed
}

// A pool change made by enable_time interrupts no connection, while one made
// by a health result still does.
func TestEnableTimeDoesNotInterrupt(t *testing.T) {
	t.Parallel()
	f, clock := scheduleFixture(t, map[string][]string{"a": {"08:00-12:00"}},
		[]memberSpec{{tag: "a", delay: 10}, {tag: "b", delay: 20}}, nil)
	f.lb.rebuildSnapshot()
	conn := &closeRecorder{}
	f.lb.interruptGroup.Add(conn, false)

	clock.set(at(13, 0))
	f.lb.rebuildSnapshot()
	require.Equal(t, "b", attemptTags(f.lb.snapshot.Load().Candidates))
	require.False(t, conn.isClosed(), "leaving the window interrupted a connection")

	clock.set(at(8, 30))
	f.lb.rebuildSnapshot()
	require.Equal(t, "a,b", attemptTags(f.lb.snapshot.Load().Candidates))
	require.False(t, conn.isClosed(), "entering the window interrupted a connection")

	f.lb.history.DeleteURLTestHistory("b")
	f.lb.rebuildSnapshot()
	require.Equal(t, "a", attemptTags(f.lb.snapshot.Load().Candidates))
	require.True(t, conn.isClosed(), "a health change must still interrupt")
}

// enable_time decides what the group references, which is what keeps or
// drops a member's idle connections, and a change notifies the reference
// manager through the URL test history.
func TestEnableTimeReferences(t *testing.T) {
	t.Parallel()
	f, clock := scheduleFixture(t, map[string][]string{"a": {"08:00-12:00"}},
		[]memberSpec{{tag: "a", delay: 10}, {tag: "b", delay: 20}}, nil)
	updates := observable.NewSubscriber[struct{}](8)
	f.lb.history.AddUpdateHook(updates)
	subscription, _ := updates.Subscription()
	notified := func() bool {
		select {
		case <-subscription:
			return true
		default:
			return false
		}
	}
	f.lb.reconcileSchedule(true)
	require.Equal(t, []string{"a", "b"}, f.lb.References())
	require.False(t, notified(), "registering enabled members is no change")

	clock.set(at(13, 0))
	f.lb.reconcileSchedule(false)
	require.Equal(t, []string{"b"}, f.lb.References())
	require.Eventually(t, notified, time.Second, 5*time.Millisecond)
	require.Equal(t, "b", attemptTags(f.lb.snapshot.Load().Candidates))
	f.lb.reconcileSchedule(false)
	require.False(t, notified(), "no change, no notification")

	clock.set(at(8, 0))
	f.lb.reconcileSchedule(false)
	require.Equal(t, []string{"a", "b"}, f.lb.References())
	require.Eventually(t, notified, time.Second, 5*time.Millisecond)

	f.lb.closeSchedule()
	clock.set(at(13, 0))
	f.lb.reconcileSchedule(false)
	require.Equal(t, "a,b", attemptTags(f.lb.snapshot.Load().Candidates), "a closed group does not reconcile")
}

func TestReferencesWithoutSchedule(t *testing.T) {
	t.Parallel()
	f := newFailoverFixture([]memberSpec{{tag: "a"}}, []memberSpec{{tag: "b"}})
	require.Equal(t, []string{"a", "b"}, f.lb.References())
}

// A runtime change of enable_time applies at once.
func TestEnableTimeRuntimeChange(t *testing.T) {
	t.Parallel()
	history := urltest.NewHistoryStorage()
	ctx := service.ContextWithPtr(pause.WithDefaultManager(context.Background()), history)
	lb := newRuntimeTestGroup(t, option.LoadBalanceOutboundOptions{PrimaryOutbounds: []string{"a", "b"}})
	clock := &testClock{now: at(13, 0)}
	lb.clock = clock.Now
	a := &failStub{tag: "a"}
	b := &failStub{tag: "b"}
	lb.primaryOutbounds = map[string]adapter.Outbound{"a": a, "b": b}
	lb.history = history
	group, err := NewURLTestGroup(ctx, nil, lb.logger, []adapter.Outbound{a, b}, "", 0, 0, 0, false)
	require.NoError(t, err)
	lb.group = group
	lb.reconcileSchedule(true)
	require.Equal(t, "a,b", attemptTags(lb.snapshot.Load().Candidates))

	apply, err := lb.PrepareRuntimeOptions(patchOf(t, `{"enable_time": {"a": ["08:00-12:00"]}, "enable_time_zone": "+08:00"}`))
	require.NoError(t, err)
	require.NoError(t, apply())
	require.Equal(t, "b", attemptTags(lb.snapshot.Load().Candidates))
	require.True(t, lb.snapshot.Load().Seed, "before a health result the pool stays a seed")
	require.Equal(t, []string{"b"}, lb.References())
	options := lb.RuntimeOptions().(option.LoadBalanceRuntimeOptions)
	require.Equal(t, map[string][]string{"a": {"08:00-12:00"}}, options.EnableTime)
	require.Equal(t, "+08:00", options.EnableTimeZone)

	_, err = lb.PrepareRuntimeOptions(patchOf(t, `{"enable_time": {"z": ["08:00-12:00"]}}`))
	require.ErrorContains(t, err, "z is not a member")
	_, err = lb.PrepareRuntimeOptions(patchOf(t, `{"enable_time": {"a": ["08:00"]}}`))
	require.Error(t, err)
}

// Results that arrive while the pool settles after a schedule change do not
// interrupt: a member enabled with no stored delay joins the pool once its
// first probe lands.
func TestEnableTimeSettlingDoesNotInterrupt(t *testing.T) {
	t.Parallel()
	f, clock := scheduleFixture(t, map[string][]string{"a": {"08:00-12:00"}},
		[]memberSpec{{tag: "a"}, {tag: "b", delay: 20}}, nil)
	checked := make(chan []string, 1)
	release := make(chan struct{})
	f.lb.checkMembers = func(_ context.Context, outbounds []adapter.Outbound) {
		tags := make([]string, len(outbounds))
		for i, outbound := range outbounds {
			tags[i] = outbound.Tag()
		}
		checked <- tags
		<-release
	}
	clock.set(at(7, 0))
	f.lb.reconcileSchedule(true)
	f.lb.rebuildSnapshot()
	require.Equal(t, "b", attemptTags(f.lb.snapshot.Load().Candidates))
	conn := &closeRecorder{}
	f.lb.interruptGroup.Add(conn, true)

	clock.set(at(8, 0))
	f.lb.reconcileSchedule(false)
	require.NotZero(t, f.lb.settling.Load(), "settling until the first check")
	f.lb.history.StoreURLTestHistory("a", &adapter.URLTestHistory{Time: time.Now(), Delay: 10})
	f.lb.rebuildSnapshot()
	require.Equal(t, "a,b", attemptTags(f.lb.snapshot.Load().Candidates))
	require.False(t, conn.isClosed(), "the first result after a window opened interrupted a connection")
	require.Equal(t, []string{"a"}, <-checked, "the member brought back is checked")
	close(release)
	require.Eventually(t, func() bool { return f.lb.settling.Load() == 0 }, time.Second, 5*time.Millisecond)
	f.lb.history.DeleteURLTestHistory("b")
	f.lb.rebuildSnapshot()
	require.True(t, conn.isClosed(), "after settling a health change interrupts again")
}

// With every member outside its window there is nothing to select or dial.
func TestEnableTimeAllDisabled(t *testing.T) {
	t.Parallel()
	f, clock := scheduleFixture(t, map[string][]string{"a": {"08:00-12:00"}, "b": {"08:00-12:00"}},
		[]memberSpec{{tag: "a", delay: 10}, {tag: "b", delay: 20}}, nil)
	f.lb.rebuildSnapshot()
	clock.set(at(13, 0))
	require.Nil(t, f.lb.Selected("tcp"), "a stale pool must not hand out a disabled member")
	require.Equal(t, "", f.lb.now())
	selected := f.candidate("a")
	_, err := f.dial(context.Background(), &selected)
	require.Error(t, err)
	require.Empty(t, f.recorder.got())
	require.Empty(t, f.lb.References())
}

// A member whose window closes while an earlier attempt dials is not tried.
func TestEnableTimeRecheckedPerAttempt(t *testing.T) {
	t.Parallel()
	f, clock := scheduleFixture(t, map[string][]string{"b": {"08:00-12:00"}},
		[]memberSpec{{tag: "a", delay: 10, fail: true}, {tag: "b", delay: 20}}, nil)
	attempts := f.lb.failoverAttempts(nil, "tcp")
	require.Equal(t, "a,b", attemptTags(attempts))
	clock.set(at(13, 0))
	_, tried, err := f.lb.dialAttempts(context.Background(), attempts, func(ctx context.Context, detour adapter.Outbound) error {
		_, dialErr := detour.DialContext(ctx, "tcp", M.Socksaddr{})
		return dialErr
	})
	require.Error(t, err)
	require.Equal(t, []string{"a"}, tried)
}

// A seed emptied by enable_time is seeded again when a window opens, also
// with periodic probes off, so the pool does not stay empty.
func TestEnableTimeReseedsEmptySeed(t *testing.T) {
	t.Parallel()
	f, clock := scheduleFixture(t, map[string][]string{"a": {"08:00-12:00"}},
		[]memberSpec{{tag: "a"}}, nil)
	f.lb.testSettings().periodicProbe = option.PeriodicProbeOff
	f.lb.reconcileSchedule(true)
	require.Equal(t, "a", attemptTags(f.lb.snapshot.Load().Candidates))
	clock.set(at(13, 0))
	f.lb.reconcileSchedule(false)
	require.Empty(t, f.lb.snapshot.Load().Candidates)
	require.True(t, f.lb.snapshot.Load().Seed)
	clock.set(at(24+8, 0))
	f.lb.reconcileSchedule(false)
	require.Equal(t, "a", attemptTags(f.lb.snapshot.Load().Candidates))
	require.Zero(t, f.lb.settling.Load())
}

// A nested group with every member disabled reports no delay to its parent.
func TestEnableTimeNestedMinDelay(t *testing.T) {
	t.Parallel()
	f, clock := scheduleFixture(t, map[string][]string{"a": {"08:00-12:00"}},
		[]memberSpec{{tag: "a", delay: 10}}, nil)
	f.lb.rebuildSnapshot()
	_, ok := nestedMinDelay(f.lb, f.lb.history)
	require.True(t, ok)
	clock.set(at(13, 0))
	f.lb.rebuildSnapshot()
	_, ok = nestedMinDelay(f.lb, f.lb.history)
	require.False(t, ok)
}

func TestEnableTimeZoneReportedAsLocal(t *testing.T) {
	t.Parallel()
	lb := newRuntimeTestGroup(t, option.LoadBalanceOutboundOptions{PrimaryOutbounds: []string{"a"}, Interval: badoption.Duration(time.Minute)})
	options := lb.RuntimeOptions().(option.LoadBalanceRuntimeOptions)
	require.Equal(t, "Local", options.EnableTimeZone)
	require.Equal(t, map[string][]string{}, options.EnableTime)
}

// The schedule loop applies a boundary when it is reached.
func TestEnableTimeLoopFiresAtBoundary(t *testing.T) {
	t.Parallel()
	f, _ := scheduleFixture(t, map[string][]string{"a": {"08:00-12:00"}},
		[]memberSpec{{tag: "a", delay: 10}, {tag: "b", delay: 20}}, nil)
	base := at(11, 59).Add(59*time.Second + 800*time.Millisecond)
	start := time.Now()
	f.lb.clock = func() time.Time { return base.Add(time.Since(start)) }
	f.lb.scheduleWake = make(chan struct{}, 1)
	f.lb.reconcileSchedule(true)
	require.Equal(t, "a,b", attemptTags(f.lb.snapshot.Load().Candidates))
	done := make(chan struct{})
	defer close(done)
	go f.lb.scheduleLoop(done)
	require.Eventually(t, func() bool {
		return attemptTags(f.lb.snapshot.Load().Candidates) == "b"
	}, 5*time.Second, 10*time.Millisecond)
}

// The first call only records the members' states: a member disabled at
// start is no schedule change, and starts no check.
func TestEnableTimeStartIsNoChange(t *testing.T) {
	t.Parallel()
	f, clock := scheduleFixture(t, map[string][]string{"a": {"08:00-12:00"}},
		[]memberSpec{{tag: "a"}, {tag: "b"}}, []memberSpec{{tag: "c"}})
	var checks atomic.Int32
	f.lb.checkMembers = func(context.Context, []adapter.Outbound) { checks.Add(1) }
	clock.set(at(13, 0))
	f.lb.reconcileSchedule(true)
	require.Equal(t, "b", attemptTags(f.lb.snapshot.Load().Candidates))
	require.Zero(t, f.lb.settling.Load())
	time.Sleep(20 * time.Millisecond)
	require.Zero(t, checks.Load())
}

// Overlapping changes keep interrupts held off until every check finished.
func TestEnableTimeOverlappingSettles(t *testing.T) {
	t.Parallel()
	f, clock := scheduleFixture(t, map[string][]string{"a": {"08:00-12:00"}, "b": {"09:00-12:00"}},
		[]memberSpec{{tag: "a", delay: 10}, {tag: "b", delay: 20}, {tag: "c", delay: 30}}, nil)
	f.lb.testSettings().topNPrimary = 1
	release := make(chan struct{})
	f.lb.checkMembers = func(context.Context, []adapter.Outbound) { <-release }
	clock.set(at(7, 0))
	f.lb.reconcileSchedule(true)
	f.lb.rebuildSnapshot()
	clock.set(at(8, 0))
	f.lb.reconcileSchedule(false)
	clock.set(at(9, 0))
	f.lb.reconcileSchedule(false)
	require.Equal(t, int64(2), f.lb.settling.Load())
	conn := &closeRecorder{}
	f.lb.interruptGroup.Add(conn, true)
	f.lb.history.DeleteURLTestHistory("a")
	f.lb.rebuildSnapshot()
	require.False(t, conn.isClosed())
	close(release)
	require.Eventually(t, func() bool { return f.lb.settling.Load() == 0 }, time.Second, 5*time.Millisecond)
}

// A member enabled again is checked even when its old delay put it straight
// back into the pool.
func TestEnableTimeChecksReenabledMember(t *testing.T) {
	t.Parallel()
	f, clock := scheduleFixture(t, map[string][]string{"a": {"08:00-12:00"}},
		[]memberSpec{{tag: "a", delay: 10}, {tag: "b", delay: 20}}, nil)
	checked := make(chan []string, 1)
	f.lb.checkMembers = func(_ context.Context, outbounds []adapter.Outbound) {
		tags := make([]string, len(outbounds))
		for i, outbound := range outbounds {
			tags[i] = outbound.Tag()
		}
		checked <- tags
	}
	clock.set(at(13, 0))
	f.lb.reconcileSchedule(true)
	f.lb.rebuildSnapshot()
	clock.set(at(24+8, 0))
	f.lb.reconcileSchedule(false)
	require.Equal(t, "a,b", attemptTags(f.lb.snapshot.Load().Candidates))
	require.Equal(t, []string{"a"}, <-checked)
}

// Without enable_time the loop leaves the pool alone.
func TestScheduleLoopIdleWithoutSchedule(t *testing.T) {
	t.Parallel()
	f := newFailoverFixture([]memberSpec{{tag: "a", delay: 10}, {tag: "b", delay: 20}}, nil)
	f.lb.scheduleWake = make(chan struct{}, 1)
	f.lb.rebuildSnapshot()
	f.lb.history.DeleteURLTestHistory("a")
	done := make(chan struct{})
	defer close(done)
	go f.lb.scheduleLoop(done)
	time.Sleep(50 * time.Millisecond)
	require.Equal(t, "a,b", attemptTags(f.lb.snapshot.Load().Candidates))
}

// A parent does not interrupt when its nested loadbalance's schedule empties
// the child.
func TestEnableTimeNestedChangeDoesNotInterruptParent(t *testing.T) {
	t.Parallel()
	child, clock := scheduleFixture(t, map[string][]string{"x": {"08:00-12:00"}},
		[]memberSpec{{tag: "x", delay: 10}}, nil)
	child.lb.rebuildSnapshot()
	parent := newFailoverFixture([]memberSpec{{tag: "other", delay: 50}}, nil)
	parent.lb.clock = clock.Now
	parent.lb.tags = append(parent.lb.tags, "child")
	parent.lb.primaryTags = append(parent.lb.primaryTags, "child")
	parent.lb.primaryOutbounds["child"] = child.lb
	parent.lb.history = child.lb.history
	child.lb.history.StoreURLTestHistory("other", &adapter.URLTestHistory{Time: time.Now(), Delay: 50})
	parent.lb.rebuildSnapshot()
	require.Equal(t, "child,other", attemptTags(parent.lb.snapshot.Load().Candidates))
	conn := &closeRecorder{}
	parent.lb.interruptGroup.Add(conn, false)
	clock.set(at(13, 0))
	child.lb.rebuildSnapshot()
	parent.lb.rebuildSnapshot()
	require.Equal(t, "other", attemptTags(parent.lb.snapshot.Load().Candidates))
	require.False(t, conn.isClosed(), "a nested group's schedule interrupted the parent")
}

// A backup that takes over from disabled primaries on an old delay is
// checked.
func TestEnableTimeChecksPromotedBackup(t *testing.T) {
	t.Parallel()
	f, clock := scheduleFixture(t, map[string][]string{"a": {"08:00-12:00"}},
		[]memberSpec{{tag: "a", delay: 10}}, []memberSpec{{tag: "c", delay: 30}})
	checked := make(chan []string, 1)
	f.lb.checkMembers = func(_ context.Context, outbounds []adapter.Outbound) {
		tags := make([]string, len(outbounds))
		for i, outbound := range outbounds {
			tags[i] = outbound.Tag()
		}
		checked <- tags
	}
	f.lb.reconcileSchedule(true)
	f.lb.rebuildSnapshot()
	clock.set(at(13, 0))
	f.lb.reconcileSchedule(false)
	require.Equal(t, "c", attemptTags(f.lb.snapshot.Load().Candidates))
	require.Equal(t, []string{"c"}, <-checked)
}

// References reports the states last applied, not the clock's.
func TestEnableTimeReferencesFollowAppliedState(t *testing.T) {
	t.Parallel()
	f, clock := scheduleFixture(t, map[string][]string{"a": {"08:00-12:00"}},
		[]memberSpec{{tag: "a", delay: 10}, {tag: "b", delay: 20}}, nil)
	clock.set(at(12, 0))
	f.lb.reconcileSchedule(true)
	require.Equal(t, []string{"b"}, f.lb.References())
	clock.set(at(11, 59))
	require.Equal(t, []string{"b"}, f.lb.References(), "a clock stepping back does not undo an applied change")
}

// Shared nested groups are walked once, however many paths reach them.
func TestScheduleStateVisitsSharedGroupsOnce(t *testing.T) {
	t.Parallel()
	leaf := newFailoverFixture([]memberSpec{{tag: "x", delay: 10}}, nil).lb
	level := []*LoadBalance{leaf}
	for depth := 0; depth < 12; depth++ {
		var next []*LoadBalance
		for i := 0; i < 4; i++ {
			group := newFailoverFixture(nil, nil).lb
			for j, member := range level {
				tag := "m" + string(rune('a'+j))
				group.tags = append(group.tags, tag)
				group.primaryTags = append(group.primaryTags, tag)
				group.primaryOutbounds[tag] = member
			}
			next = append(next, group)
		}
		level = next
	}
	start := time.Now()
	key, settling := level[0].scheduleState(level[0].cfg(), time.Now())
	require.False(t, settling)
	require.Less(t, len(key), 1<<16)
	require.Less(t, time.Since(start), time.Second)
}

// A nested group with no current selection is not handed out for a flow.
func TestSelectedSkipsEmptyNestedGroup(t *testing.T) {
	t.Parallel()
	child, clock := scheduleFixture(t, map[string][]string{"x": {"08:00-12:00"}},
		[]memberSpec{{tag: "x", delay: 10}}, nil)
	child.lb.rebuildSnapshot()
	parent := newFailoverFixture([]memberSpec{{tag: "other", delay: 50}}, nil)
	parent.lb.tags = append([]string{"child"}, parent.lb.tags...)
	parent.lb.primaryTags = append([]string{"child"}, parent.lb.primaryTags...)
	parent.lb.primaryOutbounds["child"] = child.lb
	parent.lb.snapshot.Store(&CandidateSnapshot{Candidates: []Candidate{
		{Tag: "child", Outbound: child.lb, IsPrimary: true},
		{Tag: "other", Outbound: parent.stubs["other"], IsPrimary: true},
	}})
	require.Equal(t, adapter.Outbound(child.lb), parent.lb.Selected("tcp"))
	clock.set(at(13, 0))
	require.Equal(t, adapter.Outbound(parent.stubs["other"]), parent.lb.Selected("tcp"))
}

// With the ranked pool holding only a nested group that selects nothing, the
// fallback is another enabled member, not that group.
func TestSelectedFallbackSkipsEmptyNestedGroup(t *testing.T) {
	t.Parallel()
	child, clock := scheduleFixture(t, map[string][]string{"x": {"08:00-12:00"}},
		[]memberSpec{{tag: "x", delay: 10}}, nil)
	child.lb.rebuildSnapshot()
	parent := newFailoverFixture([]memberSpec{{tag: "other", delay: 50}}, nil)
	parent.lb.tags = append([]string{"child"}, parent.lb.tags...)
	parent.lb.primaryTags = append([]string{"child"}, parent.lb.primaryTags...)
	parent.lb.primaryOutbounds["child"] = child.lb
	parent.lb.snapshot.Store(&CandidateSnapshot{Candidates: []Candidate{
		{Tag: "child", Outbound: child.lb, IsPrimary: true},
	}})
	clock.set(at(13, 0))
	require.Equal(t, adapter.Outbound(parent.stubs["other"]), parent.lb.Selected("tcp"))
}

// A health result taken while every member is disabled ends the empty seed:
// when the windows open the pool is ranked from it, not seeded unmeasured.
func TestEnableTimeHealthResultEndsEmptySeed(t *testing.T) {
	t.Parallel()
	f, clock := scheduleFixture(t, map[string][]string{"a": {"08:00-12:00"}, "b": {"08:00-12:00"}},
		[]memberSpec{{tag: "a"}, {tag: "b"}}, nil)
	f.lb.testSettings().periodicProbe = option.PeriodicProbeOff
	f.lb.testSettings().topNPrimary = 1
	clock.set(at(13, 0))
	f.lb.reconcileSchedule(true)
	require.True(t, f.lb.snapshot.Load().Seed)
	f.lb.history.StoreURLTestHistory("b", &adapter.URLTestHistory{Time: time.Now(), Delay: 20})
	f.lb.PerformUpdateCheck()
	require.False(t, f.lb.snapshot.Load().Seed)
	clock.set(at(24+8, 0))
	f.lb.reconcileSchedule(false)
	require.Equal(t, "b", attemptTags(f.lb.snapshot.Load().Candidates))
	require.False(t, f.lb.snapshot.Load().Seed)
}

// A parent whose rebuild runs while a nested group settles after its window
// opened does not interrupt when the child's check then adds it.
func TestEnableTimeNestedSettleDoesNotInterruptParent(t *testing.T) {
	t.Parallel()
	child, clock := scheduleFixture(t, map[string][]string{"x": {"08:00-12:00"}},
		[]memberSpec{{tag: "x"}}, nil)
	release := make(chan struct{})
	child.lb.checkMembers = func(context.Context, []adapter.Outbound) {
		<-release
		// A check stores its results and rebuilds before it settles.
		child.lb.rebuildSnapshot()
	}
	clock.set(at(7, 0))
	child.lb.reconcileSchedule(true)
	parent := newFailoverFixture([]memberSpec{{tag: "other", delay: 50}}, nil)
	parent.lb.clock = clock.Now
	parent.lb.testSettings().interruptExternalConnections = true
	parent.lb.tags = append(parent.lb.tags, "child")
	parent.lb.primaryTags = append(parent.lb.primaryTags, "child")
	parent.lb.primaryOutbounds["child"] = child.lb
	parent.lb.history = child.lb.history
	child.lb.history.StoreURLTestHistory("other", &adapter.URLTestHistory{Time: time.Now(), Delay: 50})
	parent.lb.rebuildSnapshot()
	require.Equal(t, "other", attemptTags(parent.lb.snapshot.Load().Candidates))
	conn := &closeRecorder{}
	parent.lb.interruptGroup.Add(conn, false)

	clock.set(at(8, 0))
	child.lb.reconcileSchedule(false)
	require.NotZero(t, child.lb.settling.Load())
	parent.lb.rebuildSnapshot()
	child.lb.history.StoreURLTestHistory("x", &adapter.URLTestHistory{Time: time.Now(), Delay: 10})
	close(release)
	require.Eventually(t, func() bool { return child.lb.settling.Load() == 0 }, 5*time.Second, 10*time.Millisecond)
	parent.lb.rebuildSnapshot()
	require.Equal(t, "child,other", attemptTags(parent.lb.snapshot.Load().Candidates))
	require.False(t, conn.isClosed(), "a nested group's settled schedule change interrupted the parent")
}

// A parent drops a nested group emptied by its schedule at its own next
// reconcile, without waiting for a health check, and interrupts nothing.
func TestEnableTimeParentFollowsEmptiedChild(t *testing.T) {
	t.Parallel()
	child, clock := scheduleFixture(t, map[string][]string{"x": {"08:00-12:00"}},
		[]memberSpec{{tag: "x", delay: 10}}, nil)
	child.lb.reconcileSchedule(true)
	child.lb.rebuildSnapshot()
	parent := newFailoverFixture([]memberSpec{{tag: "other", delay: 50}}, nil)
	parent.lb.clock = clock.Now
	parent.lb.testSettings().interruptExternalConnections = true
	parent.lb.tags = append(parent.lb.tags, "child")
	parent.lb.primaryTags = append(parent.lb.primaryTags, "child")
	parent.lb.primaryOutbounds["child"] = child.lb
	parent.lb.history = child.lb.history
	child.lb.history.StoreURLTestHistory("other", &adapter.URLTestHistory{Time: time.Now(), Delay: 50})
	parent.lb.rebuildSnapshot()
	parent.lb.reconcileSchedule(false)
	require.True(t, parent.lb.hasNestedGroup())
	require.Equal(t, "child,other", attemptTags(parent.lb.snapshot.Load().Candidates))
	conn := &closeRecorder{}
	parent.lb.interruptGroup.Add(conn, false)
	clock.set(at(13, 0))
	child.lb.reconcileSchedule(false)
	parent.lb.reconcileSchedule(false)
	require.Equal(t, "other", attemptTags(parent.lb.snapshot.Load().Candidates))
	require.False(t, conn.isClosed())
}

// The schedule of a loadbalance below a selector is part of the parent's
// schedule state.
func TestScheduleStateWalksThroughSelector(t *testing.T) {
	t.Parallel()
	child, clock := scheduleFixture(t, map[string][]string{"x": {"08:00-12:00"}},
		[]memberSpec{{tag: "x", delay: 10}}, nil)
	selector := &groupStub{seedStub: seedStub{tag: "sel"}, members: []string{"child"}, current: "child"}
	members := map[string]adapter.Outbound{"sel": selector, "child": child.lb}
	linkGroupStubs(members)
	parent := newFailoverFixture(nil, nil)
	parent.lb.outbound = &stubManager{outbounds: members}
	parent.lb.tags = []string{"sel"}
	parent.lb.primaryTags = []string{"sel"}
	parent.lb.primaryOutbounds["sel"] = selector
	before, _ := parent.lb.scheduleState(parent.lb.cfg(), clock.Now())
	clock.set(at(13, 0))
	after, _ := parent.lb.scheduleState(parent.lb.cfg(), clock.Now())
	require.NotEqual(t, before, after)
}

// Checks queued by the schedule do not run once the group closed.
func TestEnableTimeCloseCancelsQueuedCheck(t *testing.T) {
	t.Parallel()
	f, clock := scheduleFixture(t, map[string][]string{"a": {"08:00-12:00"}},
		[]memberSpec{{tag: "a", delay: 10}, {tag: "b", delay: 20}}, nil)
	clock.set(at(13, 0))
	f.lb.reconcileSchedule(true)
	started := make(chan context.Context, 1)
	var runs atomic.Int32
	f.lb.checkMembers = func(ctx context.Context, _ []adapter.Outbound) {
		runs.Add(1)
		started <- ctx
		<-ctx.Done()
	}
	clock.set(at(24+8, 0))
	f.lb.reconcileSchedule(false)
	ctx := <-started
	f.lb.closeSchedule()
	require.Error(t, ctx.Err())
	require.Eventually(t, func() bool { return f.lb.settling.Load() == 0 }, 5*time.Second, 10*time.Millisecond)
	require.Equal(t, int32(1), runs.Load())
}

// A nested group whose members cannot carry a flow's network is skipped for a
// member that can, even though the group itself falls back to one of them.
func TestSelectedSkipsNestedGroupWithoutNetwork(t *testing.T) {
	t.Parallel()
	child := newFailoverFixture([]memberSpec{{tag: "x", delay: 10}}, nil)
	child.lb.rebuildSnapshot()
	require.NotNil(t, child.lb.Selected("icmp"), "the group itself falls back to its member")
	parent := newFailoverFixture(nil, nil)
	icmp := &seedStub{tag: "icmp"}
	parent.lb.tags = []string{"child", "icmp"}
	parent.lb.primaryTags = []string{"child", "icmp"}
	parent.lb.primaryOutbounds["child"] = child.lb
	parent.lb.primaryOutbounds["icmp"] = &networkStub{seedStub: *icmp, networks: []string{"icmp"}}
	require.Equal(t, "icmp", parent.lb.Selected("icmp").Tag())
}

type networkStub struct {
	seedStub
	networks []string
}

func (s *networkStub) Network() []string { return s.networks }

// A nested group whose clock passed a boundary it has not applied yet counts
// as settling: its parent neither records the new state nor interrupts.
func TestEnableTimeNestedUnappliedBoundaryIsSettling(t *testing.T) {
	t.Parallel()
	child, clock := scheduleFixture(t, map[string][]string{"x": {"08:00-12:00"}},
		[]memberSpec{{tag: "x", delay: 10}}, nil)
	clock.set(at(7, 0))
	child.lb.reconcileSchedule(true)
	parent := newFailoverFixture(nil, nil)
	parent.lb.tags = []string{"child"}
	parent.lb.primaryTags = []string{"child"}
	parent.lb.primaryOutbounds["child"] = child.lb
	before, settling := parent.lb.scheduleState(parent.lb.cfg(), clock.Now())
	require.False(t, settling)
	clock.set(at(8, 0))
	unapplied, settling := parent.lb.scheduleState(parent.lb.cfg(), clock.Now())
	require.True(t, settling, "a boundary the child has not applied is settling")
	require.Equal(t, before, unapplied, "the key follows the applied state")
	child.lb.checkMembers = func(context.Context, []adapter.Outbound) {}
	child.lb.reconcileSchedule(false)
	require.Eventually(t, func() bool { return child.lb.settling.Load() == 0 }, 5*time.Second, 10*time.Millisecond)
	applied, settling := parent.lb.scheduleState(parent.lb.cfg(), clock.Now())
	require.False(t, settling)
	require.NotEqual(t, before, applied)
}

// reconcileSchedule returns the time it applied, from which the loop counts
// the next boundary.
func TestReconcileScheduleReturnsAppliedTime(t *testing.T) {
	t.Parallel()
	f, clock := scheduleFixture(t, map[string][]string{"a": {"12:01-12:00"}},
		[]memberSpec{{tag: "a", delay: 10}}, nil)
	clock.set(at(11, 59))
	applied := f.lb.reconcileSchedule(true)
	require.True(t, applied.Equal(at(11, 59)))
	require.True(t, f.lb.cfg().schedule.nextChange(applied).Equal(at(12, 0)))
}

// A selector whose selection is a nested loadbalance that selects nothing is
// skipped for a member that can carry the flow.
func TestSelectedFollowsSelectorToEmptyNested(t *testing.T) {
	t.Parallel()
	child, clock := scheduleFixture(t, map[string][]string{"x": {"08:00-12:00"}},
		[]memberSpec{{tag: "x", delay: 10}}, nil)
	child.lb.rebuildSnapshot()
	selector := &groupStub{seedStub: seedStub{tag: "sel"}, members: []string{"child"}, current: "child"}
	linkGroupStubs(map[string]adapter.Outbound{"sel": selector, "child": child.lb})
	parent := newFailoverFixture([]memberSpec{{tag: "other", delay: 50}}, nil)
	parent.lb.tags = append([]string{"sel"}, parent.lb.tags...)
	parent.lb.primaryTags = append([]string{"sel"}, parent.lb.primaryTags...)
	parent.lb.primaryOutbounds["sel"] = selector
	require.Equal(t, adapter.Outbound(selector), parent.lb.Selected("tcp"))
	clock.set(at(13, 0))
	require.Equal(t, adapter.Outbound(parent.stubs["other"]), parent.lb.Selected("tcp"))
}

// In A -> B -> C, a schedule change in C that B has not rebuilt for yet is
// pending for A, whose key follows B's published pool.
func TestScheduleStateThreeLevels(t *testing.T) {
	t.Parallel()
	c, clock := scheduleFixture(t, map[string][]string{"x": {"08:00-12:00"}},
		[]memberSpec{{tag: "x", delay: 10}}, nil)
	c.lb.reconcileSchedule(true)
	c.lb.rebuildSnapshot()
	nest := func(member *LoadBalance) *LoadBalance {
		group := newFailoverFixture(nil, nil).lb
		group.clock = clock.Now
		group.tags = []string{"m"}
		group.primaryTags = []string{"m"}
		group.primaryOutbounds["m"] = member
		group.history = c.lb.history
		group.rebuildSnapshot()
		return group
	}
	b := nest(c.lb)
	a := nest(b)
	before, settling := a.scheduleState(a.cfg(), clock.Now())
	require.False(t, settling)
	clock.set(at(13, 0))
	c.lb.reconcileSchedule(false)
	stale, settling := a.scheduleState(a.cfg(), clock.Now())
	require.True(t, settling, "B's pool predates C's change")
	require.Equal(t, before, stale)
	b.reconcileSchedule(false)
	after, settling := a.scheduleState(a.cfg(), clock.Now())
	require.False(t, settling)
	require.NotEqual(t, before, after)
	a.reconcileSchedule(false)
	require.Empty(t, a.snapshot.Load().Candidates)
}

// A seeded parent seeds again without a nested group emptied by its windows.
func TestEnableTimeSeededParentDropsEmptiedChild(t *testing.T) {
	t.Parallel()
	child, clock := scheduleFixture(t, map[string][]string{"x": {"08:00-12:00"}},
		[]memberSpec{{tag: "x", delay: 10}}, nil)
	child.lb.reconcileSchedule(true)
	parent := newFailoverFixture(nil, []memberSpec{{tag: "backup"}})
	parent.lb.clock = clock.Now
	parent.lb.tags = []string{"child", "backup"}
	parent.lb.primaryTags = []string{"child"}
	parent.lb.primaryOutbounds["child"] = child.lb
	parent.lb.reconcileSchedule(true)
	require.Equal(t, "child", attemptTags(parent.lb.snapshot.Load().Candidates))
	require.True(t, parent.lb.snapshot.Load().Seed)
	clock.set(at(13, 0))
	child.lb.reconcileSchedule(false)
	parent.lb.reconcileSchedule(false)
	require.Equal(t, "backup", attemptTags(parent.lb.snapshot.Load().Candidates))
}

// A backup a racing rebuild put in the pool after the primaries' window
// closed, before the schedule was applied, is still checked.
func TestEnableTimeChecksBackupPromotedByRacingRebuild(t *testing.T) {
	t.Parallel()
	f, clock := scheduleFixture(t, map[string][]string{"a": {"08:00-12:00"}},
		[]memberSpec{{tag: "a", delay: 10}}, []memberSpec{{tag: "c", delay: 30}})
	checked := make(chan []string, 1)
	f.lb.checkMembers = func(_ context.Context, outbounds []adapter.Outbound) {
		tags := make([]string, len(outbounds))
		for i, outbound := range outbounds {
			tags[i] = outbound.Tag()
		}
		checked <- tags
	}
	f.lb.reconcileSchedule(true)
	f.lb.rebuildSnapshot()
	f.lb.reconcileSchedule(false)
	clock.set(at(12, 0))
	f.lb.rebuildSnapshot()
	require.Equal(t, "c", attemptTags(f.lb.snapshot.Load().Candidates))
	f.lb.reconcileSchedule(false)
	require.Equal(t, []string{"c"}, <-checked)
}

// Checks queued before periodic probes were turned off do not run.
func TestEnableTimeQueuedCheckStopsWhenProbesOff(t *testing.T) {
	t.Parallel()
	f, clock := scheduleFixture(t, map[string][]string{"a": {"08:00-12:00"}, "b": {"09:00-12:00"}},
		[]memberSpec{{tag: "a", delay: 10}, {tag: "b", delay: 20}, {tag: "z", delay: 30}}, nil)
	clock.set(at(7, 0))
	f.lb.reconcileSchedule(true)
	release := make(chan struct{})
	var runs atomic.Int32
	f.lb.checkMembers = func(context.Context, []adapter.Outbound) {
		runs.Add(1)
		<-release
	}
	clock.set(at(8, 0))
	f.lb.reconcileSchedule(false)
	require.Eventually(t, func() bool { return runs.Load() == 1 }, 5*time.Second, 10*time.Millisecond)
	clock.set(at(9, 0))
	f.lb.reconcileSchedule(false)
	f.lb.testSettings().periodicProbe = option.PeriodicProbeOff
	close(release)
	require.Eventually(t, func() bool { return f.lb.settling.Load() == 0 }, 5*time.Second, 10*time.Millisecond)
	require.Equal(t, int32(1), runs.Load())
}

// A nested loadbalance asked for TCP and for UDP in one call answers each.
func TestSelectedMemoIsPerNetwork(t *testing.T) {
	t.Parallel()
	child := newFailoverFixture(nil, nil)
	udpOnly := &networkStub{seedStub: seedStub{tag: "u"}, networks: []string{"udp"}}
	child.lb.tags = []string{"u"}
	child.lb.primaryTags = []string{"u"}
	child.lb.primaryOutbounds["u"] = udpOnly
	memo := make(map[selectionKey]selection)
	_, tcp := child.lb.selected("tcp", memo)
	_, udp := child.lb.selected("udp", memo)
	require.False(t, tcp)
	require.True(t, udp)
	require.False(t, emptyNested(child.lb, make(map[selectionKey]selection)))
}

// A nested loadbalance its windows emptied does not hold a seeded parent
// back as a member still testing itself.
func TestEmptiedNestedIsNotPendingSelfTest(t *testing.T) {
	t.Parallel()
	child, clock := scheduleFixture(t, map[string][]string{"x": {"08:00-12:00"}},
		[]memberSpec{{tag: "x"}}, nil)
	clock.set(at(13, 0))
	child.lb.reconcileSchedule(true)
	parent := newFailoverFixture([]memberSpec{{tag: "leaf"}}, nil)
	parent.lb.clock = clock.Now
	parent.lb.tags = append([]string{"child"}, parent.lb.tags...)
	parent.lb.primaryTags = append([]string{"child"}, parent.lb.primaryTags...)
	parent.lb.primaryOutbounds["child"] = child.lb
	parent.lb.reconcileSchedule(true)
	require.Equal(t, "leaf", attemptTags(parent.lb.snapshot.Load().Candidates))
	require.False(t, parent.lb.hasPendingSelfTestingMember(parent.lb.cfg(), clock.Now()))
	parent.lb.PerformUpdateCheck()
	require.Empty(t, parent.lb.snapshot.Load().Candidates, "a failed leaf empties the pool")
}

// A boundary in an hour that falling back repeats is found in the second
// occurrence too.
func TestMemberScheduleRepeatedHour(t *testing.T) {
	t.Parallel()
	location, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skip("no time zone database:", err)
	}
	schedule := &memberSchedule{location: location, ranges: map[string][]option.EnableTimeRange{"a": {{Start: 60, End: 90}}}}
	// Clocks went back at 2026-11-01 02:00 EDT to 01:00 EST.
	est := time.FixedZone("EST", -5*3600)
	second := time.Date(2026, 11, 1, 1, 29, 40, 0, est)
	next := schedule.nextChange(second)
	require.True(t, time.Date(2026, 11, 1, 1, 30, 0, 0, est).Equal(next), next)
}

// A rebuild that runs after a boundary its own loop has not applied yet does
// not consume the change: the member's first health result interrupts
// nothing.
func TestEnableTimeUnappliedOwnBoundaryDoesNotInterrupt(t *testing.T) {
	t.Parallel()
	f, clock := scheduleFixture(t, map[string][]string{"a": {"08:00-12:00"}, "b": {"12:00-16:00"}},
		[]memberSpec{{tag: "a", delay: 20}, {tag: "b"}}, nil)
	clock.set(at(11, 50))
	f.lb.reconcileSchedule(true)
	f.lb.rebuildSnapshot()
	require.Equal(t, "a", attemptTags(f.lb.snapshot.Load().Candidates))
	conn := &closeRecorder{}
	f.lb.interruptGroup.Add(conn, false)
	clock.set(at(12, 0))
	f.lb.rebuildSnapshot()
	require.Empty(t, f.lb.snapshot.Load().Candidates)
	f.lb.history.StoreURLTestHistory("b", &adapter.URLTestHistory{Time: time.Now(), Delay: 30})
	f.lb.rebuildSnapshot()
	require.Equal(t, "b", attemptTags(f.lb.snapshot.Load().Candidates))
	require.False(t, conn.isClosed())
}

// A member that left the pool since the last reconcile is checked at a
// boundary too.
func TestEnableTimeChecksMemberThatLeftPool(t *testing.T) {
	t.Parallel()
	f, clock := scheduleFixture(t, map[string][]string{"a": {"08:00-12:00"}},
		[]memberSpec{{tag: "a", delay: 30}, {tag: "b", delay: 10}}, nil)
	f.lb.testSettings().topNPrimary = 1
	checked := make(chan []string, 1)
	f.lb.checkMembers = func(_ context.Context, outbounds []adapter.Outbound) {
		tags := make([]string, len(outbounds))
		for i, outbound := range outbounds {
			tags[i] = outbound.Tag()
		}
		checked <- tags
	}
	f.lb.reconcileSchedule(true)
	f.lb.rebuildSnapshot()
	f.lb.reconcileSchedule(false)
	require.Equal(t, "b", attemptTags(f.lb.snapshot.Load().Candidates))
	f.lb.history.DeleteURLTestHistory("b")
	f.lb.rebuildSnapshot()
	require.Equal(t, "a", attemptTags(f.lb.snapshot.Load().Candidates))
	clock.set(at(12, 0))
	f.lb.reconcileSchedule(false)
	require.Equal(t, []string{"b"}, <-checked)
}

// A boundary in an hour that springing forward skips is applied when the
// clock jumps past it.
func TestMemberScheduleSkippedHour(t *testing.T) {
	t.Parallel()
	location, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skip("no time zone database:", err)
	}
	schedule := &memberSchedule{location: location, ranges: map[string][]option.EnableTimeRange{"a": {{Start: 150, End: 300}}}}
	// Clocks went forward at 2026-03-08 02:00 EST to 03:00 EDT.
	before := time.Date(2026, 3, 8, 1, 59, 30, 0, time.FixedZone("EST", -5*3600))
	next := schedule.nextChange(before)
	jump := time.Date(2026, 3, 8, 3, 0, 0, 0, time.FixedZone("EDT", -4*3600))
	require.True(t, jump.Equal(next), next)
	require.False(t, schedule.enabled("a", jump.Add(-time.Second)))
	require.True(t, schedule.enabled("a", jump))
}
