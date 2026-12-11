package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gastownhall/gascity/internal/agentutil"
	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/fsys"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/sling"
	"github.com/gastownhall/gascity/internal/suspensionstate"
)

const dispatchByMetadataKey = beadmeta.DispatchByMetadataKey

// slingConfirmFlags holds the active CLI --wait / --no-wait overrides for a
// single gc sling invocation without changing the signatures of cmdSling,
// doSling, or internal/sling.
type slingConfirmFlags struct {
	wait   bool
	noWait bool
}

var (
	slingConfirmFlagsMu     sync.Mutex
	activeSlingConfirmFlags slingConfirmFlags
)

func setSlingConfirmFlags(waitFlag, noWait bool) func() {
	slingConfirmFlagsMu.Lock()
	prev := activeSlingConfirmFlags
	activeSlingConfirmFlags = slingConfirmFlags{wait: waitFlag, noWait: noWait}
	slingConfirmFlagsMu.Unlock()
	return func() {
		slingConfirmFlagsMu.Lock()
		activeSlingConfirmFlags = prev
		slingConfirmFlagsMu.Unlock()
	}
}

func currentSlingConfirmFlags() slingConfirmFlags {
	slingConfirmFlagsMu.Lock()
	defer slingConfirmFlagsMu.Unlock()
	return activeSlingConfirmFlags
}

// slingJSONClaim is the additive "claim" object included on gc sling --json
// output when [dispatch] confirm = "on". Every existing slingJSONResult field
// retains its prior meaning; when [dispatch] confirm is off, Claim is nil and
// omitted so JSON output stays byte-identical.
type slingJSONClaim struct {
	State      string `json:"state"`
	Session    string `json:"session,omitempty"`
	AfterS     int64  `json:"after_s"`
	Reason     string `json:"reason"`
	Action     string `json:"action,omitempty"`
	Behind     string `json:"behind,omitempty"`
	Group      string `json:"group,omitempty"`
	PickedLine string `json:"picked_line,omitempty"`
}

func slingJSONClaimFromExplanation(exp dispatchExplanation) *slingJSONClaim {
	state := "not_claimed"
	switch exp.Reason {
	case dispatchReasonClaimed:
		state = "claimed"
	case dispatchReasonLaneHeld, dispatchReasonLaneBusy, dispatchReasonPoolFull:
		state = "queued"
	case dispatchReasonNotReady, dispatchReasonAssigned:
		state = "not_slung"
	case dispatchReasonAlreadyRouted:
		state = "already_routed"
	case dispatchReasonGroupPicked:
		state = "picked"
	}
	return &slingJSONClaim{
		State:   state,
		Session: exp.SessionID,
		AfterS:  exp.AgeSeconds,
		Reason:  string(exp.Reason),
		Action:  exp.Action,
		Behind:  exp.Behind,
	}
}

// slingConfirmPreState captures the read-only pre-route inspection for a sling
// running under [dispatch] confirm = "on".
type slingConfirmPreState struct {
	active          bool
	waitFlag        bool
	noWait          bool
	alreadyRouted   bool
	assigneeCleared bool
	wasAsleep       bool
	target          string
	beadID          string
}

func slingConfirmActive(cfg *config.City) bool {
	return cfg != nil && cfg.Dispatch.ConfirmEnabled()
}

func slingConfirmCanonicalTarget(cfg *config.City, target config.Agent) string {
	route := strings.TrimSpace(agentutil.RoutedToIdentity(&target))
	if cfg != nil && route != "" {
		if norm := strings.TrimSpace(agentutil.NormalizePoolRouteTarget(cfg, route)); norm != "" {
			return norm
		}
	}
	if route != "" {
		return route
	}
	return strings.TrimSpace(target.QualifiedName())
}

func emitSlingNotSlungRefusal(
	exp dispatchExplanation,
	jsonOutput bool,
	humanStdout, jsonStdout, stderr io.Writer,
) int {
	if jsonOutput {
		code := string(exp.Reason)
		if code == "" {
			code = "not_slung"
		}
		return writeJSONError(jsonStdout, stderr, code, exp.Line, 2)
	}
	fmt.Fprintln(humanStdout, exp.Line) //nolint:errcheck // best-effort stdout
	return 2
}

func slingBaseDomainWouldRefuse(opts slingOpts, deps slingDeps, bead beads.Bead, now time.Time) bool {
	if opts.ScopeKind != "" && !opts.IsFormula && opts.OnFormula == "" &&
		(opts.NoFormula || opts.Target.EffectiveDefaultSlingFormula() == "") {
		return true
	}
	if deps.Store == nil {
		return true
	}
	if !opts.Force && sling.CrossRigRouteError(bead.ID, opts.Target, deps.Cfg) != nil {
		return true
	}
	if sling.DetectCycle(bead.ID, deps.Store) != nil {
		return true
	}
	if opts.Reassign && bead.Status == "deferred" && bead.DeferUntil != nil && now.Before(*bead.DeferUntil) {
		return true
	}
	return false
}

