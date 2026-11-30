package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"
)

// orderTrackingRetentionLaneTrigger names the retention lane's passes in
// safeTick's panic report.
const orderTrackingRetentionLaneTrigger = "order-tracking-retention"

// orderTrackingRetentionPassBudget is the time one retention pass may run. It
// sits under the 15-minute interval, so a pass ends before the next is due, and
// over the longest pass measured at seven-day retention (575 seconds). A pass
// the budget cuts deletes nothing more; the next pass lists what is left.
const orderTrackingRetentionPassBudget = 10 * time.Minute

// errOrderTrackingRetentionBudgetSpent is the cause a pass's context carries
// when the pass budget, not a stop, ended it.
var errOrderTrackingRetentionBudgetSpent = errors.New("order-tracking retention pass budget spent")

// The values of cut= on the retention pass line.
const (
	orderTrackingRetentionCutNone    = "none"
	orderTrackingRetentionCutBudget  = "budget"
	orderTrackingRetentionCutStopped = "stopped"
)

// orderTrackingRetentionLane runs the closed order-tracking retention pass
// (runOrderTrackingRetentionWatchdog) on a goroutine of its own.
//
// The pass lists every closed order-tracking bead of every store and deletes
// up to orderTrackingRetentionWatchdogDeleteBudget of them, one bead and several
// store calls at a time, so a pass can take minutes. On its own goroutine
// nothing on the supervisor's loop waits on it — not order dispatch, the ticks,
// the nudge wake-up nor readiness — and the pass budget bounds it.
//
// The zero value is ready to use: run() starts the goroutine and stops it, and
// a directly-constructed runtime can run a pass by hand.
type orderTrackingRetentionLane struct {
	// pass is held for the whole of one pass, and taking it with TryLock is the
	// overlap guard: a pass asked for while one runs returns at once. The lane's
	// one goroutine never stacks its own passes; the guard is for a pass run by
	// hand or by a test beside it.
	pass sync.Mutex
	// last is when the last pass began. fsSkips and fsLogged are the lane's own
	// FS-pressure episode, apart from the tick's. Only the holder of pass reads
	// or writes these three.
	last     time.Time
	fsSkips  int
	fsLogged bool

	// mu guards the goroutine's lifecycle.
	mu      sync.Mutex
	cancel  context.CancelFunc
	done    chan struct{}
	stopped bool

	// Seams with production defaults, set by tests before the lane runs: poll
	// (zero: backstopPollInterval), fsPressure (nil: currentFSPressureStatus) and
	// armBudget (nil: time.AfterFunc; it returns the timer's stop).
	poll       time.Duration
	fsPressure func(io.Writer) (fsPressureStatus, bool)
	armBudget  func(time.Duration, func()) func() bool
}

// startOrderTrackingRetentionLane starts the retention lane's goroutine. The
// goroutine runs a pass at once, so a restart prunes as soon as the city is
// ready, and then asks every poll interval whether the next is due. run() calls
// it once, after the city reports started. A lane already started, or already
// stopped, is left as it is.
func (cr *CityRuntime) startOrderTrackingRetentionLane(ctx context.Context) {
	lane := &cr.orderTrackingRetention
	lane.mu.Lock()
	defer lane.mu.Unlock()
	if lane.done != nil || lane.stopped {
		return
	}
	poll := lane.poll
	if poll <= 0 {
		poll = backstopPollInterval
	}
	laneCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	lane.cancel, lane.done = cancel, done
	go func() {
		defer close(done)
		cr.runOrderTrackingRetentionLoop(laneCtx, poll)
	}()
}

// cancelOrderTrackingRetentionLane cancels the retention lane without waiting,
// and returns the channel that closes when its goroutine has exited, or nil for
// a lane never started. Safe to call more than once; a lane canceled before it
// starts never starts.
func (cr *CityRuntime) cancelOrderTrackingRetentionLane() <-chan struct{} {
	lane := &cr.orderTrackingRetention
	lane.mu.Lock()
	defer lane.mu.Unlock()
	lane.stopped = true
	if lane.cancel == nil {
		return nil
	}
	lane.cancel()
	return lane.done
}

// stopOrderTrackingRetentionLane cancels the retention lane and waits for its
// goroutine to exit. The wait is at most the store call in flight: the pass
// checks its context before each list and each delete, and no store call is cut
// in the middle.
func (cr *CityRuntime) stopOrderTrackingRetentionLane() {
	if done := cr.cancelOrderTrackingRetentionLane(); done != nil {
		<-done
	}
}

