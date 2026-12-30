package main

import (
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/beads/beadstest"
)

// aheadSchemaCursors are cursors one past the linked beads library's on each
// lane: a store `bd migrate schema` moved ahead of the library, whichever
// release the beads pin names.
func aheadSchemaCursors() (main, ignored int64) {
	m, i := beadstest.AheadSchemaCursors()
	return int64(m), int64(i)
}

// librarySchemaCursors are the linked beads library's own cursors: a store at
// them is current, the only store the native path opens or keeps serving.
func librarySchemaCursors() (main, ignored int64) {
	m, i := beads.PinnedSchemaCursors()
	return int64(m), int64(i)
}

// liveCursorsAtLibrary is a live cursor fixture that starts at the linked
// library's own cursors.
func liveCursorsAtLibrary() *liveCursors {
	main, ignored := librarySchemaCursors()
	return &liveCursors{main: main, ignored: ignored}
}
