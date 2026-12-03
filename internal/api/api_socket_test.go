//go:build (linux && !android) || (darwin && !ios)

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/apisocket"
	"github.com/gastownhall/gascity/internal/extmsg"
	"github.com/gastownhall/gascity/internal/testutil"
	"github.com/gastownhall/gascity/internal/workspacesvc"
)

// serveOnSocketOnly serves sm on an owner-only API socket and on nothing
// else, and returns the socket's path.
func serveOnSocketOnly(t *testing.T, sm *SupervisorMux) string {
	t.Helper()
	lis, path, err := apisocket.Listen(filepath.Join(testutil.ShortTempDir(t, "gfapi-"), "api"), nil)
	if err != nil {
		t.Fatalf("apisocket.Listen: %v", err)
	}
	go sm.Serve(lis) //nolint:errcheck
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = sm.Shutdown(ctx)
	})
	return path
}

// socketRequest sends one request over the socket and returns status and body.
func socketRequest(t *testing.T, path, method, urlPath, body string, header http.Header) (int, string) {
	t.Helper()
	client := &http.Client{Transport: apisocket.Transport(path), Timeout: 10 * time.Second}
	req, err := http.NewRequestWithContext(context.Background(), method, apisocket.BaseURL+urlPath, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for k, vs := range header {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s over the socket: %v", method, urlPath, err)
	}
	defer resp.Body.Close() //nolint:errcheck
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(data)
}

func TestSocketCallerCountsAsLocalForAPrivateService(t *testing.T) {
	state := newFakeState(t)
	state.services = &fakeServiceRegistry{
		items: []workspacesvc.Status{{ServiceName: "review-intake", PublishMode: "private"}},
		serve: func(w http.ResponseWriter, _ *http.Request) bool {
			_, _ = w.Write([]byte("proxied"))
			return true
		},
	}
	path := serveOnSocketOnly(t, NewSupervisorMux(&stateCityResolver{state: state}, nil, false, "test", "", time.Now()))

	status, body := socketRequest(t, path, http.MethodGet, cityURL(state, "/svc/review-intake/healthz"), "", nil)
	if status != http.StatusOK || body != "proxied" {
		t.Fatalf("private service read over the socket = %d %q, want 200 proxied (a socket caller is local)", status, body)
	}
}

// TestOutboundReachesARegisteredAdapterWithNoTCPListener registers an adapter
// the way every proxy_process adapter does (callback_url = an API base on a
// loopback port plus GC_SERVICE_URL_PREFIX) while the API is served on the
// socket alone, so nothing listens on that port, and checks that an outbound
// message still reaches the adapter's service.
func TestOutboundReachesARegisteredAdapterWithNoTCPListener(t *testing.T) {
	fs := newSessionFakeState(t)
	services := extmsg.NewServices(fs.cityBeadStore)
	fs.extmsgSvc = &services
	fs.adapterReg = extmsg.NewAdapterRegistry()
	published := make(chan string, 1)
	fs.services = &fakeServiceRegistry{
		items: []workspacesvc.Status{{ServiceName: "chat", PublishMode: "private"}},
		serve: func(w http.ResponseWriter, r *http.Request) bool {
			body, _ := io.ReadAll(r.Body)
			published <- r.Method + " " + r.URL.Path + " " + string(body)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"message_id":"chat-1","delivered":true}`)
			return true
		},
	}
	path := serveOnSocketOnly(t, NewSupervisorMux(&stateCityResolver{state: fs}, nil, false, "test", "", time.Now()))

	csrf := http.Header{"X-Gc-Request": []string{"true"}, "Content-Type": []string{"application/json"}}
	// Port 1: nothing listens there, so only an in-process delivery can arrive.
	register := fmt.Sprintf(`{"provider":"chat","account_id":"acct","callback_url":"http://127.0.0.1:1/v0/city/%s/svc/chat"}`, fs.CityName())
	if status, body := socketRequest(t, path, http.MethodPost, cityURL(fs, "/extmsg/adapters"), register, csrf); status >= 300 {
		t.Fatalf("register adapter = %d %s", status, body)
	}

	source := createTestSession(t, fs.cityBeadStore, fs.sp, "Publisher")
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
		"text": "hello over the socket",
	})
	if err != nil {
		t.Fatal(err)
	}
	status, body := socketRequest(t, path, http.MethodPost, cityURL(fs, "/extmsg/outbound"), string(outbound), csrf)
	if status != http.StatusOK {
		t.Fatalf("outbound = %d %s", status, body)
	}
	select {
	case got := <-published:
		if !strings.HasPrefix(got, "POST /svc/chat/publish ") || !strings.Contains(got, "hello over the socket") {
			t.Fatalf("adapter service received %q, want the publish with the message", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("the adapter's service never received the publish; outbound answered %s", body)
	}
	if !strings.Contains(body, "chat-1") {
		t.Fatalf("outbound body = %s, want the adapter's receipt", body)
	}
}
