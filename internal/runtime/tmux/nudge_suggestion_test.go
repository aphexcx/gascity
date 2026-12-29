package tmux

import (
	"errors"
	"slices"
	"strconv"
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
	{"colon suggestion", "\x1b[38:5:240myes check status\x1b[39m"},
	{"colon placeholder", "\x1b[38:2::95:95:95mTry \"fix lint errors\"\x1b[39m"},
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
	{"extra space before hint", " \x1b[38;5;240mtext\x1b[39m", "text"},
	{"grey with typed space", "\x1b[38;5;240mtext\x1b[39;7m \x1b[27m", "text"},
	{"mixed faint and grey", "\x1b[2;38;5;240mtext\x1b[0m", "text"},
	{"different grey", "\x1b[38;5;246mordinary grey\x1b[39m", "ordinary grey"},
	{"blue after grey", "\x1b[90m\x1b[38:2::76:76:238m/compact\x1b[39m", "/compact"},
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

// captureAtPrompt uses the recorded cursor when supplied. Synthetic panes
// default to the first input cell of their prompt.
func captureAtPrompt(args []string, screen string, cursor ...string) string {
	if slices.Contains(args, "#{cursor_x} #{cursor_y}") {
		if len(cursor) != 0 {
			return cursor[0] + "\n" + screen
		}
		for y, line := range strings.Split(screen, "\n") {
			if strings.ContainsAny(line, "❯›") {
				return "2 " + strconv.Itoa(y) + "\n" + screen
			}
		}
	}
	return screen
}

func paneAtPrompt(screen string) *Tmux {
	tm := NewTmux()
	tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
		return captureAtPrompt(args, screen), nil
	}}
	return tm
}

// TestNudgeComposerReadsHintAsEmpty: the input reader of a nudge's delivery
// takes a hint for an empty input box, whatever style draws it, and keeps
// typed input as a draft whatever color it has.
func TestNudgeComposerReadsHintAsEmpty(t *testing.T) {
	const hint = "\x1b[38;5;240myes check status\x1b[39m"
	for _, tc := range []struct {
		name, physical string
		empty          bool
	}{
		{"history and right padding", hint, true},
		{"changed text", "\x1b[38;5;240mother text\x1b[39m", false},
		{"changed style", "yes check status", false},
		{"joined wrap", "\x1b[38;5;240myes check\n  status\x1b[39m", false},
		{"incomplete", "\x1b[38;5;240", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tm := paneAtPrompt(claudeInputBox(tc.physical))
			joined := "history\n" + claudeInputBox(hint+"    ")
			r := tm.readPaneComposer("%0", joined, DefaultReadyPromptPrefix, true)
			if (r.observed && r.draft == "") != tc.empty {
				t.Fatalf("observed=%v draft=%q, want empty=%v", r.observed, r.draft, tc.empty)
			}
		})
	}
	for _, tc := range claudeInputHints {
		t.Run(tc.name, func(t *testing.T) {
			screen := claudeInputBox(tc.hint)
			reading := paneAtPrompt(screen).readPaneComposer("%0", screen, DefaultReadyPromptPrefix, true)
			if !reading.observed || reading.draft != "" {
				t.Fatalf("reading = (%q, observed %v), want an empty input box", reading.draft, reading.observed)
			}
		})
	}
	for _, tc := range claudeInputDrafts {
		t.Run(tc.name, func(t *testing.T) {
			screen := claudeInputBox(tc.input)
			reading := paneAtPrompt(screen).readPaneComposer("%0", screen, DefaultReadyPromptPrefix, true)
			if !reading.observed || reading.draft != tc.draft {
				t.Fatalf("reading = (%q, observed %v), want draft %q", reading.draft, reading.observed, tc.draft)
			}
		})
	}
	t.Run("faint Codex draft with the cursor behind it", func(t *testing.T) {
		screen := "────\n› \x1b[2mmine\x1b[22m\n────"
		tm := NewTmux()
		tm.exec = &fakeExecutor{fn: func(args []string) (string, error) { return captureAtPrompt(args, screen, "6 1"), nil }}
		if r := tm.readPaneComposer("%0", screen, "› ", false); !r.observed || r.draft != "mine" {
			t.Fatalf("reading = (%q, observed %v), want the draft kept", r.draft, r.observed)
		}
	})
}

