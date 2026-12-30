package tmux

import (
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gastownhall/gascity/internal/runtime"
)

// A reminder pasted in the middle of a turn is submitted, or taken back, when
// the turn ends, and never counts as a person's draft when gc itself pasted
// every byte in the input line.

// clientBox is a pane whose input line behaves as Claude Code 2.1.358 was
// measured: pastes stand side by side on one row, one of more than two line
// breaks as a numbered placeholder and a shorter one as its text; the text of
// the placeholder at the end pasted again opens that placeholder instead of
// adding a second one; and one Enter submits all of it as one turn.
type clientBox struct {
	*hookPhasePane
	tm     *Tmux
	pieces []boxPiece
	number int
	// stillUntil is when a client that stands still goes on. Until then tmux
	// takes every paste and the screen does not show it.
	stillUntil time.Time
	// draws says that it draws all the same, and only reads no input.
	draws bool
	drew  time.Time
	// columns, when set, is the width its rows break at.
	columns int
	// pace is the time from one paste to the next when it goes on.
	pace time.Duration
	// turnUntil is when the running turn ends. Enters are lost before it.
	turnUntil time.Time
	// goesOnAfter, when set, ends both that long after the next paste.
	goesOnAfter *time.Duration
	// pasteOpensHookPhase is how long a prompt's hooks run from the next paste on.
	pasteOpensHookPhase time.Duration
	// atLook, when set, runs once when gc changes the window's size.
	atLook func()
	// overlay, when set, is what a redraw shows in the input line in place of
	// what is in it.
	overlay *string
	panes   int
	turns   []string
	look    func(string) error
}

type boxPiece struct{ text, shown string }

func newClientBox(t *testing.T) *clientBox {
	t.Helper()
	tm, h := newHookPhasePane(t)
	b := &clientBox{hookPhasePane: h, tm: tm}
	b.afterEnter = func() {
		var turn strings.Builder
		for _, piece := range b.pieces {
			turn.WriteString(piece.text)
		}
		b.turns, b.pieces = append(b.turns, turn.String()), nil
	}
	tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
		b.settle()
		if strings.Contains(strings.Join(args, " "), "resize-window") {
			if b.atLook != nil {
				b.atLook()
				b.atLook = nil
			}
			return "", nil // the window has its size and its setting again
		}
		if format := args[len(args)-1]; strings.Contains(format, "#{window_activity}") {
			return strings.NewReplacer("#{window_height}", "40", "#{window_activity}", strconv.FormatInt(b.drew.Unix(), 10),
				"#{window-size}", "latest", "#{window_panes}", strconv.Itoa(max(1, b.panes))).Replace(format), nil
		}
		out, err := h.exec(args)
		if slices.Contains(args, "C-c") {
			b.pieces = nil
		}
		return out, err
	}}
	return b
}

// settle brings the pane to what it shows now.
func (b *clientBox) settle() {
	if !b.turnUntil.IsZero() {
		over := !time.Now().Before(b.turnUntil)
		b.busy, b.loseEnter = !over, !over
		if over {
			b.turnUntil = time.Time{}
		}
	}
	b.draft = ""
	for i, piece := range b.pieces {
		if !time.Now().Before(b.stillUntil.Add(time.Duration(i) * b.pace)) {
			b.draft += piece.shown
		}
	}
	if b.overlay != nil {
		b.draft = *b.overlay
	}
	if b.draws || !time.Now().Before(b.stillUntil) {
		b.drew = time.Now()
	}
	if b.columns > 0 {
		b.width = b.columns + 2
		var rows []string
		row := ""
		for _, word := range strings.SplitAfter(b.draft, " ") {
			if row != "" && len(row)+len(strings.TrimSpace(word)) > b.columns {
				rows, row = append(rows, strings.TrimSpace(row)), ""
			}
			row += word
		}
		b.draft = strings.Join(append(rows, strings.TrimSpace(row)), "\n")
	}
}

// runTurn starts a turn of the given length that takes no Enter.
func (b *clientBox) runTurn(length time.Duration) { b.turnUntil = time.Now().Add(length) }

func (b *clientBox) land(text string) {
	if b.goesOnAfter != nil {
		b.runTurn(*b.goesOnAfter)
		b.stillUntil, b.goesOnAfter = b.turnUntil, nil
	}
	if b.pasteOpensHookPhase > 0 {
		b.hookUntil, b.pasteOpensHookPhase = time.Now().Add(b.pasteOpensHookPhase), 0
	}
	if last := len(b.pieces) - 1; last >= 0 && b.pieces[last].text == text && b.pieces[last].shown != text {
		b.pieces[last].shown = text
		return
	}
	shown := text
	if lines := claudePastedLineCount(text); lines > 2 {
		b.number++
		shown = fmt.Sprintf("[Pasted text #%d +%d lines]", b.number, lines)
	}
	b.pieces = append(b.pieces, boxPiece{text, shown})
}

// typeAt puts a person's words into the input line in front of piece i.
func (b *clientBox) typeAt(i int, words string) {
	b.pieces = slices.Insert(b.pieces, i, boxPiece{words, words})
}

// attach is a client's arrival, with the hook that voids gc's mark.
func (b *clientBox) attach() { b.attached, b.options[nudgeDraftPayloadOption] = true, "" }

// waiting is a reminder a sender still holds. A one-shot has no id, and no
// sender that comes again.
type waiting struct{ id, text string }

func queuedReminder(id string) waiting {
	return waiting{id, "<system-reminder>\nDeferred reminder\n\n- [mail] for " + id + "\n\nAfter this turn.\nEnd.\n</system-reminder>"}
}

func oneShot(name string) waiting { return oneShotText(queuedReminder(name).text) }

func oneShotText(text string) waiting { return waiting{"", text} }

// deliver is one delivery. It reports whether its sender is told that the
// message arrived.
func (b *clientBox) deliver(t *testing.T, w waiting) (bool, runtime.NudgeDelivery, error) {
	t.Helper()
	d, err := nudgeDeliveryAfterRender(b.tm.deliverNudge(t.Name(), w.text, w.id, func(_, text string, _ time.Duration) (int, error) {
		b.pastes++
		b.land(text)
		return len(text), nil
	}, b.look))
	b.settle()
	t.Logf("%s id=%q submit=%q held=%+v err=%v | draft=%q enters=%d turns=%d", time.Now().Format("15:04:05"), w.id, d.Submit, d.Held, err, b.draft, b.enters, len(b.turns))
	arrived := d.Landed() && (err == nil || errors.Is(err, ErrNudgeSubmitDeliveredUnobserved)) && d.UnconfirmedSubmitError(t.Name()) == nil
	return arrived, d, err
}

// attempt is a delivery whose outcome the test does not look at.
func (b *clientBox) attempt(t *testing.T, w waiting) {
	t.Helper()
	_, _, _ = b.deliver(t, w)
}

