package tmux

import (
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gastownhall/gascity/internal/runtime"
)

// Two gc processes find the same pane idle. The second waits for the first one's
// delivery, and by then its own nudge can have become pointless.
func TestNudgeAsksWhetherItIsStillDueUnderTheLock(t *testing.T) {
	const message = "one\ntwo\nthree"
	errPointless := errors.New("no longer due")

	t.Run("it is asked when the other delivery is over, and nothing is typed", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, h := newHookPhasePane(t)
			if !acquireNudgeLock(t.Name(), time.Second) {
				t.Fatal("setup: the lock is taken")
			}
			told := false // by the prompt that the other delivery started
			go func() {
				<-time.After(3 * time.Second)
				told = true
				releaseNudgeLock(t.Name())
			}()
			d, err := tm.nudgeSessionDeliveryIfDue(t.Name(), message, "owner", h.paste(nil), func() error {
				if told {
					return errPointless
				}
				return nil
			})
			if !errors.Is(err, errPointless) || errors.Is(err, ErrNudgeDraftDeferred) || d.Landed() || d.Held != nil {
				t.Fatalf("delivery=%+v err=%v, want the check's own refusal and nothing landed or held", d, err)
			}
			if h.pastes != 0 || h.enters != 0 || h.options[nudgeDraftPayloadOption] != "" {
				t.Fatalf("pastes=%d Enters=%d marks=%v, want a pane that was not touched", h.pastes, h.enters, h.options)
			}
			// The pane is free for the next one.
			if d, err := tm.nudgeSessionDeliveryGuarded(t.Name(), "next", "", h.paste(nil)); err != nil || !d.Landed() || !slices.Equal(h.submitted, []string{"next"}) {
				t.Fatalf("the next nudge: delivery=%+v err=%v submitted=%q", d, err, h.submitted)
			}
		})
	})
	t.Run("one that is due goes out", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, h := newHookPhasePane(t)
			asked := 0
			d, err := tm.nudgeSessionDeliveryIfDue(t.Name(), message, "owner", h.paste(nil), func() error { asked++; return nil })
			if err != nil || !d.Landed() || asked != 1 || !slices.Equal(h.submitted, []string{message}) {
				t.Fatalf("delivery=%+v err=%v asked=%d submitted=%q", d, err, asked, h.submitted)
			}
		})
	})
	// While the hooks run they may not have told all they know yet.
	t.Run("running prompt hooks defer it unasked", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, h := newHookPhasePane(t)
			h.busy, h.hookUntil = true, time.Now().Add(time.Hour)
			d, err := tm.nudgeSessionDeliveryIfDue(t.Name(), message, "owner", h.paste(nil), func() error {
				t.Error("asked while the prompt's hooks run")
				return nil
			})
			requirePlainHookPhaseDeferral(t, d, err)
		})
	})
	// Refusing here would leave the text standing in the input line.
	t.Run("a text that is already in the input line is sent unasked", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, h := newHookPhasePane(t)
			h.busy = true
			if _, err := tm.deliverNudge(t.Name(), message, "", h.paste(func() { h.hookUntil = time.Now().Add(time.Hour) }), nil); !errors.Is(err, errNudgeAwaitingRender) {
				t.Fatalf("setup: err=%v, want a paste whose submit is held", err)
			}
			h.hookUntil = time.Now()
			d, err := tm.nudgeSessionDeliveryIfDue(t.Name(), message, "", h.paste(nil), func() error { return errPointless })
			if err != nil || !d.Landed() || h.pastes != 1 || !slices.Equal(h.submitted, []string{message}) {
				t.Fatalf("delivery=%+v err=%v pastes=%d submitted=%q, want the one paste submitted", d, err, h.pastes, h.submitted)
			}
		})
	})
}

// The question travels with the content, from the caller's context to the pane.
func TestNudgeNowAsksTheCallersQuestionUnderTheLock(t *testing.T) {
	errPointless := errors.New("no longer due")
	tm, h := newHookPhasePane(t)
	provider := &Provider{tm: tm}
	ctx := runtime.WithNudgeStillDue(t.Context(), func() error { return errPointless })
	d, err := provider.NudgeNowDelivered(t.Name(), runtime.NudgeContent(ctx, "hello"))
	if !errors.Is(err, errPointless) || !errors.Is(err, runtime.ErrNudgeNotDue) || d.Landed() || h.enters != 0 || h.draft != "" {
		t.Fatalf("delivery=%+v err=%v Enters=%d draft=%q, want the caller's answer and an untouched pane", d, err, h.enters, h.draft)
	}
}
