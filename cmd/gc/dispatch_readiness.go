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
	have      map[string]beads.Bead // the store's open and in-progress rows, nil when not read
	explained string                // the ticket being explained, always read again
	asked     bool
	rows      []beads.Bead
	err       error
}

func newDispatchReadyReader(store beads.Store, have map[string]beads.Bead) *dispatchReadyReader {
	return &dispatchReadyReader{ReadyExclusionReader: beads.HandlesFor(store).Live, have: have}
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

// dispatchBlockedBy names what an open ticket waits on when the store that holds
// it does not offer it to a worker, and nothing when the store does, whatever
// the ticket's edges read.
//
// beads.ExplainReadyExclusion names a blocks edge and a parent that is held. It
// judges no waits-for or conditional-blocks edge and no blocker the store does
// not have, so for those the ticket's own edges are read here. The ticket is not
// ready is then still the store's word, and only the cause is the edge's. A
// ticket the store leaves out for another reason (deferred, already shipped) is
// called blocked only when a blocks edge of its own keeps it back as well.
func dispatchBlockedBy(in dispatchExplainInput, b beads.Bead, now time.Time) (string, error) {
	if in.WorkStore == nil || b.Status != "open" {
		return "", nil
	}
	reader := in.readyReader()
	reader.explained = b.ID
	if offered, err := reader.offers(b.ID); err != nil || offered {
		return "", err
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
		return desc, nil
	}
	deps, met := dispatchBlockingEdges(reader, b), false
	if !beads.IsReadyCandidateForTier(b, now, beads.TierBoth) {
		deps, met = slices.DeleteFunc(deps, dispatchEdgeIsGate), storeCountsEdgesMet(b)
	}
	for _, dep := range deps {
		if unmet := dispatchUnmetEdge(in, dep, met); unmet != "" {
			return unmet, nil
		}
	}
	return "", nil
}

// dispatchBlockingEdges are the edges of a ticket that can keep it back, from its
// row or else from the store. A store that keeps none fails the read.
func dispatchBlockingEdges(reader *dispatchReadyReader, b beads.Bead) []beads.Dep {
	deps := slices.Clone(b.Dependencies)
	if len(deps) == 0 {
		deps, _ = reader.DepList(b.ID, "down")
	}
	return slices.DeleteFunc(deps, func(dep beads.Dep) bool {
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

// dispatchUnmetEdge names the target of a blocking edge that does not satisfy it.
// When the store counts the edges as met, only a blocker that closed as blocked
// does not: gc keeps the ticket from a worker for it, and the store does not know.
func dispatchUnmetEdge(in dispatchExplainInput, dep beads.Dep, met bool) string {
	id := strings.TrimSpace(dep.DependsOnID)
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
// the ticket from a worker: a blocker that closed as failed refuses the sling, and
// so does an unmet one, unless the store counts it as met (a gate it has opened, a
// pinned blocker).
func slingRefusedByEdge(in dispatchExplainInput, b beads.Bead) string {
	reader := in.readyReader()
	for _, dep := range dispatchBlockingEdges(reader, b) {
		blocker := lookupDispatchWork(in, dep.DependsOnID, "")
		if blocker.found && blocker.work.Status == "closed" && strings.TrimSpace(blocker.work.Metadata[beadmeta.OutcomeMetadataKey]) == "fail" {
			return fmt.Sprintf("%s (closed, failed)", blocker.work.ID)
		}
		unmet := dispatchUnmetEdge(in, dep, storeCountsEdgesMet(b))
		if unmet == "" {
			continue
		}
		if offered, _ := reader.offers(b.ID); !offered || b.Status != "open" {
			return unmet
		}
	}
	return ""
}
