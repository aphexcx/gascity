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
	orderedModel   = "gpt-6"
	cheaperModel   = "gpt-6-luna"
	switchRow      = 1
	keepRow        = 2
	keepAlwaysRow  = 3
	dialogRowCount = 3
)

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
	row    int
	// before runs before every tmux command, so a test can raise the dialog
	// at a chosen moment.
	before func(args []string)
	// afterKey runs after a key took effect.
	afterKey func(key string)
	// ignoresEnter keeps the dialog up whatever is pressed; losesDown drops
	// every Down.
	ignoresEnter, losesDown bool
	// redraw is how long a moved highlight takes to show.
	redraw  time.Duration
	movedAt time.Time
	oldRow  int
	// halfDrawn is how many captures after a Down show the old and the new
	// row highlighted at once.
	halfDrawn int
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
	pane := &codexDialogPane{recoveryPane: base, model: orderedModel, row: switchRow, readyGlyph: "› "}
	tm.exec = &fakeExecutor{fn: pane.exec}
	return tm, pane
}

func (p *codexDialogPane) raise() { p.dialog, p.row = true, switchRow }

func (p *codexDialogPane) shownRow() int {
	if p.redraw > 0 && time.Since(p.movedAt) < p.redraw {
		return p.oldRow
	}
	return p.row
}

func (p *codexDialogPane) screen() string {
	if p.dialog {
		rows := []int{p.shownRow()}
		if p.halfDrawn > 0 && len(p.dialogKeys) > 0 {
			p.halfDrawn--
			rows = append(rows, p.oldRow)
		}
		return "• Reply 1.\n\n" + codexModelSwitchDialog(rows...)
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
	labels := []string{"Switch to " + cheaperModel, "Keep current model", "Keep current model (never show again)"}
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
			fields := strings.Fields(r[4])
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
	switch key {
	case "Down":
		if !p.losesDown {
			p.oldRow, p.movedAt = p.shownRow(), time.Now()
			p.row = p.row%dialogRowCount + 1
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
		{"already on Keep", func(pane *codexDialogPane) { pane.row = keepRow }, []string{"Enter"}},
		{"on Keep (never show again)", func(pane *codexDialogPane) { pane.row = keepAlwaysRow }, []string{"Down", "Down", "Enter"}},
		{"drawn late", func(pane *codexDialogPane) { pane.redraw = 700 * time.Millisecond }, []string{"Down", "Enter"}},
		{"half drawn", func(pane *codexDialogPane) { pane.halfDrawn = 1 }, []string{"Down", "Enter"}},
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
					if !errors.Is(err, runtime.ErrPendingInteraction) {
						t.Errorf("delivery = %v, want runtime.ErrPendingInteraction", err)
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
// it word for word sits above a live composer. The first inbound chat is left
// out: it first runs the startup dismissal every provider shares, which answers
// any mention of a rate limit (runtime.ContainsRateLimitDialog).
func TestCodexDeliveryLeavesQuotedDialogAlone(t *testing.T) {
	for name, transcript := range map[string]string{
		"the whole dialog": codexModelSwitchDialog(switchRow),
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
