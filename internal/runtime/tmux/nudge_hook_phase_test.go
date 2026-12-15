package tmux

import (
	"bytes"
	"errors"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gastownhall/gascity/internal/runtime"
)

// A Claude Code pane shows "(running UserPromptSubmit hook…)" while a prompt's
// hooks run. A prompt submitted while the turn's FIRST prompt shows it is
// queued out of the turn's reach, with every later prompt behind it (gf-d74o).
func TestPaneShowsPromptHookPhase(t *testing.T) {
	rule := strings.Repeat("─", 40)
	frame := func(above ...string) string {
		return strings.Join(append(above, rule, "❯", rule, "  ⏵⏵ auto mode on · esc to interrupt"), "\n")
	}
	idle := func(above ...string) string {
		return strings.Join(append(above, rule, "❯", rule, claudeIdleFooter), "\n")
	}
	for _, tc := range []struct {
		name    string
		fixture string // testdata/claude-hook-phase/<fixture>
		pane    string
		want    bool
	}{
		// Captured from Claude Code 2.1.334 by gf-d74o, scrubbed: the first
		// prompt's one test hook running.
		{name: "2.1.334 captured, one hook", fixture: "2.1.334-first-prompt-one-hook.txt", want: true},
		// Written from the status template in the code of 2.1.333 to 2.1.337
		// for two hooks in one group, which is what a gc seat has.
		{name: "2.1.333 to 2.1.337, a gc seat's two hooks", fixture: "2.1.333-first-prompt-two-hooks.txt", want: true},
		// Captured mid-turn by gf-d74o, scrubbed: busy, a prompt queued, no hook.
		{name: "2.1.334 captured, busy with no hook", fixture: "2.1.334-busy-queued-no-hook.txt", want: false},
		{name: "2.1.333 captured, busy with no hook", fixture: "2.1.333-busy-queued-no-hook.txt", want: false},
		{name: "idle pane", pane: frame("✻ Worked for 3s", ""), want: false},
		{name: "plain busy spinner", pane: frame("✶ Stewing… (1m 13s · ↓ 264 tokens)"), want: false},
		{
			name: "idle pane whose last output quotes the line",
			pane: strings.Join([]string{"⏺ The pane said · Forming… (running UserPromptSubmit hook · 5s)", "", rule, "❯", rule, "  ⏵⏵ auto mode on"}, "\n"),
			want: false,
		},
		{
			name: "busy pane whose scrollback quotes the line above a plain spinner",
			pane: frame("⏺ The pane said · Forming… (running UserPromptSubmit hook · 5s)", "", "✶ Stewing… (12s · ↓ 40 tokens)", "  ⎿  Tip: a tip"),
			want: false,
		},
		{name: "another event's hooks", pane: frame("· Forming… (running PreToolUse hook · 2s)"), want: false},
		{name: "no composer frame", pane: "· Forming… (running UserPromptSubmit hook · 5s)\nesc to interrupt", want: false},
		// gf-xain: an idle pane whose transcript quotes the busy words and the
		// hook words is no hook phase. Busy is read from the composer's footer.
		// Each of the three read true at 016598401f, so every nudge to the idle
		// pane was deferred and nothing ended the deferral.
		{name: "idle pane, a prompt quoting both", pane: idle(idlePromptQuotingBoth...), want: false},
		{
			name: "idle pane, the busy words forty rows up",
			pane: idle(slices.Concat(
				[]string{"⏺ The footer said · esc to interrupt"},
				slices.Repeat([]string{"  ⎿  a line of output"}, 40),
				[]string{"⏺ The gate quoted the spinner as (running UserPromptSubmit hook · 5s) on an idle pane.", "", "✻ Worked for 12s", ""},
			)...),
			want: false,
		},
		{
			name: "idle pane, a quoted spinner timer",
			pane: idle("⏺ The busy pane showed ✶ Stewing… (12s · ↓ 40 tokens) and then", "  (running UserPromptSubmit hook · 5s).", "", "✻ Worked for 3s", ""),
			want: false,
		},
		{
			name: "idle pane, a prompt quoting the hook words only",
			pane: idle(`❯ Check why "(running UserPromptSubmit hook" shows`, "", "⏺ Checked; no issue found.", "", "✻ Worked for 4s", ""),
			want: false,
		},
		// gf-xain: on a busy pane only a spinner-shaped status row counts
		// (glyph, word, then the hook words), and the walk up from the
		// composer stops at a done row or a transcript row.
		{
			name: "busy pane, a todo under a plain spinner quoting the hook words",
			pane: frame("✶ Stewing… (12s · ↓ 40 tokens)", "  ⎿  ☐ Read the (running UserPromptSubmit hook status row"),
			want: false,
		},
		{name: "busy pane, a hook line above a done row", pane: frame(hookPhaseStatus, "✻ Worked for 4s", ""), want: false},
		{name: "busy pane, a hook line above a transcript row", pane: frame(hookPhaseStatus, "⏺ Checked; no issue found.", ""), want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			content := tc.pane
			if tc.fixture != "" {
				raw, err := os.ReadFile(filepath.Join("testdata", "claude-hook-phase", tc.fixture))
				if err != nil {
					t.Fatal(err)
				}
				content = string(raw)
			}
			lines := strings.Split(runtime.RenderPeek(content).Output, "\n")
			if got := paneShowsPromptHookPhase(lines); got != tc.want {
				t.Fatalf("paneShowsPromptHookPhase = %v, want %v", got, tc.want)
			}
			// The hook phase is a busy pane: the busy reading is unchanged.
			if tc.want && !paneContainsBusyIndicator(lines) {
				t.Fatal("a pane in the hook phase must still read busy")
			}
		})
	}
}

