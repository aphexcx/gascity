package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/mail"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/session/sessiontest"
)

// TestReconcileSessionBeads_DrainAckNoWorkFreesSlotAndReallocates is the
// end-to-end regression guard for gastownhall/gascity#2520 ("pool over-counts
// supply when session drain-acks with no work and bead stays active").
//
// Scenario (min_active=0, max>=2 pool; two routed-ready beads; two sessions
// race to claim one): the winner takes bead-1 (in_progress), the loser gets
// "already claimed" and calls `gc runtime drain-ack` with NO work attached.
// The report claimed the loser's session bead lingers in state=active, the
// pool counts it as an occupied supply slot, and the next still-ready bead is
// never served until an operator runs `gc session close`.
//
// The maintainer classified #2520 as test-hardening: current main already
// behaves correctly (the drain-ack lands the loser in a terminal drained state,
// and a drained pool bead is excluded from the running-session supply count so
// the still-ready work is still served), but the full "no-work pool drain-ack
// PLUS replacement-allocation" path had no end-to-end coverage. Existing tests
// stop at the state transition or the pool-bead close; none then re-drives the
// supply probe to prove the drained loser is excluded AND a replacement slot is
// desired for the still-ready queue bead. This test locks in both halves.
//
// The second sub-test is the load-bearing regression assertion: it fails RED on
// the pre-#3419 revision (where poolSessionIsLive did not exclude drained pool
// beads, so a phantom drained bead counted toward runningSessions, forced
// isCold=false, suppressed the cold-wake probe, and stranded the ready bead —
// exactly #2520's over-count symptom) and passes on current main.
func TestReconcileSessionBeads_DrainAckNoWorkFreesSlotAndReallocates(t *testing.T) {
	// Part 1 — the real reconciler drains a no-work drain-acking loser to a
	// terminal state (it does NOT linger in state=active), which is the
	// precondition the #2520 report says was violated.
	t.Run("reconciler_drains_no_work_loser_to_terminal", func(t *testing.T) {
		now := time.Date(2026, 3, 8, 12, 0, 0, 0, time.UTC)
		cityDir := t.TempDir()
		writeCityTOML(t, cityDir, "trace-town", "worker")

		cfg := &config.City{
			Workspace: config.Workspace{Name: "trace-town"},
			Session:   config.SessionConfig{Provider: "fake"},
			Agents: []config.Agent{{
				Name:              "worker",
				Dir:               "repo",
				StartCommand:      "true",
				MinActiveSessions: intPtr(0),
				MaxActiveSessions: intPtr(2),
			}},
		}
		store := beads.NewMemStore()
		sp := runtime.NewFake()

		// Two routed-ready beads. bead-1 goes in_progress under the winner;
		// bead-2 stays ready in the queue.
		beadOne := createRoutedReadyBeadForReplacement(t, store, "repo/worker", "queued work 1")
		createRoutedReadyBeadForReplacement(t, store, "repo/worker", "queued work 2")

		// Winner: slot 1, active, holds bead-1 in_progress.
		winner := createCanonicalPoolSession(t, store, &cfg.Agents[0], now, 1)
		setPoolSessionActive(t, store, winner.ID)
		if err := sp.Start(context.Background(), winner.Metadata["session_name"], runtime.Config{}); err != nil {
			t.Fatalf("start winner runtime: %v", err)
		}
		statusInProgress := "in_progress"
		winnerAssignee := winner.ID
		if err := store.Update(beadOne.ID, beads.UpdateOpts{Status: &statusInProgress, Assignee: &winnerAssignee}); err != nil {
			t.Fatalf("assign bead-1 to winner: %v", err)
		}

		// Loser: slot 2, active, NO assigned work, agent-set drain-ack (the
		// #1425 stranded event never fires because hasAssignedWork=false).
		loser := createCanonicalPoolSession(t, store, &cfg.Agents[0], now, 2)
		setPoolSessionActive(t, store, loser.ID)
		loser, err := store.Get(loser.ID)
		if err != nil {
			t.Fatalf("reload loser: %v", err)
		}
		loserName := loser.Metadata["session_name"]
		if err := sp.Start(context.Background(), loserName, runtime.Config{}); err != nil {
			t.Fatalf("start loser runtime: %v", err)
		}
		dops := newFakeDrainOps()
		if err := dops.setDrainAck(loserName); err != nil {
			t.Fatalf("setDrainAck(loser): %v", err)
		}

		ds := buildDesiredState("trace-town", cityDir, now, cfg, sp, store, io.Discard)
		dt := newDrainTracker()
		clk := &clock.Fake{Time: now}

		// Tick 1: alive + agent-sourced drain-ack -> mark stop-pending and queue
		// the async provider stop.
		reconcileSessionBeads(
			context.Background(), []beads.Bead{loser}, ds.State, map[string]bool{"repo/worker": true},
			cfg, sp, store, dops, nil, nil, dt, ds.PoolDesiredCounts, false, nil, "trace-town",
			nil, clk, events.Discard, 0, 0, io.Discard, io.Discard,
		)
		waitForProviderStopped(t, sp, loserName)

		reloaded, err := store.Get(loser.ID)
		if err != nil {
			t.Fatalf("reload loser after tick 1: %v", err)
		}

		// Tick 2: runtime is gone -> finalize the stop-pending session to a
		// terminal drained state (pool-managed + no work -> close the bead).
		reconcileSessionBeads(
			context.Background(), []beads.Bead{reloaded}, ds.State, map[string]bool{"repo/worker": true},
			cfg, sp, store, dops, nil, nil, dt, ds.PoolDesiredCounts, false, nil, "trace-town",
			nil, clk, events.Discard, 0, 0, io.Discard, io.Discard,
		)

		got, err := store.Get(loser.ID)
		if err != nil {
			t.Fatalf("reload loser after tick 2: %v", err)
		}
		// #2520's precondition for the over-count is the loser lingering as a
		// live session. Assert it did NOT: it reached a terminal drained state.
		if got.Metadata["state"] == "active" && got.Status != "closed" {
			t.Fatalf("no-work drain-acked loser lingered as a live supply slot: state=%q status=%q metadata=%v",
				got.Metadata["state"], got.Status, got.Metadata)
		}
		if got.Metadata["state"] != "drained" {
			t.Fatalf("loser state = %q, want drained", got.Metadata["state"])
		}
		if poolSessionIsLiveInfo(sessiontest.SeedBead(t, got)) {
			t.Fatalf("drained loser still reports poolSessionIsLiveInfo=true; it would over-count supply: metadata=%v", got.Metadata)
		}
	})

	// Part 2 — replacement-allocation. A drained phantom pool session (the exact
	// terminal state Part 1 produces, but left open in the store as the report
	// describes it "lingering") must be excluded from the running-session supply
	// count, so a min=0 pool with still-ready cross-store work is NOT treated as
	// warm: its cold-wake probe fires and desires a replacement slot to serve the
	// stranded bead.
	//
	// This is the RED assertion: on the pre-#3419 revision the drained phantom
	// counts toward runningSessions -> isCold=false -> cold-wake probe suppressed
	// -> demand 0 and no desired slot (the ready bead is stranded). On current
	// main the phantom is excluded -> isCold=true -> demand 1 and one desired
	// slot. The parallel "active" sub-case is the control: a genuinely-live
	// session MUST still suppress the probe.
	t.Run("drained_phantom_excluded_from_supply_reallocates", func(t *testing.T) {
		cases := []struct {
			name          string
			meta          map[string]string
			wantDemand    int
			wantSlots     int
			wantStillLive bool
		}{
			{
				name:       "drained_phantom_frees_slot",
				meta:       map[string]string{"state": "drained"},
				wantDemand: 1, wantSlots: 1, wantStillLive: false,
			},
			{
				name:       "asleep_idle_phantom_frees_slot",
				meta:       map[string]string{"state": "asleep", "sleep_reason": "idle"},
				wantDemand: 1, wantSlots: 1, wantStillLive: false,
			},
			{
				name:       "active_session_still_suppresses_probe",
				meta:       map[string]string{"state": "active"},
				wantDemand: 0, wantSlots: 0, wantStillLive: true,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				tmpDir := t.TempDir()
				rigPath := tmpDir + "/rigs/rig-A"
				if err := os.MkdirAll(rigPath, 0o755); err != nil {
					t.Fatalf("mkdir rig path: %v", err)
				}
				maxSess := 5
				minSess := 0
				cfg := &config.City{
					Agents: []config.Agent{{
						Name:              "worker",
						MaxActiveSessions: &maxSess,
						MinActiveSessions: &minSess,
						ScaleCheck:        "printf 0", // custom check reports 0; only a cold-wake probe can raise demand
						Dir:               "rig-A",
						Provider:          "mock",
					}},
					Rigs:      []config.Rig{{Name: "rig-A", Path: rigPath}},
					Providers: map[string]config.ProviderSpec{"mock": {Command: "true"}},
				}
				cityStore := beads.NewMemStore()
				rigStore := beads.NewMemStore()
				rigStores := map[string]beads.Store{"rig-A": rigStore}
				qualifiedName := "rig-A/worker"

				meta := map[string]string{
					"template":     qualifiedName,
					"session_name": "worker-1",
					"pool_slot":    "1",
				}
				for k, v := range tc.meta {
					meta[k] = v
				}
				phantom, err := rigStore.Create(beads.Bead{
					ID: "session-loser", Status: "open", Type: sessionBeadType, Metadata: meta,
				})
				if err != nil {
					t.Fatalf("create phantom pool session: %v", err)
				}
				if live := poolSessionIsLiveInfo(sessiontest.SeedBead(t, phantom)); live != tc.wantStillLive {
					t.Fatalf("poolSessionIsLiveInfo(%s phantom) = %v, want %v", tc.name, live, tc.wantStillLive)
				}

				// Still-ready routed bead delivered cross-store to the city store
				// (the sleeping rig pool's own-store probe cannot see it, so only a
				// cold-wake probe over all stores serves it).
				if _, err := cityStore.Create(beads.Bead{
					ID: "bead-ready", Status: "open", Type: "task",
					Metadata: map[string]string{"gc.routed_to": qualifiedName},
				}); err != nil {
					t.Fatalf("create still-ready routed bead: %v", err)
				}

				result := buildDesiredStateWithSessionBeads(
					"test-city", tmpDir, time.Now(), cfg, &localMockProvider{},
					cityStore, rigStores, &sessionBeadSnapshot{}, nil, os.Stderr,
				)
				if demand := result.ScaleCheckCounts[qualifiedName]; demand != tc.wantDemand {
					t.Fatalf("ScaleCheckCounts[%s] = %d, want %d (drained/asleep phantom must not over-count supply; #2520)",
						qualifiedName, demand, tc.wantDemand)
				}
				workerSlots := 0
				for _, tp := range result.State {
					if tp.TemplateName == qualifiedName {
						workerSlots++
					}
				}
				if workerSlots != tc.wantSlots {
					t.Fatalf("desired %s slots = %d, want %d (replacement slot for the still-ready bead)",
						qualifiedName, workerSlots, tc.wantSlots)
				}
			})
		}
	})
}

