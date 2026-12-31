package runtime

import (
	"regexp"
	"strings"
	"unicode"
)

const (
	claudeResultMark = "⎿"
	// claudeRuleMinWidth is the shortest run of box-drawing dashes read as one of
	// the two rules around the prompt box.
	claudeRuleMinWidth = 20
	// claudeRunningTurnFoot stands under the prompt box while a turn runs.
	claudeRunningTurnFoot = "esc to interrupt"
)

var (
	// claudeContextLimitResult is what Claude Code answers every turn with once the
	// session's context window is full, drawn as the turn's one result, without its
	// spaces. The advice behind it varies ("/compact or /clear to continue",
	// "/compact to continue"), and more can follow behind a dot ("auto-compact is off").
	claudeContextLimitResult = regexp.MustCompile(`^` + claudeResultMark + `Contextlimitreached·[/a-z,-]+tocontinue(·.+)?$`)
	// claudeClearHint is the right-aligned hint Claude Code draws between its output
	// and the prompt box of a long session, without its spaces.
	claudeClearHint = regexp.MustCompile(`newtask\?/cleartosave[0-9.,]+[a-zA-Z]?tokens$`)
)

// ContainsContextLimitScreen reports whether a pane ends on the refusal Claude
// Code gives every turn once its context window is full. Such a session is alive
// and answers each message at once, so neither its process nor its activity shows
// that it can no longer work.
//
// Only the last result above the prompt box counts, and only while no turn runs:
// the same words further up are history or a quotation, and a running turn or a
// later answer stands below them.
//
// In a narrow pane the refusal, the hint and the foot each take several rows, cut
// between words by Claude Code or anywhere by the terminal. So they are read
// without their spaces. The refusal ends at the first blank row, and nothing but the
// hint may stand between that and the box: anything else was printed after it.
func ContainsContextLimitScreen(content string) bool {
	lines := strings.Split(stripTerminalSGR(content), "\n")
	boxTop, boxBottom := -1, -1
	for i, line := range lines {
		if isClaudeRule(line) {
			boxTop, boxBottom = boxBottom, i
		}
	}
	if boxTop < 0 || strings.Contains(withoutSpaces(lines[boxBottom+1:]), withoutSpaces([]string{claudeRunningTurnFoot})) {
		return false
	}
	for i := boxTop - 1; i >= 0; i-- {
		if !strings.HasPrefix(strings.TrimSpace(lines[i]), claudeResultMark) {
			continue
		}
		end := i
		for end < boxTop && strings.TrimSpace(lines[end]) != "" {
			end++
		}
		result, after := withoutClearHint(lines[i:end]), withoutClearHint(lines[end:boxTop])
		return after == "" && claudeContextLimitResult.MatchString(result)
	}
	return false
}

func withoutClearHint(rows []string) string {
	return claudeClearHint.ReplaceAllString(withoutSpaces(rows), "")
}

func isClaudeRule(line string) bool {
	return strings.HasPrefix(strings.TrimSpace(line), strings.Repeat("─", claudeRuleMinWidth))
}

// withoutSpaces joins rows into one text without any white space, so that it reads
// the same however a terminal cut it.
func withoutSpaces(rows []string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, strings.Join(rows, ""))
}
