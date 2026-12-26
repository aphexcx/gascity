package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/runtime"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
)

// A pre_start command that exits runtime.PreStartPendingExit says that the
// preparation it needs is still running. That mostly takes seconds, while the
// next reconciler pass can be a quarter of an hour away. So the start itself
// asks again, soon and for a limited time, before it reports the yield. What is
// still pending then goes back to the passes (pendingStartPatch).
const (
	preStartYieldWindow     = 5 * time.Minute
	preStartYieldFirstPause = 2 * time.Second
	preStartYieldMaxPause   = 15 * time.Second
)

// asyncStartSlot is one start's place in the asyncStartLimiter. The start gives
// it up while it waits for a preparation, so that a few lanes that prepare
// cannot hold back every other start.
type asyncStartSlot struct {
	limiter *asyncStartLimiter
	release func()
}

func (s *asyncStartSlot) free() {
	if s.release != nil {
		s.release()
		s.release = nil
	}
}

func (s *asyncStartSlot) retake(ctx context.Context) bool {
	release, reserved, _ := reserveAsyncStartSlot(ctx, s.limiter)
	if reserved {
		s.release = release
	}
	return reserved
}

// retryYieldedStart runs a start again while its pre_start asks for more time,
// and returns the last result. It stops at once when ctx ends, when the session
// is no longer this start's to run, or when the window is over.
func retryYieldedStart(
	ctx context.Context,
	result startResult,
	slot *asyncStartSlot,
	sessFront *sessionpkg.Store,
	clk clock.Clock,
	stderr io.Writer,
	run func(preparedStart) startResult,
) startResult {
	if sessFront == nil || !errors.Is(result.err, runtime.ErrPreStartPending) {
		return result
	}
	name := result.prepared.candidate.name()
	fmt.Fprintf(stderr, "session reconciler: start of %s waits for a preparation in flight; trying again for up to %s\n", name, preStartYieldWindow) //nolint:errcheck // best-effort stderr
	started, yieldedAt := result.started, time.Now()
	for pause := preStartYieldFirstPause; errors.Is(result.err, runtime.ErrPreStartPending); pause = min(2*pause, preStartYieldMaxPause) {
		if time.Since(yieldedAt)+pause > preStartYieldWindow {
			return result
		}
		slot.free()
		select {
		case <-ctx.Done():
			return result
		case <-time.After(pause):
		}
		item, renewal, err := renewYieldedStart(result.prepared, sessFront, clk)
		if err != nil {
			fmt.Fprintf(stderr, "session reconciler: renewing the waiting start of %s: %v\n", name, err) //nolint:errcheck // best-effort stderr
		}
		switch renewal {
		case yieldLost:
			return result // the commit discards it, as any stale start
		case yieldHandedBack:
			// Nothing was started and nothing failed. A pass decides again from
			// what the row says now.
			result.err, result.outcome, result.rollbackPending = nil, TraceOutcomeDeferred, false
			return result
		}
		result.prepared = item
		if renewal == yieldAskLater || !slot.retake(ctx) {
			continue
		}
		result = run(item)
		result.started = started
	}
	return result
}

// yieldRenewal is what a waiting start finds when it looks at its row again.
type yieldRenewal uint8

const (
	yieldRenewed    yieldRenewal = iota
	yieldAskLater                // the store did not answer or did not take the stamp
	yieldHandedBack              // the same session has another task: a reset, another ticket, another state
	yieldLost                    // closed, taken over by another incarnation, or given another command
)

// renewYieldedStart restamps the start lease of a session whose start waits, for
// every reader outside this process's own passes.
func renewYieldedStart(item preparedStart, sessFront *sessionpkg.Store, clk clock.Clock) (preparedStart, yieldRenewal, error) {
	info := item.candidate.info
	current, _, err := sessFront.GetPersistedResponse(info.ID)
	if err != nil {
		return item, yieldAskLater, err
	}
	if !asyncStartSessionStillCurrentInfo(info, current) || asyncStartPreparedCommandStaleInfo(item, current) {
		return item, yieldLost, nil
	}
	if strings.TrimSpace(current.MetadataState) != string(sessionpkg.StateCreating) ||
		strings.TrimSpace(current.RestartRequested) == "true" || current.ResetCommittedAt != info.ResetCommittedAt ||
		current.TriggerBeadID != info.TriggerBeadID {
		return item, yieldHandedBack, nil
	}
	now := clk.Now()
	patch := sessionpkg.MetadataPatch{"last_woke_at": now.UTC().Format(time.RFC3339)}
	if !current.PendingCreateClaim {
		// A wake without a claim ages from this stamp alone
		// (pendingCreateEpisodeStartedAt).
		patch["pending_create_started_at"] = pendingCreateStartedAtNow(now)
	}
	applied, err := sessFront.ApplyPatchIfLifecycleUnchanged(current, patch)
	if err != nil || !applied {
		return item, yieldAskLater, err
	}
	item.candidate.info = info.ApplyPatch(patch)
	return item, yieldRenewed, nil
}
