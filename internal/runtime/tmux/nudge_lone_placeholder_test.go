package tmux

import (
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gastownhall/gascity/internal/runtime"
)

// Claude Code shows a multi-line paste as one placeholder with a line count.
// The count is Claude Code's, not the nudge's: when the two differ, a lone
// placeholder in a line the nudge read as empty, pasted under an intact
// ownership mark with no client attached, is still the nudge's own paste.
func TestNudgeSubmitsItsOwnLonePlaceholderWhateverItsLineCount(t *testing.T) {
	const message = "one\ntwo\nthree"
	const placeholder = "[Pasted text #1 +7 lines]" // the nudge would count +2

	t.Run("idle pane", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, p := newRecoveryPane(t)
			d, err := tm.nudgeSessionDeliveryWith(t.Name(), message, p.paste(placeholder))
			if err != nil || d.Submit != runtime.NudgeSubmitConfirmed || p.enters != 1 || !slices.Equal(p.submitted, []string{placeholder}) {
				t.Fatalf("delivery=%+v err=%v Enters=%d submitted=%q", d, err, p.enters, p.submitted)
			}
		})
	})
	t.Run("running turn", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, p := newRecoveryPane(t)
			p.busy = true
			d, err := tm.nudgeSessionDeliveryWith(t.Name(), message, p.paste(placeholder))
			if err != nil || d.Submit != runtime.NudgeSubmitUnverified || p.enters != 1 || !slices.Equal(p.submitted, []string{placeholder}) {
				t.Fatalf("delivery=%+v err=%v Enters=%d submitted=%q", d, err, p.enters, p.submitted)
			}
		})
	})
	t.Run("a retry resumes it with a submit and never a second paste", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, p := newRecoveryPane(t)
			p.loseEnter = true
			d, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), message, "owner", p.paste(placeholder))
			if err != nil || d.Submit != runtime.NudgeSubmitNotSubmitted || p.enters != submitEnterMaxSends+1 || p.draft != placeholder {
				t.Fatalf("lost Enter: delivery=%+v err=%v Enters=%d draft=%q", d, err, p.enters, p.draft)
			}
			p.loseEnter = false
			d, err = tm.nudgeSessionDeliveryWithIdentity(t.Name(), message, "owner", func(string, string, time.Duration) (int, error) {
				t.Fatal("the retry pasted the message a second time")
				return 0, nil
			})
			if (err != nil && !errors.Is(err, ErrNudgeSubmitDeliveredUnobserved)) || d.Submit != runtime.NudgeSubmitConfirmed || !slices.Equal(p.submitted, []string{placeholder}) {
				t.Fatalf("retry: delivery=%+v err=%v submitted=%q", d, err, p.submitted)
			}
		})
	})
}

// Each of the three conditions is necessary. Where one does not hold, the
// nudge sends no submit for a rendering it cannot match to its payload.
func TestNudgeLonePlaceholderNeedsEveryCondition(t *testing.T) {
	const message = "one\ntwo\nthree"
	const placeholder = "[Pasted text #1 +7 lines]"

	t.Run("the line was not read as empty before the paste", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, p := newRecoveryPane(t)
			p.draft = "a person's unfinished words"
			pastes := 0
			d, err := tm.nudgeSessionDeliveryWith(t.Name(), message, func(_, text string, _ time.Duration) (int, error) {
				pastes++
				return len(text), nil
			})
			if !errors.Is(err, ErrNudgeDraftDeferred) || d.Landed() || pastes != 0 || p.enters != 0 {
				t.Fatalf("delivery=%+v err=%v pastes=%d Enters=%d", d, err, pastes, p.enters)
			}
		})
	})
	t.Run("a client is attached", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, p := newRecoveryPane(t)
			p.attached = true
			d, err := tm.nudgeSessionDeliveryWith(t.Name(), message, p.paste(placeholder))
			if err != nil || d.Submit != runtime.NudgeSubmitNotSubmitted || p.enters != 0 || p.draft != placeholder {
				t.Fatalf("delivery=%+v err=%v Enters=%d draft=%q", d, err, p.enters, p.draft)
			}
		})
	})
	t.Run("a client attaches while the paste renders", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, p := newRecoveryPane(t)
			d, err := tm.nudgeSessionDeliveryWith(t.Name(), message, func(_, text string, _ time.Duration) (int, error) {
				p.draft = placeholder
				// The attachment hook clears the mark, as tmux runs it.
				p.attached = true
				p.options[nudgeDraftPayloadOption] = ""
				return len(text), nil
			})
			if err != nil || d.Submit != runtime.NudgeSubmitOwnershipLost || p.enters != 0 || p.draft != placeholder {
				t.Fatalf("delivery=%+v err=%v Enters=%d draft=%q", d, err, p.enters, p.draft)
			}
		})
	})
	t.Run("the ownership mark is another paste's", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, p := newRecoveryPane(t)
			d, err := tm.nudgeSessionDeliveryWith(t.Name(), message, func(_, text string, _ time.Duration) (int, error) {
				p.draft = placeholder
				p.options[nudgeDraftPayloadOption] = runtime.NudgePayloadDigest("another process's payload")
				return len(text), nil
			})
			if err != nil || d.Submit != runtime.NudgeSubmitOwnershipLost || p.enters != 0 || p.draft != placeholder {
				t.Fatalf("delivery=%+v err=%v Enters=%d draft=%q", d, err, p.enters, p.draft)
			}
		})
	})
	for _, shown := range []string{
		placeholder + " and a person's own words",
		"words before " + placeholder,
		placeholder + "[Pasted text #2 +7 lines]",
		"[Pasted text +7 lines]",
	} {
		t.Run("not a lone placeholder: "+shown, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tm, p := newRecoveryPane(t)
				d, err := tm.nudgeSessionDeliveryWith(t.Name(), message, p.paste(shown))
				if err != nil || d.Submit != runtime.NudgeSubmitNotSubmitted || p.enters != 0 || p.draft != shown {
					t.Fatalf("delivery=%+v err=%v Enters=%d draft=%q", d, err, p.enters, p.draft)
				}
			})
		})
	}
}
