package tmux

import (
	"fmt"
	"log"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gastownhall/gascity/internal/runtime"
)

// Near a usage limit Codex draws this dialog in place of its composer (Codex
// CLI 0.170.0, 80 columns; more captures in testdata/codex-model-switch):
//
//	  Approaching rate limits
//	  Switch to gpt-6-luna for lower credit usage?
//
//
//	› 1. Switch to gpt-6-luna                   Fast and affordable model for easier
//	                                            tasks.
//	  2. Keep current model
//	  3. Keep current model (never show again)  Hide future rate limit reminders
//	                                            about switching models
//
//	  enter select · esc back
//
// It swallows a pasted message, and Enter takes the highlighted row: a nudge
// typed into it is lost and changes the session's model. gc therefore answers
// "Keep current model" before it types anything. Down moves the highlight, from
// the last row back to the first, so a repeated blind "Down, Enter" can reach
// the switch: Enter is sent only on a screen that shows the highlight on Keep.

const (
	// modelSwitchSettleTimeout bounds the wait for the dialog to show the
	// effect of a key. A loaded host can take seconds to redraw.
	modelSwitchSettleTimeout = 5 * time.Second
	modelSwitchPollInterval  = 50 * time.Millisecond

	modelSwitchKeepLabel = "Keep current model"
)

// modelSwitchFooterRe matches the dialog's key hint, "enter select · esc back"
// and the older "Press enter to confirm or esc to go back".
var modelSwitchFooterRe = regexp.MustCompile(`(?i)^(press )?enter\b.*\besc\b`)

// modelSwitchDialog is the dialog as one capture shows it.
type modelSwitchDialog struct {
	// text is the menu on one line, wrapped labels rejoined.
	text string
	rows int
	keep int // index of the "Keep current model" row
	// highlighted is the index of the highlighted row, -1 when the capture
	// does not show exactly one.
	highlighted int
}

func (d *modelSwitchDialog) onKeep() bool { return d.highlighted == d.keep }

// parseModelSwitchDialog returns the dialog when it is live in paneText, nil
// otherwise. Live means that the menu, with its key hint, is the last thing on
// the pane: under a transcript that quotes the dialog there is a composer.
func parseModelSwitchDialog(paneText string) *modelSwitchDialog {
	lines := strings.Split(strings.ReplaceAll(paneText, "\r", ""), "\n")
	start, end := lastParagraph(lines)
	for i := start; i < end; i++ {
		if !modelSwitchFooterRe.MatchString(joinRows(lines[i:end])) {
			continue
		}
		if i == start {
			start, end = lastParagraph(lines[:i])
		} else {
			end = i
		}
		break
	}

	dialog := &modelSwitchDialog{text: joinRows(lines[start:end]), keep: -1, highlighted: -1}
	if !runtime.ContainsModelSwitchModal(dialog.text) {
		return nil
	}
	var labels []string
	cursors, labelColumn := 0, 0
	for _, raw := range lines[start:end] {
		row := strings.TrimSpace(raw)
		m := approvalOptionRe.FindStringSubmatch(row)
		switch {
		case m != nil:
			if m[1] != "" {
				cursors++
				dialog.highlighted = len(labels)
			}
			labels = append(labels, m[3])
			labelColumn = utf8.RuneCountInString(raw[:strings.LastIndex(raw, m[3])])
		case len(labels) == 0:
			// The question above the menu.
		case leadingSpaces(raw) < labelColumn:
			return nil // not a wrapped label, so not this menu
		default:
			labels[len(labels)-1] += " " + row
		}
	}
	if cursors != 1 {
		dialog.highlighted = -1
	}
	for i, label := range labels {
		rest, ok := strings.CutPrefix(joinRows([]string{label}), modelSwitchKeepLabel)
		if !ok || strings.HasPrefix(rest, " (") {
			continue // "(never show again)" also changes the user's settings
		}
		if dialog.keep >= 0 {
			return nil
		}
		dialog.keep = i
	}
	if dialog.keep < 0 {
		return nil
	}
	dialog.rows = len(labels)
	return dialog
}

