package main

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"github.com/gastownhall/gascity/internal/citylayout"
	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/nudgequeue"
)

// The queue's own passes (tidyNudgeQueue) run with the queue locked and touch
// its file alone. A nudge that dies there, and one whose record could not be
// closed when it died, keeps an open shadow bead. This file closes those beads.
// Each is a store call, and a thousand can be due at once, so it is done after
// the queue has been released: whoever waits for the queue waits for no store.

// tidyNudgeQueue returns lapsed claims to pending, moves expired nudges to the
// dead letters, and drops what has been kept there for long enough. A dead
// letter whose shadow bead is still open stays, for repairNudgeShadows.
func tidyNudgeQueue(cityPath string, state *nudgeQueueState, now, deadline time.Time, clk clock.Clock) error {
	if err := recoverExpiredInFlightNudgesWithClock(state, nil, now, deadline, clk); err != nil {
		return err
	}
	if err := pruneExpiredQueuedNudgesWithClock(state, nil, now, deadline, clk); err != nil {
		return err
	}
	return pruneDeadQueuedNudgesWithClock(cityPath, state, nil, now, deadline, clk)
}

func owesShadowRepair(item queuedNudge) bool { return item.BeadID != "" && !item.ShadowSettled }

// nudgeShadowsOwed reports whether the queue names a shadow bead that still has
// to be closed.
func nudgeShadowsOwed(state *nudgeQueueState) bool {
	return slices.ContainsFunc(state.Dead, owesShadowRepair) ||
		slices.ContainsFunc(state.Tombstones, func(t nudgequeue.Tombstone) bool { return t.RepairPending })
}

// repairShadows closes the shadow beads the queue still names, for about as long
// as a foreground command has for it (nudgeEnqueueMaintenanceBudget, and what the
// store needs for one chunk). The caller must not hold the queue. What is not
// done, for want of time or because the store fails, is left to a later call.
func (m *nudgeMaintenanceStore) repairShadows(now time.Time, clk clock.Clock) {
	_ = repairNudgeShadows(m.cityPath, func() *nudgequeue.Store {
		m.ensureOpen()
		return m.front
	}, now, clk)
}

// repairNudgeShadows is repairShadows with the store given by front, which is
// called only when there is something to repair. One process repairs at a time:
// every poller and every enqueue comes by here, and they would all ask the store
// for the same beads.
func repairNudgeShadows(cityPath string, front func() *nudgequeue.Store, now time.Time, clk clock.Clock) error {
	owed, err := nudgequeue.LoadQueueOnly(cityPath)
	if err != nil || !nudgeShadowsOwed(&owed) {
		return err
	}
	release, mine, err := tryNudgeRepairLock(cityPath)
	if err != nil || !mine {
		return err
	}
	defer release()
	store := front()
	if store == nil {
		return nil
	}
	dead := slices.DeleteFunc(slices.Clone(owed.Dead), func(item queuedNudge) bool { return !owesShadowRepair(item) })
	settled, repairErr := settleDeadNudgeShadows(store, dead, clk.Now().Add(nudgeEnqueueMaintenanceBudget), clk)
	tombstones := nudgeQueueState{Tombstones: slices.Clone(owed.Tombstones)}
	pruneNudgeTombstones(cityPath, &tombstones, store, now, clk.Now().Add(nudgeEnqueueMaintenanceBudget), clk)
	if len(settled) == 0 && slices.Equal(tombstones.Tombstones, owed.Tombstones) {
		return repairErr
	}
	return errors.Join(repairErr, withNudgeQueueState(cityPath, func(state *nudgeQueueState) error {
		for i := range state.Dead {
			state.Dead[i].ShadowSettled = state.Dead[i].ShadowSettled || settled[state.Dead[i].ID]
		}
		// The pass above left the tombstones it did not get to in front, and
		// dropped receipts. The queue may have lost some since, and gained others,
		// which go last.
		kept := slices.DeleteFunc(slices.Clone(tombstones.Tombstones), func(t nudgequeue.Tombstone) bool {
			_, still := state.Tombstone(t.ID)
			return !still
		})
		added := slices.DeleteFunc(slices.Clone(state.Tombstones), func(t nudgequeue.Tombstone) bool {
			_, known := owed.Tombstone(t.ID)
			return known
		})
		state.Tombstones = slices.Concat(kept, added)
		return pruneDeadQueuedNudgesWithClock(cityPath, state, nil, now, clk.Now().Add(nudgeEnqueueMaintenanceBudget), clk)
	}))
}

