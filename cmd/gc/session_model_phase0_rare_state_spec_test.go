package main

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/session/sessiontest"
)

type capabilityOverrideProvider struct {
	runtime.Provider
	caps     runtime.ProviderCapabilities
	sleepCap runtime.SessionSleepCapability
}

func (p capabilityOverrideProvider) Capabilities() runtime.ProviderCapabilities {
	return p.caps
}

func (p capabilityOverrideProvider) SleepCapability(string) runtime.SessionSleepCapability {
	return p.sleepCap
}

// Phase 0 spec coverage from engdocs/design/session-model-unification.md:
// - Resume vs fresh rematerialization
// - Reconciler Contract / duplicate canonical repair
// - Config Drift and Restart
// - Close/Wake Race Semantics
// - Status and Diagnostics / degraded health rule

func TestPhase0ConfigDrift_ActiveNamedSessionDefersWhenAttached(t *testing.T) {
	// When a named session is attached (actively in use), config-drift
	// should be deferred -- not immediately restarted. See #119.
	env := newReconcilerTestEnv()
	env.cfg = &config.City{
		Workspace: config.Workspace{Name: "test-city"},
		Agents: []config.Agent{{
			Name:              "worker",
			StartCommand:      "new-cmd",
			MaxActiveSessions: intPtr(1),
		}},
		NamedSessions: []config.NamedSession{{
			Template: "worker",
			Mode:     "always",
		}},
	}

	sessionName := config.NamedSessionRuntimeName(env.cfg.Workspace.Name, env.cfg.Workspace, "worker")
	env.desiredState[sessionName] = TemplateParams{
		TemplateName:            "worker",
		InstanceName:            "worker",
		Alias:                   "worker",
		Command:                 "new-cmd",
		ConfiguredNamedIdentity: "worker",
		ConfiguredNamedMode:     "always",
	}

	oldRuntime := runtime.Config{Command: "old-cmd"}
	if err := env.sp.Start(context.Background(), sessionName, oldRuntime); err != nil {
		t.Fatalf("Start(old runtime): %v", err)
	}
	env.sp.SetAttached(sessionName, true)

	session := env.createSessionBead(sessionName, "worker")
	env.markSessionActive(&session)
	env.setSessionMetadata(&session, map[string]string{
		namedSessionMetadataKey:      "true",
		namedSessionIdentityMetadata: "worker",
		namedSessionModeMetadata:     "always",
		"session_key":                "old-provider-conversation",
		"started_config_hash":        runtime.CoreFingerprint(oldRuntime),
		"started_live_hash":          runtime.LiveFingerprint(oldRuntime),
	})

	env.reconcile([]beads.Bead{session})

	// Session should still be running -- config-drift deferred while attached.
	if !env.sp.IsRunning(sessionName) {
		t.Fatal("attached named session was stopped during config-drift; want deferred")
	}
	got, err := env.store.Get(session.ID)
	if err != nil {
		t.Fatalf("Get(%s): %v", session.ID, err)
	}
	// State should NOT be "creating" — config-drift was deferred.
	if got.Metadata["state"] == "creating" {
		t.Fatal("state = creating; config-drift should have been deferred for attached session")
	}
	// started_config_hash should NOT have been cleared.
	if got.Metadata["started_config_hash"] == "" {
		t.Fatal("started_config_hash was cleared during deferred config-drift; want preserved")
	}
}

func TestPhase0ConfigDrift_IdleNamedSessionRestartsInPlaceWithoutCapVacancy(t *testing.T) {
	// When a named session is idle (detached, no recent activity),
	// config-drift should proceed with restart-in-place.
	env := newReconcilerTestEnv()
	env.cfg = &config.City{
		Workspace: config.Workspace{Name: "test-city"},
		Agents: []config.Agent{{
			Name:              "worker",
			StartCommand:      "new-cmd",
			MaxActiveSessions: intPtr(1),
		}},
		NamedSessions: []config.NamedSession{{
			Template: "worker",
			Mode:     "always",
		}},
	}

	sessionName := config.NamedSessionRuntimeName(env.cfg.Workspace.Name, env.cfg.Workspace, "worker")
	env.desiredState[sessionName] = TemplateParams{
		TemplateName:            "worker",
		InstanceName:            "worker",
		Alias:                   "worker",
		Command:                 "new-cmd",
		ConfiguredNamedIdentity: "worker",
		ConfiguredNamedMode:     "always",
	}

	oldRuntime := runtime.Config{Command: "old-cmd"}
	if err := env.sp.Start(context.Background(), sessionName, oldRuntime); err != nil {
		t.Fatalf("Start(old runtime): %v", err)
	}
	// NOT attached, no recent activity -- session is idle.

	session := env.createSessionBead(sessionName, "worker")
	env.markSessionActive(&session)
	env.setSessionMetadata(&session, map[string]string{
		namedSessionMetadataKey:      "true",
		namedSessionIdentityMetadata: "worker",
		namedSessionModeMetadata:     "always",
		"session_key":                "old-provider-conversation",
		"started_config_hash":        runtime.CoreFingerprint(oldRuntime),
		"started_live_hash":          runtime.LiveFingerprint(oldRuntime),
	})

	env.reconcile([]beads.Bead{session})

	all, err := env.store.ListByLabel(sessionBeadLabel, 0)
	if err != nil {
		t.Fatalf("ListByLabel(session): %v", err)
	}
	if len(all) != 1 {
		t.Fatalf("session bead count = %d, want same single bead during restart; beads=%v", len(all), all)
	}
	if all[0].ID != session.ID {
		t.Fatalf("restart used bead %q, want in-place restart on %q", all[0].ID, session.ID)
	}
	if all[0].Status != "open" {
		t.Fatalf("status = %q, want open while live restart is in progress", all[0].Status)
	}
	if got := all[0].Metadata["state"]; got != "active" {
		t.Fatalf("state = %q, want active after same-tick config-drift restart", got)
	}
	if got := all[0].Metadata["started_config_hash"]; got == "" || got == runtime.CoreFingerprint(oldRuntime) {
		t.Fatalf("started_config_hash = %q, want non-empty fresh config hash", got)
	}
	if got := all[0].Metadata["continuation_reset_pending"]; got != "" {
		t.Fatalf("continuation_reset_pending = %q, want cleared after same-tick wake", got)
	}
}

