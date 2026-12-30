// Package nudgequeue manages the persisted deferred-nudge queue.
package nudgequeue

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/gastownhall/gascity/internal/citylayout"
	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/fsys"
)

// wakeSocketPathLimit caps the canonical socket path length below the
// platform sockaddr_un limit (108 bytes on Linux, 104 on macOS). Matches
// the controllerSocketPathLimit pattern in cmd/gc/controller.go.
const wakeSocketPathLimit = 100

// Reference links a queued nudge back to the object that produced it.
type Reference struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
}

// Refusal is the fixed word on record for what kept a nudge from its session.
// Every user of the machine can read the queue file, and a runtime's error may
// quote the screen, such as the command that a permission prompt asks about. So
// an error's text never goes on record as a refusal, only one of these words.
type Refusal string

// The words of a [Refusal].
const (
	RefusedPermissionPrompt Refusal = "a permission prompt waits for an answer"
	RefusedDialog           Refusal = "a dialog waits for an answer"
	RefusedPromptHooks      Refusal = "a prompt's hooks run"
	RefusedTurn             Refusal = "a turn runs"
	RefusedStopHooks        Refusal = "a turn's stop hooks run"
	RefusedInput            Refusal = "the input line is not free"
	RefusedUnseenPaste      Refusal = "an earlier paste is not on the screen"
	RefusedNoInput          Refusal = "no input line is on the screen"
	RefusedRestTooShort     Refusal = "the input line has only just come to rest"
	RefusedActive           Refusal = "the session is active"
	RefusedLookFailed       Refusal = "the look at the screen failed"
	RefusedSessionGone      Refusal = "the session is gone"
	RefusedNoReason         Refusal = "the runtime gave no reason"
	RefusedUnfinished       Refusal = "gc could not finish the try"
)

// Error makes a refusal a cause that a caller can wrap and find again.
func (r Refusal) Error() string { return string(r) }

// Item is a persisted deferred nudge.
type Item struct {
	ID                string     `json:"id"`
	BeadID            string     `json:"bead_id,omitempty"`
	OriginID          string     `json:"origin_id,omitempty"`
	ReplayID          string     `json:"replay_id,omitempty"`
	ReplayedAt        time.Time  `json:"replayed_at,omitempty"`
	DismissedAt       time.Time  `json:"dismissed_at,omitempty"`
	Agent             string     `json:"agent"`
	SessionID         string     `json:"session_id,omitempty"`
	SessionName       string     `json:"session_name,omitempty"`
	ReservationID     string     `json:"reservation_id,omitempty"`
	BlockedBy         string     `json:"blocked_by,omitempty"`
	ContinuationEpoch string     `json:"continuation_epoch,omitempty"`
	Source            string     `json:"source"`
	HoldKey           string     `json:"hold_key,omitempty"`
	Message           string     `json:"message"`
	Reference         *Reference `json:"reference,omitempty"`
	CreatedAt         time.Time  `json:"created_at"`
	DeliverAfter      time.Time  `json:"deliver_after"`
	ExpiresAt         time.Time  `json:"expires_at"`
	Attempts          int        `json:"attempts,omitempty"`
	DraftHoldAttempts int        `json:"draft_hold_attempts,omitempty"`
	FirstAttemptAt    time.Time  `json:"first_attempt_at,omitempty"`
	LastAttemptAt     time.Time  `json:"last_attempt_at,omitempty"`
	LastError         string     `json:"last_error,omitempty"`
	ClaimedAt         time.Time  `json:"claimed_at,omitempty"`
	LeaseUntil        time.Time  `json:"lease_until,omitempty"`
	DeadAt            time.Time  `json:"dead_at,omitempty"`
	// RefusedTries counts the tries that ended without a delivery and were no
	// failure of the item. Mostly the session turned them away: a prompt's hooks
	// ran, its input line held something else, a permission prompt stood. The
	// dead letter does not count them.
	RefusedTries int `json:"refused_tries,omitempty"`
	// LastRefusedAt and LastRefusal are of the newest of them, or of a later look
	// that found the session at work and tried nothing.
	LastRefusedAt time.Time `json:"last_refused_at,omitzero"`
	LastRefusal   Refusal   `json:"last_refusal,omitempty"`
	// PossibleRepeat marks an item whose claim ran out with no outcome
	// recorded. Its text may have reached the session, so the next delivery
	// says that it may be a repeat.
	PossibleRepeat bool `json:"possible_repeat,omitempty"`
	// ShadowSettled records that a maintenance pass has seen this dead letter's
	// shadow bead closed, or gone. A closed shadow stays closed, so later passes
	// do not read it again.
	ShadowSettled bool `json:"shadow_settled,omitempty"`
}

