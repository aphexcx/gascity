package tmux

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/session"
)

// Near a usage limit Codex draws "Approaching rate limits / Switch to ...?" in
// place of its composer, with the switch to a cheaper model highlighted. A
// message pasted then is lost, and its Enter changes the session's model. These
// tests drive every road a message takes to a Codex pane, with the dialog
// coming up at every moment of the delivery.

const (
	orderedModel  = "gpt-6"
	cheaperModel  = "gpt-6-luna"
	switchRow     = 1
	keepRow       = 2
	keepAlwaysRow = 3
)

// modelSwitchRows are the dialog's rows. Codex's first version of the dialog
// had only the first two.
var modelSwitchRows = []string{"Switch to " + cheaperModel, "Keep current model", "Keep current model (never show again)"}

// codexDialogPane is a Codex pane that can raise the model-switch dialog. It
// behaves as measured on Codex CLI 0.170.0: the dialog hides the composer and
// keeps its draft, swallows a paste, moves its highlight with Down (from the
// last row back to the first), closes on Escape with the model unchanged, and
// takes the highlighted row on Enter. The embedded recoveryPane models the
// composer's text and the paste's ownership marks.
type codexDialogPane struct {
	*recoveryPane
	model  string
	dialog bool
	rows   []string
	row    int
	// before runs before every tmux command, so a test can raise the dialog
	// at a chosen moment.
	before func(args []string)
	// afterKey runs after a key took effect.
	afterKey func(key string)
	// ignoresEnter keeps the dialog up whatever is pressed; losesDown drops
	// every Down.
	ignoresEnter, losesDown bool
	// redraw is how long a moved highlight takes to show; every move shows
	// that long after its own key.
	redraw time.Duration
	moves  []highlightMove
	// torn holds the frames the next captures show in place of the dialog, as
	// a capture taken in the middle of a redraw does ("" for the dialog). With tearsOnDown every
	// Down leaves one with the old and the new row highlighted, and with
	// staysTorn the dialog never shows otherwise than as that frame.
	torn        []string
	tearsOnDown bool
	staysTorn   string
	// sawWhole says whether the last capture showed the dialog whole; blind
	// holds the keys the dialog got after one that did not.
	sawWhole bool
	blind    []string
	// collapses draws the draft as Codex draws a large paste.
	collapses bool

	buffer     string
	pastes     int
	lost       []string // pastes the dialog swallowed
	keys       []string // every key sent to the pane
	dialogKeys []string // the keys that reached the dialog
	hidden     bool     // the dialog was told never to come back
	readyGlyph string   // the configured ready prompt, "" for none
}

func newCodexDialogPane(t *testing.T) (*Tmux, *codexDialogPane) {
	t.Helper()
	tm, base := newRecoveryPane(t)
	pane := &codexDialogPane{recoveryPane: base, model: orderedModel, rows: modelSwitchRows, readyGlyph: "› "}
	pane.highlight(switchRow)
	tm.exec = &fakeExecutor{fn: pane.exec}
	return tm, pane
}

type highlightMove struct {
	at  time.Time
	row int
}

func (p *codexDialogPane) raise() {
	p.dialog = true
	p.highlight(switchRow)
}

// highlight puts the highlight on row, and shows it there.
func (p *codexDialogPane) highlight(row int) { p.row, p.moves = row, []highlightMove{{row: row}} }

func (p *codexDialogPane) shownRow() int {
	for _, move := range slices.Backward(p.moves) {
		if time.Since(move.at) >= p.redraw {
			return move.row
		}
	}
	return p.moves[0].row
}

func (p *codexDialogPane) screen() string {
	if p.dialog {
		frame := p.staysTorn
		if frame == "" && len(p.torn) > 0 {
			frame, p.torn = p.torn[0], p.torn[1:]
		}
		p.sawWhole = frame == ""
		if p.sawWhole {
			frame = codexModelSwitchMenu(p.rows, p.shownRow())
		}
		return "• Reply 1.\n\n" + frame
	}
	draft := strings.ReplaceAll(p.draft, "\n", "\n  ")
	if p.collapses && draft != "" {
		draft = fmt.Sprintf("[Pasted Content %d chars]", len(p.draft))
	}
	out := "› " + draft + "\n\n  gpt-6 default · /tmp/demo"
	if p.busy {
		out = "• Working (0s • esc to interrupt)\n\n" + out
	}
	return out
}

// codexModelSwitchDialog draws the dialog with rows highlighted.
func codexModelSwitchDialog(rows ...int) string {
	return codexModelSwitchMenu(modelSwitchRows, rows...)
}

