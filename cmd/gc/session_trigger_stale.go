package main

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/session"
)

// sessionTriggerTargetStore returns the store that a session's stamped
// gc.trigger_bead_store_ref names: the city store for the same-store city
// spellings (see namedTriggerRefIsSameStore), the named rig's store for
// "rig:<name>". It returns nil for anything it cannot place -- class refs,
// another city, a bare name, a rig whose store is not open here -- and a nil
// store keeps the stamp: a trigger is never judged from a store it does not
// live in.
func sessionTriggerTargetStore(cityStore beads.Store, rigStores map[string]beads.Store, storeRef, cityName string) beads.Store {
	if namedTriggerRefIsSameStore(storeRef, cityName) {
		return cityStore
	}
	rigName, ok := strings.CutPrefix(strings.TrimSpace(storeRef), "rig:")
	if !ok {
		return nil
	}
	rigName = strings.TrimSpace(rigName)
	if rigName == "" {
		return nil
	}
	return rigStores[rigName]
}

// sessionTriggerTargetParked reports whether a trigger's target is no longer
// workable where it stands: closed, or blocked. bd folds its raw `blocked`
// status into "open" (gc-4zb/#4395), so the IsBlocked ready-work projection is
// the production signal; a nil projection fails open.
func sessionTriggerTargetParked(target beads.Bead) bool {
	return target.Status == "closed" ||
		target.Status == "blocked" ||
		(target.IsBlocked != nil && *target.IsBlocked)
}

// sessionTriggerTargetClaimedElsewhere reports whether bead's live claim names
// someone other than the session info describes. The assignee is the claim,
// whether gc hook --claim or a hand claim (bd update --claim) wrote it, and it
// is this session's own when it is one of the identities the session answers
// to (session.AssigneeIdentities) or the agent it runs. gc.session_id is only
// consulted for an in_progress bead with no assignee: it is a durable
// back-reference that a reopen or an orphan release leaves behind, so on an
// unclaimed bead it names a past claimant, not a present one.
func sessionTriggerTargetClaimedElsewhere(bead beads.Bead, info session.Info) bool {
	claimant := strings.TrimSpace(bead.Assignee)
	if claimant == "" && bead.Status == "in_progress" {
		claimant = strings.TrimSpace(bead.Metadata[beadmeta.SessionIDMetadataKey])
	}
	if claimant == "" {
		return false
	}
	own := append(session.AssigneeIdentities(info), strings.TrimSpace(info.Template), strings.TrimSpace(info.AgentName))
	return !slices.Contains(own, claimant)
}

// sessionTriggerStale reads info's trigger target from target and reports
// whether the stamp is stale: the bead is gone, parked (closed or blocked), or
// claimed by someone else (sessionTriggerTargetClaimedElsewhere -- the work was
// handed over). An open, unassigned bead is not stale, whatever session last
// claimed it: a trigger stamped before the claim, or aimed by sling --reassign
// at reopened work, looks exactly like that. A read that fails for any reason
// other than not-found reports not stale, so an unreadable target keeps its
// stamp.
func sessionTriggerStale(target beads.Store, info session.Info) bool {
	triggerID := strings.TrimSpace(info.TriggerBeadID)
	if triggerID == "" || target == nil {
		return false
	}
	bead, err := target.Get(triggerID)
	if errors.Is(err, beads.ErrNotFound) {
		return true
	}
	if err != nil {
		return false
	}
	return sessionTriggerTargetParked(bead) || sessionTriggerTargetClaimedElsewhere(bead, info)
}

// sessionTriggerClearPatch is the write that drops a stale trigger: the
// trigger, its store ref and the fork parent it carried (the keys the pool
// path clears in computePoolTriggerBindingPatch), plus the session's own claim
// stamp when currentClaim names the same bead -- a claim stamp naming a bead
// the session no longer owns must be cleared (session.Store.SetCurrentClaim).
func sessionTriggerClearPatch(info session.Info, currentClaim string) session.MetadataPatch {
	patch := session.MetadataPatch{beadmeta.TriggerBeadIDMetadataKey: ""}
	if strings.TrimSpace(info.TriggerBeadStoreRef) != "" {
		patch[beadmeta.TriggerBeadStoreRefMetadataKey] = ""
	}
	if strings.TrimSpace(info.BrainParentSID) != "" {
		patch[beadmeta.BrainParentSIDMetadataKey] = ""
	}
	if claim := strings.TrimSpace(currentClaim); claim != "" && claim == strings.TrimSpace(info.TriggerBeadID) {
		patch[beadmeta.CurrentClaimBeadIDMetadataKey] = ""
	}
	return patch
}

// clearStaleManualSessionTrigger drops a manual session's trigger stamp once
// its target is stale, reading the target from the store the stamp's ref
// names (a rig ref reads that rig's store). Manual sessions reach desired
// state through the open-session backfill, where neither the pool binding
// (which only runs for a request naming the session) nor the named-session
// binding runs, so without this a ticket the session closed keeps re-aiming
// every later start at its branch. It returns info unchanged when nothing is
// stale or the target cannot be read; a dry-run build with no store folds the
// clear locally without a write.
func clearStaleManualSessionTrigger(bp *agentBuildParams, info session.Info) (session.Info, error) {
	if bp == nil || strings.TrimSpace(info.TriggerBeadID) == "" {
		return info, nil
	}
	target := sessionTriggerTargetStore(bp.beadStore, bp.sessionCensusRigStores, info.TriggerBeadStoreRef, bp.cityName)
	if !sessionTriggerStale(target, info) {
		return info, nil
	}
	if bp.beadStore == nil {
		return info.ApplyPatch(sessionTriggerClearPatch(info, "")), nil
	}
	front := sessionFrontDoor(bp.beadStore)
	// The claim stamp is not on Info; read it only now that a clear is due.
	// An unreadable claim defers the whole clear to a later build rather than
	// leaving a claim stamp that may name the bead being dropped.
	currentClaim, err := front.CurrentClaimBeadID(info.ID)
	if err != nil {
		return info, fmt.Errorf("reading current claim: %w", err)
	}
	return front.UpdateMetadataInfo(info, sessionTriggerClearPatch(info, currentClaim))
}