// DeliveryIdentity identifies a stable batch independently of its text and
// ordering. Surviving members retain their already-attempted batch identity.
func DeliveryIdentity(items []Item) string {
	if len(items) == 0 {
		return ""
	}
	if id := items[0].ReservationID; id != "" {
		shared := true
		for _, item := range items[1:] {
			shared = shared && item.ReservationID == id
		}
		if shared {
			return id
		}
	}
	if len(items) == 1 {
		return items[0].ID
	}
	ids := make([]string, len(items))
	for i := range items {
		ids[i] = items[i].ID
	}
	sort.Strings(ids)
	digest := sha256.Sum256([]byte(strings.Join(ids, "\x00")))
	return fmt.Sprintf("batch-%x", digest)
}

// Tombstone preserves terminalization intent after a dead letter's payload expires.
// Pending repairs have no expiry; repaired receipts remain for DispositionRetention.
type Tombstone struct {
	ID             string     `json:"id"`
	BeadID         string     `json:"bead_id,omitempty"`
	Agent          string     `json:"agent"`
	SessionID      string     `json:"session_id,omitempty"`
	Source         string     `json:"source"`
	Reference      *Reference `json:"reference,omitempty"`
	TerminalState  string     `json:"terminal_state"`
	TerminalReason string     `json:"terminal_reason"`
	TerminalAt     time.Time  `json:"terminal_at"`
	DeletedAt      time.Time  `json:"deleted_at"`
	RepairPending  bool       `json:"repair_pending"`
	RepairedAt     time.Time  `json:"repaired_at,omitempty"`
}

// DeliveredShadow is a delivered nudge whose shadow bead still has to be closed.
// The queue records it in the transaction that takes the nudge off the queue, so
// the delivery stands whatever becomes of the bead write, and a later pass can
// close the bead with the delivery's own outcome. A Tombstone cannot say this:
// a wait reads one as the failure of its reminder.
type DeliveredShadow struct {
	ID             string    `json:"id"`
	BeadID         string    `json:"bead_id,omitempty"`
	LastAttemptAt  time.Time `json:"last_attempt_at,omitzero"`
	LastError      string    `json:"last_error,omitempty"`
	Outcome        string    `json:"outcome"`
	CommitBoundary string    `json:"commit_boundary,omitempty"`
	DeliveredAt    time.Time `json:"delivered_at"`
}

// DraftHold records the current preserved-input episode for a session. The
// session fields name the session whose composer refused delivery. Items lists
// the queued items that met the refusal; their own routing is left unchanged.
type DraftHold struct {
	SessionID         string    `json:"session_id,omitempty"`
	ContinuationEpoch string    `json:"continuation_epoch,omitempty"`
	Since             time.Time `json:"since"`
	NotifiedAt        time.Time `json:"notified_at,omitzero"`
	NotifyLease       time.Time `json:"notify_lease,omitzero"`
	// PasteUnseen marks a hold on an empty composer: an earlier paste was
	// accepted and never shown. The runtime ends that hold by itself.
	PasteUnseen bool     `json:"paste_unseen,omitempty"`
	Items       []string `json:"items,omitempty"`
}

// MatchesSession checks the available generation fence. Unfenced legacy
// items inherit the hold of the runtime session that actually claimed them.
func (h DraftHold) MatchesSession(id, epoch string) bool {
	return (id == "" || h.SessionID == "" || h.SessionID == id) &&
		(epoch == "" || h.ContinuationEpoch == "" || h.ContinuationEpoch == epoch)
}

// Covers reports whether a queued item keeps the hold filed under key open:
// the item met the refusal, or it is addressed to the hold's own session and
// waits behind the items that did. A waiting item that no claim has returned
// can lack a session name; its session fence then says whose it is.
func (h DraftHold) Covers(key string, item Item) bool {
	if slices.Contains(h.Items, item.ID) {
		return true
	}
	if !h.MatchesSession(item.SessionID, item.ContinuationEpoch) {
		return false
	}
	return item.DraftHoldKey() == key ||
		(item.SessionName == "" && item.SessionID != "" && item.SessionID == h.SessionID)
}

// DraftHoldKey groups claimed items by the pane's session, including unfenced
// items addressed by alias. Older items can lack a runtime session name.
func (item Item) DraftHoldKey() string {
	if item.SessionName != "" {
		return item.SessionName
	}
	if item.SessionID != "" {
		return item.SessionID
	}
	return item.Agent
}

