package main

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/runtime"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/session/sessiontest"
)

// These tests extend session_key_unlaunched_test.go. A start pass generates the
// session key it would launch with while it prepares, but the key reaches the
// store only once the start has decided to launch a process with it. Until then
// the bead keeps what it held, so a provider hook that runs in between records
// the provider's own id, and a pass that fails, is canceled, or adopts a live
// runtime leaves no key behind. Where a writer does replace a key that another
// writer may have changed, it compares and swaps in one store operation.

// keyOtherWriterStored stands in for a key some other writer (the provider's
// SessionStart hook recording its own session id) stored on the bead.
const keyOtherWriterStored = "00000000-0000-4000-8000-0000000000b1"

// primeHookRecordsProviderID applies the prime hook's capture rule
// (cmd_prime.go, persistPrimeHookProviderSessionKey): the provider's own
// session id is recorded only onto an empty session_key.
func primeHookRecordsProviderID(t *testing.T, store beads.Store, id, providerID string) {
	t.Helper()
	b, err := store.Get(id)
	if err != nil {
		t.Fatalf("hook read of %s: %v", id, err)
	}
	if strings.TrimSpace(b.Metadata["session_key"]) != "" {
		return
	}
	if err := store.SetMetadata(id, "session_key", providerID); err != nil {
		t.Fatalf("hook write of %s: %v", id, err)
	}
}

// TestStartPassAdoptAfterTheHookRanKeepsTheProviderOwnID is the order seen on
// 11/28: the retry path relaunched the session keyless, the reconciler's start
// pass prepared a key, the keyless process's SessionStart hook ran, and only
// then did the pass find the runtime up and adopt it. The hook must have seen
// the empty key the running process holds, so the bead ends with the
// provider's own id, not empty and not the prepared key.
func TestStartPassAdoptAfterTheHookRanKeepsTheProviderOwnID(t *testing.T) {
	store := beads.NewMemStore()
	sp := runtime.NewFake()
	bead := createAsleepSessionBead(t, store, "")
	startKeylessRuntime(t, sp, bead.ID)

	prepared := prepareUnlaunchedKeyCandidate(t, store, bead)
	adoptLiveRuntimeIdentity(t, sp, prepared)
	primeHookRecordsProviderID(t, store, bead.ID, keyOtherWriterStored)

	result := runSingleStart(t, sp, store, prepared)
	if result.err != nil {
		t.Fatalf("start pass over a live runtime: %v", result.err)
	}
	if got := fakeRuntimeCallCount(sp, "Start"); got != 1 {
		t.Fatalf("runtime Start calls = %d, want 1 (the keyless launch only): the pass must adopt", got)
	}
	if got := storedSessionKey(t, store, bead.ID); got != keyOtherWriterStored {
		t.Fatalf("session_key = %q, want the provider's own id %q that its hook recorded while the pass was preparing", got, keyOtherWriterStored)
	}
	if got := result.prepared.candidate.info.SessionKey; got != keyOtherWriterStored {
		t.Fatalf("result twin session_key = %q, want %q (coherent with the store)", got, keyOtherWriterStored)
	}
}

// forkWithoutSupportBead returns a keyless session bead that asks for a fork
// launch the claude provider config below cannot make: buildPreparedStart
// rejects it after the point where it generates the key.
func forkWithoutSupportBead(t *testing.T, store beads.Store, extra map[string]string) beads.Bead {
	t.Helper()
	meta := map[string]string{
		"template":                         "wendy",
		"session_name":                     unlaunchedKeySessionName,
		"state":                            "asleep",
		beadmeta.BrainParentSIDMetadataKey: "00000000-0000-4000-8000-0000000000f0",
	}
	for k, v := range extra {
		meta[k] = v
	}
	b, err := store.Create(beads.Bead{
		Title:    "wendy",
		Type:     sessionBeadType,
		Labels:   []string{sessionBeadLabel, "agent:wendy"},
		Metadata: meta,
	})
	if err != nil {
		t.Fatalf("creating session bead: %v", err)
	}
	return b
}

