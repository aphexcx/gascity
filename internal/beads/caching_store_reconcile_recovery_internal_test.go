package beads

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"sync"
	"testing"

	beadslib "github.com/steveyegge/beads"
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

// countingBatchBackingStore wraps a MemStore and implements ExactBatchGetter so
// tests can count exact List, Get, and GetExactBatch calls and inspect batch
// sizes.
type countingBatchBackingStore struct {
	*MemStore

	mu                          sync.Mutex
	dropFromList                map[string]struct{}
	listCalls                   int
	getCalls                    int
	batchCalls                  [][]string
	batchErr                    error
	bdStyleMissingToUnresolved  bool
	getErr                      map[string]error
	forcedUnresolved            map[string]struct{}
	overrideBatchWrongIDForTest map[string]Bead
}

var _ ExactBatchGetter = (*countingBatchBackingStore)(nil)

func (s *countingBatchBackingStore) resetCounts() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.listCalls = 0
	s.getCalls = 0
	s.batchCalls = nil
}

func (s *countingBatchBackingStore) counts() (listCalls, getCalls int, batchCalls [][]string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	copied := make([][]string, len(s.batchCalls))
	for i, c := range s.batchCalls {
		copied[i] = append([]string(nil), c...)
	}
	return s.listCalls, s.getCalls, copied
}

func (s *countingBatchBackingStore) List(query ListQuery) ([]Bead, error) {
	s.mu.Lock()
	s.listCalls++
	drop := s.dropFromList
	s.mu.Unlock()
	all, err := s.MemStore.List(query)
	if err != nil || len(drop) == 0 {
		return all, err
	}
	filtered := make([]Bead, 0, len(all))
	for _, b := range all {
		if _, skip := drop[b.ID]; skip {
			continue
		}
		filtered = append(filtered, b)
	}
	return filtered, nil
}

func (s *countingBatchBackingStore) Get(id string) (Bead, error) {
	s.mu.Lock()
	s.getCalls++
	err := s.getErr[id]
	s.mu.Unlock()
	if err != nil {
		return Bead{}, err
	}
	return s.MemStore.Get(id)
}

func (s *countingBatchBackingStore) GetExactBatch(ids []string) (map[string]Bead, []string, error) {
	s.mu.Lock()
	s.batchCalls = append(s.batchCalls, append([]string(nil), ids...))
	batchErr := s.batchErr
	bdStyle := s.bdStyleMissingToUnresolved
	forcedUnresolved := s.forcedUnresolved
	wrongOverrides := s.overrideBatchWrongIDForTest
	s.mu.Unlock()

	if batchErr != nil {
		return nil, nil, batchErr
	}
	found := make(map[string]Bead, len(ids))
	var unresolved []string
	for _, id := range ids {
		if _, force := forcedUnresolved[id]; force {
			unresolved = append(unresolved, id)
			continue
		}
		if wrong, ok := wrongOverrides[id]; ok {
			found[id] = cloneBead(wrong)
			continue
		}
		b, err := s.MemStore.Get(id)
		switch {
		case err == nil:
			found[id] = cloneBead(b)
		case errors.Is(err, ErrNotFound):
			if bdStyle {
				unresolved = append(unresolved, id)
			}
		default:
			unresolved = append(unresolved, id)
		}
	}
	return found, unresolved, nil
}

// nonBatchStore hides ExactBatchGetter behind the plain Store interface so it
// acts as a reference oracle for the per-ID Get loop.
type nonBatchStore struct {
	Store
}

// countingNativeStorage wraps nativeDoltMemStorage to count SearchIssues calls
// and capture the IDs filter on each call.
type countingNativeStorage struct {
	*nativeDoltMemStorage

	mu          sync.Mutex
	searchCalls int
	idBatches   [][]string
	corruptIDs  map[string]struct{}
}

func (s *countingNativeStorage) resetCounts() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.searchCalls = 0
	s.idBatches = nil
}

func (s *countingNativeStorage) counts() (searchCalls int, idBatches [][]string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	copied := make([][]string, len(s.idBatches))
	for i, b := range s.idBatches {
		copied[i] = append([]string(nil), b...)
	}
	return s.searchCalls, copied
}