// drain is the queue: every 15 seconds each reminder in turn, until all have
// arrived or limit has passed. It returns what is left.
func (b *clientBox) drain(t *testing.T, limit time.Duration, queue ...waiting) []waiting {
	t.Helper()
	for end := time.Now().Add(limit); len(queue) > 0 && time.Now().Before(end); <-time.After(15 * time.Second) {
		queue = slices.DeleteFunc(slices.Clone(queue), func(w waiting) bool {
			arrived, _, _ := b.deliver(t, w)
			if b.turnUntil.IsZero() {
				b.busy = false // the turn it started is over
			}
			if arrived && w.id != "" {
				// The queue ends the reservation of a reminder that has left it.
				p := &Provider{tm: b.tm}
				if err := errors.Join(p.ReleaseNudgeReservation(t.Name(), w.id, true), p.ReleaseNudgeReservation(t.Name(), w.id, false)); err != nil {
					t.Fatal(err)
				}
			}
			return arrived
		})
	}
	return queue
}

// wantEachOnce checks that the session was given every message once, that the
// input line is empty and that no sender waits.
func (b *clientBox) wantEachOnce(t *testing.T, left []waiting, messages ...waiting) {
	t.Helper()
	for _, m := range messages {
		if got := strings.Count(strings.Join(b.turns, "\n"), m.text); got != 1 {
			t.Errorf("the session was given the message of %q %d times, want once", m.id, got)
		}
	}
	if len(left) != 0 || len(b.pieces) != 0 {
		t.Errorf("%d reminders still wait and the input line holds %q; want both empty", len(left), b.draft)
	}
}

// overduePaste leaves first unseen in a client that draws and reads no input
// for still, until the hold on the empty line is past its limit.
func (b *clientBox) overduePaste(t *testing.T, first waiting, still time.Duration) {
	t.Helper()
	b.draws = true
	b.runTurn(still)
	b.stillUntil = b.turnUntil
	if _, d, err := b.deliver(t, first); err != nil || d.Submit != runtime.NudgeSubmitUnconfirmed {
		t.Fatalf("the first paste: %+v, %v", d, err)
	}
	<-time.After(15 * time.Second)
	if _, _, err := b.deliver(t, first); !errors.Is(err, runtime.ErrNudgePasteUnseen) {
		t.Fatalf("the empty line is not held for the first paste: %v", err)
	}
	<-time.After(b.tm.cfg.NudgeUnseenPasteAge)
}

// twoPastes leaves the pastes of first and second side by side in the line of
// a client that goes on, its turn over, shownAfter the second one.
//
// It returns the reminders whose senders come again: they have an id, and were
// not told that the message arrived.
func (b *clientBox) twoPastes(t *testing.T, first, second waiting, shownAfter time.Duration) []waiting {
	t.Helper()
	b.overduePaste(t, first, time.Hour)
	b.goesOnAfter = &shownAfter
	arrived, _, _ := b.deliver(t, second)
	if b.pastes != 2 {
		t.Fatalf("%d pastes, want two", b.pastes)
	}
	if arrived {
		b.busy = false // the turn it started is over
		return retried(first)
	}
	return retried(first, second)
}

