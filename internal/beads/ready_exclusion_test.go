package beads_test

import (
	"testing"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
)

func TestExplainReadyExclusion(t *testing.T) {
	shipped := map[string]string{beadmeta.WorkOutcomeMetadataKey: beadmeta.WorkOutcomeShipped}
	blockedOutcome := map[string]string{beadmeta.WorkOutcomeMetadataKey: beadmeta.WorkOutcomeBlocked}

	tests := []struct {
		name          string
		beads         []beads.Bead
		deps          []beads.Dep
		subject       string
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
			name: "waits-for blocks like blocks",
			beads: []beads.Bead{
				{ID: "w-1", Status: "open", Type: "task"},
				{ID: "w-2", Status: "in_progress", Type: "task"},
			},
			deps:          []beads.Dep{{IssueID: "w-1", DependsOnID: "w-2", Type: "waits-for"}},
			subject:       "w-1",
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
			store := beads.NewMemStoreFrom(100, tc.beads, tc.deps)
			subject, err := store.Get(tc.subject)
			if err != nil {
				t.Fatalf("Get(%s): %v", tc.subject, err)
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
