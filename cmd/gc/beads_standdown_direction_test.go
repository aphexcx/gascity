package main

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/beads/contract"
)

// schemaCompatAt is the real schema_compat decision for a store at main and
// ignored, against the linked library's cursors.
func schemaCompatAt(main, ignored int) contract.PreflightCheckResult {
	ceilingMain, ceilingIgnored := beads.PinnedSchemaCursors()
	return contract.PreflightChecker{
		DatabaseSchemaCursors: func(string) (int, int, bool, error) { return main, ignored, true, nil },
		SchemaCeilingMain:     ceilingMain,
		SchemaCeilingIgnored:  ceilingIgnored,
	}.CheckSchemaCompat("/scope")
}

// Round-2 finding 7 on PR 210, at the stand-down monitor: a native store whose
// ignored lane is now behind the linked library (the pulled-main 78/29 shape)
// fails schema_compat and stands down, and its record names it behind
// (schema_behind) rather than ahead: its fence does not match
// ErrNativeSchemaSkew. A store ahead keeps the schema_compat record and the
// skew sentinel.
func TestNativeStandDownMonitorKeepsTheDirectionOfSchemaDrift(t *testing.T) {
	libraryMain, libraryIgnored := beads.PinnedSchemaCursors()
	for _, tc := range []struct {
		name          string
		main, ignored int
		gate          string
		skew          bool
	}{
		{name: "ignored lane behind (pulled main)", main: libraryMain, ignored: libraryIgnored - 5, gate: beads.BeadsGateSchemaBehind},
		{name: "main lane behind", main: libraryMain - 5, ignored: libraryIgnored, gate: beads.BeadsGateSchemaBehind},
		{name: "ignored lane ahead", main: libraryMain, ignored: libraryIgnored + 1, gate: string(contract.PreflightCheckSchemaCompat), skew: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scope := filepath.Join(t.TempDir(), "city")
			h := newStandDownHarness(t, scope)
			h.monitor.tick()
			h.checker.schemaResults = map[string]contract.PreflightCheckResult{filepath.Clean(scope): schemaCompatAt(tc.main, tc.ignored)}
			store := h.held[0]
			h.onReopen = func() { h.held = nil }
			h.monitor.tick()
			rec, ok := beads.NativeStandDownFor(scope)
			if !ok || rec.Gate != tc.gate {
				t.Fatalf("latch = %+v %v, want gate %q", rec, ok, tc.gate)
			}
			if rec.SchemaAhead() != tc.skew {
				t.Fatalf("record SchemaAhead = %v, want %v", rec.SchemaAhead(), tc.skew)
			}
			_, err := store.Create(beads.Bead{Title: "x", Type: "task"})
			if !errors.Is(err, beads.ErrNativeStoodDown) || errors.Is(err, beads.ErrNativeSchemaSkew) != tc.skew {
				t.Fatalf("Create on the stood-down store = %v; want ErrNativeStoodDown, matching ErrNativeSchemaSkew only for a store ahead (%v)", err, tc.skew)
			}
		})
	}
}
