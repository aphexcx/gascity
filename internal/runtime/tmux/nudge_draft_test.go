package tmux

import (
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gastownhall/gascity/internal/runtime"
)

func TestNudgeDraftOwnershipHookPrecedesUserHooks(t *testing.T) {
	const invalidate = `set-option -p -t "%0" @gc-nudge-draft-payload ''`
	const user = `run-shell "sleep 10"`
	for _, global := range []bool{false, true} {
		t.Run(map[bool]string{false: "local", true: "global"}[global], func(t *testing.T) {
			tm := NewTmux()
			installed := make(map[string]string)
			tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
				switch {
				case slices.Contains(args, "display-message"):
					return "%0", nil
				case slices.Contains(args, "show-hooks"):
					event := args[len(args)-1]
					if command, ok := installed[event]; ok && !slices.Contains(args, "-g") {
						return event + "[0] " + command, nil
					}
					if slices.Contains(args, "-g") == global {
						return event + "[0] " + user, nil
					}
				case slices.Contains(args, "set-hook"):
					event, command := args[len(args)-2], args[len(args)-1]
					if slices.Contains(args, "-a") {
						command = user + " ; " + command
					}
					installed[event] = command
				}
				return "", nil
			}}
			if _, err := tm.nudgeDraftOwnershipHook("session", "%0", true); err != nil {
				t.Fatal(err)
			}
			for event, command := range installed {
				if command != invalidate+" ; "+user {
					t.Errorf("%s = %q; ownership must clear before the blocking user hook", event, command)
				}
			}
			if _, err := tm.nudgeDraftOwnershipHook("session", "%0", false); err != nil {
				t.Fatalf("checking installed hook: %v", err)
			}
			installed["client-attached"] = user + " ; " + invalidate
			if _, err := tm.nudgeDraftOwnershipHook("session", "%0", false); err == nil {
				t.Fatal("a clear behind a blocking user command must not establish ownership")
			}
		})
	}
}

func TestNudgeDraftMatches(t *testing.T) {
	t.Run("live Claude 2.1.316 word wrap at 80 columns", func(t *testing.T) {
		// Byte-for-byte composer rows from the private, detached live probe.
		const pane = "────────────────────────────────────────────────────────────────────────────────\n" +
			"❯ The founder expects this complete message to arrive exactly once even when\n" +
			"  the composer wraps whole words onto another row. Keep every word intact and\n" +
			"  preserve the original spaces while the transport retries only the submit\n" +
			"  key.\n────────────────────────────────────────────────────────────────────────────────"
		const message = "The founder expects this complete message to arrive exactly once even when the composer wraps whole words onto another row. Keep every word intact and preserve the original spaces while the transport retries only the submit key."
		draft, observed := nudgeComposer(pane, "❯ ")
		if !observed || !nudgeDraftMatches(draft, message, 78) {
			t.Fatalf("live wrapped draft must match with provenance: %q, observed=%t", draft, observed)
		}
		if nudgeDraftMatches(draft, message, 0) {
			t.Fatal("word-wrap matching must still require provenance")
		}
		if !nudgeDraftMatches(strings.Repeat("a", 76)+"\na b", strings.Repeat("a", 77)+" b", 78) {
			t.Fatal("live Claude long-word rendering must match with provenance")
		}
	})
	for _, tt := range []struct {
		name, draft, message string
		want                 bool
	}{
		{"exact", "one copy", "one copy", true},
		{"spaces", "one  copy", "one\tcopy", false},
		{"quoted spaces", `print("a  b")`, `print("a b")`, false},
		{"owned word-wrap boundary", "one\ncopy", "one copy", true},
		{"identical multiline", "one\n\ncopy", "one\n\ncopy", true},
		{"explicit newline spaces", "first\nsecond", "first  \nsecond", false},
		{"wrapped explicit newline spaces", strings.Repeat("a", 78) + "\nfirst\nsecond", strings.Repeat("a", 78) + "first  \nsecond", false},
		{"full row explicit newline spaces", strings.Repeat("a", 77) + "\nb", strings.Repeat("a", 77) + " \nb", false},
		{"owned row splits a word", "one co\npy", "one copy", true},
		{"ownership disambiguates inserted newlines", "I am now\nhere", "I am nowhere", true},
		{"full row splits a word", strings.Repeat("a", 78) + "\nb", strings.Repeat("a", 78) + "b", true},
		{"wide full row splits a word", strings.Repeat("界", 39) + "\nend", strings.Repeat("界", 39) + "end", true},
		{"wrap trims trailing row space", strings.Repeat("a", 77) + "\n b", strings.Repeat("a", 77) + "  b", true},
		{"wrapped quoted spaces differ", strings.Repeat("a", 78) + "\n" + `print("a  b")`, strings.Repeat("a", 78) + `print("a b")`, false},
		{"blank rows", "one\n\ncopy", "one\ncopy", false},
		{"unicode whitespace", "one\u00a0copy", "one copy", false},
		{"different word", "one\nother", "one copy", false},
		{"different inline spacing", "ab cd", "a bcd", false},
		{"extra suffix", "one copy", "one copy extra", false},
		{"truncated message", "one copy extra", "one copy", false},
		{"empty", "", "", true},
		{"missing draft", "", "one copy", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := nudgeDraftMatches(tt.draft, tt.message, 78); got != tt.want {
				t.Fatalf("matches(%q, %q)=%v, want %v", tt.draft, tt.message, got, tt.want)
			}
		})
	}
	if nudgeDraftMatches(strings.Repeat("a", 78)+"\nb", strings.Repeat("a", 78)+"b", 0) {
		t.Fatal("unknown pane width must not join a word across rows")
	}
}

