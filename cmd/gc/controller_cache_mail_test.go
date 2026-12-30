package main

import (
	"context"
	"slices"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
)

// controllerStoreWithMail is a controller's city store, a policy store over a live
// cache, and the store behind it: a ticket worker-1 works on, a mail worker-1 has
// taken up, and one it has not.
func controllerStoreWithMail(t *testing.T) (controller beads.Store, cache *beads.CachingStore, ledger *beads.MemStore, task, taken, waiting string) {
	t.Helper()
	ledger = beads.NewMemStore()
	add := func(b beads.Bead, status string) string {
		created, err := ledger.Create(b)
		if err != nil {
			t.Fatal(err)
		}
		if err := ledger.Update(created.ID, beads.UpdateOpts{Status: &status}); err != nil {
			t.Fatal(err)
		}
		return created.ID
	}
	task = add(beads.Bead{Title: "work", Type: "task", Assignee: "worker-1"}, "in_progress")
	taken = add(beads.Bead{Title: "taken up", Type: "message", Assignee: "worker-2", Ephemeral: true}, "in_progress")
	waiting = add(beads.Bead{Title: "waiting", Type: "message", Assignee: "worker-3", Ephemeral: true}, "open")
	cache = beads.NewCachingStoreForTest(ledger, nil)
	if err := cache.Prime(context.Background()); err != nil {
		t.Fatal(err)
	}
	return wrapStoreWithBeadPolicies(cache, &config.City{}), cache, ledger, task, taken, waiting
}

// A mail that an assignee has taken up wakes the assignee like a ticket does. The
// cache holds no mail, so the snapshot asks the store for it.
func TestCollectAssignedWorkBeadsKeepsTheWakeOnMail(t *testing.T) {
	controller, _, ledger, task, taken, waiting := controllerStoreWithMail(t)
	answer := func(store beads.Store) []string {
		rows, _, _, ready, partial := collectAssignedWorkBeadsWithStores("", &config.City{}, store, nil, nil, nil)
		if partial {
			t.Error("the snapshot is partial")
		}
		var got []string
		for _, b := range rows {
			line := b.ID
			if ready[storeScopedBeadKey{ID: b.ID}] {
				line += " wakes"
			}
			got = append(got, line)
		}
		slices.Sort(got)
		return got
	}
	want := answer(ledger)
	if !slices.Equal(want, slices.Sorted(slices.Values([]string{task + " wakes", taken + " wakes"}))) {
		t.Fatalf("from the store: %v; want the ticket and the mail taken up, not %s", want, waiting)
	}
	if got := answer(controller); !slices.Equal(got, want) {
		t.Errorf("through the controller's cache: %v; from the store: %v", got, want)
	}
}

// Mail is no work of a session: neither its live reads nor the cached one that
// goes before them hold a session open for it.
func TestOpenMailIsNoAssignedWorkThroughTheCache(t *testing.T) {
	controller, cache, ledger, _, taken, waiting := controllerStoreWithMail(t)
	for name, store := range map[string]beads.Store{"controller": controller, "cache": cache, "store": ledger} {
		for assignee, want := range map[string]bool{"worker-1": true, "worker-2": false, "worker-3": false} {
			got, err := sessionHasOpenAssignedWorkInStoreByIdentifiers(store, []string{assignee})
			if err != nil || got != want {
				t.Errorf("%s: %s has open work = %v, %v; want %v (mail %s, %s)", name, assignee, got, err, want, taken, waiting)
			}
		}
	}
}
