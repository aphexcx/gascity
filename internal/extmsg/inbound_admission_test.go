package extmsg

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"testing"
	"testing/synctest"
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

// repostAfterDeath says whether the sender's next post would be taken if the
// turn's process ended now.
func repostAfterDeath(t *testing.T, root string, turn *InboundTurn, routed ...string) bool {
	t.Helper()
	db, err := openInboundReceipts(root, true)
	if err != nil {
		t.Fatal(err)
	}
	defer closeInboundReceipts(db)
	st, err := scanReceipt(db.QueryRow("SELECT status FROM receipt WHERE id=?", turn.status.ReceiptID), "")
	if err != nil || st.State != InboundReceiptPending || st.Delivery != nil || !slices.Equal(st.SessionIDs, routed) {
		t.Fatalf("stored %+v, %v", st, err)
	}
	liveInboundAttempts.Delete(turn.attempt)
	defer liveInboundAttempts.Store(turn.attempt, struct{}{})
	return st.retryable()
}

// A member that ended with nothing of the line leaves it open to a second post,
// in whichever order the members come to their end.
func TestInboundAdmissionSettledMemberBesideAWaitingOne(t *testing.T) {
	for _, tc := range []struct {
		name string
		done InboundDeliveryMember
		want bool
	}{
		{"held", InboundDeliveryMember{SessionID: "done", Status: InboundDeliveryHeld}, true},
		{"held with a byte", InboundDeliveryMember{SessionID: "done", Status: InboundDeliveryHeld, DeliveredBytes: 1}, false},
		{"failed", InboundDeliveryMember{SessionID: "done", Status: InboundDeliveryFailed}, true},
		{"partial", InboundDeliveryMember{SessionID: "done", Status: InboundDeliveryPartial, DeliveredBytes: 1}, false},
		{"pending", InboundDeliveryMember{SessionID: "done", Status: InboundDeliveryPending}, false},
		{"delivered", InboundDeliveryMember{SessionID: "done", Status: InboundDeliveryDelivered, DeliveredBytes: 1}, false},
	} {
		for _, settledFirst := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, settled first %t", tc.name, settledFirst), func(t *testing.T) {
				root := t.TempDir()
				msg := ExternalInboundMessage{Conversation: testConversationRef(), ProviderMessageID: "item"}
				_, turn, err := NewInboundReceiptStore().Admit(root, "city", msg, nil)
				if err != nil || turn == nil {
					t.Fatal(err)
				}
				defer turn.Finish()
				if err := errors.Join(turn.Route([]string{"done", "waits"}), turn.Enter("done"), turn.Enter("waits")); err != nil {
					t.Fatal(err)
				}
				settle, refuse := func() error { return turn.Settle(tc.done) }, func() error { return turn.Refused("waits") }
				steps := []func() error{settle, refuse}
				if !settledFirst {
					slices.Reverse(steps)
				}
				if err := steps[0](); err != nil {
					t.Fatal(err)
				}
				if repostAfterDeath(t, root, turn, "done", "waits") {
					t.Fatal("open to a second post while a member is still being typed into")
				}
				if err := steps[1](); err != nil {
					t.Fatal(err)
				}
				if got := repostAfterDeath(t, root, turn, "done", "waits"); got != tc.want {
					t.Fatalf("a post after the owner's death is taken = %t, want %t", got, tc.want)
				}
				if got := turn.Settled(); len(got) != 1 || got["done"] != tc.done {
					t.Fatalf("settled %+v, want %+v", got, tc.done)
				}
				// The next try for the waiting member closes the line again.
				if err := turn.Enter("waits"); err != nil {
					t.Fatal(err)
				}
				if repostAfterDeath(t, root, turn, "done", "waits") {
					t.Fatal("open to a second post during the next try")
				}
			})
		}
	}
}

// Receipts name the session that the conversation is bound to first.
func TestInboundAdmissionRouteListsTheTargetFirst(t *testing.T) {
	for _, tc := range []struct {
		target string
		want   []string
	}{
		{"", []string{"a", "b", "z"}},
		{"a", []string{"a", "b", "z"}},
		{"z", []string{"z", "b", "a"}},
		{"elsewhere", []string{"a", "b", "z"}},
	} {
		t.Run(tc.target, func(t *testing.T) {
			root, store := t.TempDir(), NewInboundReceiptStore()
			msg := ExternalInboundMessage{Conversation: testConversationRef(), ProviderMessageID: "item"}
			st, turn, err := store.Admit(root, "city", msg, nil)
			if err != nil || turn == nil {
				t.Fatal(err)
			}
			defer turn.Finish()
			ids := []string{"a", "b", "z"}
			turn.Target = tc.target
			if err := turn.Route(ids); err != nil {
				t.Fatal(err)
			}
			got, err := store.ReadReceipt(root, "city", "", st.ReceiptID)
			if err != nil || !slices.Equal(got.SessionIDs, tc.want) || !slices.Equal(ids, []string{"a", "b", "z"}) {
				t.Fatalf("listed %v, %v, want %v and the caller's list as it was: %v", got.SessionIDs, err, tc.want, ids)
			}
		})
	}
}

