package tmux

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gastownhall/gascity/internal/runtime"
)

// A pane short of processor shows a paste in time and takes its Enter late:
// the input line holds the paste through the whole confirm window, the
// delivery is reported not submitted, and the turn starts after gc stopped
// looking. Whichever delivery comes next finds an empty line. The pane's marks
// say the paste was seen there, so the empty line means the turn was taken:
// the message must not be pasted a second time, and its retry must be told
// that it was delivered.

const (
	lateTurnMessage = "one\ntwo\nthree"
	// lateTurnOwner is the delivery whose paste is staged and whose turn starts late.
	lateTurnOwner = "queue-A"
	// lateTurnCollapsed is how the pane shows lateTurnMessage, and
	// lateTurnCollapsedAgain how it would show a second paste of it.
	lateTurnCollapsed      = "[Pasted text #5 +2 lines]"
	lateTurnCollapsedAgain = "[Pasted text #6 +2 lines]"
	// lateTurnNext is another delivery's message, lateTurnNextOwner its retry owner.
	lateTurnNext      = "next nudge"
	lateTurnNextOwner = "queue-B"
)

var lateTurnRenderings = []struct{ name, message, rendering string }{
	{"a collapsed paste", lateTurnMessage, lateTurnCollapsed},
	{"an inline paste", "earlier short nudge", "earlier short nudge"},
}

// lateTurnPane is a recoveryPane that counts its pastes and answers the
// verified clear of the input line.
type lateTurnPane struct {
	session string
	tm      *Tmux
	pane    *recoveryPane
	pastes  int
	// screen, when set, is what the pane shows in place of its input line. A
	// program started in the pane draws a new screen.
	screen string
}

func newLateTurnPane(t *testing.T) *lateTurnPane {
	t.Helper()
	tm, pane := newRecoveryPane(t)
	l := &lateTurnPane{session: t.Name(), tm: tm, pane: pane}
	tm.exec = &fakeExecutor{fn: l.exec}
	return l
}

func (l *lateTurnPane) exec(args []string) (string, error) {
	switch {
	case slices.Contains(args, "send-keys") && args[len(args)-1] == "C-k":
		l.pane.draft = ""
		return "", nil
	case slices.Contains(args, "display-message") && args[len(args)-1] == "#{session_name}|#{session_attached}":
		return l.session + "|0", nil // the clear's probe for an attached client
	}
	line := l.pane.render()
	out, err := l.pane.exec(args)
	if l.screen != "" {
		out = strings.TrimSpace(strings.Replace(out, line, l.screen, 1))
	}
	if slices.Contains(args, "respawn-pane") {
		l.screen = ""
	}
	return strings.ReplaceAll(out, "────", strings.Repeat("─", 40)), err
}

// during runs hook once, around the first tmux command that matches. A hook
// that returns an error fails that command, which then never reaches the pane.
func (l *lateTurnPane) during(matches func(command string) bool, hook func() error) *bool {
	reached := false
	l.tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
		if !reached && matches(strings.Join(args, " ")) {
			reached = true
			if err := hook(); err != nil {
				return "", err
			}
		}
		return l.exec(args)
	}}
	return &reached
}

func (l *lateTurnPane) deliver(t *testing.T, message, id, rendering string) (runtime.NudgeDelivery, error) {
	t.Helper()
	return l.deliverLooking(t, message, id, rendering, nil)
}

// deliverLooking is deliver with the delivery's look for a permission prompt.
func (l *lateTurnPane) deliverLooking(t *testing.T, message, id, rendering string, look func(string) error) (runtime.NudgeDelivery, error) {
	t.Helper()
	d, err := nudgeDeliveryAfterRender(l.tm.deliverNudge(t.Name(), message, id, func(_, text string, _ time.Duration) (int, error) {
		l.pastes++
		l.pane.draft = rendering
		return len(text), nil
	}, look))
	t.Logf("delivery id=%q submit=%q err=%v | pastes=%d enters=%d draft=%q submitted=%q", id, d.Submit, err, l.pastes, l.pane.enters, l.pane.draft, l.pane.submitted)
	return d, err
}

// retry is lateTurnOwner's retry of the collapsed paste.
func (l *lateTurnPane) retry(t *testing.T) (runtime.NudgeDelivery, error) {
	t.Helper()
	return l.deliver(t, lateTurnMessage, lateTurnOwner, lateTurnCollapsedAgain)
}

// deliverNext delivers another message under another retry owner, once the
// turn that ran before it has ended.
func (l *lateTurnPane) deliverNext(t *testing.T) {
	t.Helper()
	l.pane.busy = false
	d, err := l.deliver(t, lateTurnNext, lateTurnNextOwner, lateTurnNext)
	if err != nil || d.Submit != runtime.NudgeSubmitConfirmed {
		t.Fatalf("the later delivery was not submitted: delivery=%+v err=%v", d, err)
	}
	l.pane.busy = false
}

// stageSeenPaste runs lateTurnOwner's real delivery against a pane that shows
// the paste at once and keeps it in the input line through every Enter of the
// confirm window.
func (l *lateTurnPane) stageSeenPaste(t *testing.T, message, rendering string) {
	t.Helper()
	l.pane.loseEnter = true
	d, err := l.deliver(t, message, lateTurnOwner, rendering)
	if err != nil || d.Submit != runtime.NudgeSubmitNotSubmitted {
		t.Fatalf("staging a seen paste: delivery=%+v err=%v", d, err)
	}
	l.wantStaged(t, message, rendering)
}

// stageUnsentPaste runs lateTurnOwner's real delivery against a pane that shows
// a prompt's hooks for longer than the delivery waits: its paste is seen in the
// input line and never gets its Enter.
func (l *lateTurnPane) stageUnsentPaste(t *testing.T) {
	t.Helper()
	l.tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
		out, err := l.exec(args)
		if l.pane.draft != "" && strings.Contains(strings.Join(args, " "), "capture-pane") {
			rule := strings.Repeat("─", 40)
			out = strings.Join([]string{hookPhaseStatus, rule, "❯ " + l.pane.draft, rule, "  ⏵⏵ auto mode on · esc to interrupt"}, "\n")
		}
		return out, err
	}}
	enters := l.pane.enters
	d, err := l.deliver(t, lateTurnMessage, lateTurnOwner, lateTurnCollapsed)
	if err != nil || d.Submit != runtime.NudgeSubmitUnconfirmed || l.pane.enters != enters || l.pane.draft != lateTurnCollapsed {
		t.Fatalf("staging a held submit: delivery=%+v err=%v enters=%d (was %d) draft=%q", d, err, l.pane.enters, enters, l.pane.draft)
	}
	l.tm.exec = &fakeExecutor{fn: l.exec}
}

