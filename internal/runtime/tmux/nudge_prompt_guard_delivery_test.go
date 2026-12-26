package tmux

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/session"
)

// The looks for a permission prompt (#2892) inside the delivery every live
// nudge goes through: under the nudge lock, before the paste, and before every
// submit. nudge_prompt_guard_test.go covers the refusals that happen before
// anything is typed; these cover a prompt that comes up once the paste is in
// the input line, on a pane that models the paste's ownership marks.

// promptGuardedPane is a recoveryPane whose looks for a permission prompt can
// be made to show one, or to fail, from a chosen point on.
type promptGuardedPane struct {
	*recoveryPane
	prompt string
	// looks counts the guard's captures of the pane.
	looks int
	// promptFromLook shows the prompt from that look on (1-based).
	promptFromLook int
	// promptAfterPaste shows the prompt as soon as the paste landed.
	promptAfterPaste bool
	// lookErr fails every look from lookErrFromLook on (1-based), or every
	// look after the paste when lookErrAfterPaste is set.
	lookErr           error
	lookErrFromLook   int
	lookErrAfterPaste bool
	pasted            bool
	// lineUnderPrompt, when set, is what the delivery's own reads of the
	// input line show while the prompt is up, whether the capture runs alone
	// or as the branch an ownership check takes. Claude Code draws a prompt
	// in place of the input line, so on a real pane those reads see the
	// prompt too. Left empty, they keep seeing the input line.
	lineUnderPrompt string
}

func newPromptGuardedPane(t *testing.T) (*Tmux, *promptGuardedPane) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "claude-approval", "edit-80x24.txt"))
	if err != nil {
		t.Fatalf("reading fixture: %v", err)
	}
	tm, base := newRecoveryPane(t)
	pane := &promptGuardedPane{recoveryPane: base, prompt: string(data)}
	tm.exec = &fakeExecutor{fn: pane.exec}
	return tm, pane
}

// isPromptLook reports whether args is the guard's capture: the plain
// 40-line capture checkNoApprovalPromptIn takes. The delivery's own reads of
// the input line ask for attributes and joined rows.
func isPromptLook(args []string) bool {
	return slices.Contains(args, "capture-pane") && slices.Contains(args, "-40") &&
		!slices.Contains(args, "-e") && !slices.Contains(args, "-J")
}

// promptUp reports whether the next look would show the prompt.
func (p *promptGuardedPane) promptUp() bool {
	return (p.promptFromLook > 0 && p.looks+1 >= p.promptFromLook) || (p.promptAfterPaste && p.pasted)
}

// readsTheScreen reports whether args captures the pane: a capture-pane run
// alone, or as the branch an if-shell takes.
func (p *promptGuardedPane) readsTheScreen(args []string) bool {
	i := slices.Index(args, "if-shell")
	if i < 0 {
		return slices.Contains(args, "capture-pane")
	}
	r := args[i+1:]
	command := r[4]
	if !p.condition(r[3]) {
		if len(r) < 6 {
			return false
		}
		command = r[5]
	}
	return strings.HasPrefix(command, "capture-pane")
}

func (p *promptGuardedPane) exec(args []string) (string, error) {
	if !isPromptLook(args) {
		if p.lineUnderPrompt != "" && p.promptUp() && p.readsTheScreen(args) {
			return p.lineUnderPrompt, nil
		}
		return p.recoveryPane.exec(args)
	}
	p.looks++
	if p.lookErr != nil && ((p.lookErrFromLook > 0 && p.looks >= p.lookErrFromLook) || (p.lookErrAfterPaste && p.pasted)) {
		return "", p.lookErr
	}
	if (p.promptFromLook > 0 && p.looks >= p.promptFromLook) || (p.promptAfterPaste && p.pasted) {
		return p.prompt, nil
	}
	return p.recoveryPane.exec(args)
}

func (p *promptGuardedPane) paste() func(string, string, time.Duration) (int, error) {
	inner := p.recoveryPane.paste("")
	return func(target, text string, timeout time.Duration) (int, error) {
		p.pasted = true
		return inner(target, text, timeout)
	}
}

// guardedNudgeMessage is the one message every delivery in this file sends.
const guardedNudgeMessage = "run the tests"

func deliverGuarded(t *testing.T, tm *Tmux, pane *promptGuardedPane) (runtime.NudgeDelivery, error) {
	t.Helper()
	return tm.deliverNudge(t.Name(), guardedNudgeMessage, "", pane.paste(), tm.pendingPromptRecheck(t.Name()))
}

// The prompt is up at the first look under the nudge lock: nothing is pasted
// and no submit is sent.
func TestNudgeDeliveryRefusesPromptUnderTheNudgeLock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tm, pane := newPromptGuardedPane(t)
		pane.promptFromLook = 1

		d, err := deliverGuarded(t, tm, pane)
		if !errors.Is(err, runtime.ErrPendingInteraction) {
			t.Fatalf("delivery = %+v, %v, want runtime.ErrPendingInteraction", d, err)
		}
		if d.Landed() || pane.pasted || pane.enters != 0 {
			t.Fatalf("delivery %+v pasted=%t enters=%d, want nothing typed", d, pane.pasted, pane.enters)
		}
	})
}

// The prompt comes up while the message is being pasted: the paste sits in
// the input line, but Enter would now answer the prompt, so none is sent. The
// evidence says the paste landed and was not submitted.
func TestNudgeDeliverySendsNoEnterWhenPromptAppearsAfterThePaste(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tm, pane := newPromptGuardedPane(t)
		pane.promptAfterPaste = true

		d, err := deliverGuarded(t, tm, pane)
		if !errors.Is(err, runtime.ErrPendingInteraction) {
			t.Fatalf("delivery = %+v, %v, want runtime.ErrPendingInteraction", d, err)
		}
		if !d.Landed() || d.Submit != runtime.NudgeSubmitNotSubmitted {
			t.Fatalf("delivery = %+v, want a landed paste that was not submitted", d)
		}
		if pane.enters != 0 || len(pane.submitted) != 0 {
			t.Fatalf("enters=%d submitted=%q, want no Enter", pane.enters, pane.submitted)
		}
	})
}

// The look before Enter cannot read the pane: a look that cannot rule a
// prompt out refuses the submit like a prompt on screen does.
func TestNudgeDeliverySendsNoEnterWhenTheLookBeforeItCannotReadThePane(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tm, pane := newPromptGuardedPane(t)
		pane.lookErr = errors.New("capture-pane: timed out")
		pane.lookErrAfterPaste = true

		d, err := deliverGuarded(t, tm, pane)
		if !errors.Is(err, errPromptLookFailed) || !errors.Is(err, pane.lookErr) {
			t.Fatalf("delivery = %+v, %v, want the failed look", d, err)
		}
		if !d.Landed() || pane.enters != 0 {
			t.Fatalf("delivery = %+v enters=%d, want a landed paste and no Enter", d, pane.enters)
		}
	})
}

// A look that refuses only a re-send, after the first submit went out, stops
// the re-sends and reports the submit unconfirmed rather than failed: that
// submit may already have delivered the message, and a caller that retries a
// failure would send it twice.
func TestNudgeDeliveryReportsARefusedReSendUnconfirmed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tm, pane := newPromptGuardedPane(t)
		pane.loseEnter = true // the pane never turns busy, so the submit is re-sent
		pane.lookErr = errors.New("capture-pane: timed out")
		pane.lookErrFromLook = 4 // under the lock, before the paste, before the first submit

		d, err := deliverGuarded(t, tm, pane)
		if err != nil || d.Submit != runtime.NudgeSubmitUnconfirmed || !d.Landed() {
			t.Fatalf("delivery = %+v, %v, want a landed paste with an unconfirmed submit", d, err)
		}
		if !errors.Is(unconfirmedSubmitError(t.Name(), d), ErrNudgeSubmitUnconfirmed) {
			t.Fatalf("the retry signal for %+v is not ErrNudgeSubmitUnconfirmed", d)
		}
		if pane.enters != 1 {
			t.Fatalf("sent Enter %d times, want 1 (the re-send refused)", pane.enters)
		}
	})
}

// Without a prompt the guarded delivery still submits, after three looks.
func TestNudgeDeliveryDeliversWhenNoPromptAppears(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tm, pane := newPromptGuardedPane(t)

		d, err := deliverGuarded(t, tm, pane)
		if err != nil || d.Submit != runtime.NudgeSubmitConfirmed {
			t.Fatalf("delivery = %+v, %v, want a confirmed submit", d, err)
		}
		if !slices.Equal(pane.submitted, []string{"run the tests"}) {
			t.Fatalf("submitted %q, want the message", pane.submitted)
		}
		if pane.looks < 3 {
			t.Fatalf("looks = %d, want at least 3 (under the lock, before the paste, before the submit)", pane.looks)
		}
	})
}

// A delivery that is given no look takes none. Only tests call the delivery
// that way now. The startup prompt once went through this unguarded seam, and
// so was typed into a permission prompt that was already on screen; it takes
// the looks every live nudge takes (the "startup" cases of
// TestNudgeDeliveryNeverTypesIntoAPermissionPrompt).
func TestNudgeDeliveryWithoutALookTakesNone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tm, pane := newPromptGuardedPane(t)
		pane.promptFromLook = 1

		d, err := tm.deliverNudge(t.Name(), "startup prompt", "", pane.paste(), nil)
		if err != nil || !d.Landed() || pane.looks != 0 {
			t.Fatalf("delivery = %+v, %v, looks = %d, want a delivery with no look", d, err, pane.looks)
		}
	})
}

// keyRecordingPane is a promptGuardedPane that records every command that
// would put a key into the pane: a send-keys the fake ran (alone or as the
// taken branch of an if-shell) and a paste-buffer. The paste itself goes
// through the paste function and is seen as pane.pasted.
type keyRecordingPane struct {
	*promptGuardedPane
	keys []string
}

func newKeyRecordingPane(t *testing.T) (*Tmux, *keyRecordingPane) {
	t.Helper()
	tm, base := newPromptGuardedPane(t)
	pane := &keyRecordingPane{promptGuardedPane: base}
	tm.exec = &fakeExecutor{fn: pane.exec}
	return tm, pane
}

func (p *keyRecordingPane) exec(args []string) (string, error) {
	if i := slices.Index(args, "if-shell"); i >= 0 {
		r := args[i+1:]
		command := r[4]
		if !p.condition(r[3]) {
			command = ""
			if len(r) >= 6 {
				command = r[5]
			}
		}
		if strings.HasPrefix(command, "send-keys") {
			p.keys = append(p.keys, command)
		}
	} else if slices.Contains(args, "send-keys") || slices.Contains(args, "paste-buffer") {
		p.keys = append(p.keys, strings.Join(args, " "))
	}
	return p.promptGuardedPane.exec(args)
}

