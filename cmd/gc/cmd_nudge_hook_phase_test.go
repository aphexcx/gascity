package main

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/runtime/tmux"
)

// A pane in a prompt's hook phase defers the nudge for a few seconds of an
// ordinary turn. The queue requeues it with no attempt spent, as any plain
// deferral, however often it fires, and never as a held draft (gf-sxux).
func TestFailedQueuedNudge_HookPhaseIsAPlainDeferral(t *testing.T) {
	now := time.Now()
	item := newQueuedNudgeWithOptions("worker", "a nudge", "wait", now, queuedNudgeOptions{ID: "n-hook", SessionID: "gc-1"})
	item.Attempts = defaultQueuedNudgeMaxAttempts - 1
	cause := fmt.Errorf("%w: target %q", tmux.ErrNudgePromptHookPhase, "%0")

	updated, dead := failedQueuedNudge(item, cause, now)
	if dead || !updated.DeadAt.IsZero() {
		t.Fatalf("dead=%v DeadAt=%v, want the item requeued", dead, updated.DeadAt)
	}
	if updated.Attempts != item.Attempts || !updated.LastAttemptAt.IsZero() {
		t.Fatalf("Attempts=%d LastAttemptAt=%v, want no attempt spent", updated.Attempts, updated.LastAttemptAt)
	}
	if want := now.Add(defaultQueuedNudgeRetryDelay).UTC(); !updated.DeliverAfter.Equal(want) {
		t.Fatalf("DeliverAfter=%v, want the ordinary retry delay %v", updated.DeliverAfter, want)
	}
	if !updated.ExpiresAt.Equal(item.ExpiresAt) {
		t.Fatalf("ExpiresAt=%v, want the queue's own expiry %v kept", updated.ExpiresAt, item.ExpiresAt)
	}
	// The reason is on the record; the draft-hold wording and errors are not.
	if !strings.Contains(updated.LastError, "UserPromptSubmit") || strings.Contains(updated.LastError, "preserved pane input") {
		t.Fatalf("LastError=%q", updated.LastError)
	}
	if errors.Is(cause, runtime.ErrNudgeDraftUnowned) || errors.Is(cause, runtime.ErrNudgeDraftUnmatched) {
		t.Fatalf("the hook-phase deferral carries a draft-hold error: %v", cause)
	}
}