// TestReusablePoolSessionInfo_DrainAckStopPendingNotReusable is the regression
// guard for the drain-ack + min_sessions=1 replacement bug.
//
// A pool session in state=draining (set by drain-ack-stop-pending) must NOT be
// returned as reusable. Without this exclusion, the min-floor fires (draining
// doesn't consume demand via poolSessionConsumesNewDemandInfo), but
// selectOrPlanPoolSessionBead maps the draining bead as the desired slot via
// reusablePoolSessionInfos, so no replacement session is started until the
// draining bead is eventually closed — requiring another reload or several more
// patrol ticks.
func TestReusablePoolSessionInfo_DrainAckStopPendingNotReusable(t *testing.T) {
	t.Parallel()

	drainingInfo := session.Info{
		ID:                  "session-draining",
		Template:            "repo/worker",
		SessionNameMetadata: "worker-1",
		PoolManaged:         true,
		PoolSlot:            "1",
		MetadataState:       string(session.StateDraining),
	}

	bp := &agentBuildParams{}
	cfgAgent := &config.Agent{Name: "worker", Dir: "repo"}

	if got := reusablePoolSessionInfo(bp, cfgAgent, "repo/worker", drainingInfo, nil); got {
		t.Fatalf("reusablePoolSessionInfo(state=%q) = true; "+
			"a drain-ack-stop-pending session must not be reusable as the desired slot "+
			"(fixes min_sessions=1 replacement stall, #drain-ack-min1-bug)",
			drainingInfo.MetadataState)
	}
}

