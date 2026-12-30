package main

import (
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
)

// What a bd 1.3.x knows is the bd 1.3 series' own schema, not the linked
// library's. Once gc links the 1.4 series library its cursor is past every bd
// 1.3.x, so judging "ahead of bd 1.3" against it would read a store bd 1.4
// migrated as current under bd 1.3.x.
func TestBD13SchemaCeilingIsNotTheLinkedLibrarys(t *testing.T) {
	if libraryMain, _ := beads.PinnedSchemaCursors(); bd13SchemaMain >= libraryMain {
		t.Fatalf("bd13SchemaMain = %d, linked library main cursor = %d; this check exists for a library past the bd 1.3 series", bd13SchemaMain, libraryMain)
	}
}

// A bd 1.3.x refusing a store bd 1.4 migrated is the store-ahead case, for the
// beads fork's 1.4 (v78 against the fork's 1.3.1, v73) as for upstream's (v74
// against v66).
func TestStoreAheadOfBD13RefusalForEachBD14Schema(t *testing.T) {
	for _, text := range []string{
		"bd count --json: exit status 1: Error: failed to open database: schema version mismatch: database is at v78, binary knows up to v73 (5 migrations ahead)",
		"bd count --json: exit status 1: Error: failed to open database: schema version mismatch: database is at v74, binary knows up to v66 (8 migrations ahead)",
		"bd count --json: exit status 1: Error: failed to open database: schema version mismatch: database is at v74, binary knows up to v73 (1 migrations ahead)",
	} {
		if !isStoreAheadOfBD13Refusal(text) {
			t.Errorf("isStoreAheadOfBD13Refusal(%q) = false, want true", text)
		}
	}
	// A store at the fork's 1.3.1 schema under an upstream bd 1.3.x is not a
	// store bd 1.4 migrated: installing bd 1.4 is not its fix.
	if text := "schema version mismatch: database is at v73, binary knows up to v66 (7 migrations ahead)"; isStoreAheadOfBD13Refusal(text) {
		t.Errorf("isStoreAheadOfBD13Refusal(%q) = true, want false", text)
	}
}

// Under bd 1.3.x a proxied store's cursor is the only schema evidence. A store
// the fork's bd 1.4 migrated (v78) is ahead of bd 1.3, and one still at the
// fork's 1.3.1 schema (v73) is current.
func TestProbeCitySchemaStatesBd13CursorAgainstBD14ForkSchema(t *testing.T) {
	stubSchemaProbe(t, "bd version 1.3.1 (43ba1e2eb: 43ba1e2ebfb3)", nil, nil)
	stubSchemaScopeProxied(t, map[string]bool{"/srv/city": true, "/srv/rigs/frontend": true, "/srv/rigs/backend": true})
	stubSchemaProbeOutputs(t, map[string]map[string]string{
		"/srv/city":          {"sql": "schema_cursor\n78\n"},
		"/srv/rigs/frontend": {"sql": "schema_cursor\n73\n"},
		"/srv/rigs/backend":  {"sql": "schema_cursor\n74\n"},
	}, nil)
	res := probeCitySchemaStates("/srv/city", twoRigCity(), schemaProbeOptions{})
	want := map[string]schemaState{"city": schemaAhead, "frontend": schemaCurrent, "backend": schemaAhead}
	for _, s := range res.Scopes {
		if s.State != want[s.Label()] {
			t.Errorf("%s = %s, want %s", s.Label(), s.State, want[s.Label()])
		}
		if s.State == schemaAhead && s.BinaryMain != bd13SchemaMain {
			t.Errorf("%s BinaryMain = %d, want bd13SchemaMain %d", s.Label(), s.BinaryMain, bd13SchemaMain)
		}
	}
}
