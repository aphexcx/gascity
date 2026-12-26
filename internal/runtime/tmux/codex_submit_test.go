package tmux

import (
	"errors"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gastownhall/gascity/internal/runtime"
)

// nudgeKeystrokesForFamily composes the keys a nudge actually puts into a pane,
// in NudgeSession's order: the optional pre-submit Escape (step 3) followed by
// the declared submit sequence (step 5). It exists in the test because the
// hazard is the COMPOSITION of two independent tables, which neither table can
// state on its own.
func nudgeKeystrokesForFamily(family string) []string {
	var keys []string
	if !providerEnvSkipsEscape(family) {
		keys = append(keys, "Escape")
	}
	return append(keys, nudgeSubmitKeySequenceForFamily(family)...)
}

// TestCodexNudgeSubmitsWithExactlyOneEscapeThenEnter is the #4706 fix and its
// own guard rail. codex buffers a send-keys burst as a paste, so a lone trailing
// Enter is swallowed as a composer newline and the agent's first turn never
// starts. Escape-then-Enter submits it — but a SECOND Escape would be
// backtrack/edit-previous, so the count matters as much as the keys.
func TestCodexNudgeSubmitsWithExactlyOneEscapeThenEnter(t *testing.T) {
	got := nudgeKeystrokesForFamily("codex")
	want := []string{"Escape", "Enter"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("codex nudge keystrokes = %v, want %v", got, want)
	}
	if got := nudgeSubmitKeySequenceForFamily("codex"); !reflect.DeepEqual(got, want) {
		t.Fatalf("codex submit sequence = %v, want %v declared as one retryable unit", got, want)
	}
	if !providerEnvSkipsEscape("codex") {
		t.Fatal("codex left providersSkippingEscapeBeforeEnter; combined with its submit entry that sends Escape twice, which codex binds to backtrack rather than submit")
	}
	checkCodexSubmitKeys(t)
}

// codexTurn is what a Codex pane shows of a running turn.
type codexTurn int

const (
	codexIdle codexTurn = iota
	// codexTurnOnScreen: the status row or the footer reads "esc to interrupt".
	codexTurnOnScreen
	// codexTurnInTitle: only the pane title spins. Codex CLI 0.170.0 and
	// 0.177.4 both write the running reasoning summary into the status row,
	// which pushes "esc to interrupt" off its end, and 0.170.0 shows neither
	// row nor hint while answer text streams.
	codexTurnInTitle
)

// codexPane is a recoveryPane drawn as Codex. It records the submit keys that
// reach it, and an Escape during a turn aborts that turn, as Codex does.
type codexPane struct {
	*recoveryPane
	turn    codexTurn
	keys    []string
	aborted int
	// onKey runs before a submit key takes effect; its error is tmux refusing
	// the key.
	onKey func(key string) error
	// captureErr fails the look at the screen before a submit, titleErr the
	// reads of the title. titleCut answers those with nothing and no error, as
	// tmux does once a format has taken too long.
	captureErr, titleErr error
	titleCut             bool
	// onTitle runs before a read of the title is answered.
	onTitle func()
	// lastLook says the command before this one was the look for a permission
	// prompt; unlooked counts the submit keys that went out without it.
	lastLook bool
	unlooked int
}

func newCodexPane(t *testing.T) (*Tmux, *codexPane) {
	t.Helper()
	tm, base := newRecoveryPane(t)
	pane := &codexPane{recoveryPane: base}
	pane.afterEnter = func() {
		// The message starts a turn, or joins the running one.
		pane.busy = false
		if pane.turn == codexIdle {
			pane.turn = codexTurnOnScreen
		}
	}
	tm.exec = &fakeExecutor{fn: pane.exec}
	return tm, pane
}

// submitKey returns the submit key args would put into the pane, if any.
func (p *codexPane) submitKey(args []string) string {
	if i := slices.Index(args, "if-shell"); i >= 0 {
		if !p.condition(args[i+4]) {
			return ""
		}
		args = strings.Fields(args[i+5])
	}
	if key := args[len(args)-1]; slices.Contains(args, "send-keys") && (key == "Escape" || key == "Enter") {
		return key
	}
	return ""
}

