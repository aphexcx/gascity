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

// A pane short of processor shows a paste in time and takes its Enter late:
// the composer holds the paste through the whole confirm window, the delivery
// is reported unconfirmed, and the turn starts after gc stopped looking. The
// retry of that delivery then finds an empty composer. The pane's marks say
// the paste was seen there, so the empty composer means the turn was taken;
// pasting again would run the message a second time.

const (
	lateTurnMessage = "one\ntwo\nthree"
	// lateTurnOwner is the delivery whose paste is staged and whose turn starts late.
	lateTurnOwner = "queue-A"
	// lateTurnCollapsed is how the pane shows lateTurnMessage, and
	// lateTurnCollapsedAgain how it would show a second paste of it.
	lateTurnCollapsed      = "[Pasted text #5 +2 lines]"
	lateTurnCollapsedAgain = "[Pasted text #6 +2 lines]"
)

var lateTurnRenderings = []struct{ name, message, rendering string }{
	{"a collapsed paste", lateTurnMessage, lateTurnCollapsed},
	{"an inline paste", "earlier short nudge", "earlier short nudge"},
}

// lateTurnPane is a recoveryPane that has a process id and counts its pastes.
type lateTurnPane struct {
	tm     *Tmux
	pane   *recoveryPane
	pastes int
}

func newLateTurnPane(t *testing.T) *lateTurnPane {
	t.Helper()
	tm, pane := newRecoveryPane(t)
	l := &lateTurnPane{tm: tm, pane: pane}
	l.startProgram("4242")
	tm.exec = &fakeExecutor{fn: l.exec}
	return l
}

// startProgram is the pane's process: a program started again in the same
// pane has another id and an empty composer, and the pane keeps its options.
func (l *lateTurnPane) startProgram(pid string) {
	l.pane.options["pane_pid"] = pid
}

func (l *lateTurnPane) exec(args []string) (string, error) {
	if i := slices.Index(args, ";"); i >= 0 {
		// One tmux command list: each command in turn, stopping at an error.
		if out, err := l.exec(args[:i]); err != nil {
			return out, err
		}
		return l.exec(args[i+1:])
	}
	switch {
	case slices.Contains(args, "display-message") && slices.Contains(args, "#{pane_pid}"):
		return l.pane.options["pane_pid"], nil
	case slices.Contains(args, "set-option") && slices.Contains(args, "-pqu"):
		delete(l.pane.options, args[len(args)-1])
		return "", nil
	case slices.Contains(args, "send-keys") && args[len(args)-1] == "C-c":
		l.pane.draft = "" // the program clears a composer that holds input
		return "", nil
	}
	return l.pane.exec(args)
}

func (l *lateTurnPane) deliver(t *testing.T, message, id, rendering string) (runtime.NudgeDelivery, error) {
	t.Helper()
	return l.tm.nudgeSessionDeliveryWithIdentity(t.Name(), message, id, func(_, text string, _ time.Duration) (int, error) {
		l.pastes++
		l.pane.draft = rendering
		return len(text), nil
	})
}

// stageSeenPaste runs lateTurnOwner's real delivery against a pane that shows
// the paste at once and keeps it in the composer through every Enter of the
// confirm window.
func (l *lateTurnPane) stageSeenPaste(t *testing.T, message, rendering string) {
	t.Helper()
	l.pane.loseEnter = true
	d, err := l.deliver(t, message, lateTurnOwner, rendering)
	if err != nil || !d.Landed() || d.Submit != runtime.NudgeSubmitNotSubmitted {
		t.Fatalf("staging a seen paste: delivery=%+v err=%v", d, err)
	}
	if l.pastes != 1 || l.pane.enters == 0 || l.pane.draft != rendering {
		t.Fatalf("staging: pastes=%d enters=%d draft=%q; want one paste, shown, with its Enter sent", l.pastes, l.pane.enters, l.pane.draft)
	}
	parts := strings.Split(l.pane.options[nudgeDraftShapeOption], ":")
	if len(parts) != 5 || parts[4] == "" {
		t.Fatalf("staging did not record the rendering it saw: %q", l.pane.options[nudgeDraftShapeOption])
	}
	if l.pane.options[nudgeDraftPayloadOption] != runtime.NudgePayloadDigest(message) {
		t.Fatalf("staging did not keep the paste's confirmed mark: %q", l.pane.options[nudgeDraftPayloadOption])
	}
	l.pane.loseEnter = false
}