// wantPastedAgain checks a retry of lateTurnOwner whose message never ran: it
// is pasted and runs once, after what ran before, and no completed receipt says
// that it had run already.
func (l *lateTurnPane) wantPastedAgain(t *testing.T, nextFirst bool) {
	t.Helper()
	want := slices.Clone(l.pane.submitted)
	if nextFirst {
		l.deliverNext(t)
		want = append(want, lateTurnNext)
	}
	d, err := l.retry(t)
	if err != nil || !d.Landed() || !slices.Equal(l.pane.submitted, append(want, lateTurnCollapsedAgain)) {
		t.Fatalf("delivery=%+v err=%v submitted=%q; want the message, which never ran, pasted again and run once", d, err, l.pane.submitted)
	}
	if got := l.pane.options[recoveredNudgeOption(lateTurnOwner)]; got != "" {
		t.Fatalf("a completed receipt was written for a message that had not run: %q", got)
	}
}

// wantStaged checks what every staging leaves: one paste, seen in the input
// line, with its Enter sent and its marks in place.
func (l *lateTurnPane) wantStaged(t *testing.T, message, rendering string) {
	t.Helper()
	if l.pastes != 1 || l.pane.enters == 0 || l.pane.draft != rendering {
		t.Fatalf("staging: pastes=%d enters=%d draft=%q; want one paste, shown, with its Enter sent", l.pastes, l.pane.enters, l.pane.draft)
	}
	parts := strings.Split(l.pane.options[nudgeDraftShapeOption], ":")
	if len(parts) != 5 || parts[4] == "" || l.pane.options[nudgeDraftPayloadOption] != runtime.NudgePayloadDigest(message) {
		t.Fatalf("staging did not leave the marks of a seen paste: %q", l.pane.options)
	}
	l.pane.loseEnter = false
}

// lateTurnStagings are the ways lateTurnOwner's first delivery can end with its
// paste seen in the input line and its Enter sent. Only the first leaves the
// retry receipt that recoveredNudgeStatus reads.
var lateTurnStagings = []struct {
	name    string
	receipt bool
	stage   func(t *testing.T, l *lateTurnPane)
}{
	{"with its retry receipt", true, func(t *testing.T, l *lateTurnPane) {
		l.stageSeenPaste(t, lateTurnMessage, lateTurnCollapsed)
	}},
	{"gc died after its first Enter", false, func(t *testing.T, l *lateTurnPane) {
		l.pane.loseEnter = true
		l.tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
			if l.pane.enters > 0 {
				return "", errors.New("gc is gone: no command of it reaches tmux")
			}
			return l.exec(args)
		}}
		_, _ = l.deliver(t, lateTurnMessage, lateTurnOwner, lateTurnCollapsed)
		l.wantStaged(t, lateTurnMessage, lateTurnCollapsed)
		l.tm = NewTmux() // another gc process takes over
		l.tm.exec = &fakeExecutor{fn: l.exec}
	}},
	{"the paste recovery switch is off", false, func(t *testing.T, l *lateTurnPane) {
		l.tm.cfg.DisableOpaquePasteRecovery = true
		l.stageSeenPaste(t, lateTurnMessage, lateTurnCollapsed)
	}},
	{"the write of its retry receipt failed", false, func(t *testing.T, l *lateTurnPane) {
		reached := l.during(func(command string) bool {
			return strings.Contains(command, "if-shell") && strings.Contains(command, retainedNudgeOption(lateTurnOwner))
		}, func() error { return errors.New("tmux temporarily unavailable") })
		l.stageSeenPaste(t, lateTurnMessage, lateTurnCollapsed)
		if !*reached {
			t.Fatal("staging wrote no retry receipt to fail")
		}
	}},
}

// forEachLateTurnStaging runs one case against every staging, each in virtual time.
func forEachLateTurnStaging(t *testing.T, run func(t *testing.T, l *lateTurnPane, receipt bool)) {
	t.Helper()
	for _, s := range lateTurnStagings {
		t.Run(s.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				l := newLateTurnPane(t)
				s.stage(t, l)
				if got := l.pane.options[retainedNudgeOption(lateTurnOwner)] != ""; got != s.receipt {
					t.Fatalf("staging left a retry receipt: %v, want %v", got, s.receipt)
				}
				run(t, l, s.receipt)
			})
		})
	}
}

// startLateTurn is the starved program catching up: it takes the Enter it was
// sent, the input line empties, and the turn runs.
func (l *lateTurnPane) startLateTurn(busy bool) {
	l.pane.submitted = append(l.pane.submitted, l.pane.draft)
	l.pane.draft, l.pane.busy = "", busy
}

// wantToldDelivered checks a retry of lateTurnOwner whose message already ran:
// told that it was delivered, with nothing pasted and no key sent for it.
func (l *lateTurnPane) wantToldDelivered(t *testing.T, what string, d runtime.NudgeDelivery, err error, pastes, enters int, submitted ...string) {
	t.Helper()
	if l.pastes != pastes || !slices.Equal(l.pane.submitted, submitted) {
		t.Fatalf("%s: pastes=%d (want %d) submitted=%q (want %q); a message that ran was sent again", what, l.pastes, pastes, l.pane.submitted, submitted)
	}
	if err != nil || !d.Landed() || d.UnconfirmedSubmitError(t.Name()) != nil {
		t.Fatalf("%s was not told that the message was delivered: delivery=%+v err=%v", what, d, err)
	}
	if l.pane.enters != enters || l.pane.draft != "" {
		t.Fatalf("%s: enters=%d (was %d) draft=%q; want no key sent", what, l.pane.enters, enters, l.pane.draft)
	}
}

