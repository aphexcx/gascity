package convergence

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"
)

// --- Test Helpers for manual commands ---

// setupWaitingManualHandler creates a handler with a root bead in
// waiting_manual state, with one closed child wisp (iteration 1).
func setupWaitingManualHandler(t *testing.T, extraMeta map[string]string) (*Handler, *fakeStore, *fakeEmitter) {
	t.Helper()

	store := newFakeStore()
	emitter := &fakeEmitter{}

	rootMeta := map[string]string{
		FieldState:             StateWaitingManual,
		FieldIteration:         "1",
		FieldMaxIterations:     "5",
		FieldFormula:           "test-formula",
		FieldTarget:            "test-agent",
		FieldGateMode:          GateModeManual,
		FieldWaitingReason:     WaitManual,
		FieldLastProcessedWisp: "wisp-iter-1",
	}
	for k, v := range extraMeta {
		rootMeta[k] = v
	}

	store.addBead("root-1", "in_progress", "", "", rootMeta)
	store.addBead("wisp-iter-1", "closed", "root-1",
		IdempotencyKey("root-1", 1), nil)

	handler := &Handler{
		Store:   store,
		Emitter: emitter,
		Clock:   time.Now,
	}

	return handler, store, emitter
}

// --- Check Tests ---

// unpourable is a formula that refuseUnpourable makes no wisp from.
const unpourable = "unpourable-formula"

// refuseUnpourable has store refuse the pours of formula unpourable, and the
// checks of them, as the production store does: a wisp that is there already is
// taken up without a look at the formula.
func refuseUnpourable(store *fakeStore) {
	store.CheckPourFunc = func(formula string) error {
		if formula == unpourable {
			return fmt.Errorf("no wisp can be made from %q", formula)
		}
		return nil
	}
	store.PourWispFunc = func(parentID, formula, key string, _ map[string]string, _ string) (string, error) {
		if _, found, _ := store.FindByIdempotencyKey(key); !found {
			if err := store.CheckPourFunc(formula); err != nil {
				return "", err
			}
		}
		return store.pourWisp(parentID, key)
	}
}

// records returns every bead of store as text.
func records(store *fakeStore) string {
	lines := make([]string, 0, len(store.beads))
	for id, b := range store.beads {
		lines = append(lines, fmt.Sprintf("%s %+v", id, *b))
	}
	slices.Sort(lines)
	return strings.Join(lines, "\n")
}

// TestCheckCreateAgreesWithHandler asks whether a loop would be refused, and
// then creates it. The check returns the handler's own refusal and changes
// nothing.
func TestCheckCreateAgreesWithHandler(t *testing.T) {
	for _, tc := range []struct {
		name    string
		change  func(p *CreateParams)
		refused bool
	}{
		{"nothing wrong", func(*CreateParams) {}, false},
		{"no formula", func(p *CreateParams) { p.Formula = "" }, true},
		{"unknown gate mode", func(p *CreateParams) { p.GateMode = "guess" }, true},
		{"unknown trigger", func(p *CreateParams) { p.Trigger = "guess" }, true},
		{"formula without a wisp", func(p *CreateParams) { p.Formula = unpourable }, true},
		{"formula without a wisp, behind a trigger", func(p *CreateParams) {
			p.Formula, p.Trigger, p.TriggerCondition = unpourable, TriggerEvent, "condition.sh"
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, emitter := newFakeStore(), &fakeEmitter{}
			refuseUnpourable(store)
			handler := &Handler{Store: store, Emitter: emitter}
			params := CreateParams{Formula: "test-formula", Target: "test-agent", MaxIterations: 3}
			tc.change(&params)
			checked := handler.CheckCreate(params)
			if len(store.beads) != 0 || len(emitter.events) != 0 {
				t.Errorf("the check made %d beads and emitted %d events", len(store.beads), len(emitter.events))
			}
			_, given := handler.CreateHandler(context.Background(), params)
			if fmt.Sprint(checked) != fmt.Sprint(given) || (checked != nil) != tc.refused {
				t.Errorf("the check says %v, the handler %v; want a refusal: %t", checked, given, tc.refused)
			}
		})
	}
}