func (s *countingNativeStorage) SearchIssues(ctx context.Context, query string, filter beadslib.IssueFilter) ([]*beadslib.Issue, error) {
	s.mu.Lock()
	s.searchCalls++
	if len(filter.IDs) > 0 {
		s.idBatches = append(s.idBatches, append([]string(nil), filter.IDs...))
	}
	corrupt := s.corruptIDs
	s.mu.Unlock()

	issues, err := s.nativeDoltMemStorage.SearchIssues(ctx, query, filter)
	if err != nil || len(corrupt) == 0 {
		return issues, err
	}
	for _, iss := range issues {
		if iss == nil {
			continue
		}
		if _, bad := corrupt[iss.ID]; bad {
			iss.Metadata = json.RawMessage(`{not-json`)
		}
	}
	return issues, nil
}

func seedBulkCloseFixture(t *testing.T, store Store, closeCount, survivorCount int, parentID string) (toClose, survivors []Bead) {
	t.Helper()
	toClose = make([]Bead, 0, closeCount)
	for i := range closeCount {
		b, err := store.Create(Bead{
			Title:     fmt.Sprintf("notice-%04d", i),
			Type:      "message",
			ParentID:  parentID,
			Ephemeral: i%2 == 0,
		})
		if err != nil {
			t.Fatalf("Create notice %d: %v", i, err)
		}
		toClose = append(toClose, b)
	}
	survivors = make([]Bead, 0, survivorCount)
	for i := range survivorCount {
		b, err := store.Create(Bead{
			Title:    fmt.Sprintf("survivor-%02d", i),
			Type:     "task",
			ParentID: parentID,
		})
		if err != nil {
			t.Fatalf("Create survivor %d: %v", i, err)
		}
		survivors = append(survivors, b)
	}
	return toClose, survivors
}

func closeAllWithMetadata(t *testing.T, store Store, items []Bead) {
	t.Helper()
	closedStatus := "closed"
	for i, b := range items {
		if err := store.Update(b.ID, UpdateOpts{
			Status: &closedStatus,
			Metadata: map[string]string{
				"gc.close_reason": "archived",
				"batch_seq":       fmt.Sprintf("%d", i),
			},
		}); err != nil {
			t.Fatalf("close %s: %v", b.ID, err)
		}
	}
}

func assertBatchBounds(t *testing.T, totalIDs int, batches [][]string) {
	t.Helper()
	if len(batches) == 0 {
		t.Fatalf("expected batched lookups for %d missing IDs, got 0 batch calls", totalIDs)
	}
	// With batch size in [100, 200], ceil(totalIDs/100) is the hard upper bound.
	maxBatches := (totalIDs + 99) / 100
	if len(batches) > maxBatches {
		t.Fatalf("batch calls = %d, want <= %d for %d IDs", len(batches), maxBatches, totalIDs)
	}
	seenTotal := 0
	for i, chunk := range batches {
		if len(chunk) == 0 || len(chunk) > 200 {
			t.Fatalf("batch[%d] size = %d, want in [1, 200]", i, len(chunk))
		}
		if i < len(batches)-1 && len(chunk) < 100 {
			t.Fatalf("non-final batch[%d] size = %d, want in [100, 200]", i, len(chunk))
		}
		seenTotal += len(chunk)
	}
	if seenTotal != totalIDs {
		t.Fatalf("total IDs queried across batches = %d, want %d", seenTotal, totalIDs)
	}
}