// TestReusablePoolSessionInfo_OneShotAsleepFreeableIsReusable is the
// regression guard for the recurring one-shot pool-name-holder outage
// (EDGE-RECEIPT-asleep-holder): a one_shot pool session that finishes its
// bounded unit of work exits, and the generic heal path lands it in
// state=asleep with a freeable reason (idle, idle-timeout, ...) — not a
// crash, not a deliberate hold. Nothing in the reconciler closes that bead
// (the "reconciler closes orphaned asleep beads" comment on the caller is
// aspirational, not implemented), so it sits open forever holding the
// identity's runtime session_name. Because this function excluded EVERY
// asleep session from reuse, selectOrPlanPoolSessionBead fell through to a
// fresh create, which collided with the very name this bead still holds:
// derivePoolSessionName -> errPoolSessionNameUnavailable, and buildDesiredState
// refuses to mint ("pool session name unavailable ... session name already
// exists") on every tick until an operator runs `gc session close` by hand.
//
// A one_shot pool's own freeable-asleep exit must be reusable so the ordinary
// wake path (the same one that already handles this fine for other pool
// states, per the "Woke session" / outcome=success log lines) retires the
// exit and remints the identity — matching the reuse this function already
// grants a closed/swept slot with the pool markers intact.
func TestReusablePoolSessionInfo_OneShotAsleepFreeableIsReusable(t *testing.T) {
	t.Parallel()

	bp := &agentBuildParams{}
	cfgAgent := &config.Agent{Name: "claude-sonnet-one-shot", Dir: "fable-nomad", Lifecycle: config.AgentLifecycleOneShot}
	template := "fable-nomad/claude-sonnet-one-shot"

	asleepFreeable := session.Info{
		ID:                  "session-asleep-freeable",
		Template:            template,
		SessionNameMetadata: "fable-nomad--claude-sonnet-one-shot-1-pool",
		PoolManaged:         true,
		PoolSlot:            "1",
		MetadataState:       "asleep",
		SleepReason:         "idle",
	}
	if got := reusablePoolSessionInfo(bp, cfgAgent, template, asleepFreeable, nil); !got {
		t.Fatalf("reusablePoolSessionInfo(one_shot, asleep, sleep_reason=idle) = false; "+
			"want true — a freeable-asleep one_shot exit must be reusable or it blocks its own "+
			"identity name forever (session %s)", asleepFreeable.ID)
	}

	// Control: a deliberately held asleep one_shot session (e.g. quarantine)
	// must stay excluded — freeable-only, not asleep-blanket.
	asleepHeld := asleepFreeable
	asleepHeld.ID = "session-asleep-quarantine"
	asleepHeld.SleepReason = "quarantine"
	if got := reusablePoolSessionInfo(bp, cfgAgent, template, asleepHeld, nil); got {
		t.Fatalf("reusablePoolSessionInfo(one_shot, asleep, sleep_reason=quarantine) = true; " +
			"want false — a deliberately held sleep must still block reuse")
	}

	// Control: a persistent (non-one_shot) pool keeps today's behavior — an
	// asleep session is never reused, even when freeable, so a genuine crash
	// gets a fresh identity instead of resuming a possibly-corrupt conversation.
	persistentAgent := &config.Agent{Name: "claude-sonnet-one-shot", Dir: "fable-nomad"}
	if got := reusablePoolSessionInfo(bp, persistentAgent, template, asleepFreeable, nil); got {
		t.Fatalf("reusablePoolSessionInfo(persistent, asleep, sleep_reason=idle) = true; " +
			"want false — the freeable-asleep reuse carve-out is scoped to lifecycle=one_shot")
	}
}

