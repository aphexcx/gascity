package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/runtime"
)

// retentionLaneDispatchBound is how long order dispatch may take while a
// retention pass is blocked: the ticket's "inside two seconds".
const retentionLaneDispatchBound = 2 * time.Second

// retentionLaneWait bounds every other wait in these tests. Nothing here
// sleeps; each wait is on a channel and fails the test when the bound passes.
const retentionLaneWait = 5 * time.Second

// retentionLaneStore is the stand-in store of the retention lane's tests: a
// MemStore that counts the pass's two kinds of store call — the closed
// order-tracking list and the delete — and can hold either on a gate the test
// owns. The embedded field is the Store interface, not *MemStore, so no MemStore
// capability (a Handles provider, a page bound) leaks past the counters.
type retentionLaneStore struct {
	beads.Store

	closedLists atomic.Int32
	deletes     atomic.Int32

	mu sync.Mutex
	// listGate and deleteGate, when set, hold the next closed list or delete
	// until the test closes them.
	listGate   chan struct{}
	deleteGate chan struct{}
	// listEntered and deleteEntered receive once per call that reached its gate.
	listEntered   chan struct{}
	deleteEntered chan struct{}
	// onDeleted runs after each completed delete with the running count.
	onDeleted func(n int)
	// events records the order of the calls that matter to a test.
	events []string
}

func newRetentionLaneStore(seed []beads.Bead, deps []beads.Dep) *retentionLaneStore {
	return &retentionLaneStore{
		Store:         beads.NewMemStoreFrom(1000, seed, deps),
		listEntered:   make(chan struct{}, 16),
		deleteEntered: make(chan struct{}, 256),
	}
}

func isClosedOrderTrackingList(query beads.ListQuery) bool {
	return query.Status == "closed" && query.Label == labelOrderTracking
}

func (s *retentionLaneStore) record(event string) {
	s.mu.Lock()
	s.events = append(s.events, event)
	s.mu.Unlock()
}

func (s *retentionLaneStore) recorded() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.events...)
}

func (s *retentionLaneStore) holdLists() chan struct{} {
	gate := make(chan struct{})
	s.mu.Lock()
	s.listGate = gate
	s.mu.Unlock()
	return gate
}

func (s *retentionLaneStore) holdDeletes() chan struct{} {
	gate := make(chan struct{})
	s.mu.Lock()
	s.deleteGate = gate
	s.mu.Unlock()
	return gate
}

func (s *retentionLaneStore) List(query beads.ListQuery) ([]beads.Bead, error) {
	if !isClosedOrderTrackingList(query) {
		return s.Store.List(query)
	}
	s.closedLists.Add(1)
	s.mu.Lock()
	gate := s.listGate
	s.mu.Unlock()
	if gate != nil {
		s.listEntered <- struct{}{}
		<-gate
	}
	return s.Store.List(query)
}

func (s *retentionLaneStore) Delete(id string) error {
	s.mu.Lock()
	gate := s.deleteGate
	s.mu.Unlock()
	if gate != nil {
		s.deleteEntered <- struct{}{}
		<-gate
	}
	err := s.Store.Delete(id)
	if err == nil {
		n := int(s.deletes.Add(1))
		s.record("delete-returned:" + id)
		if s.onDeleted != nil {
			s.onDeleted(n)
		}
	}
	return err
}

// retentionLaneSeed returns one order's closed tracking records: the
// keep-ten floor plus eligible older ones, every record eight days closed
// (past the seven-day default). The eligible records are the oldest, so they
// are the ones a pass deletes; their ids sort first ("<order>-00" ...).
func retentionLaneSeed(order string, now time.Time, eligible int) []beads.Bead {
	total := minClosedOrderTrackingRetained + eligible
	seed := make([]beads.Bead, 0, total)
	for i := range total {
		seed = append(seed, beads.Bead{
			ID:        fmt.Sprintf("%s-%02d", order, i),
			Title:     "order:" + order,
			Status:    "closed",
			Type:      "task",
			CreatedAt: now.Add(-8*24*time.Hour + time.Duration(i)*time.Minute),
			Labels:    []string{"order-run:" + order, labelOrderTracking},
			Ephemeral: true,
		})
	}
	return seed
}

// retentionLaneNoFSPressure reads FS pressure as low, so a test's pass never
// depends on the host's IO pressure, which the lane reads from /proc on Linux.
func retentionLaneNoFSPressure(io.Writer) (fsPressureStatus, bool) {
	return fsPressureStatus{Threshold: defaultFSPressureThreshold}, true
}