// wantRefusedUntouched checks a delivery whose reading settled nothing: an
// error, with no paste, no key, no completed receipt, and the paste's marks
// kept for the next reading.
func (l *lateTurnPane) wantRefusedUntouched(t *testing.T, what string, d runtime.NudgeDelivery, err error, enters int) {
	t.Helper()
	if err == nil || d.Landed() {
		t.Fatalf("%s was not refused: delivery=%+v err=%v", what, d, err)
	}
	if l.pastes != 1 || l.pane.enters != enters || l.pane.options[nudgeDraftPayloadOption] != runtime.NudgePayloadDigest(lateTurnMessage) || l.pane.options[recoveredNudgeOption(lateTurnOwner)] != "" {
		t.Fatalf("%s: pastes=%d enters=%d (was %d) options=%q; want nothing sent, the paste's mark kept and no completed receipt", what, l.pastes, l.pane.enters, enters, l.pane.options)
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
					d, err := l.deliver(t, r.message, lateTurnOwner, r.rendering)
					l.wantToldDelivered(t, "the retry", d, err, 1, enters, r.rendering)
				})
			})
		}
	}
	t.Run("however the first delivery ended", func(t *testing.T) {
		forEachLateTurnStaging(t, func(t *testing.T, l *lateTurnPane, _ bool) {
			enters := l.pane.enters
			l.startLateTurn(false)
			// The second call is a retry whose first answer was lost.
			for _, attempt := range []string{"the retry", "the retry after a lost answer"} {
				d, err := l.retry(t)
				l.wantToldDelivered(t, attempt, d, err, 1, enters, lateTurnCollapsed)
			}
			// The queue acknowledges the item, and the next message runs once.
			if err := (&Provider{tm: l.tm}).ReleaseNudgeReservation(t.Name(), lateTurnOwner, false); err != nil {
				t.Fatal(err)
			}
			l.deliverNext(t)
			if l.pastes != 2 || !slices.Equal(l.pane.submitted, []string{lateTurnCollapsed, lateTurnNext}) {
				t.Fatalf("pastes=%d submitted=%q; want the next message pasted and run once", l.pastes, l.pane.submitted)
			}
		})
	})
	// The turn can also start while the first delivery still looks for it, or
	// at the read that ends that delivery. Whatever the delivery then reports,
	// the message is pasted once, runs once, and its owner is told so.
	t.Run("whenever the turn starts", func(t *testing.T) {
		for _, switchOff := range []bool{false, true} {
			for _, busy := range []bool{true, false} {
				const step, atClosingRead = 250 * time.Millisecond, 33
				for i := range atClosingRead + 1 {
					after := time.Duration(i) * step
					name := fmt.Sprintf("recovery off=%v, busy=%v, %s after its Enter", switchOff, busy, after)
					if i == atClosingRead {
						name = fmt.Sprintf("recovery off=%v, busy=%v, at the closing read", switchOff, busy)
					}
					t.Run(name, func(t *testing.T) {
						synctest.Test(t, func(t *testing.T) {
							l := newLateTurnPane(t)
							l.tm.cfg.DisableOpaquePasteRecovery = switchOff
							l.pane.loseEnter = true
							var sent time.Time
							l.tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
								command := strings.Join(args, " ")
								due := !sent.IsZero() && time.Since(sent) >= after
								if i == atClosingRead {
									due = !sent.IsZero() && strings.Contains(command, "capture-pane") && !strings.Contains(command, "if-shell")
								}
								if l.pane.loseEnter && due {
									l.pane.loseEnter = false
									l.startLateTurn(busy)
								}
								out, err := l.exec(args)
								if sent.IsZero() && l.pane.enters > 0 {
									sent = time.Now()
								}
								return out, err
							}}
							d, err := l.deliver(t, lateTurnMessage, lateTurnOwner, lateTurnCollapsed)
							l.tm.exec = &fakeExecutor{fn: l.exec}
							if l.pane.loseEnter {
								l.pane.loseEnter = false
								l.startLateTurn(busy)
							}
							if errors.Is(err, ErrNudgeSubmitDeliveredUnobserved) {
								err = nil // told delivered: the queue does not retry it
							}
							if err == nil && d.Submit != runtime.NudgeSubmitOwnershipLost && d.UnconfirmedSubmitError(t.Name()) != nil {
								d, err = l.retry(t)
							}
							l.wantToldDelivered(t, "the owner", d, err, 1, l.pane.enters, lateTurnCollapsed)
						})
					})
				}
			}
		}
	})
	// A batch that lost a member keeps its id and sends its survivors as a
	// shorter text. They ran in the late turn too.
	t.Run("a batch that lost members since", func(t *testing.T) {
		forEachLateTurnStaging(t, func(t *testing.T, l *lateTurnPane, _ bool) {
			enters := l.pane.enters
			l.startLateTurn(false)
			l.tm.cfg.NudgeReservationInvalidated = func(_, id string) (bool, error) { return id == lateTurnOwner, nil }
			d, err := l.deliver(t, "two\nthree", lateTurnOwner, "[Pasted text #6 +1 lines]")
			l.wantToldDelivered(t, "the survivors' retry", d, err, 1, enters, lateTurnCollapsed)
		})
	})
}

