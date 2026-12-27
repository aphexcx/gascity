package beads

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// edgeFreeLedger is a young city's ledger: tickets on both tiers and not one
// blocking edge, so nothing on it can ever witness the inline projection.
func edgeFreeLedger() *fakeBdLedger {
	return &fakeBdLedger{rows: []bdLedgerRow{
		{id: "bd-1"},
		{id: "bd-2"},
		{id: "bd-wisp", ephemeral: true},
		{id: "bd-held", blocked: true},
	}}
}

// TestEdgeFreeLedgerServesTheCompleteReadyProjection: a store bd counted zero
// blocking edges on, for every row, answers the strict ready read from bd's own
// per-row verdict. It used to decline for the life of the process, which left
// /status permanently partial on every city whose tickets block nothing.
func TestEdgeFreeLedgerServesTheCompleteReadyProjection(t *testing.T) {
	ledger := edgeFreeLedger()
	cache, store := primedBdCache(t, ledger)

	rows, err := cache.ReadyContext(context.Background(), ReadyQuery{TierMode: TierBoth})
	if err != nil {
		t.Fatalf("ReadyContext error = %v, want rows served from cache", err)
	}
	if got, want := sortedIDs(rows), wantReadyIDs("bd-1", "bd-2", "bd-wisp"); !equalIDs(got, want) {
		t.Fatalf("ReadyContext = %v, want %v: bd-held is blocked by bd's own verdict", got, want)
	}
	if store.listIncludesCompleteDependencies() {
		t.Fatal("an edge-free listing must not claim that this ledger projects edges")
	}
	if calls := ledger.callsNamed("ready"); len(calls) != 0 {
		t.Fatalf("bd ready calls = %v, want none: the read is cache-only", calls)
	}
}

// TestEdgeFreeLedgerFollowsItsFirstEdge: the first blocking edge ends the
// edge-free state, and the next prime serves from the witnessed projection.
func TestEdgeFreeLedgerFollowsItsFirstEdge(t *testing.T) {
	ledger := edgeFreeLedger()
	cache, store := primedBdCache(t, ledger)

	if err := ledger.mutate("bd-2", func(r *bdLedgerRow) {
		r.blocked = true
		r.deps = []Dep{{IssueID: "bd-2", DependsOnID: "bd-1", Type: "blocks"}}
	}); err != nil {
		t.Fatal(err)
	}
	if err := cache.Prime(context.Background()); err != nil {
		t.Fatalf("re-Prime: %v", err)
	}
	if !store.listIncludesCompleteDependencies() {
		t.Fatal("the first edge was not witnessed")
	}
	rows, err := cache.ReadyContext(context.Background(), ReadyQuery{TierMode: TierBoth})
	if err != nil {
		t.Fatalf("ReadyContext after the first edge: %v", err)
	}
	if got, want := sortedIDs(rows), wantReadyIDs("bd-1", "bd-wisp"); !equalIDs(got, want) {
		t.Fatalf("ReadyContext = %v, want %v", got, want)
	}
}

