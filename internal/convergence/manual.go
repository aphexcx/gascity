package convergence

import (
	"context"
	"errors"
	"fmt"

	"github.com/gastownhall/gascity/internal/beads"
)

// CheckApprove returns the error ApproveHandler refuses beadID with in its
// present state, or nil if it would act. It only reads the store.
func (h *Handler) CheckApprove(beadID string) error {
	_, _, err := h.checkApprove(beadID)
	return err
}

// checkApprove returns the metadata of a loop that can be approved. done
// reports that it has been, which leaves nothing to do.
func (h *Handler) checkApprove(beadID string) (meta map[string]string, done bool, err error) {
	meta, err = h.Store.GetMetadata(beadID)
	if err != nil {
		return nil, false, fmt.Errorf("reading bead %q metadata: %w", beadID, err)
	}

	state := meta[FieldState]

	// Idempotent: already terminated+approved is a no-op.
	if state == StateTerminated && meta[FieldTerminalReason] == TerminalApproved {
		return meta, true, nil
	}

	// Must be in waiting_manual state.
	if state != StateWaitingManual {
		return nil, false, fmt.Errorf(
			"cannot approve bead %q: state is %q, expected %q",
			beadID, state, StateWaitingManual,
		)
	}
	return meta, false, nil
}

// ApproveHandler processes an operator's approval of a convergence loop
// that is in the waiting_manual state. It terminates the loop with
// terminal_reason=approved.
//
// Idempotent: if the bead is already terminated with reason=approved,
// returns a no-op result without error.
//
// Write ordering contract: last_processed_wisp is written LAST (dedup marker).
func (h *Handler) ApproveHandler(_ context.Context, beadID, username, _ string) (HandlerResult, error) {
	meta, done, err := h.checkApprove(beadID)
	if err != nil {
		return HandlerResult{}, err
	}
	if done {
		return HandlerResult{
			Action: ActionApproved,
		}, nil
	}

	actor := "operator:" + username

	// Derive iteration count from children for event payload.
	iterationCount, err := h.deriveIterationCount(beadID)
	if err != nil {
		return HandlerResult{}, fmt.Errorf("deriving iteration count for bead %q: %w", beadID, err)
	}

	// Read the last active wisp for event payload.
	activeWisp := meta[FieldActiveWisp]
	lastProcessedWisp := meta[FieldLastProcessedWisp]
	// Use the most recent wisp reference for the event.
	eventWispID := lastProcessedWisp
	if activeWisp != "" {
		eventWispID = activeWisp
	}

	// Compute cumulative duration for terminated event.
	_, cumDur := h.computeDurations(beadID, eventWispID)

	// Emit EventTerminated BEFORE CloseBead — TierCritical requires at-least-once
	// delivery, so it must be emitted while the bead is still open for reconciliation
	// replay if the controller crashes before CloseBead completes.
	termPayload := TerminatedPayload{
		TerminalReason:       TerminalApproved,
		TotalIterations:      iterationCount,
		FinalStatus:          "closed",
		Actor:                actor,
		CumulativeDurationMs: cumDur.Milliseconds(),
	}
	// Emit ManualApprove AFTER CloseBead — TierBestEffort, fire-and-forget.
	approvePayload := ManualActionPayload{
		Actor:      actor,
		PriorState: StateWaitingManual,
		NewState:   StateTerminated,
		Iteration:  iterationCount,
		WispID:     NullableString(eventWispID),
	}

	// Write ordering: terminal_reason, terminal_actor, clear waiting_reason,
	// then state=terminated, then EventTerminated (TierCritical, before CloseBead),
	// then CloseBead, then ManualApprove (TierBestEffort), then last_processed_wisp LAST.
	if err := h.commit(beadID,
		[]metaWrite{
			{FieldTerminalReason, TerminalApproved, "setting terminal reason"},
			{FieldTerminalActor, actor, "setting terminal actor"},
			{FieldWaitingReason, "", "clearing waiting reason"},
			{FieldState, StateTerminated, "setting state to terminated"},
		},
		func() error {
			h.emitEvent(EventTerminated, EventIDTerminated(beadID), beadID, termPayload)
			if err := h.Store.CloseBead(beadID, CloseReasonManualApprove); err != nil {
				return fmt.Errorf("closing bead %q: %w", beadID, err)
			}
			h.emitEvent(EventManualApprove, EventIDManualApprove(beadID), beadID, approvePayload)
			return nil
		},
		metaWrite{FieldLastProcessedWisp, lastProcessedWisp, "setting last processed wisp"},
	); err != nil {
		return HandlerResult{}, err
	}

	return HandlerResult{
		Action:    ActionApproved,
		Iteration: iterationCount,
	}, nil
}