// lastParagraph returns the bounds of the last run of non-blank lines.
func lastParagraph(lines []string) (start, end int) {
	end = len(lines)
	for end > 0 && strings.TrimSpace(lines[end-1]) == "" {
		end--
	}
	start = end
	for start > 0 && strings.TrimSpace(lines[start-1]) != "" {
		start--
	}
	return start, end
}

// joinRows puts rows on one line, with single spaces between words.
func joinRows(rows []string) string {
	return strings.Join(strings.Fields(strings.Join(rows, " ")), " ")
}

// modelSwitchAnswer answers the dialog on one pane, reading the pane again
// around every key. The caller holds the session's nudge lock.
type modelSwitchAnswer struct {
	t               *Tmux
	session, target string
	lines           int
	// pane is the last capture, and dialog the dialog on it (nil for none).
	pane   string
	dialog *modelSwitchDialog
}

// capturePastModelSwitch captures the last lines of target with the
// model-switch dialog out of the way: when it is up, gc answers "Keep current
// model" first and returns a capture taken after it is gone. A dialog that does
// not go away is an error wrapping runtime.ErrPendingInteraction. The caller
// holds the session's nudge lock.
func (t *Tmux) capturePastModelSwitch(session, target string, lines int) (string, error) {
	a := &modelSwitchAnswer{t: t, session: session, target: target, lines: lines}
	if err := a.look(); err != nil || a.dialog == nil {
		return a.pane, err
	}
	if _, err := dismissModelSwitchModal(a.dialog.text, a.press, time.Sleep); err != nil {
		return "", err
	}
	if err := a.await(func() bool { return a.dialog == nil }); err != nil {
		return "", err
	}
	log.Printf("tmux nudge: session %q showed Codex's model-switch dialog; answered %q", session, modelSwitchKeepLabel)
	return a.pane, nil
}

// look takes one capture.
func (a *modelSwitchAnswer) look() error {
	pane, err := a.t.CapturePane(a.target, a.lines)
	if err != nil {
		return err
	}
	a.pane, a.dialog = pane, parseModelSwitchDialog(pane)
	return nil
}

// await looks until done holds, for modelSwitchSettleTimeout at most.
func (a *modelSwitchAnswer) await(done func() bool) error {
	deadline := time.Now().Add(modelSwitchSettleTimeout)
	for {
		if err := a.look(); err != nil {
			return err
		}
		if done() {
			return nil
		}
		if !time.Now().Before(deadline) {
			return a.refusal()
		}
		time.Sleep(modelSwitchPollInterval)
	}
}

func (a *modelSwitchAnswer) refusal() error {
	return fmt.Errorf("%w: session %q shows Codex's model-switch dialog and did not take the answer %q; nothing was typed into it",
		runtime.ErrPendingInteraction, a.session, modelSwitchKeepLabel)
}

// press carries out the keys of dismissModelSwitchModal against the live
// dialog: Down until Keep is highlighted, and Enter only on a look that shows
// it so. A dialog that is gone meanwhile was answered by someone at the pane;
// it gets no further key.
func (a *modelSwitchAnswer) press(keys ...string) error {
	for _, key := range keys {
		var err error
		if key == "Down" {
			err = a.highlightKeep()
		} else {
			err = a.confirmKeep(key)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// highlightKeep sends one Down at a time and waits for each to show, so no
// second Down is under way when Enter follows.
func (a *modelSwitchAnswer) highlightKeep() error {
	for range a.dialog.rows {
		if a.dialog == nil || a.dialog.onKeep() {
			return nil
		}
		from := a.dialog.highlighted
		if err := a.t.SendKeysRaw(a.target, "Down"); err != nil {
			return err
		}
		// A frame drawn halfway shows no row or two rows highlighted; it does
		// not say where the Down went.
		moved := func() bool {
			return a.dialog == nil || (a.dialog.highlighted >= 0 && a.dialog.highlighted != from)
		}
		if err := a.await(moved); err != nil {
			return err
		}
	}
	return nil
}

func (a *modelSwitchAnswer) confirmKeep(key string) error {
	if err := a.look(); err != nil || a.dialog == nil {
		return err
	}
	if !a.dialog.onKeep() {
		return a.refusal()
	}
	return a.t.SendKeysRaw(a.target, key)
}
