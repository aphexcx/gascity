package main

import (
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/nudgequeue"
	"github.com/gastownhall/gascity/internal/runtime"
)

// This file records that queued nudges were delivered.
//
// By then their text is in the session and cannot be taken back, so a record
// that fails must not put them back in the queue as if nothing had happened:
//
//   - The queue's own files are the record. The nudges' shadow beads are closed
//     after it, and one that cannot be closed is owed (State.DeliveredShadows),
//     never a reason to send the text again. The nudge of a wait that a prompt
//     hook has shown is the one exception (settleHookWaits).
//   - A process that could not write the queue remembers the delivery and
//     records it with the next change it makes to the queue, a claim included
//     (withNudgeQueueState).
//   - If that process is gone too, nobody can say whether the text arrived. A
//     lost reminder is worse than a doubled one, so it is sent again, with a
//     note that it may be a repeat (Item.PossibleRepeat).

const possibleRepeatPrefix = "[possible repeat: an earlier delivery was not confirmed] "

// nudgeShadowCloseBudget bounds one pass over beads still to be closed. A bead
// write under way is not cut short.
const nudgeShadowCloseBudget = 10 * time.Second

// nudgeDelivery is a claimed bundle whose text has reached its session.
type nudgeDelivery struct {
	ids []string
	// recipient is the session that got the text. Empty means the session each
	// nudge was queued for.
	recipient      string
	outcome        string
	commitBoundary string
	at             time.Time
}

// record takes the delivered nudges off the queue, keeps their receipts, and
// returns the shadow beads it leaves to be closed. Recording a delivery again
// changes nothing.
func (d nudgeDelivery) record(state *nudgeQueueState) []nudgequeue.DeliveredShadow {
	var owed []nudgequeue.DeliveredShadow
	for _, item := range takeQueuedNudges(state, d.ids) {
		if d.outcome == "injected" || d.outcome == "injected_unobserved" {
			// The claim labels an item with the session that delivers it.
			key := item.DraftHoldKey()
			if h, ok := state.DraftHolds[key]; ok && h.Covers(key, item) {
				delete(state.DraftHolds, key)
			}
		}
		owed = append(owed, nudgequeue.DeliveredShadow{
			ID: item.ID, BeadID: item.BeadID, LastAttemptAt: item.LastAttemptAt, LastError: item.LastError,
			Outcome: d.outcome, CommitBoundary: d.commitBoundary, DeliveredAt: d.at.UTC(),
		})
		key := item.HoldKey
		if key == "" && item.Reference != nil && item.Reference.ID != "" {
			key = item.Reference.Kind + ":" + item.Reference.ID
		}
		state.RecordDelivery(nudgequeue.HeldDelivery{
			// An alias can resolve to a different session between enqueue and drain.
			SessionID: firstNonEmpty(d.recipient, item.SessionID), Message: item.Message, Source: item.Source, Key: key,
			Reference: item.Reference, CreatedAt: item.CreatedAt, DeliveredAt: d.at.UTC(), Outcome: d.outcome,
		})
	}
	state.OweDeliveredShadows(owed)
	return owed
}

// takeQueuedNudges removes the nudges named by ids from the queue. A claimed
// nudge whose lease ran out in the meantime is pending again.
func takeQueuedNudges(state *nudgeQueueState, ids []string) []queuedNudge {
	var taken []queuedNudge
	take := func(items []queuedNudge) []queuedNudge {
		kept := items[:0]
		for _, item := range items {
			if slices.Contains(ids, item.ID) {
				taken = append(taken, item)
				continue
			}
			kept = append(kept, item)
		}
		return kept
	}
	state.Pending = take(state.Pending)
	state.InFlight = take(state.InFlight)
	return taken
}

// unrecordedNudgeDeliveries holds, by city, the deliveries this process made
// and could not write to the queue.
var unrecordedNudgeDeliveries = struct {
	sync.Mutex
	byCity map[string][]*nudgeDelivery
}{byCity: make(map[string][]*nudgeDelivery)}

func rememberNudgeDelivery(cityPath string, d nudgeDelivery) {
	unrecordedNudgeDeliveries.Lock()
	defer unrecordedNudgeDeliveries.Unlock()
	unrecordedNudgeDeliveries.byCity[cityPath] = append(unrecordedNudgeDeliveries.byCity[cityPath], &d)
}

func rememberedNudgeDeliveries(cityPath string) []*nudgeDelivery {
	unrecordedNudgeDeliveries.Lock()
	defer unrecordedNudgeDeliveries.Unlock()
	return slices.Clone(unrecordedNudgeDeliveries.byCity[cityPath])
}

func forgetNudgeDeliveries(cityPath string, recorded []*nudgeDelivery) {
	if len(recorded) == 0 {
		return
	}
	unrecordedNudgeDeliveries.Lock()
	defer unrecordedNudgeDeliveries.Unlock()
	left := slices.DeleteFunc(unrecordedNudgeDeliveries.byCity[cityPath], func(d *nudgeDelivery) bool { return slices.Contains(recorded, d) })
	if len(left) == 0 {
		delete(unrecordedNudgeDeliveries.byCity, cityPath)
		return
	}
	unrecordedNudgeDeliveries.byCity[cityPath] = left
}

