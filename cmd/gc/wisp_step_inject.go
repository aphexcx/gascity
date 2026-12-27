package main

import (
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"reflect"
	"slices"
	"strings"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/extmsg"
)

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
	b, _ := lookupWispStepForInjection(cityPath)
	return b
}

// lookupWispStepForInjection is resolveWispStepForInjection for a caller that
// acts on "no step is active". known is false when a store could not be opened
// or read, and a nil step then says nothing.
func lookupWispStepForInjection(cityPath string) (step *beads.Bead, known bool) {
	effective := cityPath
	if effective == "" {
		effective = strings.TrimSpace(os.Getenv("GC_CITY"))
	}
	store, openErr := openWispStepStore(effective)
	if store == nil {
		return nil, false
	}
	assignees := wispStepAssignees()
	if len(assignees) == 0 {
		return nil, false
	}
	routeCfg, _ := loadCityConfigWithoutBuiltinPackRefresh(effective, io.Discard)
	step, known = lookupActiveWispStep(store, cliGraphStore(store, routeCfg, effective).Store, assignees)
	return step, known && openErr == nil
}

// lookupActiveWispStep is resolveActiveWispStep with its best-effort reads
// watched: known is false when any of them failed.
func lookupActiveWispStep(workStore, graphStore beads.Store, assignees []string) (step *beads.Bead, known bool) {
	work := &watchedReadStore{Store: workStore}
	graph := work
	if graphStore != nil && !oneStore(workStore, graphStore) {
		graph = &watchedReadStore{Store: graphStore}
	}
	step, err := resolveActiveWispStep(work, graph, assignees)
	if err != nil {
		return nil, false
	}
	return step, !work.failed && !graph.failed
}

// watchedReadStore passes reads through and keeps whether one failed. A bead
// that does not exist is an answer, not a failure.
type watchedReadStore struct {
	beads.Store
	failed bool
}

func (s *watchedReadStore) List(query beads.ListQuery) ([]beads.Bead, error) {
	found, err := s.Store.List(query)
	s.failed = s.failed || err != nil
	return found, err
}

func (s *watchedReadStore) Get(id string) (beads.Bead, error) {
	b, err := s.Store.Get(id)
	s.failed = s.failed || (err != nil && !errors.Is(err, beads.ErrNotFound))
	return b, err
}

// openWispStepStore opens the bead store to query for active wisp steps.
// If GC_RIG_ROOT is set it opens that rig's store (where rig-scoped polecat
// work lives); otherwise it opens the city store at cityPath.
// Returns a nil store when none can be opened — callers treat nil as "no store
// available". An error beside a store says that the city's stands in for a rig
// store that could not be opened.
// This is the WORK store and stays unrouted; see resolveActiveWispStep.
func openWispStepStore(cityPath string) (beads.Store, error) {
	var rigErr error
	if rigRoot := strings.TrimSpace(os.Getenv("GC_RIG_ROOT")); rigRoot != "" {
		store, err := openStoreAtForCity(rigRoot, cityPath)
		if err == nil {
			return store, nil
		}
		rigErr = fmt.Errorf("opening rig store %q: %w", rigRoot, err)
	}
	if cityPath == "" {
		return nil, rigErr
	}
	store, err := openCityStoreAt(cityPath)
	if err != nil {
		return nil, errors.Join(rigErr, err)
	}
	return store, rigErr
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
//     gc.routed_to for the agent (routeCandidates) — the state that exists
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
	if workStore == nil || len(assignees) == 0 {
		return nil, nil
	}
	if graphStore == nil {
		graphStore = workStore
	}

	roots, err := listClaimedWork(graphStore, assignees)
	if err != nil {
		return nil, err
	}
	molecule := newestMolecule(roots)
	if molecule == nil {
		// Where one store holds both classes, the listing above has the agent's work
		// beads too. Every prompt waits for this, and each listing is a bd process.
		claimed, claimedErr := roots, error(nil)
		if !oneStore(workStore, graphStore) {
			claimed, claimedErr = listClaimedWork(workStore, assignees)
		}
		claimed = claimed[:min(len(claimed), claimedWorkSample)]
		// No molecule root is assigned to the agent. Attached (v1) formulas
		// leave the root unrouted and stamp molecule_id on the routed source
		// bead, so follow that bridge to the root's active step before the
		// legacy description fallback. Best-effort: a resolution error or no
		// bridge drops to legacy.
		if root := resolveMoleculeRootViaBridge(claimed, workStore, graphStore, assignees); root != nil {
			step, stepErr := resolveInProgressStepChild(graphStore, root.ID)
			if stepErr != nil {
				log.Printf("wisp step inject: error resolving in-progress step for bridged molecule %s: %v", root.ID, stepErr)
				return nil, nil
			}
			if step != nil {
				return step, nil
			}
			return resolveEntryStepChild(graphStore, root.ID)
		}
		// No molecule bridge; fall back to legacy: any in-progress bead with a description.
		return firstDescribedBead(claimed), claimedErr
	}

	// Prefer the in-progress step child (the agent is mid-step).
	step, err := resolveInProgressStepChild(graphStore, molecule.ID)
	if err != nil {
		log.Printf("wisp step inject: error resolving in-progress step children for molecule %s: %v", molecule.ID, err)
		return nil, nil
	}
	if step != nil {
		return step, nil
	}

	// Fall back to the entry step: first open step child.
	log.Printf("wisp step inject: no in-progress step for molecule %s; resolving entry step", molecule.ID)
	return resolveEntryStepChild(graphStore, molecule.ID)
}