// BacklogNotice tracks one alert until a session's queue drains. A retry
// keeps the original item ID as its mail filing key even if that item expires.
type BacklogNotice struct {
	SessionID string    `json:"session_id,omitempty"`
	Agent     string    `json:"agent"`
	ItemID    string    `json:"item_id"`
	RetryAt   time.Time `json:"retry_at"`
	Sent      bool      `json:"sent,omitempty"`
}

// State combines the queue with its separately persisted session holds and
// delivered shadows.
type State struct {
	holdState             `json:"-"`
	DeliveredShadows      []DeliveredShadow        `json:"-"`
	BacklogNotices        map[string]BacklogNotice `json:"backlog_notices,omitempty"`
	DraftHolds            map[string]DraftHold     `json:"draft_holds,omitempty"`
	Pending               []Item                   `json:"pending,omitempty"`
	InFlight              []Item                   `json:"in_flight,omitempty"`
	Dead                  []Item                   `json:"dead,omitempty"`
	Tombstones            []Tombstone              `json:"tombstones,omitempty"`
	ReservationReleases   []ReservationRelease     `json:"reservation_releases,omitempty"`
	ReservationGeneration uint64                   `json:"reservation_generation,omitempty"`

	// DispatchSkips counts, by reason, how many times the supervisor
	// dispatch tick's per-session loop has silently skipped a target
	// without delivering (see dispatchAllQueuedNudges in cmd/gc). It is a
	// running total since this state file was first created; there is no
	// reset/rotation. Persisted here (rather than kept in-process) so it
	// stays visible to a `gc nudge status` invocation running in a
	// different process than the supervisor that incremented it.
	DispatchSkips map[string]int64 `json:"dispatch_skips,omitempty"`
}

// ReservationRelease is durable cleanup intent for an ended retry owner.
// Invalidate revokes recovery of a paste whose attempted batch lost members.
// RetireReceipt removes its acknowledgement only when no members remain.
type ReservationRelease struct {
	SessionName   string `json:"session_name"`
	ReservationID string `json:"reservation_id"`
	Invalidate    bool   `json:"invalidate,omitempty"`
	RetireReceipt bool   `json:"retire_receipt,omitempty"`
	Generation    uint64 `json:"generation"`
}

// ReservationInvalidated checks durable cancellation before a provider recovers
// an earlier paste. Read failures must prevent automatic submission.
func ReservationInvalidated(cityPath, session, id string) (bool, error) {
	state, err := LoadState(cityPath)
	if err != nil {
		return false, err
	}
	for _, release := range state.ReservationReleases {
		if release.SessionName == session && release.ReservationID == id && release.Invalidate {
			return true, nil
		}
	}
	return false, nil
}

// AcknowledgeReservationReleases retires successful cleanups without erasing a
// newer request that arrived while the provider was processing the snapshot.
func AcknowledgeReservationReleases(cityPath string, completed []ReservationRelease) error {
	return WithState(cityPath, func(state *State) error {
		remaining := state.ReservationReleases[:0]
		for _, release := range state.ReservationReleases {
			matched := false
			for _, done := range completed {
				matched = matched || release == done
			}
			if !matched {
				remaining = append(remaining, release)
			}
		}
		state.ReservationReleases = remaining
		return nil
	})
}

func recordEndedReservations(state *State, previous []Item) {
	type member struct {
		id, session, reservation string
		created                  time.Time
	}
	key := func(item Item) member { return member{item.ID, item.SessionName, item.ReservationID, item.CreatedAt} }
	active := make(map[member]bool)
	owners := make(map[string]bool)
	for _, items := range [][]Item{state.Pending, state.InFlight} {
		for _, item := range items {
			active[key(item)] = true
			owners[item.SessionName+"\x00"+item.ReservationID] = true
		}
	}
	seen := make(map[string]bool)
	for _, item := range previous {
		owner := item.SessionName + "\x00" + item.ReservationID
		if active[key(item)] || seen[owner] || item.SessionName == "" || item.ReservationID == "" || item.LastAttemptAt.IsZero() {
			continue
		}
		seen[owner] = true
		state.ReservationGeneration++
		release := ReservationRelease{SessionName: item.SessionName, ReservationID: item.ReservationID, Invalidate: true, RetireReceipt: !owners[owner], Generation: state.ReservationGeneration}
		found := false
		for i, pending := range state.ReservationReleases {
			if pending.SessionName == release.SessionName && pending.ReservationID == release.ReservationID {
				release.Invalidate = release.Invalidate || pending.Invalidate
				state.ReservationReleases[i] = release
				found = true
				break
			}
		}
		if !found {
			state.ReservationReleases = append(state.ReservationReleases, release)
		}
	}
}

