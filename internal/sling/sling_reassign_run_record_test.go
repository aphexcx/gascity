package sling

import (
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/runtime"
)

// pokeCounter counts the controller wakes a sling asked for.
type pokeCounter struct {
	testNotifier
	pokes *int
}

func (n pokeCounter) PokeController(string) { *n.pokes++ }

// endedRunRecord is what a finished worker leaves on the ticket it held.
func endedRunRecord() map[string]string {
	return map[string]string{
		beadmeta.RoutedToMetadataKey:         "worker",
		beadmeta.SessionIDMetadataKey:        "sess-ended",
		beadmeta.SessionIDCamelMetadataKey:   "sess-ended",
		beadmeta.SessionNameMetadataKey:      "worker-sess-ended",
		beadmeta.SessionNameCamelMetadataKey: "worker-sess-ended",
		beadmeta.ClaimedAtMetadataKey:        "2026-12-14T03:18:19Z",
		beadmeta.OutcomeMetadataKey:          beadmeta.OutcomeFail,
		beadmeta.FailureClassMetadataKey:     "upstream-pin-pending",
		beadmeta.LastPoolSlotMetadataKey:     "worker#1",
		"gc.work_branch":                     "wk-1",
	}
}

func assertRunRecordCleared(t *testing.T, store beads.Store) {
	t.Helper()
	const id = "wk-1"
	got, err := store.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Assignee != "" || got.Status != "open" {
		t.Errorf("%s = status %q assignee %q, want open and unassigned", id, got.Status, got.Assignee)
	}
	for _, key := range RunRecordMetadataKeys {
		if v := got.Metadata[key]; v != "" {
			t.Errorf("%s: %s = %q after --reassign, want cleared", id, key, v)
		}
		if want := key + "=" + strconv.Quote(endedRunRecord()[key]); !strings.Contains(got.Metadata[beadmeta.ReassignLogMetadataKey], want) {
			t.Errorf("%s: reassign log %q does not keep %s", id, got.Metadata[beadmeta.ReassignLogMetadataKey], want)
		}
	}
	for key, want := range map[string]string{
		beadmeta.RoutedToMetadataKey:     "worker",
		beadmeta.LastPoolSlotMetadataKey: "worker#1",
		"gc.work_branch":                 "wk-1",
	} {
		if v := got.Metadata[key]; v != want {
			t.Errorf("%s: %s = %q, want %q kept", id, key, v, want)
		}
	}
}

// --reassign of a ticket already routed to its target used to release it and
// then answer "already routed, skipping": the ended run's record stayed on the
// ticket and nothing woke the controller.
func TestReassignOfARoutedTicketIsAFreshDispatch(t *testing.T) {
	for name, target := range map[string]config.Agent{
		"named lane": {Name: "worker", MaxActiveSessions: intPtr(1)},
		"pool":       {Name: "worker", MinActiveSessions: intPtr(0), MaxActiveSessions: intPtr(3)},
	} {
		t.Run(name, func(t *testing.T) {
			pokes := 0
			deps := testDeps(&config.City{Workspace: config.Workspace{Name: "test"}}, runtime.NewFake(), newFakeRunner().run)
			deps.Notify = pokeCounter{pokes: &pokes}
			deps.Store = beads.NewMemStoreFrom(0, []beads.Bead{
				{ID: "wk-1", Title: "work", Type: "task", Status: "open", Assignee: "mayor", Metadata: endedRunRecord()},
			}, nil)
			opts := testOpts(target, "wk-1")
			opts.Reassign = true
			opts.NoConvoy = true

			result, err := DoSling(opts, deps, deps.Store)
			if err != nil {
				t.Fatalf("DoSling: %v", err)
			}
			if result.Idempotent {
				t.Error("--reassign reported an idempotent skip, want a dispatch")
			}
			if pokes != 1 {
				t.Errorf("controller pokes = %d, want 1", pokes)
			}
			assertRunRecordCleared(t, deps.Store)
		})
	}
}

