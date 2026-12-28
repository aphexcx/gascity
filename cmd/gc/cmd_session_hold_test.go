package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/mail"
	"github.com/gastownhall/gascity/internal/mail/beadmail"
	"github.com/gastownhall/gascity/internal/nudgequeue"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/worker"
)

type replayTestHandle struct {
	worker.Handle
	calls               []string
	answer              bool
	waitCount, failWait int
	firstResult         worker.NudgeResult
	firstErr            error
}

func (h *replayTestHandle) WaitForIdle(context.Context, string, time.Duration) error {
	h.calls = append(h.calls, "idle")
	h.waitCount++
	if h.waitCount == h.failWait {
		return context.DeadlineExceeded
	}
	return nil
}

func (h *replayTestHandle) Nudge(_ context.Context, req worker.NudgeRequest) (worker.NudgeResult, error) {
	h.calls = append(h.calls, req.Text)
	if req.Text == "first" {
		return h.firstResult, h.firstErr
	}
	return worker.NudgeResult{Delivered: true}, nil
}

func (h *replayTestHandle) Transcript(context.Context, worker.TranscriptRequest) (*worker.TranscriptResult, error) {
	content, err := json.Marshal(struct {
		Content string `json:"content"`
	}{h.calls[1]})
	if err != nil {
		return nil, err
	}
	entries := []*worker.TranscriptEntry{{Type: "user", Message: content}}
	if h.answer {
		entries = append(entries, &worker.TranscriptEntry{Type: "assistant", Message: json.RawMessage(`{"content":"ready"}`)})
	}
	return &worker.TranscriptResult{Session: &worker.TranscriptSession{Messages: entries}}, nil
}

func TestSessionHoldReplayWaitsForAnswerAndIdle(t *testing.T) {
	header := nudgequeue.ReplayTurn{ID: "token", Header: true, Message: "summary"}
	h := &replayTestHandle{}
	if err := sendHoldTurn(t.Context(), "example", h, h, header); err == nil {
		t.Fatal("accepted terminal paste without a model response")
	}
	h = &replayTestHandle{answer: true}
	for _, turn := range []nudgequeue.ReplayTurn{header, {ID: "second", Message: "payload"}} {
		if err := sendHoldTurn(t.Context(), "example", h, h, turn); err != nil {
			t.Fatal(err)
		}
	}
	if len(h.calls) != 6 || !strings.Contains(h.calls[1], "token") || !slices.Equal(h.calls[2:], []string{"idle", "idle", "payload", "idle"}) {
		t.Fatalf("calls: %q", h.calls)
	}
}

