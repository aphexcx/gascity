package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
	sessionauto "github.com/gastownhall/gascity/internal/runtime/auto"
	"github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/worker"
)

// countingBeadStore wraps a beads.Store and counts every method call so
// poller tests can measure exact store load per idle tick and per due-work tick.
type countingBeadStore struct {
	beads.Store
	gets       atomic.Int64
	lists      atomic.Int64
	otherReads atomic.Int64
	writes     atomic.Int64
	closeCalls atomic.Int64
	onCall     func(op string)
}

func (s *countingBeadStore) note(op string) {
	if s.onCall != nil {
		s.onCall(op)
	}
}

func (s *countingBeadStore) Get(id string) (beads.Bead, error) {
	s.gets.Add(1)
	s.note("Get")
	return s.Store.Get(id)
}

func (s *countingBeadStore) List(q beads.ListQuery) ([]beads.Bead, error) {
	s.lists.Add(1)
	s.note("List")
	return s.Store.List(q)
}

func (s *countingBeadStore) ListOpen(status ...string) ([]beads.Bead, error) {
	s.lists.Add(1)
	s.note("ListOpen")
	return s.Store.ListOpen(status...)
}

func (s *countingBeadStore) ListByLabel(label string, limit int, opts ...beads.QueryOpt) ([]beads.Bead, error) {
	s.lists.Add(1)
	s.note("ListByLabel")
	return s.Store.ListByLabel(label, limit, opts...)
}

func (s *countingBeadStore) ListByAssignee(assignee, status string, limit int) ([]beads.Bead, error) {
	s.lists.Add(1)
	s.note("ListByAssignee")
	return s.Store.ListByAssignee(assignee, status, limit)
}

func (s *countingBeadStore) ListByMetadata(filters map[string]string, limit int, opts ...beads.QueryOpt) ([]beads.Bead, error) {
	s.lists.Add(1)
	s.note("ListByMetadata")
	return s.Store.ListByMetadata(filters, limit, opts...)
}

func (s *countingBeadStore) Ready(query ...beads.ReadyQuery) ([]beads.Bead, error) {
	s.otherReads.Add(1)
	s.note("Ready")
	return s.Store.Ready(query...)
}

func (s *countingBeadStore) Children(parentID string, opts ...beads.QueryOpt) ([]beads.Bead, error) {
	s.otherReads.Add(1)
	s.note("Children")
	return s.Store.Children(parentID, opts...)
}

func (s *countingBeadStore) DepList(id, direction string) ([]beads.Dep, error) {
	s.otherReads.Add(1)
	s.note("DepList")
	return s.Store.DepList(id, direction)
}

func (s *countingBeadStore) GetLocalString(id, key string) (string, error) {
	s.otherReads.Add(1)
	s.note("GetLocalString")
	return s.Store.GetLocalString(id, key)
}

func (s *countingBeadStore) Create(b beads.Bead) (beads.Bead, error) {
	s.writes.Add(1)
	s.note("Create")
	return s.Store.Create(b)
}

func (s *countingBeadStore) Update(id string, opts beads.UpdateOpts) error {
	s.writes.Add(1)
	s.note("Update")
	return s.Store.Update(id, opts)
}

func (s *countingBeadStore) Close(id string) error {
	s.writes.Add(1)
	s.note("Close")
	return s.Store.Close(id)
}

func (s *countingBeadStore) CloseAll(ids []string, metadata map[string]string) (int, error) {
	s.writes.Add(1)
	s.note("CloseAll")
	return s.Store.CloseAll(ids, metadata)
}

func (s *countingBeadStore) Reopen(id string) error {
	s.writes.Add(1)
	s.note("Reopen")
	return s.Store.Reopen(id)
}

func (s *countingBeadStore) SetMetadata(id, key, value string) error {
	s.writes.Add(1)
	s.note("SetMetadata")
	return s.Store.SetMetadata(id, key, value)
}

func (s *countingBeadStore) SetMetadataBatch(id string, kvs map[string]string) error {
	s.writes.Add(1)
	s.note("SetMetadataBatch")
	return s.Store.SetMetadataBatch(id, kvs)
}

func (s *countingBeadStore) SetLocalString(id, key, value string) error {
	s.writes.Add(1)
	s.note("SetLocalString")
	return s.Store.SetLocalString(id, key, value)
}

func (s *countingBeadStore) Delete(id string) error {
	s.writes.Add(1)
	s.note("Delete")
	return s.Store.Delete(id)
}

func (s *countingBeadStore) DepAdd(issueID, dependsOnID, depType string) error {
	s.writes.Add(1)
	s.note("DepAdd")
	return s.Store.DepAdd(issueID, dependsOnID, depType)
}

func (s *countingBeadStore) DepRemove(issueID, dependsOnID string) error {
	s.writes.Add(1)
	s.note("DepRemove")
	return s.Store.DepRemove(issueID, dependsOnID)
}

func (s *countingBeadStore) CloseStore() error {
	s.closeCalls.Add(1)
	return closeBeadStoreHandle(s.Store)
}

type syncFakeClock struct {
	mu   sync.Mutex
	fake clock.Fake
}

func newSyncFakeClock(t time.Time) *syncFakeClock {
	return &syncFakeClock{fake: clock.Fake{Time: t}}
}

func (c *syncFakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.fake.Now()
}

func (c *syncFakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.fake.Advance(d)
}

