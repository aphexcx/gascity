package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/runtime"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
)

// TestResetConfiguredNamedSessionForConfigDrift_PreservesSessionKeyOnContinuationReset
// is the fast regression discriminator for the alive-restart resume-continuity
// contract. When the existing session_key and started_config_hash are both
// non-empty AND the reset transitions back into creating, the reset MUST
// preserve session_key (no fresh UUID) and MUST NOT clear started_config_hash.
// The fast assertion exercises the real prep + Start call via
// prepareStartCandidateForCity + startPreparedStartCandidate, so
// runtime.Fake.Calls records the actual `--resume <prior-session-key>`
// command without paying the staleKeyDetectDelay sleep that
// executePlannedStarts adds for the full runPreparedStartCandidate path.
// Without the fix, this test produces `--session-id <new-uuid>` and goes RED.
//
// Forensic source: pipex-city pc-5pp mayor session, 2026-05-13T16:23:25Z, where
// continuation_reset_pending fired with a 37-hour-old session_key=00a33290…
// and the reset rotated it to 3445a81d… while clearing started_config_hash —
// forcing the wake exec to use --session-id instead of --resume.
func TestResetConfiguredNamedSessionForConfigDrift_PreservesSessionKeyOnContinuationReset(t *testing.T) {
	env := newReconcilerTestEnv()
	session := env.createSessionBead("mayor", "mayor")

	const (
		priorSessionKey        = "00a33290-c714-48e4-8a06-12aad53d3ffd"
		priorStartedConfigHash = "5f9030d4d45048d150487fedef0be003d58f374e2d70f1cb4986f4a50f6e69e4"
	)
	env.setSessionMetadata(&session, map[string]string{
		"session_key":         priorSessionKey,
		"started_config_hash": priorStartedConfigHash,
		"resume_flag":         "--resume",
		"resume_style":        "flag",
	})

	tp := driftResumeSessionIDCapableTemplateParams()
	resetConfiguredNamedSessionForConfigDriftInfo(env.sessionInfo(session.ID), tp, env.store, env.sp, "mayor", false, "creating", time.Now().UTC(), &env.stderr)

	got, err := env.store.Get(session.ID)
	if err != nil {
		t.Fatalf("get after reset: %v", err)
	}
	if got.Metadata["session_key"] != priorSessionKey {
		t.Errorf("session_key = %q, want preserved %q", got.Metadata["session_key"], priorSessionKey)
	}
	if got.Metadata["started_config_hash"] != priorStartedConfigHash {
		t.Errorf("started_config_hash = %q, want preserved %q (forces --resume not --session-id)",
			got.Metadata["started_config_hash"], priorStartedConfigHash)
	}

	cfg := &config.City{Agents: []config.Agent{{Name: "mayor"}}}
	clk := &clock.Fake{Time: time.Date(2026, 5, 13, 16, 23, 30, 0, time.UTC)}

	prepared, err := prepareStartCandidateForCity(
		startCandidate{info: env.sessionInfo(got.ID), tp: tp, order: 0},
		"", "", cfg, env.sp, env.store, clk, io.Discard, nil,
	)
	if err != nil {
		t.Fatalf("prepareStartCandidateForCity: %v", err)
	}

	if _, err := startPreparedStartCandidate(
		context.Background(),
		prepared,
		"",
		env.store,
		env.sp,
		cfg,
		nil,
		immediateSessionStaleKeyDetectionWaiter,
		nil,
	); err != nil {
		t.Fatalf("startPreparedStartCandidate: %v", err)
	}

	var startCfg *runtime.Config
	for _, call := range env.sp.Calls {
		if call.Method == "Start" && call.Name == "mayor" {
			cfgCopy := call.Config
			startCfg = &cfgCopy
			break
		}
	}
	if startCfg == nil {
		t.Fatalf("expected Start call for mayor, calls=%#v", env.sp.Calls)
	}

	wantArg := "--resume " + priorSessionKey
	if !strings.Contains(startCfg.Command, wantArg) {
		t.Fatalf("Start command = %q, want substring %q", startCfg.Command, wantArg)
	}
	if strings.Contains(startCfg.Command, "--session-id") {
		t.Fatalf("Start command = %q, must NOT contain --session-id when resuming a healthy session_key", startCfg.Command)
	}

	// Cross-check the same decision via the resolveSessionCommand helper
	// to catch future drift between the prep path and the resolve helper.
	firstStart := got.Metadata["started_config_hash"] == ""
	rp := &config.ResolvedProvider{ResumeFlag: "--resume", ResumeStyle: "flag", SessionIDFlag: "--session-id"}
	cmd := resolveSessionCommand("claude --dangerously-skip-permissions", got.Metadata["session_key"], "", rp, firstStart, false)
	if !strings.Contains(cmd, wantArg) {
		t.Fatalf("resolveSessionCommand = %q, want substring %q", cmd, wantArg)
	}
}