func ackQueuedNudges(cityPath string, ids []string, recipient ...string) error {
	return recordNudgeDelivery(cityPath, ids, "injected", "provider-nudge-return", firstNonEmpty(recipient...))
}

// recordNudgeDelivery records a delivery and then closes the nudges' shadow
// beads. It fails only if the queue could not be written, and then the next
// change this process makes to the queue records the delivery first.
func recordNudgeDelivery(cityPath string, ids []string, outcome, commitBoundary, recipient string) error {
	if len(ids) == 0 {
		return nil
	}
	d := nudgeDelivery{ids: ids, recipient: recipient, outcome: outcome, commitBoundary: commitBoundary, at: time.Now()}
	var owed []nudgequeue.DeliveredShadow
	if err := withNudgeQueueState(cityPath, func(state *nudgeQueueState) error {
		owed = d.record(state)
		return nil
	}); err != nil {
		rememberNudgeDelivery(cityPath, d)
		return fmt.Errorf("recording the delivery of %d nudges: %w", len(ids), err)
	}
	maint := nudgeMaintenanceStore{cityPath: cityPath}
	defer maint.close() //nolint:errcheck // best-effort
	if len(owed) > 0 {
		maint.ensureOpen()
		_, err := closeOwedNudgeShadows(cityPath, maint.front, owed, d.at, 0)
		warnNudgeShadowsLeft(err)
	}
	maint.repairShadows(d.at, clock.Real{})
	return nil
}

// ackHookNudges records what a prompt hook has shown, and returns the shadow
// beads it leaves to closeHookNudges. The hook can be stopped at any moment, and
// gc hook run shows its output all the same, because that is complete by now
// (endHookOutput). So the record comes before everything that can be slow, in the
// same step as the output (hookStep): a hook killed before it leaves the nudges
// claimed, and they are shown again. The queue's maintenance is left to others,
// as in claimHookNudgesForTarget. The nudges of waits are for settleHookWaits.
func ackHookNudges(cityPath string, shown []queuedNudge, recipient string) ([]nudgequeue.DeliveredShadow, error) {
	if len(shown) == 0 {
		return nil, nil
	}
	d := nudgeDelivery{ids: queuedNudgeIDs(shown), recipient: recipient, outcome: hookNudgeOutcome, commitBoundary: hookNudgeCommitBoundary, at: time.Now()}
	var owed []nudgequeue.DeliveredShadow
	err := withNudgeQueueState(cityPath, func(state *nudgeQueueState) error {
		owed = d.record(state)
		return nil
	})
	return owed, err
}

// closeHookNudges closes the shadow beads of the nudges a prompt hook has shown,
// in one batch. One that cannot be closed stays owed.
func closeHookNudges(cityPath string, store beads.NudgesStore, shown []queuedNudge, owed []nudgequeue.DeliveredShadow) {
	if store.Store == nil || len(shown) == 0 {
		return
	}
	err := nudgeFrontDoor(store).TerminalizeAll(shown, hookNudgeOutcome, "", hookNudgeCommitBoundary, time.Now())
	if err == nil {
		err = strikeNudgeShadows(cityPath, owed, nil)
	}
	warnNudgeShadowsLeft(err)
}

// splitWaitNudges separates the nudges of waits from the others.
func splitWaitNudges(items []queuedNudge) (others, waits []queuedNudge) {
	for _, item := range items {
		if item.Source == "wait" {
			waits = append(waits, item)
		} else {
			others = append(others, item)
		}
	}
	return others, waits
}

// settleHookWaits records that a prompt hook has shown the nudges of waits. Such
// a nudge leaves the queue only when its bead is closed: a hook that is stopped,
// or whose store fails, while it closes the bead leaves the nudge claimed. It
// comes back when the claim runs out, with the note of a possible repeat.
func settleHookWaits(cityPath string, store beads.NudgesStore, waits []queuedNudge, recipient string) error {
	if err := nudgeFrontDoor(store).TerminalizeAll(waits, hookNudgeOutcome, "", hookNudgeCommitBoundary, time.Now()); err != nil {
		return err
	}
	owed, err := ackHookNudges(cityPath, waits, recipient)
	if err != nil || store.Store == nil {
		return err
	}
	return strikeNudgeShadows(cityPath, owed, nil)
}

func warnNudgeShadowsLeft(err error) {
	if err != nil && nudgeWarningWriter != nil {
		fmt.Fprintf(nudgeWarningWriter, "gc nudge: warning: the nudges were delivered; their beads are closed later: %v\n", err) //nolint:errcheck
	}
}

