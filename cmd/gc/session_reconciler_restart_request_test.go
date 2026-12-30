package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gastownhall/gascity/internal/agent"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/runtime"
	sessionauto "github.com/gastownhall/gascity/internal/runtime/auto"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
)

type restartRequestTestEnv struct {
	store        beads.Store
	sp           *runtime.Fake
	provider     runtime.Provider // what the reconciler is handed; nil hands it sp
	assignedWork []beads.Bead     // the assigned work the reconciler reads
	dt           *drainTracker
	clk          *clock.Fake
	rec          events.Recorder
	cfg          *config.City
	desiredState map[string]TemplateParams
	stdout       bytes.Buffer
	stderr       bytes.Buffer
	startOptions []startExecutionOption
}

func newRestartRequestTestEnv() *restartRequestTestEnv {
	return &restartRequestTestEnv{
		store:        beads.NewMemStore(),
		sp:           runtime.NewFake(),
		dt:           newDrainTracker(),
		clk:          &clock.Fake{Time: time.Date(2026, 3, 8, 12, 0, 0, 0, time.UTC)},
		rec:          events.Discard,
		cfg:          &config.City{},
		desiredState: make(map[string]TemplateParams),
		startOptions: []startExecutionOption{
			withStartStabilityWaiter(immediateStartStabilityWaiter),
			withSessionStaleKeyDetectionWaiter(immediateSessionStaleKeyDetectionWaiter),
		},
	}
}

// reconcilerProvider is the provider the reconcile helpers hand the
// reconciler.
func (e *restartRequestTestEnv) reconcilerProvider() runtime.Provider {
	if e.provider != nil {
		return e.provider
	}
	return e.sp
}

func (e *restartRequestTestEnv) createSessionBead(name string) beads.Bead {
	b, err := e.store.Create(beads.Bead{
		Title:  name,
		Type:   sessionBeadType,
		Labels: []string{sessionBeadLabel},
		Metadata: map[string]string{
			"session_name":   name,
			"agent_name":     name,
			"template":       "worker",
			"generation":     "1",
			"instance_token": "test-token",
			"state":          "asleep",
		},
	})
	if err != nil {
		panic("creating test bead: " + err.Error())
	}
	return b
}

func (e *restartRequestTestEnv) setSessionMetadata(session *beads.Bead, kvs map[string]string) {
	for key, value := range kvs {
		_ = e.store.SetMetadata(session.ID, key, value)
		session.Metadata[key] = value
	}
}

func (e *restartRequestTestEnv) reconcile(sessions []beads.Bead) {
	poolDesired := make(map[string]int)
	for _, tp := range e.desiredState {
		if tp.TemplateName != "" {
			poolDesired[tp.TemplateName]++
		}
	}
	e.reconcileWithPoolDesiredAndDrainOps(sessions, poolDesired, nil)
}

func (e *restartRequestTestEnv) reconcileWithPoolDesiredAndDrainOps(sessions []beads.Bead, poolDesired map[string]int, dops drainOps) {
	cfgNames := configuredSessionNames(e.cfg, "", e.store)
	_ = reconcileSessionBeads(
		context.Background(),
		sessions,
		e.desiredState,
		cfgNames,
		e.cfg,
		e.reconcilerProvider(),
		e.store,
		dops,
		e.assignedWork,
		nil,
		e.dt,
		poolDesired,
		false,
		nil,
		"",
		nil,
		e.clk,
		e.rec,
		0,
		0,
		&e.stdout,
		&e.stderr,
		e.startOptions...,
	)
}

type clearRestartErrorDrainOps struct {
	*fakeDrainOps
	err error
}

func (d *clearRestartErrorDrainOps) clearRestartRequested(string) error {
	return d.err
}

func newLiveRestartRequestScenario(t *testing.T) (*restartRequestTestEnv, beads.Bead, string) {
	t.Helper()

	env := newRestartRequestTestEnv()
	env.cfg = &config.City{
		Workspace:     config.Workspace{Name: "test-city"},
		Agents:        []config.Agent{{Name: "worker", StartCommand: "true", MaxActiveSessions: restartRequestTestIntPtr(1)}},
		NamedSessions: []config.NamedSession{{Template: "worker", Mode: "on_demand"}},
	}
	sessionName := config.NamedSessionRuntimeName(env.cfg.Workspace.Name, env.cfg.Workspace, "worker")
	env.desiredState[sessionName] = TemplateParams{
		Command:      "true",
		SessionName:  sessionName,
		TemplateName: "worker",
		ResolvedProvider: &config.ResolvedProvider{
			SessionIDFlag: "--session-id",
		},
	}

	session := env.createSessionBead(sessionName)
	env.setSessionMetadata(&session, map[string]string{
		namedSessionMetadataKey:      "true",
		namedSessionIdentityMetadata: "worker",
		namedSessionModeMetadata:     "on_demand",
		"state":                      "active",
		"session_key":                "original-key",
		"started_config_hash":        "hash-before-restart",
	})
	if err := env.sp.Start(context.Background(), sessionName, runtime.Config{Command: "true"}); err != nil {
		t.Fatalf("start session: %v", err)
	}
	if err := env.sp.SetMeta(sessionName, "GC_SESSION_ID", session.ID); err != nil {
		t.Fatalf("SetMeta(GC_SESSION_ID): %v", err)
	}
	if err := env.sp.SetMeta(sessionName, "GC_RESTART_REQUESTED", "1"); err != nil {
		t.Fatalf("SetMeta(GC_RESTART_REQUESTED): %v", err)
	}

	return env, session, sessionName
}

func TestReconcileSessionBeads_RestartRequestRotatesKeyForSessionIDProviders(t *testing.T) {
	env := newRestartRequestTestEnv()
	env.cfg = &config.City{
		Workspace:     config.Workspace{Name: "test-city"},
		Agents:        []config.Agent{{Name: "worker", StartCommand: "true", MaxActiveSessions: restartRequestTestIntPtr(1)}},
		NamedSessions: []config.NamedSession{{Template: "worker", Mode: "on_demand"}},
	}
	sessionName := config.NamedSessionRuntimeName(env.cfg.Workspace.Name, env.cfg.Workspace, "worker")
	env.desiredState[sessionName] = TemplateParams{
		Command:      "true",
		SessionName:  sessionName,
		TemplateName: "worker",
		ResolvedProvider: &config.ResolvedProvider{
			SessionIDFlag: "--session-id",
		},
	}

	session := env.createSessionBead(sessionName)
	env.setSessionMetadata(&session, map[string]string{
		namedSessionMetadataKey:      "true",
		namedSessionIdentityMetadata: "worker",
		namedSessionModeMetadata:     "on_demand",
		"restart_requested":          "true",
		"session_key":                "original-key",
		"started_config_hash":        "hash-before-restart",
	})

	env.reconcile([]beads.Bead{session})

	got, _ := env.store.Get(session.ID)
	if got.Metadata["session_key"] == "" {
		t.Fatal("session_key = empty, want rotated key for SessionIDFlag provider")
	}
	if got.Metadata["session_key"] == "original-key" {
		t.Fatalf("session_key = %q, want rotated key", got.Metadata["session_key"])
	}
	if got.Metadata["started_config_hash"] != "" {
		t.Fatalf("started_config_hash = %q, want empty", got.Metadata["started_config_hash"])
	}
	if got.Metadata["continuation_reset_pending"] != "true" {
		t.Fatalf("continuation_reset_pending = %q, want true", got.Metadata["continuation_reset_pending"])
	}
}

