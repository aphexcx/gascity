package tmux

import (
	"fmt"
	"strings"

	"github.com/gastownhall/gascity/internal/runtime"
)

// InputState reports whether a Claude Code session waits at its input line: the
// framed line is on screen, no turn runs, and the line is empty or holds a paste
// of gc's own that still waits for its submit, which has a state of its own. For
// other providers it returns
// [runtime.ErrInteractionUnsupported]: none of their resting screens is known to
// go on drawing.
//
// It reads the live rows only, the spinner above the line and the footer under
// it. The transcript above them can quote a running turn, and the rows under
// the footer count the seconds of background agents. The line's frame may have
// any shape that a delivery knows (readComposerLines).
func (t *Tmux) InputState(session string) (runtime.InputState, error) {
	target := session
	if pane, err := t.FindAgentPane(session); err == nil && pane != "" {
		target = pane
	}
	if t.submitVerifyFamily(target) != "claude" {
		return runtime.InputNotShown, runtime.ErrInteractionUnsupported
	}
	lines, err := t.captureInputLines(target)
	if err != nil {
		return runtime.InputNotShown, fmt.Errorf("reading the input line of %q: %w", session, err)
	}
	if parseApprovalPrompt(strings.Join(lines, "\n")) != nil {
		return runtime.InputPermissionPrompt, nil
	}
	top, bottom := claudeInputFrame(lines)
	if top < 0 {
		return runtime.InputNotShown, nil
	}
	input := readComposerLines(lines[top:bottom+1], DefaultReadyPromptPrefix, true, -1)
	status, _ := claudeLiveRows(lines)
	switch {
	case !input.observed:
		return runtime.InputNotShown, nil
	case paneShowsRunningTurn(lines) && strings.Contains(status, claudeStopHookPhase):
		return runtime.InputStopHooksRun, nil
	case paneShowsRunningTurn(lines):
		return runtime.InputTurnRuns, nil
	case input.draft == "":
		return runtime.InputAtRest, nil
	}
	// The mark says only that a paste of gc may stand in the line. Whether the
	// line is that paste, and nothing more, the delivery reads for itself.
	mark, err := t.run("show-options", "-p", "-qv", "-t", exactPaneTarget(target), nudgeDraftPayloadOption)
	if err != nil {
		return runtime.InputNotShown, fmt.Errorf("reading the paste mark of %q: %w", session, err)
	}
	if mark = strings.TrimSpace(mark); mark == "" || strings.HasPrefix(mark, "attached:") {
		return runtime.InputHoldsText, nil
	}
	return runtime.InputHoldsOwnPaste, nil
}
