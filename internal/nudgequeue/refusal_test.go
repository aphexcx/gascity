package nudgequeue

import (
	"errors"
	"fmt"
	"testing"

	"github.com/gastownhall/gascity/internal/runtime"
)

func TestRefusalOf(t *testing.T) {
	for _, tc := range []struct {
		cause error
		want  Refusal
	}{
		{fmt.Errorf("looked: %w", RefusedTurn), RefusedTurn},
		{errors.Join(runtime.ErrPendingInteraction, runtime.ErrDialogUnanswered), RefusedDialog},
		{runtime.ErrPendingInteraction, RefusedPermissionPrompt},
		{runtime.ErrSessionNotFound, RefusedSessionGone},
		{runtime.ErrNudgePromptHookPhase, RefusedPromptHooks},
		{errors.Join(runtime.ErrNudgeDraftDeferred, runtime.ErrNudgeDraftUnmatched, runtime.ErrNudgePasteUnseen), RefusedUnseenPaste},
		{runtime.ErrNudgeDraftDeferred, RefusedInput},
		{errors.New("tmux says: rm -rf private"), RefusedUnfinished},
	} {
		if got := RefusalOf(fmt.Errorf("sending: %w", tc.cause)); got != tc.want {
			t.Errorf("%v: %q, want %q", tc.cause, got, tc.want)
		}
	}
}
