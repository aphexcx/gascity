package sling

import (
	"testing"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/sourceworkflow"
)

// TestDoStartGraphWorkflowMarksItsSourceBead pins the marker the controller's
// source-bead autoclose keys on. Starting a graph workflow from a source bead
// records gc.source_bead_id on the root and points the source's workflow_id at
// that root. The controller runs the gc.source_bead_id reverse scan only for a
// closed bead carrying workflow_id, so a launch that stopped stamping it would
// leave its roots open when the source closes.
func TestDoStartGraphWorkflowMarksItsSourceBead(t *testing.T) {
	deps := testDeps(&config.City{}, runtime.NewFake(), newFakeRunner().run)
	source, err := deps.Store.Create(beads.Bead{Title: "work", Type: "task", Status: "open"})
	if err != nil {
		t.Fatalf("Create source: %v", err)
	}
	if sourceworkflow.HasLaunchedWorkflow(source) {
		t.Fatalf("a fresh bead reads as a workflow source: metadata=%v", source.Metadata)
	}
	root, err := deps.Store.Create(beads.Bead{
		Title:    "workflow",
		Type:     "task",
		Status:   "open",
		Metadata: map[string]string{beadmeta.FormulaContractMetadataKey: beadmeta.FormulaContractGraphV2},
	})
	if err != nil {
		t.Fatalf("Create root: %v", err)
	}

	if _, err := doStartGraphWorkflow(root.ID, source.ID, config.Agent{Name: "worker"}, "bead", deps); err != nil {
		t.Fatalf("doStartGraphWorkflow: %v", err)
	}

	gotSource, err := deps.Store.Get(source.ID)
	if err != nil {
		t.Fatalf("Get source: %v", err)
	}
	if got := gotSource.Metadata[beadmeta.SourceWorkflowIDMetadataKey]; got != root.ID {
		t.Fatalf("source %s = %q, want the launched root %q", beadmeta.SourceWorkflowIDMetadataKey, got, root.ID)
	}
	if !sourceworkflow.HasLaunchedWorkflow(gotSource) {
		t.Fatal("HasLaunchedWorkflow(source) = false after a graph launch from it")
	}
	gotRoot, err := deps.Store.Get(root.ID)
	if err != nil {
		t.Fatalf("Get root: %v", err)
	}
	if got := gotRoot.Metadata[beadmeta.SourceBeadIDMetadataKey]; got != source.ID {
		t.Fatalf("root %s = %q, want %q", beadmeta.SourceBeadIDMetadataKey, got, source.ID)
	}
}
