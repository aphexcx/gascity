package main

import (
	"fmt"
	"io"
	"log"
	"os"
	"strings"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/extmsg"
)

type wispStepResolveOptions struct {
	includeRoutedBridge bool
	readOnly            bool
}

// resolveWispStepForInjection resolves the agent's current in-progress formula
// step bead for the hook injection paths, or nil when none is found or any
// lookup fails. Designed for best-effort use — callers must never fail hard on
// a nil return. The once-per-step wrappers in wisp_step_inject_once.go decide
// between the full reminder (formatWispStepReminder) and the pointer.
//
// Store priority: if GC_RIG_ROOT is set the rig store is queried (where
// rig-scoped polecat work beads live), otherwise the city store at cityPath.
// When cityPath is empty the function falls back to GC_CITY from the env.
func resolveWispStepForInjection(cityPath string) *beads.Bead {
	return resolveWispStepForInjectionWithOptions(cityPath, nil, nil, wispStepResolveOptions{
		includeRoutedBridge: true,
		readOnly:            false,
	})
}

// resolveWispStepForPromptWithStore resolves the active formula step for the
// per-prompt UserPromptSubmit hook, reusing an already-opened city store and
// config when GC_RIG_ROOT is unset, reading in strict read-only mode, and
// skipping the pre-claim open gc.routed_to table scan (which belongs to
// SessionStart / gc prime --hook).
func resolveWispStepForPromptWithStore(cityPath string, cityStore beads.Store, routeCfg *config.City) *beads.Bead {
	return resolveWispStepForInjectionWithOptions(cityPath, cityStore, routeCfg, wispStepResolveOptions{
		includeRoutedBridge: false,
		readOnly:            true,
	})
}

func resolveWispStepForInjectionWithOptions(cityPath string, cityStore beads.Store, routeCfg *config.City, opts wispStepResolveOptions) *beads.Bead {
	effective := cityPath
	if effective == "" {
		effective = strings.TrimSpace(os.Getenv("GC_CITY"))
	}
	assignees := wispStepAssignees()
	if len(assignees) == 0 {
		return nil
	}
	if routeCfg == nil && effective != "" {
		routeCfg, _ = loadCityConfigWithoutBuiltinPackRefresh(effective, io.Discard)
	}
	store, owned := openWispStepStoreWithReuse(effective, cityStore, routeCfg)
	if store == nil {
		return nil
	}
	if owned {
		defer closeBeadStoreHandle(store) //nolint:errcheck // best-effort
	}
	b, err := resolveActiveWispStepWithOptions(store, cliGraphStore(store, routeCfg, effective).Store, assignees, opts)
	if err != nil || b == nil {
		return nil
	}
	return b
}

func openWispStepStoreWithReuse(cityPath string, cityStore beads.Store, cfg *config.City) (beads.Store, bool) {
	if rigRoot := strings.TrimSpace(os.Getenv("GC_RIG_ROOT")); rigRoot != "" {
		store, err := openStoreAtForCityWithConfig(rigRoot, cityPath, cfg)
		if err == nil {
			return store, true
		}
	}
	if cityStore != nil {
		return cityStore, false
	}
	if cityPath == "" {
		return nil, false
	}
	store, err := openCityStoreAtWithConfig(cityPath, cfg)
	if err != nil {
		return nil, false
	}
	return store, true
}