// TestPassThatFailsAfterPrepareLeavesNoKey: a pass whose prepare fails after
// the key was generated launches nothing, so no key may stay on the bead.
func TestPassThatFailsAfterPrepareLeavesNoKey(t *testing.T) {
	clk := &clock.Fake{Time: time.Date(2026, 11, 28, 6, 36, 4, 0, time.UTC)}

	t.Run("start pass", func(t *testing.T) {
		store := beads.NewMemStore()
		bead := forkWithoutSupportBead(t, store, nil)
		_, err := prepareStartCandidate(startCandidate{
			info: sessiontest.SeedBead(t, bead),
			tp:   keyedClaudeTemplateParams(t.TempDir()),
		}, &config.City{}, store, clk)
		if err == nil || !strings.Contains(err.Error(), "fork") {
			t.Fatalf("prepareStartCandidate error = %v, want the fork-launch rejection", err)
		}
		if got := storedSessionKey(t, store, bead.ID); got != "" {
			t.Fatalf("session_key = %q after a prepare that failed; no process was launched with it", got)
		}
	})

	t.Run("recovery of a running pending create", func(t *testing.T) {
		store := beads.NewMemStore()
		bead := forkWithoutSupportBead(t, store, map[string]string{
			"pending_create_claim": "true",
			"state":                "active",
			"state_reason":         "creation_complete",
		})
		ok, _ := recoverRunningPendingCreate(sessiontest.SeedBead(t, bead), keyedClaudeTemplateParams(t.TempDir()),
			&config.City{Agents: []config.Agent{{Name: "wendy"}}}, store, clk, nil, nil, io.Discard)
		if ok {
			t.Fatal("recoverRunningPendingCreate returned true for a fork launch the provider cannot make")
		}
		if got := storedSessionKey(t, store, bead.ID); got != "" {
			t.Fatalf("session_key = %q after a recovery whose prepare failed; it launches nothing", got)
		}
	})
}

