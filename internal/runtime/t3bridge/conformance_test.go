package t3bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/runtime/runtimetest"
)

// t3BridgeConformanceSessionSeq disambiguates session names across separate
// newSession(t) calls that share the identical *testing.T — several
// runtimetest conformance cases (e.g. ListRunning_PrefixFiltering, the
// *_ConcurrentDistinctSessions family) call the factory 2-3 times from one
// subtest to obtain distinct sessions, so a name derived from t.Name() alone
// would collide. newSession is never invoked concurrently anywhere in the
// conformance suite (no t.Parallel(), no goroutines around factory calls), so
// a package-level counter needs no more than atomic increment/load to stay
// race-free across those sequential calls.
var t3BridgeConformanceSessionSeq int64

// t3BridgeConformanceNextSessionName advances the shared sequence and derives
// a new session name from it. Call exactly once per factory invocation, to
// build the startup envelope embedded in the returned runtime.Config.
func t3BridgeConformanceNextSessionName(t *testing.T) string {
	t.Helper()
	seq := atomic.AddInt64(&t3BridgeConformanceSessionSeq, 1)
	return t3BridgeConformanceSessionNameForSeq(t, seq)
}

// t3BridgeConformanceCurrentSessionName reads the sequence value without
// advancing it, reproducing the name t3BridgeConformanceNextSessionName most
// recently produced. providerledger's proof validator allows only one
// statement (a return) inside the inline conformance factory, so no
// intermediate variable can carry one generated name into both the startup
// envelope and the returned session name; Go evaluates a return statement's
// expressions left to right, so calling Next first (building the config) then
// Current (producing the returned name) yields the same string in both
// positions without one.
func t3BridgeConformanceCurrentSessionName(t *testing.T) string {
	t.Helper()
	seq := atomic.LoadInt64(&t3BridgeConformanceSessionSeq)
	return t3BridgeConformanceSessionNameForSeq(t, seq)
}

func t3BridgeConformanceSessionNameForSeq(t *testing.T, seq int64) string {
	t.Helper()
	replacer := strings.NewReplacer("/", "--", " ", "-")
	return fmt.Sprintf("gc-t3bridge-%s-%d", strings.ToLower(replacer.Replace(t.Name())), seq)
}

// t3BridgeConformanceConfig points t3bridge.NewSeamBackedForCity at the stateful
// t3BridgeTestServer shared by every factory call of t (see
// t3BridgeConformanceUseServer) via a hand-built StartupEnvelope
// supplied through GC_STARTUP_ENVELOPE.
//
// Assignment.BeadID is populated (so gc.bead metadata is non-empty and
// Stop's isPersistentAgent check takes the normal, non-persistent-agent
// branch) while Resume is left zero-valued and GC_BEAD is left unset (so
// Start's legacyNamed auto-defaulting sets Resume.AllowThreadReuse=true).
// Together these let a second Start for the same session name hit
// DecideThreadReuse's Reuse branch instead of erroring, matching t3bridge's
// intentional durable-reconnect design.
func t3BridgeConformanceConfig(t *testing.T, name string) runtime.Config {
	t.Helper()
	t3BridgeConformanceUseServer(t)

	workDir := t.TempDir()
	envelope := StartupEnvelope{
		GC: GCSection{
			Agent:       "conformance-agent",
			Template:    "conformance-template",
			SessionName: name,
		},
		Runtime: RuntimeSection{
			WorkDir: workDir,
		},
		Assignment: AssignmentSection{
			BeadID: "conformance-bead-" + name,
		},
	}
	envJSON, err := json.Marshal(envelope)
	if err != nil {
		t.Fatalf("marshal startup envelope: %v", err)
	}

	return runtime.Config{
		WorkDir: workDir,
		Env: map[string]string{
			"GC_STARTUP_ENVELOPE": string(envJSON),
		},
	}
}

// t3BridgeConformanceServed names each *testing.T whose stateful fake server
// is up, so every session a single conformance subtest creates lives on the
// same server and discovery subtests observe all of them through the server
// snapshot.
var t3BridgeConformanceServed sync.Map // *testing.T -> struct{}