// CheckIterate returns the error IterateHandler refuses beadID with in its
// present state, or nil if it would act. It only reads the store.
func (h *Handler) CheckIterate(beadID string) error {
	meta, iterationCount, err := h.checkIterate(beadID)
	if err != nil {
		return err
	}
	// A wisp that is there already is taken up without its formula.
	nextKey := IdempotencyKey(beadID, iterationCount+1)
	named, err := h.namedNextWisp(beadID, nextKey, meta[FieldPendingNextWisp])
	if err != nil {
		return fmt.Errorf("pouring next wisp for bead %q: %w", beadID, err)
	}
	if named != "" {
		return nil
	}
	pourErr := h.Store.CheckPour(meta[FieldFormula], ExtractVars(meta), meta[FieldEvaluatePrompt])
	if pourErr == nil {
		return nil
	}
	if _, poured, err := h.Store.FindByIdempotencyKey(nextKey); err == nil && poured {
		return nil
	}
	return fmt.Errorf("pouring next wisp for bead %q: %w", beadID, pourErr)
}

// checkIterate returns the metadata of a loop that can iterate once more, and
// how many iterations it has had.
func (h *Handler) checkIterate(beadID string) (meta map[string]string, iterationCount int, err error) {
	meta, err = h.Store.GetMetadata(beadID)
	if err != nil {
		return nil, 0, fmt.Errorf("reading bead %q metadata: %w", beadID, err)
	}

	state := meta[FieldState]

	// Must be in waiting_manual state.
	if state != StateWaitingManual {
		return nil, 0, fmt.Errorf(
			"cannot iterate bead %q: state is %q, expected %q",
			beadID, state, StateWaitingManual,
		)
	}

	// Check iteration < max_iterations.
	iterationCount, err = h.deriveIterationCount(beadID)
	if err != nil {
		return nil, 0, fmt.Errorf("deriving iteration count for bead %q: %w", beadID, err)
	}
	maxIterations, _ := DecodeInt(meta[FieldMaxIterations])
	if iterationCount >= maxIterations {
		return nil, 0, fmt.Errorf(
			"cannot iterate bead %q: at max iterations (%d/%d)",
			beadID, iterationCount, maxIterations,
		)
	}
	return meta, iterationCount, nil
}