// A nudge never answers or dismisses a pending permission prompt, whether the
// input line is empty or holds text the nudge does not own (a draft an
// operator typed, or a prompt Claude restored after an interrupt).
//
// The second case is where this fork differs from upstream: upstream clears
// such a draft and delivers, the fork holds the nudge and leaves the draft
// (see ErrNudgeDraftDeferred). Either way the property is the same: with the
// prompt up no key reaches the pane, and a held nudge sends no key at all, so
// it has nothing that a prompt appearing later could take as an answer.
func TestNudgeDeliveryNeverTypesIntoAPermissionPrompt(t *testing.T) {
	const unowned = "half a sentence the operator had typed"
	for _, tc := range []struct{ name, draft string }{
		{"empty input line", ""},
		{"unowned draft in the input line", unowned},
	} {
		t.Run(tc.name+", prompt up at the first look", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tm, pane := newKeyRecordingPane(t)
				pane.draft = tc.draft
				pane.promptFromLook = 1

				d, err := deliverGuarded(t, tm, pane.promptGuardedPane)
				if !errors.Is(err, runtime.ErrPendingInteraction) {
					t.Fatalf("delivery = %+v, %v, want runtime.ErrPendingInteraction", d, err)
				}
				if d.Landed() || pane.pasted || len(pane.keys) != 0 || pane.enters != 0 || pane.draft != tc.draft {
					t.Fatalf("delivery %+v pasted=%t keys=%q enters=%d draft=%q, want nothing typed and the line as it was",
						d, pane.pasted, pane.keys, pane.enters, pane.draft)
				}
			})
		})
	}

	// Empty line, prompt comes up once the paste is in: the paste was typed
	// before there was a prompt, and after it no key is sent.
	t.Run("empty input line, prompt comes up after the paste", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, pane := newKeyRecordingPane(t)
			pane.promptAfterPaste = true

			d, err := deliverGuarded(t, tm, pane.promptGuardedPane)
			if !errors.Is(err, runtime.ErrPendingInteraction) {
				t.Fatalf("delivery = %+v, %v, want runtime.ErrPendingInteraction", d, err)
			}
			if len(pane.keys) != 0 || pane.enters != 0 || len(pane.submitted) != 0 {
				t.Fatalf("keys=%q enters=%d submitted=%q, want no key after the paste", pane.keys, pane.enters, pane.submitted)
			}
		})
	})

	// Unowned draft, no prompt yet: the nudge is held and sends no key at
	// all, neither a clear nor a paste nor Enter. A prompt that comes up
	// afterwards therefore finds nothing of the nudge's to act on, and the
	// next attempt refuses at the first look.
	t.Run("unowned draft in the input line, prompt comes up later", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, pane := newKeyRecordingPane(t)
			pane.draft = unowned

			d, err := deliverGuarded(t, tm, pane.promptGuardedPane)
			if !errors.Is(err, ErrNudgeDraftDeferred) {
				t.Fatalf("delivery = %+v, %v, want ErrNudgeDraftDeferred (the nudge held behind the draft)", d, err)
			}
			if d.Landed() || pane.pasted || len(pane.keys) != 0 || pane.enters != 0 || pane.draft != unowned {
				t.Fatalf("held delivery %+v pasted=%t keys=%q enters=%d draft=%q, want no key sent and the draft kept",
					d, pane.pasted, pane.keys, pane.enters, pane.draft)
			}

			pane.promptFromLook = pane.looks + 1
			d, err = deliverGuarded(t, tm, pane.promptGuardedPane)
			if !errors.Is(err, runtime.ErrPendingInteraction) {
				t.Fatalf("delivery with the prompt up = %+v, %v, want runtime.ErrPendingInteraction", d, err)
			}
			if d.Landed() || pane.pasted || len(pane.keys) != 0 || pane.enters != 0 || pane.draft != unowned {
				t.Fatalf("delivery %+v pasted=%t keys=%q enters=%d draft=%q, want nothing typed with the prompt up",
					d, pane.pasted, pane.keys, pane.enters, pane.draft)
			}
		})
	})

	// The fork's own Enter path. An earlier nudge's paste is still in the
	// input line, provably the nudge's own and old enough to recover, so the
	// next delivery submits it before its own paste. That Enter gets a look
	// like every other submit. Here the prompt comes up after the look under
	// the nudge lock and before the recovery's Enter: no key is sent, and the
	// earlier paste stays held in the input line.
	t.Run("own earlier paste in the input line, prompt comes up before the recovery Enter", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, pane := newKeyRecordingPane(t)
			const earlier = "an earlier nudge"
			stageOwnEarlierPaste(t, tm, pane, earlier)

			pane.promptFromLook = pane.looks + 2 // the look under the lock still sees no prompt
			d, err := deliverGuarded(t, tm, pane.promptGuardedPane)
			if d.Landed() || pane.pasted || len(pane.keys) != 0 || pane.enters != 0 || len(pane.submitted) != 0 || pane.draft != earlier {
				t.Fatalf("delivery %+v pasted=%t keys=%q enters=%d submitted=%q draft=%q, want no key sent and the earlier paste kept",
					d, pane.pasted, pane.keys, pane.enters, pane.submitted, pane.draft)
			}
			if !errors.Is(err, runtime.ErrPendingInteraction) || !errors.Is(err, ErrNudgeDraftDeferred) {
				t.Fatalf("delivery = %+v, %v, want the nudge deferred by the look's refusal", d, err)
			}
			if d.Held == nil || d.Held.State != "own_paste" {
				t.Fatalf("held = %+v, want the earlier paste reported as a held own paste", d.Held)
			}
		})
	})

	// The same pane with no prompt: the looks let the recovery through. The
	// earlier paste is submitted, then the nudge is delivered, with a look
	// under the lock, before the recovery's Enter, before the paste and
	// before the submit.
	t.Run("own earlier paste in the input line, no prompt", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, pane := newKeyRecordingPane(t)
			const earlier = "an earlier nudge"
			stageOwnEarlierPaste(t, tm, pane, earlier)

			looks := pane.looks
			d, err := deliverGuarded(t, tm, pane.promptGuardedPane)
			if err != nil || !d.Landed() || !slices.Equal(pane.submitted, []string{earlier, guardedNudgeMessage}) {
				t.Fatalf("delivery = %+v, %v, submitted %q, want the earlier paste and then the nudge", d, err, pane.submitted)
			}
			if got := pane.looks - looks; got < 4 {
				t.Fatalf("looks = %d, want at least 4 (under the lock, before the recovery's Enter, before the paste, before the submit)", got)
			}
		})
	})

	// The recheck of a paste that survived submit verification. Every Enter
	// of the delivery was swallowed by a busy pane, so the delivery records
	// the paste as retained, waits, and may press Enter once more if the pane
	// reads idle with the same paste in the line. Here the pane turns idle
	// with a permission prompt up before the recheck begins: no key is sent
	// and no retained mark is recorded (the mark says the paste was last seen
	// in the line, and a prompt hides the line; this delivery has no retry
	// owner, so nobody would read the mark as a receipt). The delivery ends as
	// the look before the first submit ends it: a pending interaction beside the
	// landed, unsubmitted paste, so its caller waits for the prompt instead of
	// counting a failed attempt. The paste stays in the input line, and once
	// the prompt is gone the retry submits it without pasting again.
	t.Run("own paste still in the input line, prompt comes up before the recheck begins", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, pane := newKeyRecordingPane(t)
			pane.busy, pane.loseEnter = true, true
			start := time.Now()
			settled, keys, enters := false, 0, 0
			tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
				if !settled && time.Since(start) >= 3*time.Second {
					// After the delivery's last swallowed Enter and before
					// its recheck: the pane is idle again and would take an
					// Enter, and a prompt is on screen from the next look on.
					settled = true
					pane.busy, pane.loseEnter = false, false
					pane.promptFromLook = pane.looks + 1
					keys, enters = len(pane.keys), pane.enters
				}
				return pane.exec(args)
			}}

			d, err := deliverGuarded(t, tm, pane.promptGuardedPane)
			if !settled || !errors.Is(err, runtime.ErrPendingInteraction) || !d.Landed() || d.Submit != runtime.NudgeSubmitNotSubmitted {
				t.Fatalf("settled=%t delivery = %+v, %v, want a landed paste reported not submitted beside runtime.ErrPendingInteraction", settled, d, err)
			}
			if len(pane.keys) != keys || pane.enters != enters || len(pane.submitted) != 0 || pane.draft != guardedNudgeMessage {
				t.Fatalf("keys=%q (had %d) enters=%d (had %d) submitted=%q draft=%q, want no key once the prompt is up and the paste kept",
					pane.keys, keys, pane.enters, enters, pane.submitted, pane.draft)
			}
			if mark := pane.options[retainedNudgeOption("")]; mark != "" {
				t.Fatalf("the recheck recorded a retained mark %q with the prompt up", mark)
			}

			pane.promptFromLook, pane.pasted = 0, false
			d, err = deliverGuarded(t, tm, pane.promptGuardedPane)
			if err != nil || !d.Landed() || pane.pasted || !slices.Equal(pane.submitted, []string{guardedNudgeMessage}) {
				t.Fatalf("retry with the prompt gone: delivery = %+v, %v, pasted=%t submitted=%q, want the kept paste submitted once",
					d, err, pane.pasted, pane.submitted)
			}
		})
	})

	// The prompt comes up later: after the recheck recorded its mark and
	// read the line, before its Enter. No key is sent, the mark stays, and
	// the delivery ends as a pending interaction as above. The owner's next
	// delivery
	// then meets a pane that shows the prompt where the input line was. It
	// settles the mark by reading the input line, and under a prompt that
	// read is not of the line, so it takes a look first: the delivery ends as
	// a pending interaction, types nothing and acknowledges nothing. Once the
	// prompt is answered the kept paste is submitted once.
	t.Run("own paste retained, prompt comes up between the recheck's mark and its Enter and stays up", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, pane := newKeyRecordingPane(t)
			pane.busy, pane.loseEnter = true, true
			marked, read, keys, enters := false, false, 0, 0
			tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
				out, err := pane.exec(args)
				switch {
				case !marked && pane.options[retainedNudgeOption("owner")] != "":
					// The mark is in: the pane is idle again and would take
					// an Enter.
					marked = true
					pane.busy, pane.loseEnter = false, false
				case marked && !read && pane.readsTheScreen(args) && slices.Contains(args, "if-shell"):
					// The recheck has read the paste in the line: a prompt is
					// on screen from the next look, the one before its Enter.
					read = true
					pane.promptFromLook = pane.looks + 1
					keys, enters = len(pane.keys), pane.enters
				}
				return out, err
			}}
			deliver := func() (runtime.NudgeDelivery, error) {
				return tm.deliverNudge(t.Name(), guardedNudgeMessage, "owner", pane.paste(), tm.pendingPromptRecheck(t.Name()))
			}

			d, err := deliver()
			if !marked || !read || !errors.Is(err, runtime.ErrPendingInteraction) || !d.Landed() || d.Submit != runtime.NudgeSubmitNotSubmitted {
				t.Fatalf("marked=%t read=%t delivery = %+v, %v, want a landed paste reported not submitted beside runtime.ErrPendingInteraction", marked, read, d, err)
			}
			if len(pane.keys) != keys || pane.enters != enters || len(pane.submitted) != 0 || pane.draft != guardedNudgeMessage {
				t.Fatalf("keys=%q (had %d) enters=%d (had %d) submitted=%q draft=%q, want no key once the prompt is up and the paste kept",
					pane.keys, keys, pane.enters, enters, pane.submitted, pane.draft)
			}
			if pane.options[retainedNudgeOption("owner")] == "" {
				t.Fatal("the mark the recheck recorded before the prompt came up is gone")
			}

			// The owner's next delivery, the prompt still up and drawn over
			// the input line.
			pane.lineUnderPrompt, pane.pasted = pane.prompt, false
			pane.promptFromLook = pane.looks + 1
			d, err = deliver()
			if !errors.Is(err, runtime.ErrPendingInteraction) {
				t.Fatalf("next delivery with the prompt up = %+v, %v, want runtime.ErrPendingInteraction", d, err)
			}
			if d.Landed() || pane.pasted || len(pane.keys) != keys || pane.enters != enters || len(pane.submitted) != 0 || pane.draft != guardedNudgeMessage {
				t.Fatalf("delivery %+v pasted=%t keys=%q enters=%d submitted=%q draft=%q, want nothing typed, nothing acknowledged and the paste kept",
					d, pane.pasted, pane.keys, pane.enters, pane.submitted, pane.draft)
			}

			pane.promptFromLook, pane.lineUnderPrompt = 0, "" // the prompt is answered
			d, err = deliver()
			if err != nil || !d.Landed() || pane.pasted || !slices.Equal(pane.submitted, []string{guardedNudgeMessage}) {
				t.Fatalf("delivery with the prompt gone = %+v, %v, pasted=%t submitted=%q, want the kept paste submitted once",
					d, err, pane.pasted, pane.submitted)
			}
		})
	})

	// The recheck waits a second between its mark and its read of the input
	// line, and a line read empty there counts as a late Enter: the message is
	// acknowledged. A prompt that comes up during that wait, with a screen
	// that reads as an empty input line, must not reach that read: the paste
	// is still there, behind the prompt. The look is taken again immediately
	// before the read, so the delivery ends as a pending interaction, the
	// paste and its mark are kept, and the paste is submitted once when the
	// prompt is answered.
	t.Run("own paste retained, a prompt whose screen reads as an empty input line comes up while the recheck waits", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, pane := newKeyRecordingPane(t)
			empty := *pane.recoveryPane
			emptyLine := empty.render()
			pane.busy, pane.loseEnter = true, true
			marked, keys, enters := false, 0, 0
			tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
				out, err := pane.exec(args)
				if !marked && pane.options[retainedNudgeOption("owner")] != "" {
					// The mark is in. The turn ends and a prompt comes up
					// while the recheck waits: the look that follows the mark
					// still sees none, the one after the wait does.
					marked = true
					pane.busy, pane.loseEnter = false, false
					pane.promptFromLook, pane.lineUnderPrompt = pane.looks+2, emptyLine
					keys, enters = len(pane.keys), pane.enters
				}
				return out, err
			}}
			deliver := func() (runtime.NudgeDelivery, error) {
				return tm.deliverNudge(t.Name(), guardedNudgeMessage, "owner", pane.paste(), tm.pendingPromptRecheck(t.Name()))
			}

			d, err := deliver()
			if !marked || !errors.Is(err, runtime.ErrPendingInteraction) || !d.Landed() || d.Submit != runtime.NudgeSubmitNotSubmitted {
				t.Fatalf("marked=%t delivery = %+v, %v, want runtime.ErrPendingInteraction beside a paste reported not submitted (an empty read under a prompt is no late Enter)", marked, d, err)
			}
			if len(pane.keys) != keys || pane.enters != enters || len(pane.submitted) != 0 || pane.draft != guardedNudgeMessage {
				t.Fatalf("keys=%q (had %d) enters=%d (had %d) submitted=%q draft=%q, want no key once the prompt is up and the paste kept",
					pane.keys, keys, pane.enters, enters, pane.submitted, pane.draft)
			}
			if pane.options[retainedNudgeOption("owner")] == "" || pane.options[nudgeDraftPayloadOption] != runtime.NudgePayloadDigest(guardedNudgeMessage) {
				t.Fatalf("marks after the refusal = %v, want the paste's marks kept", pane.options)
			}

			pane.promptFromLook, pane.lineUnderPrompt, pane.pasted = 0, "", false // the prompt is answered
			d, err = deliver()
			if err != nil || !d.Landed() || pane.pasted || !slices.Equal(pane.submitted, []string{guardedNudgeMessage}) {
				t.Fatalf("delivery with the prompt gone = %+v, %v, pasted=%t submitted=%q, want the kept paste submitted once",
					d, err, pane.pasted, pane.submitted)
			}
		})
	})

	// A delivery that the look before its first Enter ended as a pending
	// interaction reads the input line once more as it returns, to retire
	// the marks of a paste that is gone. Under a prompt whose screen reads as
	// an empty input line that read must not retire them: the paste is still
	// there, and without its marks the retry would hold it as text nobody
	// owns and the message would never be sent. The marks are kept, and the
	// retry submits the paste once when the prompt is answered.
	t.Run("own paste left unsent by a prompt whose screen reads as an empty input line keeps its marks", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, pane := newKeyRecordingPane(t)
			empty := *pane.recoveryPane
			emptyLine := empty.render()
			// The prompt comes up at the third look, the one before the first
			// Enter: under the lock and before the paste there is none. From
			// then on the delivery's reads see the prompt's screen.
			pane.promptFromLook = 3
			tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
				out, err := pane.exec(args)
				if pane.looks >= pane.promptFromLook && pane.promptFromLook > 0 {
					pane.lineUnderPrompt = emptyLine
				}
				return out, err
			}}
			deliver := func() (runtime.NudgeDelivery, error) {
				return tm.deliverNudge(t.Name(), guardedNudgeMessage, "owner", pane.paste(), tm.pendingPromptRecheck(t.Name()))
			}

			d, err := deliver()
			if !errors.Is(err, runtime.ErrPendingInteraction) || !d.Landed() || d.Submit != runtime.NudgeSubmitNotSubmitted || pane.enters != 0 || pane.draft != guardedNudgeMessage {
				t.Fatalf("delivery = %+v, %v, enters=%d draft=%q, want a landed paste, no Enter and the refusal", d, err, pane.enters, pane.draft)
			}
			if got, want := pane.options[nudgeDraftPayloadOption], runtime.NudgePayloadDigest(guardedNudgeMessage); got != want {
				t.Fatalf("paste mark after the refusal = %q, want %q kept: the paste is still in the input line", got, want)
			}

			pane.promptFromLook, pane.lineUnderPrompt, pane.pasted = 0, "", false // the prompt is answered
			d, err = deliver()
			if err != nil || !d.Landed() || pane.pasted || !slices.Equal(pane.submitted, []string{guardedNudgeMessage}) || pane.enters != 1 {
				t.Fatalf("delivery with the prompt gone = %+v, %v, pasted=%t submitted=%q enters=%d, want the kept paste submitted once",
					d, err, pane.pasted, pane.submitted, pane.enters)
			}
		})
	})

	// The read that settles a retained mark takes an empty input line for a
	// late Enter and acknowledges the message. A prompt whose screen reads as
	// an empty input line must never reach that read: the paste is still
	// there, behind the prompt. The look comes first, so the delivery ends as
	// a pending interaction with nothing typed and nothing acknowledged.
	t.Run("own paste retained, a prompt whose screen reads as an empty input line", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, pane := newKeyRecordingPane(t)
			stageRetainedPaste(t, tm, pane, guardedNudgeMessage, "owner")
			empty := *pane.recoveryPane
			empty.draft = ""
			pane.lineUnderPrompt = empty.render()
			pane.promptFromLook = pane.looks + 1

			d, err := tm.deliverNudge(t.Name(), guardedNudgeMessage, "owner", pane.paste(), tm.pendingPromptRecheck(t.Name()))
			if !errors.Is(err, runtime.ErrPendingInteraction) {
				t.Fatalf("delivery = %+v, %v, want runtime.ErrPendingInteraction (an empty read under a prompt is no late Enter)", d, err)
			}
			if d.Landed() || pane.pasted || len(pane.keys) != 0 || pane.enters != 0 || len(pane.submitted) != 0 || pane.draft != guardedNudgeMessage {
				t.Fatalf("delivery %+v pasted=%t keys=%q enters=%d submitted=%q draft=%q, want nothing typed, nothing acknowledged and the paste kept",
					d, pane.pasted, pane.keys, pane.enters, pane.submitted, pane.draft)
			}
		})
	})

	// The same for every recorded permission prompt: with a retained mark
	// set and that prompt on the pane, the owner's next delivery ends as a
	// pending interaction, whatever the layout reads as.
	t.Run("own paste retained, every recorded prompt layout", func(t *testing.T) {
		dir := filepath.Join("testdata", "claude-approval")
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		prompts := 0
		for _, entry := range entries {
			data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
			if err != nil {
				t.Fatal(err)
			}
			screen := string(data)
			if parseApprovalPrompt(screen) == nil {
				continue // an idle capture, not a prompt
			}
			prompts++
			t.Run(entry.Name(), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					tm, pane := newKeyRecordingPane(t)
					stageRetainedPaste(t, tm, pane, guardedNudgeMessage, "owner")
					pane.prompt, pane.lineUnderPrompt = screen, screen
					pane.promptFromLook = pane.looks + 1

					d, err := tm.deliverNudge(t.Name(), guardedNudgeMessage, "owner", pane.paste(), tm.pendingPromptRecheck(t.Name()))
					if !errors.Is(err, runtime.ErrPendingInteraction) {
						t.Fatalf("delivery = %+v, %v, want runtime.ErrPendingInteraction", d, err)
					}
					if d.Landed() || pane.pasted || len(pane.keys) != 0 || pane.enters != 0 || len(pane.submitted) != 0 || pane.draft != guardedNudgeMessage {
						t.Fatalf("delivery %+v pasted=%t keys=%q enters=%d submitted=%q draft=%q, want nothing typed, nothing acknowledged and the paste kept",
							d, pane.pasted, pane.keys, pane.enters, pane.submitted, pane.draft)
					}
				})
			})
		}
		if prompts < 10 {
			t.Fatalf("read %d prompt layouts from %s, want the recorded set", prompts, dir)
		}
	})

	// The recheck's other entry: the submit went out, the idle pane turned
	// busy, and a redraw drew over the input line, so the read after the
	// submit could not say whether the paste had left. A delivery with a
	// retry identity then records the retry receipt (the retained mark),
	// waits a second, reads the line again, and may press Enter once on its
	// unchanged paste. With no prompt the looks let all of it through.
	for _, scenario := range []string{"lost Enter", "late Enter", "still obscured"} {
		t.Run("input line hidden by a busy redraw after the submit, no prompt, "+scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tm, pane := newKeyRecordingPane(t)
				pane.loseEnter = true
				redraw := hideLineAfterFirstEnter(tm, pane, nil)
				redraw.lateEnter, redraw.stays = scenario == "late Enter", scenario == "still obscured"
				guard := tm.pendingPromptRecheck(t.Name())

				d, err := tm.deliverNudge(t.Name(), guardedNudgeMessage, "owner", pane.paste(), guard)
				if scenario == "still obscured" {
					if err != nil || d.Submit != runtime.NudgeSubmitUnconfirmed || pane.enters != 1 || pane.draft != guardedNudgeMessage || pane.options[retainedNudgeOption("owner")] == "" {
						t.Fatalf("obscured: delivery = %+v, %v, enters=%d draft=%q marks=%v, want an unconfirmed submit, one Enter, the paste and its receipt kept",
							d, err, pane.enters, pane.draft, pane.options)
					}
					redraw.stays, pane.pasted = false, false
					d, err = tm.deliverNudge(t.Name(), guardedNudgeMessage, "owner", pane.paste(), guard)
				}
				if err != nil || d.UnconfirmedSubmitError(t.Name()) != nil || pane.pasted != (scenario != "still obscured") || !slices.Equal(pane.submitted, []string{guardedNudgeMessage}) {
					t.Fatalf("delivery = %+v, %v, pasted=%t submitted=%q, want the message pasted once and submitted once", d, err, pane.pasted, pane.submitted)
				}
				if want := map[string]int{"lost Enter": 2, "late Enter": 1, "still obscured": 2}[scenario]; pane.enters != want {
					t.Fatalf("sent Enter %d times, want %d", pane.enters, want)
				}
				if scenario == "lost Enter" && pane.looks < 6 {
					t.Fatalf("looks = %d, want at least 6 (under the lock, before the paste, before the submit, after the receipt, before the recheck's read, before its Enter)", pane.looks)
				}
				if d, err := tm.deliverNudge(t.Name(), "next", "", pane.paste(), guard); err != nil || !slices.Equal(pane.submitted, []string{guardedNudgeMessage, "next"}) {
					t.Fatalf("following delivery = %+v, %v, submitted %q, want it delivered after the first", d, err, pane.submitted)
				}
			})
		})
	}

	// A permission prompt is on screen when that recheck begins. The receipt
	// is recorded first: the Enter may have taken (the pane did turn busy),
	// and without the receipt the owner's retry would find an empty line and
	// paste the message a second time. Recording it reads nothing from the
	// line and sends no key. The look comes immediately after it and ends the
	// delivery before the wait, as a pending interaction beside a landed paste
	// whose submit is unconfirmed (the line was never read). The owner's next
	// delivery reads the receipt only after a look of its own. Once the prompt
	// is answered the message is acknowledged if its Enter took, and submitted
	// by one Enter if it did not: in neither case is it pasted again.
	for _, tc := range []struct {
		name string
		lost bool
	}{
		{"the Enter took", false},
		{"the Enter was lost", true},
	} {
		t.Run("input line hidden by a busy redraw after the submit, prompt up when the recheck begins, "+tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tm, pane := newKeyRecordingPane(t)
				pane.loseEnter = tc.lost
				raised := false
				redraw := hideLineAfterFirstEnter(tm, pane, func([]string) {
					if !raised {
						raised = true
						pane.promptFromLook = pane.looks + 1 // the recheck's first look
					}
				})
				deliver := func() (runtime.NudgeDelivery, error) {
					return tm.deliverNudge(t.Name(), guardedNudgeMessage, "owner", pane.paste(), tm.pendingPromptRecheck(t.Name()))
				}

				d, err := deliver()
				if redraw.began.IsZero() || !errors.Is(err, runtime.ErrPendingInteraction) || !d.Landed() || d.Submit != runtime.NudgeSubmitUnconfirmed {
					t.Errorf("began=%t delivery = %+v, %v, want a landed paste with an unconfirmed submit beside runtime.ErrPendingInteraction", !redraw.began.IsZero(), d, err)
				}
				if len(pane.keys) != redraw.keys || pane.enters != 1 {
					t.Errorf("keys=%q (had %d) enters=%d, want no key once the prompt is up", pane.keys, redraw.keys, pane.enters)
				}
				if pane.options[retainedNudgeOption("owner")] == "" || pane.options[nudgeDraftPayloadOption] != runtime.NudgePayloadDigest(guardedNudgeMessage) {
					t.Errorf("marks after the refusal = %v, want the retry receipt and the paste's marks", pane.options)
				}
				if waited := time.Since(redraw.began); waited >= submitDraftRecoveryBackoff {
					t.Errorf("the recheck waited %s with the prompt up, want it ended at the look after the receipt", waited)
				}

				// The owner's next delivery, the redraw over, the prompt still
				// up and drawn over the input line.
				redraw.over = true
				keys, enters := len(pane.keys), pane.enters
				pane.lineUnderPrompt, pane.pasted = pane.prompt, false
				pane.promptFromLook = pane.looks + 1
				d, err = deliver()
				if !errors.Is(err, runtime.ErrPendingInteraction) || d.Landed() || pane.pasted || len(pane.keys) != keys || pane.enters != enters {
					t.Errorf("next delivery with the prompt up = %+v, %v, pasted=%t keys=%q enters=%d, want runtime.ErrPendingInteraction with nothing typed and nothing acknowledged",
						d, err, pane.pasted, pane.keys, pane.enters)
				}

				pane.promptFromLook, pane.lineUnderPrompt = 0, "" // the prompt is answered
				d, err = deliver()
				if err != nil || !d.Landed() || d.UnconfirmedSubmitError(t.Name()) != nil || pane.pasted || !slices.Equal(pane.submitted, []string{guardedNudgeMessage}) {
					t.Fatalf("delivery with the prompt gone = %+v, %v, pasted=%t submitted=%q, want the message delivered once and never pasted a second time",
						d, err, pane.pasted, pane.submitted)
				}
				if want := map[bool]int{false: 1, true: 2}[tc.lost]; pane.enters != want {
					t.Fatalf("sent Enter %d times in all, want %d", pane.enters, want)
				}
			})
		})
	}

	// The prompt comes up while that recheck waits, after its receipt and the
	// look that follows it, and its screen reads as an empty input line. The
	// Enter was lost, so the paste is still there, behind the prompt. A line
	// read empty would be taken for a late Enter and the message acknowledged
	// unsent. The look immediately before that read ends the delivery as a
	// pending interaction; the receipt is kept, and the paste is submitted
	// once when the prompt is answered.
	t.Run("input line hidden by a busy redraw after the submit, a prompt whose screen reads as an empty input line comes up while the recheck waits", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, pane := newKeyRecordingPane(t)
			empty := *pane.recoveryPane
			emptyLine := empty.render()
			pane.loseEnter = true
			marked := false
			redraw := hideLineAfterFirstEnter(tm, pane, func([]string) {
				if !marked && pane.options[retainedNudgeOption("owner")] != "" {
					// The receipt is in. The look after it still sees no
					// prompt; the one after the wait does.
					marked = true
					pane.promptFromLook, pane.lineUnderPrompt = pane.looks+2, emptyLine
				}
			})
			deliver := func() (runtime.NudgeDelivery, error) {
				return tm.deliverNudge(t.Name(), guardedNudgeMessage, "owner", pane.paste(), tm.pendingPromptRecheck(t.Name()))
			}

			d, err := deliver()
			if !marked || !errors.Is(err, runtime.ErrPendingInteraction) || !d.Landed() || d.Submit != runtime.NudgeSubmitUnconfirmed {
				t.Fatalf("marked=%t delivery = %+v, %v, want runtime.ErrPendingInteraction beside an unconfirmed submit (an empty read under a prompt is no late Enter)", marked, d, err)
			}
			if len(pane.keys) != redraw.keys || pane.enters != 1 || len(pane.submitted) != 0 || pane.draft != guardedNudgeMessage {
				t.Fatalf("keys=%q (had %d) enters=%d submitted=%q draft=%q, want no key once the prompt is up and the paste kept",
					pane.keys, redraw.keys, pane.enters, pane.submitted, pane.draft)
			}
			if pane.options[retainedNudgeOption("owner")] == "" || pane.options[nudgeDraftPayloadOption] != runtime.NudgePayloadDigest(guardedNudgeMessage) {
				t.Fatalf("marks after the refusal = %v, want the retry receipt and the paste's marks kept", pane.options)
			}

			pane.promptFromLook, pane.lineUnderPrompt, pane.pasted = 0, "", false // the prompt is answered
			d, err = deliver()
			if err != nil || !d.Landed() || pane.pasted || !slices.Equal(pane.submitted, []string{guardedNudgeMessage}) || pane.enters != 2 {
				t.Fatalf("delivery with the prompt gone = %+v, %v, pasted=%t submitted=%q enters=%d, want the kept paste submitted by one Enter",
					d, err, pane.pasted, pane.submitted, pane.enters)
			}
		})
	})

	// The prompt comes up later still: the redraw is over, the recheck has
	// read its unchanged paste on an idle pane and is about to press its one
	// Enter. That Enter gets the look every submit gets: no key is sent. The
	// paste was read in the line, so it is reported not submitted.
	t.Run("input line hidden by a busy redraw after the submit, prompt comes up before the recheck's Enter", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, pane := newKeyRecordingPane(t)
			pane.loseEnter = true
			marked, read := false, false
			redraw := hideLineAfterFirstEnter(tm, pane, func(args []string) {
				switch {
				case !marked && pane.options[retainedNudgeOption("owner")] != "":
					marked = true
				case marked && !read && pane.readsTheScreen(args) && slices.Contains(args, "if-shell"):
					// The recheck has read the paste in the line: a prompt is
					// on screen from the next look, the one before its Enter.
					read = true
					pane.promptFromLook = pane.looks + 1
				}
			})
			deliver := func() (runtime.NudgeDelivery, error) {
				return tm.deliverNudge(t.Name(), guardedNudgeMessage, "owner", pane.paste(), tm.pendingPromptRecheck(t.Name()))
			}

			d, err := deliver()
			if !marked || !read || !errors.Is(err, runtime.ErrPendingInteraction) || !d.Landed() || d.Submit != runtime.NudgeSubmitNotSubmitted {
				t.Fatalf("marked=%t read=%t delivery = %+v, %v, want a landed paste reported not submitted beside runtime.ErrPendingInteraction", marked, read, d, err)
			}
			if len(pane.keys) != redraw.keys || pane.enters != 1 || len(pane.submitted) != 0 || pane.draft != guardedNudgeMessage {
				t.Fatalf("keys=%q (had %d) enters=%d submitted=%q draft=%q, want no key once the prompt is up and the paste kept",
					pane.keys, redraw.keys, pane.enters, pane.submitted, pane.draft)
			}

			pane.promptFromLook, pane.pasted = 0, false // the prompt is answered
			d, err = deliver()
			if err != nil || !d.Landed() || pane.pasted || !slices.Equal(pane.submitted, []string{guardedNudgeMessage}) || pane.enters != 2 {
				t.Fatalf("delivery with the prompt gone = %+v, %v, pasted=%t submitted=%q enters=%d, want the kept paste submitted by one Enter",
					d, err, pane.pasted, pane.submitted, pane.enters)
			}
		})
	})

	// The look before that recheck's read cannot read the pane. No key is
	// sent and nothing is acknowledged. The receipt is in, so the delivery
	// reports the submit unconfirmed and its owner retries against the
	// receipt. It does not end as lost ownership, which is final: the paste
	// is still in the line and would never be submitted.
	t.Run("input line hidden by a busy redraw after the submit, the look before the recheck's read cannot read the pane", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, pane := newKeyRecordingPane(t)
			pane.loseEnter = true
			marked := false
			redraw := hideLineAfterFirstEnter(tm, pane, func([]string) {
				if !marked && pane.options[retainedNudgeOption("owner")] != "" {
					marked = true
					pane.lookErr, pane.lookErrFromLook = errors.New("capture-pane: timed out"), pane.looks+2
				}
			})
			deliver := func() (runtime.NudgeDelivery, error) {
				return tm.deliverNudge(t.Name(), guardedNudgeMessage, "owner", pane.paste(), tm.pendingPromptRecheck(t.Name()))
			}

			d, err := deliver()
			if !marked || err != nil || !d.Landed() || d.Submit != runtime.NudgeSubmitUnconfirmed {
				t.Fatalf("marked=%t delivery = %+v, %v, want a landed paste with an unconfirmed submit", marked, d, err)
			}
			if len(pane.keys) != redraw.keys || pane.enters != 1 || pane.draft != guardedNudgeMessage || pane.options[retainedNudgeOption("owner")] == "" {
				t.Fatalf("keys=%q (had %d) enters=%d draft=%q marks=%v, want no key after the failed look, the paste and its receipt kept",
					pane.keys, redraw.keys, pane.enters, pane.draft, pane.options)
			}

			pane.lookErr, pane.lookErrFromLook, pane.pasted = nil, 0, false // the pane can be read again
			d, err = deliver()
			if err != nil || !d.Landed() || pane.pasted || !slices.Equal(pane.submitted, []string{guardedNudgeMessage}) || pane.enters != 2 {
				t.Fatalf("retry = %+v, %v, pasted=%t submitted=%q enters=%d, want the kept paste submitted by one Enter",
					d, err, pane.pasted, pane.submitted, pane.enters)
			}
		})
	})

	// The submit took, the redraw hid the line, and the recheck could not
	// settle it: the line was still obscured at its read, or the look before
	// that read could not read the pane. No prompt is anywhere. The delivery
	// reports the submit unconfirmed with its receipt in. As it returns it
	// reads the input line once more, and by then the line can be read and is
	// empty. That read must not retire the paste's mark: the receipt is read
	// against it, and without it the owner's retry ends as lost ownership, a
	// dead letter for a message that was submitted. The mark stays, and the
	// retry acknowledges the message after a look of its own, with no key.
	for _, tc := range []struct {
		name     string
		obscured bool
	}{
		{"the line still obscured at the recheck's read and the redraw over right after it", true},
		{"the look before the recheck's read cannot read the pane", false},
	} {
		t.Run("input line hidden by a busy redraw after a submit that took, "+tc.name+", the delivery's closing read keeps the paste's mark", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tm, pane := newKeyRecordingPane(t)
				marked, read := false, false
				var redraw *busyRedraw
				redraw = hideLineAfterFirstEnter(tm, pane, func(args []string) {
					switch {
					case !marked && pane.options[retainedNudgeOption("owner")] != "":
						marked = true
						if !tc.obscured {
							pane.lookErr, pane.lookErrFromLook = errors.New("capture-pane: timed out"), pane.looks+2
						}
					case tc.obscured && marked && !read && pane.readsTheScreen(args) && slices.Contains(args, "if-shell"):
						// The recheck has read the line and could not see it.
						// The redraw ends now, before the delivery returns.
						read = true
						redraw.stays, redraw.over = false, true
					}
				})
				redraw.stays = tc.obscured
				deliver := func() (runtime.NudgeDelivery, error) {
					return tm.deliverNudge(t.Name(), guardedNudgeMessage, "owner", pane.paste(), tm.pendingPromptRecheck(t.Name()))
				}

				d, err := deliver()
				if !marked || read != tc.obscured || err != nil || !d.Landed() || d.Submit != runtime.NudgeSubmitUnconfirmed || pane.enters != 1 || len(pane.keys) != redraw.keys {
					t.Fatalf("marked=%t read=%t delivery = %+v, %v, enters=%d keys=%q (had %d), want a landed paste with an unconfirmed submit, no error and no key after the Enter",
						marked, read, d, err, pane.enters, pane.keys, redraw.keys)
				}
				if pane.options[retainedNudgeOption("owner")] == "" || pane.options[nudgeDraftPayloadOption] != runtime.NudgePayloadDigest(guardedNudgeMessage) {
					t.Fatalf("marks after the delivery = %v, want the retry receipt and the paste's mark it is read against", pane.options)
				}

				pane.lookErr, pane.lookErrFromLook, pane.pasted, pane.busy = nil, 0, false, false // the turn is over, the pane can be read
				d, err = deliver()
				if err != nil || !d.Landed() || d.UnconfirmedSubmitError(t.Name()) != nil {
					t.Fatalf("retry = %+v, %v, want the message acknowledged: its Enter took", d, err)
				}
				if pane.pasted || !slices.Equal(pane.submitted, []string{guardedNudgeMessage}) || pane.enters != 1 || len(pane.keys) != redraw.keys {
					t.Fatalf("retry: pasted=%t submitted=%q enters=%d keys=%q, want no second paste and no key", pane.pasted, pane.submitted, pane.enters, pane.keys)
				}
			})
		})
	}

	// The look before a RE-SEND. The first Enter went out and the pane was not
	// seen turning busy, so the submit is about to be sent again, and the look
	// before that second Enter finds a permission prompt: no key is sent. The
	// first Enter may have taken (the prompt can be the very turn it started),
	// so a delivery with a retry owner leaves the retry receipt behind and
	// ends as a pending interaction beside a landed paste whose submit is
	// unconfirmed: its owner waits for the prompt to be answered instead of
	// counting a failed attempt. The owner's next delivery settles the receipt
	// after a look of its own. An empty line is the Enter that took: the
	// message is acknowledged and never pasted a second time. The unchanged
	// paste still in the line is submitted by one Enter. Other text in the
	// line ends the delivery as lost ownership, and that text is neither
	// cleared nor submitted.
	for _, tc := range []struct {
		name string
		// took: the first Enter submitted the message and the agent went
		// straight to the prompt, so no busy indicator was ever read.
		took bool
		// drawn: the delivery's own reads of the screen see the prompt while
		// it is up, as on a real pane.
		drawn bool
		// typed is text found in the input line once the prompt is answered.
		typed string
	}{
		{name: "the Enter took", took: true},
		{name: "the Enter took, the prompt drawn over the input line", took: true, drawn: true},
		{name: "the Enter was lost"},
		{name: "the Enter was lost, the prompt drawn over the input line", drawn: true},
		{name: "the Enter took, other text in the line afterwards", took: true, typed: unowned},
	} {
		t.Run("first Enter not seen turning the pane busy, prompt up before the re-send, "+tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tm, pane := newKeyRecordingPane(t)
				if tc.took {
					pane.afterEnter = func() { pane.busy = false }
				} else {
					pane.loseEnter = true
				}
				if tc.drawn {
					pane.lineUnderPrompt = pane.prompt
				}
				raised, keys := false, 0
				tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
					out, err := pane.exec(args)
					if !raised && pane.enters == 1 {
						// The first Enter is out: the prompt is on screen from
						// the next look on, the one before the re-send.
						raised = true
						pane.promptFromLook = pane.looks + 1
						keys = len(pane.keys)
					}
					return out, err
				}}
				deliver := func() (runtime.NudgeDelivery, error) {
					return tm.deliverNudge(t.Name(), guardedNudgeMessage, "owner", pane.paste(), tm.pendingPromptRecheck(t.Name()))
				}

				d, err := deliver()
				if !raised || !errors.Is(err, runtime.ErrPendingInteraction) || !d.Landed() || d.Submit != runtime.NudgeSubmitUnconfirmed {
					t.Errorf("raised=%t delivery = %+v, %v, want a landed paste with an unconfirmed submit beside runtime.ErrPendingInteraction", raised, d, err)
				}
				if len(pane.keys) != keys || pane.enters != 1 {
					t.Errorf("keys=%q (had %d) enters=%d, want no key once the prompt is up", pane.keys, keys, pane.enters)
				}
				if pane.options[retainedNudgeOption("owner")] == "" || pane.options[nudgeDraftPayloadOption] != runtime.NudgePayloadDigest(guardedNudgeMessage) {
					t.Errorf("marks after the refusal = %v, want the retry receipt and the paste's marks", pane.options)
				}

				// The owner's next delivery, the prompt still up and drawn over
				// the input line.
				enters := pane.enters
				pane.lineUnderPrompt, pane.pasted = pane.prompt, false
				pane.promptFromLook = pane.looks + 1
				d, err = deliver()
				if !errors.Is(err, runtime.ErrPendingInteraction) || d.Landed() || pane.pasted || len(pane.keys) != keys || pane.enters != enters {
					t.Errorf("next delivery with the prompt up = %+v, %v, pasted=%t keys=%q enters=%d, want runtime.ErrPendingInteraction with nothing typed and nothing acknowledged",
						d, err, pane.pasted, pane.keys, pane.enters)
				}

				pane.promptFromLook, pane.lineUnderPrompt, pane.loseEnter = 0, "", false // the prompt is answered
				if tc.typed != "" {
					pane.draft = tc.typed
				}
				d, err = deliver()
				if pane.pasted || !slices.Equal(pane.submitted, []string{guardedNudgeMessage}) {
					t.Fatalf("delivery with the prompt gone = %+v, %v, pasted=%t submitted=%q, want the message delivered once and never pasted a second time",
						d, err, pane.pasted, pane.submitted)
				}
				switch {
				case tc.typed != "":
					if err != nil || d.Submit != runtime.NudgeSubmitOwnershipLost || len(pane.keys) != keys || pane.draft != tc.typed {
						t.Fatalf("delivery over other text = %+v, %v, keys=%q draft=%q, want lost ownership, no key and the text kept", d, err, pane.keys, pane.draft)
					}
				case tc.took:
					if err != nil || !d.Landed() || d.UnconfirmedSubmitError(t.Name()) != nil || pane.enters != 1 || len(pane.keys) != keys {
						t.Fatalf("delivery after the Enter that took = %+v, %v, enters=%d keys=%q, want the message acknowledged with no key sent", d, err, pane.enters, pane.keys)
					}
				default:
					if err != nil || !d.Landed() || d.UnconfirmedSubmitError(t.Name()) != nil || pane.enters != 2 {
						t.Fatalf("delivery after the lost Enter = %+v, %v, enters=%d, want the kept paste submitted by one Enter", d, err, pane.enters)
					}
				}
			})
		})
	}

	// The same refused re-send where the look could not read the pane (no
	// prompt was found). The delivery keeps its ending, an unconfirmed submit
	// with no error, and leaves the same receipt. Its closing read of the
	// line does not retire the paste's mark the receipt is read against, so
	// if the first Enter took, the owner's retry acknowledges the message and
	// does not paste it a second time.
	t.Run("first Enter not seen turning the pane busy, the look before the re-send cannot read the pane, the Enter took", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, pane := newKeyRecordingPane(t)
			pane.afterEnter = func() { pane.busy = false }
			failed, keys := false, 0
			tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
				out, err := pane.exec(args)
				if !failed && pane.enters == 1 {
					failed = true
					pane.lookErr, pane.lookErrFromLook = errors.New("capture-pane: timed out"), pane.looks+1
					keys = len(pane.keys)
				}
				return out, err
			}}
			deliver := func() (runtime.NudgeDelivery, error) {
				return tm.deliverNudge(t.Name(), guardedNudgeMessage, "owner", pane.paste(), tm.pendingPromptRecheck(t.Name()))
			}

			d, err := deliver()
			if !failed || err != nil || !d.Landed() || d.Submit != runtime.NudgeSubmitUnconfirmed || pane.enters != 1 || len(pane.keys) != keys {
				t.Fatalf("failed=%t delivery = %+v, %v, enters=%d keys=%q, want a landed paste with an unconfirmed submit and no key after the failed look", failed, d, err, pane.enters, pane.keys)
			}
			if pane.options[retainedNudgeOption("owner")] == "" || pane.options[nudgeDraftPayloadOption] != runtime.NudgePayloadDigest(guardedNudgeMessage) {
				t.Fatalf("marks after the failed look = %v, want the retry receipt and the paste's mark", pane.options)
			}

			pane.lookErr, pane.lookErrFromLook, pane.pasted = nil, 0, false // the pane can be read again
			d, err = deliver()
			if err != nil || !d.Landed() || d.UnconfirmedSubmitError(t.Name()) != nil {
				t.Fatalf("retry = %+v, %v, want the message acknowledged: its Enter took", d, err)
			}
			if pane.pasted || !slices.Equal(pane.submitted, []string{guardedNudgeMessage}) || pane.enters != 1 || len(pane.keys) != keys {
				t.Fatalf("retry: pasted=%t submitted=%q enters=%d keys=%q, want no second paste and no key", pane.pasted, pane.submitted, pane.enters, pane.keys)
			}
		})
	})

	// The receipt says an emptied line is an Enter that took, so it is left
	// only when a submit key went out. Here tmux fails the first submit: no
	// key reached the pane, and the look before the second finds a prompt.
	// No receipt is recorded and the delivery keeps its ending. The paste is
	// still in the line, and the retry submits it by one Enter.
	t.Run("prompt up before the re-send, the first submit never reached the pane: no receipt", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, pane := newKeyRecordingPane(t)
			failed := false
			tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
				if i := slices.Index(args, "if-shell"); !failed && i >= 0 && strings.HasPrefix(args[i+5], "send-keys") {
					failed = true
					pane.promptFromLook = pane.looks + 1
					return "", errors.New("send-keys: server busy")
				}
				return pane.exec(args)
			}}
			deliver := func() (runtime.NudgeDelivery, error) {
				return tm.deliverNudge(t.Name(), guardedNudgeMessage, "owner", pane.paste(), tm.pendingPromptRecheck(t.Name()))
			}

			d, err := deliver()
			if !failed || err != nil || !d.Landed() || d.Submit != runtime.NudgeSubmitUnconfirmed || pane.enters != 0 || len(pane.keys) != 0 {
				t.Fatalf("failed=%t delivery = %+v, %v, enters=%d keys=%q, want a landed paste with an unconfirmed submit, no error and no key", failed, d, err, pane.enters, pane.keys)
			}
			if mark := pane.options[retainedNudgeOption("owner")]; mark != "" {
				t.Fatalf("a delivery whose submit never went out recorded the receipt %q", mark)
			}

			pane.promptFromLook, pane.pasted = 0, false // the prompt is answered
			d, err = deliver()
			if err != nil || !d.Landed() || pane.pasted || !slices.Equal(pane.submitted, []string{guardedNudgeMessage}) || pane.enters != 1 {
				t.Fatalf("retry = %+v, %v, pasted=%t submitted=%q enters=%d, want the kept paste submitted by one Enter", d, err, pane.pasted, pane.submitted, pane.enters)
			}
		})
	})

	// A one-shot delivery has no retry owner to read a receipt: its refused
	// re-send keeps the ending it had, an unconfirmed submit with no error and
	// no mark.
	t.Run("first Enter not seen turning the pane busy, prompt up before the re-send, a delivery with no retry owner keeps its ending", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, pane := newKeyRecordingPane(t)
			pane.loseEnter = true
			raised := false
			tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
				out, err := pane.exec(args)
				if !raised && pane.enters == 1 {
					raised = true
					pane.promptFromLook = pane.looks + 1
				}
				return out, err
			}}

			d, err := deliverGuarded(t, tm, pane.promptGuardedPane)
			if !raised || err != nil || !d.Landed() || d.Submit != runtime.NudgeSubmitUnconfirmed || pane.enters != 1 {
				t.Fatalf("raised=%t delivery = %+v, %v, enters=%d, want a landed paste with an unconfirmed submit, no error and one Enter", raised, d, err, pane.enters)
			}
			if mark := pane.options[retainedNudgeOption("")]; mark != "" {
				t.Fatalf("a one-shot delivery recorded a retained mark %q", mark)
			}
		})
	})

	// The same recheck for a delivery with a retry owner. Its Enters went out
	// and were swallowed by a running turn, its paste was read in the line,
	// and then a look finds a permission prompt: the look before the proof's
	// re-send, or the recheck's first look. A swallowed Enter can still take:
	// just before the prompt comes up, after the last read that showed the
	// paste, or once the prompt is answered and the turn goes on. So the
	// retry receipt is owed, and the recheck records it before its look. The
	// delivery ends as a pending interaction beside a paste reported not
	// submitted (it was read in the line), with no key sent once the prompt is
	// up. The owner's next delivery settles the receipt after a look of its
	// own: an emptied line is the Enter that took, acknowledged and never
	// pasted a second time, and the paste still in the line is submitted by
	// one Enter.
	for _, tc := range []struct {
		name string
		// atReSend raises the prompt at the look before the proof's re-send;
		// otherwise it comes up at the recheck's first look.
		atReSend bool
		// late says when the swallowed Enter takes: "before" the prompt comes
		// up, "after" it is answered, or never.
		late string
	}{
		{"prompt up before the proof's re-send, the Enter takes just before the prompt comes up", true, "before"},
		{"prompt up before the proof's re-send, the Enter takes once the prompt is answered", true, "after"},
		{"prompt up before the proof's re-send, the Enter was lost", true, ""},
		{"prompt up when the recheck begins, the Enter takes just before the prompt comes up", false, "before"},
		{"prompt up when the recheck begins, the Enter takes once the prompt is answered", false, "after"},
		{"prompt up when the recheck begins, the Enter was lost", false, ""},
	} {
		t.Run("a retry owner's paste read in the input line after its Enter, "+tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tm, pane := newKeyRecordingPane(t)
				pane.busy, pane.loseEnter = true, true
				raised, keys, enters := false, 0, 0
				takeLate := func() {
					pane.submitted = append(pane.submitted, pane.draft)
					pane.draft = ""
				}
				tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
					// The look that follows the delivery's first Enter is the
					// one before the proof's re-send; the one that follows its
					// second Enter is the recheck's first.
					sent := 2
					if tc.atReSend {
						sent = 1
					}
					if !raised && pane.enters == sent && isPromptLook(args) {
						// The turn that swallowed the Enters ends at a
						// permission prompt.
						raised = true
						pane.busy, pane.loseEnter = false, false
						if tc.late == "before" {
							takeLate()
						}
						pane.promptFromLook = pane.looks + 1
						keys, enters = len(pane.keys), pane.enters
					}
					return pane.exec(args)
				}}
				deliver := func() (runtime.NudgeDelivery, error) {
					return tm.deliverNudge(t.Name(), guardedNudgeMessage, "owner", pane.paste(), tm.pendingPromptRecheck(t.Name()))
				}

				d, err := deliver()
				if !raised || !errors.Is(err, runtime.ErrPendingInteraction) || !d.Landed() || d.Submit != runtime.NudgeSubmitNotSubmitted {
					t.Errorf("raised=%t delivery = %+v, %v, want a landed paste reported not submitted beside runtime.ErrPendingInteraction", raised, d, err)
				}
				if len(pane.keys) != keys || pane.enters != enters {
					t.Errorf("keys=%q (had %d) enters=%d (had %d), want no key once the prompt is up", pane.keys, keys, pane.enters, enters)
				}
				if pane.options[retainedNudgeOption("owner")] == "" || pane.options[nudgeDraftPayloadOption] != runtime.NudgePayloadDigest(guardedNudgeMessage) {
					t.Errorf("marks after the refusal = %v, want the retry receipt and the paste's marks", pane.options)
				}

				// The owner's next delivery, the prompt still up and drawn over
				// the input line.
				pane.lineUnderPrompt, pane.pasted = pane.prompt, false
				pane.promptFromLook = pane.looks + 1
				d, err = deliver()
				if !errors.Is(err, runtime.ErrPendingInteraction) || d.Landed() || pane.pasted || len(pane.keys) != keys || pane.enters != enters {
					t.Errorf("next delivery with the prompt up = %+v, %v, pasted=%t keys=%q enters=%d, want runtime.ErrPendingInteraction with nothing typed and nothing acknowledged",
						d, err, pane.pasted, pane.keys, pane.enters)
				}

				pane.promptFromLook, pane.lineUnderPrompt = 0, "" // the prompt is answered
				if tc.late == "after" {
					takeLate()
				}
				d, err = deliver()
				if err != nil || !d.Landed() || d.UnconfirmedSubmitError(t.Name()) != nil || pane.pasted || !slices.Equal(pane.submitted, []string{guardedNudgeMessage}) {
					t.Fatalf("delivery with the prompt gone = %+v, %v, pasted=%t submitted=%q, want the message delivered once and never pasted a second time",
						d, err, pane.pasted, pane.submitted)
				}
				if want := map[bool]int{false: enters, true: enters + 1}[tc.late == ""]; pane.enters != want {
					t.Fatalf("sent Enter %d times in all, want %d (one more only for the paste still in the line)", pane.enters, want)
				}
			})
		})
	}

	// The same recheck when its first look cannot read the pane (no prompt
	// was found). The delivery keeps its ending, not submitted with no error,
	// and no key is sent. The receipt is in, as for any retry owner whose
	// Enter went out; the paste is still in the line and the retry submits it
	// by one Enter.
	t.Run("a retry owner's paste read in the input line after its Enter, the recheck's first look cannot read the pane, the Enter was lost", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, pane := newKeyRecordingPane(t)
			pane.busy, pane.loseEnter = true, true
			failed, keys := false, 0
			tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
				if !failed && pane.enters == 2 && isPromptLook(args) {
					failed = true
					pane.busy = false
					pane.lookErr, pane.lookErrFromLook = errors.New("capture-pane: timed out"), pane.looks+1
					keys = len(pane.keys)
				}
				return pane.exec(args)
			}}
			deliver := func() (runtime.NudgeDelivery, error) {
				return tm.deliverNudge(t.Name(), guardedNudgeMessage, "owner", pane.paste(), tm.pendingPromptRecheck(t.Name()))
			}

			d, err := deliver()
			if !failed || err != nil || !d.Landed() || d.Submit != runtime.NudgeSubmitNotSubmitted || pane.enters != 2 || len(pane.keys) != keys {
				t.Fatalf("failed=%t delivery = %+v, %v, enters=%d keys=%q, want a landed paste reported not submitted, no error and no key after the failed look", failed, d, err, pane.enters, pane.keys)
			}
			if pane.options[retainedNudgeOption("owner")] == "" || pane.options[nudgeDraftPayloadOption] != runtime.NudgePayloadDigest(guardedNudgeMessage) {
				t.Fatalf("marks after the failed look = %v, want the retry receipt and the paste's marks", pane.options)
			}

			pane.lookErr, pane.lookErrFromLook, pane.pasted, pane.loseEnter = nil, 0, false, false // the pane can be read again
			d, err = deliver()
			if err != nil || !d.Landed() || pane.pasted || !slices.Equal(pane.submitted, []string{guardedNudgeMessage}) || pane.enters != 3 {
				t.Fatalf("retry = %+v, %v, pasted=%t submitted=%q enters=%d, want the kept paste submitted by one Enter", d, err, pane.pasted, pane.submitted, pane.enters)
			}
		})
	})

	// A retained paste hands its recovery to the next delivery at once,
	// without the age an unproven paste must reach. The Enter that submits it
	// is the recovery's, so it gets the same look: with the prompt up before
	// it no key is sent and the earlier paste stays held.
	t.Run("another owner's retained paste in the input line, prompt comes up before the recovery Enter", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, pane := newKeyRecordingPane(t)
			const earlier = "an earlier nudge"
			stageRetainedPaste(t, tm, pane, earlier, "queue-a")

			pane.promptFromLook = pane.looks + 2 // the look under the lock still sees no prompt
			d, err := tm.deliverNudge(t.Name(), guardedNudgeMessage, "queue-b", pane.paste(), tm.pendingPromptRecheck(t.Name()))
			if d.Landed() || pane.pasted || len(pane.keys) != 0 || pane.enters != 0 || len(pane.submitted) != 0 || pane.draft != earlier {
				t.Fatalf("delivery %+v pasted=%t keys=%q enters=%d submitted=%q draft=%q, want no key sent and the earlier paste kept",
					d, pane.pasted, pane.keys, pane.enters, pane.submitted, pane.draft)
			}
			if !errors.Is(err, runtime.ErrPendingInteraction) || !errors.Is(err, ErrNudgeDraftDeferred) {
				t.Fatalf("delivery = %+v, %v, want the nudge deferred by the look's refusal", d, err)
			}
			if d.Held == nil || d.Held.State != "own_paste" {
				t.Fatalf("held = %+v, want the earlier paste reported as a held own paste", d.Held)
			}
		})
	})

	// The same pane with no prompt: the retained paste is submitted first,
	// then the nudge is delivered, each Enter and the paste after a look.
	t.Run("another owner's retained paste in the input line, no prompt", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, pane := newKeyRecordingPane(t)
			const earlier = "an earlier nudge"
			stageRetainedPaste(t, tm, pane, earlier, "queue-a")

			looks := pane.looks
			d, err := tm.deliverNudge(t.Name(), guardedNudgeMessage, "queue-b", pane.paste(), tm.pendingPromptRecheck(t.Name()))
			if err != nil || !d.Landed() || !slices.Equal(pane.submitted, []string{earlier, guardedNudgeMessage}) {
				t.Fatalf("delivery = %+v, %v, submitted %q, want the retained paste and then the nudge", d, err, pane.submitted)
			}
			if got := pane.looks - looks; got < 4 {
				t.Fatalf("looks = %d, want at least 4 (under the lock, before the recovery's Enter, before the paste, before the submit)", got)
			}
		})
	})

	// A nudge whose paste landed and whose first Enter the look refused is
	// queued by its sender under the paste's identity. Once the prompt is
	// answered, the queued delivery asks for the same text under that
	// identity: it finds its own paste, sends the submit only, with its look,
	// and never pastes a second time.
	t.Run("own paste left unsent by a prompt, the queued delivery of the same text submits it once the prompt is answered", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, pane := newKeyRecordingPane(t)
			pane.promptAfterPaste = true
			d, err := tm.deliverNudge(t.Name(), guardedNudgeMessage, "owner", pane.paste(), tm.pendingPromptRecheck(t.Name()))
			if !errors.Is(err, runtime.ErrPendingInteraction) || !d.Landed() || d.Submit != runtime.NudgeSubmitNotSubmitted || pane.enters != 0 {
				t.Fatalf("live attempt = %+v, %v, enters=%d, want a landed paste, no Enter and the refusal", d, err, pane.enters)
			}

			pane.promptAfterPaste, pane.pasted = false, false // the prompt is answered
			looks := pane.looks
			d, err = tm.deliverNudge(t.Name(), guardedNudgeMessage, "owner", pane.paste(), tm.pendingPromptRecheck(t.Name()))
			if err != nil || !d.Landed() || d.Submit != runtime.NudgeSubmitConfirmed {
				t.Fatalf("queued delivery = %+v, %v, want the waiting paste submitted at once", d, err)
			}
			if pane.pasted || !slices.Equal(pane.submitted, []string{guardedNudgeMessage}) || pane.enters != 1 {
				t.Fatalf("pasted=%t submitted=%q enters=%d, want no second paste and the one paste submitted once", pane.pasted, pane.submitted, pane.enters)
			}
			if got := pane.looks - looks; got < 2 {
				t.Fatalf("looks = %d, want at least 2 (under the lock, before the submit)", got)
			}
		})
	})

	// The same waiting paste, and a delivery under the same identity that
	// asks for other text (what a queued delivery would be if it did not ask
	// for the bytes its live attempt pasted). The waiting paste is an earlier
	// paste of that owner, reserved for its retry: the delivery is deferred,
	// no key is sent, nothing is pasted over or after the waiting paste, and
	// the paste stays in the input line.
	t.Run("own paste left unsent by a prompt, a delivery of other text under its identity is held and types nothing", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, pane := newKeyRecordingPane(t)
			pane.promptAfterPaste = true
			d, err := tm.deliverNudge(t.Name(), guardedNudgeMessage, "owner", pane.paste(), tm.pendingPromptRecheck(t.Name()))
			if !errors.Is(err, runtime.ErrPendingInteraction) || !d.Landed() || pane.enters != 0 {
				t.Fatalf("live attempt = %+v, %v, enters=%d, want a landed paste, no Enter and the refusal", d, err, pane.enters)
			}

			pane.promptAfterPaste, pane.pasted = false, false // the prompt is answered
			d, err = tm.deliverNudge(t.Name(), "the same message in other words", "owner", pane.paste(), tm.pendingPromptRecheck(t.Name()))
			var owner *runtime.NudgeRetryOwnerError
			if !errors.Is(err, ErrNudgeDraftDeferred) || !errors.As(err, &owner) || owner.ID != "owner" {
				t.Fatalf("delivery of other text = %+v, %v, want it deferred behind the paste's own reservation", d, err)
			}
			if d.Landed() || pane.pasted || len(pane.keys) != 0 || pane.enters != 0 || len(pane.submitted) != 0 || pane.draft != guardedNudgeMessage {
				t.Fatalf("delivery %+v pasted=%t keys=%q enters=%d submitted=%q draft=%q, want nothing typed and the waiting paste kept",
					d, pane.pasted, pane.keys, pane.enters, pane.submitted, pane.draft)
			}
		})
	})

	// The same waiting paste, and a delivery under another identity: another
	// queued nudge, or a queue batch. While the paste is reserved for its
	// owner that delivery is deferred behind the owner and types nothing. The
	// owner's delivery of the same text then submits the waiting paste, and
	// the other delivery is pasted and submitted after it: each text reaches
	// the agent once.
	t.Run("own paste left unsent by a prompt, another owner's delivery waits for the paste's own delivery", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, pane := newKeyRecordingPane(t)
			const other = "another reminder"
			deliver := func(message, id string) (runtime.NudgeDelivery, error) {
				return tm.deliverNudge(t.Name(), message, id, pane.paste(), tm.pendingPromptRecheck(t.Name()))
			}
			pane.promptAfterPaste = true
			d, err := deliver(guardedNudgeMessage, "owner")
			if !errors.Is(err, runtime.ErrPendingInteraction) || !d.Landed() || pane.enters != 0 {
				t.Fatalf("live attempt = %+v, %v, enters=%d, want a landed paste, no Enter and the refusal", d, err, pane.enters)
			}

			pane.promptAfterPaste, pane.pasted = false, false // the prompt is answered
			d, err = deliver(other, "another")
			var owner *runtime.NudgeRetryOwnerError
			if !errors.Is(err, ErrNudgeDraftDeferred) || !errors.As(err, &owner) || owner.ID != "owner" {
				t.Fatalf("another owner's delivery = %+v, %v, want it deferred behind the paste's owner", d, err)
			}
			if d.Landed() || pane.pasted || len(pane.keys) != 0 || pane.enters != 0 || len(pane.submitted) != 0 || pane.draft != guardedNudgeMessage {
				t.Fatalf("delivery %+v pasted=%t keys=%q enters=%d submitted=%q draft=%q, want nothing typed and the waiting paste kept",
					d, pane.pasted, pane.keys, pane.enters, pane.submitted, pane.draft)
			}

			d, err = deliver(guardedNudgeMessage, "owner")
			if err != nil || !d.Landed() || pane.pasted || !slices.Equal(pane.submitted, []string{guardedNudgeMessage}) {
				t.Fatalf("the owner's delivery = %+v, %v, pasted=%t submitted=%q, want the waiting paste submitted and nothing pasted",
					d, err, pane.pasted, pane.submitted)
			}

			pane.busy = false // the turn the paste started has ended
			d, err = deliver(other, "another")
			if err != nil || !d.Landed() || !pane.pasted || !slices.Equal(pane.submitted, []string{guardedNudgeMessage, other}) {
				t.Fatalf("another owner's delivery after it = %+v, %v, pasted=%t submitted=%q, want each text submitted once",
					d, err, pane.pasted, pane.submitted)
			}
		})
	})

	// Why the paste's owner must be delivered first, under its own identity.
	// Once the paste's reservation has run out, a delivery under another
	// identity submits the waiting paste and then pastes and submits its own
	// text. A queue batch that held the pasted nudge would carry the paste's
	// text a second time.
	t.Run("own paste left unsent by a prompt, past its reservation another owner's delivery submits it and then its own text", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, pane := newKeyRecordingPane(t)
			const other = "another reminder"
			pane.promptAfterPaste = true
			d, err := tm.deliverNudge(t.Name(), guardedNudgeMessage, "owner", pane.paste(), tm.pendingPromptRecheck(t.Name()))
			if !errors.Is(err, runtime.ErrPendingInteraction) || !d.Landed() || pane.enters != 0 {
				t.Fatalf("live attempt = %+v, %v, enters=%d, want a landed paste, no Enter and the refusal", d, err, pane.enters)
			}

			pane.promptAfterPaste, pane.pasted = false, false // the prompt is answered
			pane.agePaste(t, DefaultConfig().NudgeReservationAge+time.Minute)
			d, err = tm.deliverNudge(t.Name(), other, "another", pane.paste(), tm.pendingPromptRecheck(t.Name()))
			if err != nil || !d.Landed() || !pane.pasted || !slices.Equal(pane.submitted, []string{guardedNudgeMessage, other}) {
				t.Fatalf("another owner's delivery = %+v, %v, pasted=%t submitted=%q, want the waiting paste submitted and then the other text",
					d, err, pane.pasted, pane.submitted)
			}
		})
	})

	// A relaunch in the pane empties the input line over an unsent paste and
	// retires the paste's marks, so its owner's retry pastes the message
	// again. That paste is a new one and gets the look before it: with the
	// prompt up nothing is typed, and once the prompt is gone the message is
	// pasted and submitted once.
	t.Run("unsent paste lost to a pane relaunch, prompt comes up before the retry pastes again", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, pane := newKeyRecordingPane(t)
			stageRetainedPaste(t, tm, pane, guardedNudgeMessage, "owner")
			if err := tm.RespawnPaneWithWorkDir(t.Name(), "/work", "agent"); err != nil || pane.draft != "" {
				t.Fatalf("relaunch: %v, draft %q, want an empty input line", err, pane.draft)
			}
			if got, want := pane.options[nudgeDraftPayloadOption], resetNudgePayload(runtime.NudgePayloadDigest(guardedNudgeMessage), "owner"); got != want {
				t.Fatalf("paste mark after the relaunch = %q, want the reset mark %q", got, want)
			}

			pane.promptFromLook = pane.looks + 2 // the look under the lock still sees no prompt
			d, err := tm.deliverNudge(t.Name(), guardedNudgeMessage, "owner", pane.paste(), tm.pendingPromptRecheck(t.Name()))
			if !errors.Is(err, runtime.ErrPendingInteraction) {
				t.Fatalf("delivery = %+v, %v, want runtime.ErrPendingInteraction", d, err)
			}
			if d.Landed() || pane.pasted || len(pane.keys) != 0 || pane.enters != 0 || pane.draft != "" {
				t.Fatalf("delivery %+v pasted=%t keys=%q enters=%d draft=%q, want nothing typed with the prompt up",
					d, pane.pasted, pane.keys, pane.enters, pane.draft)
			}

			pane.promptFromLook = 0
			d, err = tm.deliverNudge(t.Name(), guardedNudgeMessage, "owner", pane.paste(), tm.pendingPromptRecheck(t.Name()))
			if err != nil || !d.Landed() || !pane.pasted || !slices.Equal(pane.submitted, []string{guardedNudgeMessage}) {
				t.Fatalf("retry with the prompt gone: delivery = %+v, %v, pasted=%t submitted=%q, want the message pasted and submitted once",
					d, err, pane.pasted, pane.submitted)
			}
		})
	})

	// An interrupt in mid turn stops the turn and leaves the input line as
	// it was, so the unsent paste keeps its marks and its owner's retry
	// sends the submit only. That Enter gets the look: with the prompt up no
	// key is sent and the paste stays in the input line.
	t.Run("unsent paste kept by an interrupt in mid turn, prompt comes up before the retry's Enter", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, pane := newKeyRecordingPane(t)
			stageRetainedPaste(t, tm, pane, guardedNudgeMessage, "owner")
			pane.busy, pane.keepOnInterrupt = true, true
			if err := (&Provider{tm: tm}).Interrupt(t.Name()); err != nil || pane.draft != guardedNudgeMessage || pane.busy {
				t.Fatalf("interrupt: %v, draft %q busy=%t, want the turn stopped and the paste kept", err, pane.draft, pane.busy)
			}
			pane.keys = nil // the interrupt's own Ctrl-C

			pane.promptFromLook = pane.looks + 2 // the look under the lock still sees no prompt
			d, err := tm.deliverNudge(t.Name(), guardedNudgeMessage, "owner", pane.paste(), tm.pendingPromptRecheck(t.Name()))
			if !errors.Is(err, runtime.ErrPendingInteraction) {
				t.Fatalf("delivery = %+v, %v, want runtime.ErrPendingInteraction", d, err)
			}
			if pane.pasted || len(pane.keys) != 0 || pane.enters != 0 || len(pane.submitted) != 0 || pane.draft != guardedNudgeMessage {
				t.Fatalf("delivery %+v pasted=%t keys=%q enters=%d submitted=%q draft=%q, want no key sent and the paste kept",
					d, pane.pasted, pane.keys, pane.enters, pane.submitted, pane.draft)
			}

			pane.promptFromLook = 0
			d, err = tm.deliverNudge(t.Name(), guardedNudgeMessage, "owner", pane.paste(), tm.pendingPromptRecheck(t.Name()))
			if err != nil || !d.Landed() || pane.pasted || !slices.Equal(pane.submitted, []string{guardedNudgeMessage}) {
				t.Fatalf("retry with the prompt gone: delivery = %+v, %v, pasted=%t submitted=%q, want the kept paste submitted once",
					d, err, pane.pasted, pane.submitted)
			}
		})
	})

	// The look is taken immediately before each key: after the reads of the
	// paste's retry owner and of the retry reservation, and before every key
	// of a multi-key submit.
	t.Run("the look comes immediately before each key", checkLooksImmediatelyBeforeEachKey)

	// A refused re-send that can leave no retry receipt ends unresolved, so
	// its retry never pastes a second copy on a line the first Enter emptied.
	t.Run("a refused re-send that can hold no receipt", checkRefusedReSendWithNoReceiptEndsUnresolved)

	// Startup and relaunch nudges take the same looks.
	t.Run("startup", checkStartupNeverTypesIntoAPermissionPrompt)
	t.Run("startup ladder", checkStartupLookRefusalIsRetriedAndNeverFailsTheStart)
}

