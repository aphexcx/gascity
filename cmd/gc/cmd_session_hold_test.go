package main

import (
	"bytes"
	"context"
	"encoding/json"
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
	calls  []string
	answer bool
}

func (h *replayTestHandle) WaitForIdle(context.Context, string, time.Duration) error {
	h.calls = append(h.calls, "idle")
	return nil
}

func (h *replayTestHandle) Nudge(_ context.Context, req worker.NudgeRequest) (worker.NudgeResult, error) {
	h.calls = append(h.calls, req.Text)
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
