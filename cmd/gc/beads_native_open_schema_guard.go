package main

import (
	"fmt"

	"github.com/gastownhall/gascity/internal/beads"
)

// requireNativeSchemaAtLibrary is the check every native open and reopen of a
// city or rig store runs before it hands the store to the linked beads
// library: it reads the store's two schema cursors over SQL, through the same
// reader as the preflight's schema_compat check, and refuses unless both are
// exactly the library's own. The library has no open that leaves a store's
// schema alone, so a store behind it would be migrated at the open; the
// read-path reconnect reopens without a preflight, and this is what keeps it
// from doing so. A store whose cursors cannot be read is refused too.
func requireNativeSchemaAtLibrary(cityPath, scopeRoot string) error {
	return requireNativeSchemaAtLibraryWith(preflightDatabaseSchemaCursorsReader(cityPath), scopeRoot)
}

func requireNativeSchemaAtLibraryWith(read func(scope string) (main, ignored int, ok bool, err error), scopeRoot string) error {
	main, ignored, ok, err := read(scopeRoot)
	if err != nil {
		return fmt.Errorf("native open of the beads store at %s: reading its schema cursors before the linked beads library opens it: %w", scopeRoot, err)
	}
	if !ok {
		return fmt.Errorf("native open of the beads store at %s: its schema cursors cannot be read over SQL, and the linked beads library would migrate a store behind it at the open", scopeRoot)
	}
	return beads.CheckNativeSchemaCursors(scopeRoot, main, ignored)
}