func TestReconcileSessionBeads_PreservesSessionKeyWhenNamedRestartDeferred(t *testing.T) {
	env := newReconcilerTestEnv()
	env.cfg = &config.City{
		Workspace: config.Workspace{Name: "test-city"},
		Providers: map[string]config.ProviderSpec{
			"resume-provider": {
				Command:       "true",
				PromptMode:    "none",
				ResumeFlag:    "--resume",
				ResumeStyle:   "flag",
				SessionIDFlag: "--session-id",
			},
		},
		Agents: []config.Agent{
			{Name: "worker", Provider: "resume-provider", DependsOn: []string{"db"}},
			{Name: "db"},
		},
		NamedSessions: []config.NamedSession{{Template: "worker", Mode: "always"}},
	}
	sessionName := config.NamedSessionRuntimeName(env.cfg.Workspace.Name, env.cfg.Workspace, "worker")
	tp := TemplateParams{
		Command:                 "true",
		SessionName:             sessionName,
		TemplateName:            "worker",
		InstanceName:            "worker",
		Alias:                   "worker",
		ConfiguredNamedIdentity: "worker",
		ConfiguredNamedMode:     "always",
		ResolvedProvider: &config.ResolvedProvider{
			Name:          "resume-provider",
			Command:       "true",
			PromptMode:    "none",
			ResumeFlag:    "--resume",
			ResumeStyle:   "flag",
			SessionIDFlag: "--session-id",
		},
	}
	env.desiredState[sessionName] = tp

	const priorSessionKey = "00a33290-c714-48e4-8a06-12aad53d3ffd"
	oldRuntime := runtime.Config{Command: "old-cmd"}
	priorStartedConfigHash := runtime.CoreFingerprint(oldRuntime)
	if currentHash := runtime.CoreFingerprint(templateParamsToConfig(tp)); priorStartedConfigHash == currentHash {
		t.Fatalf("test setup error: stored hash %q should differ from current %q", priorStartedConfigHash, currentHash)
	}
	if err := env.sp.Start(context.Background(), sessionName, oldRuntime); err != nil {
		t.Fatalf("Start(old runtime): %v", err)
	}
	session := env.createSessionBead(sessionName, "worker")
	env.markSessionActive(&session)
	env.setSessionMetadata(&session, map[string]string{
		namedSessionMetadataKey:      "true",
		namedSessionIdentityMetadata: "worker",
		namedSessionModeMetadata:     "always",
		"session_key":                priorSessionKey,
		"started_config_hash":        priorStartedConfigHash,
		"started_live_hash":          runtime.LiveFingerprint(oldRuntime),
	})

	woken := env.reconcile([]beads.Bead{session})
	if woken != 0 {
		t.Fatalf("first reconcile woken = %d, want 0 while dependency is down", woken)
	}
	deferred, err := env.store.Get(session.ID)
	if err != nil {
		t.Fatalf("get deferred restart: %v", err)
	}
	if env.sp.IsRunning(sessionName) {
		t.Fatalf("%s should have been stopped for in-place config-drift restart", sessionName)
	}
	if got := deferred.Metadata["state"]; got != string(sessionpkg.StateStartPending) {
		t.Fatalf("state after deferred restart = %q, want start-pending", got)
	}
	if got := deferred.Metadata["pending_create_claim"]; got != "true" {
		t.Fatalf("pending_create_claim after deferred restart = %q, want true", got)
	}
	if _, ok := parseRFC3339Metadata(deferred.Metadata["pending_create_started_at"]); !ok {
		t.Fatalf("pending_create_started_at after deferred restart = %q, want valid timestamp",
			deferred.Metadata["pending_create_started_at"])
	}
	if got := deferred.Metadata["session_key"]; got != priorSessionKey {
		t.Fatalf("session_key after deferred restart = %q, want preserved %q", got, priorSessionKey)
	}
	if got := deferred.Metadata["started_config_hash"]; got != priorStartedConfigHash {
		t.Fatalf("started_config_hash after deferred restart = %q, want preserved %q", got, priorStartedConfigHash)
	}

	if err := env.sp.Start(context.Background(), "db", runtime.Config{Command: "db"}); err != nil {
		t.Fatalf("Start(db): %v", err)
	}
	woken = env.reconcile([]beads.Bead{deferred})
	if woken != 1 {
		t.Fatalf("second reconcile woken = %d, want 1 after dependency recovers; stderr=%s", woken, env.stderr.String())
	}

	var startCfg *runtime.Config
	for i := range env.sp.Calls {
		call := env.sp.Calls[i]
		if call.Method == "Start" && call.Name == sessionName {
			cfgCopy := call.Config
			startCfg = &cfgCopy
		}
	}
	if startCfg == nil {
		t.Fatalf("expected resumed Start call for %s, calls=%#v", sessionName, env.sp.Calls)
	}
	wantArg := "--resume " + priorSessionKey
	if !strings.Contains(startCfg.Command, wantArg) {
		t.Fatalf("Start command = %q, want substring %q", startCfg.Command, wantArg)
	}
	if strings.Contains(startCfg.Command, "--session-id") {
		t.Fatalf("Start command = %q, must NOT contain --session-id after deferred restart", startCfg.Command)
	}
}

// TestResetConfiguredNamedSessionForConfigDrift_PreservesSessionKeyEndToEnd
// runs the full executePlannedStarts pipeline, so the assertion is on the
// actually-started runtime command rather than only the prepared command.
// Deterministic inner and outer lifecycle signals keep the fake-runtime path
// in the fast suite without weakening either liveness probe.
func TestResetConfiguredNamedSessionForConfigDrift_PreservesSessionKeyEndToEnd(t *testing.T) {
	env := newReconcilerTestEnv()
	session := env.createSessionBead("mayor", "mayor")

	const (
		priorSessionKey        = "00a33290-c714-48e4-8a06-12aad53d3ffd"
		priorStartedConfigHash = "5f9030d4d45048d150487fedef0be003d58f374e2d70f1cb4986f4a50f6e69e4"
	)
	env.setSessionMetadata(&session, map[string]string{
		"session_key":         priorSessionKey,
		"started_config_hash": priorStartedConfigHash,
		"resume_flag":         "--resume",
		"resume_style":        "flag",
	})

	tp := driftResumeSessionIDCapableTemplateParams()
	resetConfiguredNamedSessionForConfigDriftInfo(env.sessionInfo(session.ID), tp, env.store, env.sp, "mayor", false, "creating", time.Now().UTC(), &env.stderr)

	got, err := env.store.Get(session.ID)
	if err != nil {
		t.Fatalf("get after reset: %v", err)
	}

	cfg := &config.City{Agents: []config.Agent{{Name: "mayor"}}}
	clk := &clock.Fake{Time: time.Date(2026, 5, 13, 16, 23, 30, 0, time.UTC)}

	woken := executePlannedStarts(
		context.Background(),
		[]startCandidate{{info: env.sessionInfo(got.ID), tp: tp, order: 0}},
		cfg,
		map[string]TemplateParams{"mayor": tp},
		env.sp,
		env.store,
		"test-city",
		clk,
		events.Discard,
		10*time.Second,
		&env.stdout,
		&env.stderr,
		withStartStabilityWaiter(immediateStartStabilityWaiter),
		withSessionStaleKeyDetectionWaiter(immediateSessionStaleKeyDetectionWaiter),
	)
	if woken != 1 {
		t.Fatalf("woken = %d, want 1", woken)
	}

	var startCfg *runtime.Config
	for _, call := range env.sp.Calls {
		if call.Method == "Start" && call.Name == "mayor" {
			cfgCopy := call.Config
			startCfg = &cfgCopy
			break
		}
	}
	if startCfg == nil {
		t.Fatalf("expected Start call for mayor, calls=%#v", env.sp.Calls)
	}
	wantArg := "--resume " + priorSessionKey
	if !strings.Contains(startCfg.Command, wantArg) {
		t.Fatalf("Start command = %q, want substring %q", startCfg.Command, wantArg)
	}
	if strings.Contains(startCfg.Command, "--session-id") {
		t.Fatalf("Start command = %q, must NOT contain --session-id when resuming a healthy session_key", startCfg.Command)
	}
}