func TestNudgeLaterDeliveryAfterLateTurnRunsOnce(t *testing.T) {
	for _, r := range lateTurnRenderings {
		for _, retryFirst := range []bool{true, false} {
			name := r.name + map[bool]string{true: ", the retry comes first", false: ", the later delivery comes first"}[retryFirst]
			t.Run(name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					l := newLateTurnPane(t)
					l.stageSeenPaste(t, r.message, r.rendering)
					l.startLateTurn(false)
					if !retryFirst {
						l.deliverNext(t)
					}
					pastes, enters, submitted := l.pastes, l.pane.enters, slices.Clone(l.pane.submitted)
					d, err := l.deliver(t, r.message, lateTurnOwner, r.rendering)
					l.wantToldDelivered(t, "the retry", d, err, pastes, enters, submitted...)
					if retryFirst {
						l.deliverNext(t)
					}
					if l.pastes != 2 || !slices.Equal(l.pane.submitted, []string{r.rendering, lateTurnNext}) {
						t.Fatalf("pastes=%d submitted=%q; want each message pasted and run once, the first before the later one", l.pastes, l.pane.submitted)
					}
				})
			})
		}
	}
	t.Run("however the first delivery ended", func(t *testing.T) {
		forEachLateTurnStaging(t, func(t *testing.T, l *lateTurnPane, _ bool) {
			l.startLateTurn(false)
			l.deliverNext(t)
			enters := l.pane.enters
			d, err := l.retry(t)
			l.wantToldDelivered(t, "the retry after a later delivery", d, err, 2, enters, lateTurnCollapsed, lateTurnNext)
		})
	})
}

// A reading that is not sure settles nothing. The delivery is refused with
// every mark in place, and the next retry reads the same line.
func TestNudgeLateTurnReadingDefersWhenUnsure(t *testing.T) {
	secondRead := func(command string) bool {
		return strings.Contains(command, "if-shell") && strings.Contains(command, "capture-pane")
	}
	reads := func(option string) func(string) bool {
		return func(command string) bool {
			return strings.Contains(command, "show-options") && strings.HasSuffix(command, option)
		}
	}
	t.Run("a command that fails", func(t *testing.T) {
		for _, c := range []struct {
			name    string
			matches func(command string) bool
			// withReceipt and without say which retry reaches the command.
			withReceipt, without bool
		}{
			{"the completed receipt cannot be read", reads(recoveredNudgeOption(lateTurnOwner)), true, true},
			{"the retry receipt cannot be read", reads(retainedNudgeOption(lateTurnOwner)), true, true},
			{"the input line cannot be read", func(command string) bool { return strings.Contains(command, "capture-pane") }, true, true},
			{"the paste's mark cannot be read", reads(nudgeDraftPayloadOption), true, true},
			{"the paste's rendering cannot be read", reads(nudgeDraftShapeOption), false, true},
			{"the retry owner cannot be read", reads(nudgeDraftIdentityOption), false, true},
			{"the mark of its Enter cannot be read", reads(nudgeDraftSubmitOption), false, true},
			{"the attachment hook cannot be read", func(command string) bool { return strings.Contains(command, "show-hooks") }, true, true},
			{"the input line cannot be read again", secondRead, true, true},
			{"the completed receipt cannot be written", func(command string) bool {
				return strings.Contains(command, "if-shell") && strings.Contains(command, recoveredNudgeOption(lateTurnOwner))
			}, false, true},
		} {
			t.Run(c.name, func(t *testing.T) {
				forEachLateTurnStaging(t, func(t *testing.T, l *lateTurnPane, receipt bool) {
					if (receipt && !c.withReceipt) || (!receipt && !c.without) {
						return
					}
					enters := l.pane.enters
					l.startLateTurn(false)
					reached := l.during(c.matches, func() error { return errors.New("tmux temporarily unavailable") })
					d, err := l.retry(t)
					if !*reached {
						t.Fatal("the failing command was not reached")
					}
					l.wantRefusedUntouched(t, "a retry that could not finish its reading", d, err, enters)
					d, err = l.retry(t)
					l.wantToldDelivered(t, "the next retry", d, err, 1, enters, lateTurnCollapsed)
				})
			})
		}
	})
	// One capture can land inside a redraw and show an empty line while the
	// paste is still there, unsent.
	t.Run("the paste shows again at the second read", func(t *testing.T) {
		for _, by := range []string{"its own retry", "a later delivery"} {
			t.Run(by, func(t *testing.T) {
				forEachLateTurnStaging(t, func(t *testing.T, l *lateTurnPane, _ bool) {
					enters := l.pane.enters
					// The first read lands inside a redraw that lasts 200 ms more.
					l.pane.draft = ""
					var first time.Time
					l.tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
						if strings.Contains(strings.Join(args, " "), "capture-pane") {
							if first.IsZero() {
								first = time.Now()
							} else if time.Since(first) >= 200*time.Millisecond {
								l.pane.draft = lateTurnCollapsed
							}
						}
						return l.exec(args)
					}}
					message, id := lateTurnMessage, lateTurnOwner
					if by == "a later delivery" {
						message, id = lateTurnNext, lateTurnNextOwner
					}
					d, err := l.deliver(t, message, id, message)
					l.wantRefusedUntouched(t, "a delivery that read the line inside a redraw", d, err, enters)
					if l.pane.draft != lateTurnCollapsed || len(l.pane.submitted) != 0 {
						t.Fatalf("draft=%q submitted=%q; want the paste left as it was", l.pane.draft, l.pane.submitted)
					}
				})
			})
		}
	})
	// The retry reads its receipt first and sees the paste. The read before
	// its Enter is the one that lands inside a redraw.
	t.Run("the redraw comes after the retry saw the paste", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			l := newLateTurnPane(t)
			l.stageSeenPaste(t, lateTurnMessage, lateTurnCollapsed)
			enters, captures := l.pane.enters, 0
			l.tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
				if command := strings.Join(args, " "); strings.Contains(command, "capture-pane") {
					captures++
					l.pane.draft = lateTurnCollapsed
					if captures == 2 {
						l.pane.draft = ""
					}
				}
				return l.exec(args)
			}}
			d, err := l.retry(t)
			if captures < 3 {
				t.Fatalf("captures=%d delivery=%+v err=%v; the empty line was taken at its first read", captures, d, err)
			}
			l.wantRefusedUntouched(t, "a retry that read the line inside a redraw", d, err, enters)
			// The next retry finds the paste and sends its Enter, once.
			l.tm.exec = &fakeExecutor{fn: l.exec}
			d, err = l.retry(t)
			if err != nil || d.UnconfirmedSubmitError(t.Name()) != nil || l.pastes != 1 || !slices.Equal(l.pane.submitted, []string{lateTurnCollapsed}) {
				t.Fatalf("the next retry: delivery=%+v err=%v pastes=%d submitted=%q; want the one paste submitted once", d, err, l.pastes, l.pane.submitted)
			}
		})
	})
	// The line can also be emptied for good between those two reads. The retry
	// is refused, and the next one is answered from the marks as they are then.
	t.Run("the line is emptied after the retry saw the paste", func(t *testing.T) {
		for _, c := range []struct {
			name  string
			empty func(t *testing.T, l *lateTurnPane)
			// wantSubmit and wantPastes are the next retry's.
			wantSubmit runtime.NudgeSubmit
			wantPastes int
		}{
			{"by a client that attached and left", func(_ *testing.T, l *lateTurnPane) {
				l.pane.options[nudgeDraftPayloadOption] = ""
				l.pane.draft = ""
			}, runtime.NudgeSubmitOwnershipLost, 1},
			{"by gc, which started the program again", func(t *testing.T, l *lateTurnPane) {
				if err := l.tm.RespawnPane(t.Name(), "agent"); err != nil {
					t.Fatal(err)
				}
			}, runtime.NudgeSubmitConfirmed, 2},
		} {
			t.Run(c.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					l := newLateTurnPane(t)
					l.stageSeenPaste(t, lateTurnMessage, lateTurnCollapsed)
					// The batch lost a member since: its text is shorter than the
					// text the marks name.
					const survivors, rendering = "two\nthree", "[Pasted text #6 +1 lines]"
					reached := l.during(reads(nudgeDraftShapeOption), func() error { c.empty(t, l); return nil })
					d, err := l.deliver(t, survivors, lateTurnOwner, rendering)
					if !*reached || !errors.Is(err, ErrNudgeDraftDeferred) || d.Landed() || l.pastes != 1 {
						t.Fatalf("emptied=%v delivery=%+v err=%v pastes=%d; want the retry refused", *reached, d, err, l.pastes)
					}
					d, err = l.deliver(t, survivors, lateTurnOwner, rendering)
					if err != nil || d.Submit != c.wantSubmit || l.pastes != c.wantPastes {
						t.Fatalf("the next retry: delivery=%+v err=%v pastes=%d; want %s after %d pastes", d, err, l.pastes, c.wantSubmit, c.wantPastes)
					}
				})
			})
		}
	})
	// A permission prompt is drawn in place of the input line, so a read under
	// one says nothing about the paste. The second read has its own look.
	t.Run("a permission prompt comes up before the second read", func(t *testing.T) {
		forEachLateTurnStaging(t, func(t *testing.T, l *lateTurnPane, _ bool) {
			enters := l.pane.enters
			l.startLateTurn(false)
			looks := 0
			reached := l.during(secondRead, func() error { return nil })
			d, err := l.deliverLooking(t, lateTurnMessage, lateTurnOwner, lateTurnCollapsedAgain, func(string) error {
				if looks++; looks == 2 { // the first look comes before the first read
					return runtime.ErrPendingInteraction
				}
				return nil
			})
			if looks != 2 || *reached || !errors.Is(err, runtime.ErrPendingInteraction) {
				t.Fatalf("looks=%d second read=%v err=%v; want the second look's refusal before the second read", looks, *reached, err)
			}
			l.wantRefusedUntouched(t, "a retry that met a permission prompt", d, err, enters)
		})
	})
}

