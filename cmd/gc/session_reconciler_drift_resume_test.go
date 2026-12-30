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
	"sync/atomic"
	"testing"
	"testing/synctest"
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
// when the lines in it are the trusted ones. A folder without a decision gets
// one for the lines it has, as the trust step does.
type trustGateProvider struct {
	*runtime.Fake
	trusted  string // empty: no decision yet
	only     string // the one ticket whose starts are judged; empty: every start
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
	if p.trusted == "" {
		p.trusted = string(lines)
	}
	if string(lines) != p.trusted && (p.only == "" || cfg.Env["GC_TRIGGER_BEAD_ID"] == p.only) {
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

// stoppedWorker is a pool worker that ran Codex with an earlier gc's hook lines,
// took its ticket and was stopped in the middle of it. The city is the regular
// controller with its own demand, start failures and starts in the background.
type stoppedWorker struct {
	cr         *CityRuntime
	sp         *runtime.Fake
	gate       *trustGateProvider
	store      *beads.MemStore // the city's, with the sessions
	work       *beads.MemStore // the one with the tickets
	id, ticket string
	slow       time.Duration // between a pass's look at the demand and its look at the rows
	log        synchronizedBuffer
	dirty      atomic.Bool
	provider   string
	running    map[string]bool
}

// newStoppedWorker makes a worker of the city, or of the rig with that name, in
// a pool of two places unless a change says otherwise. It must run in a synctest
// bubble: the controller reads the clock itself.
func newStoppedWorker(t *testing.T, rig string, changes ...func(*config.Agent)) *stoppedWorker {
	t.Helper()
	overlayDir, base := seedCodexOverlay(t), "builtin:codex"
	agent := config.Agent{Name: "worker", Dir: rig, Provider: "codex", WorkDir: t.TempDir(), MinActiveSessions: intPtr(0), MaxActiveSessions: intPtr(2)}
	for _, change := range changes {
		change(&agent)
	}
	w := &stoppedWorker{store: beads.NewMemStore(), running: map[string]bool{}}
	w.work = w.store
	var rigs []config.Rig
	if rig != "" {
		w.work = beads.NewMemStore()
		rigs = []config.Rig{{Name: rig, Path: t.TempDir()}}
	}
	w.cr, w.sp, _ = canonicalPoolRuntime(t, &config.City{
		Rigs:            rigs,
		Workspace:       config.Workspace{Name: "test-city"},
		Session:         config.SessionConfig{Provider: "fake"},
		Agents:          []config.Agent{agent},
		Providers:       map[string]config.ProviderSpec{"codex": {Base: &base, PathCheck: "true"}},
		PackOverlayDirs: []string{overlayDir},
	}, w.store)
	if rig != "" {
		w.cr.cs.beadStores = map[string]beads.Store{rig: w.work}
	}
	w.gate = &trustGateProvider{Fake: w.sp}
	w.cr.sp, w.cr.cs.sp, w.cr.stderr = w.gate, w.gate, &w.log
	build := supervisorBuildAgentsFnWithSessionBeads(w.cr.cityPath, "test-city", &w.log)
	w.cr.buildFnWithSessionBeads = func(cfg *config.City, sp runtime.Provider, store beads.Store, rigs map[string]beads.Store, rows *sessionBeadSnapshot, trace *sessionReconcilerTraceCycle) DesiredStateResult {
		result := build(cfg, sp, store, rigs, rows, trace)
		<-time.After(w.slow)
		return result
	}
	// The pass checks the store's server unless the city's file names another kind.
	if err := os.WriteFile(filepath.Join(w.cr.cityPath, "city.toml"), []byte("[beads]\nprovider = \"file\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	shipped := filepath.Join(overlayDir, "per-provider", "codex", ".codex", "hooks.json")
	guarded, err := os.ReadFile(shipped)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(shipped, []byte(withoutGCBinGuard(t, string(guarded))), 0o644); err != nil {
		t.Fatal(err)
	}

	w.ticket = createRoutedReadyBeadForReplacement(t, w.work, agent.QualifiedName(), "ticket").ID
	w.tick(t, 0)
	rows, err := loadSessionBeads(w.store)
	if err != nil || len(rows) != 1 || !w.sp.IsRunning(rows[0].Metadata["session_name"]) {
		t.Fatalf("the ticket started no worker: %+v, %v\n%s", rows, err, w.log.String())
	}
	w.id = rows[0].ID
	w.assign(t, w.ticket, "in_progress", w.id)
	w.set(t, w.id, map[string]string{"session_key": codexConversation})
	w.tick(t, 10*time.Second)

	w.stop(t, w.id, rows[0].Metadata["session_name"])
	if err := os.WriteFile(shipped, guarded, 0o644); err != nil {
		t.Fatal(err)
	}
	return w
}

// tick runs one controller pass, the given time after the one before, and waits
// for the starts and stops it sent off.
func (w *stoppedWorker) tick(t *testing.T, later time.Duration) {
	t.Helper()
	<-time.After(later)
	w.cr.tick(t.Context(), &w.dirty, &w.provider, w.cr.cityPath, &w.running, "patrol")
	w.cr.asyncStarts.wg.Wait()
	w.cr.asyncStops.wg.Wait()
}

// look returns the worker's row and its ticket as they are stored.
func (w *stoppedWorker) look(t *testing.T) (row, ticket beads.Bead) {
	t.Helper()
	row, err := w.store.Get(w.id)
	if err != nil {
		t.Fatal(err)
	}
	if ticket, err = w.work.Get(w.ticket); err != nil {
		t.Fatal(err)
	}
	return row, ticket
}

func (w *stoppedWorker) set(t *testing.T, id string, metadata map[string]string) {
	t.Helper()
	if err := w.store.SetMetadataBatch(id, metadata); err != nil {
		t.Fatal(err)
	}
}

func (w *stoppedWorker) assign(t *testing.T, ticket, status, assignee string) {
	t.Helper()
	if err := w.work.Update(ticket, beads.UpdateOpts{Status: &status, Assignee: &assignee}); err != nil {
		t.Fatal(err)
	}
}

// wantKept fails unless the worker's row is open with its conversation and the
// ticket is still its work in progress.
func (w *stoppedWorker) wantKept(t *testing.T, when string) {
	t.Helper()
	row, ticket := w.look(t)
	if row.Status == "closed" || row.Metadata["session_key"] != codexConversation || row.Metadata["started_config_hash"] == "" {
		t.Fatalf("%s: the worker's row is %q (close_reason %q) with session_key %q and started_config_hash %q, want it open with its conversation\n%s",
			when, row.Status, row.Metadata["close_reason"], row.Metadata["session_key"], row.Metadata["started_config_hash"], w.log.String())
	}
	if ticket.Status != "in_progress" || ticket.Assignee != w.id {
		t.Fatalf("%s: the ticket is %q with assignee %q, want in_progress with %q\n%s", when, ticket.Status, ticket.Assignee, w.id, w.log.String())
	}
}

// refuse runs passes until the trust step has refused four starts, each when the
// wait that the refusal before it wrote on the ticket is over. It returns the
// end of the fourth wait.
func (w *stoppedWorker) refuse(t *testing.T) time.Time {
	t.Helper()
	w.tick(t, 5*time.Second)
	for refused := 1; ; refused++ {
		_, ticket := w.look(t)
		until, _ := parseRFC3339Metadata(ticket.Metadata[beadmeta.StartBackoffUntilMetadataKey])
		wait := time.Until(until)
		if w.gate.refusals != refused || metadataInt(ticket.Metadata[beadmeta.StartFailuresMetadataKey]) != refused || wait.Round(time.Second) != startFailureBackoff(refused) {
			t.Fatalf("refusals = %d, gc.start_failures = %q, wait = %v, want refusal %d and a wait of %v\n%s",
				w.gate.refusals, ticket.Metadata[beadmeta.StartFailuresMetadataKey], wait, refused, startFailureBackoff(refused), w.log.String())
		}
		w.wantKept(t, fmt.Sprintf("after refusal %d", refused))
		if refused == 4 {
			return until
		}
		w.tick(t, wait)
	}
}

// TestRefusedWorkerKeepsItsTicketThroughTheRetryWait: every refused start makes
// the ticket's wait longer, and while it waits nothing asks for its worker. The
// fourth wait, 80 seconds, is longer than the minute that a row in creating is
// left alone for. The worker and its ticket stay together to its end, and the
// first pass after it takes the conversation up again.
func TestRefusedWorkerKeepsItsTicketThroughTheRetryWait(t *testing.T) {
	const step = 13 * time.Second
	twoPlaces := func(*config.Agent) {}
	for _, tc := range []struct {
		name   string
		rig    string
		passes []time.Duration
		slow   time.Duration
		pool   func(*config.Agent)
		during func(t *testing.T, w *stoppedWorker)
	}{
		{"one pass, 65 seconds into the wait", "", []time.Duration{65 * time.Second}, 0, twoPlaces, nil},
		{"a pass every 13 seconds, the ticket in a rig's store", "rig", []time.Duration{step, step, step, step, step, step}, 0, twoPlaces, nil},
		{"the wait ends while a pass runs", "", []time.Duration{79 * time.Second}, 2 * time.Second, twoPlaces, nil},
		{"a pool of one place", "", []time.Duration{65 * time.Second, step}, 0, onePlace, nil},
		{"a pool of one place that is never to be empty", "", []time.Duration{65 * time.Second, step}, 0, func(agent *config.Agent) {
			onePlace(agent)
			agent.MinActiveSessions = intPtr(1)
		}, nil},
		{"a pool of one place, another ticket waits for a retry too", "", []time.Duration{65 * time.Second, step}, 0, onePlace, func(t *testing.T, w *stoppedWorker) {
			other := createRoutedReadyBeadForReplacement(t, w.work, "worker", "other").ID
			w.set(t, other, map[string]string{beadmeta.StartBackoffUntilMetadataKey: time.Now().Add(time.Hour).UTC().Format(time.RFC3339)})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newStoppedWorker(t, tc.rig, tc.pool)
				until := w.refuse(t)
				w.slow = tc.slow
				if tc.during != nil {
					tc.during(t, w)
				}
				for _, later := range tc.passes {
					w.tick(t, later)
					w.wantKept(t, fmt.Sprintf("%v before the wait ends", time.Until(until)))
				}
				if over := !time.Now().Before(until); w.gate.refusals != 4 || over != (tc.slow > 0) {
					t.Fatalf("refusals = %d, the wait is over = %t, want no start before its end\n%s", w.gate.refusals, over, w.log.String())
				}

				w.gate.trusted, w.slow = "", 0 // the operator takes the old decision out
				w.tick(t, max(0, time.Until(until)))
				w.wantKept(t, "after the wait")
				row, _ := w.look(t)
				name := row.Metadata["session_name"]
				if command := w.sp.LastStartConfig(name).Command; !w.sp.IsRunning(name) || !strings.Contains(command, "resume "+codexConversation) {
					t.Fatalf("the first pass after the wait: running = %t, last launch %q, want the worker with its conversation\n%s",
						w.sp.IsRunning(name), command, w.log.String())
				}
			})
		})
	}
}

// colleague adds a second worker of the pool, which runs.
func (w *stoppedWorker) colleague(t *testing.T) string {
	t.Helper()
	info, err := createPoolSessionBead(sessionFrontDoor(w.store), "worker", time.Now(), poolSessionCreateIdentity{AgentName: "worker-2", Slot: 2})
	if err != nil {
		t.Fatal(err)
	}
	setPoolSessionActive(t, w.store, info.ID)
	if err := w.sp.Start(t.Context(), info.SessionNameMetadata, runtime.Config{Command: "codex"}); err != nil {
		t.Fatal(err)
	}
	return info.ID
}

// secondTicket gives the worker another ticket in progress. The controller
// sweeps a worker without any before the pass comes to it.
func (w *stoppedWorker) secondTicket(t *testing.T) {
	t.Helper()
	w.assign(t, createRoutedReadyBeadForReplacement(t, w.store, "worker", "second").ID, "in_progress", w.id)
}

// TestRefusedWorkerWithoutARetryToWaitForIsRetired holds the other side: only
// the last start's own refusal and a retry time on the worker's own ticket keep
// a worker that nothing asks for. Each case takes one of them away in the fourth
// wait, and the pass 65 seconds into it retires the worker as ever.
func TestRefusedWorkerWithoutARetryToWaitForIsRetired(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, w *stoppedWorker) (assignee string) // of the ticket after the pass
	}{
		{"no mark", func(t *testing.T, w *stoppedWorker) string {
			w.set(t, w.id, map[string]string{"state_reason": ""})
			return ""
		}},
		{"the mark of an earlier start", func(t *testing.T, w *stoppedWorker) string {
			row, _ := w.look(t)
			earlier := metadataInt(row.Metadata["generation"]) - 1
			w.set(t, w.id, map[string]string{"state_reason": unlaunchedStartReason(strconv.Itoa(earlier))})
			return ""
		}},
		{"the ticket was given back", func(t *testing.T, w *stoppedWorker) string {
			w.secondTicket(t)
			w.assign(t, w.ticket, "open", "")
			return ""
		}},
		{"the ticket is another worker's", func(t *testing.T, w *stoppedWorker) string {
			w.secondTicket(t)
			other := w.colleague(t)
			w.assign(t, w.ticket, "in_progress", other)
			return other
		}},
		{"the ticket is parked", func(t *testing.T, w *stoppedWorker) string {
			w.set(t, w.ticket, map[string]string{
				beadmeta.ParkedAtMetadataKey:          time.Now().UTC().Format(time.RFC3339),
				beadmeta.StartBackoffUntilMetadataKey: "",
			})
			return ""
		}},
		{"the wait is over and the pool is full", func(t *testing.T, w *stoppedWorker) string {
			w.set(t, w.ticket, map[string]string{
				beadmeta.StartBackoffUntilMetadataKey: time.Now().Add(30 * time.Second).UTC().Format(time.RFC3339),
			})
			w.cr.cfg.Agents[0].MaxActiveSessions = intPtr(1)
			urgent, err := w.store.Create(beads.Bead{Title: "urgent", Type: "task", Priority: intPtr(0), Metadata: map[string]string{beadmeta.RoutedToMetadataKey: "worker"}})
			if err != nil {
				t.Fatal(err)
			}
			w.assign(t, urgent.ID, "in_progress", w.colleague(t))
			return ""
		}},
		{"the agent is suspended", func(_ *testing.T, w *stoppedWorker) string {
			w.cr.cfg.Agents[0].Suspended = true
			return ""
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newStoppedWorker(t, "")
				w.refuse(t)
				assignee := tc.change(t, w)
				w.tick(t, 65*time.Second)
				if row, ticket := w.look(t); row.Status != "closed" || ticket.Assignee != assignee || w.gate.refusals != 4 {
					t.Fatalf("the worker's row is %q, the ticket %q with assignee %q, refusals = %d, want a closed row, assignee %q and no start\n%s",
						row.Status, ticket.Status, ticket.Assignee, w.gate.refusals, assignee, w.log.String())
				}
			})
		})
	}
}

