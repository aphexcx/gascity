package session

import (
	"fmt"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
)

// MaxHeartbeatDuration bounds the held_until that one `gc runtime heartbeat`
// sets.
const MaxHeartbeatDuration = 12 * time.Hour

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

// endSuspendHold ends the suspend that b carried when Attach brought its
// runtime up: attaching is a documented way to resume a suspended session, and
// a hold that outlived it would keep the session down after its next exit.
func (m *Manager) endSuspendHold(id string, b beads.Bead) error {
	if !IsSuspendHeldInfo(infoFromPersistedBead(b), m.now()) {
		return nil
	}
	if err := m.store.SetMetadataBatch(id, map[string]string{"held_until": "", "sleep_intent": ""}); err != nil {
		return fmt.Errorf("%w: ending the suspend of session %s: %w", ErrStateSync, id, err)
	}
	return nil
}