// Tombstone returns the retained terminalization intent for an expired payload.
func (state *State) Tombstone(id string) (Tombstone, bool) {
	if state != nil {
		for _, item := range state.Tombstones {
			if item.ID == id {
				return item, true
			}
		}
	}
	return Tombstone{}, false
}

// OweDeliveredShadows adds delivered nudges whose beads are to be closed. A
// nudge recorded before keeps one record, the latest.
func (state *State) OweDeliveredShadows(owed []DeliveredShadow) {
	for _, shadow := range owed {
		state.DeliveredShadows = slices.DeleteFunc(state.DeliveredShadows, func(known DeliveredShadow) bool { return known.ID == shadow.ID })
		state.DeliveredShadows = append(state.DeliveredShadows, shadow)
	}
}

// DeliveredShadow returns the record of a delivered nudge whose bead is not
// closed yet.
func (state *State) DeliveredShadow(id string) (DeliveredShadow, bool) {
	if state != nil {
		for _, shadow := range state.DeliveredShadows {
			if shadow.ID == id {
				return shadow, true
			}
		}
	}
	return DeliveredShadow{}, false
}

// SortState orders items deterministically inside each queue bucket.
func SortState(state *State) {
	sort.SliceStable(state.Pending, func(i, j int) bool {
		if !state.Pending[i].DeliverAfter.Equal(state.Pending[j].DeliverAfter) {
			return state.Pending[i].DeliverAfter.Before(state.Pending[j].DeliverAfter)
		}
		if !state.Pending[i].CreatedAt.Equal(state.Pending[j].CreatedAt) {
			return state.Pending[i].CreatedAt.Before(state.Pending[j].CreatedAt)
		}
		return state.Pending[i].ID < state.Pending[j].ID
	})
	sort.SliceStable(state.InFlight, func(i, j int) bool {
		if !state.InFlight[i].LeaseUntil.Equal(state.InFlight[j].LeaseUntil) {
			return state.InFlight[i].LeaseUntil.Before(state.InFlight[j].LeaseUntil)
		}
		if !state.InFlight[i].ClaimedAt.Equal(state.InFlight[j].ClaimedAt) {
			return state.InFlight[i].ClaimedAt.Before(state.InFlight[j].ClaimedAt)
		}
		return state.InFlight[i].ID < state.InFlight[j].ID
	})
	sort.SliceStable(state.Dead, func(i, j int) bool {
		if !state.Dead[i].DeadAt.Equal(state.Dead[j].DeadAt) {
			return state.Dead[i].DeadAt.Before(state.Dead[j].DeadAt)
		}
		if !state.Dead[i].CreatedAt.Equal(state.Dead[j].CreatedAt) {
			return state.Dead[i].CreatedAt.Before(state.Dead[j].CreatedAt)
		}
		return state.Dead[i].ID < state.Dead[j].ID
	})
}

// ClaimDueBatch claims one target's stable delivery batch, recording its shared
// LastAttemptAt before delivery. That identity survives lease recovery and keeps
// fresh arrivals from changing its formatted payload. An in-flight batch or a
// retry still in backoff holds later items without spending their attempts.
func ClaimDueBatch(state *State, now time.Time, lease time.Duration, match func(Item) bool) []Item {
	for _, item := range state.Pending {
		if state.SessionHolds[item.SessionID] != nil && match(item) {
			return nil
		}
	}
	for _, item := range state.InFlight {
		if match(item) {
			return nil
		}
	}
	var retryAt time.Time
	for _, item := range state.Pending {
		if match(item) && !item.LastAttemptAt.IsZero() && (retryAt.IsZero() || item.LastAttemptAt.Before(retryAt)) {
			retryAt = item.LastAttemptAt
		}
	}
	// A deferred batch names the retry owner holding its composer. Give that
	// owner's intact batch the next turn, retaining both batches' identities.
	for _, item := range state.Pending {
		if !match(item) || !item.LastAttemptAt.Equal(retryAt) || item.BlockedBy == "" {
			continue
		}
		for _, owner := range state.Pending {
			if match(owner) && (owner.ReservationID == item.BlockedBy || owner.ID == item.BlockedBy) {
				retryAt = owner.LastAttemptAt
				break
			}
		}
		break
	}
	var claimed []Item
	ids := make(map[string]bool)
	for _, item := range state.Pending {
		if !match(item) || !item.LastAttemptAt.Equal(retryAt) {
			continue
		}
		if item.DeliverAfter.After(now) {
			if !retryAt.IsZero() {
				return nil
			}
			continue
		}
		item.ClaimedAt = now.UTC()
		item.LeaseUntil = now.Add(lease).UTC()
		// Persist the batch identity before any delivery side effect. A process
		// can exit after pasting but before it records an unconfirmed result.
		if item.LastAttemptAt.IsZero() {
			if item.FirstAttemptAt.IsZero() && item.Attempts == 0 {
				item.FirstAttemptAt = now.UTC()
			}
			item.LastAttemptAt = now.UTC()
		}
		claimed = append(claimed, item)
		ids[item.ID] = true
	}
	// Retry backoffs replace DeliverAfter, so it cannot define payload order.
	sort.Slice(claimed, func(i, j int) bool {
		if !claimed[i].CreatedAt.Equal(claimed[j].CreatedAt) {
			return claimed[i].CreatedAt.Before(claimed[j].CreatedAt)
		}
		return claimed[i].ID < claimed[j].ID
	})
	pending := state.Pending[:0]
	for _, item := range state.Pending {
		if !ids[item.ID] {
			pending = append(pending, item)
		}
	}
	state.Pending = pending
	identity := DeliveryIdentity(claimed)
	for i := range claimed {
		claimed[i].ReservationID = identity
	}
	state.InFlight = append(state.InFlight, claimed...)
	SortState(state)
	return claimed
}

