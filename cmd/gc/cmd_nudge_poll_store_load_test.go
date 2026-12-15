package main

import (
	"bytes"
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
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
	nudgePollWaitFunc = func(waitDur time.Duration, _ <-chan struct{}, _ time.Duration, _ string) bool {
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
	nudgePollWaitFunc = func(waitDur time.Duration, wakeCh <-chan struct{}, fallbackInterval time.Duration, statePath string) bool {
		select {
		case enteredBackoffSleep <- waitDur:
		default:
		}
		return origWait(waitDur, wakeCh, fallbackInterval, statePath)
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
