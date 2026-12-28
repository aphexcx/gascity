package main

import (
	"errors"
	"fmt"
	"maps"
	"sync"
	"time"

	"github.com/gastownhall/gascity/internal/runtime"
)

// errNudgeSessionAtWork is the poller's answer for a session that is not at
// rest: nothing was claimed and nothing was typed. It is an ordinary state of a
// running session, so the loops put it on record and do not report it.
var errNudgeSessionAtWork = errors.New("the session is at work")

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
func (r *inputRests) wait(target nudgeTarget, sp runtime.Provider, quiescence time.Duration, lastActivity *time.Time) error {
	if lastActivity == nil || lastActivity.IsZero() {
		return fmt.Errorf("%w: it did not turn idle", errNudgeSessionAtWork)
	}
	active := fmt.Sprintf("it was active %s ago", max(nudgePollNow().Sub(*lastActivity), 0).Round(time.Second))
	looker, ok := sp.(runtime.InputRestProvider)
	if !ok || target.sessionName == "" {
		return fmt.Errorf("%w: %s", errNudgeSessionAtWork, active)
	}
	rest, err := looker.InputAtRest(target.sessionName)
	now := nudgePollNow()
	key := inputRestKey{target.cityPath, target.sessionName}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err != nil || !rest {
		delete(r.since, key)
	}
	switch {
	case errors.Is(err, runtime.ErrInteractionUnsupported):
		return fmt.Errorf("%w: %s", errNudgeSessionAtWork, active)
	case err != nil:
		return fmt.Errorf("%w: %s, and its input line could not be read: %w", errNudgeSessionAtWork, active, err)
	case !rest:
		return fmt.Errorf("%w: %s, and its input line is not at rest", errNudgeSessionAtWork, active)
	}
	since, seen := r.since[key]
	if !seen {
		since = now
		r.since[key] = now
	}
	if rested := now.Sub(since); rested < quiescence {
		return fmt.Errorf("%w: %s, and its input line has been at rest for %s of %s", errNudgeSessionAtWork, active, rested.Round(time.Second), quiescence)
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

// recordLook puts a look that found the session at work on the record of the
// nudges that wait for it, so that the queue shows that somebody came. Nothing
// was tried, so nothing is counted. A try records itself (refusedQueuedNudge).
func (u undeliveredNudges) recordLook(state *nudgeQueueState, now time.Time) {
	if !errors.Is(u.cause, errNudgeSessionAtWork) {
		return
	}
	for i, item := range state.Pending {
		if item.DeliverAfter.After(now) || !queuedNudgeClaimableForTarget(u.target, item, nil) {
			continue
		}
		state.Pending[i].LastRefusedAt = now.UTC()
		state.Pending[i].LastRefusal = u.cause.Error()
	}
}

// refusedQueuedNudge records a try that ended without a delivery and is no
// failure of the nudge. It leaves the attempts alone, so it does not bring the
// dead letter nearer.
func refusedQueuedNudge(item queuedNudge, refusal error, now time.Time) queuedNudge {
	item.RefusedTries++
	item.LastRefusedAt = now.UTC()
	item.LastRefusal = refusal.Error()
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
