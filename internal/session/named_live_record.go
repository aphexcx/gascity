package session

import (
	"errors"
	"fmt"
	"strings"

	"github.com/gastownhall/gascity/internal/beads"
)

// CanonicalConfiguredNamedSessionRecord reads the bead id names, in one store
// read, and returns its session record when that bead is spec's canonical
// holder by the first and strictest rule FindCanonicalNamedSessionBead
// applies: an open, continuity-eligible session bead flagged as a configured
// named session with spec's identity. Its session_name must also be spec's
// runtime name, so the record is the one the runtime of that name belongs to.
//
// It lets a caller that already holds the id from the live runtime (the
// GC_SESSION_ID the runtime carries) skip LookupConfiguredNamedSession, whose
// metadata queries scan the wisp tier on a bd-backed store. ok is false, with
// no error, for an empty id, an absent bead or a bead that fails the rule: the
// caller then takes the full lookup. A store read error is returned.
func CanonicalConfiguredNamedSessionRecord(store beads.Store, spec NamedSessionSpec, id string) (Info, bool, error) {
	id = strings.TrimSpace(id)
	identity := NormalizeNamedSessionTarget(spec.Identity)
	sessionName := strings.TrimSpace(spec.SessionName)
	if store == nil || id == "" || identity == "" || sessionName == "" {
		return Info{}, false, nil
	}
	b, err := store.Get(id)
	if err != nil {
		if errors.Is(err, beads.ErrNotFound) {
			return Info{}, false, nil
		}
		return Info{}, false, fmt.Errorf("looking up session %q: %w", id, err)
	}
	if !IsSessionBeadOrRepairable(b) || b.Status == "closed" || !NamedSessionContinuityEligible(b) {
		return Info{}, false, nil
	}
	if !IsNamedSessionBead(b) || NamedSessionIdentity(b) != identity {
		return Info{}, false, nil
	}
	if strings.TrimSpace(b.Metadata["session_name"]) != sessionName {
		return Info{}, false, nil
	}
	normalizeEmptyType(&b)
	return infoFromPersistedBead(b), true, nil
}
