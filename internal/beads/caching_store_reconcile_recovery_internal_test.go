package beads

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
)

// droppingListStore wraps a Store and silently omits selected bead IDs from
// List results, simulating a cleanly parsed but incomplete List under backend
// stress.
type droppingListStore struct {
	Store
	dropFromList map[string]struct{}
	getOverride  map[string]Bead
	getErr       map[string]error
}

func (s *droppingListStore) List(query ListQuery) ([]Bead, error) {
	all, err := s.Store.List(query)
	if err != nil || len(s.dropFromList) == 0 {
		return all, err
	}
	filtered := make([]Bead, 0, len(all))
	for _, b := range all {
		if _, drop := s.dropFromList[b.ID]; drop {
			continue
		}
		filtered = append(filtered, b)
	}
	return filtered, nil
}

func (s *droppingListStore) Get(id string) (Bead, error) {
	if err, ok := s.getErr[id]; ok {
		return Bead{}, err
	}
	if b, ok := s.getOverride[id]; ok {
		return cloneBead(b), nil
	}
	return s.Store.Get(id)
}

func assertNotCached(t *testing.T, cache *CachingStore, id string) {
	t.Helper()
	cache.mu.RLock()
	_, ok := cache.beads[id]
	cache.mu.RUnlock()
	if ok {
		t.Fatalf("cache still has bead %q after confirmed close", id)
	}
}

// TestReconcileSkipsCloseWhenListDropsAliveBead reproduces the cache-thrash
// scenario where a cleanly incomplete List omits an alive bead. Before the
// fix, the reconciler would synthesize bead.closed every cycle and
// re-introduction via other paths would re-trigger it.
func TestReconcileSkipsCloseWhenListDropsAliveBead(t *testing.T) {
	t.Parallel()

	mem := NewMemStore()
	survivor, err := mem.Create(Bead{Title: "Survivor"})
	if err != nil {
		t.Fatalf("Create survivor: %v", err)
	}
	dropped, err := mem.Create(Bead{Title: "Dropped by tolerant parser"})
	if err != nil {
		t.Fatalf("Create dropped: %v", err)
	}

	backing := &droppingListStore{Store: mem}
	var events []string
	cache := NewCachingStoreForTest(backing, func(eventType, beadID string, _ json.RawMessage) {
		events = append(events, eventType+":"+beadID)
	})
	if err := cache.Prime(context.Background()); err != nil {
		t.Fatalf("Prime: %v", err)
	}

	backing.dropFromList = map[string]struct{}{dropped.ID: {}}
	events = events[:0]

	cache.runReconciliation()

	for _, e := range events {
		if e == "bead.closed:"+dropped.ID {
			t.Fatalf("emitted bead.closed for an alive bead dropped by List; events = %v", events)
		}
	}

	got, err := cache.Get(dropped.ID)
	if err != nil {
		t.Fatalf("Get(dropped) after reconcile: %v", err)
	}
	if got.Status == "closed" {
		t.Fatalf("Get(dropped) returned status=closed; cache should still see it as alive")
	}
	if _, err := cache.Get(survivor.ID); err != nil {
		t.Fatalf("Get(survivor) after reconcile: %v", err)
	}
	stats := cache.Stats()
	if stats.ReconcileRecoveries != 1 {
		t.Fatalf("ReconcileRecoveries = %d, want 1", stats.ReconcileRecoveries)
	}
	if stats.ReconcileCloseDeferrals != 0 {
		t.Fatalf("ReconcileCloseDeferrals = %d, want 0", stats.ReconcileCloseDeferrals)
	}
}

