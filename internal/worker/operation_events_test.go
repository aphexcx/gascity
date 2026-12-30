package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/runtime"
)

type recordingEventRecorder struct {
	events []events.Event
}

func (r *recordingEventRecorder) Record(e events.Event) {
	r.events = append(r.events, e)
}

func TestSessionHandleStartRecordsWorkerOperationEvent(t *testing.T) {
	recorder := &recordingEventRecorder{}
	handle, _, _, mgr := newTestSessionHandleWithRecorder(t, SessionSpec{
		Profile:  ProfileClaudeTmuxCLI,
		Template: "probe",
		Title:    "Probe",
		Command:  "claude",
		WorkDir:  t.TempDir(),
		Provider: "claude",
	}, recorder)

	if err := handle.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}

	event := lastRecordedWorkerOperation(t, recorder)
	if event.Type != events.WorkerOperation {
		t.Fatalf("event.Type = %q, want %q", event.Type, events.WorkerOperation)
	}

	var payload operationEventPayload
	if err := json.Unmarshal(event.Payload, &payload); err != nil {
		t.Fatalf("Unmarshal(payload): %v", err)
	}
	if got, want := payload.Operation, string(workerOperationStart); got != want {
		t.Fatalf("payload.Operation = %q, want %q", got, want)
	}
	if got, want := payload.Result, operationResultSucceeded; got != want {
		t.Fatalf("payload.Result = %q, want %q", got, want)
	}
	if payload.SessionID == "" {
		t.Fatal("payload.SessionID is empty")
	}
	info, err := mgr.Get(payload.SessionID)
	if err != nil {
		t.Fatalf("Get(%q): %v", payload.SessionID, err)
	}
	if got, want := payload.SessionName, info.SessionName; got != want {
		t.Fatalf("payload.SessionName = %q, want %q", got, want)
	}
	if payload.OpID == "" {
		t.Fatal("payload.OpID is empty")
	}
}

func TestSessionHandleMessageRecordsQueuedState(t *testing.T) {
	recorder := &recordingEventRecorder{}
	handle, _, _, _ := newTestSessionHandleWithRecorder(t, SessionSpec{
		Profile:  ProfileClaudeTmuxCLI,
		Template: "probe",
		Title:    "Probe",
		Command:  "claude",
		WorkDir:  t.TempDir(),
		Provider: "claude",
	}, recorder)
	if err := handle.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	recorder.events = nil

	result, err := handle.Message(context.Background(), MessageRequest{Text: "hello"})
	if err != nil {
		t.Fatalf("Message: %v", err)
	}

	var payload operationEventPayload
	if err := json.Unmarshal(lastRecordedWorkerOperation(t, recorder).Payload, &payload); err != nil {
		t.Fatalf("Unmarshal(payload): %v", err)
	}
	if got, want := payload.Operation, string(workerOperationMessage); got != want {
		t.Fatalf("payload.Operation = %q, want %q", got, want)
	}
	if payload.Queued == nil {
		t.Fatal("payload.Queued is nil")
	}
	if got, want := *payload.Queued, result.Queued; got != want {
		t.Fatalf("payload.Queued = %v, want %v", got, want)
	}
	if got, want := payload.Result, operationResultSucceeded; got != want {
		t.Fatalf("payload.Result = %q, want %q", got, want)
	}
	if !bytes.Contains(lastRecordedWorkerOperation(t, recorder).Payload, []byte(`"queued":false`)) {
		t.Fatalf("payload JSON = %s, want explicit queued=false", string(lastRecordedWorkerOperation(t, recorder).Payload))
	}
}

func TestSessionHandleHistoryRecordsFailureEvent(t *testing.T) {
	recorder := &recordingEventRecorder{}
	handle, _, _, _ := newTestSessionHandleWithRecorder(t, SessionSpec{
		Profile:  ProfileClaudeTmuxCLI,
		Template: "probe",
		Title:    "Probe",
		Command:  "claude",
		WorkDir:  t.TempDir(),
		Provider: "claude",
	}, recorder)

	if _, err := handle.History(context.Background(), HistoryRequest{}); !errors.Is(err, ErrHistoryUnavailable) {
		t.Fatalf("History err = %v, want %v", err, ErrHistoryUnavailable)
	}

	var payload operationEventPayload
	if err := json.Unmarshal(lastRecordedWorkerOperation(t, recorder).Payload, &payload); err != nil {
		t.Fatalf("Unmarshal(payload): %v", err)
	}
	if got, want := payload.Operation, string(workerOperationHistory); got != want {
		t.Fatalf("payload.Operation = %q, want %q", got, want)
	}
	if got, want := payload.Result, operationResultFailed; got != want {
		t.Fatalf("payload.Result = %q, want %q", got, want)
	}
	if payload.Error == "" {
		t.Fatal("payload.Error is empty")
	}
}