// TestClaudeInputReadsHintAsEmpty: the input box as the clearing path reads it
// (captureInputLines) agrees with the delivery's reading.
func TestClaudeInputReadsHintAsEmpty(t *testing.T) {
	read := func(input string) (claudeInput, bool) {
		in, found, err := paneAtPrompt(claudeInputBox(input)).readInput("%0")
		if err != nil {
			t.Fatal(err)
		}
		return in, found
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

// testNudgeUnderSeatError: Claude Code 2.1.309 keeps its ordinary input box
// below the error of a turn no seat could serve. A nudge goes into the empty
// box without a key pressed by anyone, and a person's draft in it is held.
func testNudgeUnderSeatError(t *testing.T) {
	const (
		message = "next nudge"
		draft   = "half a thought by a person"
		footer  = "  \x1b[38;5;131m⏵⏵ bypass permissions on\x1b[38;5;241m (shift+tab to cycle)\x1b[39m"
	)
	for _, tc := range []struct {
		name, above, below string
	}{
		{
			"no provider for the model",
			"\x1b[38;5;137m●\x1b[39m \x1b[38;5;137mAPI Error: 400 unknown provider for model claude-fable-5-2\x1b[39m\n\n\x1b[38;5;241m✻\x1b[39m \x1b[38;5;241mWorked for 24s · done 12:39 AM\x1b[39m",
			footer,
		},
		{
			"every seat cooling down",
			"● \x1b[38;5;137mAPI Error: Request rejected (429) · All credentials for model\n  claude-fable-5-2 are cooling down\x1b[39m\n\n\x1b[38;5;241m✻\x1b[39m \x1b[38;5;241mWorked for 1s · done 7:30 AM\x1b[39m",
			footer,
		},
		{
			"session limit reached",
			"  ⎿  You've hit your session limit · resets 9:30am (UTC)\n\n● Usage limit reached · continuing automatically at 9:30am · esc to\n  cancel\n\n✻\x1b[39m \x1b[38;5;241mCrunched for 1s · done 7:30 AM\x1b[39m",
			"\x1b[39m  \x1b[38;5;16m⚠ Usage limit reached · limit resets 9:30am\n\x1b[39m    \x1b[38;5;16mContinuing automatically at 9:30am · esc to cancel\x1b[39m\n" + footer,
		},
	} {
		screen := func(input string) string {
			rule := "\x1b[38;5;245m" + strings.Repeat("─", 80)
			return strings.Join([]string{tc.above, "", rule, "\x1b[39m❯\u00a0" + input + "\x1b[7m \x1b[0m", rule, "\x1b[39m" + tc.below}, "\n")
		}
		deliver := func(t *testing.T, typed string) (*recoveryPane, runtime.NudgeDelivery, error) {
			tm, pane := newRecoveryPane(t)
			pane.draft = typed
			tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
				if pane.draft == typed && !pane.busy && slices.Contains(args, "capture-pane") {
					return captureAtPrompt(args, screen(typed)), nil
				}
				return pane.exec(args)
			}}
			d, err := tm.nudgeSessionDeliveryWith(t.Name(), message, pane.paste(""))
			return pane, d, err
		}
		t.Run(tc.name+"/empty", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				pane, d, err := deliver(t, "")
				if err != nil || !d.Landed() || d.Held != nil || !slices.Equal(pane.submitted, []string{message}) {
					t.Fatalf("delivery = %+v, err = %v, submitted = %q; want the nudge delivered once", d, err, pane.submitted)
				}
			})
		})
		t.Run(tc.name+"/draft", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				pane, d, err := deliver(t, draft)
				if !errors.Is(err, ErrNudgeDraftDeferred) || d.Landed() || d.Held == nil || d.Held.State != "unowned_draft" || pane.draft != draft || pane.enters != 0 {
					t.Fatalf("delivery = %+v, err = %v, draft = %q, enters = %d; want the draft held untouched", d, err, pane.draft, pane.enters)
				}
			})
		})
	}
}

