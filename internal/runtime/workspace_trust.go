package runtime

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// ErrWorkspaceTrustUnanswered reports that Claude Code still waits at a
// question about workspace trust after the startup dialogs were handled. The
// session takes no turn until somebody answers, so its start is not good.
var ErrWorkspaceTrustUnanswered = errors.New("trust question left unanswered")

// VerifyWorkspaceTrustAnswered returns ErrWorkspaceTrustUnanswered, with the
// first line of the screen, when a Claude Code session still stands at a
// question about workspace trust. Call it after AcceptStartupDialogs. It needs
// no knowledge of the question's wording, so a Claude Code that words it in a
// new way is reported instead of being taken for ready.
//
// A screen that was just answered gets the startup dialog timeout to go away.
// Other programs, and sessions whose startup dialogs gc leaves alone, are not
// looked at.
func VerifyWorkspaceTrustAnswered(ctx context.Context, cfg Config, peek func(lines int) (string, error)) error {
	if !ShouldAcceptStartupDialogs(cfg) || !runsClaude(cfg) {
		return nil
	}
	budget := newStartupDialogBudget(dialogPollTimeout)
	for {
		content, err := peek(startupDialogPeekLines)
		if err != nil {
			return fmt.Errorf("looking for a workspace trust question: %w", err)
		}
		heading, waiting := claudeTrustQuestion(stripTerminalSGR(content))
		if !waiting {
			return nil
		}
		err = ctx.Err()
		if errors.Is(err, context.Canceled) {
			return err
		}
		if err != nil || !budget.live() {
			return fmt.Errorf("%w: the screen says %q", ErrWorkspaceTrustUnanswered, heading)
		}
		sleep(ctx, dialogPollInterval)
	}
}

// runsClaude reports whether cfg starts Claude Code. Some start paths leave
// ProviderName empty, so the process names count too.
func runsClaude(cfg Config) bool {
	return cfg.ProviderName == "claude" || slices.Contains(cfg.ProcessNames, "claude")
}

// claudeTurnQuestions are phrases of the option lists Claude Code shows during
// a turn: a tool approval, a finished plan, a usage limit, a question of the
// agent. Such a list may quote anything, talk of trust included.
var claudeTurnQuestions = []string{
	"Do you want to proceed?",
	"Do you want to make this edit",
	"Do you want to create ",
	"Would you like to proceed?",
	"What do you want to do?",
	"Type something",
}

// claudeTrustQuestion returns the first line of the option list Claude Code
// waits at when that screen speaks of trust, in whatever words.
//
// Claude asks its startup questions before it draws its banner and sends its
// first prompt, so an option list below either of them belongs to a running
// turn. Claude's pane keeps no history, and a long prompt can push both out of
// sight; claudeTurnQuestions tells a turn's lists by their words then.
//
// The live screen is the bottom-most: its cursor row is the last one in
// content, and it starts below the last rule above that row.
func claudeTrustQuestion(content string) (string, bool) {
	if claudeSessionRuns(content) {
		return "", false
	}
	lines := strings.Split(content, "\n")
	cursor := -1
	for i, line := range lines {
		lines[i] = strings.TrimRight(stripLeadingBoxBorder(line), "│┃ \t")
		if strings.HasPrefix(lines[i], "❯") {
			cursor = i
		}
	}
	heading := ""
	top := cursor
	for ; top > 0 && !strings.Contains(lines[top-1], terminalRule); top-- {
		if lines[top-1] != "" {
			heading = lines[top-1]
		}
	}
	if heading == "" {
		return "", false
	}
	screen := strings.Join(strings.Fields(strings.Join(lines[top:], " ")), " ")
	if !strings.Contains(strings.ToLower(screen), "trust") || containsExternalImportsDialog(screen) {
		return "", false
	}
	if slices.ContainsFunc(claudeTurnQuestions, func(phrase string) bool { return strings.Contains(screen, phrase) }) {
		return "", false
	}
	return heading, true
}

// terminalRule is found in a horizontal rule and in the top and bottom of a
// box, with or without a label in them.
const terminalRule = "───"

// claudeSessionRuns reports whether content shows a Claude Code session past
// its startup questions: its banner, or its "❯" in the first column, where the
// input box and the prompts sent stand. The rows of an option list are indented.
func claudeSessionRuns(content string) bool {
	for line := range strings.Lines(content) {
		if strings.HasPrefix(line, "❯") || strings.Contains(line, "Claude Code v") {
			return true
		}
	}
	return false
}
