package nudgequeue

import (
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

const holdMaxAge = 48 * time.Hour

type holdState struct {
	SessionHolds  map[string]*SessionHold `json:"session_holds,omitempty"`
	HoldHistory   []HeldDelivery          `json:"hold_history,omitempty"`
	ReleasedHolds []releasedHold          `json:"released_holds,omitempty"`
	Deliveries    []HeldDelivery          `json:"deliveries,omitempty"`
}

type releasedHold struct {
	SessionID  string    `json:"session_id"`
	Since      time.Time `json:"since"`
	Reason     string    `json:"reason"`
	ReleasedAt time.Time `json:"released_at"`
}

// SessionHold owns arrivals in queue-lock order. Its pending items are outside
// normal retries, draft recovery, expiry, and dead-letter maintenance.
type SessionHold struct {
	Since          time.Time      `json:"since"`
	Reason         string         `json:"reason"`
	Pending        []HeldDelivery `json:"pending,omitempty"`
	ReleaseID      string         `json:"release_id,omitempty"`
	LeaseUntil     time.Time      `json:"lease_until,omitzero"`
	RecoveryCutoff time.Time      `json:"recovery_cutoff,omitzero"`
}

// HeldDelivery retains the original payload and attribution after disposition.
type HeldDelivery struct {
	SessionID      string    `json:"session_id"`
	Source         string    `json:"source"`
	Key            string    `json:"key,omitempty"`
	Message        string    `json:"message"`
	CreatedAt      time.Time `json:"created_at"`
	DeliveredAt    time.Time `json:"delivered_at,omitzero"`
	RequeuedAt     time.Time `json:"requeued_at,omitzero"`
	Outcome        string    `json:"outcome,omitempty"`
	Reason         string    `json:"reason,omitempty"`
	PossibleRepeat bool      `json:"possible_repeat,omitempty"`
}

// SetSessionHold stops delivery, preserving an existing hold's start and queue.
// A fresh hold request also fences out any release still in progress.
func SetSessionHold(cityPath, sessionID, reason string, now time.Time) error {
	return SetSessionHoldWithRecovery(cityPath, sessionID, reason, now, time.Time{})
}

// SetSessionHoldWithRecovery puts unanswered deliveries ahead of held arrivals
// in the same transaction that marks their original receipts. A zero cutoff
// means the session's transcript was unavailable.
func SetSessionHoldWithRecovery(cityPath, sessionID, reason string, now, cutoff time.Time) error {
	if sessionID == "" || strings.TrimSpace(reason) == "" {
		return errors.New("session hold requires a session ID and reason")
	}
	return WithState(cityPath, func(state *State) error {
		if state.SessionHolds == nil {
			state.SessionHolds = make(map[string]*SessionHold)
		}
		h := state.SessionHolds[sessionID]
		if h == nil {
			h = &SessionHold{Since: now.UTC()}
			state.SessionHolds[sessionID] = h
		}
		h.Reason, h.ReleaseID, h.LeaseUntil = reason, "", time.Time{}
		h.RecoveryCutoff = cutoff
		if !cutoff.IsZero() {
			for i := range state.Deliveries {
				d := &state.Deliveries[i]
				if d.SessionID == sessionID {
					h.recoverDelivery(d, now)
				}
			}
			h.orderRecoveries()
		}
		return nil
	})
}

// RecordDelivery keeps a successful receipt under the queue lock. A send
// started before a hold can finish after it, so check for that race here too.
func (state *State) RecordDelivery(d HeldDelivery) {
	if d.SessionID == "" || d.Source == "mail" {
		return
	}
	switch d.Outcome {
	case "accepted_for_injection", "injected", "delivered":
	default:
		return
	}
	if h := state.SessionHolds[d.SessionID]; h != nil && !h.RecoveryCutoff.IsZero() {
		h.recoverDelivery(&d, d.DeliveredAt)
		// A release owns its snapshot prefix until it checkpoints.
		if h.ReleaseID == "" {
			h.orderRecoveries()
		}
	}
	state.Deliveries = append(state.Deliveries, d)
}

func (h *SessionHold) recoverDelivery(d *HeldDelivery, now time.Time) {
	if !d.RequeuedAt.IsZero() || !d.DeliveredAt.After(h.RecoveryCutoff) || d.DeliveredAt.Before(now.Add(-holdMaxAge)) {
		return
	}
	d.RequeuedAt = now.UTC()
	recovered := *d
	recovered.Outcome = "re-queued"
	h.Pending = append(h.Pending, recovered)
}

func (h *SessionHold) orderRecoveries() {
	slices.SortStableFunc(h.Pending, func(a, b HeldDelivery) int {
		switch {
		case a.RequeuedAt.IsZero() && b.RequeuedAt.IsZero():
			return 0
		case a.RequeuedAt.IsZero():
			return 1
		case b.RequeuedAt.IsZero():
			return -1
		default:
			return a.CreatedAt.Compare(b.CreatedAt)
		}
	})
}

// HoldDelivery takes ownership only after the queue write has committed.
// An error must stop delivery: the caller cannot assume the session is live.
func HoldDelivery(cityPath string, item HeldDelivery) (bool, error) {
	if item.SessionID == "" || cityPath == "" {
		return false, nil
	}
	// The snapshot is atomically replaced. Avoid locking and rewriting the
	// city queue on the normal live path. Recheck under lock before appending.
	var state holdState
	_, err := loadHolds(cityPath, &state)
	if err != nil || state.SessionHolds[item.SessionID] == nil {
		return false, err
	}
	held := false
	err = WithState(cityPath, func(state *State) error {
		if h := state.SessionHolds[item.SessionID]; h != nil {
			h.Pending = append(h.Pending, item)
			held = true
		}
		return nil
	})
	return held && err == nil, err
}

// SessionHeld reports whether the session is held, from the snapshot that is
// atomically replaced. A hold can begin or end right after it, so who acts on the
// answer looks again under the queue lock.
func SessionHeld(cityPath, sessionID string) (bool, error) {
	var state holdState
	_, err := loadHolds(cityPath, &state)
	return err == nil && state.SessionHolds[sessionID] != nil, err
}

// HoldWaiting gives a hold the lines that waited for its session somewhere else
// when it began. They come before the arrivals that were sent after them. wait is
// the caller's own limit on the wait for the lock. All lines are the hold's or none.
func HoldWaiting(cityPath, sessionID string, lines []HeldDelivery, wait time.Duration) (bool, error) {
	if held, err := SessionHeld(cityPath, sessionID); err != nil || !held {
		return false, err
	}
	held := false
	err := WithStateWait(cityPath, wait, func(state *State) error {
		h := state.SessionHolds[sessionID]
		if h == nil {
			return nil
		}
		held = true
		for _, line := range lines {
			at := len(h.Pending)
			// A release owns its snapshot prefix until it checkpoints.
			for h.ReleaseID == "" && at > 0 && h.Pending[at-1].RequeuedAt.IsZero() && h.Pending[at-1].CreatedAt.After(line.CreatedAt) {
				at--
			}
			h.Pending = slices.Insert(h.Pending, at, line)
		}
		return nil
	})
	return held && err == nil, err
}

// ReplayTurn is one submission. The header carries a unique marker so a
// transport can distinguish its answer from a prior attempt's answer.
type ReplayTurn struct {
	Header  bool
	Message string
	ID      string
}

// ErrReplayLanded marks an error after a full paste. The release must stop,
// but the payload is already in the session and must not be sent again.
var ErrReplayLanded = errors.New("replay payload was pasted")

// ReleaseSessionHold replays one snapshot, including at most 49 payloads
// after the header. send waits for the turn to finish without the queue lock
// and wraps ErrReplayLanded if a later step fails after a full paste.
func ReleaseSessionHold(cityPath, sessionID string, now time.Time, send func(ReplayTurn) error) error {
	token := rand.Text()
	var snapshot *SessionHold
	err := WithState(cityPath, func(state *State) error {
		h := state.SessionHolds[sessionID]
		if h == nil {
			return nil
		}
		if h.ReleaseID != "" && h.LeaseUntil.After(time.Now()) {
			return errors.New("session release already running")
		}
		h.ReleaseID, h.LeaseUntil = token, time.Now().Add(releaseLease)
		snapshot = h
		return nil
	})
	if err != nil || snapshot == nil {
		return err
	}
	header, plan := planRelease(snapshot, now)
	turn := ReplayTurn{Header: true, Message: header, ID: token}
	for {
		sendErr := send(turn)
		n := 0
		if !turn.Header && (sendErr == nil || errors.Is(sendErr, ErrReplayLanded)) {
			n++
		}
		// Only an answered turn advances past adjacent listed entries.
		if sendErr == nil {
			for n < len(plan) && plan[n].Outcome == "listed" {
				n++
			}
		}
		done := sendErr != nil || n == len(plan)
		err = checkpointRelease(cityPath, sessionID, token, plan, n, sendErr == nil)
		if err != nil || done {
			return errors.Join(sendErr, err)
		}
		plan = plan[n:]
		turn = ReplayTurn{Message: plan[0].Message, ID: rand.Text()}
		if plan[0].PossibleRepeat {
			turn.Message = "[possible repeat: previous replay checkpoint incomplete] " + turn.Message
		}
	}
}

// Longer than a bounded turn. After a crash a later release can take over
// from the last committed prefix, without a lock spanning runtime calls.
const releaseLease = 15 * time.Minute

func checkpointRelease(cityPath, id, token string, plan []HeldDelivery, completed int, answered bool) error {
	return WithState(cityPath, func(state *State) error {
		h := state.SessionHolds[id]
		if h == nil || h.ReleaseID != token {
			return errors.New("session release superseded")
		}
		if len(plan) > len(h.Pending) {
			return errors.New("session hold lost its pending prefix")
		}
		state.HoldHistory = append(state.HoldHistory, plan[:completed]...)
		h.Pending = h.Pending[completed:]
		if completed < len(plan) {
			// Mark the next paste before leaving the lock. If its checkpoint
			// cannot be written, a retry must disclose the uncertainty. A
			// failed attempt restores the marker from before this release.
			h.Pending[0].PossibleRepeat = answered || plan[completed].PossibleRepeat
		}
		h.LeaseUntil = time.Now().Add(releaseLease)
		if !answered || completed == len(plan) {
			h.ReleaseID, h.LeaseUntil = "", time.Time{}
			if answered && len(h.Pending) == 0 {
				now := time.Now().UTC()
				resumeExpiry(state, id, h.Since, now)
				state.ReleasedHolds = append(state.ReleasedHolds, releasedHold{
					SessionID: id, Since: h.Since, Reason: h.Reason, ReleasedAt: now,
				})
				delete(state.SessionHolds, id)
			}
		}
		return nil
	})
}

// Existing ordinary items keep their remaining TTL across the pause. They
// do not belong to the hold's replay snapshot.
func resumeExpiry(state *State, id string, since, now time.Time) {
	for _, queue := range [][]Item{state.Pending, state.InFlight} {
		for i := range queue {
			item := &queue[i]
			start := since
			if item.CreatedAt.After(start) {
				start = item.CreatedAt
			}
			if item.SessionID == id && item.ExpiresAt.After(start) && now.After(start) {
				item.ExpiresAt = item.ExpiresAt.Add(now.Sub(start))
			}
		}
	}
}

func planRelease(h *SessionHold, now time.Time) (string, []HeldDelivery) {
	plan := slices.Clone(h.Pending)
	type identity struct{ source, key string }
	last := make(map[identity]int)
	for i, item := range plan {
		if item.Key != "" {
			last[identity{item.Source, item.Key}] = i
		}
	}
	listed := make(map[identity]int)
	count := 0
	for i := range plan {
		item := &plan[i]
		switch {
		case item.CreatedAt.Before(now.Add(-holdMaxAge)):
			item.Reason = "older than 48h"
		case item.Key != "" && last[identity{item.Source, item.Key}] != i:
			item.Reason = "superseded"
		case count >= 49:
			item.Reason = "over limit"
		default:
			item.Outcome = "replayed"
			count++
			continue
		}
		item.Outcome = "listed"
		listed[identity{item.Source, item.Reason}]++
	}
	var lines []string
	for k, n := range listed {
		lines = append(lines, fmt.Sprintf("%s: %d %s", k.source, n, k.key))
	}
	slices.Sort(lines)
	summary := "none"
	if len(lines) > 0 {
		summary = strings.Join(lines, ", ")
	}
	if h.RecoveryCutoff.IsZero() {
		summary += ". Earlier deliveries not recovered (transcript unavailable)"
	}
	return fmt.Sprintf("Session deliveries held from %s to %s. %d held, %d to replay. Not replayed: %s. Replies may be late.",
		h.Since.UTC().Format(time.RFC3339), now.UTC().Format(time.RFC3339), len(plan), count, summary), plan
}
