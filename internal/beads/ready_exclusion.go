package beads

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/gastownhall/gascity/internal/beadmeta"
)

// ReadyExclusionKind names why the default Ready query leaves an open bead out.
type ReadyExclusionKind string

const (
	// ReadyExclusionShipped is an open bead whose gc.work_outcome is shipped.
	// Ready leaves such work out so a released bead is never executed twice
	// (IsReadyCandidateForTier); the outcome must be reset before any worker
	// claims it again.
	ReadyExclusionShipped ReadyExclusionKind = "shipped"
	// ReadyExclusionBlocked is an open bead held by an unsatisfied blocking
	// dependency, its own or one of its parent chain's.
	ReadyExclusionBlocked ReadyExclusionKind = "blocked"
)

// ReadyExclusion is the cause ExplainReadyExclusion names.
type ReadyExclusion struct {
	Kind ReadyExclusionKind
	// BlockedBy is the bead the excluded bead waits on: the target of its own
	// unsatisfied blocking dependency, or its parent when the hold comes down
	// the parent chain. Zero for ReadyExclusionShipped.
	BlockedBy Bead
	// Holder is the bead at the end of that chain whose state holds the work:
	// BlockedBy itself for a direct dependency, or the parent chain's own
	// unsatisfied blocker. Zero for ReadyExclusionShipped.
	Holder Bead
}

// ReadyExclusionReader is the read surface ExplainReadyExclusion needs. Both a
// Store and its live handle (HandlesFor(store).Live) satisfy it.
type ReadyExclusionReader interface {
	Get(id string) (Bead, error)
	DepList(id, direction string) ([]Dep, error)
}

// readyExclusionMaxDepth bounds the parent-chain walk. Real chains are a few
// levels deep (molecule → step → child); the bound only stops a corrupt chain.
const readyExclusionMaxDepth = 32

// ExplainReadyExclusion reports why the default Ready query leaves an open bead
// out, naming the cause when it can. It reads the bead's dependencies through
// the store and follows the parent chain the way bd's is_blocked closure does:
// a bead is held by an unsatisfied blocks / waits-for / conditional-blocks
// dependency of its own (DependencySatisfied over ReadinessWorkOutcome), or by
// a parent that is itself held. Only open beads are explained; a claimed or
// closed bead reports not excluded.
//
// The explanation names only what it can show: a dependency whose target the
// store cannot find is not reported as a blocker, so a cross-store edge never
// produces a false exclusion.
func ExplainReadyExclusion(store ReadyExclusionReader, b Bead) (ReadyExclusion, bool, error) {
	if b.Status != "open" {
		return ReadyExclusion{}, false, nil
	}
	if b.Metadata[beadmeta.WorkOutcomeMetadataKey] == beadmeta.WorkOutcomeShipped {
		return ReadyExclusion{Kind: ReadyExclusionShipped}, true, nil
	}
	if store == nil {
		return ReadyExclusion{}, false, nil
	}
	w := readyExclusionWalk{store: store, visited: map[string]bool{}}
	blockedBy, holder, held, err := w.heldBy(b, 0)
	if err != nil || !held {
		return ReadyExclusion{}, false, err
	}
	return ReadyExclusion{Kind: ReadyExclusionBlocked, BlockedBy: blockedBy, Holder: holder}, true, nil
}

type readyExclusionWalk struct {
	store   ReadyExclusionReader
	visited map[string]bool
}

// heldBy returns the bead b waits on and the bead at the end of that chain.
func (w readyExclusionWalk) heldBy(b Bead, depth int) (Bead, Bead, bool, error) {
	if depth > readyExclusionMaxDepth || w.visited[b.ID] {
		return Bead{}, Bead{}, false, nil
	}
	w.visited[b.ID] = true

	deps, err := w.store.DepList(b.ID, "down")
	if err != nil {
		return Bead{}, Bead{}, false, fmt.Errorf("listing dependencies of %s: %w", b.ID, err)
	}
	sort.SliceStable(deps, func(i, j int) bool { return deps[i].DependsOnID < deps[j].DependsOnID })

	for _, dep := range deps {
		if !IsReadyBlockingDependencyType(dep.Type) {
			continue
		}
		target, found, err := w.get(dep.DependsOnID)
		if err != nil {
			return Bead{}, Bead{}, false, err
		}
		if found && !DependencySatisfied(target.Status, ReadinessWorkOutcome(target.Metadata)) {
			return target, target, true, nil
		}
	}

	for _, parentID := range readyExclusionParents(b, deps) {
		parent, found, err := w.get(parentID)
		if err != nil {
			return Bead{}, Bead{}, false, err
		}
		if !found || parent.Status == "closed" {
			continue
		}
		_, holder, held, err := w.heldBy(parent, depth+1)
		if err != nil {
			return Bead{}, Bead{}, false, err
		}
		if held {
			return parent, holder, true, nil
		}
	}
	return Bead{}, Bead{}, false, nil
}

func (w readyExclusionWalk) get(id string) (Bead, bool, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return Bead{}, false, nil
	}
	b, err := w.store.Get(id)
	if errors.Is(err, ErrNotFound) {
		return Bead{}, false, nil
	}
	if err != nil {
		return Bead{}, false, fmt.Errorf("reading %s: %w", id, err)
	}
	return b, true, nil
}

// readyExclusionParents returns b's parents: its parent field and the targets
// of its parent-child edges, deduplicated in a stable order.
func readyExclusionParents(b Bead, deps []Dep) []string {
	var parents []string
	seen := map[string]bool{}
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			return
		}
		seen[id] = true
		parents = append(parents, id)
	}
	add(b.ParentID)
	for _, dep := range deps {
		if dep.Type == "parent-child" {
			add(dep.DependsOnID)
		}
	}
	return parents
}

// ReopenedWorkRecordReset returns the metadata writes that retire the work
// record a bead closed its previous round with, for a bead moving from closed
// back to open. A reopen starts a new round: left in place, a shipped outcome
// keeps the open bead out of Ready (ReadyExclusionShipped) and no worker claims
// the new round. Releasing an in_progress bead to open is not a reopen and
// keeps its record, which is what stops released shipped work from running
// twice. Nil when prior was not closed or carries no work record.
func ReopenedWorkRecordReset(prior Bead) map[string]string {
	if prior.Status != "closed" {
		return nil
	}
	if prior.Metadata[beadmeta.WorkOutcomeMetadataKey] == "" && prior.Metadata[beadmeta.WorkCommitMetadataKey] == "" {
		return nil
	}
	return map[string]string{
		beadmeta.WorkOutcomeMetadataKey: "",
		beadmeta.WorkCommitMetadataKey:  "",
	}
}