// Only the cursor headers and hint text come from idle panes. Blank rows
// place each synthetic prompt independently of its measured cursor.
func testNudgeDeliversOverMeasuredHints(t *testing.T) {
	for _, tc := range []struct {
		name, cursor, screen string
		codex                bool
	}{
		{"Claude faint suggestion", "2 20", strings.Repeat("\n", 18) +
			claudeInputBox("\x1b[2msend the READY once CI passes\x1b[0m"), false},
		{"Codex faint placeholder", "2 19", strings.Repeat("\n", 19) +
			"\x1b[1m›\x1b[0m \x1b[2mAsk Codex to do anything\x1b[0m\n\n  model low · /project", true},
		{"Claude light suggestion", "2 20", strings.Repeat("\n", 18) +
			claudeInputBox("\x1b[7mw\x1b[0m\x1b[38;2;95;95;95mrite table-driven tests for countWords\x1b[39m"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tm, pane := newRecoveryPane(t)
				probed := false
				tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
					if tc.codex && slices.Contains(args, "show-environment") && args[len(args)-1] == "GC_PROVIDER" {
						return "GC_PROVIDER=codex", nil
					}
					if pane.draft == "" && !pane.busy && slices.Contains(args, "capture-pane") {
						probed = probed || slices.Contains(args, "#{cursor_x} #{cursor_y}")
						return captureAtPrompt(args, tc.screen, tc.cursor), nil
					}
					return pane.exec(args)
				}}
				const message = "next"
				d, err := tm.nudgeSessionDeliveryWith(t.Name(), message, pane.paste(""))
				if !probed || err != nil || !d.Landed() || d.Held != nil || !slices.Equal(pane.submitted, []string{message}) {
					t.Fatalf("probed=%v delivery=%+v err=%v submitted=%q", probed, d, err, pane.submitted)
				}
			})
		})
	}
}

