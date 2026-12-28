package beads

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	beadslib "github.com/steveyegge/beads"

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
	Ready(query ...ReadyQuery) ([]Bead, error)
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

// ExplainReadyExclusion reports whether the store's own Ready answer leaves an
// open bead out and, when it does, names the cause. A bead the store's Ready
// offers is never reported, whatever its edges read: the explanation only
// names a cause, and the store's own answer is the verdict. So a plain `blocks`
// edge onto a pinned blocker (satisfied by bd, read as open by the bead model),
// a parent's edge onto a closed task whose outcome is blocked (the readiness
// veto reads only a bead's own edges), and a child of a held parent on a file
// or in-memory store (whose Ready does not carry blocking down parent-child
// edges) are all reported claimable, as that store's Ready offers them. Only
// open beads are explained; a claimed or closed bead reports not excluded.
//
// The cause is a shipped gc.work_outcome left on the open bead, or a plain
// `blocks` edge of its own whose target does not satisfy it
// (DependencySatisfied over ReadinessWorkOutcome), or a parent that is itself
// held: bd's is_blocked closure carries blocked-ness down parent-child edges.
// The explanation leans toward silence: it names only what it can show, and a
// bead the store leaves out for a cause it cannot show is not reported. When the
// store leaves a bead out for a cause the walk cannot see (a waits-for gate, a
// deferral) while the walk reads one the store does not count (a blocks edge
// onto a pinned bead), the verdict is still the store's and the cause named is
// the walk's.
//   - Only a plain `blocks` edge is judged by its target's status, the same
//     narrowing beadHasUnmetPlainBlocksDep in cmd/gc settles demand on. A
//     `waits-for` gate opens through the spawner's children, so an open
//     target proves nothing for it; `conditional-blocks` is left unjudged
//     with it.
//   - A bead the store itself reads as not blocked (IsBlocked false, bd's
//     projection) is not held, whatever its edges say.
//   - A dependency whose target the store cannot find is not a blocker, so a
//     cross-store edge never produces a false exclusion.
//   - Edges come from the bead's inline Dependencies when the store carried
//     them, and otherwise from DepList; a store that does not implement the
//     relation read at all (the bd Postgres backend) gives no evidence.
//
// Every bead is read by the exact-id list (ReadExactID), so no read moves
// .beads/last-touched. The store's Ready, and a second read of the bead, come
// only once a cause is found, so a bead with nothing to name costs no frontier
// read.
func ExplainReadyExclusion(store ReadyExclusionReader, b Bead) (ReadyExclusion, bool, error) {
	if store == nil || b.Status != "open" {
		return ReadyExclusion{}, false, nil
	}
	exclusion := ReadyExclusion{Kind: ReadyExclusionShipped}
	if b.Metadata[beadmeta.WorkOutcomeMetadataKey] != beadmeta.WorkOutcomeShipped {
		w := readyExclusionWalk{store: store, visited: map[string]bool{}}
		blockedBy, holder, held, err := w.heldBy(b, 0)
		if err != nil || !held {
			return ReadyExclusion{}, false, err
		}
		exclusion = ReadyExclusion{Kind: ReadyExclusionBlocked, BlockedBy: blockedBy, Holder: holder}
	}
	offered, err := readyOffers(store, b.ID)
	if err != nil || offered {
		return ReadyExclusion{}, false, err
	}
	// A lane can claim the bead between its read and the Ready answer, which
	// then leaves it out for being claimed: only a bead still open is held.
	now, err := ReadExactID(store, b.ID)
	if err != nil || now.Status != "open" {
		return ReadyExclusion{}, false, err
	}
	return exclusion, true, nil
}

