package main

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/session/sessiontest"
)

// The tests in this file pin one invariant of the session registry: the
// session_key on a session bead is either empty or the --session-id the running
// process was launched with. Never a key that no process was given, because
// every reader of the registry (transcript lookup, the model watchdog) then
// looks for a transcript that can never exist.
//
// The order that broke it in production: a start that died with a stale key was
// relaunched keyless by the retry path (session_key cleared, no --session-id),
// then the reconciler's next start pass minted a fresh key in prepare, found
// that keyless runtime already up, adopted it, and kept the key it had minted.

const unlaunchedKeySessionName = "wendy"

func keyedClaudeTemplateParams(workDir string) TemplateParams {
	return TemplateParams{
		TemplateName: "wendy",
		SessionName:  unlaunchedKeySessionName,
		Command:      "claude --dangerously-skip-permissions",
		WorkDir:      workDir,
		ResolvedProvider: &config.ResolvedProvider{
			Name:          "claude",
			ResumeFlag:    "--resume",
			ResumeStyle:   "flag",
			SessionIDFlag: "--session-id",
		},
	}
}

func createAsleepSessionBead(t *testing.T, store beads.Store, sessionKey string) beads.Bead {
	t.Helper()
	b, err := store.Create(beads.Bead{
		Title:  "wendy",
		Type:   sessionBeadType,
		Labels: []string{sessionBeadLabel, "agent:wendy"},
		Metadata: map[string]string{
			"template":     "wendy",
			"session_name": unlaunchedKeySessionName,
			"state":        "asleep",
			"session_key":  sessionKey,
		},
	})
	if err != nil {
		t.Fatalf("creating session bead: %v", err)
	}
	return b
}

// startKeylessRuntime stands in for the process the stale-key retry launched:
// already up, started with no --session-id. It carries the bead's identity, as
// any gc-launched runtime does, so the start pass's warm-reuse branch adopts it.
func startKeylessRuntime(t *testing.T, sp *runtime.Fake, sessionID string) {
	t.Helper()
	if err := sp.Start(context.Background(), unlaunchedKeySessionName, runtime.Config{Command: "claude --dangerously-skip-permissions"}); err != nil {
		t.Fatalf("starting the keyless runtime: %v", err)
	}
	if err := sp.SetMeta(unlaunchedKeySessionName, "GC_SESSION_ID", sessionID); err != nil {
		t.Fatalf("SetMeta GC_SESSION_ID: %v", err)
	}
}

func adoptLiveRuntimeIdentity(t *testing.T, sp *runtime.Fake, prepared *preparedStart) {
	t.Helper()
	if err := sp.SetMeta(unlaunchedKeySessionName, "GC_INSTANCE_TOKEN", prepared.candidate.info.InstanceToken); err != nil {
		t.Fatalf("SetMeta GC_INSTANCE_TOKEN: %v", err)
	}
}

func storedSessionKey(t *testing.T, store beads.Store, id string) string {
	t.Helper()
	b, err := store.Get(id)
	if err != nil {
		t.Fatalf("store.Get(%s): %v", id, err)
	}
	return b.Metadata["session_key"]
}

func prepareUnlaunchedKeyCandidate(t *testing.T, store beads.Store, bead beads.Bead) *preparedStart {
	t.Helper()
	prepared, err := prepareStartCandidate(startCandidate{
		info: sessiontest.SeedBead(t, bead),
		tp:   keyedClaudeTemplateParams(t.TempDir()),
	}, &config.City{}, store, &clock.Fake{Time: time.Date(2026, 11, 28, 6, 36, 4, 0, time.UTC)})
	if err != nil {
		t.Fatalf("prepareStartCandidate: %v", err)
	}
	return prepared
}

func runSingleStart(t *testing.T, sp runtime.Provider, store beads.Store, prepared *preparedStart) startResult {
	t.Helper()
	results := executePreparedStartWave(context.Background(), []preparedStart{*prepared}, sp, store, 10*time.Second,
		withStartStabilityWaiter(immediateStartStabilityWaiter))
	if len(results) != 1 {
		t.Fatalf("expected 1 start result, got %d", len(results))
	}
	return results[0]
}

// TestStartPassAdoptingALiveRuntimeDoesNotKeepTheKeyItMinted is the production
// order: the bead's key is empty because the retry path relaunched keyless, the
// start pass mints a key in prepare, then adopts the runtime that is already up.
// The minted key was handed to no process, so it must not stay on the bead.
func TestStartPassAdoptingALiveRuntimeDoesNotKeepTheKeyItMinted(t *testing.T) {
	store := beads.NewMemStore()
	sp := runtime.NewFake()
	bead := createAsleepSessionBead(t, store, "")
	startKeylessRuntime(t, sp, bead.ID)

	prepared := prepareUnlaunchedKeyCandidate(t, store, bead)
	minted := storedSessionKey(t, store, bead.ID)
	if minted == "" {
		t.Fatal("precondition: prepare minted no session_key, so the adopt path is not exercised")
	}
	adoptLiveRuntimeIdentity(t, sp, prepared)

	result := runSingleStart(t, sp, store, prepared)
	if result.err != nil {
		t.Fatalf("start pass over a live runtime: %v", result.err)
	}
	if got := fakeRuntimeCallCount(sp, "Start"); got != 1 {
		t.Fatalf("runtime Start calls = %d, want 1 (the keyless launch only): the start pass must adopt, not launch", got)
	}
	if got := storedSessionKey(t, store, bead.ID); got != "" {
		t.Fatalf("session_key = %q after the start pass adopted a runtime launched with no --session-id; minted %q was given to no process, so the bead must keep the empty key it had", got, minted)
	}
	if got := result.prepared.candidate.info.SessionKey; got != "" {
		t.Fatalf("result twin session_key = %q, want \"\" (coherent with the store)", got)
	}
}