// TestCmdNudgePollIdleTicksZeroStoreCalls counts every store call made during
// 50 idle ticks of cmdNudgePoll when nothing is due for the target, plus the
// final dead-session exit observation.
func TestCmdNudgePollIdleTicksZeroStoreCalls(t *testing.T) {
	clearGCEnv(t)
	markNudgePollCityRunningForTest(t)
	disableManagedDoltRecoveryForTest(t)
	t.Setenv("GC_BEADS", "file")
	t.Setenv("GC_SESSION", "fake")

	cityDir := t.TempDir()
	writeNamedSessionCityTOML(t, cityDir)
	t.Setenv("GC_CITY", cityDir)

	baseStore, err := openCityStoreAt(cityDir)
	if err != nil {
		t.Fatalf("openCityStoreAt: %v", err)
	}
	created, err := baseStore.Create(beads.Bead{
		Title:  "Session: worker",
		Type:   session.BeadType,
		Status: "open",
		Labels: []string{session.LabelSession},
		Metadata: map[string]string{
			"session_name": "worker-session",
			"agent_name":   "worker",
			"template":     "worker",
			"state":        string(session.StateActive),
		},
	})
	if err != nil {
		t.Fatalf("store.Create session: %v", err)
	}

	var totalGets, totalLists, totalOtherReads, totalWrites atomic.Int64
	var tracking atomic.Bool
	origOpen := openNudgeWorkStore
	openNudgeWorkStore = func(storePath, cityPath string) (beads.Store, error) {
		st, err := origOpen(storePath, cityPath)
		if err != nil {
			return nil, err
		}
		return &countingBeadStore{
			Store: st,
			onCall: func(op string) {
				if !tracking.Load() {
					return
				}
				switch op {
				case "Get":
					totalGets.Add(1)
				case "List", "ListOpen", "ListByLabel", "ListByAssignee", "ListByMetadata":
					totalLists.Add(1)
				case "Ready", "Children", "DepList", "GetLocalString":
					totalOtherReads.Add(1)
				default:
					totalWrites.Add(1)
				}
			},
		}, nil
	}
	defer func() { openNudgeWorkStore = origOpen }()

	sp := runtime.NewFake()
	if err := sp.Start(context.Background(), "worker-session", runtime.Config{}); err != nil {
		t.Fatalf("sp.Start: %v", err)
	}
	_ = sp.SetMeta("worker-session", "GC_SESSION_ID", created.ID)

	origBuild := buildSessionProviderByName
	buildSessionProviderByName = func(*config.City, string, config.SessionConfig, string, string) (runtime.Provider, error) {
		return sp, nil
	}
	defer func() { buildSessionProviderByName = origBuild }()

	const targetIdleTicks = 50
	expectedLiveObserves := targetIdleTicks / nudgePollIdleObserveEvery
	observeCalls := 0
	origObserve := nudgeObserveTarget
	nudgeObserveTarget = func(target nudgeTarget, store beads.Store, provider runtime.Provider) (worker.LiveObservation, error) {
		if observeCalls == 0 {
			tracking.Store(true)
		}
		observeCalls++
		if observeCalls > expectedLiveObserves {
			_ = sp.Stop("worker-session")
		}
		return origObserve(target, store, provider)
	}
	defer func() { nudgeObserveTarget = origObserve }()

	var stdout, stderr bytes.Buffer
	code := cmdNudgePoll([]string{created.ID}, "worker-session", time.Millisecond, 0, true, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("cmdNudgePoll = %d, want 0; stderr=%s", code, stderr.String())
	}

	gets := totalGets.Load()
	lists := totalLists.Load()
	otherReads := totalOtherReads.Load()
	writes := totalWrites.Load()
	total := gets + lists + otherReads + writes
	t.Logf("MEASURE idle_50_ticks: observe_calls=%d gets=%d lists=%d other_reads=%d writes=%d total_store_calls=%d calls_per_idle_tick=%.2f",
		observeCalls, gets, lists, otherReads, writes, total, float64(total)/float64(targetIdleTicks))
	if total != 0 {
		t.Fatalf("idle ticks store calls = %d (gets=%d lists=%d other_reads=%d writes=%d), want 0 across %d idle ticks",
			total, gets, lists, otherReads, writes, targetIdleTicks)
	}
}

// TestCmdNudgePollMeasureDueWorkTickStoreCalls counts store calls made during
// one due-work tick (observe + delivery) of cmdNudgePoll and verifies that
// observe and delivery coalesce to at most one session-store read per tick.
func TestCmdNudgePollMeasureDueWorkTickStoreCalls(t *testing.T) {
	clearGCEnv(t)
	markNudgePollCityRunningForTest(t)
	disableManagedDoltRecoveryForTest(t)
	t.Setenv("GC_BEADS", "file")
	t.Setenv("GC_SESSION", "fake")

	cityDir := t.TempDir()
	writeNamedSessionCityTOML(t, cityDir)
	t.Setenv("GC_CITY", cityDir)

	baseStore, err := openCityStoreAt(cityDir)
	if err != nil {
		t.Fatalf("openCityStoreAt: %v", err)
	}
	created, err := baseStore.Create(beads.Bead{
		Title:  "Session: worker",
		Type:   session.BeadType,
		Status: "open",
		Labels: []string{session.LabelSession},
		Metadata: map[string]string{
			"session_name": "worker-session",
			"agent_name":   "worker",
			"template":     "worker",
			"state":        string(session.StateActive),
		},
	})
	if err != nil {
		t.Fatalf("store.Create session: %v", err)
	}

	item := newQueuedNudgeWithOptions("worker", "check build status", "session", time.Now().Add(-time.Minute), queuedNudgeOptions{
		SessionID: created.ID,
	})
	if err := enqueueQueuedNudgeWithStore(cityDir, beads.NudgesStore{Store: baseStore}, item); err != nil {
		t.Fatalf("enqueueQueuedNudgeWithStore: %v", err)
	}

	var observeGets, observeLists, deliverGets, deliverLists, deliverWrites atomic.Int64
	var phase atomic.Int32 // 0=startup, 1=observe, 2=deliver, 3=post-delivery
	origOpen := openNudgeWorkStore
	openNudgeWorkStore = func(storePath, cityPath string) (beads.Store, error) {
		st, err := origOpen(storePath, cityPath)
		if err != nil {
			return nil, err
		}
		return &countingBeadStore{
			Store: st,
			onCall: func(op string) {
				switch phase.Load() {
				case 1:
					switch op {
					case "Get":
						observeGets.Add(1)
					case "List", "ListOpen", "ListByLabel", "ListByAssignee", "ListByMetadata":
						observeLists.Add(1)
					}
				case 2:
					switch op {
					case "Get":
						deliverGets.Add(1)
					case "List", "ListOpen", "ListByLabel", "ListByAssignee", "ListByMetadata":
						deliverLists.Add(1)
					case "Create", "Update", "Close", "CloseAll", "SetMetadata", "SetMetadataBatch":
						deliverWrites.Add(1)
					}
				}
			},
		}, nil
	}
	defer func() { openNudgeWorkStore = origOpen }()

	sp := runtime.NewFake()
	if err := sp.Start(context.Background(), "worker-session", runtime.Config{}); err != nil {
		t.Fatalf("sp.Start: %v", err)
	}
	_ = sp.SetMeta("worker-session", "GC_SESSION_ID", created.ID)
	sp.SetActivity("worker-session", time.Now().Add(-time.Hour))

	origBuild := buildSessionProviderByName
	buildSessionProviderByName = func(*config.City, string, config.SessionConfig, string, string) (runtime.Provider, error) {
		return sp, nil
	}
	defer func() { buildSessionProviderByName = origBuild }()

	observeCalls := 0
	origObserve := nudgeObserveTarget
	nudgeObserveTarget = func(target nudgeTarget, store beads.Store, provider runtime.Provider) (worker.LiveObservation, error) {
		observeCalls++
		if observeCalls == 1 {
			phase.Store(1)
			obs, err := origObserve(target, store, provider)
			phase.Store(0)
			return obs, err
		}
		_ = sp.Stop("worker-session")
		phase.Store(3)
		return origObserve(target, store, provider)
	}
	defer func() { nudgeObserveTarget = origObserve }()

	origDeliver := nudgePollDeliverQueued
	nudgePollDeliverQueued = func(target nudgeTarget, store, sessStore beads.Store, provider runtime.Provider, quiescence time.Duration, obs worker.LiveObservation) (bool, error) {
		phase.Store(2)
		delivered, err := origDeliver(target, store, sessStore, provider, quiescence, obs)
		phase.Store(0)
		return delivered, err
	}
	defer func() { nudgePollDeliverQueued = origDeliver }()

	var stdout, stderr bytes.Buffer
	code := cmdNudgePoll([]string{created.ID}, "worker-session", time.Millisecond, time.Second, true, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("cmdNudgePoll = %d, want 0; stderr=%s", code, stderr.String())
	}

	obsReads := observeGets.Load() + observeLists.Load()
	delReads := deliverGets.Load() + deliverLists.Load()
	totalReads := obsReads + delReads
	t.Logf("MEASURE due_work_tick: observe_gets=%d observe_lists=%d (observe_reads=%d) deliver_gets=%d deliver_lists=%d (deliver_reads=%d) deliver_writes=%d total_session_reads=%d",
		observeGets.Load(), observeLists.Load(), obsReads,
		deliverGets.Load(), deliverLists.Load(), delReads,
		deliverWrites.Load(), totalReads)
	if totalReads > 1 {
		t.Fatalf("due-work tick session store reads = %d (observe=%d deliver=%d), want <= 1", totalReads, obsReads, delReads)
	}
	if calls := sp.CountCalls("Nudge", "worker-session"); calls != 1 {
		t.Fatalf("Nudge calls = %d, want 1", calls)
	}
}

