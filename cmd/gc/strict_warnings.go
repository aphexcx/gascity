package main

import "github.com/gastownhall/gascity/internal/reloadcheck"

// splitStrictConfigWarnings separates warnings that should remain fatal in
// strict mode from compatibility/migration guidance that should stay warnings.
// The list of soft kinds lives in reloadcheck so gc start, the reload and the
// pack-import add share one definition.
func splitStrictConfigWarnings(warnings []string) (fatal []string, nonFatal []string) {
	return reloadcheck.SplitStrictWarnings(warnings)
}