// Without --reassign an ended run's record is left alone and the sling of a
// routed, unassigned ticket stays idempotent.
func TestPlainSlingKeepsTheRunRecord(t *testing.T) {
	deps := testDeps(&config.City{Workspace: config.Workspace{Name: "test"}}, runtime.NewFake(), newFakeRunner().run)
	deps.Store = beads.NewMemStoreFrom(0, []beads.Bead{
		{ID: "wk-1", Title: "work", Type: "task", Status: "open", Metadata: endedRunRecord()},
	}, nil)
	opts := testOpts(config.Agent{Name: "worker", MaxActiveSessions: intPtr(1)}, "wk-1")
	opts.NoConvoy = true

	result, err := DoSling(opts, deps, deps.Store)
	if err != nil {
		t.Fatalf("DoSling: %v", err)
	}
	if !result.Idempotent {
		t.Error("a plain re-sling must stay idempotent")
	}
	got, err := deps.Store.Get("wk-1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Metadata[beadmeta.SessionIDMetadataKey] != "sess-ended" {
		t.Error("a plain sling cleared the run record; only --reassign may")
	}
}

// A convoy's children take the batch path; a routed child released by
// --reassign is dispatched there too, not counted as already routed.
func TestBatchReassignOfRoutedChildIsAFreshDispatch(t *testing.T) {
	deps := testDeps(&config.City{Workspace: config.Workspace{Name: "test"}}, runtime.NewFake(), newFakeRunner().run)
	store := beads.NewMemStoreFrom(0, []beads.Bead{
		{ID: "cv-1", Title: "convoy", Type: "convoy", Status: "open"},
		{ID: "wk-1", Title: "work", Type: "task", Status: "open", ParentID: "cv-1", Metadata: endedRunRecord()},
	}, []beads.Dep{{IssueID: "wk-1", DependsOnID: "cv-1", Type: "parent-child"}})
	deps.Store = store
	opts := testOpts(config.Agent{Name: "worker", MaxActiveSessions: intPtr(1)}, "cv-1")
	opts.Reassign = true

	result, err := DoSlingBatch(opts, deps, store)
	if err != nil {
		t.Fatalf("DoSlingBatch: %v", err)
	}
	if result.Routed != 1 || result.IdempotentCt != 0 {
		t.Errorf("routed=%d idempotent=%d, want 1 and 0", result.Routed, result.IdempotentCt)
	}
	assertRunRecordCleared(t, store)
}

// A formula-backed route keeps its idempotent answer, which protects the attached
// molecule, but the release stands: it is said, and the controller is woken.
func TestReassignOfAnAttachedTicketWakesTheController(t *testing.T) {
	pokes := 0
	deps := testDeps(&config.City{Workspace: config.Workspace{Name: "test"}}, runtime.NewFake(), newFakeRunner().run)
	deps.Notify = pokeCounter{pokes: &pokes}
	deps.Store = beads.NewMemStoreFrom(0, []beads.Bead{
		{ID: "wk-1", Title: "work", Type: "task", Status: "open", Assignee: "mayor", Metadata: endedRunRecord()},
		{ID: "mol-1", Title: "molecule", Type: "molecule", Status: "open", ParentID: "wk-1"},
	}, []beads.Dep{{IssueID: "mol-1", DependsOnID: "wk-1", Type: "parent-child"}})
	formula := "code-review"
	opts := testOpts(config.Agent{Name: "worker", MaxActiveSessions: intPtr(1), DefaultSlingFormula: &formula}, "wk-1")
	opts.Reassign = true
	opts.NoConvoy = true

	result, err := DoSling(opts, deps, deps.Store)
	if err != nil {
		t.Fatalf("DoSling: %v", err)
	}
	if !result.Idempotent || result.WispRootID != "" {
		t.Errorf("idempotent=%v wisp=%q, want the attached molecule left alone", result.Idempotent, result.WispRootID)
	}
	if want := "released wk-1; its route to worker is kept and no new molecule is attached"; !slices.Contains(result.BeadWarnings, want) {
		t.Errorf("warnings = %q, want %q", result.BeadWarnings, want)
	}
	if pokes != 1 {
		t.Errorf("controller pokes = %d, want 1", pokes)
	}
	assertRunRecordCleared(t, deps.Store)
}

