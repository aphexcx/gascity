package main

import (
	"bytes"
	"io"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/events"
)

// sourceScanCountingStore counts the gc.source_bead_id reverse scans issued
// against it. On a bd-backed store each one is an unlimited
// `bd list --metadata-field gc.source_bead_id=<id>` over every live bead.
type sourceScanCountingStore struct {
	*beads.MemStore
	sourceScans atomic.Int32
}

func (s *sourceScanCountingStore) List(q beads.ListQuery) ([]beads.Bead, error) {
	if _, ok := q.Metadata[beadmeta.SourceBeadIDMetadataKey]; ok {
		s.sourceScans.Add(1)
	}
	return s.MemStore.List(q)
}

// TestMoleculeAutocloseSkipsSourceScanForBeadWithoutWorkflow pins the bound on
// the source-bead reverse scan: a closed bead that no graph workflow was ever
// launched from (no workflow_id) issues no gc.source_bead_id scan. Most closes
// are such beads (order runs, mail, sessions, workflow steps), and each scan
// used to read every live bead.
func TestMoleculeAutocloseSkipsSourceScanForBeadWithoutWorkflow(t *testing.T) {
	store := &sourceScanCountingStore{MemStore: beads.NewMemStore()}
	work, err := store.Create(beads.Bead{Title: "order run", Type: "task"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := store.Close(work.ID); err != nil {
		t.Fatalf("Close: %v", err)
	}

	doMoleculeAutocloseWith(store, "", "", events.Discard, work.ID, io.Discard, beads.GraphStore{Store: store})

	if got := store.sourceScans.Load(); got != 0 {
		t.Fatalf("gc.source_bead_id scans = %d, want 0 for a closed bead without workflow_id", got)
	}
}

// TestMoleculeAutocloseClosesRootsOfWorkflowSource pins that the bound keeps
// the behavior for the beads that need it: a closed source bead carrying the
// workflow_id sling stamps at launch still has its terminal workflow root
// closed, through exactly one scan.
func TestMoleculeAutocloseClosesRootsOfWorkflowSource(t *testing.T) {
	store := &sourceScanCountingStore{MemStore: beads.NewMemStore()}
	work, err := store.Create(beads.Bead{Title: "fix the bug", Type: "task"})
	if err != nil {
		t.Fatalf("Create work: %v", err)
	}
	root, err := store.Create(beads.Bead{
		Title: "mol-focus-review",
		Type:  "task",
		Metadata: map[string]string{
			beadmeta.KindMetadataKey:            beadmeta.KindWorkflow,
			beadmeta.FormulaContractMetadataKey: beadmeta.FormulaContractGraphV2,
			beadmeta.SourceBeadIDMetadataKey:    work.ID,
		},
	})
	if err != nil {
		t.Fatalf("Create root: %v", err)
	}
	step, err := store.Create(beads.Bead{
		Title:    "implement",
		Type:     "step",
		ParentID: root.ID,
		Metadata: map[string]string{beadmeta.RootBeadIDMetadataKey: root.ID},
	})
	if err != nil {
		t.Fatalf("Create step: %v", err)
	}
	if err := store.Close(step.ID); err != nil {
		t.Fatalf("Close step: %v", err)
	}
	if err := store.SetMetadata(work.ID, beadmeta.SourceWorkflowIDMetadataKey, root.ID); err != nil {
		t.Fatalf("SetMetadata workflow_id: %v", err)
	}
	if err := store.Close(work.ID); err != nil {
		t.Fatalf("Close work: %v", err)
	}

	var out bytes.Buffer
	doMoleculeAutocloseWith(store, "", "", events.Discard, work.ID, &out, beads.GraphStore{Store: store})

	got, err := store.Get(root.ID)
	if err != nil {
		t.Fatalf("Get root: %v", err)
	}
	if got.Status != "closed" {
		t.Fatalf("workflow root status = %q, want closed after its source closed; out=%q", got.Status, out.String())
	}
	if !strings.Contains(out.String(), "Auto-closed molecule "+root.ID) {
		t.Fatalf("stdout = %q, want the auto-close announcement for %s", out.String(), root.ID)
	}
	if n := store.sourceScans.Load(); n != 1 {
		t.Fatalf("gc.source_bead_id scans = %d, want 1 for a workflow source", n)
	}
}