// t3BridgeConformanceUseServer starts t's stateful fake server and points the
// T3 bridge environment at it. Every call after t's first does nothing.
func t3BridgeConformanceUseServer(t *testing.T) {
	t.Helper()
	if _, served := t3BridgeConformanceServed.LoadOrStore(t, struct{}{}); served {
		return
	}
	t.Cleanup(func() { t3BridgeConformanceServed.Delete(t) })
	resetBridgeAuthCacheForTest(t)
	oldDefaults := defaultWSURLCandidates
	defaultWSURLCandidates = nil
	t.Cleanup(func() { defaultWSURLCandidates = oldDefaults })

	server := newStatefulT3BridgeTestServer(t)
	t.Cleanup(server.Close)

	t.Setenv("GC_EXEC_STATE_DIR", t.TempDir())
	t.Setenv("T3_BEARER_TOKEN", "test-bearer")
	t.Setenv("T3_HOME", t.TempDir())
	t.Setenv("T3_WS_URL", server.wsURL())
	t.Setenv("GC_T3BRIDGE_STATE_DIR", t.TempDir())
}

// t3BridgeConformanceCity returns the city directory for the constructor call,
// after t's fake server and environment are in place. Go evaluates the
// constructor before the config beside it in the factory's return statement,
// and the constructor clears HOME/.t3/gc-bridge unless GC_EXEC_STATE_DIR is
// set, so its own argument has to bring the isolation.
func t3BridgeConformanceCity(t *testing.T) string {
	t.Helper()
	t3BridgeConformanceUseServer(t)
	return t.TempDir()
}

func TestT3Bridge_RunProviderConformance(t *testing.T) {
	runtimetest.RunProviderTestsWithOptions(t, func(caseT *testing.T) (runtime.Provider, runtime.Config, string) {
		return NewSeamBackedForCity(t3BridgeConformanceCity(caseT)),
			t3BridgeConformanceConfig(caseT, t3BridgeConformanceNextSessionName(caseT)),
			t3BridgeConformanceCurrentSessionName(caseT)
	}, runtimetest.Options{
		DuplicateStartReconnects: true,
	})
}

// TestT3BridgeConformanceKeepsLegacyStateDir pins that the proof leaves the
// user's home alone. NewSeamBackedForCity clears HOME/.t3/gc-bridge unless
// GC_EXEC_STATE_DIR is set, so the proof has to set it before the constructor
// runs.
func TestT3BridgeConformanceKeepsLegacyStateDir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("GC_EXEC_STATE_DIR", "")
	planted := filepath.Join(home, ".t3", "gc-bridge", "planted")
	if err := os.MkdirAll(filepath.Dir(planted), 0o700); err != nil {
		t.Fatalf("create legacy state dir: %v", err)
	}
	if err := os.WriteFile(planted, []byte("keep"), 0o600); err != nil {
		t.Fatalf("plant legacy state file: %v", err)
	}

	t.Run("proof", TestT3Bridge_RunProviderConformance)

	if _, err := os.Stat(planted); err != nil {
		t.Errorf("legacy state file after the proof: %v, want it kept", err)
	}
	entries, err := os.ReadDir(filepath.Join(home, ".t3"))
	if err != nil {
		t.Fatalf("read the T3 folder after the proof: %v", err)
	}
	if len(entries) != 1 {
		t.Errorf("T3 folder after the proof = %v, want gc-bridge alone", entries)
	}
}

// TestStart_LeavesCallerEnvAlone pins that Start works on its own copy of the
// environment map. A caller may start a session twice with one configuration
// while the event watcher of the first start still reads that map.
func TestStart_LeavesCallerEnvAlone(t *testing.T) {
	provider := NewSeamBackedForCity(t3BridgeConformanceCity(t))
	name := t3BridgeConformanceNextSessionName(t)
	cfg := t3BridgeConformanceConfig(t, name)
	before := maps.Clone(cfg.Env)

	if err := provider.Start(context.Background(), name, cfg); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = provider.Stop(name) })

	if !maps.Equal(cfg.Env, before) {
		t.Errorf("caller's environment after Start = %v, want it unchanged: %v", cfg.Env, before)
	}
}