// The same holds for a convoy's child, whose skip line alone would hide the release.
func TestBatchReassignOfAnAttachedChildSaysItWasReleased(t *testing.T) {
	deps := testDeps(&config.City{Workspace: config.Workspace{Name: "test"}}, runtime.NewFake(), newFakeRunner().run)
	store := beads.NewMemStoreFrom(0, []beads.Bead{
		{ID: "cv-1", Title: "convoy", Type: "convoy", Status: "open"},
		{ID: "wk-1", Title: "work", Type: "task", Status: "open", ParentID: "cv-1", Metadata: endedRunRecord()},
	}, []beads.Dep{{IssueID: "wk-1", DependsOnID: "cv-1", Type: "parent-child"}})
	deps.Store = store
	formula := "code-review"
	opts := testOpts(config.Agent{Name: "worker", MaxActiveSessions: intPtr(1), DefaultSlingFormula: &formula}, "cv-1")
	opts.Reassign = true

	result, err := DoSlingBatch(opts, deps, store)
	if err != nil {
		t.Fatalf("DoSlingBatch: %v", err)
	}
	if want := "released wk-1; its route to worker is kept and no new molecule is attached"; result.IdempotentCt != 1 || !slices.Contains(result.BeadWarnings, want) {
		t.Errorf("idempotent=%d warnings=%q, want the skipped child's release said", result.IdempotentCt, result.BeadWarnings)
	}
	assertRunRecordCleared(t, store)
}

// The release retried after a revision conflict is built from the reread row, so
// a run-record key written in between is cleared too.
func TestReassignReleaseClearsARunRecordWrittenAfterTheRead(t *testing.T) {
	read := beads.Bead{ID: "wk-1", Status: "open"}
	if _, ok := reassignmentRelease(read, "sess-caller").Metadata[beadmeta.OutcomeMetadataKey]; ok {
		t.Fatal("the release writes a key the ticket does not carry")
	}
	store := &conflictOnceStore{MemStore: beads.NewMemStoreFrom(0, []beads.Bead{
		{ID: "wk-1", Title: "work", Type: "task", Status: "open", Metadata: map[string]string{beadmeta.OutcomeMetadataKey: beadmeta.OutcomeFail}},
	}, nil)}
	if err := reopenForReassignInStore(store, "wk-1", read, "sess-caller"); err != nil {
		t.Fatal(err)
	}
	got, err := store.Get("wk-1")
	if err != nil {
		t.Fatal(err)
	}
	if v := got.Metadata[beadmeta.OutcomeMetadataKey]; v != "" || store.writes != 2 {
		t.Fatalf("gc.outcome = %q after %d writes, want it cleared by the retry", v, store.writes)
	}
	if log := got.Metadata[beadmeta.ReassignLogMetadataKey]; !strings.Contains(log, `gc.outcome="fail"`) {
		t.Errorf("reassign log = %q, want the value the retry cleared", log)
	}
}

// conflictOnceStore refuses the first conditional write, as a concurrent writer
// would make it.
type conflictOnceStore struct {
	*beads.MemStore
	writes int
}

func (s *conflictOnceStore) UpdateIfMatch(id string, _ int64, opts beads.UpdateOpts) error {
	s.writes++
	if s.writes == 1 {
		return &beads.PreconditionFailedError{}
	}
	return s.Update(id, opts)
}