// TestCmdNudgePollSlowStoreBackoffRecoveryAndQueueWake exercises the unscaled
// production timing contract (2s base interval, 2s slow-store threshold, 30s
// backoff cap) using the package clock and wait seams with a 20s store call
// latency:
//  1. Each 20s store call doubles the idle interval up to 30s (4s, 8s, 16s, 30s).
//  2. A nudge queued during the 30s backoff wakes via the queue signal and is
//     delivered within one configured interval (2s) of being due.
//  3. Once store calls return to fast latency (5ms), the idle interval resets
//     to the configured 2s interval.
func TestCmdNudgePollSlowStoreBackoffRecoveryAndQueueWake(t *testing.T) {
	clearGCEnv(t)
	markNudgePollCityRunningForTest(t)
	disableManagedDoltRecoveryForTest(t)
	t.Setenv("GC_BEADS", "file")
	t.Setenv("GC_SESSION", "fake")

	cityDir := t.TempDir()
	writeNamedSessionCityTOML(t, cityDir)
	t.Setenv("GC_CITY", cityDir)

	baseStore, err := openCityStoreAt(cityDir)
	if err != nil {
		t.Fatalf("openCityStoreAt: %v", err)
	}
	created, err := baseStore.Create(beads.Bead{
		Title:  "Session: worker",
		Type:   session.BeadType,
		Status: "open",
		Labels: []string{session.LabelSession},
		Metadata: map[string]string{
			"session_name": "worker-session",
			"agent_name":   "worker",
			"template":     "worker",
			"state":        string(session.StateActive),
		},
	})
	if err != nil {
		t.Fatalf("store.Create session: %v", err)
	}

	fakeClk := newSyncFakeClock(time.Now().UTC())
	origClk := nudgePollClock
	nudgePollClock = fakeClk
	defer func() { nudgePollClock = origClk }()

	var storeCallDur atomic.Int64
	storeCallDur.Store(int64(20 * time.Second))
	var injectLatency atomic.Bool

	origOpen := openNudgeWorkStore
	openNudgeWorkStore = func(storePath, cityPath string) (beads.Store, error) {
		st, err := origOpen(storePath, cityPath)
		if err != nil {
			return nil, err
		}
		return &countingBeadStore{
			Store: st,
			onCall: func(_ string) {
				if injectLatency.Load() {
					fakeClk.Advance(time.Duration(storeCallDur.Load()))
				}
			},
		}, nil
	}
	defer func() { openNudgeWorkStore = origOpen }()

	sp := runtime.NewFake()
	if err := sp.Start(context.Background(), "worker-session", runtime.Config{}); err != nil {
		t.Fatalf("sp.Start: %v", err)
	}
	_ = sp.SetMeta("worker-session", "GC_SESSION_ID", created.ID)
	sp.SetActivity("worker-session", time.Now().Add(-time.Hour))

	origBuild := buildSessionProviderByName
	buildSessionProviderByName = func(*config.City, string, config.SessionConfig, string, string) (runtime.Provider, error) {
		return sp, nil
	}
	defer func() { buildSessionProviderByName = origBuild }()

	enqueueAt := func(msg string, now time.Time) {
		item := newQueuedNudgeWithOptions("worker", msg, "session", now.Add(-time.Second), queuedNudgeOptions{
			SessionID: created.ID,
		})
		if err := enqueueQueuedNudgeWithStore(cityDir, beads.NudgesStore{Store: baseStore}, item); err != nil {
			t.Fatalf("enqueueQueuedNudgeWithStore(%q): %v", msg, err)
		}
	}

	// Queue first nudge before starting so tick 1 immediately hits the 20s store.
	enqueueAt("slow-1", fakeClk.Now())
	injectLatency.Store(true)

	var recordedSleeps []time.Duration
	var wakeDuringBackoffEnqueuedAt time.Time
	var wakeDuringBackoffStartedAt time.Time
	var wakeDuringBackoffDeliveredAt time.Time
	step := 0

	origObserve := nudgeObserveTarget
	nudgeObserveTarget = func(target nudgeTarget, store beads.Store, provider runtime.Provider) (worker.LiveObservation, error) {
		if store != nil && !wakeDuringBackoffEnqueuedAt.IsZero() && wakeDuringBackoffStartedAt.IsZero() {
			wakeDuringBackoffStartedAt = fakeClk.Now()
		}
		return origObserve(target, store, provider)
	}
	defer func() { nudgeObserveTarget = origObserve }()

	origDeliver := nudgePollDeliverQueued
	nudgePollDeliverQueued = func(target nudgeTarget, store, sessStore beads.Store, provider runtime.Provider, quiescence time.Duration, obs worker.LiveObservation) (bool, error) {
		delivered, err := origDeliver(target, store, sessStore, provider, quiescence, obs)
		if delivered && !wakeDuringBackoffEnqueuedAt.IsZero() && wakeDuringBackoffDeliveredAt.IsZero() {
			wakeDuringBackoffDeliveredAt = fakeClk.Now()
		}
		return delivered, err
	}
	defer func() { nudgePollDeliverQueued = origDeliver }()

	origWait := nudgePollWaitFunc
	nudgePollWaitFunc = func(waitDur time.Duration, _ <-chan struct{}, _ time.Duration, _ string, _ nudgeQueueFileSig) bool {
		recordedSleeps = append(recordedSleeps, waitDur)
		step++
		switch step {
		case 1:
			// After slow-1 (20s): backed off to 4s. Enqueue slow-2 after this idle sleep.
			fakeClk.Advance(waitDur)
			enqueueAt("slow-2", fakeClk.Now())
			return false
		case 2:
			// After slow-2 (20s): backed off to 8s. Enqueue slow-3.
			fakeClk.Advance(waitDur)
			enqueueAt("slow-3", fakeClk.Now())
			return false
		case 3:
			// After slow-3 (20s): backed off to 16s. Enqueue slow-4.
			fakeClk.Advance(waitDur)
			enqueueAt("slow-4", fakeClk.Now())
			return false
		case 4:
			// After slow-4 (20s): backed off to 30s (capped).
			// Queue a nudge 250ms into the 30s sleep and simulate the queue-file
			// wake signal; also make the store fast (5ms) so this delivery
			// verifies both prompt wakeup (< configured 2s interval) and
			// recovery back to the 2s interval.
			fakeClk.Advance(250 * time.Millisecond)
			storeCallDur.Store(int64(5 * time.Millisecond))
			wakeDuringBackoffEnqueuedAt = fakeClk.Now()
			enqueueAt("wake-during-backoff", wakeDuringBackoffEnqueuedAt)
			return true
		case 5:
			// First idle sleep after fast store recovery should be back to 2s.
			fakeClk.Advance(waitDur)
			// Stop the session so the poller exits cleanly on the next idle observe.
			_ = sp.Stop("worker-session")
			return false
		default:
			fakeClk.Advance(waitDur)
			return false
		}
	}
	defer func() { nudgePollWaitFunc = origWait }()

	const configuredInterval = 2 * time.Second
	var stdout, stderr bytes.Buffer
	code := cmdNudgePoll([]string{created.ID}, "worker-session", configuredInterval, 0, true, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("cmdNudgePoll = %d, want 0; stderr=%s", code, stderr.String())
	}

	wantPrefix := []time.Duration{
		4 * time.Second,
		8 * time.Second,
		16 * time.Second,
		30 * time.Second,
		2 * time.Second,
	}
	if len(recordedSleeps) < len(wantPrefix) {
		t.Fatalf("recorded sleeps = %v, want at least %v", recordedSleeps, wantPrefix)
	}
	for i, want := range wantPrefix {
		if recordedSleeps[i] != want {
			t.Fatalf("sleep[%d] = %s, want %s (all sleeps=%v)", i, recordedSleeps[i], want, recordedSleeps)
		}
	}
	if wakeDuringBackoffStartedAt.IsZero() || wakeDuringBackoffDeliveredAt.IsZero() {
		t.Fatal("nudge queued during 30s backoff was never started/delivered")
	}
	wakeDelay := wakeDuringBackoffStartedAt.Sub(wakeDuringBackoffEnqueuedAt)
	deliveryDelay := wakeDuringBackoffDeliveredAt.Sub(wakeDuringBackoffEnqueuedAt)
	if deliveryDelay > configuredInterval {
		t.Fatalf("nudge queued during 30s backoff took %s to deliver, want <= %s (configured interval)", deliveryDelay, configuredInterval)
	}
	if calls := sp.CountCalls("Nudge", "worker-session"); calls != 5 {
		t.Fatalf("Nudge calls = %d, want 5", calls)
	}
	t.Logf("MEASURE slow_store_backoff: sleeps=%v wake_start_delay=%s wake_delivery_delay=%s", recordedSleeps[:len(wantPrefix)], wakeDelay, deliveryDelay)
}

