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
	// partial makes each listing but that of a molecule's steps come with an error
	// for a row that could not be read.
	partial bool
}

func (s *bdStepStore) List(query beads.ListQuery) ([]beads.Bead, error) {
	s.lists++
	if query.Type != "" && !slices.Contains(doctor.RequiredCustomTypes, query.Type) {
		return nil, fmt.Errorf("bd list: exit status 1: Error: invalid issue type %q", query.Type)
	}
	rows, err := s.MemStore.List(query)
	if err == nil && s.partial && query.ParentID == "" {
		err = &beads.PartialResultError{Op: "bd list", Err: errors.New("one row cannot be decoded")}
	}
	return rows, err
}

// A row that cannot be read hides nothing that was read: not the agent's molecule,
// not a bead that is routed to it, and not its plain work.
func TestActiveWispStepDespiteAnUnreadableRow(t *testing.T) {
	for _, tc := range []struct {
		name string
		seed func(t *testing.T, work, graph *beads.MemStore) (want string)
	}{
		{"an assigned molecule", func(t *testing.T, _, graph *beads.MemStore) string {
			root := mustCreateInProgress(t, graph, beads.Bead{Title: "root", Type: "molecule", Assignee: "alice"})
			return mustCreateInProgress(t, graph, beads.Bead{Title: "the step", Type: "step", ParentID: root.ID}).Title
		}},
		{"a routed bead with a molecule", func(t *testing.T, work, graph *beads.MemStore) string {
			root := mustCreateInProgress(t, graph, beads.Bead{Title: "root", Type: "molecule"})
			mustCreateOpen(t, work, beads.Bead{
				Title: "the source bead", Type: "task",
				Metadata: map[string]string{beadmeta.MoleculeIDMetadataKey: root.ID, beadmeta.RoutedToMetadataKey: "alice"},
			})
			return mustCreateInProgress(t, graph, beads.Bead{Title: "the step", Type: "step", ParentID: root.ID}).Title
		}},
		{"a claimed bead", func(t *testing.T, work, _ *beads.MemStore) string {
			return mustCreateInProgress(t, work, beads.Bead{Title: "the plain bead", Description: "work", Type: "task", Assignee: "alice"}).Title
		}},
	} {
		for _, stores := range []string{"one store", "two stores"} {
			t.Run(tc.name+" in "+stores, func(t *testing.T) {
				work := &bdStepStore{MemStore: beads.NewMemStore(), partial: true}
				graph := work
				if stores == "two stores" {
					// Ids of its own, so that a look into the wrong store finds nothing.
					graph = &bdStepStore{MemStore: beads.NewMemStoreFrom(100, nil, nil), partial: true}
				}
				want := tc.seed(t, work.MemStore, graph.MemStore)
				got, known := lookupActiveWispStep(work, graph, []string{"alice"})
				if got == nil || got.Title != want || known {
					t.Errorf("active step %v, known %v; want %q, and that a read failed", got, known, want)
				}
			})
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
