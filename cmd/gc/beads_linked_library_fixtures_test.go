package main

import "github.com/gastownhall/gascity/internal/beads/beadstest"

// aheadSchemaCursors are cursors one past the linked beads library's on each
// lane: a store `bd migrate schema` moved ahead of the library, whichever
// release the beads pin names.
func aheadSchemaCursors() (main, ignored int64) {
	m, i := beadstest.AheadSchemaCursors()
	return int64(m), int64(i)
}