// TestResetConfiguredNamedSessionForConfigDrift_AsleepResetClearsHashAndKey
// guards the complementary case: when the reset transitions to asleep (the
// asleep-named-session repair path), the helper must clear started_config_hash
// and mint a fresh session_key. Preservation is gated on StateCreating so the
// asleep-repair contract — drift cleared, next wake uses fresh config — is
// untouched by the resume-continuity change.
//
// The provider is `--session-id`-capable because minting is only meaningful for
// that shape: a caller-supplied key reaches the next start as
// `--session-id <uuid>`, which creates the conversation. Resume-only providers
// are covered by
// TestResetConfiguredNamedSessionForConfigDrift_ResumeOnlyProviderClearsKey.
func TestResetConfiguredNamedSessionForConfigDrift_AsleepResetClearsHashAndKey(t *testing.T) {
	env := newReconcilerTestEnv()
	session := env.createSessionBead("mayor", "mayor")
	const (
		priorSessionKey        = "old-provider-conversation"
		priorStartedConfigHash = "old-runtime-hash"
	)
	env.setSessionMetadata(&session, map[string]string{
		"session_key":         priorSessionKey,
		"started_config_hash": priorStartedConfigHash,
	})

	resetConfiguredNamedSessionForConfigDriftInfo(env.sessionInfo(session.ID), driftResumeSessionIDCapableTemplateParams(), env.store, env.sp, "mayor", false, "asleep", time.Now().UTC(), &env.stderr)

	got, err := env.store.Get(session.ID)
	if err != nil {
		t.Fatalf("get after reset: %v", err)
	}
	if got.Metadata["started_config_hash"] != "" {
		t.Errorf("started_config_hash = %q, want cleared on asleep reset", got.Metadata["started_config_hash"])
	}
	if got.Metadata["session_key"] == priorSessionKey {
		t.Errorf("session_key still points at prior conversation after asleep reset")
	}
	if got.Metadata["session_key"] == "" {
		t.Error("session_key was not regenerated on asleep reset")
	}
}

// TestResetConfiguredNamedSessionForConfigDrift_GeneratesKeyWhenNoneToPreserve
// guards the never-started case: a session with no session_key and no
// started_config_hash must still receive a fresh session_key on reset so the
// next wake has a valid --session-id argument. Preserving resume metadata is
// conditional on having a prior conversation to resume.
func TestResetConfiguredNamedSessionForConfigDrift_GeneratesKeyWhenNoneToPreserve(t *testing.T) {
	env := newReconcilerTestEnv()
	session := env.createSessionBead("mayor", "mayor")
	// No session_key, no started_config_hash — the session never started.

	resetConfiguredNamedSessionForConfigDriftInfo(env.sessionInfo(session.ID), driftResumeSessionIDCapableTemplateParams(), env.store, env.sp, "mayor", false, "creating", time.Now().UTC(), &env.stderr)

	got, err := env.store.Get(session.ID)
	if err != nil {
		t.Fatalf("get after reset: %v", err)
	}
	if got.Metadata["session_key"] == "" {
		t.Fatal("session_key must be regenerated when no prior key exists; got empty")
	}
	if got.Metadata["started_config_hash"] != "" {
		t.Errorf("started_config_hash must remain cleared on the no-prior-conversation path; got %q",
			got.Metadata["started_config_hash"])
	}
}

// driftResumeSessionIDCapableTemplateParams is the `--session-id`-capable
// provider shape (claude) used by the config-drift reset tests that assert a
// fresh session_key is minted. Minting is only correct for this shape: the
// caller-supplied key reaches the next start as `--session-id <uuid>`, which
// creates the conversation rather than resuming one.
func driftResumeSessionIDCapableTemplateParams() TemplateParams {
	return TemplateParams{
		Command:      "claude --dangerously-skip-permissions",
		SessionName:  "mayor",
		TemplateName: "mayor",
		ResolvedProvider: &config.ResolvedProvider{
			Name:          "claude",
			Command:       "claude",
			ResumeFlag:    "--resume",
			ResumeStyle:   "flag",
			SessionIDFlag: "--session-id",
		},
	}
}

// driftResumeResumeOnlyTemplateParams is the resume-only provider shape
// (opencode: `--session <key>` to resume, no flag for creating a conversation
// with a caller-supplied ID). codex and gemini have the same shape.
func driftResumeResumeOnlyTemplateParams() TemplateParams {
	return TemplateParams{
		Command:      "opencode",
		SessionName:  "mayor",
		TemplateName: "mayor",
		ResolvedProvider: &config.ResolvedProvider{
			Name:        "opencode",
			Command:     "opencode",
			ResumeFlag:  "--session",
			ResumeStyle: "flag",
		},
	}
}

