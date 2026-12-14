package extmsg

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/events"
)

// stubAdapter is a TransportAdapter that records Publish calls and returns a
// fixed receipt. It exists only for outbound_test.go; widen as needed.
type stubAdapter struct {
	mu       sync.Mutex
	name     string
	receipt  PublishReceipt
	publishs []PublishRequest
	err      error
}

func newStubAdapter(name string, ref ConversationRef) *stubAdapter {
	return &stubAdapter{
		name: name,
		receipt: PublishReceipt{
			MessageID:    "ext-msg-1",
			Conversation: ref,
			Delivered:    true,
		},
	}
}

func (a *stubAdapter) Name() string { return a.name }
func (a *stubAdapter) Capabilities() AdapterCapabilities {
	return AdapterCapabilities{}
}

func (a *stubAdapter) VerifyAndNormalizeInbound(_ context.Context, _ InboundPayload) (*ExternalInboundMessage, error) {
	return nil, errors.New("stubAdapter does not implement inbound")
}

func (a *stubAdapter) Publish(_ context.Context, req PublishRequest) (*PublishReceipt, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.err != nil {
		return nil, a.err
	}
	a.publishs = append(a.publishs, req)
	receipt := a.receipt
	receipt.Conversation = req.Conversation
	return &receipt, nil
}

func (a *stubAdapter) EnsureChildConversation(_ context.Context, _ ConversationRef, _ string) (*ConversationRef, error) {
	return nil, errors.New("stubAdapter does not implement child conversations")
}

type capturedEvent struct {
	Type    string
	Subject string
	Payload events.Payload
}

func newOutboundTestRig(t *testing.T) (Services, *stubAdapter, *[]capturedEvent, OutboundDeps) {
	t.Helper()
	store := beads.NewMemStore()
	fabric := NewServices(store)
	ref := testConversationRef()
	adapter := newStubAdapter("stub", ref)
	reg := NewAdapterRegistry()
	reg.Register(AdapterKey{Provider: ref.Provider, AccountID: ref.AccountID}, adapter)
	captured := make([]capturedEvent, 0)
	emit := func(eventType, subject string, payload events.Payload) {
		captured = append(captured, capturedEvent{Type: eventType, Subject: subject, Payload: payload})
	}
	deps := OutboundDeps{Services: fabric, Registry: reg, EmitEvent: emit}
	return fabric, adapter, &captured, deps
}

func TestHandleOutbound_BindingPathUnchanged(t *testing.T) {
	freezeTestClock(t)
	fabric, adapter, captured, deps := newOutboundTestRig(t)
	ref := testConversationRef()

	binding, err := fabric.Bindings.Bind(context.Background(), testControllerCaller(), BindInput{
		Conversation: ref,
		SessionID:    "sess-bound",
		Now:          testNow(),
	})
	if err != nil {
		t.Fatalf("Bind: %v", err)
	}

	result, err := HandleOutbound(context.Background(), deps, testControllerCaller(), OutboundRequest{
		SessionID:    "sess-bound",
		Conversation: ref,
		Text:         "hello",
	})
	if err != nil {
		t.Fatalf("HandleOutbound: %v", err)
	}
	if !result.Receipt.Delivered {
		t.Fatalf("Receipt.Delivered = false, want true")
	}
	if len(adapter.publishs) != 1 {
		t.Fatalf("adapter publishes = %d, want 1", len(adapter.publishs))
	}
	if adapter.publishs[0].SessionID != "sess-bound" {
		t.Fatalf("adapter publish SessionID = %q, want sess-bound", adapter.publishs[0].SessionID)
	}
	if result.DeliveryContext == nil {
		t.Fatalf("DeliveryContext = nil, want recorded")
	}
	if result.DeliveryContext.SessionID != "sess-bound" {
		t.Fatalf("DeliveryContext.SessionID = %q, want sess-bound", result.DeliveryContext.SessionID)
	}
	if result.DeliveryContext.BindingGeneration != binding.BindingGeneration {
		t.Fatalf("DeliveryContext.BindingGeneration = %d, want %d",
			result.DeliveryContext.BindingGeneration, binding.BindingGeneration)
	}
	if len(*captured) != 1 {
		t.Fatalf("captured events = %d, want 1", len(*captured))
	}
	if (*captured)[0].Type != events.ExtMsgOutbound {
		t.Fatalf("event type = %q, want %q", (*captured)[0].Type, events.ExtMsgOutbound)
	}
	if (*captured)[0].Subject != "sess-bound" {
		t.Fatalf("event subject = %q, want sess-bound", (*captured)[0].Subject)
	}
}