// busyRedraw is a pane's answer to a delivery's first Enter: a busy redraw
// that draws over the whole input line.
type busyRedraw struct {
	// began is when the first Enter went out; keys is how many key commands
	// the pane had recorded by then, that Enter included.
	began time.Time
	keys  int
	// stays keeps the line hidden past the redraw's 450 ms; over ends the
	// redraw at once.
	stays, over bool
	// lateEnter lets a swallowed first Enter take effect once the redraw is
	// over.
	lateEnter bool
}

// hideLineAfterFirstEnter makes the pane answer the delivery's first Enter
// with a busy redraw: for 450 ms every read of the screen shows the busy
// indicator and nothing else, so the input line cannot be read. What is under
// the redraw is the pane's own state. With loseEnter set beforehand that Enter
// was swallowed and the paste is still in the line; the pane takes the next
// one. each, when set, runs after every command once the redraw has begun.
func hideLineAfterFirstEnter(tm *Tmux, pane *keyRecordingPane, each func(args []string)) *busyRedraw {
	r := &busyRedraw{}
	tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
		hidden := !r.began.IsZero() && !r.over && (r.stays || time.Since(r.began) < 450*time.Millisecond)
		if r.lateEnter && !r.began.IsZero() && !hidden && pane.draft != "" {
			r.lateEnter = false
			pane.submitted = append(pane.submitted, pane.draft)
			pane.draft, pane.busy = "", true
		}
		out, err := pane.exec(args)
		if pane.enters == 1 && r.began.IsZero() {
			r.began, r.keys = time.Now(), len(pane.keys)
			pane.loseEnter = false
			hidden = true
		}
		if each != nil && !r.began.IsZero() {
			each(args)
		}
		if hidden && !isPromptLook(args) && pane.readsTheScreen(args) {
			return "esc to interrupt", nil
		}
		return out, err
	}}
	return r
}