func listSlingConfirmConvoyChildren(querier BeadQuerier, store beads.Store, convoyID string) []beads.Bead {
	if cq, ok := querier.(BeadChildQuerier); ok && cq != nil {
		if children, err := cq.List(beads.ListQuery{ParentID: convoyID, IncludeClosed: false}); err == nil {
			return children
		}
	}
	if store != nil {
		if children, err := store.List(beads.ListQuery{ParentID: convoyID, IncludeClosed: false}); err == nil {
			return children
		}
	}
	return nil
}

// slingConfirmPreRoute inspects the bead and target lane through explainDispatch
// before routing when [dispatch] confirm = "on". When the ticket is not ready
// (blocked/deferred/hold-labeled without --force) or already assigned to a
// holder (without --reassign), it writes nothing (no route, convoy, or stamp),
// prints explain's "not slung" line (or JSON error), and stops the sling with exit 2.
func slingConfirmPreRoute(
	opts slingOpts,
	deps slingDeps,
	querier BeadQuerier,
	jsonOutput bool,
	humanStdout, jsonStdout, stderr io.Writer,
) (slingConfirmPreState, int, bool) {
	if !slingConfirmActive(deps.Cfg) || opts.DryRun {
		return slingConfirmPreState{}, 0, false
	}
	flags := currentSlingConfirmFlags()
	if opts.IsFormula {
		if flags.wait {
			refusal := dispatchExplanation{
				BeadID:   strings.TrimSpace(opts.BeadOrFormula),
				Target:   slingConfirmCanonicalTarget(deps.Cfg, opts.Target),
				Reason:   dispatchReasonNotReady,
				Line:     fmt.Sprintf("not slung: --wait is not supported with --formula %s; use --no-wait or sling the materialized bead", strings.TrimSpace(opts.BeadOrFormula)),
				ExitCode: 2,
			}
			return slingConfirmPreState{}, emitSlingNotSlungRefusal(refusal, jsonOutput, humanStdout, jsonStdout, stderr), true
		}
		return slingConfirmPreState{}, 0, false
	}
	beadID := strings.TrimSpace(opts.BeadOrFormula)
	if beadID == "" {
		return slingConfirmPreState{}, 0, false
	}
	bead, ok := readSlingConfirmBead(querier, deps.Store, beadID)
	if !ok {
		// Let internal/sling produce its normal missing-bead or validation error.
		return slingConfirmPreState{}, 0, false
	}

	target := slingConfirmCanonicalTarget(deps.Cfg, opts.Target)
	sessStore, closeSess := slingConfirmSessionStore(deps)
	defer closeSess()

	now := time.Now().UTC()
	var rigStores map[string]beads.Store
	if rigName, rigStore, ok := slingConfirmRigScope(deps); ok {
		rigStores = map[string]beads.Store{rigName: rigStore}
	}
	sessions, sessionOwners, _, _ := collectDispatchSessions(sessStore, slingConfirmFallbackSessionStores(deps, sessStore))

	if bead.Type == "epic" {
		// Let internal/sling emit its normal epic refusal.
		return slingConfirmPreState{}, 0, false
	}
	if bead.Type == "convoy" {
		// Apply hold/readiness/assignment checks to every open child before
		// convoy expansion routes anything.
		children := listSlingConfirmConvoyChildren(querier, deps.Store, bead.ID)
		for _, child := range children {
			if child.Status == "closed" {
				continue
			}
			if slingBaseDomainWouldRefuse(opts, deps, child, now) {
				return slingConfirmPreState{}, 0, false
			}
			childExp := explainDispatch(dispatchExplainInput{
				Bead:           child,
				Now:            now,
				Cfg:            deps.Cfg,
				CityPath:       deps.CityPath,
				SessionStore:   sessStore,
				SessionStores:  sessionOwners,
				WorkStore:      deps.Store,
				RigStores:      rigStores,
				Sessions:       sessions,
				TargetOverride: target,
				Force:          opts.Force,
				Reassign:       opts.Reassign,
			})
			if (childExp.Reason == dispatchReasonNotReady && !opts.Force) ||
				(childExp.Reason == dispatchReasonAssigned && !opts.Reassign) {
				return slingConfirmPreState{}, emitSlingNotSlungRefusal(childExp, jsonOutput, humanStdout, jsonStdout, stderr), true
			}
		}
		return slingConfirmPreState{}, 0, false
	}

	if slingBaseDomainWouldRefuse(opts, deps, bead, now) {
		return slingConfirmPreState{}, 0, false
	}

	preExp := explainDispatch(dispatchExplainInput{
		Bead:           bead,
		Now:            now,
		Cfg:            deps.Cfg,
		CityPath:       deps.CityPath,
		SessionStore:   sessStore,
		SessionStores:  sessionOwners,
		WorkStore:      deps.Store,
		RigStores:      rigStores,
		Sessions:       sessions,
		TargetOverride: target,
		Force:          opts.Force,
		Reassign:       opts.Reassign,
	})

	if (preExp.Reason == dispatchReasonNotReady && !opts.Force) ||
		(preExp.Reason == dispatchReasonAssigned && !opts.Reassign) {
		return slingConfirmPreState{}, emitSlingNotSlungRefusal(preExp, jsonOutput, humanStdout, jsonStdout, stderr), true
	}

	return slingConfirmPreState{
		active:          true,
		waitFlag:        flags.wait,
		noWait:          flags.noWait,
		alreadyRouted:   strings.TrimSpace(bead.Metadata[beadmeta.RoutedToMetadataKey]) == target,
		assigneeCleared: opts.Reassign && strings.TrimSpace(bead.Assignee) != "",
		wasAsleep:       preExp.Reason == dispatchReasonLaneAsleep,
		target:          target,
		beadID:          bead.ID,
	}, 0, false
}

