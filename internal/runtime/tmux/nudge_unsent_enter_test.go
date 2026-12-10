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

// A paste can be seen in the input line and never sent its Enter: its submit
// is held while a prompt's hooks run past the render wait, or tmux refuses
// every Enter. When the line then empties with no Enter of that delivery (the
// program clears its input, or a key sent outside the nudge path does), the
// message was never taken. An empty line is read as the paste's submit only
// beside the mark of an Enter sent for that paste. Without that mark, the
// owner's retry delivers the message again (gf-emjx).

const (
	unsentEnterMessage = "one\ntwo\nthree"
	// unsentEnterOwner is the delivery whose paste never gets its Enter.
	unsentEnterOwner = "queue-A"
	// unsentEnterOther is a later delivery that finds that paste in the line.
	unsentEnterOther   = "queue-B"
	unsentEnterNext    = "next nudge"
	unsentEnterProgram = "4242"
)

// unsentEnterPane is a hookPhasePane whose process has an id, which the
// late-submit receipt reads, and whose input line a C-u clears.
type unsentEnterPane struct {
	*hookPhasePane
	tm *Tmux
	// refuseEnter makes tmux refuse every guarded Enter, as it does when a
	// client detaches between the paste and the submit.
	refuseEnter bool
	// afterSet runs after each plain set-option of option to value.
	afterSet func(option, value string)
}

func newUnsentEnterPane(t *testing.T) *unsentEnterPane {
	t.Helper()
	tm, h := newHookPhasePane(t)
	h.options["pane_pid"] = unsentEnterProgram
	p := &unsentEnterPane{hookPhasePane: h, tm: tm}
	tm.exec = &fakeExecutor{fn: p.exec}
	return p
}

func (p *unsentEnterPane) exec(args []string) (string, error) {
	switch {
	case p.refuseEnter && ifShellSendsEnter(args):
		return "", errors.New("no current client")
	case slices.Contains(args, "display-message") && slices.Contains(args, "#{pane_pid}"):
		return p.options["pane_pid"], nil
	case !slices.Contains(args, "if-shell") && slices.Contains(args, "send-keys") && args[len(args)-1] == "C-u":
		p.draft = "" // the key clears the input line and runs nothing
		return "", nil
	}
	out, err := p.hookPhasePane.exec(args)
	if p.afterSet != nil && !slices.Contains(args, "if-shell") && slices.Contains(args, "set-option") && len(args) >= 2 {
		p.afterSet(args[len(args)-2], args[len(args)-1])
	}
	return out, err
}

// holdForHookPhase delivers the owner's paste into an idle pane whose next
// prompt's hooks start running as the paste lands and outlast the render wait.
func (p *unsentEnterPane) holdForHookPhase(t *testing.T) {
	t.Helper()
	d, err := p.tm.deliverNudge(t.Name(), unsentEnterMessage, unsentEnterOwner, p.paste(func() {
		p.hookUntil = time.Now().Add(time.Hour)
	}))
	if !errors.Is(err, errNudgeAwaitingRender) || !d.Landed() || d.Submit != runtime.NudgeSubmitUnconfirmed {
		t.Fatalf("the held paste: delivery=%+v err=%v; want the paste landed, its submit held", d, err)
	}
	p.wantSeenWithoutEnter(t)
}

// refuseEveryEnter delivers the owner's paste into an idle pane where tmux
// refuses every Enter.
func (p *unsentEnterPane) refuseEveryEnter(t *testing.T) {
	t.Helper()
	p.refuseEnter = true
	d, err := p.tm.deliverNudge(t.Name(), unsentEnterMessage, unsentEnterOwner, p.paste(nil))
	if err != nil || !d.Landed() || d.Submit == runtime.NudgeSubmitConfirmed {
		t.Fatalf("the refused submit: delivery=%+v err=%v; want the paste landed and not confirmed", d, err)
	}
	p.refuseEnter = false
	p.wantSeenWithoutEnter(t)
}

