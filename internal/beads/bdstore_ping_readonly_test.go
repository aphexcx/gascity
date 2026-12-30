package beads

import (
	"slices"
	"testing"
)

// Round-2 finding 1 on PR 210: a store whose shared main lane was pulled to
// the library's schema while its own clone-local lane stayed behind, bd 1.4
// installed, no migration consent, and `gc doctor --check beads-store` as the
// first database command. Preflight keeps the scope off the native store, and
// the bd CLI store it falls back to is pinged. A plain `bd list` from bd 1.4
// runs its upgrade maintenance, which opens a writable store and applies the
// clone-local migrations; under bd's strict --readonly it runs none of it and
// opens the store read-only. The ping is that strict read.
func TestBdStorePingIsAStrictReadOnlyRead(t *testing.T) {
	var argv []string
	store := NewBdStore(t.TempDir(), func(_ string, name string, args ...string) ([]byte, error) {
		argv = append([]string{name}, args...)
		return []byte("[]"), nil
	})
	if err := store.Ping(); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	if len(argv) < 3 || argv[0] != "bd" || argv[1] != "--readonly" || !slices.Contains(argv, "list") {
		t.Fatalf("ping ran %q, want bd's strict --readonly ahead of the verb", argv)
	}
}