// retentionLaneRuntime is a runtime built by hand around store, with a zero
// retention stamp, low FS pressure and a stand-in order dispatcher.
func retentionLaneRuntime(store beads.Store, od orderDispatcher, stderr io.Writer) *CityRuntime {
	cr := &CityRuntime{
		cityName:                  "test-city",
		cfg:                       &config.City{Workspace: config.Workspace{Name: "test-city"}},
		standaloneCityStore:       store,
		od:                        od,
		stdout:                    io.Discard,
		stderr:                    stderr,
		logPrefix:                 "gc test",
		wispIndexMigrationApplied: true,
	}
	cr.orderTrackingRetention.fsPressure = retentionLaneNoFSPressure
	return cr
}

// waitFor fails the test unless ch receives inside bound.
func waitFor(t *testing.T, ch <-chan struct{}, bound time.Duration, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(bound):
		t.Fatalf("%s: not inside %s", what, bound)
	}
}

// TestRetentionLane_TheLoopDoesNotRunThePass is test 1: order dispatch, the
// tick's call, lists and deletes no closed order-tracking record even when the
// retention stamp is zero and records are eligible.
func TestRetentionLane_TheLoopDoesNotRunThePass(t *testing.T) {
	now := time.Now()
	store := newRetentionLaneStore(retentionLaneSeed("loop", now, 2), nil)
	od := &recordingOrderDispatcher{}
	cr := retentionLaneRuntime(store, od, io.Discard)

	cr.dispatchOrders(context.Background(), "")

	if got := store.closedLists.Load(); got != 0 {
		t.Errorf("closed order-tracking lists during dispatchOrders = %d, want 0", got)
	}
	if got := store.deletes.Load(); got != 0 {
		t.Errorf("deletes during dispatchOrders = %d, want 0", got)
	}
	if !od.called.Load() {
		t.Error("the stand-in dispatcher was not called")
	}
	for _, id := range []string{"loop-00", "loop-01"} {
		if _, err := store.Get(id); err != nil {
			t.Errorf("%s: %v, want it still present", id, err)
		}
	}
}

// TestRetentionLane_DispatchDoesNotWaitOnASlowList is test 2's first case: the
// closed list blocks, and dispatchOrders still returns with the dispatcher
// called inside two seconds.
func TestRetentionLane_DispatchDoesNotWaitOnASlowList(t *testing.T) {
	store := newRetentionLaneStore(retentionLaneSeed("slow", time.Now(), 2), nil)
	gate := store.holdLists()
	assertDispatchReturnsWhileRetentionBlocks(t, store, gate)
}

// TestRetentionLane_DispatchDoesNotWaitOnASlowDelete is test 2's second case:
// the delete blocks.
func TestRetentionLane_DispatchDoesNotWaitOnASlowDelete(t *testing.T) {
	store := newRetentionLaneStore(retentionLaneSeed("slow", time.Now(), 2), nil)
	gate := store.holdDeletes()
	assertDispatchReturnsWhileRetentionBlocks(t, store, gate)
}

func assertDispatchReturnsWhileRetentionBlocks(t *testing.T, store *retentionLaneStore, gate chan struct{}) {
	t.Helper()
	od := &recordingOrderDispatcher{}
	cr := retentionLaneRuntime(store, od, io.Discard)
	released := false
	release := func() {
		if !released {
			released = true
			close(gate)
		}
	}
	defer release()

	returned := make(chan struct{})
	go func() {
		defer close(returned)
		cr.dispatchOrders(context.Background(), "")
	}()
	select {
	case <-returned:
	case <-time.After(retentionLaneDispatchBound):
		release()
		<-returned
		t.Fatalf("dispatchOrders did not return inside %s while a retention store call was blocked (closed lists=%d, deletes=%d)",
			retentionLaneDispatchBound, store.closedLists.Load(), store.deletes.Load())
	}
	if !od.called.Load() {
		t.Fatal("the stand-in dispatcher was not called")
	}
}

