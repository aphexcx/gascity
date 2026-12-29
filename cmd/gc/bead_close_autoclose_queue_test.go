package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/events"
)

// autocloseQueueSafetyDeadline bounds a wait that should end at once; it only
// turns a hang into a failure.
const autocloseQueueSafetyDeadline = 10 * time.Second

// gatedGetStore holds every Get until the gate opens, and announces each Get
// as it enters. Every autoclose pass starts with a Get of the closed bead, so
// the Gets in flight are the passes running at that moment.
type gatedGetStore struct {
	*beads.MemStore
	gate     chan struct{}
	entered  chan struct{}
	inflight atomic.Int32
	gets     atomic.Int32
}

func newGatedGetStore() *gatedGetStore {
	return &gatedGetStore{
		MemStore: beads.NewMemStore(),
		gate:     make(chan struct{}),
		entered:  make(chan struct{}, 1024),
	}
}

func (s *gatedGetStore) Get(id string) (beads.Bead, error) {
	s.inflight.Add(1)
	defer s.inflight.Add(-1)
	select {
	case s.entered <- struct{}{}:
	default:
	}
	<-s.gate
	s.gets.Add(1)
	return s.MemStore.Get(id)
}

// TestApplyBeadEventToStoresCapsConcurrentAutoclose pins the cap on the
// controller's bead.closed fan-out: a burst of closes runs at most
// beadCloseAutocloseWorkers autoclose passes at once, and every pass still runs
// once the store answers. On a bd-backed store each pass starts bd processes,
// so an uncapped fan-out turned a burst of closes into a burst of bd processes.
func TestApplyBeadEventToStoresCapsConcurrentAutoclose(t *testing.T) {
	drainAutocloseQueue(t)
	store := newGatedGetStore()
	const closes = 20
	ids := make([]string, 0, closes)
	for range closes {
		b, err := store.Create(beads.Bead{Title: "work", Type: "task"})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		if err := store.Close(b.ID); err != nil {
			t.Fatalf("Close: %v", err)
		}
		ids = append(ids, b.ID)
	}
	cs := &controllerState{
		beadStores: map[string]beads.Store{"test": store},
		pokeCh:     make(chan struct{}, 1),
	}

	var released sync.Once
	release := func() { released.Do(func() { close(store.gate) }) }
	t.Cleanup(release)

	for _, id := range ids {
		payload, err := json.Marshal(beads.Bead{ID: id, Title: "work", Status: "closed", Type: "task"})
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}
		cs.applyBeadEventToStores(events.Event{
			Type:    events.BeadClosed,
			Actor:   "agent",
			Subject: id,
			Payload: payload,
		})
	}

	// Once every worker is held inside Get, nothing else can start a pass: the
	// other closes must all still be waiting in the queue.
	for range beadCloseAutocloseWorkers {
		select {
		case <-store.entered:
		case <-time.After(autocloseQueueSafetyDeadline):
			t.Fatal("no autoclose pass reached the store")
		}
	}
	q := beadCloseAutocloseQueue
	q.mu.Lock()
	running, waiting := q.running, len(q.pending)
	q.mu.Unlock()
	if running != beadCloseAutocloseWorkers || waiting != closes-beadCloseAutocloseWorkers {
		t.Fatalf("queue running=%d waiting=%d, want running=%d waiting=%d", running, waiting, beadCloseAutocloseWorkers, closes-beadCloseAutocloseWorkers)
	}
	if got := store.inflight.Load(); got != beadCloseAutocloseWorkers {
		t.Fatalf("autoclose passes in flight at once = %d, want %d", got, beadCloseAutocloseWorkers)
	}

	release()
	drainAutocloseQueue(t)
	if got := store.gets.Load(); got < closes {
		t.Fatalf("closed-bead reads after drain = %d, want at least one per close (%d)", got, closes)
	}
}

// drainAutocloseQueue returns once every pass queued before it has finished.
// It queues one barrier task per worker, and each holds its worker until all of
// them run together. The queue is FIFO, so every earlier pass was taken first,
// and with every worker holding a barrier none is still running one.
func drainAutocloseQueue(t *testing.T) {
	t.Helper()
	var arrived, finished sync.WaitGroup
	arrived.Add(beadCloseAutocloseWorkers)
	finished.Add(beadCloseAutocloseWorkers)
	together := make(chan struct{})
	go func() {
		arrived.Wait()
		close(together)
	}()
	for range beadCloseAutocloseWorkers {
		beadCloseAutocloseQueue.Submit("drain barrier", func() {
			arrived.Done()
			<-together
			finished.Done()
		})
	}
	waitGroupOrFail(t, &finished, "the autoclose queue to drain")
}