func TestNudgeComposer(t *testing.T) {
	for _, tt := range []struct {
		name, pane, prefix, want string
		observed                 bool
	}{
		{"empty", "❯ ", "❯ ", "", true},
		{"draft", "❯ keep one copy", "❯ ", "keep one copy", true},
		{"prompt in draft", "────\n❯ first line\n  ❯ \n────", "❯ ", "first line\n❯", true},
		{"boxed prompt in draft", "╭────╮\n│ ❯ first │\n│   ❯    │\n╰────╯", "❯ ", "first\n❯", true},
		{"literal box prompt in draft", "────\n❯ keep this draft\n  │❯ │\n────", "❯ ", "keep this draft\n│❯ │", true},
		{"literal heavy box prompt in draft", "────\n❯ keep this draft\n  ┃❯ ┃\n────", "❯ ", "keep this draft\n┃❯ ┃", true},
		{"indented box without composer", "  │❯ │\n────", "❯ ", "", false},
		{"heavy box clipped", "┃ ❯ ", "❯ ", "", false},
		{"border in draft", "────\n❯ first line\n  ────\n  last line\n────", "❯ ", "first line\n────\nlast line", true},
		{"rounded box in draft", "────\n❯ \n  ╭──╮\n  │draft│\n  ╰──╯\n────", "❯ ", "╭──╮\n│draft│\n╰──╯", true},
		{"rounded box before prompt in draft", "────\n❯ first\n  ╭──╮\n  ❯ \n  ╰──╯\n────", "❯ ", "first\n╭──╮\n❯\n╰──╯", true},
		{"boxed empty", feedbackSurveySessionFixture, "❯ ", "", true},
		{"boxed continuation", "╭────╮\n│ ❯    │\n│  keep me  │\n╰────╯", "❯ ", "keep me", true},
		{"multiline", "────\n❯ first\n  \n  second\n────\nstatus", "❯ ", "first\n\nsecond", true},
		{"suggestion", "────\n❯ \x1b[2mTry a suggestion\x1b[22m\n────", "❯ ", "", true},
		{"queued hint cursor", "\x1b[38;5;244m────────────────\n\x1b[38;5;246m❯\u00a0\x1b[7m\x1b[39mP\x1b[0;2mress up to edit queued messages\x1b[0m\n\x1b[38;5;244m────────────────", "❯ ", "", true},
		{"placeholder cursor", "────\n❯ \x1b[7mT\x1b[0;2mry a different task\x1b[0m\n────", "❯ ", "", true},
		{"letter before completion cursor", "────\n❯ x\x1b[2;7m \x1b[27mcompletion\x1b[0m\n────", "❯ ", "x completion", true},
		{"cursor moved to draft start", "────\n❯ \x1b[7mt\x1b[27myped\n────", "❯ ", "typed", true},
		{"cursor moved to single letter", "────\n❯\u00a0\x1b[7mT\x1b[0m\n────", "❯ ", "T", true},
		{"typed beside suggestion", "────\n❯ typed\x1b[2m suggestion\x1b[22m\n────", "❯ ", "typed suggestion", true},
		{"faint Codex text without a frame above", "› \x1b[2mmine\x1b[22m\n────", "› ", "mine", true},
		{"codex framed placeholder", "────\n› \x1b[2mAsk Codex to do anything\x1b[0m\n────", "› ", "", true},
		{"unframed ambiguous footer", "› \n\n  ? for shortcuts", "› ", "", false},
		{"unframed blank continuation", "› first\n  \n  last", "› ", "", false},
		{"unframed leading blanks", "› \n\n  keep this draft", "› ", "", false},
		{"unframed unknown boundary", "› first\nunknown layout", "› ", "", false},
		{"unframed trailing blank rows", "› first\n\n\n", "› ", "first", true},
		{"codex suggestion", "› \x1b[2mExplain this codebase\x1b[0m\n\n  gpt-5.5 low", "› ", "", true},
		{"codex footer", "› payload\n\n  gpt-5.5 low · /tmp/probe", "› ", "payload", true},
		{"codex live footer", "› payload\n\n  gpt-6-astra default · ~/city/.worktrees/gascity/lane-implementation-worker-codex-gascity\n\n", "› ", "payload", true},
		{"codex empty footer", "› \n\n  gpt-6-astra xhigh · ~/city/lane", "› ", "", true},
		{"codex multiline footer", "› first\n  \n  last\n\n  gpt-5.5 low · /tmp/probe", "› ", "first\n\nlast", true},
		{"codex literal footer in draft", "› first\n  \n  gpt-5.5 low · /tmp/probe\n  last\n\n  gpt-5.5 low · /tmp/probe", "› ", "first\n\ngpt-5.5 low · /tmp/probe\nlast", true},
		{"codex unknown footer", "› payload\n\n  gpt-5.5 unknown · /tmp/probe", "› ", "", false},
		{"codex footer missing cwd", "› payload\n\n  gpt-5.5 low", "› ", "", false},
		{"codex footer followed by unknown row", "› payload\n\n  gpt-5.5 low · /tmp/probe\n  unknown", "› ", "", false},
		{"codex footer with unindented continuation", "› first\nunknown\n\n  gpt-5.5 low · /tmp/probe", "› ", "", false},
		{"opaque paste", "› [Pasted Content 2048 chars]\n\n  ? for shortcuts", "› ", "", false},
		{"transcript", "❯ prior text\nanswer\n❯ ", "❯ ", "", true},
		{"missing prompt", "working", "❯ ", "", false},
		{"incomplete box", "│ ❯ \nunknown layout", "❯ ", "", false},
		{"clipped box", "│ ❯ ", "❯ ", "", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			reading := paneAtPrompt(tt.pane).readPaneComposer("%0", tt.pane, tt.prefix, false)
			got, observed := reading.draft, reading.observed
			if got != tt.want || observed != tt.observed {
				t.Fatalf("composer=(%q, %v), want (%q, %v)", got, observed, tt.want, tt.observed)
			}
		})
	}
}