// newRetentionLaneCity builds a runtime run() can drive, as
// TestCityRuntimeRunDispatchesOrdersBeforeStartupReconcile does, with store as
// the controller's city store, low FS pressure and a stand-in order dispatcher.
// started closes when the city reports started.
func newRetentionLaneCity(t *testing.T, store beads.Store) (cr *CityRuntime, started chan struct{}) {
	t.Helper()
	cityPath := t.TempDir()
	tomlPath := filepath.Join(cityPath, "city.toml")
	writeCityRuntimeConfig(t, tomlPath, "fake")
	cfg, err := config.Load(osFS{}, tomlPath)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	sp := runtime.NewFake()
	started = make(chan struct{})
	cr = newTestCityRuntime(t, CityRuntimeParams{
		CityPath: cityPath,
		CityName: "test-city",
		TomlPath: tomlPath,
		Cfg:      cfg,
		SP:       sp,
		BuildFn: func(*config.City, runtime.Provider, beads.Store) DesiredStateResult {
			return DesiredStateResult{State: map[string]TemplateParams{}}
		},
		Dops:      newDrainOps(sp),
		Rec:       events.Discard,
		OnStarted: func() { close(started) },
		Stdout:    io.Discard,
		Stderr:    io.Discard,
	})
	cr.od = &recordingOrderDispatcher{}
	cs := newControllerState(context.Background(), cfg, sp, events.NewFake(), "test-city", cityPath)
	cs.cityBeadStore = store
	cr.setControllerState(cs)
	cr.orderTrackingRetention.fsPressure = retentionLaneNoFSPressure
	return cr, started
}

// TestRetentionLane_TheCityReportsStartedWhileTheListBlocks is test 3: run()
// with the closed list blocked reports the city started inside the bound.
func TestRetentionLane_TheCityReportsStartedWhileTheListBlocks(t *testing.T) {
	store := newRetentionLaneStore(retentionLaneSeed("boot", time.Now(), 2), nil)
	cr, started := newRetentionLaneCity(t, store)
	gate := store.holdLists()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ran := make(chan struct{})
	go func() {
		defer close(ran)
		cr.run(ctx)
	}()
	defer func() {
		cancel()
		close(gate)
		select {
		case <-ran:
		case <-time.After(retentionLaneWait):
			t.Errorf("run did not return inside %s after cancel and release", retentionLaneWait)
		}
	}()

	select {
	case <-started:
	case <-time.After(retentionLaneWait):
		t.Fatalf("the city did not report started inside %s while the closed order-tracking list was blocked (closed lists=%d)",
			retentionLaneWait, store.closedLists.Load())
	}
	// The pass still runs: after the city is ready, off the loop.
	waitFor(t, store.listEntered, retentionLaneWait, "the retention pass's closed list after the city started")
}

// TestRetentionLane_DispatchDoesNotWaitOnABlockedPass is test 2 with a pass
// started first: while that pass is blocked in its list, or in a delete,
// dispatchOrders returns with the dispatcher called inside two seconds.
func TestRetentionLane_DispatchDoesNotWaitOnABlockedPass(t *testing.T) {
	for _, tc := range []struct {
		name    string
		hold    func(*retentionLaneStore) chan struct{}
		entered func(*retentionLaneStore) chan struct{}
	}{
		{"list", (*retentionLaneStore).holdLists, func(s *retentionLaneStore) chan struct{} { return s.listEntered }},
		{"delete", (*retentionLaneStore).holdDeletes, func(s *retentionLaneStore) chan struct{} { return s.deleteEntered }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now()
			store := newRetentionLaneStore(retentionLaneSeed("held", now, 2), nil)
			od := &recordingOrderDispatcher{}
			cr := retentionLaneRuntime(store, od, io.Discard)
			gate := tc.hold(store)

			passDone := make(chan struct{})
			go func() {
				defer close(passDone)
				cr.runOrderTrackingRetentionWatchdog(context.Background(), now)
			}()
			defer func() {
				close(gate)
				waitFor(t, passDone, retentionLaneWait, "the blocked pass ending after release")
			}()
			waitFor(t, tc.entered(store), retentionLaneWait, "the pass blocking in its "+tc.name)

			returned := make(chan struct{})
			go func() {
				defer close(returned)
				cr.dispatchOrders(context.Background(), "")
			}()
			waitFor(t, returned, retentionLaneDispatchBound, "dispatchOrders returning while the pass is blocked in its "+tc.name)
			if !od.called.Load() {
				t.Fatal("the stand-in dispatcher was not called")
			}
		})
	}
}

// retentionLaneDeps links each record to a closed anchor bead, so a test can
// see that a record a pass left behind still has its links.
func retentionLaneDeps(seed []beads.Bead) []beads.Dep {
	deps := make([]beads.Dep, 0, len(seed))
	for _, b := range seed {
		deps = append(deps, beads.Dep{IssueID: b.ID, DependsOnID: "anchor", Type: "relates-to"})
	}
	return deps
}