// codexModelSwitchMenu draws the dialog with the rows named in labels.
func codexModelSwitchMenu(labels []string, rows ...int) string {
	var b strings.Builder
	b.WriteString("  Approaching rate limits\n  Switch to " + cheaperModel + " for lower credit usage?\n\n\n")
	for i, label := range labels {
		glyph := " "
		if slices.Contains(rows, i+1) {
			glyph = "›"
		}
		b.WriteString(glyph + " " + string(rune('1'+i)) + ". " + label + "\n")
	}
	b.WriteString("\n  enter select · esc back")
	return b.String()
}

// sentKeyOf returns the key args puts into the pane: a send-keys run alone, or
// as the branch an ownership check takes.
func (p *codexDialogPane) sentKeyOf(args []string) string {
	if i := slices.Index(args, "if-shell"); i >= 0 {
		r := args[i+1:]
		if strings.HasPrefix(r[4], "send-keys") && p.condition(r[3]) {
			key, _, _ := strings.Cut(r[4], " ; ") // the key that submits carries its mark
			fields := strings.Fields(key)
			return fields[len(fields)-1]
		}
		return ""
	}
	if slices.Contains(args, "send-keys") {
		return args[len(args)-1]
	}
	return ""
}

func (p *codexDialogPane) dialogKey(key string) {
	p.dialogKeys = append(p.dialogKeys, key)
	if !p.sawWhole {
		p.blind = append(p.blind, key)
	}
	switch key {
	case "Down":
		if !p.losesDown {
			from := p.row
			p.row = p.row%len(p.rows) + 1
			p.moves = append(p.moves, highlightMove{at: time.Now(), row: p.row})
			if p.tearsOnDown {
				p.torn = append(p.torn, codexModelSwitchMenu(p.rows, from, p.row))
			}
		}
	case "Escape":
		p.dialog = false
	case "Enter":
		if p.ignoresEnter {
			return
		}
		p.dialog = false
		switch p.row {
		case switchRow:
			p.model = cheaperModel
		case keepAlwaysRow:
			p.hidden = true
		}
	}
}

func (p *codexDialogPane) exec(args []string) (string, error) {
	if p.before != nil {
		p.before(args)
	}
	last := args[len(args)-1]
	switch {
	case slices.Contains(args, "show-environment") && last == "GC_PROVIDER":
		return "GC_PROVIDER=codex", nil
	case slices.Contains(args, "show-environment") && last == sessionReadyPromptEnvKey && p.readyGlyph != "":
		return sessionReadyPromptEnvKey + "=" + p.readyGlyph, nil
	case slices.Contains(args, "load-buffer"):
		data, err := os.ReadFile(last)
		p.buffer = string(data)
		return "", err
	case slices.Contains(args, "paste-buffer"):
		p.pastes++
		if p.dialog {
			p.lost = append(p.lost, p.buffer)
		} else {
			p.draft += p.buffer
		}
		if p.onPaste != nil {
			p.onPaste()
		}
		return "", nil
	}
	if key := p.sentKeyOf(args); key != "" {
		p.keys = append(p.keys, key)
		if p.afterKey != nil {
			defer p.afterKey(key)
		}
		if p.dialog {
			p.dialogKey(key)
			return "", nil
		}
	}
	out, err := p.recoveryPane.exec(args)
	if err == nil && out == p.render() {
		out = captureAtPrompt(args, p.screen())
	}
	return out, err
}

// codexRoad is one way a message reaches a Codex pane.
type codexRoad struct {
	name string
	send func(t *testing.T, tm *Tmux) error
}

const codexRoadMessage = "please run the tests"

// codexSession registers the pane as a running Codex session.
func codexSession(t *testing.T, tm *Tmux, metadata map[string]string) (*session.Manager, string) {
	t.Helper()
	store := beads.NewMemStore()
	meta := map[string]string{
		"session_name": t.Name(), "state": string(session.StateActive), "provider": "codex",
		"startup_dialog_verified": "true",
	}
	for k, v := range metadata {
		meta[k] = v
	}
	b, err := store.Create(beads.Bead{Type: "session", Metadata: meta})
	if err != nil {
		t.Fatal(err)
	}
	return session.NewManagerWithOptions(store, runningPaneProvider{&Provider{tm: tm}}), b.ID
}

