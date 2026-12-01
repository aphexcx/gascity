package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/mail"
	"github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/workspacesvc"
)

func TestRelayDoorProbeFiling(t *testing.T) {
	state := newFakeState(t)
	state.cityName = "alpha"
	state.cityBeadStore = beads.NewMemStore()
	_, err := state.cityBeadStore.Create(beads.Bead{
		Type: session.BeadType, Labels: []string{session.LabelSession},
		Metadata: map[string]string{"alias": "reader"},
	})
	if err != nil {
		t.Fatal(err)
	}
	h := newTestCityHandler(t, state)
	post := func(to, key string) *httptest.ResponseRecorder {
		t.Helper()
		var input MailSendInput
		input.Body.From, input.Body.To = "beta/someone", to
		input.Body.Subject, input.Body.Body = "Question", "Any news?"
		b, err := json.Marshal(input.Body)
		if err != nil {
			t.Fatal(err)
		}
		req := newPostRequest(cityURL(state, "/mail"), bytes.NewReader(b))
		req.Header.Set("Idempotency-Key", key)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	var firstID string
	for range 2 {
		rec := post("reader", "one-delivery")
		if rec.Code != http.StatusCreated {
			t.Fatalf("send status=%d response=%s", rec.Code, rec.Body)
		}
		var msg mail.Message
		if err := json.NewDecoder(rec.Body).Decode(&msg); err != nil {
			t.Fatal(err)
		}
		if msg.ID == "" || firstID != "" && firstID != msg.ID {
			t.Fatalf("first ID=%q returned ID=%q", firstID, msg.ID)
		}
		firstID = msg.ID
	}
	inbox, err := state.cityMailProv.Inbox("reader")
	if err != nil || len(inbox) != 1 || inbox[0].ID != firstID || inbox[0].From != "beta/someone" {
		t.Fatalf("stored inbox=%v error=%v", inbox, err)
	}
	rec := post("absent", "unknown-recipient")
	var problem struct{ Detail string }
	if err := json.NewDecoder(rec.Body).Decode(&problem); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusBadRequest || problem.Detail != `session not found: "absent"` {
		t.Errorf("unknown recipient: status=%d detail=%q", rec.Code, problem.Detail)
	}
	sent, err := state.eventProv.List(events.Filter{Type: events.MailSent})
	if err != nil || len(sent) != 1 || sent[0].Subject != firstID {
		t.Errorf("mail events=%v error=%v", sent, err)
	}
	if calls := state.sp.SnapshotCalls(); len(calls) != 0 || state.pokeCount != 0 {
		t.Errorf("mail filing invoked runtime: calls=%v pokes=%d", calls, state.pokeCount)
	}
}

func TestRelayDoorProbeSessionNotification(t *testing.T) {
	state := newSessionFakeState(t)
	state.cityName = "alpha"
	info := createTestSession(t, state.cityBeadStore, state.sp, "Reader")
	h := newTestCityHandler(t, state)
	path := cityURL(state, "/session/"+info.ID)
	const text = "Please check your inbox"
	req := newPostRequest(path+"/messages", strings.NewReader(`{"message":"Please check your inbox"}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("message status=%d response=%s", rec.Code, rec.Body)
	}
	var receipt asyncAcceptedBody
	if err := json.NewDecoder(rec.Body).Decode(&receipt); err != nil {
		t.Fatal(err)
	}
	if receipt.RequestID == "" {
		t.Fatal("the message receipt carries no request ID")
	}
	success, failure := waitForSessionMessageResult(t, state.eventProv, receipt.RequestID)
	if failure != nil || success == nil || success.SessionID != info.ID {
		t.Fatalf("message result success=%+v failure=%+v", success, failure)
	}
	var delivered bool
	for _, call := range state.sp.SnapshotCalls() {
		if call.Name == info.SessionName && call.Message == text {
			delivered = true
		}
	}
	if !delivered {
		t.Fatal("the running session did not receive the message")
	}

	mgr := session.NewManagerWithOptions(state.cityBeadStore, state.sp)
	if err := mgr.Suspend(info.ID); err != nil {
		t.Fatal(err)
	}
	if state.sp.IsRunning(info.SessionName) {
		t.Fatal("the suspended session still runs")
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, newPostRequest(path+"/wake", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("wake status=%d response=%s", rec.Code, rec.Body)
	}
	waitFor(t, testEventTimeout, "the woken session to run", func() bool { return state.sp.IsRunning(info.SessionName) })
}

func TestRelayDoorProbeServiceMount(t *testing.T) {
	state := newFakeState(t)
	state.cityName = "alpha"
	const servicePath = "/svc/door/v0/city/beta/mail"
	var forwards int
	state.services = &fakeServiceRegistry{
		items: []workspacesvc.Status{{ServiceName: "door", PublishMode: "private"}},
		serve: func(w http.ResponseWriter, r *http.Request) bool {
			forwards++
			if r.Method != http.MethodPost || r.URL.Path != servicePath {
				t.Errorf("service registry received %s %s", r.Method, r.URL.Path)
			}
			w.WriteHeader(http.StatusAccepted)
			return true
		},
	}
	pub, _ := mustKeypair(t)
	verifier := newTestWriteVerifier(t, pub, time.Now())
	mux := func() *SupervisorMux {
		return NewSupervisorMux(&stateCityResolver{state: state}, nil, false, "test", "", time.Now())
	}
	for _, tc := range []struct {
		name             string
		handler          http.Handler
		status, forwards int
	}{
		{"primary", mux().Handler(), http.StatusAccepted, 1},
		{"primary_with_write_key", mux().WithWriteAuth(verifier).Handler(), http.StatusForbidden, 0},
		{"hardened", mux().HardenedHandler(verifier), http.StatusForbidden, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			forwards = 0
			req := newPostRequest("http://127.0.0.1"+cityURL(state, servicePath), strings.NewReader("{}"))
			req.RemoteAddr = "127.0.0.1:12345"
			rec := httptest.NewRecorder()
			tc.handler.ServeHTTP(rec, req)
			if rec.Code != tc.status || forwards != tc.forwards {
				t.Errorf("status=%d forwards=%d response=%s", rec.Code, forwards, rec.Body)
			}
		})
	}
}
