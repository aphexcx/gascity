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
	// The line emptied, changed, or is no longer ours to inspect.
	nudgeSubmitLeftLine nudgeSubmitProof = iota
	// The same owned paste is still visible.
	nudgeSubmitStillInLine
	// A failed capture or a redraw hid the composer. Neither a second
	// Enter nor an acknowledgement is justified by this observation.
	nudgeSubmitUnreadable
)

// proveNudgeSubmit reads the input line after the submit instead of trusting
// the keypress. While observe reports the nudge's own unchanged paste, it
// waits out one bounded round, sends the submit once more, and waits out a
// second round. A paste that outlives both is not submitted.
//
// The second submit is safe to send for the same reason it is needed: the
// paste is still in the line, so the first submit did not take, and a submit
// that reaches an emptied line is a no-op. An unreadable composer goes
// directly to the guarded recovery path without a proof Enter.
//
// All side effects are injected so the decision logic is unit-testable without
// a live tmux server.
func proveNudgeSubmit(sendSubmit func() error, wake func(), observe func() nudgeSubmitProof, sleep func(time.Duration)) nudgeSubmitProof {
	watch := func() nudgeSubmitProof {
		for poll := 0; poll < submitProofPolls; poll++ {
			if poll > 0 {
				sleep(submitProofPollInterval)
			}
			if proof := observe(); proof != nudgeSubmitStillInLine {
				return proof
			}
		}
		return nudgeSubmitStillInLine
	}
	if proof := watch(); proof != nudgeSubmitStillInLine {
		return proof
	}
	if err := sendSubmit(); err != nil {
		return nudgeSubmitStillInLine
	}
	wake()
	return watch()
}

// observeNudgeSubmit checks ownership and captures the composer in one
// tmux command. It reports whether the recorded paste is still visible and
// updates rendering when the same inline paste reflows. The caller uses
// that change to suppress a proof Enter and retain the new recovery shape.
func (t *Tmux) observeNudgeSubmit(target, message, prefix string, rendering *nudgeRendering, requireDetached bool) nudgeSubmitProof {
	if rendering.draft == "" {
		return nudgeSubmitLeftLine
	}
	content, err := t.run("if-shell", "-F", "-t", exactPaneTarget(target),
		nudgeDraftDigestCondition(runtime.NudgePayloadDigest(message), requireDetached),
		shellquote.Join([]string{"capture-pane", "-p", "-e", "-J", "-t", exactPaneTarget(target), "-S", fmt.Sprintf("-%d", promptObservationLines)}),
		"display-message -p draft-ownership-changed")
	if err != nil {
		log.Printf("tmux nudge: cannot read the input line of %q after the submit: %v", target, err)
		return nudgeSubmitUnreadable
	}
	if strings.TrimSpace(content) == "draft-ownership-changed" {
		return nudgeSubmitLeftLine
	}
	reading := t.readPaneComposer(target, content, prefix, true)
	if !reading.observed {
		return nudgeSubmitUnreadable
	}
	if reading.draft == "" {
		return nudgeSubmitLeftLine
	}
	if reading.draft == rendering.draft {
		return nudgeSubmitStillInLine
	}
	// A resize can move an inline paste into or out of a clipped viewport.
	// A changed rendering is evidence of retained input, never authority
	// for another Enter. Collapsed placeholders keep their original proof.
	if claudeCollapsedPaste.MatchString(rendering.draft) {
		return nudgeSubmitLeftLine
	}
	clipped, err := t.matchPastedComposer(context.Background(), target, reading, message, prefix, true)
	if err != nil {
		if !errors.Is(err, errNudgeRenderingUnrecognized) {
			log.Printf("tmux nudge: cannot recheck the viewport of %q after the submit: %v", target, err)
		}
		return nudgeSubmitLeftLine
	}
	*rendering = nudgeRendering{draft: reading.draft, clipped: clipped}
	return nudgeSubmitStillInLine
}