func codexRoads() []codexRoad {
	return []codexRoad{
		{"immediate", func(t *testing.T, tm *Tmux) error {
			return (&Provider{tm: tm}).NudgeNow(t.Name(), runtime.TextContent(codexRoadMessage))
		}},
		{"wait-idle", func(t *testing.T, tm *Tmux) error {
			return (&Provider{tm: tm}).Nudge(t.Name(), runtime.TextContent(codexRoadMessage))
		}},
		// The queue's drain hands the worker a delivery identity and the
		// default delivery, which is this manager call.
		{"queue", func(t *testing.T, tm *Tmux) error {
			m, id := codexSession(t, tm, nil)
			d, err := m.SendLiveOnly(runtime.WithNudgeIdentity(context.Background(), "queued"), id, codexRoadMessage)
			if err != nil {
				return err
			}
			return d.UnconfirmedSubmitError(id)
		}},
		{"inbound chat", func(t *testing.T, tm *Tmux) error {
			m, id := codexSession(t, tm, nil)
			_, err := m.Submit(context.Background(), id, codexRoadMessage, "", runtime.Config{}, session.SubmitIntentDefault)
			return err
		}},
		// The first message of a session also clears startup dialogs.
		{"first inbound chat", func(t *testing.T, tm *Tmux) error {
			m, id := codexSession(t, tm, map[string]string{"startup_dialog_verified": ""})
			_, err := m.Submit(context.Background(), id, codexRoadMessage, "", runtime.Config{}, session.SubmitIntentDefault)
			return err
		}},
		{"startup", func(t *testing.T, tm *Tmux) error {
			return tm.nudgeStartupSession(t.Name(), codexRoadMessage, "startup")
		}},
	}
}

// onCodexRoads runs check for every road but those named in except, each on a
// pane of its own.
func onCodexRoads(t *testing.T, check func(t *testing.T, tm *Tmux, pane *codexDialogPane, road codexRoad), except ...string) {
	t.Helper()
	for _, road := range codexRoads() {
		if slices.Contains(except, road.name) {
			continue
		}
		t.Run(road.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tm, pane := newCodexDialogPane(t)
				check(t, tm, pane, road)
			})
		})
	}
}

// checkDeliveredOnceOnTheOrderedModel is what every road owes: the message was
// submitted once, no paste went into the dialog, and the session is on the
// model it was ordered with, with its reminders still on.
func checkDeliveredOnceOnTheOrderedModel(t *testing.T, pane *codexDialogPane, err error) {
	t.Helper()
	if err != nil {
		t.Errorf("delivery = %v, want the message delivered", err)
	}
	if !slices.Equal(pane.submitted, []string{codexRoadMessage}) || pane.pastes != 1 || len(pane.lost) != 0 {
		t.Errorf("submitted %q after %d pastes, %q lost in the dialog, want the message once", pane.submitted, pane.pastes, pane.lost)
	}
	if pane.model != orderedModel || pane.hidden {
		t.Errorf("model = %q, reminders hidden = %t, want %q and the reminders on", pane.model, pane.hidden, orderedModel)
	}
}

// Whenever the dialog comes up, gc keeps the current model and then delivers
// the message once.
func TestCodexDeliveryKeepsTheCurrentModel(t *testing.T) {
	for _, moment := range []struct {
		name string
		arm  func(pane *codexDialogPane)
	}{
		{"up before the delivery", func(pane *codexDialogPane) { pane.raise() }},
		{"comes up as the paste is loaded", func(pane *codexDialogPane) {
			// After the delivery read the composer, before its last look.
			pane.before = func(args []string) {
				if slices.Contains(args, "show-hooks") && pane.pastes == 0 && len(pane.dialogKeys) == 0 {
					pane.raise()
				}
			}
		}},
		{"comes up after the paste", func(pane *codexDialogPane) {
			pane.onPaste = func() { pane.raise() }
		}},
		{"comes up between the keys of the submit", func(pane *codexDialogPane) {
			raised := false
			pane.afterKey = func(key string) {
				if key == "Escape" && !raised {
					raised = true
					pane.raise()
				}
			}
		}},
	} {
		t.Run(moment.name, func(t *testing.T) {
			onCodexRoads(t, func(t *testing.T, tm *Tmux, pane *codexDialogPane, road codexRoad) {
				moment.arm(pane)
				err := road.send(t, tm)
				checkDeliveredOnceOnTheOrderedModel(t, pane, err)
				if !slices.Equal(pane.dialogKeys, []string{"Down", "Enter"}) {
					t.Errorf("the dialog got %q, want Down and Enter", pane.dialogKeys)
				}
			})
		})
	}
}

