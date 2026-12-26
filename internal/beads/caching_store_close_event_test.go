package beads

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

// These tests pin gastownhall/gascity#6860: every path that moves a cached bead
// from not-closed to closed must put exactly one bead.closed on the event
// stream, whether the cache wrote the close itself, a read happened to observe a
// close made by another process (bd close, gc bd close), or the reconcile pass
// found it. Before the fix a status=closed Update announced bead.updated only,
// and a close that a live list or dirty read absorbed first was later evicted by
// the reconcile pass without any event at all.

type closeEventRecorder struct {
	mu     sync.Mutex
	events []recordedCacheEvent
}

type recordedCacheEvent struct {
	eventType string
	beadID    string
	status    string
}

func (r *closeEventRecorder) onChange(t *testing.T) func(eventType, beadID string, payload json.RawMessage) {
	return func(eventType, beadID string, payload json.RawMessage) {
		var b Bead
		if err := json.Unmarshal(payload, &b); err != nil {
			t.Errorf("decode %s payload for %s: %v", eventType, beadID, err)
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		r.events = append(r.events, recordedCacheEvent{eventType: eventType, beadID: beadID, status: b.Status})
	}
}

func (r *closeEventRecorder) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = nil
}

// count returns how many eventType events carried beadID; status filters on
// the payload status when non-empty.
func (r *closeEventRecorder) count(eventType, beadID, status string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, e := range r.events {
		if e.eventType == eventType && e.beadID == beadID && (status == "" || e.status == status) {
			n++
		}
	}
	return n
}

func (r *closeEventRecorder) String() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return fmt.Sprintf("%+v", r.events)
}