// slingConfirmAfterRoute stamps gc.dispatch_at/gc.dispatch_by from the command
// layer, requests a narrow wake when the target lane is asleep with no hold,
// waits up to [dispatch] claim_bound for a live claim (unless --no-wait or
// inside a workflow step), prints one true line (or JSON with claim), and
// returns exit 0 (claimed or --no-wait routed) or exit 3 (routed, not claimed).
func slingConfirmAfterRoute(
	opts slingOpts,
	deps slingDeps,
	result sling.SlingResult,
	pre slingConfirmPreState,
	jsonOutput bool,
	dashboardURL string,
	humanStdout, jsonStdout, stderr io.Writer,
) (int, bool) {
	groupCtx := consumeSlingGroupResolution()
	if !pre.active {
		if !groupCtx.active || result.DryRun || len(result.Children) > 0 || result.WorkflowID != "" {
			return 0, false
		}
		if groupCtx.result.AllBusy {
			if jsonOutput {
				payload := slingJSONFromResult(result)
				payload.DashboardURL = dashboardURL
				payload.Queued = true
				queuedExp := groupAllBusyExplanation(result.BeadID, result.Target, time.Now().UTC(), groupCtx.result)
				payload.Claim = slingJSONClaimFromExplanation(queuedExp)
				payload.Claim.Group = groupCtx.result.GroupName
				payload.Claim.PickedLine = groupCtx.result.Line
				if err := writeCLIJSONLine(jsonStdout, payload); err != nil {
					fmt.Fprintf(stderr, "gc sling: %v\n", err) //nolint:errcheck // best-effort stderr
					return 1, true
				}
			} else {
				fmt.Fprintln(humanStdout, groupCtx.result.Line) //nolint:errcheck // best-effort stdout
			}
			if currentSlingConfirmFlags().noWait {
				return 0, true
			}
			return 3, true
		}
		if !jsonOutput {
			fmt.Fprintln(humanStdout, groupCtx.result.Line) //nolint:errcheck // best-effort stdout
		}
		return 0, false
	}
	if result.DryRun || len(result.Children) > 0 || result.WorkflowID != "" {
		if !jsonOutput && !result.DryRun && len(result.Children) == 0 {
			printSlingResult(result, humanStdout, stderr)
		}
		return 0, false
	}

	beadID := strings.TrimSpace(result.BeadID)
	if beadID == "" {
		beadID = pre.beadID
	}
	target := pre.target
	if target == "" {
		target = slingConfirmCanonicalTarget(deps.Cfg, opts.Target)
	}
	if target == "" {
		target = strings.TrimSpace(result.Target)
	}

	dispatchedAt := time.Now().UTC()
	if !result.Idempotent {
		if err := stampDispatchMetadata(deps.Store, beadID, dispatchedAt); err != nil {
			fmt.Fprintf(stderr, "gc sling: warning: stamping dispatch metadata on %s: %v\n", beadID, err) //nolint:errcheck // best-effort stderr
		}
	}

	sessStore, closeSess := slingConfirmSessionStore(deps)
	defer closeSess()

	pokeErr := slingNotifierPokeErr(deps.Notify)
	noWaitEffective := pre.noWait || (!pre.waitFlag && isSlingInsideWorkflowStep(deps, sessStore))

	wakeRequested := false
	var rigStores map[string]beads.Store
	if rigName, rigStore, ok := slingConfirmRigScope(deps); ok {
		rigStores = map[string]beads.Store{rigName: rigStore}
	}
	fallbackSessStores := slingConfirmFallbackSessionStores(deps, sessStore)
	readExplain := func(now time.Time, alreadyRouted bool, poke error) (dispatchExplanation, beads.Bead, error) {
		b, readErr := readSlingConfirmBeadLive(deps.Store, beadID)
		if readErr != nil {
			if poke != nil {
				return dispatchExplanation{
					BeadID:   beadID,
					Target:   target,
					Reason:   dispatchReasonControllerUnreachable,
					Line:     fmt.Sprintf("routed; the controller did not answer the poke: %v (bead %s read error: %v)", poke, beadID, readErr),
					ExitCode: 3,
					Action:   "check controller",
				}, beads.Bead{}, readErr
			}
			return dispatchExplanation{
				BeadID:   beadID,
				Target:   target,
				Reason:   dispatchReason("store_read_error"),
				Line:     fmt.Sprintf("not claimed: %s routed to %s, but reading claim state failed: %v", beadID, target, readErr),
				ExitCode: 3,
				Action:   "inspect bead store",
			}, beads.Bead{}, readErr
		}
		sessions, sessionOwners, _, _ := collectDispatchSessions(sessStore, fallbackSessStores)
		exp := explainDispatch(dispatchExplainInput{
			Bead:            b,
			Now:             now,
			Cfg:             deps.Cfg,
			CityPath:        deps.CityPath,
			SessionStore:    sessStore,
			SessionStores:   sessionOwners,
			WorkStore:       deps.Store,
			RigStores:       rigStores,
			Sessions:        sessions,
			ClaimCache:      make(map[string]dispatchCachedClaim),
			TargetOverride:  target,
			Force:           true, // already routed
			Reassign:        true, // already routed
			PokeErr:         poke,
			AlreadyRouted:   alreadyRouted,
			AssigneeCleared: pre.assigneeCleared,
			WakeRequested:   wakeRequested,
		})
		return exp, b, nil
	}

	emit := func(exp dispatchExplanation, exitCode int) int {
		if jsonOutput {
			payload := slingJSONFromResult(result)
			payload.DashboardURL = dashboardURL
			payload.Queued = exp.Queued
			payload.Claim = slingJSONClaimFromExplanation(exp)
			if groupCtx.active && payload.Claim != nil {
				payload.Claim.Group = groupCtx.result.GroupName
				payload.Claim.PickedLine = groupCtx.result.Line
			}
			if err := writeCLIJSONLine(jsonStdout, payload); err != nil {
				fmt.Fprintf(stderr, "gc sling: %v\n", err) //nolint:errcheck // best-effort stderr
				return 1
			}
			return exitCode
		}
		fmt.Fprintln(humanStdout, exp.Line) //nolint:errcheck // best-effort stdout
		return exitCode
	}

	tryRequestWake := func(exp dispatchExplanation) bool {
		if exp.Reason != dispatchReasonLaneAsleep || exp.SessionID == "" {
			return false
		}
		var fallbacks []beads.Store
		if len(fallbackSessStores) > 0 {
			keys := make([]string, 0, len(fallbackSessStores))
			for k := range fallbackSessStores {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				fallbacks = append(fallbacks, fallbackSessStores[k])
			}
		}
		binding, err := resolveBoundDispatchScope(dispatchScopeRequest{
			TargetCityPath: deps.CityPath,
			Cfg:            deps.Cfg,
			SessionStore:   sessStore,
			FallbackStores: fallbacks,
			WakeSessionID:  exp.SessionID,
		})
		if err != nil || !binding.HasWakeSession || binding.WakeStore == nil {
			return false
		}
		wakeRes, err := sessionpkg.NewStore(beads.SessionStore{Store: binding.WakeStore}).RequestWakeOnly(exp.SessionID, dispatchedAt)
		if err != nil {
			fmt.Fprintf(stderr, "gc sling: warning: requesting wake for session %s (bead %s): %v\n", exp.SessionID, beadID, err) //nolint:errcheck // best-effort stderr
			return false
		}
		if wakeRes.Recorded || wakeRes.AlreadyRequested {
			wakeRequested = true
		}
		return wakeRes.Recorded
	}

	if pokeErr != nil {
		// Persist durable wake intent even when the controller IPC poke failed
		// so the controller consumes the wake once it recovers.
		if preWakeExp, _, rErr := readExplain(dispatchedAt, false, nil); rErr == nil {
			tryRequestWake(preWakeExp)
		}
		if groupCtx.active && !jsonOutput {
			fmt.Fprintln(humanStdout, groupCtx.result.Line) //nolint:errcheck // best-effort stdout
		}
		exp, _, _ := readExplain(dispatchedAt, false, pokeErr)
		if noWaitEffective {
			return emit(exp, 0), true
		}
		return emit(exp, 3), true
	}

	if groupCtx.active {
		if groupCtx.result.AllBusy {
			if postExp, _, postReadErr := readExplain(dispatchedAt, pre.alreadyRouted, nil); postReadErr == nil {
				if postExp.Reason == dispatchReasonClaimed {
					return emit(postExp, 0), true
				}
				if postExp.Reason == dispatchReasonLaneAsleep && postExp.SessionID != "" {
					recorded := tryRequestWake(postExp)
					if recorded && !opts.SkipPoke && deps.Notify != nil {
						deps.Notify.PokeController(deps.CityPath)
					}
				}
			}
			queuedExp := groupAllBusyExplanation(beadID, target, dispatchedAt, groupCtx.result)
			if noWaitEffective {
				return emit(queuedExp, 0), true
			}
			return emit(queuedExp, 3), true
		}
		if !jsonOutput {
			fmt.Fprintln(humanStdout, groupCtx.result.Line) //nolint:errcheck // best-effort stdout
		}
	}

	// Inspect the lane state after routing to decide whether to request a wake.
	postExp, postBead, postReadErr := readExplain(dispatchedAt, false, nil)
	wasAsleep := pre.wasAsleep || postExp.Reason == dispatchReasonLaneAsleep
	if postReadErr == nil && postExp.Reason == dispatchReasonLaneAsleep && postExp.SessionID != "" {
		recorded := tryRequestWake(postExp)
		if recorded && !opts.SkipPoke && deps.Notify != nil {
			deps.Notify.PokeController(deps.CityPath)
			if pErr := slingNotifierPokeErr(deps.Notify); pErr != nil {
				exp, _, _ := readExplain(time.Now().UTC(), false, pErr)
				if noWaitEffective {
					return emit(exp, 0), true
				}
				return emit(exp, 3), true
			}
		}
		// Refresh explanation after wake request so line reflects "wake requested".
		postExp, postBead, postReadErr = readExplain(time.Now().UTC(), false, nil)
	}

	// --no-wait and slings inside a workflow step return at once with the read's
	// line and today's exit code (0).
	alreadyRouted := result.Idempotent || pre.alreadyRouted
	if noWaitEffective {
		if postReadErr == nil && alreadyRouted && postExp.Reason != dispatchReasonClaimed {
			postExp, _, _ = readExplain(time.Now().UTC(), true, nil)
		}
		return emit(decorateClaimedWithWake(postExp, wasAsleep, wakeRequested), 0), true
	}

	if postReadErr == nil && postExp.Reason == dispatchReasonClaimed {
		return emit(decorateClaimedWithWake(postExp, wasAsleep, wakeRequested), 0), true
	}

	claimBound := deps.Cfg.Dispatch.ClaimBoundDuration()
	deadline := dispatchedAt.Add(claimBound)

	if postReadErr == nil && shouldReturnImmediatelyAfterRoute(postExp, postBead, deadline) {
		return emit(postExp, 3), true
	}

	// Tell human callers that routing succeeded before entering the wait so a
	// Ctrl-C / SIGINT mid-wait never leaves stdout blank.
	if !jsonOutput {
		fmt.Fprintf(humanStdout, "routed: %s → %s; waiting for claim\n", beadID, target) //nolint:errcheck // best-effort stdout
	}

	sigCtx, stopSig := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSig()

	// Wait up to claim_bound for a live session to claim the ticket.
	pollInterval := slingConfirmPollInterval(claimBound)
	lastExp := postExp
	lastReadErr := postReadErr
	for {
		now := time.Now().UTC()
		if !now.Before(deadline) {
			break
		}
		sleepFor := pollInterval
		if rem := deadline.Sub(now); rem < sleepFor {
			sleepFor = rem
		}
		timer := time.NewTimer(sleepFor)
		select {
		case <-sigCtx.Done():
			timer.Stop()
			interruptedExp := lastExp
			interruptedExp.Line = fmt.Sprintf("interrupted: %s was routed to %s (%s)", beadID, target, lastExp.Line)
			return emit(interruptedExp, 130), true
		case <-timer.C:
		}

		tickNow := time.Now().UTC()
		exp, curBead, readErr := readExplain(tickNow, false, nil)
		lastExp = exp
		lastReadErr = readErr
		if readErr == nil && exp.Reason == dispatchReasonClaimed {
			if !claimArrivedAfterDeadline(curBead, deadline) {
				return emit(decorateClaimedWithWake(exp, wasAsleep, wakeRequested), 0), true
			}
			break
		}
		if readErr == nil && shouldReturnImmediatelyAfterRoute(exp, curBead, deadline) {
			return emit(exp, 3), true
		}
	}

	if lastReadErr != nil {
		return emit(lastExp, 3), true
	}
	if alreadyRouted {
		if arExp, _, arErr := readExplain(time.Now().UTC(), true, nil); arErr == nil {
			lastExp = arExp
		}
	}
	return emit(lastExp, 3), true
}