// Keep the editable buffer independent of the screen. A failed submission
// check after a paste is too late to protect what was already in the buffer.
func TestNudgeProtectsStyledDrafts(t *testing.T) {
	t.Run("measured hints", testNudgeDeliversOverMeasuredHints)
	t.Run("seat errors", testNudgeUnderSeatError)
	const (
		grey  = "\x1b[38;5;240myes check status\x1b[39m"
		token = "[Pasted text #1 +4 lines]"
	)
	type sample struct {
		name, draft, screen, cursor string
	}
	cases := []sample{
		{"default", "mine", "\x1b[39mmine", "6 2"},
		{"faint", "mine", "\x1b[2mmine\x1b[22m", "6 2"},
		{"grey240", "mine", "\x1b[38;5;240mmine\x1b[39m", "6 2"},
		{"grey246", "mine", "\x1b[38;5;246mmine\x1b[39m", "6 2"},
		{"ansi90", "mine", "\x1b[90mmine\x1b[39m", "6 2"},
		{"index8", "mine", "\x1b[38;5;8mmine\x1b[39m", "6 2"},
		{"cube", "mine", "\x1b[38;5;59mmine\x1b[39m", "6 2"},
		{"rgb", "mine", "\x1b[38;2;95;95;95mmine\x1b[39m", "6 2"},
		{"mixed faint and grey", "mine", "\x1b[2mmi\x1b[22;90mne\x1b[39m", "2 2"},
		{"inverse first", "mine", "\x1b[7mm\x1b[27;90mine\x1b[39m", "2 2"},
		{"inverse interior", "mine", "\x1b[90mm\x1b[7mi\x1b[27mne\x1b[39m", "3 2"},
		{"inverse end", "mine", "\x1b[90mmine\x1b[39;7m \x1b[27m", "6 2"},
		{"wrapped", "my\ntext", "\x1b[90mmy\x1b[39m\n  \x1b[90mtext\x1b[39m", "2 2"},
		{"wrapped suggestion", "yes check\nstatus", "\x1b[38;5;240myes check\n  status\x1b[39m", "2 2"},
		{"accepted light suggestion", "write tests", "\x1b[7mw\x1b[0mrite tests", "2 2"},
		{"light suggestion with caret elsewhere", "write tests", "\x1b[7mw\x1b[0;38;2;95;95;95mrite tests\x1b[39m", "3 2"},
		{"collapsed", token, token, "2 2"},
		{"grey collapsed", token, "\x1b[90m" + token + "\x1b[39m", "2 2"},
		{"collapsed in suggestion color", token, "\x1b[38;5;240m" + token + "\x1b[39m", "2 2"},
		{"before", "mine", "mine\x1b[90m suggestion\x1b[39m", "6 2"},
		{"after", "mine", "\x1b[90msuggestion\x1b[39m mine", "6 2"},
		{"another row", "mine", grey + "\n  mine", "2 2"},
		{"blue", "/compact", "\x1b[38;2;76;76;238m/compact\x1b[39m", "10 2"},
		{"hyperlink", "mine", "\x1b]8;;https://example.org\x1b\\mine\x1b]8;;\x1b\\", "6 2"},
		{"colon blue", "/compact", "\x1b[90m\x1b[38:2::76:76:238m/compact\x1b[39m", "2 2"},
		{"partial OSC", "mine", "\x1b]8;;broken mine", "6 2"},
		{"partial CSI", "mine", "\x1b[38;5;240", "6 2"},
		{"caret at end", "yes check status", grey, "18 2"},
		{"caret on other row", "yes check status", grey, "2 1"},
		{"missing caret", "yes check status", grey, ""},
		{"unknown inverse faint", "mine", "\x1b[7mm\x1b[0;2mine\x1b[0m", ""},
		{"known words in grey", "Try a different task", "\x1b[7mT\x1b[27;90mry a different task\x1b[0m", ""},
		{"parked Codex placeholder", "", "› \x1b[2mExplain this codebase\x1b[22m", "0 3"},
		{"parked Codex other label", "Ask Codex to do anything", "› \x1b[2mAsk Codex to do anything\x1b[22m", "0 3"},
		{"parked Codex faint draft", "mine", "› \x1b[2mmine\x1b[22m", "0 3"},
		{"parked Codex grey draft", "mine", "› \x1b[90mmine\x1b[39m", "0 3"},
		{"parked Codex typed placeholder", "Explain this codebase", "› Explain this codebase", "0 3"},
		{"Codex cursor on footer", "Explain this codebase", "› \x1b[2mExplain this codebase\x1b[22m", "0 2"},
		// A draft painted exactly like a hint with its caret at the start
		// gives the reader the same evidence as the empty composer.
		{"caret at start grey", "", grey, "2 2"},
		{"caret at start faint", "", "\x1b[2mmine\x1b[22m", "2 2"},
		{"caret at start bright black placeholder", "", "\x1b[90mTry \"mine\"\x1b[39m", "2 2"},
		{"caret at start RGB placeholder", "", "\x1b[38;2;95;95;95mTry \"mine\"\x1b[39m", "2 2"},
		{"caret at start light suggestion", "", "\x1b[7mm\x1b[0;38;2;95;95;95mine\x1b[39m", "2 2"},
		{"caret at start Codex faint", "", "› \x1b[2mmine\x1b[22m", "2 0"},
		{"empty", "", "", "2 2"},
	}
	for _, hint := range busyComposerHints {
		cases = append(cases, sample{name: runtime.NudgePayloadDigest(hint)[:8], screen: hint})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tm, pane := newRecoveryPane(t)
				pane.draft = tc.draft
				busy := slices.Contains(busyComposerHints, tc.screen)
				codex := strings.HasPrefix(tc.screen, "› ")
				pane.busy = busy
				pastes := 0
				tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
					if codex && slices.Contains(args, "show-environment") && args[len(args)-1] == "GC_PROVIDER" {
						return "GC_PROVIDER=codex", nil
					}
					if pastes == 0 && slices.Contains(args, "capture-pane") {
						screen := claudeInputBox(tc.screen)
						if codex {
							screen = tc.screen + "\n\n  gpt-5.5 low · /tmp/probe"
						} else if busy {
							screen = strings.Replace(pane.render(), "❯ ", tc.screen, 1)
						}
						return captureAtPrompt(args, screen, tc.cursor), nil
					}
					return pane.exec(args)
				}}
				const message = "next"
				d, err := tm.nudgeSessionDeliveryWith(t.Name(), message, func(_, text string, _ time.Duration) (int, error) {
					pastes++
					caret := len(pane.draft)
					if col, row, ok := strings.Cut(tc.cursor, " "); ok && row == "2" {
						x, err := strconv.Atoi(col)
						if err != nil {
							t.Fatal(err)
						}
						caret = min(x-2, caret)
					}
					pane.draft = pane.draft[:caret] + text + pane.draft[caret:]
					return len(text), nil
				})
				if tc.draft == "" {
					if busy && (!d.Delivered || d.Submit != runtime.NudgeSubmitUnverified) {
						t.Fatalf("busy hint: delivery=%+v err=%v, want delivered/unverified", d, err)
					}
					if err != nil || !d.Landed() || d.Held != nil || pastes != 1 || pane.enters != 1 || !slices.Equal(pane.submitted, []string{message}) {
						t.Fatalf("delivery=%+v err=%v pastes=%d enters=%d submitted=%q", d, err, pastes, pane.enters, pane.submitted)
					}
					return
				}
				if !errors.Is(err, ErrNudgeDraftDeferred) || d.Held == nil || d.Landed() || pastes != 0 || pane.enters != 0 || pane.draft != tc.draft {
					t.Fatalf("delivery=%+v err=%v pastes=%d enters=%d buffer=%q, want %q untouched", d, err, pastes, pane.enters, pane.draft, tc.draft)
				}
				if strings.HasPrefix(tc.name, "partial") && d.Held.State != "unreadable_composer" {
					t.Fatalf("held as %q, want unreadable_composer", d.Held.State)
				}
			})
		})
	}
}