func TestSessionHoldReplayPasteBoundary(t *testing.T) {
	landed := worker.NudgeResult{Delivered: true}
	for _, tc := range []struct {
		name             string
		wait             int
		result           worker.NudgeResult
		sendErr, wantErr error
		sent             bool
	}{
		// The header accounts for the first two idle waits.
		{"busy before paste", 3, landed, nil, context.DeadlineExceeded, false},
		{"paste failed", 0, worker.NudgeResult{}, context.Canceled, context.Canceled, false},
		{"partial paste", 0, worker.NudgeResult{Delivered: true, Bytes: 2}, nil, nil, false},
		{"queued", 0, worker.NudgeResult{Queued: true}, nil, nil, false},
		{"busy after paste", 4, landed, nil, context.DeadlineExceeded, true},
		{"unconfirmed submit", 0, worker.NudgeResult{Bytes: len("first"), Submit: runtime.NudgeSubmitUnconfirmed}, nil, runtime.ErrNudgeSubmitUnconfirmed, true},
		{"still in input", 0, worker.NudgeResult{Delivered: true, Submit: runtime.NudgeSubmitNotSubmitted}, nil, runtime.ErrNudgeNotSubmitted, true},
		{"error with full paste", 0, landed, context.Canceled, context.Canceled, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, now := t.TempDir(), time.Now().UTC()
			if err := nudgequeue.SetSessionHold(dir, "target", "paused", now); err != nil {
				t.Fatal(err)
			}
			for _, text := range []string{"first", "second"} {
				item := nudgequeue.HeldDelivery{SessionID: "target", Message: text, Source: "chat", CreatedAt: now}
				if held, err := nudgequeue.HoldDelivery(dir, item); !held || err != nil {
					t.Fatalf("hold %q: %t, %v", text, held, err)
				}
			}
			release := func(h *replayTestHandle) error {
				return nudgequeue.ReleaseSessionHold(dir, "target", now, func(turn nudgequeue.ReplayTurn) error {
					return sendHoldTurn(t.Context(), "example", h, h, turn)
				})
			}
			h := &replayTestHandle{answer: true, failWait: tc.wait, firstResult: tc.result, firstErr: tc.sendErr}
			if err := release(h); err == nil || tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("release error = %v, want %v", err, tc.wantErr)
			}
			state, err := nudgequeue.LoadState(dir)
			if err != nil {
				t.Fatal(err)
			}
			hold := state.SessionHolds["target"]
			if hold == nil || slices.Contains(h.calls, "second") {
				t.Fatalf("release continued past error: %q", h.calls)
			}
			want := []string{"first", "second"}
			if tc.sent {
				want = want[1:]
				if len(state.HoldHistory) != 1 || state.HoldHistory[0].Message != "first" || state.HoldHistory[0].Outcome != "replayed" {
					t.Errorf("missing replay record: %+v", state.HoldHistory)
				}
			}
			if len(hold.Pending) != len(want) || len(state.HoldHistory)+len(hold.Pending) != 2 {
				t.Errorf("pending = %+v, history = %+v", hold.Pending, state.HoldHistory)
			}
			retry := &replayTestHandle{answer: true, firstResult: landed}
			if err := release(retry); err != nil {
				t.Fatal(err)
			}
			got := slices.DeleteFunc(retry.calls, func(s string) bool { return s == "idle" || strings.Contains(s, "[session release ") })
			if !slices.Equal(got, want) {
				t.Fatalf("retry pasted %q, want %q", got, want)
			}
		})
	}
}

