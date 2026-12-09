package tmux

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/runtime"
)

// A startup send that read its own paste still in the input line
// (ErrNudgeNotSubmitted) has not been taken. A busy pane after the backoff is
// not evidence that it was, so the ladder must not report it delivered.
func TestSendStartupNudgeWithRetry_NotSubmittedIsNotDeliveredByABusyPane(t *testing.T) {
	notSubmitted := fmt.Errorf("%w: session %q", runtime.ErrNudgeNotSubmitted, "s")
	for _, tc := range []struct {
		name  string
		sends []error
	}{
		{"the paste is read in the line", []error{notSubmitted}},
		{"a deferral after it does not erase it", []error{notSubmitted, fmt.Errorf("%w: hold", ErrNudgeDraftDeferred)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls, busyCalls := 0, 0
			send := func() error {
				err := tc.sends[min(calls, len(tc.sends)-1)]
				calls++
				return err
			}
			busy := func() (bool, error) {
				busyCalls++
				return busyCalls >= len(tc.sends), nil
			}
			err := sendStartupNudgeWithRetry(context.Background(), send, func(time.Duration) {}, busy)
			if !errors.Is(err, runtime.ErrNudgeNotSubmitted) {
				t.Fatalf("err = %v, want ErrNudgeNotSubmitted", err)
			}
			if calls != len(tc.sends) {
				t.Fatalf("sends = %d, want %d", calls, len(tc.sends))
			}
		})
	}
}

// The start goes on, and the unsubmitted startup paste leaves its warning
// and its durable record (finding F2 of PR 146's read).
func TestDoStartSession_NotSubmittedStartupNudgeIsRecorded(t *testing.T) {
	origBackoffs := startupNudgeRetryBackoffs
	startupNudgeRetryBackoffs = []time.Duration{time.Millisecond, time.Millisecond}
	defer func() { startupNudgeRetryBackoffs = origBackoffs }()
	ops := &fakeStartOps{
		hasSessionResult:           true,
		sendKeysErr:                fmt.Errorf("%w: session %q", runtime.ErrNudgeNotSubmitted, "test"),
		paneBusyResult:             true,
		recordUnconfirmedNudgePath: "/city/.gc/sessions/test/startup-nudge-unconfirmed.log",
	}
	cfg := runtime.Config{Command: "claude", Nudge: "startup prompt"}
	if err := doStartSession(context.Background(), ops, "test", cfg, DefaultConfig().SetupTimeout); err != nil {
		t.Fatalf("doStartSession = %v, want nil: the session is alive", err)
	}
	callsByMethod(t, ops, "sendKeys", 1)
	callsByMethod(t, ops, "recordUnconfirmedNudge", 1)
}