// TestPhase0ConfigDrift_UnresolvedNamedSessionIsLeftAsItIs holds that a pass that
// cannot read the city's Claude settings leaves a named session alone: with no
// template there is nothing to compare its hashes with. A folder in the place of
// hooks/claude.json gives a read error that lasts on every system.
func TestPhase0ConfigDrift_UnresolvedNamedSessionIsLeftAsItIs(t *testing.T) {
	const identity = "worker"
	for _, tc := range []struct {
		name     string
		mode     string
		running  bool
		meta     map[string]string
		draining bool
		// once the file can be read again
		stops    int
		started  int
		resets   []string // the metadata an ordinary pass does not keep
		restarts bool     // a changed configuration restarts it
	}{
		{name: "running, detached and idle", mode: "always", running: true, restarts: true},
		{name: "asleep", mode: "always", started: 1},
		{name: "asleep, on demand", mode: "on_demand"},
		{
			name: "ended by itself, on demand", mode: "on_demand", meta: map[string]string{"state": "active"},
			resets: []string{"session_key", "started_config_hash"},
		},
		{
			name: "a restart was asked for", mode: "always", running: true, meta: map[string]string{"restart_requested": "true"},
			stops: 1, started: 1, resets: []string{"session_key"},
		},
		{
			name: "suspended, its drain past the deadline", mode: "always", running: true, draining: true,
			meta: map[string]string{"sleep_intent": "user-hold", "held_until": "2099-01-01T00:00:00Z"}, stops: 1,
		},
		{
			name: "in the queue for its start, for longer than a create may age", mode: "always", started: 1,
			meta: map[string]string{
				"state": "start-pending", "pending_create_claim": "true",
				"pending_create_started_at": "2026-03-08T11:49:00Z", "start_queued_at": "2026-03-08T11:49:00Z",
			},
		},
		{
			name: "ended while its stop was pending", mode: "always",
			meta: map[string]string{"state": "draining", "state_reason": sessionpkg.DrainAckStopPendingReason},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probe := staleResumeKeyProbe
			staleResumeKeyProbe = func(string, string, string) (bool, bool) { return true, true }
			t.Cleanup(func() { staleResumeKeyProbe = probe })
			t.Setenv("GC_CONVERGE_SHADOW", "1")
			shadow := convergeShadowMetrics
			t.Cleanup(func() { convergeShadowMetrics = shadow })
			env := newReconcilerTestEnv()
			env.cfg = &config.City{
				Workspace:     config.Workspace{Name: "test-city"},
				Providers:     map[string]config.ProviderSpec{"claude": {Command: "echo", PromptMode: "arg"}},
				Agents:        []config.Agent{{Name: identity, Provider: "claude", MaxActiveSessions: intPtr(1)}},
				NamedSessions: []config.NamedSession{{Template: identity, Mode: tc.mode}},
			}
			cityPath := t.TempDir()
			hookFile := filepath.Join(cityPath, "hooks", "claude.json")
			sessionName := config.NamedSessionRuntimeName(env.cfg.Workspace.Name, env.cfg.Workspace, identity)
			session := env.createSessionBead(sessionName, identity)
			env.setSessionMetadata(&session, map[string]string{
				namedSessionMetadataKey:      "true",
				namedSessionIdentityMetadata: identity,
				namedSessionModeMetadata:     tc.mode,
				"session_key":                "own-conversation",
			})
			if tc.running {
				env.markSessionActive(&session)
				if err := env.sp.Start(t.Context(), sessionName, runtime.Config{Command: "echo"}); err != nil {
					t.Fatal(err)
				}
			}
			env.setSessionMetadata(&session, tc.meta)
			if tc.draining {
				now := env.clk.Now()
				env.dt.set(session.ID, &drainState{reason: "user-hold", generation: 1, startedAt: now.Add(-time.Hour), deadline: now.Add(-time.Minute)})
			}

			resolve := func() TemplateParams {
				t.Helper()
				info := env.sessionInfo(session.ID)
				tp, _, err := resolvePreservedConfiguredNamedSessionTemplate(cityPath, "", env.cfg, env.sp, env.store, []sessionpkg.Info{info}, info, env.clk, &env.stderr)
				if err != nil {
					t.Fatalf("resolving the template: %v", err)
				}
				return tp
			}
			started := sessionCoreConfigForHashInfo(resolve(), env.sessionInfo(session.ID))
			env.setSessionMetadata(&session, map[string]string{
				"started_config_hash": runtime.CoreFingerprint(started),
				"started_live_hash":   runtime.LiveFingerprint(started),
			})
			row := func() beads.Bead {
				t.Helper()
				got, err := env.store.Get(session.ID)
				if err != nil {
					t.Fatal(err)
				}
				return got
			}
			pass := func() {
				env.stderr.Reset()
				reconcileSessionBeadsAtPath(t.Context(), cityPath, []beads.Bead{row()}, env.desiredState,
					configuredSessionNames(env.cfg, "", env.store), env.cfg, env.sp, env.store, newDrainOps(env.sp), nil, nil, nil, env.dt,
					nil, false, nil, "", nil, env.clk, env.rec, 0, 0, &env.stdout, &env.stderr, env.startOptions...)
			}

			if err := os.MkdirAll(hookFile, 0o755); err != nil {
				t.Fatal(err)
			}
			before, starts := row(), env.sp.CountCalls("Start", sessionName)
			for range 2 {
				convergeShadowMetrics = newConvergeShadowCounters()
				pass()
				if snap := convergeShadowMetrics.snapshot(); snap.SessionsEvaluated != 0 || snap.survivingDivergences() != 0 {
					t.Errorf("the shadow compared a session the pass decided nothing about: %s", snap.operatorSummary())
				}
				if got := env.sp.CountCalls("Stop", sessionName); got != 0 {
					t.Fatalf("a pass without a template stopped the session %d times\n%s", got, env.stderr.String())
				}
				if got := env.sp.CountCalls("Start", sessionName); got != starts {
					t.Fatalf("a pass without a template started the session\n%s", env.stderr.String())
				}
				if after := row(); after.Status != before.Status || !maps.Equal(after.Metadata, before.Metadata) {
					t.Fatalf("a pass without a template changed the session\nbefore: %v\nafter:  %v\n%s", before.Metadata, after.Metadata, env.stderr.String())
				}
				if got := strings.Count(env.stderr.String(), "resolve preserved named session "+sessionName+": "); got != 1 {
					t.Fatalf("the error of the resolve is in the log %d times, want once\n%s", got, env.stderr.String())
				}
				if ds := env.dt.get(session.ID); (ds != nil) != tc.draining {
					t.Fatalf("drain = %+v, want it as it was", ds)
				}
			}

			if err := os.Remove(hookFile); err != nil {
				t.Fatal(err)
			}
			env.desiredState[sessionName] = resolve()
			pass()
			after := row()
			if after.ID != before.ID || after.Status != "open" {
				t.Fatalf("session %s is %s once the file can be read, want the same open one", after.ID, after.Status)
			}
			if got := env.sp.CountCalls("Stop", sessionName); got != tc.stops {
				t.Errorf("%d stops once the file can be read, want %d\n%s", got, tc.stops, env.stderr.String())
			}
			if got := env.sp.CountCalls("Start", sessionName) - starts; got != tc.started {
				t.Errorf("%d starts once the file can be read, want %d\n%s", got, tc.started, env.stderr.String())
			}
			for _, key := range []string{"session_key", "started_config_hash"} {
				if same := after.Metadata[key] == before.Metadata[key]; same == slices.Contains(tc.resets, key) {
					t.Errorf("%s: %q before, %q once the file can be read\n%s", key, before.Metadata[key], after.Metadata[key], env.stderr.String())
				}
			}
			if !tc.restarts {
				return
			}

			env.cfg.Agents[0].Args = []string{"--changed"}
			env.desiredState[sessionName] = resolve()
			pass()
			if env.sp.CountCalls("Stop", sessionName) != 1 || !env.sp.IsRunning(sessionName) || row().Metadata["started_config_hash"] == before.Metadata["started_config_hash"] {
				t.Errorf("a changed configuration did not restart the session\n%s", env.stderr.String())
			}
		})
	}
}

// keptNamedSession is a configured named session that no desired set names, as
// when its agent is suspended. Its template resolves only while the city's Claude
// settings can be read.
type keptNamedSession struct {
	*reconcilerTestEnv
	cityPath string
	name     string
	id       string
}

func newKeptNamedSession(t *testing.T, running bool, meta map[string]string) keptNamedSession {
	t.Helper()
	const identity = "worker"
	env := newReconcilerTestEnv()
	env.cfg = &config.City{
		Workspace:     config.Workspace{Name: "test-city"},
		Providers:     map[string]config.ProviderSpec{"claude": {Command: "echo", PromptMode: "arg"}},
		Agents:        []config.Agent{{Name: identity, Provider: "claude", MaxActiveSessions: intPtr(1)}},
		NamedSessions: []config.NamedSession{{Template: identity, Mode: "always"}},
	}
	name := config.NamedSessionRuntimeName(env.cfg.Workspace.Name, env.cfg.Workspace, identity)
	session := env.createSessionBead(name, identity)
	env.setSessionMetadata(&session, map[string]string{
		namedSessionMetadataKey:      "true",
		namedSessionIdentityMetadata: identity,
		namedSessionModeMetadata:     "always",
	})
	env.setSessionMetadata(&session, meta)
	if running {
		if err := env.sp.Start(t.Context(), name, runtime.Config{Command: "echo"}); err != nil {
			t.Fatal(err)
		}
	}
	return keptNamedSession{reconcilerTestEnv: env, cityPath: t.TempDir(), name: name, id: session.ID}
}