func TestHandleOutbound_RoomBoundParticipantPublishes(t *testing.T) {
	freezeTestClock(t)
	fabric, adapter, _, deps := newOutboundTestRig(t)
	ref := testConversationRef()

	group, err := fabric.Groups.EnsureGroup(context.Background(), testControllerCaller(), EnsureGroupInput{
		RootConversation: ref,
		Mode:             GroupModeLauncher,
	})
	if err != nil {
		t.Fatalf("EnsureGroup: %v", err)
	}
	if _, err := fabric.Groups.UpsertParticipant(context.Background(), testControllerCaller(), UpsertParticipantInput{
		GroupID:   group.ID,
		Handle:    "alpha",
		SessionID: "sess-room",
	}); err != nil {
		t.Fatalf("UpsertParticipant: %v", err)
	}

	result, err := HandleOutbound(context.Background(), deps, testControllerCaller(), OutboundRequest{
		SessionID:    "sess-room",
		Conversation: ref,
		Text:         "hello",
	})
	if err != nil {
		t.Fatalf("HandleOutbound: %v", err)
	}
	if !result.Receipt.Delivered {
		t.Fatalf("Receipt.Delivered = false, want true")
	}
	if len(adapter.publishs) != 1 {
		t.Fatalf("adapter publishes = %d, want 1", len(adapter.publishs))
	}
	// Delivery context is binding-only; group fallback path skips it.
	if result.DeliveryContext != nil {
		t.Fatalf("DeliveryContext = %#v, want nil on group path", result.DeliveryContext)
	}
	// Transcript append remains the authoritative outbound record on the group path.
	if result.TranscriptEntry == nil {
		t.Fatalf("TranscriptEntry = nil, want appended")
	}
	if result.TranscriptEntry.SourceSessionID != "sess-room" {
		t.Fatalf("TranscriptEntry.SourceSessionID = %q, want sess-room", result.TranscriptEntry.SourceSessionID)
	}
}

func TestHandleOutbound_RoomBoundNonParticipantRejected(t *testing.T) {
	freezeTestClock(t)
	fabric, adapter, captured, deps := newOutboundTestRig(t)
	ref := testConversationRef()

	group, err := fabric.Groups.EnsureGroup(context.Background(), testControllerCaller(), EnsureGroupInput{
		RootConversation: ref,
		Mode:             GroupModeLauncher,
	})
	if err != nil {
		t.Fatalf("EnsureGroup: %v", err)
	}
	if _, err := fabric.Groups.UpsertParticipant(context.Background(), testControllerCaller(), UpsertParticipantInput{
		GroupID:   group.ID,
		Handle:    "alpha",
		SessionID: "sess-room",
	}); err != nil {
		t.Fatalf("UpsertParticipant: %v", err)
	}

	_, err = HandleOutbound(context.Background(), deps, testControllerCaller(), OutboundRequest{
		SessionID:    "sess-stranger",
		Conversation: ref,
		Text:         "hello",
	})
	if err == nil {
		t.Fatalf("HandleOutbound(non-participant) error = nil, want rejection")
	}
	// Preserve historical error contract used by API tier (422) and external callers.
	if !strings.Contains(err.Error(), "no active binding for conversation") {
		t.Fatalf("HandleOutbound(non-participant) error = %v, want 'no active binding for conversation' substring", err)
	}
	if len(adapter.publishs) != 0 {
		t.Fatalf("adapter publishes = %d, want 0 on rejection", len(adapter.publishs))
	}
	if len(*captured) != 0 {
		t.Fatalf("captured events = %d, want 0 on rejection", len(*captured))
	}
}

func TestHandleOutbound_NoBindingNoGroupReturnsActiveBindingError(t *testing.T) {
	freezeTestClock(t)
	_, adapter, captured, deps := newOutboundTestRig(t)
	ref := testConversationRef()

	_, err := HandleOutbound(context.Background(), deps, testControllerCaller(), OutboundRequest{
		SessionID:    "sess-x",
		Conversation: ref,
		Text:         "hello",
	})
	if err == nil {
		t.Fatalf("HandleOutbound error = nil, want 'no active binding'")
	}
	if !strings.Contains(err.Error(), "no active binding for conversation") {
		t.Fatalf("HandleOutbound error = %v, want 'no active binding for conversation' substring", err)
	}
	if len(adapter.publishs) != 0 {
		t.Fatalf("adapter publishes = %d, want 0", len(adapter.publishs))
	}
	if len(*captured) != 0 {
		t.Fatalf("captured events = %d, want 0", len(*captured))
	}
}

func TestHandleOutbound_NoBindingEmptySessionReturnsActiveBindingError(t *testing.T) {
	freezeTestClock(t)
	_, adapter, captured, deps := newOutboundTestRig(t)
	ref := testConversationRef()

	_, err := HandleOutbound(context.Background(), deps, testControllerCaller(), OutboundRequest{
		SessionID:    "",
		Conversation: ref,
		Text:         "hello",
	})
	if err == nil {
		t.Fatalf("HandleOutbound error = nil, want 'no active binding'")
	}
	if !strings.Contains(err.Error(), "no active binding for conversation") {
		t.Fatalf("HandleOutbound error = %v, want 'no active binding for conversation' substring", err)
	}
	if len(adapter.publishs) != 0 {
		t.Fatalf("adapter publishes = %d, want 0", len(adapter.publishs))
	}
	if len(*captured) != 0 {
		t.Fatalf("captured events = %d, want 0", len(*captured))
	}
}

