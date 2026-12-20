package beads_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/fsys"
)

func TestExplainReadyExclusion(t *testing.T) {
	shipped := map[string]string{beadmeta.WorkOutcomeMetadataKey: beadmeta.WorkOutcomeShipped}
	blockedOutcome := map[string]string{beadmeta.WorkOutcomeMetadataKey: beadmeta.WorkOutcomeBlocked}

	tests := []struct {
		name    string
		beads   []beads.Bead
		deps    []beads.Dep
		subject string
		// readyLeftOut makes the store's own Ready leave the subject out the
		// way bd does: bd's is_blocked closure carries a parent's hold down
		// parent-child edges and reads inline edges, which a MemStore's Ready
		// does not.
		readyLeftOut  bool
		wantExcluded  bool
		wantKind      beads.ReadyExclusionKind
		wantBlockedBy string
		wantHolder    string
	}{
		{
			name:    "open bead with no dependencies is ready",
			beads:   []beads.Bead{{ID: "w-1", Status: "open", Type: "task"}},
			subject: "w-1",
		},
		{
			name:         "open bead marked shipped is left out",
			beads:        []beads.Bead{{ID: "w-1", Status: "open", Type: "task", Metadata: shipped}},
			subject:      "w-1",
			wantExcluded: true,
			wantKind:     beads.ReadyExclusionShipped,
		},
		{
			name:    "a claimed bead is not explained",
			beads:   []beads.Bead{{ID: "w-1", Status: "in_progress", Type: "task", Metadata: shipped}},
			subject: "w-1",
		},
		{
			name: "open blocker names itself as the holder",
			beads: []beads.Bead{
				{ID: "w-1", Status: "open", Type: "task"},
				{ID: "w-2", Status: "open", Type: "task"},
			},
			deps:          []beads.Dep{{IssueID: "w-1", DependsOnID: "w-2", Type: "blocks"}},
			subject:       "w-1",
			wantExcluded:  true,
			wantKind:      beads.ReadyExclusionBlocked,
			wantBlockedBy: "w-2",
			wantHolder:    "w-2",
		},
		{
			// bd opens a waits-for gate through the spawner's children, not the
			// target's own status, and offers this row (the bd-gate-open
			// fixture); target-not-closed proves nothing for it.
			name: "a waits-for edge onto an open target is not named",
			beads: []beads.Bead{
				{ID: "w-1", Status: "open", Type: "task"},
				{ID: "w-2", Status: "in_progress", Type: "task"},
			},
			deps:    []beads.Dep{{IssueID: "w-1", DependsOnID: "w-2", Type: "waits-for"}},
			subject: "w-1",
		},
		{
			name: "a conditional-blocks edge onto an open target is not named",
			beads: []beads.Bead{
				{ID: "w-1", Status: "open", Type: "task"},
				{ID: "w-2", Status: "open", Type: "task"},
			},
			deps:    []beads.Dep{{IssueID: "w-1", DependsOnID: "w-2", Type: "conditional-blocks"}},
			subject: "w-1",
		},
		{
			name: "a parent held only by a waits-for gate holds nothing",
			beads: []beads.Bead{
				{ID: "w-1", Status: "open", Type: "task"},
				{ID: "w-p", Status: "open", Type: "molecule"},
				{ID: "w-s", Status: "open", Type: "task"},
			},
			deps: []beads.Dep{
				{IssueID: "w-1", DependsOnID: "w-p", Type: "parent-child"},
				{IssueID: "w-p", DependsOnID: "w-s", Type: "waits-for"},
			},
			subject: "w-1",
		},
		{
			name: "the store's own is_blocked=false is trusted",
			beads: []beads.Bead{
				{ID: "w-1", Status: "open", Type: "task", IsBlocked: boolPtr(false)},
				{ID: "w-2", Status: "open", Type: "task"},
			},
			deps:    []beads.Dep{{IssueID: "w-1", DependsOnID: "w-2", Type: "blocks"}},
			subject: "w-1",
		},
		{
			name: "a parent the store reads as not blocked holds nothing",
			beads: []beads.Bead{
				{ID: "w-1", Status: "open", Type: "task"},
				{ID: "w-p", Status: "open", Type: "epic", IsBlocked: boolPtr(false)},
				{ID: "w-g", Status: "open", Type: "gate"},
			},
			deps: []beads.Dep{
				{IssueID: "w-1", DependsOnID: "w-p", Type: "parent-child"},
				{IssueID: "w-p", DependsOnID: "w-g", Type: "blocks"},
			},
			subject: "w-1",
		},
		{
			name: "inline dependencies on the bead are read",
			beads: []beads.Bead{
				{ID: "w-1", Status: "open", Type: "task", Dependencies: []beads.Dep{{IssueID: "w-1", DependsOnID: "w-2", Type: "blocks"}}},
				{ID: "w-2", Status: "open", Type: "task"},
			},
			subject:       "w-1",
			readyLeftOut:  true,
			wantExcluded:  true,
			wantKind:      beads.ReadyExclusionBlocked,
			wantBlockedBy: "w-2",
			wantHolder:    "w-2",
		},
		{
			name: "closed blocker satisfies",
			beads: []beads.Bead{
				{ID: "w-1", Status: "open", Type: "task"},
				{ID: "w-2", Status: "closed", Type: "task", Metadata: shipped},
			},
			deps:    []beads.Dep{{IssueID: "w-1", DependsOnID: "w-2", Type: "blocks"}},
			subject: "w-1",
		},
		{
			name: "closed blocker typed blocked still blocks",
			beads: []beads.Bead{
				{ID: "w-1", Status: "open", Type: "task"},
				{ID: "w-2", Status: "closed", Type: "task", Metadata: blockedOutcome},
			},
			deps:          []beads.Dep{{IssueID: "w-1", DependsOnID: "w-2", Type: "blocks"}},
			subject:       "w-1",
			wantExcluded:  true,
			wantKind:      beads.ReadyExclusionBlocked,
			wantBlockedBy: "w-2",
			wantHolder:    "w-2",
		},
		{
			name: "non-blocking edge types are ignored",
			beads: []beads.Bead{
				{ID: "w-1", Status: "open", Type: "task"},
				{ID: "w-2", Status: "open", Type: "task"},
			},
			deps: []beads.Dep{
				{IssueID: "w-1", DependsOnID: "w-2", Type: "related"},
				{IssueID: "w-1", DependsOnID: "w-2", Type: "tracks"},
			},
			subject: "w-1",
		},
		{
			name:    "a blocker the store cannot find is not named",
			beads:   []beads.Bead{{ID: "w-1", Status: "open", Type: "task"}},
			deps:    []beads.Dep{{IssueID: "w-1", DependsOnID: "elsewhere-9", Type: "blocks"}},
			subject: "w-1",
		},
		{
			// The measured case: a child whose parent waits on an open gate.
			name: "child of a parent held by an open gate names the parent and the gate",
			beads: []beads.Bead{
				{ID: "wk-child", Status: "open", Type: "task"},
				{ID: "wk-parent", Status: "open", Type: "epic"},
				{ID: "wk-gate", Status: "open", Type: "gate"},
			},
			deps: []beads.Dep{
				{IssueID: "wk-child", DependsOnID: "wk-parent", Type: "parent-child"},
				{IssueID: "wk-parent", DependsOnID: "wk-gate", Type: "blocks"},
			},
			subject:       "wk-child",
			readyLeftOut:  true,
			wantExcluded:  true,
			wantKind:      beads.ReadyExclusionBlocked,
			wantBlockedBy: "wk-parent",
			wantHolder:    "wk-gate",
		},
		{
			name: "parent named by the parent field alone is followed",
			beads: []beads.Bead{
				{ID: "w-1", Status: "open", Type: "task", ParentID: "w-p"},
				{ID: "w-p", Status: "open", Type: "epic"},
				{ID: "w-g", Status: "open", Type: "gate"},
			},
			deps:          []beads.Dep{{IssueID: "w-p", DependsOnID: "w-g", Type: "blocks"}},
			subject:       "w-1",
			readyLeftOut:  true,
			wantExcluded:  true,
			wantKind:      beads.ReadyExclusionBlocked,
			wantBlockedBy: "w-p",
			wantHolder:    "w-g",
		},
		{
			name: "a blocked grandparent holds the grandchild through its parent",
			beads: []beads.Bead{
				{ID: "w-1", Status: "open", Type: "task"},
				{ID: "w-p", Status: "open", Type: "epic"},
				{ID: "w-gp", Status: "open", Type: "epic"},
				{ID: "w-g", Status: "open", Type: "gate"},
			},
			deps: []beads.Dep{
				{IssueID: "w-1", DependsOnID: "w-p", Type: "parent-child"},
				{IssueID: "w-p", DependsOnID: "w-gp", Type: "parent-child"},
				{IssueID: "w-gp", DependsOnID: "w-g", Type: "blocks"},
			},
			subject:       "w-1",
			readyLeftOut:  true,
			wantExcluded:  true,
			wantKind:      beads.ReadyExclusionBlocked,
			wantBlockedBy: "w-p",
			wantHolder:    "w-g",
		},
		{
			name: "an open parent that is not blocked holds nothing",
			beads: []beads.Bead{
				{ID: "w-1", Status: "open", Type: "task"},
				{ID: "w-p", Status: "open", Type: "epic"},
			},
			deps:    []beads.Dep{{IssueID: "w-1", DependsOnID: "w-p", Type: "parent-child"}},
			subject: "w-1",
		},
		{
			name: "a parent cycle terminates",
			beads: []beads.Bead{
				{ID: "w-1", Status: "open", Type: "task"},
				{ID: "w-p", Status: "open", Type: "epic"},
			},
			deps: []beads.Dep{
				{IssueID: "w-1", DependsOnID: "w-p", Type: "parent-child"},
				{IssueID: "w-p", DependsOnID: "w-1", Type: "parent-child"},
			},
			subject: "w-1",
		},
		{
			// A file or in-memory store's own Ready does not carry a parent's
			// hold down to its child: that store offers the child, so nothing
			// is named.
			name: "a child the store's own Ready offers is not named for its held parent",
			beads: []beads.Bead{
				{ID: "wk-child", Status: "open", Type: "task"},
				{ID: "wk-parent", Status: "open", Type: "epic"},
				{ID: "wk-gate", Status: "open", Type: "gate"},
			},
			deps: []beads.Dep{
				{IssueID: "wk-child", DependsOnID: "wk-parent", Type: "parent-child"},
				{IssueID: "wk-parent", DependsOnID: "wk-gate", Type: "blocks"},
			},
			subject: "wk-child",
		},
		{
			// The gate's sequence: P waits on a closed task whose outcome is
			// blocked. The readiness veto reads only a bead's own edges, so
			// Ready offers C, whose only edge is parent-child.
			name: "a parent's edge onto a closed blocked task does not hold a child Ready offers",
			beads: []beads.Bead{
				{ID: "w-c", Status: "open", Type: "task"},
				{ID: "w-p", Status: "open", Type: "task"},
				{ID: "w-b", Status: "closed", Type: "task", Metadata: blockedOutcome},
			},
			deps: []beads.Dep{
				{IssueID: "w-c", DependsOnID: "w-p", Type: "parent-child"},
				{IssueID: "w-p", DependsOnID: "w-b", Type: "blocks"},
			},
			subject: "w-c",
		},
		{
			name: "shipped is named before a blocker",
			beads: []beads.Bead{
				{ID: "w-1", Status: "open", Type: "task", Metadata: shipped},
				{ID: "w-2", Status: "open", Type: "task"},
			},
			deps:         []beads.Dep{{IssueID: "w-1", DependsOnID: "w-2", Type: "blocks"}},
			subject:      "w-1",
			wantExcluded: true,
			wantKind:     beads.ReadyExclusionShipped,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mem := beads.NewMemStoreFrom(100, tc.beads, tc.deps)
			subject, err := mem.Get(tc.subject)
			if err != nil {
				t.Fatalf("Get(%s): %v", tc.subject, err)
			}
			store := closureReadyStore{MemStore: mem}
			if tc.readyLeftOut {
				store.leftOut = map[string]bool{tc.subject: true}
			}
			got, excluded, err := beads.ExplainReadyExclusion(store, subject)
			if err != nil {
				t.Fatalf("ExplainReadyExclusion: %v", err)
			}
			if excluded != tc.wantExcluded {
				t.Fatalf("excluded = %v (kind %q, blocked by %q, holder %q), want %v", excluded, got.Kind, got.BlockedBy.ID, got.Holder.ID, tc.wantExcluded)
			}
			if !tc.wantExcluded {
				return
			}
			if got.Kind != tc.wantKind {
				t.Errorf("Kind = %q, want %q", got.Kind, tc.wantKind)
			}
			if got.BlockedBy.ID != tc.wantBlockedBy {
				t.Errorf("BlockedBy = %q, want %q", got.BlockedBy.ID, tc.wantBlockedBy)
			}
			if got.Holder.ID != tc.wantHolder {
				t.Errorf("Holder = %q, want %q", got.Holder.ID, tc.wantHolder)
			}
		})
	}
}