func (p *codexPane) exec(args []string) (string, error) {
	if key := p.submitKey(args); key != "" {
		if p.onKey != nil {
			if err := p.onKey(key); err != nil {
				return "", err
			}
		}
		p.keys = append(p.keys, key)
		if !p.lastLook {
			p.unlooked++
		}
		if key == "Escape" && p.turn != codexIdle {
			p.aborted++
			p.turn = codexIdle
		}
	}
	p.lastLook = isPromptLook(args)
	switch {
	case slices.Contains(args, "show-environment") && args[len(args)-1] == "GC_PROVIDER":
		return "GC_PROVIDER=codex", nil
	case slices.Contains(args, "show-environment") && args[len(args)-1] == sessionReadyPromptEnvKey:
		return sessionReadyPromptEnvKey + "=› ", nil
	case slices.Contains(args, "display-message") && strings.Contains(args[len(args)-1], "#{pane_title}"):
		if p.onTitle != nil {
			p.onTitle()
		}
		if p.titleErr != nil || p.titleCut {
			return "", p.titleErr
		}
		p.title = "fix the tests | work"
		if p.turn != codexIdle {
			p.title = "⠹ " + p.title
		}
	case slices.Contains(args, "capture-pane") && !slices.Contains(args, "-e") && !isPromptLook(args) && p.captureErr != nil:
		return "", p.captureErr
	}
	out, err := p.recoveryPane.exec(args)
	if out != p.render() {
		return out, err
	}
	row := ""
	switch p.turn {
	case codexTurnOnScreen:
		row = "• Working (3s • esc to interrupt)\n\n"
	case codexTurnInTitle:
		row = "◦ I am reading the delivery code. The second look comes after the pas…\n\n"
	}
	return row + "› " + p.draft + "\n\n  gpt-5.5 low · /tmp/probe", err
}

