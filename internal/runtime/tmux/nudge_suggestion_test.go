package tmux

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gastownhall/gascity/internal/runtime"
)

// claudeInputHints are what Claude Code draws in its input box while the box
// is empty: its placeholder or its prompt suggestion. Nobody typed any of it.
// The first is the input line of an idle mayor's session (Claude Code 2.1.353,
// 2026-12-19), where every Slack message to one city's mayor was held as an
// unowned draft for two days; the others are Claude Code 2.1.353's
// placeholder under its light themes and with a focused cursor, read on a
// scratch tmux socket.
var claudeInputHints = []struct {
	name, hint string
}{
	{"suggestion in 256-color grey", "\x1b[38;5;240myes check status\x1b[39m"},
	{"placeholder in RGB grey", "\x1b[38;2;95;95;95mTry \"fix lint errors\"\x1b[39m"},
	{"placeholder in bright black", "\x1b[90mTry \"fix typecheck errors\"\x1b[39m"},
	{"grey suggestion under the cursor", "\x1b[7mf\x1b[27;38;5;240mix the failing test\x1b[39m"},
	{"faint suggestion", "\x1b[2mTry \"how does <filepath> work?\"\x1b[22m"},
}

// claudeInputDrafts are input boxes that hold typed input. Each must stay a
// draft: a hint reading that took one for a hint would let a nudge be pasted
// behind it and send both.
var claudeInputDrafts = []struct {
	name, input, draft string
}{
	{"typed", "typed by hand", "typed by hand"},
	{"typed slash command in color", "\x1b[38;2;76;76;238m/compact\x1b[39m", "/compact"},
	{"typed rainbow keyword", "please \x1b[38;2;224;25;25mu\x1b[38;2;178;76;25ml\x1b[38;2;127;76;0mt\x1b[38;2;25;127;50mr\x1b[38;2;25;76;184ma\x1b[38;2;76;76;179mt\x1b[38;2;150;25;130mh\x1b[38;2;224;25;25mi\x1b[38;2;178;76;25mn\x1b[38;2;127;76;0mk\x1b[39m now", "please ultrathink now"},
	{"collapsed paste", "[Pasted text #1 +4 lines]", "[Pasted text #1 +4 lines]"},
	{"typed beside a grey completion", "fix\x1b[38;5;240m the failing test\x1b[39m", "fix the failing test"},
	{"typed in black", "\x1b[38;2;0;0;0mdark text\x1b[39m", "dark text"},
	{"typed in white", "\x1b[38;5;231mlight text\x1b[39m", "light text"},
	{"cursor at the start of a draft", "\x1b[7mt\x1b[27myped", "typed"},
}

// claudeInputBox draws input in a Claude Code input box the way 2.1.353 does:
// grey rules, the prompt glyph and a no-break space, and a footer below.
func claudeInputBox(input string) string {
	rule := "\x1b[38;2;138;138;138m" + strings.Repeat("─", 40) + "\x1b[39m"
	return strings.Join([]string{
		"\x1b[38;5;240m✻ Worked for 1s · done\x1b[39m",
		rule,
		"\x1b[39m❯\u00a0" + input,
		rule,
		"  \x1b[38;2;171;0;63m⏵⏵ bypass permissions on\x1b[39m \x1b[38;2;95;95;95m(shift+tab to cycle)\x1b[39m",
	}, "\n")
}

// TestNudgeComposerReadsHintAsEmpty: the input reader of a nudge's delivery
// takes a hint for an empty input box, whatever style draws it, and keeps
// typed input as a draft whatever color it has.
func TestNudgeComposerReadsHintAsEmpty(t *testing.T) {
	for _, tc := range claudeInputHints {
		t.Run(tc.name, func(t *testing.T) {
			reading := readNudgeComposer(claudeInputBox(tc.hint), DefaultReadyPromptPrefix, true)
			if !reading.observed || reading.draft != "" {
				t.Fatalf("reading = (%q, observed %v), want an empty input box", reading.draft, reading.observed)
			}
		})
	}
	for _, tc := range claudeInputDrafts {
		t.Run(tc.name, func(t *testing.T) {
			reading := readNudgeComposer(claudeInputBox(tc.input), DefaultReadyPromptPrefix, true)
			if !reading.observed || reading.draft != tc.draft {
				t.Fatalf("reading = (%q, observed %v), want draft %q", reading.draft, reading.observed, tc.draft)
			}
		})
	}
}

