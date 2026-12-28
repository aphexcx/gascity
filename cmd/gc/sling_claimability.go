package main

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/sling"
)

// slingExitNotClaimable is gc sling's exit code when the route was written but
// no worker will claim the ticket until its cause is cleared: the store's own
// Ready answer leaves it out, somebody else holds it, or the lane cannot start.
// It is distinct from 1 (error), 2 (not slung) and 3 (routed, not yet claimed by
// a lane that can claim it).
const slingExitNotClaimable = 4

// slingNotClaimableLine reads a routed ticket back after the route and, when
// the store's own Ready answer leaves it out, returns the one line that names
// why: the ticket it is blocked by (and what holds that one), or a shipped
// gc.work_outcome left on the open ticket from an earlier round
// (beads.ExplainReadyExclusion), or, with [dispatch] confirm = "on", a parent that
// waits at a gate (slingHeldByParent). A ticket that answer offers can still wait on
// the target itself (slingTargetWillNotServeLine). A ticket with none of these causes
// is never reported, so it is confirmed and woken as any other.
//
// Only a route of the ticket itself is read: a formula launch, a graph
// workflow, a batch expansion and a dry run route something else or nothing.
// Every read of the ticket is an exact-id list read, never Get, so none moves the
// store's .beads/last-touched off the ticket the route just wrote. A ticket the store
// cannot read back is not reported: without positive evidence there is nothing
// to name. Any other read failure is reported on stderr and leaves the sling's
// own result standing.
func slingNotClaimableLine(opts slingOpts, deps slingDeps, result sling.SlingResult, stderr io.Writer) (string, bool) {
	if !slingRoutedTheTicket(opts, result) || deps.Store == nil {
		return "", false
	}
	beadID := strings.TrimSpace(result.BeadID)
	live := beads.HandlesFor(deps.Store).Live
	ticket, err := beads.ReadExactID(live, beadID)
	if errors.Is(err, beads.ErrNotFound) {
		return "", false
	}
	if err == nil {
		var exclusion beads.ReadyExclusion
		var excluded bool
		exclusion, excluded, err = beads.ExplainReadyExclusion(live, ticket)
		if err == nil {
			if excluded {
				return formatSlingNotClaimable(ticket.ID, exclusion), true
			}
			if slingConfirmActive(deps.Cfg) {
				if parent := slingHeldByParent(deps, ticket); parent != "" {
					return fmt.Sprintf("NOT CLAIMABLE: %s is blocked by %s", ticket.ID, parent), true
				}
			}
			return slingTargetWillNotServeLine(opts.Target, deps, ticket, stderr)
		}
	}
	fmt.Fprintf(stderr, "gc sling: routed %s but could not read whether a worker can claim it: %v\n", beadID, err) //nolint:errcheck // best-effort stderr
	return "", false
}

// slingTargetWillNotServeLine names why the target leaves the ticket alone: it is
// assigned to somebody the target does not serve, which the route to a one-session
// lane does not refuse, or the target cannot start. An agent with its own
// sling_query may assign the ticket itself, so its assignee is not judged.
func slingTargetWillNotServeLine(target config.Agent, deps slingDeps, ticket beads.Bead, stderr io.Writer) (string, bool) {
	inProgress := ticket.Status == "in_progress"
	if ticket.Status != "open" && !inProgress {
		return "", false
	}
	template := slingRouteTemplate(deps.Cfg, target)
	named := slingAssignedNamedSession(deps, template, strings.TrimSpace(ticket.Assignee))
	if named == "" && !sling.IsCustomSlingQuery(target) {
		served, err := sling.AssigneeServedByTarget(ticket, target, deps)
		if err != nil {
			fmt.Fprintf(stderr, "gc sling: routed %s but could not read whether %s serves its assignee: %v\n", ticket.ID, target.QualifiedName(), err) //nolint:errcheck // best-effort stderr
			return "", false
		}
		if !served && inProgress {
			// A --reassign refuses a ticket in progress, so it is not named as a cure.
			return fmt.Sprintf("NOT CLAIMABLE: %s is in progress with %q, so %s will not claim it; its holder has to release or close it (gc releases it when the holder's session has ended)",
				ticket.ID, ticket.Assignee, target.QualifiedName()), true
		}
		if !served {
			return fmt.Sprintf("NOT CLAIMABLE: %s is assigned to %q, so %s will not claim it; re-sling with --reassign to release it",
				ticket.ID, ticket.Assignee, target.QualifiedName()), true
		}
	}
	if inProgress {
		return "", false // the target's own session has it, so no start is needed
	}
	return slingCannotStartLine(template, named, deps, ticket, stderr)
}