// checkCodexSubmitKeys drives gc's delivery roads into a Codex pane. To a
// working Codex, Escape means "interrupt": the turn is aborted and its work is
// lost. So the pane is looked at right before the first key of every submit,
// and a pane with a running turn gets Enter alone.
func checkCodexSubmitKeys(t *testing.T) {
	const message = "one more thing"
	roads := []struct {
		name    string
		deliver func(tm *Tmux, session string) error
	}{
		{"NudgeSession", func(tm *Tmux, session string) error { return tm.NudgeSession(session, message) }},
		{"NudgePane", func(tm *Tmux, session string) error { return tm.NudgePane(session, message) }},
		// The default mode: it waits for an idle pane, and sends to a busy one
		// all the same once the wait is over.
		{"wait-idle", func(tm *Tmux, session string) error {
			tm.cfg.NudgeIdleTimeout = 2 * time.Second
			return (&Provider{tm: tm}).Nudge(session, runtime.TextContent(message))
		}},
	}
	refused := errors.New("send-keys: server busy")
	for _, tt := range []struct {
		name string
		// before sets the pane up, pasted runs when the message has landed.
		before, pasted func(pane *codexPane)
		want           []string
		// only names the one road the case is about; empty means all.
		only string
	}{
		{name: "idle", want: []string{"Escape", "Enter"}},
		{
			name:   "turn on screen",
			before: func(p *codexPane) { p.turn = codexTurnOnScreen },
			want:   []string{"Enter"},
		},
		{
			name:   "turn in the title only",
			before: func(p *codexPane) { p.turn = codexTurnInTitle },
			want:   []string{"Enter"},
		},
		{
			name:   "turn began while the message was pasted",
			pasted: func(p *codexPane) { p.turn = codexTurnOnScreen },
			want:   []string{"Enter"},
		},
		{
			name:   "turn in the title only began while the message was pasted",
			pasted: func(p *codexPane) { p.turn = codexTurnInTitle },
			want:   []string{"Enter"},
		},
		{
			name:   "turn ended while the message was pasted",
			before: func(p *codexPane) { p.turn = codexTurnOnScreen },
			pasted: func(p *codexPane) { p.turn = codexIdle },
			want:   []string{"Escape", "Enter"},
		},
		{
			name: "turn began before the retry of a refused key",
			before: func(p *codexPane) {
				p.onKey = func(string) error {
					p.onKey, p.turn = nil, codexTurnInTitle
					return refused
				}
			},
			want: []string{"Enter"},
			// The other roads end here: a pane that turned busy before any key
			// went out keeps the message in its input line for the next try.
			only: "NudgePane",
		},
		{
			name:   "the screen cannot be read",
			pasted: func(p *codexPane) { p.captureErr = errors.New("capture-pane: timed out") },
			want:   []string{"Enter"},
		},
		{
			name:   "the title cannot be read",
			pasted: func(p *codexPane) { p.titleErr = errors.New("display-message: timed out") },
			want:   []string{"Enter"},
		},
		{
			name:   "the title can never be read, idle",
			before: func(p *codexPane) { p.titleErr = errors.New("display-message: timed out") },
			want:   []string{"Enter"},
		},
		{
			// Read as idle, this turn would leave the message unconfirmed, and
			// the caller would send it again.
			name: "the title can never be read, turn in the title only",
			before: func(p *codexPane) {
				p.turn, p.titleErr = codexTurnInTitle, errors.New("display-message: timed out")
			},
			want: []string{"Enter"},
		},
		{
			name:   "the title comes back cut short",
			pasted: func(p *codexPane) { p.titleCut = true },
			want:   []string{"Enter"},
		},
	} {
		for _, road := range roads {
			if tt.only != "" && tt.only != road.name {
				continue
			}
			t.Run(tt.name+"/"+road.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					tm, pane := newCodexPane(t)
					if tt.before != nil {
						tt.before(pane)
					}
					pastes := 0
					pane.onPaste = func() {
						pastes++
						pane.draft = message
						if tt.pasted != nil {
							tt.pasted(pane)
						}
					}
					if err := road.deliver(tm, t.Name()); err != nil {
						t.Fatalf("delivery: %v, want no error: a caller retries an error and sends the message twice", err)
					}
					if !slices.Equal(pane.keys, tt.want) || pane.aborted != 0 {
						t.Errorf("keys = %q with %d turns aborted, want %q and none", pane.keys, pane.aborted, tt.want)
					}
					if pastes != 1 || !slices.Equal(pane.submitted, []string{message}) {
						t.Errorf("pastes = %d, submitted = %q, want the message once", pastes, pane.submitted)
					}
					// NudgePane takes no look for a permission prompt.
					if road.name != "NudgePane" && pane.unlooked != 0 {
						t.Errorf("%d of the keys %q went out without a look for a permission prompt right before them", pane.unlooked, pane.keys)
					}
				})
			})
		}
	}

	// The first submit is swallowed, and a turn begins right before the
	// re-send, after the confirmation's last look: during the reservation read
	// that every submit of a queued delivery makes first.
	t.Run("turn began before the re-send of a swallowed submit", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, pane := newCodexPane(t)
			pane.loseEnter = true
			tm.cfg.NudgeReservationInvalidated = func(string, string) (bool, error) {
				if pane.enters == 1 {
					pane.loseEnter, pane.turn = false, codexTurnInTitle
				}
				return false, nil
			}
			d, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), message, "queued-delivery", pane.paste(""))
			if err != nil || d.UnconfirmedSubmitError(t.Name()) != nil {
				t.Fatalf("delivery = %+v, %v, want the message delivered", d, err)
			}
			if want := []string{"Escape", "Enter", "Enter"}; !slices.Equal(pane.keys, want) || pane.aborted != 0 {
				t.Errorf("keys = %q with %d turns aborted, want %q and none", pane.keys, pane.aborted, want)
			}
			if !slices.Equal(pane.submitted, []string{message}) {
				t.Errorf("submitted = %q, want the message once", pane.submitted)
			}
		})
	})

	// A working codex gives the submit nothing to watch, so the input line is
	// read: a message still in it was not taken, and nobody may count it as
	// delivered. It gets one more Enter, and never an Escape.
	for _, turn := range []struct {
		name string
		set  func(p *codexPane)
	}{
		{"on screen", func(p *codexPane) { p.turn = codexTurnOnScreen }},
		{"in the title only", func(p *codexPane) { p.turn = codexTurnInTitle }},
		{"title unreadable", func(p *codexPane) { p.titleErr = errors.New("display-message: timed out") }},
	} {
		for _, id := range []string{"", "queued-delivery"} {
			t.Run("swallowed submit/turn "+turn.name+"/id="+id, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					tm, pane := newCodexPane(t)
					turn.set(pane)
					pane.loseEnter = true
					d, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), message, id, pane.paste(""))
					if err != nil || d.Submit != runtime.NudgeSubmitNotSubmitted {
						t.Errorf("delivery = %+v, %v, want the message reported not submitted: it is still in the input line", d, err)
					}
					if !slices.Equal(pane.keys, []string{"Enter", "Enter"}) || pane.aborted != 0 || pane.draft != message {
						t.Errorf("keys = %q, turns aborted = %d, input line = %q, want two Enters and the message kept", pane.keys, pane.aborted, pane.draft)
					}
				})
			})
		}
		t.Run("submit swallowed once/turn "+turn.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tm, pane := newCodexPane(t)
				turn.set(pane)
				pane.loseEnter = true
				pane.onKey = func(string) error {
					pane.loseEnter = pane.enters == 0
					return nil
				}
				d, err := tm.nudgeSessionDeliveryWith(t.Name(), message, pane.paste(""))
				if err != nil || d.UnconfirmedSubmitError(t.Name()) != nil || !slices.Equal(pane.submitted, []string{message}) || pane.aborted != 0 {
					t.Errorf("delivery = %+v, %v, submitted = %q, turns aborted = %d, want the message once", d, err, pane.submitted, pane.aborted)
				}
			})
		})
	}

	// A codex under load can take the Enter and draw the emptied line only
	// later. The owner's retry reads that line and does not paste a second copy.
	t.Run("submit taken late by a working codex", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, pane := newCodexPane(t)
			pane.turn, pane.loseEnter = codexTurnInTitle, true
			d, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), message, "queued-delivery", pane.paste(""))
			if err != nil || d.UnconfirmedSubmitError(t.Name()) == nil {
				t.Fatalf("delivery = %+v, %v, want a retry asked for", d, err)
			}
			pane.draft = ""
			d, err = tm.nudgeSessionDeliveryWithIdentity(t.Name(), message, "queued-delivery", func(string, string, time.Duration) (int, error) {
				t.Error("the message was pasted a second time")
				return 0, errors.New("second paste")
			})
			if err != nil || d.UnconfirmedSubmitError(t.Name()) != nil {
				t.Errorf("retry = %+v, %v, want the message counted as delivered", d, err)
			}
		})
	})

	// Other text in the line after the submit is not the message: it gets no key.
	t.Run("other text follows the submit to a working codex", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, pane := newCodexPane(t)
			pane.turn = codexTurnInTitle
			pane.afterEnter = func() { pane.busy, pane.draft = false, "somebody's own draft" }
			d, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), message, "queued-delivery", pane.paste(""))
			if err != nil || d.UnconfirmedSubmitError(t.Name()) != nil || !slices.Equal(pane.keys, []string{"Enter"}) {
				t.Errorf("delivery = %+v, %v, keys = %q, want the message delivered with one Enter", d, err, pane.keys)
			}
		})
	})

	// Without its own prompt sign a session's paste is never recorded, so its
	// owner's retry gets no receipt. It could paste a second copy after a late
	// Enter: no retry is asked for.
	t.Run("no receipt for the retry of a swallowed submit", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, pane := newCodexPane(t)
			pane.turn, pane.loseEnter = codexTurnInTitle, true
			tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
				if slices.Contains(args, "show-environment") && args[len(args)-1] == sessionReadyPromptEnvKey {
					return "", errors.New("unknown variable")
				}
				return pane.exec(args)
			}}
			d, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), message, "queued-delivery", pane.paste(""))
			if err != nil || d.UnconfirmedSubmitError(t.Name()) != nil {
				t.Errorf("delivery = %+v, %v, want no retry asked for", d, err)
			}
		})
	})

	// A client attaches while the confirmation looks at the pane, which ends
	// gc's ownership of the paste, and starts a turn of its own. That turn does
	// not confirm gc's submit.
	t.Run("a client attaches and starts a turn during the confirmation", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, pane := newCodexPane(t)
			pane.loseEnter = true
			pane.onTitle = func() {
				if pane.enters == 1 {
					pane.options[nudgeDraftPayloadOption] = ""
					pane.turn = codexTurnInTitle
				}
			}
			d, err := tm.nudgeSessionDeliveryWith(t.Name(), message, pane.paste(""))
			if err != nil || d.Submit != runtime.NudgeSubmitOwnershipLost {
				t.Fatalf("delivery = %+v, %v, want the ownership reported lost", d, err)
			}
		})
	})

	// A relaunch in the warm pane kills the old process in the middle of its
	// turn. The title it left must not make the new, idle codex read as working.
	t.Run("a relaunch clears the title of the old turn", func(t *testing.T) {
		exec := &fakeExecutor{}
		tm := NewTmux()
		tm.exec = exec
		if err := tm.RespawnPane("worker-1", "codex"); err != nil {
			t.Fatal(err)
		}
		if len(exec.calls) != 1 {
			t.Fatalf("tmux calls = %q, want the relaunch and the title in one", exec.calls)
		}
		call := exec.calls[0]
		respawn, title := slices.Index(call, "respawn-pane"), slices.Index(call, "select-pane")
		if respawn < 0 || title < respawn || !slices.Equal(call[title-1:], []string{";", "select-pane", "-t", "=worker-1:", "-T", ""}) {
			t.Fatalf("tmux call = %q, want the pane title emptied right after respawn-pane", call)
		}
	})

	// The recovery of an earlier paste sends its submit through the same keys.
	t.Run("an earlier paste is submitted into a running turn", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, pane := newCodexPane(t)
			digest := runtime.NudgePayloadDigest(message)
			pane.draft, pane.turn = message, codexTurnInTitle
			pane.options[nudgeDraftPayloadOption] = digest
			if _, err := tm.sendOwnedNudgeDraftSubmitSequence(t.Name(), digest, tm.nudgeSubmitKeySequence(t.Name()), true, nil); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(pane.keys, []string{"Enter"}) || pane.aborted != 0 || !slices.Equal(pane.submitted, []string{message}) {
				t.Errorf("keys = %q, aborted = %d, submitted = %q, want Enter alone and the paste submitted", pane.keys, pane.aborted, pane.submitted)
			}
		})
	})
}

