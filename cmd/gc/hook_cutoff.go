package main

import (
	"fmt"
	"os"
	"os/signal"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/gastownhall/gascity/internal/nudgequeue"
)

// gc hook run stops a hook whose time is up in two steps: it asks (TERM), and
// kills what is still there hookStopGrace later. A stopped hook can be anywhere,
// also in a store call that nothing can cancel, so it does not try to unwind. It
// gives back the nudges it has claimed and not shown, and its process ends.
//
// The nudges of a hook that is killed all the same stay claimed until the claim
// runs out.

// hookStopGrace is how long a hook has between the two steps: enough to wait for
// another process that is writing the nudge queue, or to finish a claim that
// found an expired nudge and mails about it (nudgeDeadLetterMailBudget).
const hookStopGrace = nudgeDeadLetterMailBudget + time.Second

// hookStoppedExitCode is the status a shell reports for a command ended by TERM.
// It must not be 2, with which a provider refuses the prompt.
const hookStoppedExitCode = 128 + 15

// hookStop is what a prompt hook has to put right when it is asked to stop.
type hookStop struct {
	// step is held over what a stop must not split: a claim, and the way from the
	// first byte of the hook's text until the queue knows what was shown.
	step     sync.Mutex
	cityPath string
	unshown  []queuedNudge
}

// watch answers a request to stop until the function it returns is called. It ends
// the process here and not by way of main, which would wait for the store call.
func (s *hookStop) watch() (end func()) {
	asked := make(chan os.Signal, 1)
	ended := make(chan struct{})
	signal.Notify(asked, syscall.SIGTERM)
	go func() {
		select {
		case <-asked:
			s.stop()
			os.Exit(hookStoppedExitCode)
		case <-ended:
		}
	}()
	return func() {
		signal.Stop(asked)
		close(ended)
	}
}

// stop gives the unshown nudges back. It keeps the step, so that the hook claims and
// shows nothing more before its process ends.
func (s *hookStop) stop() {
	s.step.Lock()
	if err := giveBackNudgeClaims(s.cityPath, s.unshown, hookStopGrace); err != nil {
		fmt.Fprintf(os.Stderr, "gc: giving back the nudges of a stopped hook: %v\n", err) //nolint:errcheck
	}
}

// hookStep runs step as a whole: a hook that is asked to stop meanwhile stops
// when step is done. step returns the claimed nudges that the hook still has to
// show. Outside a hook, step just runs.
func hookStep(cityPath string, step func() (unshown []queuedNudge)) {
	scope := activePromptHook.Load()
	if scope == nil {
		step()
		return
	}
	scope.stop.step.Lock()
	defer scope.stop.step.Unlock()
	scope.stop.cityPath, scope.stop.unshown = cityPath, step()
}

// giveBackNudgeClaims returns claimed nudges to the queue. It leaves alone what
// the claimer no longer holds, because it was settled, or given back and claimed
// by another since. It makes no store call, so it is the way for a prompt hook: a
// prompt waits for it, and the store is what a stopped hook was waiting for.
func giveBackNudgeClaims(cityPath string, claimed []queuedNudge, wait time.Duration) error {
	if len(claimed) == 0 {
		return nil
	}
	return nudgequeue.WithStateWait(cityPath, wait, func(state *nudgeQueueState) error {
		releaseNudgeClaims(state, time.Time{}, func(item queuedNudge) bool {
			return slices.ContainsFunc(claimed, func(c queuedNudge) bool {
				return c.ID == item.ID && c.LeaseUntil.Equal(item.LeaseUntil)
			})
		})
		return nil
	})
}

// ackHookNudges records what a prompt hook has shown. The queue comes first: a
// hook that is stopped, or whose store does not answer, while it closes the
// nudges' records must not leave shown nudges in the queue, or the next prompt
// shows them again. A record left open is closed by the sweep of stale ones.
//
// It returns the nudges of waits, which it leaves claimed. A wait learns from the
// record that its nudge was delivered. With the nudge off the queue and the record
// open, the wait would stay open until the sweep closes the record, and then queue
// its nudge again. Those are for settleHookNudges.
func ackHookNudges(cityPath string, shown []queuedNudge, recipient string) (acked, waits []queuedNudge, err error) {
	for _, item := range shown {
		if item.Source == "wait" {
			waits = append(waits, item)
		} else {
			acked = append(acked, item)
		}
	}
	if len(acked) == 0 {
		return nil, waits, nil
	}
	err = withNudgeQueueState(cityPath, func(state *nudgeQueueState) error {
		return dequeueSettledNudges(state, queuedNudgeIDs(acked), hookNudgeOutcome, time.Now(), func(queuedNudge) error { return nil }, recipient)
	})
	return acked, waits, err
}

const (
	hookNudgeOutcome        = "accepted_for_injection"
	hookNudgeCommitBoundary = "hook-transport-accepted"
)