// TestReconcileAfter800ClosesUsesBoundedBatchCallsAndEmitsSameEvents verifies
// that reconciling after 800 external closes uses bounded batch lookups
// (100-200 IDs per query; <= 1 List + ceil(800/100) = 9 backing calls, 7 at
// batch size 150) instead of 800 per-ID Gets, and emits the exact same
// bead.closed events and payloads as the per-ID loop.
func TestReconcileAfter800ClosesUsesBoundedBatchCallsAndEmitsSameEvents(t *testing.T) {
	t.Parallel()

	const (
		closeCount    = 800
		survivorCount = 5
	)

	t.Run("exact_batch_spy_matches_per_id_loop", func(t *testing.T) {
		t.Parallel()

		backing := &countingBatchBackingStore{MemStore: NewMemStore()}
		refMem := NewMemStore()

		toClose, survivors := seedBulkCloseFixture(t, backing.MemStore, closeCount, survivorCount, "")
		refToClose, _ := seedBulkCloseFixture(t, refMem, closeCount, survivorCount, "")

		gotClosed := make(map[string]Bead, closeCount)
		var gotOrder []string
		cache := NewCachingStoreForTest(backing, func(eventType, beadID string, payload json.RawMessage) {
			if eventType != "bead.closed" {
				t.Errorf("unexpected event %q for %s", eventType, beadID)
				return
			}
			b, ok := DecodeBeadEventPayload(payload)
			if !ok {
				t.Errorf("failed to decode bead.closed payload for %s", beadID)
				return
			}
			gotClosed[beadID] = b
			gotOrder = append(gotOrder, beadID)
		})

		refClosed := make(map[string]Bead, closeCount)
		refCache := NewCachingStoreForTest(nonBatchStore{Store: refMem}, func(eventType, beadID string, payload json.RawMessage) {
			if eventType == "bead.closed" {
				if b, ok := DecodeBeadEventPayload(payload); ok {
					refClosed[beadID] = b
				}
			}
		})

		if err := cache.Prime(context.Background()); err != nil {
			t.Fatalf("Prime batch cache: %v", err)
		}
		if err := refCache.Prime(context.Background()); err != nil {
			t.Fatalf("Prime ref cache: %v", err)
		}

		closeAllWithMetadata(t, backing.MemStore, toClose)
		closeAllWithMetadata(t, refMem, refToClose)

		backing.resetCounts()
		cache.runReconciliation()
		refCache.runReconciliation()

		listCalls, getCalls, batchCalls := backing.counts()
		if listCalls != 1 {
			t.Fatalf("listCalls = %d, want 1", listCalls)
		}
		if getCalls != 0 {
			t.Fatalf("getCalls = %d, want 0 (expected batched lookups instead of per-ID Get)", getCalls)
		}
		assertBatchBounds(t, closeCount, batchCalls)
		if totalCalls := listCalls + getCalls + len(batchCalls); totalCalls > 9 {
			t.Fatalf("total backing calls = %d, want <= 9 (1 List + <= 8 batch calls)", totalCalls)
		}

		if len(gotOrder) != closeCount || len(gotClosed) != closeCount {
			t.Fatalf("emitted %d bead.closed events (%d unique), want %d", len(gotOrder), len(gotClosed), closeCount)
		}
		if len(refClosed) != closeCount {
			t.Fatalf("reference emitted %d bead.closed events, want %d", len(refClosed), closeCount)
		}
		for i, orig := range toClose {
			got, ok := gotClosed[orig.ID]
			if !ok {
				t.Fatalf("missing bead.closed event for %s", orig.ID)
			}
			ref, ok := refClosed[refToClose[i].ID]
			if !ok {
				t.Fatalf("reference missing bead.closed event for %s", refToClose[i].ID)
			}
			if got.Status != "closed" || got.Status != ref.Status {
				t.Fatalf("bead %s status = %q, ref = %q, want closed", orig.ID, got.Status, ref.Status)
			}
			if got.Title != ref.Title || !reflect.DeepEqual(got.Metadata, ref.Metadata) {
				t.Fatalf("bead %s event payload differs from per-ID loop: got title=%q meta=%v, ref title=%q meta=%v",
					orig.ID, got.Title, got.Metadata, ref.Title, ref.Metadata)
			}
			assertNotCached(t, cache, orig.ID)
		}
		for _, surv := range survivors {
			if _, closed := gotClosed[surv.ID]; closed {
				t.Fatalf("survivor %s wrongly emitted bead.closed", surv.ID)
			}
			if _, err := cache.Get(surv.ID); err != nil {
				t.Fatalf("survivor %s missing after reconcile: %v", surv.ID, err)
			}
		}
	})

	t.Run("native_dolt_store", func(t *testing.T) {
		t.Parallel()

		storage := &countingNativeStorage{nativeDoltMemStorage: newNativeDoltMemStorage()}
		native := newNativeDoltStoreForTest(storage)
		toClose, survivors := seedBulkCloseFixture(t, storage.store, closeCount, survivorCount, "")

		closedEvents := make(map[string]Bead, closeCount)
		cache := NewCachingStoreForTest(native, func(eventType, beadID string, payload json.RawMessage) {
			if eventType == "bead.closed" {
				if b, ok := DecodeBeadEventPayload(payload); ok {
					closedEvents[beadID] = b
				}
			}
		})
		if err := cache.Prime(context.Background()); err != nil {
			t.Fatalf("Prime native cache: %v", err)
		}

		closeAllWithMetadata(t, storage.store, toClose)

		storage.resetCounts()
		cache.runReconciliation()

		searchCalls, idBatches := storage.counts()
		assertBatchBounds(t, closeCount, idBatches)
		// 1 full-scan SearchIssues (List) + len(idBatches) batched ID SearchIssues.
		if searchCalls != 1+len(idBatches) {
			t.Fatalf("SearchIssues calls = %d, want %d (1 list + %d batch calls)", searchCalls, 1+len(idBatches), len(idBatches))
		}
		if searchCalls > 9 {
			t.Fatalf("SearchIssues calls = %d, want <= 9 for %d closes", searchCalls, closeCount)
		}
		if len(closedEvents) != closeCount {
			t.Fatalf("emitted %d bead.closed events, want %d", len(closedEvents), closeCount)
		}
		for _, orig := range toClose {
			b, ok := closedEvents[orig.ID]
			if !ok {
				t.Fatalf("missing bead.closed for %s", orig.ID)
			}
			if b.Status != "closed" || b.Metadata["gc.close_reason"] != "archived" {
				t.Fatalf("bead %s closed payload = %+v, want status=closed and close_reason=archived", orig.ID, b)
			}
			assertNotCached(t, cache, orig.ID)
		}
		for _, surv := range survivors {
			if _, err := cache.Get(surv.ID); err != nil {
				t.Fatalf("survivor %s missing after native reconcile: %v", surv.ID, err)
			}
		}
	})
}