// checkNoTitleRead: a provider whose submit is a plain Enter has no Escape to
// hold back, so its delivery takes no look at the pane title.
func checkNoTitleRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tm, pane := newRecoveryPane(t)
		tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
			if strings.Contains(strings.Join(args, " "), "#{pane_title}") {
				t.Errorf("a claude delivery read the pane title: %q", args)
			}
			return pane.exec(args)
		}}
		d, err := tm.nudgeSessionDeliveryWith(t.Name(), "hello", pane.paste(""))
		if err != nil || d.Submit != runtime.NudgeSubmitConfirmed || pane.enters != 1 {
			t.Fatalf("delivery = %+v, %v, enters = %d, want one confirmed Enter", d, err, pane.enters)
		}
	})
}

// Control: the claude path is byte-identical to what it has always been. If the
// codex entry had been added to a shared default, or the skip list had been
// edited instead of the table, this row would move too.
func TestClaudeNudgeKeystrokesAreUnchanged(t *testing.T) {
	if got, want := nudgeKeystrokesForFamily("claude"), []string{"Enter"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("claude nudge keystrokes = %v, want %v", got, want)
	}
	// And an unregistered family keeps the historical default-with-Escape shape.
	if got, want := nudgeKeystrokesForFamily("some-unregistered-family"), []string{"Escape", "Enter"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("unregistered family keystrokes = %v, want %v", got, want)
	}
	checkNoTitleRead(t)
}

