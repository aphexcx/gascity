package tmux

import (
	"fmt"
	"log"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/sessionlog"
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
// the switch: a key is sent only on a capture that shows the whole dialog, and
// Enter only on one with the highlight on Keep.

const (
	// modelSwitchSettleTimeout bounds the wait for the dialog to be drawn whole
	// and to show the effect of a key. A loaded host can take seconds to redraw.
	modelSwitchSettleTimeout = 5 * time.Second
	modelSwitchPollInterval  = 50 * time.Millisecond

	modelSwitchTitle       = "Approaching rate limits"
	modelSwitchOffer       = "Switch to "
	modelSwitchQuestionEnd = " for lower credit usage?"
	modelSwitchKeepLabel   = "Keep current model"
	modelSwitchHideLabel   = "Keep current model (never show again)" // also changes the user's settings
	modelSwitchCursor      = "›"
	modelSwitchKeepRow     = 1 // index of the modelSwitchKeepLabel row
)

// modelSwitchHints are the key hints Codex has written under the menu, the
// older one last.
var modelSwitchHints = []string{"enter select · esc back", "Press enter to confirm or esc to go back"}

var (
	// composerRowRe matches the first row of an agent's composer.
	composerRowRe = regexp.MustCompile(`^[❯›>](\s|$)`)
	// halfOptionRe matches an option drawn no further than its number, which
	// the last row of a capture can be.
	halfOptionRe = regexp.MustCompile(`^›?\s*\d?\.?$`)
)

// modelSwitchDialog is the dialog as one capture shows it.
type modelSwitchDialog struct {
	// whole says that the capture shows every part of the dialog, worded as gc
	// knows it, with one row highlighted. Without it the screen may be the
	// dialog drawn halfway or worded anew: gc cannot tell, and sends no key.
	whole bool
	// maybeQuote is set when there is a composer too and no key hint: either
	// Codex is drawing the dialog over its old composer, or the transcript or
	// the draft quotes its first rows. It is the title with the row above it,
	// which tells one place of the title from another.
	maybeQuote string
	// text is the dialog on one line, rows the number of its menu's rows and
	// highlighted the index of the highlighted one. They are set when whole is.
	text              string
	rows, highlighted int
}

func (d *modelSwitchDialog) onKeep() bool { return d.whole && d.highlighted == modelSwitchKeepRow }

// parseModelSwitchDialog returns the dialog when paneText shows it or may be
// showing a part of it, nil when the pane shows something else. The dialog
// stands in place of the composer: with a composer below all of it, its text is
// a quote in the transcript.
func parseModelSwitchDialog(paneText string) *modelSwitchDialog {
	var rows []string
	for _, row := range strings.Split(strings.ReplaceAll(paneText, "\r", ""), "\n") {
		if strings.TrimSpace(row) != "" {
			rows = append(rows, row)
		}
	}
	title := len(rows) - 1
	for title >= 0 && !isModelSwitchTitle(rows[title]) {
		title--
	}
	if title < 0 {
		return parseUntitledModelSwitchMenu(rows)
	}
	below := rows[title+1:]
	half := len(below) > 0 && halfOptionRe.MatchString(strings.TrimSpace(below[len(below)-1]))
	if half {
		below = below[:len(below)-1]
	}
	above, menu, rest := splitMenu(below)
	question, hint := joinRows(above), joinRows(rest)
	start, all := matchModelSwitchMenu(question, menu)
	cursor := func(o menuOption) bool { return strings.HasPrefix(o.row, modelSwitchCursor) }
	highlighted := slices.IndexFunc(menu, cursor)

	composer := slices.ContainsFunc(slices.Concat(above, rest), composerRowRe.MatchString)
	// A numbered draft looks like a menu with its first row highlighted, and the
	// composer's status row like a key hint. Its rows are not the dialog's.
	numberedDraft := highlighted >= 0 && !start && !startsModelSwitchHint(hint)
	// In a draft every row is indented, a highlighted one too.
	quotingDraft := highlighted < 0 && endInDraft(rows[:title]) && !isModelSwitchStart(question, hint)
	if composer || numberedDraft || quotingDraft {
		text := joinRows(below)
		if slices.ContainsFunc(modelSwitchHints, func(hint string) bool { return strings.Contains(text, hint) }) {
			return nil
		}
		return &modelSwitchDialog{maybeQuote: joinRows(rows[max(0, title-1) : title+1])}
	}
	if half || !all || highlighted < 0 || slices.ContainsFunc(menu[highlighted+1:], cursor) || !slices.Contains(modelSwitchHints, hint) {
		return &modelSwitchDialog{}
	}
	return &modelSwitchDialog{whole: true, text: joinRows(rows[title:]), rows: len(menu), highlighted: highlighted}
}

// parseUntitledModelSwitchMenu reads a pane without the dialog's title, which a
// short pane cuts off. A menu with the row gc would answer with may be the
// dialog's when nothing but the key hint follows it.
func parseUntitledModelSwitchMenu(rows []string) *modelSwitchDialog {
	for i := len(rows) - 1; i >= 0; i-- {
		_, menu, rest := splitMenu(rows[i:])
		if len(menu) == 0 || menu[0].label != modelSwitchKeepLabel {
			continue
		}
		if len(rest) > 0 && !slices.Contains(modelSwitchHints, joinRows(rest)) {
			return nil
		}
		return &modelSwitchDialog{}
	}
	return nil
}

// isModelSwitchTitle reports whether row is the dialog's title, or its first
// word and more of it, drawn halfway.
func isModelSwitchTitle(row string) bool {
	row = strings.TrimSpace(row)
	return strings.HasPrefix(modelSwitchTitle, row) && strings.HasPrefix(row, "Approaching")
}

// endInDraft reports whether the next row after rows would belong to a
// composer's draft, or to a message once sent: such text goes on indented under
// its prompt.
func endInDraft(rows []string) bool {
	for _, row := range slices.Backward(rows) {
		if composerRowRe.MatchString(row) {
			return true
		}
		if leadingSpaces(row) < 2 {
			return false
		}
	}
	return false
}

// isModelSwitchStart reports whether the text above and below a menu is the
// dialog's as far as it goes, with nothing else after it. A draft that quotes
// the dialog has the composer's status row below.
func isModelSwitchStart(question, rest string) bool {
	_, after, asked := strings.Cut(question, modelSwitchQuestionEnd)
	return after == "" && (asked || strings.HasPrefix(question, modelSwitchOffer) || strings.HasPrefix(modelSwitchOffer, question)) &&
		startsModelSwitchHint(rest)
}

// startsModelSwitchHint reports whether text is a key hint of the dialog as far
// as it goes.
func startsModelSwitchHint(text string) bool {
	return slices.ContainsFunc(modelSwitchHints, func(hint string) bool { return strings.HasPrefix(hint, text) })
}

// matchModelSwitchMenu compares menu with the dialog's: it offers the model the
// question names, and then the rows gc knows. start says that menu is the
// dialog's as far as it goes, its last row perhaps drawn halfway, and all that
// it is complete. The first version of the dialog had no third row.
func matchModelSwitchMenu(question string, menu []menuOption) (start, all bool) {
	offer, asked := strings.CutSuffix(question, modelSwitchQuestionEnd)
	labels := []string{offer, modelSwitchKeepLabel, modelSwitchHideLabel}
	if !asked || !strings.HasPrefix(offer, modelSwitchOffer) || len(menu) == 0 || len(menu) > len(labels) {
		return false, false
	}
	for i, option := range menu {
		// A narrow pane can wrap a model's name at its hyphens, in the row at
		// another place than in the question.
		label, want := withoutSpaces(option.label), withoutSpaces(labels[i])
		all = label == want && i > 0
		if option.number != strconv.Itoa(i+1) || !strings.HasPrefix(want, label) || (label != want && i < len(menu)-1) {
			return false, false
		}
	}
	return true, all
}

func withoutSpaces(s string) string { return strings.ReplaceAll(s, " ", "") }

// menuOption is one option of a numbered menu. row is its first row on the
// pane, and label its text without the description beside it.
type menuOption struct{ row, number, label string }

// splitMenu splits non-blank rows into those above the first numbered menu, the
// menu's options, and the rows below it. A wrapped label goes on under its own
// first letter; a wrapped description stands further right.
func splitMenu(rows []string) (above []string, menu []menuOption, below []string) {
	labelColumn := 0
	for i, row := range rows {
		if m := approvalOptionRe.FindStringSubmatch(strings.TrimSpace(row)); m != nil {
			label, _, _ := strings.Cut(m[3], "  ")
			menu = append(menu, menuOption{row: row, number: m[2], label: label})
			labelColumn = utf8.RuneCountInString(row[:strings.LastIndex(row, m[3])])
			continue
		}
		switch column := leadingSpaces(row); {
		case len(menu) == 0:
			above = append(above, row)
		case column < labelColumn:
			return above, menu, rows[i:]
		case column == labelColumn:
			menu[len(menu)-1].label += " " + strings.TrimSpace(row)
		}
	}
	return above, menu, nil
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
	looks  *modelSwitchLooks
}

// modelSwitchLooks is what the looks of one delivery, or of one dismissal of
// startup dialogs, have in common.
type modelSwitchLooks struct {
	// wait is how long one of them waits for the dialog to be drawn whole.
	wait time.Duration
	// quote is the maybeQuote that is known to be a quote, so that they wait
	// for it once and not before every key.
	quote string
}

// capturePastModelSwitch captures the last lines of target with the
// model-switch dialog out of the way: when it is up, gc answers "Keep current
// model" first and returns a capture taken after it is gone. A dialog that does
// not go away, or a screen that goes on showing only what may be a part of it,
// is an error wrapping runtime.ErrPendingInteraction and
// runtime.ErrDialogUnanswered. The caller holds the session's nudge lock.
func (t *Tmux) capturePastModelSwitch(session, target string, lines int, looks *modelSwitchLooks) (string, error) {
	a := &modelSwitchAnswer{t: t, session: session, target: target, lines: lines, looks: looks}
	if err := a.look(); err != nil || a.dialog == nil || !t.mayRunCodex(target) {
		return a.pane, err
	}
	if err := a.awaitWhole(); err != nil {
		return "", err
	}
	if a.dialog == nil {
		return a.pane, nil
	}
	if _, err := dismissModelSwitchModal(a.dialog.text, a.press, time.Sleep); err != nil {
		return "", err
	}
	if err := a.await(modelSwitchSettleTimeout, func() bool { return a.dialog == nil }); err != nil {
		return "", err
	}
	log.Printf("tmux nudge: session %q showed Codex's model-switch dialog; answered %q", session, modelSwitchKeepLabel)
	return a.pane, nil
}

// mayRunCodex reports whether target's pane is not known to run a provider
// other than Codex. No other provider shows the dialog.
func (t *Tmux) mayRunCodex(target string) bool {
	family := sessionlog.ProviderFamily(t.providerEnv(target))
	return family == "codex" || !slices.Contains(providersSkippingEscapeBeforeEnter, family)
}

// look takes one capture.
func (a *modelSwitchAnswer) look() error {
	pane, err := a.t.CapturePane(a.target, a.lines)
	if err != nil {
		return err
	}
	a.pane, a.dialog = pane, parseModelSwitchDialog(pane)
	if a.dialog != nil && a.dialog.maybeQuote != "" && a.dialog.maybeQuote == a.looks.quote {
		a.dialog = nil
	}
	return nil
}

// await looks until done holds, for limit at most. What may be a quote of the
// dialog is one when it is still there then: Codex sends the dialog in one
// write, so its paint is over long before.
func (a *modelSwitchAnswer) await(limit time.Duration, done func() bool) error {
	deadline := time.Now().Add(limit)
	for {
		if err := a.look(); err != nil {
			return err
		}
		if done() {
			return nil
		}
		if !time.Now().Before(deadline) {
			if a.dialog != nil && a.dialog.maybeQuote != "" {
				a.looks.quote, a.dialog = a.dialog.maybeQuote, nil
				return nil
			}
			return a.refusal()
		}
		time.Sleep(modelSwitchPollInterval)
	}
}

// awaitWhole looks until the dialog is drawn whole or gone. A frame drawn
// halfway shows no row or two rows highlighted, and says neither where the
// highlight is nor where a Down took it.
func (a *modelSwitchAnswer) awaitWhole() error {
	return a.await(a.looks.wait, func() bool { return a.dialog == nil || a.dialog.whole })
}

func (a *modelSwitchAnswer) refusal() error {
	what := fmt.Sprintf("Codex's model-switch dialog, which did not take the answer %q", modelSwitchKeepLabel)
	if a.dialog != nil && !a.dialog.whole {
		what = "what may be Codex's model-switch dialog, but not all of it as gc knows it, so gc cannot answer it"
	}
	return fmt.Errorf("%w: %w: session %q shows %s; the delivery stopped there",
		runtime.ErrPendingInteraction, runtime.ErrDialogUnanswered, a.session, what)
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
// second Down is under way when Enter follows. It starts from a whole dialog.
func (a *modelSwitchAnswer) highlightKeep() error {
	for range a.dialog.rows {
		if a.dialog == nil || a.dialog.onKeep() {
			return nil
		}
		from := a.dialog.highlighted
		if err := a.t.SendKeysRaw(a.target, "Down"); err != nil {
			return err
		}
		moved := func() bool { return a.dialog == nil || (a.dialog.whole && a.dialog.highlighted != from) }
		if err := a.await(modelSwitchSettleTimeout, moved); err != nil {
			return err
		}
	}
	return nil
}

func (a *modelSwitchAnswer) confirmKeep(key string) error {
	if err := a.awaitWhole(); err != nil || a.dialog == nil {
		return err
	}
	if !a.dialog.onKeep() {
		return a.refusal()
	}
	return a.t.SendKeysRaw(a.target, key)
}