func claimArrivedAfterDeadline(b beads.Bead, deadline time.Time) bool {
	if deadline.IsZero() {
		return false
	}
	if claimedAt, ok := parseRFC3339Metadata(b.Metadata[beadmeta.ClaimedAtMetadataKey]); ok {
		return claimedAt.After(deadline)
	}
	return false
}

func decorateClaimedWithWake(exp dispatchExplanation, wasAsleep, wakeRequested bool) dispatchExplanation {
	if exp.Reason == dispatchReasonClaimed && (wasAsleep || wakeRequested) && wakeRequested &&
		!strings.Contains(exp.Line, "wake requested") {
		exp.Line += " (the lane was asleep; wake requested)"
	}
	return exp
}

func shouldReturnImmediatelyAfterRoute(exp dispatchExplanation, b beads.Bead, deadline time.Time) bool {
	switch exp.Reason {
	case dispatchReasonLaneHeld, dispatchReasonLaneBusy, dispatchReasonPoolFull, dispatchReasonWorkspaceBound:
		return true
	case dispatchReasonStartFailed:
		deferReason, until, deferred := workStartDeferral(b, time.Now().UTC())
		if deferReason == TraceReasonParked {
			return true
		}
		if deferred && !until.IsZero() && until.After(deadline) {
			return true
		}
		return false
	default:
		return false
	}
}

