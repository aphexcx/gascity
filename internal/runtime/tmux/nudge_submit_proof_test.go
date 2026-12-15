package tmux

import (
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gastownhall/gascity/internal/runtime"
)

// loseFirstEnters makes the pane swallow its first n submits and take the rest.
func loseFirstEnters(tm *Tmux, p *recoveryPane, n int) {
	p.loseEnter = n > 0
	tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
		out, err := p.exec(args)
		p.loseEnter = p.enters < n
		return out, err
	}}
}

func TestProveNudgeSubmit(t *testing.T) {
	const forever = -1
	for _, tc := range []struct {
		name         string
		sittingReads int // reads that find the paste in the line before it leaves
		sendErr      error
		want         nudgeSubmitProof
		wantSends    int
	}{
		{"line already empty", 0, nil, nudgeSubmitLeftLine, 0},
		{"line empties within the first round", submitProofPolls - 1, nil, nudgeSubmitLeftLine, 0},
		{"second submit frees it at once", submitProofPolls, nil, nudgeSubmitLeftLine, 1},
		{"second submit frees it within its round", 2*submitProofPolls - 1, nil, nudgeSubmitLeftLine, 1},
		{"still there after the second submit", forever, nil, nudgeSubmitStillInLine, 1},
		{"second submit refused", forever, errors.New("refused"), nudgeSubmitStillInLine, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reads, sends, wakes, slept := 0, 0, 0, time.Duration(0)
			got := proveNudgeSubmit(
				func() error { sends++; return tc.sendErr },
				func() { wakes++ },
				func() nudgeSubmitProof {
					reads++
					if tc.sittingReads == forever || reads <= tc.sittingReads {
						return nudgeSubmitStillInLine
					}
					return nudgeSubmitLeftLine
				},
				func(d time.Duration) { slept += d },
			)
			if got != tc.want || sends != tc.wantSends {
				t.Fatalf("proof=%v sends=%d, want %v and %d", got, sends, tc.want, tc.wantSends)
			}
			if reads > 2*submitProofPolls {
				t.Fatalf("read the line %d times, over the two rounds of %d", reads, submitProofPolls)
			}
			if bound := 2 * submitProofPolls * submitProofPollInterval; slept >= bound {
				t.Fatalf("proof slept %s, not under its bound of %s", slept, bound)
			}
			if tc.sendErr == nil && wakes != sends {
				t.Fatalf("woke the pane %d times for %d submits", wakes, sends)
			}
		})
	}
}

// A running turn gives the nudge no busy transition to watch, so it sends one
// submit. Its paste must still be seen to leave the input line.
func TestNudgeRunningTurnProvesTheSubmit(t *testing.T) {
	const message = "one\ntwo\nthree"
	const placeholder = "[Pasted text #1 +2 lines]"
	t.Run("a lost submit is sent once more", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, p := newRecoveryPane(t)
			p.busy = true
			loseFirstEnters(tm, p, 1)
			d, err := tm.nudgeSessionDeliveryWith(t.Name(), message, p.paste(placeholder))
			if err != nil || d.Submit != runtime.NudgeSubmitUnverified || p.enters != 2 || !slices.Equal(p.submitted, []string{placeholder}) {
				t.Fatalf("delivery=%+v err=%v Enters=%d submitted=%q draft=%q", d, err, p.enters, p.submitted, p.draft)
			}
		})
	})
	t.Run("a paste still in the line is never reported as delivered", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, p := newRecoveryPane(t)
			p.busy, p.loseEnter = true, true
			var receipts []runtime.NudgeReceipt
			tm.cfg.NudgeReceiptSink = func(r runtime.NudgeReceipt) { receipts = append(receipts, r) }
			start := time.Now()
			d, err := tm.nudgeSessionDeliveryWith(t.Name(), message, p.paste(placeholder))
			if err != nil || d.Submit != runtime.NudgeSubmitNotSubmitted || !errors.Is(d.UnconfirmedSubmitError(t.Name()), runtime.ErrNudgeNotSubmitted) {
				t.Fatalf("delivery=%+v err=%v", d, err)
			}
			if p.enters != 2 || p.draft != placeholder {
				t.Fatalf("Enters=%d draft=%q, want exactly one more submit and the paste preserved", p.enters, p.draft)
			}
			if !d.Landed() || d.Bytes != len(message) {
				t.Fatalf("the paste's own evidence was dropped: %+v", d)
			}
			if len(receipts) != 1 || receipts[0].Submitted {
				t.Fatalf("receipts=%+v", receipts)
			}
			if p.options[nudgeDraftPayloadOption] != runtime.NudgePayloadDigest(message) {
				t.Fatalf("a paste left in the line lost its ownership mark: %v", p.options)
			}
			if elapsed := time.Since(start); elapsed > 5*time.Second+submitDraftRecoveryBackoff {
				t.Fatalf("the proof took %s", elapsed)
			}
		})
	})
	t.Run("another hand's text in the line is never submitted", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, p := newRecoveryPane(t)
			p.busy, p.loseEnter = true, true
			tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
				before := p.enters
				out, err := p.exec(args)
				if p.enters != before {
					// The submit is lost and someone types after the paste: the
					// line no longer holds the nudge's own unchanged paste.
					p.draft = placeholder + " and a person's own words"
				}
				return out, err
			}}
			d, err := tm.nudgeSessionDeliveryWith(t.Name(), message, p.paste(placeholder))
			if err != nil || d.Submit != runtime.NudgeSubmitUnverified || p.enters != 1 {
				t.Fatalf("delivery=%+v err=%v Enters=%d", d, err, p.enters)
			}
		})
	})
}