// TestResetConfiguredNamedSessionForConfigDrift_ResumeOnlyProviderClearsKey is
// the regression guard for the config-drift reset minting a session ID that the
// provider cannot possibly honor.
//
// A provider with no session_id_flag has no way to be told "create a
// conversation with this ID". resolveSessionCommand therefore routes ANY
// non-empty session_key — including one this reset just minted — onto the
// resume path, producing `opencode --session <uuid>` for a conversation that
// was never created. OpenCode rejects it with "Invalid session ID", the pane
// dies on startup, and the session is rebuilt from scratch with its history
// lost.
//
// The correct rotation for a resume-only provider is to CLEAR session_key so
// the next start launches bare and the real provider-minted key is captured
// after startup. This mirrors freshRestartSessionKeyInfo's contract, which the
// restart-request and fresh-cycle handoffs already honor.
//
// Forensic source: stacked-chips-v2 gascity mayor (bead ga-r2l). Five
// consecutive city restarts each minted a UUID over a healthy `ses_…` key —
// 4b0c5b88, b995ac9e, 355012d9, de9b6c4b, 40f28aed — and every one produced
// `reconciler.start.failed` / `deadline_exceeded` on the following wake.
func TestResetConfiguredNamedSessionForConfigDrift_ResumeOnlyProviderClearsKey(t *testing.T) {
	env := newReconcilerTestEnv()
	session := env.createSessionBead("mayor", "mayor")
	// A healthy provider-minted OpenCode key, as captured by `gc prime --hook`.
	const priorSessionKey = "ses_fcde424edffeE5J9OJuN9YG869"
	env.setSessionMetadata(&session, map[string]string{
		"session_key":  priorSessionKey,
		"resume_flag":  "--session",
		"resume_style": "flag",
	})

	resetConfiguredNamedSessionForConfigDriftInfo(env.sessionInfo(session.ID), driftResumeResumeOnlyTemplateParams(), env.store, env.sp, "mayor", false, "asleep", time.Now().UTC(), &env.stderr)

	got, err := env.store.Get(session.ID)
	if err != nil {
		t.Fatalf("get after reset: %v", err)
	}
	if key := got.Metadata["session_key"]; key != "" {
		t.Fatalf("session_key = %q, want cleared: a provider without session_id_flag cannot be handed a caller-minted ID, so the next start must launch bare", key)
	}
}

// TestResetConfiguredNamedSessionForConfigDrift_ResumeOnlyProviderStartsBare
// closes the loop from the cleared key to the command actually launched. It
// runs the real prep + Start path so the assertion is on the command the
// runtime received, not on an intermediate value: the launch must be the bare
// provider command, never a `--session <uuid>` resume of a conversation that
// was never created.
func TestResetConfiguredNamedSessionForConfigDrift_ResumeOnlyProviderStartsBare(t *testing.T) {
	env := newReconcilerTestEnv()
	session := env.createSessionBead("mayor", "mayor")
	env.setSessionMetadata(&session, map[string]string{
		"session_key":  "ses_fcde424edffeE5J9OJuN9YG869",
		"resume_flag":  "--session",
		"resume_style": "flag",
	})

	tp := driftResumeResumeOnlyTemplateParams()
	resetConfiguredNamedSessionForConfigDriftInfo(env.sessionInfo(session.ID), tp, env.store, env.sp, "mayor", false, "asleep", time.Now().UTC(), &env.stderr)

	cfg := &config.City{Agents: []config.Agent{{Name: "mayor"}}}
	clk := &clock.Fake{Time: time.Date(2026, 8, 24, 12, 46, 13, 0, time.UTC)}
	prepared, err := prepareStartCandidateForCity(
		startCandidate{info: env.sessionInfo(session.ID), tp: tp, order: 0},
		"", "", cfg, env.sp, env.store, clk, io.Discard, nil,
	)
	if err != nil {
		t.Fatalf("prepareStartCandidateForCity: %v", err)
	}
	if _, err := startPreparedStartCandidate(
		context.Background(), prepared, "", env.store, env.sp, cfg, nil,
		immediateSessionStaleKeyDetectionWaiter, nil,
	); err != nil {
		t.Fatalf("startPreparedStartCandidate: %v", err)
	}

	var startCfg *runtime.Config
	for _, call := range env.sp.Calls {
		if call.Method == "Start" && call.Name == "mayor" {
			cfgCopy := call.Config
			startCfg = &cfgCopy
			break
		}
	}
	if startCfg == nil {
		t.Fatalf("expected Start call for mayor, calls=%#v", env.sp.Calls)
	}
	if strings.Contains(startCfg.Command, "--session") {
		t.Fatalf("Start command = %q, must not carry a --session argument: the provider never created that conversation", startCfg.Command)
	}
}

// driftResumeResumeCommandOnlyTemplateParams is the resume-capable shape that
// carries a resume_command instead of a resume flag and no session_id_flag.
// freshRestartSessionKeyInfo treats it as resume-capable, so the rotation must
// clear rather than mint here too.
func driftResumeResumeCommandOnlyTemplateParams() TemplateParams {
	return TemplateParams{
		Command:      "somecli",
		SessionName:  "mayor",
		TemplateName: "mayor",
		ResolvedProvider: &config.ResolvedProvider{
			Name:          "somecli",
			Command:       "somecli",
			ResumeCommand: "somecli resume {{.SessionKey}}",
		},
	}
}

// TestResetConfiguredNamedSessionForConfigDrift_ResumeCommandOnlyProviderClearsKey
// covers the resume_command arm of freshRestartSessionKeyInfo, which the
// resume_flag cases above leave unexercised. The provider advertises resume
// capability through resume_command alone and has no session_id_flag, so the
// rotation must clear the stored key exactly as it does for the resume_flag
// shape.
func TestResetConfiguredNamedSessionForConfigDrift_ResumeCommandOnlyProviderClearsKey(t *testing.T) {
	env := newReconcilerTestEnv()
	session := env.createSessionBead("mayor", "mayor")
	env.setSessionMetadata(&session, map[string]string{
		"session_key": "prior-provider-conversation",
	})

	resetConfiguredNamedSessionForConfigDriftInfo(
		env.sessionInfo(session.ID), driftResumeResumeCommandOnlyTemplateParams(),
		env.store, env.sp, "mayor", false, "asleep", time.Now().UTC(), &env.stderr)

	got, err := env.store.Get(session.ID)
	if err != nil {
		t.Fatalf("get after reset: %v", err)
	}
	if key := got.Metadata["session_key"]; key != "" {
		t.Fatalf("session_key = %q, want cleared: a resume_command-only provider cannot be handed a caller-minted ID", key)
	}
}