// ClaimFreshBatch is ClaimDueBatch for a consumer that hands a nudge's text to
// the agent without reading the pane: the text drains (gc nudge drain, with
// and without --inject). It claims only a batch no delivery has been attempted
// for.
//
// An item whose LastAttemptAt is set has been claimed before, or was queued
// after a live attempt pasted it. A delivery through tmux may have left its
// text in the input line, unsent or submitted, with the marks that say whose
// it is. Only a consumer that reads the pane under the item's delivery
// identity can settle that: it submits the waiting paste, or acknowledges a
// line the earlier Enter emptied. A text drain that claimed the item would
// hand the text over a second time and acknowledge it, and leave the paste
// in the line with no owner.
//
// While such an item is pending for the target nothing is claimed, the hold
// ClaimDueBatch gives a retry that is still in backoff: the attempted batch
// keeps its turn before fresh items, and the two keep their order.
//
// The claim itself leaves no attempt stamp. ClaimDueBatch stamps the batch
// before any delivery side effect because a process can exit after pasting;
// this consumer pastes nothing. Without the stamp, a drain that is stopped
// between its claim and its acknowledgement (a hook at its timeout) leaves a
// fresh item once its lease runs out, and the next drain hands it over: a
// stamped one would wait for the poller, with every fresh item behind it, on
// the word of a tmux attempt that was never made. A failure the drain records
// (a write error) still counts an attempt and stamps it.
func ClaimFreshBatch(state *State, now time.Time, lease time.Duration, match func(Item) bool) []Item {
	// first keeps what each pending item had as its first attempt: a deferral
	// that typed nothing can have set it without a last attempt.
	first := make(map[string]time.Time)
	for _, item := range state.Pending {
		if !match(item) {
			continue
		}
		if !item.LastAttemptAt.IsZero() {
			return nil
		}
		first[item.ID] = item.FirstAttemptAt
	}
	claimed := ClaimDueBatch(state, now, lease, match)
	// Every item claimed here had no last attempt (checked above), so the
	// stamps ClaimDueBatch put on it are this claim's own: take them back.
	unstamp := func(item *Item) {
		if before, ok := first[item.ID]; ok {
			item.FirstAttemptAt, item.LastAttemptAt = before, time.Time{}
		}
	}
	ids := make(map[string]bool, len(claimed))
	for i := range claimed {
		unstamp(&claimed[i])
		ids[claimed[i].ID] = true
	}
	for i := range state.InFlight {
		if ids[state.InFlight[i].ID] {
			unstamp(&state.InFlight[i])
		}
	}
	return claimed
}

// DefaultLockWait bounds how long WithState waits to acquire the
// queue's exclusive flock before giving up with a descriptive error
// (ga-2kzci3 FR1/FR2). Set to 4x nudgeEnqueueMaintenanceBudget (cmd/gc,
// 2s), per NFR2 -- sized against normal uncontended turnaround, so it
// doesn't false-trigger under ordinary contention while still failing fast
// enough to diagnose in seconds, not the multi-minute hangs this fix
// replaces. A holder writes the queue file and, when it acknowledges or
// supersedes a nudge, closes that nudge's shadow bead. The beads of dead letters
// are closed after the lock is given back (cmd/gc, repairNudgeShadows).
const DefaultLockWait = 8 * time.Second

