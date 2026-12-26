package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/extmsg"
	"github.com/gastownhall/gascity/internal/runtime"
)

// A closed gate is a deterministic stand-in for a store whose first read
// takes longer than both HTTP deadlines. No sleeps drive the test.
type inboundReadGate struct {
	beads.Store
	calls   atomic.Int32
	release chan struct{}
}

func (g *inboundReadGate) List(q beads.ListQuery) ([]beads.Bead, error) {
	g.calls.Add(1)
	<-g.release
	return g.Store.List(q)
}

func (g *inboundReadGate) Get(id string) (beads.Bead, error) {
	g.calls.Add(1)
	<-g.release
	return g.Store.Get(id)
}

type inboundFixture struct {
	fs  *fakeState
	srv *Server
	ref extmsg.ConversationRef
	id  string
}

func boundInbound(t *testing.T) inboundFixture {
	t.Helper()
	fs, srv, svc, ref := newExtMsgAgentBindingFixture(t)
	info := createTestSession(t, fs.cityBeadStore, fs.sp, "Receiver")
	if _, err := svc.Bindings.Bind(t.Context(), extmsg.Caller{Kind: extmsg.CallerController, ID: "test"}, extmsg.BindInput{Conversation: ref, SessionID: info.ID, Now: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	return inboundFixture{fs, srv, ref, info.ID}
}

func (f inboundFixture) post(t *testing.T, id string) extmsg.InboundResult {
	t.Helper()
	msg := extmsg.ExternalInboundMessage{Conversation: f.ref, ProviderMessageID: id, Actor: extmsg.ExternalActor{ID: "sender", DisplayName: "Sender"}, Text: "private body " + id, ReceivedAt: time.Now().UTC()}
	rec := postExtMsg(t, f.fs, f.srv, "/extmsg/inbound", map[string]any{"message": msg})
	var out extmsg.InboundResult
	if err := json.NewDecoder(rec.Body).Decode(&out); err != nil || rec.Code != http.StatusOK || out.Delivery == nil {
		t.Fatalf("POST returned %d, %v: %+v", rec.Code, err, out)
	}
	return out
}

func (f inboundFixture) read(t *testing.T, id string) extmsg.InboundReceiptStatus {
	t.Helper()
	q := url.Values{"provider": {f.ref.Provider}, "account_id": {f.ref.AccountID}, "scope_id": {f.ref.ScopeID}, "conversation_id": {f.ref.ConversationID}, "kind": {string(f.ref.Kind)}, "provider_message_id": {id}}
	rec := httptest.NewRecorder()
	f.srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, cityURL(f.fs, "/extmsg/inbound/receipts?"+q.Encode()), nil))
	var out extmsg.InboundReceiptStatus
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "private body") {
		t.Fatalf("GET receipt: %d %s", rec.Code, rec.Body)
	}
	if err := json.NewDecoder(rec.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestInboundReceiptBeforeSlowStore(t *testing.T) {
	fs, srv, svc, ref := newExtMsgAgentBindingFixture(t)
	gate := &inboundReadGate{Store: fs.cityBeadStore, release: make(chan struct{})}
	close(gate.release)
	fs.cityBeadStore = gate
	*svc = extmsg.NewServices(gate)
	info := createTestSession(t, gate, fs.sp, "Receiver")
	if _, err := svc.Bindings.Bind(t.Context(), extmsg.Caller{Kind: extmsg.CallerController, ID: "test"}, extmsg.BindInput{Conversation: ref, SessionID: info.ID, Now: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	// A cold service rebuilds its snapshot before the first POST.
	*svc = extmsg.NewServices(gate)
	if err := svc.PrimeInboundRoutes(false); err != nil {
		t.Fatal(err)
	}
	f := inboundFixture{fs, srv, ref, info.ID}
	gate.release = make(chan struct{})
	unblock := sync.OnceFunc(func() { close(gate.release) })
	defer unblock()
	guard := time.AfterFunc(extmsgInboundReceiptBudget, unblock)
	defer guard.Stop()
	started := time.Now()
	got := f.post(t, "first")
	if time.Since(started) >= extmsgInboundReceiptBudget || got.TargetSessionID != f.id || got.Delivery.Status != extmsg.InboundDeliveryPending || got.Delivery.ReceiptID == "" {
		t.Fatalf("waiting for the store: %+v", got)
	}
	before := gate.calls.Load()
	st := f.read(t, "first")
	if st.State != extmsg.InboundReceiptPending || st.ReceiptID != got.Delivery.ReceiptID || len(st.SessionIDs) != 1 || st.SessionIDs[0] != f.id || gate.calls.Load() != before {
		t.Fatalf("read pending: %+v, store calls %d -> %d", st, before, gate.calls.Load())
	}
	unblock()
	f.srv.waitForBackground()
}

type orderedInboundProvider struct {
	*runtime.Fake
	entered chan string
	release chan struct{}
}

func (p *orderedInboundProvider) NudgeDelivered(_ string, content []runtime.ContentBlock) (runtime.NudgeDelivery, error) {
	text := runtime.FlattenText(content)
	p.entered <- text
	<-p.release
	return runtime.NudgeDelivery{Delivered: true, Bytes: len(text), Submit: runtime.NudgeSubmitConfirmed}, nil
}

func TestInboundReceiptRestartBeforePaste(t *testing.T) {
	f := boundInbound(t)
	p := &orderedInboundProvider{Fake: f.fs.sp, entered: make(chan string, 4), release: make(chan struct{})}
	close(p.release)
	f.fs.sessionProvider = p
	msg := extmsg.ExternalInboundMessage{Conversation: f.ref, ProviderMessageID: "first"}
	first, turn, err := f.srv.inboundReceipts.Admit(f.fs.CityPath(), f.fs.CityName(), msg, []string{f.id})
	if err != nil || turn == nil {
		t.Fatalf("admit: %+v, %v", first, err)
	}
	// Stop after durable admission, without recording targets or a verdict.
	turn.Finish()
	f.srv = New(f.fs)
	f.srv.inboundReceipts = extmsg.NewInboundReceiptStore()
	t.Cleanup(f.srv.waitForBackground)
	f.post(t, "first")
	f.srv.waitForBackground()
	if len(p.entered) != 1 {
		t.Fatalf("first repost after restart made %d pastes, want one", len(p.entered))
	}
	again := f.post(t, "first")
	f.srv.waitForBackground()
	if again.Delivery.ReceiptID != first.ReceiptID || again.Delivery.Status != extmsg.InboundDeliveryDelivered ||
		len(p.entered) != 1 || !strings.Contains(<-p.entered, "private body first") {
		t.Fatalf("expected one paste after restart, got receipt %v, queued pastes %d", again.Delivery, len(p.entered))
	}
}

type shortPasteProvider struct {
	*runtime.Fake
	pastes []string
}

func (p *shortPasteProvider) NudgeDelivered(_ string, content []runtime.ContentBlock) (runtime.NudgeDelivery, error) {
	text := runtime.FlattenText(content)
	if len(p.pastes) == 0 {
		text = text[:7]
	}
	p.pastes = append(p.pastes, text)
	return runtime.NudgeDelivery{Delivered: true, Bytes: len(text), Submit: runtime.NudgeSubmitConfirmed}, nil
}

func TestInboundReceiptRepairsShortPasteOnce(t *testing.T) {
	f := boundInbound(t)
	p := &shortPasteProvider{Fake: f.fs.sp}
	f.fs.sessionProvider = p
	first := f.post(t, "cut")
	f.srv.waitForBackground()
	st := f.read(t, "cut")
	if st.Delivery == nil || st.Delivery.Status != extmsg.InboundDeliveryPartial || st.Delivery.DeliveredBytes != 7 {
		t.Fatalf("expected a seven-byte fragment, got %v", st.Delivery)
	}
	f.post(t, "cut")
	f.srv.waitForBackground()
	if len(p.pastes) != 2 {
		t.Fatalf("first repost left %d pastes, want a fragment and a whole reminder", len(p.pastes))
	}
	again := f.post(t, "cut")
	f.srv.waitForBackground()
	if again.Delivery.ReceiptID != first.Delivery.ReceiptID || again.Delivery.Status != extmsg.InboundDeliveryDelivered ||
		len(p.pastes) != 2 || len(p.pastes[1]) != st.Delivery.ExpectedBytes || !strings.Contains(p.pastes[1], "private body cut") {
		t.Fatalf("expected a fragment then one whole paste, got receipt %v, pastes %d", again.Delivery, len(p.pastes))
	}
}

func TestInboundReceiptLostResponseRestartAndLateSubmit(t *testing.T) {
	f := boundInbound(t)
	if st := f.read(t, "unknown"); st.State != extmsg.InboundReceiptUnknown {
		t.Fatalf("missing: %+v", st)
	}
	p := &orderedInboundProvider{Fake: f.fs.sp, entered: make(chan string, 4), release: make(chan struct{})}
	f.fs.sessionProvider = p
	unblock := sync.OnceFunc(func() { close(p.release) })
	defer unblock()
	first := f.post(t, "first")
	if first.Delivery.Status != extmsg.InboundDeliveryPending {
		t.Fatalf("blocked submit: %+v", first)
	}
	select {
	case <-p.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("no paste")
	}
	// Discard the response. A fresh server and receipt store have only disk.
	restarted := f
	restarted.srv = New(f.fs)
	restarted.srv.inboundReceipts = extmsg.NewInboundReceiptStore()
	t.Cleanup(restarted.srv.waitForBackground)
	for _, server := range []inboundFixture{f, restarted} {
		st := server.read(t, "first")
		if st.ReceiptID != first.Delivery.ReceiptID || st.State != extmsg.InboundReceiptPending || len(st.SessionIDs) != 1 || st.SessionIDs[0] != f.id {
			t.Fatalf("lost receipt: %+v", st)
		}
		dup := server.post(t, "first")
		if dup.TargetSessionID != f.id || dup.Delivery.ReceiptID != st.ReceiptID || !dup.Duplicate {
			t.Fatalf("pending redelivery: %+v", dup)
		}
	}
	unblock()
	f.srv.waitForBackground()
	st := restarted.read(t, "first")
	if st.State != extmsg.InboundReceiptConcluded || st.Delivery == nil || st.Delivery.Status != extmsg.InboundDeliveryDelivered || st.ReceiptID != first.Delivery.ReceiptID {
		t.Fatalf("late receipt: %+v", st)
	}
	if len(st.Delivery.Members) != 1 {
		t.Fatalf("late members: %+v", st.Delivery)
	}
	m := st.Delivery.Members[0]
	if m.QueuedAt == nil || m.PastedAt == nil || m.SubmittedAt == nil || m.AcknowledgedAt == nil || m.QueuedAt.After(*m.PastedAt) || m.PastedAt.After(*m.SubmittedAt) || m.SubmittedAt.After(*m.AcknowledgedAt) {
		t.Fatalf("stage evidence: %+v", m)
	}
	dup := restarted.post(t, "first")
	if dup.Delivery.ReceiptID != st.ReceiptID || dup.Delivery.Status != extmsg.InboundDeliveryDelivered || len(p.entered) != 0 {
		t.Fatalf("delivered redelivery: %+v, extra pastes %d", dup, len(p.entered))
	}
}

func TestInboundReceiptPreservesUserDraft(t *testing.T) {
	f := boundInbound(t)
	held := &runtime.NudgeHeld{State: "unowned_draft", Since: time.Now().UTC()}
	f.fs.sessionProvider = &unconfirmedSubmitFakeProvider{Fake: f.fs.sp, held: held}
	got := f.post(t, "draft")
	if got.Delivery.Status != extmsg.InboundDeliveryHeld {
		t.Fatalf("unowned draft: %+v", got.Delivery)
	}
	st := f.read(t, "draft")
	if st.Delivery == nil || len(st.Delivery.Members) != 1 {
		t.Fatalf("held receipt: %+v", st)
	}
	m := st.Delivery.Members[0]
	if m.Held == nil || m.Held.State != held.State || m.PastedAt != nil || m.SubmittedAt != nil || m.AcknowledgedAt != nil {
		t.Fatalf("draft evidence: %+v", m)
	}
	for _, call := range f.fs.sp.Calls {
		if call.Method == "Nudge" {
			t.Fatal("pasted into a draft")
		}
	}
}

func TestInboundConversationOrderAfterDisconnect(t *testing.T) {
	f := boundInbound(t)
	p := &orderedInboundProvider{Fake: f.fs.sp, entered: make(chan string, 4), release: make(chan struct{})}
	f.fs.sessionProvider = p
	close(p.release)
	gate := newGatedTranscript(f.fs.extmsgSvc.Transcript, "first")
	f.fs.extmsgSvc.Transcript = gate
	unblock := sync.OnceFunc(func() { close(gate.release) })
	defer unblock()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var in ExtMsgInboundInput
	in.Body.Message = &extmsg.ExternalInboundMessage{Conversation: f.ref, Actor: extmsg.ExternalActor{ID: "sender"}, ProviderMessageID: "first", Text: "first", ReceivedAt: time.Now().UTC()}
	done := make(chan error, 1)
	go func() { _, err := f.srv.humaHandleExtMsgInbound(ctx, &in); done <- err }()
	select {
	case <-gate.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("first never arrived")
	}
	cancel()
	second := f.post(t, "second")
	if second.Delivery.Status != extmsg.InboundDeliveryPending || len(p.entered) != 0 {
		t.Fatalf("second overtook first: %+v, arrivals %d", second, len(p.entered))
	}
	unblock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	f.srv.waitForBackground()
	if len(p.entered) != 2 || !strings.Contains(<-p.entered, "first") || !strings.Contains(<-p.entered, "private body second") {
		t.Fatal("expected both deliveries in order")
	}
}
