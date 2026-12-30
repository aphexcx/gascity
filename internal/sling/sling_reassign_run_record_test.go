package sling

import (
	"context"
	"errors"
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
	"github.com/gastownhall/gascity/internal/session"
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
		beadmeta.FailureReasonMetadataKey:    "pin 4 is not merged",
		beadmeta.WorkOutcomeMetadataKey:      "blocked",
		beadmeta.WorkCommitMetadataKey:       "6cfd30be8e4c15aec29b917056f9e42cfd645c8b",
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
	pokes := 0
	deps := testDeps(&config.City{Workspace: config.Workspace{Name: "test"}}, runtime.NewFake(), newFakeRunner().run)
	deps.Notify = pokeCounter{pokes: &pokes}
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
	if pokes != 1 {
		t.Errorf("controller pokes = %d, want 1", pokes)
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

// attachedChildBatch is a convoy whose one child is routed to the target, held by
// assignee ("" for nobody) and carries a live molecule, slung to a target with an
// old-form default formula.
func attachedChildBatch(assignee string, pokes *int) (SlingOpts, SlingDeps, *beads.MemStore) {
	deps := testDeps(&config.City{Workspace: config.Workspace{Name: "test"}}, runtime.NewFake(), newFakeRunner().run)
	deps.Notify = pokeCounter{pokes: pokes}
	store := beads.NewMemStoreFrom(0, []beads.Bead{
		{ID: "cv-1", Title: "convoy", Type: "convoy", Status: "open"},
		{ID: "wk-1", Title: "work", Type: "task", Status: "open", Assignee: assignee, ParentID: "cv-1", Metadata: endedRunRecord()},
		{ID: "mol-1", Title: "molecule", Type: "molecule", Status: "open", ParentID: "wk-1"},
	}, []beads.Dep{
		{IssueID: "wk-1", DependsOnID: "cv-1", Type: "parent-child"},
		{IssueID: "mol-1", DependsOnID: "wk-1", Type: "parent-child"},
	})
	deps.Store = store
	formula := "code-review"
	return testOpts(config.Agent{Name: "worker", MaxActiveSessions: intPtr(1), DefaultSlingFormula: &formula}, "cv-1"), deps, store
}

func assertMoleculeKept(t *testing.T, store beads.Store, result SlingResult) {
	t.Helper()
	mol, err := store.Get("mol-1")
	if err != nil {
		t.Fatal(err)
	}
	if mol.Status != "open" || len(result.AutoBurned) != 0 {
		t.Errorf("molecule status = %q, burned = %q, want it left alone", mol.Status, result.AutoBurned)
	}
}

// The same holds for a convoy's child, whose skip line alone would hide the release:
// its molecule stays, whoever held the child.
func TestBatchReassignOfAnAttachedChildKeepsItsMolecule(t *testing.T) {
	for name, assignee := range map[string]string{"unassigned": "", "held by another agent": "mayor"} {
		t.Run(name, func(t *testing.T) {
			pokes := 0
			opts, deps, store := attachedChildBatch(assignee, &pokes)
			opts.Reassign = true

			result, err := DoSlingBatch(opts, deps, store)
			if err != nil {
				t.Fatalf("DoSlingBatch: %v", err)
			}
			if want := "released wk-1; its route to worker is kept and no new molecule is attached"; result.IdempotentCt != 1 || !slices.Contains(result.BeadWarnings, want) {
				t.Errorf("idempotent=%d warnings=%q, want the skipped child's release said", result.IdempotentCt, result.BeadWarnings)
			}
			if pokes != 1 {
				t.Errorf("controller pokes = %d, want 1 for the released child", pokes)
			}
			assertMoleculeKept(t, store, result)
			assertRunRecordCleared(t, store)
		})
	}
}

// Without a molecule there is nothing to protect: the released child gets the
// formula and the route, as a single ticket does. A child held by the target's own
// name has no route to keep either.
func TestBatchReassignAttachesTheFormulaToABareChild(t *testing.T) {
	for name, child := range map[string]beads.Bead{
		"routed and unassigned":            {Metadata: map[string]string{beadmeta.RoutedToMetadataKey: "worker"}},
		"routed, held by another agent":    {Assignee: "mayor", Metadata: map[string]string{beadmeta.RoutedToMetadataKey: "worker"}},
		"assigned to the target, no route": {Assignee: "worker"},
	} {
		t.Run(name, func(t *testing.T) {
			pokes := 0
			opts, deps, _ := attachedChildBatch("", &pokes)
			child.ID, child.Title, child.Type, child.Status, child.ParentID = "wk-1", "work", "task", "open", "cv-1"
			store := beads.NewMemStoreFrom(0, []beads.Bead{
				{ID: "cv-1", Title: "convoy", Type: "convoy", Status: "open"}, child,
			}, []beads.Dep{{IssueID: "wk-1", DependsOnID: "cv-1", Type: "parent-child"}})
			deps.Store = store
			deps.Router = storeRouter{store}
			opts.Reassign = true

			result, err := DoSlingBatch(opts, deps, store)
			if err != nil {
				t.Fatalf("DoSlingBatch: %v", err)
			}
			if result.Routed != 1 || result.Children[0].WispRootID == "" {
				t.Errorf("children = %+v, want the formula attached and the child routed", result.Children)
			}
			got, err := store.Get("wk-1")
			if err != nil {
				t.Fatal(err)
			}
			if got.Assignee != "" || got.Metadata[beadmeta.RoutedToMetadataKey] != "worker" {
				t.Errorf("wk-1 = assignee %q route %q, want it free and routed to worker", got.Assignee, got.Metadata[beadmeta.RoutedToMetadataKey])
			}
			if pokes != 1 {
				t.Errorf("controller pokes = %d, want 1", pokes)
			}
		})
	}
}

// A convoy slung again to the same target skips a child it routed before, so it
// must not burn that child's molecule either.
func TestBatchReslingKeepsTheMoleculeOfARoutedChild(t *testing.T) {
	pokes := 0
	opts, deps, store := attachedChildBatch("", &pokes)

	result, err := DoSlingBatch(opts, deps, store)
	if err != nil {
		t.Fatalf("DoSlingBatch: %v", err)
	}
	if result.IdempotentCt != 1 || result.Routed != 0 || pokes != 0 {
		t.Errorf("idempotent=%d routed=%d pokes=%d, want one skipped child and no wake", result.IdempotentCt, result.Routed, pokes)
	}
	assertMoleculeKept(t, store, result)
}

// The release and the route are two writes. When the second fails, the ticket is
// free and nobody's: the failure must say so, or it reads as "nothing happened".
func TestReassignSaysTheTicketWasReleasedWhenTheRouteFails(t *testing.T) {
	for _, tc := range []struct {
		name, target string
		sling        func(SlingOpts, SlingDeps, *beads.MemStore) (SlingResult, error)
	}{
		{"single ticket", "wk-1", func(o SlingOpts, d SlingDeps, s *beads.MemStore) (SlingResult, error) { return DoSling(o, d, s) }},
		{"convoy child", "cv-1", func(o SlingOpts, d SlingDeps, s *beads.MemStore) (SlingResult, error) { return DoSlingBatch(o, d, s) }},
	} {
		for _, reassign := range []bool{true, false} {
			t.Run(tc.name+" reassign="+strconv.FormatBool(reassign), func(t *testing.T) {
				deps := testDeps(&config.City{Workspace: config.Workspace{Name: "test"}}, runtime.NewFake(), newFakeRunner().run)
				deps.Router = failingRouter{}
				store := beads.NewMemStoreFrom(0, []beads.Bead{
					{ID: "cv-1", Title: "convoy", Type: "convoy", Status: "open"},
					{ID: "wk-1", Title: "work", Type: "task", Status: "open", ParentID: "cv-1"},
				}, []beads.Dep{{IssueID: "wk-1", DependsOnID: "cv-1", Type: "parent-child"}})
				deps.Store = store
				opts := testOpts(config.Agent{Name: "worker", MaxActiveSessions: intPtr(1)}, tc.target)
				opts.Reassign = reassign
				opts.NoConvoy = true

				result, err := tc.sling(opts, deps, store)
				if err == nil {
					t.Fatal("a failed route write must fail the sling")
				}
				if got := slices.Equal(result.Released, []string{"wk-1"}); got != reassign || len(result.Released) > 1 {
					t.Errorf("released = %q, want the released ticket named: %v", result.Released, reassign)
				}
			})
		}
	}
}

// storeRouter writes the route as the built-in router does.
type storeRouter struct{ store beads.Store }

func (r storeRouter) Route(_ context.Context, req RouteRequest) error {
	return r.store.SetMetadata(req.BeadID, beadmeta.RoutedToMetadataKey, req.Target)
}

type failingRouter struct{}

func (failingRouter) Route(context.Context, RouteRequest) error {
	return errors.New("store contention")
}

// The release retried after a revision conflict is built from the reread row, so
// a run-record key written in between is cleared too.
func TestReassignReleaseClearsARunRecordWrittenAfterTheRead(t *testing.T) {
	read := beads.Bead{ID: "wk-1", Status: "open"}
	if _, ok := reassignmentRelease(read, "open", "", "sess-caller").Metadata[beadmeta.OutcomeMetadataKey]; ok {
		t.Fatal("the release writes a key the ticket does not carry")
	}
	store := &conflictOnceStore{MemStore: beads.NewMemStoreFrom(0, []beads.Bead{
		{ID: "wk-1", Title: "work", Type: "task", Status: "open", Metadata: map[string]string{beadmeta.OutcomeMetadataKey: beadmeta.OutcomeFail}},
	}, nil)}
	if err := reopenForReassignInStore(store, "wk-1", read, "", "sess-caller"); err != nil {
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
// reassigned it, when, the old holder and every old value. A later --reassign adds
// its own line and keeps the earlier ones.
func TestReassignLogKeepsEveryClearedValue(t *testing.T) {
	for name, open := range map[string]func(*testing.T) (beads.Store, error){
		"memory": func(*testing.T) (beads.Store, error) { return beads.NewMemStore(), nil },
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
			work, err := store.Create(beads.Bead{Title: "work", Type: "task", Assignee: "first holder", Metadata: endedRunRecord()})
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

			want := []string{`reassigned by sess-one; cleared assignee="first holder" gc.session_id="sess-ended" gc.sessionId="sess-ended" ` +
				`gc.session_name="worker-sess-ended" gc.sessionName="worker-sess-ended" gc.claimed_at="2026-12-14T03:18:19Z" ` +
				`gc.outcome="fail" gc.failure_class="upstream-pin-pending" gc.failure_reason="pin 4 is not merged" ` +
				`gc.work_outcome="blocked" gc.work_commit="6cfd30be8e4c15aec29b917056f9e42cfd645c8b"`}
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

			holder := "second holder"
			if err := store.Update(work.ID, beads.UpdateOpts{Assignee: &holder}); err != nil {
				t.Fatal(err)
			}
			want = append(want, `reassigned by sess-three; cleared assignee="second holder"`)
			reassign("sess-three")
			if got := reassignLogLines(t, store, work.ID, since); !slices.Equal(got, want) {
				t.Fatalf("reassign log = %q, want %q", got, want)
			}
		})
	}
}

// The holder a --reassign takes a ticket from is named in the log, also when no run
// left a record, and for a convoy's child whose molecule stays attached.
func TestReassignLogNamesTheOldHolder(t *testing.T) {
	const wantHolder = `reassigned by sess-caller; cleared assignee="rig/old \"one\""`
	for name, target := range map[string]string{"single ticket": "wk-1", "convoy child": "cv-1"} {
		for _, runRecord := range []bool{true, false} {
			t.Run(name+" run record="+strconv.FormatBool(runRecord), func(t *testing.T) {
				since, pokes := time.Now(), 0
				opts, deps, store := attachedChildBatch(`rig/old "one"`, &pokes)
				if !runRecord {
					for _, key := range RunRecordMetadataKeys {
						if err := store.SetMetadata("wk-1", key, ""); err != nil {
							t.Fatal(err)
						}
					}
				}
				deps.Actor = "sess-caller"
				opts.BeadOrFormula, opts.Reassign, opts.NoConvoy = target, true, true

				result, err := DoSlingBatch(opts, deps, store)
				if err != nil {
					t.Fatalf("DoSlingBatch: %v", err)
				}
				got, err := store.Get("wk-1")
				if err != nil {
					t.Fatal(err)
				}
				if got.Assignee != "" {
					t.Errorf("assignee = %q after --reassign, want none", got.Assignee)
				}
				assertMoleculeKept(t, store, result)

				lines := reassignLogLines(t, store, "wk-1", since)
				if len(lines) != 1 {
					t.Fatalf("reassign log = %q, want one line", lines)
				}
				record, named := strings.CutPrefix(lines[0], wantHolder)
				if !named {
					t.Fatalf("reassign log = %q, want it to begin with %q", lines[0], wantHolder)
				}
				if runRecord && !strings.Contains(record, ` gc.failure_reason="pin 4 is not merged"`) {
					t.Errorf("reassign log = %q, want the old failure reason beside the holder", lines[0])
				}
				if !runRecord && record != "" {
					t.Errorf("reassign log = %q, want nothing after the holder", lines[0])
				}
			})
		}
	}
}

// A convoy's child that was released and keeps its route and molecule is neither
// routed nor failed. When another child is refused, the error speaks of that one
// alone, so the result has to name the released child.
func TestBatchReassignNamesAReleasedChildBesideARefusedOne(t *testing.T) {
	pokes := 0
	opts, deps, store := attachedChildBatch("mayor", &pokes)
	opts.Reassign = true
	later := time.Now().Add(time.Hour)
	deferred, err := store.Create(beads.Bead{Title: "later", Type: "task", ParentID: "cv-1", DeferUntil: &later})
	if err != nil {
		t.Fatal(err)
	}

	result, err := DoSlingBatch(opts, deps, store)
	if err == nil || !strings.Contains(err.Error(), "is deferred until") {
		t.Fatalf("DoSlingBatch = %v, want the refusal of %s", err, deferred.ID)
	}
	if !slices.Equal(result.ReleasedKept, []string{"wk-1"}) || len(result.Released) != 0 || result.Routed != 0 || result.Failed != 1 {
		t.Errorf("released and kept %q, released %q, routed %d, failed %d; want wk-1 released with its route kept and one failure",
			result.ReleasedKept, result.Released, result.Routed, result.Failed)
	}
	if pokes != 1 {
		t.Errorf("controller pokes = %d, want 1 for the released child", pokes)
	}
	assertMoleculeKept(t, store, result)
}

// The holder of a ticket can be a session of the target that is older than a
// change of the agent's import. It still carries the agent's name from before,
// and the controller takes it for the agent's own.
func TestASessionUnderTheTargetsOlderImportNameIsItsOwn(t *testing.T) {
	for _, tc := range []struct {
		name     string
		agents   []config.Agent
		template string
		want     bool
	}{
		{"the import is gone", []config.Agent{{Name: "worker", Dir: "rig"}}, "rig/pack.worker", true},
		{"the import is new", []config.Agent{{Name: "worker", Dir: "rig", BindingName: "pack"}}, "rig/worker", true},
		{"both agents exist", []config.Agent{{Name: "worker", Dir: "rig"}, {Name: "worker", Dir: "rig", BindingName: "pack"}}, "rig/pack.worker", false},
		{"another rig", []config.Agent{{Name: "worker", Dir: "rig"}}, "other/pack.worker", false},
		{"another agent", []config.Agent{{Name: "worker", Dir: "rig"}}, "rig/pack.boss", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deps := testDeps(&config.City{Workspace: config.Workspace{Name: "test"}, Agents: tc.agents}, runtime.NewFake(), newFakeRunner().run)
			store := beads.NewMemStoreFrom(0, []beads.Bead{
				{ID: "sess-1", Title: "session", Type: session.BeadType, Status: "open", Labels: []string{session.LabelSession}, Metadata: map[string]string{
					"template": tc.template, "session_name": "s-1", "state": "active",
				}},
			}, nil)
			deps.Store = store
			target := tc.agents[0]
			ticket := beads.Bead{ID: "wk-1", Status: "in_progress", Assignee: "sess-1", Metadata: map[string]string{beadmeta.RoutedToMetadataKey: target.QualifiedName()}}
			served, err := AssigneeServedByTarget(ticket, target, deps)
			if err != nil || served != tc.want {
				t.Errorf("served = %t, %v, want %t", served, err, tc.want)
			}
			if own := assigneeIsOwnPoolSession(deps.Cfg, "sess-1", target.QualifiedName(), store); own != tc.want {
				t.Errorf("own pool session = %t, want %t", own, tc.want)
			}
		})
	}
}