// TestCodexSubmitIsVerified pins the second half of the codex fix: its submit is
// CONFIRMED against the busy indicator paneContainsBusyIndicator already reads
// for it ("esc to interrupt"). Without eligibility the best-effort fallback
// reports success the moment keys reach tmux, so the queue acks and deletes an
// item whose paste may still be unsubmitted — losing the nudge outright instead
// of requeueing it under the attempt cap.
func TestCodexSubmitIsVerified(t *testing.T) {
	for _, family := range []string{"claude", "codex"} {
		if !submitVerifyEligibleFamily(family) {
			t.Errorf("submitVerifyEligibleFamily(%q) = false, want true", family)
		}
	}
	// Control: a family whose busy indicator this package cannot read stays on
	// best-effort delivery, because reporting every submit as unconfirmed would
	// burn the queue's attempts re-pasting messages that already landed.
	for _, family := range []string{"grok", "kimi", "opencode", "", "some-unregistered-family"} {
		if submitVerifyEligibleFamily(family) {
			t.Errorf("submitVerifyEligibleFamily(%q) = true, want false", family)
		}
	}
}

// TestCodexBusyIndicatorIsReadable is the premise the eligibility above rests
// on: if codex's indicator string ever stops matching, verification would report
// every codex submit as unconfirmed and the queue would re-paste every nudge
// three times before dead-lettering it.
func TestCodexBusyIndicatorIsReadable(t *testing.T) {
	if !paneContainsBusyIndicator([]string{"  working  (esc to interrupt)"}) {
		t.Fatal("codex's busy indicator no longer matches; submit verification for codex would report every delivery unconfirmed")
	}
	// The footer as codex actually renders it, captured live off codex-cli
	// 0.147.0 by atbrace in #5122. The synthetic string above pins the
	// substring; this pins the real line it has to be found inside.
	if !paneContainsBusyIndicator([]string{"• Working (3s • esc to interrupt)"}) {
		t.Fatal("codex-cli's live Working footer no longer reads as busy; submit verification for codex would report every delivery unconfirmed")
	}
	// The other direction, and the one that matters most: an IDLE codex
	// composer must not read as busy. Verification treats a busy pane as proof
	// the turn started, so a false-busy read on idle chrome means a dropped
	// Enter is never re-sent — the nudge sits unsubmitted in the composer while
	// every liveness surface reads green. Fixture is atbrace's live idle pane
	// from #5122: a finished reply, the empty prompt, and the model/cwd status
	// line whose "·" separator is the near-miss the spinner regex must not take.
	if paneContainsBusyIndicator([]string{
		"• PONG",
		"› Explain this codebase",
		"  gpt-5.5 low · /tmp/probe",
	}) {
		t.Fatal("idle codex composer reads as busy; a lost Enter would never be re-sent and the nudge would stall unsubmitted")
	}
}