// TestNudgeSubmitsPastedTabOnce covers each way a Claude pane can show a tab:
// Claude Code 2.1.332 replaces every pasted tab with four spaces, and a
// program that writes the tab byte leaves tmux to keep it or to paint spaces
// to the next terminal tab stop. The input starts at column 2. A row boundary
// in a narrow pane stands for one space, as it does for a typed space.
func TestNudgeSubmitsPastedTabOnce(t *testing.T) {
	for _, tc := range []struct {
		name, message, rendered string
		width                   int
	}{
		{"four spaces at column 5", "one\tcopy", "one    copy", 0},
		{"four spaces at column 9", "see the\tfile", "see the    file", 0},
		{"four spaces on a second row", "run this:\nmake\ttest", "run this:\nmake    test", 0},
		{"four spaces for two tabs", "one\tcopy\tx", "one    copy    x", 0},
		{"four spaces split by a wrap", strings.Repeat("a", 20) + "\tB", strings.Repeat("a", 20) + "\n   B", 24},
		{"four spaces before a padded word wrap", "one\tcopy longword", "one    copy   \nlongword", 16},
		{"four spaces after leading spaces", "  one\tcopy", "  one    copy", 0},
		{"four spaces after a joined emoji", "a\U0001F469\u200d\U0001F4BB\tcopy", "a\U0001F469\u200d\U0001F4BB    copy", 0},
		{"tab stop at column 5", "one\tcopy", "one   copy", 0},
		{"tab stop at column 9", "see the\tfile", "see the       file", 0},
		{"tab stop on a second row", "run this:\nmake\ttest", "run this:\nmake  test", 0},
		{"tab stops for two tabs", "one\tcopy\tx", "one   copy    x", 0},
		{"tab byte", "one\tcopy", "one\tcopy", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				assertTabNudgeSubmittedOnce(t, tc.message, tc.rendered, "", tc.width)
			})
		})
	}
}