// TestEdgeFreeReadyDeclinesWithoutTestimony holds the fail-safe: the strict
// read answers only while bd counted every row, and only for candidates whose
// readiness their verdict or their own known edges settle.
func TestEdgeFreeReadyDeclinesWithoutTestimony(t *testing.T) {
	declines := func(t *testing.T, cache *CachingStore) {
		t.Helper()
		if rows, err := cache.ReadyContext(context.Background()); !errors.Is(err, ErrCacheUnavailable) {
			t.Fatalf("ReadyContext = %v, %v, want ErrCacheUnavailable", sortedIDs(rows), err)
		}
	}

	t.Run("bd omits dependency_count", func(t *testing.T) {
		ledger := edgeFreeLedger()
		ledger.omitDependencyCount = true
		cache, _ := primedBdCache(t, ledger)
		declines(t, cache)
	})

	t.Run("one uncounted row in a counted listing", func(t *testing.T) {
		store := NewBdStore(t.TempDir(), edgeFreeLedger().run)
		zero := 0
		rows := []bdIssue{{ID: "bd-1", DependencyCount: &zero}, {ID: "bd-2"}}
		store.noteInlineDependencyProjection(rows, []Bead{rows[0].toBead(), rows[1].toBead()})
		if store.listProvesNoBlockingEdges() {
			t.Fatal("a listing with an uncounted row proves nothing about that row's edges")
		}
	})

	t.Run("a blocked row that lost its verdict", func(t *testing.T) {
		cache, _ := primedBdCache(t, edgeFreeLedger())
		cache.mu.Lock()
		cache.clearReadyProjectionLocked("bd-held")
		cache.mu.Unlock()
		declines(t, cache)
	})

	t.Run("an unjudged row under a parent", func(t *testing.T) {
		cache, _ := primedBdCache(t, edgeFreeLedger())
		cache.mu.Lock()
		row := cache.beads["bd-1"]
		row.IsBlocked = nil
		cache.beads["bd-1"] = row
		cache.deps["bd-1"] = []Dep{{IssueID: "bd-1", DependsOnID: "bd-held", Type: "parent-child"}}
		cache.mu.Unlock()
		declines(t, cache)
	})

	t.Run("a candidate whose edges are unknown", func(t *testing.T) {
		cache, _ := primedBdCache(t, edgeFreeLedger())
		cache.mu.Lock()
		delete(cache.deps, "bd-1")
		cache.mu.Unlock()
		declines(t, cache)
	})
}

// TestEdgeFreeReadySettlesAChildByItsParent: a new child, or one that closed
// between a scan's list and its verdicts, has no verdict yet. Without a blocking
// edge on the ledger only its parent can pass one down, so a parent that is known
// to be free settles it, and nothing less does.
func TestEdgeFreeReadySettlesAChildByItsParent(t *testing.T) {
	yes, no := true, false
	for _, tc := range []struct {
		name    string
		verdict *bool
		gone    bool
		lost    bool
		serves  bool
	}{
		{name: "judged free", verdict: &no, serves: true},
		{name: "judged blocked", verdict: &yes},
		{name: "dropped", lost: true},
		{name: "not in the cache", gone: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cache, _ := primedBdCache(t, &fakeBdLedger{rows: []bdLedgerRow{
				{id: "bd-parent"},
				{id: "bd-child", deps: []Dep{{IssueID: "bd-child", DependsOnID: "bd-parent", Type: "parent-child"}}},
			}})
			cache.mu.Lock()
			// Claimed, so the parent is no candidate that could decline the read in
			// the child's place.
			parent := cache.beads["bd-parent"]
			parent.Status, parent.IsBlocked = "in_progress", tc.verdict
			cache.beads["bd-parent"] = parent
			if tc.gone {
				cache.evictLocked("bd-parent")
			}
			if tc.lost {
				cache.markReadyProjectionLostLocked("bd-parent")
			}
			child := cache.beads["bd-child"]
			child.IsBlocked = nil
			cache.beads["bd-child"] = child
			cache.mu.Unlock()

			rows, err := cache.ReadyContext(context.Background())
			if !tc.serves {
				if !errors.Is(err, ErrCacheUnavailable) {
					t.Fatalf("ReadyContext = %v, %v, want ErrCacheUnavailable", sortedIDs(rows), err)
				}
				return
			}
			if err != nil || !equalIDs(sortedIDs(rows), wantReadyIDs("bd-child")) {
				t.Fatalf("ReadyContext = %v, %v, want bd-child", sortedIDs(rows), err)
			}
		})
	}
}