func TestReconcileSessionBeads_RestartRequestClearsKeyForResumeOnlyProviders(t *testing.T) {
	env := newRestartRequestTestEnv()
	env.cfg = &config.City{
		Workspace:     config.Workspace{Name: "test-city"},
		Agents:        []config.Agent{{Name: "worker", StartCommand: "true", MaxActiveSessions: restartRequestTestIntPtr(1)}},
		NamedSessions: []config.NamedSession{{Template: "worker", Mode: "on_demand"}},
	}
	sessionName := config.NamedSessionRuntimeName(env.cfg.Workspace.Name, env.cfg.Workspace, "worker")
	env.desiredState[sessionName] = TemplateParams{
		Command:      "true",
		SessionName:  sessionName,
		TemplateName: "worker",
		ResolvedProvider: &config.ResolvedProvider{
			ResumeFlag:  "--resume",
			ResumeStyle: "flag",
		},
	}

	session := env.createSessionBead(sessionName)
	env.setSessionMetadata(&session, map[string]string{
		namedSessionMetadataKey:      "true",
		namedSessionIdentityMetadata: "worker",
		namedSessionModeMetadata:     "on_demand",
		"restart_requested":          "true",
		"session_key":                "original-key",
		"started_config_hash":        "hash-before-restart",
	})

	env.reconcile([]beads.Bead{session})

	got, _ := env.store.Get(session.ID)
	if got.Metadata["session_key"] != "" {
		t.Fatalf("session_key = %q, want empty for resume-only provider", got.Metadata["session_key"])
	}
	if got.Metadata["started_config_hash"] != "" {
		t.Fatalf("started_config_hash = %q, want empty", got.Metadata["started_config_hash"])
	}
	if got.Metadata["continuation_reset_pending"] != "true" {
		t.Fatalf("continuation_reset_pending = %q, want true", got.Metadata["continuation_reset_pending"])
	}
}

func TestReconcileSessionBeads_RestartRequestPreservesLiveHashesDuringHandoff(t *testing.T) {
	env := newRestartRequestTestEnv()
	env.cfg = &config.City{
		Workspace:     config.Workspace{Name: "test-city"},
		Agents:        []config.Agent{{Name: "worker", StartCommand: "true", MaxActiveSessions: restartRequestTestIntPtr(1)}},
		NamedSessions: []config.NamedSession{{Template: "worker", Mode: "on_demand"}},
	}
	sessionName := config.NamedSessionRuntimeName(env.cfg.Workspace.Name, env.cfg.Workspace, "worker")
	env.desiredState[sessionName] = TemplateParams{
		Command:      "true",
		SessionName:  sessionName,
		TemplateName: "worker",
		ResolvedProvider: &config.ResolvedProvider{
			SessionIDFlag: "--session-id",
		},
	}

	session := env.createSessionBead(sessionName)
	env.setSessionMetadata(&session, map[string]string{
		namedSessionMetadataKey:      "true",
		namedSessionIdentityMetadata: "worker",
		namedSessionModeMetadata:     "on_demand",
		"state":                      "active",
		"restart_requested":          "true",
		"session_key":                "original-key",
		"started_config_hash":        "hash-before-restart",
		"started_live_hash":          "live-before-restart",
		"live_hash":                  "live-before-restart",
		"startup_dialog_verified":    "true",
	})
	if err := env.sp.Start(context.Background(), sessionName, runtime.Config{Command: "true"}); err != nil {
		t.Fatalf("start session: %v", err)
	}
	if err := env.sp.SetMeta(sessionName, "GC_SESSION_ID", session.ID); err != nil {
		t.Fatalf("SetMeta(GC_SESSION_ID): %v", err)
	}

	env.reconcile([]beads.Bead{session})

	got, _ := env.store.Get(session.ID)
	if got.Metadata["started_config_hash"] != "" {
		t.Fatalf("started_config_hash = %q, want empty", got.Metadata["started_config_hash"])
	}
	if got.Metadata["session_key"] == "" || got.Metadata["session_key"] == "original-key" {
		t.Fatalf("session_key = %q, want rotated key", got.Metadata["session_key"])
	}
	if got.Metadata["continuation_reset_pending"] != "true" {
		t.Fatalf("continuation_reset_pending = %q, want true", got.Metadata["continuation_reset_pending"])
	}
	if got.Metadata["started_live_hash"] != "live-before-restart" {
		t.Fatalf("started_live_hash = %q, want preserved until next successful start", got.Metadata["started_live_hash"])
	}
	if got.Metadata["live_hash"] != "live-before-restart" {
		t.Fatalf("live_hash = %q, want preserved until next successful start", got.Metadata["live_hash"])
	}
	if got.Metadata["startup_dialog_verified"] != "true" {
		t.Fatalf("startup_dialog_verified = %q, want preserved until next successful start", got.Metadata["startup_dialog_verified"])
	}
}

func TestReconcileSessionBeads_RestartRequestReportsClearRestartRequestedError(t *testing.T) {
	env, session, sessionName := newLiveRestartRequestScenario(t)
	env.sp.RemoveMetaErrors[sessionName] = map[string]error{
		"GC_RESTART_REQUESTED": errors.New("permission denied"),
	}

	env.reconcileWithPoolDesiredAndDrainOps([]beads.Bead{session}, map[string]int{"worker": 0}, newDrainOps(env.sp))

	got := env.stderr.String()
	if !strings.Contains(got, "clearing restart-requested marker") ||
		!strings.Contains(got, sessionName) ||
		!strings.Contains(got, session.ID) ||
		!strings.Contains(got, "permission denied") {
		t.Fatalf("stderr = %q, want contextual clearRestartRequested diagnostic", got)
	}
}

func TestReconcileSessionBeads_RestartRequestSuppressesGoneClearRestartRequestedError(t *testing.T) {
	env, session, sessionName := newLiveRestartRequestScenario(t)
	dops := &clearRestartErrorDrainOps{
		fakeDrainOps: newFakeDrainOps(),
		err:          fmt.Errorf("%w: %s", runtime.ErrSessionNotFound, sessionName),
	}
	dops.restartRequested[sessionName] = true

	env.reconcileWithPoolDesiredAndDrainOps([]beads.Bead{session}, map[string]int{"worker": 0}, dops)

	if got := env.stderr.String(); got != "" {
		t.Fatalf("stderr = %q, want no diagnostic for gone clearRestartRequested error", got)
	}
}

