package main

import (
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
)

// TestSessionTriggerTargetStore pins which store a stamped ref is read from.
// Anything this function cannot place returns nil, and nil keeps the stamp.
func TestSessionTriggerTargetStore(t *testing.T) {
	cityStore := beads.NewMemStore()
	rigStore := beads.NewMemStore()
	rigStores := map[string]beads.Store{"frontend": rigStore}
	for _, tc := range []struct {
		storeRef string
		want     beads.Store
	}{
		{storeRef: "", want: cityStore},
		{storeRef: "city", want: cityStore},
		{storeRef: "city:test-city", want: cityStore},
		{storeRef: "rig:frontend", want: rigStore},
		{storeRef: " rig:frontend ", want: rigStore},
		{storeRef: "rig:backend", want: nil},
		{storeRef: "rig:", want: nil},
		{storeRef: "frontend", want: nil},
		{storeRef: "city:other-city", want: nil},
		{storeRef: "class:worker", want: nil},
	} {
		if got := sessionTriggerTargetStore(cityStore, rigStores, tc.storeRef, "test-city"); got != tc.want {
			t.Errorf("sessionTriggerTargetStore(%q) = %v, want %v", tc.storeRef, got, tc.want)
		}
	}
}