func boolPtr(v bool) *bool { return &v }

// closureReadyStore answers Ready the way bd answers it for the rows named in
// leftOut: bd's is_blocked closure carries a parent's hold down parent-child
// edges and reads a bead's inline edges, while a MemStore's own Ready judges
// only the store's own direct edges.
type closureReadyStore struct {
	*beads.MemStore
	leftOut map[string]bool
}

func (s closureReadyStore) Ready(query ...beads.ReadyQuery) ([]beads.Bead, error) {
	rows, err := s.MemStore.Ready(query...)
	kept := rows[:0]
	for _, b := range rows {
		if !s.leftOut[b.ID] {
			kept = append(kept, b)
		}
	}
	return kept, err
}

// relationlessStore answers DepList the way the bd Postgres backend does: the
// relation read is not implemented, while bd show still carries each bead's
// edges inline.
type relationlessStore struct {
	*beads.MemStore
}

// Ready leaves w-held out as bd does: it reads the inline edges this store's
// MemStore does not.
func (s relationlessStore) Ready(query ...beads.ReadyQuery) ([]beads.Bead, error) {
	return closureReadyStore{MemStore: s.MemStore, leftOut: map[string]bool{"w-held": true}}.Ready(query...)
}

func (relationlessStore) DepList(string, string) ([]beads.Dep, error) {
	return nil, errors.New(`bd dep list: operation "IssueRelations" not supported by the postgres backend`)
}