func TestHandleOutbound_GroupRouteEmitsEventOnPublishingSession(t *testing.T) {
	freezeTestClock(t)
	fabric, _, captured, deps := newOutboundTestRig(t)
	ref := testConversationRef()

	group, err := fabric.Groups.EnsureGroup(context.Background(), testControllerCaller(), EnsureGroupInput{
		RootConversation: ref,
		Mode:             GroupModeLauncher,
	})
	if err != nil {
		t.Fatalf("EnsureGroup: %v", err)
	}
	if _, err := fabric.Groups.UpsertParticipant(context.Background(), testControllerCaller(), UpsertParticipantInput{
		GroupID:   group.ID,
		Handle:    "alpha",
		SessionID: "sess-room",
	}); err != nil {
		t.Fatalf("UpsertParticipant: %v", err)
	}

	if _, err := HandleOutbound(context.Background(), deps, testControllerCaller(), OutboundRequest{
		SessionID:    "sess-room",
		Conversation: ref,
		Text:         "hello",
	}); err != nil {
		t.Fatalf("HandleOutbound: %v", err)
	}
	if len(*captured) != 1 {
		t.Fatalf("captured events = %d, want 1", len(*captured))
	}
	if (*captured)[0].Type != events.ExtMsgOutbound {
		t.Fatalf("event type = %q, want %q", (*captured)[0].Type, events.ExtMsgOutbound)
	}
	// Subject is the publishing session (the participant), not a binding session.
	if (*captured)[0].Subject != "sess-room" {
		t.Fatalf("event subject = %q, want sess-room (publishing session)", (*captured)[0].Subject)
	}
}

func TestHandleOutbound_BindingMismatchRejected(t *testing.T) {
	freezeTestClock(t)
	fabric, adapter, captured, deps := newOutboundTestRig(t)
	ref := testConversationRef()

	if _, err := fabric.Bindings.Bind(context.Background(), testControllerCaller(), BindInput{
		Conversation: ref,
		SessionID:    "sess-owner",
		Now:          testNow(),
	}); err != nil {
		t.Fatalf("Bind: %v", err)
	}

	_, err := HandleOutbound(context.Background(), deps, testControllerCaller(), OutboundRequest{
		SessionID:    "sess-other",
		Conversation: ref,
		Text:         "hello",
	})
	if err == nil {
		t.Fatalf("HandleOutbound(mismatched session) error = nil, want rejection")
	}
	if !strings.Contains(err.Error(), "does not own binding") {
		t.Fatalf("HandleOutbound(mismatched session) error = %v, want 'does not own binding' substring", err)
	}
	if len(adapter.publishs) != 0 {
		t.Fatalf("adapter publishes = %d, want 0 on rejection", len(adapter.publishs))
	}
	// The rejection is no longer silent: a structured mismatch warning fires
	// so the cross-wire is observable (RCA gc-5aie6). No outbound event,
	// because nothing was published.
	if len(*captured) != 1 {
		t.Fatalf("captured events = %d, want 1 (mismatch warning) on rejection", len(*captured))
	}
	ev := (*captured)[0]
	if ev.Type != events.ExtMsgOutboundChannelMismatch {
		t.Fatalf("event type = %q, want %q", ev.Type, events.ExtMsgOutboundChannelMismatch)
	}
	if ev.Subject != "sess-other" {
		t.Fatalf("event subject = %q, want sess-other (the posting session)", ev.Subject)
	}
	payload, ok := ev.Payload.(OutboundChannelMismatchPayload)
	if !ok {
		t.Fatalf("event payload type = %T, want OutboundChannelMismatchPayload", ev.Payload)
	}
	if payload.PostingSession != "sess-other" {
		t.Fatalf("payload.PostingSession = %q, want sess-other", payload.PostingSession)
	}
	if payload.OwnerSession != "sess-owner" {
		t.Fatalf("payload.OwnerSession = %q, want sess-owner", payload.OwnerSession)
	}
	if payload.ConversationID != ref.ConversationID {
		t.Fatalf("payload.ConversationID = %q, want %q", payload.ConversationID, ref.ConversationID)
	}
}