// TestLiveListRefreshAfter800ClosesUsesBoundedBatchCallsAndEmitsSameEvents
// covers CachingStore.refreshCachedBeads (both staleLiveCacheIDs and
// staleParentCacheIDs), which caused 768 sequential backing.Get calls on a
// live scan immediately after a bulk archive.
func TestLiveListRefreshAfter800ClosesUsesBoundedBatchCallsAndEmitsSameEvents(t *testing.T) {
	t.Parallel()

	t.Run("stale_live_cache_ids", func(t *testing.T) {
		t.Parallel()

		const (
			closeCount    = 800
			survivorCount = 5
		)
		backing := &countingBatchBackingStore{MemStore: NewMemStore()}
		toClose, survivors := seedBulkCloseFixture(t, backing.MemStore, closeCount, survivorCount, "")

		var closedIDs []string
		closedPayloads := make(map[string]Bead, closeCount)
		cache := NewCachingStoreForTest(backing, func(eventType, beadID string, payload json.RawMessage) {
			if eventType == "bead.closed" {
				closedIDs = append(closedIDs, beadID)
				if b, ok := DecodeBeadEventPayload(payload); ok {
					closedPayloads[beadID] = b
				}
			}
		})
		if err := cache.Prime(context.Background()); err != nil {
			t.Fatalf("Prime: %v", err)
		}
		closeAllWithMetadata(t, backing.MemStore, toClose)

		backing.resetCounts()
		got, err := cache.List(ListQuery{AllowScan: true, Live: true, TierMode: TierBoth})
		if err != nil {
			t.Fatalf("Live List: %v", err)
		}
		if len(got) != survivorCount {
			t.Fatalf("Live List returned %d beads, want %d survivors", len(got), survivorCount)
		}

		listCalls, getCalls, batchCalls := backing.counts()
		if listCalls != 1 {
			t.Fatalf("listCalls = %d, want 1", listCalls)
		}
		if getCalls != 0 {
			t.Fatalf("getCalls = %d, want 0", getCalls)
		}
		assertBatchBounds(t, closeCount, batchCalls)
		if len(closedIDs) != closeCount || len(closedPayloads) != closeCount {
			t.Fatalf("emitted %d bead.closed events (%d unique), want %d", len(closedIDs), len(closedPayloads), closeCount)
		}
		for _, orig := range toClose {
			b := closedPayloads[orig.ID]
			if b.Status != "closed" || b.Metadata["gc.close_reason"] != "archived" {
				t.Fatalf("closed payload for %s = %+v, want fresh closed row", orig.ID, b)
			}
		}

		// Subsequent reconcile must evict the already-absorbed closed rows without
		// re-emitting duplicate bead.closed events or issuing extra Gets.
		backing.resetCounts()
		cache.runReconciliation()
		if len(closedIDs) != closeCount {
			t.Fatalf("after reconcile total bead.closed events = %d, want %d (no duplicates)", len(closedIDs), closeCount)
		}
		_, reconcileGets, reconcileBatches := backing.counts()
		if reconcileGets != 0 || len(reconcileBatches) != 0 {
			t.Fatalf("post-refresh reconcile made gets=%d batches=%d, want 0, 0", reconcileGets, len(reconcileBatches))
		}
		for _, surv := range survivors {
			if _, err := cache.Get(surv.ID); err != nil {
				t.Fatalf("survivor %s missing: %v", surv.ID, err)
			}
		}
	})

	t.Run("stale_parent_cache_ids", func(t *testing.T) {
		t.Parallel()

		const (
			closeCount    = 250
			survivorCount = 3
		)
		backing := &countingBatchBackingStore{MemStore: NewMemStore()}
		parent, err := backing.Create(Bead{Title: "batch-parent", Type: "epic"})
		if err != nil {
			t.Fatalf("Create parent: %v", err)
		}
		toClose, _ := seedBulkCloseFixture(t, backing.MemStore, closeCount, survivorCount, parent.ID)

		var closedIDs []string
		cache := NewCachingStoreForTest(backing, func(eventType, beadID string, _ json.RawMessage) {
			if eventType == "bead.closed" {
				closedIDs = append(closedIDs, beadID)
			}
		})
		if err := cache.Prime(context.Background()); err != nil {
			t.Fatalf("Prime: %v", err)
		}
		closeAllWithMetadata(t, backing.MemStore, toClose)

		backing.resetCounts()
		got, err := cache.List(ListQuery{ParentID: parent.ID})
		if err != nil {
			t.Fatalf("Parent List: %v", err)
		}
		if len(got) != survivorCount {
			t.Fatalf("Parent List returned %d children, want %d survivors", len(got), survivorCount)
		}
		listCalls, getCalls, batchCalls := backing.counts()
		if listCalls != 1 || getCalls != 0 {
			t.Fatalf("listCalls=%d getCalls=%d, want 1, 0", listCalls, getCalls)
		}
		assertBatchBounds(t, closeCount, batchCalls)
		if len(closedIDs) != closeCount {
			t.Fatalf("emitted %d bead.closed events, want %d", len(closedIDs), closeCount)
		}
	})
}