// TestClaudeInputReadsHintAsEmpty: the input box as the clearing path reads it
// (captureInputLines) agrees with the delivery's reading.
func TestClaudeInputReadsHintAsEmpty(t *testing.T) {
	read := func(input string) (claudeInput, bool) {
		return readClaudeInput(strings.Split(runtime.ComposerInputText(claudeInputBox(input)), "\n"))
	}
	for _, tc := range claudeInputHints {
		t.Run(tc.name, func(t *testing.T) {
			if in, ok := read(tc.hint); !ok || !in.empty() {
				t.Fatalf("input = (%q, found %v), want an empty input box", in.text(), ok)
			}
		})
	}
	for _, tc := range claudeInputDrafts {
		t.Run(tc.name, func(t *testing.T) {
			if in, ok := read(tc.input); !ok || in.text() != tc.draft {
				t.Fatalf("input = (%q, found %v), want %q", in.text(), ok, tc.draft)
			}
		})
	}
}

// TestRenderPeekLabelsGreySuggestion: a peek shows a grey suggestion as one,
// and grey text outside the input box stays output.
func TestRenderPeekLabelsGreySuggestion(t *testing.T) {
	view := runtime.RenderPeek(claudeInputBox("\x1b[38;5;240myes check status\x1b[39m"))
	if view.Suggestion != "yes check status" || strings.Contains(view.Output, "yes check status") {
		t.Fatalf("suggestion = %q, output = %q; want the suggestion labeled and out of the output", view.Suggestion, view.Output)
	}
	if !strings.Contains(view.Output, "Worked for 1s") || !strings.Contains(view.Output, "(shift+tab to cycle)") {
		t.Fatalf("grey text outside the input box was dropped: %q", view.Output)
	}
}

// TestNudgeDeliversOverClaudeHint reproduces a held Slack message at the
// runtime: an idle Claude pane shows a hint in its empty input box, and a
// nudge is pasted and submitted once instead of held as an unowned draft.
func TestNudgeDeliversOverClaudeHint(t *testing.T) {
	const message = "Slack DM from the CTO: are we rolling tonight?"
	for _, tc := range claudeInputHints {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tm, pane := newRecoveryPane(t)
				pane.hint = tc.hint
				d, err := tm.nudgeSessionDeliveryWith(t.Name(), message, pane.paste(""))
				if err != nil || !d.Landed() || d.Held != nil {
					t.Fatalf("delivery = %+v, err = %v; want the nudge delivered, not held", d, err)
				}
				if !slices.Equal(pane.submitted, []string{message}) {
					t.Fatalf("submitted %q, want the nudge once", pane.submitted)
				}
				if held := pane.options[nudgeHeldOption]; held != "" {
					t.Fatalf("%s = %q after delivery, want it cleared", nudgeHeldOption, held)
				}
			})
		})
	}
}

// TestNudgeHoldsTypedDraftBesideHintReading: the hint reading does not loosen
// the hold on typed input. A human's draft in a typed token's color is still
// held and left alone.
func TestNudgeHoldsTypedDraftBesideHintReading(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tm, pane := newRecoveryPane(t)
		pane.hint = "\x1b[38;5;240myes check status\x1b[39m"
		pane.draft = "\x1b[38;2;76;76;238m/compact\x1b[39m"
		refused := func(_, _ string, _ time.Duration) (int, error) {
			t.Fatal("pasted behind a typed draft")
			return 0, nil
		}
		d, err := tm.nudgeSessionDeliveryWith(t.Name(), "next nudge", refused)
		if !errors.Is(err, ErrNudgeDraftDeferred) || d.Landed() || d.Held == nil || d.Held.State != "unowned_draft" || pane.enters != 0 {
			t.Fatalf("typed draft: delivery = %+v, err = %v, enters = %d; want it held", d, err, pane.enters)
		}
	})
}