// hookPhaseStatus is the status a gc seat shows while its two hooks run.
const hookPhaseStatus = "· Forming… (running UserPromptSubmit hooks… 1/2 · 3s)"

// claudeIdleFooter is the footer row under an idle composer. A busy pane
// appends " · esc to interrupt".
const claudeIdleFooter = "  ⏵⏵ auto mode on (shift+tab to cycle)"

// idlePromptQuotingBoth is the transcript of an idle pane whose last prompt
// quotes the busy words and the hook words (the gate's pane, gf-xain).
var idlePromptQuotingBoth = []string{
	`❯ Check why "esc to interrupt" and "(running UserPromptSubmit hook" interact`,
	"",
	"⏺ Checked; no issue found.",
	"",
	"✻ Worked for 4s",
	"",
}

// hookPhasePane is a recoveryPane drawn where Claude Code draws it: its
// transcript, the status row just above the composer, and the busy words in
// the footer row under the composer. It shows the hook phase until hookUntil
// and records when each submit and paste reached it.
type hookPhasePane struct {
	*recoveryPane
	hookUntil  time.Time
	transcript []string
	enteredAt  []time.Time
	pastes     int
}

func newHookPhasePane(t *testing.T) (*Tmux, *hookPhasePane) {
	t.Helper()
	tm, p := newRecoveryPane(t)
	h := &hookPhasePane{recoveryPane: p}
	tm.exec = &fakeExecutor{fn: h.exec}
	return tm, h
}

func (h *hookPhasePane) showing() bool { return time.Now().Before(h.hookUntil) }

func (h *hookPhasePane) exec(args []string) (string, error) {
	before := h.enters
	out, err := h.recoveryPane.exec(args)
	if h.enters > before {
		h.enteredAt = append(h.enteredAt, time.Now())
	}
	if strings.Contains(strings.Join(args, " "), "capture-pane") && strings.TrimSpace(out) != "draft-ownership-changed" {
		out = h.draw(out)
	}
	return out, err
}

// draw moves recoveryPane's busy words from the top of its capture into the
// footer row under the composer, and puts the hook status just above it.
func (h *hookPhasePane) draw(capture string) string {
	composer, busy := strings.CutPrefix(capture, "esc to interrupt\n")
	rows := slices.Clone(h.transcript)
	if h.showing() {
		rows = append(rows, hookPhaseStatus)
	}
	footer := claudeIdleFooter
	if busy || h.showing() {
		footer += " · esc to interrupt"
	}
	return strings.Join(append(rows, composer, footer), "\n")
}