// startLateTurn is the starved program catching up: it takes the Enter it was
// sent, the composer empties, and the turn runs.
func (l *lateTurnPane) startLateTurn(busy bool) {
	l.pane.submitted = append(l.pane.submitted, l.pane.draft)
	l.pane.draft, l.pane.busy = "", busy
}

// wantSubmittedWithoutInput checks one retry of lateTurnOwner: reported as
// submitted, with no paste and no key since the staging.
func (l *lateTurnPane) wantSubmittedWithoutInput(t *testing.T, what string, d runtime.NudgeDelivery, err error, enters int, submitted ...string) {
	t.Helper()
	if err != nil || !d.Landed() || d.Submit != runtime.NudgeSubmitConfirmed {
		t.Fatalf("%s was not reported as submitted: delivery=%+v err=%v", what, d, err)
	}
	if l.pastes != 1 || l.pane.enters != enters || l.pane.draft != "" || !slices.Equal(l.pane.submitted, submitted) {
		t.Fatalf("%s: pastes=%d enters=%d (was %d) draft=%q submitted=%q; want the one paste, run once, and no key sent", what, l.pastes, l.pane.enters, enters, l.pane.draft, l.pane.submitted)
	}
}

// wantDeferredUntouched checks a retry that proved nothing: deferred, with no
// paste, no key, no receipt, and the paste's mark kept for the next retry.
func (l *lateTurnPane) wantDeferredUntouched(t *testing.T, what, message string, d runtime.NudgeDelivery, err error, enters int) {
	t.Helper()
	if !errors.Is(err, ErrNudgeDraftDeferred) || d.Landed() {
		t.Fatalf("%s was not deferred: delivery=%+v err=%v", what, d, err)
	}
	if l.pastes != 1 || l.pane.enters != enters || l.pane.options[nudgeDraftPayloadOption] != runtime.NudgePayloadDigest(message) || l.pane.options[recoveredNudgeOption(lateTurnOwner)] != "" {
		t.Fatalf("%s: pastes=%d enters=%d (was %d) mark=%q receipt=%q; want nothing sent, the paste's mark kept and no receipt", what, l.pastes, l.pane.enters, enters, l.pane.options[nudgeDraftPayloadOption], l.pane.options[recoveredNudgeOption(lateTurnOwner)])
	}
}

func TestNudgeRetryAfterLateTurnDoesNotPasteAgain(t *testing.T) {
	for _, r := range lateTurnRenderings {
		for _, busy := range []bool{true, false} {
			name := r.name + map[bool]string{true: ", the turn still runs", false: ", the turn has ended"}[busy]
			t.Run(name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					l := newLateTurnPane(t)
					l.stageSeenPaste(t, r.message, r.rendering)
					enters := l.pane.enters
					l.startLateTurn(busy)
					// The second call is a retry whose first answer was lost.
					for _, attempt := range []string{"the retry", "the retry after a lost answer"} {
						d, err := l.deliver(t, r.message, lateTurnOwner, r.rendering)
						l.wantSubmittedWithoutInput(t, attempt, d, err, enters, r.rendering)
					}
				})
			})
		}
	}
	// A batch that lost a member keeps its id and sends its survivors as a
	// shorter text. They ran in the late turn too.
	t.Run("a batch that lost members since", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			l := newLateTurnPane(t)
			l.stageSeenPaste(t, lateTurnMessage, lateTurnCollapsed)
			enters := l.pane.enters
			l.startLateTurn(false)
			l.tm.cfg.NudgeReservationInvalidated = func(_, id string) (bool, error) { return id == lateTurnOwner, nil }
			d, err := l.deliver(t, "two\nthree", lateTurnOwner, "[Pasted text #6 +1 lines]")
			l.wantSubmittedWithoutInput(t, "the survivors' retry", d, err, enters, lateTurnCollapsed)
		})
	})
}