// The answer is read off the screen, not assumed: someone at the pane may have
// moved the highlight, and it can be drawn late.
func TestCodexDeliveryReadsTheHighlightBeforeEnter(t *testing.T) {
	for _, tc := range []struct {
		name string
		arm  func(pane *codexDialogPane)
		keys []string
	}{
		{"already on Keep", func(pane *codexDialogPane) { pane.highlight(keepRow) }, []string{"Enter"}},
		{"on Keep (never show again)", func(pane *codexDialogPane) { pane.highlight(keepAlwaysRow) }, []string{"Down", "Down", "Enter"}},
		{"drawn late", func(pane *codexDialogPane) { pane.redraw = 700 * time.Millisecond }, []string{"Down", "Enter"}},
		{"half drawn", func(pane *codexDialogPane) { pane.tearsOnDown = true }, []string{"Down", "Enter"}},
		{"every second frame half drawn", func(pane *codexDialogPane) {
			for range 10 {
				pane.torn = append(pane.torn, "", codexModelSwitchDialog())
			}
		}, []string{"Down", "Enter"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			onCodexRoads(t, func(t *testing.T, tm *Tmux, pane *codexDialogPane, road codexRoad) {
				pane.raise()
				tc.arm(pane)
				err := road.send(t, tm)
				checkDeliveredOnceOnTheOrderedModel(t, pane, err)
				if !slices.Equal(pane.dialogKeys, tc.keys) {
					t.Errorf("the dialog got %q, want %q", pane.dialogKeys, tc.keys)
				}
			})
		})
	}
}

// tornModelSwitchFrames are frames a capture can catch while the dialog is
// drawn: the highlight on its way between two rows, or rows still missing.
func tornModelSwitchFrames(labels []string) map[string]string {
	until := func(text string) string { return modelSwitchMenuUntil(labels, text) }
	return map[string]string{
		"no row highlighted":         codexModelSwitchMenu(labels),
		"two rows highlighted":       codexModelSwitchMenu(labels, switchRow, keepRow),
		"first and last highlighted": codexModelSwitchMenu(labels, switchRow, len(labels)),
		"the title alone":            until("  Switch to "),
		"no menu yet":                until("› 1."),
		"one row of the menu":        until("  2."),
		"no key hint under the menu": until("  enter select"),
		"a new key hint":             until("  enter select") + "  return select · q back",
		"the old status row":         until("  enter select") + "  ← for agents · ? for shortcuts",
	}
}

// modelSwitchMenuUntil is the dialog with nothing drawn from text on.
func modelSwitchMenuUntil(labels []string, text string) string {
	drawn, _, _ := strings.Cut(codexModelSwitchMenu(labels, switchRow), text)
	return drawn
}

// paintedOverComposer is the dialog as Codex starts to draw it: over the old
// composer, whose lower rows are still there.
var paintedOverComposer = modelSwitchMenuUntil(modelSwitchRows, "  2.") +
	"\n› Ask Codex to do anything\n\n  ← for agents · ? for shortcuts"

// No key goes to a dialog that is not drawn whole: a frame drawn halfway does
// not say where the highlight is, and a Down pressed on one can still be under
// way when Enter follows. gc waits for the whole dialog, wherever its highlight
// is and however late it shows. The delivery is started where its first capture
// is its look for the dialog, so that look gets the torn frame.
func TestCodexDeliveryWaitsForTheWholeDialog(t *testing.T) {
	for _, labels := range [][]string{modelSwitchRows, modelSwitchRows[:2]} {
		for start := switchRow; start <= len(labels); start++ {
			frames := tornModelSwitchFrames(labels)
			frames["over the old composer"] = paintedOverComposer
			for frame, torn := range frames {
				for _, redraw := range []time.Duration{0, 200 * time.Millisecond, 300 * time.Millisecond, 700 * time.Millisecond} {
					for _, tears := range []bool{false, true} {
						name := fmt.Sprintf("%d rows, on row %d, %s, redraw %v, torn after Down %t", len(labels), start, frame, redraw, tears)
						t.Run(name, func(t *testing.T) {
							synctest.Test(t, func(t *testing.T) {
								tm, pane := newCodexDialogPane(t)
								pane.raise()
								pane.rows, pane.torn, pane.redraw, pane.tearsOnDown = labels, []string{torn}, redraw, tears
								pane.highlight(start)
								err := tm.NudgeSession(t.Name(), codexRoadMessage)
								checkDeliveredOnceOnTheOrderedModel(t, pane, err)
								want := []string{"Enter"}
								for row := start; row != keepRow; row = row%len(labels) + 1 {
									want = append([]string{"Down"}, want...)
								}
								if !slices.Equal(pane.dialogKeys, want) || len(pane.blind) != 0 {
									t.Errorf("the dialog got %q, %q of them unseen, want %q", pane.dialogKeys, pane.blind, want)
								}
							})
						})
					}
				}
			}
		}
	}
}

