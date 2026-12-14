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