func TestReconcileSessionBeads_RestartRequestPreservesIntentWhenKillFails(t *testing.T) {
	env := newRestartRequestTestEnv()
	env.cfg = &config.City{
		Workspace:     config.Workspace{Name: "test-city"},
		Agents:        []config.Agent{{Name: "worker", StartCommand: "true", MaxActiveSessions: restartRequestTestIntPtr(1)}},
		NamedSessions: []config.NamedSession{{Template: "worker", Mode: "on_demand"}},
	}
	sessionName := config.NamedSessionRuntimeName(env.cfg.Workspace.Name, env.cfg.Workspace, "worker")
	env.desiredState[sessionName] = TemplateParams{
		Command:      "true",
		SessionName:  sessionName,
		TemplateName: "worker",
		ResolvedProvider: &config.ResolvedProvider{
			SessionIDFlag: "--session-id",
		},
	}

	session := env.createSessionBead(sessionName)
	env.setSessionMetadata(&session, map[string]string{
		namedSessionMetadataKey:      "true",
		namedSessionIdentityMetadata: "worker",
		namedSessionModeMetadata:     "on_demand",
		"state":                      "active",
		"restart_requested":          "true",
		"session_key":                "original-key",
		"started_config_hash":        "hash-before-restart",
	})
	if err := env.sp.Start(context.Background(), sessionName, runtime.Config{Command: "true"}); err != nil {
		t.Fatalf("start session: %v", err)
	}
	if err := env.sp.SetMeta(sessionName, "GC_SESSION_ID", session.ID); err != nil {
		t.Fatalf("SetMeta(GC_SESSION_ID): %v", err)
	}
	env.sp.StopErrors[sessionName] = errors.New("kill denied")

	env.reconcile([]beads.Bead{session})

	if !env.sp.IsRunning(sessionName) {
		t.Fatal("session should remain running when kill fails")
	}
	got, _ := env.store.Get(session.ID)
	if got.Metadata["restart_requested"] != "true" {
		t.Fatalf("restart_requested = %q, want preserved", got.Metadata["restart_requested"])
	}
	if got.Metadata["session_key"] != "original-key" {
		t.Fatalf("session_key = %q, want original-key", got.Metadata["session_key"])
	}
	if got.Metadata["started_config_hash"] != "hash-before-restart" {
		t.Fatalf("started_config_hash = %q, want preserved", got.Metadata["started_config_hash"])
	}
	if got.Metadata["continuation_reset_pending"] != "" {
		t.Fatalf("continuation_reset_pending = %q, want empty until kill succeeds", got.Metadata["continuation_reset_pending"])
	}
	if got := env.stderr.String(); !strings.Contains(got, "stopping restart-requested") || !strings.Contains(got, "kill denied") {
		t.Fatalf("stderr = %q, want kill failure diagnostic", got)
	}
}

func TestReconcileSessionBeads_RestartRequestClearsCircuitBreakerForNextWake(t *testing.T) {
	env := newRestartRequestTestEnv()
	env.cfg = &config.City{
		Workspace: config.Workspace{Name: "test-city"},
		Daemon: config.DaemonConfig{
			SessionCircuitBreaker:            true,
			SessionCircuitBreakerMaxRestarts: restartRequestTestIntPtr(3),
			SessionCircuitBreakerWindow:      "30m",
		},
		Agents:        []config.Agent{{Name: "worker", StartCommand: "true", MaxActiveSessions: restartRequestTestIntPtr(1)}},
		NamedSessions: []config.NamedSession{{Template: "worker", Mode: "always"}},
	}
	sessionName := config.NamedSessionRuntimeName(env.cfg.Workspace.Name, env.cfg.Workspace, "worker")
	env.desiredState[sessionName] = TemplateParams{
		Command:      "true",
		SessionName:  sessionName,
		TemplateName: "worker",
		ResolvedProvider: &config.ResolvedProvider{
			SessionIDFlag: "--session-id",
		},
	}

	const identity = "worker"
	cb := breakerAt(30*time.Minute, 3)
	base := env.clk.Now().UTC()
	for i := 0; i < 4; i++ {
		cb.RecordRestart(identity, base.Add(time.Duration(i)*time.Second))
	}
	if !cb.IsOpen(identity, base.Add(time.Minute)) {
		t.Fatalf("precondition: breaker should be OPEN for %q", identity)
	}
	restore := setSessionCircuitBreakerForTest(cb)
	defer restore()

	session := env.createSessionBead(sessionName)
	env.setSessionMetadata(&session, map[string]string{
		namedSessionMetadataKey:      "true",
		namedSessionIdentityMetadata: identity,
		namedSessionModeMetadata:     "always",
		"state":                      "active",
		"restart_requested":          "true",
		"session_key":                "original-key",
		"started_config_hash":        "hash-before-restart",
	})
	if err := persistSessionCircuitBreakerMetadata(sessionFrontDoor(env.store), session.ID, cb, identity, base); err != nil {
		t.Fatalf("persist circuit metadata: %v", err)
	}
	if err := env.sp.Start(context.Background(), sessionName, runtime.Config{Command: "true"}); err != nil {
		t.Fatalf("start session: %v", err)
	}
	if err := env.sp.SetMeta(sessionName, "GC_SESSION_ID", session.ID); err != nil {
		t.Fatalf("SetMeta(GC_SESSION_ID): %v", err)
	}
	// An unproven release keeps the start on the next pass, so this pass shows
	// what the restart request alone recorded.
	env.provider = listErrorProvider{Fake: env.sp, err: errors.New("listing unavailable")}

	env.reconcile([]beads.Bead{session})

	if env.sp.IsRunning(sessionName) {
		t.Fatalf("session %q still running after restart-requested kill", sessionName)
	}
	if cb.IsOpen(identity, base.Add(time.Minute)) {
		t.Fatalf("breaker still OPEN for %q after restart-requested kill", identity)
	}
	stopped, err := env.store.Get(session.ID)
	if err != nil {
		t.Fatalf("store.Get(%s): %v", session.ID, err)
	}
	if got := stopped.Metadata[sessionCircuitStateMetadata]; got != "" {
		t.Fatalf("persisted circuit state = %q, want cleared", got)
	}
	if got := stopped.Metadata[sessionCircuitRestartsMetadata]; got != "" {
		t.Fatalf("persisted restart history = %q, want cleared", got)
	}
	if got := stopped.Metadata[sessionCircuitResetGenerationMetadata]; got == "" {
		t.Fatal("persisted reset generation is empty, want explicit reset generation")
	}

	env.stdout.Reset()
	env.stderr.Reset()
	env.reconcile([]beads.Bead{stopped})

	if !env.sp.IsRunning(sessionName) {
		t.Fatalf("session %q did not wake after explicit reset cleared the circuit breaker", sessionName)
	}
	if got := env.stderr.String(); strings.Contains(got, "CIRCUIT_OPEN") {
		t.Fatalf("stderr = %q, want no circuit-open block after explicit reset", got)
	}
}

func TestReconcileSessionBeads_RestartRequestPreemptsRateLimitGate(t *testing.T) {
	env, session, sessionName := newRestartRequestedZombieSession(t)
	env.sp.SetPeekOutput(sessionName, "You've hit your limit, Pro plan\n\n/rate-limit-options")
	env.setSessionMetadata(&session, map[string]string{
		"last_woke_at": env.clk.Now().Add(-10 * time.Second).UTC().Format(time.RFC3339),
	})

	env.reconcile([]beads.Bead{session})

	assertRestartRequestStoppedBeforeAutonomousGate(t, env, session.ID, sessionName)
	got, _ := env.store.Get(session.ID)
	if got.Metadata["sleep_reason"] == "rate_limit" {
		t.Fatalf("sleep_reason = %q, want explicit reset to preempt rate-limit gate", got.Metadata["sleep_reason"])
	}
}

func TestReconcileSessionBeads_RestartRequestPreemptsStabilityGate(t *testing.T) {
	env, session, sessionName := newRestartRequestedZombieSession(t)
	env.setSessionMetadata(&session, map[string]string{
		"last_woke_at": env.clk.Now().Add(-10 * time.Second).UTC().Format(time.RFC3339),
	})

	env.reconcile([]beads.Bead{session})

	assertRestartRequestStoppedBeforeAutonomousGate(t, env, session.ID, sessionName)
	got, _ := env.store.Get(session.ID)
	if got.Metadata["last_woke_at"] != "" {
		t.Fatalf("last_woke_at = %q, want restart patch to clear crash-tracker lease", got.Metadata["last_woke_at"])
	}
	if got.Metadata["sleep_reason"] == "rate_limit" {
		t.Fatalf("sleep_reason = %q, want explicit reset to preempt stability gate", got.Metadata["sleep_reason"])
	}
}

