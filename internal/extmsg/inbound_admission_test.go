package extmsg

import (
	"os"
	"slices"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
)

func TestInboundAdmissionSurvivesRestartAndRetention(t *testing.T) {
	root := t.TempDir()
	now := time.Now().UTC()
	s := newTestReceiptStore(&now)
	msg := ExternalInboundMessage{Conversation: testConversationRef(), ProviderMessageID: "item", Text: "must stay private"}
	key := InboundMessageKey(msg.Conversation, msg.ProviderMessageID)
	st, turn, err := s.Admit(root, "city", msg, []string{"s1"})
	if err != nil || turn == nil || st.ReceiptID == "" {
		t.Fatalf("admit: %+v %v", st, err)
	}
	defer turn.Finish()
	fresh := newTestReceiptStore(&now)
	pending, another, err := fresh.Admit(root, "city", msg, nil)
	if err != nil || another != nil || !slices.Equal(pending.SessionIDs, []string{"s1"}) || pending.ReceiptID != st.ReceiptID {
		t.Fatalf("recovered %+v, turn %v, %v", pending, another, err)
	}
	if err := turn.Route([]string{"s2"}); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * inboundReceiptRetention)
	d := SummarizeInboundDelivery(st.ReceiptID, []InboundDeliveryMember{{SessionID: "s2", Status: InboundDeliveryDelivered, Error: msg.Text}})
	if err := turn.Conclude(d); err != nil {
		t.Fatal(err)
	}
	for _, q := range []struct {
		city, key, id string
		want          InboundReceiptState
	}{
		{"city", key, "", InboundReceiptConcluded}, {"city", "", st.ReceiptID, InboundReceiptConcluded}, {"other", key, "", InboundReceiptUnknown}, {"other", "", st.ReceiptID, InboundReceiptUnknown},
	} {
		got, err := fresh.ReadReceipt(root, q.city, q.key, q.id)
		if err != nil || got.State != q.want {
			t.Fatalf("read %+v: %+v %v", q, got, err)
		}
		if got.Delivery != nil && (got.Delivery.Members[0].Error != "" || !slices.Equal(got.SessionIDs, []string{"s2"})) {
			t.Fatalf("stored data %+v", got)
		}
	}
	now = now.Add(inboundReceiptRetention + time.Second)
	expired, err := fresh.ReadReceipt(root, "city", key, "")
	if err != nil || expired.State != InboundReceiptUnknown {
		t.Fatalf("expiry: %+v %v", expired, err)
	}
}

func TestInboundAdmissionLiveReceipt(t *testing.T) {
	root := t.TempDir()
	msg := ExternalInboundMessage{Conversation: testConversationRef(), ProviderMessageID: "live"}
	key := InboundMessageKey(msg.Conversation, msg.ProviderMessageID)
	st, turn, err := NewInboundReceiptStore().Admit(root, "city", msg, nil)
	if err != nil || turn == nil {
		t.Fatalf("admit: %+v, %v", st, err)
	}
	defer turn.Finish()
	// A replacement server in this process still sees the live owner.
	reader := NewInboundReceiptStore()
	check := func(want InboundReceiptState, sessions ...string) {
		t.Helper()
		for _, q := range []struct{ key, id string }{{key, ""}, {"", st.ReceiptID}} {
			got, err := reader.ReadReceipt(root, "city", q.key, q.id)
			if err != nil || got.State != want || got.ReceiptID != st.ReceiptID || !slices.Equal(got.SessionIDs, sessions) {
				t.Fatalf("want %s for %+v, got %+v, %v", want, q, got, err)
			}
		}
	}
	check(InboundReceiptPending)
	if err := turn.Route([]string{"s1"}); err != nil {
		t.Fatal(err)
	}
	check(InboundReceiptPending, "s1")
	if err := turn.Conclude(InboundDelivery{ReceiptID: st.ReceiptID, Status: InboundDeliveryDelivered}); err != nil {
		t.Fatal(err)
	}
	check(InboundReceiptConcluded, "s1")
}