// claimedWorkSample is how many of the agent's in-progress beads the bridge and
// the description fallback look at.
const claimedWorkSample = 10

// oneStore reports whether both names stand for the same open store.
func oneStore(a, b beads.Store) bool {
	return reflect.TypeOf(a) == reflect.TypeOf(b) && reflect.TypeOf(a).Comparable() && a == b
}

// listReadable is List for a lookup that can use what was read: a row the store
// could not decode hides neither the others nor the beads found by a later
// listing. watchedReadStore still notes that the read was not whole.
func listReadable(store beads.Store, query beads.ListQuery) ([]beads.Bead, error) {
	found, err := store.List(query)
	if beads.IsPartialResult(err) {
		return found, nil
	}
	return found, err
}

// listClaimedWork lists the agent's in-progress beads of every type, in the
// store's default order. It names no type, although the caller may look for one:
// bd refuses a listing of a type that is not registered with it, as wisp is not,
// and that refusal is not "none found". Nor does it name a limit: the default
// order is (priority ASC, created_at DESC, id ASC), not updated_at DESC, so a cut
// could drop the most recently updated root.
func listClaimedWork(store beads.Store, assignees []string) ([]beads.Bead, error) {
	return listReadable(store, beads.ListQuery{
		Status:     "in_progress",
		Assignees:  assignees,
		TierMode:   beads.TierBoth,
		BDListOnly: true,
	})
}

// newestMolecule returns the agent's molecule root among found: the most recently
// updated one of type molecule, or else of type wisp. It logs that there were
// several. Returns nil when there is none.
func newestMolecule(found []beads.Bead) *beads.Bead {
	for _, molType := range []string{"molecule", "wisp"} {
		var best *beads.Bead
		var ids []string
		for i := range found {
			if found[i].Type != molType {
				continue
			}
			ids = append(ids, found[i].ID)
			if best == nil || found[i].UpdatedAt.After(best.UpdatedAt) {
				best = &found[i]
			}
		}
		if len(ids) > 1 {
			log.Printf("wisp step inject: %d in-progress %s beads found (%s); using most recent", len(ids), molType, strings.Join(ids, ", "))
		}
		if best != nil {
			return best
		}
	}
	return nil
}

// resolveMoleculeRootViaBridge finds the molecule root reachable from an
// attached (v1) source work bead. Attached formulas route only the source bead
// and stamp its molecule_id metadata with the (unrouted, unassigned) molecule
// root, so a listing by assignee never has the root. This bridges from the
// source bead to its root via the molecule_id metadata key, trying the claimed
// (in_progress+assigned) source state first and falling back to the pre-claim
// (open, gc.routed_to) state — see resolveActiveWispStep's doc comment, step 4.
//
// Returns nil on any error or when no bridge bead is found — callers treat nil
// as "no bridge available" and fall through to the legacy path.
//
// The bridge crosses a class boundary: the bead carrying the stamp is work
// class, the root it names is ClassGraph.
func resolveMoleculeRootViaBridge(claimed []beads.Bead, workStore, graphStore beads.Store, assignees []string) *beads.Bead {
	if root := firstMoleculeRootFrom(graphStore, claimed); root != nil {
		return root
	}
	return resolveMoleculeRootViaRoutedBridge(workStore, graphStore, assignees)
}