func TestReconcileSessionBeads_RestartRequestPreemptsChurnGate(t *testing.T) {
	env, session, sessionName := newRestartRequestedZombieSession(t)
	env.setSessionMetadata(&session, map[string]string{
		"last_woke_at": env.clk.Now().Add(-90 * time.Second).UTC().Format(time.RFC3339),
	})

	env.reconcile([]beads.Bead{session})

	assertRestartRequestStoppedBeforeAutonomousGate(t, env, session.ID, sessionName)
	got, _ := env.store.Get(session.ID)
	if got.Metadata["churn_count"] != "" {
		t.Fatalf("churn_count = %q, want explicit reset to preempt churn gate", got.Metadata["churn_count"])
	}
}

func newRestartRequestedZombieSession(t *testing.T) (*restartRequestTestEnv, beads.Bead, string) {
	t.Helper()
	env := newRestartRequestTestEnv()
	env.cfg = &config.City{
		Workspace:     config.Workspace{Name: "test-city"},
		Agents:        []config.Agent{{Name: "worker", StartCommand: "true", MaxActiveSessions: restartRequestTestIntPtr(1)}},
		NamedSessions: []config.NamedSession{{Template: "worker", Mode: "on_demand"}},
	}
	sessionName := config.NamedSessionRuntimeName(env.cfg.Workspace.Name, env.cfg.Workspace, "worker")
	env.desiredState[sessionName] = TemplateParams{
		Command:      "true",
		SessionName:  sessionName,
		TemplateName: "worker",
		Hints:        agent.StartupHints{ProcessNames: []string{"agent-cli"}},
		ResolvedProvider: &config.ResolvedProvider{
			SessionIDFlag: "--session-id",
		},
	}
	session := env.createSessionBead(sessionName)
	env.setSessionMetadata(&session, map[string]string{
		namedSessionMetadataKey:      "true",
		namedSessionIdentityMetadata: "worker",
		namedSessionModeMetadata:     "on_demand",
		"state":                      "active",
		"restart_requested":          "true",
		"session_key":                "original-key",
		"started_config_hash":        "hash-before-restart",
	})
	if err := env.sp.Start(context.Background(), sessionName, runtime.Config{Command: "true", ProcessNames: []string{"agent-cli"}}); err != nil {
		t.Fatalf("start session: %v", err)
	}
	if err := env.sp.SetMeta(sessionName, "GC_SESSION_ID", session.ID); err != nil {
		t.Fatalf("SetMeta(GC_SESSION_ID): %v", err)
	}
	env.sp.Zombies[sessionName] = true
	return env, session, sessionName
}

func assertRestartRequestStoppedBeforeAutonomousGate(t *testing.T, env *restartRequestTestEnv, sessionID, sessionName string) {
	t.Helper()
	if env.sp.IsRunning(sessionName) {
		t.Fatalf("session %q still running; explicit reset should stop it before autonomous gates", sessionName)
	}
	got, _ := env.store.Get(sessionID)
	if got.Metadata["restart_requested"] != "" {
		t.Fatalf("restart_requested = %q, want cleared after explicit reset patch", got.Metadata["restart_requested"])
	}
	if got.Metadata["session_key"] == "" || got.Metadata["session_key"] == "original-key" {
		t.Fatalf("session_key = %q, want rotated key", got.Metadata["session_key"])
	}
	if got.Metadata["started_config_hash"] != "" {
		t.Fatalf("started_config_hash = %q, want cleared", got.Metadata["started_config_hash"])
	}
	if got.Metadata["continuation_reset_pending"] != "true" {
		t.Fatalf("continuation_reset_pending = %q, want true", got.Metadata["continuation_reset_pending"])
	}
	if got := env.stdout.String(); !strings.Contains(got, "Stopped restart-requested session") {
		t.Fatalf("stdout = %q, want stop diagnostic", got)
	}
}

// TestReconcileSessionBeads_RestartRequestNamedAlwaysWakesSameTick guards the
// fix for gastownhall/gascity#2345. A `mode = "always"` named session whose
// tmux was killed out of band (for example, by `gc handoff --target`) before
// the bead's restart_requested flag was processed must wake on the SAME
// reconciler tick, not on the next patrol interval. Before this fix the
// restart_requested branch unconditionally continued past the wake decision,
// imposing a patrol_interval-sized post-handoff wake delay (and, combined
// with watchdog-driven `gc session reset` calls during the gap, sometimes
// multiple patrol cycles).
func TestReconcileSessionBeads_RestartRequestNamedAlwaysWakesSameTick(t *testing.T) {
	env := newRestartRequestTestEnv()
	env.cfg = &config.City{
		Workspace:     config.Workspace{Name: "test-city"},
		Agents:        []config.Agent{{Name: "worker", StartCommand: "true", MaxActiveSessions: restartRequestTestIntPtr(1)}},
		NamedSessions: []config.NamedSession{{Template: "worker", Mode: "always"}},
	}
	sessionName := config.NamedSessionRuntimeName(env.cfg.Workspace.Name, env.cfg.Workspace, "worker")
	env.desiredState[sessionName] = TemplateParams{
		Command:      "true",
		SessionName:  sessionName,
		TemplateName: "worker",
		ResolvedProvider: &config.ResolvedProvider{
			SessionIDFlag: "--session-id",
		},
	}

	session := env.createSessionBead(sessionName)
	env.setSessionMetadata(&session, map[string]string{
		namedSessionMetadataKey:      "true",
		namedSessionIdentityMetadata: "worker",
		namedSessionModeMetadata:     "always",
		"restart_requested":          "true",
		"session_key":                "original-key",
		"started_config_hash":        "hash-before-restart",
	})

	// Runtime is NOT started — the tmux session was killed externally
	// (e.g., gc handoff --target) before this reconciler tick. The bead's
	// restart_requested flag was set by `gc session reset` afterwards.
	if env.sp.IsRunning(sessionName) {
		t.Fatal("test fixture wrong: session should not be running")
	}

	env.reconcile([]beads.Bead{session})

	// Same-tick wake: the wake decision must have fired and started the
	// runtime on this same reconcile pass. Before the #2345 fix the
	// restart_requested branch continued past the wake loop, so the fake
	// provider would NOT be running here.
	if !env.sp.IsRunning(sessionName) {
		t.Fatalf("session %q did not wake on the same reconciler tick; restart_requested branch skipped the wake decision", sessionName)
	}

	got, _ := env.store.Get(session.ID)
	// The RestartRequestPatch must still run: session_key rotates,
	// restart_requested clears. PreWakePatch (applied by the same-tick wake)
	// subsequently writes last_woke_at and clears continuation_reset_pending,
	// so we assert on the post-wake observable state.
	if got.Metadata["session_key"] == "" || got.Metadata["session_key"] == "original-key" {
		t.Fatalf("session_key = %q, want rotated key", got.Metadata["session_key"])
	}
	if got.Metadata["restart_requested"] != "" {
		t.Fatalf("restart_requested = %q, want cleared after patch applied", got.Metadata["restart_requested"])
	}
	if got.Metadata["last_woke_at"] == "" {
		t.Fatal("last_woke_at = empty, want timestamp from same-tick wake")
	}
}

func restartRequestTestIntPtr(n int) *int { return &n }