func (s keptNamedSession) row(t *testing.T) beads.Bead {
	t.Helper()
	got, err := s.store.Get(s.id)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func (s keptNamedSession) resolve(t *testing.T) TemplateParams {
	t.Helper()
	info := s.sessionInfo(s.id)
	tp, _, err := resolvePreservedConfiguredNamedSessionTemplate(s.cityPath, "", s.cfg, s.sp, s.store, []sessionpkg.Info{info}, info, s.clk, &s.stderr)
	if err != nil {
		t.Fatalf("resolving the template: %v", err)
	}
	return tp
}

func (s keptNamedSession) pass(t *testing.T, sp runtime.Provider, store beads.Store) {
	t.Helper()
	s.stderr.Reset()
	reconcileSessionBeadsAtPath(t.Context(), s.cityPath, []beads.Bead{s.row(t)}, s.desiredState,
		configuredSessionNames(s.cfg, "", s.store), s.cfg, sp, store, newDrainOps(sp), nil, nil, nil, s.dt,
		nil, false, nil, "", nil, s.clk, s.rec, 0, 0, &s.stdout, &s.stderr, s.startOptions...)
}

// unlistedStore is a store that answers every read but a list.
type unlistedStore struct{ beads.Store }

func (unlistedStore) List(beads.ListQuery) ([]beads.Bead, error) {
	return nil, errors.New("the list is not to be had")
}

// TestPhase0NamedSession_TriggerMarkOutlivesAPassThatEndsEarly holds when a pass
// empties the trigger mark of a named session whose ticket is blocked: never in a
// pass that ends before it acts on the template, and always before a start, which
// then carries nothing of the mark.
func TestPhase0NamedSession_TriggerMarkOutlivesAPassThatEndsEarly(t *testing.T) {
	const parent = "parent-conversation"
	marks := []string{beadmeta.TriggerBeadIDMetadataKey, beadmeta.TriggerBeadStoreRefMetadataKey, beadmeta.BrainParentSIDMetadataKey}
	for _, tc := range []struct {
		name     string
		running  bool
		unseen   bool // the runtime does not say whether it runs
		unlisted bool // the start cannot look its template up again
		meta     map[string]string
		stderr   string // the words of the exit
		status   string
		emptied  bool
		started  int
	}{
		{
			name: "its stop is pending and its process still runs", running: true, status: "open",
			meta: map[string]string{"state": "draining", "state_reason": sessionpkg.DrainAckStopPendingReason},
		},
		{
			name: "the look at its process fails", running: true, unseen: true, status: "open",
			meta: map[string]string{"state": "active"}, stderr: "liveness observation failed",
		},
		{
			name: "its start has expired and is rolled back", status: "closed", stderr: "rolling back pending create",
			meta: map[string]string{
				"state": "creating", "pending_create_claim": "true",
				"pending_create_started_at": "2026-03-08T11:40:00Z", "last_woke_at": "2026-03-08T11:40:00Z",
			},
		},
		{name: "it runs", running: true, meta: map[string]string{"state": "active"}, status: "open", emptied: true},
		{name: "it is started", status: "open", emptied: true, started: 1},
		{
			name: "it is started from the first look at its template", unlisted: true, status: "open", emptied: true, started: 1,
			stderr: "the list is not to be had",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newKeptNamedSession(t, tc.running, tc.meta)
			blocked := true
			ticket, err := s.store.Create(beads.Bead{Title: "blocked work", Status: "open", IsBlocked: &blocked})
			if err != nil {
				t.Fatal(err)
			}
			session := s.row(t)
			s.setSessionMetadata(&session, map[string]string{
				beadmeta.TriggerBeadIDMetadataKey:       ticket.ID,
				beadmeta.TriggerBeadStoreRefMetadataKey: "city:test-city",
				beadmeta.BrainParentSIDMetadataKey:      parent,
			})
			before, starts := s.row(t), s.sp.CountCalls("Start", s.name)
			var sp runtime.Provider = s.sp
			if tc.unseen {
				sp = &startUnavailableLivenessProvider{Fake: s.sp}
			}
			store := s.store
			if tc.unlisted {
				store = unlistedStore{s.store}
			}

			s.pass(t, sp, store)

			after := s.row(t)
			if after.Status != tc.status || !strings.Contains(s.stderr.String(), tc.stderr) {
				t.Fatalf("the session is %s, want %s, and the log holds %q\n%s", after.Status, tc.status, tc.stderr, s.stderr.String())
			}
			for _, key := range marks {
				want := before.Metadata[key]
				if tc.emptied {
					want = ""
				}
				if got := after.Metadata[key]; got != want {
					t.Errorf("%s = %q after the pass, want %q", key, got, want)
				}
			}
			if got := s.sp.CountCalls("Start", s.name) - starts; got != tc.started {
				t.Fatalf("%d starts, want %d\n%s", got, tc.started, s.stderr.String())
			}
			if tc.started == 0 {
				return
			}
			launch := s.sp.LastStartConfig(s.name)
			if launch == nil {
				t.Fatal("no start on record")
			}
			for key, value := range launch.Env {
				if value == ticket.ID || value == parent || strings.HasPrefix(key, "GC_TRIGGER_") && value != "" {
					t.Errorf("the start carries %s=%s of the emptied mark", key, value)
				}
			}
			if strings.Contains(launch.Command, parent) {
				t.Errorf("the start goes on from the parent conversation: %s", launch.Command)
			}
		})
	}
}

// TestPhase0NamedSession_LateJudgedExitLooksForTheConversation holds that an exit
// a pass could not judge, for want of a template, does not cost the session a
// conversation that is still on disk, nor its churn count, because a later pass
// judges it. Every other exit in the churn band empties the key as before, and
// every other productive run ends the count.
func TestPhase0NamedSession_LateJudgedExitLooksForTheConversation(t *testing.T) {
	const conversation = "own-conversation"
	for _, tc := range []struct {
		name          string
		skipped       bool // ten seconds after the wake a pass cannot read the settings
		gone          bool // the transcript
		seenAlive     bool // between the skipped pass and the end
		wokenAgain    bool // between the skipped pass and the end
		newController bool // started after the wake
		productive    bool // by its age in the pass that judges it
		kept          bool
	}{
		{name: "a pass was skipped", skipped: true, kept: true},
		{name: "a pass was skipped, the transcript is gone", skipped: true, gone: true},
		{name: "no pass was skipped"},
		{name: "a pass was skipped, then the session was seen alive", skipped: true, seenAlive: true},
		{name: "a pass was skipped, then the session was woken again", skipped: true, wokenAgain: true},
		{name: "a pass was skipped, then a new controller came", skipped: true, newController: true, kept: true},
		{name: "a pass was skipped, then the run looks productive", skipped: true, productive: true, kept: true},
		{name: "no pass was skipped, the run was productive", productive: true, kept: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probe := staleResumeKeyProbe
			staleResumeKeyProbe = func(_, _, key string) (bool, bool) { return key == conversation && !tc.gone, true }
			t.Cleanup(func() { staleResumeKeyProbe = probe })
			s := newKeptNamedSession(t, tc.seenAlive, map[string]string{
				"session_key": conversation, "work_dir": t.TempDir(), "churn_count": "1",
			})
			session := s.row(t)
			s.markSessionActive(&session)
			started := sessionCoreConfigForHashInfo(s.resolve(t), s.sessionInfo(s.id))
			s.setSessionMetadata(&session, map[string]string{
				"started_config_hash": runtime.CoreFingerprint(started),
				"started_live_hash":   runtime.LiveFingerprint(started),
			})
			woke := s.clk.Now()

			s.clk.Time = woke.Add(10 * time.Second)
			if tc.skipped {
				hookFile := filepath.Join(s.cityPath, "hooks", "claude.json")
				if err := os.MkdirAll(hookFile, 0o755); err != nil {
					t.Fatal(err)
				}
				s.pass(t, s.sp, s.store)
				if !strings.Contains(s.stderr.String(), "resolve preserved named session "+s.name+": ") {
					t.Fatalf("the template resolved, want a pass without one\n%s", s.stderr.String())
				}
				if err := os.Remove(hookFile); err != nil {
					t.Fatal(err)
				}
			}
			s.desiredState[s.name] = s.resolve(t)
			if tc.seenAlive {
				s.clk.Time = woke.Add(20 * time.Second)
				s.pass(t, s.sp, s.store)
				if err := s.sp.Stop(s.name); err != nil {
					t.Fatal(err)
				}
			}
			if tc.wokenAgain {
				session = s.row(t)
				s.setSessionMetadata(&session, map[string]string{
					"generation": "2", "instance_token": "second-token", "state": "active",
					"last_woke_at": woke.Add(15 * time.Second).Format(time.RFC3339),
				})
			}
			if tc.newController {
				s.dt = newDrainTracker()
				s.startOptions = append(s.startOptions, withControllerStartedAt(woke.Add(40*time.Second)))
			}

			s.clk.Time = woke.Add(time.Minute)
			if tc.productive {
				s.clk.Time = woke.Add(churnProductivityThreshold + 10*time.Second)
			}
			s.pass(t, s.sp, s.store)

			after := s.row(t).Metadata
			if got := after["session_key"] == conversation; got != tc.kept {
				t.Errorf("session_key = %q, want it kept: %t\n%s", after["session_key"], tc.kept, s.stderr.String())
			}
			if tc.productive {
				want := "0"
				if tc.skipped {
					want = "1"
				}
				if after["churn_count"] != want {
					t.Errorf("churn_count = %q, want %q", after["churn_count"], want)
				}
			} else if !tc.newController && after["churn_count"] != "2" && after["wake_attempts"] != "1" {
				t.Errorf("churn_count = %q and wake_attempts = %q, want the exit counted", after["churn_count"], after["wake_attempts"])
			}
		})
	}
}

