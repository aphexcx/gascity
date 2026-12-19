package main

import (
	"fmt"
	"io"
	"strings"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/sling"
)

// restampReassignedManualSessionTrigger re-aims a single-session lane at the
// bead that `gc sling --reassign` just routed to it. It acts only on the one
// open session of an agent with max_active_sessions = 1, and only when that
// session is a manual one: pool-managed sessions take their trigger from pool
// dispatch on every tick, and a manual session is exactly the shape nothing
// else re-stamps once its ticket ends. The session's present trigger must be
// empty or stale (sessionTriggerStale); a lane in the middle of a live ticket
// keeps it, and the reason is printed to stderr. The write sets
// gc.trigger_bead_id and gc.trigger_bead_store_ref to the routed bead, drops
// the old fork parent, and clears a claim stamp that named the stale trigger.
// Every failure here is reported and leaves routing itself untouched.
func restampReassignedManualSessionTrigger(opts slingOpts, deps slingDeps, result sling.SlingResult, stdout, stderr io.Writer) {
	if !opts.Reassign || opts.DryRun || opts.IsFormula || deps.Cfg == nil {
		return
	}
	if result.Method != "bead" || result.ContainerType != "" {
		return
	}
	beadID := strings.TrimSpace(result.BeadID)
	target := opts.Target
	if beadID == "" || target.MaxActiveSessions == nil || *target.MaxActiveSessions != 1 {
		return
	}
	cityStore := deps.Store
	if strings.HasPrefix(deps.StoreRef, "rig:") && deps.CityPath != "" {
		// Sessions live in the city's session store even when the routed work
		// belongs to a rig store.
		opened, err := slingOpenCityStore(deps.CityPath)
		if err != nil {
			fmt.Fprintf(stderr, "warning: re-aiming %s at %s: opening city session store: %v\n", target.QualifiedName(), beadID, err) //nolint:errcheck
			return
		}
		cityStore = opened
	}
	sessionStore := cliSessionStore(cityStore, deps.Cfg, deps.CityPath)
	snapshot, err := loadSessionBeadSnapshot(sessionStore)
	if err != nil {
		fmt.Fprintf(stderr, "warning: re-aiming %s at %s: listing sessions: %v\n", target.QualifiedName(), beadID, err) //nolint:errcheck
		return
	}
	var lane []int
	infos := snapshot.OpenInfos()
	for i, info := range infos {
		if !info.Closed && resolvedSessionTemplateInfo(info, deps.Cfg) == target.QualifiedName() {
			lane = append(lane, i)
		}
	}
	if len(lane) != 1 {
		return
	}
	info := infos[lane[0]]
	if !isManualSessionInfoForAgent(info, &target) {
		return
	}
	storeRef := strings.TrimSpace(deps.StoreRef)
	oldTrigger := strings.TrimSpace(info.TriggerBeadID)
	if oldTrigger == beadID && strings.TrimSpace(info.TriggerBeadStoreRef) == storeRef {
		return
	}
	if oldTrigger != "" {
		if !sessionTriggerStale(slingTriggerTargetStore(deps, cityStore, info.TriggerBeadStoreRef, stderr), info) {
			fmt.Fprintf(stderr, "gc sling: session %s still holds trigger %s; not re-aimed at %s\n", info.SessionNameMetadata, oldTrigger, beadID) //nolint:errcheck
			return
		}
	}
	front := sessionFrontDoor(sessionStore)
	currentClaim, err := front.CurrentClaimBeadID(info.ID)
	if err != nil {
		fmt.Fprintf(stderr, "warning: re-aiming session %s at %s: reading current claim: %v\n", info.SessionNameMetadata, beadID, err) //nolint:errcheck
		return
	}
	patch := sessionTriggerClearPatch(info, currentClaim)
	patch[beadmeta.TriggerBeadIDMetadataKey] = beadID
	if storeRef != "" {
		patch[beadmeta.TriggerBeadStoreRefMetadataKey] = storeRef
	}
	if _, err := front.UpdateMetadataInfo(info, patch); err != nil {
		fmt.Fprintf(stderr, "warning: re-aiming session %s at %s: %v\n", info.SessionNameMetadata, beadID, err) //nolint:errcheck
		return
	}
	was := oldTrigger
	if was == "" {
		was = "none"
	}
	fmt.Fprintf(stdout, "Re-aimed session %s at %s (trigger was %s)\n", info.SessionNameMetadata, beadID, was) //nolint:errcheck
}

// slingTriggerTargetStore returns the one store a session's stamped trigger
// ref names. A "rig:<name>" ref reads the routed bead's own store when it is
// that rig, otherwise that rig's store opened from config; every other ref is
// placed by sessionTriggerTargetStore (the city store for the same-store city
// spellings, nothing for the rest). A store it cannot place or open is nil,
// and nil keeps the stamp.
func slingTriggerTargetStore(deps slingDeps, cityStore beads.Store, storeRef string, stderr io.Writer) beads.Store {
	rigName, isRig := strings.CutPrefix(strings.TrimSpace(storeRef), "rig:")
	rigName = strings.TrimSpace(rigName)
	if !isRig || rigName == "" {
		return sessionTriggerTargetStore(cityStore, nil, storeRef, deps.CityName)
	}
	if strings.TrimSpace(deps.StoreRef) == "rig:"+rigName {
		return deps.Store
	}
	rig, found := rigByName(deps.Cfg, rigName)
	if !found || strings.TrimSpace(rig.Path) == "" {
		return nil
	}
	store, err := openAuthoritativeStoreAtForCity(resolveStoreScopeRoot(deps.CityPath, rig.Path), deps.CityPath)
	if err != nil {
		fmt.Fprintf(stderr, "warning: reading trigger store %s: %v\n", storeRef, err) //nolint:errcheck
		return nil
	}
	return store
}