func TestReconcileSessionBeads_RestartRequestSkipsCollateralKillForPinnedNamedSession(t *testing.T) {
	env := newRestartRequestTestEnv()
	env.cfg = &config.City{
		Workspace:     config.Workspace{Name: "test-city"},
		Agents:        []config.Agent{{Name: "worker", StartCommand: "true", MaxActiveSessions: restartRequestTestIntPtr(1)}},
		NamedSessions: []config.NamedSession{{Template: "worker", Mode: "always"}},
	}
	sessionName := config.NamedSessionRuntimeName(env.cfg.Workspace.Name, env.cfg.Workspace, "worker")
	env.desiredState[sessionName] = TemplateParams{
		Command:      "true",
		SessionName:  sessionName,
		TemplateName: "worker",
		ResolvedProvider: &config.ResolvedProvider{
			SessionIDFlag: "--session-id",
		},
	}

	session := env.createSessionBead(sessionName)
	env.setSessionMetadata(&session, map[string]string{
		namedSessionMetadataKey:      "true",
		namedSessionIdentityMetadata: "worker",
		namedSessionModeMetadata:     "always",
		"state":                      "active",
		"pin_awake":                  "true",
		"restart_requested":          "true",
		"session_key":                "original-key",
		"started_config_hash":        "hash-before-restart",
	})
	if err := env.sp.Start(context.Background(), sessionName, runtime.Config{Command: "true"}); err != nil {
		t.Fatalf("start session: %v", err)
	}
	if err := env.sp.SetMeta(sessionName, "GC_SESSION_ID", session.ID); err != nil {
		t.Fatalf("SetMeta(GC_SESSION_ID): %v", err)
	}

	env.reconcile([]beads.Bead{session})

	if !env.sp.IsRunning(sessionName) {
		t.Fatalf("pinned named session %q was killed by collateral restart request", sessionName)
	}
	got, err := env.store.Get(session.ID)
	if err != nil {
		t.Fatalf("store.Get(%s): %v", session.ID, err)
	}
	if got.Metadata["restart_requested"] != "" {
		t.Fatalf("restart_requested = %q, want cleared after deferring collateral kill", got.Metadata["restart_requested"])
	}
	if got.Metadata["session_key"] != "original-key" {
		t.Fatalf("session_key = %q, want preserved", got.Metadata["session_key"])
	}
	if got.Metadata["started_config_hash"] != "hash-before-restart" {
		t.Fatalf("started_config_hash = %q, want preserved", got.Metadata["started_config_hash"])
	}
	if got.Metadata["continuation_reset_pending"] != "" {
		t.Fatalf("continuation_reset_pending = %q, want untouched", got.Metadata["continuation_reset_pending"])
	}
	if got := env.stderr.String(); !strings.Contains(got, "skipping abrupt restart-requested kill for pinned named session") {
		t.Fatalf("stderr = %q, want pinned restart deferral diagnostic", got)
	}
}

func TestReconcileSessionBeads_RestartRequestAllowsExplicitResetForPinnedNamedSession(t *testing.T) {
	env := newRestartRequestTestEnv()
	env.cfg = &config.City{
		Workspace:     config.Workspace{Name: "test-city"},
		Agents:        []config.Agent{{Name: "worker", StartCommand: "true", MaxActiveSessions: restartRequestTestIntPtr(1)}},
		NamedSessions: []config.NamedSession{{Template: "worker", Mode: "on_demand"}},
	}
	sessionName := config.NamedSessionRuntimeName(env.cfg.Workspace.Name, env.cfg.Workspace, "worker")
	env.desiredState[sessionName] = TemplateParams{
		Command:      "true",
		SessionName:  sessionName,
		TemplateName: "worker",
		ResolvedProvider: &config.ResolvedProvider{
			SessionIDFlag: "--session-id",
		},
	}

	session := env.createSessionBead(sessionName)
	env.setSessionMetadata(&session, map[string]string{
		namedSessionMetadataKey:      "true",
		namedSessionIdentityMetadata: "worker",
		namedSessionModeMetadata:     "on_demand",
		"state":                      "active",
		"pin_awake":                  "true",
		"restart_requested":          "true",
		"continuation_reset_pending": "true",
		"session_key":                "original-key",
		"started_config_hash":        "hash-before-restart",
	})
	if err := env.sp.Start(context.Background(), sessionName, runtime.Config{Command: "true"}); err != nil {
		t.Fatalf("start session: %v", err)
	}
	if err := env.sp.SetMeta(sessionName, "GC_SESSION_ID", session.ID); err != nil {
		t.Fatalf("SetMeta(GC_SESSION_ID): %v", err)
	}
	// An unproven release keeps the start on the next pass, so this pass shows
	// what the restart request alone recorded.
	env.provider = listErrorProvider{Fake: env.sp, err: errors.New("listing unavailable")}

	env.reconcile([]beads.Bead{session})

	if env.sp.IsRunning(sessionName) {
		t.Fatalf("explicit reset should still stop pinned named session %q", sessionName)
	}
	got, err := env.store.Get(session.ID)
	if err != nil {
		t.Fatalf("store.Get(%s): %v", session.ID, err)
	}
	if got.Metadata["restart_requested"] != "" {
		t.Fatalf("restart_requested = %q, want cleared after explicit reset", got.Metadata["restart_requested"])
	}
	if got.Metadata["session_key"] == "" || got.Metadata["session_key"] == "original-key" {
		t.Fatalf("session_key = %q, want rotated after explicit reset", got.Metadata["session_key"])
	}
	if got.Metadata["continuation_reset_pending"] != "true" {
		t.Fatalf("continuation_reset_pending = %q, want true until next start", got.Metadata["continuation_reset_pending"])
	}
}

// TestDoHandoff_PinnedAlwaysSessionPersistsResetAndReconcilerStopsSession
// covers Fix 1 end-to-end: doHandoffWithOutcome on a pinned always-mode
// session with a working persistRestart must land continuation_reset_pending
// on the session bead, and that persisted state must be exactly what lets the
// reconciler's explicit-reset escape hatch actually stop the pinned session
// on its next pass (mirrors
// TestReconcileSessionBeads_RestartRequestAllowsExplicitResetForPinnedNamedSession,
// but drives the persisted state through the CLI instead of setting it
// directly).
func TestDoHandoff_PinnedAlwaysSessionPersistsResetAndReconcilerStopsSession(t *testing.T) {
	env := newRestartRequestTestEnv()
	env.cfg = &config.City{
		Workspace:     config.Workspace{Name: "test-city"},
		Agents:        []config.Agent{{Name: "mayor", StartCommand: "true", MaxActiveSessions: restartRequestTestIntPtr(1)}},
		NamedSessions: []config.NamedSession{{Template: "mayor", Mode: "always"}},
	}
	sessionName := config.NamedSessionRuntimeName(env.cfg.Workspace.Name, env.cfg.Workspace, "mayor")
	env.desiredState[sessionName] = TemplateParams{
		Command:      "true",
		SessionName:  sessionName,
		TemplateName: "mayor",
		ResolvedProvider: &config.ResolvedProvider{
			SessionIDFlag: "--session-id",
		},
	}

	session := env.createSessionBead(sessionName)
	env.setSessionMetadata(&session, map[string]string{
		namedSessionMetadataKey:      "true",
		namedSessionIdentityMetadata: "mayor",
		namedSessionModeMetadata:     "always",
		"state":                      "active",
		"pin_awake":                  "true",
	})
	if err := env.sp.Start(context.Background(), sessionName, runtime.Config{Command: "true"}); err != nil {
		t.Fatalf("start session: %v", err)
	}
	if err := env.sp.SetMeta(sessionName, "GC_SESSION_ID", session.ID); err != nil {
		t.Fatalf("SetMeta(GC_SESSION_ID): %v", err)
	}

	dops := newDrainOps(env.sp)
	persistCalled := false
	persistRestart := func() error {
		persistCalled = true
		// Stands in for Manager.RequestFreshRestart (out of scope here):
		// what doHandoffWithOutcome actually depends on is that a working
		// persistRestart lands continuation_reset_pending on the bead.
		return env.store.SetMetadata(session.ID, "continuation_reset_pending", "true")
	}

	var stdout, stderr bytes.Buffer
	outcome := doHandoffWithOutcome(env.store, env.store, env.rec, dops, persistRestart,
		sessionName, sessionName, []string{"HANDOFF: context full"}, &stdout, &stderr)
	if outcome.code != 0 {
		t.Fatalf("code = %d, want 0; stderr: %s", outcome.code, stderr.String())
	}
	if !outcome.restartRequested {
		t.Fatal("restartRequested = false, want true for pinned always-mode session with working persistRestart")
	}
	if !persistCalled {
		t.Fatal("persistRestart was not called for pinned always-mode session")
	}
	if !strings.Contains(stdout.String(), "requesting restart") {
		t.Errorf("stdout = %q, want restart-requested confirmation", stdout.String())
	}

	got, err := env.store.Get(session.ID)
	if err != nil {
		t.Fatalf("store.Get(%s): %v", session.ID, err)
	}
	if got.Metadata["continuation_reset_pending"] != "true" {
		t.Fatalf("continuation_reset_pending = %q, want true after successful pinned handoff", got.Metadata["continuation_reset_pending"])
	}

	// The reconciler is the end-to-end oracle: with continuation_reset_pending
	// now landed, its explicit-reset escape hatch must actually stop the
	// pinned session on the next reconcile pass, and start it again there.
	env.sp.Calls = nil
	env.reconcileWithPoolDesiredAndDrainOps([]beads.Bead{got}, map[string]int{"mayor": 1}, dops)
	if methods, _ := restartCalls(env.sp, sessionName); !slices.Equal(methods, []string{"Stop", "Start"}) {
		t.Fatalf("calls for pinned session %q = %v, want the persisted restart to let the reconciler stop it and start it again", sessionName, methods)
	}
}