// TestEdgeFreeReadyServesRowsALiveListInstalled: tickets another process makes
// reach the cache through the next live list, a minute before the next scan. bd
// counted their edges in that list as it does in a scan, so the status page need
// not wait. The reads that hand out work still do.
func TestEdgeFreeReadyServesRowsALiveListInstalled(t *testing.T) {
	ledger := edgeFreeLedger()
	cache, _ := primedBdCache(t, ledger)
	ledger.rows = append(
		ledger.rows,
		bdLedgerRow{id: "bd-new"},
		bdLedgerRow{id: "bd-new-child", deps: []Dep{{IssueID: "bd-new-child", DependsOnID: "bd-new", Type: "parent-child"}}},
	)
	liveList := func() {
		t.Helper()
		if _, err := cache.List(ListQuery{Status: "open", Live: true, TierMode: TierBoth}); err != nil {
			t.Fatal(err)
		}
	}
	serves := func(when string) {
		t.Helper()
		rows, err := cache.ReadyContext(context.Background(), ReadyQuery{TierMode: TierBoth})
		if want := wantReadyIDs("bd-1", "bd-2", "bd-new", "bd-new-child", "bd-wisp"); err != nil || !equalIDs(sortedIDs(rows), want) {
			t.Fatalf("ReadyContext %s = %v, %v, want %v", when, sortedIDs(rows), err, want)
		}
	}
	liveList()
	serves("after the live list")
	if rows, ok := cache.CachedReady(); ok {
		t.Fatalf("CachedReady = %v, want it to decline as it does for any row with unknown edges", sortedIDs(rows))
	}

	// bd's update hook also fires for a new link and does not name it.
	cache.ApplyEvent("bead.updated", []byte(`{"id":"bd-new","title":"bd-new","status":"open","issue_type":"task","created_at":"2026-01-01T00:00:00Z"}`))
	if rows, err := cache.ReadyContext(context.Background()); !errors.Is(err, ErrCacheUnavailable) {
		t.Fatalf("ReadyContext after a plain update = %v, %v, want ErrCacheUnavailable: its edges are unknown", sortedIDs(rows), err)
	}
	liveList()
	serves("after the next live list")
}

// TestEdgeFreeReadyEndsOnAParentCycle: two rows that are each other's parent
// settle nothing, and the read must come back to say so.
func TestEdgeFreeReadyEndsOnAParentCycle(t *testing.T) {
	cache, _ := primedBdCache(t, &fakeBdLedger{rows: []bdLedgerRow{
		{id: "bd-a", deps: []Dep{{IssueID: "bd-a", DependsOnID: "bd-b", Type: "parent-child"}}},
		{id: "bd-b", deps: []Dep{{IssueID: "bd-b", DependsOnID: "bd-a", Type: "parent-child"}}},
	}})
	cache.mu.Lock()
	for _, id := range []string{"bd-a", "bd-b"} {
		row := cache.beads[id]
		row.IsBlocked = nil
		cache.beads[id] = row
	}
	cache.mu.Unlock()
	if rows, err := cache.ReadyContext(context.Background()); !errors.Is(err, ErrCacheUnavailable) {
		t.Fatalf("ReadyContext = %v, %v, want ErrCacheUnavailable", sortedIDs(rows), err)
	}
}

// TestEdgeFreeVerdictsSurviveOtherBeadsChanges: orders create and close beads
// several times a minute. On a ledger without a blocking edge no other row waits
// on them, so the verdicts bd gave must stand; dropping them all declined the
// strict read most of the time on a working city.
func TestEdgeFreeVerdictsSurviveOtherBeadsChanges(t *testing.T) {
	for _, typ := range []string{"parent-child", "discovered-from", "related", "tracks"} {
		t.Run(typ, func(t *testing.T) {
			ledger := &fakeBdLedger{rows: []bdLedgerRow{
				{id: "bd-1"},
				{id: "bd-epic"},
				{id: "bd-child", deps: []Dep{{IssueID: "bd-child", DependsOnID: "bd-epic", Type: typ}}},
			}}
			cache, _ := primedBdCache(t, ledger)
			ready := func(when string, want ...string) {
				t.Helper()
				rows, err := cache.ReadyContext(context.Background())
				if err != nil {
					t.Fatalf("ReadyContext %s: %v", when, err)
				}
				if got := sortedIDs(rows); !equalIDs(got, wantReadyIDs(want...)) {
					t.Fatalf("ReadyContext %s = %v, want %v", when, got, want)
				}
			}

			if err := cache.Close("bd-1"); err != nil {
				t.Fatal(err)
			}
			ready("after another bead closed", "bd-child", "bd-epic")
			if verdict := cachedIsBlockedForTest(cache, "bd-child"); verdict == nil || *verdict {
				t.Fatalf("bd-child's verdict = %v, want bd's false kept", verdict)
			}
			cache.ApplyEvent("bead.created", []byte(`{"id":"bd-order","title":"order","status":"open","issue_type":"task","created_at":"2026-01-01T00:00:00Z","labels":["order-tracking"]}`))
			ready("after an order bead was created", "bd-child", "bd-epic")
			cache.runReconciliation()
			ready("after the next reconcile", "bd-child", "bd-epic")
		})
	}
}