func TestNudgeOwnPastesLeaveTheInputLine(t *testing.T) {
	behind := queuedReminder("behind")
	inBubble := func(name string, run func(t *testing.T, b *clientBox)) {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { run(t, newClientBox(t)) })
		})
	}

	// (a) One paste, still in the line when the turn ends.
	for _, first := range []waiting{queuedReminder("queued"), oneShot("one-shot")} {
		kind := map[bool]string{true: "one-shot", false: "queued"}[first.id == ""]
		inBubble("one paste/its Enter is lost in the turn/"+kind, func(t *testing.T, b *clientBox) {
			b.runTurn(3 * time.Minute)
			if arrived, _, _ := b.deliver(t, first); arrived || b.draft == "" {
				t.Fatalf("the paste is not in the line: %q", b.draft)
			}
			b.wantEachOnce(t, b.drain(t, 5*time.Minute, retried(first, behind)...), first, behind)
		})
		inBubble("one paste/shown when the turn ends/"+kind, func(t *testing.T, b *clientBox) {
			b.runTurn(3 * time.Minute)
			b.stillUntil = b.turnUntil
			b.attempt(t, first)
			b.wantEachOnce(t, b.drain(t, 5*time.Minute, retried(first, behind)...), first, behind)
		})
		inBubble("one paste/the client stands still for an hour/"+kind, func(t *testing.T, b *clientBox) {
			b.runTurn(time.Hour)
			b.stillUntil = b.turnUntil
			b.attempt(t, first)
			left := b.drain(t, 50*time.Minute, retried(first, behind)...)
			b.attempt(t, oneShot("another"))
			if b.pastes != 1 {
				t.Errorf("%d pastes into a client that reads none, want one", b.pastes)
			}
			b.wantEachOnce(t, b.drain(t, 20*time.Minute, left...), first, behind)
		})
		inBubble("one paste/shown past the limit, the next one held back by the hook phase/"+kind, func(t *testing.T, b *clientBox) {
			b.overduePaste(t, first, 6*time.Minute)
			b.hookUntil = time.Now().Add(20 * time.Second)
			if arrived, _, err := b.deliver(t, behind); arrived || !errors.Is(err, ErrNudgePromptHookPhase) {
				t.Fatalf("want the next paste held back, got %v", err)
			}
			<-time.After(time.Minute)
			b.wantEachOnce(t, b.drain(t, 5*time.Minute, retried(first, behind)...), first, behind)
		})
		inBubble("one paste/shown past the limit, the next one held back by a permission prompt/"+kind, func(t *testing.T, b *clientBox) {
			b.overduePaste(t, first, 6*time.Minute)
			b.look = func(string) error {
				if strings.HasPrefix(b.options[nudgeDraftPayloadOption], "pending:") {
					return runtime.ErrPendingInteraction // it came up while the paste was staged
				}
				return nil
			}
			if arrived, _, err := b.deliver(t, behind); arrived || !errors.Is(err, runtime.ErrPendingInteraction) {
				t.Fatalf("want the next paste held back, got %v", err)
			}
			b.look = nil
			<-time.After(time.Minute)
			b.wantEachOnce(t, b.drain(t, 5*time.Minute, retried(first, behind)...), first, behind)
		})
	}
	inBubble("one paste/the client goes on while gc looks whether it draws", func(t *testing.T, b *clientBox) {
		first := queuedReminder("queued")
		b.overduePaste(t, first, time.Hour)
		b.draws = false
		b.atLook = func() { b.stillUntil, b.turnUntil = time.Now(), time.Now() }
		b.attempt(t, behind)
		if b.pastes != 1 || b.draft == "" {
			t.Fatalf("pastes=%d line=%q; want nothing pasted over the one that shows now", b.pastes, b.draft)
		}
		b.wantEachOnce(t, b.drain(t, 5*time.Minute, first, behind), first, behind)
	})
	inBubble("one paste/lost in a window of two panes", func(t *testing.T, b *clientBox) {
		first := queuedReminder("queued")
		b.overduePaste(t, first, time.Hour)
		b.draws, b.panes = false, 2 // whose output tmux counts cannot be told
		b.atLook = func() { t.Error("a window of two panes changed its size") }
		b.attempt(t, behind)
		if b.pastes != 2 {
			t.Fatalf("pastes=%d, want the limit to count", b.pastes)
		}
	})
	// Whether a client that draws nothing reads its input, gc cannot tell. The
	// hold says so and names its end, and the first paste keeps its proof.
	inBubble("one paste/the client reads its input and never draws", func(t *testing.T, b *clientBox) {
		first := oneShot("one-shot")
		b.stillUntil = time.Now().Add(48 * time.Hour)
		b.attempt(t, first)
		var said error
		for start := time.Now(); b.pastes == 1; <-time.After(time.Minute) {
			if time.Since(start) > 24*time.Hour {
				t.Fatalf("nothing was pasted in %s, the hold has no end: %v", time.Since(start), said)
			}
			if _, d, err := b.deliver(t, behind); b.pastes == 1 {
				if d.Held == nil || !errors.Is(err, runtime.ErrNudgePasteUnseen) {
					t.Fatalf("delivery=%+v err=%v; want the empty line held", d, err)
				}
				said = err
			}
		}
		named := regexp.MustCompile(`the client draws nothing.* ends at (\S+)`).FindStringSubmatch(said.Error())
		if named == nil {
			t.Fatalf("the hold did not say why it lasted and when it ends: %v", said)
		}
		end, err := time.Parse(time.RFC3339, named[1])
		if late := time.Since(end); err != nil || late < 0 || late > 3*time.Minute {
			t.Errorf("the next paste came %s after the end that the hold named, %s (%v)", late, named[1], err)
		}
		b.stillUntil = time.Now()
		b.wantEachOnce(t, b.drain(t, 10*time.Minute, behind), first, behind)
	})
	// The queue comes again with the message that such a client may have unread.
	// However many holds pass, it gets one copy of each message.
	quietEnd := runtime.NudgeQuietClientFactor * DefaultConfig().NudgeUnseenPasteAge
	for _, first := range []waiting{queuedReminder("queue-A"), {"queue-A", "Run gc hook --claim now."}} {
		kind := map[bool]string{true: "a long one", false: "a short one"}[claudePastedLineCount(first.text) > 2]
		for _, holds := range []int{1, 2, 3, 6} {
			inBubble(fmt.Sprintf("one paste/the client draws nothing for %d holds of its own message/%s", holds, kind), func(t *testing.T, b *clientBox) {
				b.stillUntil = time.Now().Add(48 * time.Hour)
				b.attempt(t, first)
				for range holds {
					b.attempt(t, first)
					<-time.After(quietEnd)
					_, d, err := b.deliver(t, first)
					if b.pastes != 1 || d.Held == nil || !errors.Is(err, runtime.ErrNudgePasteUnseen) || !strings.Contains(err.Error(), "ends when it draws again") {
						t.Fatalf("pastes=%d delivery=%+v err=%v; want one copy, and a hold that says when it ends", b.pastes, d, err)
					}
				}
				b.stillUntil = time.Now()
				b.wantEachOnce(t, b.drain(t, 10*time.Minute, first, behind), first, behind)
			})
			inBubble(fmt.Sprintf("two pastes/the client draws nothing for %d holds of both messages/%s", holds, kind), func(t *testing.T, b *clientBox) {
				second := queuedReminder("queue-B")
				b.stillUntil = time.Now().Add(48 * time.Hour)
				b.attempt(t, first)
				b.attempt(t, second)
				<-time.After(quietEnd)
				b.attempt(t, second)
				for range holds {
					b.attempt(t, first)
					<-time.After(quietEnd)
					b.attempt(t, first)
					b.attempt(t, second)
				}
				if b.pastes != 2 {
					t.Fatalf("%d pastes, want one of each message", b.pastes)
				}
				b.stillUntil = time.Now()
				b.wantEachOnce(t, b.drain(t, 10*time.Minute, first, second, behind), first, second, behind)
			})
		}
		inBubble("one paste/the client draws nothing and paste recovery is off/"+kind, func(t *testing.T, b *clientBox) {
			b.tm.cfg.DisableOpaquePasteRecovery = true
			b.stillUntil = time.Now().Add(48 * time.Hour)
			b.attempt(t, first)
			if left := b.drain(t, 3*quietEnd, first); len(left) != 1 || b.pastes != 1 {
				t.Fatalf("left=%d pastes=%d; want one copy, and its message waiting", len(left), b.pastes)
			}
		})
		inBubble("one paste/lost in a client that draws nothing for hours, then draws/"+kind, func(t *testing.T, b *clientBox) {
			b.stillUntil = time.Now().Add(48 * time.Hour)
			b.attempt(t, first)
			b.attempt(t, first)
			<-time.After(2 * quietEnd)
			b.attempt(t, first)
			b.pieces, b.stillUntil = nil, time.Now()
			b.wantEachOnce(t, b.drain(t, time.Minute, first, behind), first, behind)
		})
	}
	// What another look saw in the line says nothing about a paste that it did
	// not show. That one can still be in the terminal while the line is empty.
	for _, draws := range []bool{false, true} {
		inBubble(fmt.Sprintf("one paste/other text in the line for one look, then none/draws=%t", draws), func(t *testing.T, b *clientBox) {
			first := queuedReminder("queued")
			b.draws, b.stillUntil = draws, time.Now().Add(20*time.Minute)
			b.attempt(t, first)
			words := "another program's words"
			b.overlay = &words
			if _, d, _ := b.deliver(t, behind); d.Held == nil || d.Held.State != "unowned_draft" {
				t.Fatalf("the text does not hold the queue: %+v", d)
			}
			b.overlay = nil
			left := b.drain(t, b.tm.cfg.NudgeUnseenPasteAge-time.Minute, first, behind)
			if b.pastes != 1 {
				t.Errorf("%d pastes over input that is still pending, want one", b.pastes)
			}
			b.stillUntil = time.Now()
			b.wantEachOnce(t, b.drain(t, 10*time.Minute, left...), first, behind)
		})
	}
	// The line showed gc's paste among other text. While a redraw shows none of
	// it, the text and the paste are still there.
	for _, goesOn := range []bool{false, true} {
		inBubble(fmt.Sprintf("one paste/shown among other text, then hidden by a redraw/the client goes on at the look=%t", goesOn), func(t *testing.T, b *clientBox) {
			first := queuedReminder("queued")
			b.stillUntil = time.Now().Add(time.Minute)
			b.attempt(t, first)
			<-time.After(time.Minute)
			b.typeAt(0, "please ")
			if _, d, _ := b.deliver(t, behind); d.Held == nil || d.Held.State != "unowned_draft" {
				t.Fatalf("the row does not hold the queue: %+v", d)
			}
			b.stillUntil = time.Now().Add(b.tm.cfg.NudgeUnseenPasteAge - time.Minute)
			if goesOn {
				b.atLook = func() { b.stillUntil = time.Now() }
			}
			left := b.drain(t, 10*time.Minute, first, behind)
			if len(left) != 2 || b.pastes != 1 || b.enters != 0 || b.draft != "please [Pasted text #1 +7 lines]" {
				t.Fatalf("left=%d pastes=%d enters=%d line=%q; want the row untouched and the queue held", len(left), b.pastes, b.enters, b.draft)
			}
		})
	}
	inBubble("one paste/pasted again at the limit", func(t *testing.T, b *clientBox) {
		first := queuedReminder("queued")
		b.twoPastes(t, first, first, time.Minute)
		b.wantEachOnce(t, b.drain(t, 5*time.Minute, first, behind), first, behind)
	})
	inBubble("one paste/lost, and the next one shown at once", func(t *testing.T, b *clientBox) {
		first, second := queuedReminder("queued"), oneShot("one-shot")
		b.overduePaste(t, first, time.Hour)
		b.pieces, b.stillUntil, b.turnUntil = nil, time.Time{}, time.Now()
		if arrived, d, err := b.deliver(t, second); !arrived {
			t.Fatalf("the paste after a lost one was not submitted: %+v, %v", d, err)
		}
		b.busy = false
		b.wantEachOnce(t, b.drain(t, 5*time.Minute, first, behind), first, second, behind)
	})

	// (b) Two pastes side by side on one row, as measured.
	for _, tc := range []struct {
		name          string
		first, second waiting
	}{
		{"two queued", queuedReminder("queue-A"), queuedReminder("queue-B")},
		{"a queued one and a one-shot", queuedReminder("queue-A"), oneShot("one-shot")},
		{"a one-shot and a queued one", oneShot("one-shot"), queuedReminder("queue-B")},
		{"two one-shots", oneShot("first"), oneShot("second")},
		{"a long one and a short one", queuedReminder("queue-A"), waiting{"", "Run gc hook --claim now."}},
		{"a short one and a long one", waiting{"queue-A", "Run gc hook --claim now."}, queuedReminder("queue-B")},
		{"two short ones", waiting{"queue-A", "Run gc hook --claim now.\n"}, waiting{"", "Finish the turn, then stop."}},
		{"two short queued ones", waiting{"queue-A", "Run gc hook --claim now."}, waiting{"queue-B", "Finish the turn, then stop."}},
	} {
		inBubble("two pastes/"+tc.name+"/shown in the turn, their Enter lost", func(t *testing.T, b *clientBox) {
			b.overduePaste(t, tc.first, time.Hour)
			b.stillUntil = time.Now().Add(time.Second)
			b.runTurn(time.Minute)
			if arrived, _, _ := b.deliver(t, tc.second); arrived || b.enters == 0 || len(b.pieces) != 2 {
				t.Fatalf("want an Enter sent and both pastes still in the line: enters=%d line=%q", b.enters, b.draft)
			}
			b.wantEachOnce(t, b.drain(t, 10*time.Minute, append(retried(tc.second, tc.first), behind)...), tc.first, tc.second, behind)
		})
		inBubble("two pastes/"+tc.name+"/a turn that outlasts the queue's attempts", func(t *testing.T, b *clientBox) {
			b.overduePaste(t, tc.first, time.Hour)
			b.stillUntil = time.Now().Add(time.Second)
			b.runTurn(time.Hour)
			var marks map[string]string
			for poll := range 9 {
				_, d, err := b.deliver(t, tc.second)
				if cause := d.UnconfirmedSubmitError(t.Name()); err != nil || len(b.pieces) != 2 || !errors.Is(cause, runtime.ErrNudgeNotSubmitted) || !errors.Is(cause, runtime.ErrNudgeAwaitsTurnEnd) {
					t.Fatalf("poll %d: err=%v cause=%v line=%q; want the row to wait for the turn", poll, err, cause, b.draft)
				}
				if poll == 0 {
					marks = maps.Clone(b.options)
				} else if !maps.Equal(b.options, marks) {
					t.Fatalf("poll %d changed the row's marks:\n%v\nwere\n%v", poll, b.options, marks)
				}
				<-time.After(15 * time.Second)
			}
			b.turnUntil = time.Now()
			b.wantEachOnce(t, b.drain(t, time.Minute, append(retried(tc.second, tc.first), behind)...), tc.first, tc.second, behind)
		})
		inBubble("two pastes/"+tc.name+"/shown in a hook phase that ends in the wait", func(t *testing.T, b *clientBox) {
			b.overduePaste(t, tc.first, time.Hour)
			b.stillUntil, b.turnUntil = time.Now().Add(time.Second), time.Now()
			b.pasteOpensHookPhase = 8 * time.Second
			if arrived, d, err := b.deliver(t, tc.second); !arrived || len(b.turns) != 1 {
				t.Fatalf("delivery=%+v err=%v turns=%d; want the row submitted once the phase is over", d, err, len(b.turns))
			}
			b.busy = false
			b.wantEachOnce(t, b.drain(t, 10*time.Minute, append(retried(tc.first), behind)...), tc.first, tc.second, behind)
		})
		// A narrow line breaks inside a placeholder as well as between words.
		for columns := 30; columns <= 75; columns += 5 {
			inBubble(fmt.Sprintf("two pastes/%s/%d columns", tc.name, columns), func(t *testing.T, b *clientBox) {
				b.columns = columns
				queue := append(b.twoPastes(t, tc.first, tc.second, time.Minute), behind)
				b.wantEachOnce(t, b.drain(t, 10*time.Minute, queue...), tc.first, tc.second, behind)
			})
		}
		// The client goes on in the second paste's wait for its rendering, right
		// after it, and long after it.
		for _, shownAfter := range []time.Duration{0, 5 * time.Second, 19 * time.Second, 22 * time.Second, time.Minute, 4 * time.Minute} {
			inBubble(fmt.Sprintf("two pastes/%s/shown after %s", tc.name, shownAfter), func(t *testing.T, b *clientBox) {
				queue := append(b.twoPastes(t, tc.first, tc.second, shownAfter), behind)
				b.wantEachOnce(t, b.drain(t, 10*time.Minute, queue...), tc.first, tc.second, behind)
			})
		}
	}
	// Only a row of gc's pastes in a running turn waits for the end of it. The
	// queue counts every other unsubmitted paste as a failed attempt.
	for _, tc := range []struct {
		name  string
		row   bool // an earlier paste stands before it
		set   func(b *clientBox)
		waits bool
	}{
		{"a row in a turn", true, func(b *clientBox) { b.runTurn(time.Hour) }, true},
		{"a row in a hook phase longer than the wait", true, func(b *clientBox) { b.pasteOpensHookPhase = time.Hour }, true},
		{"a row in an idle pane that takes no Enter", true, func(b *clientBox) { b.loseEnter = true }, false},
		{"a row that an interrupt takes out of the line in a turn", true, func(b *clientBox) {
			b.runTurn(time.Hour)
			pane, cut := b.tm.exec, false
			b.tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
				if !cut && b.enters == 2 && slices.Contains(args, "show-options") && args[len(args)-1] == nudgeEarlierPastesOption {
					cut = true // the delivery has read the line for the last time
					b.pieces = nil
					b.options[nudgeDraftPayloadOption] = resetNudgePayload(runtime.NudgePayloadDigest(queuedReminder("queue-B").text), "queue-B")
				}
				return pane.execute(args)
			}}
		}, false},
		{"a row in a turn of hours whose footer does not say so", true, func(b *clientBox) {
			b.loseEnter, b.transcript = true, []string{"✶ Fixing the build… (1h 2m 40s · ↓ 108.6k tokens)", "  ⎿  Tip: a tip"}
		}, true},
		{"a row in a turn whose signs are gone at the last looks", true, func(b *clientBox) {
			b.runTurn(time.Hour)
			pane := b.tm.exec
			b.tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
				if b.options[retainedNudgeOption("queue-B")] != "" {
					b.turnUntil, b.busy = time.Time{}, false
				}
				return pane.execute(args)
			}}
		}, true},
		{"a row in an idle pane that takes no Enter and quotes the busy words", true, func(b *clientBox) {
			b.loseEnter, b.transcript = true, idlePromptQuotingBoth
		}, false},
		{"a row in a turn whose only sign is above a task", true, func(b *clientBox) {
			b.loseEnter, b.transcript = true, []string{"✶ Fixing the build… (1h 2m 40s · ↓ 108.6k tokens)", "  ⎿  ☐ Wait for build… (step 2 of 3)"}
		}, true},
		{"a row in a turn whose only sign is above a list of tasks", true, func(b *clientBox) {
			b.loseEnter, b.transcript = true, []string{"✶ Fixing the build… (1h 2m 40s · ↓ 108.6k tokens)", "  ⎿  ☒ Read the log", "     ☐ Wait for build… (step 2 of 3)", "     ☐ Run the tests", "     ☐ Push", "", "                    ◐ medium · /effort"}
		}, true},
		{"a row in a turn whose only sign is the busy words above the line", true, func(b *clientBox) {
			b.loseEnter, b.transcript = true, []string{"⏺ Reading the log.", "", "esc to interrupt"}
		}, true},
		{"a row in an idle pane whose last output ends in the busy words", true, func(b *clientBox) {
			b.loseEnter, b.transcript = true, []string{"⏺ The row above the line reads", "  esc to interrupt", ""}
		}, false},
		{"a row in an idle pane with the busy words above a finished turn", true, func(b *clientBox) {
			b.loseEnter, b.transcript = true, []string{"esc to interrupt", "✻ Worked for 4s", ""}
		}, false},
		{"one paste in a turn", false, func(b *clientBox) { b.runTurn(time.Hour) }, false},
		{"one paste in a hook phase longer than the wait", false, func(b *clientBox) { b.pasteOpensHookPhase = time.Hour }, false},
	} {
		inBubble("what waits for the end of a turn/"+tc.name, func(t *testing.T, b *clientBox) {
			if tc.row {
				b.overduePaste(t, queuedReminder("queue-A"), time.Hour)
				b.turnUntil = time.Now()
				b.settle()
			}
			b.stillUntil = time.Now().Add(time.Second)
			tc.set(b)
			_, d, err := b.deliver(t, queuedReminder("queue-B"))
			if cause := d.UnconfirmedSubmitError(t.Name()); err != nil || !errors.Is(cause, runtime.ErrNudgeSubmitUnconfirmed) || errors.Is(cause, runtime.ErrNudgeAwaitsTurnEnd) != tc.waits {
				t.Fatalf("delivery=%+v err=%v cause=%v; want it unsubmitted, waits=%t", d, err, cause, tc.waits)
			}
		})
	}
	inBubble("two pastes/two short ones, and only the second's owner comes again", func(t *testing.T, b *clientBox) {
		first, second := waiting{"", "Run gc hook --claim now."}, waiting{"queue-B", "Finish the turn, then stop."}
		b.overduePaste(t, first, time.Hour)
		b.stillUntil = time.Now().Add(time.Second)
		b.runTurn(time.Minute)
		if arrived, _, _ := b.deliver(t, second); arrived || len(b.pieces) != 2 {
			t.Fatalf("want both pastes still in the line: %q", b.draft)
		}
		b.wantEachOnce(t, b.drain(t, 5*time.Minute, second), first, second)
	})
	inBubble("two pastes/of two gc processes without a shared lock", func(t *testing.T, b *clientBox) {
		first, second := queuedReminder("queue-A"), oneShot("one-shot")
		b.runTurn(time.Minute)
		other, raced := NewTmux(), false
		pane := b.tm.exec
		other.exec = pane
		b.tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
			if !raced && slices.Contains(args, "show-hooks") {
				raced = true // the line was read as empty, and nothing is staged yet
				if err := errors.Join(other.stageNudgeDraftProvenance("%0", first.text, first.id), other.confirmNudgeDraftProvenance("%0", first.text)); err != nil {
					t.Fatal(err)
				}
				b.land(first.text)
			}
			return pane.execute(args)
		}}
		b.attempt(t, second)
		if want := "[Pasted text #1 +7 lines][Pasted text #2 +7 lines]"; !raced || b.draft != want {
			t.Fatalf("input line = %q, want %q", b.draft, want)
		}
		b.wantEachOnce(t, b.drain(t, 10*time.Minute, first, behind), first, second, behind)
	})

	for _, shownAfter := range []time.Duration{0, 5 * time.Second, time.Minute} {
		for _, pace := range []time.Duration{50 * time.Millisecond, 200 * time.Millisecond, 500 * time.Millisecond, 1500 * time.Millisecond} {
			inBubble(fmt.Sprintf("two pastes/shown after %s, one %s after the other", shownAfter, pace), func(t *testing.T, b *clientBox) {
				first, second := queuedReminder("queue-A"), oneShot("one-shot")
				b.pace = pace
				queue := append(b.twoPastes(t, first, second, shownAfter), behind)
				b.wantEachOnce(t, b.drain(t, 10*time.Minute, queue...), first, second, behind)
			})
		}
		inBubble(fmt.Sprintf("two pastes/the first is lost, the second is shown after %s", shownAfter), func(t *testing.T, b *clientBox) {
			first, second := queuedReminder("queue-A"), oneShot("one-shot")
			b.overduePaste(t, first, time.Hour)
			b.pieces, b.goesOnAfter = nil, &shownAfter
			b.attempt(t, second)
			b.busy = b.busy && len(b.turns) == 0
			b.wantEachOnce(t, b.drain(t, 10*time.Minute, first, behind), first, second, behind)
		})
	}
	// The client takes the Enter that a delivery sent in vain, before or inside
	// the retry of the paste's own sender: at each of its looks at the line.
	for look := range 12 {
		inBubble(fmt.Sprintf("two pastes/their Enter is taken at look %d of the second's retry", look), func(t *testing.T, b *clientBox) {
			first, second := queuedReminder("queue-A"), queuedReminder("queue-B")
			b.overduePaste(t, first, time.Hour)
			b.stillUntil = time.Time{}
			b.pieces = nil // shown together with the next paste
			pane, looks := b.tm.exec, -1
			b.tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
				if strings.Contains(strings.Join(args, " "), "capture-pane") && looks >= 0 {
					if looks == look && len(b.pieces) > 0 {
						b.afterEnter()
					}
					looks++
				}
				return pane.execute(args)
			}}
			b.stillUntil = time.Now().Add(time.Second)
			b.land(first.text)
			if arrived, _, _ := b.deliver(t, second); arrived || b.enters == 0 || len(b.pieces) != 2 {
				t.Fatalf("want an Enter sent and both pastes still in the line: enters=%d line=%q", b.enters, b.draft)
			}
			looks = 0
			b.runTurn(time.Minute)
			b.wantEachOnce(t, b.drain(t, 10*time.Minute, second, first, behind), first, second, behind)
		})
	}
	inBubble("two pastes/a later delivery meets the first a second before the second", func(t *testing.T, b *clientBox) {
		first, second := queuedReminder("queue-A"), oneShot("one-shot")
		b.twoPastes(t, first, second, time.Hour)
		b.pace = time.Second
		b.stillUntil, b.turnUntil = time.Now(), time.Now()
		b.wantEachOnce(t, b.drain(t, 10*time.Minute, behind, first), first, second, behind)
	})
	threePastes := func(t *testing.T, b *clientBox, first, second, third waiting) {
		t.Helper()
		b.twoPastes(t, first, second, time.Hour)
		if _, _, err := b.deliver(t, first); !errors.Is(err, runtime.ErrNudgePasteUnseen) {
			t.Fatalf("the empty line is not held for the second paste: %v", err)
		}
		<-time.After(b.tm.cfg.NudgeUnseenPasteAge)
		b.attempt(t, third)
		if b.pastes != 3 {
			t.Fatalf("%d pastes, want three", b.pastes)
		}
		b.stillUntil, b.turnUntil = time.Time{}, time.Now()
	}
	inBubble("two pastes/a third behind them", func(t *testing.T, b *clientBox) {
		first, second, third := queuedReminder("queue-A"), oneShot("one-shot"), queuedReminder("queue-C")
		threePastes(t, b, first, second, third)
		b.wantEachOnce(t, b.drain(t, 10*time.Minute, first, third, behind), first, second, third, behind)
	})
	inBubble("many pastes/none is shown until gc's record of them is full", func(t *testing.T, b *clientBox) {
		pane := b.tm.exec
		b.tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
			if len(strings.Join(args, " ")) > 16000 {
				return "", errors.New("command too long") // tmux takes 16 KiB
			}
			return pane.execute(args)
		}}
		b.draws, b.stillUntil = true, time.Now().Add(1000*time.Hour)
		var sent []waiting
		held := errors.New("not held")
		for i := 0; ; i++ {
			next := oneShot(fmt.Sprintf("one-shot-%d", i))
			if i%2 == 0 {
				next = queuedReminder(fmt.Sprintf("queued-%d", i))
			}
			pastes := b.pastes
			if i > 0 {
				_, _, held = b.deliver(t, next) // the hold on the empty line begins
				<-time.After(b.tm.cfg.NudgeUnseenPasteAge)
			}
			if b.attempt(t, next); b.pastes == pastes {
				break
			}
			if sent = append(sent, next); len(sent) == 250 {
				t.Fatalf("%d pastes that nothing showed, and %d bytes on record of them; want a limit", len(sent), len(b.options[nudgeEarlierPastesOption]))
			}
		}
		if !errors.Is(held, runtime.ErrNudgePasteUnseen) || !strings.Contains(held.Error(), "no room") {
			t.Fatalf("the hold after %d pastes does not say from its beginning that it has no end in time: %v", len(sent), held)
		}
		record := maps.Clone(b.options)
		if left := b.drain(t, time.Hour, behind); len(left) != 1 || b.pastes != len(sent) || !maps.Equal(b.options, record) {
			t.Fatalf("left=%d pastes=%d (were %d) options=%v (were %v); want nothing pasted and nothing dropped", len(left), b.pastes, len(sent), b.options, record)
		}
		// Somebody who attaches ends the hold as well.
		b.attach()
		b.attached = false
		if b.attempt(t, behind); b.pastes != len(sent)+1 {
			t.Fatalf("pastes=%d after a client attached, want one more than %d", b.pastes, len(sent))
		}
		b.pieces, b.options, b.pastes = b.pieces[:len(sent)], maps.Clone(record), len(sent)

		b.stillUntil = time.Now()
		b.wantEachOnce(t, b.drain(t, 10*time.Minute, append(retried(sent...), behind)...), append(sent, behind)...)
	})
	inBubble("two pastes/the first again behind them does not run twice", func(t *testing.T, b *clientBox) {
		first, second := queuedReminder("queue-A"), oneShot("one-shot")
		threePastes(t, b, first, second, first)
		if left := b.drain(t, 10*time.Minute, first, behind); len(left) != 2 || len(b.turns) != 0 || len(b.pieces) != 3 {
			t.Fatalf("left=%d turns=%d line=%q; want the row held as before", len(left), len(b.turns), b.draft)
		}
	})
	inBubble("two pastes/a client attaches right after their Enter", func(t *testing.T, b *clientBox) {
		first, second := queuedReminder("queue-A"), oneShot("one-shot")
		pane := b.tm.exec
		b.tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
			if len(b.turns) == 1 && args[len(args)-1] == nudgeEarlierPastesOption {
				b.attach()
			}
			return pane.execute(args)
		}}
		b.twoPastes(t, first, second, 5*time.Second)
		if !b.attached {
			t.Fatal("no client attached")
		}
		b.wantEachOnce(t, b.drain(t, 5*time.Minute, first, behind), first, second, behind)
	})
	inBubble("two pastes/an interrupt empties the line", func(t *testing.T, b *clientBox) {
		first, second := queuedReminder("queue-A"), queuedReminder("queue-B")
		b.twoPastes(t, first, second, time.Hour)
		b.stillUntil = time.Time{}
		b.attempt(t, behind) // gc sees both
		if err := b.tm.resetPaneInput("%0", "send-keys", "-t", "%0", "C-c"); err != nil || len(b.pieces) != 0 {
			t.Fatalf("interrupt: err=%v line=%q", err, b.draft)
		}
		b.turnUntil = time.Now()
		b.wantEachOnce(t, b.drain(t, 10*time.Minute, first, second, behind), first, second, behind)
	})
	for _, second := range []waiting{queuedReminder("queue-B"), oneShot("one-shot")} {
		for _, died := range []bool{false, true} {
			inBubble(fmt.Sprintf("two pastes/their Enter is taken late/second id=%q/gc died=%t", second.id, died), func(t *testing.T, b *clientBox) {
				first := queuedReminder("queue-A")
				b.overduePaste(t, first, time.Hour)
				b.stillUntil = time.Time{}
				b.pieces = nil // shown together with the next paste
				b.stillUntil = time.Now().Add(time.Second)
				b.land(first.text)
				pane, enters := b.tm.exec, b.enters
				b.tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
					if died && b.enters > enters {
						return "", errors.New("gc is gone: no command of it reaches tmux")
					}
					return pane.execute(args)
				}}
				if arrived, _, _ := b.deliver(t, second); arrived || b.enters == enters || len(b.pieces) != 2 {
					t.Fatalf("want an Enter sent and both pastes still in the line: enters=%d line=%q", b.enters, b.draft)
				}
				b.tm = NewTmux() // another gc process comes next
				b.tm.exec = pane
				b.afterEnter() // the client takes the Enter now
				b.turnUntil = time.Now()
				pastes := b.pastes
				b.wantEachOnce(t, b.drain(t, 10*time.Minute, append(retried(first, second), behind)...), first, second, behind)
				if got := b.pastes - pastes; got != 1 {
					t.Errorf("%d pastes after the Enter, want only the one behind", got)
				}
			})
		}
	}
	// A withdrawn reminder must not run, and one Enter submits the whole row.
	for _, seen := range []bool{false, true} {
		for _, who := range []string{"queue-A", "queue-B"} {
			for _, how := range []string{"withdrawn", "withdrawal pending"} {
				inBubble(fmt.Sprintf("two pastes/%s %s/seen=%t", who, how, seen), func(t *testing.T, b *clientBox) {
					first, second := queuedReminder("queue-A"), queuedReminder("queue-B")
					b.twoPastes(t, first, second, time.Hour)
					if seen {
						b.stillUntil = time.Time{}
						b.attempt(t, behind)
					}
					pending := true
					b.tm.cfg.NudgeReservationInvalidated = func(_, id string) (bool, error) { return pending && id == who, nil }
					if how == "withdrawn" {
						if err := (&Provider{tm: b.tm}).ReleaseNudgeReservation(t.Name(), who, true); err != nil {
							t.Fatal(err)
						}
						pending = false
					}
					b.stillUntil, b.turnUntil = time.Time{}, time.Now()
					b.settle()
					line, enters := b.draft, b.enters
					left := slices.DeleteFunc([]waiting{first, second, behind}, func(w waiting) bool { return w.id == who })
					if got := b.drain(t, 15*time.Minute, left...); len(got) != len(left) || b.enters != enters || b.draft != line {
						t.Fatalf("enters=%d (was %d) line=%q (was %q); want the row with a withdrawn reminder untouched", b.enters, enters, b.draft, line)
					}
				})
			}
		}
	}
	inBubble("two pastes/an owner gives up without a withdrawal", func(t *testing.T, b *clientBox) {
		first, second := queuedReminder("queue-A"), oneShot("one-shot")
		b.twoPastes(t, first, second, time.Hour)
		if err := (&Provider{tm: b.tm}).ReleaseNudgeReservation(t.Name(), first.id, false); err != nil {
			t.Fatal(err)
		}
		b.stillUntil, b.turnUntil = time.Time{}, time.Now()
		b.wantEachOnce(t, b.drain(t, 10*time.Minute, behind), first, second, behind)
		if got := b.options[recoveredNudgeOption(first.id)]; got != "" {
			t.Errorf("a receipt %q is left for an owner that is gone; it would swallow the next message under that id", got)
		}
	})
	inBubble("two pastes/paste recovery is off", func(t *testing.T, b *clientBox) {
		b.tm.cfg.DisableOpaquePasteRecovery = true
		first, second := queuedReminder("queue-A"), queuedReminder("queue-B")
		b.twoPastes(t, first, second, time.Minute)
		if left := b.drain(t, 10*time.Minute, first, second, behind); len(left) != 3 || len(b.turns) != 0 || len(b.pieces) != 2 {
			t.Fatalf("left=%d turns=%d line=%q; want the row held as before", len(left), len(b.turns), b.draft)
		}
	})
	t.Run("two pastes/another provider keeps no list", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tm, pane := newRecoveryPane(t)
			tm.cfg.NudgeReservationInvalidated = func(string, string) (bool, error) { return false, nil }
			tm.exec = &fakeExecutor{fn: func(args []string) (string, error) {
				if strings.Contains(strings.Join(args, " "), nudgeEarlierPastesOption) {
					t.Errorf("tmux command on a Codex pane: %q", args)
				}
				if slices.Contains(args, "show-environment") && args[len(args)-1] == "GC_PROVIDER" {
					return "GC_PROVIDER=codex", nil
				}
				out, err := pane.exec(args)
				return strings.Replace(out, "❯", "›", 1), err
			}}
			if d, err := tm.nudgeSessionDeliveryWithIdentity(t.Name(), "one", "queue-A", pane.paste("")); err != nil || !d.Landed() {
				t.Fatalf("delivery=%+v err=%v", d, err)
			}
			// The pane had a Claude Code before, whose list was left behind.
			pane.options[nudgeEarlierPastesOption] = "cut short"
			pane.options[nudgeDraftIdentityOption] = runtime.NudgePayloadDigest("one") + ":queue-B"
			for _, id := range []string{"queue-A", "queue-B"} {
				for _, invalidate := range []bool{true, false} {
					if err := (&Provider{tm: tm}).ReleaseNudgeReservation(t.Name(), id, invalidate); err != nil {
						t.Errorf("release of %s, invalidate=%t: %v", id, invalidate, err)
					}
				}
			}
			if got := pane.options[nudgeDraftIdentityOption]; got != runtime.NudgePayloadDigest("one")+":" {
				t.Errorf("retry owner after its release = %q, want none", got)
			}
		})
	})

	// (c) The box was cleared by hand, with keys and no client, after (b).
	for _, words := range []string{"", " a person's words "} {
		name := map[bool]string{true: "cleared by hand/gc's pastes alone", false: "cleared by hand/words between gc's pastes"}[words == ""]
		inBubble(name, func(t *testing.T, b *clientBox) {
			first, second := queuedReminder("queue-A"), queuedReminder("queue-B")
			b.twoPastes(t, first, second, time.Hour)
			b.stillUntil = time.Time{}
			if words != "" {
				b.typeAt(1, words)
			}
			if arrived, d, _ := b.deliver(t, behind); arrived || d.Held == nil {
				t.Fatalf("the full line does not hold the queue: %+v", d)
			}
			b.pieces, b.turnUntil = nil, time.Now()
			b.wantEachOnce(t, b.drain(t, time.Minute, first, second, behind), first, second, behind)
		})
	}
	inBubble("cleared by hand/the next paste is not shown", func(t *testing.T, b *clientBox) {
		first, second := queuedReminder("queue-A"), queuedReminder("queue-B")
		b.twoPastes(t, first, second, time.Hour)
		b.stillUntil = time.Time{}
		b.attempt(t, behind)
		b.pieces = nil
		b.stillUntil, b.turnUntil = time.Now().Add(time.Hour), time.Now()
		if arrived, d, err := b.deliver(t, first); arrived || err != nil || d.Submit != runtime.NudgeSubmitUnconfirmed {
			t.Fatalf("the paste after the clear: %+v, %v", d, err)
		}
		b.pieces, b.stillUntil = nil, time.Time{} // it is lost, which nothing on the pane shows
		cleared := time.Now()
		b.wantEachOnce(t, b.drain(t, 10*time.Minute, first, second, behind), first, second, behind)
		if waited := time.Since(cleared); waited > b.tm.cfg.NudgeUnseenPasteAge+time.Minute {
			t.Errorf("the queue waited %s on an empty line, want no more than its limit", waited)
		}
	})

	// (d) What gc cannot prove to be its own stays, and holds the queue.
	untouched := func(t *testing.T, b *clientBox, queue ...waiting) {
		t.Helper()
		b.stillUntil, b.turnUntil = time.Time{}, time.Now()
		b.settle()
		line, enters, pastes := b.draft, b.enters, b.pastes
		if left := b.drain(t, 16*time.Minute, queue...); len(left) != len(queue) || b.draft != line || b.enters != enters || b.pastes != pastes {
			t.Fatalf("left=%d draft=%q (was %q) enters=%d (was %d) pastes=%d (was %d); want the line untouched and the queue held", len(left), b.draft, line, b.enters, enters, b.pastes, pastes)
		}
	}
	for _, texts := range [][2]string{
		{"Run gc hook --claim now.", "Finish the turn, then stop."},
		{queuedReminder("queue-A").text, "Finish the turn, then stop."},
		{"Run gc hook --claim now.", queuedReminder("queue-B").text},
	} {
		inBubble(fmt.Sprintf("a person's text/a line break between %.12q and %.12q", texts[0], texts[1]), func(t *testing.T, b *clientBox) {
			b.twoPastes(t, waiting{"queue-A", texts[0]}, waiting{"", texts[1]}, time.Hour)
			b.typeAt(1, "\n")
			untouched(t, b, waiting{"queue-A", texts[0]}, behind)
		})
	}
	// A row on record is gc's only as a whole.
	for gone, pastes := range [][2]waiting{
		{queuedReminder("queue-A"), oneShotText("Run gc hook --claim now.")},
		{oneShotText("Run gc hook --claim now."), queuedReminder("queue-B")},
	} {
		inBubble(fmt.Sprintf("a person's text/piece %d is taken out of a row on record", gone), func(t *testing.T, b *clientBox) {
			queue := append(b.twoPastes(t, pastes[0], pastes[1], time.Hour), behind)
			b.stillUntil = time.Time{}
			b.attempt(t, behind) // gc sees both
			b.pieces = slices.Delete(b.pieces, gone, gone+1)
			untouched(t, b, queue...)
		})
	}
	mine := func(text string) boxPiece { return boxPiece{text, text} }
	for _, tc := range []struct {
		name string
		edit func(b *clientBox)
	}{
		{"words in front", func(b *clientBox) { b.typeAt(0, "please ") }},
		{"words between", func(b *clientBox) { b.typeAt(1, " and ") }},
		{"one space between", func(b *clientBox) { b.typeAt(1, " ") }},
		{"a line break between", func(b *clientBox) { b.typeAt(1, "\n") }},
		{"words behind", func(b *clientBox) { b.typeAt(2, " go on") }},
		{"a paste of the same size in front", func(b *clientBox) { b.pieces = slices.Insert(b.pieces, 0, mine("[Pasted text #9 +7 lines]")) }},
		{"a paste of the same size between", func(b *clientBox) { b.pieces = slices.Insert(b.pieces, 1, mine("[Pasted text #9 +7 lines]")) }},
		{"a paste of the same size behind", func(b *clientBox) { b.pieces = append(b.pieces, mine("[Pasted text #3 +7 lines]")) }},
		{"a paste of the same size in place of the second", func(b *clientBox) { b.pieces[1] = mine("[Pasted text #3 +7 lines]") }},
		{"a paste of another size in place of the first", func(b *clientBox) { b.pieces[0] = mine("[Pasted text #1 +8 lines]") }},
		{"words in place of the first", func(b *clientBox) { b.pieces[0] = mine("a person's words") }},
		{"a paste of another size in place of the second", func(b *clientBox) { b.pieces[1] = mine("[Pasted text #2 +8 lines]") }},
		{"an image in place of the second", func(b *clientBox) { b.pieces[1] = mine("[Image #2]") }},
		{"words in place of both", func(b *clientBox) { b.pieces = []boxPiece{mine("a person's words")} }},
		{"a client is attached", func(b *clientBox) { b.attach() }},
		{"a client was attached", func(b *clientBox) { b.attach(); b.attached = false }},
	} {
		for _, seen := range []bool{false, true} {
			when := map[bool]string{false: "before gc saw its pastes", true: "after gc saw its pastes"}[seen]
			inBubble("a person's text/"+tc.name+"/"+when, func(t *testing.T, b *clientBox) {
				first, second := queuedReminder("queue-A"), oneShot("one-shot")
				b.twoPastes(t, first, second, time.Hour)
				if seen {
					b.stillUntil = time.Time{}
					b.attempt(t, behind)
				}
				tc.edit(b)
				b.stillUntil, b.turnUntil = time.Time{}, time.Now()
				b.settle()
				line, enters, pastes := b.draft, b.enters, b.pastes
				// Past the age of a retry owner's reservation and of an unseen paste.
				for end := time.Now().Add(16 * time.Minute); time.Now().Before(end); <-time.After(2 * time.Minute) {
					for _, w := range []waiting{first, behind, oneShot("another")} {
						arrived, d, err := b.deliver(t, w)
						if arrived || d.Held == nil || !errors.Is(err, ErrNudgeDraftDeferred) || b.draft != line || b.enters != enters || b.pastes != pastes {
							t.Fatalf("held=%+v err=%v draft=%q (was %q) enters=%d (was %d) pastes=%d (was %d); want the line untouched and the queue held", d.Held, err, b.draft, line, b.enters, enters, b.pastes, pastes)
						}
					}
				}
			})
		}
	}
}

// retried leaves out the one-shots: nobody sends one again.
func retried(all ...waiting) []waiting {
	return slices.DeleteFunc(slices.Clone(all), func(w waiting) bool { return w.id == "" })
}