// A dialog that never shows whole gets no key at all on any road. The delivery
// is refused with the error callers retry on, which also says that someone has
// to look, and the retry after the dialog is gone delivers the message once.
func TestCodexDeliveryIsRefusedWhileTheDialogIsNotWhole(t *testing.T) {
	for frame, torn := range tornModelSwitchFrames(modelSwitchRows) {
		for _, moment := range []struct {
			name string
			arm  func(pane *codexDialogPane)
		}{
			{"up before the delivery", func(pane *codexDialogPane) { pane.raise() }},
			{"up after the paste", func(pane *codexDialogPane) { pane.onPaste = pane.raise }},
			{"up between the keys of the submit", func(pane *codexDialogPane) {
				pane.afterKey = func(key string) {
					if key == "Escape" {
						pane.raise()
					}
				}
			}},
		} {
			t.Run(frame+", "+moment.name, func(t *testing.T) {
				onCodexRoads(t, func(t *testing.T, tm *Tmux, pane *codexDialogPane, road codexRoad) {
					pane.staysTorn = torn
					moment.arm(pane)
					err := road.send(t, tm)
					if !errors.Is(err, runtime.ErrPendingInteraction) || !errors.Is(err, runtime.ErrDialogUnanswered) {
						t.Errorf("delivery = %v, want runtime.ErrPendingInteraction and runtime.ErrDialogUnanswered", err)
					}
					if len(pane.dialogKeys) != 0 || len(pane.lost) != 0 || len(pane.submitted) != 0 || pane.model != orderedModel {
						t.Errorf("keys=%q lost=%q submitted=%q model=%q, want nothing typed", pane.dialogKeys, pane.lost, pane.submitted, pane.model)
					}

					pane.dialog, pane.staysTorn, pane.onPaste, pane.afterKey = false, "", nil, nil
					err = road.send(t, tm)
					checkDeliveredOnceOnTheOrderedModel(t, pane, err)
				})
			})
		}
	}
}

// A dialog that stays up refuses the delivery with the error callers already
// retry on. Nothing is pasted, no Enter goes to the switch, and the retry after
// the dialog is gone delivers the message once.
func TestCodexDeliveryIsRefusedWhileTheDialogStays(t *testing.T) {
	for _, tc := range []struct {
		name string
		arm  func(pane *codexDialogPane)
		// enter says whether the answer may press Enter: only on Keep.
		enter bool
	}{
		{"Enter does nothing", func(pane *codexDialogPane) { pane.ignoresEnter = true }, true},
		{"Down is lost", func(pane *codexDialogPane) { pane.losesDown = true }, false},
	} {
		for _, moment := range []struct {
			name string
			arm  func(pane *codexDialogPane)
		}{
			{"up before the delivery", func(pane *codexDialogPane) { pane.raise() }},
			{"up after the paste", func(pane *codexDialogPane) { pane.onPaste = pane.raise }},
			{"up between the keys of the submit", func(pane *codexDialogPane) {
				pane.afterKey = func(key string) {
					if key == "Escape" {
						pane.raise()
					}
				}
			}},
		} {
			t.Run(tc.name+", "+moment.name, func(t *testing.T) {
				onCodexRoads(t, func(t *testing.T, tm *Tmux, pane *codexDialogPane, road codexRoad) {
					tc.arm(pane)
					moment.arm(pane)
					err := road.send(t, tm)
					if !errors.Is(err, runtime.ErrPendingInteraction) || !errors.Is(err, runtime.ErrDialogUnanswered) {
						t.Errorf("delivery = %v, want runtime.ErrPendingInteraction and runtime.ErrDialogUnanswered", err)
					}
					if len(pane.submitted) != 0 || len(pane.lost) != 0 || pane.model != orderedModel || !pane.dialog {
						t.Errorf("submitted=%q lost=%q model=%q dialog=%t, want nothing typed into the dialog", pane.submitted, pane.lost, pane.model, pane.dialog)
					}
					if !tc.enter && slices.Contains(pane.dialogKeys, "Enter") {
						t.Errorf("the dialog got %q with the switch still highlighted", pane.dialogKeys)
					}
					if slices.Contains(pane.dialogKeys, "Escape") {
						t.Errorf("the dialog got %q, want no key of the message's submit", pane.dialogKeys)
					}

					pane.dialog, pane.onPaste, pane.afterKey = false, nil, nil
					err = road.send(t, tm)
					checkDeliveredOnceOnTheOrderedModel(t, pane, err)
				})
			})
		}
	}
}