// TestClaudePastedTabMatchesLikeFourTypedSpaces pins the class: where Claude
// Code shows a pasted tab as four spaces, a Claude composer matches the tabbed
// payload exactly where it matches the payload with four typed spaces, on
// every comparison path and at every width the callers use.
func TestClaudePastedTabMatchesLikeFourTypedSpaces(t *testing.T) {
	for _, tc := range []struct {
		name, message, rows string
		width               int
		want                bool
	}{
		{"one row", "one\tcopy", "one    copy", 0, true},
		{"one row in a wide pane", "one\tcopy", "one    copy", 118, true},
		{"second row", "run this:\nmake\ttest", "run this:\n  make    test", 0, true},
		{"word wrap", "one\tcopy longword", "one    copy\n  longword", 14, true},
		{"padded word wrap", "one\tcopy longword", "one    copy   \n  longword", 14, true},
		{"wrap inside the spaces", strings.Repeat("a", 20) + "\tB", strings.Repeat("a", 20) + "\n     B", 22, true},
		{"padding before an explicit newline", "one\t\ntwo", "one          \n  two", 118, true},
		{"five spaces", "one\tcopy", "one     copy", 118, false},
		{"padded wrap needs a width", "one\tcopy longword", "one    copy   \n  longword", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reading := readNudgeComposer("────\n❯ "+tc.rows+"\n────", "❯", true)
			typed := strings.ReplaceAll(tc.message, "\t", "    ")
			if got := reading.matches(typed, tc.width); got != tc.want {
				t.Fatalf("four typed spaces: matches(%q, %d)=%v, want %v", typed, tc.width, got, tc.want)
			}
			if got := reading.matches(tc.message, tc.width); got != tc.want {
				t.Fatalf("pasted tab: matches(%q, %d)=%v, want %v like four typed spaces", tc.message, tc.width, got, tc.want)
			}
		})
	}
}

// TestNudgeHoldsDraftThatMisrendersPastedTab keeps Enter back when the
// composer shows neither Claude Code's four spaces nor the terminal tab stop
// for every tab of the payload, and reports the paste as not submitted.
func TestNudgeHoldsDraftThatMisrendersPastedTab(t *testing.T) {
	for _, tc := range []struct{ name, message, rendered string }{
		{"five spaces", "one\tcopy", "one     copy"},
		{"two spaces", "one\tcopy", "one  copy"},
		{"truncated after four spaces", "one\tcopy", "one    cop"},
		{"four spaces, then a tab stop", "one\tcopy\tx", "one    copy   x"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tm, pane := newClaudeTabPane(t, "")
				d, err := tm.nudgeSessionDeliveryWith(t.Name(), tc.message, pane.paste(tc.rendered))
				if err != nil || d.Submit != runtime.NudgeSubmitNotSubmitted || pane.enters != 0 || len(pane.submitted) != 0 {
					t.Fatalf("delivery=%+v err=%v Enters=%d submitted=%q", d, err, pane.enters, pane.submitted)
				}
			})
		})
	}
}