func slingConfirmPollInterval(claimBound time.Duration) time.Duration {
	const (
		maxPoll = 2 * time.Second
		minPoll = 5 * time.Millisecond
	)
	if claimBound <= 0 {
		return minPoll
	}
	d := claimBound / 4
	if d > maxPoll {
		return maxPoll
	}
	if d < minPoll {
		return minPoll
	}
	return d
}

func stampDispatchMetadata(store beads.Store, beadID string, dispatchedAt time.Time) error {
	if store == nil || strings.TrimSpace(beadID) == "" {
		return nil
	}
	meta := map[string]string{
		dispatchAtMetadataKey: dispatchedAt.UTC().Format(time.RFC3339),
		dispatchByMetadataKey: slingDispatchActor(),
	}
	return store.SetMetadataBatch(beadID, meta)
}

func slingDispatchActor() string {
	for _, key := range []string{"GC_SESSION_ID", "GC_AGENT", "GC_ALIAS", "BEADS_ACTOR"} {
		if v := strings.TrimSpace(os.Getenv(key)); v != "" {
			return v
		}
	}
	return "cli"
}

func recordSlingPokeErr(dst *error, err error) {
	if dst != nil {
		*dst = err
	}
}

func slingNotifierPokeErr(n sling.Notifier) error {
	switch cn := n.(type) {
	case *cliNotifier:
		if cn != nil && cn.pokeErr != nil {
			return *cn.pokeErr
		}
	case cliNotifier:
		if cn.pokeErr != nil {
			return *cn.pokeErr
		}
	}
	return nil
}

