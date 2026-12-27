package main

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
)

// dispatchReadyReader asks one store which tickets are ready. It keeps the
// answer, so a check that explains many tickets reads it once, and it takes a
// blocker from the rows the check has read.
type dispatchReadyReader struct {
	beads.ReadyExclusionReader
	store      beads.Store
	have       map[string]beads.Bead // the store's open and in-progress rows, nil when not read
	explained  string                // the ticket being explained, always read again
	asked      bool
	rows       []beads.Bead
	err        error
	verdicts   map[string]*bool // see judged, nil when not asked
	verdictErr error
}

func newDispatchReadyReader(store beads.Store, have map[string]beads.Bead) *dispatchReadyReader {
	return &dispatchReadyReader{ReadyExclusionReader: beads.HandlesFor(store).Live, store: store, have: have}
}

// List answers a read of one blocker from the rows at hand.
func (r *dispatchReadyReader) List(query beads.ListQuery) ([]beads.Bead, error) {
	if len(query.IDs) == 1 && query.IDs[0] != r.explained {
		if b, ok := r.have[query.IDs[0]]; ok {
			return []beads.Bead{b}, nil
		}
	}
	return r.ReadyExclusionReader.List(query)
}

// Ready answers every query with the ready tickets of both tiers, the one query
// beads.ExplainReadyExclusion makes.
func (r *dispatchReadyReader) Ready(...beads.ReadyQuery) ([]beads.Bead, error) {
	if !r.asked {
		r.asked = true
		r.rows, r.err = r.ReadyExclusionReader.Ready(beads.ReadyQuery{TierMode: beads.TierBoth})
	}
	return r.rows, r.err
}

// offers reports whether the store has the ticket ready for a worker.
func (r *dispatchReadyReader) offers(id string) (bool, error) {
	rows, err := r.Ready()
	for _, row := range rows {
		if row.ID == id {
			return true, nil
		}
	}
	if err != nil {
		return false, fmt.Errorf("reading the ready tickets: %w", err)
	}
	return false, nil
}

// judged returns the ticket with the store's own verdict on its edges in IsBlocked,
// also where its row says nothing of them. It stays nil where the store has none
// beside the state of the blockers. The open tickets of a scan are asked for at once.
func (r *dispatchReadyReader) judged(b beads.Bead) (beads.Bead, error) {
	if b.IsBlocked != nil {
		return b, nil
	}
	if r.verdicts == nil {
		ask := []beads.Bead{b}
		for id, row := range r.have {
			if id != b.ID && row.Status == "open" {
				ask = append(ask, row)
			}
		}
		rows, err := beads.ReadBlockedVerdict(r.store, ask)
		r.verdicts, r.verdictErr = make(map[string]*bool, len(rows)), err
		for _, row := range rows {
			r.verdicts[row.ID] = row.IsBlocked
		}
	}
	b.IsBlocked = r.verdicts[b.ID]
	return b, r.verdictErr
}

// dispatchBlockedBy names what an open ticket waits on when the store that holds
// it does not offer it to a worker, and nothing when the store does, whatever
// the ticket's edges read.
//
// beads.ExplainReadyExclusion names a blocks edge and a parent that is held. It
// judges no waits-for or conditional-blocks edge and no blocker the store does
// not have, so for those the ticket's own edges are read here. The ticket is not
// ready is then still the store's word, and only the cause is the edge's. A
// ticket the store leaves out for another reason (deferred, already shipped) is
// called blocked only when a blocks edge of its own keeps it back as well, by the
// store's verdict on the edges.
func dispatchBlockedBy(in dispatchExplainInput, reader *dispatchReadyReader, b beads.Bead, now time.Time) (string, error) {
	if in.WorkStore == nil || b.Status != "open" {
		return "", nil
	}
	reader.explained = b.ID
	if offered, err := reader.offers(b.ID); err != nil || offered {
		return "", err
	}
	marked := !beads.IsReadyCandidateForTier(b, now, beads.TierBoth)
	unmetEdge := func(met bool) string {
		deps := dispatchBlockingEdges(reader, b)
		if marked {
			deps = slices.DeleteFunc(deps, dispatchEdgeIsGate)
		}
		return dispatchUnmetEdge(in, deps, met)
	}
	// The status asks for no verdict on a ticket without such a mark: that the store
	// does not offer it is the verdict. A sling asks, because bd has marks of its own
	// (blocked, hooked) that a row shows as open.
	ask := marked || in.BeforeRoute
	var unmet string
	var unread error
	if ask {
		if unmet = unmetEdge(false); unmet != "" {
			b, unread = reader.judged(b)
		}
	}
	exclusion, excluded, err := beads.ExplainReadyExclusion(reader, b)
	if err != nil {
		return "", err
	}
	if excluded && exclusion.Kind == beads.ReadyExclusionBlocked {
		desc := describeDispatchBlocker(exclusion.BlockedBy)
		if exclusion.Holder.ID != exclusion.BlockedBy.ID {
			if in.BeforeRoute {
				// The sling routes a ticket whose parent is held, and says so then
				// (slingNotClaimableLine).
				return "", nil
			}
			desc += ", which is held by " + describeDispatchBlocker(exclusion.Holder)
		}
		return desc + dispatchVerdictUnread(unread), nil
	}
	if !ask || unmet != "" && storeCountsEdgesMet(b) {
		unmet = unmetEdge(ask)
	}
	if unmet == "" {
		return "", nil
	}
	return unmet + dispatchVerdictUnread(unread), nil
}

