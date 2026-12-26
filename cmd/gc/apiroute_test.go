package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/api"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/extmsg"
)

// writeCityTOMLForRoute writes a minimal city.toml into dir and returns dir.
func writeCityTOMLForRoute(t *testing.T, dir, body string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "city.toml"), []byte(body), 0o644); err != nil {
		t.Fatalf("writing city.toml: %v", err)
	}
	return dir
}

// TestStandaloneControllerClient covers the decision that gates apiClient's
// fall-through: a standalone controller endpoint is built only when city.toml
// names a usable [api] port on a loopback bind (or allows mutations). Every
// nil return is a signal for apiClient to try the supervisor-managed client
// instead. (gascity ga-tp7)
func TestStandaloneControllerClient(t *testing.T) {
	cases := []struct {
		name    string
		toml    string
		write   bool
		wantNil bool
	}{
		{name: "no-city-toml", write: false, wantNil: true},
		{name: "no-api-section", toml: "name = \"t\"\n", write: true, wantNil: true},
		{name: "api-port-zero", toml: "name = \"t\"\n[api]\nport = 0\n", write: true, wantNil: true},
		{name: "loopback-port", toml: "name = \"t\"\n[api]\nport = 8080\n", write: true, wantNil: false},
		{name: "explicit-localhost", toml: "name = \"t\"\n[api]\nport = 8080\nbind = \"localhost\"\n", write: true, wantNil: false},
		{name: "non-loopback-no-mutations", toml: "name = \"t\"\n[api]\nport = 8080\nbind = \"0.0.0.0\"\n", write: true, wantNil: true},
		{name: "non-loopback-allow-mutations", toml: "name = \"t\"\n[api]\nport = 8080\nbind = \"0.0.0.0\"\nallow_mutations = true\n", write: true, wantNil: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.write {
				writeCityTOMLForRoute(t, dir, tc.toml)
			}
			got := standaloneControllerClient(dir)
			if tc.wantNil && got != nil {
				t.Fatalf("standaloneControllerClient = non-nil, want nil")
			}
			if !tc.wantNil && got == nil {
				t.Fatalf("standaloneControllerClient = nil, want non-nil")
			}
		})
	}
}

// TestAPIClientRouting covers apiClient's routing: the standalone endpoint when
// the socket is alive and an [api] port is configured, nil (the caller's local
// fallback) when alive without a standalone port, the supervisor client when the
// socket is down, and nil under the GC_NO_API escape hatch. The supervisor
// fall-through for a managed city with no [api] port is scoped to the
// supervisorFallthroughAPIClient callers — see
// TestMaintenanceAPIClientRoutesToSupervisor,
// TestCityStatusAPIClientRoutesToSupervisor and
// TestExtMsgClientRoutesToSupervisor. (gascity ga-tp7)
func TestAPIClientRouting(t *testing.T) {
	sentinel := api.NewClient("http://supervisor.sentinel:1")

	restore := func(alive func(string) int, sup func(string) *api.Client) {
		apiRouteControllerAliveHook = alive
		apiRouteSupervisorClientHook = sup
	}
	origAlive, origSup := apiRouteControllerAliveHook, apiRouteSupervisorClientHook
	t.Cleanup(func() { restore(origAlive, origSup) })

	t.Run("controller-alive-no-api-port-returns-nil", func(t *testing.T) {
		// General commands have a local fallback, so apiClient returns nil here
		// (no global supervisor fall-through).
		t.Setenv("GC_NO_API", "")
		restore(func(string) int { return 4242 }, func(string) *api.Client { return sentinel })
		dir := writeCityTOMLForRoute(t, t.TempDir(), "name = \"t\"\n")
		if got := apiClient(dir); got != nil {
			t.Fatalf("apiClient = %p, want nil (general commands use local fallback)", got)
		}
	})

	t.Run("controller-alive-with-api-port-uses-standalone", func(t *testing.T) {
		t.Setenv("GC_NO_API", "")
		restore(func(string) int { return 4242 }, func(string) *api.Client { return sentinel })
		dir := writeCityTOMLForRoute(t, t.TempDir(), "name = \"t\"\n[api]\nport = 8080\n")
		got := apiClient(dir)
		if got == nil {
			t.Fatalf("apiClient = nil, want standalone client")
		}
		if got == sentinel {
			t.Fatalf("apiClient returned supervisor sentinel, want standalone client (no regression)")
		}
	})

	t.Run("controller-down-uses-supervisor", func(t *testing.T) {
		t.Setenv("GC_NO_API", "")
		restore(func(string) int { return 0 }, func(string) *api.Client { return sentinel })
		dir := writeCityTOMLForRoute(t, t.TempDir(), "name = \"t\"\n[api]\nport = 8080\n")
		if got := apiClient(dir); got != sentinel {
			t.Fatalf("apiClient = %p, want supervisor sentinel %p", got, sentinel)
		}
	})

	t.Run("escape-hatch-returns-nil", func(t *testing.T) {
		t.Setenv("GC_NO_API", "1")
		restore(func(string) int { return 4242 }, func(string) *api.Client { return sentinel })
		dir := writeCityTOMLForRoute(t, t.TempDir(), "name = \"t\"\n")
		if got := apiClient(dir); got != nil {
			t.Fatalf("apiClient = %p, want nil under GC_NO_API escape hatch", got)
		}
	})
}