func waitGroupOrFail(t *testing.T, wg *sync.WaitGroup, what string) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(autocloseQueueSafetyDeadline):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// TestBoundedTaskQueueRunsInOrderOnCappedWorkers pins FIFO order on a single
// worker and that the queue never runs more tasks at once than its workers.
func TestBoundedTaskQueueRunsInOrderOnCappedWorkers(t *testing.T) {
	q := newBoundedTaskQueue(1, 16, io.Discard)
	var mu sync.Mutex
	var order []int
	var inflight, maxSeen atomic.Int32
	var done sync.WaitGroup
	for i := range 8 {
		done.Add(1)
		q.Submit(fmt.Sprintf("task %d", i), func() {
			defer done.Done()
			n := inflight.Add(1)
			defer inflight.Add(-1)
			if n > maxSeen.Load() {
				maxSeen.Store(n)
			}
			mu.Lock()
			order = append(order, i)
			mu.Unlock()
		})
	}
	waitGroupOrFail(t, &done, "the queued tasks")
	if got := maxSeen.Load(); got != 1 {
		t.Fatalf("tasks in flight at once = %d, want 1", got)
	}
	for i, got := range order {
		if got != i {
			t.Fatalf("run order = %v, want 0..7 in submission order", order)
		}
	}
}

// TestBoundedTaskQueueKeepsBacklogAndReportsGrowth pins the backlog contract:
// the queue caps how many tasks run at once, never how many wait. A task that
// arrives behind a long backlog is kept and runs; the backlog is reported on
// stderr when it reaches the report size and again each time it doubles.
func TestBoundedTaskQueueKeepsBacklogAndReportsGrowth(t *testing.T) {
	var stderr bytes.Buffer
	q := newBoundedTaskQueue(1, 2, &stderr)
	block := make(chan struct{})
	started := make(chan struct{})
	const backlog = 9
	var ran sync.WaitGroup
	ran.Add(1 + backlog)
	q.Submit("first", func() { close(started); <-block; ran.Done() })
	<-started // the only worker holds "first"; everything after it waits
	for i := range backlog {
		q.Submit(fmt.Sprintf("task %d", i), ran.Done)
	}
	q.mu.Lock()
	waiting := len(q.pending)
	q.mu.Unlock()
	if waiting != backlog {
		t.Fatalf("waiting = %d, want all %d kept", waiting, backlog)
	}
	reports := strings.Count(stderr.String(), "passes waiting")
	if reports != 3 { // at 2, 4 and 8 waiting
		t.Fatalf("stderr = %q, want the backlog reported at 2, 4 and 8 waiting", stderr.String())
	}
	if !strings.Contains(stderr.String(), "8 passes waiting") || strings.Contains(stderr.String(), "skipped") {
		t.Fatalf("stderr = %q, want the size reported and nothing skipped", stderr.String())
	}
	close(block)
	waitGroupOrFail(t, &ran, "every queued task")
}

func TestBoundedTaskQueueReportsNextBacklogWhileLastTaskRuns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var stderr bytes.Buffer
		q := newBoundedTaskQueue(1, 2, &stderr)
		first, last := make(chan struct{}), make(chan struct{})
		q.Submit("running", func() { <-first })
		synctest.Wait()
		q.Submit("waiting", func() {})
		q.Submit("last of first backlog", func() { <-last })
		close(first)
		synctest.Wait() // The last task is running and nothing is waiting.
		q.Submit("waiting again", func() {})
		q.Submit("second backlog", func() {})
		close(last)
		synctest.Wait()
		if strings.Count(stderr.String(), "2 passes waiting") != 2 || !strings.Contains(stderr.String(), "second backlog") {
			t.Fatalf("stderr = %q, want the first warning for each backlog", stderr.String())
		}
	})
}

// TestBoundedTaskQueueWorkersExitWhenIdle pins that an idle queue holds no
// goroutines: workers start on demand and leave once the queue drains, so the
// controller's queue needs no shutdown.
func TestBoundedTaskQueueWorkersExitWhenIdle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newBoundedTaskQueue(3, 16, io.Discard)
		var done sync.WaitGroup
		for range 6 {
			done.Add(1)
			q.Submit("task", done.Done)
		}
		done.Wait()
		// Every other goroutine in the bubble has now exited or is durably
		// blocked; a worker never blocks durably, so each has exited.
		synctest.Wait()
		q.mu.Lock()
		running, waiting := q.running, len(q.pending)
		q.mu.Unlock()
		if running != 0 || waiting != 0 {
			t.Fatalf("after drain running=%d waiting=%d, want 0 and 0", running, waiting)
		}
	})
}