func TestPhase0ConfigDrift_NamedSessionBoundsRecentActivityDeferral(t *testing.T) {
	// Recent activity is a headless-use signal, but it must not let a live
	// process loop hide one fixed config-drift episode forever.
	env := newReconcilerTestEnv()
	env.cfg = &config.City{
		Workspace: config.Workspace{Name: "test-city"},
		Agents: []config.Agent{{
			Name:         "worker",
			StartCommand: "new-cmd",
		}},
		NamedSessions: []config.NamedSession{{
			Template: "worker",
			Mode:     "always",
		}},
	}

	sessionName := config.NamedSessionRuntimeName(env.cfg.Workspace.Name, env.cfg.Workspace, "worker")
	env.desiredState[sessionName] = TemplateParams{
		TemplateName:            "worker",
		InstanceName:            "worker",
		Alias:                   "worker",
		Command:                 "new-cmd",
		ConfiguredNamedIdentity: "worker",
		ConfiguredNamedMode:     "always",
	}

	oldRuntime := runtime.Config{Command: "old-cmd"}
	if err := env.sp.Start(context.Background(), sessionName, oldRuntime); err != nil {
		t.Fatalf("Start(old runtime): %v", err)
	}
	// NOT attached, but has recent activity (30 seconds ago).
	env.sp.SetActivity(sessionName, env.clk.Now().Add(-30*time.Second))

	session := env.createSessionBead(sessionName, "worker")
	env.markSessionActive(&session)
	env.setSessionMetadata(&session, map[string]string{
		namedSessionMetadataKey:      "true",
		namedSessionIdentityMetadata: "worker",
		namedSessionModeMetadata:     "always",
		"started_config_hash":        runtime.CoreFingerprint(oldRuntime),
		"started_live_hash":          runtime.LiveFingerprint(oldRuntime),
	})

	env.reconcile([]beads.Bead{session})

	// Session should still be running -- deferred due to recent activity.
	if !env.sp.IsRunning(sessionName) {
		t.Fatal("named session with recent activity was stopped during config-drift; want deferred")
	}
	got, err := env.store.Get(session.ID)
	if err != nil {
		t.Fatalf("Get(%s): %v", session.ID, err)
	}
	if got.Metadata["state"] == "creating" {
		t.Fatal("state = creating; config-drift should have been deferred for session with recent activity")
	}
	if got.Metadata[namedSessionConfigDriftDeferredAtMetadata] == "" {
		t.Fatal("recent-activity config-drift deferral timestamp was not recorded")
	}

	env.clk.Time = env.clk.Now().Add(namedSessionRecentActivityConfigDriftDeferralLimit + time.Second)
	env.sp.SetActivity(sessionName, env.clk.Now().Add(-time.Second))
	env.reconcile([]beads.Bead{got})

	got, err = env.store.Get(session.ID)
	if err != nil {
		t.Fatalf("Get(%s) after deferral limit: %v", session.ID, err)
	}
	if got.Metadata["state"] != "active" {
		t.Fatalf("state = %q, want active after bounded recent-activity restart", got.Metadata["state"])
	}
	if got.Metadata[namedSessionConfigDriftDeferredAtMetadata] != "" {
		t.Fatalf("deferred timestamp = %q, want cleared after restart", got.Metadata[namedSessionConfigDriftDeferredAtMetadata])
	}
}

func TestPhase0ConfigDrift_NamedSessionDrainsWhenStaleActivity(t *testing.T) {
	// When a named session has stale activity (beyond threshold) and
	// is not attached, config-drift should proceed.
	env := newReconcilerTestEnv()
	env.cfg = &config.City{
		Workspace: config.Workspace{Name: "test-city"},
		Agents: []config.Agent{{
			Name:         "worker",
			StartCommand: "new-cmd",
		}},
		NamedSessions: []config.NamedSession{{
			Template: "worker",
			Mode:     "always",
		}},
	}

	sessionName := config.NamedSessionRuntimeName(env.cfg.Workspace.Name, env.cfg.Workspace, "worker")
	env.desiredState[sessionName] = TemplateParams{
		TemplateName:            "worker",
		InstanceName:            "worker",
		Alias:                   "worker",
		Command:                 "new-cmd",
		ConfiguredNamedIdentity: "worker",
		ConfiguredNamedMode:     "always",
	}

	oldRuntime := runtime.Config{Command: "old-cmd"}
	if err := env.sp.Start(context.Background(), sessionName, oldRuntime); err != nil {
		t.Fatalf("Start(old runtime): %v", err)
	}
	// NOT attached, activity is 5 minutes old (beyond 2-minute threshold).
	env.sp.SetActivity(sessionName, env.clk.Now().Add(-5*time.Minute))

	session := env.createSessionBead(sessionName, "worker")
	env.markSessionActive(&session)
	env.setSessionMetadata(&session, map[string]string{
		namedSessionMetadataKey:      "true",
		namedSessionIdentityMetadata: "worker",
		namedSessionModeMetadata:     "always",
		"started_config_hash":        runtime.CoreFingerprint(oldRuntime),
		"started_live_hash":          runtime.LiveFingerprint(oldRuntime),
	})

	env.reconcile([]beads.Bead{session})

	// Session should have been restarted in-place.
	got, err := env.store.Get(session.ID)
	if err != nil {
		t.Fatalf("Get(%s): %v", session.ID, err)
	}
	if got.Metadata["state"] != "active" {
		t.Fatalf("state = %q, want active after stale-activity config-drift restart", got.Metadata["state"])
	}
}

