package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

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
		if !beadCloseAutocloseQueue.Submit("drain barrier", func() {
			arrived.Done()
			<-together
			finished.Done()
		}) {
			t.Fatal("autoclose queue refused a drain barrier")
		}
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
		if !q.Submit(fmt.Sprintf("task %d", i), func() {
			defer done.Done()
			n := inflight.Add(1)
			defer inflight.Add(-1)
			if n > maxSeen.Load() {
				maxSeen.Store(n)
			}
			mu.Lock()
			order = append(order, i)
			mu.Unlock()
		}) {
			t.Fatalf("Submit(task %d) refused with room in the queue", i)
		}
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

// TestBoundedTaskQueueRefusesAndReportsWhenFull pins the overflow contract: a
// task submitted while the queue holds capacity waiting tasks is refused, the
// refusal names the task on stderr, and the accepted tasks still run.
func TestBoundedTaskQueueRefusesAndReportsWhenFull(t *testing.T) {
	var stderr bytes.Buffer
	q := newBoundedTaskQueue(1, 1, &stderr)
	block := make(chan struct{})
	started := make(chan struct{})
	var ran sync.WaitGroup
	ran.Add(2)
	if !q.Submit("first", func() { close(started); <-block; ran.Done() }) {
		t.Fatal("Submit(first) refused on an empty queue")
	}
	<-started // the worker took "first"; the queue is empty again
	if !q.Submit("second", ran.Done) {
		t.Fatal("Submit(second) refused with one free slot")
	}
	if q.Submit("third", func() { t.Error("the refused task ran") }) {
		t.Fatal("Submit(third) accepted past capacity")
	}
	if !strings.Contains(stderr.String(), "skipped the pass for third") {
		t.Fatalf("stderr = %q, want the refusal to name the skipped task", stderr.String())
	}
	close(block)
	waitGroupOrFail(t, &ran, "the two accepted tasks")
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