// Text that only talks about the dialog gets no key: a transcript that quotes
// it, word for word or its first rows, sits above a live composer. The first inbound chat is left
// out: it first runs the startup dismissal every provider shares, which answers
// any mention of a rate limit (runtime.ContainsRateLimitDialog).
func TestCodexDeliveryLeavesQuotedDialogAlone(t *testing.T) {
	for name, transcript := range map[string]string{
		"the whole dialog": codexModelSwitchDialog(switchRow),
		"its first rows":   modelSwitchMenuUntil(modelSwitchRows, "\n  2."),
		"a sentence":       "• We are approaching the rate limits. Switch to batches; 2. Keep current model names.",
	} {
		t.Run(name, func(t *testing.T) {
			onCodexRoads(t, func(t *testing.T, tm *Tmux, pane *codexDialogPane, road codexRoad) {
				inner := pane.exec
				tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
					out, err := inner(args)
					if err == nil && out == pane.screen() {
						out = transcript + "\n\n" + out
					}
					return out, err
				}}
				err := road.send(t, tm)
				checkDeliveredOnceOnTheOrderedModel(t, pane, err)
				if slices.Contains(pane.keys, "Down") {
					t.Errorf("keys = %q, want no key for the quoted dialog", pane.keys)
				}
			}, "first inbound chat")
		})
	}
}

// ordinaryModelSwitchTexts end like a menu but are not the dialog.
var ordinaryModelSwitchTexts = map[string]string{
	"a numbered list":       "Migration steps:\n  1. Switch to the new API endpoint\n  2. Keep current model defaults\n",
	"a quoted list":         "Review note:\n  1. Switch to branch main\n> 2. Keep current model config\n",
	"a list in a composer":  "> 1. Switch to branch main\n  2. Keep current model config\n",
	"a list under a glyph":  "› 1. Switch to branch main\n  2. Keep current model config\n",
	"a list about the hint": "  1. Switch to branch main\n  2. Keep current model settings\n\n  enter select · esc back\n",
}

// The look before every key of a delivery passes other text without a key and
// without a wait, on every provider, and on a pane known to run another
// provider it passes the dialog's own text too.
func TestModelSwitchLookPassesOtherText(t *testing.T) {
	type screen struct{ provider, name, text string }
	var screens []screen
	for _, provider := range []string{"codex", "claude", "antigravity", ""} {
		for name, text := range ordinaryModelSwitchTexts {
			screens = append(screens, screen{provider, name, text})
		}
	}
	for _, provider := range []string{"claude", "antigravity"} {
		screens = append(screens, screen{provider, "the dialog's own text", codexModelSwitchDialog(switchRow)})
	}
	for _, s := range screens {
		t.Run(s.provider+", "+s.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var keys []string
				tm := NewTmux()
				tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
					switch {
					case slices.Contains(args, "show-environment"):
						return "GC_PROVIDER=" + s.provider, nil
					case slices.Contains(args, "capture-pane"):
						return s.text, nil
					case slices.Contains(args, "send-keys"):
						keys = append(keys, args[len(args)-1])
					}
					return "", nil
				}}
				start := time.Now()
				err := tm.pendingPromptRecheck(t.Name())("%0")
				if err != nil || len(keys) != 0 || time.Since(start) != 0 {
					t.Errorf("look = %v after %v with keys %q, want the text passed at once without a key", err, time.Since(start), keys)
				}
			})
		})
	}
}

// quotingPane is a pane whose transcript is text, with a row below it that
// differs on every capture.
func quotingPane(t *testing.T, text string) (*Tmux, *codexDialogPane) {
	t.Helper()
	tm, pane := newCodexDialogPane(t)
	inner, captures := pane.exec, 0
	tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
		out, err := inner(args)
		if err == nil && out == pane.screen() {
			captures++
			out = fmt.Sprintf("%s\n• %d lines read\n\n%s", text, captures, out)
		}
		return out, err
	}}
	return tm, pane
}