// TestCmdNudgePollRealQueueFileWakeDuringBackoff uses the real fsnotify queue
// watcher and real waitNudgePollSleep timer/select to prove that writing to
// state.json wakes a poller sleeping inside a backed-off idle interval well
// before the backoff timer expires.
func TestCmdNudgePollRealQueueFileWakeDuringBackoff(t *testing.T) {
	clearGCEnv(t)
	markNudgePollCityRunningForTest(t)
	disableManagedDoltRecoveryForTest(t)
	t.Setenv("GC_BEADS", "file")
	t.Setenv("GC_SESSION", "fake")

	cityDir := t.TempDir()
	writeNamedSessionCityTOML(t, cityDir)
	t.Setenv("GC_CITY", cityDir)

	baseStore, err := openCityStoreAt(cityDir)
	if err != nil {
		t.Fatalf("openCityStoreAt: %v", err)
	}
	created, err := baseStore.Create(beads.Bead{
		Title:  "Session: worker",
		Type:   session.BeadType,
		Status: "open",
		Labels: []string{session.LabelSession},
		Metadata: map[string]string{
			"session_name": "worker-session",
			"agent_name":   "worker",
			"template":     "worker",
			"state":        string(session.StateActive),
		},
	})
	if err != nil {
		t.Fatalf("store.Create session: %v", err)
	}

	fakeClk := newSyncFakeClock(time.Now().UTC())
	origClk := nudgePollClock
	nudgePollClock = fakeClk
	defer func() { nudgePollClock = origClk }()

	origMaxBackoff := nudgePollMaxBackoff
	nudgePollMaxBackoff = 3 * time.Second
	defer func() { nudgePollMaxBackoff = origMaxBackoff }()

	var slowStore atomic.Bool
	slowStore.Store(true)

	origOpen := openNudgeWorkStore
	openNudgeWorkStore = func(storePath, cityPath string) (beads.Store, error) {
		st, err := origOpen(storePath, cityPath)
		if err != nil {
			return nil, err
		}
		return &countingBeadStore{
			Store: st,
			onCall: func(_ string) {
				if slowStore.Load() {
					fakeClk.Advance(20 * time.Second)
				}
			},
		}, nil
	}
	defer func() { openNudgeWorkStore = origOpen }()

	sp := runtime.NewFake()
	if err := sp.Start(context.Background(), "worker-session", runtime.Config{}); err != nil {
		t.Fatalf("sp.Start: %v", err)
	}
	_ = sp.SetMeta("worker-session", "GC_SESSION_ID", created.ID)
	sp.SetActivity("worker-session", time.Now().Add(-time.Hour))

	origBuild := buildSessionProviderByName
	buildSessionProviderByName = func(*config.City, string, config.SessionConfig, string, string) (runtime.Provider, error) {
		return sp, nil
	}
	defer func() { buildSessionProviderByName = origBuild }()

	// Seed the first nudge so state.json already exists before the second
	// enqueue (covering atomic rename over an existing state.json on kqueue and
	// inotify) and triggers slow-store backoff on tick 1.
	first := newQueuedNudgeWithOptions("worker", "trigger-backoff", "session", fakeClk.Now().Add(-time.Second), queuedNudgeOptions{
		SessionID: created.ID,
	})
	if err := enqueueQueuedNudgeWithStore(cityDir, beads.NudgesStore{Store: baseStore}, first); err != nil {
		t.Fatalf("enqueue first: %v", err)
	}

	enteredBackoffSleep := make(chan time.Duration, 1)
	origWait := nudgePollWaitFunc
	nudgePollWaitFunc = func(waitDur time.Duration, wakeCh <-chan struct{}, fallbackInterval time.Duration, statePath string, prevSig nudgeQueueFileSig) bool {
		select {
		case enteredBackoffSleep <- waitDur:
		default:
		}
		return origWait(waitDur, wakeCh, fallbackInterval, statePath, prevSig)
	}
	defer func() { nudgePollWaitFunc = origWait }()

	secondDelivered := make(chan time.Time, 1)
	var deliveryCount atomic.Int32
	origDeliver := nudgePollDeliverQueued
	nudgePollDeliverQueued = func(target nudgeTarget, store, sessStore beads.Store, provider runtime.Provider, quiescence time.Duration, obs worker.LiveObservation) (bool, error) {
		delivered, err := origDeliver(target, store, sessStore, provider, quiescence, obs)
		if delivered && deliveryCount.Add(1) == 2 {
			secondDelivered <- time.Now()
		}
		return delivered, err
	}
	defer func() { nudgePollDeliverQueued = origDeliver }()

	// Base interval 1.5s, cap 3s -> one 20s store call backs idle interval off to 3s.
	const configuredInterval = 1500 * time.Millisecond
	var stdout, stderr bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- cmdNudgePoll([]string{created.ID}, "worker-session", configuredInterval, 0, true, &stdout, &stderr)
	}()

	select {
	case gotWait := <-enteredBackoffSleep:
		if gotWait != 3*time.Second {
			t.Fatalf("entered idle wait = %s, want 3s backoff", gotWait)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("poller did not enter 3s backoff sleep within 5s")
	}

	slowStore.Store(false) // Store is now fast again.

	enqueuedAt := time.Now()
	second := newQueuedNudgeWithOptions("worker", "wake-me-now", "session", fakeClk.Now().Add(-time.Second), queuedNudgeOptions{
		SessionID: created.ID,
	})
	if err := enqueueQueuedNudgeWithStore(cityDir, beads.NudgesStore{Store: baseStore}, second); err != nil {
		t.Fatalf("enqueue second: %v", err)
	}

	select {
	case deliveredAt := <-secondDelivered:
		delay := deliveredAt.Sub(enqueuedAt)
		t.Logf("MEASURE real_fsnotify_wake: delay=%s (backoff=3s configured_interval=%s)", delay, configuredInterval)
		if delay >= configuredInterval {
			t.Fatalf("real fsnotify wake delivery took %s, want < %s (well under 3s backoff)", delay, configuredInterval)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("second nudge did not wake poller out of 3s backoff within 2s")
	}

	// Stop the session and ensure the poller exits promptly once idle.
	_ = sp.Stop("worker-session")
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("cmdNudgePoll = %d, want 0; stderr=%s", code, stderr.String())
		}
	case <-time.After(15 * time.Second):
		t.Fatal("cmdNudgePoll did not exit after session stopped")
	}
}

