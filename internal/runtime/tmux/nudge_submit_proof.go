package tmux

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/shellquote"
)

// Submit-proof bounds. A submit that took empties the input line within one
// render of the TUI (about 90ms on a Claude Code pane with a turn running), so
// the first read normally ends the proof. The rounds are long (1.8s each) for
// the pane that is only slow: calling a paste not submitted while its submit
// is still in flight would have a retry paste it a second time. The time is
// spent only while the paste is visibly still in the line.
const (
	submitProofPolls        = 10
	submitProofPollInterval = 200 * time.Millisecond
)

// nudgeUnrecognizedRenderingGrace is how long the input line may keep showing
// text the nudge cannot match to its payload before the render wait ends. The
// TUI inserts a paste whole, so a rendering that has not matched for this long
// will not match later; waiting out the full render budget only holds the
// session's nudge lock past the response budget of an inbound hand-in.
const nudgeUnrecognizedRenderingGrace = 2 * time.Second

// errNudgeRenderingUnrecognized reports an input line that shows text after
// the paste, but not text the nudge can match to its payload.
var errNudgeRenderingUnrecognized = errors.New("pasted composer does not match the payload")

// nudgeSubmitProof is what the input line showed after a submit.
type nudgeSubmitProof int

const (
	// nudgeSubmitLeftLine: the nudge's own paste is no longer read in the
	// input line. The line emptied, changed, or could not be read.
	nudgeSubmitLeftLine nudgeSubmitProof = iota
	// nudgeSubmitStillInLine: the nudge's own paste was read unchanged in the
	// input line after a second submit.
	nudgeSubmitStillInLine
)

// proveNudgeSubmit reads the input line after the submit instead of trusting
// the keypress. While stillInLine reports the nudge's own unchanged paste, it
// waits out one bounded round, sends the submit once more, and waits out a
// second round. A paste that outlives both is not submitted.
//
// The second submit is safe to send for the same reason it is needed: the
// paste is still in the line, so the first submit did not take, and a submit
// that reaches an emptied line is a no-op. stillInLine must report false for
// anything but the unchanged paste, so text another hand added after the
// paste is never submitted from here.
//
// All side effects are injected so the decision logic is unit-testable without
// a live tmux server.
func proveNudgeSubmit(sendSubmit func() error, wake func(), stillInLine func() bool, sleep func(time.Duration)) nudgeSubmitProof {
	leftWithinBound := func() bool {
		for poll := 0; poll < submitProofPolls; poll++ {
			if poll > 0 {
				sleep(submitProofPollInterval)
			}
			if !stillInLine() {
				return true
			}
		}
		return false
	}
	if leftWithinBound() {
		return nudgeSubmitLeftLine
	}
	if err := sendSubmit(); err != nil {
		return nudgeSubmitStillInLine
	}
	wake()
	if leftWithinBound() {
		return nudgeSubmitLeftLine
	}
	return nudgeSubmitStillInLine
}

// nudgeDraftStillInLine reports whether target's input line holds exactly the
// rendering recorded for this nudge's paste. It reads the line the way the
// rendering was recorded, so the two compare equal while nothing changed, and
// in the same tmux command that checks the paste is still this payload's: a
// line that changed hands says nothing about this nudge (an attachment after
// a confirmed submit does not revoke it). An unreadable pane reports false as
// well: the proof fails only on a paste it can see.
func (t *Tmux) nudgeDraftStillInLine(target, message, prefix string, rendering *nudgeRendering, requireDetached bool) bool {
	if rendering.draft == "" {
		return false
	}
	content, err := t.run("if-shell", "-F", "-t", exactPaneTarget(target),
		nudgeDraftDigestCondition(runtime.NudgePayloadDigest(message), requireDetached),
		shellquote.Join([]string{"capture-pane", "-p", "-e", "-J", "-t", exactPaneTarget(target), "-S", fmt.Sprintf("-%d", promptObservationLines)}),
		"display-message -p draft-ownership-changed")
	if err != nil {
		log.Printf("tmux nudge: cannot read the input line of %q after the submit: %v", target, err)
		return false
	}
	if strings.TrimSpace(content) == "draft-ownership-changed" {
		return false
	}
	reading := readNudgeComposer(content, prefix, true)
	if !reading.observed || reading.draft == "" {
		return false
	}
	if reading.draft == rendering.draft {
		return true
	}
	// A clipped paste can reflow while Enter is in flight. Reuse the paste
	// proof at the current geometry before a retry can act on the new rows.
	if !rendering.clipped {
		return false
	}
	if _, err := t.matchPastedComposer(context.Background(), target, reading, message, prefix, true); err != nil {
		if !errors.Is(err, errNudgeRenderingUnrecognized) {
			log.Printf("tmux nudge: cannot recheck the viewport of %q after the submit: %v", target, err)
		}
		return false
	}
	rendering.draft = reading.draft
	return true
}
