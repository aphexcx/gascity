package api

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
)

// retainedRowsStore is a scoped bd clone: it counts its ledger in one row.
type retainedRowsStore struct {
	beads.Store
	count      int
	err        error
	takes      time.Duration
	countCalls int
	listCalls  int
}

func (s *retainedRowsStore) CountRetainedRows() (int, error) {
	s.countCalls++
	<-time.After(s.takes)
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

// On a busy machine bd's one count of a large ledger outlasts the budget of a
// single store read. It has a budget of its own, and that one ends too.
func TestCountBeadStoreRowsGivesTheLedgerCountItsOwnBudget(t *testing.T) {
	for _, tc := range []struct {
		name  string
		takes time.Duration
		want  int
		err   error
	}{
		{name: "slower than a store read", takes: 3 * statusStoreReadTimeout, want: 52069},
		{name: "past its own budget", takes: 2 * ledgerCountTimeout, err: context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				state, store := bdBackedState(t, &retainedRowsStore{Store: beads.NewMemStore(), count: 52069, takes: tc.takes})
				got, err := countBeadStoreRows(context.Background(), state, store)
				if got != tc.want || !errors.Is(err, tc.err) {
					t.Errorf("countBeadStoreRows = %d, %v, want %d, %v", got, err, tc.want, tc.err)
				}
				<-time.After(tc.takes) // a count past its budget is left behind, not waited for
				synctest.Wait()
			})
		})
	}
}

// A caller that is gone gets its own reason back, and no bd is started for it.
func TestCountLedgerRowsStartsNothingForACanceledCaller(t *testing.T) {
	scoped := &retainedRowsStore{Store: beads.NewMemStore(), count: 1}
	state, store := bdBackedState(t, scoped)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := countLedgerRows(ctx, state, store)
	if !errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "timed out") {
		t.Fatalf("error = %v, want the cancellation, not a timeout", err)
	}
	if scoped.countCalls != 0 {
		t.Fatalf("bd counts started = %d, want none", scoped.countCalls)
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
	oldTimeout := ledgerCountTimeout
	ledgerCountTimeout = 50 * time.Millisecond
	t.Cleanup(func() { ledgerCountTimeout = oldTimeout })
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