func TestNamedSessionActivelyInUse(t *testing.T) {
	clk := &clock.Fake{Time: time.Date(2026, 3, 8, 12, 0, 0, 0, time.UTC)}
	sp := runtime.NewFake()
	name := "test-session"
	_ = sp.Start(context.Background(), name, runtime.Config{Command: "test"})

	// A degraded fixture: empty ID, no session type/label, only session_name.
	// The front door would narrow this bead away (IsSessionBeadOrRepairable
	// rejects it and validatedBead rejects the empty ID), so build the Info the
	// consumer reads directly. InfoFromPersistedBead of that bead projects to
	// exactly this literal (session_name -> SessionName/SessionNameMetadata; all
	// else zero, since normalizeInfoState("") == "").
	sessInfo := sessionpkg.Info{
		SessionName:         name,
		SessionNameMetadata: name,
	}

	// No attachment, no activity -> not active.
	if namedSessionActivelyInUseInfo(sessInfo, sp, name, clk) {
		t.Error("expected not active with no attachment and no activity")
	}

	// Attached -> active.
	sp.SetAttached(name, true)
	if !namedSessionActivelyInUseInfo(sessInfo, sp, name, clk) {
		t.Error("expected active when attached")
	}
	sp.SetAttached(name, false)

	// Recent activity -> active.
	sp.SetActivity(name, clk.Now().Add(-30*time.Second))
	if !namedSessionActivelyInUseInfo(sessInfo, sp, name, clk) {
		t.Error("expected active with recent activity (30s ago)")
	}

	// Stale activity -> not active.
	sp.SetActivity(name, clk.Now().Add(-5*time.Minute))
	if namedSessionActivelyInUseInfo(sessInfo, sp, name, clk) {
		t.Error("expected not active with stale activity (5m ago)")
	}

	// Unknown provider activity is conservative: an alive named session is
	// treated as active because config-drift cannot prove it is idle.
	unknownActivity := capabilityOverrideProvider{Provider: sp}
	if !namedSessionActivelyInUseInfo(sessInfo, unknownActivity, name, clk) {
		t.Error("expected active when provider cannot report activity")
	}

	// Routed providers can have conservative global capabilities while the
	// specific session backend still reports enough idle data. Honor the
	// routed sleep capability rather than the global capability intersection.
	routedActivity := capabilityOverrideProvider{
		Provider: sp,
		sleepCap: runtime.SessionSleepCapabilityFull,
	}
	sp.SetActivity(name, clk.Now().Add(-5*time.Minute))
	if namedSessionActivelyInUseInfo(sessInfo, routedActivity, name, clk) {
		t.Error("expected not active when routed backend reports stale activity")
	}

	timedOnlyUnknownActivity := capabilityOverrideProvider{
		Provider: sp,
		sleepCap: runtime.SessionSleepCapabilityTimedOnly,
	}
	if !namedSessionActivelyInUseInfo(sessInfo, timedOnlyUnknownActivity, name, clk) {
		t.Error("expected active when timed-only backend cannot report activity")
	}

	// Nil provider -> not active.
	if namedSessionActivelyInUseInfo(sessInfo, nil, name, clk) {
		t.Error("expected not active with nil provider")
	}

	// Empty name -> not active.
	if namedSessionActivelyInUseInfo(sessInfo, sp, "", clk) {
		t.Error("expected not active with empty name")
	}
}