// TestNudgeSessionComposesEscapeThenSubmitSequence pins the PROVENANCE of the
// composition nudgeKeystrokesForFamily models.
//
// The two decisions live in NudgeSession's body — the pre-submit Escape at step
// 3, then the declared submit sequence at step 5 — and driving that body needs a
// live tmux pane (both decisions resolve through the pane's environment or a
// process sniff), so a unit test cannot execute it. What it CAN do is refuse to
// let the model drift from the code: if NudgeSession stops consulting either
// decision, or consults them in the other order, the helper above is describing
// something that no longer happens and this fails.
func TestNudgeSessionComposesEscapeThenSubmitSequence(t *testing.T) {
	body := nudgeSessionSource(t)
	escapeAt := strings.Index(body, "t.shouldSendEscapeBeforeEnter(target)")
	submitAt := strings.Index(body, "t.nudgeSubmitKeySequence(target)")
	switch {
	case escapeAt < 0:
		t.Fatal("NudgeSession no longer consults shouldSendEscapeBeforeEnter; nudgeKeystrokesForFamily models a step that is gone")
	case submitAt < 0:
		t.Fatal("NudgeSession no longer consults nudgeSubmitKeySequence; nudgeKeystrokesForFamily models a step that is gone")
	case submitAt < escapeAt:
		t.Fatal("NudgeSession now resolves the submit sequence BEFORE the pre-submit Escape decision; re-derive nudgeKeystrokesForFamily against the new order")
	}
}

// nudgeSessionSource returns the source text of NudgeSession's body. Since
// gp-2io that body is nudgeSessionDelivery — NudgeSession itself is the thin
// wrapper that turns an unconfirmed submit into ErrNudgeSubmitUnconfirmed for
// retrying callers — so the decisions this file models are read from there.
func nudgeSessionSource(t *testing.T) string {
	t.Helper()
	src, err := os.ReadFile("tmux.go")
	if err != nil {
		t.Fatalf("reading tmux.go: %v", err)
	}
	body := string(src)
	// The delivery body accepts identity and an injected paste function.
	start := strings.Index(body, "func (t *Tmux) deliverNudge(")
	if start < 0 {
		t.Fatal("deliverNudge (NudgeSession's body) not found in tmux.go")
	}
	rest := body[start:]
	end := strings.Index(rest, "\nfunc ")
	if end < 0 {
		return rest
	}
	return rest[:end]
}