// runOrderTrackingRetentionLoop is the lane's goroutine: a pass now, then one
// every poll that finds a pass due, until ctx ends.
func (cr *CityRuntime) runOrderTrackingRetentionLoop(ctx context.Context, poll time.Duration) {
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	for {
		cr.safeTick(func() { cr.runOrderTrackingRetentionWatchdog(ctx, time.Now()) }, orderTrackingRetentionLaneTrigger)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// beginPass takes the lane's pass slot. It reports false, without waiting, when
// another pass holds it.
func (l *orderTrackingRetentionLane) beginPass() bool { return l.pass.TryLock() }

// endPass releases the pass slot.
func (l *orderTrackingRetentionLane) endPass() { l.pass.Unlock() }

// due reports whether a pass is due at now: none has begun, or the last began
// one interval ago or more. The caller holds the pass slot.
func (l *orderTrackingRetentionLane) due(now time.Time) bool {
	return l.last.IsZero() || now.Sub(l.last) >= orderTrackingRetentionWatchdogInterval
}

// budgeted returns the context one pass runs under, and the function that
// releases it. The context ends when ctx does — the lane stopping — or when the
// pass budget is spent, whichever is first; the budget's end carries
// errOrderTrackingRetentionBudgetSpent as its cause.
func (l *orderTrackingRetentionLane) budgeted(ctx context.Context) (context.Context, func()) {
	passCtx, cancel := context.WithCancelCause(ctx)
	arm := l.armBudget
	if arm == nil {
		arm = func(d time.Duration, f func()) func() bool { return time.AfterFunc(d, f).Stop }
	}
	stopTimer := arm(orderTrackingRetentionPassBudget, func() { cancel(errOrderTrackingRetentionBudgetSpent) })
	return passCtx, func() {
		stopTimer()
		cancel(nil)
	}
}

// orderTrackingRetentionCut names what ended a pass early, for the pass line:
// none when the sweep finished its work, else budget or stopped by the cause
// its context carries.
func orderTrackingRetentionCut(passCtx context.Context, cut bool) string {
	if !cut {
		return orderTrackingRetentionCutNone
	}
	if errors.Is(context.Cause(passCtx), errOrderTrackingRetentionBudgetSpent) {
		return orderTrackingRetentionCutBudget
	}
	return orderTrackingRetentionCutStopped
}

// orderTrackingRetentionShedForFSPressure reports whether a due pass is put off
// for FS pressure, the policy the tick applies to itself: while pressure reads
// high the pass is put off for at most maxConsecutiveFSPressureSkips polls in a
// row, with one line per episode, and then it runs so retention cannot starve. A pass put off is
// not stamped, so it runs at the first poll after the pressure eases. The count
// is the lane's own; the tick's is never touched. The caller holds the pass
// slot.
func (cr *CityRuntime) orderTrackingRetentionShedForFSPressure(lane *orderTrackingRetentionLane) bool {
	read := lane.fsPressure
	if read == nil {
		read = currentFSPressureStatus
	}
	status, ok := read(cr.stderr)
	if !ok || !status.High || lane.fsSkips >= maxConsecutiveFSPressureSkips {
		lane.fsSkips, lane.fsLogged = 0, false
		return false
	}
	lane.fsSkips++
	if !lane.fsLogged && cr.stderr != nil {
		fmt.Fprintf(cr.stderr, "%s: order-tracking retention watchdog: FS pressure high (some avg60=%.2f > threshold=%.1f), putting the pass off for at most %d polls\n", //nolint:errcheck // best-effort stderr
			cr.logPrefix, status.Avg60, status.Threshold, maxConsecutiveFSPressureSkips)
	}
	lane.fsLogged = true
	return true
}

// logOrderTrackingRetentionPass writes the one line every pass that reaches the
// stores ends with: how long it took, how much of that was listing, what it
// deleted and what, if anything, cut it short.
func (cr *CityRuntime) logOrderTrackingRetentionPass(took time.Duration, sweep orderTrackingRetentionSweep, cut string) {
	if cr.stderr == nil {
		return
	}
	fmt.Fprintf(cr.stderr, "%s: order-tracking retention watchdog: pass took=%s list=%s deleted=%d cut=%s\n", //nolint:errcheck // best-effort stderr
		cr.logPrefix, took.Round(time.Millisecond), sweep.list.Round(time.Millisecond), sweep.deleted, cut)
}