func slingConfirmRigScope(deps slingDeps) (string, beads.Store, bool) {
	if deps.Store == nil || !strings.HasPrefix(deps.StoreRef, "rig:") {
		return "", nil, false
	}
	rigName := strings.TrimSpace(strings.TrimPrefix(deps.StoreRef, "rig:"))
	if rigName == "" {
		return "", nil, false
	}
	return rigName, deps.Store, true
}

func slingConfirmSessionStore(deps slingDeps) (beads.Store, func()) {
	noop := func() {}
	if strings.HasPrefix(deps.StoreRef, "rig:") && deps.CityPath != "" {
		if cityStore, err := slingOpenCityStore(deps.CityPath); err == nil && cityStore != nil {
			return cliSessionStore(cityStore, deps.Cfg, deps.CityPath), func() {
				_ = closeBeadStoreHandle(cityStore)
			}
		}
	}
	if deps.Store == nil {
		return nil, noop
	}
	return cliSessionStore(deps.Store, deps.Cfg, deps.CityPath), noop
}

// residency:allow — passes the caller's already-open rig work store as a legacy
// fallback when the primary session store is the city store; enumerates no new store.
func slingConfirmFallbackSessionStores(deps slingDeps, primary beads.Store) map[string]beads.Store {
	if deps.Store == nil || deps.Store == primary {
		return nil
	}
	rigName := "rig"
	if name, _, ok := slingConfirmRigScope(deps); ok {
		rigName = name
	}
	return map[string]beads.Store{rigName: deps.Store}
}

func readSlingConfirmBead(querier BeadQuerier, store beads.Store, id string) (beads.Bead, bool) {
	if querier != nil {
		if b, err := querier.Get(id); err == nil {
			return b, true
		}
	}
	if store != nil {
		if b, err := liveBeadRead(store, id); err == nil {
			return b, true
		}
	}
	return beads.Bead{}, false
}

func readSlingConfirmBeadLive(store beads.Store, id string) (beads.Bead, error) {
	if store == nil {
		return beads.Bead{}, fmt.Errorf("bead store unavailable")
	}
	if strings.TrimSpace(id) == "" {
		return beads.Bead{}, fmt.Errorf("empty bead id")
	}
	return liveBeadRead(store, id)
}

