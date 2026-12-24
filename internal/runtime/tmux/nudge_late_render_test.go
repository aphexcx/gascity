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

// A Claude pane that shows a paste only after the wait for it has run out
// (a starved terminal program) is left with that paste in its composer and
// no Enter: waitForNudgeDraftRendering gives up, no submit is sent, and the
// shape mark keeps an empty rendering field. These tests state what must
// happen next. The paste is gc's own and gc must be able to submit it.
//
// The four "rail" cases are refused today and must stay refused: they are
// the cases where the composer is not provably this one paste.

const (
	lateRenderMessage     = "one\ntwo\nthree"
	lateRenderPlaceholder = "[Pasted text #14 +2 lines]"
)

// stageUnseenPaste runs one real delivery against a pane that shows nothing
// for the whole rendering wait, then lets the paste appear. It returns the
// number of pastes written so far.
func stageUnseenPaste(t *testing.T, tm *Tmux, p *recoveryPane, id string, pastes *int) {
	t.Helper()
	d, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), lateRenderMessage, id, func(_, text string, _ time.Duration) (int, error) {
		*pastes++
		return len(text), nil // written to the pane; the composer does not show it yet
	})
	if err != nil || !d.Landed() || d.Submit != runtime.NudgeSubmitUnconfirmed {
		t.Fatalf("staging an unseen paste: delivery=%+v err=%v", d, err)
	}
	if p.enters != 0 {
		t.Fatalf("staging sent %d Enter(s) at a paste that was never seen", p.enters)
	}
	parts := strings.Split(p.options[nudgeDraftShapeOption], ":")
	if len(parts) != 5 || parts[4] != "" {
		t.Fatalf("staging recorded a rendering it never saw: %q", p.options[nudgeDraftShapeOption])
	}
	if p.options[nudgeDraftPayloadOption] != runtime.NudgePayloadDigest(lateRenderMessage) {
		t.Fatalf("staging did not keep the paste's confirmed mark: %q", p.options[nudgeDraftPayloadOption])
	}
	p.draft = lateRenderPlaceholder // the paste shows now, after gc stopped looking
	p.agePaste(t, time.Minute)
}

func TestNudgeSubmitsItsOwnLateRenderedPaste(t *testing.T) {
	t.Run("the same delivery retries", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, p := newRecoveryPane(t)
			pastes := 0
			stageUnseenPaste(t, tm, p, "queue-A", &pastes)
			d, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), lateRenderMessage, "queue-A", func(_, text string, _ time.Duration) (int, error) {
				pastes++
				return len(text), nil
			})
			if err != nil || !d.Landed() || d.Submit != runtime.NudgeSubmitConfirmed {
				t.Fatalf("the retry could not submit its own late paste: delivery=%+v err=%v", d, err)
			}
			if pastes != 1 || p.enters != 1 || p.draft != "" || !slices.Equal(p.submitted, []string{lateRenderPlaceholder}) {
				t.Fatalf("pastes=%d enters=%d draft=%q submitted=%q; want the one paste submitted once", pastes, p.enters, p.draft, p.submitted)
			}
		})
	})
	t.Run("a later delivery arrives", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, p := newRecoveryPane(t)
			pastes := 0
			stageUnseenPaste(t, tm, p, "", &pastes)
			d, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), "next nudge", "", p.paste(""))
			if err != nil || !d.Landed() {
				t.Fatalf("a later delivery stayed held behind gc's own late paste: delivery=%+v err=%v", d, err)
			}
			if !slices.Equal(p.submitted, []string{lateRenderPlaceholder, "next nudge"}) {
				t.Fatalf("submitted=%q; want the late paste, then the later delivery", p.submitted)
			}
		})
	})
}

func TestNudgeLateRenderRails(t *testing.T) {
	for _, rail := range []struct {
		name  string
		alter func(p *recoveryPane)
	}{
		{"another line count", func(p *recoveryPane) { p.draft = "[Pasted text #14 +7 lines]" }},
		{"two placeholders", func(p *recoveryPane) { p.draft = lateRenderPlaceholder + "[Pasted text #15 +2 lines]" }},
		{"text typed beside it", func(p *recoveryPane) { p.draft = lateRenderPlaceholder + " and a word" }},
		{"a client attached since the paste", func(p *recoveryPane) {
			// The attachment hook empties the payload mark before any key of the client arrives.
			p.attached = true
			p.options[nudgeDraftPayloadOption] = ""
		}},
	} {
		for _, same := range []bool{true, false} {
			name := rail.name + map[bool]string{true: ", the same delivery retries", false: ", a later delivery arrives"}[same]
			t.Run(name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					tm, p := newRecoveryPane(t)
					pastes := 0
					stageUnseenPaste(t, tm, p, "", &pastes)
					rail.alter(p)
					message := "next nudge"
					if same {
						message = lateRenderMessage
					}
					d, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), message, "", func(_, text string, _ time.Duration) (int, error) {
						pastes++
						return len(text), nil
					})
					if !errors.Is(err, ErrNudgeDraftDeferred) || d.Landed() || p.enters != 0 || pastes != 1 {
						t.Fatalf("a composer that is not provably the one late paste was touched: delivery=%+v err=%v enters=%d pastes=%d", d, err, p.enters, pastes)
					}
				})
			})
		}
	}
}
