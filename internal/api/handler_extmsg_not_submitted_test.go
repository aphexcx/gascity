package api

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/extmsg"
	"github.com/gastownhall/gascity/internal/runtime"
)

// A hand-in whose paste the runtime read still sitting in a member's input
// line is never reported as delivered, and it is announced: the receipt row is
// a terminal hold that says what frees it, and one event per member fires so
// the stuck line is visible to whoever watches the city, not only to the
// adapter that made the request.
func TestExtmsgNotSubmittedIsATerminalHoldAndAnEvent(t *testing.T) {
	fs, srv, ref := notifyDeliveryFixture(t)
	fs.sessionProvider = &unconfirmedSubmitFakeProvider{Fake: fs.sp, submit: runtime.NudgeSubmitNotSubmitted}
	recorder := events.NewFake()
	fs.eventProv = recorder

	members, err := srv.extmsgNotifyMembers(context.Background(), extmsgNotifyBroadcast{
		Conversation: ref, ActorDisplay: "Test Sender", ActorKind: "human", Text: "synthetic message text", ProviderMessageID: "1796000000.000100",
	})
	if err != nil || len(members) != 2 {
		t.Fatalf("notify: members=%+v err=%v", members, err)
	}
	for _, member := range members {
		if member.Status != extmsg.InboundDeliveryPending || !member.Terminal {
			t.Fatalf("member = %+v, want a terminal hold, never delivered", member)
		}
		if member.DeliveredBytes != member.ExpectedBytes || member.ExpectedBytes == 0 {
			t.Fatalf("member = %+v: the paste is in the terminal, so its bytes must say so", member)
		}
		if !strings.Contains(member.Error, "not submitted") || !strings.Contains(member.Error, "do not redeliver") {
			t.Fatalf("member reason = %q, want what happened and what not to do", member.Error)
		}
	}
	if got := extmsg.SummarizeInboundDelivery("ir-test", members); got.Status != extmsg.InboundDeliveryPending || !got.Terminal {
		t.Fatalf("aggregate = %+v, want a terminal hold", got)
	}

	recorded, err := recorder.List(events.Filter{Type: events.ExtMsgInboundNotSubmitted})
	if err != nil {
		t.Fatal(err)
	}
	if len(recorded) != len(members) {
		t.Fatalf("recorded %d %s events for %d members left with a paste in the line: %+v", len(recorded), events.ExtMsgInboundNotSubmitted, len(members), recorded)
	}
	announced := map[string]bool{}
	for _, event := range recorded {
		var payload extmsg.InboundNotSubmittedEventPayload
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		if payload.Provider != ref.Provider || payload.ConversationID != ref.ConversationID || payload.ProviderMessageID != "1796000000.000100" {
			t.Fatalf("payload = %+v, want the conversation and message the hand-in was for", payload)
		}
		if payload.Bytes == 0 || payload.Digest == "" || event.Subject != payload.TargetSession {
			t.Fatalf("event = %+v payload = %+v, want the session as subject and the paste's size and digest", event, payload)
		}
		if strings.Contains(string(event.Payload), "synthetic message text") {
			t.Fatalf("the event carries the message text: %s", event.Payload)
		}
		announced[payload.TargetSession] = true
	}
	for _, member := range members {
		if !announced[member.SessionID] {
			t.Fatalf("no event for member %s: %+v", member.SessionID, recorded)
		}
	}
}

// A hold that is only "not yet" is not announced as a paste left in the line.
func TestExtmsgUnconfirmedSubmitIsNotAnnouncedAsNotSubmitted(t *testing.T) {
	fs, srv, ref := notifyDeliveryFixture(t)
	fs.sessionProvider = &unconfirmedSubmitFakeProvider{Fake: fs.sp}
	recorder := events.NewFake()
	fs.eventProv = recorder
	if _, err := srv.extmsgNotifyMembers(context.Background(), extmsgNotifyBroadcast{Conversation: ref, ActorDisplay: "Test Sender", ActorKind: "human", Text: "hello"}); err != nil {
		t.Fatal(err)
	}
	recorded, err := recorder.List(events.Filter{Type: events.ExtMsgInboundNotSubmitted})
	if err != nil || len(recorded) != 0 {
		t.Fatalf("recorded=%+v err=%v", recorded, err)
	}
}