// isSlingInsideWorkflowStep reports whether the current gc sling invocation is
// running inside an order execution script, a controller-run condition step
// (GC_BEAD_ID), or a session whose active claim is a workflow/molecule step
// bead (carrying gc.root_bead_id or gc.step_id) in any configured city/rig/graph store.
func isSlingInsideWorkflowStep(deps slingDeps, sessStore beads.Store) bool {
	if strings.TrimSpace(os.Getenv("GC_ORDER_OUTCOME_FILE")) != "" {
		return true
	}
	if envBeadID := strings.TrimSpace(os.Getenv("GC_BEAD_ID")); envBeadID != "" {
		if findWorkflowStepAcrossStores(deps, sessStore, envBeadID) {
			return true
		}
	}
	sessID := strings.TrimSpace(os.Getenv("GC_SESSION_ID"))
	if sessID == "" || sessStore == nil {
		return false
	}
	claimID, err := sessionpkg.NewStore(beads.SessionStore{Store: sessStore}).CurrentClaimBeadID(sessID)
	if err != nil || strings.TrimSpace(claimID) == "" {
		return false
	}
	return findWorkflowStepAcrossStores(deps, sessStore, claimID)
}

func findWorkflowStepAcrossStores(deps slingDeps, sessStore beads.Store, beadID string) bool {
	if found, isStep := claimBeadIsWorkflowStep(deps.Store, beadID); found {
		return isStep
	}
	if sessStore != nil && sessStore != deps.Store {
		if found, isStep := claimBeadIsWorkflowStep(sessStore, beadID); found {
			return isStep
		}
	}
	if deps.GraphStore != nil && deps.GraphStore != deps.Store && deps.GraphStore != sessStore {
		if found, isStep := claimBeadIsWorkflowStep(deps.GraphStore, beadID); found {
			return isStep
		}
	}
	if deps.CityPath != "" {
		if graphStore := cityGraphClassBinding(deps.CityPath); graphStore != nil {
			if found, isStep := claimBeadIsWorkflowStep(graphStore, beadID); found {
				return isStep
			}
		}
		if deps.Cfg != nil {
			openStore := openStoreForCity(deps.CityPath)
			suspState, _ := loadSuspensionState(fsys.OSFS{}, deps.CityPath)
			for _, rig := range deps.Cfg.Rigs {
				if strings.TrimSpace(rig.Path) == "" ||
					suspensionstate.EffectiveRigSuspended(suspState, rig.Name, rig.EffectiveSuspendedOnStart()) {
					continue
				}
				rs, err := openStore(rig.Path)
				if err != nil || rs == nil {
					continue
				}
				found, isStep := claimBeadIsWorkflowStep(rs, beadID)
				_ = closeBeadStoreHandle(rs)
				if found {
					return isStep
				}
			}
		}
	}
	return false
}

func claimBeadIsWorkflowStep(st beads.Store, claimID string) (found, isStep bool) {
	if st == nil {
		return false, false
	}
	claimed, err := liveBeadRead(st, claimID)
	if err != nil {
		return false, false
	}
	kind := strings.TrimSpace(claimed.Metadata[beadmeta.KindMetadataKey])
	isStep = strings.TrimSpace(claimed.Metadata[beadmeta.RootBeadIDMetadataKey]) != "" ||
		strings.TrimSpace(claimed.Metadata[beadmeta.StepIDMetadataKey]) != "" ||
		kind == beadmeta.KindCheck || kind == beadmeta.KindWorkflow
	return true, isStep
}

// maybePrintBdByIDReopenRoutedLine prints the reopen reminder for a class-owned
// bead reopened in-process through maybeRouteBdByIDWithConfig when [dispatch]
// confirm = "on".
func maybePrintBdByIDReopenRoutedLine(
	code int,
	bdArgs []string,
	cfg *config.City,
	cityPath string,
	stdout io.Writer,
) {
	if code != 0 || !slingConfirmActive(cfg) || cityPath == "" {
		return
	}
	cmdArgs := bdCommandFirstArgs(bdArgs)
	if len(cmdArgs) == 0 || cmdArgs[0] != "reopen" {
		return
	}
	if bdReopenOutputSuppressed(bdArgs) {
		return
	}
	ids, ok, ambiguous := bdMutationWriteIDs(bdArgs)
	if !ok || ambiguous || len(ids) == 0 {
		return
	}
	graphStore := cityGraphClassBinding(cityPath)
	if graphStore == nil {
		return
	}
	for _, id := range ids {
		b, err := liveBeadRead(graphStore, id)
		if err != nil {
			continue
		}
		lane := strings.TrimSpace(b.Metadata[beadmeta.RoutedToMetadataKey])
		if lane == "" {
			continue
		}
		if len(ids) == 1 {
			fmt.Fprintf(stdout, "still routed to %s; not dispatched: sling it\n", lane) //nolint:errcheck // best-effort stdout
		} else {
			fmt.Fprintf(stdout, "%s: still routed to %s; not dispatched: sling it\n", id, lane) //nolint:errcheck // best-effort stdout
		}
	}
}

