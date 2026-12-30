package main

import (
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/sling"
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

// slingConfirmPreRoute inspects the bead and target lane through explainDispatch
// before routing when [dispatch] confirm = "on". When the ticket is not ready
// (blocked/deferred/hold-labeled without --force) or already assigned to a
// holder (without --reassign), it writes nothing (no route, convoy, or stamp),
// prints explain's "not slung" line (or JSON), and stops the sling with exit 2.
func slingConfirmPreRoute(
	opts slingOpts,
	deps slingDeps,
	querier BeadQuerier,
	jsonOutput bool,
	humanStdout, jsonStdout, stderr io.Writer,
) (slingConfirmPreState, int, bool) {
	if !slingConfirmActive(deps.Cfg) || opts.DryRun || opts.IsFormula {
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
	if bead.Type == "convoy" || bead.Type == "epic" {
		// Batch containers expand to children; keep batch flow intact.
		return slingConfirmPreState{}, 0, false
	}

	target := opts.Target.QualifiedName()
	sessStore, closeSess := slingConfirmSessionStore(deps)
	defer closeSess()

	now := time.Now().UTC()
	var rigStores map[string]beads.Store
	if rigName, rigStore, ok := slingConfirmRigScope(deps); ok {
		rigStores = map[string]beads.Store{rigName: rigStore}
	}
	preExp := explainDispatch(dispatchExplainInput{
		Bead:           bead,
		Now:            now,
		Cfg:            deps.Cfg,
		CityPath:       deps.CityPath,
		SessionStore:   sessStore,
		WorkStore:      deps.Store,
		RigStores:      rigStores,
		TargetOverride: target,
		Force:          opts.Force,
		Reassign:       opts.Reassign,
		BeforeRoute:    true,
	})

	if (preExp.Reason == dispatchReasonNotReady && !opts.Force) ||
		(preExp.Reason == dispatchReasonAssigned && !opts.Reassign) {
		if jsonOutput {
			payload := slingJSONResult{
				SchemaVersion: "1",
				Success:       false,
				Target:        target,
				Method:        "bead",
				BeadID:        bead.ID,
				Routed:        false,
				Queued:        false,
				DryRun:        false,
				Claim:         slingJSONClaimFromExplanation(preExp),
			}
			if err := writeCLIJSONLine(jsonStdout, payload); err != nil {
				fmt.Fprintf(stderr, "gc sling: %v\n", err) //nolint:errcheck // best-effort stderr
				return slingConfirmPreState{}, 1, true
			}
			return slingConfirmPreState{}, 2, true
		}
		fmt.Fprintln(humanStdout, preExp.Line) //nolint:errcheck // best-effort stdout
		return slingConfirmPreState{}, 2, true
	}

	flags := currentSlingConfirmFlags()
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
	groupCtx := currentSlingGroupResolution()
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
	target := strings.TrimSpace(result.Target)
	if target == "" {
		target = pre.target
	}

	dispatchedAt := time.Now().UTC()
	stampDispatchMetadata(deps.Store, beadID, dispatchedAt)

	sessStore, closeSess := slingConfirmSessionStore(deps)
	defer closeSess()

	pokeErr := slingNotifierPokeErr(deps.Notify)
	noWaitEffective := pre.noWait || (!pre.waitFlag && isSlingInsideWorkflowStep(deps, sessStore))

	wakeRequested := false
	var rigStores map[string]beads.Store
	if rigName, rigStore, ok := slingConfirmRigScope(deps); ok {
		rigStores = map[string]beads.Store{rigName: rigStore}
	}
	readExplain := func(now time.Time, alreadyRouted bool, poke error) (dispatchExplanation, beads.Bead) {
		b, _ := readSlingConfirmBeadLive(deps.Store, beadID)
		exp := explainDispatch(dispatchExplainInput{
			Bead:            b,
			Now:             now,
			Cfg:             deps.Cfg,
			CityPath:        deps.CityPath,
			SessionStore:    sessStore,
			WorkStore:       deps.Store,
			RigStores:       rigStores,
			TargetOverride:  target,
			Force:           true, // already routed
			Reassign:        true, // already routed
			PokeErr:         poke,
			AlreadyRouted:   alreadyRouted,
			AssigneeCleared: pre.assigneeCleared,
			WakeRequested:   wakeRequested,
		})
		return exp, b
	}

	emit := func(exp dispatchExplanation, exitCode int) int {
		if jsonOutput {
			payload := slingJSONFromResult(result)
			payload.DashboardURL = dashboardURL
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

	if pokeErr != nil {
		if groupCtx.active && !groupCtx.result.AllBusy && !jsonOutput {
			fmt.Fprintln(humanStdout, groupCtx.result.Line) //nolint:errcheck // best-effort stdout
		}
		exp, _ := readExplain(dispatchedAt, false, pokeErr)
		if noWaitEffective {
			return emit(exp, 0), true
		}
		return emit(exp, 3), true
	}

	if groupCtx.active {
		if groupCtx.result.AllBusy {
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
	postExp, postBead := readExplain(dispatchedAt, false, nil)
	wasAsleep := pre.wasAsleep || postExp.Reason == dispatchReasonLaneAsleep
	if postExp.Reason == dispatchReasonLaneAsleep && postExp.SessionID != "" && sessStore != nil {
		wakeRes, err := sessionpkg.NewStore(beads.SessionStore{Store: sessStore}).RequestWakeOnly(postExp.SessionID, time.Now().UTC())
		if err == nil && (wakeRes.Recorded || wakeRes.AlreadyRequested) {
			wakeRequested = true
		}
		if err == nil && wakeRes.Recorded && !opts.SkipPoke && deps.Notify != nil {
			deps.Notify.PokeController(deps.CityPath)
			if pErr := slingNotifierPokeErr(deps.Notify); pErr != nil {
				exp, _ := readExplain(time.Now().UTC(), false, pErr)
				if noWaitEffective {
					return emit(exp, 0), true
				}
				return emit(exp, 3), true
			}
		}
		// Refresh explanation after wake request so line reflects "wake requested".
		postExp, postBead = readExplain(time.Now().UTC(), false, nil)
	}

	// --no-wait and slings inside a workflow step return at once with the read's
	// line and today's exit code (0).
	alreadyRouted := result.Idempotent || pre.alreadyRouted
	if noWaitEffective {
		if alreadyRouted && postExp.Reason != dispatchReasonClaimed {
			postExp, _ = readExplain(time.Now().UTC(), true, nil)
		}
		return emit(decorateClaimedWithWake(postExp, wasAsleep, wakeRequested), 0), true
	}

	if postExp.Reason == dispatchReasonClaimed {
		return emit(decorateClaimedWithWake(postExp, wasAsleep, wakeRequested), 0), true
	}

	claimBound := deps.Cfg.Dispatch.ClaimBoundDuration()
	deadline := dispatchedAt.Add(claimBound)

	if shouldReturnImmediatelyAfterRoute(postExp, postBead, deadline) {
		return emit(postExp, 3), true
	}

	// Wait up to claim_bound for a live session to claim the ticket.
	pollInterval := slingConfirmPollInterval(claimBound)
	for {
		now := time.Now().UTC()
		if !now.Before(deadline) {
			break
		}
		sleepFor := pollInterval
		if rem := deadline.Sub(now); rem < sleepFor {
			sleepFor = rem
		}
		time.Sleep(sleepFor)

		tickNow := time.Now().UTC()
		exp, curBead := readExplain(tickNow, false, nil)
		if exp.Reason == dispatchReasonClaimed {
			return emit(decorateClaimedWithWake(exp, wasAsleep, wakeRequested), 0), true
		}
		if shouldReturnImmediatelyAfterRoute(exp, curBead, deadline) {
			return emit(exp, 3), true
		}
	}

	finalNow := time.Now().UTC()
	finalExp, _ := readExplain(finalNow, false, nil)
	if finalExp.Reason == dispatchReasonClaimed {
		return emit(decorateClaimedWithWake(finalExp, wasAsleep, wakeRequested), 0), true
	}
	if alreadyRouted {
		finalExp, _ = readExplain(finalNow, true, nil)
	}
	return emit(finalExp, 3), true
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
		if !deferred && b.Status == "in_progress" {
			return false // its holder's next start is due
		}
		if !deferred || deferReason == TraceReasonParked {
			return true
		}
		return !until.IsZero() && until.After(deadline)
	default:
		return false
	}
}

func slingConfirmPollInterval(claimBound time.Duration) time.Duration {
	const (
		maxPoll = 500 * time.Millisecond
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

func stampDispatchMetadata(store beads.Store, beadID string, dispatchedAt time.Time) {
	if store == nil || strings.TrimSpace(beadID) == "" {
		return
	}
	meta := map[string]string{
		dispatchAtMetadataKey: dispatchedAt.UTC().Format(time.RFC3339),
		dispatchByMetadataKey: slingDispatchActor(),
	}
	_ = store.SetMetadataBatch(beadID, meta)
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

func readSlingConfirmBeadLive(store beads.Store, id string) (beads.Bead, bool) {
	if store == nil || strings.TrimSpace(id) == "" {
		return beads.Bead{}, false
	}
	if b, err := liveBeadRead(store, id); err == nil {
		return b, true
	}
	return beads.Bead{}, false
}

// isSlingInsideWorkflowStep reports whether the current gc sling invocation is
// running inside an order execution script or a session whose active claim is
// a workflow/molecule step bead (carrying gc.root_bead_id or gc.step_id).
func isSlingInsideWorkflowStep(deps slingDeps, sessStore beads.Store) bool {
	if strings.TrimSpace(os.Getenv("GC_ORDER_OUTCOME_FILE")) != "" {
		return true
	}
	sessID := strings.TrimSpace(os.Getenv("GC_SESSION_ID"))
	if sessID == "" || sessStore == nil {
		return false
	}
	sess, err := readDispatchBead(sessStore, sessID)
	claimID := strings.TrimSpace(sess.Metadata[beadmeta.CurrentClaimBeadIDMetadataKey])
	if err != nil || claimID == "" || !sessionpkg.IsSessionBeadOrRepairable(sess) {
		return false
	}
	if found, isStep := claimBeadIsWorkflowStep(deps.Store, claimID); found {
		return isStep
	}
	if found, isStep := claimBeadIsWorkflowStep(sessStore, claimID); found {
		return isStep
	}
	return false
}

func claimBeadIsWorkflowStep(st beads.Store, claimID string) (found, isStep bool) {
	if st == nil {
		return false, false
	}
	claimed, err := readDispatchBead(st, claimID)
	if err != nil {
		return false, false
	}
	isStep = strings.TrimSpace(claimed.Metadata[beadmeta.RootBeadIDMetadataKey]) != "" ||
		strings.TrimSpace(claimed.Metadata[beadmeta.StepIDMetadataKey]) != ""
	return true, isStep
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
	if bdArgsHasJSONFlag(cmdArgs) {
		return
	}
	ids, ok, ambiguous := bdMutationWriteIDs(bdArgs)
	if !ok || ambiguous || len(ids) == 0 {
		return
	}
	store := guardStore
	if store == nil {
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
		if !found && guardBeads != nil {
			if prev, exists := guardBeads[id]; exists {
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

func bdArgsHasJSONFlag(args []string) bool {
	for _, a := range args {
		if a == "--" {
			return false
		}
		if a == "--json" || strings.HasPrefix(a, "--json=") {
			return true
		}
	}
	return false
}