// TestReusablePoolSessionInfo_OneShotAsleepFreeableWithOpenAssignedWorkNotReusable
// is the regression guard for the wake-reuse-orphans-work outage: a one_shot
// pool session lands asleep with a freeable reason (idle, ...) per the
// carve-out above, but the identity still has an open/in-progress assigned
// work bead attached from before the exit (the step never finished). The
// ordinary wake path (reusablePoolSessionInfo -> true) "reuses" the identity
// without giving the step a real execution turn: the reconciler logs
// `session lifecycle: op=start ... outcome=success`, then the reused session
// drains and lands `orphaned` ~45-55s later with no work done, and the step
// stays in_progress pinned to the now-dead name — retry control never
// re-attempts it because the step still looks claimed.
//
// A one_shot exit that still holds assigned work is not a clean exit: it must
// fall through to fresh-identity creation (the pre-6f1ee854b behavior for
// this case) instead of being reused. This mirrors the assigned-work
// visibility the caller already provides via bp.assignedWorkBeads (the same
// slice sessionBeadHasAssignedWorkInfo checks a few lines below the asleep
// carve-out), not a bypass around it.
func TestReusablePoolSessionInfo_OneShotAsleepFreeableWithOpenAssignedWorkNotReusable(t *testing.T) {
	t.Parallel()

	cfgAgent := &config.Agent{Name: "claude-sonnet-one-shot", Dir: "fable-nomad", Lifecycle: config.AgentLifecycleOneShot}
	template := "fable-nomad/claude-sonnet-one-shot"

	asleepFreeableWithWork := session.Info{
		ID:                  "session-asleep-freeable-with-work",
		Template:            template,
		SessionNameMetadata: "fable-nomad--claude-sonnet-one-shot-2-pool",
		Alias:               "fable-nomad/claude-sonnet-one-shot-2",
		PoolManaged:         true,
		PoolSlot:            "2",
		MetadataState:       "asleep",
		SleepReason:         "idle",
	}

	bp := &agentBuildParams{
		assignedWorkBeads: []beads.Bead{
			{
				// Claimed work is assigned under the session's actor identity
				// (Alias — GC_ALIAS/BEADS_ACTOR, per session.AssigneeIdentifier),
				// not necessarily the raw runtime SessionNameMetadata.
				ID:       "work-in-progress",
				Status:   "in_progress",
				Assignee: asleepFreeableWithWork.Alias,
			},
		},
	}

	if got := reusablePoolSessionInfo(bp, cfgAgent, template, asleepFreeableWithWork, nil); got {
		t.Fatalf("reusablePoolSessionInfo(one_shot, asleep, sleep_reason=idle, open assigned work) = true; "+
			"want false — an asleep one_shot exit that still holds in-progress assigned work must fall "+
			"through to fresh-identity creation, not be wake-reused (session %s)",
			asleepFreeableWithWork.ID)
	}
}

