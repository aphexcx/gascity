package extmsg

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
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
			Delivered:    new(true),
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

func TestOutboundReservationIsNotReadyWork(t *testing.T) {
	store := beads.NewMemStore()
	svc := NewServices(store)
	req := PublishRequest{SessionID: "sender", IdempotencyKey: "key", Text: "hello"}
	id, _, err := svc.outbound.reserve(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	ready, err := store.Ready()
	if err != nil || len(ready) != 0 {
		t.Fatalf("receipt %s appeared as work: %v, %v", id, ready, err)
	}
}

func TestHandleOutboundRefusalCanRetryButUncertainPostCannot(t *testing.T) {
	freezeTestClock(t)
	fabric, _, captured, deps := newOutboundTestRig(t)
	ref := testConversationRef()
	_, err := fabric.Bindings.Bind(t.Context(), testControllerCaller(), BindInput{
		Conversation: ref, SessionID: "sender", Now: testNow(),
	})
	if err != nil {
		t.Fatal(err)
	}
	transport := &recordingTransport{reply: `{"delivered":false,"failure_kind":"auth"}`}
	adapter := NewHTTPAdapter("test", "http://local.invalid", AdapterCapabilities{})
	adapter.client.Transport = transport
	deps.Registry.Register(AdapterKey{Provider: ref.Provider, AccountID: ref.AccountID}, adapter)
	req := OutboundRequest{SessionID: "sender", Conversation: ref, Text: "hello", IdempotencyKey: "key"}
	send := func() PublishReceipt {
		t.Helper()
		result, err := HandleOutbound(t.Context(), deps, testControllerCaller(), req)
		if err != nil {
			t.Fatal(err)
		}
		return result.Receipt
	}
	if r := send(); r.Delivered == nil || r.Accepted() || r.FailureKind != PublishFailureAuth {
		t.Fatalf("auth refusal = %+v, want false", r)
	}
	if r, err := fabric.OutboundReceipt("sender", "key"); err != nil || r.Delivered == nil || r.Accepted() {
		t.Fatalf("stored refusal = %+v, %v", r, err)
	}
	// Some adapters report a timeout on their own provider POST as transient.
	transport.reply = `{"delivered":false,"failure_kind":"transient"}`
	if r := send(); r.Delivered != nil || r.FailureKind != PublishFailureUnknown {
		t.Fatalf("unconfirmed send = %+v, want unknown", r)
	}
	transport.reply = `{"delivered":true,"message_id":"duplicate"}`
	if r := send(); r.Delivered != nil || len(transport.seen()) != 2 || len(*captured) != 0 {
		t.Fatalf("ambiguous retry = %+v, attempts=%d events=%d", r, len(transport.seen()), len(*captured))
	}
}

func outboundRetryRig(t *testing.T, reply string) (Services, *recordingTransport, func() *OutboundResult) {
	t.Helper()
	fabric, _, _, deps := newOutboundTestRig(t)
	ref := testConversationRef()
	_, err := fabric.Bindings.Bind(t.Context(), testControllerCaller(), BindInput{
		Conversation: ref, SessionID: "sender", Now: time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	transport := &recordingTransport{reply: reply}
	adapter := NewHTTPAdapter("test", "http://local.invalid", AdapterCapabilities{})
	adapter.client.Transport = transport
	deps.Registry.Register(AdapterKey{Provider: ref.Provider, AccountID: ref.AccountID}, adapter)
	req := OutboundRequest{SessionID: "sender", Conversation: ref, Text: "Done.", IdempotencyKey: "key"}
	return fabric, transport, func() *OutboundResult {
		t.Helper()
		result, err := HandleOutbound(t.Context(), deps, testControllerCaller(), req)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
}

func TestOutboundAcceptedReceiptExpires(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fabric, transport, send := outboundRetryRig(t, `{"delivered":true,"message_id":"first"}`)
		if first := send(); !first.Receipt.Accepted() || first.Receipt.MessageID != "first" || first.TranscriptEntry == nil {
			t.Fatalf("first send = %+v", first)
		}
		transport.reply = `{"delivered":true,"message_id":"second"}`
		<-time.After(119 * time.Second)
		retry := send()
		if !retry.Replayed || !retry.Receipt.Accepted() || retry.Receipt.MessageID != "first" || retry.TranscriptEntry != nil || len(transport.seen()) != 1 {
			t.Fatalf("retry = %+v, posts = %d", retry, len(transport.seen()))
		}
		// Reading a receipt must not extend its lifetime.
		<-time.After(time.Second)
		if r, err := fabric.OutboundReceipt("sender", "key"); err != nil || r.Delivered != nil || r.FailureKind != PublishFailureUnknown {
			t.Errorf("expired lookup = %+v, %v, want unknown", r, err)
		}
		<-time.After(time.Second)
		next := send()
		if next.Replayed || !next.Receipt.Accepted() || next.Receipt.MessageID != "second" || len(transport.seen()) != 2 {
			t.Fatalf("later send = %+v, posts = %d", next, len(transport.seen()))
		}
		if next.TranscriptEntry == nil || next.TranscriptEntry.ProviderMessageID != "second" {
			t.Fatalf("later transcript = %+v", next.TranscriptEntry)
		}
		if r, err := fabric.OutboundReceipt("sender", "key"); err != nil || r.MessageID != "second" {
			t.Fatalf("new lookup = %+v, %v", r, err)
		}
	})
}

func TestOutboundTransientReceiptExpires(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, transport, send := outboundRetryRig(t, `{"delivered":false,"failure_kind":"transient"}`)
		if r := send().Receipt; r.Delivered != nil || r.FailureKind != PublishFailureUnknown {
			t.Fatalf("transient receipt = %+v, want unknown", r)
		}
		transport.reply = `{"delivered":true,"message_id":"recovered"}`
		<-time.After(time.Minute)
		retry := send()
		if !retry.Replayed || retry.Receipt.Delivered != nil || retry.Receipt.FailureKind != PublishFailureUnknown || len(transport.seen()) != 1 {
			t.Fatalf("retry = %+v, posts = %d", retry, len(transport.seen()))
		}
		<-time.After(time.Minute)
		next := send()
		if next.Replayed || !next.Receipt.Accepted() || next.Receipt.MessageID != "recovered" || len(transport.seen()) != 2 {
			t.Fatalf("retry at expiry = %+v, posts = %d", next, len(transport.seen()))
		}
	})
}

func TestOutboundLateSettlementAfterExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		svc := NewServices(beads.NewMemStore())
		req := PublishRequest{SessionID: "sender", IdempotencyKey: "key", Text: "Done."}
		first, _, err := svc.outbound.reserve(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		<-time.After(3 * time.Minute)
		next, replay, err := svc.outbound.reserve(t.Context(), req)
		if err != nil || replay != nil || next == "" {
			t.Fatalf("new reservation = %q, replay = %+v, err = %v", next, replay, err)
		}
		svc.outbound.finish(next, PublishReceipt{Delivered: new(true), MessageID: "second"})
		svc.outbound.finish(first, PublishReceipt{Delivered: new(true), MessageID: "first"})
		if r, err := svc.OutboundReceipt(req.SessionID, req.IdempotencyKey); err != nil || r.MessageID != "second" {
			t.Fatalf("late settlement replaced the new receipt: %+v, %v", r, err)
		}
	})
}

type slowSettlementStore struct{ beads.Store }

func (s slowSettlementStore) SetMetadata(id, key, value string) error {
	if key == "receipt" && value != "" {
		// The adapter has confirmed the post. Let its deadline expire while
		// the receipt is being saved, before either history write starts.
		<-time.After(publishTimeout + time.Second)
	}
	return s.Store.SetMetadata(id, key, value)
}

func TestOutboundHistoryAfterPublishDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fabric, _, _, deps := newOutboundTestRig(t)
		fabric.outbound.store = slowSettlementStore{fabric.outbound.store}
		ref := testConversationRef()
		_, err := fabric.Bindings.Bind(t.Context(), testControllerCaller(), BindInput{
			Conversation: ref, SessionID: "sender", Now: time.Now(),
		})
		if err != nil {
			t.Fatal(err)
		}
		result, err := HandleOutbound(t.Context(), deps, testControllerCaller(), OutboundRequest{
			SessionID: "sender", Conversation: ref, Text: "hello", IdempotencyKey: "late",
		})
		if err != nil {
			t.Fatal(err)
		}
		if !result.Receipt.Accepted() || result.DeliveryContext == nil || result.TranscriptEntry == nil {
			t.Fatalf("missing history for confirmed post: %+v", result)
		}
	})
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
	if !result.Receipt.Accepted() {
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
	if !result.Receipt.Accepted() {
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