// TestStartPassAdoptingALiveRuntimeRestoresAStaleClearedKey covers the
// stale-resume guard on the same path: prepare clears a key whose transcript is
// not on disk yet and mints another. When the pass then adopts the live runtime,
// the bead must go back to the key it held, not to the fresh one.
func TestStartPassAdoptingALiveRuntimeRestoresAStaleClearedKey(t *testing.T) {
	prevProbe := staleResumeKeyProbe
	staleResumeKeyProbe = func(_, _, _ string) (present, probeable bool) { return false, true }
	t.Cleanup(func() { staleResumeKeyProbe = prevProbe })

	const launchedKey = "0476fecc-c266-471b-a1fa-0b4a83b06258"
	store := beads.NewMemStore()
	sp := runtime.NewFake()
	bead := createAsleepSessionBead(t, store, launchedKey)
	startKeylessRuntime(t, sp, bead.ID)

	prepared := prepareUnlaunchedKeyCandidate(t, store, bead)
	minted := storedSessionKey(t, store, bead.ID)
	if minted == "" || minted == launchedKey {
		t.Fatalf("precondition: prepare should have cleared %q and minted a new key, stored %q", launchedKey, minted)
	}
	adoptLiveRuntimeIdentity(t, sp, prepared)

	result := runSingleStart(t, sp, store, prepared)
	if result.err != nil {
		t.Fatalf("start pass over a live runtime: %v", result.err)
	}
	if got := storedSessionKey(t, store, bead.ID); got != launchedKey {
		t.Fatalf("session_key = %q after adopting a live runtime, want the key the bead held before prepare (%q); minted %q went to no process", got, launchedKey, minted)
	}
}

// TestStartPassAdoptingALiveRuntimeKeepsAKeyAnotherWriterStored makes the
// restore compare-and-swap: when something else stored a key between prepare
// and the adopt (the prime hook recording the provider's own session id), that
// key is the running process's and must survive.
func TestStartPassAdoptingALiveRuntimeKeepsAKeyAnotherWriterStored(t *testing.T) {
	const providerOwnKey = "1a71fb63-0000-4000-8000-000000000000"
	store := beads.NewMemStore()
	sp := runtime.NewFake()
	bead := createAsleepSessionBead(t, store, "")
	startKeylessRuntime(t, sp, bead.ID)

	prepared := prepareUnlaunchedKeyCandidate(t, store, bead)
	adoptLiveRuntimeIdentity(t, sp, prepared)
	if err := store.SetMetadata(bead.ID, "session_key", providerOwnKey); err != nil {
		t.Fatalf("recording the provider's own key: %v", err)
	}

	result := runSingleStart(t, sp, store, prepared)
	if result.err != nil {
		t.Fatalf("start pass over a live runtime: %v", result.err)
	}
	if got := storedSessionKey(t, store, bead.ID); got != providerOwnKey {
		t.Fatalf("session_key = %q, want the key another writer stored after prepare (%q)", got, providerOwnKey)
	}
	if got := result.prepared.candidate.info.SessionKey; got != providerOwnKey {
		t.Fatalf("result twin session_key = %q, want %q (coherent with the store)", got, providerOwnKey)
	}
}

// TestStartPassLaunchingTheRuntimeKeepsTheKeyItGaveIt is the control: when the
// pass launches the process itself, the key it minted is the --session-id that
// process received, and it stays.
func TestStartPassLaunchingTheRuntimeKeepsTheKeyItGaveIt(t *testing.T) {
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
		t.Fatal("session_key is empty after a fresh launch by a provider with a session id flag")
	}
	launched := sp.LastStartConfig(unlaunchedKeySessionName)
	if launched == nil {
		t.Fatal("the start pass launched nothing")
	}
	if !strings.Contains(launched.Command, "--session-id "+key) {
		t.Fatalf("launched command %q does not carry --session-id %s, the key on the bead", launched.Command, key)
	}
}