// TestApplyBeadEventToStoresKeepsAutocloseBehindABacklog is the gate r1 MAJOR 4
// sequence: with both workers busy and a full report-size backlog waiting, the
// next close is the sole item tracked by a synthetic input convoy for a
// stepless graph.v2 root. Its pass is kept and runs once the backlog drains,
// and closes the root. The periodic sweep never closes a stepless root, so a
// dropped pass would leave it open for good.
func TestApplyBeadEventToStoresKeepsAutocloseBehindABacklog(t *testing.T) {
	drainAutocloseQueue(t)
	q := beadCloseAutocloseQueue
	var reported bytes.Buffer
	q.mu.Lock()
	prevStderr := q.stderr
	q.stderr = &reported
	q.mu.Unlock()
	t.Cleanup(func() {
		q.mu.Lock()
		q.stderr = prevStderr
		q.mu.Unlock()
	})

	store := beads.NewMemStore()
	issue, err := store.Create(beads.Bead{Title: "work issue", Type: "task"})
	if err != nil {
		t.Fatalf("Create(issue): %v", err)
	}
	convoy, err := store.Create(beads.Bead{
		Title:    "synthetic input convoy",
		Type:     "convoy",
		Metadata: map[string]string{beadmeta.SyntheticMetadataKey: "true"},
	})
	if err != nil {
		t.Fatalf("Create(convoy): %v", err)
	}
	if err := store.DepAdd(convoy.ID, issue.ID, "tracks"); err != nil {
		t.Fatalf("DepAdd(tracks): %v", err)
	}
	root, err := store.Create(beads.Bead{
		Title: "mol-focus-review",
		Type:  "task",
		Metadata: map[string]string{
			beadmeta.KindMetadataKey:            "workflow",
			beadmeta.FormulaContractMetadataKey: "graph.v2",
			beadmeta.InputConvoyIDMetadataKey:   convoy.ID,
			"gc.var.issue":                      issue.ID,
		},
	})
	if err != nil {
		t.Fatalf("Create(root): %v", err)
	}
	if err := store.Close(issue.ID); err != nil {
		t.Fatalf("Close(issue): %v", err)
	}
	cs := &controllerState{
		beadStores: map[string]beads.Store{"test": store},
		pokeCh:     make(chan struct{}, 1),
	}

	// Hold every worker, then queue a full report-size backlog behind them.
	hold := make(chan struct{})
	var released sync.Once
	release := func() { released.Do(func() { close(hold) }) }
	t.Cleanup(release)
	var holding sync.WaitGroup
	holding.Add(beadCloseAutocloseWorkers)
	for range beadCloseAutocloseWorkers {
		q.Submit("held pass", func() { holding.Done(); <-hold })
	}
	waitGroupOrFail(t, &holding, "every worker to hold a pass")
	for range beadCloseAutocloseBacklogReport {
		q.Submit("backlog pass", func() {})
	}

	payload, err := json.Marshal(beads.Bead{ID: issue.ID, Title: "work issue", Status: "closed", Type: "task"})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	cs.applyBeadEventToStores(events.Event{
		Type:    events.BeadClosed,
		Actor:   "agent",
		Subject: issue.ID,
		Payload: payload,
	})
	q.mu.Lock()
	waiting := len(q.pending)
	q.mu.Unlock()
	if waiting != beadCloseAutocloseBacklogReport+1 {
		t.Fatalf("waiting = %d, want the backlog plus the new close (%d)", waiting, beadCloseAutocloseBacklogReport+1)
	}

	release()
	drainAutocloseQueue(t)
	got, err := store.Get(root.ID)
	if err != nil {
		t.Fatalf("Get(root): %v", err)
	}
	if got.Status != "closed" {
		t.Fatalf("stepless graph.v2 root status = %q, want closed by the pass queued behind the backlog", got.Status)
	}
	if !strings.Contains(reported.String(), "passes waiting") {
		t.Fatalf("queue stderr = %q, want the backlog reported", reported.String())
	}
}

type autocloseSourceStore struct {
	*beads.MemStore
	sourceID string
	status   string
	err      error
}

func (s *autocloseSourceStore) Get(id string) (beads.Bead, error) {
	b, err := s.MemStore.Get(id)
	if id != s.sourceID {
		return b, err
	}
	if s.err != nil {
		return beads.Bead{}, s.err
	}
	b.Status = s.status
	return b, err
}