// TestStartWaveCanceledAfterPrepareLeavesNoKey: the wave returns when its
// context is canceled between prepare and start, so nothing is launched and
// nothing prepare generated may stay on the bead.
func TestStartWaveCanceledAfterPrepareLeavesNoKey(t *testing.T) {
	store := beads.NewMemStore()
	sp := runtime.NewFake()
	bead := createAsleepSessionBead(t, store, "")
	tp := keyedClaudeTemplateParams(t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	woken := executePlannedStarts(
		ctx,
		[]startCandidate{{info: sessiontest.SeedBead(t, bead), tp: tp, order: 0}},
		&config.City{},
		map[string]TemplateParams{"wendy": tp},
		sp,
		store,
		"",
		&clock.Fake{Time: time.Date(2026, 11, 28, 6, 36, 4, 0, time.UTC)},
		events.Discard,
		5*time.Second,
		io.Discard,
		io.Discard,
		withStartStabilityWaiter(immediateStartStabilityWaiter),
		// The resolver runs inside prepare; canceling there lands the cancel
		// between prepare and the start of the wave.
		withTaskWorkDirResolver(func(startCandidate, *config.City) string {
			cancel()
			return ""
		}),
	)
	if woken != 0 {
		t.Fatalf("woken = %d, want 0 for a canceled wave", woken)
	}
	if got := fakeRuntimeCallCount(sp, "Start"); got != 0 {
		t.Fatalf("runtime Start calls = %d, want 0 for a canceled wave", got)
	}
	if got := storedSessionKey(t, store, bead.ID); got != "" {
		t.Fatalf("session_key = %q after a wave canceled between prepare and start; no process was launched with it", got)
	}
}

// sessionKeyWriteRaceStore lands another writer's session_key on a bead just
// before the next session_key write this process makes to it, whether that
// write is a plain metadata write or a compare-and-swap. It models a writer
// that stores a key after a restore decided what to write and before its
// write reached the store.
type sessionKeyWriteRaceStore struct {
	beads.Store
	mu    sync.Mutex
	armed string
	key   string
}

func (s *sessionKeyWriteRaceStore) arm(id, key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.armed, s.key = id, key
}

func (s *sessionKeyWriteRaceStore) landFirst(id string, writesSessionKey bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !writesSessionKey || s.armed == "" || s.armed != id {
		return nil
	}
	s.armed = ""
	return s.Store.SetMetadata(id, "session_key", s.key)
}

func (s *sessionKeyWriteRaceStore) SetMetadata(id, key, value string) error {
	if err := s.landFirst(id, key == "session_key"); err != nil {
		return err
	}
	return s.Store.SetMetadata(id, key, value)
}

func (s *sessionKeyWriteRaceStore) SetMetadataBatch(id string, kvs map[string]string) error {
	_, writesKey := kvs["session_key"]
	if err := s.landFirst(id, writesKey); err != nil {
		return err
	}
	return s.Store.SetMetadataBatch(id, kvs)
}

func (s *sessionKeyWriteRaceStore) CompareAndSetMetadataKey(id, key, expected, next string) (bool, error) {
	if err := s.landFirst(id, key == "session_key"); err != nil {
		return false, err
	}
	writer, ok := beads.MetadataCASWriterFor(s.Store)
	if !ok {
		return false, beads.ErrConditionalWriteUnsupported
	}
	return writer.CompareAndSetMetadataKey(id, key, expected, next)
}

// TestRestoreOfAReusedKeyKeepsAKeyWrittenInsideItsWindow: when a start adopts
// a live runtime after prepare cleared a stale key, the restore puts the old
// key back only while the bead still holds what this pass left there. A key
// another writer stored after the restore decided to write, and before its
// write landed, is newer and must survive.
func TestRestoreOfAReusedKeyKeepsAKeyWrittenInsideItsWindow(t *testing.T) {
	prevProbe := staleResumeKeyProbe
	staleResumeKeyProbe = func(_, _, _ string) (present, probeable bool) { return false, true }
	t.Cleanup(func() { staleResumeKeyProbe = prevProbe })

	const heldKey = "00000000-0000-4000-8000-0000000000a1"
	store := &sessionKeyWriteRaceStore{Store: beads.NewMemStore()}
	sp := runtime.NewFake()
	bead := createAsleepSessionBead(t, store, heldKey)
	startKeylessRuntime(t, sp, bead.ID)

	prepared := prepareUnlaunchedKeyCandidate(t, store, bead)
	adoptLiveRuntimeIdentity(t, sp, prepared)
	store.arm(bead.ID, keyOtherWriterStored)

	result := runSingleStart(t, sp, store, prepared)
	if result.err != nil {
		t.Fatalf("start pass over a live runtime: %v", result.err)
	}
	if got := storedSessionKey(t, store, bead.ID); got != keyOtherWriterStored {
		t.Fatalf("session_key = %q, want %q: the key another writer stored inside the restore's window was overwritten", got, keyOtherWriterStored)
	}
	if got := result.prepared.candidate.info.SessionKey; got != keyOtherWriterStored {
		t.Fatalf("result twin session_key = %q, want %q (coherent with the store)", got, keyOtherWriterStored)
	}
}

// TestStartPassLaunchesNothingWhenTheKeyChangedAfterPrepare: the runtime is
// down, but another writer stored a key after prepare generated one. The
// prepared command carries a key the bead no longer holds, so the pass must
// not launch it, must keep the newer key, and must not count a wake failure.
func TestStartPassLaunchesNothingWhenTheKeyChangedAfterPrepare(t *testing.T) {
	store := beads.NewMemStore()
	sp := runtime.NewFake()
	bead := createAsleepSessionBead(t, store, "")

	prepared := prepareUnlaunchedKeyCandidate(t, store, bead)
	if err := store.SetMetadata(bead.ID, "session_key", keyOtherWriterStored); err != nil {
		t.Fatalf("storing the other writer's key: %v", err)
	}

	result := runSingleStart(t, sp, store, prepared)
	if got := fakeRuntimeCallCount(sp, "Start"); got != 0 {
		t.Fatalf("runtime Start calls = %d, want 0: the prepared command carries a key the bead no longer holds", got)
	}
	if result.err != nil {
		t.Fatalf("start result error = %v, want none (a deferred pass, not a wake failure)", result.err)
	}
	if !startOutcomeDefersCommit(result.outcome) {
		t.Fatalf("start outcome = %q, want one that defers the commit", result.outcome)
	}
	if got := storedSessionKey(t, store, bead.ID); got != keyOtherWriterStored {
		t.Fatalf("session_key = %q, want the newer key %q", got, keyOtherWriterStored)
	}
	if got := result.prepared.candidate.info.SessionKey; got != keyOtherWriterStored {
		t.Fatalf("result twin session_key = %q, want %q (coherent with the store)", got, keyOtherWriterStored)
	}
}

// TestStartPassLaunchStoresTheKeyItsCommandAndEnvCarry is a control: a pass
// that launches stores the key it generated, and the process receives that
// same key in its command and in GC_SESSION_KEY.
func TestStartPassLaunchStoresTheKeyItsCommandAndEnvCarry(t *testing.T) {
	store := beads.NewMemStore()
	sp := runtime.NewFake()
	bead := createAsleepSessionBead(t, store, "")

	prepared := prepareUnlaunchedKeyCandidate(t, store, bead)
	result := runSingleStart(t, sp, store, prepared)
	if result.err != nil {
		t.Fatalf("fresh start: %v", result.err)
	}
	key := storedSessionKey(t, store, bead.ID)
	if key == "" {
		t.Fatal("session_key is empty after a launch by a provider with a session id flag")
	}
	launched := sp.LastStartConfig(unlaunchedKeySessionName)
	if launched == nil {
		t.Fatal("the start pass launched nothing")
	}
	if !strings.Contains(launched.Command, "--session-id "+key) {
		t.Fatalf("launched command %q does not carry --session-id %s, the key on the bead", launched.Command, key)
	}
	if got := launched.Env["GC_SESSION_KEY"]; got != key {
		t.Fatalf("launched GC_SESSION_KEY = %q, want %q, the key on the bead", got, key)
	}
	if got := result.prepared.candidate.info.SessionKey; got != key {
		t.Fatalf("result twin session_key = %q, want %q (coherent with the store)", got, key)
	}
}

// diesOnceAfterStartProvider launches normally but the first process it
// launches is gone by the time anyone looks: the shape of a provider that
// exits during startup.
type diesOnceAfterStartProvider struct {
	*runtime.Fake
	died     bool
	commands []string
}

func (p *diesOnceAfterStartProvider) Start(ctx context.Context, name string, cfg runtime.Config) error {
	p.commands = append(p.commands, cfg.Command)
	if err := p.Fake.Start(ctx, name, cfg); err != nil {
		return err
	}
	if !p.died {
		p.died = true
		return p.Stop(name)
	}
	return nil
}

// TestStartPassLaunchThatDiesIsRetriedWithoutTheKey is a control: the
// session layer's stale-key recovery still sees the key the start pass stored
// for its launch, so a first launch that dies at once is relaunched without
// that key, and the bead names no key the relaunch was not given.
func TestStartPassLaunchThatDiesIsRetriedWithoutTheKey(t *testing.T) {
	store := beads.NewMemStore()
	sp := &diesOnceAfterStartProvider{Fake: runtime.NewFake()}
	bead, err := store.Create(beads.Bead{
		Title:  "wendy",
		Type:   sessionBeadType,
		Labels: []string{sessionBeadLabel, "agent:wendy"},
		Metadata: map[string]string{
			"template":        "wendy",
			"session_name":    unlaunchedKeySessionName,
			"state":           "asleep",
			"resume_flag":     "--resume",
			"session_id_flag": "--session-id",
		},
	})
	if err != nil {
		t.Fatalf("creating session bead: %v", err)
	}

	prepared := prepareUnlaunchedKeyCandidate(t, store, bead)
	results := executePreparedStartWave(context.Background(), []preparedStart{*prepared}, sp, store, 10*time.Second,
		withStartStabilityWaiter(immediateStartStabilityWaiter),
		withSessionStaleKeyDetectionWaiter(immediateSessionStaleKeyDetectionWaiter))
	if len(results) != 1 {
		t.Fatalf("expected 1 start result, got %d", len(results))
	}
	if results[0].err != nil {
		t.Fatalf("start pass: %v", results[0].err)
	}
	if len(sp.commands) != 2 {
		t.Fatalf("runtime saw %d launches %q, want the dying first launch and one relaunch by the session layer", len(sp.commands), sp.commands)
	}
	first, relaunch := sp.commands[0], sp.commands[1]
	minted := sessionIDFlagArg(first)
	if minted == "" {
		t.Fatalf("first launch %q carries no --session-id", first)
	}
	if strings.Contains(relaunch, minted) {
		t.Fatalf("relaunch %q still names the key %q of the launch that died", relaunch, minted)
	}
	stored := storedSessionKey(t, store, bead.ID)
	if stored != "" && stored != sessionIDFlagArg(relaunch) {
		t.Fatalf("session_key = %q, but the relaunch got %q (command %q)", stored, sessionIDFlagArg(relaunch), relaunch)
	}
}

func sessionIDFlagArg(command string) string {
	fields := strings.Fields(command)
	for i, field := range fields {
		if field == "--session-id" && i+1 < len(fields) {
			return fields[i+1]
		}
	}
	return ""
}

// relaunchWithStaleKeyEnv builds the launch-only-drift shape of
// setupLaunchDriftResumeEnv for a session whose key has no transcript on disk:
// prepare clears that key and generates a fresh one for the relaunch, which
// then carries --session-id with it. It returns the env, the desired params,
// the session and the drift hashes relaunchAgentForLaunchDrift takes.
func relaunchWithStaleKeyEnv(t *testing.T, priorKey string) (*reconcilerTestEnv, TemplateParams, beads.Bead, [4]string) {
	t.Helper()
	prevProbe := staleResumeKeyProbe
	staleResumeKeyProbe = func(_, _, _ string) (present, probeable bool) { return false, true }
	t.Cleanup(func() { staleResumeKeyProbe = prevProbe })

	env := newReconcilerTestEnv()
	env.cfg = &config.City{Agents: []config.Agent{{Name: "worker"}}}
	tp := TemplateParams{
		Command:          "claude",
		SessionName:      "worker",
		TemplateName:     "worker",
		InstanceName:     "worker",
		Alias:            "worker",
		Prompt:           "do the work",
		WorkDir:          t.TempDir(),
		ResolvedProvider: forkClaude(),
	}
	env.desiredState["worker"] = tp
	if err := env.sp.Start(context.Background(), "worker", runtime.Config{Command: "claude"}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	session := env.createSessionBead("worker", "worker")
	env.markSessionActive(&session)
	agentCfg := sessionCoreConfigForHashInfo(tp, env.sessionInfo(session.ID))
	oldCfg := agentCfg
	oldCfg.Command = "stale-" + agentCfg.Command
	env.setSessionMetadata(&session, map[string]string{
		"session_key":            priorKey,
		"started_config_hash":    runtime.CoreFingerprint(oldCfg),
		"started_provision_hash": runtime.ProvisionFingerprint(oldCfg),
		"started_launch_hash":    runtime.LaunchFingerprint(oldCfg),
		"started_live_hash":      runtime.LiveFingerprint(agentCfg),
	})
	return env, tp, session, [4]string{
		runtime.CoreFingerprint(oldCfg), runtime.CoreFingerprint(agentCfg),
		runtime.ProvisionFingerprint(oldCfg), runtime.LaunchFingerprint(oldCfg),
	}
}

// callLaunchDriftRelaunch runs the relaunch from snapshot, the session as the
// reconciler last read it.
func callLaunchDriftRelaunch(env *reconcilerTestEnv, tp TemplateParams, snapshot sessionpkg.Info, hashes [4]string) (bool, map[string]string) {
	return relaunchAgentForLaunchDrift(
		context.Background(), env.sp, sessionFrontDoor(env.store), snapshot, "worker",
		tp, "", env.cfg, env.store, hashes[0], hashes[1], hashes[2], hashes[3],
		[]string{"Command"}, env.rec, nil, &env.stdout, &env.stderr,
	)
}

// TestLaunchDriftRelaunchStoresTheKeyItsCommandCarries is a control for the
// warm-box relaunch, the other path that launches from a prepared start: the
// key generated for it is stored once the relaunch is the launch, and it is
// the key the relaunched process gets in its command and GC_SESSION_KEY.
func TestLaunchDriftRelaunchStoresTheKeyItsCommandCarries(t *testing.T) {
	const priorKey = "00000000-0000-4000-8000-0000000000d1"
	env, tp, session, hashes := relaunchWithStaleKeyEnv(t, priorKey)

	if relaunched, _ := callLaunchDriftRelaunch(env, tp, env.sessionInfo(session.ID), hashes); !relaunched {
		t.Fatalf("relaunched = false, want true; stderr=%s", env.stderr.String())
	}
	rc := env.sp.LastRelaunchConfig("worker")
	if rc == nil {
		t.Fatal("no Relaunch config recorded")
	}
	stored := env.sessionInfo(session.ID).SessionKey
	if stored == "" || stored == priorKey {
		t.Fatalf("session_key = %q after the relaunch, want the fresh key it was given", stored)
	}
	if !strings.Contains(rc.Command, "--session-id "+stored) {
		t.Fatalf("Relaunch command %q does not carry --session-id %s, the key on the bead", rc.Command, stored)
	}
	if got := rc.Env["GC_SESSION_KEY"]; got != stored {
		t.Fatalf("Relaunch GC_SESSION_KEY = %q, want %q, the key on the bead", got, stored)
	}
}

// TestLaunchDriftRelaunchThatFailsLeavesNoKeyItCarried: when the warm-box
// relaunch fails, no process received the key generated for it, so the bead
// goes back to the key it held before prepare.
func TestLaunchDriftRelaunchThatFailsLeavesNoKeyItCarried(t *testing.T) {
	const priorKey = "00000000-0000-4000-8000-0000000000d2"
	env, tp, session, hashes := relaunchWithStaleKeyEnv(t, priorKey)
	env.sp.RelaunchErrors["worker"] = errors.New("warm box vanished")

	if relaunched, _ := callLaunchDriftRelaunch(env, tp, env.sessionInfo(session.ID), hashes); relaunched {
		t.Fatalf("relaunched = true, want false for a failed relaunch; stderr=%s", env.stderr.String())
	}
	if got := env.sessionInfo(session.ID).SessionKey; got != priorKey {
		t.Fatalf("session_key = %q after a failed relaunch, want the key the bead held before prepare (%q)", got, priorKey)
	}
}

// TestLaunchDriftRelaunchFailureIsLoggedInOneLine: a relaunch runs pre_start
// too, so its error can carry a command's output with line ends.
func TestLaunchDriftRelaunchFailureIsLoggedInOneLine(t *testing.T) {
	env, tp, session, hashes := relaunchWithStaleKeyEnv(t, "00000000-0000-4000-8000-0000000000d3")
	env.sp.RelaunchErrors["worker"] = errors.New("relaunch: running pre_start: pre_start[0]: setup command timed out after 35s limit; stdout: step one\nstep two")

	if relaunched, _ := callLaunchDriftRelaunch(env, tp, env.sessionInfo(session.ID), hashes); relaunched {
		t.Fatal("relaunched = true, want false for a failed relaunch")
	}
	log := strings.TrimSuffix(env.stderr.String(), "\n")
	if !strings.Contains(log, "step two") || strings.Contains(log, "\n") {
		t.Fatalf("log = %q, want the whole failure in one line", log)
	}
}

// TestLaunchDriftRelaunchAbortLeavesAKeyItDidNotStore: a relaunch decided from
// a snapshot that shows no key generates one, so it is refused as a
// speculative resume and falls back to the full restart. That generated key
// never reached the bead; a key another writer stored there after the
// snapshot (a launch that stored its own key) must survive the fallback, which
// still clears the stale baseline.
func TestLaunchDriftRelaunchAbortLeavesAKeyItDidNotStore(t *testing.T) {
	env, tp, session, hashes := relaunchWithStaleKeyEnv(t, "")
	snapshot := env.sessionInfo(session.ID)
	if err := env.store.SetMetadata(session.ID, "session_key", keyOtherWriterStored); err != nil {
		t.Fatalf("storing the other writer's key: %v", err)
	}

	relaunched, fold := callLaunchDriftRelaunch(env, tp, snapshot, hashes)
	if relaunched {
		t.Fatalf("relaunched = true, want false for a speculative resume key; stderr=%s", env.stderr.String())
	}
	after := env.sessionInfo(session.ID)
	if after.SessionKey != keyOtherWriterStored {
		t.Fatalf("session_key = %q after the fallback, want the key another writer stored (%q)", after.SessionKey, keyOtherWriterStored)
	}
	if after.StartedConfigHash != "" {
		t.Fatalf("started_config_hash = %q, want cleared for the fresh full restart", after.StartedConfigHash)
	}
	if got, present := fold["started_config_hash"]; !present || got != "" {
		t.Fatalf("abort fold started_config_hash = %q (present=%v), want cleared", got, present)
	}
}