func TestShouldDeferNamedSessionConfigDriftBoundsUnknownActivity(t *testing.T) {
	clk := &clock.Fake{Time: time.Date(2026, 3, 8, 12, 0, 0, 0, time.UTC)}
	sp := runtime.NewFake()
	name := "test-session"
	if err := sp.Start(context.Background(), name, runtime.Config{Command: "test"}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	provider := capabilityOverrideProvider{Provider: sp}
	store := beads.NewMemStore()
	session, err := store.Create(beads.Bead{
		Title: name,
		Type:  sessionBeadType,
		Metadata: map[string]string{
			"session_name": name,
		},
	})
	if err != nil {
		t.Fatalf("Create session bead: %v", err)
	}

	reason, deferDrift, err := shouldDeferNamedSessionConfigDrift(sessiontest.SeedBead(t, session), sessionFrontDoor(store), provider, name, clk, "drift-1")
	if err != nil {
		t.Fatalf("shouldDeferNamedSessionConfigDrift: %v", err)
	}
	if !deferDrift {
		t.Fatal("expected initial unknown-activity config drift to defer")
	}
	if reason != "activity_unknown" {
		t.Fatalf("reason = %q, want activity_unknown", reason)
	}
	session, err = store.Get(session.ID)
	if err != nil {
		t.Fatalf("Get session bead: %v", err)
	}
	if got := session.Metadata[namedSessionConfigDriftDeferredAtMetadata]; got == "" {
		t.Fatal("config drift deferred timestamp was not recorded")
	}
	if got := session.Metadata[namedSessionConfigDriftDeferredKeyMetadata]; got != "drift-1" {
		t.Fatalf("config drift deferred key = %q, want drift-1", got)
	}

	clk.Time = clk.Now().Add(namedSessionActivityThreshold + time.Second)
	_, deferDrift, err = shouldDeferNamedSessionConfigDrift(sessiontest.SeedBead(t, session), sessionFrontDoor(store), provider, name, clk, "drift-1")
	if err != nil {
		t.Fatalf("shouldDeferNamedSessionConfigDrift after threshold: %v", err)
	}
	if deferDrift {
		t.Fatal("expected unknown-activity config drift to stop deferring after threshold")
	}

	reason, deferDrift, err = shouldDeferNamedSessionConfigDrift(sessiontest.SeedBead(t, session), sessionFrontDoor(store), provider, name, clk, "drift-2")
	if err != nil {
		t.Fatalf("shouldDeferNamedSessionConfigDrift new drift: %v", err)
	}
	if !deferDrift {
		t.Fatal("expected new config drift episode to get a fresh unknown-activity deferral")
	}
	if reason != "activity_unknown" {
		t.Fatalf("new drift reason = %q, want activity_unknown", reason)
	}

	session, err = store.Get(session.ID)
	if err != nil {
		t.Fatalf("Get session bead after new drift: %v", err)
	}
	if err := clearSessionConfigDriftDeferral(sessiontest.SeedBead(t, session), sessionFrontDoor(store)); err != nil {
		t.Fatalf("clearSessionConfigDriftDeferral: %v", err)
	}
	session, err = store.Get(session.ID)
	if err != nil {
		t.Fatalf("Get session bead after clear: %v", err)
	}
	if got := session.Metadata[namedSessionConfigDriftDeferredAtMetadata]; got != "" {
		t.Fatalf("deferred timestamp after clear = %q, want empty", got)
	}
	if got := session.Metadata[namedSessionConfigDriftDeferredKeyMetadata]; got != "" {
		t.Fatalf("deferred key after clear = %q, want empty", got)
	}
}

func TestShouldDeferNamedSessionConfigDriftDoesNotDeferWhenMarkerWriteFails(t *testing.T) {
	clk := &clock.Fake{Time: time.Date(2026, 3, 8, 12, 0, 0, 0, time.UTC)}
	sp := runtime.NewFake()
	name := "test-session"
	if err := sp.Start(context.Background(), name, runtime.Config{Command: "test"}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	provider := capabilityOverrideProvider{Provider: sp}
	session := beads.Bead{
		ID:    "missing",
		Title: name,
		Type:  sessionBeadType,
		Metadata: map[string]string{
			"session_name": name,
		},
	}

	_, deferDrift, err := shouldDeferNamedSessionConfigDrift(sessiontest.SeedBead(t, session), sessionFrontDoor(beads.NewMemStore()), provider, name, clk, "drift-1")
	if err == nil {
		t.Fatal("expected marker write error")
	}
	if deferDrift {
		t.Fatal("expected config drift not to defer when marker write fails")
	}
}

func TestPoolSessionConfigDriftNotAffectedByActiveGuard(t *testing.T) {
	// Pool (non-named) sessions should still defer on config-drift
	// via existing guards -- the new guard only applies to named sessions.
	env := newReconcilerTestEnv()
	env.cfg = &config.City{
		Agents: []config.Agent{{Name: "worker", StartCommand: "new-cmd"}},
	}
	env.addRunningWorkerDesiredWithNewConfig()

	session := env.createSessionBead("worker", "worker")
	env.markSessionActive(&session)
	startedHash := runtime.CoreFingerprint(runtime.Config{Command: "test-cmd"})
	env.setSessionMetadata(&session, map[string]string{
		"started_config_hash": startedHash,
	})
	// Attach the session -- pool sessions should still defer via existing guard.
	env.sp.SetAttached("worker", true)
	if !env.sp.IsRunning("worker") {
		t.Fatal("pool session test setup did not start the runtime")
	}

	env.reconcile([]beads.Bead{session})

	// Pool session with attachment defers via the existing IsAttached guard,
	// not our new named-session guard. Verify the session is NOT drained
	// (existing behavior for attached pool sessions).
	ds := env.dt.get(session.ID)
	if ds != nil {
		t.Fatalf("attached pool session should defer config-drift via existing guard, got drain: %+v", ds)
	}
}

func TestPhase0ConfigDrift_AsleepNamedSessionRepairsInPlaceWithoutWaking(t *testing.T) {
	env := newReconcilerTestEnv()
	env.cfg = &config.City{
		Workspace: config.Workspace{Name: "test-city"},
		Agents: []config.Agent{{
			Name:         "worker",
			StartCommand: "new-cmd",
		}},
		NamedSessions: []config.NamedSession{{
			Template: "worker",
			Mode:     "on_demand",
		}},
	}

	sessionName := config.NamedSessionRuntimeName(env.cfg.Workspace.Name, env.cfg.Workspace, "worker")
	oldRuntime := runtime.Config{Command: "old-cmd"}
	session := env.createSessionBead(sessionName, "worker")
	env.setSessionMetadata(&session, map[string]string{
		namedSessionMetadataKey:      "true",
		namedSessionIdentityMetadata: "worker",
		namedSessionModeMetadata:     "on_demand",
		"session_key":                "old-provider-conversation",
		"started_config_hash":        runtime.CoreFingerprint(oldRuntime),
		"started_live_hash":          runtime.LiveFingerprint(oldRuntime),
		"pending_create_claim":       "true",
	})

	env.reconcile([]beads.Bead{session})

	all, err := env.store.ListByLabel(sessionBeadLabel, 0)
	if err != nil {
		t.Fatalf("ListByLabel(session): %v", err)
	}
	if len(all) != 1 {
		t.Fatalf("session bead count = %d, want same single non-live bead during drift repair; beads=%v", len(all), all)
	}
	got := all[0]
	if got.ID != session.ID {
		t.Fatalf("drift repair used bead %q, want in-place repair on %q", got.ID, session.ID)
	}
	if env.sp.IsRunning(sessionName) {
		t.Fatalf("session %q started during asleep config-drift repair; want no wake", sessionName)
	}
	if got.Metadata["state"] != "asleep" {
		t.Fatalf("state = %q, want asleep after non-live drift repair", got.Metadata["state"])
	}
	if got.Metadata["started_config_hash"] != "" {
		t.Fatalf("started_config_hash = %q, want cleared so next wake uses fresh config", got.Metadata["started_config_hash"])
	}
	if got.Metadata["continuation_reset_pending"] != "true" {
		t.Fatalf("continuation_reset_pending = %q, want true for unified restart handoff", got.Metadata["continuation_reset_pending"])
	}
	if got.Metadata["session_key"] == "old-provider-conversation" {
		t.Fatalf("session_key still points at old provider conversation after config-drift repair")
	}
	if got.Metadata["pending_create_claim"] != "" {
		t.Fatalf("pending_create_claim = %q, want cleared after asleep config-drift repair", got.Metadata["pending_create_claim"])
	}
}

func TestPhase0ConfigDrift_AsleepNamedSessionAppliesTemplateOverrides(t *testing.T) {
	env := newReconcilerTestEnv()
	env.cfg = &config.City{
		Workspace: config.Workspace{Name: "test-city"},
		Agents: []config.Agent{{
			Name:              "worker",
			Provider:          "custom",
			StartCommand:      "agent --effort low",
			MaxActiveSessions: intPtr(1),
		}},
		NamedSessions: []config.NamedSession{{
			Template: "worker",
			Mode:     "on_demand",
		}},
	}

	provider := &config.ResolvedProvider{
		OptionsSchema: []config.ProviderOption{{
			Key:  "effort",
			Type: "select",
			Choices: []config.OptionChoice{
				{Value: "low", FlagArgs: []string{"--effort", "low"}},
				{Value: "high", FlagArgs: []string{"--effort", "high"}},
			},
		}},
		EffectiveDefaults: map[string]string{"effort": "low"},
	}
	sessionName := config.NamedSessionRuntimeName(env.cfg.Workspace.Name, env.cfg.Workspace, "worker")
	env.desiredState[sessionName] = TemplateParams{
		TemplateName:            "worker",
		InstanceName:            "worker",
		Alias:                   "worker",
		Command:                 "agent --effort low",
		ConfiguredNamedIdentity: "worker",
		ConfiguredNamedMode:     "on_demand",
		ResolvedProvider:        provider,
	}

	acceptedRuntime := runtime.Config{Command: "agent --effort high"}
	session := env.createSessionBead(sessionName, "worker")
	env.setSessionMetadata(&session, map[string]string{
		namedSessionMetadataKey:      "true",
		namedSessionIdentityMetadata: "worker",
		namedSessionModeMetadata:     "on_demand",
		"started_config_hash":        runtime.CoreFingerprint(acceptedRuntime),
		"started_live_hash":          runtime.LiveFingerprint(acceptedRuntime),
		"template_overrides":         `{"effort":"high"}`,
	})

	env.reconcile([]beads.Bead{session})

	got, err := env.store.Get(session.ID)
	if err != nil {
		t.Fatalf("Get(%s): %v", session.ID, err)
	}
	if got.Metadata["started_config_hash"] != runtime.CoreFingerprint(acceptedRuntime) {
		t.Fatalf("started_config_hash = %q, want preserved override-aware hash", got.Metadata["started_config_hash"])
	}
	if got.Metadata["continuation_reset_pending"] == "true" {
		t.Fatal("asleep named session was repaired for drift even though template_overrides made the hash match")
	}
}

func TestConfigDrift_AttachedSessionPersistsAcrossCycles(t *testing.T) {
	// Config-drift deferral for attached sessions must persist across
	// reconciler cycles — the session must never be killed while attached.
	env := newReconcilerTestEnv()
	env.cfg = &config.City{
		Workspace: config.Workspace{Name: "test-city"},
		Agents: []config.Agent{{
			Name:              "worker",
			StartCommand:      "new-cmd",
			MaxActiveSessions: intPtr(1),
		}},
		NamedSessions: []config.NamedSession{{
			Template: "worker",
			Mode:     "always",
		}},
	}

	sessionName := config.NamedSessionRuntimeName(env.cfg.Workspace.Name, env.cfg.Workspace, "worker")
	env.desiredState[sessionName] = TemplateParams{
		TemplateName:            "worker",
		InstanceName:            "worker",
		Alias:                   "worker",
		Command:                 "new-cmd",
		ConfiguredNamedIdentity: "worker",
		ConfiguredNamedMode:     "always",
	}

	oldRuntime := runtime.Config{Command: "old-cmd"}
	if err := env.sp.Start(context.Background(), sessionName, oldRuntime); err != nil {
		t.Fatalf("Start(old runtime): %v", err)
	}
	env.sp.SetAttached(sessionName, true)

	session := env.createSessionBead(sessionName, "worker")
	env.markSessionActive(&session)
	env.setSessionMetadata(&session, map[string]string{
		namedSessionMetadataKey:      "true",
		namedSessionIdentityMetadata: "worker",
		namedSessionModeMetadata:     "always",
		"session_key":                "old-provider-conversation",
		"started_config_hash":        runtime.CoreFingerprint(oldRuntime),
		"started_live_hash":          runtime.LiveFingerprint(oldRuntime),
	})

	// Run multiple reconcile cycles — session must survive all of them.
	for i := 0; i < 5; i++ {
		env.clk.Time = env.clk.Now().Add(10 * time.Second)
		got, err := env.store.Get(session.ID)
		if err != nil {
			t.Fatalf("cycle %d: Get(%s): %v", i, session.ID, err)
		}
		env.reconcile([]beads.Bead{got})

		if !env.sp.IsRunning(sessionName) {
			t.Fatalf("cycle %d: attached session was stopped during config-drift", i)
		}
		got, err = env.store.Get(session.ID)
		if err != nil {
			t.Fatalf("cycle %d: Get after reconcile: %v", i, err)
		}
		if got.Metadata["state"] == "creating" {
			t.Fatalf("cycle %d: state = creating; want deferred", i)
		}
		if got.Metadata["started_config_hash"] == "" {
			t.Fatalf("cycle %d: started_config_hash cleared; want preserved", i)
		}
	}
}

func TestConfigDrift_AttachedSessionSurvivesTransientFalseNegative(t *testing.T) {
	env := newReconcilerTestEnv()
	env.cfg = &config.City{
		Workspace: config.Workspace{Name: "test-city"},
		Agents: []config.Agent{{
			Name:              "worker",
			StartCommand:      "new-cmd",
			MaxActiveSessions: intPtr(1),
		}},
		NamedSessions: []config.NamedSession{{
			Template: "worker",
			Mode:     "always",
		}},
	}

	sessionName := config.NamedSessionRuntimeName(env.cfg.Workspace.Name, env.cfg.Workspace, "worker")
	env.desiredState[sessionName] = TemplateParams{
		TemplateName:            "worker",
		InstanceName:            "worker",
		Alias:                   "worker",
		Command:                 "new-cmd",
		ConfiguredNamedIdentity: "worker",
		ConfiguredNamedMode:     "always",
	}

	oldRuntime := runtime.Config{Command: "old-cmd"}
	oldStartedHash := runtime.CoreFingerprint(oldRuntime)
	if err := env.sp.Start(context.Background(), sessionName, oldRuntime); err != nil {
		t.Fatalf("Start(old runtime): %v", err)
	}
	env.sp.SetAttached(sessionName, true)

	session := env.createSessionBead(sessionName, "worker")
	env.markSessionActive(&session)
	env.setSessionMetadata(&session, map[string]string{
		namedSessionMetadataKey:      "true",
		namedSessionIdentityMetadata: "worker",
		namedSessionModeMetadata:     "always",
		"session_key":                "old-provider-conversation",
		"started_config_hash":        oldStartedHash,
		"started_live_hash":          runtime.LiveFingerprint(oldRuntime),
	})

	env.reconcile([]beads.Bead{session})

	got, err := env.store.Get(session.ID)
	if err != nil {
		t.Fatalf("Get after attached deferral: %v", err)
	}
	if got.Metadata["started_config_hash"] == "" {
		t.Fatal("started_config_hash cleared during attached deferral")
	}
	if got.Metadata[sessionAttachedConfigDriftDeferredAtMetadata] == "" {
		t.Fatal("attached config-drift deferral timestamp was not recorded")
	}

	env.clk.Time = env.clk.Now().Add(10 * time.Second)
	falseAttached := make([]bool, 100)
	env.sp.SetAttachedSequence(sessionName, falseAttached...)
	env.reconcile([]beads.Bead{got})

	got, err = env.store.Get(session.ID)
	if err != nil {
		t.Fatalf("Get after false-negative cycle: %v", err)
	}
	if !env.sp.IsRunning(sessionName) {
		t.Fatal("attached session was stopped after one false-negative attachment cycle")
	}
	if got.Metadata["state"] == "creating" {
		t.Fatalf("state = creating after false-negative cycle; want deferred")
	}
	if got.Metadata["started_config_hash"] != oldStartedHash {
		t.Fatalf("started_config_hash = %q after false-negative cycle; want preserved old hash %q", got.Metadata["started_config_hash"], oldStartedHash)
	}
	if got.Metadata["session_key"] != "old-provider-conversation" {
		t.Fatalf("session_key = %q after false-negative cycle; want old provider conversation preserved", got.Metadata["session_key"])
	}
}

func TestConfigDrift_DetachAllowsDriftToResume(t *testing.T) {
	// After an attached session detaches, config-drift should proceed
	// with restart-in-place for named sessions.
	env := newReconcilerTestEnv()
	env.cfg = &config.City{
		Workspace: config.Workspace{Name: "test-city"},
		Agents: []config.Agent{{
			Name:              "worker",
			StartCommand:      "new-cmd",
			MaxActiveSessions: intPtr(1),
		}},
		NamedSessions: []config.NamedSession{{
			Template: "worker",
			Mode:     "always",
		}},
	}

	sessionName := config.NamedSessionRuntimeName(env.cfg.Workspace.Name, env.cfg.Workspace, "worker")
	env.desiredState[sessionName] = TemplateParams{
		TemplateName:            "worker",
		InstanceName:            "worker",
		Alias:                   "worker",
		Command:                 "new-cmd",
		ConfiguredNamedIdentity: "worker",
		ConfiguredNamedMode:     "always",
	}

	oldRuntime := runtime.Config{Command: "old-cmd"}
	if err := env.sp.Start(context.Background(), sessionName, oldRuntime); err != nil {
		t.Fatalf("Start(old runtime): %v", err)
	}
	env.sp.SetAttached(sessionName, true)

	session := env.createSessionBead(sessionName, "worker")
	env.markSessionActive(&session)
	env.setSessionMetadata(&session, map[string]string{
		namedSessionMetadataKey:      "true",
		namedSessionIdentityMetadata: "worker",
		namedSessionModeMetadata:     "always",
		"session_key":                "old-provider-conversation",
		"started_config_hash":        runtime.CoreFingerprint(oldRuntime),
		"started_live_hash":          runtime.LiveFingerprint(oldRuntime),
	})

	// Cycle 1: Attached → deferred.
	env.reconcile([]beads.Bead{session})
	if !env.sp.IsRunning(sessionName) {
		t.Fatal("cycle 1: attached session was stopped; want deferred")
	}

	// Detach and ensure no recent activity.
	env.sp.SetAttached(sessionName, false)
	env.sp.SetActivity(sessionName, env.clk.Now().Add(-5*time.Minute))
	env.clk.Time = env.clk.Now().Add(sessionAttachedConfigDriftFalseNegativeLimit + time.Second)

	got, err := env.store.Get(session.ID)
	if err != nil {
		t.Fatalf("Get after detach: %v", err)
	}

	// Cycle 2: Detached + stale activity means drift proceeds. Current
	// reconciler behavior restarts the named session in place and wakes it
	// in the same tick.
	env.reconcile([]beads.Bead{got})

	got, err = env.store.Get(session.ID)
	if err != nil {
		t.Fatalf("Get after drift: %v", err)
	}
	if got.Metadata["state"] != "active" {
		t.Fatalf("state = %q after detach; want active after drift restart", got.Metadata["state"])
	}
	if got.Metadata["started_config_hash"] == runtime.CoreFingerprint(oldRuntime) {
		t.Fatalf("started_config_hash still points at old runtime after drift restart")
	}
}

func TestConfigDrift_AttachedPoolSessionDefersAcrossCycles(t *testing.T) {
	// Non-named (pool) sessions that are attached should also defer
	// config-drift across multiple reconciler cycles.
	env := newReconcilerTestEnv()
	env.cfg = &config.City{
		Agents: []config.Agent{{Name: "worker", StartCommand: "new-cmd"}},
	}
	env.addRunningWorkerDesiredWithNewConfig()

	session := env.createSessionBead("worker", "worker")
	env.markSessionActive(&session)
	startedHash := runtime.CoreFingerprint(runtime.Config{Command: "test-cmd"})
	env.setSessionMetadata(&session, map[string]string{
		"started_config_hash": startedHash,
	})
	env.sp.SetAttached("worker", true)

	for i := 0; i < 3; i++ {
		env.clk.Time = env.clk.Now().Add(10 * time.Second)
		got, err := env.store.Get(session.ID)
		if err != nil {
			t.Fatalf("cycle %d: Get(%s): %v", i, session.ID, err)
		}
		env.reconcile([]beads.Bead{got})

		ds := env.dt.get(session.ID)
		if ds != nil {
			t.Fatalf("cycle %d: attached pool session should not be drained, got: %+v", i, ds)
		}
	}
}

func TestConfigDrift_AttachedPoolSessionSurvivesTransientFalseNegative(t *testing.T) {
	env := newReconcilerTestEnv()
	env.cfg = &config.City{
		Agents: []config.Agent{{Name: "worker", StartCommand: "new-cmd"}},
	}
	env.addRunningWorkerDesiredWithNewConfig()

	session := env.createSessionBead("worker", "worker")
	env.markSessionActive(&session)
	oldHash := runtime.CoreFingerprint(runtime.Config{Command: "test-cmd"})
	env.setSessionMetadata(&session, map[string]string{
		"session_key":         "old-provider-conversation",
		"started_config_hash": oldHash,
	})
	env.sp.SetAttached("worker", true)

	env.reconcile([]beads.Bead{session})
	got, err := env.store.Get(session.ID)
	if err != nil {
		t.Fatalf("Get after attached deferral: %v", err)
	}
	if got.Metadata[sessionAttachedConfigDriftDeferredAtMetadata] == "" {
		t.Fatal("attached config-drift deferral timestamp was not recorded")
	}

	env.clk.Time = env.clk.Now().Add(10 * time.Second)
	falseAttached := make([]bool, 100)
	env.sp.SetAttachedSequence("worker", falseAttached...)
	env.reconcile([]beads.Bead{got})

	got, err = env.store.Get(session.ID)
	if err != nil {
		t.Fatalf("Get after false-negative cycle: %v", err)
	}
	if !env.sp.IsRunning("worker") {
		t.Fatal("attached pool session was stopped after one false-negative attachment cycle")
	}
	if ds := env.dt.get(session.ID); ds != nil {
		t.Fatalf("attached pool session should not be drained after false-negative cycle, got %+v", ds)
	}
	if got.Metadata["started_config_hash"] != oldHash {
		t.Fatalf("started_config_hash = %q after false-negative cycle; want %q", got.Metadata["started_config_hash"], oldHash)
	}
	if got.Metadata["session_key"] != "old-provider-conversation" {
		t.Fatalf("session_key = %q after false-negative cycle; want old provider conversation preserved", got.Metadata["session_key"])
	}
}

func TestPhase0CanonicalRepair_DuplicateOpenNamedBeadsRetiresLosersNonTerminally(t *testing.T) {
	env := newReconcilerTestEnv()
	env.cfg = &config.City{
		Workspace: config.Workspace{Name: "test-city"},
		Agents: []config.Agent{{
			Name:         "worker",
			StartCommand: "true",
		}},
		NamedSessions: []config.NamedSession{{
			Template: "worker",
			Mode:     "always",
		}},
	}

	sessionName := config.NamedSessionRuntimeName(env.cfg.Workspace.Name, env.cfg.Workspace, "worker")
	env.desiredState[sessionName] = TemplateParams{
		TemplateName:            "worker",
		InstanceName:            "worker",
		Alias:                   "worker",
		Command:                 "true",
		ConfiguredNamedIdentity: "worker",
		ConfiguredNamedMode:     "always",
	}

	older := env.createSessionBead("worker-older", "worker")
	env.setSessionMetadata(&older, map[string]string{
		namedSessionMetadataKey:      "true",
		namedSessionIdentityMetadata: "worker",
		namedSessionModeMetadata:     "always",
		"alias":                      "worker",
		"generation":                 "1",
		"continuity_eligible":        "true",
	})
	newer := env.createSessionBead(sessionName, "worker")
	env.setSessionMetadata(&newer, map[string]string{
		namedSessionMetadataKey:      "true",
		namedSessionIdentityMetadata: "worker",
		namedSessionModeMetadata:     "always",
		"alias":                      "worker",
		"generation":                 "2",
		"continuity_eligible":        "true",
	})
	assignedOpen, err := env.store.Create(beads.Bead{
		Title:    "open work owned by duplicate",
		Type:     "task",
		Assignee: older.ID,
	})
	if err != nil {
		t.Fatalf("Create(assigned open work): %v", err)
	}
	assignedInProgress, err := env.store.Create(beads.Bead{
		Title:    "in-progress work owned by duplicate",
		Type:     "task",
		Assignee: older.ID,
	})
	if err != nil {
		t.Fatalf("Create(assigned in-progress work): %v", err)
	}
	inProgressStatus := "in_progress"
	if err := env.store.Update(assignedInProgress.ID, beads.UpdateOpts{Status: &inProgressStatus}); err != nil {
		t.Fatalf("Update(%s, in_progress): %v", assignedInProgress.ID, err)
	}

	env.reconcile([]beads.Bead{older, newer})

	all, err := env.store.ListByLabel(sessionBeadLabel, 0, beads.IncludeClosed)
	if err != nil {
		t.Fatalf("ListByLabel(session, IncludeClosed): %v", err)
	}

	var canonicalIDs []string
	var retiredLoserIDs []string
	for _, b := range all {
		if b.Metadata[namedSessionIdentityMetadata] != "worker" {
			continue
		}
		if b.Status == "closed" {
			t.Fatalf("duplicate canonical repair closed loser %s; want non-terminal retirement", b.ID)
		}
		if b.Status == "open" && !phase0RetiredCanonicalState(b.Metadata["state"]) && b.Metadata["continuity_eligible"] != "false" {
			canonicalIDs = append(canonicalIDs, b.ID)
		}
		if b.Status == "open" && phase0RetiredCanonicalState(b.Metadata["state"]) && b.Metadata["continuity_eligible"] == "false" {
			retiredLoserIDs = append(retiredLoserIDs, b.ID)
		}
	}

	if len(canonicalIDs) != 1 || canonicalIDs[0] != newer.ID {
		t.Fatalf("canonical winners = %v, want exactly newest generation bead %s", canonicalIDs, newer.ID)
	}
	if len(retiredLoserIDs) != 1 || retiredLoserIDs[0] != older.ID {
		t.Fatalf("retired losers = %v, want exactly older generation bead %s retired non-terminally", retiredLoserIDs, older.ID)
	}
	for _, id := range []string{assignedOpen.ID, assignedInProgress.ID} {
		got, err := env.store.Get(id)
		if err != nil {
			t.Fatalf("Get(%s): %v", id, err)
		}
		if got.Assignee != newer.ID {
			t.Fatalf("work bead %s assignee = %q, want reassigned to canonical winner %s", id, got.Assignee, newer.ID)
		}
	}
}

func TestPhase0StatusText_DegradesAlwaysNamedIdentityBlockedByCitySuspend(t *testing.T) {
	cfg := &config.City{
		Workspace: config.Workspace{
			Name:             "test-city",
			SuspendedOnStart: true,
		},
		Agents: []config.Agent{{
			Name:         "worker",
			StartCommand: "true",
		}},
		NamedSessions: []config.NamedSession{{
			Template: "worker",
			Mode:     "always",
		}},
	}

	out := phase0StatusTextForConfig(t, cfg)
	if !strings.Contains(out, "degraded") || !strings.Contains(out, "worker") || !strings.Contains(out, "blocked") {
		t.Fatalf("status output should mark city-suspended mode=always named identity as degraded:\n%s", out)
	}
}

func TestPhase0StatusText_DegradesAlwaysNamedIdentityBlockedByAgentSuspend(t *testing.T) {
	cfg := &config.City{
		Workspace: config.Workspace{Name: "test-city"},
		Agents: []config.Agent{{
			Name:         "worker",
			StartCommand: "true",
			Suspended:    true,
		}},
		NamedSessions: []config.NamedSession{{
			Template: "worker",
			Mode:     "always",
		}},
	}

	out := phase0StatusTextForConfig(t, cfg)
	if !strings.Contains(out, "degraded") || !strings.Contains(out, "worker") || !strings.Contains(out, "blocked") {
		t.Fatalf("status output should mark agent-suspended mode=always named identity as degraded:\n%s", out)
	}
}

func TestPhase0StatusText_DegradesAlwaysNamedIdentityBlockedByRigSuspend(t *testing.T) {
	cfg := &config.City{
		Workspace: config.Workspace{Name: "test-city"},
		Rigs: []config.Rig{{
			Name:             "demo",
			Path:             t.TempDir(),
			SuspendedOnStart: true,
		}},
		Agents: []config.Agent{{
			Name:         "worker",
			Dir:          "demo",
			StartCommand: "true",
		}},
		NamedSessions: []config.NamedSession{{
			Template: "worker",
			Dir:      "demo",
			Mode:     "always",
		}},
	}

	out := phase0StatusTextForConfig(t, cfg)
	if !strings.Contains(out, "degraded") || !strings.Contains(out, "demo/worker") || !strings.Contains(out, "blocked") {
		t.Fatalf("status output should mark rig-suspended mode=always named identity as degraded:\n%s", out)
	}
}

func phase0StatusTextForConfig(t *testing.T, cfg *config.City) string {
	t.Helper()
	sp := runtime.NewFake()
	dops := newDrainOps(sp)

	var stdout strings.Builder
	if code := doCityStatus(sp, dops, cfg, t.TempDir(), &stdout, &strings.Builder{}); code != 0 {
		t.Fatalf("doCityStatus() = %d, want 0", code)
	}
	return strings.ToLower(stdout.String())
}

func phase0RetiredCanonicalState(state string) bool {
	switch strings.TrimSpace(state) {
	case "drained", "archived", "orphaned", "suspended":
		return true
	default:
		return false
	}
}