// wantSeenWithoutEnter checks that every mark a late-submit receipt reads is
// in place for the owner's paste, shown in the line, and that no Enter reached
// the pane.
func (p *unsentEnterPane) wantSeenWithoutEnter(t *testing.T) {
	t.Helper()
	digest := runtime.NudgePayloadDigest(unsentEnterMessage)
	if p.pastes != 1 || p.enters != 0 || p.draft != unsentEnterMessage || len(p.submitted) != 0 {
		t.Fatalf("pastes=%d enters=%d draft=%q submitted=%q; want one paste, shown, with no Enter", p.pastes, p.enters, p.draft, p.submitted)
	}
	if parts := strings.Split(p.options[nudgeDraftShapeOption], ":"); len(parts) != 5 || parts[4] == "" {
		t.Fatalf("the paste was not recorded as seen: shape=%q", p.options[nudgeDraftShapeOption])
	}
	if p.options[nudgeDraftPayloadOption] != digest ||
		p.options[nudgeDraftIdentityOption] != digest+":"+unsentEnterOwner ||
		p.options[nudgeDraftProgramOption] != unsentEnterProgram {
		t.Fatalf("marks payload=%q identity=%q program=%q; want the owner's confirmed paste in this process",
			p.options[nudgeDraftPayloadOption], p.options[nudgeDraftIdentityOption], p.options[nudgeDraftProgramOption])
	}
}

// retryOwner runs the owner's retry with the same message.
func (p *unsentEnterPane) retryOwner(t *testing.T) (runtime.NudgeDelivery, error) {
	t.Helper()
	return p.tm.deliverNudge(t.Name(), unsentEnterMessage, unsentEnterOwner, p.paste(nil))
}

// wantDeliveredAgain checks the owner's retry after its paste left the line
// with no Enter: the message is pasted a second time and runs once, by the
// retry's own Enter, and no receipt says the first paste was submitted.
func (p *unsentEnterPane) wantDeliveredAgain(t *testing.T, d runtime.NudgeDelivery, err error) {
	t.Helper()
	if receipt := p.options[recoveredNudgeOption(unsentEnterOwner)]; receipt == runtime.NudgePayloadDigest(unsentEnterMessage) {
		t.Errorf("a receipt says the paste whose Enter was never sent was submitted: %q", receipt)
	}
	if err != nil || !d.Landed() || d.Submit != runtime.NudgeSubmitConfirmed || p.pastes != 2 || p.enters != 1 || !slices.Equal(p.submitted, []string{unsentEnterMessage}) {
		t.Fatalf("the owner's retry: delivery=%+v err=%v pastes=%d enters=%d submitted=%q; want the message pasted again and run once by the retry's own Enter (a message never taken was reported delivered)",
			d, err, p.pastes, p.enters, p.submitted)
	}
}