// TestCheckAgreesWithHandler asks, for a loop in every state, whether each
// command would be refused, and then gives that command. The check returns the
// handler's own refusal, or nil where the handler acts, and changes nothing.
func TestCheckAgreesWithHandler(t *testing.T) {
	ctx := context.Background()
	for _, loop := range []struct {
		name string
		meta map[string]string
		next bool // the wisp of the next iteration is there already
	}{
		{"creating", map[string]string{FieldState: StateCreating}, false},
		{"active", map[string]string{FieldState: StateActive}, false},
		{"waiting for a trigger", map[string]string{FieldState: StateWaitingTrigger}, false},
		{"waiting for a person", nil, false},
		{"waiting at the last iteration", map[string]string{FieldMaxIterations: "1"}, false},
		{"waiting with a formula without a wisp", map[string]string{FieldFormula: unpourable}, false},
		{"waiting with a formula without a wisp, next wisp there", map[string]string{FieldFormula: unpourable}, true},
		{"approved", map[string]string{FieldState: StateTerminated, FieldTerminalReason: TerminalApproved}, false},
		{"stopped", map[string]string{FieldState: StateTerminated, FieldTerminalReason: TerminalStopped}, false},
		{"ended with a gate that cannot be read", map[string]string{FieldState: StateTerminated, FieldGateMode: "guess"}, false},
		{"ended without a formula", map[string]string{FieldState: StateTerminated, FieldFormula: ""}, false},
		{"ended with a formula without a wisp", map[string]string{FieldState: StateTerminated, FieldFormula: unpourable}, false},
		{"ended with a trigger that cannot be read", map[string]string{FieldState: StateTerminated, FieldTrigger: "guess"}, false},
	} {
		for _, command := range []struct {
			name  string
			check func(h *Handler, id string) error
			give  func(h *Handler, id string) error
		}{
			{"approve", (*Handler).CheckApprove, func(h *Handler, id string) error {
				_, err := h.ApproveHandler(ctx, id, "alice", "")
				return err
			}},
			{"iterate", (*Handler).CheckIterate, func(h *Handler, id string) error {
				_, err := h.IterateHandler(ctx, id, "alice", "")
				return err
			}},
			{"stop", (*Handler).CheckStop, func(h *Handler, id string) error {
				_, err := h.StopHandler(ctx, id, "alice", "")
				return err
			}},
			{"retry", func(h *Handler, id string) error {
				params, err := h.RetryParams(id, 3)
				if err != nil {
					return err
				}
				return h.CheckCreate(params)
			}, func(h *Handler, id string) error {
				_, err := h.RetryHandler(ctx, id, "alice", 3)
				return err
			}},
		} {
			for _, id := range []string{"root-1", "no-such-loop"} {
				t.Run(loop.name+"/"+command.name+"/"+id, func(t *testing.T) {
					handler, store, emitter := setupWaitingManualHandler(t, loop.meta)
					refuseUnpourable(store)
					if loop.next {
						store.addBead("wisp-iter-2", "open", "root-1", IdempotencyKey("root-1", 2), nil)
					}
					before := records(store)
					checked := command.check(handler, id)
					if after := records(store); after != before || len(emitter.events) != 0 {
						t.Errorf("the check changed the store or emitted %d events:\n%s\nwas\n%s", len(emitter.events), after, before)
					}
					if given := command.give(handler, id); fmt.Sprint(checked) != fmt.Sprint(given) {
						t.Errorf("the check says %v, the handler %v", checked, given)
					}
				})
			}
		}
	}
}

// --- ApproveHandler Tests ---

func TestApproveHandler_HappyPath(t *testing.T) {
	handler, store, emitter := setupWaitingManualHandler(t, nil)

	result, err := handler.ApproveHandler(context.Background(), "root-1", "alice", "looks good")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Action != ActionApproved {
		t.Errorf("Action = %q, want %q", result.Action, ActionApproved)
	}
	if result.Iteration != 1 {
		t.Errorf("Iteration = %d, want 1", result.Iteration)
	}

	// Verify terminal state in metadata.
	meta, _ := store.GetMetadata("root-1")
	if meta[FieldState] != StateTerminated {
		t.Errorf("state = %q, want %q", meta[FieldState], StateTerminated)
	}
	if meta[FieldTerminalReason] != TerminalApproved {
		t.Errorf("terminal_reason = %q, want %q", meta[FieldTerminalReason], TerminalApproved)
	}
	if meta[FieldTerminalActor] != "operator:alice" {
		t.Errorf("terminal_actor = %q, want %q", meta[FieldTerminalActor], "operator:alice")
	}
	if meta[FieldWaitingReason] != "" {
		t.Errorf("waiting_reason should be cleared, got %q", meta[FieldWaitingReason])
	}

	// Verify bead is closed.
	beadInfo, _ := store.GetBead("root-1")
	if beadInfo.Status != "closed" {
		t.Errorf("bead status = %q, want %q", beadInfo.Status, "closed")
	}

	// Verify events.
	if _, ok := emitter.findEvent(EventManualApprove); !ok {
		t.Error("expected ConvergenceManualApprove event")
	}
	if _, ok := emitter.findEvent(EventTerminated); !ok {
		t.Error("expected ConvergenceTerminated event")
	}
}