func TestInboundAdmissionFencesSupersededTurn(t *testing.T) {
	root := t.TempDir()
	now := time.Now().UTC()
	msg := ExternalInboundMessage{Conversation: testConversationRef(), ProviderMessageID: "item"}
	first, old, err := newTestReceiptStore(&now).Admit(root, "city", msg, nil)
	if err != nil || old == nil {
		t.Fatalf("admit: %+v, %v", first, err)
	}
	old.Finish()
	if got, err := newTestReceiptStore(&now).ReadReceipt(root, "city", "", first.ReceiptID); err != nil || got.State != InboundReceiptUnknown || got.ReceiptID != first.ReceiptID {
		t.Fatalf("abandoned admission: %+v, %v", got, err)
	}
	// Reclaim at the same clock tick with identical targets. Even a delayed
	// writer from the original process must lose before reaching a pane.
	fresh := newTestReceiptStore(&now)
	st, next, err := fresh.Admit(root, "city", msg, nil)
	if err != nil || next == nil || st.ReceiptID != first.ReceiptID {
		t.Fatalf("reclaim: %+v, %v", st, err)
	}
	if err := old.Route([]string{"stale"}); err == nil {
		t.Fatal("superseded attempt could still paste")
	}
	if err := old.Conclude(FailedInboundDelivery(first.ReceiptID, "stale")); err == nil {
		t.Fatal("superseded attempt overwrote the new receipt")
	}
	if err := next.Route([]string{"current"}); err != nil {
		t.Fatal(err)
	}
	next.Finish()
	if got, err := newTestReceiptStore(&now).ReadReceipt(root, "city", "", st.ReceiptID); err != nil || got.State != InboundReceiptUnknown || got.ReceiptID != st.ReceiptID {
		t.Fatalf("uncertain paste: %+v, %v", got, err)
	}
	// A crash after Route leaves the paste uncertain even after the owner
	// is gone. The durable marker alone must now suppress redelivery.
	pending, again, err := newTestReceiptStore(&now).Admit(root, "city", msg, nil)
	if err != nil || again != nil || pending.State != InboundReceiptPending || !slices.Equal(pending.SessionIDs, []string{"current"}) {
		t.Fatalf("replayed an uncertain paste: %+v, %v", pending, err)
	}
}

func TestInboundAdmissionRetryEvidence(t *testing.T) {
	for _, tc := range []struct {
		status InboundDeliveryStatus
		bytes  int
		retry  bool
	}{
		{InboundDeliveryFailed, 0, true},
		{InboundDeliveryHeld, 0, true},
		{InboundDeliveryNoRoute, 0, true},
		{InboundDeliveryDelivered, 10, false},
		{InboundDeliveryPending, 10, false},
		{InboundDeliveryPartial, 3, true},
	} {
		t.Run(string(tc.status), func(t *testing.T) {
			root := t.TempDir()
			store := NewInboundReceiptStore()
			msg := ExternalInboundMessage{Conversation: testConversationRef(), ProviderMessageID: "item"}
			first, turn, err := store.Admit(root, "city", msg, nil)
			if err != nil || turn == nil {
				t.Fatalf("admit: %v", err)
			}
			if err := turn.Conclude(InboundDelivery{ReceiptID: first.ReceiptID, Status: tc.status, DeliveredBytes: tc.bytes}); err != nil {
				t.Fatal(err)
			}
			turn.Finish()
			second, next, err := store.Admit(root, "city", msg, nil)
			if next != nil {
				defer next.Finish()
			}
			if err != nil || (next != nil) != tc.retry || second.ReceiptID != first.ReceiptID {
				t.Fatalf("redelivered %+v, retry=%t: %v", second, next != nil, err)
			}
		})
	}
}

func TestInboundRouteSnapshotTracksMembership(t *testing.T) {
	s := NewServices(beads.NewMemStore())
	ref := testConversationRef()
	caller := testControllerCaller()
	if _, err := s.Bindings.Bind(t.Context(), caller, BindInput{Conversation: ref, SessionID: "session-one"}); err != nil {
		t.Fatal(err)
	}
	check := func(want ...string) {
		t.Helper()
		if got := s.InboundSessionIDs(ref, ""); !slices.Equal(got, want) {
			t.Fatalf("route = %v, want %v", got, want)
		}
	}
	check("session-one")
	if _, err := HandleInboundNormalized(t.Context(), InboundDeps{Services: s}, ExternalInboundMessage{Conversation: ref, Text: "example", ProviderMessageID: "one"}); err != nil {
		t.Fatal(err)
	}
	check("session-one")
	if _, err := s.Bindings.Bind(t.Context(), caller, BindInput{Conversation: ref, SessionID: "session-two", Replace: true}); err != nil {
		t.Fatal(err)
	}
	// An in-flight lookup for the old membership cannot resurrect it.
	s.ObserveInboundSession(ref, "session-one", "session-one")
	check("session-two")
	if _, err := s.Bindings.Unbind(t.Context(), caller, UnbindInput{Conversation: &ref}); err != nil {
		t.Fatal(err)
	}
	check()
}

func TestInboundAdmissionFailsClosed(t *testing.T) {
	root := t.TempDir() + "/file"
	if err := os.WriteFile(root, []byte("occupied"), 0o600); err != nil {
		t.Fatal(err)
	}
	msg := ExternalInboundMessage{Conversation: testConversationRef(), ProviderMessageID: "item"}
	if _, turn, err := NewInboundReceiptStore().Admit(root, "city", msg, nil); err == nil || turn != nil {
		t.Fatal("accepted without a durable receipt")
	}
}