// TestHandleOutbound_OwnBindingNoMismatchEvent confirms the mismatch warning
// is scoped to genuine cross-wires: a session publishing into the channel it
// owns emits only the normal outbound event, never a mismatch warning.
func TestHandleOutbound_OwnBindingNoMismatchEvent(t *testing.T) {
	freezeTestClock(t)
	fabric, _, captured, deps := newOutboundTestRig(t)
	ref := testConversationRef()

	if _, err := fabric.Bindings.Bind(context.Background(), testControllerCaller(), BindInput{
		Conversation: ref,
		SessionID:    "sess-owner",
		Now:          testNow(),
	}); err != nil {
		t.Fatalf("Bind: %v", err)
	}

	if _, err := HandleOutbound(context.Background(), deps, testControllerCaller(), OutboundRequest{
		SessionID:    "sess-owner",
		Conversation: ref,
		Text:         "hello",
	}); err != nil {
		t.Fatalf("HandleOutbound: %v", err)
	}
	for _, ev := range *captured {
		if ev.Type == events.ExtMsgOutboundChannelMismatch {
			t.Fatalf("unexpected mismatch warning on own-channel publish: %#v", ev)
		}
	}
}

// TestHandleOutbound_TranscriptRecordsReplyTo confirms an outbound reply's
// transcript row names the line it answers: the reply-to the caller hands
// the adapter is the same one the stored row carries, so a reader of the
// store can tie a reply to its line (gf-wbj2).
func TestHandleOutbound_TranscriptRecordsReplyTo(t *testing.T) {
	freezeTestClock(t)
	fabric, adapter, _, deps := newOutboundTestRig(t)
	ref := testConversationRef()

	if _, err := fabric.Bindings.Bind(context.Background(), testControllerCaller(), BindInput{
		Conversation: ref,
		SessionID:    "sess-bound",
		Now:          testNow(),
	}); err != nil {
		t.Fatalf("Bind: %v", err)
	}

	const replyTo = "1796700000.000100"
	result, err := HandleOutbound(context.Background(), deps, testControllerCaller(), OutboundRequest{
		SessionID:        "sess-bound",
		Conversation:     ref,
		Text:             "hello",
		ReplyToMessageID: replyTo,
	})
	if err != nil {
		t.Fatalf("HandleOutbound: %v", err)
	}
	if got := adapter.publishs[0].ReplyToMessageID; got != replyTo {
		t.Fatalf("adapter publish ReplyToMessageID = %q, want %q", got, replyTo)
	}
	if result.TranscriptEntry == nil {
		t.Fatalf("TranscriptEntry = nil, want the appended outbound row")
	}
	if got := result.TranscriptEntry.ReplyToMessageID; got != replyTo {
		t.Fatalf("TranscriptEntry.ReplyToMessageID = %q, want %q", got, replyTo)
	}

	entries, err := fabric.Transcript.List(context.Background(), ListTranscriptInput{
		Caller:       testControllerCaller(),
		Conversation: ref,
	})
	if err != nil {
		t.Fatalf("Transcript.List: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("transcript entries = %d, want 1", len(entries))
	}
	if entries[0].Kind != TranscriptMessageOutbound {
		t.Fatalf("stored entry kind = %q, want outbound", entries[0].Kind)
	}
	if got := entries[0].ReplyToMessageID; got != replyTo {
		t.Fatalf("stored entry ReplyToMessageID = %q, want %q", got, replyTo)
	}
}

// --- ResolveOutbound unit tests ---

func TestResolveOutbound_NoGroup(t *testing.T) {
	freezeTestClock(t)
	store := beads.NewMemStore()
	svc := NewGroupService(store)
	ref := testConversationRef()

	decision, err := svc.ResolveOutbound(context.Background(), ref, "sess-x")
	if err != nil {
		t.Fatalf("ResolveOutbound: %v", err)
	}
	if decision == nil {
		t.Fatal("ResolveOutbound = nil, want NoMatch decision")
	}
	if decision.Match != GroupRouteNoMatch {
		t.Fatalf("decision.Match = %q, want %q", decision.Match, GroupRouteNoMatch)
	}
}

func TestResolveOutbound_ParticipantMatch(t *testing.T) {
	freezeTestClock(t)
	store := beads.NewMemStore()
	svc := NewGroupService(store)
	ref := testConversationRef()

	group, err := svc.EnsureGroup(context.Background(), testControllerCaller(), EnsureGroupInput{
		RootConversation: ref,
		Mode:             GroupModeLauncher,
	})
	if err != nil {
		t.Fatalf("EnsureGroup: %v", err)
	}
	if _, err := svc.UpsertParticipant(context.Background(), testControllerCaller(), UpsertParticipantInput{
		GroupID:   group.ID,
		Handle:    "alpha",
		SessionID: "sess-a",
	}); err != nil {
		t.Fatalf("UpsertParticipant: %v", err)
	}

	decision, err := svc.ResolveOutbound(context.Background(), ref, "sess-a")
	if err != nil {
		t.Fatalf("ResolveOutbound: %v", err)
	}
	if decision == nil {
		t.Fatal("ResolveOutbound = nil, want match decision")
	}
	if decision.Match != GroupRouteParticipantMatch {
		t.Fatalf("decision.Match = %q, want %q", decision.Match, GroupRouteParticipantMatch)
	}
	if decision.GroupID != group.ID {
		t.Fatalf("decision.GroupID = %q, want %q", decision.GroupID, group.ID)
	}
	if decision.Participant.SessionID != "sess-a" {
		t.Fatalf("decision.Participant.SessionID = %q, want sess-a", decision.Participant.SessionID)
	}
	if decision.Participant.Handle != "alpha" {
		t.Fatalf("decision.Participant.Handle = %q, want alpha", decision.Participant.Handle)
	}
}

func TestResolveOutbound_ParticipantMiss(t *testing.T) {
	freezeTestClock(t)
	store := beads.NewMemStore()
	svc := NewGroupService(store)
	ref := testConversationRef()

	group, err := svc.EnsureGroup(context.Background(), testControllerCaller(), EnsureGroupInput{
		RootConversation: ref,
		Mode:             GroupModeLauncher,
	})
	if err != nil {
		t.Fatalf("EnsureGroup: %v", err)
	}
	if _, err := svc.UpsertParticipant(context.Background(), testControllerCaller(), UpsertParticipantInput{
		GroupID:   group.ID,
		Handle:    "alpha",
		SessionID: "sess-a",
	}); err != nil {
		t.Fatalf("UpsertParticipant: %v", err)
	}

	decision, err := svc.ResolveOutbound(context.Background(), ref, "sess-stranger")
	if err != nil {
		t.Fatalf("ResolveOutbound: %v", err)
	}
	if decision == nil {
		t.Fatal("ResolveOutbound = nil, want NoMatch decision")
	}
	if decision.Match != GroupRouteNoMatch {
		t.Fatalf("decision.Match = %q, want %q", decision.Match, GroupRouteNoMatch)
	}
	if decision.GroupID != group.ID {
		t.Fatalf("decision.GroupID = %q, want %q (group exists, only participant missing)", decision.GroupID, group.ID)
	}
}

func TestResolveOutbound_EmptySessionRejected(t *testing.T) {
	freezeTestClock(t)
	store := beads.NewMemStore()
	svc := NewGroupService(store)
	ref := testConversationRef()

	cases := []string{"", "   ", "\t"}
	for _, sessionID := range cases {
		t.Run("session_"+sessionID, func(t *testing.T) {
			_, err := svc.ResolveOutbound(context.Background(), ref, sessionID)
			if err == nil {
				t.Fatalf("ResolveOutbound(%q) error = nil, want ErrInvalidInput", sessionID)
			}
			if !errors.Is(err, ErrInvalidInput) {
				t.Fatalf("ResolveOutbound(%q) error = %v, want ErrInvalidInput", sessionID, err)
			}
		})
	}
}

type stubBindingServiceFault struct {
	BindingService
	resolveFn func(context.Context, ConversationRef) (*SessionBindingRecord, error)
}

func (s stubBindingServiceFault) ResolveByConversation(ctx context.Context, ref ConversationRef) (*SessionBindingRecord, error) {
	return s.resolveFn(ctx, ref)
}

type stubGroupServiceFault struct {
	GroupService
	resolveFn func(context.Context, ConversationRef, string) (*GroupOutboundDecision, error)
}

func (s stubGroupServiceFault) ResolveOutbound(ctx context.Context, ref ConversationRef, sessionID string) (*GroupOutboundDecision, error) {
	return s.resolveFn(ctx, ref, sessionID)
}

type stubDeliveryServiceFault struct {
	DeliveryContextService
	recordErr error
}

func (s stubDeliveryServiceFault) Record(context.Context, Caller, DeliveryContextRecord) error {
	return s.recordErr
}

type stubTranscriptServiceFault struct {
	TranscriptService
	appendErr error
}

func (s stubTranscriptServiceFault) Append(context.Context, AppendTranscriptInput) (ConversationTranscriptRecord, bool, error) {
	return ConversationTranscriptRecord{}, false, s.appendErr
}

func assertOutboundStepError(t *testing.T, err error, wantStep OutboundStep) {
	t.Helper()
	if err == nil {
		t.Fatalf("err = nil, want *OutboundStepError(%q)", wantStep)
	}
	var stepErr *OutboundStepError
	if !errors.As(err, &stepErr) {
		t.Fatalf("err = %T (%v), want *OutboundStepError(%q)", err, err, wantStep)
	}
	if stepErr.Step != wantStep {
		t.Fatalf("stepErr.Step = %q, want %q (err=%v)", stepErr.Step, wantStep, err)
	}
	if !strings.Contains(err.Error(), "step="+string(wantStep)) {
		t.Fatalf("err.Error() = %q, want substring %q", err.Error(), "step="+string(wantStep))
	}
}

func TestHandleOutbound_EveryStepNamesFailure(t *testing.T) {
	freezeTestClock(t)
	ref := testConversationRef()

	t.Run("binding-resolve", func(t *testing.T) {
		_, _, _, deps := newOutboundTestRig(t)
		deps.Services.Bindings = stubBindingServiceFault{
			BindingService: deps.Services.Bindings,
			resolveFn: func(context.Context, ConversationRef) (*SessionBindingRecord, error) {
				return nil, errors.New("backing store boom")
			},
		}
		_, err := HandleOutbound(context.Background(), deps, testControllerCaller(), OutboundRequest{
			SessionID:    "sess-1",
			Conversation: ref,
			Text:         "hello",
		})
		assertOutboundStepError(t, err, OutboundStepBindingResolve)
	})

	t.Run("binding-resolve empty session no binding", func(t *testing.T) {
		_, _, _, deps := newOutboundTestRig(t)
		_, err := HandleOutbound(context.Background(), deps, testControllerCaller(), OutboundRequest{
			SessionID:    "",
			Conversation: ref,
			Text:         "hello",
		})
		assertOutboundStepError(t, err, OutboundStepBindingResolve)
		if !errors.Is(err, ErrBindingNotFound) {
			t.Fatalf("err = %v, want ErrBindingNotFound", err)
		}
	})

	t.Run("session-authorize mismatch", func(t *testing.T) {
		fabric, _, _, deps := newOutboundTestRig(t)
		if _, err := fabric.Bindings.Bind(context.Background(), testControllerCaller(), BindInput{
			Conversation: ref,
			SessionID:    "sess-owner",
			Now:          testNow(),
		}); err != nil {
			t.Fatalf("Bind: %v", err)
		}
		_, err := HandleOutbound(context.Background(), deps, testControllerCaller(), OutboundRequest{
			SessionID:    "sess-other",
			Conversation: ref,
			Text:         "hello",
		})
		assertOutboundStepError(t, err, OutboundStepSessionAuthorize)
		if !errors.Is(err, ErrBindingMismatch) {
			t.Fatalf("err = %v, want ErrBindingMismatch", err)
		}
	})

	t.Run("session-authorize selector error", func(t *testing.T) {
		fabric, _, _, deps := newOutboundTestRig(t)
		if _, err := fabric.Bindings.Bind(context.Background(), testControllerCaller(), BindInput{
			Conversation: ref,
			AgentName:    "myrig/worker",
			Now:          testNow(),
		}); err != nil {
			t.Fatalf("Bind: %v", err)
		}
		deps.ResolveSessionSelector = func(context.Context, string) (string, error) {
			return "", context.DeadlineExceeded
		}
		_, err := HandleOutbound(context.Background(), deps, testControllerCaller(), OutboundRequest{
			SessionID:    "sess-1",
			Conversation: ref,
			Text:         "hello",
		})
		assertOutboundStepError(t, err, OutboundStepSessionAuthorize)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want DeadlineExceeded", err)
		}
	})

	t.Run("group-route error", func(t *testing.T) {
		_, _, _, deps := newOutboundTestRig(t)
		deps.Services.Groups = stubGroupServiceFault{
			GroupService: deps.Services.Groups,
			resolveFn: func(context.Context, ConversationRef, string) (*GroupOutboundDecision, error) {
				return nil, errors.New("group lookup failed")
			},
		}
		_, err := HandleOutbound(context.Background(), deps, testControllerCaller(), OutboundRequest{
			SessionID:    "sess-1",
			Conversation: ref,
			Text:         "hello",
		})
		assertOutboundStepError(t, err, OutboundStepGroupRoute)
	})

	t.Run("group-route no match", func(t *testing.T) {
		_, _, _, deps := newOutboundTestRig(t)
		_, err := HandleOutbound(context.Background(), deps, testControllerCaller(), OutboundRequest{
			SessionID:    "sess-1",
			Conversation: ref,
			Text:         "hello",
		})
		assertOutboundStepError(t, err, OutboundStepGroupRoute)
		if !strings.Contains(err.Error(), "no active binding for conversation") {
			t.Fatalf("err = %v, want historical phrase", err)
		}
		if !errors.Is(err, ErrBindingNotFound) {
			t.Fatalf("err = %v, want ErrBindingNotFound", err)
		}
	})

	t.Run("adapter-lookup missing", func(t *testing.T) {
		fabric, _, _, deps := newOutboundTestRig(t)
		if _, err := fabric.Bindings.Bind(context.Background(), testControllerCaller(), BindInput{
			Conversation: ref,
			SessionID:    "sess-bound",
			Now:          testNow(),
		}); err != nil {
			t.Fatalf("Bind: %v", err)
		}
		deps.Registry = NewAdapterRegistry()
		_, err := HandleOutbound(context.Background(), deps, testControllerCaller(), OutboundRequest{
			SessionID:    "sess-bound",
			Conversation: ref,
			Text:         "hello",
		})
		assertOutboundStepError(t, err, OutboundStepAdapterLookup)
	})

	t.Run("adapter-lookup nil registry", func(t *testing.T) {
		_, _, _, deps := newOutboundTestRig(t)
		deps.Registry = nil
		_, err := HandleOutbound(context.Background(), deps, testControllerCaller(), OutboundRequest{
			SessionID:    "sess-bound",
			Conversation: ref,
			Text:         "hello",
		})
		assertOutboundStepError(t, err, OutboundStepAdapterLookup)
	})

	t.Run("adapter-publish error", func(t *testing.T) {
		fabric, adapter, _, deps := newOutboundTestRig(t)
		if _, err := fabric.Bindings.Bind(context.Background(), testControllerCaller(), BindInput{
			Conversation: ref,
			SessionID:    "sess-bound",
			Now:          testNow(),
		}); err != nil {
			t.Fatalf("Bind: %v", err)
		}
		adapter.err = errors.New("adapter transport failure")
		_, err := HandleOutbound(context.Background(), deps, testControllerCaller(), OutboundRequest{
			SessionID:    "sess-bound",
			Conversation: ref,
			Text:         "hello",
		})
		assertOutboundStepError(t, err, OutboundStepAdapterPublish)
	})

	t.Run("delivery-record non-fatal step error", func(t *testing.T) {
		fabric, _, _, deps := newOutboundTestRig(t)
		if _, err := fabric.Bindings.Bind(context.Background(), testControllerCaller(), BindInput{
			Conversation: ref,
			SessionID:    "sess-bound",
			Now:          testNow(),
		}); err != nil {
			t.Fatalf("Bind: %v", err)
		}
		deps.Services.Delivery = stubDeliveryServiceFault{
			DeliveryContextService: deps.Services.Delivery,
			recordErr:              errors.New("delivery write timeout"),
		}
		res, err := HandleOutbound(context.Background(), deps, testControllerCaller(), OutboundRequest{
			SessionID:    "sess-bound",
			Conversation: ref,
			Text:         "hello",
		})
		if err != nil {
			t.Fatalf("HandleOutbound returned fatal err after delivery: %v", err)
		}
		if !res.Receipt.Delivered || res.DeliveryContext != nil {
			t.Fatalf("result = %+v, want delivered with nil DeliveryContext", res)
		}
		if len(res.PostPublishErrors) != 1 {
			t.Fatalf("PostPublishErrors = %v, want 1 delivery-record error", res.PostPublishErrors)
		}
		assertOutboundStepError(t, res.PostPublishErrors[0], OutboundStepDeliveryRecord)
	})

	t.Run("transcript-append non-fatal step error", func(t *testing.T) {
		fabric, _, _, deps := newOutboundTestRig(t)
		if _, err := fabric.Bindings.Bind(context.Background(), testControllerCaller(), BindInput{
			Conversation: ref,
			SessionID:    "sess-bound",
			Now:          testNow(),
		}); err != nil {
			t.Fatalf("Bind: %v", err)
		}
		deps.Services.Transcript = stubTranscriptServiceFault{
			TranscriptService: deps.Services.Transcript,
			appendErr:         errors.New("transcript store unavailable"),
		}
		res, err := HandleOutbound(context.Background(), deps, testControllerCaller(), OutboundRequest{
			SessionID:    "sess-bound",
			Conversation: ref,
			Text:         "hello",
		})
		if err != nil {
			t.Fatalf("HandleOutbound returned fatal err after delivery: %v", err)
		}
		if !res.Receipt.Delivered || res.TranscriptEntry != nil {
			t.Fatalf("result = %+v, want delivered with nil TranscriptEntry", res)
		}
		if len(res.PostPublishErrors) != 1 {
			t.Fatalf("PostPublishErrors = %v, want 1 transcript-append error", res.PostPublishErrors)
		}
		assertOutboundStepError(t, res.PostPublishErrors[0], OutboundStepTranscriptAppend)
	})
}

