package session

import (
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
)

// MaxHeartbeatDuration bounds the held_until that one `gc runtime heartbeat`
// sets.
const MaxHeartbeatDuration = 12 * time.Hour

// SuspendHoldDuration is how far ahead `gc session suspend` sets held_until: in
// effect for ever. held_until minus this is the time of the suspend.
const SuspendHoldDuration = 100 * 365 * 24 * time.Hour

// IsSuspendHeldInfo reports a session that `gc session suspend` holds. Its
// sleep_intent says so until the drain ends: that, a kill, a city stop and the
// end of a wait clear the intent and keep held_until. So a hold further ahead
// than a heartbeat can set (plus an hour's clock skew) is a suspend too.
func IsSuspendHeldInfo(info Info, now time.Time) bool {
	heldUntil, err := time.Parse(time.RFC3339, strings.TrimSpace(info.HeldUntil))
	if err != nil || !heldUntil.After(now) {
		return false
	}
	return SleepReason(strings.TrimSpace(info.SleepIntent)) == SleepReasonUserHold ||
		heldUntil.After(now.Add(MaxHeartbeatDuration+time.Hour))
}

// EndedSuspendPatch clears what a suspend left on the row of a session that was
// started again since. It is empty where nothing is left, and where the suspend
// may still be in force.
//
// A row that reads awake, held and running can be a suspend whose drain is
// under way, so neither the state nor the process shows a resume. What does is
// a sleep recorded since the suspend and a start confirmed after that sleep: a
// sleep empties state_reason, and a start that is recorded as active fills it.
// The process is not asked, because a view of the runtime can lag behind a kill
// by another program. A row that reads asleep again gets no patch, whatever
// ended the session.
func EndedSuspendPatch(info Info, now time.Time) MetadataPatch {
	state := State(strings.TrimSpace(info.MetadataState))
	if (state != StateActive && state != StateAwake) || strings.TrimSpace(info.StateReason) != "creation_complete" {
		return nil
	}
	intent := SleepReason(strings.TrimSpace(info.SleepIntent)) == SleepReasonUserHold
	if (intent || IsSuspendHeldInfo(info, now)) && !sleptSinceSuspend(info, intent, now) {
		return nil
	}
	return suspendMarksPatch(info, now)
}

// sleptSinceSuspend reports a sleep recorded since the suspend whose hold info
// carries. Both times are whole seconds. Within one second a row that still has
// the suspend's intent was suspended last, because most sleeps clear it. A hold
// that a heartbeat shortened no longer tells when the suspend was, and a sleep
// ahead of the clock tells nothing.
func sleptSinceSuspend(info Info, intent bool, now time.Time) bool {
	heldUntil, heldErr := time.Parse(time.RFC3339, strings.TrimSpace(info.HeldUntil))
	sleptAt, sleptErr := time.Parse(time.RFC3339, strings.TrimSpace(info.SleptAt))
	if heldErr != nil || sleptErr != nil || sleptAt.After(now) || !heldUntil.After(now.Add(MaxHeartbeatDuration+time.Hour)) {
		return false
	}
	suspendedAt := heldUntil.Add(-SuspendHoldDuration)
	return sleptAt.After(suspendedAt) || (sleptAt.Equal(suspendedAt) && !intent)
}

// suspendMarksPatch clears the marks of a suspend that info carries: its hold,
// its intent and the sleep reason that its drain stored. It leaves the marks of
// a heartbeat, a wait, a quarantine and a pin.
func suspendMarksPatch(info Info, now time.Time) MetadataPatch {
	patch := MetadataPatch{}
	if IsSuspendHeldInfo(info, now) {
		patch["held_until"] = ""
	}
	if SleepReason(strings.TrimSpace(info.SleepIntent)) == SleepReasonUserHold {
		patch["sleep_intent"] = ""
	}
	if SleepReason(strings.TrimSpace(info.SleepReason)) == SleepReasonUserHold {
		patch["sleep_reason"] = ""
	}
	return patch
}

// endSuspendHold ends the suspend that b carried when its session was resumed:
// by a call that brought the runtime up, whatever asked for it, or by Attach,
// which is a documented way to resume a suspended session. A hold that outlived
// the resume would keep the session down after its next exit. If this write
// fails after a start that was recorded as active, the controller makes it good
// (EndedSuspendPatch).
func (m *Manager) endSuspendHold(id string, b *beads.Bead) error {
	patch := suspendMarksPatch(infoFromPersistedBead(*b), m.now())
	if len(patch) == 0 {
		return nil
	}
	if err := m.store.SetMetadataBatch(id, patch); err != nil {
		return fmt.Errorf("%w: ending the suspend of session %s: %w", ErrStateSync, id, err)
	}
	maps.Copy(b.Metadata, patch)
	return nil
}