// TestCmdNudgePollRefusedDeliveryDoesNotSelfWake proves that when due work is
// refused by the quiescence gate (rewriting state.json via
// recordNudgeDispatchSkips), the live queue watcher does not wake the poller
// back into an immediate retry loop. Two delivery attempts for already-due work
// must stay spaced by at least the configured poll interval.
func TestCmdNudgePollRefusedDeliveryDoesNotSelfWake(t *testing.T) {
	clearGCEnv(t)
	markNudgePollCityRunningForTest(t)
	disableManagedDoltRecoveryForTest(t)
	t.Setenv("GC_BEADS", "file")
	t.Setenv("GC_SESSION", "fake")

	cityDir := t.TempDir()
	writeNamedSessionCityTOML(t, cityDir)
	t.Setenv("GC_CITY", cityDir)

	baseStore, err := openCityStoreAt(cityDir)
	if err != nil {
		t.Fatalf("openCityStoreAt: %v", err)
	}
	created, err := baseStore.Create(beads.Bead{
		Title:  "Session: worker",
		Type:   session.BeadType,
		Status: "open",
		Labels: []string{session.LabelSession},
		Metadata: map[string]string{
			"session_name": "worker-session",
			"agent_name":   "worker",
			"template":     "worker",
			"state":        string(session.StateActive),
		},
	})
	if err != nil {
		t.Fatalf("store.Create session: %v", err)
	}

	fakeClk := newSyncFakeClock(time.Now().UTC())
	origClk := nudgePollClock
	nudgePollClock = fakeClk
	defer func() { nudgePollClock = origClk }()

	item := newQueuedNudgeWithOptions("worker", "wait for idle boundary", "session", fakeClk.Now().Add(-time.Minute), queuedNudgeOptions{
		SessionID: created.ID,
	})
	if err := enqueueQueuedNudgeWithStore(cityDir, beads.NudgesStore{Store: baseStore}, item); err != nil {
		t.Fatalf("enqueueQueuedNudgeWithStore: %v", err)
	}

	var storeReads atomic.Int64
	var tracking atomic.Bool
	origOpen := openNudgeWorkStore
	openNudgeWorkStore = func(storePath, cityPath string) (beads.Store, error) {
		st, err := origOpen(storePath, cityPath)
		if err != nil {
			return nil, err
		}
		return &countingBeadStore{
			Store: st,
			onCall: func(op string) {
				if !tracking.Load() {
					return
				}
				switch op {
				case "Get", "List", "ListOpen", "ListByLabel", "ListByAssignee", "ListByMetadata":
					storeReads.Add(1)
				}
			},
		}, nil
	}
	defer func() { openNudgeWorkStore = origOpen }()

	sp := runtime.NewFake()
	if err := sp.Start(context.Background(), "worker-session", runtime.Config{}); err != nil {
		t.Fatalf("sp.Start: %v", err)
	}
	_ = sp.SetMeta("worker-session", "GC_SESSION_ID", created.ID)
	// Keep LastActivity equal to fakeClk.Now() so pollerSessionIdleEnough
	// returns false immediately without blocking on WaitForIdle.
	sp.SetActivity("worker-session", fakeClk.Now())

	origBuild := buildSessionProviderByName
	buildSessionProviderByName = func(*config.City, string, config.SessionConfig, string, string) (runtime.Provider, error) {
		return sp, nil
	}
	defer func() { buildSessionProviderByName = origBuild }()

	const (
		configuredInterval = 80 * time.Millisecond
		quiescence         = 3 * time.Second
		observationWindow  = 260 * time.Millisecond // ~3.25 intervals
		runawayCap         = 25
	)

	var (
		mu           sync.Mutex
		attemptTimes []time.Time
		windowStart  time.Time
		stopping     atomic.Bool
	)
	stopPoller := func() {
		if stopping.CompareAndSwap(false, true) {
			_ = ackQueuedNudges(cityDir, []string{item.ID})
			_ = sp.Stop("worker-session")
		}
	}

	origObserve := nudgeObserveTarget
	nudgeObserveTarget = func(target nudgeTarget, store beads.Store, provider runtime.Provider) (worker.LiveObservation, error) {
		tracking.Store(true)
		if stopping.Load() {
			return worker.LiveObservation{Running: false}, nil
		}
		return origObserve(target, store, provider)
	}
	defer func() { nudgeObserveTarget = origObserve }()

	origDeliver := nudgePollDeliverQueued
	nudgePollDeliverQueued = func(target nudgeTarget, store, sessStore beads.Store, provider runtime.Provider, q time.Duration, obs worker.LiveObservation) (bool, error) {
		now := time.Now()
		mu.Lock()
		if windowStart.IsZero() {
			windowStart = now
		}
		attemptTimes = append(attemptTimes, now)
		count := len(attemptTimes)
		elapsed := now.Sub(windowStart)
		mu.Unlock()
		if count >= runawayCap || elapsed >= observationWindow {
			stopPoller()
			return false, nil
		}
		return origDeliver(target, store, sessStore, provider, q, obs)
	}
	defer func() { nudgePollDeliverQueued = origDeliver }()

	var stdout, stderr bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- cmdNudgePoll([]string{created.ID}, "worker-session", configuredInterval, quiescence, true, &stdout, &stderr)
	}()

	stopTimer := time.AfterFunc(3*time.Second, stopPoller)
	defer stopTimer.Stop()

	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("cmdNudgePoll = %d, want 0; stderr=%s", code, stderr.String())
		}
	case <-time.After(5 * time.Second):
		stopPoller()
		t.Fatal("cmdNudgePoll did not exit after test stop")
	}

	mu.Lock()
	times := append([]time.Time(nil), attemptTimes...)
	mu.Unlock()

	if len(times) < 2 {
		t.Fatalf("delivery attempts = %d, want at least 2 over %s to measure retry spacing", len(times), observationWindow)
	}
	minGap := times[1].Sub(times[0])
	for i := 2; i < len(times); i++ {
		if gap := times[i].Sub(times[i-1]); gap < minGap {
			minGap = gap
		}
	}
	t.Logf("MEASURE refused_delivery_pacing: attempts=%d store_reads=%d min_gap=%s configured_interval=%s",
		len(times), storeReads.Load(), minGap, configuredInterval)
	const maxExpectedAttempts = 5
	if len(times) > maxExpectedAttempts {
		t.Fatalf("refused delivery self-woke: attempts=%d store_reads=%d min_gap=%s over %s (want <= %d attempts spaced >= %s)",
			len(times), storeReads.Load(), minGap, observationWindow, maxExpectedAttempts, configuredInterval)
	}
	if minGap < configuredInterval {
		t.Fatalf("consecutive delivery attempts spaced by %s, want >= configured interval %s (attempts=%d)",
			minGap, configuredInterval, len(times))
	}
}