// TestBatchLookupWithOneMissingIDHandlesTheRest verifies that a batch containing
// a truly deleted/missing ID still handles every other bead in the batch
// (closed beads emit fresh close events, alive dropped beads are recovered, and
// the missing ID gets the exact same result as per-ID Get returning ErrNotFound).
func TestBatchLookupWithOneMissingIDHandlesTheRest(t *testing.T) {
	t.Parallel()

	t.Run("reconcile_authoritative_batch", func(t *testing.T) {
		t.Parallel()

		backing := &countingBatchBackingStore{MemStore: NewMemStore()}
		items, _ := seedBulkCloseFixture(t, backing.MemStore, 120, 2, "")
		closedItems := items[:118]
		goneItem := items[118]
		aliveDropped := items[119]

		closedEvents := make(map[string]Bead, 119)
		cache := NewCachingStoreForTest(backing, func(eventType, beadID string, payload json.RawMessage) {
			if eventType == "bead.closed" {
				if b, ok := DecodeBeadEventPayload(payload); ok {
					closedEvents[beadID] = b
				}
			}
		})
		if err := cache.Prime(context.Background()); err != nil {
			t.Fatalf("Prime: %v", err)
		}

		closeAllWithMetadata(t, backing.MemStore, closedItems)
		if err := backing.Delete(goneItem.ID); err != nil {
			t.Fatalf("Delete goneItem: %v", err)
		}
		backing.dropFromList = map[string]struct{}{aliveDropped.ID: {}}

		backing.resetCounts()
		cache.runReconciliation()

		listCalls, getCalls, batchCalls := backing.counts()
		if listCalls != 1 || len(batchCalls) != 1 || getCalls != 0 {
			t.Fatalf("calls: list=%d batch=%d get=%d, want 1, 1, 0", listCalls, len(batchCalls), getCalls)
		}
		if len(closedEvents) != 119 {
			t.Fatalf("emitted %d bead.closed events, want 119 (118 closed + 1 gone)", len(closedEvents))
		}
		for _, c := range closedItems {
			b, ok := closedEvents[c.ID]
			if !ok || b.Metadata["gc.close_reason"] != "archived" {
				t.Fatalf("closed item %s event = %+v, want archived close payload", c.ID, b)
			}
			assertNotCached(t, cache, c.ID)
		}
		if b, ok := closedEvents[goneItem.ID]; !ok || b.Status != "closed" {
			t.Fatalf("truly gone item %s event = %+v (ok=%v), want synthetic bead.closed", goneItem.ID, b, ok)
		}
		assertNotCached(t, cache, goneItem.ID)
		if _, closed := closedEvents[aliveDropped.ID]; closed {
			t.Fatalf("alive dropped item %s wrongly emitted bead.closed", aliveDropped.ID)
		}
		if got, err := cache.Get(aliveDropped.ID); err != nil || got.Status == "closed" {
			t.Fatalf("alive dropped item after reconcile = (%+v, %v), want open", got, err)
		}
		if stats := cache.Stats(); stats.ReconcileRecoveries != 1 || stats.ReconcileCloseDeferrals != 0 {
			t.Fatalf("stats recoveries=%d deferrals=%d, want 1, 0", stats.ReconcileRecoveries, stats.ReconcileCloseDeferrals)
		}
	})

	t.Run("reconcile_bd_style_unresolved", func(t *testing.T) {
		t.Parallel()

		backing := &countingBatchBackingStore{
			MemStore:                   NewMemStore(),
			bdStyleMissingToUnresolved: true,
		}
		items, _ := seedBulkCloseFixture(t, backing.MemStore, 120, 1, "")
		closedItems := items[:118]
		goneItem := items[118]
		aliveDropped := items[119]

		closedEvents := make(map[string]Bead, 119)
		cache := NewCachingStoreForTest(backing, func(eventType, beadID string, payload json.RawMessage) {
			if eventType == "bead.closed" {
				if b, ok := DecodeBeadEventPayload(payload); ok {
					closedEvents[beadID] = b
				}
			}
		})
		if err := cache.Prime(context.Background()); err != nil {
			t.Fatalf("Prime: %v", err)
		}

		closeAllWithMetadata(t, backing.MemStore, closedItems)
		if err := backing.Delete(goneItem.ID); err != nil {
			t.Fatalf("Delete goneItem: %v", err)
		}
		backing.dropFromList = map[string]struct{}{aliveDropped.ID: {}}

		backing.resetCounts()
		cache.runReconciliation()

		listCalls, getCalls, batchCalls := backing.counts()
		if listCalls != 1 || len(batchCalls) != 1 || getCalls != 1 {
			t.Fatalf("calls: list=%d batch=%d get=%d, want 1, 1, 1 (only the 1 unresolved ID)", listCalls, len(batchCalls), getCalls)
		}
		if len(closedEvents) != 119 {
			t.Fatalf("emitted %d bead.closed events, want 119", len(closedEvents))
		}
		assertNotCached(t, cache, goneItem.ID)
		if got, err := cache.Get(aliveDropped.ID); err != nil || got.Status == "closed" {
			t.Fatalf("alive dropped item = (%+v, %v), want open", got, err)
		}
	})

	t.Run("live_list_refresh_handles_closed_gone_and_alive", func(t *testing.T) {
		t.Parallel()

		backing := &countingBatchBackingStore{MemStore: NewMemStore()}
		items, _ := seedBulkCloseFixture(t, backing.MemStore, 120, 2, "")
		closedItems := items[:118]
		goneItem := items[118]
		aliveDropped := items[119]

		closedEvents := make(map[string]Bead, 118)
		cache := NewCachingStoreForTest(backing, func(eventType, beadID string, payload json.RawMessage) {
			if eventType == "bead.closed" {
				if b, ok := DecodeBeadEventPayload(payload); ok {
					closedEvents[beadID] = b
				}
			}
		})
		if err := cache.Prime(context.Background()); err != nil {
			t.Fatalf("Prime: %v", err)
		}

		closeAllWithMetadata(t, backing.MemStore, closedItems)
		if err := backing.Delete(goneItem.ID); err != nil {
			t.Fatalf("Delete goneItem: %v", err)
		}
		backing.dropFromList = map[string]struct{}{aliveDropped.ID: {}}

		backing.resetCounts()
		if _, err := cache.List(ListQuery{AllowScan: true, Live: true, TierMode: TierBoth}); err != nil {
			t.Fatalf("Live List: %v", err)
		}

		listCalls, getCalls, batchCalls := backing.counts()
		if listCalls != 1 || len(batchCalls) != 1 || getCalls != 0 {
			t.Fatalf("calls: list=%d batch=%d get=%d, want 1, 1, 0", listCalls, len(batchCalls), getCalls)
		}
		if len(closedEvents) != 118 {
			t.Fatalf("emitted %d bead.closed events, want 118", len(closedEvents))
		}
		assertNotCached(t, cache, goneItem.ID)
		if _, err := cache.Get(goneItem.ID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("Get(goneItem) = %v, want ErrNotFound", err)
		}
		if got, err := cache.Get(aliveDropped.ID); err != nil || got.Status == "closed" {
			t.Fatalf("alive dropped item = (%+v, %v), want open", got, err)
		}
	})

	t.Run("native_dolt_store_one_missing_and_one_corrupt_row", func(t *testing.T) {
		t.Parallel()

		storage := &countingNativeStorage{nativeDoltMemStorage: newNativeDoltMemStorage()}
		native := newNativeDoltStoreForTest(storage)
		items, _ := seedBulkCloseFixture(t, storage.store, 12, 1, "")
		closedItems := items[:10]
		goneItem := items[10]
		corruptItem := items[11]

		closedEvents := make(map[string]Bead, 11)
		cache := NewCachingStoreForTest(native, func(eventType, beadID string, payload json.RawMessage) {
			if eventType == "bead.closed" {
				if b, ok := DecodeBeadEventPayload(payload); ok {
					closedEvents[beadID] = b
				}
			}
		})
		if err := cache.Prime(context.Background()); err != nil {
			t.Fatalf("Prime: %v", err)
		}

		closeAllWithMetadata(t, storage.store, closedItems)
		if err := storage.store.Delete(goneItem.ID); err != nil {
			t.Fatalf("Delete goneItem: %v", err)
		}
		closeAllWithMetadata(t, storage.store, []Bead{corruptItem})
		storage.corruptIDs = map[string]struct{}{corruptItem.ID: {}}

		storage.resetCounts()
		cache.runReconciliation()

		searchCalls, idBatches := storage.counts()
		// 1 List + 1 batch lookup (12 IDs) + 1 fallback Get for the single corrupt row.
		if searchCalls != 3 || len(idBatches) != 2 {
			t.Fatalf("SearchIssues calls=%d idBatches=%v, want 3 total (1 list, 1 batch of 12, 1 per-ID fallback)", searchCalls, idBatches)
		}
		if len(idBatches[0]) != 12 || !slices.Equal(idBatches[1], []string{corruptItem.ID}) {
			t.Fatalf("idBatches = %v, want batch of 12 then [%s]", idBatches, corruptItem.ID)
		}
		if len(closedEvents) != 11 {
			t.Fatalf("emitted %d bead.closed events, want 11 (10 closed + 1 gone; corrupt row deferred)", len(closedEvents))
		}
		if _, closed := closedEvents[corruptItem.ID]; closed {
			t.Fatalf("corrupt item %s should have had its close deferred", corruptItem.ID)
		}
		if stats := cache.Stats(); stats.ReconcileCloseDeferrals != 1 {
			t.Fatalf("ReconcileCloseDeferrals = %d, want 1", stats.ReconcileCloseDeferrals)
		}
	})
}