// onePlace makes a pool of one place that never parks a ticket.
func onePlace(agent *config.Agent) {
	agent.MaxActiveSessions, agent.MaxStartFailures = intPtr(1), intPtr(0)
}

// workerOf returns the open row of the running worker that was started for the
// ticket, and how many workers run.
func (w *stoppedWorker) workerOf(t *testing.T, ticket string) (row beads.Bead, running int) {
	t.Helper()
	rows, err := loadSessionBeads(w.store)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.Status == "closed" || !w.sp.IsRunning(r.Metadata["session_name"]) {
			continue
		}
		running++
		if r.Metadata[beadmeta.TriggerBeadIDMetadataKey] == ticket {
			row = r
		}
	}
	return row, running
}

// TestRefusedWorkerGivesItsPlaceToAnotherTicket: only one ticket's preparation
// is refused, again and again, in a pool of one place that never parks a ticket.
// Another ticket comes in the fourth wait. The waiting worker holds the only
// place, so the pass that finds no place for the other ticket retires it, and the
// next one starts a worker for that ticket.
func TestRefusedWorkerGivesItsPlaceToAnotherTicket(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newStoppedWorker(t, "", onePlace)
		w.gate.only = w.ticket
		until := w.refuse(t)
		other := createRoutedReadyBeadForReplacement(t, w.work, "worker", "other").ID

		passes := []time.Duration{65 * time.Second, 13 * time.Second}
		start := time.Now()
		var worker beads.Bead
		for n := 0; worker.ID == "" && w.gate.refusals <= 6; n++ {
			later := 30 * time.Second
			if n < len(passes) {
				later = passes[n]
			}
			w.tick(t, later)
			var running int
			if worker, running = w.workerOf(t, other); running > 1 {
				t.Fatalf("%d workers run in a pool of one place\n%s", running, w.log.String())
			}
		}
		if worker.ID == "" {
			row, ticket := w.look(t)
			t.Fatalf("no worker for the other ticket after %v and %d refusals; the refused worker's row is %q in state %q, its ticket %q with assignee %q\n%s",
				time.Since(start), w.gate.refusals, row.Status, row.Metadata["state"], ticket.Status, ticket.Assignee, w.log.String())
		}
		if waited := time.Since(start); waited != 78*time.Second || !time.Now().Before(until) || w.gate.refusals != 4 {
			t.Fatalf("the other ticket got its worker after %v and %d refusals, want the second pass, in the fourth wait\n%s", waited, w.gate.refusals, w.log.String())
		}
		if command := w.sp.LastStartConfig(worker.Metadata["session_name"]).Command; worker.ID == w.id || strings.Contains(command, codexConversation) {
			t.Fatalf("the other ticket's worker is %s with launch %q, want a new one without the refused worker's conversation", worker.ID, command)
		}

		// The refused ticket waits on as an open one: its count and its retry time stay.
		row, ticket := w.look(t)
		if retry, _ := parseRFC3339Metadata(ticket.Metadata[beadmeta.StartBackoffUntilMetadataKey]); row.Status != "closed" ||
			ticket.Status != "open" || ticket.Assignee != "" || !retry.Equal(until) || ticket.Metadata[beadmeta.StartFailuresMetadataKey] != "4" {
			t.Fatalf("the refused worker's row is %q, its ticket %q with assignee %q, %s failures and retry time %v, want a closed row and an open ticket with 4 and %v",
				row.Status, ticket.Status, ticket.Assignee, ticket.Metadata[beadmeta.StartFailuresMetadataKey], retry, until)
		}
	})
}