// TestMaintenanceAPIClientRoutesToSupervisor proves the maintenance-scoped
// fall-through: when the controller socket is alive but the supervisor-managed
// city omits a standalone [api] port, maintenanceAPIClient routes to the
// supervisor-managed client (maintenance has no local fallback), where general
// commands' apiClient returns nil. (gascity ga-tp7)
func TestMaintenanceAPIClientRoutesToSupervisor(t *testing.T) {
	sentinel := api.NewClient("http://supervisor.sentinel:1")
	origAlive, origSup := apiRouteControllerAliveHook, apiRouteSupervisorClientHook
	t.Cleanup(func() {
		apiRouteControllerAliveHook = origAlive
		apiRouteSupervisorClientHook = origSup
	})

	t.Run("alive-no-api-port-routes-to-supervisor", func(t *testing.T) {
		t.Setenv("GC_NO_API", "")
		apiRouteControllerAliveHook = func(string) int { return 4242 }
		apiRouteSupervisorClientHook = func(string) *api.Client { return sentinel }
		dir := writeCityTOMLForRoute(t, t.TempDir(), "name = \"t\"\n")
		c, reason := maintenanceAPIClient(dir)
		if c != sentinel {
			t.Fatalf("maintenanceAPIClient client = %p, want supervisor sentinel %p", c, sentinel)
		}
		if reason != "" {
			t.Fatalf("maintenanceAPIClient reason = %q, want empty", reason)
		}
	})

	t.Run("escape-hatch-skips-supervisor", func(t *testing.T) {
		t.Setenv("GC_NO_API", "1")
		apiRouteControllerAliveHook = func(string) int { return 4242 }
		apiRouteSupervisorClientHook = func(string) *api.Client { return sentinel }
		dir := writeCityTOMLForRoute(t, t.TempDir(), "name = \"t\"\n")
		c, reason := maintenanceAPIClient(dir)
		if c != nil {
			t.Fatalf("maintenanceAPIClient client = %p, want nil under GC_NO_API", c)
		}
		if reason != "escape-hatch" {
			t.Fatalf("maintenanceAPIClient reason = %q, want \"escape-hatch\"", reason)
		}
	})
}