func TestQueuedAutocloseLiveSource(t *testing.T) {
	prev := beadCloseAutocloseDispatch
	beadCloseAutocloseDispatch = func(_ string, fn func()) { fn() }
	t.Cleanup(func() { beadCloseAutocloseDispatch = prev })

	for _, tc := range []struct {
		name, status           string
		err                    error
		convoy, wisp, workflow string
	}{
		{"closed", "closed", nil, "closed", "closed", "closed"},
		{"mixed case", "Closed", nil, "closed", "closed", "closed"},
		{"open", "open", nil, "open", "open", "open"},
		{"in progress", "in_progress", nil, "open", "open", "open"},
		{"tombstone", "tombstone", nil, "closed", "open", "closed"},
		{"deleted", "", beads.ErrNotFound, "closed", "open", "closed"},
		{"read error", "", errors.New("read failed"), "closed", "open", "closed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mem := beads.NewMemStore()
			convoy, err := mem.Create(beads.Bead{Title: "batch", Type: "convoy"})
			requireNoError(t, err)
			work, err := mem.Create(beads.Bead{Title: "work", Type: "task", ParentID: convoy.ID})
			requireNoError(t, err)
			wisp, err := mem.Create(beads.Bead{Title: "attachment", Type: "molecule", ParentID: work.ID})
			requireNoError(t, err)
			root, err := mem.Create(beads.Bead{Title: "stepless root", Type: "task", Metadata: map[string]string{
				beadmeta.KindMetadataKey:            beadmeta.KindWorkflow,
				beadmeta.FormulaContractMetadataKey: beadmeta.FormulaContractGraphV2,
				beadmeta.SourceBeadIDMetadataKey:    work.ID,
			}})
			requireNoError(t, err)
			requireNoError(t, mem.SetMetadata(work.ID, beadmeta.SourceWorkflowIDMetadataKey, root.ID))
			requireNoError(t, mem.Close(work.ID))
			closed, err := mem.Get(work.ID)
			requireNoError(t, err)
			payload, err := beads.EncodeBeadEventPayload(closed)
			requireNoError(t, err)
			if errors.Is(tc.err, beads.ErrNotFound) {
				// Reconcile emits the cached close after deleting the last
				// open child. The convoy still has a completed sibling.
				sibling, err := mem.Create(beads.Bead{Title: "done", ParentID: convoy.ID})
				requireNoError(t, err)
				requireNoError(t, mem.Close(sibling.ID))
				requireNoError(t, mem.Delete(work.ID))
			}

			// The snapshot records the close. Only the live lookup sees
			// what happened between the event and this queued pass.
			backing := &autocloseSourceStore{mem, work.ID, tc.status, tc.err}
			cached := beads.NewCachingStoreForTest(backing, nil)
			requireNoError(t, cached.Prime(context.Background()))
			cs := &controllerState{cityBeadStore: cached}
			cs.applyBeadEventToStores(events.Event{Type: events.BeadClosed, Actor: cacheReconcileActor, Subject: work.ID, Payload: payload})
			for id, want := range map[string]string{convoy.ID: tc.convoy, wisp.ID: tc.wisp, root.ID: tc.workflow} {
				got, err := mem.Get(id)
				requireNoError(t, err)
				if got.Status != want {
					t.Errorf("%s status = %q, want %q", got.Title, got.Status, want)
				}
			}
		})
	}
}

func TestDelayedAutoclosePreservesWorkAttachedAfterReopen(t *testing.T) {
	store := beads.NewMemStore()
	work, err := store.Create(beads.Bead{Title: "work", Type: "task"})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(work.ID); err != nil {
		t.Fatal(err)
	}
	var pending func()
	prev := beadCloseAutocloseDispatch
	beadCloseAutocloseDispatch = func(_ string, fn func()) { pending = fn }
	t.Cleanup(func() { beadCloseAutocloseDispatch = prev })
	cs := &controllerState{beadStores: map[string]beads.Store{"test": store}}
	cs.runBeadCloseAutoclose(work.ID, store, "")
	if pending == nil {
		t.Fatal("close was not dispatched")
	}

	open := "open"
	if err := store.Update(work.ID, beads.UpdateOpts{Status: &open}); err != nil {
		t.Fatal(err)
	}
	attached, err := store.Create(beads.Bead{Title: "new attachment", Type: "molecule", ParentID: work.ID})
	if err != nil {
		t.Fatal(err)
	}
	root, err := store.Create(beads.Bead{
		Title: "new stepless workflow",
		Type:  "task",
		Metadata: map[string]string{
			beadmeta.KindMetadataKey:            beadmeta.KindWorkflow,
			beadmeta.FormulaContractMetadataKey: beadmeta.FormulaContractGraphV2,
			beadmeta.SourceBeadIDMetadataKey:    work.ID,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetMetadata(work.ID, beadmeta.SourceWorkflowIDMetadataKey, root.ID); err != nil {
		t.Fatal(err)
	}
	pending()
	for _, b := range []beads.Bead{attached, root} {
		if got, err := store.Get(b.ID); err != nil || got.Status != open {
			t.Errorf("%s after delayed close: status=%q, err=%v, want open", b.Title, got.Status, err)
		}
	}
}
