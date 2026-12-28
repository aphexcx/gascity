package runtime

import "strings"

const (
	// claudeContextLimitRefusal opens what Claude Code answers every turn with once
	// the session's context window is full, drawn as the turn's one result row. The
	// advice behind it varies ("/compact or /clear to continue", "/compact to
	// continue").
	claudeContextLimitRefusal = "Context limit reached ·"
	claudeResultMark          = "⎿"
	// claudeRuleMinWidth is the shortest run of box-drawing dashes read as one of
	// the two rules around the prompt box.
	claudeRuleMinWidth = 20
)

// ContainsContextLimitScreen reports whether a pane ends on the refusal Claude
// Code gives every turn once its context window is full. Such a session is alive
// and answers each message at once, so neither its process nor its activity shows
// that it can no longer work.
//
// Only the last row above the prompt box counts, and only while no turn runs:
// the same words further up are history or a quotation, and a running turn or a
// later answer stands below them.
func ContainsContextLimitScreen(content string) bool {
	var lines []string
	for _, line := range strings.Split(stripTerminalSGR(content), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	boxTop, boxBottom := -1, -1
	for i, line := range lines {
		if isClaudeRule(line) {
			boxTop, boxBottom = boxBottom, i
		}
	}
	if boxTop < 0 {
		return false
	}
	for _, line := range lines[boxBottom+1:] {
		if strings.Contains(line, "esc to interrupt") {
			return false
		}
	}
	printed := lines[:boxTop]
	for len(printed) > 0 && isClaudeClearHint(printed[len(printed)-1]) {
		printed = printed[:len(printed)-1]
	}
	if len(printed) == 0 {
		return false
	}
	refusal, ok := strings.CutPrefix(printed[len(printed)-1], claudeResultMark)
	return ok && strings.HasPrefix(strings.TrimSpace(refusal), claudeContextLimitRefusal)
}

func isClaudeRule(line string) bool {
	return strings.HasPrefix(line, strings.Repeat("─", claudeRuleMinWidth))
}

// isClaudeClearHint recognizes the right-aligned hint Claude Code draws between
// its output and the prompt box of a long session.
func isClaudeClearHint(line string) bool {
	return strings.HasPrefix(line, "new task? /clear to save ") && strings.HasSuffix(line, " tokens")
}