// TestEmptyBatchLookupMakesNoBackingCall verifies that reconciling or live-list
// refreshing with no missing IDs, as well as calling GetExactBatch with an empty
// slice on supported stores, issues zero backing lookup calls.
func TestEmptyBatchLookupMakesNoBackingCall(t *testing.T) {
	t.Parallel()

	t.Run("reconcile_and_live_list_nothing_missing", func(t *testing.T) {
		t.Parallel()

		backing := &countingBatchBackingStore{MemStore: NewMemStore()}
		seedBulkCloseFixture(t, backing.MemStore, 0, 10, "")

		cache := NewCachingStoreForTest(backing, nil)
		if err := cache.Prime(context.Background()); err != nil {
			t.Fatalf("Prime: %v", err)
		}

		backing.resetCounts()
		cache.runReconciliation()
		listCalls, getCalls, batchCalls := backing.counts()
		if listCalls != 1 || getCalls != 0 || len(batchCalls) != 0 {
			t.Fatalf("reconcile with nothing missing: list=%d get=%d batch=%d, want 1, 0, 0", listCalls, getCalls, len(batchCalls))
		}

		backing.resetCounts()
		if _, err := cache.List(ListQuery{AllowScan: true, Live: true, TierMode: TierBoth}); err != nil {
			t.Fatalf("Live List: %v", err)
		}
		listCalls, getCalls, batchCalls = backing.counts()
		if listCalls != 1 || getCalls != 0 || len(batchCalls) != 0 {
			t.Fatalf("live list with nothing missing: list=%d get=%d batch=%d, want 1, 0, 0", listCalls, getCalls, len(batchCalls))
		}
	})

	t.Run("native_dolt_store_empty_batch", func(t *testing.T) {
		t.Parallel()

		storage := &countingNativeStorage{nativeDoltMemStorage: newNativeDoltMemStorage()}
		var store Store = newNativeDoltStoreForTest(storage)
		getter, ok := store.(ExactBatchGetter)
		if !ok {
			t.Fatalf("*NativeDoltStore does not implement ExactBatchGetter")
		}
		for _, empty := range [][]string{nil, {}} {
			found, unresolved, err := getter.GetExactBatch(empty)
			if err != nil {
				t.Fatalf("GetExactBatch(%v) error: %v", empty, err)
			}
			if len(found) != 0 || len(unresolved) != 0 {
				t.Fatalf("GetExactBatch(%v) = (%v, %v), want empty", empty, found, unresolved)
			}
		}
		searchCalls, _ := storage.counts()
		if searchCalls != 0 {
			t.Fatalf("empty GetExactBatch made %d SearchIssues calls, want 0", searchCalls)
		}
	})

	t.Run("sqlite_store_empty_and_mixed_batch", func(t *testing.T) {
		t.Parallel()

		store, err := OpenSQLiteStore(t.TempDir())
		if err != nil {
			t.Fatalf("OpenSQLiteStore: %v", err)
		}
		sqliteStore := store.(*SQLiteStore)
		t.Cleanup(func() { _ = sqliteStore.CloseStore() })

		getter, ok := store.(ExactBatchGetter)
		if !ok {
			t.Fatalf("*SQLiteStore does not implement ExactBatchGetter")
		}
		found, unresolved, err := getter.GetExactBatch(nil)
		if err != nil || len(found) != 0 || len(unresolved) != 0 {
			t.Fatalf("GetExactBatch(nil) = (%v, %v, %v), want empty, nil, nil", found, unresolved, err)
		}

		openBead, err := sqliteStore.Create(Bead{Title: "open"})
		if err != nil {
			t.Fatalf("Create open: %v", err)
		}
		closedBead, err := sqliteStore.Create(Bead{Title: "closed"})
		if err != nil {
			t.Fatalf("Create closed: %v", err)
		}
		if err := sqliteStore.Close(closedBead.ID); err != nil {
			t.Fatalf("Close: %v", err)
		}

		found, unresolved, err = getter.GetExactBatch([]string{openBead.ID, closedBead.ID, "sq-missing", closedBead.ID})
		if err != nil {
			t.Fatalf("GetExactBatch mixed: %v", err)
		}
		if len(unresolved) != 0 {
			t.Fatalf("unresolved = %v, want empty", unresolved)
		}
		gotIDs := make([]string, 0, len(found))
		for id := range found {
			gotIDs = append(gotIDs, id)
		}
		sort.Strings(gotIDs)
		wantIDs := []string{openBead.ID, closedBead.ID}
		sort.Strings(wantIDs)
		if !slices.Equal(gotIDs, wantIDs) {
			t.Fatalf("found IDs = %v, want %v", gotIDs, wantIDs)
		}
		if found[closedBead.ID].Status != "closed" {
			t.Fatalf("closed bead status = %q, want closed", found[closedBead.ID].Status)
		}
	})
}