// IterateHandler processes an operator's request to continue iterating a
// convergence loop that is in the waiting_manual state. It takes up the wisp
// that the loop names as pending, or pours a new one, and transitions the
// loop back to active state.
//
// Write ordering contract: last_processed_wisp is NOT written here because
// the new wisp hasn't been processed yet — it will be written when the
// new wisp closes.
func (h *Handler) IterateHandler(_ context.Context, beadID, username, _ string) (HandlerResult, error) {
	meta, iterationCount, err := h.checkIterate(beadID)
	if err != nil {
		return HandlerResult{}, err
	}

	actor := "operator:" + username

	// Read the last processed wisp for verdict scoping.
	lastProcessedWisp := meta[FieldLastProcessedWisp]

	// Take up the next wisp with its idempotency key BEFORE any state mutations.
	// If that fails, the bead stays in waiting_manual (safe to retry).
	nextIteration := iterationCount + 1
	nextWispID, err := h.takeUpNextWisp(beadID, IdempotencyKey(beadID, nextIteration), meta)
	if err != nil {
		return HandlerResult{}, fmt.Errorf("pouring next wisp for bead %q: %w", beadID, err)
	}

	// The wisp is there — now mutate state.
	// Clear verdict (scoped to last processed wisp) only now, so it's
	// preserved if there is no wisp and the operator retries.
	if lastProcessedWisp != "" && meta[FieldAgentVerdictWisp] == lastProcessedWisp {
		if err := h.Store.SetMetadata(beadID, FieldAgentVerdict, ""); err != nil {
			return HandlerResult{}, fmt.Errorf("clearing agent verdict: %w", err)
		}
		if err := h.Store.SetMetadata(beadID, FieldAgentVerdictWisp, ""); err != nil {
			return HandlerResult{}, fmt.Errorf("clearing agent verdict wisp: %w", err)
		}
	}
	// Clear waiting_reason and set state=active.
	if err := h.Store.SetMetadata(beadID, FieldWaitingReason, ""); err != nil {
		return HandlerResult{}, fmt.Errorf("clearing waiting reason: %w", err)
	}
	if err := h.Store.SetMetadata(beadID, FieldState, StateActive); err != nil {
		return HandlerResult{}, fmt.Errorf("setting state to active: %w", err)
	}

	// Set active_wisp.
	if err := h.Store.SetMetadata(beadID, FieldActiveWisp, nextWispID); err != nil {
		return HandlerResult{}, fmt.Errorf("setting active wisp: %w", err)
	}
	h.clearPendingName(beadID, nextWispID, meta)

	// Emit ConvergenceManualIterate event.
	iterPayload := ManualActionPayload{
		Actor:      actor,
		PriorState: StateWaitingManual,
		NewState:   StateActive,
		Iteration:  nextIteration,
		WispID:     NullableString(lastProcessedWisp),
		NextWispID: NullableString(nextWispID),
	}
	h.emitEvent(EventManualIterate, EventIDManualIterate(beadID, nextIteration), beadID, iterPayload)

	return HandlerResult{
		Action:     ActionIterate,
		Iteration:  nextIteration,
		NextWispID: nextWispID,
	}, nil
}

// CheckStop returns the error StopHandler refuses beadID with in its present
// state, or nil if it would act. It only reads the store.
func (h *Handler) CheckStop(beadID string) error {
	_, _, err := h.checkStop(beadID)
	return err
}

// checkStop returns the metadata of a loop that can be stopped. done reports
// that it has been, which leaves nothing to do.
func (h *Handler) checkStop(beadID string) (meta map[string]string, done bool, err error) {
	meta, err = h.Store.GetMetadata(beadID)
	if err != nil {
		return nil, false, fmt.Errorf("reading bead %q metadata: %w", beadID, err)
	}

	state := meta[FieldState]

	// Idempotent: already terminated+stopped is a no-op.
	if state == StateTerminated && meta[FieldTerminalReason] == TerminalStopped {
		return meta, true, nil
	}

	// Must be active, waiting_manual, or waiting_trigger.
	if state != StateActive && state != StateWaitingManual && state != StateWaitingTrigger {
		return nil, false, fmt.Errorf(
			"cannot stop bead %q: state is %q, expected %q, %q, or %q",
			beadID, state, StateActive, StateWaitingManual, StateWaitingTrigger,
		)
	}
	return meta, false, nil
}