// stageRetainedPaste leaves a nudge's paste in the input line the way a busy
// pane that swallows every Enter does: marked as the nudge's own under its
// delivery identity, proven still in the line after submit verification
// (retained), and not submitted. It is not aged: only the retained mark lets a
// later delivery act on it. The pane is left idle, and what it has recorded is
// reset so a test sees only the delivery it makes.
func stageRetainedPaste(t *testing.T, tm *Tmux, pane *keyRecordingPane, message, deliveryID string) {
	t.Helper()
	pane.busy, pane.loseEnter = true, true
	d, err := tm.nudgeSessionDeliveryGuarded(t.Name(), message, deliveryID, pane.paste())
	if err != nil || !d.Landed() || d.Submit != runtime.NudgeSubmitNotSubmitted || pane.draft != message {
		t.Fatalf("staging the retained paste: delivery = %+v, %v, draft %q", d, err, pane.draft)
	}
	if pane.options[retainedNudgeOption(deliveryID)] == "" {
		t.Fatalf("staging the retained paste: no retained mark in %v", pane.options)
	}
	pane.busy, pane.loseEnter, pane.pasted, pane.enters, pane.keys = false, false, false, 0, nil
}

// stageOwnEarlierPaste leaves an earlier nudge's paste in the input line the
// way a lost Enter does: marked as the nudge's own, not submitted, and old
// enough for the next delivery to recover. It then resets what the pane has
// recorded, so a test sees only the delivery it makes.
func stageOwnEarlierPaste(t *testing.T, tm *Tmux, pane *keyRecordingPane, message string) {
	t.Helper()
	pane.loseEnter = true
	d, err := tm.nudgeSessionDeliveryGuarded(t.Name(), message, "", pane.paste())
	if err != nil || !d.Landed() || d.Submit != runtime.NudgeSubmitNotSubmitted || pane.draft != message {
		t.Fatalf("staging the earlier paste: delivery = %+v, %v, draft %q", d, err, pane.draft)
	}
	pane.agePaste(t, time.Minute)
	pane.loseEnter, pane.pasted, pane.enters, pane.keys = false, false, 0, nil
}