// A reading that is not sure proves nothing yet. The retry is deferred with
// every mark in place, and the next retry reads the same composer.
func TestNudgeLateTurnReadingDefersWhenUnsure(t *testing.T) {
	failOnce := func(l *lateTurnPane, matches func(args []string) bool) *bool {
		failed := false
		l.tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
			if !failed && matches(args) {
				failed = true
				return "", errors.New("tmux temporarily unavailable")
			}
			return l.exec(args)
		}}
		return &failed
	}
	for _, c := range []struct {
		name    string
		matches func(args []string) bool
	}{
		{"the mark of its Enter cannot be read", func(args []string) bool {
			return slices.Contains(args, "show-options") && args[len(args)-1] == nudgeDraftSubmitOption
		}},
		{"the retry owner cannot be read", func(args []string) bool {
			return slices.Contains(args, "show-options") && args[len(args)-1] == nudgeDraftIdentityOption
		}},
		{"the pane's process cannot be read", func(args []string) bool {
			return slices.Contains(args, "show-options") && args[len(args)-1] == nudgeDraftProgramOption
		}},
		{"the attachment hook cannot be read", func(args []string) bool {
			return slices.Contains(args, "show-hooks")
		}},
		{"the composer cannot be read again", func(args []string) bool {
			return slices.Contains(args, "if-shell") && strings.Contains(strings.Join(args, " "), "capture-pane")
		}},
		{"the receipt cannot be written", func(args []string) bool {
			return slices.Contains(args, "if-shell") && strings.Contains(strings.Join(args, " "), recoveredNudgeOption(lateTurnOwner))
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				l := newLateTurnPane(t)
				l.stageSeenPaste(t, lateTurnMessage, lateTurnCollapsed)
				enters := l.pane.enters
				l.startLateTurn(false)
				failed := failOnce(l, c.matches)
				d, err := l.deliver(t, lateTurnMessage, lateTurnOwner, lateTurnCollapsedAgain)
				if !*failed {
					t.Fatal("the failing read was not reached")
				}
				l.wantDeferredUntouched(t, "a retry that could not finish its reading", lateTurnMessage, d, err, enters)
				d, err = l.deliver(t, lateTurnMessage, lateTurnOwner, lateTurnCollapsedAgain)
				l.wantSubmittedWithoutInput(t, "the next retry", d, err, enters, lateTurnCollapsed)
			})
		})
	}
	// One capture can land inside a redraw and show an empty composer while
	// the paste is still there.
	t.Run("the paste shows again at the second read", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			l := newLateTurnPane(t)
			l.stageSeenPaste(t, lateTurnMessage, lateTurnCollapsed)
			enters := l.pane.enters
			l.pane.draft = "" // the first read lands inside a redraw
			l.tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
				if slices.Contains(args, "if-shell") && strings.Contains(strings.Join(args, " "), "capture-pane") {
					l.pane.draft = lateTurnCollapsed
				}
				return l.exec(args)
			}}
			d, err := l.deliver(t, lateTurnMessage, lateTurnOwner, lateTurnCollapsedAgain)
			l.wantDeferredUntouched(t, "a retry that read the composer inside a redraw", lateTurnMessage, d, err, enters)
			if l.pane.draft != lateTurnCollapsed || len(l.pane.submitted) != 0 {
				t.Fatalf("draft=%q submitted=%q; want the paste left as it was", l.pane.draft, l.pane.submitted)
			}
		})
	})
}

