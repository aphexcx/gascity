package tmux

import (
	"fmt"
	"strings"

	"github.com/gastownhall/gascity/internal/runtime"
)

// InputAtRest reports whether a Claude Code session waits at its input line: the
// framed line is on screen, no turn runs, and the line is empty or holds a paste
// of gc's own that still waits for its submit. For other providers it returns
// [runtime.ErrInteractionUnsupported]: none of their resting screens is known to
// go on drawing.
//
// It reads the live rows only, the spinner above the line and the footer under
// it. The transcript above them can quote a running turn, and the rows under
// the footer count the seconds of background agents.
func (t *Tmux) InputAtRest(session string) (bool, error) {
	target := session
	if pane, err := t.FindAgentPane(session); err == nil && pane != "" {
		target = pane
	}
	if t.submitVerifyFamily(target) != "claude" {
		return false, runtime.ErrInteractionUnsupported
	}
	lines, err := t.captureInputLines(target)
	if err != nil {
		return false, fmt.Errorf("reading the input line of %q: %w", session, err)
	}
	input, framed := readClaudeInput(lines)
	if !framed || paneShowsRunningTurn(lines) || parseApprovalPrompt(strings.Join(lines, "\n")) != nil {
		return false, nil
	}
	if input.empty() {
		return true, nil
	}
	// The mark says only that a paste of gc may stand in the line. Whether the
	// line is that paste, and nothing more, the delivery reads for itself.
	mark, err := t.run("show-options", "-p", "-qv", "-t", exactPaneTarget(target), nudgeDraftPayloadOption)
	if err != nil {
		return false, fmt.Errorf("reading the paste mark of %q: %w", session, err)
	}
	mark = strings.TrimSpace(mark)
	return mark != "" && !strings.HasPrefix(mark, "attached:"), nil
}