// newHandoffScenario is a healthy live session right after gc handoff: the
// runtime flag and the bead flag both ask for a restart. An always-mode named
// session is a seat; without a named-session entry it is a pool lane holding
// the bead it works on.
func newHandoffScenario(t *testing.T, named bool, extra map[string]string) (*restartRequestTestEnv, beads.Bead, string) {
	t.Helper()
	env := newRestartRequestTestEnv()
	env.cfg = &config.City{
		Workspace: config.Workspace{Name: "test-city"},
		Agents:    []config.Agent{{Name: "worker", StartCommand: "true", MaxActiveSessions: restartRequestTestIntPtr(1)}},
	}
	sessionName := "worker-lane-1"
	metadata := make(map[string]string)
	if named {
		env.cfg.NamedSessions = []config.NamedSession{{Template: "worker", Mode: "always"}}
		sessionName = config.NamedSessionRuntimeName(env.cfg.Workspace.Name, env.cfg.Workspace, "worker")
		metadata[namedSessionMetadataKey] = "true"
		metadata[namedSessionIdentityMetadata] = "worker"
		metadata[namedSessionModeMetadata] = "always"
	}
	for key, value := range extra {
		metadata[key] = value
	}
	session := env.addHandoffSession(t, sessionName, metadata)
	if !named {
		env.claimWork(t, session)
	}
	env.sp.Calls = nil
	return env, session, sessionName
}

// newHandoffLanes is newHandoffScenario with count pool lanes, all of which may
// start in one pass.
func newHandoffLanes(t *testing.T, count int) (*restartRequestTestEnv, []beads.Bead) {
	t.Helper()
	env, first, _ := newHandoffScenario(t, false, nil)
	env.cfg.Agents[0].MaxActiveSessions = restartRequestTestIntPtr(count)
	env.cfg.Daemon.MaxWakesPerTick = restartRequestTestIntPtr(count)
	lanes := []beads.Bead{first}
	for i := 2; i <= count; i++ {
		lane := env.addHandoffSession(t, fmt.Sprintf("worker-lane-%d", i), nil)
		env.claimWork(t, lane)
		lanes = append(lanes, lane)
	}
	env.sp.Calls = nil
	return env, lanes
}

// addHandoffSession adds a live session of the worker template that has asked
// for a restart by both flags.
func (e *restartRequestTestEnv) addHandoffSession(t *testing.T, sessionName string, extra map[string]string) beads.Bead {
	t.Helper()
	metadata := map[string]string{
		"state":               "active",
		"restart_requested":   "true",
		"session_key":         "original-key",
		"started_config_hash": "hash-before-restart",
	}
	for key, value := range extra {
		metadata[key] = value
	}
	e.desiredState[sessionName] = TemplateParams{
		Command:      "true",
		SessionName:  sessionName,
		TemplateName: "worker",
		ResolvedProvider: &config.ResolvedProvider{
			SessionIDFlag: "--session-id",
		},
	}
	session := e.createSessionBead(sessionName)
	e.setSessionMetadata(&session, metadata)
	if err := e.sp.Start(context.Background(), sessionName, runtime.Config{Command: "true"}); err != nil {
		t.Fatalf("start session: %v", err)
	}
	for key, value := range map[string]string{"GC_SESSION_ID": session.ID, "GC_RESTART_REQUESTED": "1"} {
		if err := e.sp.SetMeta(sessionName, key, value); err != nil {
			t.Fatalf("SetMeta(%s): %v", key, err)
		}
	}
	return session
}

// claimWork gives session a bead it works on.
func (e *restartRequestTestEnv) claimWork(t *testing.T, session beads.Bead) {
	t.Helper()
	work, err := e.store.Create(beads.Bead{Title: "claimed work", Type: "task", Status: "in_progress", Assignee: session.ID})
	if err != nil {
		t.Fatalf("creating claimed work: %v", err)
	}
	work.Status, work.Assignee = "in_progress", session.ID
	e.assignedWork = append(e.assignedWork, work)
}

// reconcileHandoff runs one pass over sessions with the runtime-flag drain ops
// gc handoff uses, with the pool wanting a worker for each.
func (e *restartRequestTestEnv) reconcileHandoff(sessions ...beads.Bead) {
	e.reconcileWithPoolDesiredAndDrainOps(sessions, map[string]int{"worker": len(sessions)}, newDrainOps(e.sp))
}

// restartCalls returns the methods of the recorded Stop and Start calls for
// name, in order, and the command of the last Start.
func restartCalls(sp *runtime.Fake, name string) (methods []string, startCommand string) {
	for _, c := range sp.SnapshotCalls() {
		if c.Name != name || (c.Method != "Stop" && c.Method != "Start") {
			continue
		}
		methods = append(methods, c.Method)
		if c.Method == "Start" {
			startCommand = c.Config.Command
		}
	}
	return methods, startCommand
}