func retentionLaneAnchor(now time.Time) beads.Bead {
	return beads.Bead{ID: "anchor", Title: "anchor", Status: "closed", Type: "task", CreatedAt: now.Add(-30 * 24 * time.Hour)}
}

// retentionLanePassLine matches the one line a pass that reached the stores
// ends with.
var retentionLanePassLine = regexp.MustCompile(`(?m)^gc test: order-tracking retention watchdog: pass took=\S+ list=\S+ deleted=(\d+) cut=(none|budget|stopped)$`)

// passLines returns the deleted= and cut= of every pass line in out.
func passLines(out string) [][2]string {
	var lines [][2]string
	for _, m := range retentionLanePassLine.FindAllStringSubmatch(out, -1) {
		lines = append(lines, [2]string{m[1], m[2]})
	}
	return lines
}

// TestRetentionLane_ACutPassResumes is test 4: a pass the budget ends after K
// deletes returns with exactly K deleted, the newest ten untouched and every
// record left with its links, and says cut=budget; the next pass deletes the
// rest. A stop instead of the budget reads cut=stopped.
func TestRetentionLane_ACutPassResumes(t *testing.T) {
	const eligible, k = 6, 2
	for _, tc := range []struct {
		name    string
		wantCut string
	}{
		{"budget", orderTrackingRetentionCutBudget},
		{"stopped", orderTrackingRetentionCutStopped},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now()
			seed := retentionLaneSeed("cut", now, eligible)
			deps := retentionLaneDeps(seed)
			store := newRetentionLaneStore(append(append([]beads.Bead(nil), seed...), retentionLaneAnchor(now)), deps)
			var stderr bytes.Buffer
			cr := retentionLaneRuntime(store, nil, &stderr)

			var budgets []time.Duration
			var spend func()
			cr.orderTrackingRetention.armBudget = func(d time.Duration, f func()) func() bool {
				budgets = append(budgets, d)
				spend = f
				return func() bool { return true }
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			store.onDeleted = func(n int) {
				if n != k {
					return
				}
				if tc.wantCut == orderTrackingRetentionCutBudget {
					spend()
				} else {
					cancel()
				}
			}

			cr.runOrderTrackingRetentionWatchdog(ctx, now)

			if got := store.deletes.Load(); got != k {
				t.Fatalf("first pass deleted %d, want exactly %d", got, k)
			}
			if got := passLines(stderr.String()); len(got) != 1 || got[0] != [2]string{fmt.Sprint(k), tc.wantCut} {
				t.Fatalf("first pass lines = %v, want one with deleted=%d cut=%s; stderr:\n%s", got, k, tc.wantCut, stderr.String())
			}
			assertRetentionLaneRecordsIntact(t, store, seed, eligible)

			// The next pass, one interval on, under a context that is not ending.
			stderr.Reset()
			cr.runOrderTrackingRetentionWatchdog(context.Background(), now.Add(orderTrackingRetentionWatchdogInterval))
			if got := store.deletes.Load(); got != eligible {
				t.Fatalf("after the next pass deleted = %d, want all %d eligible", got, eligible)
			}
			if got := passLines(stderr.String()); len(got) != 1 || got[0] != [2]string{fmt.Sprint(eligible - k), orderTrackingRetentionCutNone} {
				t.Fatalf("next pass lines = %v, want one with deleted=%d cut=none; stderr:\n%s", got, eligible-k, stderr.String())
			}
			assertRetentionLaneRecordsIntact(t, store, seed, eligible)
			if len(budgets) != 2 {
				t.Fatalf("budgets armed = %d, want one per pass", len(budgets))
			}
			for _, d := range budgets {
				if d != orderTrackingRetentionPassBudget {
					t.Fatalf("budget armed = %s, want %s", d, orderTrackingRetentionPassBudget)
				}
			}
			if orderTrackingRetentionPassBudget != 10*time.Minute {
				t.Fatalf("orderTrackingRetentionPassBudget = %s, want the ruled ten minutes", orderTrackingRetentionPassBudget)
			}
		})
	}
}