// Whatever the message looks like, a transcript that shows the dialog's first
// rows holds it back for one wait at most: a numbered message in the composer is
// no menu, and a quote judged once is not judged again before every key.
func TestCodexDeliveryUnderTheDialogsFirstRows(t *testing.T) {
	for rows, transcript := range map[string]string{
		"the title":          "• The screen said:\n  Approaching rate limits\n",
		"the title and more": "• The screen said:\n" + modelSwitchMenuUntil(modelSwitchRows, "› 1."),
		"the menu too":       "• The screen said:\n" + modelSwitchMenuUntil(modelSwitchRows, "\n\n  enter select"),
	} {
		for kind, message := range map[string]string{
			"a message":                 "please run the tests",
			"a numbered message":        "1. run the tests\n2. push",
			"a message like the menu":   "1. Switch to branch main\n2. Keep current model",
			"a message like its start":  "1.",
			"a message that names keys": "1. run the tests\n2. push\nThen press enter, or esc.",
		} {
			t.Run(rows+", "+kind, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					tm, pane := quotingPane(t, transcript)
					start := time.Now()
					if err := tm.NudgeSession(t.Name(), message); err != nil {
						t.Errorf("NudgeSession = %v, want the message delivered", err)
					}
					if took := time.Since(start); took > modelSwitchSettleTimeout+4*time.Second {
						t.Errorf("the delivery took %v, want one wait of %v at most", took, modelSwitchSettleTimeout)
					}
					if !slices.Equal(pane.submitted, []string{message}) || pane.pastes != 1 || slices.Contains(pane.keys, "Down") {
						t.Errorf("submitted %q after %d pastes with keys %q, want the message once", pane.submitted, pane.pastes, pane.keys)
					}
				})
			})
		}
	}
}

// The startup dismissal looks many times in one call. A quote in the transcript
// holds it for one wait, and for no longer than its own limit.
func TestStartupDismissalWaitsOnceForAQuote(t *testing.T) {
	for _, limit := range []time.Duration{2 * time.Second, 8 * time.Second} {
		t.Run(limit.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tm, _ := quotingPane(t, "• The screen said:\n  Approaching rate limits\n")
				start := time.Now()
				if err := tm.DismissKnownDialogs(context.Background(), t.Name(), limit); err != nil {
					t.Errorf("DismissKnownDialogs = %v, want the quote passed", err)
				}
				if took, most := time.Since(start), min(limit, modelSwitchSettleTimeout)+time.Second; took > most {
					t.Errorf("the dismissal took %v, want %v at most", took, most)
				}
			})
		})
	}
}

// A quote passed once does not hide the dialog itself when it comes up later in
// the same delivery, over the old composer at first.
func TestCodexDeliverySeesTheDialogBelowAQuote(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tm, pane := quotingPane(t, "• The screen said:\n  Approaching rate limits\n")
		pane.onPaste = func() {
			pane.raise()
			pane.staysTorn = paintedOverComposer
			time.AfterFunc(2*time.Second, func() { pane.staysTorn = "" })
		}
		err := tm.NudgeSession(t.Name(), codexRoadMessage)
		checkDeliveredOnceOnTheOrderedModel(t, pane, err)
		if !slices.Equal(pane.dialogKeys, []string{"Down", "Enter"}) {
			t.Errorf("the dialog got %q, want Down and Enter", pane.dialogKeys)
		}
	})
}

// The dialog's paint over the old composer can stall on a loaded host.
func TestCodexDeliveryOutwaitsASlowPaint(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tm, pane := newCodexDialogPane(t)
		pane.raise()
		pane.staysTorn = paintedOverComposer
		time.AfterFunc(4*time.Second, func() { pane.staysTorn = "" })
		err := tm.NudgeSession(t.Name(), codexRoadMessage)
		checkDeliveredOnceOnTheOrderedModel(t, pane, err)
	})
}

// A message that quotes the dialog is delivered like any other: in the composer
// its text is a draft, not the dialog.
func TestCodexDeliveryOfAMessageThatQuotesTheDialog(t *testing.T) {
	for name, message := range map[string]string{
		"whole":            "Codex said:\n" + codexModelSwitchDialog(switchRow),
		"with more after":  "Codex said:\n" + codexModelSwitchDialog(keepRow) + "\nWhat now?",
		"only its heading": "Codex said:\n  Approaching rate limits\n  Switch to " + cheaperModel + " for lower credit usage?",
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tm, pane := newCodexDialogPane(t)
				if err := tm.NudgeSession(t.Name(), message); err != nil {
					t.Errorf("NudgeSession = %v, want the message delivered", err)
				}
				if !slices.Equal(pane.submitted, []string{message}) || pane.pastes != 1 || slices.Contains(pane.keys, "Down") {
					t.Errorf("submitted %q after %d pastes with keys %q, want the message once", pane.submitted, pane.pastes, pane.keys)
				}
			})
		})
	}
}