func TestExplainReadyExclusionWithoutTheRelationRead(t *testing.T) {
	store := relationlessStore{beads.NewMemStoreFrom(100, []beads.Bead{
		{ID: "w-free", Status: "open", Type: "task"},
		{ID: "w-held", Status: "open", Type: "task", Dependencies: []beads.Dep{{IssueID: "w-held", DependsOnID: "w-p", Type: "parent-child"}}},
		{ID: "w-p", Status: "open", Type: "epic", Dependencies: []beads.Dep{{IssueID: "w-p", DependsOnID: "w-g", Type: "blocks"}}},
		{ID: "w-g", Status: "open", Type: "gate"},
	}, nil)}

	free, _ := store.Get("w-free")
	if got, excluded, err := beads.ExplainReadyExclusion(store, free); err != nil || excluded {
		t.Fatalf("w-free = (%+v, %v, %v), want ready with no error: an unsupported relation read is no evidence", got.Kind, excluded, err)
	}
	held, _ := store.Get("w-held")
	got, excluded, err := beads.ExplainReadyExclusion(store, held)
	if err != nil || !excluded || got.BlockedBy.ID != "w-p" || got.Holder.ID != "w-g" {
		t.Fatalf("w-held = (kind %q, by %q, holder %q, %v, %v), want blocked by w-p held by w-g from the inline edges", got.Kind, got.BlockedBy.ID, got.Holder.ID, excluded, err)
	}
}