// The look for a permission prompt (#2892) is taken immediately before each
// key a nudge sends. Nothing that can block runs between a look and its key:
// the reads of the paste's retry owner and of the retry reservation come
// first, and each key of a multi-key submit has a look of its own.
//
// These tests put the permission prompt on screen in exactly the gaps an
// earlier order left open: while the reservation callback runs (it can read
// the whole persisted queue), and between two keys of one submit.

// showPromptFromTheNextLook puts the approval fixture on screen from the next
// look on, drawn in place of the input line the way Claude Code draws it.
func showPromptFromTheNextLook(pane *keyRecordingPane) {
	pane.promptFromLook = pane.looks + 1
	pane.lineUnderPrompt = pane.prompt
}

// answerPrompt takes the prompt off the screen again.
func answerPrompt(pane *keyRecordingPane) {
	pane.promptFromLook, pane.lineUnderPrompt = 0, ""
}

// withTwoKeySubmit declares Escape then Enter as the submit sequence of a
// Claude pane for the length of a test, the shape codex has today.
func withTwoKeySubmit(t *testing.T) {
	t.Helper()
	orig := nudgeSubmitKeySequences
	nudgeSubmitKeySequences = map[string][]string{"claude": {"Escape", "Enter"}}
	t.Cleanup(func() { nudgeSubmitKeySequences = orig })
}