// closeOwedNudgeShadows closes the beads of delivered nudges and strikes them
// off the queue's list. The bead writes are made without the queue's lock: a
// store that hangs must not keep others from recording what they delivered. A
// bead that could not be closed goes to the end of the list, so that it does
// not keep the others open. One still open after the time a dead letter is kept
// is struck off too, and the sweep of stale nudge beads takes it.
//
// It returns how many beads it closed, at most limit. Zero is no limit.
func closeOwedNudgeShadows(cityPath string, front *nudgequeue.Store, owed []nudgequeue.DeliveredShadow, now time.Time, limit int) (int, error) {
	deadline := time.Now().Add(nudgeShadowCloseBudget)
	var settled, stuck []nudgequeue.DeliveredShadow
	var failed error
	closed := 0
	for _, shadow := range owed {
		if !owedNudgeShadowIsClosable(shadow, now) {
			settled = append(settled, shadow)
			continue
		}
		if time.Now().After(deadline) || (limit > 0 && closed >= limit) {
			break
		}
		if err := closeDeliveredNudgeShadow(front, shadow); err != nil {
			if failed == nil {
				failed = err
			}
			stuck = append(stuck, shadow)
			continue
		}
		settled = append(settled, shadow)
		closed++
	}
	return closed, errors.Join(failed, strikeNudgeShadows(cityPath, settled, stuck))
}

// owedNudgeShadowIsClosable reports whether closeOwedNudgeShadows still closes
// the bead of a delivered nudge, and does not only strike it off.
func owedNudgeShadowIsClosable(shadow nudgequeue.DeliveredShadow, now time.Time) bool {
	return shadow.DeliveredAt.Add(nudgequeue.DeadLetterRetention).After(now)
}

// countOwedNudgeShadows returns what closeOwedNudgeShadows would close.
func countOwedNudgeShadows(owed []nudgequeue.DeliveredShadow, now time.Time, limit int) int {
	closable := 0
	for _, shadow := range owed {
		if owedNudgeShadowIsClosable(shadow, now) {
			closable++
		}
	}
	if limit > 0 {
		return min(closable, limit)
	}
	return closable
}

// strikeNudgeShadows takes the settled beads off the queue's list and puts the
// stuck ones last.
func strikeNudgeShadows(cityPath string, settled, stuck []nudgequeue.DeliveredShadow) error {
	if len(settled)+len(stuck) == 0 {
		return nil
	}
	has := func(shadows []nudgequeue.DeliveredShadow, shadow nudgequeue.DeliveredShadow) bool {
		// A nudge can be queued again under its id, with a bead of its own.
		return slices.ContainsFunc(shadows, func(s nudgequeue.DeliveredShadow) bool { return s.ID == shadow.ID && s.BeadID == shadow.BeadID })
	}
	return withNudgeQueueState(cityPath, func(state *nudgeQueueState) error {
		var left, last []nudgequeue.DeliveredShadow
		for _, shadow := range state.DeliveredShadows {
			switch {
			case has(settled, shadow):
			case has(stuck, shadow):
				last = append(last, shadow)
			default:
				left = append(left, shadow)
			}
		}
		state.DeliveredShadows = slices.Concat(left, last)
		return nil
	})
}

func closeDeliveredNudgeShadow(front *nudgequeue.Store, shadow nudgequeue.DeliveredShadow) error {
	if front == nil {
		return fmt.Errorf("closing the bead of nudge %q: no bead store", shadow.ID)
	}
	item := queuedNudge{ID: shadow.ID, BeadID: shadow.BeadID, LastAttemptAt: shadow.LastAttemptAt, LastError: shadow.LastError}
	if err := front.Terminalize(item, shadow.Outcome, "", shadow.CommitBoundary, shadow.DeliveredAt); err != nil {
		return fmt.Errorf("closing the bead of nudge %q: %w", shadow.ID, err)
	}
	return nil
}

// notePossibleRepeats returns items with a note on each one that an earlier
// delivery may already have brought. It leaves items itself unchanged.
func notePossibleRepeats(items []queuedNudge) []queuedNudge {
	noted := slices.Clone(items)
	for i := range noted {
		if noted[i].PossibleRepeat {
			noted[i].Message = possibleRepeatPrefix + noted[i].Message
		}
	}
	return noted
}

// mayBeUnsentPaste reports whether a refused delivery of a possible repeat may
// have met the earlier delivery's own paste, still unsent in the input line.
// The runtime submits such a paste only for the text it was made from. A
// refusal that did not see a text in the line says nothing about one: sending
// the text without its note could then paste it as a second, unmarked copy.
func mayBeUnsentPaste(items []queuedNudge, err error) bool {
	if errors.Is(err, runtime.ErrNudgePasteUnseen) || !slices.ContainsFunc(items, func(item queuedNudge) bool { return item.PossibleRepeat }) {
		return false
	}
	var owner *runtime.NudgeRetryOwnerError
	if errors.As(err, &owner) {
		return owner.ID == nudgequeue.DeliveryIdentity(items)
	}
	return errors.Is(err, runtime.ErrNudgeDraftUnowned) || errors.Is(err, runtime.ErrNudgeDraftUnmatched)
}