// The explanation must agree with Ready on the store it reads: every bead the
// store's own Ready returns is one the explanation calls ready.
func TestExplainReadyExclusionAgreesWithReadyOnDirectEdges(t *testing.T) {
	store := beads.NewMemStoreFrom(100, []beads.Bead{
		{ID: "w-ready", Status: "open", Type: "task"},
		{ID: "w-shipped", Status: "open", Type: "task", Metadata: map[string]string{beadmeta.WorkOutcomeMetadataKey: beadmeta.WorkOutcomeShipped}},
		{ID: "w-blocked", Status: "open", Type: "task"},
		{ID: "w-done", Status: "closed", Type: "task"},
		{ID: "w-after-done", Status: "open", Type: "task"},
	}, []beads.Dep{
		{IssueID: "w-blocked", DependsOnID: "w-ready", Type: "blocks"},
		{IssueID: "w-after-done", DependsOnID: "w-done", Type: "blocks"},
	})
	ready, err := store.Ready()
	if err != nil {
		t.Fatal(err)
	}
	readySet := map[string]bool{}
	for _, b := range ready {
		readySet[b.ID] = true
	}
	for _, id := range []string{"w-ready", "w-shipped", "w-blocked", "w-after-done"} {
		b, err := store.Get(id)
		if err != nil {
			t.Fatal(err)
		}
		_, excluded, err := beads.ExplainReadyExclusion(store, b)
		if err != nil {
			t.Fatal(err)
		}
		if excluded == readySet[id] {
			t.Errorf("%s: explained excluded=%v but Ready returned it=%v", id, excluded, readySet[id])
		}
	}
}