// sentKey reports whether command put key into the pane. The key that submits a
// paste carries the paste's mark behind it (nudgeDraftSubmitOption).
func sentKey(command, key string) bool {
	command, _, _ = strings.Cut(command, " ; ")
	return strings.Contains(command, "send-keys") && strings.HasSuffix(command, " "+key)
}

func checkLooksImmediatelyBeforeEachKey(t *testing.T) {
	const owner = "queued-delivery"

	// The reservation read of a fresh paste. A queued delivery asks the
	// reservation callback whether its retry batch was withdrawn before it
	// pastes. The callback answers that the reservation is valid, and while it
	// runs a permission prompt comes up. Nothing of the nudge reaches the
	// session: no paste, no key, and no mark for a paste that was never sent.
	t.Run("prompt comes up during the reservation read before the paste", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, pane := newKeyRecordingPane(t)
			calls := 0
			tm.cfg.NudgeReservationInvalidated = func(string, string) (bool, error) {
				if calls++; calls == 1 {
					showPromptFromTheNextLook(pane)
				}
				return false, nil
			}

			d, err := tm.deliverNudge(t.Name(), guardedNudgeMessage, owner, pane.paste(), tm.pendingPromptRecheck(t.Name()))
			if calls == 0 {
				t.Fatal("the reservation callback was never asked")
			}
			if !errors.Is(err, runtime.ErrPendingInteraction) {
				t.Fatalf("delivery = %+v, %v, want runtime.ErrPendingInteraction", d, err)
			}
			if d.Landed() || pane.pasted || len(pane.keys) != 0 || pane.enters != 0 || pane.draft != "" {
				t.Fatalf("delivery %+v pasted=%t keys=%q enters=%d draft=%q, want nothing of the nudge in the session",
					d, pane.pasted, pane.keys, pane.enters, pane.draft)
			}
			if mark := pane.options[nudgeDraftPayloadOption]; mark != "" {
				t.Fatalf("payload mark = %q after a refused paste, want none for a paste that was never sent", mark)
			}

			// The prompt is answered: the retry pastes and submits once.
			answerPrompt(pane)
			d, err = tm.deliverNudge(t.Name(), guardedNudgeMessage, owner, pane.paste(), tm.pendingPromptRecheck(t.Name()))
			if err != nil || !d.Landed() || !slices.Equal(pane.submitted, []string{guardedNudgeMessage}) {
				t.Fatalf("retry with the prompt gone: delivery = %+v, %v, submitted %q, want the message delivered once", d, err, pane.submitted)
			}
		})
	})

	// The gate's sequence. The paste has rendered and no prompt is up. The
	// submit reads the paste's retry owner, which asks the reservation
	// callback; the callback answers that the reservation is valid, and while
	// it runs the pane changes to the approval screen. The look comes after
	// that read and immediately before Enter, so no key of the nudge reaches
	// the session, and the paste stays in the input line for the retry.
	t.Run("prompt comes up during the ownership read before the first submit key", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, pane := newKeyRecordingPane(t)
			calls := 0
			tm.cfg.NudgeReservationInvalidated = func(string, string) (bool, error) {
				// The first call is the reservation read before the paste.
				if calls++; calls == 2 {
					if !pane.pasted {
						t.Error("the second reservation read came before the paste")
					}
					showPromptFromTheNextLook(pane)
				}
				return false, nil
			}

			d, err := tm.deliverNudge(t.Name(), guardedNudgeMessage, owner, pane.paste(), tm.pendingPromptRecheck(t.Name()))
			if calls < 2 {
				t.Fatalf("the reservation callback was asked %d times, want the read before the submit", calls)
			}
			if !errors.Is(err, runtime.ErrPendingInteraction) || !d.Landed() || d.Submit != runtime.NudgeSubmitNotSubmitted {
				t.Fatalf("delivery = %+v, %v, want a landed paste reported not submitted beside runtime.ErrPendingInteraction", d, err)
			}
			if len(pane.keys) != 0 || pane.enters != 0 || len(pane.submitted) != 0 || pane.draft != guardedNudgeMessage {
				t.Fatalf("keys=%q enters=%d submitted=%q draft=%q, want no key once the prompt is up and the paste kept",
					pane.keys, pane.enters, pane.submitted, pane.draft)
			}

			// The prompt is answered: the retry finds its own paste and sends
			// the submit only.
			answerPrompt(pane)
			pane.pasted = false
			d, err = tm.deliverNudge(t.Name(), guardedNudgeMessage, owner, pane.paste(), tm.pendingPromptRecheck(t.Name()))
			if err != nil || !d.Landed() || pane.pasted || !slices.Equal(pane.submitted, []string{guardedNudgeMessage}) {
				t.Fatalf("retry with the prompt gone: delivery = %+v, %v, pasted=%t submitted=%q, want the kept paste submitted once",
					d, err, pane.pasted, pane.submitted)
			}
		})
	})

	// A submit of two keys. The first key goes out with no prompt on screen,
	// and the prompt comes up during the settle pause before the second: the
	// second key gets a look of its own and is not sent.
	t.Run("prompt comes up between the two keys of a submit", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			withTwoKeySubmit(t)
			tm, pane := newKeyRecordingPane(t)
			shown := false
			tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
				out, err := pane.exec(args)
				if !shown && len(pane.keys) == 1 && sentKey(pane.keys[0], "Escape") {
					shown = true
					showPromptFromTheNextLook(pane)
				}
				return out, err
			}}

			d, err := tm.deliverNudge(t.Name(), guardedNudgeMessage, owner, pane.paste(), tm.pendingPromptRecheck(t.Name()))
			if !shown {
				t.Fatalf("the first key of the submit never went out: keys=%q, delivery = %+v, %v", pane.keys, d, err)
			}
			if len(pane.keys) != 1 || pane.enters != 0 || len(pane.submitted) != 0 || pane.draft != guardedNudgeMessage {
				t.Fatalf("keys=%q enters=%d submitted=%q draft=%q, want only the first key and the paste kept",
					pane.keys, pane.enters, pane.submitted, pane.draft)
			}
			if !errors.Is(err, runtime.ErrPendingInteraction) || !d.Landed() {
				t.Fatalf("delivery = %+v, %v, want a landed paste beside runtime.ErrPendingInteraction", d, err)
			}
		})
	})

	// The recovery of an earlier paste of the nudge's own sends its submit
	// through the same key sender. With two keys, a prompt that comes up
	// between them stops the second.
	t.Run("prompt comes up between the two keys of a recovery submit", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			withTwoKeySubmit(t)
			tm, pane := newKeyRecordingPane(t)
			const earlier = "an earlier nudge"
			stageOwnEarlierPaste(t, tm, pane, earlier)
			shown := false
			tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
				out, err := pane.exec(args)
				if !shown && len(pane.keys) == 1 && sentKey(pane.keys[0], "Escape") {
					shown = true
					showPromptFromTheNextLook(pane)
				}
				return out, err
			}}

			d, err := deliverGuarded(t, tm, pane.promptGuardedPane)
			if !shown {
				t.Fatalf("the first key of the recovery submit never went out: keys=%q, delivery = %+v, %v", pane.keys, d, err)
			}
			if d.Landed() || pane.pasted || len(pane.keys) != 1 || pane.enters != 0 || len(pane.submitted) != 0 || pane.draft != earlier {
				t.Fatalf("delivery %+v pasted=%t keys=%q enters=%d submitted=%q draft=%q, want only the first key and the earlier paste kept",
					d, pane.pasted, pane.keys, pane.enters, pane.submitted, pane.draft)
			}
			if !errors.Is(err, runtime.ErrPendingInteraction) {
				t.Fatalf("delivery = %+v, %v, want runtime.ErrPendingInteraction", d, err)
			}
		})
	})

	// A provider family outside the no-Escape list gets an Escape before its
	// Enter. On a permission prompt Escape dismisses the request, so it is a
	// key of the nudge like the others and gets its look: with the prompt up
	// after the paste, neither Escape nor Enter is sent.
	t.Run("prompt comes up after the paste, before the Escape that precedes Enter", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, pane := newKeyRecordingPane(t)
			keysAtPaste := -1
			tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
				if slices.Contains(args, "show-environment") && args[len(args)-1] == "GC_PROVIDER" {
					return "GC_PROVIDER=plainshell", nil
				}
				if slices.Contains(args, "display-message") && args[len(args)-1] == "#{session_name}|#{session_attached}" {
					return t.Name() + "|0", nil
				}
				return pane.exec(args)
			}}
			inner := pane.paste()
			paste := func(target, text string, timeout time.Duration) (int, error) {
				keysAtPaste = len(pane.keys)
				showPromptFromTheNextLook(pane)
				return inner(target, text, timeout)
			}

			d, err := tm.deliverNudge(t.Name(), guardedNudgeMessage, "", paste, tm.pendingPromptRecheck(t.Name()))
			if keysAtPaste < 0 {
				t.Fatalf("the nudge was never pasted: delivery = %+v, %v", d, err)
			}
			if len(pane.keys) != keysAtPaste || pane.enters != 0 {
				t.Fatalf("keys after the paste = %q, enters=%d, want no key once the prompt is up", pane.keys[keysAtPaste:], pane.enters)
			}
			if !errors.Is(err, runtime.ErrPendingInteraction) || !d.Landed() || d.Submit != runtime.NudgeSubmitNotSubmitted {
				t.Fatalf("delivery = %+v, %v, want a landed paste reported not submitted beside runtime.ErrPendingInteraction", d, err)
			}
		})
	})

	// The same family with no prompt: Escape, then Enter.
	t.Run("Escape before Enter, no prompt", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, pane := newKeyRecordingPane(t)
			tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
				if slices.Contains(args, "show-environment") && args[len(args)-1] == "GC_PROVIDER" {
					return "GC_PROVIDER=plainshell", nil
				}
				if slices.Contains(args, "display-message") && args[len(args)-1] == "#{session_name}|#{session_attached}" {
					return t.Name() + "|0", nil
				}
				return pane.exec(args)
			}}

			d, err := tm.deliverNudge(t.Name(), guardedNudgeMessage, "", pane.paste(), tm.pendingPromptRecheck(t.Name()))
			if err != nil || !d.Landed() || !slices.Equal(pane.submitted, []string{guardedNudgeMessage}) {
				t.Fatalf("delivery = %+v, %v, submitted %q, want the message submitted", d, err, pane.submitted)
			}
			var after []string
			for _, key := range pane.keys {
				if sentKey(key, "Escape") || sentKey(key, "Enter") {
					after = append(after, key[strings.LastIndex(key, " ")+1:])
				}
			}
			if !slices.Equal(after, []string{"Escape", "Enter"}) {
				t.Fatalf("keys = %q, want Escape then Enter", pane.keys)
			}
		})
	})

	// With no prompt, the two-key submit goes out whole, each key after a
	// look of its own.
	t.Run("two keys, no prompt", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			withTwoKeySubmit(t)
			tm, pane := newKeyRecordingPane(t)

			d, err := tm.deliverNudge(t.Name(), guardedNudgeMessage, owner, pane.paste(), tm.pendingPromptRecheck(t.Name()))
			if err != nil || d.Submit != runtime.NudgeSubmitConfirmed || !slices.Equal(pane.submitted, []string{guardedNudgeMessage}) {
				t.Fatalf("delivery = %+v, %v, submitted %q, want a confirmed submit of the message", d, err, pane.submitted)
			}
			if len(pane.keys) != 2 || !sentKey(pane.keys[0], "Escape") || !sentKey(pane.keys[1], "Enter") {
				t.Fatalf("keys = %q, want Escape then Enter", pane.keys)
			}
			if pane.looks < 4 {
				t.Fatalf("looks = %d, want at least 4 (under the lock, before the paste, before each of the two keys)", pane.looks)
			}
		})
	})
}