// paste lands the text and then runs then, which may open the hook phase.
func (h *hookPhasePane) paste(then func()) func(string, string, time.Duration) (int, error) {
	inner := h.recoveryPane.paste("")
	return func(target, text string, timeout time.Duration) (int, error) {
		h.pastes++
		n, err := inner(target, text, timeout)
		if then != nil {
			then()
		}
		return n, err
	}
}

// requirePlainHookPhaseDeferral pins point 4 of gf-sxux: the deferral is a
// plain one, which the queue requeues with no attempt spent, and never a held
// draft reported to an operator.
func requirePlainHookPhaseDeferral(t *testing.T, d runtime.NudgeDelivery, err error) {
	t.Helper()
	if !errors.Is(err, ErrNudgeDraftDeferred) || !errors.Is(err, ErrNudgePromptHookPhase) {
		t.Fatalf("err = %v, want the plain hook-phase deferral", err)
	}
	if errors.Is(err, runtime.ErrNudgeDraftUnowned) || errors.Is(err, runtime.ErrNudgeDraftUnmatched) || errors.Is(err, errNudgeAwaitingRender) {
		t.Fatalf("the hook-phase deferral carries a draft hold's error: %v", err)
	}
	if d.Held != nil || d.Landed() {
		t.Fatalf("delivery = %+v, want nothing held and nothing landed", d)
	}
}

// Point 2: the capture before the paste shows the hook phase. Nothing is
// pasted and nothing is submitted.
func TestNudgeDefersBeforePasteWhileHookPhaseShows(t *testing.T) {
	const message = "one\ntwo\nthree"
	t.Run("an empty line: no paste, no Enter, a plain deferral with its reason", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, h := newHookPhasePane(t)
			h.busy, h.hookUntil = true, time.Now().Add(time.Hour)
			var logged bytes.Buffer
			log.SetOutput(&logged)
			t.Cleanup(func() { log.SetOutput(os.Stderr) })
			d, err := tm.nudgeSessionDeliveryWith(t.Name(), message, h.paste(nil))
			requirePlainHookPhaseDeferral(t, d, err)
			if h.pastes != 0 || h.enters != 0 {
				t.Fatalf("pastes=%d Enters=%d, want neither", h.pastes, h.enters)
			}
			if h.options[nudgeDraftPayloadOption] != "" {
				t.Fatalf("a deferred nudge staged paste ownership: %v", h.options)
			}
			// Point 5: the reason is recorded, the prompt is not.
			if !strings.Contains(logged.String(), "reason=hook_phase") || strings.Contains(logged.String(), "three") {
				t.Fatalf("log = %q, want reason=hook_phase and no prompt text", logged.String())
			}
		})
	})
	// Guard, green before and after: recovery of gc's own older paste never
	// submits into a busy pane (recoverStagedDraft), and the hook phase is
	// always busy, so recovery's Enter needs no gate of its own.
	t.Run("gc's own earlier paste of another message is not submitted", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, h := newHookPhasePane(t)
			h.busy, h.loseEnter = true, true
			if d, err := tm.nudgeSessionDeliveryWith(t.Name(), "an earlier nudge", h.paste(nil)); err != nil || d.Submit != runtime.NudgeSubmitNotSubmitted {
				t.Fatalf("setup: delivery=%+v err=%v", d, err)
			}
			h.agePaste(t, time.Minute) // old enough for recovery to submit it
			h.loseEnter, h.enters, h.pastes = false, 0, 0
			h.hookUntil = time.Now().Add(time.Hour)
			if _, err := tm.nudgeSessionDeliveryWith(t.Name(), message, h.paste(nil)); !errors.Is(err, ErrNudgeDraftDeferred) {
				t.Fatalf("err = %v, want a deferral", err)
			}
			if h.enters != 0 || h.pastes != 0 || h.draft != "an earlier nudge" {
				t.Fatalf("Enters=%d pastes=%d draft=%q, want the earlier paste left alone", h.enters, h.pastes, h.draft)
			}
		})
	})
	t.Run("a plain busy pane with no hook phase is delivered as before", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, h := newHookPhasePane(t)
			h.busy = true
			d, err := tm.nudgeSessionDeliveryWith(t.Name(), message, h.paste(nil))
			if err != nil || d.Submit != runtime.NudgeSubmitUnverified || h.pastes != 1 || h.enters != 1 || !slices.Equal(h.submitted, []string{message}) {
				t.Fatalf("delivery=%+v err=%v pastes=%d Enters=%d submitted=%q", d, err, h.pastes, h.enters, h.submitted)
			}
		})
	})
	// gf-xain: at 016598401f this idle pane read as a hook phase and every
	// nudge to it was deferred. It is pasted and submitted, as at 8f1fed55.
	t.Run("an idle pane whose transcript quotes the busy and hook words is delivered", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, h := newHookPhasePane(t)
			h.transcript = idlePromptQuotingBoth
			d, err := tm.nudgeSessionDeliveryWith(t.Name(), message, h.paste(nil))
			if err != nil || !d.Landed() || h.pastes != 1 || h.enters != 1 || !slices.Equal(h.submitted, []string{message}) {
				t.Fatalf("delivery=%+v err=%v pastes=%d Enters=%d submitted=%q, want the nudge pasted and submitted once", d, err, h.pastes, h.enters, h.submitted)
			}
		})
	})
}

