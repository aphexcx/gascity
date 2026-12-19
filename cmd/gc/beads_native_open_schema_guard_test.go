package main

import (
	"errors"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
)

// Every native open and reopen of a city or rig store reads both schema
// cursors first and hands the store to the linked library only when both are
// exactly the library's (gate finding 1: no open may migrate either lane).
func TestRequireNativeSchemaAtLibraryAdmitsOnlyTheLibrarysCursors(t *testing.T) {
	libMain, libIgnored := beads.PinnedSchemaCursors()
	at := func(main, ignored int) func(string) (int, int, bool, error) {
		return func(string) (int, int, bool, error) { return main, ignored, true, nil }
	}
	if err := requireNativeSchemaAtLibraryWith(at(libMain, libIgnored), "/city"); err != nil {
		t.Fatalf("a store at the library's cursors was refused: %v", err)
	}
	for name, read := range map[string]func(string) (int, int, bool, error){
		"bd 1.3.1 store":         at(73, 29),
		"mixed-lane store":       at(libMain, 29),
		"ignored lane ahead":     at(libMain, libIgnored+1),
		"fresh database":         at(0, 0),
		"main lane behind alone": at(libMain-1, libIgnored),
	} {
		if err := requireNativeSchemaAtLibraryWith(read, "/city"); !beads.IsNativeSchemaMismatch(err) {
			t.Fatalf("%s: err = %v, want a NativeSchemaMismatchError", name, err)
		}
	}

	// A store gc cannot read is refused, never opened on faith.
	readErr := errors.New("dial tcp 127.0.0.1:3307: connection refused")
	err := requireNativeSchemaAtLibraryWith(func(string) (int, int, bool, error) { return 0, 0, false, readErr }, "/city")
	if !errors.Is(err, readErr) || !strings.Contains(err.Error(), "before the linked beads library opens it") {
		t.Fatalf("unreadable cursors: err = %v, want the read error, named", err)
	}
	err = requireNativeSchemaAtLibraryWith(func(string) (int, int, bool, error) { return 0, 0, false, nil }, "/city")
	if err == nil || !strings.Contains(err.Error(), "cannot be read over SQL") {
		t.Fatalf("cursors not readable: err = %v, want a refusal", err)
	}
}