// newPrimedCloseEventCache seeds one open bead in the BACKING store before the
// cache primes, so the row carries no local-write recency stamp and a later
// reconcile pass is free to act on it at once.
func newPrimedCloseEventCache(t *testing.T) (*MemStore, *CachingStore, *closeEventRecorder, Bead) {
	t.Helper()
	mem := NewMemStore()
	seed, err := mem.Create(Bead{Title: "plain task", Status: "open"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	rec := &closeEventRecorder{}
	cs := NewCachingStoreForTest(mem, rec.onChange(t))
	if err := cs.Prime(context.Background()); err != nil {
		t.Fatalf("Prime: %v", err)
	}
	rec.reset()
	return mem, cs, rec, seed
}

func assertClosedExactlyOnce(t *testing.T, rec *closeEventRecorder, id, when string) {
	t.Helper()
	if got := rec.count("bead.closed", id, "closed"); got != 1 {
		t.Fatalf("%s: bead.closed events for %s = %d, want exactly 1; events=%s", when, id, got, rec)
	}
	if got := rec.count("bead.updated", id, "closed"); got != 0 {
		t.Fatalf("%s: bead.updated(status=closed) events for %s = %d, want 0 (the close must be announced as bead.closed); events=%s", when, id, got, rec)
	}
}

// Path D of #6860: POST /bead/{id}/update {"status":"closed"} reaches the store
// as Update with Status=closed.
func TestCachingStoreUpdateToClosedEmitsBeadClosedOnce(t *testing.T) {
	t.Parallel()
	_, cs, rec, seed := newPrimedCloseEventCache(t)

	closed := "closed"
	if err := cs.Update(seed.ID, UpdateOpts{Status: &closed}); err != nil {
		t.Fatalf("Update status=closed: %v", err)
	}
	assertClosedExactlyOnce(t, rec, seed.ID, "after Update(status=closed)")

	cs.runReconciliation()
	assertClosedExactlyOnce(t, rec, seed.ID, "after the next reconcile pass")
}

// An Update that does not touch status on an open bead is still bead.updated.
func TestCachingStoreUpdateWithoutCloseStillEmitsBeadUpdated(t *testing.T) {
	t.Parallel()
	_, cs, rec, seed := newPrimedCloseEventCache(t)

	title := "renamed"
	if err := cs.Update(seed.ID, UpdateOpts{Title: &title}); err != nil {
		t.Fatalf("Update title: %v", err)
	}
	if got := rec.count("bead.updated", seed.ID, "open"); got != 1 {
		t.Fatalf("bead.updated events = %d, want 1; events=%s", got, rec)
	}
	if got := rec.count("bead.closed", seed.ID, ""); got != 0 {
		t.Fatalf("bead.closed events = %d, want 0; events=%s", got, rec)
	}
}

// Paths B and C of #6860: bd close / gc bd close write the backing store behind
// the cache. When nothing else reads the bead, the reconcile pass is the one
// that notices and announces it.
func TestExternalCloseSeenByReconcileEmitsBeadClosedOnce(t *testing.T) {
	t.Parallel()
	mem, cs, rec, seed := newPrimedCloseEventCache(t)

	if err := mem.Close(seed.ID); err != nil {
		t.Fatalf("external close: %v", err)
	}
	cs.runReconciliation()
	assertClosedExactlyOnce(t, rec, seed.ID, "after the reconcile pass")

	cs.runReconciliation()
	assertClosedExactlyOnce(t, rec, seed.ID, "after a second reconcile pass")
}

// Paths B and C of #6860 as they actually ran: a controller sweep's live list
// (route recovery, pool orphan sweep) re-reads the cached open bead, finds it
// closed, and installs the closed row. That absorb used to be silent, and the
// reconcile pass then evicted an already-closed row without an event.
func TestExternalCloseSeenByLiveListEmitsBeadClosedOnce(t *testing.T) {
	t.Parallel()
	mem, cs, rec, seed := newPrimedCloseEventCache(t)

	if err := mem.Close(seed.ID); err != nil {
		t.Fatalf("external close: %v", err)
	}
	if _, err := cs.List(ListQuery{Status: "open", AllowScan: true, Live: true}); err != nil {
		t.Fatalf("live List: %v", err)
	}
	assertClosedExactlyOnce(t, rec, seed.ID, "after the live list observed the close")

	cs.runReconciliation()
	assertClosedExactlyOnce(t, rec, seed.ID, "after the reconcile pass evicted the closed row")
}

// A dirty-row Get refreshes from the backing store and can be the first reader
// to see an external close.
func TestExternalCloseSeenByDirtyGetEmitsBeadClosedOnce(t *testing.T) {
	t.Parallel()
	mem, cs, rec, seed := newPrimedCloseEventCache(t)

	if err := mem.Close(seed.ID); err != nil {
		t.Fatalf("external close: %v", err)
	}
	cs.mu.Lock()
	cs.markDirtyLocked(seed.ID)
	cs.mu.Unlock()

	got, err := cs.Get(seed.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Status != "closed" {
		t.Fatalf("Get status = %q, want closed", got.Status)
	}
	assertClosedExactlyOnce(t, rec, seed.ID, "after the dirty Get observed the close")

	cs.runReconciliation()
	assertClosedExactlyOnce(t, rec, seed.ID, "after the reconcile pass")
}

// Path A of #6860 stays single: Close announces, and nothing later repeats it.
func TestCachingStoreCloseEmitsBeadClosedOnceAcrossReconcile(t *testing.T) {
	t.Parallel()
	_, cs, rec, seed := newPrimedCloseEventCache(t)

	if err := cs.Close(seed.ID); err != nil {
		t.Fatalf("Close: %v", err)
	}
	assertClosedExactlyOnce(t, rec, seed.ID, "after Close")

	if _, err := cs.List(ListQuery{Status: "open", AllowScan: true, Live: true}); err != nil {
		t.Fatalf("live List: %v", err)
	}
	cs.runReconciliation()
	assertClosedExactlyOnce(t, rec, seed.ID, "after a live list and a reconcile pass")
}

// A bead.closed event that arrives on the bus (another process already
// announced it) is applied to the cache without being announced a second time.
func TestAppliedCloseEventIsNotReannounced(t *testing.T) {
	t.Parallel()
	mem, cs, rec, seed := newPrimedCloseEventCache(t)

	if err := mem.Close(seed.ID); err != nil {
		t.Fatalf("external close: %v", err)
	}
	closedRow, err := mem.Get(seed.ID)
	if err != nil {
		t.Fatalf("Get closed row: %v", err)
	}
	payload, err := EncodeBeadEventPayload(closedRow)
	if err != nil {
		t.Fatalf("encode payload: %v", err)
	}
	cs.ApplyEvent("bead.closed", payload)
	cs.runReconciliation()
	if got := rec.count("bead.closed", seed.ID, ""); got != 0 {
		t.Fatalf("bead.closed events = %d, want 0: the close was already on the bus; events=%s", got, rec)
	}
}

// A cache-reconcile snapshot is another cache's own emission. That cache owns
// the announcement of any close it carries, so applying it must not announce.
func TestAppliedSnapshotOfClosedRowIsNotAnnounced(t *testing.T) {
	t.Parallel()
	mem, cs, rec, seed := newPrimedCloseEventCache(t)

	if err := mem.Close(seed.ID); err != nil {
		t.Fatalf("external close: %v", err)
	}
	closedRow, err := mem.Get(seed.ID)
	if err != nil {
		t.Fatalf("Get closed row: %v", err)
	}
	payload, err := EncodeBeadEventPayload(closedRow)
	if err != nil {
		t.Fatalf("encode payload: %v", err)
	}
	cs.ApplyEventSnapshot("bead.updated", payload)
	cs.runReconciliation()
	if got := rec.count("bead.closed", seed.ID, ""); got != 0 {
		t.Fatalf("bead.closed events = %d, want 0: the snapshot's emitter owns the announcement; events=%s", got, rec)
	}
}

// A close that is seen and then reopened before anything announced it leaves
// no stale bead.closed behind.
func TestReopenBeforeAnnouncementDropsThePendingClose(t *testing.T) {
	t.Parallel()
	mem, cs, rec, seed := newPrimedCloseEventCache(t)

	if err := mem.Close(seed.ID); err != nil {
		t.Fatalf("external close: %v", err)
	}
	if _, err := cs.List(ListQuery{Status: "open", AllowScan: true, Live: true}); err != nil {
		t.Fatalf("live List: %v", err)
	}
	if err := cs.Reopen(seed.ID); err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	rec.reset()
	cs.runReconciliation()
	if got := rec.count("bead.closed", seed.ID, ""); got != 0 {
		t.Fatalf("bead.closed events after reopen = %d, want 0; events=%s", got, rec)
	}
}

// getHookStore runs onGet once, after the backing Get it wraps returns. It
// lets a test land a concurrent reader exactly inside a write's
// backing-write -> refresh-read -> c.mu window, without sleeps.
type getHookStore struct {
	Store
	onGet func(id string)
}

func (s *getHookStore) Get(id string) (Bead, error) {
	b, err := s.Store.Get(id)
	if hook := s.onGet; hook != nil {
		s.onGet = nil
		hook(id)
	}
	return b, err
}

// A live list that absorbs and announces the close while Close is between its
// backing write and its cache absorb must not leave Close to announce it again.
func TestCloseRacingLiveListAnnouncesBeadClosedOnce(t *testing.T) {
	t.Parallel()
	mem := NewMemStore()
	seed, err := mem.Create(Bead{Title: "plain task", Status: "open"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	backing := &getHookStore{Store: mem}
	rec := &closeEventRecorder{}
	cs := NewCachingStoreForTest(backing, rec.onChange(t))
	if err := cs.Prime(context.Background()); err != nil {
		t.Fatalf("Prime: %v", err)
	}
	rec.reset()

	backing.onGet = func(string) {
		if _, err := cs.List(ListQuery{Status: "open", AllowScan: true, Live: true}); err != nil {
			t.Errorf("racing live List: %v", err)
		}
	}
	if err := cs.Close(seed.ID); err != nil {
		t.Fatalf("Close: %v", err)
	}
	assertClosedExactlyOnce(t, rec, seed.ID, "after Close raced a live list")
}

// A read that queued a close but has not drained it yet must not have its
// announcement swallowed by a CloseAll that absorbs the same row: the absorb
// that cancels the queued entry owns the announcement.
func TestCloseAllCancellingQueuedCloseAnnouncesItOnce(t *testing.T) {
	t.Parallel()
	mem, cs, rec, seed := newPrimedCloseEventCache(t)

	if err := mem.Close(seed.ID); err != nil {
		t.Fatalf("external close: %v", err)
	}
	external, err := mem.Get(seed.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	// The racing read's absorb: it queues the close, then releases c.mu
	// before draining.
	cs.mu.Lock()
	cs.absorbFreshLocked(seed.ID, external, time.Now(), absorbOpts{depsMode: depsKeepCached, seqMode: seqKeep})
	cs.mu.Unlock()

	if _, err := cs.CloseAll([]string{seed.ID}, nil); err != nil {
		t.Fatalf("CloseAll: %v", err)
	}
	// The racing read's drain.
	cs.announceUnannouncedCloses()
	assertClosedExactlyOnce(t, rec, seed.ID, "after CloseAll canceled a queued close")
}

// A reconcile pass evicts a closed row before its trailing drain announces the
// row's queued close. A CloseAll in that window finds no cached row, but its
// absorb still cancels the queued entry, so it must announce the close.
func TestCloseAllCancellingQueuedCloseOfEvictedRowAnnouncesItOnce(t *testing.T) {
	t.Parallel()
	mem, cs, rec, seed := newPrimedCloseEventCache(t)

	if err := mem.Close(seed.ID); err != nil {
		t.Fatalf("external close: %v", err)
	}
	external, err := mem.Get(seed.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	// A read queues the close; the reconcile pass then evicts the closed row
	// and releases c.mu before its trailing drain.
	cs.mu.Lock()
	cs.absorbFreshLocked(seed.ID, external, time.Now(), absorbOpts{depsMode: depsKeepCached, seqMode: seqKeep})
	cs.evictLocked(seed.ID)
	cs.mu.Unlock()

	if _, err := cs.CloseAll([]string{seed.ID}, nil); err != nil {
		t.Fatalf("CloseAll: %v", err)
	}
	// The reconcile pass's trailing drain.
	cs.announceUnannouncedCloses()
	assertClosedExactlyOnce(t, rec, seed.ID, "after CloseAll canceled the queued close of an evicted row")
}

// The same lost-close shape for Close: it cancels the queued entry, so it
// must announce.
func TestCloseCancellingQueuedCloseAnnouncesItOnce(t *testing.T) {
	t.Parallel()
	mem, cs, rec, seed := newPrimedCloseEventCache(t)

	if err := mem.Close(seed.ID); err != nil {
		t.Fatalf("external close: %v", err)
	}
	external, err := mem.Get(seed.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	cs.mu.Lock()
	cs.absorbFreshLocked(seed.ID, external, time.Now(), absorbOpts{depsMode: depsKeepCached, seqMode: seqKeep})
	cs.mu.Unlock()

	if err := cs.Close(seed.ID); err != nil {
		t.Fatalf("Close: %v", err)
	}
	cs.announceUnannouncedCloses()
	assertClosedExactlyOnce(t, rec, seed.ID, "after Close canceled a queued close")
}

// A live list that announces a transaction's close before the transaction's
// post-commit refresh absorbs it must not leave the refresh to announce it
// again.
func TestTxCloseRacingLiveListAnnouncesBeadClosedOnce(t *testing.T) {
	t.Parallel()
	mem := NewMemStore()
	seed, err := mem.Create(Bead{Title: "plain task", Status: "open"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	backing := &getHookStore{Store: mem}
	rec := &closeEventRecorder{}
	cs := NewCachingStoreForTest(backing, rec.onChange(t))
	if err := cs.Prime(context.Background()); err != nil {
		t.Fatalf("Prime: %v", err)
	}
	rec.reset()

	if err := cs.Tx("close", func(tx Tx) error {
		if err := tx.Close(seed.ID); err != nil {
			return err
		}
		// The next backing Get is the post-commit refresh.
		backing.onGet = func(string) {
			if _, err := cs.List(ListQuery{Status: "open", AllowScan: true, Live: true}); err != nil {
				t.Errorf("racing live List: %v", err)
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("Tx: %v", err)
	}
	assertClosedExactlyOnce(t, rec, seed.ID, "after a Tx close raced a live list")
}

// conditionalHookStore is a getHookStore with conditional writes. No read
// follows its atomic close, so that one runs the hook itself.
type conditionalHookStore struct {
	*getHookStore
	ConditionalWriter
	mem *MemStore
}

func (s *conditionalHookStore) CloseWithMetadataIfMatch(id string, expectedRevision int64, metadata map[string]string) (Bead, error) {
	closed, err := s.mem.closeWithMetadataIfMatch(id, expectedRevision, metadata)
	if hook := s.onGet; hook != nil {
		s.onGet = nil
		hook(id)
	}
	return closed, err
}

// A pass that reads a record closed between a local close's backing write and
// its cache absorb must leave the announcement to that close, also when the
// record was written to just before.
func TestLocalCloseRacingReconcileAnnouncesBeadClosedOnce(t *testing.T) {
	t.Parallel()
	closed := "closed"
	for _, tc := range []struct {
		name  string
		close func(cs *CachingStore, id string) error
	}{
		{"Close", func(cs *CachingStore, id string) error { return cs.Close(id) }},
		{"Update", func(cs *CachingStore, id string) error { return cs.Update(id, UpdateOpts{Status: &closed}) }},
		{"CloseAll", func(cs *CachingStore, id string) error {
			_, err := cs.CloseAll([]string{id}, nil)
			return err
		}},
		{"Tx.Close", func(cs *CachingStore, id string) error {
			return cs.Tx("close", func(tx Tx) error { return tx.Close(id) })
		}},
		{"Tx.Update", func(cs *CachingStore, id string) error {
			return cs.Tx("close", func(tx Tx) error { return tx.Update(id, UpdateOpts{Status: &closed}) })
		}},
		{"CloseIfMatch", func(cs *CachingStore, id string) error {
			b, err := cs.Get(id)
			if err != nil {
				return err
			}
			return cs.CloseIfMatch(id, b.Revision)
		}},
		{"CloseWithMetadataIfMatch", func(cs *CachingStore, id string) error {
			b, err := cs.Get(id)
			if err != nil {
				return err
			}
			closer, ok := AtomicConditionalCloserFor(cs)
			if !ok {
				return ErrConditionalWriteUnsupported
			}
			_, err = closer.CloseWithMetadataIfMatch(id, b.Revision, map[string]string{"k": "v"})
			return err
		}},
	} {
		for _, written := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/written just before %v", tc.name, written), func(t *testing.T) {
				t.Parallel()
				mem := NewMemStore()
				seed, err := mem.Create(Bead{Title: "plain task", Status: "open"})
				if err != nil {
					t.Fatalf("Create: %v", err)
				}
				backing := &getHookStore{Store: mem}
				rec := &closeEventRecorder{}
				cs := NewCachingStoreForTest(&conditionalHookStore{backing, mem, mem}, rec.onChange(t))
				if err := cs.Prime(context.Background()); err != nil {
					t.Fatalf("Prime: %v", err)
				}
				if written {
					if err := cs.SetMetadata(seed.ID, "note", "written just now"); err != nil {
						t.Fatalf("SetMetadata: %v", err)
					}
				}
				rec.reset()

				backing.onGet = func(string) { cs.runReconciliation() }
				if err := tc.close(cs, seed.ID); err != nil {
					t.Fatalf("%s: %v", tc.name, err)
				}
				cs.runReconciliation()
				assertClosedExactlyOnce(t, rec, seed.ID, "after "+tc.name+" raced a reconcile pass")
			})
		}
	}
}

// A fenced close evicts the row, so no later pass finds the close. When its
// refresh fails it must announce the close all the same.
func TestCloseIfMatchAnnouncesACloseItCannotRefresh(t *testing.T) {
	t.Parallel()
	mem := NewMemStore()
	seed, err := mem.Create(Bead{Title: "plain task", Status: "open"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	backing := &droppingListStore{Store: mem}
	rec := &closeEventRecorder{}
	cs := NewCachingStoreForTest(struct {
		*droppingListStore
		ConditionalWriter
	}{backing, mem}, rec.onChange(t))
	if err := cs.Prime(context.Background()); err != nil {
		t.Fatalf("Prime: %v", err)
	}
	b, err := cs.Get(seed.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	backing.getErr = map[string]error{seed.ID: errors.New("connection reset")}
	if err := cs.CloseIfMatch(seed.ID, b.Revision); err != nil {
		t.Fatalf("CloseIfMatch: %v", err)
	}
	backing.getErr = nil
	cs.runReconciliation()
	assertClosedExactlyOnce(t, rec, seed.ID, "after a fenced close that could not refresh")
}
