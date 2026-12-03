package main

import (
	"github.com/gastownhall/gascity/internal/builtinpacks"
)

// syntheticCacheVerifier deduplicates synthetic cache validation within ONE
// builtin readiness pass.
//
// Every bundled source of a repository resolves to a single synthetic cache
// directory — the cache key strips the subpath — and the validator checks that
// repository's pack layouts in that directory regardless of which of its
// sources asked. requiredBuiltinSourcesUsable and lockedBundledImportsUsable
// therefore ask the identical question about the identical directory, and a
// pass needs its answer once.
//
// Only POSITIVE verdicts are memoized, and that is what makes the repair paths
// safe: no verdict about a broken cache is ever recorded, so there is nothing
// stale for a caller to observe after it repairs one. A caller that repaired a
// cache necessarily got its negative verdict from a full validation, and the
// next question about that directory validates again.
//
// The memo map is scoped to one readiness pass and is not safe for concurrent
// use. Reuse ACROSS passes and processes is the validator's own:
// builtinpacks.ValidateSyntheticRepoStamped skips the full check (the tree walk
// and the byte compare of every cached file) while the cache's stat stamp still
// matches the one a passing full check recorded, and restamps on every
// question, so a pass still notices a cache corrupted since the last one and
// the self-heal contract holds.
type syntheticCacheVerifier struct {
	valid    map[string]struct{}
	validate func(cachePath, repository, commit string) error
}

var validateSyntheticCache = builtinpacks.ValidateSyntheticRepoStamped

// newSyntheticCacheVerifier returns a verifier scoped to a single readiness
// pass.
func newSyntheticCacheVerifier() *syntheticCacheVerifier {
	return &syntheticCacheVerifier{
		valid:    make(map[string]struct{}),
		validate: validateSyntheticCache,
	}
}

// Valid reports whether the synthetic pack cache at cachePath validates as
// repository's cache at commit, reusing a positive verdict already reached
// through this verifier.
//
// The repository is part of the memo key even though a cache directory can
// only ever belong to one repository: a verdict is recorded for the exact
// question that was asked, so a caller that derived a different repository for
// the same directory gets its own answer from the validator rather than one
// reached for a question it did not ask.
func (v *syntheticCacheVerifier) Valid(cachePath, repository, commit string) bool {
	key := cachePath + "\x00" + repository + "\x00" + commit
	if _, ok := v.valid[key]; ok {
		return true
	}
	if v.validate(cachePath, repository, commit) != nil {
		return false
	}
	v.valid[key] = struct{}{}
	return true
}