func canonicalPoolFixture(t *testing.T, state, reason, blocker string) (*config.City, *beads.MemStore, beads.Bead) {
	t.Helper()
	cfg := &config.City{
		Workspace: config.Workspace{Name: "trace-town"},
		Session:   config.SessionConfig{Provider: "fake", ParkAlertTo: "operator"},
		Agents: []config.Agent{{
			Name: "lane", StartCommand: "true",
			MinActiveSessions: intPtr(0), MaxActiveSessions: intPtr(1),
		}},
	}
	store := beads.NewMemStore()
	return cfg, store, seedCanonicalPoolHolder(t, store, "lane", state, reason, blocker)
}

func seedCanonicalPoolHolder(t *testing.T, store beads.Store, name, state, reason, blocker string) beads.Bead {
	t.Helper()
	metadata := map[string]string{
		"template": name, "agent_name": name, "alias": name,
		"session_name": "s-" + name, "pool_managed": "true",
		"state": state, "sleep_reason": reason, "slept_at": "2026-03-08T11:00:00Z",
	}
	if blocker != "" {
		metadata[blocker] = "2099-01-01T00:00:00Z"
	}
	holder, err := store.Create(beads.Bead{
		Title: name, Type: sessionBeadType, Labels: []string{sessionBeadLabel, "template:" + name, "agent:" + name},
		Metadata: metadata,
	})
	if err != nil {
		t.Fatal(err)
	}
	return holder
}

func TestCanonicalPoolRoutedWakeRequiresHistory(t *testing.T) {
	// A one-shot build has no persistent start counter. It must leave the
	// sleeping holder to the controller.
	cfg, store, holder := canonicalPoolFixture(t, "asleep", "drained", "")
	createRoutedReadyBeadForReplacement(t, store, "lane", "waiting")
	ds := buildDesiredState("trace-town", t.TempDir(), now, cfg, runtime.NewFake(), store, io.Discard)
	if id := ds.State["s-lane"].routedPoolWakeID; id != "" {
		t.Errorf("planned a routed wake for %s without retry history", id)
	}
	current, err := store.Get(holder.ID)
	if err != nil {
		t.Fatal(err)
	}
	if id := current.Metadata[beadmeta.TriggerBeadIDMetadataKey]; id != "" {
		t.Errorf("rebound sleeping holder to %s without retry history", id)
	}
}

func TestCanonicalPoolRoutedWake(t *testing.T) {
	for _, tc := range []struct {
		name, state, reason, blocker string
		routed, wantStart            bool
	}{
		{"idle", "asleep", "idle", "", true, true},
		{"drained", "asleep", "drained", "", true, true},
		{"terminal", "drained", "", "", true, true},
		{"no ticket", "asleep", "idle", "", false, false},
		{"user hold", "asleep", "user-hold", "", true, false},
		{"wait hold", "asleep", "wait-hold", "", true, false},
		{"suspended", "suspended", "", "", true, false},
		{"timed hold", "asleep", "drained", "held_until", true, false},
		{"quarantine", "asleep", "drained", "quarantined_until", true, false},
		{"drained with wait", "drained", "wait-hold", "", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Date(2026, 3, 8, 12, 0, 0, 0, time.UTC)
			cfg, store, holder := canonicalPoolFixture(t, tc.state, tc.reason, tc.blocker)
			sp := runtime.NewFake()
			var ticket beads.Bead
			if tc.routed {
				ticket = createRoutedReadyBeadForReplacement(t, store, "lane", "waiting")
			}
			var log bytes.Buffer
			build := standaloneBuildAgentsFnWithSessionBeads("trace-town", t.TempDir(), now, &log)
			snapshot, err := loadSessionBeadSnapshot(store)
			if err != nil {
				t.Fatal(err)
			}
			ds := build(cfg, sp, store, nil, snapshot, nil)
			holder, err = store.Get(holder.ID)
			if err != nil {
				t.Fatal(err)
			}
			reconcileSessionBeads(t.Context(), []beads.Bead{holder}, ds.State, map[string]bool{"lane": true},
				cfg, sp, store, newFakeDrainOps(), nil, nil, newDrainTracker(), ds.ScaleCheckCounts,
				false, nil, "trace-town", nil, &clock.Fake{Time: now}, events.Discard, 0, 0, &log, &log)
			if got := sp.IsRunning("s-lane"); got != tc.wantStart {
				t.Fatalf("holder running = %v, want %v after one pass (desired=%d): %s", got, tc.wantStart, len(ds.State), log.String())
			}
			if tc.wantStart && holder.Metadata[beadmeta.TriggerBeadIDMetadataKey] != ticket.ID {
				t.Errorf("holder did not bind the waiting ticket %s", ticket.ID)
			}
		})
	}
}