func TestSessionHoldFreezesOrdinaryQueue(t *testing.T) {
	dir := t.TempDir()
	now := time.Now().UTC()
	if err := nudgequeue.SetSessionHold(dir, "target", "offline", now); err != nil {
		t.Fatal(err)
	}
	state, err := nudgequeue.LoadState(dir)
	if err != nil {
		t.Fatal(err)
	}
	item := queuedNudge{ID: "existing", SessionID: "target", ExpiresAt: now.Add(time.Hour)}
	state.Pending = []queuedNudge{item}
	if err := pruneExpiredQueuedNudges(&state, nil, now.Add(72*time.Hour), now.Add(73*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if len(state.Pending) != 1 || len(state.Dead) != 0 {
		t.Fatalf("expired during hold: %+v", state)
	}
}

func TestSessionHoldInterceptsAllNudgeModes(t *testing.T) {
	dir := t.TempDir()
	target := nudgeTarget{cityPath: dir, sessionID: "target", sessionName: "example"}
	if err := nudgequeue.SetSessionHold(dir, target.sessionID, "unavailable", time.Now()); err != nil {
		t.Fatal(err)
	}
	fake := runtime.NewFake()
	for _, mode := range []nudgeDeliveryMode{nudgeDeliveryImmediate, nudgeDeliveryWaitIdle, nudgeDeliveryQueue} {
		var stdout, stderr bytes.Buffer
		if code := deliverSessionNudgeWithWorker(target, nil, fake, string(mode), mode, false, &stdout, &stderr); code != 0 {
			t.Fatalf("%s: %d, %s", mode, code, stderr.String())
		}
	}
	if len(fake.Calls) != 0 {
		t.Fatalf("held target contacted runtime: %+v", fake.Calls)
	}
	claimed, err := claimDueQueuedNudgesForTarget(dir, target, time.Now().Add(72*time.Hour))
	if err != nil || len(claimed) != 0 {
		t.Fatalf("ordinary hook claimed %+v, %v", claimed, err)
	}
	state, err := nudgequeue.LoadState(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(state.SessionHolds[target.sessionID].Pending) != 3 || len(state.InFlight)+len(state.Dead) != 0 {
		t.Fatalf("held deliveries escaped into normal retries: %+v", state)
	}
}

// TestSessionNudgeAboutAMailEndsWithTheMail pins gc session nudge --mail. Such a
// nudge is about what the mail reports, a gate that waits for its addressee for
// one, so it is not delivered once that mail has left the mailbox, archived or
// closed by the retention sweep, whether the nudge waited behind a session hold
// or in the queue. Reading the mail does not end it, and a nudge that names no
// mail is always delivered.
func TestSessionNudgeAboutAMailEndsWithTheMail(t *testing.T) {
	names := []string{"archived", "swept", "read"}
	setup := func(t *testing.T) (cityPath, sessionID string, mailIDs map[string]string) {
		t.Helper()
		cityPath, sessionID, _ = setupExecMailReplyNudgeTest(t)
		t.Setenv("GC_MAIL", "")
		mails := beadmail.New(openMailTestStore(t, cityPath))
		mailIDs = make(map[string]string)
		for _, name := range names {
			m, err := mails.Send("order:watch", "alice", "Gate open", "body")
			if err != nil {
				t.Fatal(err)
			}
			mailIDs[name] = m.ID
		}
		return cityPath, sessionID, mailIDs
	}
	nudges := func(t *testing.T, cityPath, sessionID string, mailIDs map[string]string) {
		t.Helper()
		for _, name := range names {
			mustRunMailTestCommand(t, "session", "nudge", sessionID, "about the "+name+" mail", "--delivery", "queue", "--mail", mailIDs[name])
		}
		mustRunMailTestCommand(t, "session", "nudge", sessionID, "about no mail", "--delivery", "queue")
		mustRunMailTestCommand(t, "mail", "archive", mailIDs["archived"])
		mustRunMailTestCommand(t, "mail", "read", mailIDs["swept"])
		store := beads.MailStore{Store: openMailTestStore(t, cityPath)}
		if closed, closeErrs, err := beadmail.SweepReadMessagesBefore(store, time.Now().Add(time.Hour), 0, beadmail.RetentionSweepCloseReason); closed != 1 || len(closeErrs) != 0 || err != nil {
			t.Fatalf("sweep closed %d mails (%v, %v), want the read one", closed, closeErrs, err)
		}
		mustRunMailTestCommand(t, "mail", "read", mailIDs["read"])
	}

	t.Run("held", func(t *testing.T) {
		cityPath, sessionID, mailIDs := setup(t)
		mustRunMailTestCommand(t, "session", "hold", sessionID, "--reason", "usage limit")
		nudges(t, cityPath, sessionID, mailIDs)
		// A mail store that cannot answer ends the release before the first
		// payload that names a mail, and leaves every one held.
		h := &replayTestHandle{answer: true}
		if err := nudgequeue.ReleaseSessionHold(cityPath, sessionID, time.Now(), func(turn nudgequeue.ReplayTurn) error {
			return replayHeldDelivery(t.Context(), "example", h, h, mail.NewFailFake(), turn)
		}); err == nil || !strings.Contains(err.Error(), "checking the mail a held nudge is about") {
			t.Fatalf("release over a failing mail store = %v, want the failed look", err)
		}
		held, err := nudgequeue.LoadState(cityPath)
		if err != nil {
			t.Fatal(err)
		}
		if left := held.SessionHolds[sessionID].Pending; len(left) != len(names)+1 || len(held.HoldHistory) != 0 {
			t.Fatalf("left held = %+v, history = %+v; want every nudge held", left, held.HoldHistory)
		}

		var replayed []string
		h = &replayTestHandle{answer: true}
		mails := beadmail.New(openMailTestStore(t, cityPath))
		if err := nudgequeue.ReleaseSessionHold(cityPath, sessionID, time.Now(), func(turn nudgequeue.ReplayTurn) error {
			err := replayHeldDelivery(t.Context(), "example", h, h, mails, turn)
			if err == nil && !turn.Header {
				replayed = append(replayed, turn.Message)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if want := []string{"about the read mail", "about no mail"}; !slices.Equal(replayed, want) || slices.ContainsFunc(h.calls, func(call string) bool {
			return strings.Contains(call, "archived mail") || strings.Contains(call, "swept mail")
		}) {
			t.Errorf("replayed %q in the calls %q, want %q alone", replayed, h.calls, want)
		}
		state, err := nudgequeue.LoadState(cityPath)
		if err != nil {
			t.Fatal(err)
		}
		var withdrawn []string
		for _, d := range state.HoldHistory {
			if d.Outcome == "withdrawn" {
				withdrawn = append(withdrawn, d.Message+": "+d.Reason)
			}
		}
		gone := nudgequeue.ErrReplayWithdrawn.Error()
		if !slices.Equal(withdrawn, []string{"about the archived mail: " + gone + ": mail-missing", "about the swept mail: " + gone + ": mail-closed"}) {
			t.Errorf("withdrawn = %q, want the two nudges and why", withdrawn)
		}
	})

	t.Run("queued", func(t *testing.T) {
		cityPath, sessionID, mailIDs := setup(t)
		nudges(t, cityPath, sessionID, mailIDs)
		var stdout, stderr bytes.Buffer
		if code := cmdNudgeDrainWithFormat([]string{sessionID}, false, "", &stdout, &stderr); code != 0 {
			t.Fatalf("drain = %d; stderr=%s", code, stderr.String())
		}
		for text, want := range map[string]bool{
			"about the archived mail": false, "about the swept mail": false,
			"about the read mail": true, "about no mail": true,
		} {
			if got := strings.Contains(stdout.String(), text); got != want {
				t.Errorf("%q delivered = %t, want %t:\n%s", text, got, want, stdout.String())
			}
		}
	})

	t.Run("two about one mail", func(t *testing.T) {
		_, sessionID, mailIDs := setup(t)
		about := func(text string, extra ...string) {
			mustRunMailTestCommand(t, append([]string{"session", "nudge", sessionID, text, "--delivery", "queue", "--mail", mailIDs["read"]}, extra...)...)
		}
		about("first in its own words")
		about("second in its own words")
		about("earlier under a key", "--dedupe-key", "gate:hq-1")
		about("later under a key", "--dedupe-key", "gate:hq-1")
		var stdout, stderr bytes.Buffer
		if code := cmdNudgeDrainWithFormat([]string{sessionID}, false, "", &stdout, &stderr); code != 0 {
			t.Fatalf("drain = %d; stderr=%s", code, stderr.String())
		}
		for text, want := range map[string]bool{
			"first in its own words": true, "second in its own words": true,
			"earlier under a key": false, "later under a key": true,
		} {
			if got := strings.Contains(stdout.String(), text); got != want {
				t.Errorf("%q delivered = %t, want %t:\n%s", text, got, want, stdout.String())
			}
		}
	})

	t.Run("no such mail", func(t *testing.T) {
		cityPath, sessionID, _ := setup(t)
		for _, id := range []string{"gc-none", sessionID} {
			if stdout, stderr, code := runMailTestCommand("session", "nudge", sessionID, "text", "--delivery", "queue", "--mail", id); code != 1 || !strings.Contains(stderr, "--mail "+id) {
				t.Errorf("nudge about %s = %d, stdout %q, stderr %q; want it refused", id, code, stdout, stderr)
			}
		}
		state, err := nudgequeue.LoadState(cityPath)
		if err != nil || len(state.Pending) != 0 {
			t.Errorf("queued = %+v (%v), want none", state.Pending, err)
		}
	})
}