func TestApproveHandler_WrongState_Active(t *testing.T) {
	handler, _, _ := setupWaitingManualHandler(t, map[string]string{
		FieldState: StateActive,
	})

	_, err := handler.ApproveHandler(context.Background(), "root-1", "alice", "")
	if err == nil {
		t.Fatal("expected error for wrong state")
	}
	if !contains(err.Error(), StateWaitingManual) {
		t.Errorf("error should mention expected state %q, got: %v", StateWaitingManual, err)
	}
	if !contains(err.Error(), StateActive) {
		t.Errorf("error should mention current state %q, got: %v", StateActive, err)
	}
}

func TestApproveHandler_WrongState_Terminated(t *testing.T) {
	handler, _, _ := setupWaitingManualHandler(t, map[string]string{
		FieldState:          StateTerminated,
		FieldTerminalReason: TerminalNoConvergence,
	})

	_, err := handler.ApproveHandler(context.Background(), "root-1", "alice", "")
	if err == nil {
		t.Fatal("expected error for terminated with non-approved reason")
	}
	if !contains(err.Error(), StateWaitingManual) {
		t.Errorf("error should mention expected state, got: %v", err)
	}
}

func TestApproveHandler_Idempotent_AlreadyApproved(t *testing.T) {
	handler, store, emitter := setupWaitingManualHandler(t, map[string]string{
		FieldState:          StateTerminated,
		FieldTerminalReason: TerminalApproved,
		FieldTerminalActor:  "operator:bob",
	})
	_ = store

	result, err := handler.ApproveHandler(context.Background(), "root-1", "alice", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Action != ActionApproved {
		t.Errorf("Action = %q, want %q", result.Action, ActionApproved)
	}

	// No events should be emitted for idempotent no-op.
	if _, ok := emitter.findEvent(EventManualApprove); ok {
		t.Error("should not emit event for idempotent no-op")
	}
}

func TestApproveHandler_WriteOrdering(t *testing.T) {
	handler, store, _ := setupWaitingManualHandler(t, nil)

	result, err := handler.ApproveHandler(context.Background(), "root-1", "alice", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Action != ActionApproved {
		t.Fatalf("Action = %q, want %q", result.Action, ActionApproved)
	}

	// Verify write ordering: terminal_reason, terminal_actor before state,
	// and last_processed_wisp LAST.
	commitKeys := extractCommitKeys(store.WriteLog)

	// last_processed_wisp must be the very last write.
	lastKey := store.WriteLog[len(store.WriteLog)-1]
	if lastKey != FieldLastProcessedWisp {
		t.Errorf("last write = %q, want %q (dedup marker must be last)", lastKey, FieldLastProcessedWisp)
	}

	// terminal_reason and terminal_actor must appear before state.
	reasonIdx, actorIdx, stateIdx := -1, -1, -1
	for i, key := range commitKeys {
		switch key {
		case FieldTerminalReason:
			if reasonIdx == -1 {
				reasonIdx = i
			}
		case FieldTerminalActor:
			if actorIdx == -1 {
				actorIdx = i
			}
		case FieldState:
			if stateIdx == -1 {
				stateIdx = i
			}
		}
	}
	if reasonIdx >= stateIdx {
		t.Errorf("terminal_reason (idx %d) must be written before state (idx %d)", reasonIdx, stateIdx)
	}
	if actorIdx >= stateIdx {
		t.Errorf("terminal_actor (idx %d) must be written before state (idx %d)", actorIdx, stateIdx)
	}
}

func TestApproveHandler_EventPayloads(t *testing.T) {
	handler, _, emitter := setupWaitingManualHandler(t, nil)

	_, err := handler.ApproveHandler(context.Background(), "root-1", "alice", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Check ManualApprove event.
	approveEv, ok := emitter.findEvent(EventManualApprove)
	if !ok {
		t.Fatal("expected ConvergenceManualApprove event")
	}
	if approveEv.EventID != EventIDManualApprove("root-1") {
		t.Errorf("event_id = %q, want %q", approveEv.EventID, EventIDManualApprove("root-1"))
	}
	if approveEv.BeadID != "root-1" {
		t.Errorf("bead_id = %q, want %q", approveEv.BeadID, "root-1")
	}

	var approvePayload ManualActionPayload
	if err := json.Unmarshal(approveEv.Payload, &approvePayload); err != nil {
		t.Fatalf("unmarshal approve payload: %v", err)
	}
	if approvePayload.Actor != "operator:alice" {
		t.Errorf("actor = %q, want %q", approvePayload.Actor, "operator:alice")
	}
	if approvePayload.PriorState != StateWaitingManual {
		t.Errorf("prior_state = %q, want %q", approvePayload.PriorState, StateWaitingManual)
	}
	if approvePayload.NewState != StateTerminated {
		t.Errorf("new_state = %q, want %q", approvePayload.NewState, StateTerminated)
	}

	// Check Terminated event.
	termEv, ok := emitter.findEvent(EventTerminated)
	if !ok {
		t.Fatal("expected ConvergenceTerminated event")
	}

	var termPayload TerminatedPayload
	if err := json.Unmarshal(termEv.Payload, &termPayload); err != nil {
		t.Fatalf("unmarshal terminated payload: %v", err)
	}
	if termPayload.TerminalReason != TerminalApproved {
		t.Errorf("terminal_reason = %q, want %q", termPayload.TerminalReason, TerminalApproved)
	}
	if termPayload.Actor != "operator:alice" {
		t.Errorf("actor = %q, want %q", termPayload.Actor, "operator:alice")
	}
	if termPayload.FinalStatus != "closed" {
		t.Errorf("final_status = %q, want %q", termPayload.FinalStatus, "closed")
	}
}

// --- IterateHandler Tests ---

func TestIterateHandler_HappyPath(t *testing.T) {
	handler, store, emitter := setupWaitingManualHandler(t, nil)

	result, err := handler.IterateHandler(context.Background(), "root-1", "alice", "try again")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Action != ActionIterate {
		t.Errorf("Action = %q, want %q", result.Action, ActionIterate)
	}
	if result.NextWispID == "" {
		t.Error("expected NextWispID to be set")
	}
	if result.Iteration != 2 {
		t.Errorf("Iteration = %d, want 2", result.Iteration)
	}

	// Verify state is back to active.
	meta, _ := store.GetMetadata("root-1")
	if meta[FieldState] != StateActive {
		t.Errorf("state = %q, want %q", meta[FieldState], StateActive)
	}
	if meta[FieldWaitingReason] != "" {
		t.Errorf("waiting_reason should be cleared, got %q", meta[FieldWaitingReason])
	}
	if meta[FieldActiveWisp] != result.NextWispID {
		t.Errorf("active_wisp = %q, want %q", meta[FieldActiveWisp], result.NextWispID)
	}

	// Verify ManualIterate event.
	if _, ok := emitter.findEvent(EventManualIterate); !ok {
		t.Error("expected ConvergenceManualIterate event")
	}
}

func TestIterateHandler_WrongState_Active(t *testing.T) {
	handler, _, _ := setupWaitingManualHandler(t, map[string]string{
		FieldState: StateActive,
	})

	_, err := handler.IterateHandler(context.Background(), "root-1", "alice", "")
	if err == nil {
		t.Fatal("expected error for wrong state")
	}
	if !contains(err.Error(), StateWaitingManual) {
		t.Errorf("error should mention expected state %q, got: %v", StateWaitingManual, err)
	}
}

func TestIterateHandler_WrongState_Terminated(t *testing.T) {
	handler, _, _ := setupWaitingManualHandler(t, map[string]string{
		FieldState: StateTerminated,
	})

	_, err := handler.IterateHandler(context.Background(), "root-1", "alice", "")
	if err == nil {
		t.Fatal("expected error for wrong state")
	}
	if !contains(err.Error(), StateWaitingManual) {
		t.Errorf("error should mention expected state %q, got: %v", StateWaitingManual, err)
	}
}

func TestIterateHandler_AtMaxIterations(t *testing.T) {
	handler, _, _ := setupWaitingManualHandler(t, map[string]string{
		FieldMaxIterations: "1", // max is 1, iteration count is 1 (one closed child)
	})

	_, err := handler.IterateHandler(context.Background(), "root-1", "alice", "")
	if err == nil {
		t.Fatal("expected error for max iterations")
	}
	if !contains(err.Error(), "max iterations") {
		t.Errorf("error should mention max iterations, got: %v", err)
	}
}

func TestIterateHandler_ClearsVerdictScopedToLastWisp(t *testing.T) {
	handler, store, _ := setupWaitingManualHandler(t, map[string]string{
		FieldAgentVerdict:     "block",
		FieldAgentVerdictWisp: "wisp-iter-1", // matches last_processed_wisp
	})

	result, err := handler.IterateHandler(context.Background(), "root-1", "alice", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Action != ActionIterate {
		t.Fatalf("Action = %q, want %q", result.Action, ActionIterate)
	}

	// Verdict should be cleared.
	meta, _ := store.GetMetadata("root-1")
	if meta[FieldAgentVerdict] != "" {
		t.Errorf("agent_verdict should be cleared, got %q", meta[FieldAgentVerdict])
	}
	if meta[FieldAgentVerdictWisp] != "" {
		t.Errorf("agent_verdict_wisp should be cleared, got %q", meta[FieldAgentVerdictWisp])
	}
}

func TestIterateHandler_PreservesVerdictScopedToOtherWisp(t *testing.T) {
	handler, store, _ := setupWaitingManualHandler(t, map[string]string{
		FieldAgentVerdict:     "approve",
		FieldAgentVerdictWisp: "wisp-other", // does NOT match last_processed_wisp
	})

	result, err := handler.IterateHandler(context.Background(), "root-1", "alice", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Action != ActionIterate {
		t.Fatalf("Action = %q, want %q", result.Action, ActionIterate)
	}

	// Verdict should NOT be cleared.
	meta, _ := store.GetMetadata("root-1")
	if meta[FieldAgentVerdict] != "approve" {
		t.Errorf("agent_verdict should be preserved, got %q", meta[FieldAgentVerdict])
	}
}

func TestIterateHandler_EventPayloads(t *testing.T) {
	handler, _, emitter := setupWaitingManualHandler(t, nil)

	result, err := handler.IterateHandler(context.Background(), "root-1", "alice", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	ev, ok := emitter.findEvent(EventManualIterate)
	if !ok {
		t.Fatal("expected ConvergenceManualIterate event")
	}
	if ev.EventID != EventIDManualIterate("root-1", 2) {
		t.Errorf("event_id = %q, want %q", ev.EventID, EventIDManualIterate("root-1", 2))
	}

	var payload ManualActionPayload
	if err := json.Unmarshal(ev.Payload, &payload); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if payload.Actor != "operator:alice" {
		t.Errorf("actor = %q, want %q", payload.Actor, "operator:alice")
	}
	if payload.PriorState != StateWaitingManual {
		t.Errorf("prior_state = %q, want %q", payload.PriorState, StateWaitingManual)
	}
	if payload.NewState != StateActive {
		t.Errorf("new_state = %q, want %q", payload.NewState, StateActive)
	}
	if payload.NextWispID == nil || *payload.NextWispID != result.NextWispID {
		t.Errorf("next_wisp_id = %v, want %q", payload.NextWispID, result.NextWispID)
	}
}

func TestIterateHandler_PourWispFailure(t *testing.T) {
	store := newFakeStore()
	emitter := &fakeEmitter{}

	rootMeta := map[string]string{
		FieldState:             StateWaitingManual,
		FieldIteration:         "1",
		FieldMaxIterations:     "5",
		FieldFormula:           "test-formula",
		FieldTarget:            "test-agent",
		FieldGateMode:          GateModeManual,
		FieldWaitingReason:     WaitManual,
		FieldLastProcessedWisp: "wisp-iter-1",
	}
	store.addBead("root-1", "in_progress", "", "", rootMeta)
	store.addBead("wisp-iter-1", "closed", "root-1",
		IdempotencyKey("root-1", 1), nil)

	store.PourWispFunc = func(_, _, _ string, _ map[string]string, _ string) (string, error) {
		return "", fmt.Errorf("sling failure")
	}

	handler := &Handler{Store: store, Emitter: emitter}

	_, err := handler.IterateHandler(context.Background(), "root-1", "alice", "")
	if err == nil {
		t.Fatal("expected error for pour wisp failure")
	}
	if !contains(err.Error(), "pouring next wisp") {
		t.Errorf("error should mention pouring wisp, got: %v", err)
	}
}

// TestWaitingLoopResolvesTheNamedWisp is a waiting loop that names a pending wisp
// and is to go on, by a person's word or by its trigger. No listing shows that
// wisp. If it is the wisp of the next iteration, the loop goes on with it, and
// stops naming it as pending once it is the active one. Any other name is left
// alone, and a wisp is poured. A wisp that cannot be read is no reason to pour a
// second one: nothing changes. The check of an iterate command says the same.
func TestWaitingLoopResolvesTheNamedWisp(t *testing.T) {
	const named, poured = "wisp-named", "wisp-poured"
	next := IdempotencyKey("root-1", 2)
	unavailable := errors.New("store unavailable")
	for _, tc := range []struct {
		name                string
		status, parent, key string // of the named wisp; without a status it is gone
		readErr             error
		want                string // the active wisp; "" if the loop goes on waiting
	}{
		{"next wisp", "open", "root-1", next, nil, named},
		{"next wisp, on hold", "deferred", "root-1", next, nil, named},
		{"next wisp, closed", "closed", "root-1", next, nil, poured},
		{"wisp of another iteration", "open", "root-1", IdempotencyKey("root-1", 3), nil, poured},
		{"wisp of another loop", "open", "root-2", next, nil, poured},
		{"wisp gone", "", "", "", nil, poured},
		{"wisp cannot be read", "open", "root-1", next, unavailable, ""},
	} {
		for _, road := range []string{"iterate", "trigger"} {
			t.Run(tc.name+"/"+road, func(t *testing.T) {
				meta := map[string]string{FieldPendingNextWisp: named}
				if road == "trigger" {
					maps.Copy(meta, map[string]string{
						FieldState: StateWaitingTrigger, FieldWaitingReason: "", FieldCityPath: t.TempDir(),
						FieldTrigger: TriggerEvent, FieldTriggerCondition: writeTriggerScript(t, 0),
					})
				}
				handler, store, _ := setupWaitingManualHandler(t, meta)
				if tc.status != "" {
					store.addBead(named, tc.status, tc.parent, tc.key, nil)
				}
				store.FindByIdempotencyKeyFunc = func(string) (string, bool, error) { return "", false, nil }
				store.PourWispFunc = func(parentID, _, key string, _ map[string]string, _ string) (string, error) {
					store.addBead(poured, "open", parentID, key, nil)
					return poured, nil
				}
				if tc.readErr != nil {
					store.GetBeadFunc = func(id string) (BeadInfo, error) {
						if id == named {
							return BeadInfo{}, tc.readErr
						}
						return store.beads[id].info, nil
					}
				}
				before := records(store)

				var err error
				if road == "trigger" {
					_, err = handler.HandleTrigger(context.Background(), "root-1")
				} else {
					checked := handler.CheckIterate("root-1")
					if after := records(store); after != before {
						t.Errorf("the check changed the store:\n%s\nwas\n%s", after, before)
					}
					_, err = handler.IterateHandler(context.Background(), "root-1", "alice", "")
					if fmt.Sprint(checked) != fmt.Sprint(err) {
						t.Errorf("the check says %v, the handler %v", checked, err)
					}
				}

				if !errors.Is(err, tc.readErr) {
					t.Fatalf("the loop was to go on and reports %v, want %v", err, tc.readErr)
				}
				if tc.want == "" {
					if after := records(store); after != before {
						t.Errorf("the store changed:\n%s\nwas\n%s", after, before)
					}
					return
				}
				got, _ := store.GetMetadata("root-1")
				if got[FieldActiveWisp] != tc.want || got[FieldState] != StateActive {
					t.Errorf("the loop is %q with the active wisp %q, want it active with %q", got[FieldState], got[FieldActiveWisp], tc.want)
				}
				if !slices.Equal(store.ActivatedWispIDs, []string{tc.want}) {
					t.Errorf("activated wisps = %v, want [%s]", store.ActivatedWispIDs, tc.want)
				}
				cleared := slices.Index(store.WriteLog, FieldPendingNextWisp)
				switch {
				case tc.want == named && (got[FieldPendingNextWisp] != "" || cleared < slices.Index(store.WriteLog, FieldActiveWisp)):
					t.Errorf("the loop names %q as pending after the writes %v, want none, cleared after the active wisp", got[FieldPendingNextWisp], store.WriteLog)
				case tc.want == poured && (got[FieldPendingNextWisp] != named || cleared >= 0):
					t.Errorf("the loop names %q as pending after the writes %v, want %q left alone", got[FieldPendingNextWisp], store.WriteLog, named)
				}
			})
		}
	}
}

// --- StopHandler Tests ---

func TestStopHandler_HappyPath_WaitingManual(t *testing.T) {
	handler, store, emitter := setupWaitingManualHandler(t, nil)

	result, err := handler.StopHandler(context.Background(), "root-1", "alice", "shutting down")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Action != ActionStopped {
		t.Errorf("Action = %q, want %q", result.Action, ActionStopped)
	}
	if result.Iteration != 1 {
		t.Errorf("Iteration = %d, want 1", result.Iteration)
	}

	// Verify terminal state.
	meta, _ := store.GetMetadata("root-1")
	if meta[FieldState] != StateTerminated {
		t.Errorf("state = %q, want %q", meta[FieldState], StateTerminated)
	}
	if meta[FieldTerminalReason] != TerminalStopped {
		t.Errorf("terminal_reason = %q, want %q", meta[FieldTerminalReason], TerminalStopped)
	}
	if meta[FieldTerminalActor] != "operator:alice" {
		t.Errorf("terminal_actor = %q, want %q", meta[FieldTerminalActor], "operator:alice")
	}
	if meta[FieldWaitingReason] != "" {
		t.Errorf("waiting_reason should be cleared, got %q", meta[FieldWaitingReason])
	}

	// Verify bead is closed.
	beadInfo, _ := store.GetBead("root-1")
	if beadInfo.Status != "closed" {
		t.Errorf("bead status = %q, want %q", beadInfo.Status, "closed")
	}

	// Verify events.
	if _, ok := emitter.findEvent(EventManualStop); !ok {
		t.Error("expected ConvergenceManualStop event")
	}
	if _, ok := emitter.findEvent(EventTerminated); !ok {
		t.Error("expected ConvergenceTerminated event")
	}
}

func TestStopHandler_HappyPath_Active(t *testing.T) {
	handler, store, emitter := setupWaitingManualHandler(t, map[string]string{
		FieldState: StateActive,
	})

	result, err := handler.StopHandler(context.Background(), "root-1", "alice", "abort")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Action != ActionStopped {
		t.Errorf("Action = %q, want %q", result.Action, ActionStopped)
	}

	// Verify terminal state.
	meta, _ := store.GetMetadata("root-1")
	if meta[FieldState] != StateTerminated {
		t.Errorf("state = %q, want %q", meta[FieldState], StateTerminated)
	}
	if meta[FieldTerminalReason] != TerminalStopped {
		t.Errorf("terminal_reason = %q, want %q", meta[FieldTerminalReason], TerminalStopped)
	}

	_ = store
	_ = emitter
}

func TestStopHandler_WrongState_Terminated_NotStopped(t *testing.T) {
	handler, _, _ := setupWaitingManualHandler(t, map[string]string{
		FieldState:          StateTerminated,
		FieldTerminalReason: TerminalApproved,
	})

	_, err := handler.StopHandler(context.Background(), "root-1", "alice", "")
	if err == nil {
		t.Fatal("expected error for terminated bead")
	}
	if !contains(err.Error(), StateActive) {
		t.Errorf("error should mention expected state %q, got: %v", StateActive, err)
	}
	if !contains(err.Error(), StateWaitingManual) {
		t.Errorf("error should mention expected state %q, got: %v", StateWaitingManual, err)
	}
}

func TestStopHandler_Idempotent_AlreadyStopped(t *testing.T) {
	handler, store, emitter := setupWaitingManualHandler(t, map[string]string{
		FieldState:          StateTerminated,
		FieldTerminalReason: TerminalStopped,
		FieldTerminalActor:  "operator:bob",
	})
	_ = store

	result, err := handler.StopHandler(context.Background(), "root-1", "alice", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Action != ActionStopped {
		t.Errorf("Action = %q, want %q", result.Action, ActionStopped)
	}

	// No events should be emitted for idempotent no-op.
	if _, ok := emitter.findEvent(EventManualStop); ok {
		t.Error("should not emit event for idempotent no-op")
	}
}

func TestStopHandler_WriteOrdering(t *testing.T) {
	handler, store, _ := setupWaitingManualHandler(t, nil)

	result, err := handler.StopHandler(context.Background(), "root-1", "alice", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Action != ActionStopped {
		t.Fatalf("Action = %q, want %q", result.Action, ActionStopped)
	}

	// last_processed_wisp must be the very last write.
	lastKey := store.WriteLog[len(store.WriteLog)-1]
	if lastKey != FieldLastProcessedWisp {
		t.Errorf("last write = %q, want %q (dedup marker must be last)", lastKey, FieldLastProcessedWisp)
	}

	// terminal_reason and terminal_actor must appear before state.
	commitKeys := extractCommitKeys(store.WriteLog)
	reasonIdx, actorIdx, stateIdx := -1, -1, -1
	for i, key := range commitKeys {
		switch key {
		case FieldTerminalReason:
			if reasonIdx == -1 {
				reasonIdx = i
			}
		case FieldTerminalActor:
			if actorIdx == -1 {
				actorIdx = i
			}
		case FieldState:
			if stateIdx == -1 {
				stateIdx = i
			}
		}
	}
	if reasonIdx >= stateIdx {
		t.Errorf("terminal_reason (idx %d) must be written before state (idx %d)", reasonIdx, stateIdx)
	}
	if actorIdx >= stateIdx {
		t.Errorf("terminal_actor (idx %d) must be written before state (idx %d)", actorIdx, stateIdx)
	}
}

func TestStopHandler_EventPayloads(t *testing.T) {
	handler, _, emitter := setupWaitingManualHandler(t, nil)

	_, err := handler.StopHandler(context.Background(), "root-1", "alice", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Check ManualStop event.
	stopEv, ok := emitter.findEvent(EventManualStop)
	if !ok {
		t.Fatal("expected ConvergenceManualStop event")
	}
	if stopEv.EventID != EventIDManualStop("root-1") {
		t.Errorf("event_id = %q, want %q", stopEv.EventID, EventIDManualStop("root-1"))
	}

	var stopPayload ManualActionPayload
	if err := json.Unmarshal(stopEv.Payload, &stopPayload); err != nil {
		t.Fatalf("unmarshal stop payload: %v", err)
	}
	if stopPayload.Actor != "operator:alice" {
		t.Errorf("actor = %q, want %q", stopPayload.Actor, "operator:alice")
	}
	if stopPayload.PriorState != StateWaitingManual {
		t.Errorf("prior_state = %q, want %q", stopPayload.PriorState, StateWaitingManual)
	}
	if stopPayload.NewState != StateTerminated {
		t.Errorf("new_state = %q, want %q", stopPayload.NewState, StateTerminated)
	}

	// Check Terminated event.
	termEv, ok := emitter.findEvent(EventTerminated)
	if !ok {
		t.Fatal("expected ConvergenceTerminated event")
	}

	var termPayload TerminatedPayload
	if err := json.Unmarshal(termEv.Payload, &termPayload); err != nil {
		t.Fatalf("unmarshal terminated payload: %v", err)
	}
	if termPayload.TerminalReason != TerminalStopped {
		t.Errorf("terminal_reason = %q, want %q", termPayload.TerminalReason, TerminalStopped)
	}
	if termPayload.Actor != "operator:alice" {
		t.Errorf("actor = %q, want %q", termPayload.Actor, "operator:alice")
	}
}

func TestStopHandler_StopFromActive_PriorStateInEvent(t *testing.T) {
	handler, _, emitter := setupWaitingManualHandler(t, map[string]string{
		FieldState: StateActive,
	})

	_, err := handler.StopHandler(context.Background(), "root-1", "alice", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	stopEv, ok := emitter.findEvent(EventManualStop)
	if !ok {
		t.Fatal("expected ConvergenceManualStop event")
	}

	var payload ManualActionPayload
	if err := json.Unmarshal(stopEv.Payload, &payload); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	// Prior state should reflect the actual state before stop.
	if payload.PriorState != StateActive {
		t.Errorf("prior_state = %q, want %q", payload.PriorState, StateActive)
	}
}