func TestHandleOutbound_PrePublishPassesBoundedServerDeadline(t *testing.T) {
	freezeTestClock(t)
	if DefaultOutboundPrePublishTimeout <= 0 || DefaultOutboundPrePublishTimeout >= 30*time.Second {
		t.Fatalf("DefaultOutboundPrePublishTimeout = %s, want > 0 and < 30s", DefaultOutboundPrePublishTimeout)
	}
	ref := testConversationRef()
	_, _, _, deps := newOutboundTestRig(t)

	var seenDeadline time.Time
	var hasDeadline bool
	deps.Services.Bindings = stubBindingServiceFault{
		BindingService: deps.Services.Bindings,
		resolveFn: func(ctx context.Context, _ ConversationRef) (*SessionBindingRecord, error) {
			seenDeadline, hasDeadline = ctx.Deadline()
			return nil, errors.New("stop")
		},
	}
	before := time.Now()
	_, _ = HandleOutbound(context.Background(), deps, testControllerCaller(), OutboundRequest{
		SessionID:    "sess-1",
		Conversation: ref,
		Text:         "hello",
	})
	if !hasDeadline {
		t.Fatalf("ResolveByConversation received context without deadline; want bounded server deadline < 30s")
	}
	remaining := seenDeadline.Sub(before)
	if remaining <= 0 || remaining >= 30*time.Second {
		t.Fatalf("pre-publish deadline = %s from call start, want > 0 and < 30s", remaining)
	}
}