// TestCmdNudgePollExitsWhenSessionDiesUnderContinuousQueueTraffic proves that
// unrelated queue writes faster than the poll interval cannot suppress an idle
// poller's wall-clock liveness check and keep a dead session's poller alive.
func TestCmdNudgePollExitsWhenSessionDiesUnderContinuousQueueTraffic(t *testing.T) {
	clearGCEnv(t)
	markNudgePollCityRunningForTest(t)
	disableManagedDoltRecoveryForTest(t)
	t.Setenv("GC_BEADS", "file")
	t.Setenv("GC_SESSION", "fake")

	cityDir := t.TempDir()
	writeNamedSessionCityTOML(t, cityDir)
	t.Setenv("GC_CITY", cityDir)

	baseStore, err := openCityStoreAt(cityDir)
	if err != nil {
		t.Fatalf("openCityStoreAt: %v", err)
	}
	created, err := baseStore.Create(beads.Bead{
		Title:  "Session: worker-a",
		Type:   session.BeadType,
		Status: "open",
		Labels: []string{session.LabelSession},
		Metadata: map[string]string{
			"session_name": "worker-a-session",
			"agent_name":   "worker-a",
			"template":     "worker",
			"state":        string(session.StateActive),
		},
	})
	if err != nil {
		t.Fatalf("store.Create session: %v", err)
	}

	// Session A is already stopped; its queue is empty.
	sp := runtime.NewFake()
	origBuild := buildSessionProviderByName
	buildSessionProviderByName = func(*config.City, string, config.SessionConfig, string, string) (runtime.Provider, error) {
		return sp, nil
	}
	defer func() { buildSessionProviderByName = origBuild }()

	var observeCalls atomic.Int64
	origObserve := nudgeObserveTarget
	nudgeObserveTarget = func(target nudgeTarget, store beads.Store, provider runtime.Provider) (worker.LiveObservation, error) {
		observeCalls.Add(1)
		return origObserve(target, store, provider)
	}
	defer func() { nudgeObserveTarget = origObserve }()

	const (
		configuredInterval = 50 * time.Millisecond
		writeEvery         = 10 * time.Millisecond
		exitBound          = 1500 * time.Millisecond // 6x the 250ms (5*50ms) liveness window
	)

	// Second writer continuously rewrites the city's queue state file faster
	// than session A's configured poll interval.
	stopWriter := make(chan struct{})
	writerDone := make(chan struct{})
	var writes atomic.Int64
	go func() {
		defer close(writerDone)
		ticker := time.NewTicker(writeEvery)
		defer ticker.Stop()
		for {
			if err := recordNudgeDispatchSkips(cityDir, map[string]int64{"other-session": 1}); err == nil {
				writes.Add(1)
			}
			select {
			case <-stopWriter:
				return
			case <-ticker.C:
			}
		}
	}()
	stopTraffic := func() {
		select {
		case <-stopWriter:
		default:
			close(stopWriter)
		}
		<-writerDone
	}
	defer stopTraffic()

	var stdout, stderr bytes.Buffer
	start := time.Now()
	done := make(chan int, 1)
	go func() {
		done <- cmdNudgePoll([]string{created.ID}, "worker-a-session", configuredInterval, 0, true, &stdout, &stderr)
	}()

	select {
	case code := <-done:
		elapsed := time.Since(start)
		stopTraffic()
		if code != 0 {
			t.Fatalf("cmdNudgePoll = %d, want 0; stderr=%s", code, stderr.String())
		}
		t.Logf("MEASURE idle_liveness_under_traffic: exited_in=%s observes=%d queue_writes=%d interval=%s",
			elapsed, observeCalls.Load(), writes.Load(), configuredInterval)
		if observeCalls.Load() < 1 {
			t.Fatalf("observe calls = %d, want >= 1 before exit", observeCalls.Load())
		}
	case <-time.After(exitBound):
		elapsed := time.Since(start)
		w := writes.Load()
		o := observeCalls.Load()
		stopTraffic()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
		t.Fatalf("idle poller for stopped session did not exit within %s under continuous queue traffic (elapsed=%s observes=%d queue_writes=%d interval=%s)",
			exitBound, elapsed, o, w, configuredInterval)
	}
}