// An idle pane gets the watched submits, the proof Enter, and one detached
// retry. A paste that survives all three stages is reported to the caller.
func TestNudgeIdlePanePasteLeftInLineFailsLoudly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tm, p := newRecoveryPane(t)
		p.loseEnter = true
		const message = "one\ntwo\nthree"
		const placeholder = "[Pasted text #1 +2 lines]"
		d, err := tm.nudgeSessionDeliveryWith(t.Name(), message, p.paste(placeholder))
		if err != nil || d.Submit != runtime.NudgeSubmitNotSubmitted {
			t.Fatalf("delivery=%+v err=%v", d, err)
		}
		if p.enters != submitEnterMaxSends+2 || p.draft != placeholder {
			t.Fatalf("Enters=%d draft=%q", p.enters, p.draft)
		}
		// Callers without an evidence channel get an error, and it is still
		// their retry signal: a retry resumes the owned draft with a submit
		// and never pastes again.
		if err := d.UnconfirmedSubmitError(t.Name()); !errors.Is(err, runtime.ErrNudgeNotSubmitted) || !errors.Is(err, runtime.ErrNudgeSubmitUnconfirmed) {
			t.Fatalf("translation of a paste left in the line: %v", err)
		}
		p.loseEnter, p.enters = false, 0
		d, err = tm.nudgeSessionDeliveryWith(t.Name(), message, func(string, string, time.Duration) (int, error) {
			t.Fatal("a retry pasted the message a second time")
			return 0, nil
		})
		if err != nil && !errors.Is(err, ErrNudgeSubmitDeliveredUnobserved) || d.Submit != runtime.NudgeSubmitConfirmed || !slices.Equal(p.submitted, []string{placeholder}) {
			t.Fatalf("retry: delivery=%+v err=%v submitted=%q", d, err, p.submitted)
		}
	})
}

// A rendering the nudge cannot match to its payload gets no submit. That is a
// paste sitting in the line, so it must not come back as a quiet hold.
func TestNudgeUnrecognizedRenderingFailsLoudly(t *testing.T) {
	for _, busy := range []bool{false, true} {
		t.Run(map[bool]string{false: "idle", true: "running turn"}[busy], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tm, p := newRecoveryPane(t)
				p.busy = busy
				const message = "one\ntwo\nthree"
				const shown = "something the nudge does not expect"
				start := time.Now()
				d, err := tm.nudgeSessionDeliveryWith(t.Name(), message, p.paste(shown))
				if err != nil || d.Submit != runtime.NudgeSubmitNotSubmitted || !errors.Is(d.UnconfirmedSubmitError(t.Name()), runtime.ErrNudgeNotSubmitted) {
					t.Fatalf("delivery=%+v err=%v", d, err)
				}
				if p.enters != 0 || p.draft != shown || !d.Landed() {
					t.Fatalf("Enters=%d draft=%q delivery=%+v", p.enters, p.draft, d)
				}
				if elapsed := time.Since(start); elapsed > 2*nudgeUnrecognizedRenderingGrace {
					t.Fatalf("held the session's nudge lock for %s over a rendering that was not going to change", elapsed)
				}
			})
		})
	}
}

// tmux turns each line feed of a paste into a carriage return, and Claude Code
// counts every carriage return as a line: CRLF is two.
func TestNudgeClaudeCountsCarriageReturnsAsLines(t *testing.T) {
	for _, tc := range []struct{ name, message, rendered string }{
		{"collapsed CRLF", "one\r\ntwo\r\nthree\nfour", "[Pasted text #1 +5 lines]"},
		{"collapsed bare CR", "one\rtwo\nthree\nfour", "[Pasted text #1 +3 lines]"},
		{"inline bare CR", "one\rtwo", "one\ntwo"},
		{"inline CRLF", "one\r\ntwo", "one\n\ntwo"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tm, p := newRecoveryPane(t)
				d, err := tm.nudgeSessionDeliveryWith(t.Name(), tc.message, p.paste(tc.rendered))
				if err != nil || d.Submit != runtime.NudgeSubmitConfirmed || p.enters != 1 || !slices.Equal(p.submitted, []string{tc.rendered}) {
					t.Fatalf("delivery=%+v err=%v Enters=%d submitted=%q", d, err, p.enters, p.submitted)
				}
			})
		})
	}
	if collapsedNudgeDraftMatches("[Pasted text #1 +5 lines]", "one\ntwo\nthree") {
		t.Fatal("a placeholder with another line count matched")
	}
}