// Each tick rebuilds demand with the same route history and reconciles the
// resulting sessions, including any holders created or rebound by the build.
func canonicalPoolTicks(t *testing.T, cfg *config.City, store beads.Store, dops drainOps) func(runtime.Provider, int, ...startExecutionOption) int {
	t.Helper()
	var log bytes.Buffer
	build := standaloneBuildAgentsFnWithSessionBeads(cfg.Workspace.Name, t.TempDir(), time.Time{}, &log)
	mailbox := mail.NewFake()
	dt := newDrainTracker()
	tick := 0
	return func(sp runtime.Provider, wantMail int, opts ...startExecutionOption) int {
		t.Helper()
		tick++
		snapshot, err := loadSessionBeadSnapshot(store)
		if err != nil {
			t.Fatal(err)
		}
		ds := build(cfg, sp, store, nil, snapshot, nil)
		ds.sendPoolSlotAlerts(mailbox, cfg.Session.ParkAlertTo, &log)
		msgs, err := mailbox.Inbox(cfg.Session.ParkAlertTo)
		if err != nil {
			t.Fatal(err)
		}
		if len(msgs) != wantMail || (wantMail == 0 && strings.Contains(log.String(), "failed to claim")) {
			t.Fatalf("tick %d: got %d alerts, want %d: %s", tick, len(msgs), wantMail, log.String())
		}
		rows, err := loadSessionBeads(store)
		if err != nil {
			t.Fatal(err)
		}
		opts = append(opts, withStartStabilityWaiter(immediateStartStabilityWaiter),
			withSessionStaleKeyDetectionWaiter(immediateSessionStaleKeyDetectionWaiter))
		return reconcileSessionBeads(t.Context(), rows, ds.State, configuredSessionNamesWithSnapshot(cfg, cfg.Workspace.Name, snapshot),
			cfg, sp, store, dops, ds.AssignedWorkBeads, nil, dt, ds.PoolDesiredCounts, false, nil,
			cfg.Workspace.Name, nil, &clock.Fake{Time: time.Now()}, events.Discard, 0, 0, io.Discard, io.Discard, opts...)
	}
}

func TestCanonicalPoolRoutedDeferredStart(t *testing.T) {
	const budget = config.DefaultMaxWakesPerTick
	for _, tc := range []struct {
		name  string
		lanes int
		hold  bool
	}{
		{"wake budget", 3*budget + 1, false},
		{"in-flight limit", budget + 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, store, _ := canonicalPoolFixture(t, "asleep", "drained", "")
			for i := 2; i <= tc.lanes; i++ {
				a := cfg.Agents[0]
				a.Name = fmt.Sprintf("lane%02d", i)
				cfg.Agents = append(cfg.Agents, a)
				seedCanonicalPoolHolder(t, store, a.Name, "asleep", "drained", "")
			}
			for _, a := range cfg.Agents {
				createRoutedReadyBeadForReplacement(t, store, a.Name, "waiting")
			}
			tick := canonicalPoolTicks(t, cfg, store, newFakeDrainOps())
			sp := newGatedStartProvider()
			if tc.hold {
				tracker := &asyncStartTracker{}
				opts := []startExecutionOption{withAsyncStartExecution(), withAsyncStartLimiter(newAsyncStartLimiter(budget)), withAsyncStartTracker(tracker)}
				if got := tick(sp, 0, opts...); got != budget {
					t.Fatalf("first tick scheduled %d starts, want %d", got, budget)
				}
				held := sp.waitForStarts(t, budget)
				for i := 2; i <= 3; i++ {
					if got := tick(sp, 0, opts...); got != 0 {
						t.Fatalf("tick %d scheduled %d starts with the limiter full", i, got)
					}
				}
				for _, name := range held {
					sp.release(name)
				}
				if !tracker.wait(hangBudget) {
					t.Fatal("held starts did not finish")
				}
			} else {
				for i := 1; i <= 3; i++ {
					if got := tick(sp.Fake, 0); got != budget {
						t.Fatalf("tick %d started %d sessions, want %d", i, got, budget)
					}
				}
			}
			if got := tick(sp.Fake, 0); got != 1 {
				t.Fatalf("first free tick started %d sessions, want the deferred holder", got)
			}
			for _, a := range cfg.Agents {
				name := "s-" + a.Name
				if got := sp.CountCalls("Start", name); got != 1 || !sp.IsRunning(name) {
					t.Errorf("%s: got %d starts, want one running holder", name, got)
				}
			}
		})
	}
}