// wispStepAssignees returns the deduped set of identity strings to match
// against bead assignees. Uses GC_ALIAS (primary), GC_SESSION_NAME, and
// GC_SESSION_ID in that priority order.
func wispStepAssignees() []string {
	seen := make(map[string]bool)
	var out []string
	add := func(v string) {
		v = strings.TrimSpace(v)
		if v != "" && !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	add(os.Getenv("GC_ALIAS"))
	add(os.Getenv("GC_SESSION_NAME"))
	add(os.Getenv("GC_SESSION_ID"))
	return out
}

// resolveActiveWispStep returns the agent's current formula step bead.
//
// Resolution order:
//  1. Find the agent's in-progress molecule bead (type=molecule or type=wisp).
//  2. Find that molecule's in-progress type=step child — the current step.
//  3. If no in-progress step child exists, fall back to the entry step: the
//     first open type=step child (deterministic formula start position).
//  4. If no molecule bead is assigned to the agent, follow the molecule_id
//     bridge: an attached (v1) formula routes only the source work bead and
//     stamps its molecule_id with the (unrouted, unassigned) root, so resolve
//     the root's active step through that bridge. Two bridge sources are
//     tried, claimed state first: (a) the source bead is already
//     in_progress+assigned — the state that exists once the agent has claimed
//     it; (b) the source bead is still open+unassigned but carries
//     gc.routed_to for one of the agent's identities — the state that exists
//     at the exact wake (gc prime / nudge) the bridge is meant to serve,
//     before any claim has happened. Trying (a) first prefers an
//     already-claimed molecule over a merely-routed one when both exist.
//  5. If no molecule_id bridge exists either, fall back to any in-progress bead
//     with a non-empty Description (legacy behavior for agents not running a
//     formula).
//
// Returns nil, nil when no bead can be resolved. Never returns an error for
// not-found conditions — callers treat nil as "nothing to inject".
//
// Both stores, because the resolution spans two classes: roots and type=step
// children are ClassGraph, the assignee-owned beads it starts from are work.
func resolveActiveWispStep(workStore, graphStore beads.Store, assignees []string) (*beads.Bead, error) {
	return resolveActiveWispStepWithOptions(workStore, graphStore, assignees, wispStepResolveOptions{
		includeRoutedBridge: true,
		readOnly:            false,
	})
}

func listWispStepBeads(store beads.Store, query beads.ListQuery, readOnly bool) ([]beads.Bead, error) {
	if readOnly {
		return beads.ListReadOnly(store, query)
	}
	return store.List(query)
}

func getWispStepBead(store beads.Store, id string, readOnly bool) (beads.Bead, error) {
	if readOnly {
		return beads.GetReadOnly(store, id)
	}
	return store.Get(id)
}

func resolveActiveWispStepWithOptions(workStore, graphStore beads.Store, assignees []string, opts wispStepResolveOptions) (*beads.Bead, error) {
	if workStore == nil || len(assignees) == 0 {
		return nil, nil
	}
	if graphStore == nil {
		graphStore = workStore
	}

	// Fast single-query path when work and graph live on the same store: one
	// in_progress list answers molecule, wisp, claimed molecule_id bridge, and
	// legacy description fallback without issuing four separate type-filtered
	// pairs (and avoids `bd list --type=wisp`, which bd 1.3.1 rejects).
	if graphStore == workStore {
		inProgress, err := listWispStepBeads(workStore, beads.ListQuery{
			Status:           "in_progress",
			Assignees:        assignees,
			TierMode:         beads.TierBoth,
			SkipDependencies: true,
		}, opts.readOnly)
		if err != nil {
			return nil, fmt.Errorf("listing in-progress work beads: %w", err)
		}
		if molecule := selectActiveMoleculeFromBeads(inProgress); molecule != nil {
			return resolveMoleculeActiveStep(graphStore, molecule.ID, opts.readOnly)
		}
		if root := firstMoleculeRootFrom(graphStore, inProgress, opts.readOnly); root != nil {
			return resolveMoleculeActiveStep(graphStore, root.ID, opts.readOnly)
		}
		if opts.includeRoutedBridge {
			if root := resolveMoleculeRootViaRoutedBridge(workStore, graphStore, assignees, opts.readOnly); root != nil {
				return resolveMoleculeActiveStep(graphStore, root.ID, opts.readOnly)
			}
		}
		for i := range inProgress {
			if strings.TrimSpace(inProgress[i].Description) != "" {
				b := inProgress[i]
				return &b, nil
			}
		}
		return nil, nil
	}

	molecule, err := resolveActiveMolecule(graphStore, assignees, opts.readOnly)
	if err != nil {
		return nil, err
	}
	if molecule == nil {
		if root := resolveMoleculeRootViaBridge(workStore, graphStore, assignees, opts); root != nil {
			return resolveMoleculeActiveStep(graphStore, root.ID, opts.readOnly)
		}
		return resolveBeadWithDescription(workStore, assignees, opts.readOnly)
	}
	return resolveMoleculeActiveStep(graphStore, molecule.ID, opts.readOnly)
}

func resolveMoleculeActiveStep(graphStore beads.Store, moleculeID string, readOnly bool) (*beads.Bead, error) {
	step, err := resolveInProgressStepChild(graphStore, moleculeID, readOnly)
	if err != nil {
		log.Printf("wisp step inject: error resolving in-progress step children for molecule %s: %v", moleculeID, err)
		return nil, nil
	}
	if step != nil {
		return step, nil
	}
	log.Printf("wisp step inject: no in-progress step for molecule %s; resolving entry step", moleculeID)
	return resolveEntryStepChild(graphStore, moleculeID, readOnly)
}

func selectActiveMoleculeFromBeads(inProgress []beads.Bead) *beads.Bead {
	for _, molType := range []string{"molecule", "wisp"} {
		var matches []beads.Bead
		for _, b := range inProgress {
			if b.Type == molType {
				matches = append(matches, b)
			}
		}
		if len(matches) == 0 {
			continue
		}
		if len(matches) > 1 {
			ids := make([]string, len(matches))
			for i, r := range matches {
				ids[i] = r.ID
			}
			log.Printf("wisp step inject: %d in-progress %s beads found (%s); using most recent", len(matches), molType, strings.Join(ids, ", "))
		}
		best := matches[0]
		for _, r := range matches[1:] {
			if r.UpdatedAt.After(best.UpdatedAt) {
				best = r
			}
		}
		return &best
	}
	return nil
}

// resolveActiveMolecule returns the agent's in-progress molecule bead.
// When multiple molecules are found, the most recently updated one is returned
// and the ambiguity is logged. Returns nil, nil when none is found.
func resolveActiveMolecule(store beads.Store, assignees []string, readOnly bool) (*beads.Bead, error) {
	results, err := listWispStepBeads(store, beads.ListQuery{
		Status:           "in_progress",
		Assignees:        assignees,
		TierMode:         beads.TierBoth,
		SkipDependencies: true,
	}, readOnly)
	if err != nil {
		return nil, fmt.Errorf("listing in-progress molecule beads: %w", err)
	}
	return selectActiveMoleculeFromBeads(results), nil
}

// resolveMoleculeRootViaBridge finds the molecule root reachable from an
// attached (v1) source work bead. Attached formulas route only the source bead
// and stamp its molecule_id metadata with the (unrouted, unassigned) molecule
// root, so resolveActiveMolecule — which filters molecule roots by assignee —
// never matches. This bridges from the source bead to its root via the
// molecule_id metadata key, trying the claimed (in_progress+assigned) source
// state first and falling back to the pre-claim (open, gc.routed_to) state —
// see resolveActiveWispStep's doc comment, step 4.
//
// Returns nil on any error or when no bridge bead is found — callers treat nil
// as "no bridge available" and fall through to the legacy path.
//
// The bridge crosses a class boundary: the bead carrying the stamp is work
// class, the root it names is ClassGraph.
func resolveMoleculeRootViaBridge(workStore, graphStore beads.Store, assignees []string, opts wispStepResolveOptions) *beads.Bead {
	results, err := listWispStepBeads(workStore, beads.ListQuery{
		Status:           "in_progress",
		Assignees:        assignees,
		TierMode:         beads.TierBoth,
		Limit:            10,
		SkipDependencies: true,
	}, opts.readOnly)
	if err == nil {
		if root := firstMoleculeRootFrom(graphStore, results, opts.readOnly); root != nil {
			return root
		}
	}
	if !opts.includeRoutedBridge {
		return nil
	}
	return resolveMoleculeRootViaRoutedBridge(workStore, graphStore, assignees, opts.readOnly)
}

func resolveMoleculeRootViaRoutedBridge(workStore, graphStore beads.Store, assignees []string, readOnly bool) *beads.Bead {
	for _, identity := range assignees {
		results, err := listWispStepBeads(workStore, beads.ListQuery{
			Status:   "open",
			Metadata: map[string]string{beadmeta.RoutedToMetadataKey: identity},
			TierMode: beads.TierBoth,
			Limit:    10,
		}, readOnly)
		if err != nil {
			continue
		}
		if root := firstMoleculeRootFrom(graphStore, results, readOnly); root != nil {
			return root
		}
	}
	return nil
}

// firstMoleculeRootFrom returns the molecule root reachable via molecule_id
// from the first candidate bead that carries one. Returns nil when no
// candidate carries a resolvable molecule_id.
func firstMoleculeRootFrom(graphStore beads.Store, candidates []beads.Bead, readOnly bool) *beads.Bead {
	for i := range candidates {
		rootID := strings.TrimSpace(candidates[i].Metadata[beadmeta.MoleculeIDMetadataKey])
		if rootID == "" {
			continue
		}
		root, err := getWispStepBead(graphStore, rootID, readOnly)
		if err != nil {
			log.Printf("wisp step inject: molecule_id %q on bead %s did not resolve: %v", rootID, candidates[i].ID, err)
			continue
		}
		return &root
	}
	return nil
}

// resolveInProgressStepChild returns the in-progress type=step child of moleculeID.
// When multiple are found, the most recently updated one is returned.
func resolveInProgressStepChild(store beads.Store, moleculeID string, readOnly bool) (*beads.Bead, error) {
	results, err := listWispStepBeads(store, beads.ListQuery{
		Status:   "in_progress",
		Type:     "step",
		ParentID: moleculeID,
		TierMode: beads.TierBoth,
		Limit:    5,
	}, readOnly)
	if err != nil {
		return nil, err
	}
	if len(results) == 0 {
		return nil, nil
	}
	if len(results) > 1 {
		ids := make([]string, len(results))
		for i, r := range results {
			ids[i] = r.ID
		}
		log.Printf("wisp step inject: %d in-progress steps for molecule %s (%s); using most recent", len(results), moleculeID, strings.Join(ids, ", "))
	}
	best := results[0]
	for _, r := range results[1:] {
		if r.UpdatedAt.After(best.UpdatedAt) {
			best = r
		}
	}
	return &best, nil
}

// resolveEntryStepChild returns the first open type=step child of moleculeID.
// This is the deterministic fallback when no step is in-progress: the formula's
// entry position — where execution should (re)start.
func resolveEntryStepChild(store beads.Store, moleculeID string, readOnly bool) (*beads.Bead, error) {
	results, err := listWispStepBeads(store, beads.ListQuery{
		Status:   "open",
		Type:     "step",
		ParentID: moleculeID,
		TierMode: beads.TierBoth,
		Limit:    1,
		Sort:     beads.SortCreatedAsc,
	}, readOnly)
	if err != nil {
		return nil, fmt.Errorf("resolving entry step for molecule %s: %w", moleculeID, err)
	}
	if len(results) == 0 {
		return nil, nil
	}
	b := results[0]
	return &b, nil
}

// resolveBeadWithDescription returns the first in-progress bead assigned to any
// of the given identities that has a non-empty Description. This is the legacy
// resolution path used when no molecule bead is assigned to the agent.
func resolveBeadWithDescription(store beads.Store, assignees []string, readOnly bool) (*beads.Bead, error) {
	results, err := listWispStepBeads(store, beads.ListQuery{
		Status:           "in_progress",
		Assignees:        assignees,
		TierMode:         beads.TierBoth,
		Limit:            10,
		SkipDependencies: true,
	}, readOnly)
	if err != nil {
		return nil, err
	}
	for i := range results {
		if strings.TrimSpace(results[i].Description) != "" {
			b := results[i]
			return &b, nil
		}
	}
	return nil, nil
}

// formatWispStepReminder formats a formula step bead as a <system-reminder>
// block for injection into agent context.
func formatWispStepReminder(b *beads.Bead) string {
	title := extmsg.SanitizeForSystemReminder(strings.TrimSpace(b.Title))
	desc := extmsg.SanitizeForSystemReminder(strings.TrimSpace(b.Description))
	return fmt.Sprintf(
		"<system-reminder>\nYour current active work assignment:\n\n## %s (%s)\n\n%s\n</system-reminder>\n",
		title, b.ID, desc,
	)
}