// assertRetentionLaneRecordsIntact checks that the newest ten records are all
// present and that every record still present keeps its link to the anchor.
func assertRetentionLaneRecordsIntact(t *testing.T, store *retentionLaneStore, seed []beads.Bead, eligible int) {
	t.Helper()
	for i, b := range seed {
		_, err := store.Get(b.ID)
		if errors.Is(err, beads.ErrNotFound) {
			if i >= eligible {
				t.Fatalf("%s, one of the newest ten, was deleted", b.ID)
			}
			continue
		}
		if err != nil {
			t.Fatalf("Get(%s): %v", b.ID, err)
		}
		deps, err := store.DepList(b.ID, "down")
		if err != nil {
			t.Fatalf("DepList(%s): %v", b.ID, err)
		}
		if len(deps) != 1 || deps[0].DependsOnID != "anchor" {
			t.Fatalf("%s is left with links %v, want its link to anchor", b.ID, deps)
		}
	}
}

// TestRetentionLane_NoOverlap is test 5: a pass asked for while one is blocked
// starts no second list, returns at once and leaves the stamp alone.
func TestRetentionLane_NoOverlap(t *testing.T) {
	now := time.Now()
	store := newRetentionLaneStore(retentionLaneSeed("overlap", now, 2), nil)
	cr := retentionLaneRuntime(store, nil, io.Discard)
	gate := store.holdLists()

	first := make(chan struct{})
	go func() {
		defer close(first)
		cr.runOrderTrackingRetentionWatchdog(context.Background(), now)
	}()
	waitFor(t, store.listEntered, retentionLaneWait, "the first pass blocking in its list")

	second := make(chan struct{})
	go func() {
		defer close(second)
		// Due by its own clock: only the overlap guard can turn it away.
		cr.runOrderTrackingRetentionWatchdog(context.Background(), now.Add(2*orderTrackingRetentionWatchdogInterval))
	}()
	waitFor(t, second, retentionLaneWait, "the second pass returning while the first is blocked")
	if got := store.closedLists.Load(); got != 1 {
		t.Fatalf("closed lists = %d, want 1 (the second pass must start none)", got)
	}

	close(gate)
	waitFor(t, first, retentionLaneWait, "the first pass ending after release")
	if got := store.deletes.Load(); got != 2 {
		t.Fatalf("deleted = %d, want the first pass's 2", got)
	}
	if !cr.orderTrackingRetention.last.Equal(now) {
		t.Fatalf("stamp = %v, want the first pass's %v", cr.orderTrackingRetention.last, now)
	}
}

// retentionFailingListStore fails every closed order-tracking list.
type retentionFailingListStore struct {
	*retentionLaneStore
}

func (s retentionFailingListStore) List(query beads.ListQuery) ([]beads.Bead, error) {
	if isClosedOrderTrackingList(query) {
		s.closedLists.Add(1)
		return nil, errors.New("list boom")
	}
	return s.retentionLaneStore.List(query)
}

// TestRetentionLane_AFailedListAndTheCadence is test 6: a pass whose list fails
// writes the error line once and the pass line once; polls inside the interval
// start no pass and write nothing; the next pass starts one interval after the
// failed one began.
func TestRetentionLane_AFailedListAndTheCadence(t *testing.T) {
	now := time.Now()
	store := retentionFailingListStore{newRetentionLaneStore(retentionLaneSeed("fail", now, 2), nil)}
	var stderr bytes.Buffer
	cr := retentionLaneRuntime(store, nil, &stderr)

	cr.runOrderTrackingRetentionWatchdog(context.Background(), now)
	out := stderr.String()
	if got := strings.Count(out, "list boom"); got != 1 {
		t.Fatalf("error lines = %d, want 1; stderr:\n%s", got, out)
	}
	if !strings.Contains(out, "gc test: order-tracking retention watchdog: pruning closed order-tracking") {
		t.Fatalf("stderr = %q, want the unchanged error line", out)
	}
	if got := passLines(out); len(got) != 1 || got[0] != [2]string{"0", orderTrackingRetentionCutNone} {
		t.Fatalf("pass lines = %v, want one with deleted=0 cut=none; stderr:\n%s", got, out)
	}

	for poll := time.Minute; poll < orderTrackingRetentionWatchdogInterval; poll += time.Minute {
		cr.runOrderTrackingRetentionWatchdog(context.Background(), now.Add(poll))
	}
	if got := store.closedLists.Load(); got != 1 {
		t.Fatalf("closed lists after the polls inside the interval = %d, want 1", got)
	}
	if stderr.String() != out {
		t.Fatalf("the polls inside the interval wrote %q", strings.TrimPrefix(stderr.String(), out))
	}

	cr.runOrderTrackingRetentionWatchdog(context.Background(), now.Add(orderTrackingRetentionWatchdogInterval))
	if got := store.closedLists.Load(); got != 2 {
		t.Fatalf("closed lists one interval after the failed pass began = %d, want 2", got)
	}
}