// Point 3: a turn can end and the next one open between the paste and the
// Enter. The look before the Enter holds it while the hook phase shows.
func TestNudgeHoldsEnterWhileHookPhaseShows(t *testing.T) {
	const message = "one\ntwo\nthree"
	t.Run("the phase ends inside the budget: one Enter, after it ended", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, h := newHookPhasePane(t)
			h.busy = true
			d, err := tm.nudgeSessionDeliveryWith(t.Name(), message, h.paste(func() {
				h.hookUntil = time.Now().Add(4 * time.Second)
			}))
			if err != nil || d.Submit != runtime.NudgeSubmitUnverified {
				t.Fatalf("delivery=%+v err=%v", d, err)
			}
			if h.pastes != 1 || h.enters != 1 || !slices.Equal(h.submitted, []string{message}) {
				t.Fatalf("pastes=%d Enters=%d submitted=%q, want one of each", h.pastes, h.enters, h.submitted)
			}
			if h.enteredAt[0].Before(h.hookUntil) {
				t.Fatalf("Enter sent %s before the hook phase ended", h.hookUntil.Sub(h.enteredAt[0]))
			}
		})
	})
	t.Run("the phase outlasts the budget: no Enter, unconfirmed, and the retry submits the draft it finds", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, h := newHookPhasePane(t)
			h.busy = true
			start := time.Now()
			d, err := tm.deliverNudge(t.Name(), message, "", h.paste(func() {
				h.hookUntil = time.Now().Add(time.Hour)
			}), nil)
			if !errors.Is(err, errNudgeAwaitingRender) || d.Submit != runtime.NudgeSubmitUnconfirmed || !d.Landed() {
				t.Fatalf("delivery=%+v err=%v, want what an unseen paste returns", d, err)
			}
			if h.enters != 0 || h.draft != message {
				t.Fatalf("Enters=%d draft=%q, want no Enter and the paste kept", h.enters, h.draft)
			}
			if held := time.Since(start); held > tm.cfg.NudgeLockTimeout {
				t.Fatalf("held the Enter %s, past the lock budget %s", held, tm.cfg.NudgeLockTimeout)
			}

			// A retry while the phase still shows sends nothing.
			d, err = tm.nudgeSessionDeliveryWith(t.Name(), message, h.paste(nil))
			requirePlainHookPhaseDeferral(t, d, err)
			if h.enters != 0 || h.pastes != 1 {
				t.Fatalf("Enters=%d pastes=%d during the phase", h.enters, h.pastes)
			}

			// After it: the submit only, never a second paste.
			h.hookUntil = time.Now()
			d, err = tm.nudgeSessionDeliveryWith(t.Name(), message, h.paste(nil))
			if err != nil || !d.Landed() {
				t.Fatalf("retry delivery=%+v err=%v", d, err)
			}
			if h.pastes != 1 || h.enters != 1 || !slices.Equal(h.submitted, []string{message}) {
				t.Fatalf("pastes=%d Enters=%d submitted=%q, want the one paste submitted once", h.pastes, h.enters, h.submitted)
			}
		})
	})
}
