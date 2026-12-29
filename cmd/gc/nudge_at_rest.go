package main

import (
	"errors"
	"fmt"
	"maps"
	"sync"
	"time"

	"github.com/gastownhall/gascity/internal/nudgequeue"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/runtime/tmux"
)

// errNudgeSessionAtWork is the poller's answer for a session that is not at
// rest: nothing was claimed and nothing was typed. It is an ordinary state of a
// running session, so the loops put it on record and do not report it. A
// [nudgequeue.Refusal] beside it says what the session does.
var errNudgeSessionAtWork = errors.New("the session is at work")

// inputRefusals has the word on record for each state of an input line that is
// not at rest.
var inputRefusals = map[runtime.InputState]nudgequeue.Refusal{
	runtime.InputNotShown:         nudgequeue.RefusedNoInput,
	runtime.InputTurnRuns:         nudgequeue.RefusedTurn,
	runtime.InputStopHooksRun:     nudgequeue.RefusedStopHooks,
	runtime.InputPermissionPrompt: nudgequeue.RefusedPermissionPrompt,
	runtime.InputHoldsText:        nudgequeue.RefusedInput,
}

// inputRests measures how long sessions have been at rest whose screen goes on
// changing: a background agent's row counts its seconds, or a status line
// refreshes. Their last activity never grows old, so their input line is looked
// at instead, once per poll.
type inputRests struct {
	mu sync.Mutex
	// since has the first of the looks in a row that found the input line at
	// rest. A pass without such a look ends the row.
	since map[inputRestKey]time.Time
}

type inputRestKey struct{ cityPath, sessionName string }

var nudgeInputRests = inputRests{since: make(map[inputRestKey]time.Time)}

// forget ends the row of looks: a pass had nothing due for the session, or it
// was idle by its last activity.
func (r *inputRests) forget(target nudgeTarget) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.since, inputRestKey{target.cityPath, target.sessionName})
}

// forgetCity ends every row of a city: a pass had nothing due for anybody.
func (r *inputRests) forgetCity(cityPath string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	maps.DeleteFunc(r.since, func(key inputRestKey, _ time.Time) bool { return key.cityPath == cityPath })
}

// wait takes one look at a session that is not idle by its last activity. It
// returns nil once the input line has been at rest for the quiescence window: a
// running turn can look like one at rest for a moment, between two tool calls.
// Every other answer carries a [nudgequeue.Refusal]. A look that failed is no
// session at work, so the loops report it.
func (r *inputRests) wait(target nudgeTarget, sp runtime.Provider, quiescence time.Duration, lastActivity *time.Time) error {
	atWork := func(why nudgequeue.Refusal) error { return fmt.Errorf("%w: %w", errNudgeSessionAtWork, why) }
	looker, ok := sp.(runtime.InputRestProvider)
	if !ok || target.sessionName == "" || lastActivity == nil || lastActivity.IsZero() {
		return atWork(nudgequeue.RefusedActive)
	}
	state, err := looker.InputState(target.sessionName)
	rest := err == nil && state == runtime.InputAtRest
	now := nudgePollNow()
	key := inputRestKey{target.cityPath, target.sessionName}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !rest {
		delete(r.since, key)
	}
	switch {
	case errors.Is(err, runtime.ErrInteractionUnsupported):
		return atWork(nudgequeue.RefusedActive)
	case err != nil:
		return fmt.Errorf("%w: %w", nudgequeue.RefusedLookFailed, err)
	case !rest:
		return atWork(inputRefusals[state])
	}
	since, seen := r.since[key]
	if !seen {
		since = now
		r.since[key] = now
	}
	if now.Sub(since) < quiescence {
		return atWork(nudgequeue.RefusedRestTooShort)
	}
	delete(r.since, key)
	return nil
}

// undeliveredNudges is a target whose due nudges a pass left in the queue, and
// what the pass met. A nil cause says that there was nothing to claim.
type undeliveredNudges struct {
	target nudgeTarget
	cause  error
}

// recordLook puts a look that did not find the session at rest on the record of
// the nudges that wait for it, so that the queue shows that somebody came.
// Nothing was tried, so nothing is counted. Only a look's answer carries a
// refusal. A try records itself (refusedQueuedNudge).
func (u undeliveredNudges) recordLook(state *nudgeQueueState, now time.Time) {
	var refusal nudgequeue.Refusal
	if !errors.As(u.cause, &refusal) {
		return
	}
	for i, item := range state.Pending {
		if item.DeliverAfter.After(now) || !queuedNudgeClaimableForTarget(u.target, item, nil) {
			continue
		}
		state.Pending[i].LastRefusedAt = now.UTC()
		state.Pending[i].LastRefusal = refusal
	}
}

// nudgeRefusalOf returns the word on record for a try's error. The error itself
// can quote the screen.
func nudgeRefusalOf(cause error) nudgequeue.Refusal {
	var refusal nudgequeue.Refusal
	switch {
	case errors.As(cause, &refusal):
		return refusal
	case errors.Is(cause, runtime.ErrDialogUnanswered):
		return nudgequeue.RefusedDialog
	case errors.Is(cause, runtime.ErrPendingInteraction):
		return nudgequeue.RefusedPermissionPrompt
	case errors.Is(cause, runtime.ErrSessionNotFound):
		return nudgequeue.RefusedSessionGone
	case errors.Is(cause, tmux.ErrNudgePromptHookPhase):
		return nudgequeue.RefusedPromptHooks
	case errors.Is(cause, runtime.ErrNudgePasteUnseen):
		return nudgequeue.RefusedUnseenPaste
	case errors.Is(cause, tmux.ErrNudgeDraftDeferred):
		return nudgequeue.RefusedInput
	default:
		return nudgequeue.RefusedUnfinished
	}
}

// refusedQueuedNudge records a try that ended without a delivery and is no
// failure of the nudge. It leaves the attempts alone, so it does not bring the
// dead letter nearer.
func refusedQueuedNudge(item queuedNudge, cause error, now time.Time) queuedNudge {
	item.RefusedTries++
	item.LastRefusedAt = now.UTC()
	item.LastRefusal = nudgeRefusalOf(cause)
	return item
}

// formatNudgeTries says what came of a pending nudge so far.
func formatNudgeTries(item queuedNudge) string {
	tries := fmt.Sprintf("attempts=%d  refused=%d", item.Attempts, item.RefusedTries)
	if item.LastRefusedAt.IsZero() {
		return tries
	}
	return fmt.Sprintf("%s  last=%s  reason=%q", tries, item.LastRefusedAt.UTC().Format(time.RFC3339), item.LastRefusal)
}