// ErrLockTimeout is in the error of a change whose wait for the queue lock ran
// out. The change did not run and nothing was written, so it can be tried again.
var ErrLockTimeout = errors.New("timed out")

// WithState locks, loads, mutates, and atomically rewrites the queue state.
// The wait to acquire the lock is bounded to DefaultLockWait
// (ga-2kzci3 FR1/FR2); a caller that needs a different budget uses
// WithStateWait.
func WithState(cityPath string, fn func(*State) error) error {
	return WithStateWait(cityPath, DefaultLockWait, fn)
}

// WithStateWait is WithState with the caller's own limit on the wait for the
// lock. When the limit passes, the error is an ErrLockTimeout.
func WithStateWait(cityPath string, wait time.Duration, fn func(*State) error) error {
	return withStateBounded(cityPath, wait, clock.Real{}, fn)
}

// nudgeQueueLockPollInterval is how often withStateBounded retries a
// non-blocking lock acquisition while waiting for its budget to expire.
const nudgeQueueLockPollInterval = 10 * time.Millisecond

// withStateBounded is WithState's bounded-wait implementation, callable
// directly by a caller that needs a different timeout budget than
// WithState's default -- e.g. the supervisor dispatch tick, which must keep
// cycling other sessions even when the queue is contended (ga-2kzci3
// FR1/FR2). flock offers no notification API, so the bound is enforced by
// polling LOCK_EX|LOCK_NB against clk until either the lock is acquired or
// the budget elapses.
func withStateBounded(cityPath string, waitTimeout time.Duration, clk clock.Clock, fn func(*State) error) error {
	dir := filepath.Dir(StatePath(cityPath))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("creating nudge queue dir: %w", err)
	}

	lockFile, err := os.OpenFile(LockPath(cityPath), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("opening nudge queue lock: %w", err)
	}
	defer lockFile.Close() //nolint:errcheck

	deadline := clk.Now().Add(waitTimeout)
	for {
		lockErr := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if lockErr == nil {
			break
		}
		if !errors.Is(lockErr, syscall.EWOULDBLOCK) {
			return fmt.Errorf("locking nudge queue: %w", lockErr)
		}
		if !clk.Now().Before(deadline) {
			return fmt.Errorf("locking nudge queue: %w waiting %s for lock", ErrLockTimeout, waitTimeout)
		}
		// Deliberately real time while the deadline above is evaluated
		// against clk: a caller passing a non-advancing clock.Fake against a
		// held lock would poll here forever, never reaching its deadline.
		time.Sleep(nudgeQueueLockPollInterval)
	}
	defer syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN) //nolint:errcheck

	state, previousQueue, err := takeInSetAside(cityPath)
	if err != nil {
		return err
	}
	previousHolds, err := loadBesideQueue(cityPath, &state)
	if err != nil {
		return err
	}
	previousShadows := slices.Clone(state.DeliveredShadows)
	previous := append(append([]Item(nil), state.Pending...), state.InFlight...)
	receipts := len(state.Deliveries)
	if err := fn(&state); err != nil {
		return err
	}
	if len(state.Deliveries) > receipts {
		if err := state.archiveReceipts(dir); err != nil {
			return err
		}
	}
	recordEndedReservations(&state, previous)
	for key, notice := range state.BacklogNotices {
		waiting := func(item Item) bool {
			if item.SessionID != "" {
				return item.SessionID == notice.SessionID
			}
			if item.SessionName != "" {
				return item.SessionName == key
			}
			return item.Agent == notice.Agent
		}
		if !slices.ContainsFunc(state.Pending, waiting) && !slices.ContainsFunc(state.InFlight, waiting) {
			delete(state.BacklogNotices, key)
		}
	}
	if len(state.DraftHolds) != 0 {
		// A hold lasts while a queued item still waits on it.
		queued := make(map[string]bool)
		for _, items := range [][]Item{state.Pending, state.InFlight} {
			for _, item := range items {
				queued[item.ID] = true
			}
		}
		for key, hold := range state.DraftHolds {
			waiting := func(item Item) bool { return hold.Covers(key, item) }
			if !slices.ContainsFunc(state.Pending, waiting) && !slices.ContainsFunc(state.InFlight, waiting) {
				delete(state.DraftHolds, key)
				continue
			}
			hold.Items = slices.DeleteFunc(slices.Clone(hold.Items), func(id string) bool { return !queued[id] })
			state.DraftHolds[key] = hold
		}
	}
	// A delivery is a fact whatever becomes of the queue's own file, so it is
	// saved first: a nudge is never off the queue with its bead forgotten.
	if !slices.Equal(state.DeliveredShadows, previousShadows) {
		if err := saveDeliveredShadows(cityPath, state.DeliveredShadows); err != nil {
			return err
		}
	}
	if _, err := writeQueue(cityPath, state, previousQueue); err != nil {
		return err
	}
	// Persist any expiry changes before lifting a hold. A failed hold
	// write leaves the previous pending prefix and its replay marker intact.
	if previousHolds == nil && len(state.SessionHolds)+len(state.HoldHistory)+len(state.ReleasedHolds)+len(state.Deliveries) == 0 {
		return nil
	}
	holds, err := json.Marshal(state.holdState)
	if err != nil {
		return fmt.Errorf("marshal session holds: %w", err)
	}
	if !bytes.Equal(holds, previousHolds) {
		if err := fsys.WriteFileAtomic(fsys.OSFS{}, holdPath(cityPath), holds, 0o600); err != nil {
			return fmt.Errorf("write session holds: %w", err)
		}
	}
	return nil
}