// readyOffers reports whether the store's own Ready answer, across both tiers,
// offers the bead with this id. A partial answer that carries the bead offers
// it; a failed answer that does not is an error, never a verdict.
func readyOffers(store ReadyExclusionReader, id string) (bool, error) {
	rows, err := store.Ready(ReadyQuery{TierMode: TierBoth})
	for _, row := range rows {
		if row.ID == id {
			return true, nil
		}
	}
	if err != nil {
		return false, fmt.Errorf("reading the ready answer for %s: %w", id, err)
	}
	return false, nil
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

// ReadBlockedVerdict returns items with the store's own verdict on their blocking
// dependencies in IsBlocked, for the items whose row does not carry one. That is
// bd's is_blocked: a gate the store has opened and a pinned blocker do not count,
// a held parent does. No other mark of a bead is part of it, so it also answers for
// one that Ready leaves out because it is shipped or deferred.
//
// IsBlocked stays nil where there is no verdict beside the state of the blockers
// themselves: in file, memory and DoltLite stores, behind a wrapper that declares no
// inner store, and for a bead that bd has pinned, whose is_blocked it never sets. It
// only reads, and bd opens the store read-only for it where the store's kind lets it
// (BdStore.readOnlyArgs). On an error the items come back as they were.
func ReadBlockedVerdict(store Store, items []Bead) ([]Bead, error) {
	store = storeOfBlockedVerdict(store)
	var read func([]Bead) ([]Bead, error)
	switch reader := store.(type) {
	case blockedVerdictReader:
		read = reader.readBlockedVerdict
	case readyProjectionEnrichmentStore:
		read = reader.enrichReadyProjectionForCache
	default:
		return items, nil
	}
	judged, err := read(items)
	if err != nil {
		return items, err
	}
	if lister, ok := store.(pinnedBeadLister); ok && slices.ContainsFunc(judged, func(b Bead) bool { return b.IsBlocked != nil && !*b.IsBlocked }) {
		pinned, err := lister.pinnedBeadIDs()
		if err != nil {
			return items, fmt.Errorf("listing the pinned beads: %w", err)
		}
		for i := range judged {
			if pinned[judged[i].ID] {
				judged[i].IsBlocked = items[i].IsBlocked
			}
		}
	}
	return judged, nil
}

// blockedVerdictReader is a store that reads the verdict otherwise than its cache's
// column.
type blockedVerdictReader interface {
	readBlockedVerdict(items []Bead) ([]Bead, error)
}

// storeOfBlockedVerdict is the store behind the wrappers and the cache of one.
func storeOfBlockedVerdict(store Store) Store {
	store = followConditionalWritesResolveTarget(store)
	if cache, ok := store.(*CachingStore); ok {
		store = followConditionalWritesResolveTarget(cache.Backing())
	}
	return store
}

// pinnedBeadLister is a store whose beads can have bd's status pinned, which a Bead
// shows as open.
type pinnedBeadLister interface {
	pinnedBeadIDs() (map[string]bool, error)
}

var (
	_ pinnedBeadLister = (*NativeDoltStore)(nil)
	_ pinnedBeadLister = (*BdStore)(nil)
)

const bdStatusPinned = "pinned"

func (s *NativeDoltStore) pinnedBeadIDs() (map[string]bool, error) {
	pinned := make(map[string]bool)
	err := s.withReadRetry(context.Background(), "pinned", func(ctx context.Context, storage beadslib.Storage) error {
		status := beadslib.Status(bdStatusPinned)
		issues, err := storage.SearchIssues(ctx, "", beadslib.IssueFilter{Status: &status})
		for _, issue := range issues {
			pinned[issue.ID] = true
		}
		return err
	})
	return pinned, err
}

func (s *BdStore) pinnedBeadIDs() (map[string]bool, error) {
	out, err := s.runBDTransientRead(s.readOnlyArgs("list", "--json", "--all", "--include-infra", "--limit", "0", "--status="+bdStatusPinned)...)
	if err != nil {
		return nil, fmt.Errorf("bd list: %w", err)
	}
	issues, err := parseIssuesTolerant(extractJSON(out))
	if err != nil {
		return nil, fmt.Errorf("bd list: %w", err)
	}
	pinned := make(map[string]bool, len(issues))
	for i := range issues {
		pinned[issues[i].ID] = true
	}
	return pinned, nil
}
