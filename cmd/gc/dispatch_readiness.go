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
	verdicts   map[string]*bool // see judged, by the tickets asked for
	verdictErr error
	edges      map[string]dispatchEdgeAnswer // see edgeVerdicts, by the tickets asked for
}

type dispatchEdgeAnswer struct {
	verdicts map[string]beads.EdgeVerdict
	err      error
}

func newDispatchReadyReader(store beads.Store, have map[string]beads.Bead) *dispatchReadyReader {
	return &dispatchReadyReader{
		ReadyExclusionReader: beads.HandlesFor(store).Live, store: store, have: have,
		verdicts: map[string]*bool{}, edges: map[string]dispatchEdgeAnswer{},
	}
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
// beside the state of the blockers. The tickets of a scan are asked for at once, and
// a store that failed the read is not asked again.
func (r *dispatchReadyReader) judged(b beads.Bead) (beads.Bead, error) {
	if b.IsBlocked != nil {
		return b, nil
	}
	if _, asked := r.verdicts[b.ID]; !asked && r.verdictErr == nil {
		ask := []beads.Bead{b}
		for id, row := range r.have {
			if id != b.ID {
				ask = append(ask, row)
			}
		}
		var rows []beads.Bead
		rows, r.verdictErr = beads.ReadBlockedVerdict(r.store, ask)
		for _, row := range rows {
			r.verdicts[row.ID] = row.IsBlocked
		}
	}
	b.IsBlocked = r.verdicts[b.ID]
	return b, r.verdictErr
}

// edgeVerdicts keeps the store's word on each edge of a ticket (beads.ReadEdgeVerdicts):
// one held parent can explain many tickets.
func (r *dispatchReadyReader) edgeVerdicts(id string) (map[string]beads.EdgeVerdict, error) {
	answer, asked := r.edges[id]
	if !asked {
		answer.verdicts, answer.err = beads.ReadEdgeVerdicts(r.store, id)
		r.edges[id] = answer
	}
	return answer.verdicts, answer.err
}

// targets reads what edges lead to in one read. One that is not in the answer is looked up
// alone, which says why it is not at hand.
func (r *dispatchReadyReader) targets(deps []beads.Dep) map[string]beads.Bead {
	var ids []string
	for _, dep := range deps {
		if id := strings.TrimSpace(dep.DependsOnID); beads.IsBatchReadID(id) {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	rows, _ := r.ReadyExclusionReader.List(beads.ListQuery{IDs: ids, IncludeClosed: true, TierMode: beads.TierBoth, Live: true})
	have := make(map[string]beads.Bead, len(rows))
	for _, row := range rows {
		have[row.ID] = row
	}
	return have
}

// unmetEdge names the first of a ticket's own edges that keeps it back. It judges each
// alone, for the store's verdict on a ticket is "blocked" for a parent that is held too.
// An error says that the store's word on the edge could not be read, so that the state
// of its target speaks for it.
func (r *dispatchReadyReader) unmetEdge(in dispatchExplainInput, b beads.Bead) (string, error) {
	b, flagErr := r.judged(b)
	for _, dep := range dispatchBlockingEdges(r, b) {
		blocker, gate := lookupDispatchWork(in, dep.DependsOnID, ""), dispatchEdgeIsWaitsFor(dep)
		unmet := dispatchUnmetTarget(dep.DependsOnID, blocker)
		switch {
		case unmet == "" && !gate:
			continue
		case unmet != "" && blocker.work.Status == "closed": // it gave up, which the store does not know
			return unmet, nil
		case unmet != "" && flagErr != nil:
			return unmet, flagErr
		case unmet != "" && !gate && storeCountsEdgeMet(b, dep, blocker):
			continue
		}
		// A gate goes by the children of its target, and the target can close or be pinned
		// before they are done. The verdict on the ticket does not settle that: "bd blocked",
		// which gives it on some stores, leaves such a ticket out. It counts only for a store
		// that has no word on one edge.
		edges, err := r.edgeVerdicts(b.ID)
		edge, judged := edges[strings.TrimSpace(dep.DependsOnID)]
		switch {
		case judged && !edge.Blocks:
			continue
		case !judged && err == nil && (unmet == "" || gate && storeCountsEdgeMet(b, dep, blocker)):
			continue
		case unmet != "":
			return unmet, err
		case judged:
			return fmt.Sprintf("%s (%s, but its child %s is open)", blocker.work.ID, blocker.work.Status, edge.OpenChild), nil
		default:
			return describeDispatchBlocker(blocker.work), err
		}
	}
	return "", nil
}

// heldParent returns the parent that keeps a ticket back, by the store's own verdict on
// the parent or on a gate it waits at.
func (r *dispatchReadyReader) heldParent(in dispatchExplainInput, b beads.Bead) (parent beads.Bead, held bool, err error) {
	for _, id := range dispatchParents(r, b) {
		found := lookupDispatchWork(in, id, in.home())
		if !found.found || found.work.Status == "closed" {
			continue
		}
		if parent, err = r.judged(found.work); err != nil {
			return beads.Bead{}, false, err
		}
		if parent.IsBlocked == nil {
			continue
		}
		if held = *parent.IsBlocked; !held {
			if held, err = r.gateHidden(b, parent); err != nil {
				return beads.Bead{}, false, err
			}
		}
		if held {
			return parent, true, nil
		}
	}
	return beads.Bead{}, false, nil
}

// gateHidden reports whether a parent that its store calls not blocked waits at a shut
// gate and keeps b back for it. "bd blocked", which gives that verdict on some stores,
// leaves out a ticket that nothing but a gate with a closed or a pinned target keeps
// back. It names the tickets below, so one that is not blocked itself has no such parent.
func (r *dispatchReadyReader) gateHidden(b, parent beads.Bead) (bool, error) {
	gates := slices.DeleteFunc(dispatchBlockingEdges(r, parent), func(dep beads.Dep) bool { return !dispatchEdgeIsWaitsFor(dep) })
	if len(gates) == 0 {
		return false, nil
	}
	if b, err := r.judged(b); err != nil || b.IsBlocked != nil && !*b.IsBlocked {
		return false, err
	}
	edges, err := r.edgeVerdicts(parent.ID)
	return slices.ContainsFunc(gates, func(dep beads.Dep) bool { return edges[strings.TrimSpace(dep.DependsOnID)].Blocks }), err
}

// heldByParent says which parent keeps a ticket back and what holds that one, for a
// ticket that no edge of its own keeps back.
func (r *dispatchReadyReader) heldByParent(in dispatchExplainInput, b beads.Bead) (string, error) {
	parent, held, err := r.heldParent(in, b)
	if !held {
		return "", err
	}
	desc := describeDispatchBlocker(parent)
	if holder := r.holder(in, parent, dispatchHoldDepth); holder != "" {
		desc += ", which is held by " + holder
	}
	return desc, nil
}

// dispatchHoldDepth bounds the walk up a chain of held parents. Real chains are a few
// levels deep; the bound only stops a corrupt one.
const dispatchHoldDepth = 32

// holder names what holds a ticket: an edge of its own, or else what holds its parent.
func (r *dispatchReadyReader) holder(in dispatchExplainInput, b beads.Bead, depth int) string {
	unmet, _ := r.unmetEdge(in, b)
	if unmet != "" || depth == 0 {
		return unmet
	}
	parent, held, _ := r.heldParent(in, b)
	if !held {
		return ""
	}
	return r.holder(in, parent, depth-1)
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
	deps := dispatchBlockingEdges(reader, b)
	marked := !beads.IsReadyCandidateForTier(b, now, beads.TierBoth)
	var unread error
	if marked {
		// No verdict is asked for on a ticket without such a mark: that the store does
		// not offer it is the verdict.
		deps = slices.DeleteFunc(deps, dispatchEdgeIsGate)
		if dispatchUnmetEdge(in, b, deps) != "" {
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
			desc += ", which is held by " + describeDispatchBlocker(exclusion.Holder)
		}
		return desc + dispatchVerdictUnread(unread), nil
	}
	unmet := dispatchUnmetEdge(in, b, deps)
	if !marked {
		// The ticket can be kept back by its parent alone, and its own gate be open.
		var parent string
		if parent, unread = reader.heldByParent(in, b); parent != "" {
			if unmet, unread = reader.unmetEdge(in, b); unmet == "" {
				unmet = parent
			}
		}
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

// dispatchEdges are the edges of a ticket, from its row or else from the store. A
// store that keeps none fails the read.
func dispatchEdges(reader *dispatchReadyReader, b beads.Bead) []beads.Dep {
	if len(b.Dependencies) > 0 {
		return b.Dependencies
	}
	deps, _ := reader.DepList(b.ID, "down")
	return deps
}

func dispatchParents(reader *dispatchReadyReader, b beads.Bead) []string {
	var parents []string
	if b.ParentID != "" {
		parents = append(parents, b.ParentID)
	}
	for _, dep := range dispatchEdges(reader, b) {
		if strings.TrimSpace(dep.Type) == "parent-child" && (dep.IssueID == "" || dep.IssueID == b.ID) && !slices.Contains(parents, dep.DependsOnID) {
			parents = append(parents, dep.DependsOnID)
		}
	}
	return parents
}

// dispatchBlockingEdges are the edges of a ticket that can keep it back.
func dispatchBlockingEdges(reader *dispatchReadyReader, b beads.Bead) []beads.Dep {
	return dispatchBlockingEdgesOf(b, dispatchEdges(reader, b))
}

func dispatchBlockingEdgesOf(b beads.Bead, deps []beads.Dep) []beads.Dep {
	return slices.DeleteFunc(slices.Clone(deps), func(dep beads.Dep) bool {
		typ := strings.TrimSpace(dep.Type)
		return strings.TrimSpace(dep.DependsOnID) == "" || dep.IssueID != "" && dep.IssueID != b.ID ||
			typ != "" && !beads.IsReadyBlockingDependencyType(typ)
	})
}

// storeCountsEdgeMet reports whether the store's own verdict that no edge blocks the
// ticket, whatever else keeps it from a worker (bd's projection), settles this edge. It
// does not for a blocker the store has no row for: bd leaves the edge to another store's
// ticket out of its verdict. A waits-for gate goes by the children of its target, and
// the store has them all.
func storeCountsEdgeMet(b beads.Bead, dep beads.Dep, blocker dispatchLookup) bool {
	return b.IsBlocked != nil && !*b.IsBlocked && (dispatchEdgeIsWaitsFor(dep) || blocker.own)
}

// dispatchEdgeIsGate reports whether only the store can tell if a blocking edge
// is met: every one but a plain blocks edge.
func dispatchEdgeIsGate(dep beads.Dep) bool {
	typ := strings.TrimSpace(dep.Type)
	return typ != "" && typ != "blocks"
}

func dispatchEdgeIsWaitsFor(dep beads.Dep) bool { return strings.TrimSpace(dep.Type) == "waits-for" }

func (in dispatchExplainInput) readyReader() *dispatchReadyReader {
	for _, leg := range in.Work {
		if leg.store == in.WorkStore {
			return leg.ready
		}
	}
	return newDispatchReadyReader(in.WorkStore, nil)
}

// dispatchUnmetEdge names the first target of blocking edges whose state does not
// satisfy its edge, and that the store's verdict on the ticket does not count as met
// all the same. A blocker that closed as blocked satisfies none: gc keeps the ticket
// from a worker for it, and the store does not know.
func dispatchUnmetEdge(in dispatchExplainInput, b beads.Bead, deps []beads.Dep) string {
	for _, dep := range deps {
		blocker := lookupDispatchWork(in, dep.DependsOnID, "")
		unmet := dispatchUnmetTarget(dep.DependsOnID, blocker)
		if unmet != "" && (blocker.work.Status == "closed" || !storeCountsEdgeMet(b, dep, blocker)) {
			return unmet
		}
	}
	return ""
}

// dispatchUnmetTarget describes a blocker whose state does not satisfy an edge, and is
// empty for one whose state does.
func dispatchUnmetTarget(id string, blocker dispatchLookup) string {
	switch {
	case !blocker.found:
		return fmt.Sprintf("%s (%s)", strings.TrimSpace(id), blocker.absence())
	case beads.DependencySatisfied(blocker.work.Status, beads.ReadinessWorkOutcome(blocker.work.Metadata)):
		return ""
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

// slingRefusedByEdge says for which edge gc sling, before it writes anything, turns a
// ticket away. It judges the ticket's own edges, whatever other mark keeps the ticket
// from a worker: a blocker that closed as failed refuses the sling when the ticket's row
// names it, and so does an unmet one, unless the store counts it as met (a gate it has
// opened, a pinned blocker). A ticket that only its parent keeps back is routed, and the
// sling says so then (slingNotClaimableLine).
//
// The row and the store's relation read can leave out a blocker of another store, so the
// edges are read as they are on record, and where that read fails the ticket is turned
// away as well.
func slingRefusedByEdge(in dispatchExplainInput, reader *dispatchReadyReader, b beads.Bead) string {
	named := dispatchBlockingEdgesOf(b, b.Dependencies)
	var unread error
	if in.WorkStore != nil {
		var recorded []beads.Dep
		recorded, unread = beads.ReadRecordedEdges(in.WorkStore, b.ID)
		b.Dependencies = append(slices.Clone(b.Dependencies), slices.DeleteFunc(recorded, func(dep beads.Dep) bool { return slices.Contains(b.Dependencies, dep) })...)
		in.WorkByID = reader.targets(dispatchBlockingEdgesOf(b, b.Dependencies))
	}
	for _, dep := range named {
		blocker := lookupDispatchWork(in, dep.DependsOnID, "")
		if blocker.found && blocker.work.Status == "closed" && strings.TrimSpace(blocker.work.Metadata[beadmeta.OutcomeMetadataKey]) == "fail" {
			return fmt.Sprintf("is blocked by %s (closed, failed)", blocker.work.ID)
		}
	}
	if unmet := slingUnmetEdge(in, reader, b); unmet != "" {
		return "is blocked by " + unmet
	}
	if unread != nil {
		return "may be blocked: its dependencies could not be read: " + terminalSafe(unread.Error())
	}
	return ""
}

// slingUnmetEdge names the first edge on the ticket's row that is not met.
func slingUnmetEdge(in dispatchExplainInput, reader *dispatchReadyReader, b beads.Bead) string {
	deps := dispatchBlockingEdgesOf(b, b.Dependencies)
	if len(deps) == 0 {
		return ""
	}
	if b.Status != "open" { // a store judges the edges of open tickets
		b.IsBlocked = nil
		return dispatchUnmetEdge(in, b, deps)
	}
	if offered, _ := reader.offers(b.ID); offered {
		// A store that offers a ticket has judged every blocker but one it has no row for.
		return dispatchUnmetEdge(in, b, slices.DeleteFunc(deps, func(dep beads.Dep) bool {
			_, atHand := in.WorkByID[strings.TrimSpace(dep.DependsOnID)]
			return dispatchEdgeIsWaitsFor(dep) || atHand || lookupDispatchWork(in, dep.DependsOnID, "").own
		}))
	}
	unmet, err := reader.unmetEdge(in, b)
	if unmet == "" {
		return ""
	}
	return unmet + dispatchVerdictUnread(err)
}

// slingHeldByParent says which parent keeps a routed ticket from every worker, where
// beads.ExplainReadyExclusion cannot: it judges no gate that a parent waits at.
func slingHeldByParent(deps slingDeps, ticket beads.Bead) string {
	in := dispatchExplainInput{Bead: ticket, Cfg: deps.Cfg, CityPath: deps.CityPath, WorkStore: deps.Store}
	if rigName, rigStore, ok := slingConfirmRigScope(deps); ok {
		in.RigStores = map[string]beads.Store{rigName: rigStore}
	}
	reader := in.readyReader()
	if ticket.Status != "open" || len(dispatchParents(reader, ticket)) == 0 {
		return ""
	}
	if offered, err := reader.offers(ticket.ID); offered || err != nil {
		return ""
	}
	parent, _ := reader.heldByParent(in, ticket)
	if parent == "" {
		return ""
	}
	if own, err := reader.unmetEdge(in, ticket); own != "" || err != nil {
		return "" // a forced sling past an edge of the ticket's own
	}
	return parent
}