// retentionCutListStore fails its closed list with an error of its own while
// the pass's context ends during the call.
type retentionCutListStore struct {
	*retentionLaneStore
	cancel context.CancelFunc
}

func (s retentionCutListStore) List(query beads.ListQuery) ([]beads.Bead, error) {
	if isClosedOrderTrackingList(query) {
		s.closedLists.Add(1)
		s.cancel()
		return nil, errors.New("list io boom")
	}
	return s.retentionLaneStore.List(query)
}

// TestRetentionLane_AListErrorAtTheCutIsReported: a list that fails on its own
// in the same moment the pass is stopped still writes its error line, beside
// the pass line's cut=stopped.
func TestRetentionLane_AListErrorAtTheCutIsReported(t *testing.T) {
	now := time.Now()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store := retentionCutListStore{newRetentionLaneStore(retentionLaneSeed("cutfail", now, 2), nil), cancel}
	var stderr bytes.Buffer
	cr := retentionLaneRuntime(store, nil, &stderr)

	cr.runOrderTrackingRetentionWatchdog(ctx, now)

	out := stderr.String()
	if got := strings.Count(out, "list io boom"); got != 1 {
		t.Fatalf("error lines = %d, want the list's own error once; stderr:\n%s", got, out)
	}
	if got := passLines(out); len(got) != 1 || got[0] != [2]string{"0", orderTrackingRetentionCutStopped} {
		t.Fatalf("pass lines = %v, want one with deleted=0 cut=stopped; stderr:\n%s", got, out)
	}
}

// TestRetentionLane_ThePassLine is test 7: a pass that deletes two records
// writes the old pruned line unchanged and one pass line with deleted=2 and
// cut=none; a pass that deletes nothing writes the pass line with deleted=0
// and no pruned line.
func TestRetentionLane_ThePassLine(t *testing.T) {
	now := time.Now()
	t.Run("deletes two", func(t *testing.T) {
		store := newRetentionLaneStore(retentionLaneSeed("line", now, 2), nil)
		var stderr bytes.Buffer
		cr := retentionLaneRuntime(store, nil, &stderr)
		cr.runOrderTrackingRetentionWatchdog(context.Background(), now)
		out := stderr.String()
		if got := strings.Count(out, "gc test: order-tracking retention watchdog: pruned 2 closed bead(s)\n"); got != 1 {
			t.Fatalf("pruned lines = %d, want the old line once; stderr:\n%s", got, out)
		}
		if got := passLines(out); len(got) != 1 || got[0] != [2]string{"2", orderTrackingRetentionCutNone} {
			t.Fatalf("pass lines = %v, want one with deleted=2 cut=none; stderr:\n%s", got, out)
		}
		if got := strings.Count(out, "\n"); got != 2 {
			t.Fatalf("stderr has %d lines, want the pruned line and the pass line; stderr:\n%s", got, out)
		}
	})
	t.Run("deletes nothing", func(t *testing.T) {
		store := newRetentionLaneStore(retentionLaneSeed("line", now, 0), nil)
		var stderr bytes.Buffer
		cr := retentionLaneRuntime(store, nil, &stderr)
		cr.runOrderTrackingRetentionWatchdog(context.Background(), now)
		out := stderr.String()
		if strings.Contains(out, "pruned") {
			t.Fatalf("stderr = %q, want no pruned line", out)
		}
		if got := passLines(out); len(got) != 1 || got[0] != [2]string{"0", orderTrackingRetentionCutNone} {
			t.Fatalf("pass lines = %v, want one with deleted=0 cut=none; stderr:\n%s", got, out)
		}
	})
}

// closeRecorder stands in for the storage binding's closer and records, in the
// store's event log, when the close began and whether the lane had exited.
type closeRecorder struct {
	store *retentionLaneStore
	lane  func() <-chan struct{}
	began chan struct{}
}

func (c *closeRecorder) Close() error {
	state := "lane-running"
	select {
	case <-c.lane():
		state = "lane-exited"
	default:
	}
	c.store.record("binding-close:" + state)
	close(c.began)
	return nil
}

func retentionLaneDone(cr *CityRuntime) <-chan struct{} {
	lane := &cr.orderTrackingRetention
	lane.mu.Lock()
	defer lane.mu.Unlock()
	return lane.done
}