func TestReopenedWorkRecordReset(t *testing.T) {
	shipped := map[string]string{
		beadmeta.WorkOutcomeMetadataKey: beadmeta.WorkOutcomeShipped,
		beadmeta.WorkCommitMetadataKey:  "abc123",
	}
	cleared := map[string]string{beadmeta.WorkOutcomeMetadataKey: "", beadmeta.WorkCommitMetadataKey: ""}
	tests := []struct {
		name  string
		prior beads.Bead
		want  map[string]string
	}{
		{name: "closed shipped", prior: beads.Bead{Status: "closed", Metadata: shipped}, want: cleared},
		{name: "closed with commit only", prior: beads.Bead{Status: "closed", Metadata: map[string]string{beadmeta.WorkCommitMetadataKey: "abc123"}}, want: cleared},
		{name: "closed no-op", prior: beads.Bead{Status: "closed", Metadata: map[string]string{beadmeta.WorkOutcomeMetadataKey: beadmeta.WorkOutcomeNoOp}}, want: cleared},
		{name: "closed without a record", prior: beads.Bead{Status: "closed"}},
		{name: "released in_progress keeps its record", prior: beads.Bead{Status: "in_progress", Metadata: shipped}},
		{name: "open stays as is", prior: beads.Bead{Status: "open", Metadata: shipped}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := beads.ReopenedWorkRecordReset(tc.prior)
			if len(got) != len(tc.want) {
				t.Fatalf("reset = %v, want %v", got, tc.want)
			}
			for k, v := range tc.want {
				if got[k] != v {
					t.Fatalf("reset = %v, want %v", got, tc.want)
				}
			}
		})
	}
}

// fakeBdLedger answers the bd verbs a readiness explanation can run, the way bd
// does, and records the shown id the way bd show does: bd show writes it to
// .beads/last-touched, the default target of a later bd update or bd close
// given no id. bd list, bd dep list and bd ready leave it alone.
type fakeBdLedger struct {
	rows        map[string]map[string]any
	deps        map[string][]map[string]any
	ready       []string
	lastTouched string
	calls       []string
}