// reassignLogLines splits a ticket's reassign log and returns each line without
// its time, which must lie between since and now.
func reassignLogLines(t *testing.T, store beads.Store, id string, since time.Time) []string {
	t.Helper()
	b, err := store.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	log := b.Metadata[beadmeta.ReassignLogMetadataKey]
	if log == "" {
		return nil
	}
	lines := strings.Split(log, "\n")
	for i, line := range lines {
		stamp, rest, _ := strings.Cut(line, " ")
		at, err := time.Parse(time.RFC3339, stamp)
		if err != nil || at.Before(since.Truncate(time.Second)) || at.After(time.Now()) {
			t.Errorf("line %q: time %q is not the time of the reassignment (%v)", line, stamp, err)
		}
		lines[i] = rest
	}
	return lines
}

// What --reassign clears is written to the ticket in the same update: who
// reassigned it, when, and every old value. A later --reassign adds its own line
// and keeps the earlier ones.
func TestReassignLogKeepsEveryClearedValue(t *testing.T) {
	for name, open := range map[string]func(*testing.T) (beads.Store, error){
		"memory": func(*testing.T) (beads.Store, error) { return beads.NewMemStore(), nil }, //nolint:unparam // the openers of the table share one type
		"file": func(t *testing.T) (beads.Store, error) {
			return beads.OpenFileStore(fsys.OSFS{}, filepath.Join(t.TempDir(), "beads.json"))
		},
		"sqlite": func(t *testing.T) (beads.Store, error) { return beads.OpenSQLiteStore(t.TempDir()) },
	} {
		t.Run(name, func(t *testing.T) {
			since := time.Now()
			store, err := open(t)
			if err != nil {
				t.Fatal(err)
			}
			if closer, ok := store.(interface{ CloseStore() error }); ok {
				t.Cleanup(func() {
					if err := closer.CloseStore(); err != nil {
						t.Errorf("closing the store: %v", err)
					}
				})
			}
			work, err := store.Create(beads.Bead{Title: "work", Type: "task", Metadata: endedRunRecord()})
			if err != nil {
				t.Fatal(err)
			}
			deps := testDeps(&config.City{Workspace: config.Workspace{Name: "test"}}, runtime.NewFake(), newFakeRunner().run)
			deps.Store = store
			opts := testOpts(config.Agent{Name: "worker", MaxActiveSessions: intPtr(1)}, work.ID)
			opts.Reassign, opts.NoConvoy = true, true
			reassign := func(actor string) {
				t.Helper()
				deps.Actor = actor
				if _, err := DoSling(opts, deps, store); err != nil {
					t.Fatalf("DoSling: %v", err)
				}
			}

			want := []string{`reassigned by sess-one; cleared gc.session_id="sess-ended" gc.sessionId="sess-ended" ` +
				`gc.session_name="worker-sess-ended" gc.sessionName="worker-sess-ended" gc.claimed_at="2026-12-14T03:18:19Z" ` +
				`gc.outcome="fail" gc.failure_class="upstream-pin-pending"`}
			reassign("sess-one")
			if got := reassignLogLines(t, store, work.ID, since); !slices.Equal(got, want) {
				t.Fatalf("reassign log = %q, want %q", got, want)
			}

			// Nothing is left to clear, so nothing is added.
			reassign("sess-idle")
			if got := reassignLogLines(t, store, work.ID, since); !slices.Equal(got, want) {
				t.Fatalf("reassign log after a release that cleared nothing = %q, want %q", got, want)
			}

			if err := store.SetMetadataBatch(work.ID, map[string]string{
				beadmeta.SessionIDMetadataKey:    "sess-next",
				beadmeta.FailureClassMetadataKey: "line one\nsays \"no\"",
			}); err != nil {
				t.Fatal(err)
			}
			want = append(want, `reassigned by sess-two; cleared gc.session_id="sess-next" gc.failure_class="line one\nsays \"no\""`)
			reassign("sess-two")
			if got := reassignLogLines(t, store, work.ID, since); !slices.Equal(got, want) {
				t.Fatalf("reassign log = %q, want %q", got, want)
			}
		})
	}
}