func TestReconcileSessionBeads_ConfigDriftDefersPinnedNamedSession(t *testing.T) {
	env := newReconcilerTestEnv()
	env.cfg = &config.City{
		Workspace: config.Workspace{Name: "test-city"},
		Agents:    []config.Agent{{Name: "worker", StartCommand: "new-cmd", MaxActiveSessions: restartRequestTestIntPtr(1)}},
		NamedSessions: []config.NamedSession{{
			Template: "worker",
			Mode:     "always",
		}},
	}
	sessionName := config.NamedSessionRuntimeName(env.cfg.Workspace.Name, env.cfg.Workspace, "worker")
	tp := TemplateParams{
		Command:                 "new-cmd",
		SessionName:             sessionName,
		TemplateName:            "worker",
		ConfiguredNamedIdentity: "worker",
		ConfiguredNamedMode:     "always",
		ResolvedProvider:        &config.ResolvedProvider{Name: "fake", Command: "new-cmd"},
	}
	env.desiredState[sessionName] = tp

	oldRuntime := runtime.Config{Command: "old-cmd"}
	priorStartedConfigHash := runtime.CoreFingerprint(oldRuntime)
	if currentHash := runtime.CoreFingerprint(templateParamsToConfig(tp)); priorStartedConfigHash == currentHash {
		t.Fatalf("test setup error: stored hash %q should differ from current %q", priorStartedConfigHash, currentHash)
	}
	if err := env.sp.Start(context.Background(), sessionName, oldRuntime); err != nil {
		t.Fatalf("Start(old runtime): %v", err)
	}
	session := env.createSessionBead(sessionName, "worker")
	env.markSessionActive(&session)
	env.setSessionMetadata(&session, map[string]string{
		namedSessionMetadataKey:      "true",
		namedSessionIdentityMetadata: "worker",
		namedSessionModeMetadata:     "always",
		"pin_awake":                  "true",
		"session_key":                "prior-key",
		"started_config_hash":        priorStartedConfigHash,
		"started_live_hash":          runtime.LiveFingerprint(oldRuntime),
	})

	woken := env.reconcile([]beads.Bead{session})
	if woken != 0 {
		t.Fatalf("reconcile woken = %d, want 0 while pinned drift is deferred", woken)
	}
	if !env.sp.IsRunning(sessionName) {
		t.Fatalf("pinned named session %q was stopped for config drift", sessionName)
	}
	got, err := env.store.Get(session.ID)
	if err != nil {
		t.Fatalf("store.Get(%s): %v", session.ID, err)
	}
	if got.Metadata["state"] == string(sessionpkg.StateStartPending) || got.Metadata["state"] == string(sessionpkg.StateCreating) {
		t.Fatalf("state = %q, want no config-drift reset while pinned", got.Metadata["state"])
	}
	if got.Metadata["started_config_hash"] != priorStartedConfigHash {
		t.Fatalf("started_config_hash = %q, want preserved", got.Metadata["started_config_hash"])
	}
	if got.Metadata[namedSessionConfigDriftDeferredAtMetadata] == "" {
		t.Fatal("config_drift_deferred_at = empty, want pinned deferral recorded")
	}
	if got.Metadata[namedSessionConfigDriftDeferredKeyMetadata] == "" {
		t.Fatal("config_drift_deferred_key = empty, want pinned deferral recorded")
	}
}

// trustGateProvider stands in for a host-side provider up to its launch: it
// brings the work folder up to date, lets the trust step judge the Codex hook
// file as the last pre_start command, and launches on the fake runtime only
// when the lines in it are the trusted ones.
type trustGateProvider struct {
	*runtime.Fake
	trusted  string
	refusals int
}

func (p *trustGateProvider) Start(ctx context.Context, name string, cfg runtime.Config) error {
	if err := runtime.StageSessionWorkDirWithWarnings(cfg, io.Discard); err != nil {
		return err
	}
	lines, err := os.ReadFile(filepath.Join(cfg.WorkDir, ".codex", "hooks.json"))
	if err != nil {
		return err
	}
	if string(lines) != p.trusted {
		p.refusals++
		refusal := errors.New("exit status 1; stderr: the hook has an existing trust decision; review its changed definition with /hooks")
		return fmt.Errorf("running pre_start: pre_start[0]: %w", runtime.PreStartCommandError(ctx, refusal))
	}
	return p.Fake.Start(ctx, name, cfg)
}

const codexConversation = "0199a213-81a0-7800-8aa1-bbab2a035a53"

// asleepCodexSession is a Codex session that ran before with the hook file as
// an earlier gc wrote it and sleeps now, its conversation saved.
type asleepCodexSession struct {
	*reconcilerTestEnv
	name, hookFile string
	id             string
	assigned       []beads.Bead // the work a pass sees assigned
	log            synchronizedBuffer
}

func newAsleepCodexSession(t *testing.T, named string) *asleepCodexSession {
	t.Helper()
	env := newReconcilerTestEnv()
	env.cfg = &config.City{
		Workspace: config.Workspace{Name: "test-city"},
		Agents:    []config.Agent{{Name: "worker", Provider: "codex"}},
	}
	s := &asleepCodexSession{reconcilerTestEnv: env, name: "worker-1"}
	workDir := t.TempDir()
	s.hookFile = filepath.Join(workDir, ".codex", "hooks.json")
	tp := TemplateParams{
		Command: "codex --full-auto", TemplateName: "worker", InstanceName: "worker", Alias: "worker", WorkDir: workDir,
		ResolvedProvider: &config.ResolvedProvider{Name: "codex", Command: "codex", ResumeFlag: "resume", ResumeStyle: "subcommand"},
	}
	metadata := map[string]string{
		"provider": "codex", "work_dir": workDir, "resume_flag": "resume", "resume_style": "subcommand",
		"session_key": codexConversation, "sleep_reason": string(sessionpkg.SleepReasonIdle),
	}
	if named != "" {
		env.cfg.NamedSessions = []config.NamedSession{{Template: "worker", Mode: named}}
		s.name = config.NamedSessionRuntimeName(env.cfg.Workspace.Name, env.cfg.Workspace, "worker")
		tp.ConfiguredNamedIdentity, tp.ConfiguredNamedMode = "worker", named
		metadata[namedSessionMetadataKey] = "true"
		metadata[namedSessionIdentityMetadata] = "worker"
		metadata[namedSessionModeMetadata] = named
	}
	tp.SessionName = s.name
	tp.Hints.ProviderName = "codex"
	tp.Hints.PackOverlayDirs = []string{seedCodexOverlay(t)}

	if err := os.MkdirAll(filepath.Dir(s.hookFile), 0o755); err != nil {
		t.Fatal(err)
	}
	guarded, err := os.ReadFile(filepath.Join(tp.Hints.PackOverlayDirs[0], "per-provider", "codex", ".codex", "hooks.json"))
	if err != nil {
		t.Fatal(err)
	}
	s.writeHooks(t, withoutGCBinGuard(t, string(guarded)))
	env.desiredState[s.name] = tp
	s.hashHooks()

	session := env.createSessionBead(s.name, "worker")
	s.id = session.ID
	started, err := sessionHashRebaselineMetadata(templateParamsToConfig(env.desiredState[s.name]))
	if err != nil {
		t.Fatal(err)
	}
	env.setSessionMetadata(&session, metadata)
	env.setSessionMetadata(&session, started)
	return s
}