// StopHandler processes an operator's request to stop a convergence loop.
// The loop can be in active or waiting_manual state. It terminates the loop
// with terminal_reason=stopped.
//
// Enhanced stop sequence:
//  1. Validate state (active or waiting_manual)
//  2. Drain completed iteration — if active wisp is already closed, process it
//     through HandleWispClosed first to avoid discarding a legitimate iteration
//  3. Force-close active wisp — if still open after drain, force-close it
//  4. Derive iteration count (after force-close so count is accurate)
//  5. Clear stale verdicts — prevent interrupted wisp's verdict from leaking
//  6. Write terminal state metadata
//     7a. Emit synthetic ConvergenceIteration for force-closed wisp BEFORE CloseBead (TierCritical)
//     7b. Emit EventTerminated BEFORE CloseBead (TierCritical)
//  8. CloseBead
//  9. Emit ManualStop AFTER CloseBead (TierBestEffort)
//  10. Write last_processed_wisp LAST (dedup marker)
//
// Idempotent: if the bead is already terminated with reason=stopped,
// returns a no-op result without error.
//
// Write ordering contract: last_processed_wisp is written LAST (dedup marker).
func (h *Handler) StopHandler(ctx context.Context, beadID, username, _ string) (HandlerResult, error) {
	meta, done, err := h.checkStop(beadID)
	if err != nil {
		return HandlerResult{}, err
	}
	if done {
		return HandlerResult{
			Action: ActionStopped,
		}, nil
	}

	state := meta[FieldState]
	actor := "operator:" + username
	activeWisp := meta[FieldActiveWisp]
	lastProcessedWisp := meta[FieldLastProcessedWisp]
	forceClosedWisp := false
	keep := "" // the pending wisp that the drain leaves alone

	// Step 2: Drain completed iteration — if the active wisp is already closed,
	// process it through HandleWispClosed before stopping. This prevents
	// discarding a legitimately completed iteration.
	if activeWisp != "" {
		wispInfo, err := h.Store.GetBead(activeWisp)
		if err != nil {
			if !errors.Is(err, beads.ErrNotFound) {
				return HandlerResult{}, fmt.Errorf("reading active wisp %q: %w", activeWisp, err)
			}
			recoveredWisp, found, recoverErr := h.recoverCurrentActiveWisp(beadID, lastProcessedWisp, meta[FieldPendingNextWisp])
			if recoverErr != nil {
				return HandlerResult{}, recoverErr
			}
			if !found {
				activeWisp = ""
			} else {
				activeWisp = recoveredWisp.ID
				wispInfo = recoveredWisp.BeadInfo
				keep = recoveredWisp.keep
			}
		}

		if activeWisp != "" && wispInfo.Status == "closed" {
			// Drain: process the completed wisp through the normal handler.
			_, drainErr := h.handleWispClosed(ctx, beadID, activeWisp, keep)
			if drainErr != nil {
				return HandlerResult{}, fmt.Errorf("draining completed wisp %q: %w", activeWisp, drainErr)
			}

			// Re-read metadata after drain — HandleWispClosed may have terminated
			// the loop (gate passed or max iterations reached).
			meta, err = h.Store.GetMetadata(beadID)
			if err != nil {
				return HandlerResult{}, fmt.Errorf("re-reading metadata after drain: %w", err)
			}
			if meta[FieldState] == StateTerminated {
				// HandleWispClosed already terminated the loop — stop is a no-op.
				return HandlerResult{
					Action: ActionStopped,
				}, nil
			}
			// Update local vars from refreshed metadata.
			state = meta[FieldState]
			activeWisp = meta[FieldActiveWisp]
			lastProcessedWisp = meta[FieldLastProcessedWisp]
		}
	}

	// Step 3: Force-close active wisp if still open.
	if activeWisp != "" {
		wispInfo, err := h.Store.GetBead(activeWisp)
		if err != nil {
			if !errors.Is(err, beads.ErrNotFound) {
				return HandlerResult{}, fmt.Errorf("reading active wisp %q for force-close: %w", activeWisp, err)
			}
			recoveredWisp, found, recoverErr := h.recoverCurrentActiveWisp(beadID, lastProcessedWisp, "")
			if recoverErr != nil {
				return HandlerResult{}, recoverErr
			}
			if !found {
				activeWisp = ""
			} else {
				activeWisp = recoveredWisp.ID
				wispInfo = recoveredWisp.BeadInfo
			}
		}
		if activeWisp != "" && wispInfo.Status != "closed" {
			if err := h.Store.CloseBead(activeWisp, CloseReasonManualSupersede); err != nil {
				return HandlerResult{}, fmt.Errorf("force-closing active wisp %q: %w", activeWisp, err)
			}
			forceClosedWisp = true
		}
	}

	// Step 4: Derive iteration count from children (after force-close so
	// the count includes the force-closed wisp).
	iterationCount, err := h.deriveIterationCount(beadID)
	if err != nil {
		return HandlerResult{}, fmt.Errorf("deriving iteration count for bead %q: %w", beadID, err)
	}

	// Step 5: Clear stale verdicts — prevent an interrupted wisp's verdict
	// from leaking into a future retry.
	if err := h.Store.SetMetadata(beadID, FieldAgentVerdict, ""); err != nil {
		return HandlerResult{}, fmt.Errorf("clearing stale agent verdict: %w", err)
	}
	if err := h.Store.SetMetadata(beadID, FieldAgentVerdictWisp, ""); err != nil {
		return HandlerResult{}, fmt.Errorf("clearing stale agent verdict wisp: %w", err)
	}

	// Use the best available wisp reference for event payloads.
	eventWispID := lastProcessedWisp
	if activeWisp != "" {
		eventWispID = activeWisp
	}

	// Compute cumulative duration for terminated event.
	_, cumDur := h.computeDurations(beadID, eventWispID)

	// Step 9: ManualStop is emitted AFTER CloseBead — TierBestEffort, fire-and-forget.
	stopPayload := ManualActionPayload{
		Actor:      actor,
		PriorState: state,
		NewState:   StateTerminated,
		Iteration:  iterationCount,
		WispID:     NullableString(eventWispID),
	}

	// Step 10: after force-close, the force-closed wisp becomes the highest
	// closed wisp, so it is the dedup marker.
	finalLPW := lastProcessedWisp
	if forceClosedWisp && activeWisp != "" {
		finalLPW = activeWisp
	}

	// Steps 6-10 commit: terminal_reason, terminal_actor, clear waiting_reason,
	// state=terminated; then (7a synthetic iteration, 7b EventTerminated,
	// 8 CloseBead, 9 ManualStop) before the dedup marker; last_processed_wisp LAST.
	if err := h.commit(beadID,
		[]metaWrite{
			{FieldTerminalReason, TerminalStopped, "setting terminal reason"},
			{FieldTerminalActor, actor, "setting terminal actor"},
			{FieldWaitingReason, "", "clearing waiting reason"},
			{FieldState, StateTerminated, "setting state to terminated"},
		},
		func() error {
			// Step 7a: Emit synthetic ConvergenceIteration for force-closed wisp
			// BEFORE CloseBead — TierCritical requires at-least-once delivery.
			if forceClosedWisp && activeWisp != "" {
				wispIteration := iterationCount // force-closed wisp is the latest
				iterDur, synthCumDur := h.computeDurations(beadID, activeWisp)
				gateMode := meta[FieldGateMode]
				if gateMode == "" {
					gateMode = GateModeManual
				}
				synthPayload := IterationPayload{
					Iteration:            wispIteration,
					WispID:               activeWisp,
					Action:               string(ActionStopped),
					GateMode:             gateMode,
					IterationDurationMs:  iterDur.Milliseconds(),
					CumulativeDurationMs: synthCumDur.Milliseconds(),
				}
				h.emitEvent(EventIteration, EventIDIteration(beadID, wispIteration), beadID, synthPayload)
			}

			// Step 7b: Emit EventTerminated BEFORE CloseBead — TierCritical requires
			// at-least-once delivery, so it must be emitted while the bead is still
			// open for reconciliation replay if the controller crashes.
			termPayload := TerminatedPayload{
				TerminalReason:       TerminalStopped,
				TotalIterations:      iterationCount,
				FinalStatus:          "closed",
				Actor:                actor,
				CumulativeDurationMs: cumDur.Milliseconds(),
			}
			h.emitEvent(EventTerminated, EventIDTerminated(beadID), beadID, termPayload)

			// Step 8: CloseBead.
			if err := h.Store.CloseBead(beadID, CloseReasonManualStop); err != nil {
				return fmt.Errorf("closing bead %q: %w", beadID, err)
			}

			// Step 9: Emit ManualStop AFTER CloseBead.
			h.emitEvent(EventManualStop, EventIDManualStop(beadID), beadID, stopPayload)
			return nil
		},
		metaWrite{FieldLastProcessedWisp, finalLPW, "setting last processed wisp"},
	); err != nil {
		return HandlerResult{}, err
	}

	return HandlerResult{
		Action:    ActionStopped,
		Iteration: iterationCount,
	}, nil
}