// maybePrintBdReopenRoutedLine adds the one-line reopen reminder after bd's
// own output when [dispatch] confirm = "on" and a reopened ticket still carries
// gc.routed_to. When [dispatch] confirm is absent or bd exited non-zero, it
// prints nothing so switch-off output stays byte-identical.
func maybePrintBdReopenRoutedLine(
	code int,
	bdArgs []string,
	cfg *config.City,
	cityPath string,
	target execStoreTarget,
	guardStore beads.Store,
	guardBeads map[string]beads.Bead,
	stdout io.Writer,
) {
	if code != 0 || !slingConfirmActive(cfg) {
		return
	}
	cmdArgs := bdCommandFirstArgs(bdArgs)
	if len(cmdArgs) == 0 || cmdArgs[0] != "reopen" {
		return
	}
	if bdReopenOutputSuppressed(bdArgs) {
		return
	}
	ids, ok, ambiguous := bdMutationWriteIDs(bdArgs)
	if !ok || ambiguous || len(ids) == 0 {
		return
	}
	explicitDB, explicitDir := bdArgsExplicitDBOrDir(bdArgs)
	if explicitDB {
		// An explicit --db/--database targets a database independent of the
		// resolved scope's guardStore; do not risk reading an unrelated row.
		return
	}
	store := guardStore
	useGuardBeads := guardBeads
	if explicitDir != "" {
		useGuardBeads = nil
		store = nil
		if opened, err := openStoreAtForCityWithConfig(explicitDir, cityPath, cfg); err == nil {
			store = opened
			defer func() { _ = closeBeadStoreHandle(opened) }()
		}
	} else if store == nil && target.ScopeRoot != "" {
		if opened, err := openStoreAtForCityWithConfig(target.ScopeRoot, cityPath, cfg); err == nil {
			store = opened
			defer func() { _ = closeBeadStoreHandle(opened) }()
		}
	}
	for _, id := range ids {
		var (
			b     beads.Bead
			found bool
		)
		if store != nil {
			if live, err := liveBeadRead(store, id); err == nil {
				b = live
				found = true
			}
		}
		if !found && useGuardBeads != nil {
			if prev, exists := useGuardBeads[id]; exists {
				b = prev
				found = true
			}
		}
		if !found {
			continue
		}
		lane := strings.TrimSpace(b.Metadata[beadmeta.RoutedToMetadataKey])
		if lane == "" {
			continue
		}
		if len(ids) == 1 {
			fmt.Fprintf(stdout, "still routed to %s; not dispatched: sling it\n", lane) //nolint:errcheck // best-effort stdout
		} else {
			fmt.Fprintf(stdout, "%s: still routed to %s; not dispatched: sling it\n", id, lane) //nolint:errcheck // best-effort stdout
		}
	}
}

// bdReopenOutputSuppressed parses bd's global/reopen output flags (--json,
// --format, -q/--quiet) with last-flag-wins semantics up to "--".
func bdReopenOutputSuppressed(args []string) bool {
	jsonMode := false
	quietMode := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			break
		}
		switch {
		case a == "--json":
			jsonMode = true
		case strings.HasPrefix(a, "--json="):
			if v, err := strconv.ParseBool(strings.TrimPrefix(a, "--json=")); err == nil {
				jsonMode = v
			}
		case a == "--format":
			if i+1 < len(args) {
				i++
				jsonMode = strings.EqualFold(strings.TrimSpace(args[i]), "json")
			}
		case strings.HasPrefix(a, "--format="):
			val := strings.TrimSpace(strings.TrimPrefix(a, "--format="))
			jsonMode = strings.EqualFold(val, "json")
		case a == "-q" || a == "--quiet":
			quietMode = true
		case strings.HasPrefix(a, "--quiet="):
			if v, err := strconv.ParseBool(strings.TrimPrefix(a, "--quiet=")); err == nil {
				quietMode = v
			}
		}
	}
	return jsonMode || quietMode
}

func bdArgsExplicitDBOrDir(args []string) (hasDB bool, dirOverride string) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			break
		}
		switch {
		case a == "--db" || a == "--database":
			hasDB = true
			if i+1 < len(args) {
				i++
			}
		case strings.HasPrefix(a, "--db=") || strings.HasPrefix(a, "--database="):
			hasDB = true
		case a == "-C" || a == "--directory":
			if i+1 < len(args) {
				i++
				dirOverride = strings.TrimSpace(args[i])
			}
		case strings.HasPrefix(a, "--directory="):
			dirOverride = strings.TrimSpace(strings.TrimPrefix(a, "--directory="))
		}
	}
	return hasDB, dirOverride
}