// TestWaitsForEdgeKeepsALedgerFromBeingEdgeFree: bd's dependency_count leaves
// waits-for out, and such a gate shuts when its target gets an open child, a bead
// the waiting row has no edge onto. The cache must then drop the row's verdict as
// it does on any ledger with unknown edges: the control dispatcher and the pool
// demand read these handles.
func TestWaitsForEdgeKeepsALedgerFromBeingEdgeFree(t *testing.T) {
	ledger := &fakeBdLedger{rows: []bdLedgerRow{
		{id: "bd-spawner"},
		{id: "bd-waits", deps: []Dep{{IssueID: "bd-waits", DependsOnID: "bd-spawner", Type: "waits-for"}}},
	}}
	cache, store := primedBdCache(t, ledger)
	if !store.listProvesNoBlockingEdges() {
		t.Fatal("bd counted a waits-for edge, so this test no longer covers the uncounted one")
	}
	if rows, err := cache.ReadyContext(context.Background()); !errors.Is(err, ErrCacheUnavailable) {
		t.Fatalf("ReadyContext = %v, %v, want ErrCacheUnavailable", sortedIDs(rows), err)
	}

	ledger.rows = append(ledger.rows, bdLedgerRow{id: "bd-child", deps: []Dep{{IssueID: "bd-child", DependsOnID: "bd-spawner", Type: "parent-child"}}})
	if err := ledger.mutate("bd-waits", func(r *bdLedgerRow) { r.blocked = true }); err != nil {
		t.Fatal(err)
	}
	cache.ApplyEvent("bead.created", []byte(`{"id":"bd-child","title":"child","status":"open","issue_type":"task","created_at":"2026-01-01T00:00:00Z"}`))
	newReadyInvariantStage(t, cache, bdLiveReady(t, store, "bd-child", "bd-spawner")).
		assertNeverExceedsBacking("after the gate shut", map[string]string{"bd-waits": "its waits-for gate shut when the spawner got an open child"})
}

// TestEdgeFreeReadyDeclinesOnceTheCacheHoldsABlockingEdge: a blocker added since
// the last listing blocks its row's children too, and only bd can say which.
func TestEdgeFreeReadyDeclinesOnceTheCacheHoldsABlockingEdge(t *testing.T) {
	for _, typ := range []string{"blocks", "waits-for", "conditional-blocks"} {
		t.Run(typ, func(t *testing.T) {
			ledger := &fakeBdLedger{rows: []bdLedgerRow{
				{id: "bd-1"},
				{id: "bd-parent"},
				{id: "bd-child", deps: []Dep{{IssueID: "bd-child", DependsOnID: "bd-parent", Type: "parent-child"}}},
			}}
			cache, _ := primedBdCache(t, ledger)
			// The parent is claimed, so its own row is no candidate that could
			// decline the read in the child's place.
			cache.mu.Lock()
			parent := cache.beads["bd-parent"]
			parent.Status = "in_progress"
			cache.beads["bd-parent"] = parent
			cache.mu.Unlock()
			cache.ApplyDepEvent("bd-parent", []Dep{{IssueID: "bd-parent", DependsOnID: "bd-1", Type: typ}})
			if rows, err := cache.ReadyContext(context.Background()); !errors.Is(err, ErrCacheUnavailable) {
				t.Fatalf("ReadyContext = %v, %v, want ErrCacheUnavailable: bd-child is blocked through its parent", sortedIDs(rows), err)
			}
		})
	}
}

