package main

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/doctor"
)

// bdStepStore refuses what bd refuses, a listing of a type it does not register,
// and counts the listings.
type bdStepStore struct {
	*beads.MemStore
	lists int
	// partial makes a listing by assignee come with an error for a row that could
	// not be read.
	partial bool
}

func (s *bdStepStore) List(query beads.ListQuery) ([]beads.Bead, error) {
	s.lists++
	if query.Type != "" && !slices.Contains(doctor.RequiredCustomTypes, query.Type) {
		return nil, fmt.Errorf("bd list: exit status 1: Error: invalid issue type %q", query.Type)
	}
	rows, err := s.MemStore.List(query)
	if err == nil && s.partial && len(query.Assignees) > 0 {
		err = &beads.PartialResultError{Op: "bd list", Err: errors.New("one row cannot be decoded")}
	}
	return rows, err
}

// A row of the agent's work that cannot be read hides neither its molecule nor a
// bead that is routed to it.
func TestActiveWispStepDespiteAnUnreadableRow(t *testing.T) {
	for _, assignee := range []string{"alice", ""} {
		store := &bdStepStore{MemStore: beads.NewMemStore(), partial: true}
		root := mustCreateInProgress(t, store.MemStore, beads.Bead{Title: "root", Type: "molecule", Assignee: assignee})
		step := mustCreateInProgress(t, store.MemStore, beads.Bead{Title: "the step", Type: "step", ParentID: root.ID})
		mustCreateOpen(t, store.MemStore, beads.Bead{
			Title: "the source bead", Type: "task",
			Metadata: map[string]string{beadmeta.MoleculeIDMetadataKey: root.ID, beadmeta.RoutedToMetadataKey: "alice"},
		})
		got, known := lookupActiveWispStep(store, store, []string{"alice"})
		if got == nil || got.ID != step.ID || known {
			t.Errorf("molecule of %q: step %v, known %v; want the step, and that a read failed", assignee, got, known)
		}
	}
}

// Every prompt waits for this lookup, and on a bd-backed store each listing is a
// process. Where one store holds everything, one listing answers for the agent's
// molecule and for its claimed work, and one more for what is routed to it.
func TestActiveWispStepOnABdStore(t *testing.T) {
	const step, source, plain = "the step", "the source bead", "the plain bead"
	formula := func(t *testing.T, store *beads.MemStore, assignee string) (root string) {
		root = mustCreateInProgress(t, store, beads.Bead{Title: "root", Type: "molecule", Assignee: assignee}).ID
		mustCreateInProgress(t, store, beads.Bead{Title: step, Description: "do it", Type: "step", ParentID: root})
		return root
	}
	for _, tc := range []struct {
		name  string
		seed  func(t *testing.T, store *beads.MemStore)
		want  string
		lists int
	}{
		{"nothing", func(*testing.T, *beads.MemStore) {}, "", 2},
		{"an assigned molecule", func(t *testing.T, store *beads.MemStore) {
			formula(t, store, "alice")
			mustCreateInProgress(t, store, beads.Bead{Title: plain, Description: "decoy", Type: "task", Assignee: "alice"})
		}, step, 2},
		{"a claimed bead with a molecule", func(t *testing.T, store *beads.MemStore) {
			mustCreateInProgress(t, store, beads.Bead{
				Title: source, Description: "work", Type: "task", Assignee: "alice-session",
				Metadata: map[string]string{beadmeta.MoleculeIDMetadataKey: formula(t, store, "")},
			})
		}, step, 2},
		{"a routed bead with a molecule", func(t *testing.T, store *beads.MemStore) {
			mustCreateOpen(t, store, beads.Bead{
				Title: source, Description: "work", Type: "task",
				Metadata: map[string]string{beadmeta.MoleculeIDMetadataKey: formula(t, store, ""), beadmeta.RoutedToMetadataKey: "alice"},
			})
		}, step, 3},
		{"a claimed bead without one", func(t *testing.T, store *beads.MemStore) {
			mustCreateInProgress(t, store, beads.Bead{Title: plain, Description: "work", Type: "task", Assignee: "alice"})
		}, plain, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &bdStepStore{MemStore: beads.NewMemStore()}
			tc.seed(t, store.MemStore)
			got, known := lookupActiveWispStep(store, store, []string{"alice", "alice-session", "gc-session"})
			title := ""
			if got != nil {
				title = got.Title
			}
			if title != tc.want || !known {
				t.Errorf("active step = %q (known %v), want %q", title, known, tc.want)
			}
			if store.lists != tc.lists {
				t.Errorf("%d listings, want %d", store.lists, tc.lists)
			}
		})
	}
}
