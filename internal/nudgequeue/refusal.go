package nudgequeue

import (
	"errors"

	"github.com/gastownhall/gascity/internal/runtime"
)

// RefusalOf returns the word on record for a try's error. The error itself can
// quote the screen.
func RefusalOf(cause error) Refusal {
	var refusal Refusal
	switch {
	case errors.As(cause, &refusal):
		return refusal
	case errors.Is(cause, runtime.ErrDialogUnanswered):
		return RefusedDialog
	case errors.Is(cause, runtime.ErrPendingInteraction):
		return RefusedPermissionPrompt
	case errors.Is(cause, runtime.ErrSessionNotFound):
		return RefusedSessionGone
	case errors.Is(cause, runtime.ErrNudgePromptHookPhase):
		return RefusedPromptHooks
	case errors.Is(cause, runtime.ErrNudgePasteUnseen):
		return RefusedUnseenPaste
	case errors.Is(cause, runtime.ErrNudgeDraftDeferred):
		return RefusedInput
	default:
		return RefusedUnfinished
	}
}