// TestEdgeFreeReadyDeclinesAfterABlockerTheCacheNoLongerHolds: the cache can be
// told of a blocker and hold no edge for it a moment later. The ledger is not
// edge-free for that, so the strict read declines until the next full scan, and
// serves again when that scan finds no blocker.
func TestEdgeFreeReadyDeclinesAfterABlockerTheCacheNoLongerHolds(t *testing.T) {
	const (
		fields = `"title":"p","status":"in_progress","issue_type":"task","created_at":"2026-01-01T00:00:00Z"`
		plain  = `{"id":"bd-parent",` + fields + `}`
		linked = `{"id":"bd-parent",` + fields + `,"dependencies":[{"issue_id":"bd-parent","depends_on_id":"bd-1","type":"waits-for"}]}`
	)
	prime := func(t *testing.T) (*CachingStore, *BdStore) {
		t.Helper()
		cache, store := primedBdCache(t, &fakeBdLedger{rows: []bdLedgerRow{
			{id: "bd-1"},
			{id: "bd-parent"},
			{id: "bd-child", deps: []Dep{{IssueID: "bd-child", DependsOnID: "bd-parent", Type: "parent-child"}}},
		}})
		// Claimed, so the parent is no candidate that could decline the read in
		// the child's place.
		cache.ApplyEventSnapshot("bead.updated", []byte(plain))
		if _, err := cache.ReadyContext(context.Background()); err != nil {
			t.Fatalf("ReadyContext before the blocker: %v", err)
		}
		return cache, store
	}
	declines := func(t *testing.T, cache *CachingStore) {
		t.Helper()
		if rows, err := cache.ReadyContext(context.Background()); !errors.Is(err, ErrCacheUnavailable) {
			t.Fatalf("ReadyContext = %v, %v, want ErrCacheUnavailable: bd-child is blocked through its parent", sortedIDs(rows), err)
		}
	}
	servesAfterAScan := func(t *testing.T, cache *CachingStore) {
		t.Helper()
		cache.mu.Lock()
		cache.localBeadAt = map[string]time.Time{} // the local write is past its grace period
		cache.mu.Unlock()
		cache.runReconciliation()
		if _, err := cache.ReadyContext(context.Background()); err != nil {
			t.Fatalf("ReadyContext after a scan without a blocker: %v", err)
		}
	}

	t.Run("a later plain update dropped its edge", func(t *testing.T) {
		cache, _ := prime(t)
		cache.ApplyEvent("bead.updated", []byte(linked))
		cache.ApplyEvent("bead.updated", []byte(plain))
		declines(t, cache)
		servesAfterAScan(t, cache)
	})

	t.Run("its event met a fresh local write", func(t *testing.T) {
		cache, _ := prime(t)
		cache.mu.Lock()
		cache.noteLocalMutationLocked("bd-parent")
		cache.mu.Unlock()
		cache.ApplyEvent("bead.updated", []byte(linked))
		declines(t, cache)
		servesAfterAScan(t, cache)
	})

	t.Run("it came and went while a scan was reading", func(t *testing.T) {
		cache, store := prime(t)
		scan := store.runner
		store.runner = func(dir, name string, args ...string) ([]byte, error) {
			out, err := scan(dir, name, args...)
			if args[0] == "list" {
				store.runner = scan
				cache.ApplyEvent("bead.updated", []byte(linked))
				cache.ApplyEvent("bead.updated", []byte(plain))
			}
			return out, err
		}
		cache.runReconciliation()
		declines(t, cache)
		servesAfterAScan(t, cache)
	})
}

// TestScanKeepsABlockerOfARowItMayNotReplace: a scan leaves a row alone that gc
// wrote a moment ago, and the blocker it read on that row counts all the same.
func TestScanKeepsABlockerOfARowItMayNotReplace(t *testing.T) {
	ledger := &fakeBdLedger{rows: []bdLedgerRow{
		{id: "bd-1"},
		{id: "bd-parent"},
		{id: "bd-child", deps: []Dep{{IssueID: "bd-child", DependsOnID: "bd-parent", Type: "parent-child"}}},
	}}
	cache, store := primedBdCache(t, ledger)
	cache.mu.Lock()
	cache.noteLocalMutationLocked("bd-parent")
	cache.mu.Unlock()
	if err := ledger.mutate("bd-parent", func(r *bdLedgerRow) {
		r.deps = []Dep{{IssueID: "bd-parent", DependsOnID: "bd-1", Type: "waits-for"}}
	}); err != nil {
		t.Fatal(err)
	}
	cache.runReconciliation()

	cache.mu.RLock()
	defer cache.mu.RUnlock()
	if len(cache.deps["bd-parent"]) != 0 || !store.listProvesNoBlockingEdges() {
		t.Fatal("the scan replaced the row or bd counted the edge, so this test no longer covers a row left alone")
	}
	if cache.edgeFreeLocked() {
		t.Fatal("the scan read a waits-for edge, so the ledger is not edge-free")
	}
}