// resolveMoleculeRootViaRoutedBridge finds the molecule root reachable from a
// source work bead that has been routed but not yet claimed: still
// status=open and unassigned, carrying gc.routed_to for the agent
// (routeCandidates). cliBeadRouter.Route (cmd/gc/cmd_sling.go) stamps gc.routed_to
// alone at sling time, deliberately leaving status and assignee untouched so
// the tier-3 pool query can select on --unassigned — this is the bridge
// source's state at the exact wake (gc prime / nudge) that is supposed to
// carry the agent into the molecule, before any claim has happened.
//
// ListQuery.Metadata is single-valued, so the candidates are tried one at a time.
// Best-effort: a list error for one is skipped, not fatal, so a later one still
// gets a chance.
//
// Returns nil when no routed bridge bead is found for any of them.
func resolveMoleculeRootViaRoutedBridge(workStore, graphStore beads.Store, assignees []string) *beads.Bead {
	for _, identity := range routeCandidates(assignees) {
		results, err := listReadable(workStore, beads.ListQuery{
			Status:     "open",
			Metadata:   map[string]string{beadmeta.RoutedToMetadataKey: identity},
			TierMode:   beads.TierBoth,
			BDListOnly: true,
			Limit:      10,
		})
		if err != nil {
			continue
		}
		if root := firstMoleculeRootFrom(graphStore, results); root != nil {
			return root
		}
	}
	return nil
}

// routeCandidates leaves out those of the agent's identities that no route can
// name, for each costs a listing. A route is the configured name of an agent
// (agentutil.RoutedToIdentity). The alias can be that name. The name of the
// session can be (tmux_alias), and then it is the template's name as well. The id
// of the session cannot.
func routeCandidates(assignees []string) []string {
	alias := strings.TrimSpace(os.Getenv("GC_ALIAS"))
	name := strings.TrimSpace(os.Getenv("GC_SESSION_NAME"))
	id := strings.TrimSpace(os.Getenv("GC_SESSION_ID"))
	template := strings.TrimSpace(os.Getenv("GC_TEMPLATE"))
	return slices.DeleteFunc(slices.Clone(assignees), func(identity string) bool {
		switch identity {
		case alias:
			return false
		case name:
			return template != "" && template != name
		case id:
			return true
		default:
			return false
		}
	})
}

// firstMoleculeRootFrom returns the molecule root reachable via molecule_id
// from the first candidate bead that carries one. Returns nil when no
// candidate carries a resolvable molecule_id.
func firstMoleculeRootFrom(graphStore beads.Store, candidates []beads.Bead) *beads.Bead {
	for i := range candidates {
		rootID := strings.TrimSpace(candidates[i].Metadata[beadmeta.MoleculeIDMetadataKey])
		if rootID == "" {
			continue
		}
		root, err := graphStore.Get(rootID)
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
func resolveInProgressStepChild(store beads.Store, moleculeID string) (*beads.Bead, error) {
	results, err := store.List(beads.ListQuery{
		Status:     "in_progress",
		Type:       "step",
		ParentID:   moleculeID,
		TierMode:   beads.TierBoth,
		BDListOnly: true,
		Limit:      5,
	})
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
func resolveEntryStepChild(store beads.Store, moleculeID string) (*beads.Bead, error) {
	results, err := store.List(beads.ListQuery{
		Status:     "open",
		Type:       "step",
		ParentID:   moleculeID,
		TierMode:   beads.TierBoth,
		BDListOnly: true,
		Limit:      1,
		Sort:       beads.SortCreatedAsc,
	})
	if err != nil {
		return nil, fmt.Errorf("resolving entry step for molecule %s: %w", moleculeID, err)
	}
	if len(results) == 0 {
		return nil, nil
	}
	b := results[0]
	return &b, nil
}

// firstDescribedBead returns the first of the agent's in-progress beads that has
// a non-empty Description. This is the legacy resolution path used when no
// molecule bead is assigned to the agent.
func firstDescribedBead(claimed []beads.Bead) *beads.Bead {
	for i := range claimed {
		if strings.TrimSpace(claimed[i].Description) != "" {
			return &claimed[i]
		}
	}
	return nil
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