// TestCityStatusAPIClientRoutesToSupervisor is the ra-r9hm6v regression test.
// Before this fix, `gc status` resolved its client through plain apiClient,
// which returns nil whenever the per-city controller socket is alive but the
// city has no standalone [api] port — exactly the shape of a supervisor-
// managed city like a default `gc init`'d city (no [api] section in
// city.toml). That nil forced every `gc status` invocation onto the local
// fallback (open the bead/dolt store, rescan event archives to rebuild store
// health), measured at ~9.5s of CPU on a 26-agent/1.2GB city versus ~0.35s
// for the supervisor's already-cached response. cityStatusAPIClient now
// shares supervisorFallthroughAPIClient with maintenanceAPIClient, so it
// must resolve the supervisor client in that same shape instead of nil.
func TestCityStatusAPIClientRoutesToSupervisor(t *testing.T) {
	sentinel := api.NewClient("http://supervisor.sentinel:1")
	origAlive, origSup := apiRouteControllerAliveHook, apiRouteSupervisorClientHook
	t.Cleanup(func() {
		apiRouteControllerAliveHook = origAlive
		apiRouteSupervisorClientHook = origSup
	})

	t.Run("alive-no-api-port-routes-to-supervisor", func(t *testing.T) {
		t.Setenv("GC_NO_API", "")
		apiRouteControllerAliveHook = func(string) int { return 4242 }
		apiRouteSupervisorClientHook = func(string) *api.Client { return sentinel }
		dir := writeCityTOMLForRoute(t, t.TempDir(), "name = \"t\"\n")
		c, reason := cityStatusAPIClient(dir)
		if c != sentinel {
			t.Fatalf("cityStatusAPIClient client = %p, want supervisor sentinel %p (ra-r9hm6v regression: must not fall back to nil/local)", c, sentinel)
		}
		if reason != "" {
			t.Fatalf("cityStatusAPIClient reason = %q, want empty", reason)
		}
	})

	t.Run("escape-hatch-skips-supervisor", func(t *testing.T) {
		t.Setenv("GC_NO_API", "1")
		apiRouteControllerAliveHook = func(string) int { return 4242 }
		apiRouteSupervisorClientHook = func(string) *api.Client { return sentinel }
		dir := writeCityTOMLForRoute(t, t.TempDir(), "name = \"t\"\n")
		c, reason := cityStatusAPIClient(dir)
		if c != nil {
			t.Fatalf("cityStatusAPIClient client = %p, want nil under GC_NO_API", c)
		}
		if reason != "escape-hatch" {
			t.Fatalf("cityStatusAPIClient reason = %q, want \"escape-hatch\"", reason)
		}
	})

	t.Run("controller-fully-down-still-falls-back-local", func(t *testing.T) {
		// No socket at all (not even a supervisor-managed one): this is the
		// genuine "nothing is running" case, where the local fallback remains
		// correct and necessary — the fix must not paper over it.
		t.Setenv("GC_NO_API", "")
		apiRouteControllerAliveHook = func(string) int { return 0 }
		apiRouteSupervisorClientHook = func(string) *api.Client { return nil }
		dir := writeCityTOMLForRoute(t, t.TempDir(), "name = \"t\"\n")
		c, reason := cityStatusAPIClient(dir)
		if c != nil {
			t.Fatalf("cityStatusAPIClient client = %p, want nil when nothing is running", c)
		}
		if reason != "controller-down" {
			t.Fatalf("cityStatusAPIClient reason = %q, want \"controller-down\"", reason)
		}
	})
}