func TestCanonicalPoolRoutedWaitingOnOwner(t *testing.T) {
	cfg, store, holder := canonicalPoolFixture(t, "asleep", "drained", "")
	owned, err := store.Create(beads.Bead{
		Title: "blocked", Type: "task", Status: "open", Assignee: holder.ID,
		Metadata: map[string]string{beadmeta.RoutedToMetadataKey: "lane"},
	})
	if err != nil {
		t.Fatal(err)
	}
	waiting := createRoutedReadyBeadForReplacement(t, store, "lane", "waiting")
	if err := store.DepAdd(owned.ID, waiting.ID, "blocks"); err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	build := standaloneBuildAgentsFnWithSessionBeads(cfg.Workspace.Name, t.TempDir(), time.Time{}, &log)
	sp := runtime.NewFake()
	for range 2 {
		log.Reset()
		snapshot, err := loadSessionBeadSnapshot(store)
		if err != nil {
			t.Fatal(err)
		}
		ds := build(cfg, sp, store, nil, snapshot, nil)
		if ds.State["s-lane"].routedPoolWakeID != "" || len(ds.poolSlotAlerts) > 0 {
			t.Fatal("assigned sleeping holder must not be reclaimed or treated as a name collision")
		}
		if !strings.Contains(log.String(), "still owns "+owned.ID) || !strings.Contains(log.String(), waiting.ID) {
			t.Fatalf("missing waiting ticket %s and owner assignment %s: %s", waiting.ID, owned.ID, log.String())
		}
	}
}

func TestCanonicalPoolRoutedAlertSurvivesRetry(t *testing.T) {
	cfg, store, _ := canonicalPoolFixture(t, "asleep", "user-hold", "")
	ticket := createRoutedReadyBeadForReplacement(t, store, "lane", "waiting")
	build := standaloneBuildAgentsFnWithSessionBeads("trace-town", t.TempDir(), now, io.Discard)
	sp, mailbox := runtime.NewFake(), mail.NewFake()
	var log bytes.Buffer
	pass := func(provider mail.Provider) {
		t.Helper()
		snapshot, err := loadSessionBeadSnapshot(store)
		if err != nil {
			t.Fatal(err)
		}
		ds := build(cfg, sp, store, nil, snapshot, nil)
		ds.sendPoolSlotAlerts(provider, cfg.Session.ParkAlertTo, &log)
	}
	for range 4 {
		pass(nil)
	}
	if strings.Count(log.String(), "no mail provider") != 1 {
		t.Fatalf("want one fallback diagnostic, got %q", log.String())
	}
	pass(mailbox)
	if msgs, err := mailbox.Inbox("operator"); err != nil || len(msgs) != 1 {
		t.Fatalf("provider restored: got %d alerts, want 1 (err %v)", len(msgs), err)
	}
	// An operator can rearm starts, but this is still the same open route.
	if err := store.SetMetadata(ticket.ID, "gc.pool_retry", "repair"); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		pass(mailbox)
	}
	if msgs, err := mailbox.Inbox("operator"); err != nil || len(msgs) != 1 {
		t.Fatalf("after retry: got %d alerts for one route, want 1 (err %v)", len(msgs), err)
	}
}