// TestReconcileSessionBeads_RestartRequestLiveKillRestartsSamePass: the pass
// that stops a session for its handoff also starts it again. A pass over a
// large city takes minutes, so leaving the start to the next one leaves a
// healthy seat or lane down for that long.
func TestReconcileSessionBeads_RestartRequestLiveKillRestartsSamePass(t *testing.T) {
	for _, tc := range []struct {
		name  string
		named bool
		idle  bool // the lane has finished its bead and holds no other
		extra map[string]string
	}{
		{name: "always seat", named: true},
		{name: "pinned always seat", named: true, extra: map[string]string{
			"pin_awake":                  "true",
			"continuation_reset_pending": "true",
		}},
		{name: "pool lane"},
		// An earlier sleep leaves slept_at behind. Without a wake in this pass
		// the stopped lane would look like a finished one and be closed.
		{name: "pool lane between beads", idle: true, extra: map[string]string{
			"pool_slot": "1",
			"slept_at":  "2026-03-08T11:00:00Z",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, session, sessionName := newHandoffScenario(t, tc.named, tc.extra)
			if tc.idle {
				if err := env.store.Close(env.assignedWork[0].ID); err != nil {
					t.Fatalf("closing the lane's bead: %v", err)
				}
				env.assignedWork = nil
			}

			env.reconcileHandoff(session)

			methods, startCommand := restartCalls(env.sp, sessionName)
			if !slices.Equal(methods, []string{"Stop", "Start"}) {
				t.Fatalf("calls for %q = %v, want a Stop followed by a Start in one pass; stderr: %s", sessionName, methods, env.stderr.String())
			}
			if strings.Contains(startCommand, "original-key") {
				t.Errorf("Start command %q carries the pre-handoff session key", startCommand)
			}
			got, err := env.store.Get(session.ID)
			if err != nil {
				t.Fatalf("store.Get(%s): %v", session.ID, err)
			}
			if got.Status == "closed" {
				t.Errorf("session bead closed by its own handoff")
			}
			if got.Metadata["restart_requested"] != "" {
				t.Errorf("restart_requested = %q, want consumed", got.Metadata["restart_requested"])
			}
			if got.Metadata["continuation_reset_pending"] != "" {
				t.Errorf("continuation_reset_pending = %q, want cleared by the same-pass start", got.Metadata["continuation_reset_pending"])
			}
			if got.Metadata["last_woke_at"] == "" {
				t.Errorf("last_woke_at empty (state=%q), want the same-pass wake recorded", got.Metadata["state"])
			}
			if key := got.Metadata["session_key"]; key == "" || key == "original-key" {
				t.Errorf("session_key = %q, want rotated", key)
			}
		})
	}
}

// TestReconcileSessionBeads_RestartRequestSamePassStartPassesClearedBreaker: a
// handoff is an explicit restart, so a breaker left open by earlier restarts
// does not hold back the start in the same pass.
func TestReconcileSessionBeads_RestartRequestSamePassStartPassesClearedBreaker(t *testing.T) {
	env, session, sessionName := newHandoffScenario(t, true, nil)
	env.cfg.Daemon = config.DaemonConfig{
		SessionCircuitBreaker:            true,
		SessionCircuitBreakerMaxRestarts: restartRequestTestIntPtr(3),
		SessionCircuitBreakerWindow:      "30m",
	}
	const identity = "worker"
	cb := breakerAt(30*time.Minute, 3)
	now := env.clk.Now().UTC()
	for i := range 4 {
		cb.RecordRestart(identity, now.Add(time.Duration(i)*time.Second))
	}
	if !cb.IsOpen(identity, now.Add(time.Minute)) {
		t.Fatalf("precondition: breaker should be open for %q", identity)
	}
	defer setSessionCircuitBreakerForTest(cb)()

	env.reconcileHandoff(session)

	if methods, _ := restartCalls(env.sp, sessionName); !slices.Equal(methods, []string{"Stop", "Start"}) {
		t.Fatalf("calls for %q = %v, want a Stop followed by a Start; stderr: %s", sessionName, methods, env.stderr.String())
	}
	if cb.IsOpen(identity, now.Add(time.Minute)) {
		t.Errorf("breaker still open for %q after the handoff", identity)
	}
}

// listErrorProvider is a backend whose session listing fails.
type listErrorProvider struct {
	*runtime.Fake
	err error
}

func (p listErrorProvider) ListRunning(string) ([]string, error) { return nil, p.err }

// TestReconcileSessionBeads_RestartRequestLiveKillYieldsWhenReleaseUnproven
// holds the start back while the stopped runtime's name is not proven released:
// a start that finds the name adopts the old runtime and drops the reset. The
// handoff stays recorded, stderr says why the start waits, and the next pass is
// requested at once.
func TestReconcileSessionBeads_RestartRequestLiveKillYieldsWhenReleaseUnproven(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prepare func(env *restartRequestTestEnv, sessionName string)
	}{
		{"name still held", func(env *restartRequestTestEnv, sessionName string) {
			env.sp.StopLeavesRunning[sessionName] = true
		}},
		{"listing fails", func(env *restartRequestTestEnv, _ string) {
			env.provider = listErrorProvider{Fake: env.sp, err: errors.New("listing unavailable")}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, session, sessionName := newHandoffScenario(t, true, nil)
			tc.prepare(env, sessionName)
			followUps := 0
			env.startOptions = append(env.startOptions, withAsyncStartFollowUp(func() { followUps++ }))

			env.reconcileHandoff(session)

			if methods, _ := restartCalls(env.sp, sessionName); !slices.Equal(methods, []string{"Stop"}) {
				t.Fatalf("calls for %q = %v, want only the Stop", sessionName, methods)
			}
			got, err := env.store.Get(session.ID)
			if err != nil {
				t.Fatalf("store.Get(%s): %v", session.ID, err)
			}
			if got.Metadata["restart_requested"] != "" {
				t.Errorf("restart_requested = %q, want consumed", got.Metadata["restart_requested"])
			}
			if got.Metadata["state"] != "active" {
				t.Errorf("state = %q, want it left alone while the runtime may still be there", got.Metadata["state"])
			}
			if got.Metadata["continuation_reset_pending"] != "true" {
				t.Errorf("continuation_reset_pending = %q, want true for the next pass", got.Metadata["continuation_reset_pending"])
			}
			if key := got.Metadata["session_key"]; key == "" || key == "original-key" {
				t.Errorf("session_key = %q, want rotated", key)
			}
			if stderr := env.stderr.String(); !strings.Contains(stderr, sessionName) || !strings.Contains(stderr, "its start waits for a later pass") {
				t.Errorf("stderr = %q, want it to name %q and say its start waits", stderr, sessionName)
			}
			if followUps != 1 {
				t.Errorf("next pass requested %d times, want 1", followUps)
			}
		})
	}
}

// TestReconcileSessionBeads_RestartRequestHoldsStartBackDuringDrain: the end of
// the pass completes a tracked drain whose runtime is gone, which would put a
// session just started back to sleep. Its start waits, as it did before.
func TestReconcileSessionBeads_RestartRequestHoldsStartBackDuringDrain(t *testing.T) {
	env, session, sessionName := newHandoffScenario(t, true, nil)
	env.dt.set(session.ID, &drainState{
		startedAt:  env.clk.Now(),
		deadline:   env.clk.Now().Add(time.Hour),
		reason:     "config-drift",
		generation: 1,
	})
	followUps := 0
	env.startOptions = append(env.startOptions, withAsyncStartFollowUp(func() { followUps++ }))

	env.reconcileHandoff(session)

	if methods, _ := restartCalls(env.sp, sessionName); !slices.Equal(methods, []string{"Stop"}) {
		t.Fatalf("calls for %q = %v, want only the Stop while it drains", sessionName, methods)
	}
	if followUps != 1 {
		t.Errorf("next pass requested %d times, want 1", followUps)
	}

	stopped, err := env.store.Get(session.ID)
	if err != nil {
		t.Fatalf("store.Get(%s): %v", session.ID, err)
	}
	env.reconcileHandoff(stopped)

	if methods, _ := restartCalls(env.sp, sessionName); !slices.Equal(methods, []string{"Stop", "Start"}) {
		t.Fatalf("calls for %q = %v after the next pass, want one Start", sessionName, methods)
	}
}