// TestExtMsgClientRoutesToSupervisor covers the client the extmsg verbs
// (bind, handoff, unbind, bindings) resolve. Conversation bindings have no
// local fallback, so a supervisor-managed city (alive controller socket, no
// standalone [api] port) must reach the supervisor's city-scoped API, where
// plain apiClient returns nil and every verb used to refuse before sending
// anything. GC_NO_API still refuses, and the refusal line names the reason;
// a configured [api] port still routes to the standalone controller.
func TestExtMsgClientRoutesToSupervisor(t *testing.T) {
	sentinel := api.NewClient("http://supervisor.sentinel:1")
	origAlive, origSup, origCity := apiRouteControllerAliveHook, apiRouteSupervisorClientHook, cityFlag
	t.Cleanup(func() {
		apiRouteControllerAliveHook, apiRouteSupervisorClientHook, cityFlag = origAlive, origSup, origCity
	})

	t.Run("alive-no-api-port-routes-to-supervisor", func(t *testing.T) {
		t.Setenv("GC_NO_API", "")
		apiRouteControllerAliveHook = func(string) int { return 4242 }
		apiRouteSupervisorClientHook = func(string) *api.Client { return sentinel }
		cityFlag = writeCityTOMLForRoute(t, t.TempDir(), "name = \"t\"\n")
		var stderr bytes.Buffer
		c, _, ok := extMsgClient("bindings", &stderr)
		if !ok || c != sentinel {
			t.Fatalf("extMsgClient = (%p, ok=%v), want supervisor sentinel %p; stderr=%q", c, ok, sentinel, stderr.String())
		}
		if stderr.Len() != 0 {
			t.Fatalf("extMsgClient stderr = %q, want empty", stderr.String())
		}
	})

	t.Run("verbs-reach-supervisor-stand-in", func(t *testing.T) {
		// A stand-in supervisor serving the city-scoped extmsg routes in
		// process (inProcessMailClient's transport: no listener): the handoff
		// and the bindings list must arrive there with their output unchanged.
		var served []string
		var listQuery url.Values
		var handoff struct {
			AgentName string `json:"agent_name"`
			Replace   bool   `json:"replace"`
		}
		supervisor := inProcessMailClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			served = append(served, r.Method+" "+r.URL.Path)
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/v0/city/beta/extmsg/bind":
				var body struct {
					Conversation extmsg.ConversationRef `json:"conversation"`
					AgentName    string                 `json:"agent_name"`
					Replace      bool                   `json:"replace"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("decoding bind body: %v", err)
				}
				handoff.AgentName, handoff.Replace = body.AgentName, body.Replace
				if err := json.NewEncoder(w).Encode(extmsg.SessionBindingRecord{
					ID:                "bind-1",
					Conversation:      body.Conversation,
					AgentName:         body.AgentName,
					Status:            extmsg.BindingActive,
					BoundAt:           time.Now().UTC(),
					BindingGeneration: 2,
				}); err != nil {
					t.Errorf("encoding bind reply: %v", err)
				}
			case r.Method == http.MethodGet && r.URL.Path == "/v0/city/beta/extmsg/bindings":
				listQuery = r.URL.Query()
				if rejectUnfilteredExtMsgBindingsList(w, listQuery) {
					return
				}
				if _, err := w.Write([]byte(`{"items":[],"total":0}`)); err != nil {
					t.Errorf("writing bindings reply: %v", err)
				}
			default:
				http.NotFound(w, r)
			}
		}))

		t.Setenv("GC_NO_API", "")
		apiRouteControllerAliveHook = func(string) int { return 4242 }
		apiRouteSupervisorClientHook = func(string) *api.Client { return supervisor }
		cityFlag = writeCityTOMLForRoute(t, t.TempDir(), "name = \"beta\"\n")
		run := func(args ...string) string {
			t.Helper()
			var stdout, stderr bytes.Buffer
			cmd := newExtMsgCmd(&stdout, &stderr)
			cmd.SetArgs(args)
			if err := cmd.Execute(); err != nil {
				t.Fatalf("gc extmsg %v: %v; stderr=%q", args, err, stderr.String())
			}
			return stdout.String()
		}

		out := run("handoff", "--provider", "slack", "--conversation-id", "room", "--scope-id", "beta", "--kind", "room", "--to", "helper")
		if want := "handed off slack/room -> agent helper (binding bind-1, generation 2)\n"; out != want {
			t.Fatalf("handoff stdout = %q, want %q", out, want)
		}
		if out := run("bindings", "--provider", "slack", "--conversation-id", "room", "--scope-id", "beta", "--kind", "room", "--json"); out != "[]\n" {
			t.Fatalf("bindings stdout = %q, want %q", out, "[]\n")
		}

		wantServed := []string{"POST /v0/city/beta/extmsg/bind", "GET /v0/city/beta/extmsg/bindings"}
		if len(served) != len(wantServed) || served[0] != wantServed[0] || served[1] != wantServed[1] {
			t.Fatalf("stand-in served %q, want %q", served, wantServed)
		}
		wantQuery := url.Values{
			"scope_id":        {"beta"},
			"provider":        {"slack"},
			"account_id":      {"default"},
			"conversation_id": {"room"},
			"kind":            {"room"},
		}
		if listQuery.Encode() != wantQuery.Encode() {
			t.Fatalf("bindings query = %q, want %q", listQuery.Encode(), wantQuery.Encode())
		}
		if handoff.AgentName != "helper" || !handoff.Replace {
			t.Fatalf("handoff body = %+v, want agent helper with replace", handoff)
		}
	})

	t.Run("escape-hatch-refuses-with-reason", func(t *testing.T) {
		t.Setenv("GC_NO_API", "1")
		supervisorCalls := 0
		apiRouteControllerAliveHook = func(string) int { return 4242 }
		apiRouteSupervisorClientHook = func(string) *api.Client {
			supervisorCalls++
			return sentinel
		}
		cityFlag = writeCityTOMLForRoute(t, t.TempDir(), "name = \"t\"\n")
		var stderr bytes.Buffer
		c, _, ok := extMsgClient("handoff", &stderr)
		if ok || c != nil {
			t.Fatalf("extMsgClient = (%p, ok=%v), want refusal under GC_NO_API", c, ok)
		}
		if supervisorCalls != 0 {
			t.Fatalf("supervisor client resolved %d times under GC_NO_API, want 0", supervisorCalls)
		}
		want := "gc extmsg handoff: requires the city API server (no local fallback for conversation bindings; reason=escape-hatch)\n"
		if stderr.String() != want {
			t.Fatalf("refusal = %q, want %q", stderr.String(), want)
		}
	})

	t.Run("nothing-running-refuses-with-reason", func(t *testing.T) {
		t.Setenv("GC_NO_API", "")
		apiRouteControllerAliveHook = func(string) int { return 0 }
		apiRouteSupervisorClientHook = func(string) *api.Client { return nil }
		cityFlag = writeCityTOMLForRoute(t, t.TempDir(), "name = \"t\"\n")
		var stderr bytes.Buffer
		c, _, ok := extMsgClient("bindings", &stderr)
		if ok || c != nil {
			t.Fatalf("extMsgClient = (%p, ok=%v), want refusal when nothing is running", c, ok)
		}
		want := "gc extmsg bindings: requires the city API server (no local fallback for conversation bindings; reason=controller-down)\n"
		if stderr.String() != want {
			t.Fatalf("refusal = %q, want %q", stderr.String(), want)
		}
	})

	t.Run("api-port-routes-to-standalone", func(t *testing.T) {
		t.Setenv("GC_NO_API", "")
		apiRouteControllerAliveHook = func(string) int { return 4242 }
		apiRouteSupervisorClientHook = func(string) *api.Client { return sentinel }
		cityFlag = writeCityTOMLForRoute(t, t.TempDir(), "name = \"t\"\n[api]\nport = 8080\n")
		var stderr bytes.Buffer
		c, _, ok := extMsgClient("bind", &stderr)
		if !ok || c == nil {
			t.Fatalf("extMsgClient = (%p, ok=%v), want standalone client; stderr=%q", c, ok, stderr.String())
		}
		if c == sentinel {
			t.Fatalf("extMsgClient returned supervisor sentinel, want standalone client (no regression)")
		}
	})
}

// extMsgStandInRequest is one request an extmsg stand-in API served: its
// method and path, and the conversation scope it carried (the bind and unbind
// bodies' conversation, the bindings list's scope_id query).
type extMsgStandInRequest struct {
	Method, Path, ScopeID string
}

// rejectUnfilteredExtMsgBindingsList answers 400, as the real bindings
// handler does, unless exactly one of a session or a conversation filters the
// list, and reports whether it did.
func rejectUnfilteredExtMsgBindingsList(w http.ResponseWriter, query url.Values) bool {
	hasSession := strings.TrimSpace(query.Get("session_id")) != ""
	hasConversation := query.Get("scope_id") != "" || query.Get("provider") != "" ||
		query.Get("account_id") != "" || query.Get("kind") != "" ||
		query.Get("conversation_id") != "" || query.Get("parent_conversation_id") != ""
	if hasSession != hasConversation {
		return false
	}
	http.Error(w, `{"title":"use session_id or conversation query fields, exclusively","status":400}`, http.StatusBadRequest)
	return true
}

// extMsgStandInHandler serves the city-scoped extmsg routes (bind, unbind,
// bindings) for any city name and records each request in served.
func extMsgStandInHandler(t *testing.T, served *[]extMsgStandInRequest) http.Handler {
	t.Helper()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if !strings.HasPrefix(r.URL.Path, "/v0/city/") {
			http.NotFound(w, r)
			return
		}
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/extmsg/bind"):
			var body struct {
				Conversation extmsg.ConversationRef `json:"conversation"`
				AgentName    string                 `json:"agent_name"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decoding bind body: %v", err)
			}
			*served = append(*served, extMsgStandInRequest{r.Method, r.URL.Path, body.Conversation.ScopeID})
			if err := json.NewEncoder(w).Encode(extmsg.SessionBindingRecord{
				ID:                "bind-1",
				Conversation:      body.Conversation,
				AgentName:         body.AgentName,
				Status:            extmsg.BindingActive,
				BoundAt:           time.Now().UTC(),
				BindingGeneration: 2,
			}); err != nil {
				t.Errorf("encoding bind reply: %v", err)
			}
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/extmsg/unbind"):
			var body struct {
				Conversation *extmsg.ConversationRef `json:"conversation"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decoding unbind body: %v", err)
			}
			scope := ""
			if body.Conversation != nil {
				scope = body.Conversation.ScopeID
			}
			*served = append(*served, extMsgStandInRequest{r.Method, r.URL.Path, scope})
			if _, err := w.Write([]byte(`{"unbound":[]}`)); err != nil {
				t.Errorf("writing unbind reply: %v", err)
			}
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/extmsg/bindings"):
			if rejectUnfilteredExtMsgBindingsList(w, r.URL.Query()) {
				return
			}
			*served = append(*served, extMsgStandInRequest{r.Method, r.URL.Path, r.URL.Query().Get("scope_id")})
			if _, err := w.Write([]byte(`{"items":[],"total":0}`)); err != nil {
				t.Errorf("writing bindings reply: %v", err)
			}
		default:
			http.NotFound(w, r)
		}
	})
}

// Accept partial conversations so the service's completeness checks cannot
// mask whether the HTTP handler counted a field as a conversation filter.
type emptyConversationLookup struct{ extmsg.BindingService }

// ListByConversation returns no bindings for any supplied filter.
func (emptyConversationLookup) ListByConversation(context.Context, extmsg.ConversationRef) ([]extmsg.SessionBindingRecord, error) {
	return nil, nil
}

func TestExtMsgBindingsListFilterParity(t *testing.T) {
	state := newRoutedControllerStateForTest(t, nil, beads.NewMemStore())
	svc := state.ExtMsgServices()
	svc.Bindings = emptyConversationLookup{svc.Bindings}
	handler := api.NewSupervisorMux(&singleCityStateResolver{state: state}, nil, false, "test", "", time.Now()).
		WithAnyHostAllowed().Handler()
	var served []extMsgStandInRequest
	standIn := extMsgStandInHandler(t, &served)
	path := "/v0/city/" + state.CityName() + "/extmsg/bindings"

	for _, tc := range []struct {
		query string
		want  int
	}{
		{"", http.StatusBadRequest},
		{"session_id=s", http.StatusOK},
		{"session_id=++", http.StatusBadRequest},
		{"session_id=++&scope_id=beta", http.StatusOK},
		{"scope_id=beta", http.StatusOK},
		{"provider=slack", http.StatusOK},
		{"account_id=default", http.StatusOK},
		{"kind=room", http.StatusOK},
		{"conversation_id=room", http.StatusOK},
		{"parent_conversation_id=parent", http.StatusOK},
		{"session_id=s&scope_id=beta", http.StatusBadRequest},
		{"session_id=s&provider=slack", http.StatusBadRequest},
		{"session_id=s&account_id=default", http.StatusBadRequest},
		{"session_id=s&kind=room", http.StatusBadRequest},
		{"session_id=s&conversation_id=room", http.StatusBadRequest},
		{"session_id=s&parent_conversation_id=parent", http.StatusBadRequest},
	} {
		t.Run("GET?"+tc.query, func(t *testing.T) {
			status := func(h http.Handler) int {
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path+"?"+tc.query, nil))
				return rec.Code
			}
			handlerCode, standInCode := status(handler), status(standIn)
			if handlerCode != tc.want || standInCode != handlerCode {
				t.Errorf("handler status = %d, stand-in status = %d, want %d", handlerCode, standInCode, tc.want)
			}
		})
	}
}

// TestExtMsgDefaultScopeIsTheAddressedCity pins the conversation scope the
// extmsg verbs use when --scope-id is omitted: the city the API client
// addresses. Bridges run under that same name (GC_CITY, the {cityName} of
// their /v0/city/{cityName}/ routes) and stamp it as the scope of inbound
// conversations by default, and the scope is part of a binding's identity.
// The supervisor addresses a city by its registered name, which may be an
// alias of the on-disk workspace name; a handoff written under the on-disk
// name would land on a separate binding that inbound delivery never reads.
// A city whose registered name equals its workspace name, and a city with
// its own [api] port, keep the scope they had.
func TestExtMsgDefaultScopeIsTheAddressedCity(t *testing.T) {
	origAlive, origSup, origCity := apiRouteControllerAliveHook, apiRouteSupervisorClientHook, cityFlag
	t.Cleanup(func() {
		apiRouteControllerAliveHook, apiRouteSupervisorClientHook, cityFlag = origAlive, origSup, origCity
	})

	// The supervisor stand-in addresses its city as beta, the name the city
	// is registered under (inProcessMailClient: in process, no listener).
	cases := []struct {
		name          string
		workspaceName string // the city's on-disk name; the supervisor addresses beta
		apiPort       bool   // a standalone [api] port: the standalone client, not the supervisor's
		wantScope     string
	}{
		{name: "registered-alias-differs-from-workspace-name", workspaceName: "alpha", wantScope: "beta"},
		{name: "registered-name-equals-workspace-name", workspaceName: "beta", wantScope: "beta"},
		{name: "standalone-api-port", workspaceName: "alpha", apiPort: true, wantScope: "alpha"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GC_NO_API", "")
			var served []extMsgStandInRequest
			supervisor := inProcessMailClient(t, extMsgStandInHandler(t, &served))
			apiRouteControllerAliveHook = func(string) int { return 4242 }
			apiRouteSupervisorClientHook = func(string) *api.Client { return supervisor }
			cityTOML := "[workspace]\nname = \"" + tc.workspaceName + "\"\n"
			if tc.apiPort {
				cityTOML += "[api]\nport = 8080\n"
			}
			cityFlag = writeCityTOMLForRoute(t, t.TempDir(), cityTOML)

			// The verbs' own composition: the client, then the conversation
			// built from what extMsgClient returned.
			var stderr bytes.Buffer
			c, defaultScopeSource, ok := extMsgClient("handoff", &stderr)
			if !ok {
				t.Fatalf("extMsgClient refused: %q", stderr.String())
			}
			if (c == supervisor) == tc.apiPort {
				t.Fatalf("extMsgClient reached the supervisor client = %v, want %v", c == supervisor, !tc.apiPort)
			}
			ref, err := (&extMsgConversationFlags{provider: "slack", conversationID: "room", kind: "room"}).conversationRef(defaultScopeSource)
			if err != nil {
				t.Fatalf("conversationRef: %v", err)
			}
			if ref.ScopeID != tc.wantScope {
				t.Fatalf("default scope = %q, want %q", ref.ScopeID, tc.wantScope)
			}
			if tc.apiPort {
				return // the standalone client needs a live listener; the scope is pinned above
			}

			run := func(args ...string) {
				t.Helper()
				var stdout, stderr bytes.Buffer
				cmd := newExtMsgCmd(&stdout, &stderr)
				cmd.SetArgs(args)
				if err := cmd.Execute(); err != nil {
					t.Fatalf("gc extmsg %v: %v; stderr=%q", args, err, stderr.String())
				}
			}
			conversation := []string{"--provider", "slack", "--conversation-id", "room", "--kind", "room"}
			run(append([]string{"handoff", "--to", "helper"}, conversation...)...)
			run(append([]string{"bindings", "--json"}, conversation...)...)
			run(append([]string{"unbind", "--json"}, conversation...)...)
			run(append([]string{"handoff", "--to", "helper", "--scope-id", "gamma"}, conversation...)...)

			want := []extMsgStandInRequest{
				{http.MethodPost, "/v0/city/beta/extmsg/bind", tc.wantScope},
				{http.MethodGet, "/v0/city/beta/extmsg/bindings", tc.wantScope},
				{http.MethodPost, "/v0/city/beta/extmsg/unbind", tc.wantScope},
				{http.MethodPost, "/v0/city/beta/extmsg/bind", "gamma"}, // an explicit --scope-id still wins
			}
			if len(served) != len(want) {
				t.Fatalf("stand-in served %+v, want %+v", served, want)
			}
			for i := range want {
				if served[i] != want[i] {
					t.Fatalf("request %d = %+v, want %+v (all served: %+v)", i, served[i], want[i], served)
				}
			}
		})
	}
}

// TestSupervisorFallthroughProbesControllerOnce pins one controller-socket
// probe per supervisorFallthroughAPIClient resolution, with the refusal
// reason read from that probe. A socket that accepts and never answers costs
// a full ping deadline per probe, so probing again for the supervisor
// fall-through and again for the reason multiplied the wait before a verb
// with no local fallback could print its refusal.
func TestSupervisorFallthroughProbesControllerOnce(t *testing.T) {
	sentinel := api.NewClient("http://supervisor.sentinel:1")
	origAlive, origSup := apiRouteControllerAliveHook, apiRouteSupervisorClientHook
	t.Cleanup(func() {
		apiRouteControllerAliveHook, apiRouteSupervisorClientHook = origAlive, origSup
	})

	cases := []struct {
		name           string
		noAPI          string
		alivePID       int
		supervisor     *api.Client
		cityTOML       string
		wantClient     bool
		wantSupervisor bool // the client is the supervisor's, not the standalone controller's
		wantReason     string
		wantProbes     int
	}{
		{name: "alive-no-api-port-routes-to-supervisor", alivePID: 4242, supervisor: sentinel, wantClient: true, wantSupervisor: true, wantProbes: 1},
		{name: "alive-api-port-routes-to-standalone", alivePID: 4242, supervisor: sentinel, cityTOML: "[api]\nport = 8080\n", wantClient: true, wantProbes: 1},
		{name: "nothing-running-refuses", wantReason: "controller-down", wantProbes: 1},
		{name: "alive-non-loopback-bind-refuses", alivePID: 4242, cityTOML: "[api]\nport = 8080\nbind = \"0.0.0.0\"\n", wantReason: "non-loopback-bind", wantProbes: 1},
		{name: "escape-hatch-never-probes", noAPI: "1", alivePID: 4242, supervisor: sentinel, wantReason: "escape-hatch", wantProbes: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GC_NO_API", tc.noAPI)
			probes := 0
			apiRouteControllerAliveHook = func(string) int {
				probes++
				return tc.alivePID
			}
			apiRouteSupervisorClientHook = func(string) *api.Client { return tc.supervisor }
			dir := writeCityTOMLForRoute(t, t.TempDir(), "[workspace]\nname = \"alpha\"\n"+tc.cityTOML)
			c, reason := supervisorFallthroughAPIClient(dir)
			if (c != nil) != tc.wantClient || reason != tc.wantReason {
				t.Fatalf("supervisorFallthroughAPIClient = (%p, %q), want client=%v reason=%q", c, reason, tc.wantClient, tc.wantReason)
			}
			if tc.wantClient && (c == sentinel) != tc.wantSupervisor {
				t.Fatalf("supervisorFallthroughAPIClient returned the supervisor client = %v, want %v", c == sentinel, tc.wantSupervisor)
			}
			if probes != tc.wantProbes {
				t.Fatalf("controller socket probed %d times, want %d", probes, tc.wantProbes)
			}
		})
	}
}