// TestRefusedWorkersGiveNoMorePlacesThanTicketsNeed: both places of the pool are
// taken when another ticket comes in the fourth wait. It costs one waiting worker
// its place at most, and none when the colleague's comes free anyway.
func TestRefusedWorkersGiveNoMorePlacesThanTicketsNeed(t *testing.T) {
	for _, tc := range []struct {
		name      string
		colleague func(t *testing.T, w *stoppedWorker, id, session string)
		retired   int
	}{
		{"the colleague waits for a retry too", func(t *testing.T, w *stoppedWorker, id, session string) {
			w.stop(t, id, session)
			ticket := createRoutedReadyBeadForReplacement(t, w.work, "worker", "colleague's").ID
			w.assign(t, ticket, "in_progress", id)
			w.set(t, ticket, map[string]string{beadmeta.StartBackoffUntilMetadataKey: time.Now().Add(time.Hour).UTC().Format(time.RFC3339)})
			row, err := w.store.Get(id)
			if err != nil {
				t.Fatal(err)
			}
			w.set(t, id, map[string]string{
				beadmeta.TriggerBeadIDMetadataKey: ticket,
				"state_reason":                    unlaunchedStartReason(row.Metadata["generation"]),
			})
		}, 1},
		{"the colleague has stopped without a ticket", func(t *testing.T, w *stoppedWorker, id, session string) {
			w.stop(t, id, session)
		}, 0},
		{"the colleague drains", func(t *testing.T, w *stoppedWorker, id, _ string) {
			w.set(t, id, map[string]string{"state": "draining"})
		}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newStoppedWorker(t, "")
				w.gate.only = w.ticket
				w.refuse(t)
				colleague := w.colleague(t)
				row, err := w.store.Get(colleague)
				if err != nil {
					t.Fatal(err)
				}
				tc.colleague(t, w, colleague, row.Metadata["session_name"])
				createRoutedReadyBeadForReplacement(t, w.work, "worker", "other")

				w.tick(t, 65*time.Second)
				retired := 0
				for _, id := range []string{w.id, colleague} {
					if row, err = w.store.Get(id); err != nil {
						t.Fatal(err)
					}
					if row.Status == "closed" && row.Metadata["state_reason"] != "" {
						retired++
					}
				}
				if retired != tc.retired {
					t.Fatalf("%d waiting workers were retired, want %d\n%s", retired, tc.retired, w.log.String())
				}
				if retired == 0 {
					w.wantKept(t, "after the pass")
				}
			})
		})
	}
}