func TestSessionHandleHistoryOmitsEventWhenOperationEventsSuppressed(t *testing.T) {
	recorder := &recordingEventRecorder{}
	handle, _, _, _ := newTestSessionHandleWithRecorder(t, SessionSpec{
		Profile:  ProfileClaudeTmuxCLI,
		Template: "probe",
		Title:    "Probe",
		Command:  "claude",
		WorkDir:  t.TempDir(),
		Provider: "claude",
	}, recorder)

	if _, err := handle.History(WithoutOperationEvents(context.Background()), HistoryRequest{}); !errors.Is(err, ErrHistoryUnavailable) {
		t.Fatalf("History err = %v, want %v", err, ErrHistoryUnavailable)
	}
	if len(recorder.events) != 0 {
		t.Fatalf("recorded %d events, want none for suppressed history", len(recorder.events))
	}
}

func TestSessionHandleNudgeRecordsDeliveredFalse(t *testing.T) {
	recorder := &recordingEventRecorder{}
	handle, _, _, _ := newTestSessionHandleWithRecorder(t, SessionSpec{
		Profile:  ProfileClaudeTmuxCLI,
		Template: "probe",
		Title:    "Probe",
		Command:  "claude",
		WorkDir:  t.TempDir(),
		Provider: "claude",
	}, recorder)
	if _, err := handle.Create(context.Background(), CreateModeDeferred); err != nil {
		t.Fatalf("Create(deferred): %v", err)
	}
	recorder.events = nil

	result, err := handle.Nudge(context.Background(), NudgeRequest{
		Text:     "queued reminder",
		Delivery: NudgeDeliveryWaitIdle,
		Source:   "mail",
		Wake:     NudgeWakeLiveOnly,
	})
	if err != nil {
		t.Fatalf("Nudge(wait_idle live_only): %v", err)
	}
	if result.Delivered {
		t.Fatal("Nudge(wait_idle live_only) Delivered = true, want false")
	}

	event := lastRecordedWorkerOperation(t, recorder)
	var payload operationEventPayload
	if err := json.Unmarshal(event.Payload, &payload); err != nil {
		t.Fatalf("Unmarshal(payload): %v", err)
	}
	if payload.Delivered == nil {
		t.Fatal("payload.Delivered is nil")
	}
	if got, want := *payload.Delivered, result.Delivered; got != want {
		t.Fatalf("payload.Delivered = %v, want %v", got, want)
	}
	if !bytes.Contains(event.Payload, []byte(`"delivered":false`)) {
		t.Fatalf("payload JSON = %s, want explicit delivered=false", string(event.Payload))
	}
}

func TestSessionHandleCloseKeepsRuntimeSessionNameInWorkerOperationEvent(t *testing.T) {
	recorder := &recordingEventRecorder{}
	handle, _, _, mgr := newTestSessionHandleWithRecorder(t, SessionSpec{
		Profile:  ProfileClaudeTmuxCLI,
		Template: "probe",
		Title:    "Probe",
		Command:  "claude",
		WorkDir:  t.TempDir(),
		Provider: "claude",
	}, recorder)
	if err := handle.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	info, err := mgr.Get(handle.sessionID)
	if err != nil {
		t.Fatalf("Get(%q): %v", handle.sessionID, err)
	}
	recorder.events = nil

	if err := handle.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}

	var payload operationEventPayload
	if err := json.Unmarshal(lastRecordedWorkerOperation(t, recorder).Payload, &payload); err != nil {
		t.Fatalf("Unmarshal(payload): %v", err)
	}
	if got, want := payload.SessionName, info.SessionName; got != want {
		t.Fatalf("payload.SessionName = %q, want %q", got, want)
	}
}