// TestChildFreedWithItsBlockedParentIsNotHidden: bd frees a child when the row
// that passed its blocker down goes. The cache cannot tell that from the child's
// own edges, so the reads that hand out work must decline, not answer without it.
func TestChildFreedWithItsBlockedParentIsNotHidden(t *testing.T) {
	for name, remove := range map[string]func(*CachingStore) error{
		"deleted": func(c *CachingStore) error {
			c.ApplyEvent("bead.deleted", []byte(`{"id":"bd-gate"}`))
			return nil
		},
		"closed in a batch": func(c *CachingStore) error {
			_, err := c.CloseAll([]string{"bd-gate"}, nil)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			cache, _ := primedBdCache(t, &fakeBdLedger{rows: []bdLedgerRow{
				{id: "bd-spawner"},
				{id: "bd-gate", blocked: true, deps: []Dep{{IssueID: "bd-gate", DependsOnID: "bd-spawner", Type: "waits-for"}}},
				{id: "bd-child", blocked: true, deps: []Dep{{IssueID: "bd-child", DependsOnID: "bd-gate", Type: "parent-child"}}},
			}})
			if err := remove(cache); err != nil {
				t.Fatal(err)
			}
			if rows, ok := cache.CachedReady(); ok {
				t.Fatalf("CachedReady = %v without bd-child, which bd has freed; want it to decline", sortedIDs(rows))
			}
		})
	}
}

// TestEdgeFreeNeedsAFullScan: PrimeActive reads open and claimed rows only, so a
// parent in another status can hold a blocker the cache was never told of. The
// child it holds back must not stay hidden once the blocker closes.
func TestEdgeFreeNeedsAFullScan(t *testing.T) {
	store := NewBdStore(t.TempDir(), (&fakeBdLedger{rows: []bdLedgerRow{
		{id: "bd-blocker"},
		{id: "bd-parent", offscope: true, blocked: true, deps: []Dep{{IssueID: "bd-parent", DependsOnID: "bd-blocker", Type: "blocks"}}},
		{id: "bd-child", blocked: true, deps: []Dep{{IssueID: "bd-child", DependsOnID: "bd-parent", Type: "parent-child"}}},
	}}).run)
	cache := NewCachingStoreForTest(store, nil)
	if err := cache.PrimeActive(); err != nil {
		t.Fatal(err)
	}
	if err := cache.Close("bd-blocker"); err != nil {
		t.Fatal(err)
	}
	if rows, ok := cache.CachedReady(); ok {
		t.Fatalf("CachedReady = %v without bd-child, which bd has freed; want it to decline", sortedIDs(rows))
	}
}

// TestEdgeFreeEndsWithAnEdgeReadForAShortEvent: an event that names no edge makes
// the cache read a bead it does not hold, and what that read says counts.
func TestEdgeFreeEndsWithAnEdgeReadForAShortEvent(t *testing.T) {
	ledger := edgeFreeLedger()
	cache, _ := primedBdCache(t, ledger)
	ledger.rows = append(ledger.rows, bdLedgerRow{id: "bd-gate", deps: []Dep{{IssueID: "bd-gate", DependsOnID: "bd-1", Type: "waits-for"}}})
	cache.ApplyEvent("bead.updated", []byte(`{"id":"bd-gate","status":"open"}`))

	cache.mu.RLock()
	defer cache.mu.RUnlock()
	if len(cache.beads["bd-gate"].Dependencies) == 0 {
		t.Fatal("the read did not bring the edge, so this test covers nothing")
	}
	if cache.edgeFreeLocked() {
		t.Fatal("the cache read a waits-for edge, so the ledger is not edge-free")
	}
}

