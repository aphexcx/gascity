package api

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/extmsg"
	"github.com/gastownhall/gascity/internal/nudgequeue"
	"github.com/gastownhall/gascity/internal/session"
)

// A configured session that gc retires keeps an open record in the state
// archived, while the seat goes on in a new session. A post at the old id reaches
// nobody, so it gets the answer of a post at a closed session's id.
func TestSessionPostAtEndedSessionIDFails(t *testing.T) {
	for _, ended := range []string{"retired", "closed"} {
		for _, surface := range []string{"messages", "default", "follow_up", "interrupt_now"} {
			for _, controller := range []string{"controller", "no controller"} {
				t.Run(ended+"/"+surface+"/"+controller, func(t *testing.T) {
					fs := newSessionFakeState(t)
					srv := New(fs)
					oldID := phase0MaterializeCityScopedNamedWorker(t, srv, fs)
					old, err := session.NewManagerWithOptions(fs.cityBeadStore, fs.sp).Get(oldID)
					if err != nil {
						t.Fatal(err)
					}
					if err := fs.sp.Stop(old.SessionName); err != nil {
						t.Fatal(err)
					}
					if ended == "closed" {
						err = fs.cityBeadStore.Close(oldID)
					} else {
						err = fs.cityBeadStore.SetMetadataBatch(oldID, session.RetireNamedSessionPatch(time.Now(), "duplicate-repair", "worker"))
					}
					if err != nil {
						t.Fatal(err)
					}
					newID := phase0MaterializeCityScopedNamedWorker(t, srv, fs)
					if newID == oldID {
						t.Fatal("the seat has no new session")
					}
					if controller == "controller" {
						srv.state = &restartControllerState{fs}
					}
					calls := len(fs.sp.SnapshotCalls())

					path, body := "/session/"+oldID+"/messages", map[string]any{"message": "is anybody there"}
					if surface != "messages" {
						path, body["intent"] = "/session/"+oldID+"/submit", surface
					}
					rec := postExtMsg(t, fs, srv, path, body)
					if rec.Code != http.StatusAccepted {
						t.Fatalf("status = %d, want 202: %s", rec.Code, rec.Body.String())
					}
					requestID := decodeAsyncAccepted(t, rec.Body).RequestID
					var succeeded bool
					var failure *RequestFailedPayload
					if surface == "messages" {
						success, failed := waitForSessionMessageResult(t, fs.eventProv, requestID)
						succeeded, failure = success != nil, failed
					} else {
						success, failed := waitForSessionSubmitResult(t, fs.eventProv, requestID)
						succeeded, failure = success != nil, failed
					}
					if succeeded {
						t.Errorf("the post at the %s session's id reported success", ended)
					} else if want := "session is closed: " + oldID; failure.ErrorMessage != want {
						t.Errorf("failure = %q, want %q", failure.ErrorMessage, want)
					}

					queue, err := nudgequeue.LoadState(fs.cityPath)
					if err != nil {
						t.Fatal(err)
					}
					if len(queue.Pending)+len(queue.InFlight)+len(queue.Dead) != 0 {
						t.Errorf("the message lies in the queue of a session that never starts: %+v", queue)
					}
					for _, call := range fs.sp.SnapshotCalls()[calls:] {
						if call.Method == "Start" || call.Method == "Nudge" || call.Method == "NudgeNow" {
							t.Errorf("the post did %s on %q", call.Method, call.Name)
						}
					}
				})
			}
		}
	}
}

// A room can still name the retired record as its member. A chat line for it is
// reported as failed, so that the adapter does not hold it as queued.
func TestInboundLineForRetiredRoomMemberFails(t *testing.T) {
	fs, srv, services, ref := newExtMsgAgentBindingFixture(t)
	id := phase0MaterializeCityScopedNamedWorker(t, srv, fs)
	if _, err := services.Bindings.Bind(t.Context(), extmsg.Caller{Kind: extmsg.CallerController, ID: "test"}, extmsg.BindInput{Conversation: ref, SessionID: id}); err != nil {
		t.Fatal(err)
	}
	if err := fs.cityBeadStore.SetMetadataBatch(id, session.RetireNamedSessionPatch(time.Now(), "duplicate-repair", "worker")); err != nil {
		t.Fatal(err)
	}
	srv.state = &restartControllerState{fs}

	rec := postExtMsg(t, fs, srv, "/extmsg/inbound", map[string]any{"message": map[string]any{
		"provider_message_id": "line-1", "conversation": conversationBody(ref),
		"actor": map[string]any{"id": "user-1", "display_name": "User", "is_bot": false},
		"text":  "hello", "received_at": time.Now().UTC().Format(time.RFC3339),
	}})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var result extmsg.InboundResult
	if err := json.NewDecoder(rec.Body).Decode(&result); err != nil {
		t.Fatal(err)
	}
	if result.Delivery == nil {
		t.Fatal("the response has no receipt")
	}
	// On a busy machine the post is answered before the delivery has ended, with
	// a receipt that is still pending. The receipt has the verdict afterwards.
	if status := result.Delivery.Status; status != extmsg.InboundDeliveryPending && status != extmsg.InboundDeliveryFailed {
		t.Errorf("answer = %+v, want a pending or a failed delivery", result.Delivery)
	}
	ended := make(chan struct{})
	go func() {
		srv.waitForBackground()
		close(ended)
	}()
	select {
	case <-ended:
	case <-time.After(hangBudget):
		t.Fatal("the delivery did not end")
	}
	receipt, err := srv.inboundReceipts.ReadReceipt(fs.CityPath(), fs.CityName(), "", result.Delivery.ReceiptID)
	if err != nil {
		t.Fatal(err)
	}
	if receipt.Delivery == nil || receipt.Delivery.Status != extmsg.InboundDeliveryFailed {
		t.Errorf("receipt = %+v, want a failed delivery", receipt)
	}
	queue, err := nudgequeue.LoadState(fs.cityPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(queue.Pending) != 0 {
		t.Errorf("the line lies in the queue of a session that never starts: %+v", queue.Pending)
	}
}