// TestReconcileEmitsCloseWhenBackingConfirmsNotFound verifies that a genuine
// closure (List omits the bead AND backing.Get reports ErrNotFound) still
// produces a bead.closed event.
func TestReconcileEmitsCloseWhenBackingConfirmsNotFound(t *testing.T) {
	t.Parallel()

	mem := NewMemStore()
	gone, err := mem.Create(Bead{Title: "Truly gone"})
	if err != nil {
		t.Fatalf("Create gone: %v", err)
	}

	backing := &droppingListStore{Store: mem}
	var events []string
	cache := NewCachingStoreForTest(backing, func(eventType, beadID string, _ json.RawMessage) {
		events = append(events, eventType+":"+beadID)
	})
	if err := cache.Prime(context.Background()); err != nil {
		t.Fatalf("Prime: %v", err)
	}

	backing.dropFromList = map[string]struct{}{gone.ID: {}}
	backing.getErr = map[string]error{
		gone.ID: fmt.Errorf("getting bead %q: %w", gone.ID, ErrNotFound),
	}
	events = events[:0]

	cache.runReconciliation()

	want := "bead.closed:" + gone.ID
	found := false
	for _, e := range events {
		if e == want {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("events = %v, want %s when backing confirmed not-found", events, want)
	}
	if _, err := cache.Get(gone.ID); err == nil {
		t.Fatalf("Get(gone) succeeded after confirmed close; cache should evict it")
	}
	assertNotCached(t, cache, gone.ID)
}

// TestReconcileEmitsCloseWhenGetReturnsClosed verifies that a real open-to-
// closed transition still emits bead.closed when the closed bead is absent
// from normal List results.
func TestReconcileEmitsCloseWhenGetReturnsClosed(t *testing.T) {
	t.Parallel()

	mem := NewMemStore()
	closing, err := mem.Create(Bead{Title: "Closing"})
	if err != nil {
		t.Fatalf("Create closing: %v", err)
	}

	backing := &droppingListStore{Store: mem}
	var events []string
	cache := NewCachingStoreForTest(backing, func(eventType, beadID string, _ json.RawMessage) {
		events = append(events, eventType+":"+beadID)
	})
	if err := cache.Prime(context.Background()); err != nil {
		t.Fatalf("Prime: %v", err)
	}
	if err := mem.Close(closing.ID); err != nil {
		t.Fatalf("Close backing bead: %v", err)
	}
	events = events[:0]

	cache.runReconciliation()

	want := "bead.closed:" + closing.ID
	found := false
	for _, e := range events {
		if e == want {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("events = %v, want %s when backing returned closed bead", events, want)
	}
	assertNotCached(t, cache, closing.ID)
}

// TestReconcileEmitsFreshClosePayloadWhenGetReturnsClosed pins the close
// recovery path that verifies a missing active-list row with backing.Get.
// The close notification must carry the fresh closed row, not a synthetic
// status flip built from stale cache contents.
func TestReconcileEmitsFreshClosePayloadWhenGetReturnsClosed(t *testing.T) {
	t.Parallel()

	mem := NewMemStore()
	closing, err := mem.Create(Bead{Title: "Closing"})
	if err != nil {
		t.Fatalf("Create closing: %v", err)
	}

	backing := &droppingListStore{Store: mem}
	var closedPayload Bead
	cache := NewCachingStoreForTest(backing, func(eventType, beadID string, payload json.RawMessage) {
		if eventType != "bead.closed" || beadID != closing.ID {
			return
		}
		if err := json.Unmarshal(payload, &closedPayload); err != nil {
			t.Fatalf("unmarshal close payload: %v", err)
		}
	})
	if err := cache.Prime(context.Background()); err != nil {
		t.Fatalf("Prime: %v", err)
	}

	status := "closed"
	if err := mem.Update(closing.ID, UpdateOpts{
		Status: &status,
		Metadata: map[string]string{
			"ci.verdict": "done",
			"gc.outcome": "pass",
		},
	}); err != nil {
		t.Fatalf("Close backing bead with metadata: %v", err)
	}

	cache.runReconciliation()

	if closedPayload.ID != closing.ID {
		t.Fatalf("closed payload ID = %q, want %q", closedPayload.ID, closing.ID)
	}
	if closedPayload.Metadata["ci.verdict"] != "done" || closedPayload.Metadata["gc.outcome"] != "pass" {
		t.Fatalf("closed payload metadata = %#v, want fresh backing close metadata", closedPayload.Metadata)
	}
	assertNotCached(t, cache, closing.ID)
}

// TestReconcileDefersCloseOnBackingError verifies that a transient backing
// failure (List omits the bead, Get returns a non-NotFound error) does NOT
// produce a bead.closed event — the close is deferred until a later scan.
func TestReconcileDefersCloseOnBackingError(t *testing.T) {
	t.Parallel()

	mem := NewMemStore()
	uncertain, err := mem.Create(Bead{Title: "Uncertain"})
	if err != nil {
		t.Fatalf("Create uncertain: %v", err)
	}

	backing := &droppingListStore{Store: mem}
	var events []string
	cache := NewCachingStoreForTest(backing, func(eventType, beadID string, _ json.RawMessage) {
		events = append(events, eventType+":"+beadID)
	})
	if err := cache.Prime(context.Background()); err != nil {
		t.Fatalf("Prime: %v", err)
	}

	backing.dropFromList = map[string]struct{}{uncertain.ID: {}}
	backing.getErr = map[string]error{uncertain.ID: errors.New("dolt: connection reset")}
	events = events[:0]

	cache.runReconciliation()

	for _, e := range events {
		if e == "bead.closed:"+uncertain.ID {
			t.Fatalf("emitted bead.closed despite backing.Get error; events = %v", events)
		}
	}
	if _, err := cache.Get(uncertain.ID); err != nil {
		t.Fatalf("Get(uncertain) after reconcile: %v", err)
	}
	stats := cache.Stats()
	if stats.ReconcileRecoveries != 0 {
		t.Fatalf("ReconcileRecoveries = %d, want 0", stats.ReconcileRecoveries)
	}
	if stats.ReconcileCloseDeferrals != 1 {
		t.Fatalf("ReconcileCloseDeferrals = %d, want 1", stats.ReconcileCloseDeferrals)
	}
}

// TestReconcileDefersCloseWhenGetReturnsWrongID verifies recovery does not
// merge a successful but invalid Get result under the requested ID.
func TestReconcileDefersCloseWhenGetReturnsWrongID(t *testing.T) {
	t.Parallel()

	mem := NewMemStore()
	uncertain, err := mem.Create(Bead{Title: "Uncertain"})
	if err != nil {
		t.Fatalf("Create uncertain: %v", err)
	}

	backing := &droppingListStore{Store: mem}
	var events []string
	cache := NewCachingStoreForTest(backing, func(eventType, beadID string, _ json.RawMessage) {
		events = append(events, eventType+":"+beadID)
	})
	if err := cache.Prime(context.Background()); err != nil {
		t.Fatalf("Prime: %v", err)
	}

	backing.dropFromList = map[string]struct{}{uncertain.ID: {}}
	backing.getOverride = map[string]Bead{
		uncertain.ID: {ID: "wrong-id", Title: "Wrong bead", Status: "open"},
	}
	events = events[:0]

	cache.runReconciliation()

	for _, e := range events {
		if e == "bead.closed:"+uncertain.ID {
			t.Fatalf("emitted bead.closed despite wrong backing.Get ID; events = %v", events)
		}
	}
	got, err := cache.Get(uncertain.ID)
	if err != nil {
		t.Fatalf("Get(uncertain) after reconcile: %v", err)
	}
	if got.ID != uncertain.ID || got.Title != uncertain.Title {
		t.Fatalf("Get(uncertain) = %#v, want cached bead %#v", got, uncertain)
	}
	stats := cache.Stats()
	if stats.ReconcileRecoveries != 0 {
		t.Fatalf("ReconcileRecoveries = %d, want 0", stats.ReconcileRecoveries)
	}
	if stats.ReconcileCloseDeferrals != 1 {
		t.Fatalf("ReconcileCloseDeferrals = %d, want 1", stats.ReconcileCloseDeferrals)
	}
}

// stopOnGetStore is a droppingListStore whose store goes away under a stop:
// its first read by id orders the stop and then fails, as does every read by id
// after it. With firstClosed, that first read still gets its answer: the ticket
// was closed. With no stop to order it reads normally.
type stopOnGetStore struct {
	*droppingListStore
	stop        func()
	firstClosed bool
	closedID    string
	gets        int
	depLists    int
}

func (s *stopOnGetStore) Get(id string) (Bead, error) {
	s.gets++
	if s.stop == nil {
		return s.droppingListStore.Get(id)
	}
	s.stop()
	if s.firstClosed && s.gets == 1 {
		s.closedID = id
		b, err := s.droppingListStore.Get(id)
		b.Status = "closed"
		return b, err
	}
	return Bead{}, fmt.Errorf("getting bead %q: Dolt server unreachable", id)
}

func (s *stopOnGetStore) DepList(id, direction string) ([]Dep, error) {
	s.depLists++
	return s.droppingListStore.DepList(id, direction)
}

// cacheStops are the ways a cache's owner tells it to stop. The control tells
// it nothing.
var cacheStops = []struct {
	name    string
	stopped bool
	stop    func(cache *CachingStore, cancel context.CancelFunc) func()
}{
	{"the owner's context ends", true, func(_ *CachingStore, cancel context.CancelFunc) func() { return cancel }},
	{"the reconciler is stopped", true, func(cache *CachingStore, _ context.CancelFunc) func() { return cache.StopReconciler }},
	{"control: no stop", false, func(*CachingStore, context.CancelFunc) func() { return nil }},
}

// stopMissing is how many cached tickets newStoppableCache's lists leave out.
const stopMissing = 5

// newStoppableCache primes a cache over one listed ticket and stopMissing more,
// all children of one parent, and then leaves the latter out of every later
// list.
func newStoppableCache(t *testing.T) (cache *CachingStore, backing *stopOnGetStore, parentID string, missingIDs []string, cancel context.CancelFunc, closed *[]string) {
	t.Helper()
	mem := NewMemStore()
	create := func(b Bead) string {
		created, err := mem.Create(b)
		if err != nil {
			t.Fatalf("Create %q: %v", b.Title, err)
		}
		return created.ID
	}
	parentID = create(Bead{Title: "parent"})
	create(Bead{Title: "listed", ParentID: parentID})
	drop := make(map[string]struct{}, stopMissing)
	for i := range stopMissing {
		id := create(Bead{Title: fmt.Sprintf("missing %d", i), ParentID: parentID})
		missingIDs = append(missingIDs, id)
		drop[id] = struct{}{}
	}

	backing = &stopOnGetStore{droppingListStore: &droppingListStore{Store: mem}}
	closed = &[]string{}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	cache = NewCachingStoreWithContext(ctx, backing, func(eventType, beadID, _, _, _ string, _ *[]string, _ json.RawMessage) {
		if eventType == "bead.closed" {
			*closed = append(*closed, beadID)
		}
	})
	if err := cache.Prime(context.Background()); err != nil {
		t.Fatalf("Prime: %v", err)
	}
	backing.dropFromList = drop
	backing.gets, backing.depLists = 0, 0
	return cache, backing, parentID, missingIDs, cancel, closed
}

func assertStillCached(t *testing.T, cache *CachingStore, ids []string) {
	t.Helper()
	cache.mu.RLock()
	defer cache.mu.RUnlock()
	for _, id := range ids {
		if _, ok := cache.beads[id]; !ok {
			t.Errorf("the cache dropped %s, a ticket no read confirmed gone", id)
		}
	}
}

// TestStoppedCacheLeavesTheListRefresh pins that a list which reads the
// tickets its answer lacks one by one looks for the stop before each: the read
// in flight at the stop is the last one, and the list still answers with the
// rows the store gave it.
func TestStoppedCacheLeavesTheListRefresh(t *testing.T) {
	t.Parallel()
	queries := []struct {
		name  string
		query func(parentID string) ListQuery
		rows  int // the parent and the listed child, or the listed child
	}{
		{"live list", func(string) ListQuery { return ListQuery{Status: "open", Live: true} }, 2},
		{"children of a parent", func(parentID string) ListQuery { return ListQuery{ParentID: parentID} }, 1},
	}
	for _, q := range queries {
		for _, st := range cacheStops {
			t.Run(q.name+"/"+st.name, func(t *testing.T) {
				t.Parallel()
				cache, backing, parentID, missingIDs, cancel, closed := newStoppableCache(t)
				backing.stop = st.stop(cache, cancel)

				got, err := cache.List(q.query(parentID))
				if err != nil {
					t.Fatalf("List: %v", err)
				}
				if len(got) != q.rows {
					t.Errorf("List returned %d rows, want the %d the store listed", len(got), q.rows)
				}
				want := stopMissing
				if st.stopped {
					want = 1
				}
				if backing.gets != want {
					t.Errorf("the refresh read %d of %d missing tickets one by one, want %d", backing.gets, stopMissing, want)
				}
				if len(*closed) != 0 {
					t.Errorf("the refresh announced %v closed; no read confirmed any of them gone", *closed)
				}
				assertStillCached(t, cache, missingIDs)
			})
		}
	}
}

// TestStoppedReconcileReadsNoFurtherTicket is the same rule for the background
// pass, which reads every ticket its full scan lacks one by one. A ticket it did
// not get to is not a ticket that is gone: announcing it closed would write a
// false bead.closed on the way down.
func TestStoppedReconcileReadsNoFurtherTicket(t *testing.T) {
	t.Parallel()
	for _, st := range cacheStops {
		t.Run(st.name, func(t *testing.T) {
			t.Parallel()
			cache, backing, _, missingIDs, cancel, closed := newStoppableCache(t)
			backing.stop = st.stop(cache, cancel)

			cache.runReconciliation()

			want := stopMissing
			if st.stopped {
				want = 1
				if backing.depLists != 0 {
					t.Errorf("the pass read %d tickets' dependencies after the stop, want 0", backing.depLists)
				}
			}
			if backing.gets != want {
				t.Errorf("the pass read %d of %d missing tickets one by one, want %d", backing.gets, stopMissing, want)
			}
			if len(*closed) != 0 {
				t.Errorf("the pass announced %v closed; no read confirmed any of them gone", *closed)
			}
			assertStillCached(t, cache, missingIDs)
		})
	}
}

// TestStoppedReconcileAnnouncesTheCloseItConfirmed is the other half: a ticket
// the pass did read, and found closed by another process, is announced even
// when the stop comes with that read. The next start loads active tickets only,
// so nobody else would ever announce it.
func TestStoppedReconcileAnnouncesTheCloseItConfirmed(t *testing.T) {
	t.Parallel()
	cache, backing, _, missingIDs, cancel, closed := newStoppableCache(t)
	backing.stop, backing.firstClosed = cancel, true

	cache.runReconciliation()

	if backing.gets != 1 {
		t.Errorf("the pass read %d missing tickets one by one, want 1", backing.gets)
	}
	if want := []string{backing.closedID}; !slices.Equal(*closed, want) {
		t.Errorf("the pass announced %v closed, want %v, the one it confirmed", *closed, want)
	}
	assertStillCached(t, cache, slices.DeleteFunc(missingIDs, func(id string) bool { return id == backing.closedID }))
}

// rowDepsStore is a stopOnGetStore whose listed rows carry all their
// dependencies, as the native and bd stores' rows do.
type rowDepsStore struct{ *stopOnGetStore }

func (rowDepsStore) listIncludesCompleteDependencies() bool { return true }

// TestStoppedReconcileKeepsServingDependencies pins that a pass the stop
// overtakes does not turn the cache off for dependencies: a store whose rows
// carry them needs no read for that step, and a cache without them would send
// every later dependency read to the store that is being stopped.
func TestStoppedReconcileKeepsServingDependencies(t *testing.T) {
	t.Parallel()
	cache, backing, parentID, _, cancel, _ := newStoppableCache(t)
	cache.backing = rowDepsStore{backing}
	cache.runReconciliation()
	if _, err := cache.DepList(parentID, "down"); err != nil || backing.depLists != 0 {
		t.Fatalf("before the stop: DepList read the store %d time(s), err %v; want the cache's answer", backing.depLists, err)
	}
	backing.stop = cancel

	cache.runReconciliation()

	if _, err := cache.DepList(parentID, "down"); err != nil {
		t.Fatalf("DepList: %v", err)
	}
	if backing.depLists != 0 {
		t.Errorf("after a pass the stop overtook, DepList read the store %d time(s), want the cache's answer", backing.depLists)
	}
}

// TestReconcileLeavesARecordReopenedAfterItsRead pins the guards over a close a
// read confirmed: a local write during the pass can be newer than the read that
// says closed, and then the write wins, also while its refresh is under way.
func TestReconcileLeavesARecordReopenedAfterItsRead(t *testing.T) {
	t.Parallel()
	open := "open"
	reopen := func(cache *CachingStore, id string) error { return cache.Reopen(id) }
	for _, tc := range []struct {
		name     string
		inFlight bool
		reopen   func(cache *CachingStore, id string) error
	}{
		{"Reopen is done", false, reopen},
		{"Reopen is in flight", true, reopen},
		{"Update is in flight", true, func(cache *CachingStore, id string) error {
			return cache.Update(id, UpdateOpts{Status: &open})
		}},
		{"Tx.Update is in flight", true, func(cache *CachingStore, id string) error {
			return cache.Tx("reopen", func(tx Tx) error { return tx.Update(id, UpdateOpts{Status: &open}) })
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mem := NewMemStore()
			seed, err := mem.Create(Bead{Title: "reopened"})
			if err != nil {
				t.Fatal(err)
			}
			backing := &getHookStore{Store: mem}
			rec := &closeEventRecorder{}
			cache := NewCachingStoreForTest(backing, rec.onChange(t))
			if err := cache.Prime(context.Background()); err != nil {
				t.Fatal(err)
			}
			if err := mem.Close(seed.ID); err != nil {
				t.Fatal(err)
			}
			// The cache holds the record as in progress, so that an Update to
			// open reaches the store.
			cache.mu.Lock()
			held := cache.beads[seed.ID]
			held.Status = "in_progress"
			cache.beads[seed.ID] = held
			cache.mu.Unlock()
			reopened, merged := make(chan error, 1), make(chan struct{})
			// The hook runs once the pass's read has its answer, the closed row.
			backing.onGet = func(id string) {
				if !tc.inFlight {
					reopened <- tc.reopen(cache, id)
					return
				}
				committed := make(chan struct{})
				backing.onGet = func(string) { // the reopen's own refresh
					close(committed)
					<-merged
				}
				go func() { reopened <- tc.reopen(cache, id) }()
				<-committed
			}

			cache.runReconciliation()
			close(merged)
			if err := <-reopened; err != nil {
				t.Fatalf("reopening: %v", err)
			}

			if n := rec.count("bead.closed", seed.ID, ""); n != 0 {
				t.Errorf("announced %d closes of a record that was reopened after the read, want none: %s", n, rec)
			}
			if b, err := cache.Get(seed.ID); err != nil || b.Status != "open" {
				t.Errorf("Get = %q, %v, want the reopened record", b.Status, err)
			}
		})
	}
}

// TestReconcileLeavesTheRowOfAnUnreadRecordAlone pins that a pass which did not
// read a record does not write its older copy over what a live list has
// installed and announced since.
func TestReconcileLeavesTheRowOfAnUnreadRecordAlone(t *testing.T) {
	t.Parallel()
	mem := NewMemStore()
	var seeds []string
	for range 2 {
		b, err := mem.Create(Bead{Title: "closed elsewhere"})
		if err != nil {
			t.Fatal(err)
		}
		seeds = append(seeds, b.ID)
	}
	backing := &getHookStore{Store: mem}
	rec := &closeEventRecorder{}
	cache := NewCachingStoreForTest(backing, rec.onChange(t))
	if err := cache.Prime(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, id := range seeds {
		if err := mem.Close(id); err != nil {
			t.Fatal(err)
		}
	}
	// During the pass's first read; the stop leaves the other record unread.
	backing.onGet = func(string) {
		if _, err := cache.List(ListQuery{Status: "open", Live: true}); err != nil {
			t.Errorf("live List: %v", err)
		}
		cache.StopReconciler()
	}

	cache.runReconciliation()

	for _, id := range seeds {
		assertClosedExactlyOnce(t, rec, id, "after the pass")
		if n := rec.count("bead.updated", id, "open"); n != 0 {
			t.Errorf("announced %s as open after its close", id)
		}
	}
	if held := cachedOpen(cache); len(held) != 0 {
		t.Errorf("the cache holds %v as open, want none", held)
	}
}

// TestReconcileKeepsTheDirtyMarkOfAnUnreadRecord pins that a cached row the
// pass puts back because no read answered for it stays known-stale. With its
// mark cleared the cache serves the stale row as current.
func TestReconcileKeepsTheDirtyMarkOfAnUnreadRecord(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		unread func(cache *CachingStore, backing *droppingListStore, id string)
	}{
		{"its read failed", func(_ *CachingStore, backing *droppingListStore, id string) {
			backing.getErr = map[string]error{id: errors.New("dolt: connection reset")}
		}},
		{"its read returned another record", func(_ *CachingStore, backing *droppingListStore, id string) {
			backing.getOverride = map[string]Bead{id: {ID: "wrong-id", Status: "open"}}
		}},
		{"the stop came first", func(cache *CachingStore, _ *droppingListStore, _ string) { cache.StopReconciler() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mem := NewMemStore()
			seed, err := mem.Create(Bead{Title: "closed elsewhere"})
			if err != nil {
				t.Fatal(err)
			}
			backing := &droppingListStore{Store: mem}
			cache := NewCachingStoreForTest(backing, nil)
			if err := cache.Prime(context.Background()); err != nil {
				t.Fatal(err)
			}
			if err := mem.Close(seed.ID); err != nil {
				t.Fatal(err)
			}
			cache.mu.Lock()
			cache.markDirtyLocked(seed.ID)
			cache.mu.Unlock()
			tc.unread(cache, backing, seed.ID)

			cache.runReconciliation()

			assertStillCached(t, cache, []string{seed.ID})
			if rows, ok := cache.CachedList(ListQuery{Status: "open"}); ok {
				t.Errorf("the cache answers with %d open records, want it to decline: it knows its row is stale", len(rows))
			}
			backing.getErr, backing.getOverride = nil, nil
			if rows, err := cache.List(ListQuery{Status: "open"}); err != nil || len(rows) != 0 {
				t.Errorf("List = %d open records, %v, want none: the record is closed", len(rows), err)
			}
		})
	}
}
