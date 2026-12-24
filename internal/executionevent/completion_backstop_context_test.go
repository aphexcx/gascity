package executionevent

import (
	"context"
	"testing"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/events"
)

// cancelAfterStepListsStore cancels a context once a sweep has issued n
// per-root step listings, standing in for a city stop that lands mid-chunk.
type cancelAfterStepListsStore struct {
	beads.Store
	after  int
	cancel context.CancelFunc
	steps  []string
}

func (s *cancelAfterStepListsStore) ListByMetadata(filter map[string]string, limit int, opts ...beads.QueryOpt) ([]beads.Bead, error) {
	if rootID, ok := filter[beadmeta.RootBeadIDMetadataKey]; ok {
		s.steps = append(s.steps, rootID)
		if len(s.steps) == s.after {
			s.cancel()
		}
	}
	return s.Store.ListByMetadata(filter, limit, opts...)
}

// TestCompletionBackstopPassContextStopsBetweenRootsAndResumes pins the two
// halves of a canceled chunk. The chunk stops before the next root once its
// context ends, so a city stop waits for one root's store calls rather than the
// rest of the chunk; and it keeps its cursor after the last root it visited and
// reports the sweep incomplete, so the next pass visits every root the stopped
// one did not, and none twice.
func TestCompletionBackstopPassContextStopsBetweenRootsAndResumes(t *testing.T) {
	backing, rootIDs, _ := completionCorpus(t, 6)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store := &cancelAfterStepListsStore{Store: backing, after: 2, cancel: cancel}
	journal := events.NewFake()
	stores := []beads.GraphStore{{Store: store}}
	backstop := &CompletionBackstop{ChunkSize: 64}

	cut := backstop.PassContext(ctx, journal, stores, "execution-reconcile")
	if cut.SweepComplete {
		t.Fatal("a chunk its context stopped reported the sweep complete")
	}
	if cut.RootsVisited != 2 || len(store.steps) != 2 {
		t.Fatalf("the stopped chunk visited %d roots with %d step listings, want 2 and 2: it walked on past its canceled context",
			cut.RootsVisited, len(store.steps))
	}

	rest := backstop.PassContext(context.Background(), journal, stores, "execution-reconcile")
	if !rest.SweepComplete || rest.RootsVisited != len(rootIDs)-2 {
		t.Fatalf("the next pass = %+v, want the remaining %d roots and a complete sweep", rest, len(rootIDs)-2)
	}
	seen := map[string]int{}
	for _, id := range store.steps {
		seen[id]++
	}
	for _, id := range rootIDs {
		if seen[id] != 1 {
			t.Fatalf("root %s was listed %d times across the stopped and the resumed pass, want once: listings %v", id, seen[id], store.steps)
		}
	}
	if cut.Emitted+rest.Emitted != len(rootIDs) {
		t.Fatalf("the two passes emitted %d facts, want one per root (%d)", cut.Emitted+rest.Emitted, len(rootIDs))
	}
}

// TestCompletionBackstopPassContextReadsNothingOnceCanceled: a pass that starts
// after the stop reads neither the journal nor any store, so a stop that lands
// as a sweep poll fires does not wait for a journal scan.
func TestCompletionBackstopPassContextReadsNothingOnceCanceled(t *testing.T) {
	backing, _, _ := completionCorpus(t, 3)
	store := &sweepCountingGraphStore{Store: backing}
	journal := &countingJournal{Provider: events.NewFake()}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	result := (&CompletionBackstop{ChunkSize: 64}).PassContext(ctx, journal, []beads.GraphStore{{Store: store}}, "execution-reconcile")
	if result.SweepComplete || result.RootsVisited != 0 {
		t.Fatalf("a canceled pass = %+v, want nothing visited and the sweep incomplete", result)
	}
	if journal.reads != 0 || journal.latestSeqs != 0 {
		t.Fatalf("a canceled pass read the journal %d time(s) and its head %d time(s), want neither", journal.reads, journal.latestSeqs)
	}
	if store.rootLists != 0 || store.stepLists != 0 {
		t.Fatalf("a canceled pass issued %d root and %d step listings, want none", store.rootLists, store.stepLists)
	}
}