// dispatchVerdictUnread says that an edge is called unmet by the state of its target
// alone, because the store's own verdict on it could not be read.
func dispatchVerdictUnread(err error) string {
	if err == nil {
		return ""
	}
	return "; whether its store counts that as met could not be read: " + terminalSafe(err.Error())
}

// dispatchBlockingEdges are the edges of a ticket that can keep it back, from its
// row or else from the store. A store that keeps none fails the read.
func dispatchBlockingEdges(reader *dispatchReadyReader, b beads.Bead) []beads.Dep {
	deps := b.Dependencies
	if len(deps) == 0 {
		deps, _ = reader.DepList(b.ID, "down")
	}
	return dispatchBlockingEdgesOf(b, deps)
}

func dispatchBlockingEdgesOf(b beads.Bead, deps []beads.Dep) []beads.Dep {
	return slices.DeleteFunc(slices.Clone(deps), func(dep beads.Dep) bool {
		typ := strings.TrimSpace(dep.Type)
		return strings.TrimSpace(dep.DependsOnID) == "" || dep.IssueID != "" && dep.IssueID != b.ID ||
			typ != "" && !beads.IsReadyBlockingDependencyType(typ)
	})
}

// storeCountsEdgesMet reports whether the store itself says that no edge blocks the
// ticket, whatever else keeps it from a worker (bd's projection).
func storeCountsEdgesMet(b beads.Bead) bool { return b.IsBlocked != nil && !*b.IsBlocked }

// dispatchEdgeIsGate reports whether only the store can tell if a blocking edge
// is met: every one but a plain blocks edge.
func dispatchEdgeIsGate(dep beads.Dep) bool {
	typ := strings.TrimSpace(dep.Type)
	return typ != "" && typ != "blocks"
}

func (in dispatchExplainInput) readyReader() *dispatchReadyReader {
	for _, leg := range in.Work {
		if leg.store == in.WorkStore {
			return leg.ready
		}
	}
	return newDispatchReadyReader(in.WorkStore, nil)
}

// dispatchUnmetEdge names the first target of blocking edges that does not satisfy
// its edge. When the store counts the edges as met, only a blocker that closed as
// blocked does not: gc keeps the ticket from a worker for it, and the store does not
// know.
func dispatchUnmetEdge(in dispatchExplainInput, deps []beads.Dep, met bool) string {
	for _, dep := range deps {
		if unmet := dispatchUnmetTarget(in, strings.TrimSpace(dep.DependsOnID), met); unmet != "" {
			return unmet
		}
	}
	return ""
}

func dispatchUnmetTarget(in dispatchExplainInput, id string, met bool) string {
	blocker := lookupDispatchWork(in, id, "")
	switch {
	case blocker.found && beads.DependencySatisfied(blocker.work.Status, beads.ReadinessWorkOutcome(blocker.work.Metadata)):
		return ""
	case met && blocker.work.Status != "closed":
		return ""
	case !blocker.found:
		return fmt.Sprintf("%s (%s)", id, blocker.absence())
	default:
		return describeDispatchBlocker(blocker.work)
	}
}

func describeDispatchBlocker(b beads.Bead) string {
	if outcome := beads.ReadinessWorkOutcome(b.Metadata); b.Status == "closed" && outcome != "" {
		return fmt.Sprintf("%s (closed, %s %s)", b.ID, beadmeta.WorkOutcomeMetadataKey, outcome)
	}
	return fmt.Sprintf("%s (%s)", b.ID, b.Status)
}

// slingRefusedByEdge names the edge for which gc sling, before it writes anything,
// turns a ticket away. It judges the ticket's own edges, whatever other mark keeps
// the ticket from a worker: a blocker that closed as failed refuses the sling when
// the ticket's row names it, and so does an unmet one, unless the store counts it as
// met (a gate it has opened, a pinned blocker).
func slingRefusedByEdge(in dispatchExplainInput, reader *dispatchReadyReader, b beads.Bead) string {
	for _, dep := range dispatchBlockingEdgesOf(b, b.Dependencies) {
		blocker := lookupDispatchWork(in, dep.DependsOnID, "")
		if blocker.found && blocker.work.Status == "closed" && strings.TrimSpace(blocker.work.Metadata[beadmeta.OutcomeMetadataKey]) == "fail" {
			return fmt.Sprintf("%s (closed, failed)", blocker.work.ID)
		}
	}
	deps := dispatchBlockingEdges(reader, b)
	unmet := dispatchUnmetEdge(in, deps, false)
	if unmet == "" || b.Status != "open" { // a store judges the edges of open tickets
		return unmet
	}
	if offered, _ := reader.offers(b.ID); offered {
		return ""
	}
	b, err := reader.judged(b)
	if storeCountsEdgesMet(b) {
		return dispatchUnmetEdge(in, deps, true)
	}
	return unmet + dispatchVerdictUnread(err)
}