// nudgeRepairChunk is how many shadow beads are read and closed together. The
// caller waits for a whole chunk, and a store can need a call or more for each
// bead of one, so it is small.
const nudgeRepairChunk = 50

// settleDeadNudgeShadows closes the shadow beads of dead letters, chunk by chunk
// until the deadline, and returns the ids of those that need nothing more. The
// first chunk is always tried, however slow the store is, or a slow store would
// never get to the end of the work. Each call begins at another place, so that a
// bead which cannot be closed and costs a call its time does not keep the same
// others waiting.
func settleDeadNudgeShadows(store *nudgequeue.Store, dead []queuedNudge, deadline time.Time, clk clock.Clock) (map[string]bool, error) {
	settled := make(map[string]bool, len(dead))
	if len(dead) > 1 {
		first := rand.IntN(len(dead))
		dead = slices.Concat(dead[first:], dead[:first])
	}
	var errs error
	for chunk := range slices.Chunk(dead, nudgeRepairChunk) {
		if err := settleNudgeShadowChunk(store, chunk, settled, deadline, clk); err != nil {
			errs = errors.Join(errs, err)
		}
		if clk.Now().After(deadline) {
			break
		}
	}
	return settled, errs
}

// settleNudgeShadowChunk reads the beads of a chunk together and closes together
// those that died the same way in the same pass, as after an operator's drop or
// a queue nobody read for a day. It adds the settled ones to settled.
func settleNudgeShadowChunk(store *nudgequeue.Store, chunk []queuedNudge, settled map[string]bool, deadline time.Time, clk clock.Clock) error {
	shadows, err := store.ShadowsByBead(chunk)
	if err != nil {
		return fmt.Errorf("reading the records of %d dead nudges: %w", len(chunk), err)
	}
	type death struct {
		state, reason, lastError string
		at, lastAttempt          time.Time
	}
	alike := make(map[death][]queuedNudge)
	// Beads that are gone, unreadable, or go by another id, and those of a batch
	// the store did not take whole. Each takes a look of its own.
	var single []queuedNudge
	for _, item := range chunk {
		shadow, found := shadows[item.ID]
		switch {
		case !found:
			single = append(single, item)
		case nudgequeue.IsTerminalState(shadow.State) && !shadow.Open:
			settled[item.ID] = true
		default:
			d := death{terminalStateForDeadQueuedNudge(item), terminalReasonForDeadQueuedNudge(item), item.LastError, item.DeadAt, item.LastAttemptAt}
			alike[d] = append(alike[d], item)
		}
	}
	tried := false
	late := func() bool { return tried && clk.Now().After(deadline) }
	var refused error
	for d, items := range alike {
		if late() {
			return refused
		}
		tried = true
		if err := store.TerminalizeTogether(items, d.state, d.reason, "", d.at); err != nil {
			refused = errors.Join(refused, err)
			single = append(single, items...)
			continue
		}
		for _, item := range items {
			settled[item.ID] = true
		}
	}
	// One at least is tried on its own, also when a refused batch took the time:
	// the batch fails again in the next call.
	tried = false
	for _, item := range single {
		if late() {
			return refused
		}
		tried = true
		settled[item.ID] = repairDeadQueuedNudge(store, item)
	}
	if !slices.ContainsFunc(single, func(item queuedNudge) bool { return !settled[item.ID] }) {
		// One by one the store took them all.
		return nil
	}
	return refused
}

// tryNudgeRepairLock takes the lock of the process that repairs shadow beads.
// mine is false while another holds it.
func tryNudgeRepairLock(cityPath string) (release func(), mine bool, err error) {
	path := citylayout.RuntimePath(cityPath, "nudges", "repair.lock")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, false, fmt.Errorf("creating nudge queue dir: %w", err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, false, fmt.Errorf("opening nudge repair lock: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("locking nudge repair: %w", err)
	}
	return func() { _ = f.Close() }, true, nil
}