// TestNudgeSubmitsCapturedClaudeCodeTabRow holds the composer Claude Code
// 2.1.332 showed on tmux 3.7b after a bracketed paste of message, with no
// Enter sent: a nonbreaking space follows the prompt glyph, and four spaces
// stand where the payload has a tab (gf-hvm9 step 1).
func TestNudgeSubmitsCapturedClaudeCodeTabRow(t *testing.T) {
	const message = "tab test, reply with the one word OK: A\tB"
	const rendered = "tab test, reply with the one word OK: A    B"
	frame := strings.Repeat("─", 160)
	synctest.Test(t, func(t *testing.T) {
		assertTabNudgeSubmittedOnce(t, message, rendered, frame+"\n❯\u00a0"+rendered+"\n"+frame, 160)
	})
}

// TestNudgeRetrySubmitsPastedTabDraftOnce resumes a four-space draft whose
// first Enter was lost: the retry compares the composer to the payload again
// and must submit the draft without a second paste.
func TestNudgeRetrySubmitsPastedTabDraftOnce(t *testing.T) {
	const message, rendered = "one\tcopy", "one    copy"
	synctest.Test(t, func(t *testing.T) {
		tm, pane := newClaudeTabPane(t, "")
		pastes := 0
		paste := func(target, text string, delay time.Duration) (int, error) {
			pastes++
			return pane.paste(rendered)(target, text, delay)
		}
		pane.loseEnter = true
		if d, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), message, "owner", paste); err != nil || d.Submit != runtime.NudgeSubmitNotSubmitted || pane.enters == 0 {
			t.Fatalf("lost Enter: delivery=%+v err=%v Enters=%d", d, err, pane.enters)
		}
		pane.loseEnter = false
		d, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), message, "owner", paste)
		if err != nil || d.Submit != runtime.NudgeSubmitConfirmed || pastes != 1 || !slices.Equal(pane.submitted, []string{rendered}) {
			t.Fatalf("retry: delivery=%+v err=%v pastes=%d submitted=%q", d, err, pastes, pane.submitted)
		}
	})
}

// newClaudeTabPane is a Claude pane whose prompt prefix reads back from tmux
// without its trailing space. A nonempty screen is the whole capture the pane
// returns while a paste is in its composer.
func newClaudeTabPane(t *testing.T, screen string) (*Tmux, *recoveryPane) {
	t.Helper()
	tm, pane := newRecoveryPane(t)
	tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
		if slices.Contains(args, "show-environment") && args[len(args)-1] == sessionReadyPromptEnvKey {
			return sessionReadyPromptEnvKey + "=❯", nil
		}
		out, err := pane.exec(args)
		if screen != "" && pane.draft != "" && out == pane.render() {
			out = screen
		}
		return out, err
	}}
	return tm, pane
}

// assertTabNudgeSubmittedOnce nudges a Claude pane whose composer shows
// rendered once the paste lands, and expects one Enter and one submission. A
// zero width keeps the pane's default width.
func assertTabNudgeSubmittedOnce(t *testing.T, message, rendered, screen string, width int) {
	t.Helper()
	tm, pane := newClaudeTabPane(t, screen)
	pane.width = width
	d, err := tm.nudgeSessionDeliveryWith(t.Name(), message, pane.paste(rendered))
	if err != nil || d.Submit != runtime.NudgeSubmitConfirmed || pane.enters != 1 || !slices.Equal(pane.submitted, []string{rendered}) {
		t.Fatalf("delivery=%+v err=%v Enters=%d submitted=%q", d, err, pane.enters, pane.submitted)
	}
}