// A retry owner's submit key went out, the pane was never seen turning busy,
// and a permission prompt refused the re-send. A delivery that can leave a
// retry receipt ends as a pending interaction beside it (see the cases of
// TestNudgeDeliveryNeverTypesIntoAPermissionPrompt). A delivery that can hold
// no receipt must not end "unconfirmed" with nothing beside it: once the
// prompt is answered its retry would find an empty input line after a submit
// that took, and paste and submit the message a second time.
//
// It ends unresolved instead, as lost ownership: terminal for its caller, and
// answered the same way to a retry that comes anyway, before anything is read
// or typed.
func checkRefusedReSendWithNoReceiptEndsUnresolved(t *testing.T) {
	const owner = "queued-delivery"
	for _, tc := range []struct {
		name  string
		setup func(tm *Tmux, pane *keyRecordingPane)
	}{
		// The gate's sequence: a person is attached throughout the first
		// delivery. A fresh paste is allowed, but an attached pane never gets
		// a reusable rendering mark, so no receipt can be recorded.
		{"a client attached throughout the delivery", func(_ *Tmux, pane *keyRecordingPane) { pane.attached = true }},
		// The same hand-off with the fork's receipts switched off.
		{"opaque paste recovery disabled", func(tm *Tmux, _ *keyRecordingPane) { tm.cfg.DisableOpaquePasteRecovery = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tm, pane := newKeyRecordingPane(t)
				tc.setup(tm, pane)
				// The first Enter takes, and the agent goes straight to a
				// permission prompt: no busy indicator is ever read.
				pane.afterEnter = func() { pane.busy = false }
				raised, keys := false, 0
				tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
					out, err := pane.exec(args)
					if !raised && pane.enters == 1 {
						raised = true
						pane.promptFromLook = pane.looks + 1
						keys = len(pane.keys)
					}
					return out, err
				}}
				deliver := func() (runtime.NudgeDelivery, error) {
					return tm.deliverNudge(t.Name(), guardedNudgeMessage, owner, pane.paste(), tm.pendingPromptRecheck(t.Name()))
				}

				d, err := deliver()
				if !raised {
					t.Fatalf("the first Enter never went out: delivery = %+v, %v", d, err)
				}
				if len(pane.keys) != keys || pane.enters != 1 || !slices.Equal(pane.submitted, []string{guardedNudgeMessage}) {
					t.Fatalf("keys=%q (had %d) enters=%d submitted=%q, want one Enter that took and no key once the prompt is up",
						pane.keys, keys, pane.enters, pane.submitted)
				}
				if pane.options[retainedNudgeOption(owner)] != "" {
					t.Fatalf("a retry receipt %q was recorded where none can be held", pane.options[retainedNudgeOption(owner)])
				}
				if err != nil || !d.Landed() || d.Submit != runtime.NudgeSubmitOwnershipLost {
					t.Errorf("delivery = %+v, %v, want a landed paste ended unresolved (lost ownership), not an unconfirmed submit a retry may paste over", d, err)
				}
				if !errors.Is(d.UnconfirmedSubmitError(t.Name()), runtime.ErrNudgeDraftOwnershipLost) {
					t.Errorf("the retry signal for %+v is %v, want the terminal runtime.ErrNudgeDraftOwnershipLost", d, d.UnconfirmedSubmitError(t.Name()))
				}

				// The prompt is answered and the poller retries under the same
				// identity on the empty line: nothing is pasted, no key is
				// sent, and the message is not acknowledged as delivered.
				pane.promptFromLook, pane.lineUnderPrompt, pane.pasted = 0, "", false
				d, err = deliver()
				if pane.pasted || len(pane.keys) != keys || pane.enters != 1 || !slices.Equal(pane.submitted, []string{guardedNudgeMessage}) {
					t.Fatalf("retry on the empty line: pasted=%t keys=%q enters=%d submitted=%q, want the message not pasted or submitted a second time",
						pane.pasted, pane.keys, pane.enters, pane.submitted)
				}
				if err != nil || d.Submit != runtime.NudgeSubmitOwnershipLost {
					t.Fatalf("retry on the empty line = %+v, %v, want it ended unresolved (lost ownership)", d, err)
				}
			})
		})
	}

	// Control: detached, with the receipts on, the same refused re-send
	// leaves its receipt and stays a pending interaction, and the retry on
	// the empty line acknowledges the message without pasting.
	t.Run("control: detached with a receipt", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, pane := newKeyRecordingPane(t)
			pane.afterEnter = func() { pane.busy = false }
			raised := false
			tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
				out, err := pane.exec(args)
				if !raised && pane.enters == 1 {
					raised = true
					pane.promptFromLook = pane.looks + 1
				}
				return out, err
			}}
			deliver := func() (runtime.NudgeDelivery, error) {
				return tm.deliverNudge(t.Name(), guardedNudgeMessage, owner, pane.paste(), tm.pendingPromptRecheck(t.Name()))
			}

			d, err := deliver()
			if !errors.Is(err, runtime.ErrPendingInteraction) || d.Submit != runtime.NudgeSubmitUnconfirmed || pane.options[retainedNudgeOption(owner)] == "" {
				t.Fatalf("delivery = %+v, %v, receipt %q, want an unconfirmed submit beside runtime.ErrPendingInteraction and a receipt",
					d, err, pane.options[retainedNudgeOption(owner)])
			}
			pane.promptFromLook, pane.pasted = 0, false
			d, err = deliver()
			if err != nil || pane.pasted || pane.enters != 1 || d.UnconfirmedSubmitError(t.Name()) != nil {
				t.Fatalf("retry = %+v, %v, pasted=%t enters=%d, want the message acknowledged with nothing typed", d, err, pane.pasted, pane.enters)
			}
		})
	})
}

