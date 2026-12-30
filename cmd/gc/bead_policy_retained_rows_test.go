package main

import (
	"errors"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
)

type retainedRowsCounterStore struct{ beads.Store }

func (retainedRowsCounterStore) CountRetainedRows() (int, error) { return 52069, nil }

// The status handler reads through a policy-wrapped scoped clone, and the
// embedded Store interface hides optional capabilities.
func TestBeadPolicyStoreForwardsCountRetainedRows(t *testing.T) {
	counter, ok := wrapStoreWithBeadPolicies(retainedRowsCounterStore{beads.NewMemStore()}, &config.City{}).(beads.RetainedRowCounter)
	if !ok {
		t.Fatal("the policy wrapper hides RetainedRowCounter")
	}
	if n, err := counter.CountRetainedRows(); err != nil || n != 52069 {
		t.Fatalf("CountRetainedRows = %d, %v, want 52069", n, err)
	}

	plain, ok := wrapStoreWithBeadPolicies(beads.NewMemStore(), &config.City{}).(beads.RetainedRowCounter)
	if !ok {
		t.Fatal("the policy wrapper hides RetainedRowCounter")
	}
	if _, err := plain.CountRetainedRows(); !errors.Is(err, beads.ErrCountUnsupported) {
		t.Fatalf("error = %v, want ErrCountUnsupported for a store that cannot count its rows", err)
	}
}