func TestHandleOutbound_PrePublishDeadlineBoundsStuckStepsAndExcludesPublish(t *testing.T) {
	freezeTestClock(t)
	ref := testConversationRef()

	t.Run("stuck binding-resolve ignoring ctx aborts inside deadline", func(t *testing.T) {
		_, _, _, deps := newOutboundTestRig(t)
		deps.PrePublishTimeout = 40 * time.Millisecond
		block := make(chan struct{})
		defer close(block)
		deps.Services.Bindings = stubBindingServiceFault{
			BindingService: deps.Services.Bindings,
			resolveFn: func(context.Context, ConversationRef) (*SessionBindingRecord, error) {
				<-block
				return nil, nil
			},
		}
		started := time.Now()
		_, err := HandleOutbound(context.Background(), deps, testControllerCaller(), OutboundRequest{
			SessionID:    "sess-1",
			Conversation: ref,
			Text:         "hello",
		})
		elapsed := time.Since(started)
		assertOutboundStepError(t, err, OutboundStepBindingResolve)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want context.DeadlineExceeded", err)
		}
		if elapsed > time.Second {
			t.Fatalf("stuck binding-resolve took %s, want promptly after 40ms deadline", elapsed)
		}
	})

	t.Run("stuck group-route aborts inside deadline", func(t *testing.T) {
		_, _, _, deps := newOutboundTestRig(t)
		deps.PrePublishTimeout = 40 * time.Millisecond
		deps.Services.Groups = stubGroupServiceFault{
			GroupService: deps.Services.Groups,
			resolveFn: func(ctx context.Context, _ ConversationRef, _ string) (*GroupOutboundDecision, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			},
		}
		_, err := HandleOutbound(context.Background(), deps, testControllerCaller(), OutboundRequest{
			SessionID:    "sess-1",
			Conversation: ref,
			Text:         "hello",
		})
		assertOutboundStepError(t, err, OutboundStepGroupRoute)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want context.DeadlineExceeded", err)
		}
	})

	t.Run("adapter publish runs under caller ctx not canceled prePublishCtx", func(t *testing.T) {
		fabric, _, _, deps := newOutboundTestRig(t)
		deps.PrePublishTimeout = 40 * time.Millisecond
		if _, err := fabric.Bindings.Bind(context.Background(), testControllerCaller(), BindInput{
			Conversation: ref,
			SessionID:    "sess-bound",
			Now:          testNow(),
		}); err != nil {
			t.Fatalf("Bind: %v", err)
		}
		var publishCtxErr error
		var publishHasDeadline bool
		checkAdapter := &ctxInspectAdapter{
			stubAdapter: newStubAdapter("inspect", ref),
			onPublish: func(ctx context.Context) {
				publishCtxErr = ctx.Err()
				_, publishHasDeadline = ctx.Deadline()
			},
		}
		deps.Registry = NewAdapterRegistry()
		deps.Registry.Register(AdapterKey{Provider: ref.Provider, AccountID: ref.AccountID}, checkAdapter)

		res, err := HandleOutbound(context.Background(), deps, testControllerCaller(), OutboundRequest{
			SessionID:    "sess-bound",
			Conversation: ref,
			Text:         "hello",
		})
		if err != nil {
			t.Fatalf("HandleOutbound: %v", err)
		}
		if !res.Receipt.Delivered {
			t.Fatalf("Receipt.Delivered = false, want true")
		}
		if publishCtxErr != nil {
			t.Fatalf("adapter.Publish received canceled ctx: %v", publishCtxErr)
		}
		if publishHasDeadline {
			t.Fatalf("adapter.Publish inherited pre-publish deadline from Background caller ctx")
		}
	})
}

type ctxInspectAdapter struct {
	*stubAdapter
	onPublish func(context.Context)
}

func (a *ctxInspectAdapter) Publish(ctx context.Context, req PublishRequest) (*PublishReceipt, error) {
	if a.onPublish != nil {
		a.onPublish(ctx)
	}
	return a.stubAdapter.Publish(ctx, req)
}