// standInWisp is a wisp found in place of a loop's active wisp that is gone.
type standInWisp struct {
	BeadInfo
	// keep is the wisp that the loop names as pending after this one, where this
	// one is a guess: no processed iteration says which one comes next, so the
	// pending wisp may follow the one that is gone. The end of the loop, or its
	// wait for a person, does not delete it. It is on hold until the loop goes on
	// with it.
	keep string
}

// recoverCurrentActiveWisp finds the wisp that stands in for the active wisp of
// beadID, which is gone. pendingNextWisp is the one that the loop names as
// pending.
func (h *Handler) recoverCurrentActiveWisp(beadID, lastProcessedWisp, pendingNextWisp string) (standInWisp, bool, error) {
	children, err := h.Store.Children(beadID)
	if err != nil {
		return standInWisp{}, false, fmt.Errorf("listing children for stale active wisp recovery: %w", err)
	}

	nextIter := 0
	haveNextIter := false
	if lastProcessedWisp != "" {
		lastProcessedInfo, err := h.Store.GetBead(lastProcessedWisp)
		if err != nil {
			if !errors.Is(err, beads.ErrNotFound) {
				return standInWisp{}, false, fmt.Errorf("reading last processed wisp %q: %w", lastProcessedWisp, err)
			}
		} else if iter, ok := ParseIterationFromKey(lastProcessedInfo.IdempotencyKey); ok {
			nextIter = iter + 1
			haveNextIter = true
		}
	}

	if haveNextIter {
		nextKey := IdempotencyKey(beadID, nextIter)
		candidateID, found, err := h.Store.FindByIdempotencyKey(nextKey)
		if err != nil {
			return standInWisp{}, false, fmt.Errorf("looking up replacement active wisp %q: %w", nextKey, err)
		}
		if found {
			wispInfo, err := h.Store.GetBead(candidateID)
			if err != nil {
				if errors.Is(err, beads.ErrNotFound) {
					return standInWisp{}, false, nil
				}
				return standInWisp{}, false, fmt.Errorf("reading replacement active wisp %q: %w", candidateID, err)
			}
			return standInWisp{BeadInfo: wispInfo}, true, nil
		}
		return standInWisp{}, false, nil
	}

	// Fall back to the highest-iteration open wisp, then the highest-iteration
	// closed wisp, among the convergence children.
	stats := childStats(children, beadID)
	if stats.HighestOpenFound {
		return standInWisp{BeadInfo: stats.HighestOpen}, true, nil
	}
	if stats.HighestClosedFound {
		nextKey := IdempotencyKey(beadID, stats.HighestClosedIter+1)
		return standInWisp{
			BeadInfo: stats.HighestClosed,
			keep:     h.validPendingNextWisp(beadID, nextKey, pendingNextWisp),
		}, true, nil
	}
	return standInWisp{}, false, nil
}