// TestOverlappingScansKeepABlockerSeenBetweenThem: a scan that settles the count
// must not make a later note look like one that an overlapping scan has seen.
func TestOverlappingScansKeepABlockerSeenBetweenThem(t *testing.T) {
	cache, _ := primedBdCache(t, edgeFreeLedger())
	waits := []Dep{{IssueID: "bd-2", DependsOnID: "bd-1", Type: "waits-for"}}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	cache.noteBlockingEdgesLocked(waits)
	slow := cache.blockingEdgeNotes // an overlapping scan begins here
	cache.settleBlockingEdgesLocked(false, nil)
	if !cache.edgeFreeLocked() {
		t.Fatal("a scan that found no blocker did not settle the count")
	}
	cache.noteBlockingEdgesLocked(waits)
	cache.settleBlockingEdgesLocked(cache.blockingEdgeNotes != slow, nil)
	if cache.edgeFreeLocked() {
		t.Fatal("the overlapping scan dropped a blocker noted after it began")
	}
}

// TestEdgeFreeNeedsTheListingOfTheCachedStoreItself: a store that embeds a
// BdStore and lists elsewhere inherits a count over the few rows bd listed for it.
func TestEdgeFreeNeedsTheListingOfTheCachedStoreItself(t *testing.T) {
	inner := NewBdStore(t.TempDir(), edgeFreeLedger().run)
	if _, err := inner.List(ListQuery{Status: "open"}); err != nil {
		t.Fatal(err)
	}
	if !inner.listProvesNoBlockingEdges() {
		t.Fatal("the bd listing counted no row, so this test covers nothing")
	}
	cache := NewCachingStoreForTest(struct{ *BdStore }{inner}, nil)
	cache.mu.RLock()
	defer cache.mu.RUnlock()
	if cache.edgeFreeLocked() {
		t.Fatal("bd's count stands for the rows bd listed, not for those of a store that lists elsewhere")
	}
}

// TestEdgeFreeReadyDeclinesAfterAFailedCreateRefresh: bd's create answer names no
// edges, so the edges of a bead whose refresh failed are unknown.
func TestEdgeFreeReadyDeclinesAfterAFailedCreateRefresh(t *testing.T) {
	ledger := &fakeBdLedger{rows: []bdLedgerRow{{id: "bd-1"}}}
	cache, store := primedBdCache(t, ledger)
	store.runner = func(dir, name string, args ...string) ([]byte, error) {
		switch args[0] {
		case "create":
			return []byte(`{"id":"bd-new","title":"n","status":"open","issue_type":"task"}`), nil
		case "show":
			return nil, errors.New("server busy")
		}
		return ledger.run(dir, name, args...)
	}
	if _, err := cache.Create(Bead{Title: "n", Needs: []string{"blocks:bd-1"}}); err != nil {
		t.Fatal(err)
	}
	if rows, err := cache.ReadyContext(context.Background()); !errors.Is(err, ErrCacheUnavailable) {
		t.Fatalf("ReadyContext = %v, %v, want ErrCacheUnavailable: bd-new's blocker is not in the cache", sortedIDs(rows), err)
	}
}

// TestBdStoreCountRetainedRows pins the one-row count and its refusals.
func TestBdStoreCountRetainedRows(t *testing.T) {
	for _, tc := range []struct {
		name    string
		out     string
		err     error
		want    int
		wantErr string
	}{
		{name: "count", out: `{"count": 52069, "schema_version": 1}`, want: 52069},
		{name: "empty ledger", out: `{"count": 0, "schema_version": 1}`, want: 0},
		{name: "no count in the answer", out: `{"schema_version": 1}`, wantErr: "no count"},
		{name: "negative", out: `{"count": -1}`, wantErr: "no count"},
		{name: "not JSON", out: `52069`, wantErr: "parsing"},
		{name: "bd refuses", err: errors.New("unknown flag: --include-infra"), wantErr: "unknown flag"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			store := NewBdStore(t.TempDir(), func(_, name string, args ...string) ([]byte, error) {
				calls = append(calls, name+" "+strings.Join(args, " "))
				return []byte(tc.out), tc.err
			})
			got, err := store.CountRetainedRows()
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %v, want one containing %q", err, tc.wantErr)
				}
			} else if err != nil || got != tc.want {
				t.Fatalf("CountRetainedRows = %d, %v, want %d", got, err, tc.want)
			}
			if want := "bd count --include-infra --json"; len(calls) != 1 || calls[0] != want {
				t.Fatalf("calls = %s, want one %q", fmt.Sprint(calls), want)
			}
		})
	}
}