// archiveReceipts keeps old payloads out of the frequently rewritten snapshot.
// Save whole hours past the replay window before committing the new snapshot.
// A crash between writes leaves the original intact and the same batch hashes
// to the same file on retry.
func (state *State) archiveReceipts(dir string) error {
	cutoff := state.Deliveries[len(state.Deliveries)-1].DeliveredAt.Add(-holdMaxAge).Truncate(time.Hour)
	var older []HeldDelivery
	active := state.Deliveries[:0]
	for _, d := range state.Deliveries {
		if d.DeliveredAt.Before(cutoff) {
			older = append(older, d)
		} else {
			active = append(active, d)
		}
	}
	if len(older) == 0 {
		return nil
	}
	data, err := json.Marshal(older)
	if err != nil {
		return fmt.Errorf("encoding delivery receipts: %w", err)
	}
	dir = filepath.Join(dir, "receipts")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("creating receipt archive: %w", err)
	}
	path := filepath.Join(dir, fmt.Sprintf("%x.json", sha256.Sum256(data)))
	if err := fsys.WriteFileIfContentOrModeChangedAtomic(fsys.OSFS{}, path, data, 0o600); err != nil {
		return fmt.Errorf("archiving delivery receipts: %w", err)
	}
	state.Deliveries = active
	return nil
}

// LoadState reads all snapshots without taking the writer lock.
func LoadState(cityPath string) (State, error) {
	state, err := loadQueue(cityPath)
	if err != nil {
		return State{}, err
	}
	if _, err := loadBesideQueue(cityPath, &state); err != nil {
		return State{}, err
	}
	return state, nil
}

// LoadQueueOnly reads state.json without reading holds.json or taking the
// writer lock. Callers that only inspect Pending, InFlight, Dead, or
// DraftHolds can use this to avoid parsing holds.json on every poll tick.
func LoadQueueOnly(cityPath string) (State, error) {
	return loadQueue(cityPath)
}

// loadBesideQueue adds what the snapshots beside the queue file hold to state,
// and returns the text of the holds.
func loadBesideQueue(cityPath string, state *State) (holdData []byte, err error) {
	if holdData, err = loadHolds(cityPath, &state.holdState); err != nil {
		return nil, err
	}
	if state.DeliveredShadows, err = loadDeliveredShadows(cityPath); err != nil {
		return nil, err
	}
	return holdData, nil
}

// deliveredPath is a file of its own for the reason holdPath is one. A writer
// that does not know the delivered shadows would drop them from state.json, and
// a wait would then queue a reminder again that it has already got.
func deliveredPath(cityPath string) string {
	return citylayout.RuntimePath(cityPath, "nudges", "delivered.json")
}

func loadDeliveredShadows(cityPath string) ([]DeliveredShadow, error) {
	data, err := os.ReadFile(deliveredPath(cityPath))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read delivered nudges: %w", err)
	}
	var shadows []DeliveredShadow
	if err := json.Unmarshal(data, &shadows); err != nil {
		return nil, fmt.Errorf("parse delivered nudges: %w", err)
	}
	return shadows, nil
}

func saveDeliveredShadows(cityPath string, shadows []DeliveredShadow) error {
	data, err := json.Marshal(shadows)
	if err != nil {
		return fmt.Errorf("marshal delivered nudges: %w", err)
	}
	if err := fsys.WriteFileAtomic(fsys.OSFS{}, deliveredPath(cityPath), data, 0o600); err != nil {
		return fmt.Errorf("write delivered nudges: %w", err)
	}
	return nil
}

