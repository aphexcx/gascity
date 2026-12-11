package session

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
)

// WakeRequestResult reports the outcome of a sling-safe wake request recorded
// by Store.RequestWakeOnly.
type WakeRequestResult struct {
	// Recorded is true when this call wrote wake_request=explicit to the
	// session row.
	Recorded bool
	// AlreadyRequested is true when wake_request=explicit was already set on
	// the session row, so no duplicate store write was performed.
	AlreadyRequested bool
	// SkippedReason names why no wake request was recorded (for example:
	// "closed", "closing", "archived", "suspended", "held", "quarantined", or
	// "wait-hold"). Empty when Recorded or AlreadyRequested is true.
	SkippedReason string
	// Info is the pre-request projected snapshot of the session bead.
	Info Info
}

// RequestWakeOnly records an explicit wake request (wake_request=explicit and
// wake_requested_at) on an asleep or drained session bead and touches nothing
// else. Unlike WakeSession, it never clears holds, quarantines, wait holds, or
// suspended state, and never cancels open waits.
//
// Calling RequestWakeOnly twice on the same session bead is idempotent: once
// wake_request=explicit is present, subsequent calls issue zero store writes
// and preserve the original wake_requested_at timestamp.
func (s *Store) RequestWakeOnly(id string, now time.Time) (WakeRequestResult, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	const maxCASAttempts = 4
	cw, diag, resolveErr := beads.ResolveConditionalWriter(s.store.Store)
	if resolveErr != nil {
		return WakeRequestResult{}, resolveErr
	}
	allowUnsupportedFallback := false
	if cw == nil && diag == nil {
		// Unstamped wrappers or off-mode stores: preserve CAS when the store
		// directly implements ConditionalWriter, falling back to plain writes
		// if it answers ErrConditionalWriteUnsupported.
		if fallbackCW, ok := beads.ConditionalWriterFor(s.store.Store); ok {
			cw = fallbackCW
			allowUnsupportedFallback = true
		}
	}
	for attempt := 0; attempt < maxCASAttempts; attempt++ {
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

		if strings.TrimSpace(b.Metadata["wake_request"]) == string(WakeCauseExplicit) {
			return WakeRequestResult{AlreadyRequested: true, Info: info}, nil
		}

		patch := RequestExplicitWakePatch(string(WakeCauseExplicit), now)
		if cw != nil {
			err = cw.UpdateIfMatch(b.ID, b.Revision, beads.UpdateOpts{Metadata: patch})
			if err == nil {
				return WakeRequestResult{Recorded: true, Info: info}, nil
			}
			if beads.IsPreconditionFailed(err) {
				// Row changed concurrently (e.g. hold installed or session activated);
				// re-read and re-evaluate eligibility before deciding.
				continue
			}
			if errors.Is(err, beads.ErrConditionalWriteUnsupported) && allowUnsupportedFallback {
				if err := s.store.SetMetadataBatch(b.ID, patch); err != nil {
					return WakeRequestResult{}, err
				}
				return WakeRequestResult{Recorded: true, Info: info}, nil
			}
			return WakeRequestResult{}, err
		}
		if err := s.store.SetMetadataBatch(b.ID, patch); err != nil {
			return WakeRequestResult{}, err
		}
		return WakeRequestResult{Recorded: true, Info: info}, nil
	}
	return WakeRequestResult{}, fmt.Errorf("requesting explicit wake for %s: concurrent update conflict", id)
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
	switch view.BaseState {
	case BaseStateAsleep, BaseStateDrained, BaseStateStopped, BaseStateFailedCreate, BaseStateNone:
		// Eligible non-live states that can receive a narrow explicit wake request.
	default:
		return string(view.BaseState)
	}
	return ""
}