// assertBindingClosesAfterTheDelete holds the binding's close against a pass
// blocked in a delete: the close must not begin while the delete is held, and
// when it begins the delete has returned and the lane has exited. whileHeld,
// when set, runs after stop and before the delete is released; an error from
// it fails the test once the delete is released.
func assertBindingClosesAfterTheDelete(t *testing.T, store *retentionLaneStore, closer *closeRecorder, gate chan struct{}, stop func(), stopped <-chan struct{}, whileHeld func() error) {
	t.Helper()
	stop()
	if whileHeld != nil {
		if err := whileHeld(); err != nil {
			close(gate)
			<-stopped
			t.Fatal(err)
		}
	}
	select {
	case <-closer.began:
		close(gate)
		t.Fatalf("the storage binding's close began while the pass's delete was still in flight; events %v", store.recorded())
	case <-time.After(300 * time.Millisecond):
	}
	close(gate)
	waitFor(t, stopped, retentionLaneWait, "the stop returning after the delete was released")
	waitFor(t, closer.began, retentionLaneWait, "the storage binding's close")
	events := store.recorded()
	if len(events) < 2 || !strings.HasPrefix(events[0], "delete-returned:") || events[len(events)-1] != "binding-close:lane-exited" {
		t.Fatalf("events = %v, want the delete to return, then the binding to close with the lane exited", events)
	}
}

// stopSignalProvider is the fake provider with a channel that closes when the
// first session stop returns.
type stopSignalProvider struct {
	*runtime.Fake
	once    sync.Once
	stopped chan struct{}
}

func (p *stopSignalProvider) Stop(name string) error {
	err := p.Fake.Stop(name)
	p.once.Do(func() { close(p.stopped) })
	return err
}

// TestRetentionLane_StopBeforeClose is test 9: with a pass blocked in a delete
// and the city's context canceled, run() does not begin closing the storage
// binding before the delete returns and the lane has exited. The second case is
// shutdown() called from outside run(), as a forced stop does.
func TestRetentionLane_StopBeforeClose(t *testing.T) {
	t.Run("run", func(t *testing.T) {
		store := newRetentionLaneStore(retentionLaneSeed("stop", time.Now(), 2), nil)
		cr, started := newRetentionLaneCity(t, store)
		closer := &closeRecorder{store: store, lane: func() <-chan struct{} { return retentionLaneDone(cr) }, began: make(chan struct{})}
		cr.storageRoutes = &storageRoutes{closers: []io.Closer{closer}}
		gate := store.holdDeletes()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		ran := make(chan struct{})
		go func() {
			defer close(ran)
			cr.run(ctx)
		}()
		waitFor(t, started, retentionLaneWait, "the city reporting started")
		waitFor(t, store.deleteEntered, retentionLaneWait, "the lane's pass blocking in a delete")
		assertBindingClosesAfterTheDelete(t, store, closer, gate, cancel, ran, nil)
	})
	t.Run("shutdown from outside run", func(t *testing.T) {
		store := newRetentionLaneStore(retentionLaneSeed("stop", time.Now(), 2), nil)
		cr, _ := newRetentionLaneCity(t, store)
		closer := &closeRecorder{store: store, lane: func() <-chan struct{} { return retentionLaneDone(cr) }, began: make(chan struct{})}
		cr.storageRoutes = &storageRoutes{closers: []io.Closer{closer}}
		sp := &stopSignalProvider{Fake: cr.sp.(*runtime.Fake), stopped: make(chan struct{})}
		cr.sp = sp
		if err := sp.Start(context.Background(), "worker-1", runtime.Config{}); err != nil {
			t.Fatalf("starting a session: %v", err)
		}
		gate := store.holdDeletes()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		cr.startOrderTrackingRetentionLane(ctx)
		waitFor(t, store.deleteEntered, retentionLaneWait, "the lane's pass blocking in a delete")
		// A forced stop, as stopManagedCity makes one: the flag, then shutdown().
		forced := &atomic.Bool{}
		forced.Store(true)
		cr.forceStopShutdown = forced
		shutDown := make(chan struct{})
		assertBindingClosesAfterTheDelete(t, store, closer, gate, func() {
			go func() {
				defer close(shutDown)
				cr.shutdown()
			}()
		}, shutDown, func() error {
			// A forced stop is not held up by the lane: the sessions stop while
			// its delete is still in flight.
			select {
			case <-sp.stopped:
			case <-time.After(retentionLaneWait):
				return fmt.Errorf("shutdown did not stop the city's session inside %s while the lane's delete was held", retentionLaneWait)
			}
			if sp.IsRunning("worker-1") {
				return errors.New("the city's session is still running after its stop")
			}
			return nil
		})
	})
}

