package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/api"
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
		if out := run("bindings", "--json"); out != "[]\n" {
			t.Fatalf("bindings stdout = %q, want %q", out, "[]\n")
		}

		wantServed := []string{"POST /v0/city/beta/extmsg/bind", "GET /v0/city/beta/extmsg/bindings"}
		if len(served) != len(wantServed) || served[0] != wantServed[0] || served[1] != wantServed[1] {
			t.Fatalf("stand-in served %q, want %q", served, wantServed)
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
