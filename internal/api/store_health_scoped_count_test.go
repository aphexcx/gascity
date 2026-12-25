package api

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
)

// retainedRowsStore is a scoped bd clone: it counts its ledger in one row.
type retainedRowsStore struct {
	beads.Store
	count      int
	err        error
	countCalls int
	listCalls  int
}

func (s *retainedRowsStore) CountRetainedRows() (int, error) {
	s.countCalls++
	return s.count, s.err
}

func (s *retainedRowsStore) List(query beads.ListQuery) ([]beads.Bead, error) {
	s.listCalls++
	return s.Store.List(query)
}

func bdBackedState(t *testing.T, scoped beads.Store) (*fakeState, *storeHealthCounterStore) {
	t.Helper()
	state := newFakeState(t)
	state.scopedStoreFn = func(context.Context, beads.Store) (beads.Store, error) { return scoped, nil }
	return state, &storeHealthCounterStore{
		Store:    beads.NewMemStore(),
		countErr: fmt.Errorf("counting beads: backing store: %w", beads.ErrCountUnsupported),
	}
}

// A ledger of tens of thousands of closed records cannot be listed inside the
// status read budget, so a bd-backed store is asked for its row count instead.
func TestCountBeadStoreRowsCountsABdLedgerWithoutListingIt(t *testing.T) {
	scoped := &retainedRowsStore{Store: beads.NewMemStore(), count: 52069}
	state, store := bdBackedState(t, scoped)

	got, err := countBeadStoreRows(context.Background(), state, store)
	if err != nil || got != 52069 {
		t.Fatalf("countBeadStoreRows = %d, %v, want 52069", got, err)
	}
	if store.listCalls != 0 || scoped.listCalls != 0 {
		t.Fatalf("List calls = %d shared, %d scoped, want none", store.listCalls, scoped.listCalls)
	}
}

// A bd that cannot count this way (an older one refuses the flag) keeps the
// listing it had.
func TestCountBeadStoreRowsListsWhenBdCannotCount(t *testing.T) {
	scoped := &retainedRowsStore{Store: beads.NewMemStore(), err: errors.New("unknown flag: --include-infra")}
	if _, err := scoped.Create(beads.Bead{Title: "x"}); err != nil {
		t.Fatal(err)
	}
	state, store := bdBackedState(t, scoped)

	got, err := countBeadStoreRows(context.Background(), state, store)
	if err != nil || got != 1 {
		t.Fatalf("countBeadStoreRows = %d, %v, want 1 from the list fallback", got, err)
	}
	if scoped.listCalls != 1 {
		t.Fatalf("scoped List calls = %d, want 1", scoped.listCalls)
	}
}

// A count that ran out of time is the answer: the listing reads far more, so a
// second budget spent on it can only fail the same way.
func TestCountBeadStoreRowsDoesNotListAfterACountTimeout(t *testing.T) {
	scoped := &retainedRowsStore{Store: beads.NewMemStore(), err: fmt.Errorf("bd count: %w", context.DeadlineExceeded)}
	state, store := bdBackedState(t, scoped)

	_, err := countBeadStoreRows(context.Background(), state, store)
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), countBranchLedger) {
		t.Fatalf("error = %v, want the %q branch's deadline", err, countBranchLedger)
	}
	if store.listCalls != 0 || scoped.listCalls != 0 {
		t.Fatalf("List calls = %d shared, %d scoped, want none", store.listCalls, scoped.listCalls)
	}
}

// A zero that the store's own rows disprove stays an error on this branch too.
func TestCountBeadStoreRowsRefusesALedgerZeroTheStoreContradicts(t *testing.T) {
	state, inner := bdBackedState(t, &retainedRowsStore{Store: beads.NewMemStore()})
	_, err := countBeadStoreRows(context.Background(), state, newStoreHealthWitnessStore(inner, true))
	if !errors.Is(err, errRowCountContradicted) {
		t.Fatalf("error = %v, want errRowCountContradicted", err)
	}
}

// Resolving the scoped store can block on work that does not watch the context,
// so it runs inside the read budget, as it does for the list.
func TestCountBeadStoreRowsBoundsSlowScopedStoreResolution(t *testing.T) {
	oldTimeout := statusStoreReadTimeout
	statusStoreReadTimeout = 50 * time.Millisecond
	t.Cleanup(func() { statusStoreReadTimeout = oldTimeout })
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	state, store := bdBackedState(t, nil)
	state.scopedStoreFn = func(context.Context, beads.Store) (beads.Store, error) {
		<-release
		return nil, nil
	}

	done := make(chan error, 1)
	go func() {
		_, err := countBeadStoreRows(context.Background(), state, store)
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("error = %v, want the read budget's deadline", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("countBeadStoreRows waited for the resolution past its read budget")
	}
}