// The class: a reading of an empty input line as the submit of a paste whose
// Enter was never sent. Each reader of an empty line is held to the Enter's
// own mark: the late-submit receipt of the owner's retry, another delivery's
// recovery of the paste, and the pending receipt that recovery writes, which
// must not outlive a recovery that sent no Enter.
func TestNudgePasteWithoutItsEnterIsNeverReadAsSubmitted(t *testing.T) {
	leaves := []struct {
		name  string
		leave func(p *unsentEnterPane, t *testing.T)
	}{
		{"its submit held for a prompt's hook phase", (*unsentEnterPane).holdForHookPhase},
		{"tmux refused every Enter", (*unsentEnterPane).refuseEveryEnter},
	}
	empties := []struct {
		name  string
		empty func(t *testing.T, p *unsentEnterPane)
	}{
		{"the program clears its input", func(_ *testing.T, p *unsentEnterPane) { p.draft = "" }},
		{"a key sent outside the nudge path clears it", func(t *testing.T, p *unsentEnterPane) {
			if err := p.tm.SendKeysRaw(t.Name(), "C-u"); err != nil {
				t.Fatal(err)
			}
		}},
	}

	t.Run("the owner's retry reads the empty line", func(t *testing.T) {
		for _, leave := range leaves {
			for _, empty := range empties {
				t.Run(leave.name+", then "+empty.name, func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						p := newUnsentEnterPane(t)
						leave.leave(p, t)
						empty.empty(t, p)
						p.hookUntil = time.Now() // the prompt's hooks have finished
						d, err := p.retryOwner(t)
						p.wantDeliveredAgain(t, d, err)
					})
				})
			}
		}
		// The hooks still run at the retry: nothing proves a submit, so the
		// retry is the plain hook-phase deferral, and the next one pastes.
		t.Run("while the prompt's hooks still run", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := newUnsentEnterPane(t)
				p.holdForHookPhase(t)
				p.draft = ""
				d, err := p.retryOwner(t)
				requirePlainHookPhaseDeferral(t, d, err)
				if p.pastes != 1 || p.enters != 0 {
					t.Fatalf("pastes=%d enters=%d during the hook phase; want nothing sent", p.pastes, p.enters)
				}
				p.hookUntil = time.Now()
				d, err = p.retryOwner(t)
				p.wantDeliveredAgain(t, d, err)
			})
		})
	})

	// Another delivery finds the owner's paste held past the owner's
	// reservation and recovers it. Recovery writes the owner's pending
	// receipt before it observes, so that the owner's Enter, taken late, is
	// not pasted again. No Enter was sent here, so neither recovery's reading
	// nor a pending receipt may stand for a submit, whichever delivery reads
	// the empty line next.
	t.Run("another delivery's recovery, the line emptying as it starts", func(t *testing.T) {
		for _, order := range unsentEnterOrders {
			t.Run(order.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					p := newUnsentEnterPane(t)
					p.holdForHookPhase(t)
					p.agePaste(t, 11*time.Minute)
					pending := recoveredNudgeOption(unsentEnterOwner)
					p.afterSet = func(option, value string) {
						if option == pending && strings.HasPrefix(value, "pending:") {
							p.draft = "" // the program clears its input as recovery starts
						}
					}
					d, err := p.tm.deliverNudge(t.Name(), unsentEnterNext, unsentEnterOther, p.paste(nil))
					p.afterSet = nil
					p.wantRecoveryDeferred(t, d, err)
					if d.Held != nil {
						t.Fatalf("the recovering delivery reports a held draft that has left the line: %+v", d.Held)
					}
					order.then(t, p)
				})
			})
		}
	})
	t.Run("another delivery's recovery finds the paste in a busy pane, then the line empties", func(t *testing.T) {
		for _, empty := range empties {
			for _, order := range unsentEnterOrders {
				t.Run(empty.name+", then "+order.name, func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						p := newUnsentEnterPane(t)
						p.holdForHookPhase(t)
						p.agePaste(t, 11*time.Minute)
						// The hooks still run: recovery finds the paste in a busy
						// pane and sends nothing, so it keeps no pending receipt.
						d, err := p.tm.deliverNudge(t.Name(), unsentEnterNext, unsentEnterOther, p.paste(nil))
						p.wantRecoveryDeferred(t, d, err)
						if receipt := p.options[recoveredNudgeOption(unsentEnterOwner)]; receipt != "" {
							t.Fatalf("recovery sent no Enter and kept the owner's receipt %q", receipt)
						}
						empty.empty(t, p)
						order.then(t, p)
					})
				})
			}
		}
	})
	// A recovery that stopped between its pending receipt and its first Enter
	// (a crash) leaves that receipt behind.
	t.Run("a pending receipt left by a recovery that stopped, then the line empties", func(t *testing.T) {
		for _, order := range unsentEnterOrders {
			t.Run(order.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					p := newUnsentEnterPane(t)
					p.holdForHookPhase(t)
					p.options[recoveredNudgeOption(unsentEnterOwner)] = "pending:" + runtime.NudgePayloadDigest(unsentEnterMessage)
					p.draft = ""
					order.then(t, p)
				})
			})
		}
	})
}

// wantRecoveryDeferred checks another delivery that found the owner's paste
// and sent nothing: deferred, with no paste and no Enter.
func (p *unsentEnterPane) wantRecoveryDeferred(t *testing.T, d runtime.NudgeDelivery, err error) {
	t.Helper()
	if !errors.Is(err, ErrNudgeDraftDeferred) || d.Landed() || p.pastes != 1 || p.enters != 0 {
		t.Fatalf("the recovering delivery: delivery=%+v err=%v pastes=%d enters=%d; want it deferred with nothing sent", d, err, p.pastes, p.enters)
	}
}