func TestNudgeLaterDeliveryAfterLateTurnRunsOnce(t *testing.T) {
	const next = "next nudge"
	for _, r := range lateTurnRenderings {
		for _, retryFirst := range []bool{true, false} {
			name := r.name + map[bool]string{true: ", the retry comes first", false: ", the later delivery comes first"}[retryFirst]
			t.Run(name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					l := newLateTurnPane(t)
					l.stageSeenPaste(t, r.message, r.rendering)
					l.startLateTurn(false)
					retry := func() {
						t.Helper()
						d, err := l.deliver(t, r.message, lateTurnOwner, r.rendering)
						if err != nil || !d.Landed() || d.Submit != runtime.NudgeSubmitConfirmed {
							t.Fatalf("the retry was not reported as submitted: delivery=%+v err=%v", d, err)
						}
					}
					later := func() {
						t.Helper()
						l.pane.busy = false // the earlier turn has ended
						d, err := l.deliver(t, next, "queue-B", next)
						if err != nil || !d.Landed() || d.Submit != runtime.NudgeSubmitConfirmed {
							t.Fatalf("the later delivery was not submitted: delivery=%+v err=%v", d, err)
						}
					}
					if retryFirst {
						retry()
						later()
					} else {
						later()
						retry()
					}
					if l.pastes != 2 || l.pane.draft != "" || !slices.Equal(l.pane.submitted, []string{r.rendering, next}) {
						t.Fatalf("pastes=%d draft=%q submitted=%q; want each delivery pasted and run once, the first before the later one", l.pastes, l.pane.draft, l.pane.submitted)
					}
				})
			})
		}
	}
}

