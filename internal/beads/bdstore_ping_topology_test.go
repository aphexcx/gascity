package beads

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Round-2 finding 1 on PR 221: a proxied-server store (the topology a fresh
// `gc init` makes) refuses bd's strict --readonly with
// proxy.readonly.unsupported, so a ping under it failed gc doctor's
// beads-store check on a healthy store. Ping picks its probe from the scope's
// persisted topology: a proxied-server scope gets bd's explicit preview of a
// read, which that front door honors and which runs none of bd's upgrade
// maintenance; every other scope keeps the strict --readonly read.
func TestBdStorePingPicksAProbeTheTopologyAccepts(t *testing.T) {
	strictRead := []string{"bd", "--readonly", "list", "--json", "--limit", "0"}
	proxiedPreview := []string{"bd", "duplicates", "--dry-run", "--json"}
	for _, tc := range []struct {
		name     string
		metadata string // empty writes no metadata.json
		want     []string
	}{
		{name: "proxied-server", metadata: `{"backend":"dolt","dolt_mode":"proxied-server","dolt_database":"gc"}`, want: proxiedPreview},
		{name: "proxied-server with no backend recorded", metadata: `{"dolt_mode":"proxied-server"}`, want: proxiedPreview},
		{name: "server", metadata: `{"backend":"dolt","dolt_mode":"server","dolt_database":"gc"}`, want: strictRead},
		{name: "embedded", metadata: `{"backend":"dolt","dolt_mode":"embedded"}`, want: strictRead},
		{name: "no mode recorded", metadata: `{"backend":"dolt"}`, want: strictRead},
		{name: "no metadata", want: strictRead},
		{name: "proxied-server on a backend that is not Dolt", metadata: `{"backend":"doltlite","dolt_mode":"proxied-server"}`, want: strictRead},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scope := t.TempDir()
			if tc.metadata != "" {
				if err := os.MkdirAll(filepath.Join(scope, ".beads"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(scope, ".beads", "metadata.json"), []byte(tc.metadata), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			var dir string
			var argv []string
			store := NewBdStore(scope, func(runDir, name string, args ...string) ([]byte, error) {
				dir, argv = runDir, append([]string{name}, args...)
				return []byte("[]"), nil
			})
			if err := store.Ping(); err != nil {
				t.Fatalf("Ping: %v", err)
			}
			if dir != scope || !slices.Equal(argv, tc.want) {
				t.Fatalf("ping ran %q in %q, want %q in the scope", argv, dir, tc.want)
			}
		})
	}
}

// A scope whose metadata.json cannot be read has no known topology: Ping
// reports that instead of guessing a probe.
func TestBdStorePingRefusesAnUnreadableTopology(t *testing.T) {
	scope := t.TempDir()
	if err := os.MkdirAll(filepath.Join(scope, ".beads", "metadata.json"), 0o755); err != nil {
		t.Fatal(err)
	}
	ran := false
	store := NewBdStore(scope, func(string, string, ...string) ([]byte, error) {
		ran = true
		return []byte("[]"), nil
	})
	err := store.Ping()
	if err == nil || !strings.Contains(err.Error(), "dolt_mode") {
		t.Fatalf("Ping = %v, want the unreadable dolt_mode named", err)
	}
	if ran {
		t.Fatal("Ping ran bd for a scope whose topology it could not read")
	}
}