// TestRetentionLane_AStoppedLaneNeverStarts covers the order a forced stop can
// take: shutdown() stops the lane before run() reaches its start.
func TestRetentionLane_AStoppedLaneNeverStarts(t *testing.T) {
	cr := retentionLaneRuntime(newRetentionLaneStore(nil, nil), nil, io.Discard)
	cr.stopOrderTrackingRetentionLane()
	cr.startOrderTrackingRetentionLane(context.Background())
	if done := retentionLaneDone(cr); done != nil {
		t.Fatal("a lane stopped before its start was started")
	}
	cr.stopOrderTrackingRetentionLane()
}

// TestRetentionLane_FSPressure is test 10: under high FS pressure a due pass is
// put off with one line, for at most maxConsecutiveFSPressureSkips polls, then
// runs; it is not stamped while put off; the tick's counters are untouched; and
// once pressure eases the pass runs at the next poll.
func TestRetentionLane_FSPressure(t *testing.T) {
	high := func(io.Writer) (fsPressureStatus, bool) {
		return fsPressureStatus{Avg60: 80, Threshold: 50, High: true}, true
	}
	t.Run("bounded", func(t *testing.T) {
		now := time.Now()
		store := newRetentionLaneStore(retentionLaneSeed("pressure", now, 2), nil)
		var stderr bytes.Buffer
		cr := retentionLaneRuntime(store, nil, &stderr)
		cr.orderTrackingRetention.fsPressure = high

		for poll := range maxConsecutiveFSPressureSkips {
			cr.runOrderTrackingRetentionWatchdog(context.Background(), now.Add(time.Duration(poll)*time.Minute))
		}
		if got := store.closedLists.Load(); got != 0 {
			t.Fatalf("closed lists while put off = %d, want 0", got)
		}
		if !cr.orderTrackingRetention.last.IsZero() {
			t.Fatalf("stamp = %v, want none while the pass is put off", cr.orderTrackingRetention.last)
		}
		out := stderr.String()
		if got := strings.Count(out, "FS pressure high"); got != 1 {
			t.Fatalf("pressure lines = %d, want 1 for the episode; stderr:\n%s", got, out)
		}

		forced := now.Add(time.Duration(maxConsecutiveFSPressureSkips) * time.Minute)
		cr.runOrderTrackingRetentionWatchdog(context.Background(), forced)
		if got := store.deletes.Load(); got != 2 {
			t.Fatalf("deleted after %d put-off polls = %d, want the pass to run and delete 2", maxConsecutiveFSPressureSkips, got)
		}
		if !cr.orderTrackingRetention.last.Equal(forced) {
			t.Fatalf("stamp = %v, want %v", cr.orderTrackingRetention.last, forced)
		}
		if cr.fsPressureConsecutiveSkips != 0 || cr.fsPressureEpisodeLogged {
			t.Fatalf("tick counters = (%d, %t), want untouched", cr.fsPressureConsecutiveSkips, cr.fsPressureEpisodeLogged)
		}
	})
	t.Run("eases", func(t *testing.T) {
		now := time.Now()
		store := newRetentionLaneStore(retentionLaneSeed("pressure", now, 2), nil)
		cr := retentionLaneRuntime(store, nil, io.Discard)
		cr.orderTrackingRetention.fsPressure = high
		cr.runOrderTrackingRetentionWatchdog(context.Background(), now)
		if got := store.closedLists.Load(); got != 0 {
			t.Fatalf("closed lists under pressure = %d, want 0", got)
		}
		cr.orderTrackingRetention.fsPressure = func(io.Writer) (fsPressureStatus, bool) {
			return fsPressureStatus{Avg60: 10, Threshold: 50}, true
		}
		eased := now.Add(time.Minute)
		cr.runOrderTrackingRetentionWatchdog(context.Background(), eased)
		if got := store.deletes.Load(); got != 2 {
			t.Fatalf("deleted at the first poll after pressure eased = %d, want 2", got)
		}
		if !cr.orderTrackingRetention.last.Equal(eased) {
			t.Fatalf("stamp = %v, want %v", cr.orderTrackingRetention.last, eased)
		}
	})
}