// metadataWriteRecorder records the metadata values written to one bead, by key
// and in order: a store that writes key by key runs one command for each.
type metadataWriteRecorder struct {
	beads.Store
	beadID string
	mu     sync.Mutex
	writes map[string][]string
}

func (s *metadataWriteRecorder) record(id string, kvs map[string]string) {
	if id != s.beadID {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, value := range kvs {
		s.writes[key] = append(s.writes[key], value)
	}
}

func (s *metadataWriteRecorder) SetMetadata(id, key, value string) error {
	s.record(id, map[string]string{key: value})
	return s.Store.SetMetadata(id, key, value)
}

func (s *metadataWriteRecorder) SetMetadataBatch(id string, kvs map[string]string) error {
	s.record(id, kvs)
	return s.Store.SetMetadataBatch(id, kvs)
}

func (s *metadataWriteRecorder) Update(id string, opts beads.UpdateOpts) error {
	s.record(id, opts.Metadata)
	return s.Store.Update(id, opts)
}

// TestReconcileSessionBeads_RestartRequestStoresResetMarkerOnce: the handoff
// batch stores the reset marker, so recording the stop does not store it again.
// The start then clears it.
func TestReconcileSessionBeads_RestartRequestStoresResetMarkerOnce(t *testing.T) {
	for _, tc := range []struct {
		name  string
		named bool
	}{
		{name: "always seat", named: true},
		{name: "pool lane"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, session, sessionName := newHandoffScenario(t, tc.named, nil)
			store := &metadataWriteRecorder{Store: env.store, beadID: session.ID, writes: make(map[string][]string)}
			env.store = store
			want := []string{env.clk.Now().UTC().Format(time.RFC3339), ""}

			env.reconcileHandoff(session)

			if methods, _ := restartCalls(env.sp, sessionName); !slices.Equal(methods, []string{"Stop", "Start"}) {
				t.Fatalf("calls for %q = %v, want a Stop followed by a Start; stderr: %s", sessionName, methods, env.stderr.String())
			}
			total := 0
			for _, values := range store.writes {
				total += len(values)
			}
			if got := store.writes[sessionpkg.ResetCommittedAtKey]; !slices.Equal(got, want) {
				t.Errorf("one restart wrote %s as %q, want %q (%d writes in all)", sessionpkg.ResetCommittedAtKey, got, want, total)
			}
		})
	}
}

// TestReconcileSessionBeads_RestartRequestOfOnlySessionBehindAutoProvider:
// stopping the only session on a tmux server takes the server down. Behind the
// auto provider too, that session starts again in the pass that stopped it.
func TestReconcileSessionBeads_RestartRequestOfOnlySessionBehindAutoProvider(t *testing.T) {
	env, session, sessionName := newHandoffScenario(t, true, nil)
	tmux := listingProvider{Fake: env.sp, list: func(prefix string) ([]string, error) {
		names, err := env.sp.ListRunning(prefix)
		if err == nil && len(names) == 0 {
			err = &runtime.PartialListError{Err: errors.New("no tmux server running"), ServerAbsent: true}
		}
		return names, err
	}}
	env.provider = sessionauto.New(tmux, runtime.NewFake())

	env.reconcileHandoff(session)

	if methods, _ := restartCalls(env.sp, sessionName); !slices.Equal(methods, []string{"Stop", "Start"}) {
		t.Fatalf("calls for %q = %v, want a Stop followed by a Start in one pass; stderr: %s", sessionName, methods, env.stderr.String())
	}
}

// TestReconcileSessionBeads_RestartRequestListingHangsOncePerPass: the sessions
// a pass stops are checked one after the other, on the loop that does all of the
// controller's work. A backend that never answers costs the pass one
// restartReleaseReadTimeout however many sessions stopped; the rest wait for a
// later pass unlisted. A backend that answers is still asked for each name after
// that name's own stop.
func TestReconcileSessionBeads_RestartRequestListingHangsOncePerPass(t *testing.T) {
	for _, tc := range []struct {
		sessions     int
		hangs        bool
		wantListings int32
		wantWait     time.Duration
	}{
		{sessions: 1, wantListings: 1},
		{sessions: 5, wantListings: 5},
		{sessions: 10, wantListings: 10},
		{sessions: 1, hangs: true, wantListings: 1, wantWait: restartReleaseReadTimeout},
		{sessions: 5, hangs: true, wantListings: 1, wantWait: restartReleaseReadTimeout},
		{sessions: 10, hangs: true, wantListings: 1, wantWait: restartReleaseReadTimeout},
	} {
		t.Run(fmt.Sprintf("sessions=%d,hangs=%t", tc.sessions, tc.hangs), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				env, lanes := newHandoffLanes(t, tc.sessions)
				hung := make(chan struct{})
				defer close(hung)
				var listings atomic.Int32
				env.provider = listingProvider{Fake: env.sp, list: func(name string) ([]string, error) {
					listings.Add(1)
					if methods, _ := restartCalls(env.sp, name); !slices.Equal(methods, []string{"Stop"}) {
						t.Errorf("listed %q after its calls %v, want right after its Stop", name, methods)
					}
					if tc.hangs {
						<-hung
					}
					return env.sp.ListRunning(name)
				}}
				followUps := 0
				env.startOptions = append(env.startOptions, withAsyncStartFollowUp(func() { followUps++ }))

				began := time.Now()
				env.reconcileHandoff(lanes...)
				waited := time.Since(began)

				if got := listings.Load(); got != tc.wantListings || waited != tc.wantWait {
					t.Errorf("%d stopped sessions cost the pass %d listings and %s, want %d and %s", tc.sessions, got, waited, tc.wantListings, tc.wantWait)
				}
				wantCalls, wantFollowUps := []string{"Stop", "Start"}, 0
				if tc.hangs {
					wantCalls, wantFollowUps = []string{"Stop"}, tc.sessions
				}
				for _, lane := range lanes {
					name := lane.Metadata["session_name"]
					if methods, _ := restartCalls(env.sp, name); !slices.Equal(methods, wantCalls) {
						t.Errorf("calls for %q = %v, want %v", name, methods, wantCalls)
					}
				}
				if followUps != wantFollowUps {
					t.Errorf("next pass requested %d times, want %d", followUps, wantFollowUps)
				}
			})
		})
	}
}

// TestReconcileSessionBeads_RestartRequestFailedListingIsNoHang: a listing that
// fails at once costs the pass no wait, even when the backend calls its failure
// a deadline. The next session the pass stops is still listed, and starts.
func TestReconcileSessionBeads_RestartRequestFailedListingIsNoHang(t *testing.T) {
	env, lanes := newHandoffLanes(t, 2)
	var listed []string
	env.provider = listingProvider{Fake: env.sp, list: func(name string) ([]string, error) {
		listed = append(listed, name)
		if len(listed) == 1 {
			return nil, fmt.Errorf("backend gave up: %w", context.DeadlineExceeded)
		}
		return env.sp.ListRunning(name)
	}}

	env.reconcileHandoff(lanes...)

	if len(listed) != 2 {
		t.Fatalf("listed %q, want both stopped sessions listed; stderr: %s", listed, env.stderr.String())
	}
	for i, want := range [][]string{{"Stop"}, {"Stop", "Start"}} {
		if methods, _ := restartCalls(env.sp, listed[i]); !slices.Equal(methods, want) {
			t.Errorf("calls for %q = %v, want %v", listed[i], methods, want)
		}
	}
}
