package session

import (
	"fmt"
	"strings"
	"time"
)

// WakeRequestResult reports the outcome of a sling-safe wake request recorded
// by Store.RequestWakeOnly.
type WakeRequestResult struct {
	// Recorded is true when this call wrote wake_request=explicit to the
	// session row.
	Recorded bool
	// AlreadyRequested is true when the session row already carries an explicit
	// wake that is not served yet (ExplicitWakeUnserved), so no duplicate store
	// write was performed.
	AlreadyRequested bool
	// SkippedReason names why no wake request was recorded (for example:
	// "closed", "closing", "archived", "suspended", "held", "quarantined", or
	// "wait-hold"). Empty when Recorded or AlreadyRequested is true.
	SkippedReason string
	// Info is the pre-request projected snapshot of the session bead.
	Info Info
}

// ExplicitWakeUnserved reports whether info carries an explicit wake request
// that a start still has to answer. Only the preparation of a start clears the
// request (PreWakePatch), so one that found its session running stays on the
// row. The run it was made in has served it, and it must not wake the session
// from the sleep that ends that run.
//
// The sleep begins with the first stamp after the last start. A drain stamps
// drain_at before it stops the runtime, and slept_at only when a later look
// finds the runtime gone. A request between the two found no session.
//
// A request that cannot be placed in time counts as unserved: the next start
// clears it.
func ExplicitWakeUnserved(info Info) bool {
	if strings.TrimSpace(info.WakeRequest) != string(WakeCauseExplicit) {
		return false
	}
	requested, ok := parseWakeTime(info.WakeRequestedAt)
	if !ok {
		return true
	}
	started, _ := parseWakeTime(info.CreationCompleteAt)
	var slept time.Time
	for _, raw := range []string{info.DrainAt, info.SuspendedAt, info.SleptAt} {
		if t, ok := parseWakeTime(raw); ok && !t.Before(started) && (slept.IsZero() || t.Before(slept)) {
			slept = t
		}
	}
	return !requested.Before(slept)
}

func parseWakeTime(raw string) (time.Time, bool) {
	t, err := time.Parse(time.RFC3339, strings.TrimSpace(raw))
	return t, err == nil
}

// RequestWakeOnly records an explicit wake request (wake_request=explicit and
// wake_requested_at) on an asleep or drained session bead and touches nothing
// else. Unlike WakeSession, it never clears holds, quarantines, wait holds, or
// suspended state, and never cancels open waits.
//
// Calling RequestWakeOnly twice on the same session bead is idempotent: once
// an unserved wake_request=explicit is present, subsequent calls issue zero
// store writes and preserve the original wake_requested_at timestamp. A request
// that an earlier awake interval served is recorded anew.
func (s *Store) RequestWakeOnly(id string, now time.Time) (WakeRequestResult, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	b, err := s.store.Get(id)
	if err != nil {
		return WakeRequestResult{}, err
	}
	if !IsSessionBeadOrRepairable(b) {
		return WakeRequestResult{}, fmt.Errorf("%w: %s", ErrNotSessionBead, id)
	}
	info := infoFromPersistedBead(b)

	lcInput := LifecycleInputFromMetadata(b.Status, b.Metadata)
	lcInput.Now = now
	view := ProjectLifecycle(lcInput)

	if reason := wakeOnlySkipReason(view, b.Metadata); reason != "" {
		return WakeRequestResult{SkippedReason: reason, Info: info}, nil
	}

	if ExplicitWakeUnserved(info) {
		return WakeRequestResult{AlreadyRequested: true, Info: info}, nil
	}

	patch := RequestExplicitWakePatch(string(WakeCauseExplicit), now)
	if err := s.store.SetMetadataBatch(b.ID, patch); err != nil {
		return WakeRequestResult{}, err
	}
	return WakeRequestResult{Recorded: true, Info: info}, nil
}

func wakeOnlySkipReason(view LifecycleView, meta map[string]string) string {
	if state, conflict := lifecycleWakeConflictState(view); conflict {
		return state
	}
	if view.BaseState == BaseStateArchived {
		return string(BaseStateArchived)
	}
	if view.BaseState == BaseStateSuspended {
		return string(BaseStateSuspended)
	}
	if view.HasBlocker(BlockerHeld) {
		return string(BlockerHeld)
	}
	if view.HasBlocker(BlockerQuarantined) || strings.TrimSpace(meta["state"]) == "quarantined" {
		return string(BlockerQuarantined)
	}
	if wh := strings.TrimSpace(meta["wait_hold"]); wh != "" && !strings.EqualFold(wh, "false") {
		return string(SleepReasonWaitHold)
	}
	sleepReason := SleepReason(strings.TrimSpace(meta["sleep_reason"]))
	switch sleepReason {
	case SleepReasonWaitHold:
		return string(SleepReasonWaitHold)
	case SleepReasonUserHold:
		if strings.TrimSpace(meta["held_until"]) == "" {
			return string(BlockerHeld)
		}
	case SleepReasonQuarantine, SleepReasonRateLimit, SleepReasonContextChurn:
		if strings.TrimSpace(meta["quarantined_until"]) == "" {
			return string(BlockerQuarantined)
		}
	}
	return ""
}