func TestCanonicalPoolRoutedStall(t *testing.T) {
	t.Run("repeated drain without claim", func(t *testing.T) {
		cfg, store, _ := canonicalPoolFixture(t, "asleep", "drained", "")
		ticket := createRoutedReadyBeadForReplacement(t, store, "lane", "waiting")
		if err := store.SetMetadata(ticket.ID, "gc.pool_retry", "initial"); err != nil {
			t.Fatal(err)
		}
		sp, dops := runtime.NewFake(), newFakeDrainOps()
		tick := canonicalPoolTicks(t, cfg, store, dops)
		for i := 1; i <= 3; i++ {
			tick(sp, 0)
			names, err := sp.ListRunning("")
			if err != nil || len(names) != 1 {
				t.Fatalf("start %d: running = %v, err = %v", i, names, err)
			}
			if err := dops.setDrainAck(names[0]); err != nil {
				t.Fatal(err)
			}
			stops := &asyncStartTracker{}
			tick(sp, 0, withAsyncDrainAckStopTracker(stops))
			if !stops.wait(hangBudget) || sp.IsRunning(names[0]) {
				t.Fatalf("start %d: %s did not drain", i, names[0])
			}
			// The retiring holder still owns the name on this pass. Its
			// third unclaimed start exhausts the route even after replacement.
			wantMail := 0
			if i == 3 {
				wantMail = 1
			}
			tick(sp, wantMail)
		}
		for range 3 {
			if got := tick(sp, 1); got != 0 {
				t.Fatalf("scheduled %d more starts after three unclaimed drains", got)
			}
		}
		var starts int
		for _, call := range sp.SnapshotCalls() {
			if call.Method == "Start" {
				starts++
			}
		}
		if starts != 3 {
			t.Fatalf("got %d runtime starts, want 3", starts)
		}
		if err := store.SetMetadata(ticket.ID, "unrelated", "edit"); err != nil {
			t.Fatal(err)
		}
		if got := tick(sp, 1); got != 0 {
			t.Fatalf("unrelated edit released %d starts", got)
		}
		if err := store.SetMetadata(ticket.ID, "gc.pool_retry", "repair-1"); err != nil {
			t.Fatal(err)
		}
		if got := tick(sp, 1); got != 1 {
			t.Fatalf("explicit retry scheduled %d starts, want 1 without restarting the controller", got)
		}
	})
	for _, tc := range []struct {
		name      string
		heldTicks int
		wantMail  int
		failSend  bool
	}{
		{"held past bound", 6, 1, false},
		{"clears before bound", 2, 0, false},
		{"mail recovers", 6, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, store, holder := canonicalPoolFixture(t, "asleep", "drained", "")
			sp, mailbox := runtime.NewFake(), mail.NewFake()
			var log bytes.Buffer
			build := standaloneBuildAgentsFnWithSessionBeads("trace-town", t.TempDir(), time.Time{}, io.Discard)
			ticket := createRoutedReadyBeadForReplacement(t, store, "lane", "waiting")
			for tick := 1; tick <= 6; tick++ {
				hold := ""
				if tick <= tc.heldTicks {
					hold = "true"
				}
				if err := store.SetMetadata(holder.ID, "wait_hold", hold); err != nil {
					t.Fatal(err)
				}
				snapshot, err := loadSessionBeadSnapshot(store)
				if err != nil {
					t.Fatal(err)
				}
				ds := build(cfg, sp, store, nil, snapshot, nil)
				if tc.failSend && tick == 3 {
					ds.sendPoolSlotAlerts(mail.NewFailFake(), cfg.Session.ParkAlertTo, &log)
					if !strings.Contains(log.String(), "mail provider unavailable") {
						t.Fatalf("missing send failure: %s", log.String())
					}
				} else {
					ds.sendPoolSlotAlerts(mailbox, cfg.Session.ParkAlertTo, &log)
				}
				if got, want := ds.State["s-lane"].routedPoolWakeID != "", tick > tc.heldTicks && tick <= 3; got != want {
					t.Fatalf("pass %d: wake = %v, want %v", tick, got, want)
				}
				if tc.heldTicks == 2 && tick == 3 {
					if err := store.Close(ticket.ID); err != nil {
						t.Fatal(err)
					}
				}
				msgs, err := mailbox.Inbox("operator")
				if err != nil {
					t.Fatal(err)
				}
				want := tc.wantMail
				if tick < 3 || (tc.failSend && tick == 3) {
					want = 0
				}
				if len(msgs) != want {
					t.Fatalf("pass %d: got %d alerts, want %d", tick, len(msgs), want)
				}
				for _, msg := range msgs {
					for _, field := range []string{"lane", ticket.ID, holder.ID, "gc.pool_retry", "three", "before", "clearing"} {
						if !strings.Contains(msg.Body, field) {
							t.Errorf("alert missing %q: %s", field, msg.Body)
						}
					}
				}
			}
		})
	}
}

func createRoutedReadyBeadForReplacement(t *testing.T, store beads.Store, template, title string) beads.Bead {
	t.Helper()
	b, err := store.Create(beads.Bead{
		Title:    title,
		Type:     "task",
		Status:   "open",
		Metadata: map[string]string{"gc.routed_to": template},
	})
	if err != nil {
		t.Fatalf("create routed ready bead %q: %v", title, err)
	}
	return b
}

func setPoolSessionActive(t *testing.T, store beads.Store, id string) {
	t.Helper()
	for k, v := range map[string]string{
		"state":                     "active",
		"pending_create_claim":      "",
		"pending_create_started_at": "",
	} {
		if err := store.SetMetadata(id, k, v); err != nil {
			t.Fatalf("SetMetadata(%s=%s): %v", k, v, err)
		}
	}
}