// unsentEnterOrders are the deliveries that can read the line after the
// owner's paste has left it with no Enter sent. In each, the owner's message
// is delivered once more and never reported as taken.
var unsentEnterOrders = []struct {
	name string
	then func(t *testing.T, p *unsentEnterPane)
}{
	{"the owner retries", func(t *testing.T, p *unsentEnterPane) {
		p.hookUntil = time.Now() // the prompt's hooks have finished
		d, err := p.retryOwner(t)
		p.wantDeliveredAgain(t, d, err)
	}},
	{"the owner retries while the hooks run, and after", func(t *testing.T, p *unsentEnterPane) {
		d, err := p.retryOwner(t)
		requirePlainHookPhaseDeferral(t, d, err)
		p.hookUntil = time.Now()
		d, err = p.retryOwner(t)
		p.wantDeliveredAgain(t, d, err)
	}},
	{"the other delivery comes first", func(t *testing.T, p *unsentEnterPane) {
		p.hookUntil = time.Now()
		d, err := p.tm.deliverNudge(t.Name(), unsentEnterNext, unsentEnterOther, p.paste(nil))
		if err != nil || !d.Landed() || d.Submit != runtime.NudgeSubmitConfirmed {
			t.Fatalf("the other delivery: delivery=%+v err=%v; want it pasted and submitted", d, err)
		}
		p.busy = false // its turn has ended
		d, err = p.retryOwner(t)
		if receipt := p.options[recoveredNudgeOption(unsentEnterOwner)]; receipt == runtime.NudgePayloadDigest(unsentEnterMessage) {
			t.Errorf("a receipt says the paste whose Enter was never sent was submitted: %q", receipt)
		}
		if err != nil || !d.Landed() || d.Submit != runtime.NudgeSubmitConfirmed || p.pastes != 3 || !slices.Equal(p.submitted, []string{unsentEnterNext, unsentEnterMessage}) {
			t.Fatalf("the owner's retry: delivery=%+v err=%v pastes=%d submitted=%q; want the owner's message pasted again and run once after the other one", d, err, p.pastes, p.submitted)
		}
	}},
}

// The reverse rail: a paste whose Enter was sent and taken late, by a turn
// that opens with its prompt's hooks, is reported submitted at once and never
// pasted again. The owner's receipt is read before the hook-phase deferral.
func TestNudgeLateSubmitInHookPhaseIsNotPastedAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newUnsentEnterPane(t)
		p.loseEnter = true
		d, err := p.retryOwner(t)
		if err != nil || !d.Landed() || d.Submit != runtime.NudgeSubmitNotSubmitted || p.pastes != 1 || p.enters == 0 {
			t.Fatalf("staging a seen paste with its Enter sent: delivery=%+v err=%v pastes=%d enters=%d", d, err, p.pastes, p.enters)
		}
		enters := p.enters
		// The starved program takes the Enter it was sent; the turn opens
		// with the prompt's hooks.
		p.loseEnter = false
		p.submitted = append(p.submitted, p.draft)
		p.draft, p.busy, p.hookUntil = "", true, time.Now().Add(time.Hour)
		for _, attempt := range []string{"the retry while the hooks run", "the retry after a lost answer"} {
			d, err := p.retryOwner(t)
			if err != nil || !d.Landed() || d.Submit != runtime.NudgeSubmitConfirmed {
				t.Fatalf("%s: delivery=%+v err=%v; want the late submit reported at once", attempt, d, err)
			}
			if p.pastes != 1 || p.enters != enters || !slices.Equal(p.submitted, []string{unsentEnterMessage}) {
				t.Fatalf("%s: pastes=%d enters=%d (was %d) submitted=%q; want the one paste, run once, and no key sent", attempt, p.pastes, p.enters, enters, p.submitted)
			}
		}
	})
}

// The pending receipt's own reader retires it when the paste it covers left
// the line with no Enter sent, and keeps it beside an Enter that was sent.
func TestNudgePendingReceiptReaderRetiresItWithoutAnEnter(t *testing.T) {
	for _, sent := range []bool{false, true} {
		t.Run(map[bool]string{false: "no Enter sent", true: "its Enter sent"}[sent], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := newUnsentEnterPane(t)
				if sent {
					// The program does not take the Enter it is sent.
					p.loseEnter = true
					if d, err := p.retryOwner(t); err != nil || d.Submit != runtime.NudgeSubmitNotSubmitted || p.enters == 0 {
						t.Fatalf("staging a seen paste with its Enter sent: delivery=%+v err=%v enters=%d", d, err, p.enters)
					}
				} else {
					p.holdForHookPhase(t)
				}
				digest := runtime.NudgePayloadDigest(unsentEnterMessage)
				receipt := recoveredNudgeOption(unsentEnterOwner)
				p.options[receipt] = "pending:" + digest
				p.draft = ""
				status, err := p.tm.recoveredNudgeStatus(t.Name(), "%0", unsentEnterOwner)
				if err != nil {
					t.Fatal(err)
				}
				if !sent && (status != "" || p.options[receipt] != "") {
					t.Fatalf("status=%q receipt=%q; want no status and the pending receipt retired", status, p.options[receipt])
				}
				if sent && (status != runtime.NudgeSubmitUnverified || p.options[receipt] != "pending:"+digest) {
					t.Fatalf("status=%q receipt=%q; want the late Enter read as unverified and the receipt kept", status, p.options[receipt])
				}
			})
		})
	}
}