func (f *fakeBdLedger) run(_, _ string, args ...string) ([]byte, error) {
	f.calls = append(f.calls, strings.Join(args, " "))
	rowsFor := func(ids []string) ([]byte, error) {
		out := []map[string]any{}
		for _, id := range ids {
			if row, ok := f.rows[id]; ok {
				out = append(out, row)
			}
		}
		return json.Marshal(out)
	}
	switch {
	case len(args) >= 3 && args[0] == "show":
		id := args[len(args)-1]
		if _, ok := f.rows[id]; !ok {
			return nil, errors.New("no issue found matching " + id)
		}
		f.lastTouched = id
		return rowsFor([]string{id})
	case len(args) >= 2 && args[0] == "list" && args[len(args)-2] == "--id":
		return rowsFor(strings.Split(args[len(args)-1], ","))
	case len(args) >= 3 && args[0] == "dep" && args[1] == "list":
		edges := f.deps[args[2]]
		if edges == nil {
			edges = []map[string]any{}
		}
		return json.Marshal(edges)
	case len(args) >= 1 && args[0] == "ready":
		return rowsFor(f.ready)
	}
	return nil, fmt.Errorf("fake bd: unexpected command %q", strings.Join(args, " "))
}

func fakeBdRow(id, status, typ string) map[string]any {
	return map[string]any{"id": id, "title": id, "status": status, "issue_type": typ}
}

func fakeBdEdge(id, typ string) map[string]any {
	return map[string]any{"id": id, "title": id, "status": "open", "issue_type": "task", "dependency_type": typ}
}

func readOneByList(t *testing.T, store beads.Store, id string) beads.Bead {
	t.Helper()
	rows, err := store.List(beads.ListQuery{IDs: []string{id}, IncludeClosed: true, TierMode: beads.TierBoth})
	if err != nil || len(rows) != 1 {
		t.Fatalf("List(%s) = %v, %v; want the one row", id, rows, err)
	}
	return rows[0]
}

// No read of the explanation moves the store's last-touched ticket: on a bd
// store every bead it reads (the ticket's blockers and its parent chain) comes
// through the exact-id list, never bd show.
func TestExplainReadyExclusionNeverMovesLastTouched(t *testing.T) {
	ledger := &fakeBdLedger{
		rows: map[string]map[string]any{
			"wk-child":  fakeBdRow("wk-child", "open", "task"),
			"wk-parent": fakeBdRow("wk-parent", "open", "epic"),
			"wk-gate":   fakeBdRow("wk-gate", "open", "gate"),
			"wk-holder": fakeBdRow("wk-holder", "closed", "task"),
		},
		deps: map[string][]map[string]any{
			"wk-child":  {fakeBdEdge("wk-parent", "parent-child"), fakeBdEdge("wk-holder", "related")},
			"wk-parent": {fakeBdEdge("wk-gate", "blocks")},
		},
		ready:       []string{"wk-gate", "wk-holder"},
		lastTouched: "wk-child",
	}
	store := beads.NewBdStore(t.TempDir(), ledger.run)
	child := readOneByList(t, store, "wk-child")

	got, excluded, err := beads.ExplainReadyExclusion(store, child)

	if err != nil || !excluded || got.BlockedBy.ID != "wk-parent" || got.Holder.ID != "wk-gate" {
		t.Fatalf("ExplainReadyExclusion = (kind %q, by %q, holder %q, %v, %v), want blocked by wk-parent held by wk-gate", got.Kind, got.BlockedBy.ID, got.Holder.ID, excluded, err)
	}
	if ledger.lastTouched != "wk-child" {
		t.Fatalf("last-touched = %q after the explanation, want wk-child; bd calls: %q", ledger.lastTouched, ledger.calls)
	}
	for _, call := range ledger.calls {
		if strings.HasPrefix(call, "show") {
			t.Fatalf("the explanation ran bd %s, which moves .beads/last-touched; bd calls: %q", call, ledger.calls)
		}
	}
}