// TestRecoverRunningPendingCreateDoesNotKeepAKeyItMinted: recovery rebuilds the
// prepared start for a runtime that is already running, so nothing it mints
// reaches a process.
func TestRecoverRunningPendingCreateDoesNotKeepAKeyItMinted(t *testing.T) {
	store := beads.NewMemStore()
	bead, err := store.Create(beads.Bead{
		Title:  "wendy",
		Type:   sessionBeadType,
		Labels: []string{sessionBeadLabel, "agent:wendy"},
		Metadata: map[string]string{
			"template":             "wendy",
			"session_name":         unlaunchedKeySessionName,
			"pending_create_claim": "true",
			"state":                "active",
			"state_reason":         "creation_complete",
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	ok, batch := recoverRunningPendingCreate(sessiontest.SeedBead(t, bead), keyedClaudeTemplateParams(t.TempDir()),
		&config.City{Agents: []config.Agent{{Name: "wendy"}}}, store,
		&clock.Fake{Time: time.Date(2026, 11, 28, 6, 36, 5, 0, time.UTC)}, nil, nil, io.Discard)
	if !ok {
		t.Fatal("recoverRunningPendingCreate returned false, want true")
	}
	if got := storedSessionKey(t, store, bead.ID); got != "" {
		t.Fatalf("session_key = %q after recovering an already-running runtime; recovery launches nothing, so it must not leave a key", got)
	}
	if got, present := batch["session_key"]; present && got != "" {
		t.Fatalf("recovery fold batch carries session_key %q, want none", got)
	}
}

// TestSyncSessionBeadsDoesNotWriteAKeyOntoARunningSession covers both sync
// paths that mint a key: the backfill for an existing keyless bead and the
// create path for a bead adopted over a running runtime. Neither may write a
// key the running process was never given; a bead whose runtime is down still
// gets one for its next start.
func TestSyncSessionBeadsDoesNotWriteAKeyOntoARunningSession(t *testing.T) {
	ds := map[string]TemplateParams{
		"worker": {
			TemplateName: "worker",
			Command:      "claude --dangerously-skip-permissions",
			ResolvedProvider: &config.ResolvedProvider{
				Name: "claude", BuiltinAncestor: "claude",
				ResumeFlag: "--resume", ResumeStyle: "flag",
				SessionIDFlag: "--session-id",
			},
		},
	}
	clk := &clock.Fake{Time: time.Date(2026, 11, 28, 6, 36, 0, 0, time.UTC)}

	t.Run("create path over a running runtime", func(t *testing.T) {
		store := beads.NewMemStore()
		sp := runtime.NewFake()
		_ = sp.Start(context.Background(), "worker", runtime.Config{Command: "claude --dangerously-skip-permissions"})
		var stderr bytes.Buffer
		syncSessionBeads("", store, ds, sp, allConfiguredDS(ds), nil, clk, &stderr, false)
		created := allSessionBeads(t, store)
		if len(created) != 1 {
			t.Fatalf("expected 1 session bead, got %d", len(created))
		}
		if got := created[0].Metadata["session_key"]; got != "" {
			t.Fatalf("session_key = %q on a bead created over a running runtime; that process was never given it", got)
		}
	})

	t.Run("backfill over a running runtime", func(t *testing.T) {
		store := beads.NewMemStore()
		sp := runtime.NewFake()
		var stderr bytes.Buffer
		syncSessionBeads("", store, ds, sp, allConfiguredDS(ds), nil, clk, &stderr, false)
		id := allSessionBeads(t, store)[0].ID
		if err := store.SetMetadata(id, "session_key", ""); err != nil {
			t.Fatalf("clearing session_key: %v", err)
		}
		_ = sp.Start(context.Background(), "worker", runtime.Config{Command: "claude --dangerously-skip-permissions"})

		syncSessionBeads("", store, ds, sp, allConfiguredDS(ds), nil, clk, &stderr, false)
		if got := storedSessionKey(t, store, id); got != "" {
			t.Fatalf("session_key = %q backfilled onto a bead whose runtime is running with no key", got)
		}
	})

	t.Run("backfill for a row whose state says it may be running", func(t *testing.T) {
		store := beads.NewMemStore()
		sp := runtime.NewFake()
		var stderr bytes.Buffer
		syncSessionBeads("", store, ds, sp, allConfiguredDS(ds), nil, clk, &stderr, false)
		id := allSessionBeads(t, store)[0].ID
		if err := store.SetMetadataBatch(id, map[string]string{"session_key": "", "state": "active"}); err != nil {
			t.Fatalf("marking the row active and keyless: %v", err)
		}

		syncSessionBeads("", store, ds, sp, allConfiguredDS(ds), nil, clk, &stderr, false)
		if got := storedSessionKey(t, store, id); got != "" {
			t.Fatalf("session_key = %q backfilled onto a row whose state says its process may be running", got)
		}
	})

	t.Run("backfill while the runtime is down", func(t *testing.T) {
		store := beads.NewMemStore()
		sp := runtime.NewFake()
		var stderr bytes.Buffer
		syncSessionBeads("", store, ds, sp, allConfiguredDS(ds), nil, clk, &stderr, false)
		id := allSessionBeads(t, store)[0].ID
		if err := store.SetMetadata(id, "session_key", ""); err != nil {
			t.Fatalf("clearing session_key: %v", err)
		}

		syncSessionBeads("", store, ds, sp, allConfiguredDS(ds), nil, clk, &stderr, false)
		if got := storedSessionKey(t, store, id); got == "" {
			t.Fatal("session_key was not backfilled for a stopped session; its next start needs one")
		}
	})
}
