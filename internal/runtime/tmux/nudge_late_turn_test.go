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
)

var lateTurnRenderings = []struct{ name, message, rendering string }{
	{"a collapsed paste", lateTurnMessage, "[Pasted text #5 +2 lines]"},
	{"an inline paste", "earlier short nudge", "earlier short nudge"},
}

// lateTurnPane counts the pastes written to a recoveryPane.
type lateTurnPane struct {
	tm     *Tmux
	pane   *recoveryPane
	pastes int
}

func newLateTurnPane(t *testing.T) *lateTurnPane {
	t.Helper()
	tm, pane := newRecoveryPane(t)
	return &lateTurnPane{tm: tm, pane: pane}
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
	if err != nil || !d.Landed() || d.Submit != runtime.NudgeSubmitUnconfirmed {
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
					for attempt := 1; attempt <= 2; attempt++ {
						d, err := l.deliver(t, r.message, lateTurnOwner, r.rendering)
						if err != nil || !d.Landed() || d.Submit != runtime.NudgeSubmitConfirmed {
							t.Fatalf("retry %d was not reported as submitted: delivery=%+v err=%v", attempt, d, err)
						}
						if l.pastes != 1 || l.pane.enters != enters || l.pane.draft != "" || !slices.Equal(l.pane.submitted, []string{r.rendering}) {
							t.Fatalf("retry %d: pastes=%d enters=%d (was %d) draft=%q submitted=%q; want the one paste, run once, and no key sent", attempt, l.pastes, l.pane.enters, enters, l.pane.draft, l.pane.submitted)
						}
					}
				})
			})
		}
	}
}

// A receipt that cannot be written proves nothing yet. The retry is deferred
// with every mark in place, and the next retry reads the same composer.
func TestNudgeRetryAfterLateTurnWaitsForItsReceipt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLateTurnPane(t)
		l.stageSeenPaste(t, lateTurnMessage, "[Pasted text #5 +2 lines]")
		enters := l.pane.enters
		l.startLateTurn(false)
		failed := false
		l.tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
			if !failed && slices.Contains(args, "if-shell") && strings.Contains(strings.Join(args, " "), recoveredNudgeOption(lateTurnOwner)) {
				failed = true
				return "", errors.New("tmux temporarily unavailable")
			}
			return l.pane.exec(args)
		}}
		d, err := l.deliver(t, lateTurnMessage, lateTurnOwner, "[Pasted text #6 +2 lines]")
		if !failed || !errors.Is(err, ErrNudgeDraftDeferred) || d.Landed() {
			t.Fatalf("a retry whose receipt was not written: failed=%v delivery=%+v err=%v", failed, d, err)
		}
		if l.pastes != 1 || l.pane.enters != enters || l.pane.options[nudgeDraftPayloadOption] != runtime.NudgePayloadDigest(lateTurnMessage) {
			t.Fatalf("pastes=%d enters=%d (was %d) mark=%q; want nothing sent and the paste's mark kept", l.pastes, l.pane.enters, enters, l.pane.options[nudgeDraftPayloadOption])
		}
		d, err = l.deliver(t, lateTurnMessage, lateTurnOwner, "[Pasted text #6 +2 lines]")
		if err != nil || !d.Landed() || d.Submit != runtime.NudgeSubmitConfirmed || l.pastes != 1 || l.pane.enters != enters {
			t.Fatalf("the next retry: delivery=%+v err=%v pastes=%d enters=%d (was %d)", d, err, l.pastes, l.pane.enters, enters)
		}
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
	t.Run("a client attached since the paste", func(t *testing.T) {
		for _, attached := range []bool{true, false} {
			t.Run(map[bool]string{true: "and stays", false: "and left"}[attached], func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					l := newLateTurnPane(t)
					l.stageSeenPaste(t, lateTurnMessage, "[Pasted text #5 +2 lines]")
					// The attachment hook empties the payload mark before any key
					// of the client arrives. The person then clears the composer.
					l.pane.attached = attached
					l.pane.options[nudgeDraftPayloadOption] = ""
					l.pane.draft = ""
					d, err := l.deliver(t, lateTurnMessage, lateTurnOwner, "[Pasted text #6 +2 lines]")
					if err != nil || !d.Landed() {
						t.Fatalf("the retry after a person's edit: delivery=%+v err=%v", d, err)
					}
					if l.pastes != 2 || !slices.Equal(l.pane.submitted, []string{"[Pasted text #6 +2 lines]"}) {
						t.Fatalf("pastes=%d submitted=%q; an empty composer a person could have emptied was read as submitted", l.pastes, l.pane.submitted)
					}
				})
			})
		}
	})
	t.Run("a composer that holds other text", func(t *testing.T) {
		for _, id := range []string{lateTurnOwner, "queue-B"} {
			t.Run(map[string]string{lateTurnOwner: "the same delivery retries", "queue-B": "a later delivery arrives"}[id], func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					l := newLateTurnPane(t)
					l.stageSeenPaste(t, lateTurnMessage, "[Pasted text #5 +2 lines]")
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
	t.Run("a withdrawn owner is not answered from its marks", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			l := newLateTurnPane(t)
			l.stageSeenPaste(t, lateTurnMessage, "[Pasted text #5 +2 lines]")
			enters := l.pane.enters
			l.startLateTurn(false)
			l.tm.cfg.NudgeReservationInvalidated = func(_, id string) (bool, error) { return id == lateTurnOwner, nil }
			d, err := l.deliver(t, lateTurnMessage, lateTurnOwner, "[Pasted text #6 +2 lines]")
			if !errors.Is(err, ErrNudgeDraftDeferred) || d.Landed() || l.pastes != 1 || l.pane.enters != enters {
				t.Fatalf("a withdrawn delivery: delivery=%+v err=%v pastes=%d enters=%d (was %d)", d, err, l.pastes, l.pane.enters, enters)
			}
			if receipt := l.pane.options[recoveredNudgeOption(lateTurnOwner)]; receipt != "" {
				t.Fatalf("a withdrawn delivery was given a receipt: %q", receipt)
			}
		})
	})
	t.Run("a paste whose retry owner was released is pasted again", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			l := newLateTurnPane(t)
			l.stageSeenPaste(t, "earlier short nudge", "earlier short nudge")
			l.startLateTurn(false)
			// The owner ended without a retry; its id is free for a new use.
			l.pane.options[nudgeDraftIdentityOption] = runtime.NudgePayloadDigest("earlier short nudge") + ":"
			d, err := l.deliver(t, "earlier short nudge", lateTurnOwner, "earlier short nudge")
			if err != nil || !d.Landed() || l.pastes != 2 {
				t.Fatalf("a delivery with no reservation on the pane: delivery=%+v err=%v pastes=%d", d, err, l.pastes)
			}
		})
	})
}
