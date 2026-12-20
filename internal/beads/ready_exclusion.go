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
// Store and its live handle (HandlesFor(store).Live) satisfy it. It has no Get:
// on a BdStore Get is bd show, which records the shown id in .beads/last-touched
// and so moves the default target of a later interactive bd update or bd close.
// Every bead is read through the exact-id list instead (ReadExactID).
type ReadyExclusionReader interface {
	ExactIDReader
	DepList(id, direction string) ([]Dep, error)
}

// ExactIDReader is the list read ReadExactID needs.
type ExactIDReader interface {
	List(query ListQuery) ([]Bead, error)
}

// ReadExactID reads the bead with exactly this id through List, closed beads and
// both tiers included. On a BdStore that is bd list --id, which leaves
// .beads/last-touched alone where Get's bd show would move it. An id the read
// does not return is ErrNotFound; a failed read is its error, never absence. A
// partial read that carries the bead answers with it.
func ReadExactID(r ExactIDReader, id string) (Bead, error) {
	if id == "" {
		return Bead{}, fmt.Errorf("reading an empty id: %w", ErrNotFound)
	}
	rows, err := r.List(ListQuery{IDs: []string{id}, IncludeClosed: true, TierMode: TierBoth, Live: true})
	for _, b := range rows {
		if b.ID == id {
			return b, nil
		}
	}
	if err != nil {
		return Bead{}, fmt.Errorf("reading %s: %w", id, err)
	}
	return Bead{}, fmt.Errorf("reading %s: %w", id, ErrNotFound)
}

// readyExclusionMaxDepth bounds the parent-chain walk. Real chains are a few
// levels deep (molecule → step → child); the bound only stops a corrupt chain.
const readyExclusionMaxDepth = 32

// ExplainReadyExclusion reports why the default Ready query leaves an open bead
// out, naming the cause when it can. A bead is held by a plain `blocks` edge of
// its own whose target does not satisfy it (DependencySatisfied over
// ReadinessWorkOutcome), or by a parent that is itself held: bd's is_blocked
// closure carries blocked-ness down parent-child edges. Only open beads are
// explained; a claimed or closed bead reports not excluded.
//
// The explanation leans toward silence: it names only what it can show.
//   - Only a plain `blocks` edge is judged by its target's status, the same
//     narrowing beadHasUnmetPlainBlocksDep in cmd/gc settles demand on. A
//     `waits-for` gate opens through the spawner's children, so an open
//     target proves nothing for it; `conditional-blocks` is left unjudged
//     with it, which can only leave a held bead unnamed.
//   - A bead the store itself reads as not blocked (IsBlocked false, bd's
//     projection) is not held, whatever its edges say.
//   - A dependency whose target the store cannot find is not a blocker, so a
//     cross-store edge never produces a false exclusion.
//   - Edges come from the bead's inline Dependencies when the store carried
//     them, and otherwise from DepList; a store that does not implement the
//     relation read at all (the bd Postgres backend) gives no evidence.
//
// Two known false reports remain. A plain `blocks` edge onto a pinned blocker
// is satisfied by bd, but the bead model reads pinned as open, so that bead is
// reported held. And a file or in-memory store's own Ready does not carry
// blocking down parent-child edges, so on such a store a child of a held parent
// is reported held although that store's Ready offers it.
//
// Every bead is read by the exact-id list (ReadExactID), so no read moves
// .beads/last-touched.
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
	if b.IsBlocked != nil && !*b.IsBlocked {
		return Bead{}, Bead{}, false, nil
	}

	deps, err := w.dependencies(b)
	if err != nil {
		return Bead{}, Bead{}, false, err
	}
	sort.SliceStable(deps, func(i, j int) bool { return deps[i].DependsOnID < deps[j].DependsOnID })

	for _, dep := range deps {
		if dep.Type != "blocks" {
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

// dependencies returns b's own outgoing edges: the inline Dependencies the
// store carried on the read when present, otherwise the relation read. A store
// that does not implement the relation read gives no edges, not an error.
func (w readyExclusionWalk) dependencies(b Bead) ([]Dep, error) {
	if len(b.Dependencies) > 0 {
		own := make([]Dep, 0, len(b.Dependencies))
		for _, dep := range b.Dependencies {
			if dep.IssueID == "" || dep.IssueID == b.ID {
				own = append(own, dep)
			}
		}
		return own, nil
	}
	deps, err := w.store.DepList(b.ID, "down")
	if err != nil {
		if isBdOperationUnsupported(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("listing dependencies of %s: %w", b.ID, err)
	}
	return deps, nil
}

func (w readyExclusionWalk) get(id string) (Bead, bool, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return Bead{}, false, nil
	}
	b, err := ReadExactID(w.store, id)
	if errors.Is(err, ErrNotFound) {
		return Bead{}, false, nil
	}
	if err != nil {
		return Bead{}, false, err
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