// One capture can land inside a redraw and show the input line empty while
// the owner's paste is still in it. For a paste whose Enter was never sent,
// that one reading must not cost the paste its owner: the line is read again
// under the paste's guard before any mark or receipt is given up. The retry
// is deferred with the paste still owned, and once the prompt's hooks have
// finished, the owner's next retry sends the paste its Enter.
func TestNudgeOneEmptyCaptureKeepsAPasteWithoutItsEnterOwned(t *testing.T) {
	digest := runtime.NudgePayloadDigest(unsentEnterMessage)
	for _, c := range []struct {
		name string
		// receipt is the owner's recovery receipt before the retry.
		receipt string
		// redraw is the plain capture of the retry that lands inside the
		// redraw, counting from 1.
		redraw int
	}{
		{"no recovery receipt, the retry's first capture", "", 1},
		// The pending receipt's reader reads the line first and sees the
		// paste; the late-submit reading's capture lands in the redraw.
		{"a pending receipt left by a recovery that stopped, the retry's next capture", "pending:" + digest, 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := newUnsentEnterPane(t)
				p.holdForHookPhase(t)
				receipt := recoveredNudgeOption(unsentEnterOwner)
				if c.receipt != "" {
					p.options[receipt] = c.receipt
				}
				marks := map[string]string{}
				for _, option := range []string{nudgeDraftPayloadOption, nudgeDraftShapeOption, nudgeDraftIdentityOption, nudgeDraftProgramOption} {
					marks[option] = p.options[option]
				}
				// The prompt's hooks still run.
				redrawn := p.redrawCapture(c.redraw)
				d, err := p.retryOwner(t)
				p.tm.exec = &fakeExecutor{fn: p.exec}
				if !*redrawn {
					t.Fatal("the retry took no capture inside the redraw")
				}
				// The second read defers the retry. A retry that runs on to the
				// hook-phase deferral took the redrawn capture as the line's
				// state, or never acted on it.
				if !errors.Is(err, ErrNudgeDraftDeferred) || errors.Is(err, ErrNudgePromptHookPhase) || d.Landed() || d.Held != nil {
					t.Errorf("the retry that read the line inside a redraw: delivery=%+v err=%v; want the second read's deferral, nothing landed and nothing held", d, err)
				}
				if p.pastes != 1 || p.enters != 0 || p.draft != unsentEnterMessage || len(p.submitted) != 0 {
					t.Errorf("pastes=%d enters=%d draft=%q submitted=%q; want the paste left in the line, nothing sent", p.pastes, p.enters, p.draft, p.submitted)
				}
				for option, want := range marks {
					if got := p.options[option]; got != want {
						t.Errorf("mark %s = %q after the redraw, want %q kept", option, got, want)
					}
				}
				if got := p.options[receipt]; got != c.receipt {
					t.Errorf("owner's receipt = %q after the redraw, want %q", got, c.receipt)
				}
				if t.Failed() {
					t.FailNow()
				}
				p.hookUntil = time.Now() // the prompt's hooks have finished
				d, err = p.retryOwner(t)
				if err != nil || !d.Landed() || d.Submit != runtime.NudgeSubmitConfirmed || p.pastes != 1 || p.enters != 1 || !slices.Equal(p.submitted, []string{unsentEnterMessage}) {
					t.Fatalf("the owner's next retry: delivery=%+v err=%v pastes=%d enters=%d submitted=%q; want the one paste sent its Enter and run once", d, err, p.pastes, p.enters, p.submitted)
				}
			})
		})
	}
}

// redrawCapture makes one plain capture of the pane, the nth from now on
// counting from 1, land inside a redraw: it shows the input line empty while
// the paste stays in it. Captures taken under a tmux guard are not counted.
// It reports whether that capture was taken.
func (p *unsentEnterPane) redrawCapture(n int) *bool {
	taken, seen := false, 0
	p.tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
		if slices.Contains(args, "if-shell") || !slices.Contains(args, "capture-pane") {
			return p.exec(args)
		}
		seen++
		if seen != n {
			return p.exec(args)
		}
		taken = true
		draft := p.draft
		p.draft = ""
		defer func() { p.draft = draft }()
		return p.exec(args)
	}}
	return &taken
}