// WaitForIdle takes the dialog for an idle pane when the ready prompt is
// Codex's: the highlighted row starts with the same glyph. That is why a
// dismissal that ran only after a failed wait never ran, and why the delivery
// takes its own look.
func TestWaitForIdleSucceedsWhileTheModelSwitchDialogIsUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tm, pane := newCodexDialogPane(t)
		pane.raise()
		if err := tm.WaitForIdle(context.Background(), t.Name(), 5*time.Second); err != nil {
			t.Fatalf("WaitForIdle = %v, want the dialog read as idle", err)
		}
		if !pane.dialog || len(pane.keys) != 0 {
			t.Fatalf("dialog=%t keys=%q, want the wait to leave the dialog alone", pane.dialog, pane.keys)
		}
	})
}

// The answer belongs to the delivery and is taken under its lock: while another
// delivery holds the session, no key reaches the dialog.
func TestModelSwitchAnswerWaitsForTheNudgeLock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tm, pane := newCodexDialogPane(t)
		pane.readyGlyph = "" // the wait times out, as it does without a configured prompt
		tm.cfg.NudgeLockTimeout = 5 * time.Minute
		pane.raise()
		if !acquireNudgeLock(t.Name(), time.Second) {
			t.Fatal("nudge lock not free")
		}
		done := make(chan error, 1)
		go func() { done <- (&Provider{tm: tm}).Nudge(t.Name(), runtime.TextContent(codexRoadMessage)) }()

		<-time.After(2 * tm.cfg.NudgeIdleTimeout)
		synctest.Wait()
		if len(pane.keys) != 0 || !pane.dialog {
			t.Errorf("keys=%q dialog=%t while another delivery holds the lock, want none sent", pane.keys, pane.dialog)
		}
		releaseNudgeLock(t.Name())
		if err := <-done; err != nil {
			t.Errorf("Nudge = %v", err)
		}
		if pane.model != orderedModel || pane.dialog {
			t.Errorf("model=%q dialog=%t, want the model kept", pane.model, pane.dialog)
		}
	})
}

// A large paste whose Enters Codex dropped is re-sent while it is seen in the
// composer. The dialog hides the composer: that is not the draft leaving it, so
// the message is not taken for delivered.
func TestCodexStagedDraftUnderTheDialogIsNotTakenForDelivered(t *testing.T) {
	arm := func(pane *codexDialogPane, stays bool) {
		pane.collapses, pane.loseEnter, pane.ignoresEnter = true, true, stays
		enters := 0
		pane.afterKey = func(key string) {
			if key != "Enter" || pane.dialog || pane.model != orderedModel {
				return
			}
			// The first Enter after the confirm window's own.
			if enters++; enters == submitEnterMaxSends+1 {
				pane.loseEnter = false
				pane.raise()
			}
		}
	}
	t.Run("the dialog is answered", func(t *testing.T) {
		onCodexRoads(t, func(t *testing.T, tm *Tmux, pane *codexDialogPane, road codexRoad) {
			arm(pane, false)
			err := road.send(t, tm)
			checkDeliveredOnceOnTheOrderedModel(t, pane, err)
		})
	})
	t.Run("the dialog stays", func(t *testing.T) {
		onCodexRoads(t, func(t *testing.T, tm *Tmux, pane *codexDialogPane, road codexRoad) {
			arm(pane, true)
			err := road.send(t, tm)
			if !errors.Is(err, ErrNudgeSubmitUnconfirmed) {
				t.Errorf("delivery = %v, want ErrNudgeSubmitUnconfirmed", err)
			}
			if len(pane.submitted) != 0 || pane.draft != codexRoadMessage || pane.model != orderedModel {
				t.Errorf("submitted=%q draft=%q model=%q, want the draft kept", pane.submitted, pane.draft, pane.model)
			}
		})
	})
}

// Clearing startup dialogs has a time limit of its own, and a chat message
// waits on it. A delivery that holds the session answers the dialog itself.
func TestStartupDismissalDoesNotOutwaitItsLimitForTheNudgeLock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const limit = 2 * time.Second
		tm, pane := newCodexDialogPane(t)
		pane.raise()
		if !acquireNudgeLock(t.Name(), time.Second) {
			t.Fatal("nudge lock not free")
		}
		defer releaseNudgeLock(t.Name())
		start := time.Now()
		err := tm.DismissKnownDialogs(context.Background(), t.Name(), limit)
		if took := time.Since(start); err == nil || took > limit+time.Second {
			t.Errorf("DismissKnownDialogs = %v after %v, want an error within its limit of %v", err, took, limit)
		}
		if len(pane.keys) != 0 {
			t.Errorf("keys = %q while another delivery holds the lock, want none", pane.keys)
		}
	})
}