// TestCmdNudgePollQueueNotificationCutsShortFutureWorkWait verifies that while
// already-due retry waits ignore queue notifications, a wait for future-dated
// work is still cut short immediately when a due nudge arrives.
func TestCmdNudgePollQueueNotificationCutsShortFutureWorkWait(t *testing.T) {
	clearGCEnv(t)
	markNudgePollCityRunningForTest(t)
	disableManagedDoltRecoveryForTest(t)
	t.Setenv("GC_BEADS", "file")
	t.Setenv("GC_SESSION", "fake")

	cityDir := t.TempDir()
	writeNamedSessionCityTOML(t, cityDir)
	t.Setenv("GC_CITY", cityDir)

	baseStore, err := openCityStoreAt(cityDir)
	if err != nil {
		t.Fatalf("openCityStoreAt: %v", err)
	}
	created, err := baseStore.Create(beads.Bead{
		Title:  "Session: worker",
		Type:   session.BeadType,
		Status: "open",
		Labels: []string{session.LabelSession},
		Metadata: map[string]string{
			"session_name": "worker-session",
			"agent_name":   "worker",
			"template":     "worker",
			"state":        string(session.StateActive),
		},
	})
	if err != nil {
		t.Fatalf("store.Create session: %v", err)
	}

	sp := runtime.NewFake()
	if err := sp.Start(context.Background(), "worker-session", runtime.Config{}); err != nil {
		t.Fatalf("sp.Start: %v", err)
	}
	_ = sp.SetMeta("worker-session", "GC_SESSION_ID", created.ID)
	sp.SetActivity("worker-session", time.Now().Add(-time.Hour))

	origBuild := buildSessionProviderByName
	buildSessionProviderByName = func(*config.City, string, config.SessionConfig, string, string) (runtime.Provider, error) {
		return sp, nil
	}
	defer func() { buildSessionProviderByName = origBuild }()

	// Seed a future-dated nudge 4s out with a 5s poll interval so the poller
	// enters a multi-second wait for future work.
	futureItem := newQueuedNudgeWithOptions("worker", "later", "session", time.Now(), queuedNudgeOptions{
		SessionID: created.ID,
	})
	futureItem.DeliverAfter = time.Now().Add(4 * time.Second)
	if err := enqueueQueuedNudgeWithStore(cityDir, beads.NudgesStore{Store: baseStore}, futureItem); err != nil {
		t.Fatalf("enqueue future: %v", err)
	}

	var stopping atomic.Bool
	enteredFutureWait := make(chan time.Duration, 1)
	origWait := nudgePollWaitFunc
	nudgePollWaitFunc = func(waitDur time.Duration, wakeCh <-chan struct{}, fallbackInterval time.Duration, statePath string, prevSig nudgeQueueFileSig) bool {
		if stopping.Load() {
			return false
		}
		select {
		case enteredFutureWait <- waitDur:
		default:
		}
		return origWait(waitDur, wakeCh, fallbackInterval, statePath, prevSig)
	}
	defer func() { nudgePollWaitFunc = origWait }()

	deliveredCh := make(chan time.Time, 1)
	origDeliver := nudgePollDeliverQueued
	nudgePollDeliverQueued = func(target nudgeTarget, store, sessStore beads.Store, provider runtime.Provider, quiescence time.Duration, obs worker.LiveObservation) (bool, error) {
		delivered, err := origDeliver(target, store, sessStore, provider, quiescence, obs)
		if delivered {
			select {
			case deliveredCh <- time.Now():
			default:
			}
		}
		return delivered, err
	}
	defer func() { nudgePollDeliverQueued = origDeliver }()

	var stdout, stderr bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- cmdNudgePoll([]string{created.ID}, "worker-session", 5*time.Second, 0, true, &stdout, &stderr)
	}()

	select {
	case gotWait := <-enteredFutureWait:
		if gotWait < time.Second || gotWait > 4500*time.Millisecond {
			t.Fatalf("entered future wait = %s, want within [1s, 4.5s]", gotWait)
		}
	case <-time.After(5 * time.Second):
		stopping.Store(true)
		_ = ackQueuedNudges(cityDir, []string{futureItem.ID})
		_ = sp.Stop("worker-session")
		_ = recordNudgeDispatchSkips(cityDir, map[string]int64{"test-stop": 1})
		<-done
		t.Fatal("poller did not enter future-work wait within 5s")
	}

	enqueuedAt := time.Now()
	dueNow := newQueuedNudgeWithOptions("worker", "urgent-now", "session", time.Now().Add(-time.Second), queuedNudgeOptions{
		SessionID: created.ID,
	})
	if err := enqueueQueuedNudgeWithStore(cityDir, beads.NudgesStore{Store: baseStore}, dueNow); err != nil {
		t.Fatalf("enqueue dueNow: %v", err)
	}

	select {
	case deliveredAt := <-deliveredCh:
		if delay := deliveredAt.Sub(enqueuedAt); delay >= time.Second {
			t.Fatalf("due nudge during future-work wait took %s, want < 1s", delay)
		}
	case <-time.After(2 * time.Second):
		stopping.Store(true)
		_ = ackQueuedNudges(cityDir, []string{futureItem.ID, dueNow.ID})
		_ = sp.Stop("worker-session")
		_ = recordNudgeDispatchSkips(cityDir, map[string]int64{"test-stop": 1})
		<-done
		t.Fatal("due nudge did not wake poller out of 3s future-work wait within 2s")
	}

	// Clean up remaining future item, stop the session, and wake any active wait
	// so cmdNudgePoll exits immediately after its next idle tick.
	stopping.Store(true)
	_ = ackQueuedNudges(cityDir, []string{futureItem.ID})
	_ = sp.Stop("worker-session")
	_ = recordNudgeDispatchSkips(cityDir, map[string]int64{"test-stop": 1})
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("cmdNudgePoll = %d, want 0; stderr=%s", code, stderr.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cmdNudgePoll did not exit after stop")
	}
}

// TestForwardNudgeQueueWatchEventsSignalsOnError verifies watcher errors (such
// as inotify queue overflow) trigger a wake rather than being silently dropped.
func TestForwardNudgeQueueWatchEventsSignalsOnError(t *testing.T) {
	errCh := make(chan error, 1)
	wakeCh := make(chan struct{}, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		forwardNudgeQueueWatchEvents(nil, errCh, "queue.lock", "wake.sock", wakeCh)
	}()

	errCh <- errors.New("simulated watcher overflow")
	select {
	case <-wakeCh:
	case <-time.After(time.Second):
		t.Fatal("watcher error did not trigger wakeCh")
	}
	close(errCh)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("forwardNudgeQueueWatchEvents did not exit when errCh closed")
	}
}

// TestWaitNudgePollSleepStatFallbackRunsWithNonNilWakeCh proves that a non-nil
// wakeCh that misses notifications does not disable periodic stat fallback
// during a backed-off sleep.
func TestWaitNudgePollSleepStatFallbackRunsWithNonNilWakeCh(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "state.json")
	if err := os.WriteFile(statePath, []byte(`{"pending":[]}`), 0o600); err != nil {
		t.Fatalf("write initial state: %v", err)
	}
	prevSig := nudgeQueueFileSignature(statePath)
	silentWakeCh := make(chan struct{}, 1)

	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		timer := time.NewTimer(25 * time.Millisecond)
		defer timer.Stop()
		<-timer.C
		tmp := filepath.Join(dir, "state.json.tmp")
		_ = os.WriteFile(tmp, []byte(`{"pending":[{"id":"1"}]}`), 0o600)
		_ = os.Rename(tmp, statePath)
	}()
	defer func() { <-writerDone }()

	start := time.Now()
	woke := waitNudgePollSleep(5*time.Second, silentWakeCh, 30*time.Millisecond, statePath, prevSig)
	elapsed := time.Since(start)
	if !woke {
		t.Fatalf("waitNudgePollSleep returned woke=false after %s, want true via stat fallback", elapsed)
	}
	if elapsed >= time.Second {
		t.Fatalf("stat fallback with non-nil wakeCh took %s, want < 1s (well under 5s wait)", elapsed)
	}
}

// TestWaitNudgePollSleepCatchesWriteBeforeSleepEntry proves that a queue write
// occurring between pre-read signature capture and sleep entry wakes
// immediately even when no fsnotify watcher is active.
func TestWaitNudgePollSleepCatchesWriteBeforeSleepEntry(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "state.json")
	if err := os.WriteFile(statePath, []byte(`{"pending":[]}`), 0o600); err != nil {
		t.Fatalf("write initial state: %v", err)
	}
	prevSig := nudgeQueueFileSignature(statePath)

	// Atomic replacement after signature capture, before waitNudgePollSleep starts.
	tmp := filepath.Join(dir, "state.json.tmp")
	if err := os.WriteFile(tmp, []byte(`{"pending":[{"id":"1"}]}`), 0o600); err != nil {
		t.Fatalf("write tmp: %v", err)
	}
	if err := os.Rename(tmp, statePath); err != nil {
		t.Fatalf("rename: %v", err)
	}

	start := time.Now()
	woke := waitNudgePollSleep(5*time.Second, nil, 50*time.Millisecond, statePath, prevSig)
	elapsed := time.Since(start)
	if !woke {
		t.Fatal("waitNudgePollSleep returned woke=false, want true for write before sleep entry")
	}
	if elapsed >= 500*time.Millisecond {
		t.Fatalf("pre-sleep write wake took %s, want immediate return", elapsed)
	}
}