func TestNudgeLateTurnRails(t *testing.T) {
	// pastedAgain checks a retry whose empty composer proves no submit: the
	// message is delivered by a second paste, as it was before.
	pastedAgain := func(t *testing.T, l *lateTurnPane, what string, d runtime.NudgeDelivery, err error) {
		t.Helper()
		if err != nil || !d.Landed() {
			t.Fatalf("%s: delivery=%+v err=%v", what, d, err)
		}
		if l.pastes != 2 || !slices.Equal(l.pane.submitted, []string{lateTurnCollapsedAgain}) {
			t.Fatalf("%s: pastes=%d submitted=%q; an empty composer that proves no submit was read as submitted", what, l.pastes, l.pane.submitted)
		}
		if receipt := l.pane.options[recoveredNudgeOption(lateTurnOwner)]; receipt != "" {
			t.Fatalf("%s: a receipt was written: %q", what, receipt)
		}
	}
	t.Run("a client attached since the paste", func(t *testing.T) {
		for _, attached := range []bool{true, false} {
			t.Run(map[bool]string{true: "and stays", false: "and left"}[attached], func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					l := newLateTurnPane(t)
					l.stageSeenPaste(t, lateTurnMessage, lateTurnCollapsed)
					// The attachment hook empties the payload mark before any key
					// of the client arrives. The person then clears the composer.
					l.pane.attached = attached
					l.pane.options[nudgeDraftPayloadOption] = ""
					l.pane.draft = ""
					d, err := l.deliver(t, lateTurnMessage, lateTurnOwner, lateTurnCollapsedAgain)
					pastedAgain(t, l, "the retry after a person's edit", d, err)
				})
			})
		}
	})
	t.Run("a client attached whose hook did not run", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			l := newLateTurnPane(t)
			l.stageSeenPaste(t, lateTurnMessage, lateTurnCollapsed)
			l.pane.attached = true
			l.pane.draft = ""
			d, err := l.deliver(t, lateTurnMessage, lateTurnOwner, lateTurnCollapsedAgain)
			pastedAgain(t, l, "the retry beside an attached client", d, err)
		})
	})
	t.Run("an attachment hook that is no longer first", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			l := newLateTurnPane(t)
			l.stageSeenPaste(t, lateTurnMessage, lateTurnCollapsed)
			l.pane.draft = ""
			replaced := true
			l.tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
				if replaced && slices.Contains(args, "show-hooks") {
					return args[len(args)-1] + "[0] display-message another-hook", nil
				}
				if slices.Contains(args, "set-hook") {
					replaced = false // the fresh paste installs the hook again
				}
				return l.exec(args)
			}}
			d, err := l.deliver(t, lateTurnMessage, lateTurnOwner, lateTurnCollapsedAgain)
			pastedAgain(t, l, "the retry without a trusted hook", d, err)
		})
	})
	t.Run("a program started again in the same pane", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			l := newLateTurnPane(t)
			l.stageSeenPaste(t, lateTurnMessage, lateTurnCollapsed)
			// The pane keeps its options. The new process has an empty composer
			// and never ran the paste.
			l.startProgram("4343")
			l.pane.draft = ""
			d, err := l.deliver(t, lateTurnMessage, lateTurnOwner, lateTurnCollapsedAgain)
			pastedAgain(t, l, "the retry into a new process", d, err)
		})
	})
	t.Run("a key gc sent for another caller cleared the composer", func(t *testing.T) {
		for _, c := range []struct {
			name string
			send func(p *Provider, session string) error
		}{
			{"an interrupt", func(p *Provider, session string) error { return p.Interrupt(session) }},
			{"a raw key", func(p *Provider, session string) error { return p.SendKeys(session, "C-c") }},
		} {
			t.Run(c.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					l := newLateTurnPane(t)
					l.stageSeenPaste(t, lateTurnMessage, lateTurnCollapsed)
					if err := c.send(&Provider{tm: l.tm}, t.Name()); err != nil {
						t.Fatal(err)
					}
					if l.pane.draft != "" || len(l.pane.submitted) != 0 {
						t.Fatalf("draft=%q submitted=%q; want the key to clear the composer and run nothing", l.pane.draft, l.pane.submitted)
					}
					d, err := l.deliver(t, lateTurnMessage, lateTurnOwner, lateTurnCollapsedAgain)
					pastedAgain(t, l, "the retry after gc's own key", d, err)
				})
			})
		}
	})
	t.Run("a composer that holds other text", func(t *testing.T) {
		for _, id := range []string{lateTurnOwner, "queue-B"} {
			t.Run(map[string]string{lateTurnOwner: "the same delivery retries", "queue-B": "a later delivery arrives"}[id], func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					l := newLateTurnPane(t)
					l.stageSeenPaste(t, lateTurnMessage, lateTurnCollapsed)
					enters := l.pane.enters
					l.startLateTurn(false)
					l.pane.draft = "words that are not gc's"
					message := lateTurnMessage
					if id != lateTurnOwner {
						message = "next nudge"
					}
					d, err := l.deliver(t, message, id, message)
					if !errors.Is(err, ErrNudgeDraftDeferred) || d.Landed() || l.pastes != 1 || l.pane.enters != enters || l.pane.draft != "words that are not gc's" {
						t.Fatalf("a composer that holds other text was touched: delivery=%+v err=%v pastes=%d enters=%d (was %d) draft=%q", d, err, l.pastes, l.pane.enters, enters, l.pane.draft)
					}
				})
			})
		}
	})
	t.Run("the same text from another delivery is pasted", func(t *testing.T) {
		for _, id := range []string{"", "queue-C"} {
			t.Run(map[string]string{"": "a delivery that never retries", "queue-C": "another retry owner"}[id], func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					l := newLateTurnPane(t)
					l.stageSeenPaste(t, "earlier short nudge", "earlier short nudge")
					l.startLateTurn(false)
					d, err := l.deliver(t, "earlier short nudge", id, "earlier short nudge")
					if err != nil || !d.Landed() || d.Submit != runtime.NudgeSubmitConfirmed {
						t.Fatalf("a new delivery of the same text: delivery=%+v err=%v", d, err)
					}
					if l.pastes != 2 || !slices.Equal(l.pane.submitted, []string{"earlier short nudge", "earlier short nudge"}) {
						t.Fatalf("pastes=%d submitted=%q; a new delivery was swallowed as the earlier one", l.pastes, l.pane.submitted)
					}
				})
			})
		}
	})
	t.Run("a paste whose retry owner was released is pasted again", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			l := newLateTurnPane(t)
			l.stageSeenPaste(t, lateTurnMessage, lateTurnCollapsed)
			l.pane.draft = ""
			// The owner ended without a retry; its id is free for a new use.
			l.pane.options[nudgeDraftIdentityOption] = runtime.NudgePayloadDigest(lateTurnMessage) + ":"
			d, err := l.deliver(t, lateTurnMessage, lateTurnOwner, lateTurnCollapsedAgain)
			pastedAgain(t, l, "a delivery with no reservation on the pane", d, err)
		})
	})
}