func TestNudgeLateTurnRails(t *testing.T) {
	// The line is empty, and it was not the paste's Enter that emptied it, or
	// the pane cannot show that it was. Such a line never tells the owner that
	// its message was delivered.
	t.Run("an empty line that proves no submit", func(t *testing.T) {
		for _, c := range []struct {
			name string
			// empty takes the paste out of the line without a submit.
			empty func(t *testing.T, l *lateTurnPane)
			// discarded says gc itself saw the paste go: the message is pasted
			// again. Otherwise its Enter may have been taken, so a retry
			// receipt never licenses a second paste: the delivery ends as lost
			// ownership, for a person to look at.
			discarded bool
		}{
			{name: "a client attached since the paste and stays", empty: func(_ *testing.T, l *lateTurnPane) {
				// The attachment hook empties the payload mark before any key
				// of the client arrives. The person then clears the line.
				l.pane.attached = true
				l.pane.options[nudgeDraftPayloadOption] = ""
				l.pane.draft = ""
			}},
			{name: "a client attached since the paste and left", empty: func(_ *testing.T, l *lateTurnPane) {
				l.pane.options[nudgeDraftPayloadOption] = ""
				l.pane.draft = ""
			}},
			{name: "a client attached whose hook did not run", empty: func(_ *testing.T, l *lateTurnPane) {
				l.pane.attached = true
				l.pane.draft = ""
			}},
			{name: "an attachment hook that is no longer first", empty: func(_ *testing.T, l *lateTurnPane) {
				l.pane.draft = ""
				replaced := true
				l.tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
					if replaced && slices.Contains(args, "show-hooks") {
						return args[len(args)-1] + "[0] display-message another-hook", nil
					}
					if slices.Contains(args, "set-hook") {
						replaced = false // a fresh paste installs the hook again
					}
					return l.exec(args)
				}}
			}},
			{name: "gc started the program again in its pane", discarded: true, empty: func(t *testing.T, l *lateTurnPane) {
				if err := l.tm.RespawnPane(t.Name(), "agent"); err != nil {
					t.Fatal(err)
				}
			}},
			{name: "gc's interrupt cleared the line", discarded: true, empty: func(t *testing.T, l *lateTurnPane) {
				if err := (&Provider{tm: l.tm}).Interrupt(t.Name()); err != nil {
					t.Fatal(err)
				}
			}},
			{name: "gc's clear of the input line", discarded: true, empty: func(t *testing.T, l *lateTurnPane) {
				if err := (&Provider{tm: l.tm}).ClearInput(context.Background(), t.Name(), time.Second); err != nil {
					t.Fatal(err)
				}
			}},
		} {
			for _, nextFirst := range []bool{false, true} {
				t.Run(c.name+map[bool]string{false: "", true: ", a later delivery comes first"}[nextFirst], func(t *testing.T) {
					forEachLateTurnStaging(t, func(t *testing.T, l *lateTurnPane, receipt bool) {
						c.empty(t, l)
						if l.pane.draft != "" || len(l.pane.submitted) != 0 {
							t.Fatalf("draft=%q submitted=%q; want the line emptied and nothing run", l.pane.draft, l.pane.submitted)
						}
						pastes := 1
						var submitted []string
						if nextFirst {
							l.deliverNext(t)
							pastes, submitted = 2, []string{lateTurnNext}
						}
						d, err := l.retry(t)
						if receipt && !c.discarded {
							if err != nil || d.Submit != runtime.NudgeSubmitOwnershipLost || l.pastes != pastes || !slices.Equal(l.pane.submitted, submitted) {
								t.Fatalf("delivery=%+v err=%v pastes=%d submitted=%q; want lost ownership and no second paste", d, err, l.pastes, l.pane.submitted)
							}
							return
						}
						if err != nil || !d.Landed() || l.pastes != pastes+1 || !slices.Equal(l.pane.submitted, append(submitted, lateTurnCollapsedAgain)) {
							t.Fatalf("delivery=%+v err=%v pastes=%d submitted=%q; want the message pasted again and run once", d, err, l.pastes, l.pane.submitted)
						}
						if got := l.pane.options[recoveredNudgeOption(lateTurnOwner)]; got != "" {
							t.Fatalf("a completed receipt was written for a message that had not run: %q", got)
						}
					})
				})
			}
		}
	})
	// gc cannot always read the paste it is about to discard. The marks alone
	// must not turn the emptied line into the paste's submit.
	t.Run("gc empties a line it cannot read", func(t *testing.T) {
		const rule = "────"
		menu := "● Bash(make)\n" + rule + "\n Bash command\n\n   make\n\n Do you want to proceed?\n ❯ 1. Yes\n   2. No"
		for _, screen := range []struct{ name, shows string }{
			{"a permission prompt is drawn over it", menu + "\n\n Esc to cancel"},
			{"a permission prompt without its footer", menu},
			{"the composer is unreadable", "Compacting conversation…"},
			{"the pane is blank", " "},
			{"the paste is drawn another way", rule + "\n❯ [Pasted text #5\n  +2 lines]\n" + rule},
		} {
			for _, by := range []struct {
				name string
				// relaunch says the line is empty for certain afterwards, so the
				// paste's retry receipt is void too.
				relaunch bool
				empty    func(t *testing.T, l *lateTurnPane)
			}{
				{"a relaunch", true, func(t *testing.T, l *lateTurnPane) {
					l.screen = screen.shows
					if err := l.tm.RespawnPane(t.Name(), "agent"); err != nil {
						t.Fatal(err)
					}
				}},
				{"an interrupt", false, func(t *testing.T, l *lateTurnPane) {
					l.screen = screen.shows
					if err := (&Provider{tm: l.tm}).Interrupt(t.Name()); err != nil {
						t.Fatal(err)
					}
					l.screen = ""
				}},
				{"a clear of the input line", false, func(t *testing.T, l *lateTurnPane) {
					// The clear acts on a box it could read. The screen changes
					// under its reading of the paste.
					reached := false
					l.tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
						if command := strings.Join(args, " "); !reached && strings.Contains(command, "capture-pane") && strings.Contains(command, nudgeDraftShapeOption) {
							reached, l.screen = true, screen.shows
							defer func() { l.screen = "" }()
						}
						return l.exec(args)
					}}
					if err := (&Provider{tm: l.tm}).ClearInput(context.Background(), t.Name(), time.Second); err != nil || !reached {
						t.Fatalf("clear: err=%v, paste read=%v", err, reached)
					}
					l.tm.exec = &fakeExecutor{fn: l.exec}
				}},
			} {
				for _, nextFirst := range []bool{false, true} {
					t.Run(by.name+", "+screen.name+map[bool]string{false: "", true: ", a later delivery comes first"}[nextFirst], func(t *testing.T) {
						forEachLateTurnStaging(t, func(t *testing.T, l *lateTurnPane, receipt bool) {
							if receipt && !by.relaunch {
								return // the retry receipt stands, as it did before the Enter mark
							}
							by.empty(t, l)
							if l.pane.draft != "" || len(l.pane.submitted) != 0 {
								t.Fatalf("draft=%q submitted=%q; want the line emptied and nothing run", l.pane.draft, l.pane.submitted)
							}
							l.wantPastedAgain(t, nextFirst)
						})
					})
				}
			}
		}
	})
	// The retry's Enter is lost as well, and the line is wrapped another way
	// while that retry looks for it. The receipt still names the first
	// rendering. It goes with the paste, whether gc can read the line or not.
	t.Run("a relaunch beside a receipt of an earlier rendering", func(t *testing.T) {
		for _, screen := range []string{"", "Compacting conversation…"} {
			t.Run(map[bool]string{true: "the line shows the paste", false: "the composer is unreadable"}[screen == ""], func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					const message, wrapped = "earlier short nudge", "earlier short\nnudge"
					l := newLateTurnPane(t)
					l.stageSeenPaste(t, message, message)
					l.pane.loseEnter = true
					enters := l.pane.enters
					l.tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
						if l.pane.enters >= enters+3 && l.pane.draft != "" {
							l.pane.draft = wrapped
						}
						return l.exec(args)
					}}
					if d, err := l.deliver(t, message, lateTurnOwner, message); err != nil || d.Submit != runtime.NudgeSubmitNotSubmitted || l.pane.draft != wrapped {
						t.Fatalf("the first retry: delivery=%+v err=%v draft=%q", d, err, l.pane.draft)
					}
					l.tm.exec = &fakeExecutor{fn: l.exec}
					l.pane.loseEnter = false
					if receipt := l.pane.options[retainedNudgeOption(lateTurnOwner)]; receipt == "" || receipt == l.pane.options[nudgeDraftShapeOption] {
						t.Fatalf("receipt=%q; want one of the first rendering", receipt)
					}
					l.screen = screen
					if err := l.tm.RespawnPane(t.Name(), "agent"); err != nil {
						t.Fatal(err)
					}
					d, err := l.deliver(t, message, lateTurnOwner, message)
					if err != nil || !d.Landed() || !slices.Equal(l.pane.submitted, []string{message}) {
						t.Fatalf("delivery=%+v err=%v submitted=%q; want the message, which never ran, pasted again and run once", d, err, l.pane.submitted)
					}
				})
			})
		}
	})
	// An interrupt can answer the prompt and leave the line as it was. The
	// paste is still its owner's: the retry sends its Enter and pastes nothing.
	t.Run("an interrupt keeps a line it cannot read", func(t *testing.T) {
		forEachLateTurnStaging(t, func(t *testing.T, l *lateTurnPane, _ bool) {
			if l.tm.cfg.DisableOpaquePasteRecovery {
				return // this retry holds a collapsed paste, whatever its marks
			}
			l.pane.busy, l.pane.keepOnInterrupt = true, true
			l.screen = " Do you want to proceed?\n ❯ 1. Yes\n   2. No\n\n Esc to cancel"
			if err := (&Provider{tm: l.tm}).Interrupt(t.Name()); err != nil {
				t.Fatal(err)
			}
			l.screen = ""
			d, err := l.retry(t)
			if err != nil || !d.Landed() || l.pastes != 1 || !slices.Equal(l.pane.submitted, []string{lateTurnCollapsed}) {
				t.Fatalf("delivery=%+v err=%v pastes=%d submitted=%q; want the one paste submitted once", d, err, l.pastes, l.pane.submitted)
			}
		})
	})
	// A newer paste can arrive between the interrupt's reading and its write.
	// The interrupt has nothing to say about that paste's Enter.
	t.Run("an interrupt leaves a newer paste's mark", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			l := newLateTurnPane(t)
			l.stageSeenPaste(t, lateTurnMessage, lateTurnCollapsed)
			mark := l.pane.options[nudgeDraftSubmitOption]
			l.screen = "Compacting conversation…"
			reached := l.during(func(command string) bool {
				return strings.Contains(command, "if-shell") && strings.Contains(command, nudgeDraftSubmitOption)
			}, func() error { l.pane.options[nudgeDraftGenerationOption] = "newer"; return nil })
			if err := (&Provider{tm: l.tm}).Interrupt(t.Name()); err != nil || !*reached {
				t.Fatalf("interrupt: err=%v, mark written=%v", err, *reached)
			}
			if got := l.pane.options[nudgeDraftSubmitOption]; mark == "" || got != mark {
				t.Fatalf("the newer paste's mark became %q, want %q", got, mark)
			}
		})
	})
	// A line that shows only Claude's grey suggestion is an empty line: the
	// turn was taken, and a relaunch does not take that back.
	t.Run("a relaunch after the turn, beside a suggestion", func(t *testing.T) {
		forEachLateTurnStaging(t, func(t *testing.T, l *lateTurnPane, _ bool) {
			enters := l.pane.enters
			l.startLateTurn(false)
			l.pane.hint = "\x1b[2mTry \"fix the failing test\"\x1b[0m"
			if err := l.tm.RespawnPane(t.Name(), "agent"); err != nil {
				t.Fatal(err)
			}
			d, err := l.retry(t)
			l.wantToldDelivered(t, "the retry", d, err, 1, enters, lateTurnCollapsed)
		})
	})
	// gc's interrupt can discard the paste while its delivery still looks for
	// the turn. The emptied line is not that delivery's submit.
	t.Run("an interrupt inside the confirm window", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			l := newLateTurnPane(t)
			l.pane.loseEnter = true
			interrupted := false
			l.tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
				out, err := l.exec(args)
				if !interrupted && l.pane.enters > 0 {
					interrupted = true
					if err := (&Provider{tm: l.tm}).Interrupt(t.Name()); err != nil {
						t.Fatal(err)
					}
				}
				return out, err
			}}
			d, err := l.deliver(t, lateTurnMessage, lateTurnOwner, lateTurnCollapsed)
			if !interrupted || len(l.pane.submitted) != 0 {
				t.Fatalf("interrupted=%v submitted=%q; want the paste discarded unsent", interrupted, l.pane.submitted)
			}
			if (err == nil || errors.Is(err, ErrNudgeSubmitDeliveredUnobserved)) && d.UnconfirmedSubmitError(t.Name()) == nil {
				t.Fatalf("a paste an interrupt discarded was reported as delivered: delivery=%+v err=%v", d, err)
			}
		})
	})
	t.Run("a line that holds other text", func(t *testing.T) {
		for _, id := range []string{lateTurnOwner, lateTurnNextOwner} {
			t.Run(map[string]string{lateTurnOwner: "the same delivery retries", lateTurnNextOwner: "a later delivery arrives"}[id], func(t *testing.T) {
				forEachLateTurnStaging(t, func(t *testing.T, l *lateTurnPane, _ bool) {
					enters := l.pane.enters
					l.startLateTurn(false)
					l.pane.draft = "words that are not gc's"
					message := lateTurnMessage
					if id != lateTurnOwner {
						message = lateTurnNext
					}
					d, err := l.deliver(t, message, id, message)
					if (err == nil && d.UnconfirmedSubmitError(t.Name()) == nil) || l.pastes != 1 || l.pane.enters != enters || l.pane.draft != "words that are not gc's" {
						t.Fatalf("a line that holds other text was touched: delivery=%+v err=%v pastes=%d enters=%d (was %d) draft=%q", d, err, l.pastes, l.pane.enters, enters, l.pane.draft)
					}
				})
			})
		}
	})
	t.Run("the same text from another delivery is pasted", func(t *testing.T) {
		for _, id := range []string{"", "queue-C"} {
			t.Run(map[string]string{"": "a delivery that never retries", "queue-C": "another retry owner"}[id], func(t *testing.T) {
				forEachLateTurnStaging(t, func(t *testing.T, l *lateTurnPane, _ bool) {
					l.startLateTurn(false)
					d, err := l.deliver(t, lateTurnMessage, id, lateTurnCollapsedAgain)
					if err != nil || d.Submit != runtime.NudgeSubmitConfirmed || l.pastes != 2 || !slices.Equal(l.pane.submitted, []string{lateTurnCollapsed, lateTurnCollapsedAgain}) {
						t.Fatalf("delivery=%+v err=%v pastes=%d submitted=%q; a new delivery was swallowed as the earlier one", d, err, l.pastes, l.pane.submitted)
					}
				})
			})
		}
	})
	t.Run("a paste whose retry owner was released is pasted again", func(t *testing.T) {
		forEachLateTurnStaging(t, func(t *testing.T, l *lateTurnPane, _ bool) {
			l.pane.draft = ""
			// The owner ended without a retry; its id is free for a new use.
			if err := (&Provider{tm: l.tm}).ReleaseNudgeReservation(t.Name(), lateTurnOwner, false); err != nil {
				t.Fatal(err)
			}
			d, err := l.retry(t)
			if err != nil || !d.Landed() || l.pastes != 2 || !slices.Equal(l.pane.submitted, []string{lateTurnCollapsedAgain}) {
				t.Fatalf("delivery=%+v err=%v pastes=%d submitted=%q; want a new use of the id pasted", d, err, l.pastes, l.pane.submitted)
			}
		})
	})
	// A prompt's hooks can run for longer than a delivery waits, so its paste is
	// seen and never gets its Enter. A line that empties then has submitted
	// nothing, also when the same text ran before under another delivery.
	t.Run("a seen paste that never got its Enter is pasted again", func(t *testing.T) {
		for _, ranBefore := range []bool{false, true} {
			for _, nextFirst := range []bool{false, true} {
				name := map[bool]string{false: "a new text", true: "a text that ran before"}[ranBefore] +
					map[bool]string{false: "", true: ", a later delivery comes first"}[nextFirst]
				t.Run(name, func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						l := newLateTurnPane(t)
						if ranBefore {
							if d, err := l.deliver(t, lateTurnMessage, "queue-0", lateTurnCollapsed); err != nil || d.Submit != runtime.NudgeSubmitConfirmed {
								t.Fatalf("the earlier delivery: delivery=%+v err=%v", d, err)
							}
							l.pane.busy = false
						}
						l.stageUnsentPaste(t)
						l.pane.draft = "" // the program cleared its own input
						l.wantPastedAgain(t, nextFirst)
					})
				})
			}
		}
	})
	// The paste is in the line without its Enter, and the retry's Enter is
	// refused: a client attached whose hook did not run. That client clears
	// the line and leaves. The refused key is no Enter that was sent.
	t.Run("a paste whose Enter was refused is pasted again", func(t *testing.T) {
		for _, nextFirst := range []bool{false, true} {
			t.Run(map[bool]string{false: "its own retry", true: "a later delivery comes first"}[nextFirst], func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					l := newLateTurnPane(t)
					l.stageUnsentPaste(t)
					enters := l.pane.enters
					reached := l.during(func(command string) bool {
						return strings.Contains(command, "send-keys") && strings.Contains(command, " Enter")
					}, func() error { l.pane.attached = true; return nil })
					d, err := l.retry(t)
					if !*reached || err != nil || d.Submit != runtime.NudgeSubmitOwnershipLost || l.pane.enters != enters || l.pane.draft != lateTurnCollapsed {
						t.Fatalf("refused=%v delivery=%+v err=%v enters=%d (was %d) draft=%q; want the Enter refused and the paste left in the line", *reached, d, err, l.pane.enters, enters, l.pane.draft)
					}
					if got := l.pane.options[nudgeDraftSubmitOption]; got != "" {
						t.Errorf("the paste is marked as submitted (%q) by a key that was refused", got)
					}
					l.pane.draft, l.pane.attached = "", false
					l.wantPastedAgain(t, nextFirst)
				})
			})
		}
	})
	// An idle Codex gets Escape and then Enter, a working one Enter alone
	// (submitKeysNow). Either way the mark goes out with the Enter, in the same
	// tmux command, and never with the Escape, which submits nothing.
	t.Run("Codex's Enter carries the mark", func(t *testing.T) {
		const message, marked = "one more thing", "Enter with the mark"
		for _, c := range []struct {
			name string
			turn codexTurn
			want []string
		}{
			{"idle", codexIdle, []string{"Escape", marked}},
			{"a turn on screen", codexTurnOnScreen, []string{marked}},
			{"a turn in the title only", codexTurnInTitle, []string{marked}},
		} {
			t.Run(c.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					tm, pane := newCodexPane(t)
					pane.turn = c.turn
					var sent []string
					tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
						if i := slices.Index(args, "if-shell"); i >= 0 && strings.HasPrefix(args[i+5], "send-keys ") {
							command, mark, _ := strings.Cut(args[i+5], " ; ")
							key := command[strings.LastIndexByte(command, ' ')+1:]
							if strings.HasSuffix(mark, " "+nudgeDraftSubmitOption+" "+runtime.NudgePayloadDigest(message)) {
								key += " with the mark"
							}
							sent = append(sent, key)
						}
						return pane.exec(args)
					}}
					d, err := tm.nudgeSessionDeliveryWith(t.Name(), message, pane.paste(""))
					if err != nil || !slices.Equal(pane.submitted, []string{message}) {
						t.Errorf("delivery=%+v err=%v submitted=%q; want the message run once", d, err, pane.submitted)
					}
					if !slices.Equal(sent, c.want) {
						t.Errorf("submit keys = %q, want %q", sent, c.want)
					}
				})
			})
		}
	})
	// A delivery that ended unresolved stopped its replay for good
	// (unresolvedNudgePayload). A later delivery does not overrule it.
	t.Run("an unresolved delivery stays unresolved", func(t *testing.T) {
		forEachLateTurnStaging(t, func(t *testing.T, l *lateTurnPane, _ bool) {
			l.startLateTurn(false)
			unresolved := unresolvedNudgePayload(runtime.NudgePayloadDigest(lateTurnMessage))
			l.pane.options[recoveredNudgeOption(lateTurnOwner)] = unresolved
			l.deliverNext(t)
			if got := l.pane.options[recoveredNudgeOption(lateTurnOwner)]; got != unresolved {
				t.Fatalf("the unresolved mark became %q", got)
			}
		})
	})
}