// Startup and relaunch nudges take the looks for a permission prompt (#2892)
// that every live nudge takes. Upstream passes no look on this route, and the
// fork adds Enters to it: the proof's re-send, the recheck of a paste that
// stayed in the input line, and the recovery of an earlier paste. These tests
// drive the startup entry point (nudgeStartupSession, the function
// tmuxStartOps.sendKeys calls for a fresh start and for a relaunch) on the
// pane model the live cases use.

const startupPromptText = "startup prompt"

// newStartupPane is a keyRecordingPane on which the startup path's real paste
// (load-buffer, paste-buffer) puts text into the input line.
func newStartupPane(t *testing.T) (*Tmux, *keyRecordingPane) {
	t.Helper()
	tm, pane := newKeyRecordingPane(t)
	pane.onPaste = func() { pane.draft, pane.pasted = startupPromptText, true }
	return tm, pane
}

// keysAfterThePaste returns the recorded commands that put a key into the
// pane, without the startup paste itself.
func keysAfterThePaste(pane *keyRecordingPane) []string {
	var keys []string
	for _, key := range pane.keys {
		if !strings.Contains(key, "paste-buffer") {
			keys = append(keys, key)
		}
	}
	return keys
}

func checkStartupNeverTypesIntoAPermissionPrompt(t *testing.T) {
	startup := func(t *testing.T, tm *Tmux) error {
		t.Helper()
		return tm.nudgeStartupSession(t.Name(), startupPromptText, "startup")
	}

	// The guarded-pane cases of the live delivery, through the startup entry
	// point.
	t.Run("prompt up at the first look", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, pane := newStartupPane(t)
			pane.promptFromLook = 1

			err := startup(t, tm)
			if !errors.Is(err, runtime.ErrPendingInteraction) {
				t.Fatalf("startup nudge = %v, want runtime.ErrPendingInteraction", err)
			}
			if pane.pasted || len(pane.keys) != 0 || pane.enters != 0 {
				t.Fatalf("pasted=%t keys=%q enters=%d, want nothing typed", pane.pasted, pane.keys, pane.enters)
			}
		})
	})

	t.Run("prompt comes up after the paste", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, pane := newStartupPane(t)
			pane.promptAfterPaste = true

			err := startup(t, tm)
			if !errors.Is(err, runtime.ErrPendingInteraction) {
				t.Fatalf("startup nudge = %v, want runtime.ErrPendingInteraction", err)
			}
			if !pane.pasted || len(keysAfterThePaste(pane)) != 0 || pane.enters != 0 || pane.draft != startupPromptText {
				t.Fatalf("pasted=%t keys=%q enters=%d draft=%q, want the paste kept and no key after it",
					pane.pasted, pane.keys, pane.enters, pane.draft)
			}
		})
	})

	t.Run("the look before Enter cannot read the pane", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, pane := newStartupPane(t)
			pane.lookErr = errors.New("capture-pane: timed out")
			pane.lookErrAfterPaste = true

			err := startup(t, tm)
			if !errors.Is(err, errPromptLookFailed) || !errors.Is(err, pane.lookErr) {
				t.Fatalf("startup nudge = %v, want the failed look", err)
			}
			if !pane.pasted || len(keysAfterThePaste(pane)) != 0 || pane.enters != 0 {
				t.Fatalf("pasted=%t keys=%q enters=%d, want the paste kept and no key after it", pane.pasted, pane.keys, pane.enters)
			}
		})
	})

	t.Run("no prompt", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, pane := newStartupPane(t)

			if err := startup(t, tm); err != nil {
				t.Fatalf("startup nudge = %v, want it delivered", err)
			}
			if !slices.Equal(pane.submitted, []string{startupPromptText}) || pane.looks < 3 {
				t.Fatalf("submitted %q, looks = %d, want the prompt submitted after at least 3 looks (under the lock, before the paste, before the submit)",
					pane.submitted, pane.looks)
			}
		})
	})

	// The gate's sequence. A startup nudge reaches a pane that is busy and
	// swallows the first Enter, so the paste stays in the input line and the
	// submit proof owes a re-send. The turn then ends at a permission prompt.
	// The re-send, and the recheck after it, get their looks: no Enter is
	// sent, and the startup prompt stays in the line. Once the prompt is
	// answered the startup retry submits the kept paste, once.
	t.Run("busy pane, the first Enter leaves the draft, the prompt comes up before the proof's re-send", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, pane := newStartupPane(t)
			pane.busy, pane.loseEnter = true, true
			raised, keys := false, 0
			tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
				out, err := pane.exec(args)
				if !raised && pane.enters == 1 {
					// The first Enter is out and was swallowed. The turn ends
					// at a permission prompt, on screen from the next look on.
					raised = true
					pane.busy, pane.loseEnter = false, false
					pane.promptFromLook = pane.looks + 1
					keys = len(pane.keys)
				}
				return out, err
			}}

			err := startup(t, tm)
			if !raised {
				t.Fatalf("the first Enter never went out: %v", err)
			}
			if len(pane.keys) != keys || pane.enters != 1 || len(pane.submitted) != 0 || pane.draft != startupPromptText {
				t.Fatalf("keys=%q (had %d) enters=%d submitted=%q draft=%q, want no key once the prompt is up and the paste kept",
					pane.keys, keys, pane.enters, pane.submitted, pane.draft)
			}
			if !errors.Is(err, runtime.ErrPendingInteraction) {
				t.Fatalf("startup nudge = %v, want runtime.ErrPendingInteraction", err)
			}

			pane.promptFromLook, pane.pasted = 0, false // the prompt is answered
			if err := startup(t, tm); err != nil {
				t.Fatalf("startup retry with the prompt gone = %v, want the kept paste submitted", err)
			}
			if pane.pasted || !slices.Equal(pane.submitted, []string{startupPromptText}) {
				t.Fatalf("pasted=%t submitted=%q, want the kept paste submitted once and never pasted again", pane.pasted, pane.submitted)
			}
		})
	})

	// The same route with an earlier paste of a nudge's own in the input
	// line, old enough to recover: the startup nudge would submit it before
	// its own paste. The prompt comes up after the look under the nudge lock
	// and before the recovery's Enter: no key is sent and the earlier paste
	// stays held.
	t.Run("an earlier owned paste enters the recovery, the prompt comes up before its Enter", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, pane := newStartupPane(t)
			const earlier = "an earlier reminder"
			stageOwnEarlierPaste(t, tm, pane, earlier)

			pane.promptFromLook = pane.looks + 2 // the look under the lock still sees no prompt
			err := startup(t, tm)
			if pane.pasted || len(pane.keys) != 0 || pane.enters != 0 || len(pane.submitted) != 0 || pane.draft != earlier {
				t.Fatalf("pasted=%t keys=%q enters=%d submitted=%q draft=%q, want no key sent and the earlier paste kept",
					pane.pasted, pane.keys, pane.enters, pane.submitted, pane.draft)
			}
			if !errors.Is(err, runtime.ErrPendingInteraction) {
				t.Fatalf("startup nudge = %v, want runtime.ErrPendingInteraction", err)
			}
		})
	})
}

// The startup ladder retries a look's refusal like a deferral, and a prompt
// that outlasts the ladder is a warning with a diagnostic, not a failed start:
// the session is alive and waiting on a person, and nothing was typed into its
// prompt.
func checkStartupLookRefusalIsRetriedAndNeverFailsTheStart(t *testing.T) {
	t.Run("the prompt is answered within the ladder", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, pane := newStartupPane(t)
			pane.promptFromLook = 1
			sends := 0
			err := sendStartupNudgeWithRetry(t.Context(), func() error {
				if sends++; sends == 2 {
					pane.promptFromLook = 0 // answered before the second attempt
				}
				return tm.nudgeStartupSession(t.Name(), startupPromptText, "startup")
			}, time.Sleep, func() (bool, error) { return pane.busy, nil })
			if err != nil || sends != 2 || !slices.Equal(pane.submitted, []string{startupPromptText}) {
				t.Fatalf("ladder = %v after %d sends, submitted %q, want the prompt delivered once on the second attempt", err, sends, pane.submitted)
			}
		})
	})

	t.Run("the prompt outlasts the ladder", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, pane := newStartupPane(t)
			pane.promptFromLook = 1
			startup := newTmuxStartOps(tm, "", 0, runtime.Config{}, true)
			ops := &fakeStartOps{hasSessionResult: true}
			ops.sendKeysHook = func() {
				call := ops.calls[len(ops.calls)-1]
				ops.sendKeysErr = startup.sendKeys(call.name, call.command)
			}
			ops.releaseNudgeHook = startup.releaseNudge
			cfg := runtime.Config{Command: "claude", ReadyPromptPrefix: "❯", Nudge: startupPromptText}

			if err := doStartSession(context.Background(), ops, t.Name(), cfg, DefaultConfig().SetupTimeout); err != nil {
				t.Fatalf("start = %v, want the session started with the nudge left unresolved", err)
			}
			callsByMethod(t, ops, "sendKeys", 1+len(startupNudgeRetryBackoffs))
			callsByMethod(t, ops, "recordUnconfirmedNudge", 1)
			if pane.pasted || len(pane.keys) != 0 || pane.enters != 0 {
				t.Fatalf("pasted=%t keys=%q enters=%d, want nothing typed into the prompt", pane.pasted, pane.keys, pane.enters)
			}
		})
	})
}

// runningPaneProvider is the tmux provider on a test's fake pane, with the
// liveness probe answered as running: the probe reads a session cache that no
// fake pane backs.
type runningPaneProvider struct{ *Provider }

func (runningPaneProvider) IsRunning(string) bool { return true }

// newClearablePane is a keyRecordingPane on which the verified clear of the
// input box works as on Claude Code: the box is framed by full-width rules, so
// the clear can read it, Ctrl-U Ctrl-K deletes its text, and the clear's probe
// for an attached client is answered. clears counts the presses.
func newClearablePane(t *testing.T) (tm *Tmux, pane *keyRecordingPane, clears *int) {
	t.Helper()
	tm, pane = newKeyRecordingPane(t)
	clears = new(int)
	tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
		if slices.Contains(args, "send-keys") && args[len(args)-1] == "C-k" {
			*clears++
			pane.draft = ""
		}
		if slices.Contains(args, "display-message") && args[len(args)-1] == "#{session_name}|#{session_attached}" {
			// The clear's probe for an attached client.
			if pane.attached {
				return t.Name() + "|1", nil
			}
			return t.Name() + "|0", nil
		}
		out, err := pane.exec(args)
		return strings.ReplaceAll(out, "────", strings.Repeat("─", 40)), err
	}}
	return tm, pane, clears
}

// Stopping a turn clears Claude Code's input box, because Claude puts an
// interrupted prompt back into it. The box can also hold a queued nudge's
// paste that was never submitted, with a retry receipt waiting for the
// nudge's owner. The clear deletes that paste, and it must retire the receipt
// with it: left in place, the owner's retry reads the emptied line as an Enter
// that took and acknowledges a message that was erased.
//
// The test goes through Manager.StopTurn, the provider's real interrupt and
// its real verified clear. Ctrl-C stops the turn and keeps the draft (so the
// interrupt leaves the receipt alone), the clear removes the draft, and the
// retry under the original delivery identity delivers the nudge: pasted once
// and submitted once.
func checkClearRetiresAQueuedNudgesPaste(t *testing.T) {
	for _, tc := range []struct {
		name string
		// clear runs the clear the way one of its two callers does.
		clear func(t *testing.T, tm *Tmux)
	}{
		{"Manager.StopTurn", func(t *testing.T, tm *Tmux) {
			store := beads.NewMemStore()
			b, err := store.Create(beads.Bead{Type: "session", Metadata: map[string]string{
				"session_name": t.Name(), "state": string(session.StateActive), "provider": "claude",
			}})
			if err != nil {
				t.Fatal(err)
			}
			if err := session.NewManagerWithOptions(store, runningPaneProvider{&Provider{tm: tm}}).StopTurn(b.ID); err != nil {
				t.Fatalf("StopTurn: %v", err)
			}
		}},
		// The replacement input of interrupt_now interrupts and then clears
		// through the same two provider calls.
		{"the provider's interrupt and clear, as interrupt_now runs them", func(t *testing.T, tm *Tmux) {
			sp := &Provider{tm: tm}
			if err := sp.Interrupt(t.Name()); err != nil {
				t.Fatalf("Interrupt: %v", err)
			}
			if err := sp.ClearInput(context.Background(), t.Name(), 2*time.Second); err != nil {
				t.Fatalf("ClearInput: %v", err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const owner = "queued-delivery"
				tm, pane, clears := newClearablePane(t)
				stageRetainedPaste(t, tm, pane, guardedNudgeMessage, owner)
				if pane.options[retainedNudgeOption(owner)] == "" {
					t.Fatal("no retry receipt staged")
				}
				pane.busy, pane.keepOnInterrupt = true, true

				tc.clear(t, tm)
				if pane.busy || *clears == 0 || pane.draft != "" {
					t.Fatalf("after the stop: busy=%t clears=%d draft=%q, want the turn stopped and the input box cleared", pane.busy, *clears, pane.draft)
				}
				if len(pane.submitted) != 0 {
					t.Fatalf("the stop submitted %q", pane.submitted)
				}

				// The owner's retry, under the original delivery identity.
				pane.pasted, pane.enters, pane.keys = false, 0, nil
				d, err := tm.deliverNudge(t.Name(), guardedNudgeMessage, owner, pane.paste(), tm.pendingPromptRecheck(t.Name()))
				if !slices.Equal(pane.submitted, []string{guardedNudgeMessage}) || !pane.pasted {
					t.Fatalf("retry after the clear: delivery = %+v, %v, pasted=%t submitted=%q, want the erased nudge delivered once (not acknowledged unsent)",
						d, err, pane.pasted, pane.submitted)
				}
				if err != nil || d.Submit != runtime.NudgeSubmitConfirmed {
					t.Fatalf("retry after the clear: delivery = %+v, %v, want a confirmed submit", d, err)
				}
			})
		})
	}

	// A clear that a client's attachment stops before its first key leaves
	// the paste and its receipt as they were.
	t.Run("a clear that types nothing keeps the receipt", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			const owner = "queued-delivery"
			tm, pane, clears := newClearablePane(t)
			stageRetainedPaste(t, tm, pane, guardedNudgeMessage, owner)
			receipt := pane.options[retainedNudgeOption(owner)]
			payload := pane.options[nudgeDraftPayloadOption]
			pane.attached = true

			err := (&Provider{tm: tm}).ClearInput(context.Background(), t.Name(), 2*time.Second)
			if !errors.Is(err, runtime.ErrInputClearSkipped) {
				t.Fatalf("ClearInput with a client attached = %v, want runtime.ErrInputClearSkipped", err)
			}
			if *clears != 0 || pane.draft != guardedNudgeMessage ||
				pane.options[retainedNudgeOption(owner)] != receipt || pane.options[nudgeDraftPayloadOption] != payload {
				t.Fatalf("clears=%d draft=%q marks=%v, want nothing typed and the paste's marks kept", *clears, pane.draft, pane.options)
			}
		})
	})
}