// bd satisfies a plain blocks edge onto a pinned bead, while the bead model
// reads pinned as open. The store's own Ready offers the ticket, so nothing is
// named.
func TestExplainReadyExclusionPinnedBlockerOnABdStore(t *testing.T) {
	ledger := &fakeBdLedger{
		rows: map[string]map[string]any{
			"wk-work": fakeBdRow("wk-work", "open", "task"),
			"wk-pin":  fakeBdRow("wk-pin", "pinned", "task"),
		},
		deps:  map[string][]map[string]any{"wk-work": {fakeBdEdge("wk-pin", "blocks")}},
		ready: []string{"wk-work"},
	}
	store := beads.NewBdStore(t.TempDir(), ledger.run)
	work := readOneByList(t, store, "wk-work")

	got, excluded, err := beads.ExplainReadyExclusion(store, work)

	if err != nil || excluded {
		t.Fatalf("ExplainReadyExclusion = (kind %q, by %q, %v, %v), want not excluded: bd ready offers wk-work; bd calls: %q", got.Kind, got.BlockedBy.ID, excluded, err, ledger.calls)
	}
}

// A file store's Ready, like the in-memory store it embeds, does not carry a
// parent's hold down to its child: it offers the child, so nothing is named.
func TestExplainReadyExclusionChildOfAHeldParentOnAFileStore(t *testing.T) {
	store, err := beads.OpenFileStore(fsys.OSFS{}, filepath.Join(t.TempDir(), "beads.json"))
	if err != nil {
		t.Fatal(err)
	}
	gate, err := store.Create(beads.Bead{Title: "gate", Type: "gate"})
	if err != nil {
		t.Fatal(err)
	}
	parent, err := store.Create(beads.Bead{Title: "parent", Type: "epic"})
	if err != nil {
		t.Fatal(err)
	}
	child, err := store.Create(beads.Bead{Title: "child", Type: "task"})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.DepAdd(child.ID, parent.ID, "parent-child"); err != nil {
		t.Fatal(err)
	}
	if err := store.DepAdd(parent.ID, gate.ID, "blocks"); err != nil {
		t.Fatal(err)
	}
	ready, err := store.Ready()
	if err != nil {
		t.Fatal(err)
	}
	offered := false
	for _, b := range ready {
		offered = offered || b.ID == child.ID
	}
	if !offered {
		t.Fatalf("the file store's own Ready does not offer %s; the row's premise is gone: %v", child.ID, ready)
	}
	child, err = store.Get(child.ID)
	if err != nil {
		t.Fatal(err)
	}

	got, excluded, err := beads.ExplainReadyExclusion(store, child)

	if err != nil || excluded {
		t.Fatalf("ExplainReadyExclusion = (kind %q, by %q, %v, %v), want not excluded: the store's own Ready offers it", got.Kind, got.BlockedBy.ID, excluded, err)
	}
}

// claimDuringReadyStore lets a worker claim the subject just before the store
// answers Ready, as a lane woken by the route can.
type claimDuringReadyStore struct {
	*beads.MemStore
	subject string
}

func (s claimDuringReadyStore) Ready(query ...beads.ReadyQuery) ([]beads.Bead, error) {
	status := "in_progress"
	if err := s.Update(s.subject, beads.UpdateOpts{Status: &status}); err != nil {
		return nil, err
	}
	return s.MemStore.Ready(query...)
}

// A ticket claimed while the explanation runs is no longer open, so the
// store's Ready leaving it out says nothing about a hold: it is not reported.
func TestExplainReadyExclusionTicketClaimedDuringTheRead(t *testing.T) {
	mem := beads.NewMemStoreFrom(100, []beads.Bead{
		{ID: "w-1", Status: "open", Type: "task"},
		{ID: "w-2", Status: "open", Type: "task"},
	}, []beads.Dep{{IssueID: "w-1", DependsOnID: "w-2", Type: "blocks"}})
	subject, err := mem.Get("w-1")
	if err != nil {
		t.Fatal(err)
	}

	got, excluded, err := beads.ExplainReadyExclusion(claimDuringReadyStore{MemStore: mem, subject: "w-1"}, subject)

	if err != nil || excluded {
		t.Fatalf("ExplainReadyExclusion = (kind %q, by %q, %v, %v), want not excluded: w-1 was claimed before Ready answered", got.Kind, got.BlockedBy.ID, excluded, err)
	}
}