// While every member's pane has turned the line away, nothing of it can stand
// anywhere: a process that dies then leaves a receipt whose next post is taken.
func TestInboundAdmissionWaitingLineSurvivesItsProcess(t *testing.T) {
	root := t.TempDir()
	now := time.Now().UTC()
	msg := ExternalInboundMessage{Conversation: testConversationRef(), ProviderMessageID: "item"}
	first, turn, err := newTestReceiptStore(&now).Admit(root, "city", msg, nil)
	if err != nil || turn == nil {
		t.Fatalf("admit: %+v, %v", first, err)
	}
	if err := turn.Route([]string{"s1", "s2"}); err != nil {
		t.Fatal(err)
	}
	// repost says whether a post after the owner's death would be taken.
	repost := func() bool {
		t.Helper()
		return repostAfterDeath(t, root, turn, "s1", "s2")
	}
	steps := []struct {
		name string
		do   func() error
		want bool
	}{
		{"routed, both panes may be touched", func() error { return nil }, false},
		{"one refused, the other still being typed into", func() error { return turn.Refused("s1") }, false},
		{"both refused", func() error { return turn.Refused("s2") }, true},
		{"one is tried again", func() error { return turn.Enter("s1") }, false},
		{"and refused again", func() error { return turn.Refused("s1") }, true},
		{"tried again and typed", func() error { return turn.Enter("s1") }, false},
		{"the other tried and refused", func() error { return errors.Join(turn.Enter("s2"), turn.Refused("s2")) }, false},
	}
	for _, step := range steps {
		if err := step.do(); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		if got := repost(); got != step.want {
			t.Fatalf("%s: a post after the owner's death is taken = %t, want %t", step.name, got, step.want)
		}
		// The live owner keeps the line, whatever the row says.
		if st, again, err := newTestReceiptStore(&now).Admit(root, "city", msg, nil); err != nil || again != nil || st.ReceiptID != first.ReceiptID {
			t.Fatalf("%s: a second post beside the live owner got %+v, %v", step.name, st, err)
		}
	}
	turn.Finish()
}

// The owner of a line that another process took over must not type it.
func TestInboundAdmissionFencesWaitingTurn(t *testing.T) {
	root := t.TempDir()
	now := time.Now().UTC()
	msg := ExternalInboundMessage{Conversation: testConversationRef(), ProviderMessageID: "item"}
	_, old, err := newTestReceiptStore(&now).Admit(root, "city", msg, nil)
	if err != nil || old == nil {
		t.Fatal(err)
	}
	if err := errors.Join(old.Route([]string{"s1"}), old.Refused("s1")); err != nil {
		t.Fatal(err)
	}
	old.Finish()
	_, next, err := newTestReceiptStore(&now).Admit(root, "city", msg, nil)
	if err != nil || next == nil {
		t.Fatalf("the waiting line of a dead process was refused: %v", err)
	}
	defer next.Finish()
	if err := old.Enter("s1"); err == nil {
		t.Fatal("two owners could type the line")
	}
}

// Each session has a queue of its own for the conversation's messages.
func TestInboundAdmissionQueuesPerSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root, store := t.TempDir(), NewInboundReceiptStore()
		admit := func(id string) *InboundTurn {
			t.Helper()
			_, turn, err := store.Admit(root, "city", ExternalInboundMessage{Conversation: testConversationRef(), ProviderMessageID: id}, nil)
			if err != nil || turn == nil {
				t.Fatalf("admit %s: %v", id, err)
			}
			return turn
		}
		// after says whether step has returned once everything stands still.
		after := func(step func()) func() bool {
			done := make(chan struct{})
			go func() { step(); close(done) }()
			return func() bool {
				synctest.Wait()
				select {
				case <-done:
					return true
				default:
					return false
				}
			}
		}
		enter := func(turn *InboundTurn, session string) func() bool {
			return after(func() {
				if err := turn.Enter(session); err != nil {
					t.Error(err)
				}
			})
		}
		first, second := admit("one"), admit("two")
		routed := after(second.Wait)
		if routed() {
			t.Fatal("the second message was routed before the first")
		}
		if err := first.Route([]string{"busy", "free"}); err != nil {
			t.Fatal(err)
		}
		if !routed() {
			t.Fatal("the first message was routed and still holds the conversation")
		}
		if err := errors.Join(second.Route([]string{"busy", "free"}), first.Enter("busy"), first.Enter("free")); err != nil {
			t.Fatal(err)
		}
		db, err := openInboundReceipts(root, true)
		if err != nil {
			t.Fatal(err)
		}
		stored, err := scanReceipt(db.QueryRow("SELECT status FROM receipt WHERE id=?", second.status.ReceiptID), "")
		closeInboundReceipts(db)
		if err != nil || stored.Unrouted == "" || stored.Routed != "" {
			t.Fatalf("a message behind another one everywhere is stored as %+v, %v", stored, err)
		}
		first.Leave("free")
		free, busy := enter(second, "free"), enter(second, "busy")
		if !free() || busy() {
			t.Fatalf("entered: free %t, busy %t, want the free session alone", free(), busy())
		}
		if second.untouched() {
			t.Fatal("a message whose turn has come counts as untouched")
		}
		first.Finish()
		if !busy() {
			t.Fatal("a finished message still holds a session")
		}
		second.Finish()
		if len(store.tails) != 0 {
			t.Fatalf("queues left behind: %v", store.tails)
		}
	})
}