// TestCmdNudgePollFutureDeadlineAccountsForObservationTime proves that after
// an idle runtime observation, a future nudge's remaining sleep is recomputed
// against the post-observation clock rather than adding observation time on top.
func TestCmdNudgePollFutureDeadlineAccountsForObservationTime(t *testing.T) {
	clearGCEnv(t)
	markNudgePollCityRunningForTest(t)
	disableManagedDoltRecoveryForTest(t)
	t.Setenv("GC_BEADS", "file")
	t.Setenv("GC_SESSION", "fake")

	cityDir := t.TempDir()
	writeNamedSessionCityTOML(t, cityDir)
	t.Setenv("GC_CITY", cityDir)

	baseStore, err := openCityStoreAt(cityDir)
	if err != nil {
		t.Fatalf("openCityStoreAt: %v", err)
	}
	created, err := baseStore.Create(beads.Bead{
		Title:  "Session: worker",
		Type:   session.BeadType,
		Status: "open",
		Labels: []string{session.LabelSession},
		Metadata: map[string]string{
			"session_name": "worker-session",
			"agent_name":   "worker",
			"template":     "worker",
			"state":        string(session.StateActive),
		},
	})
	if err != nil {
		t.Fatalf("store.Create session: %v", err)
	}

	t0 := time.Date(2026, 12, 15, 8, 0, 0, 0, time.UTC)
	fakeClk := newSyncFakeClock(t0)
	origClk := nudgePollClock
	nudgePollClock = fakeClk
	defer func() { nudgePollClock = origClk }()

	sp := runtime.NewFake()
	if err := sp.Start(context.Background(), "worker-session", runtime.Config{}); err != nil {
		t.Fatalf("sp.Start: %v", err)
	}
	_ = sp.SetMeta("worker-session", "GC_SESSION_ID", created.ID)
	sp.SetActivity("worker-session", t0.Add(-time.Hour))

	origBuild := buildSessionProviderByName
	buildSessionProviderByName = func(*config.City, string, config.SessionConfig, string, string) (runtime.Provider, error) {
		return sp, nil
	}
	defer func() { buildSessionProviderByName = origBuild }()

	// Seed a future nudge due at t0 + 55s (5s after the 5th idle tick at 50s,
	// with interval=10s -> idle observe happens at t0 + 50s while nudge is 5s out).
	futureItem := newQueuedNudgeWithOptions("worker", "future-after-observe", "session", t0, queuedNudgeOptions{
		SessionID: created.ID,
	})
	futureItem.DeliverAfter = t0.Add(55 * time.Second)
	if err := enqueueQueuedNudgeWithStore(cityDir, beads.NudgesStore{Store: baseStore}, futureItem); err != nil {
		t.Fatalf("enqueue future: %v", err)
	}

	var postObserveSleep time.Duration
	var idleObserves int
	origObserve := nudgeObserveTarget
	nudgeObserveTarget = func(target nudgeTarget, store beads.Store, provider runtime.Provider) (worker.LiveObservation, error) {
		if store == nil {
			idleObserves++
			if idleObserves == 1 {
				// Simulate a 3s runtime observation when the nudge is 5s away.
				fakeClk.Advance(3 * time.Second)
				return origObserve(target, store, provider)
			}
			// After delivery finishes and queue empties, stop so poller exits.
			_ = sp.Stop("worker-session")
		}
		return origObserve(target, store, provider)
	}
	defer func() { nudgeObserveTarget = origObserve }()

	origWait := nudgePollWaitFunc
	nudgePollWaitFunc = func(waitDur time.Duration, _ <-chan struct{}, _ time.Duration, _ string, _ nudgeQueueFileSig) bool {
		if idleObserves == 1 && postObserveSleep == 0 {
			postObserveSleep = waitDur
		}
		fakeClk.Advance(waitDur)
		return false
	}
	defer func() { nudgePollWaitFunc = origWait }()

	var stdout, stderr bytes.Buffer
	code := cmdNudgePoll([]string{created.ID}, "worker-session", 10*time.Second, 0, true, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("cmdNudgePoll = %d, want 0; stderr=%s", code, stderr.String())
	}
	if postObserveSleep != 2*time.Second {
		t.Fatalf("post-observation sleep for 5s future deadline after 3s observe = %s, want 2s", postObserveSleep)
	}
	if calls := sp.CountCalls("Nudge", "worker-session"); calls != 1 {
		t.Fatalf("Nudge calls = %d, want 1", calls)
	}

	// Also verify the unit boundary when observation overruns the deadline.
	if got := nudgePollIdleSleepDuration(10*time.Second, t0.Add(5*time.Second), t0.Add(6*time.Second)); got != 0 {
		t.Fatalf("nudgePollIdleSleepDuration after deadline overrun = %s, want 0", got)
	}
}

// TestWorkerObserveNudgeTargetRoutesLiveLegacyACPProcessAfterConfigSwitchToTmux
// verifies that workerObserveNudgeTarget reuses Manager.transportForInfo live
// transport detection for a running ACP process carrying legacy MCP metadata
// without stored transport after configuration has switched to tmux.
func TestWorkerObserveNudgeTargetRoutesLiveLegacyACPProcessAfterConfigSwitchToTmux(t *testing.T) {
	store := beads.NewMemStore()
	defaultSP, acpSP := runtime.NewFake(), runtime.NewFake()
	autoSP := sessionauto.New(defaultSP, acpSP)

	const sessName = "worker-legacy-acp"
	acpActivity := time.Date(2026, 12, 15, 7, 30, 0, 0, time.UTC)
	if err := acpSP.Start(context.Background(), sessName, runtime.Config{}); err != nil {
		t.Fatalf("acpSP.Start: %v", err)
	}
	acpSP.SetAttached(sessName, true)
	acpSP.SetActivity(sessName, acpActivity)

	created, err := store.Create(beads.Bead{
		Title:  "Session: worker",
		Type:   session.BeadType,
		Status: "open",
		Labels: []string{session.LabelSession},
		Metadata: map[string]string{
			"session_name":                        sessName,
			"agent_name":                          "worker",
			"template":                            "worker",
			"provider":                            "claude",
			"state":                               string(session.StateActive),
			session.MCPIdentityMetadataKey:        "worker",
			session.MCPServersSnapshotMetadataKey: "[]",
		},
	})
	if err != nil {
		t.Fatalf("store.Create: %v", err)
	}
	_ = acpSP.SetMeta(sessName, "GC_SESSION_ID", created.ID)

	// Config switched to tmux (non-ACP) and autoSP has NOT been pre-routed yet.
	cfg := &config.City{
		Agents: []config.Agent{{
			Name:     "worker",
			Provider: "claude",
			Session:  "tmux",
		}},
	}
	target := nudgeTarget{
		cfg:         cfg,
		agent:       config.Agent{Name: "worker", Provider: "claude", Session: "tmux"},
		sessionID:   created.ID,
		sessionName: sessName,
	}

	obs, err := workerObserveNudgeTarget(target, store, autoSP)
	if err != nil {
		t.Fatalf("workerObserveNudgeTarget: %v", err)
	}
	if !obs.Running || !obs.Attached {
		t.Fatalf("obs = %+v, want Running=true Attached=true via live ACP backend", obs)
	}
	if obs.LastActivity == nil || !obs.LastActivity.Equal(acpActivity) {
		t.Fatalf("obs.LastActivity = %v, want %v from ACP backend", obs.LastActivity, acpActivity)
	}

	// Subsequent delivery through the same autoSP must also hit acpSP, not defaultSP.
	if err := autoSP.Nudge(sessName, runtime.TextContent("hello acp")); err != nil {
		t.Fatalf("autoSP.Nudge: %v", err)
	}
	if got := acpSP.CountCalls("Nudge", sessName); got != 1 {
		t.Fatalf("acpSP Nudge calls = %d, want 1", got)
	}
	if got := defaultSP.CountCalls("Nudge", sessName); got != 0 {
		t.Fatalf("defaultSP Nudge calls = %d, want 0", got)
	}
}