// slingAssignedNamedSession returns the identity of the template's configured named
// session that assignee names, or "". That session alone serves the ticket, also
// before its first session exists. The controller starts it for its qualified and
// its runtime name, not for the bare name of an imported one.
func slingAssignedNamedSession(deps slingDeps, template config.Agent, assignee string) string {
	spec, ok := findNamedSessionSpecForAssignee(deps.Cfg, deps.CityName, assignee)
	if !ok || namedSessionBackingTemplate(spec) != template.QualifiedName() {
		return ""
	}
	identity := spec.Named.QualifiedName()
	if assignee != identity && assignee != config.NamedSessionRuntimeName(deps.CityName, deps.Cfg.Workspace, identity) {
		return ""
	}
	return identity
}

// stampNotClaimableDispatch writes the gc.dispatch_at / gc.dispatch_by stamp
// that [dispatch] confirm = "on" records after every route, for a NOT
// CLAIMABLE route whose claim wait is skipped: it is still a dispatch.
func stampNotClaimableDispatch(deps slingDeps, result sling.SlingResult, pre slingConfirmPreState) {
	if pre.active {
		stampDispatchMetadata(deps.Store, strings.TrimSpace(result.BeadID), time.Now().UTC())
	}
}

// slingRoutedTheTicket reports whether this sling routed the ticket named by
// result.BeadID itself, the only shape whose claimability is the ticket's.
func slingRoutedTheTicket(opts slingOpts, result sling.SlingResult) bool {
	if opts.IsFormula || result.DryRun || result.WorkflowID != "" {
		return false
	}
	if len(result.Children) > 0 || result.ContainerType != "" {
		return false
	}
	if result.Method == "formula" {
		return false
	}
	return strings.TrimSpace(result.BeadID) != ""
}

// formatSlingNotClaimable renders the NOT CLAIMABLE line for one exclusion.
func formatSlingNotClaimable(id string, exclusion beads.ReadyExclusion) string {
	switch exclusion.Kind {
	case beads.ReadyExclusionShipped:
		return fmt.Sprintf("NOT CLAIMABLE: %s is open but its %s is %s from an earlier round; close it if that work is done, or re-sling with --reassign to have it done again",
			id, beadmeta.WorkOutcomeMetadataKey, beadmeta.WorkOutcomeShipped)
	default:
		return fmt.Sprintf("NOT CLAIMABLE: %s is blocked by %s (%s)", id, exclusion.BlockedBy.ID,
			describeSlingHolder(exclusion.Holder, exclusion.Holder.ID != exclusion.BlockedBy.ID))
	}
}

// describeSlingHolder names the bead that holds a blocked ticket by its state
// and type, and by its id when it is not the blocker already named: "open
// gate wk-gate" for a parent's gate, "open task" for a direct blocker, "closed
// task with gc.work_outcome blocked" for a closed one that failed.
func describeSlingHolder(holder beads.Bead, withID bool) string {
	parts := make([]string, 0, 3)
	if status := strings.TrimSpace(holder.Status); status != "" {
		parts = append(parts, status)
	}
	if typ := strings.TrimSpace(holder.Type); typ != "" {
		parts = append(parts, typ)
	}
	if withID || len(parts) == 0 {
		parts = append(parts, holder.ID)
	}
	desc := strings.Join(parts, " ")
	if holder.Status == "closed" {
		if outcome := beads.ReadinessWorkOutcome(holder.Metadata); outcome != "" {
			desc += " with " + beadmeta.WorkOutcomeMetadataKey + " " + outcome
		}
	}
	return desc
}