// stop ends a worker's runtime and puts its row to sleep.
func (w *stoppedWorker) stop(t *testing.T, id, session string) {
	t.Helper()
	if err := w.sp.Stop(session); err != nil {
		t.Fatal(err)
	}
	if err := sessionFrontDoor(w.store).Sleep(id, string(sessionpkg.SleepReasonCityStop), time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
}

// TestDispatchStatusNamesTheRetryOfARefusedWorker: the worker sleeps through the
// rest of the fourth wait and is started again after it. gc dispatch status names
// that retry for its ticket, and neither it nor the health file sends anybody to
// take the ticket away from the worker.
func TestDispatchStatusNamesTheRetryOfARefusedWorker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newStoppedWorker(t, "")
		w.set(t, w.ticket, map[string]string{dispatchAtMetadataKey: time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)}) // long overdue
		until := w.refuse(t)
		w.tick(t, 65*time.Second)
		w.wantKept(t, "65 seconds into the wait")
		if row, _ := w.look(t); row.Metadata["state"] != "asleep" {
			t.Fatalf("the worker is %q, want it asleep", row.Metadata["state"])
		}
		status := func(now time.Time) (string, dispatchHealthItem) {
			opts := truthOptions(t, w.cr.cfg, w.store)
			opts.Now = now
			health, _, err := buildDispatchHealth(opts)
			if err != nil || len(health.Items) != 1 {
				t.Fatalf("health items = %+v, %v, want the ticket's", health.Items, err)
			}
			return strings.Join(truthStatus(t, opts), "\n"), health.Items[0]
		}

		started := fmt.Sprintf("in progress: %s under %s (asleep); start failed 4 times: ", w.ticket, w.id)
		for _, tc := range []struct {
			when, want string
			now        time.Time
		}{
			{"in the wait", "; next try " + until.UTC().Format(time.RFC3339), time.Now()},
			{"after the wait, before the pass that starts it", "changed definition with /hooks", until.Add(5 * time.Second)},
		} {
			lines, item := status(tc.now)
			if !strings.HasPrefix(lines, started) || !strings.HasSuffix(lines, tc.want) {
				t.Fatalf("%s gc dispatch status says %q, want %q ... %q", tc.when, lines, started, tc.want)
			}
			if item.Reason != string(dispatchReasonStartFailed) || item.Action != "inspect start error" || item.SessionID != w.id {
				t.Fatalf("%s the health item is %+v, want the failed start of %s and no advice to reassign", tc.when, item, w.id)
			}
		}

		// A sling of the ticket to its own pool waits for that start.
		_, ticket := w.look(t)
		due := dispatchExplanation{Reason: dispatchReasonStartFailed}
		if deadline := until.Add(time.Minute); shouldReturnImmediatelyAfterRoute(due, ticket, deadline) {
			t.Fatal("in the wait: the sling gives up before the worker's next start")
		}
		if !shouldReturnImmediatelyAfterRoute(due, ticket, until.Add(-time.Second)) {
			t.Fatal("in the wait: the sling waits for a start that comes after its own bound")
		}
		<-time.After(time.Until(until) + time.Second)
		if shouldReturnImmediatelyAfterRoute(due, ticket, time.Now().Add(time.Minute)) {
			t.Fatal("after the wait: the sling gives up when the worker's next start is due")
		}

		// A worker that no start waits for is gone, as ever.
		w.set(t, w.id, map[string]string{"state_reason": ""})
		if lines, item := status(time.Now()); !strings.HasPrefix(lines, "holder_gone: "+w.ticket) || item.Action != "reopen or reassign" {
			t.Fatalf("without the refusal's mark: status %q, health item %+v, want holder_gone", lines, item)
		}
	})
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