// loadQueue reads the queue for a caller without its lock, with the nudges set
// aside among the pending ones. They are read before the queue file: a change
// that takes them in meanwhile writes that file first, so each of them is found in
// one place or the other. A file that cannot be taken in is passed over; the
// queue's next change deals with it.
func loadQueue(cityPath string) (State, error) {
	files, err := readSetAside(cityPath)
	if err != nil {
		return State{}, err
	}
	state, _, err := readQueue(cityPath)
	if err != nil {
		return State{}, err
	}
	for _, file := range files {
		if news, _ := state.judgeAside(file); news == asideNew {
			state.Pending = append(state.Pending, file.item)
		}
	}
	SortState(&state)
	return state, nil
}

// readQueue reads the queue file alone, and returns its text too.
func readQueue(cityPath string) (State, []byte, error) {
	data, err := os.ReadFile(StatePath(cityPath))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return State{}, nil, fmt.Errorf("read nudge queue: %w", err)
	}
	var state State
	if len(data) != 0 {
		if err := json.Unmarshal(data, &state); err != nil {
			return State{}, nil, fmt.Errorf("parse nudge queue: %w", err)
		}
	}
	for _, items := range [][]Item{state.Pending, state.InFlight} {
		for i := range items {
			item := &items[i]
			// Older queues shortened the lifetime on a preserved-draft retry.
			// Only the live queues carry forward that attempt and its original TTL.
			if item.DraftHoldAttempts == 0 && item.Attempts > 0 && !item.CreatedAt.IsZero() &&
				strings.HasSuffix(item.LastError, fmt.Sprintf("; after %d attempts; resolve the preserved pane input before retrying", item.Attempts)) {
				item.DraftHoldAttempts = 1                          // only the last attempt is known to have been a hold
				item.ExpiresAt = item.CreatedAt.Add(24 * time.Hour) // original TTL of these legacy records
			}
		}
	}
	SortState(&state)
	return state, data, nil
}

// writeQueue writes the queue file unless its text is previous already, and
// returns the text.
func writeQueue(cityPath string, state State, previous []byte) ([]byte, error) {
	data, err := json.Marshal(state)
	if err != nil {
		return nil, fmt.Errorf("marshal nudge queue: %w", err)
	}
	data = append(data, '\n')
	if !bytes.Equal(data, previous) {
		if err := fsys.WriteFileAtomic(fsys.OSFS{}, StatePath(cityPath), data, 0o644); err != nil {
			return nil, fmt.Errorf("write nudge queue: %w", err)
		}
	}
	return data, nil
}

// StatePath returns the persisted queue state path for a city.
func StatePath(cityPath string) string {
	return citylayout.RuntimePath(cityPath, "nudges", "state.json")
}

// Older queue writers replace state.json with only the fields they know.
// Keep holds, delivery outcomes and completed holds together across upgrades.
func holdPath(cityPath string) string {
	return citylayout.RuntimePath(cityPath, "nudges", "holds.json")
}

// CheckHolds verifies that a due-work probe can read the holds snapshot.
// A claim still checks the current holds under the queue lock.
func CheckHolds(cityPath string) error {
	_, err := loadHolds(cityPath, &holdState{})
	return err
}

func loadHolds(cityPath string, state *holdState) ([]byte, error) {
	data, err := os.ReadFile(holdPath(cityPath))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read session holds: %w", err)
	}
	if err := json.Unmarshal(data, state); err != nil {
		return nil, fmt.Errorf("parse session holds: %w", err)
	}
	return data, nil
}

// LockPath returns the queue state lock path for a city.
func LockPath(cityPath string) string {
	return citylayout.RuntimePath(cityPath, "nudges", "state.lock")
}

// WakeSocketPath returns the path to the supervisor nudge-dispatcher wake
// socket. Producers connect to this path after enqueue to trigger immediate
// dispatch; the supervisor listens on it when daemon.nudge_dispatcher is
// "supervisor".
//
// Preserves the legacy `<city>/.gc/runtime/nudges/wake.sock` location for
// short city paths but falls back to a deterministic short temp-path
// when the legacy pathname is too close to the platform sockaddr_un
// limit. Mirrors the controllerSocketPath pattern in cmd/gc/controller.go.
func WakeSocketPath(cityPath string) string {
	legacy := citylayout.RuntimePath(cityPath, "nudges", "wake.sock")
	if len(legacy) <= wakeSocketPathLimit {
		return legacy
	}
	canonical, err := filepath.Abs(cityPath)
	if err != nil {
		canonical = cityPath
	}
	canonical = filepath.Clean(canonical)
	sum := sha256.Sum256([]byte(canonical))
	return filepath.Join("/tmp", "gascity-nudge", fmt.Sprintf("%x.sock", sum[:16]))
}