// TestReconcileBatchErrorDefersChunkWithoutPerIDStorm verifies that a backing
// batch read error defers closing every bead in the failed chunk without
// falling back to N sequential single-ID Gets against an already failing store.
func TestReconcileBatchErrorDefersChunkWithoutPerIDStorm(t *testing.T) {
	t.Parallel()

	backing := &countingBatchBackingStore{MemStore: NewMemStore()}
	toClose, _ := seedBulkCloseFixture(t, backing.MemStore, 120, 1, "")

	var events []string
	cache := NewCachingStoreForTest(backing, func(eventType, beadID string, _ json.RawMessage) {
		events = append(events, eventType+":"+beadID)
	})
	if err := cache.Prime(context.Background()); err != nil {
		t.Fatalf("Prime: %v", err)
	}

	closeAllWithMetadata(t, backing.MemStore, toClose)
	backing.batchErr = errors.New("dolt: connection reset")
	events = events[:0]

	backing.resetCounts()
	cache.runReconciliation()

	listCalls, getCalls, batchCalls := backing.counts()
	if listCalls != 1 || len(batchCalls) != 1 || getCalls != 0 {
		t.Fatalf("calls on batch error: list=%d batch=%d get=%d, want 1, 1, 0", listCalls, len(batchCalls), getCalls)
	}
	if len(events) != 0 {
		t.Fatalf("emitted events despite batch error: %v", events)
	}
	if stats := cache.Stats(); stats.ReconcileCloseDeferrals != 120 {
		t.Fatalf("ReconcileCloseDeferrals = %d, want 120", stats.ReconcileCloseDeferrals)
	}
}