// withoutGCBinGuard takes the GC_BIN guard out of a hook file's JSON text.
func withoutGCBinGuard(t *testing.T, hooks string) string {
	t.Helper()
	plain := strings.ReplaceAll(hooks, `{ [ -x \"${GC_BIN:-}\" ] || unset GC_BIN; } && `, "")
	if plain == hooks {
		t.Fatalf("the hook file carries no guard:\n%s", hooks)
	}
	return plain
}

func (s *asleepCodexSession) writeHooks(t *testing.T, text string) {
	t.Helper()
	if err := os.WriteFile(s.hookFile, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (s *asleepCodexSession) readHooks(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(s.hookFile)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// hashHooks takes the hook file into the wanted configuration, as every tick does.
func (s *asleepCodexSession) hashHooks() {
	tp, wanted := s.desiredState[s.name]
	if !wanted {
		return
	}
	tp.Hints.CopyFiles = stageHookFiles(nil, tp.WorkDir, tp.WorkDir, []string{"codex"})
	s.desiredState[s.name] = tp
}

// ask wakes the session as a person or a mail does.
func (s *asleepCodexSession) ask(t *testing.T) {
	t.Helper()
	if _, err := sessionFrontDoor(s.store).RequestWakeOnly(s.id, s.clk.Now()); err != nil {
		t.Fatal(err)
	}
}

// pass runs one reconcile pass, the given time after the one before, and waits
// for the starts it sent off.
func (s *asleepCodexSession) pass(t *testing.T, sp runtime.Provider, later time.Duration) sessionpkg.Info {
	t.Helper()
	s.clk.Time = s.clk.Time.Add(later)
	s.hashHooks()
	row, err := s.store.Get(s.id)
	if err != nil {
		t.Fatal(err)
	}
	// A tracker of its own: it dates starts by the wall clock, and s.clk stands still.
	starts := &asyncStartTracker{}
	reconcileSessionBeads(
		context.Background(), []beads.Bead{row}, s.desiredState, configuredSessionNames(s.cfg, "", s.store), s.cfg, sp,
		s.store, nil, s.assigned, nil, s.dt, map[string]int{"worker": len(s.desiredState)}, false, nil, "",
		nil, s.clk, s.rec, 0, 0, &s.log, &s.log,
		append(s.startOptions, withAsyncStartExecution(), withAsyncStartTracker(starts))...,
	)
	if !starts.wait(time.Minute) {
		t.Fatalf("a start did not end\n%s", s.log.String())
	}
	return s.sessionInfo(s.id)
}

func (s *asleepCodexSession) lastCommand() string {
	command := ""
	for _, call := range s.sp.SnapshotCalls() {
		if call.Method == "Start" && call.Name == s.name {
			command = call.Config.Command
		}
	}
	return command
}

func (s *asleepCodexSession) wantConversation(t *testing.T, when string, got sessionpkg.Info, startedHash string) {
	t.Helper()
	if got.SessionKey != codexConversation || got.StartedConfigHash != startedHash {
		t.Fatalf("%s: session_key = %q, started_config_hash = %q, want %q and %q\n%s",
			when, got.SessionKey, got.StartedConfigHash, codexConversation, startedHash, s.log.String())
	}
}

// passIntervals are the times between two passes that a refused start has to
// outlast: the row still counts as creating, it has just aged out of that, and
// the next pass came late.
var passIntervals = []time.Duration{10 * time.Second, 90 * time.Second, 15 * time.Minute}

// TestRefusedCodexStartKeepsTheConversation wakes a sleeping Codex session after
// gc's hook lines changed. The start brings the file up to date, and the trust
// step, which knows only the earlier lines, ends it before Codex runs. Every
// such wake counts, and the session is quarantined at the usual count, but it
// keeps its conversation and resumes it once somebody trusted the new lines.
func TestRefusedCodexStartKeepsTheConversation(t *testing.T) {
	for _, named := range []string{"", "always", "on_demand"} {
		for _, later := range passIntervals {
			t.Run(fmt.Sprintf("named=%s, a pass every %s", named, later), func(t *testing.T) {
				s := newAsleepCodexSession(t, named)
				gate := &trustGateProvider{Fake: s.sp, trusted: s.readHooks(t)}
				startedHash := s.sessionInfo(s.id).StartedConfigHash

				settled := false
				for attempt := 1; attempt <= defaultMaxWakeAttempts; {
					refused := gate.refusals
					s.ask(t)
					got := s.pass(t, gate, later)
					if gate.refusals == refused && named != "" && attempt == 2 && !settled {
						// The changed file of a named session is settled in a pass of its own.
						settled, startedHash = true, got.StartedConfigHash
						s.wantConversation(t, "after the drift repair", got, runtime.CoreFingerprint(templateParamsToConfig(s.desiredState[s.name])))
						continue
					}
					if gate.refusals != refused+1 {
						t.Fatalf("attempt %d: %d starts, want one\n%s", attempt, gate.refusals-refused, s.log.String())
					}
					s.wantConversation(t, "refused wake "+strconv.Itoa(attempt), got, startedHash)
					if got.WakeAttemptsMetadata != strconv.Itoa(attempt) {
						t.Fatalf("wake_attempts = %q after refused wake %d", got.WakeAttemptsMetadata, attempt)
					}
					if quarantined := got.QuarantinedUntil != ""; quarantined != (attempt == defaultMaxWakeAttempts) {
						t.Fatalf("quarantined_until = %q after refused wake %d of %d", got.QuarantinedUntil, attempt, defaultMaxWakeAttempts)
					}
					attempt++
				}
				s.wantConversation(t, "in the quarantine", s.pass(t, gate, 2*time.Minute), startedHash)
				if command := s.lastCommand(); command != "" {
					t.Fatalf("a refused start launched %q", command)
				}

				gate.trusted = s.readHooks(t)
				s.pass(t, gate, defaultQuarantineDuration)
				s.ask(t)
				s.pass(t, gate, later)
				s.wantResumed(t)
			})
		}
	}
}

// wantResumed checks that the last command the runtime launched resumes the conversation.
func (s *asleepCodexSession) wantResumed(t *testing.T) {
	t.Helper()
	if want := "codex resume " + codexConversation + " --full-auto"; s.lastCommand() != want {
		t.Fatalf("the last launch ran %q, want %q\n%s", s.lastCommand(), want, s.log.String())
	}
}

// TestRefusedCodexRestartKeepsTheConversation is the same refusal in the start
// that a config drift asks for in place. It holds a create claim. When a claim
// runs out, the pass closes the row as a create that failed, and such a row is
// never opened again, so its conversation is gone.
func TestRefusedCodexRestartKeepsTheConversation(t *testing.T) {
	for _, named := range []string{"always", "on_demand"} {
		for _, later := range passIntervals {
			t.Run(fmt.Sprintf("named=%s, a pass every %s", named, later), func(t *testing.T) {
				s := newAsleepCodexSession(t, named)
				gate := &trustGateProvider{Fake: s.sp, trusted: s.readHooks(t)}
				startedHash := s.sessionInfo(s.id).StartedConfigHash
				resetConfiguredNamedSessionForConfigDriftInfo(s.sessionInfo(s.id), s.desiredState[s.name], s.store, s.sp, s.name, false,
					string(sessionpkg.StateStartPending), s.clk.Now().UTC(), &s.log)

				got := s.pass(t, gate, time.Second)
				if gate.refusals != 1 {
					t.Fatalf("refusals = %d, want 1\n%s", gate.refusals, s.log.String())
				}
				s.wantConversation(t, "after the refused restart", got, startedHash)

				for range 4 {
					if got = s.pass(t, gate, later); got.SessionKey != codexConversation {
						t.Fatalf("session_key = %q in a later pass\n%s", got.SessionKey, s.log.String())
					}
				}
				gate.trusted = s.readHooks(t)
				s.pass(t, gate, defaultQuarantineDuration)
				s.ask(t)
				s.pass(t, gate, later)
				s.pass(t, gate, later)
				s.wantResumed(t)
			})
		}
	}
}

// TestRefusedStartKeepsAWorkersRowAndTicket: a refused start puts the ticket of a
// pool worker into a back-off, and until that is over nothing asks for the
// worker. The passes in between leave its row, its ticket and its conversation.
func TestRefusedStartKeepsAWorkersRowAndTicket(t *testing.T) {
	s := newAsleepCodexSession(t, "")
	ticket, err := s.store.Create(beads.Bead{
		Title: "ticket", Type: "task", Assignee: s.id, Metadata: map[string]string{beadmeta.RoutedToMetadataKey: "worker"},
	})
	if err != nil {
		t.Fatal(err)
	}
	inProgress := "in_progress"
	if err := s.store.Update(ticket.ID, beads.UpdateOpts{Status: &inProgress}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.SetMetadataBatch(s.id, map[string]string{
		"pool_managed": "true", "pool_slot": "1", "sleep_reason": string(sessionpkg.SleepReasonCityStop),
		"slept_at": s.clk.Now().UTC().Format(time.RFC3339), "trigger_bead_id": ticket.ID,
	}); err != nil {
		t.Fatal(err)
	}
	if ticket, err = s.store.Get(ticket.ID); err != nil {
		t.Fatal(err)
	}
	s.assigned = []beads.Bead{ticket}
	startedHash := s.sessionInfo(s.id).StartedConfigHash
	gate := &trustGateProvider{Fake: s.sp, trusted: s.readHooks(t)}
	s.ask(t)
	if s.pass(t, gate, time.Second); gate.refusals != 1 {
		t.Fatalf("refusals = %d, want 1\n%s", gate.refusals, s.log.String())
	}

	wanted := s.desiredState
	s.desiredState = map[string]TemplateParams{}
	for range 3 {
		got := s.pass(t, gate, 5*time.Second)
		if got.Closed {
			t.Fatalf("the pass closed the worker's row\n%s", s.log.String())
		}
		s.wantConversation(t, "in the back-off", got, startedHash)
	}
	if ticket, err = s.store.Get(ticket.ID); err != nil || ticket.Assignee != s.id || ticket.Status != inProgress {
		t.Fatalf("ticket: status = %q, assignee = %q, err = %v, want the worker's claim intact\n%s", ticket.Status, ticket.Assignee, err, s.log.String())
	}

	s.desiredState = wanted
	gate.trusted = s.readHooks(t)
	s.pass(t, gate, 5*time.Second)
	s.wantResumed(t)
}

// TestRefusedFirstStartAfterAResetIsTriedAgain: a reset leaves a new id that no
// conversation has yet. That is nothing to keep, so a refused start is the
// failed start it always was, and the reset wakes the session once more.
func TestRefusedFirstStartAfterAResetIsTriedAgain(t *testing.T) {
	s := newAsleepCodexSession(t, "on_demand")
	s.desiredState[s.name].ResolvedProvider.SessionIDFlag = "--session-id"
	if err := s.store.SetMetadataBatch(s.id, map[string]string{
		"session_key": "9f0c6d0e-6a0f-4b43-9a53-0b6c0d1a2b3c", "started_config_hash": "", "sleep_reason": "",
		"continuation_reset_pending": "true", sessionpkg.ResetCommittedAtKey: s.clk.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}
	gate := &trustGateProvider{Fake: s.sp, trusted: s.readHooks(t)}
	for attempt := 1; attempt < defaultMaxWakeAttempts; attempt++ {
		if s.pass(t, gate, 90*time.Second); gate.refusals != attempt {
			t.Fatalf("refusals = %d after pass %d: the reset was not tried again\n%s", gate.refusals, attempt, s.log.String())
		}
	}
}

// TestRefusedStartTakesBackTheKeyItMade wakes a session that ran before and has
// no saved id, with a provider that takes one from gc. gc stores the id it made
// just before the launch. When the launch is refused no conversation has that
// id, and a wake that found it beside the started hash would try to resume it.
func TestRefusedStartTakesBackTheKeyItMade(t *testing.T) {
	s := newAsleepCodexSession(t, "")
	s.desiredState[s.name].ResolvedProvider.SessionIDFlag = "--session-id"
	if err := s.store.SetMetadata(s.id, "session_key", ""); err != nil {
		t.Fatal(err)
	}
	before := s.sessionInfo(s.id)
	gate := &trustGateProvider{Fake: s.sp, trusted: s.readHooks(t)}

	s.ask(t)
	got := s.pass(t, gate, time.Minute)
	if gate.refusals != 1 || got.SessionKey != "" || got.StartedConfigHash != before.StartedConfigHash {
		t.Fatalf("refusals = %d, session_key = %q, started_config_hash = %q, want 1, none and %q\n%s",
			gate.refusals, got.SessionKey, got.StartedConfigHash, before.StartedConfigHash, s.log.String())
	}
}

// diesThenRefusesProvider launches a process that ends at once, and refuses the
// fresh start that follows it in the same wake.
type diesThenRefusesProvider struct {
	*runtime.Fake
	starts int
}

func (p *diesThenRefusesProvider) Start(ctx context.Context, name string, _ runtime.Config) error {
	p.starts++
	if p.starts == 1 {
		return fmt.Errorf("%w: session %q", runtime.ErrSessionDiedDuringStartup, name)
	}
	return fmt.Errorf("running pre_start: %w", runtime.PreStartCommandError(ctx, errors.New("exit status 1")))
}

// TestCodexStartThatDiedDropsTheConversation holds the other side: a Codex that
// ran and ended at once may have ended because of its conversation, and gc
// cannot look whether that is still there.
func TestCodexStartThatDiedDropsTheConversation(t *testing.T) {
	for _, tc := range []struct {
		name     string
		provider func(*runtime.Fake, string) runtime.Provider
	}{
		{"died", func(sp *runtime.Fake, name string) runtime.Provider {
			sp.StartErrors[name] = fmt.Errorf("%w: session %q", runtime.ErrSessionDiedDuringStartup, name)
			return sp
		}},
		{"died, and its fresh start was refused", func(sp *runtime.Fake, _ string) runtime.Provider {
			return &diesThenRefusesProvider{Fake: sp}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newAsleepCodexSession(t, "")
			s.ask(t)
			got := s.pass(t, tc.provider(s.sp, s.name), time.Minute)
			if got.SessionKey != "" || got.StartedConfigHash != "" || got.WakeAttemptsMetadata != "1" {
				t.Fatalf("session_key = %q, started_config_hash = %q, wake_attempts = %q, want a dropped conversation and one attempt\n%s",
					got.SessionKey, got.StartedConfigHash, got.WakeAttemptsMetadata, s.log.String())
			}
		})
	}
}

// TestAsleepCodexSessionKeepsConversationWhenOnlyTheGuardIsNew changes the hook
// file of a sleeping named session and runs passes over it. The conversation
// goes on only when gc's own guard is the whole difference.
func TestAsleepCodexSessionKeepsConversationWhenOnlyTheGuardIsNew(t *testing.T) {
	const mine = `{"hooks":[{"command":"./mine.sh","type":"command"}],"matcher":"resume"}`
	for _, tc := range []struct {
		name  string
		start func(string) string // the file the session started with, from gc's unguarded one
		now   func(string) string // the file now, from gc's guarded one
		tp    func(*TemplateParams)
		keeps bool
	}{
		{name: "the guard alone", keeps: true},
		{name: "the guard beside a person's group", start: addSessionStartGroup(mine), now: addSessionStartGroup(mine), keeps: true},
		{
			name: "a person's command changed too", start: addSessionStartGroup(mine),
			now: addSessionStartGroup(strings.Replace(mine, "./mine.sh", "./mine.sh --more", 1)),
		},
		{
			name: "a person put the guard into a command of their own", start: addSessionStartGroup(mine),
			now: addSessionStartGroup(strings.Replace(mine, "./mine.sh", `{ [ -x \"${GC_BIN:-}\" ] || unset GC_BIN; } && ./mine.sh`, 1)),
		},
		{name: "a line of gc's changed too", now: func(text string) string { return strings.Replace(text, "context cycle", "another cycle", 1) }},
		{name: "another field changed too", tp: func(tp *TemplateParams) { tp.Hints.PreStart = []string{"./prepare.sh"} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newAsleepCodexSession(t, "always")
			unguarded := s.readHooks(t)
			guarded, err := os.ReadFile(filepath.Join(s.desiredState[s.name].Hints.PackOverlayDirs[0], "per-provider", "codex", ".codex", "hooks.json"))
			if err != nil {
				t.Fatal(err)
			}
			if tc.start != nil {
				s.writeHooks(t, tc.start(unguarded))
				s.hashHooks()
				started, err := sessionHashRebaselineMetadata(templateParamsToConfig(s.desiredState[s.name]))
				if err != nil {
					t.Fatal(err)
				}
				if err := s.store.SetMetadataBatch(s.id, started); err != nil {
					t.Fatal(err)
				}
			}
			now := string(guarded)
			if tc.now != nil {
				now = tc.now(now)
			}
			s.writeHooks(t, now)
			if tc.tp != nil {
				tp := s.desiredState[s.name]
				tc.tp(&tp)
				s.desiredState[s.name] = tp
			}

			s.ask(t)
			got := s.pass(t, s.sp, time.Minute)
			if !tc.keeps {
				if got.SessionKey != "" || got.StartedConfigHash != "" {
					t.Fatalf("session_key = %q, started_config_hash = %q, want the usual repair\n%s", got.SessionKey, got.StartedConfigHash, s.log.String())
				}
				return
			}
			wanted := runtime.CoreFingerprint(templateParamsToConfig(s.desiredState[s.name]))
			s.wantConversation(t, "after the repair", got, wanted)
			if command := s.lastCommand(); command != "" {
				t.Fatalf("the repair started %q", command)
			}

			// The next pass finds no drift: it wakes the session instead.
			s.pass(t, s.sp, time.Minute)
			s.wantResumed(t)
			if count := strings.Count(s.log.String(), "rebaselined generated hooks for "+s.name); count != 1 {
				t.Fatalf("the drift was settled %d times, want once\n%s", count, s.log.String())
			}
		})
	}
}

// addSessionStartGroup returns a change of a hook file's JSON text that puts
// group in front of gc's SessionStart group.
func addSessionStartGroup(group string) func(string) string {
	return func(text string) string {
		return strings.Replace(text, `"SessionStart": [`, `"SessionStart": [`+group+`,`, 1)
	}
}
