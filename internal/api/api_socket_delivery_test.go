//go:build (linux && !android) || (darwin && !ios)

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/extmsg"
	"github.com/gastownhall/gascity/internal/workspacesvc"
)

// recordingService is a private "chat" workspace service that records each
// request it receives and answers with respond.
func recordingService(hits chan<- string, respond func(http.ResponseWriter)) *fakeServiceRegistry {
	return &fakeServiceRegistry{
		items: []workspacesvc.Status{{ServiceName: "chat", PublishMode: "private"}},
		serve: func(w http.ResponseWriter, r *http.Request) bool {
			body, _ := io.ReadAll(r.Body)
			select {
			case hits <- r.Method + " " + r.URL.Path + " " + string(body):
			default:
			}
			respond(w)
			return true
		},
	}
}

func answerPublished(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"message_id":"chat-1","delivered":true}`)
}

// sendThroughAdapterAt serves two cities on the socket alone, registers on the
// first city an adapter whose callback is callback, and sends one outbound
// message through it. It returns what each city's chat service received.
func sendThroughAdapterAt(t *testing.T, callback string, ownRespond func(http.ResponseWriter)) (own, other []string) {
	t.Helper()
	alpha := newSessionFakeState(t)
	services := extmsg.NewServices(alpha.cityBeadStore)
	alpha.extmsgSvc = &services
	alpha.adapterReg = extmsg.NewAdapterRegistry()
	ownHits := make(chan string, 8)
	alpha.services = recordingService(ownHits, ownRespond)
	beta := newFakeState(t)
	beta.cityName = "beta"
	otherHits := make(chan string, 8)
	beta.services = recordingService(otherHits, answerPublished)
	resolver := &fakeCityResolver{cities: map[string]*fakeState{alpha.CityName(): alpha, "beta": beta}}
	path := serveOnSocketOnly(t, NewSupervisorMux(resolver, nil, false, "test", "", time.Now()))

	csrf := http.Header{"X-Gc-Request": []string{"true"}, "Content-Type": []string{"application/json"}}
	register := fmt.Sprintf(`{"provider":"chat","account_id":"acct","callback_url":%q}`, callback)
	if status, body := socketRequest(t, path, http.MethodPost, cityURL(alpha, "/extmsg/adapters"), register, csrf); status >= 300 {
		t.Fatalf("register adapter = %d %s", status, body)
	}
	source := createTestSession(t, alpha.cityBeadStore, alpha.sp, "Publisher")
	ref := extmsg.ConversationRef{ScopeID: "workspace-1", Provider: "chat", AccountID: "acct", ConversationID: "dm-1", Kind: extmsg.ConversationDM}
	if _, err := services.Bindings.Bind(context.Background(), extmsg.Caller{Kind: extmsg.CallerController, ID: "test"}, extmsg.BindInput{
		Conversation: ref, SessionID: source.ID, Now: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	outbound, err := json.Marshal(map[string]any{
		"session_id": source.ID,
		"conversation": map[string]any{
			"scope_id": ref.ScopeID, "provider": ref.Provider, "account_id": ref.AccountID,
			"conversation_id": ref.ConversationID, "kind": ref.Kind,
		},
		"text": "hello",
	})
	if err != nil {
		t.Fatal(err)
	}
	socketRequest(t, path, http.MethodPost, cityURL(alpha, "/extmsg/outbound"), string(outbound), csrf)
	return drain(ownHits), drain(otherHits)
}

func drain(hits chan string) []string {
	var out []string
	for {
		select {
		case h := <-hits:
			out = append(out, h)
		default:
			return out
		}
	}
}

func TestInProcessDeliveryStaysWithinTheRegisteringCitysServices(t *testing.T) {
	// Port 1: nothing listens there, so only an in-process delivery can arrive.
	_, other := sendThroughAdapterAt(t, "http://127.0.0.1:1/v0/city/beta/svc/chat", answerPublished)
	if len(other) != 0 {
		t.Fatalf("a callback naming another city's service path was delivered in process: %q", other)
	}
}

func TestInProcessDeliveryReachesNoRouteThroughADotDotSegment(t *testing.T) {
	_, other := sendThroughAdapterAt(t, "http://127.0.0.1:1/v0/city/test-city/svc/chat/../../../beta/svc/chat", answerPublished)
	if len(other) != 0 {
		t.Fatalf("a callback path with a '..' segment reached another route: %q", other)
	}
}

func TestInProcessDeliveryFollowsNoRedirect(t *testing.T) {
	redirect := func(w http.ResponseWriter) {
		w.Header().Set("Location", "/v0/city/beta/svc/chat/publish")
		w.WriteHeader(http.StatusTemporaryRedirect)
	}
	own, other := sendThroughAdapterAt(t, "http://127.0.0.1:1/v0/city/test-city/svc/chat", redirect)
	if len(own) != 1 || !strings.HasPrefix(own[0], "POST /svc/chat/publish ") {
		t.Fatalf("own service received %q, want the one publish", own)
	}
	if len(other) != 0 {
		t.Fatalf("the own service's 307 was followed: %q", other)
	}
}