func TestRuntimeHandleInterruptRecordsWorkerOperationEvent(t *testing.T) {
	recorder := &recordingEventRecorder{}
	sp := runtime.NewFake()
	if err := sp.Start(context.Background(), "legacy-worker", runtime.Config{}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	handle, err := NewRuntimeHandle(RuntimeHandleConfig{
		Provider:     sp,
		SessionName:  "legacy-worker",
		ProviderName: "claude",
		Transport:    "tmux-cli",
		Recorder:     recorder,
	})
	if err != nil {
		t.Fatalf("NewRuntimeHandle: %v", err)
	}

	if err := handle.Interrupt(context.Background(), InterruptRequest{}); err != nil {
		t.Fatalf("Interrupt: %v", err)
	}

	var payload operationEventPayload
	if err := json.Unmarshal(lastRecordedWorkerOperation(t, recorder).Payload, &payload); err != nil {
		t.Fatalf("Unmarshal(payload): %v", err)
	}
	if got, want := payload.Operation, string(workerOperationInterrupt); got != want {
		t.Fatalf("payload.Operation = %q, want %q", got, want)
	}
	if got, want := payload.Result, operationResultSucceeded; got != want {
		t.Fatalf("payload.Result = %q, want %q", got, want)
	}
	if got, want := payload.SessionName, "legacy-worker"; got != want {
		t.Fatalf("payload.SessionName = %q, want %q", got, want)
	}
	if got, want := payload.Provider, "claude"; got != want {
		t.Fatalf("payload.Provider = %q, want %q", got, want)
	}
}

func TestRuntimeHandleHistoryRecordsFailureEvent(t *testing.T) {
	recorder := &recordingEventRecorder{}
	sp := runtime.NewFake()
	handle, err := NewRuntimeHandle(RuntimeHandleConfig{
		Provider:     sp,
		SessionName:  "legacy-worker",
		ProviderName: "claude",
		Transport:    "tmux-cli",
		Recorder:     recorder,
	})
	if err != nil {
		t.Fatalf("NewRuntimeHandle: %v", err)
	}

	if _, err := handle.History(context.Background(), HistoryRequest{}); !errors.Is(err, ErrHistoryUnavailable) {
		t.Fatalf("History err = %v, want %v", err, ErrHistoryUnavailable)
	}

	var payload operationEventPayload
	if err := json.Unmarshal(lastRecordedWorkerOperation(t, recorder).Payload, &payload); err != nil {
		t.Fatalf("Unmarshal(payload): %v", err)
	}
	if got, want := payload.Operation, string(workerOperationHistory); got != want {
		t.Fatalf("payload.Operation = %q, want %q", got, want)
	}
	if got, want := payload.Result, operationResultFailed; got != want {
		t.Fatalf("payload.Result = %q, want %q", got, want)
	}
	if payload.Error == "" {
		t.Fatal("payload.Error is empty")
	}
}

func lastRecordedWorkerOperation(t *testing.T, recorder *recordingEventRecorder) events.Event {
	t.Helper()
	if len(recorder.events) == 0 {
		t.Fatal("no events recorded")
	}
	return recorder.events[len(recorder.events)-1]
}

// flagDownVouchingProvider reports a landing through the byte count alone:
// Delivered=false, Bytes=N, submit confirmed — the combination the canonical
// predicate (runtime.NudgeDelivery.Landed) counts as landed.
type flagDownVouchingProvider struct {
	*runtime.Fake
}

func (p *flagDownVouchingProvider) NudgeDelivered(name string, content []runtime.ContentBlock) (runtime.NudgeDelivery, error) {
	if err := p.Nudge(name, content); err != nil {
		return runtime.NudgeDelivery{}, err
	}
	return runtime.NudgeDelivery{Bytes: len(runtime.FlattenText(content)), Submit: runtime.NudgeSubmitConfirmed}, nil
}

// TestRuntimeHandleNudgeEventReportsLanded keeps observability on the same
// predicate as the receipt and the ack sites: the worker.operation event's
// delivered field is Landed(), so a flag-down landing does not read as
// undelivered in the event stream while every consumer treated it as live.
func TestRuntimeHandleNudgeEventReportsLanded(t *testing.T) {
	recorder := &recordingEventRecorder{}
	sp := &flagDownVouchingProvider{Fake: runtime.NewFake()}
	if err := sp.Start(context.Background(), "legacy-worker", runtime.Config{}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	handle, err := NewRuntimeHandle(RuntimeHandleConfig{
		Provider:     sp,
		SessionName:  "legacy-worker",
		ProviderName: "claude",
		Transport:    "tmux-cli",
		Recorder:     recorder,
	})
	if err != nil {
		t.Fatalf("NewRuntimeHandle: %v", err)
	}

	result, err := handle.Nudge(context.Background(), NudgeRequest{Text: "flag down, bytes up"})
	if err != nil {
		t.Fatalf("Nudge: %v", err)
	}
	if result.Delivered || !result.Landed() {
		t.Fatalf("fixture: result = %+v, want Delivered=false with a landed byte count", result)
	}

	var payload operationEventPayload
	if err := json.Unmarshal(lastRecordedWorkerOperation(t, recorder).Payload, &payload); err != nil {
		t.Fatalf("Unmarshal(payload): %v", err)
	}
	if payload.Delivered == nil || !*payload.Delivered {
		t.Fatalf("payload.Delivered = %v, want true: the event must report Landed(), the predicate every consumer acts on", payload.Delivered)
	}
}

// A nudge that its sender took back at the last moment is no failed operation. The
// event says that nothing was delivered.
func TestNudgeNoLongerDueIsNoFailedOperation(t *testing.T) {
	recorder := &recordingEventRecorder{}
	sp := runtime.NewFake()
	sp.WaitForIdleErrors["legacy-worker"] = nil
	if err := sp.Start(t.Context(), "legacy-worker", runtime.Config{}); err != nil {
		t.Fatal(err)
	}
	handle, err := NewRuntimeHandle(RuntimeHandleConfig{Provider: sp, SessionName: "legacy-worker", ProviderName: "claude", Recorder: recorder})
	if err != nil {
		t.Fatal(err)
	}
	errListed := errors.New("already listed")
	ctx := runtime.WithNudgeStillDue(t.Context(), func() error { return errListed })
	result, err := handle.Nudge(ctx, NudgeRequest{Text: "you have mail", Delivery: NudgeDeliveryWaitIdle, Wake: NudgeWakeLiveOnly})
	if !errors.Is(err, errListed) || !errors.Is(err, runtime.ErrNudgeNotDue) || result.Landed() || sp.CountCalls("NudgeNow", "legacy-worker") != 0 {
		t.Fatalf("result=%+v err=%v, want the sender's own answer and nothing typed", result, err)
	}
	var payload operationEventPayload
	if err := json.Unmarshal(lastRecordedWorkerOperation(t, recorder).Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Result != operationResultSucceeded || payload.Error != "" || payload.Delivered == nil || *payload.Delivered {
		t.Fatalf("event: %+v, want no failure and nothing delivered", payload)
	}
}

// A message refused at a dialog the runtime could not answer is reported as an
// event of its own, whichever way the message was sent: no sender can answer
// that dialog. A permission prompt has someone to answer it and is not reported.
func TestMessageRefusedAtAnUnansweredDialogIsReported(t *testing.T) {
	unanswered := fmt.Errorf("%w: %w: the menu stayed up", runtime.ErrPendingInteraction, runtime.ErrDialogUnanswered)
	send := map[string]func(Handle) error{
		"nudge": func(h Handle) error {
			_, err := h.Nudge(context.Background(), NudgeRequest{Text: "check your work"})
			return err
		},
		"immediate nudge": func(h Handle) error {
			_, err := h.Nudge(context.Background(), NudgeRequest{Text: "check your work", Delivery: NudgeDeliveryImmediate})
			return err
		},
		"message": func(h Handle) error {
			_, err := h.Message(context.Background(), MessageRequest{Text: "check your work"})
			return err
		},
	}
	for name, send := range send {
		for _, tc := range []struct {
			name    string
			refusal error
			want    int
		}{
			{"unanswered dialog", unanswered, 1},
			{"permission prompt", runtime.ErrPendingInteraction, 0},
		} {
			t.Run(name+", "+tc.name, func(t *testing.T) {
				recorder := &recordingEventRecorder{}
				handle, _, sp, _ := newTestSessionHandleWithRecorder(t, SessionSpec{
					Profile: ProfileCodexTmuxCLI, Template: "probe", Title: "Probe", Command: "codex", WorkDir: t.TempDir(), Provider: "codex",
				}, recorder)
				info, err := handle.Create(context.Background(), CreateModeStarted)
				if err != nil {
					t.Fatal(err)
				}
				recorder.events = nil
				sp.NudgeErrors = map[string]error{info.SessionName: tc.refusal}

				if err := send(handle); !errors.Is(err, tc.refusal) {
					t.Fatalf("send = %v, want %v", err, tc.refusal)
				}
				var got []events.SessionDialogUnansweredPayload
				for _, e := range recorder.events {
					if e.Type != events.SessionDialogUnanswered {
						continue
					}
					var payload events.SessionDialogUnansweredPayload
					if err := json.Unmarshal(e.Payload, &payload); err != nil || e.Subject != info.ID {
						t.Fatalf("event %+v, payload error %v, want subject %q", e, err, info.ID)
					}
					got = append(got, payload)
				}
				if len(got) != tc.want {
					t.Fatalf("reported %+v, want %d", got, tc.want)
				}
				for _, payload := range got {
					if payload.SessionID != info.ID || payload.SessionName != info.SessionName || payload.Template != "probe" || !strings.Contains(payload.Reason, "the menu stayed up") {
						t.Errorf("payload = %+v, want session %s (%s) and the refusal", payload, info.ID, info.SessionName)
					}
				}
			})
		}
	}
}
