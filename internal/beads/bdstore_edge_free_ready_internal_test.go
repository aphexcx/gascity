package beads

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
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
			cache.deps["bd-parent"] = []Dep{{IssueID: "bd-parent", DependsOnID: "bd-1", Type: typ}}
			cache.mu.Unlock()
			if rows, err := cache.ReadyContext(context.Background()); !errors.Is(err, ErrCacheUnavailable) {
				t.Fatalf("ReadyContext = %v, %v, want ErrCacheUnavailable: bd-child is blocked through its parent", sortedIDs(rows), err)
			}
		})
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
