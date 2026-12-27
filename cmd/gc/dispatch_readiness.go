package main

import (
	"fmt"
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
// not called blocked.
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
	if !beads.IsReadyCandidateForTier(b, now, beads.TierBoth) {
		return "", nil
	}
	deps := b.Dependencies
	if len(deps) == 0 {
		// ExplainReadyExclusion has read these edges: an error now is a store
		// that keeps none.
		deps, _ = reader.DepList(b.ID, "down")
	}
	return dispatchUnmetEdge(in, b, deps), nil
}

func (in dispatchExplainInput) readyReader() *dispatchReadyReader {
	for _, leg := range in.Work {
		if leg.store == in.WorkStore {
			return leg.ready
		}
	}
	return newDispatchReadyReader(in.WorkStore, nil)
}

// dispatchUnmetEdge names the first blocking edge of a ticket whose target does
// not satisfy it.
func dispatchUnmetEdge(in dispatchExplainInput, b beads.Bead, deps []beads.Dep) string {
	for _, dep := range deps {
		id := strings.TrimSpace(dep.DependsOnID)
		if id == "" || dep.IssueID != "" && dep.IssueID != b.ID ||
			strings.TrimSpace(dep.Type) != "" && !beads.IsReadyBlockingDependencyType(strings.TrimSpace(dep.Type)) {
			continue
		}
		blocker := lookupDispatchWork(in, id)
		if !blocker.found {
			return fmt.Sprintf("%s (%s)", id, blocker.absence())
		}
		if !beads.DependencySatisfied(blocker.work.Status, beads.ReadinessWorkOutcome(blocker.work.Metadata)) {
			return describeDispatchBlocker(blocker.work)
		}
	}
	return ""
}

func describeDispatchBlocker(b beads.Bead) string {
	if outcome := beads.ReadinessWorkOutcome(b.Metadata); b.Status == "closed" && outcome != "" {
		return fmt.Sprintf("%s (closed, %s %s)", b.ID, beadmeta.WorkOutcomeMetadataKey, outcome)
	}
	return fmt.Sprintf("%s (%s)", b.ID, b.Status)
}

// slingRefusedByEdge names the edge for which gc sling, before it routes, turns
// a ticket away although no store calls it blocked: a blocker that closed as
// failed, or an unmet edge where the store says nothing of the ticket, because
// it is not open or the read failed.
func slingRefusedByEdge(in dispatchExplainInput, b beads.Bead, silent bool) string {
	for _, dep := range b.Dependencies {
		if typ := strings.TrimSpace(dep.Type); typ != "" && !beads.IsReadyBlockingDependencyType(typ) {
			continue
		}
		blocker := lookupDispatchWork(in, dep.DependsOnID)
		if blocker.found && blocker.work.Status == "closed" && strings.TrimSpace(blocker.work.Metadata[beadmeta.OutcomeMetadataKey]) == "fail" {
			return fmt.Sprintf("%s (closed, failed)", blocker.work.ID)
		}
	}
	if b.Status == "open" && !silent {
		return ""
	}
	return dispatchUnmetEdge(in, b, b.Dependencies)
}
