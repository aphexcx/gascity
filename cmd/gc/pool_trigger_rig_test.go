package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/git"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/session/sessiontest"
)

// TestCityPoolIdleSeatAtCap is ruling R9's fixture (test 1 of gf-npvd). The
// pool is full: one alpha seat owns a ticket in progress, a second alpha seat
// holds none, and a beta ticket waits. The planner cannot rebind the idle live
// seat to beta, so it does not select it, and the idle seat gets no scaled wake.
// Its seat is then released through the drain for another repository's ticket.
func TestCityPoolIdleSeatAtCap(t *testing.T) {
	for _, sleepAfterIdle := range []string{"", "1h"} {
		t.Run("sleep_after_idle="+sleepAfterIdle, func(t *testing.T) {
			f := newCityPoolFixture(t)
			f.cfg.Agents[0].MaxActiveSessions = intPtr(2)
			f.cfg.Agents[0].SleepAfterIdle = sleepAfterIdle
			old := time.Now().Add(-24 * time.Hour)
			owner := f.liveAt(t, "rig:alpha", old)
			idle := f.liveAt(t, "rig:alpha", old)
			f.detach(t, idle.ID, old)
			f.route(t, "alpha", "owned")
			f.assign(t, "alpha", "owned", "in_progress", owner.ID)
			f.route(t, "beta", "waiting")
			ds, decisions := f.awake(t, time.Now())
			idleDecision := decisions[idle.Metadata["session_name"]]
			if len(ds.BaseState) != 1 || len(ds.State) != 2 || ds.ScaleCheckCounts["worker"] != 1 || !decisions[owner.Metadata["session_name"]].HasAssignedWork ||
				idleDecision.ShouldWake || idleDecision.Reason != awakeReasonCityPoolUnselected {
				t.Fatalf("planned=%v discovered=%v count=%v decisions=%v", mapKeys(ds.BaseState), mapKeys(ds.State), ds.PoolDesiredCounts, decisions)
			}
		})
	}
}

// TestCityPoolIdleSeatAtCapOne is test 2 of gf-npvd: with a cap of one the
// planner selects nothing at all, and the rule still applies because it is
// keyed on the template, not on whether any session was selected. It asserts
// ComputeAwakeSet only: the controller drains this seat as orphaned
// (TestCityPoolCapOneSeatIsOrphanDrained).
func TestCityPoolIdleSeatAtCapOne(t *testing.T) {
	f := newCityPoolFixture(t)
	f.cfg.Agents[0].MaxActiveSessions = intPtr(1)
	idle := f.canonicalLiveAt(t, time.Now().Add(-24*time.Hour))
	f.route(t, "beta", "waiting")
	ds, decisions := f.awake(t, time.Now())
	got := decisions[idle.Metadata["session_name"]]
	if len(ds.BaseState) != 0 || len(selectedCityPoolDemandSessions(ds.State)) != 0 || ds.PoolDesiredCounts["worker"] != 1 || got.ShouldWake || got.Reason != awakeReasonCityPoolUnselected {
		t.Fatalf("planned=%v selected=%v desired=%v decision=%+v", mapKeys(ds.BaseState), selectedCityPoolDemandSessions(ds.State), ds.PoolDesiredCounts, got)
	}
}

// TestCityPoolSelectedWakeLeavesOtherPoolsAlone is test 4 of gf-npvd: in a
// city whose city pool is full, a rig pool and an unscoped pool keep the
// scaled wake of an idle seat the planner did not select.
func TestCityPoolSelectedWakeLeavesOtherPoolsAlone(t *testing.T) {
	f := newCityPoolFixture(t)
	f.cfg.Agents[0].MaxActiveSessions = intPtr(1)
	f.cfg.Agents = append(f.cfg.Agents,
		config.Agent{Name: "rigworker", Dir: "alpha", Scope: "rig", StartCommand: "true", MinActiveSessions: intPtr(0), MaxActiveSessions: intPtr(2)},
		config.Agent{Name: "plain", StartCommand: "true", MinActiveSessions: intPtr(0), MaxActiveSessions: intPtr(2)},
	)
	old := time.Now().Add(-24 * time.Hour)
	f.canonicalLiveAt(t, old)
	rigIdle := f.liveOf(t, 1, "", old)
	plainIdle := f.liveOf(t, 2, "", old)
	f.route(t, "beta", "waiting")
	f.routeTo(t, 1, "alpha", "rig-ticket")
	f.routeTo(t, 2, "", "plain-ticket")
	ds, decisions := f.awake(t, time.Now())
	templates := ds.cityPoolDemandTemplates()
	if len(templates) != 1 || !templates["worker"] {
		t.Fatalf("city pool templates=%v, want only worker", templates)
	}
	for _, seat := range []beads.Bead{rigIdle, plainIdle} {
		if got := decisions[seat.Metadata["session_name"]]; !got.ShouldWake || got.Reason != "scaled:demand" {
			t.Errorf("%s (%s) decision=%+v, want scaled:demand", seat.Metadata["session_name"], seat.Metadata["template"], got)
		}
	}
}

// TestCityPoolPartialReadKeepsIdleSeatWake is test 5 of gf-npvd: while the
// pool's demand read this tick is partial, the idle seat keeps its wake and the
// partial retention works as before.
func TestCityPoolPartialReadKeepsIdleSeatWake(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prepare func(*cityPoolFixture)
		partial func(*DesiredStateResult)
	}{
		{name: "bound rig store missing", prepare: func(f *cityPoolFixture) { delete(f.rigs, "beta") }},
		{name: "store query partial", partial: func(ds *DesiredStateResult) { ds.StoreQueryPartial = true }},
		{name: "session query partial", partial: func(ds *DesiredStateResult) { ds.SessionQueryPartial = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCityPoolFixture(t)
			f.cfg.Agents[0].MaxActiveSessions = intPtr(1)
			idle := f.canonicalLiveAt(t, time.Now().Add(-24*time.Hour))
			f.route(t, "", "waiting")
			if tc.prepare != nil {
				tc.prepare(f)
			}
			sessions := newSessionBeadSnapshot(f.sessions)
			cr := f.controller(runtime.NewFake())
			ds := cr.loadDemandSnapshot(sessions, nil, "poke", false).result
			if tc.partial != nil {
				tc.partial(&ds)
			}
			if !ds.cityPoolTemplates["worker"] || len(ds.cityPoolDemandTemplates()) != 0 {
				t.Fatalf("eligible=%v complete=%v, want worker eligible and not complete", ds.cityPoolTemplates, ds.cityPoolDemandTemplates())
			}
			input := buildAwakeInputFromReconciler(f.cfg, f.root, sessions.OpenInfos(), ds.PoolDesiredCounts, nil, nil, nil, nil, ds.AssignedWorkBeads, nil, nil, cr.sp, time.Now())
			input.CityPoolDemandSessions = selectedCityPoolDemandSessions(ds.State)
			input.CityPoolDemandTemplates = ds.cityPoolDemandTemplates()
			got := ComputeAwakeSet(input)[idle.Metadata["session_name"]]
			if !got.ShouldWake || got.Reason != "scaled:demand" {
				t.Fatalf("desired=%v decision=%+v, want scaled:demand", ds.PoolDesiredCounts, got)
			}
		})
	}
}

// TestCityPoolSelectedSeatServesItsRig is test 9 of gf-npvd: a beta seat that
// holds no ticket is selected for the waiting beta ticket and used; the rule
// withholds nothing.
func TestCityPoolSelectedSeatServesItsRig(t *testing.T) {
	t.Run("one beta seat", func(t *testing.T) {
		f := newCityPoolFixture(t)
		f.cfg.Agents[0].MaxActiveSessions = intPtr(2)
		seat := f.liveAt(t, "rig:beta", time.Now().Add(-24*time.Hour))
		f.route(t, "beta", "beta-1")
		ds, decisions := f.awake(t, time.Now())
		got := decisions[seat.Metadata["session_name"]]
		if ds.BaseState[seat.Metadata["session_name"]].Env["GC_TRIGGER_BEAD_ID"] != "beta-1" || !got.ShouldWake || got.Reason != "scaled:demand" {
			t.Fatalf("planned=%v decision=%+v", mapKeys(ds.BaseState), got)
		}
		assertNoUnselectedSeat(t, decisions)
	})
	t.Run("rig-aware allocation", func(t *testing.T) {
		f := newCityPoolFixture(t)
		f.cfg.Agents[0].MaxActiveSessions = intPtr(2)
		now := time.Now()
		a := f.live(t, "rig:alpha")
		other := f.liveAt(t, "rig:alpha", now.Add(-24*time.Hour))
		b := f.liveAt(t, "rig:beta", now.Add(-24*time.Hour))
		f.route(t, "beta", "beta-1")
		_, decisions := f.awake(t, now)
		if !decisions[a.Metadata["session_name"]].ShouldWake || !decisions[b.Metadata["session_name"]].ShouldWake || decisions[other.Metadata["session_name"]].ShouldWake {
			t.Fatalf("wake decisions=%v", decisions)
		}
		assertNoUnselectedSeat(t, decisions)
	})
}

func assertNoUnselectedSeat(t *testing.T, decisions map[string]AwakeDecision) {
	t.Helper()
	for name, d := range decisions {
		if d.Reason == awakeReasonCityPoolUnselected {
			t.Errorf("%s withheld by the city pool rule: %+v", name, d)
		}
	}
}

// TestCityPoolTwoIdleSeatsOneWaitingTicket is test 10 of gf-npvd. A full pool
// of two alpha seats with no ticket and one waiting beta ticket: the count of
// one gives only one scaled wake, so the second seat has no wake reason and
// drains as it does without the rule. The first seat, which would have taken
// that wake, was not selected by the planner and is withheld by the rule. Both
// seats are stopped: the waiting ticket needs one of them, and alpha has no
// work for the other. It asserts ComputeAwakeSet only: the controller drains
// both seats as orphaned (TestCityPoolTwoIdleSeatsAreOrphanDrained).
func TestCityPoolTwoIdleSeatsOneWaitingTicket(t *testing.T) {
	f := newCityPoolFixture(t)
	f.cfg.Agents[0].MaxActiveSessions = intPtr(2)
	old := time.Now().Add(-24 * time.Hour)
	first := f.liveAt(t, "rig:alpha", old)
	second := f.liveAt(t, "rig:alpha", old)
	f.route(t, "beta", "waiting")
	ds, decisions := f.awake(t, time.Now())
	firstDecision := decisions[first.Metadata["session_name"]]
	secondDecision := decisions[second.Metadata["session_name"]]
	if ds.PoolDesiredCounts["worker"] != 1 || len(ds.BaseState) != 0 ||
		firstDecision.ShouldWake || firstDecision.Reason != awakeReasonCityPoolUnselected ||
		secondDecision.ShouldWake || secondDecision.Reason != "" {
		t.Fatalf("desired=%v planned=%v first=%+v second=%+v", ds.PoolDesiredCounts, mapKeys(ds.BaseState), firstDecision, secondDecision)
	}
}

// TestCityPoolMinimumSeatKeepsWake is the min_active_sessions row of test 6 of
// gf-npvd (point 5): the planner does not select the minimum's seats for
// another rig's ticket, and the rule never takes the pool below its minimum.
func TestCityPoolMinimumSeatKeepsWake(t *testing.T) {
	for _, tc := range []struct{ max, min, tickets, wantUnselected int }{
		{1, 1, 1, 0}, // asserts ComputeAwakeSet only, not what the controller does with the seat
		{2, 1, 1, 0},
		{2, 2, 1, 0},
		{2, 2, 2, 0},
		// Above the minimum the rule still withholds the second seat.
		{3, 1, 2, 1},
	} {
		t.Run(fmt.Sprintf("max=%d min=%d tickets=%d", tc.max, tc.min, tc.tickets), func(t *testing.T) {
			f := newCityPoolFixture(t)
			f.cfg.Agents[0].MaxActiveSessions = intPtr(tc.max)
			f.cfg.Agents[0].MinActiveSessions = intPtr(tc.min)
			old := time.Now().Add(-24 * time.Hour)
			for i := 0; i < tc.max; i++ {
				if tc.max == 1 {
					f.canonicalLiveAt(t, old)
				} else {
					f.liveAt(t, "rig:alpha", old)
				}
			}
			for i := 0; i < tc.tickets; i++ {
				f.route(t, "beta", fmt.Sprintf("waiting-%d", i))
			}
			ds, decisions := f.awake(t, time.Now())
			awake, unselected := 0, 0
			for _, d := range decisions {
				if d.ShouldWake {
					awake++
				}
				if d.Reason == awakeReasonCityPoolUnselected {
					unselected++
				}
			}
			if awake < tc.min || unselected != tc.wantUnselected {
				t.Fatalf("desired=%v planned=%v awake=%d unselected=%d decisions=%v", ds.PoolDesiredCounts, mapKeys(ds.BaseState), awake, unselected, decisions)
			}
		})
	}
}

// TestCityPoolCustomScaleCheckSeatUntouched is part of test 11 of gf-npvd: a
// city-scoped pool with its own scale_check is not an eligible city pool, so
// its idle seat keeps the scaled wake its command gives it.
func TestCityPoolCustomScaleCheckSeatUntouched(t *testing.T) {
	f := newCityPoolFixture(t)
	f.cfg.Agents[0].ScaleCheck = "echo 1"
	f.cfg.Agents[0].MaxActiveSessions = intPtr(2)
	seat := f.liveAt(t, "rig:alpha", time.Now().Add(-24*time.Hour))
	f.route(t, "beta", "waiting")
	ds, decisions := f.awake(t, time.Now())
	got := decisions[seat.Metadata["session_name"]]
	if len(ds.cityPoolTemplates) != 0 || !got.ShouldWake || got.Reason != "scaled:demand" {
		t.Fatalf("eligible=%v decision=%+v", ds.cityPoolTemplates, got)
	}
}

// canonicalLiveAt adds the live alpha seat of a pool capped at one session.
// Such a pool uses the canonical singleton identity: the template's own name
// and no numbered slot. A numbered seat in it is stale and does not hold the
// slot.
func (f *cityPoolFixture) canonicalLiveAt(t *testing.T, createdAt time.Time) beads.Bead {
	t.Helper()
	b := f.liveAt(t, "rig:alpha", createdAt)
	f.setSessionMetadata(t, b.ID, map[string]string{"agent_name": f.cfg.Agents[0].QualifiedName(), "pool_slot": ""})
	return f.sessions[len(f.sessions)-1]
}

// detach marks a fixture seat detached since at, the way an idle seat looks.
func (f *cityPoolFixture) detach(t *testing.T, id string, at time.Time) {
	t.Helper()
	f.setSessionMetadata(t, id, map[string]string{"detached_at": at.UTC().Format(time.RFC3339)})
}

// setSessionMetadata writes metadata onto a fixture seat and refreshes the
// fixture's snapshot copy of it.
func (f *cityPoolFixture) setSessionMetadata(t *testing.T, id string, kv map[string]string) {
	t.Helper()
	if err := f.store.SetMetadataBatch(id, kv); err != nil {
		t.Fatal(err)
	}
	for i := range f.sessions {
		if f.sessions[i].ID != id {
			continue
		}
		got, err := f.store.Get(id)
		if err != nil {
			t.Fatal(err)
		}
		f.sessions[i] = got
		return
	}
	t.Fatalf("session %s is not in the fixture", id)
}

// assign gives a routed ticket a status and an assignee.
func (f *cityPoolFixture) assign(t *testing.T, rig, id, status, assignee string) {
	t.Helper()
	store := f.store
	if rig != "" {
		store = f.rigs[rig]
	}
	if err := store.Update(id, beads.UpdateOpts{Status: &status, Assignee: &assignee}); err != nil {
		t.Fatal(err)
	}
}

// controller returns a controller over the fixture whose demand snapshot is the
// fixture's planner build.
func (f *cityPoolFixture) controller(sp runtime.Provider) *CityRuntime {
	return &CityRuntime{
		cityName: "fixture", cityPath: f.root, cfg: f.cfg, sp: sp, stderr: io.Discard,
		standaloneCityStore: f.store, standaloneRigStores: f.rigs,
		buildFnWithSessionBeads: func(*config.City, runtime.Provider, beads.Store, map[string]beads.Store, *sessionBeadSnapshot, *sessionReconcilerTraceCycle) DesiredStateResult {
			return f.build()
		},
	}
}

// awake runs the planner and then the wake pass the reconciler runs on its
// result, with the same city pool inputs the reconciler gives it.
func (f *cityPoolFixture) awake(t *testing.T, now time.Time) (DesiredStateResult, map[string]AwakeDecision) {
	t.Helper()
	sessions := newSessionBeadSnapshot(f.sessions)
	cr := f.controller(runtime.NewFake())
	ds := cr.loadDemandSnapshot(sessions, nil, "poke", false).result
	input := buildAwakeInputFromReconciler(f.cfg, f.root, sessions.OpenInfos(), ds.PoolDesiredCounts, nil, nil, nil, nil, ds.AssignedWorkBeads, nil, nil, cr.sp, now)
	input.CityPoolDemandSessions = selectedCityPoolDemandSessions(ds.State)
	input.CityPoolDemandTemplates = ds.cityPoolDemandTemplates()
	return ds, ComputeAwakeSet(input)
}

func triggerRigFixture(t *testing.T) (*agentBuildParams, *config.Agent) {
	t.Helper()
	f := newCityPoolFixture(t)
	a := &f.cfg.Agents[0]
	a.WorkDir = ".worktrees/{{.TriggerRig}}/lane-{{.AgentBase}}"
	a.PreStart = []string{"sh setup.sh --rig {{.TriggerRig}}"}
	bp := newAgentBuildParams("fixture", f.root, f.cfg, runtime.NewFake(), time.Now().UTC(), beads.NewMemStore(), io.Discard)
	return bp, a
}

func TestRigPoolFreshRecoveryKeepsLegacyStoreRef(t *testing.T) {
	f := newCityPoolFixture(t)
	a := &f.cfg.Agents[0]
	a.Dir, a.Scope, a.WakeMode = "alpha", "rig", "fresh"
	template := a.QualifiedName()
	owner := poolSessionBeadWithState("previous-session", "asleep", "")
	owner.Labels = []string{sessionBeadLabel, "template:" + template}
	owner.Metadata["template"] = template
	owner.Metadata["session_name"] = "previous-session"
	owner, err := f.store.Create(owner)
	if err != nil {
		t.Fatal(err)
	}
	f.sessions = append(f.sessions, owner)
	f.route(t, "alpha", "owned")
	if err := f.rigs["alpha"].Update("owned", beads.UpdateOpts{Status: stringPtr("in_progress"), Assignee: &owner.ID}); err != nil {
		t.Fatal(err)
	}
	ds := f.build()
	if len(ds.BaseState) != 1 {
		t.Fatalf("planned=%v, want one replacement", mapKeys(ds.BaseState))
	}
	for name, tp := range ds.BaseState {
		if name == owner.Metadata["session_name"] || tp.Env["GC_TRIGGER_BEAD_ID"] != "owned" || tp.Env["GC_TRIGGER_BEAD_STORE_REF"] != "" {
			t.Fatalf("replacement=%s, trigger=%q/%q", name, tp.Env["GC_TRIGGER_BEAD_ID"], tp.Env["GC_TRIGGER_BEAD_STORE_REF"])
		}
	}
}

func TestPoolTriggerWorkDirExpandsTriggerRig(t *testing.T) {
	bp, a := triggerRigFixture(t)
	for _, tc := range []struct{ ref, rig string }{
		{"rig:alpha", "alpha"}, {"alpha", "alpha"}, {"city", ""}, {"city:x", ""}, {"rig:unknown", ""}, {"rig:../x", ""}, {"class:session", ""}, {"", ""},
	} {
		t.Run(tc.ref, func(t *testing.T) {
			got := poolTriggerWorkDir(bp, a, "worker-1", SessionRequest{WorkBeadID: "work-1", WorkStoreRef: tc.ref})
			want := filepath.Join(bp.cityPath, ".worktrees", tc.rig, "lane-worker.pool-1")
			if got != want {
				t.Fatalf("work_dir=%q, want %q", got, want)
			}
		})
	}
}

func TestResolveTemplateExpandsTriggerRigInPreStart(t *testing.T) {
	bp, a := triggerRigFixture(t)
	a.WorkDir = ".worktrees/{{.AgentBase}}"
	tp, err := resolveTemplateForSessionBeadInfo(bp, a, "worker", nil, session.Info{TriggerBeadID: "work-1", TriggerBeadStoreRef: "rig:alpha"})
	if err != nil {
		t.Fatal(err)
	}
	if len(tp.Hints.PreStart) != 1 || tp.Hints.PreStart[0] != "sh setup.sh --rig alpha" {
		t.Fatalf("pre_start=%q", tp.Hints.PreStart)
	}
}

func TestPoolSessionWorkDirAgreesAtCreateAndStart(t *testing.T) {
	bp, a := triggerRigFixture(t)
	instance := a.PoolSlotInstance(1)
	for _, ref := range []string{"rig:alpha", "alpha", "city", ""} {
		t.Run(ref, func(t *testing.T) {
			created := poolTriggerWorkDir(bp, a, instance.QualifiedName(), SessionRequest{WorkBeadID: "work-1", WorkStoreRef: ref})
			tp, err := resolveTemplateForSessionBeadInfo(bp, &instance, instance.QualifiedName(), nil, session.Info{TriggerBeadID: "work-1", TriggerBeadStoreRef: ref})
			if err != nil {
				t.Fatal(err)
			}
			if created == "" || tp.WorkDir != created {
				t.Fatalf("created=%q start=%q", created, tp.WorkDir)
			}
		})
	}
}

// A city pool's lane has no rig of its own, and its folder is still empty when
// its first start is prepared. The rig of its ticket has to answer then, not
// the city's repository that git finds above the empty folder.
func TestTriggerRigLaneStartFollowsItsRigsSSHCommand(t *testing.T) {
	const wrapper, key = "/opt/deploy-key-wrapper", "ssh -i /made-up/city-key"
	withheld, keepalive := "", git.SSHKeepaliveCommand()
	for name, tc := range map[string]struct {
		city, rig string // each repository's core.sshCommand
		workDir   string // the agent's work_dir, when it is not the fixture's
		preStart  []string
		worktree  bool // pre_start has already made the lane's worktree
		want      string
	}{
		"the rig's wrapper beside a key of the city": {city: key, rig: wrapper, want: withheld},
		"the rig's wrapper":                          {rig: wrapper, want: withheld},
		"a rig without a command":                    {city: wrapper, want: keepalive},
		"only pre_start names the rig":               {city: wrapper, workDir: ".worktrees/{{.AgentBase}}", want: keepalive},
		"a later start reads the lane's worktree":    {city: wrapper, rig: wrapper, worktree: true, want: keepalive},
		"a session that works in the city":           {city: wrapper, workDir: "agents/{{.AgentBase}}", preStart: []string{"true"}, want: withheld},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("GIT_SSH_COMMAND", "")
			t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
			t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
			bp, a := triggerRigFixture(t)
			if tc.workDir != "" {
				a.WorkDir = tc.workDir
			}
			if tc.preStart != nil {
				a.PreStart = tc.preStart
			}
			instance := a.PoolSlotInstance(1)
			store := beads.NewMemStore()
			bead, err := store.Create(beads.Bead{Title: "worker", Type: sessionBeadType, Metadata: map[string]string{
				"session_name": "s-gc-test", "template": a.QualifiedName(), "state": "creating",
				beadmeta.TriggerBeadIDMetadataKey: "work-1", beadmeta.TriggerBeadStoreRefMetadataKey: "rig:alpha",
			}})
			if err != nil {
				t.Fatal(err)
			}
			info := sessiontest.SeedBead(t, bead)
			tp, err := resolveTemplateForSessionBeadInfo(bp, &instance, instance.QualifiedName(), nil, info)
			if err != nil {
				t.Fatal(err)
			}
			repos := map[string]string{bp.cityPath: tc.city, filepath.Join(bp.cityPath, "alpha"): tc.rig}
			if tc.worktree {
				repos[tp.WorkDir] = ""
			}
			for dir, command := range repos {
				if err := os.MkdirAll(dir, 0o755); err != nil {
					t.Fatal(err)
				}
				runGitInTest(t, dir, "init")
				if command != "" {
					runGitInTest(t, dir, "config", "core.sshCommand", command)
				}
			}

			prepared, err := prepareStartCandidateForCity(startCandidate{info: info, tp: tp},
				bp.cityPath, bp.cityName, bp.city, nil, store, clock.Real{}, io.Discard, nil)
			if err != nil {
				t.Fatal(err)
			}
			if got, ok := prepared.cfg.Env["GIT_SSH_COMMAND"]; !ok || got != tc.want {
				t.Errorf("GIT_SSH_COMMAND = %q (set: %t), want %q", got, ok, tc.want)
			}
		})
	}
}

func TestCityPoolMinimumPreservesLiveSessionRig(t *testing.T) {
	f := newCityPoolFixture(t)
	f.cfg.Agents[0].MinActiveSessions = intPtr(1)
	b := f.live(t, "rig:alpha")
	// Outside post-create protection the idle live session can fill a minimum
	// seat without receiving a new ticket.
	if err := f.store.Update(b.ID, beads.UpdateOpts{Metadata: map[string]string{"state_reason": "idle"}}); err != nil {
		t.Fatal(err)
	}
	var err error
	f.sessions[0], err = f.store.Get(b.ID)
	if err != nil {
		t.Fatal(err)
	}
	ds := f.build()
	got, err := f.store.Get(b.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(ds.State) != 1 || got.Metadata[beadmeta.TriggerBeadStoreRefMetadataKey] != "rig:alpha" {
		t.Fatalf("minimum changed live seat: sessions=%d trigger ref=%q", len(ds.State), got.Metadata[beadmeta.TriggerBeadStoreRefMetadataKey])
	}
}

func TestTriggerRigEmptyWithoutTrigger(t *testing.T) {
	for _, tc := range []struct {
		name, dir string
		info      session.Info
	}{
		{"manual", "", session.Info{ManualSession: true, TriggerBeadStoreRef: "rig:alpha"}},
		{"named", "", session.Info{Alias: "named", TriggerBeadID: "work-1", TriggerBeadStoreRef: "city:fixture"}},
		{"rig", "alpha", session.Info{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bp, a := triggerRigFixture(t)
			a.Dir = tc.dir
			a.WorkDir = "work/{{.TriggerRig}}/lane"
			a.PreStart = []string{"rig=[{{.Rig}}] trigger=[{{.TriggerRig}}]"}
			tp, err := resolveTemplateForSessionBeadInfo(bp, a, a.QualifiedName(), nil, tc.info)
			if err != nil {
				t.Fatal(err)
			}
			want := "rig=[" + tc.dir + "] trigger=[]"
			if tp.WorkDir != filepath.Join(bp.cityPath, "work", "lane") || len(tp.Hints.PreStart) != 1 || tp.Hints.PreStart[0] != want {
				t.Fatalf("dir=%q pre_start=%q", tp.WorkDir, tp.Hints.PreStart)
			}
		})
	}
}

// cityPoolTicks drives the planner and the session reconciler over a city pool
// fixture the way the controller tick does, on a fake clock and a fake
// provider. The controller tick itself reads the real clock, which would put
// the five-minute drain deadline out of a test's reach.
type cityPoolTicks struct {
	t      *testing.T
	f      *cityPoolFixture
	sp     *runtime.Fake
	clk    *clock.Fake
	dt     *drainTracker
	dops   drainOps
	stdout bytes.Buffer
	stderr bytes.Buffer
	// rp is the provider the reconciler observes, when a test wraps sp.
	rp runtime.Provider
	// trace, when set, records the next pass's decisions.
	trace *sessionReconcilerTraceCycle
}

func newCityPoolTicks(t *testing.T, f *cityPoolFixture) *cityPoolTicks {
	t.Helper()
	sp := runtime.NewFake()
	return &cityPoolTicks{t: t, f: f, sp: sp, clk: &clock.Fake{Time: time.Now().UTC()}, dt: newDrainTracker(), dops: newDrainOps(sp)}
}

// start runs a fixture seat in the fake provider with the generation and
// instance token a started seat carries. Its idle probe answers that the seat
// is at rest.
func (h *cityPoolTicks) start(seat beads.Bead) {
	h.t.Helper()
	name := seat.Metadata["session_name"]
	token := "token-" + name
	h.f.setSessionMetadata(h.t, seat.ID, map[string]string{"generation": "1", "continuation_epoch": "1", "instance_token": token})
	if err := h.sp.Start(context.Background(), name, runtime.Config{Command: "true"}); err != nil {
		h.t.Fatal(err)
	}
	if err := h.sp.SetMeta(name, "GC_INSTANCE_TOKEN", token); err != nil {
		h.t.Fatal(err)
	}
	h.sp.WaitForIdleErrors[name] = nil
}

// cityPoolTickPlan is one tick's demand snapshot and the inputs the controller
// derives from it for the reconciler.
type cityPoolTickPlan struct {
	snap                          *sessionBeadSnapshot
	ds                            DesiredStateResult
	counts                        map[string]int
	work                          []beads.Bead
	workRefs                      []string
	workStores                    []beads.Store
	cityPoolTemplatesThisSnapshot map[string]bool
}

func (h *cityPoolTicks) plan() cityPoolTickPlan {
	h.t.Helper()
	f := h.f
	snap, err := loadSessionBeadSnapshot(f.store)
	if err != nil {
		h.t.Fatal(err)
	}
	ds := buildDesiredStateWithSessionBeadsAt("fixture", f.root, h.clk.Now(), h.clk.Now(), f.cfg, h.sp, f.store, f.rigs, snap, nil, &h.stderr, nil)
	owned, demand, refs := poolDemandAssignedWork(f.cfg, f.root, f.store, snap.OpenInfos(), ds.AssignedWorkBeads, ds.AssignedWorkStoreRefs, ds.PoolStartDeferredTriggers)
	counts := retainScaleCheckPartialPoolDesired(f.cfg,
		PoolDesiredCounts(ComputePoolDesiredStatesDeferring(f.cfg, demand, refs, owned, snap.OpenInfos(), ds.ScaleCheckCounts, ds.cityPoolWakeDemand, ds.PoolStartDeferredTriggers, nil, ds.PoolStartDecisionTime)),
		snap, effectivePoolPartialRetentionTemplates(ds))
	work, workRefs, workStores := filterAssignedWorkBeadsForSessionWakeWithStores(f.cfg, f.root, f.store, snap.OpenInfos(), ds.AssignedWorkBeads, ds.AssignedWorkStoreRefs, ds.AssignedWorkStores)
	return cityPoolTickPlan{snap: snap, ds: ds, counts: counts, work: work, workRefs: workRefs, workStores: workStores, cityPoolTemplatesThisSnapshot: ds.cityPoolDemandTemplates()}
}

func (h *cityPoolTicks) reconcile(p cityPoolTickPlan) {
	h.t.Helper()
	f := h.f
	var sp runtime.Provider = h.sp
	if h.rp != nil {
		sp = h.rp
	}
	reconcileSessionBeadsTracedWithNamedDemand(
		context.Background(), f.root, p.snap.OpenForReconcile(), p.snap, p.ds.State,
		configuredSessionNamesWithSnapshot(f.cfg, "fixture", p.snap), f.cfg, sp, beads.SessionStore{Store: f.store},
		h.dops, p.work, f.rigs, nil, h.dt, nil, p.counts,
		p.ds.NamedSessionDemand, p.ds.NamedSessionRoutedDemand, p.ds.snapshotQueryPartial(), nil, "fixture",
		nil, h.clk, events.Discard, 0, 0, &h.stdout, &h.stderr, h.trace,
		withStartStabilityWaiter(immediateStartStabilityWaiter),
		withSessionStaleKeyDetectionWaiter(immediateSessionStaleKeyDetectionWaiter),
		withReadyAssignedFlags(readyAssignedFlagsForBeads(p.ds.ReadyAssigned, p.work, p.workRefs)),
		withPoolStartDeferrals(p.ds.PoolStartDeferredTriggers, p.workRefs),
		withCityPoolDemandTemplates(p.cityPoolTemplatesThisSnapshot),
		withAssignedWorkStores(p.workStores),
	)
}

// tick runs one planner build and one reconciler pass, lets the idle probes
// the pass launched answer, and checks the pool's cap.
func (h *cityPoolTicks) tick() {
	h.t.Helper()
	h.reconcileGated(h.plan())
}

// reconcileGated runs one reconciler pass whose idle probes answer only after
// the pass ends, as a real probe outlasts the tick that launched it. The
// previous pass's probes have settled, so no probe reads the gates while they
// are replaced.
func (h *cityPoolTicks) reconcileGated(p cityPoolTickPlan) {
	h.t.Helper()
	gates := make(map[string]chan struct{})
	for name := range h.sp.WaitForIdleErrors {
		gates[name] = make(chan struct{})
		h.sp.WaitForIdleGates[name] = gates[name]
	}
	h.reconcile(p)
	for _, gate := range gates {
		close(gate)
	}
	h.settleProbes()
	h.requireWithinCap()
}

// settleProbes waits for the idle probes launched by the last pass.
func (h *cityPoolTicks) settleProbes() {
	h.t.Helper()
	var pending []string
	h.dt.mu.Lock()
	for id, probe := range h.dt.idleProbes {
		if probe != nil && !probe.ready {
			pending = append(pending, id)
		}
	}
	h.dt.mu.Unlock()
	for _, id := range pending {
		waitForIdleProbeReady(h.t, h.dt, id)
	}
}

// running lists the pool sessions the fake provider runs.
func (h *cityPoolTicks) running() []string {
	h.t.Helper()
	names, err := h.sp.ListRunning("")
	if err != nil {
		h.t.Fatal(err)
	}
	return names
}

func (h *cityPoolTicks) requireWithinCap() {
	h.t.Helper()
	if limit := *h.f.cfg.Agents[0].MaxActiveSessions; len(h.running()) > limit {
		h.t.Fatalf("%d sessions running %v, above max_active_sessions %d\n%s", len(h.running()), h.running(), limit, h.stderr.String())
	}
}

func (h *cityPoolTicks) isRunning(seat beads.Bead) bool {
	return h.sp.IsRunning(seat.Metadata["session_name"])
}

// draining reports the reason of the reconciler's tracked drain of seat.
func (h *cityPoolTicks) draining(seat beads.Bead) string {
	if ds := h.dt.get(seat.ID); ds != nil {
		return ds.reason
	}
	return ""
}

// startedFor returns the session started for a ticket in rig, if any.
func (h *cityPoolTicks) startedFor(rig string) string {
	h.t.Helper()
	rows, err := loadSessionBeads(h.f.store)
	if err != nil {
		h.t.Fatal(err)
	}
	for _, b := range rows {
		name := b.Metadata["session_name"]
		if b.Metadata[beadmeta.TriggerBeadStoreRefMetadataKey] == "rig:"+rig && h.sp.IsRunning(name) {
			return name
		}
	}
	return ""
}

// neverAckedDrainOps is a worker that never acknowledges a drain, so only the
// reconciler's deadline stops it.
type neverAckedDrainOps struct{ drainOps }

func (neverAckedDrainOps) isDrainAcked(string) (bool, error) { return false, nil }

// r9Pool is ruling R9's full pool on the reconciler harness: an alpha seat
// owns a ticket in progress, a second alpha seat holds none, and a beta ticket
// waits. It returns the owner and the idle seat, both running.
func r9Pool(t *testing.T, f *cityPoolFixture, h *cityPoolTicks) (owner, idle beads.Bead) {
	t.Helper()
	f.cfg.Agents[0].MaxActiveSessions = intPtr(2)
	old := h.clk.Now().Add(-24 * time.Hour)
	owner = f.liveAt(t, "rig:alpha", old)
	idle = f.liveAt(t, "rig:alpha", old)
	f.detach(t, idle.ID, old)
	h.start(owner)
	h.start(idle)
	f.route(t, "alpha", "owned")
	f.assign(t, "alpha", "owned", "in_progress", owner.ID)
	f.route(t, "beta", "waiting")
	return owner, idle
}

// TestCityPoolIdleSeatYieldsToWaitingTicket is test 3 of gf-npvd: the whole
// chain through the reconciler on R9's pool. The idle alpha seat passes the
// idle observation, drains, is asked to end, and stops; a later tick starts
// the session for the waiting beta ticket while the owner keeps working. No
// tick runs more sessions than max_active_sessions.
func TestCityPoolIdleSeatYieldsToWaitingTicket(t *testing.T) {
	const tickInterval = 30 * time.Second
	for _, tc := range []struct {
		name     string
		neverAck bool
	}{
		{"stopped by its acknowledgment", false},
		{"stopped at the drain deadline", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCityPoolFixture(t)
			h := newCityPoolTicks(t, f)
			owner, seat := r9Pool(t, f, h)
			if tc.neverAck {
				h.dops = neverAckedDrainOps{h.dops}
			}
			first := h.clk.Now()
			var drainAt, stopAt, startAt time.Time
			var drainTick, stopTick, startTick int
			for tick := 1; tick <= 40 && startAt.IsZero(); tick++ {
				h.tick()
				if !h.isRunning(owner) {
					t.Fatalf("tick %d stopped the owner of the alpha ticket\n%s", tick, h.stdout.String())
				}
				switch {
				case drainAt.IsZero() && h.draining(seat) != "":
					drainAt, drainTick = h.clk.Now(), tick
					if got := h.draining(seat); got != "no-wake-reason" {
						t.Fatalf("drain reason=%q, want no-wake-reason", got)
					}
				case stopAt.IsZero() && !drainAt.IsZero() && !h.isRunning(seat):
					stopAt, stopTick = h.clk.Now(), tick
				}
				if name := h.startedFor("beta"); name != "" && !stopAt.IsZero() {
					startAt, startTick = h.clk.Now(), tick
				}
				h.clk.Time = h.clk.Time.Add(tickInterval)
			}
			if drainAt.IsZero() || stopAt.IsZero() || startAt.IsZero() {
				t.Fatalf("drain at %v (tick %d), stop at %v (tick %d), beta start at %v (tick %d); running=%v\nstdout:\n%s\nstderr:\n%s",
					drainAt, drainTick, stopAt, stopTick, startAt, startTick, h.running(), h.stdout.String(), h.stderr.String())
			}
			t.Logf("waiting ticket first seen at tick 1 (T+0); drain begins tick %d (T+%v); seat stopped tick %d (T+%v); beta session running tick %d (T+%v); ticks every %v",
				drainTick, drainAt.Sub(first), stopTick, stopAt.Sub(first), startTick, startAt.Sub(first), tickInterval)
		})
	}
}

// TestCityPoolCapOneSeatIsOrphanDrained pins what the base already does at a
// cap of one (reported on gf-npvd): the planner selects no session of the
// template, so the desired-state overlay leaves the idle seat out ("the pool
// wants 0 instances") and the not-desired arm drains it as orphaned on the
// first tick. That existing path is not this change's; the wake rule never
// sees the seat.
func TestCityPoolCapOneSeatIsOrphanDrained(t *testing.T) {
	f := newCityPoolFixture(t)
	f.cfg.Agents[0].MaxActiveSessions = intPtr(1)
	h := newCityPoolTicks(t, f)
	seat := f.canonicalLiveAt(t, h.clk.Now().Add(-24*time.Hour))
	h.start(seat)
	f.route(t, "beta", "waiting")
	h.tick()
	if got := h.draining(seat); got != "orphaned" {
		t.Fatalf("drain reason=%q, want orphaned\n%s", got, h.stdout.String())
	}
}

// claim makes seat claim a new alpha ticket the way the hook does: the ticket
// in progress under the seat, and the claim stamped on the seat's own row.
func (h *cityPoolTicks) claim(seat beads.Bead, ticket string) {
	h.t.Helper()
	h.f.route(h.t, "alpha", ticket)
	h.f.assign(h.t, "alpha", ticket, "in_progress", seat.ID)
	if err := h.f.store.SetMetadata(seat.ID, beadmeta.CurrentClaimBeadIDMetadataKey, ticket); err != nil {
		h.t.Fatal(err)
	}
}

// TestCityPoolUnselectedSeatLiveClaim is test 7 of gf-npvd: the claim race.
func TestCityPoolUnselectedSeatLiveClaim(t *testing.T) {
	t.Run("claim after the snapshot is kept by the live-claim veto", func(t *testing.T) {
		f := newCityPoolFixture(t)
		h := newCityPoolTicks(t, f)
		_, seat := r9Pool(t, f, h)
		h.tick() // launches the idle observation
		h.clk.Time = h.clk.Time.Add(30 * time.Second)
		p := h.plan() // the snapshot sees no claim
		// The live-claim check finds the claimed ticket by its id: in the city's
		// store, or in the store of the rig whose prefix the id carries. A
		// ticket a rig's store creates carries that prefix, so this one does.
		late := f.cfg.Rigs[0].EffectivePrefix() + "-late"
		h.claim(seat, late)
		h.reconcileGated(p)
		want := fmt.Sprintf("Skipping no-wake-reason drain for '%s': session holds live claim %s", seat.Metadata["session_name"], late)
		if h.draining(seat) != "" || !strings.Contains(h.stdout.String(), want) {
			t.Fatalf("drain=%q, want none by the live-claim veto\n%s", h.draining(seat), h.stdout.String())
		}
		for tick := 0; tick < 12; tick++ {
			h.clk.Time = h.clk.Time.Add(30 * time.Second)
			h.tick()
			if !h.isRunning(seat) || h.draining(seat) != "" {
				t.Fatalf("tick %d: running=%v drain=%q\n%s", tick, h.isRunning(seat), h.draining(seat), h.stdout.String())
			}
		}
	})
	t.Run("claim while the drain runs cancels it", func(t *testing.T) {
		f := newCityPoolFixture(t)
		h := newCityPoolTicks(t, f)
		_, seat := r9Pool(t, f, h)
		for tick := 0; tick < 6 && h.draining(seat) == ""; tick++ {
			h.tick()
			h.clk.Time = h.clk.Time.Add(30 * time.Second)
		}
		if h.draining(seat) != "no-wake-reason" {
			t.Fatalf("drain=%q, want no-wake-reason\n%s", h.draining(seat), h.stdout.String())
		}
		// Point 4: beginning the drain writes nothing to the session row; the
		// drain lives in the tracker and the runtime's GC_DRAIN_ACK. The row
		// reads state=draining only once a later pass consumes that ack
		// (markDrainAckStopPending), and only from then does the claim-side
		// fence refuse. A claim landing before that is seen by the ack-time
		// assigned-work check and cancels the drain.
		state, _, err := sessionFrontDoor(f.store).GetState(seat.ID)
		if err != nil || state == session.StateDraining {
			t.Fatalf("session row state=%q err=%v during the reconciler's drain", state, err)
		}
		h.claim(seat, "claimed-during-drain")
		// Twelve ticks of thirty seconds run past the five-minute deadline.
		for tick := 0; tick < 12; tick++ {
			h.tick()
			if !h.isRunning(seat) {
				t.Fatalf("tick %d stopped the seat that claimed a ticket\n%s", tick, h.stdout.String())
			}
			h.clk.Time = h.clk.Time.Add(30 * time.Second)
		}
		if h.draining(seat) != "" {
			t.Fatalf("drain=%q, want it canceled", h.draining(seat))
		}
	})
}

// TestCityPoolUnselectedSeatDrainsOnlyWhenQuiet is test 8 of gf-npvd (point 3,
// ruled): a seat that holds no ticket is drained on this account only once it
// passes the idle observation, the same probe-then-activity reading the idle
// drain uses. A provider that cannot make that observation never has a seat
// stopped on this account.
func TestCityPoolUnselectedSeatDrainsOnlyWhenQuiet(t *testing.T) {
	t.Run("activity inside the observation window", func(t *testing.T) {
		f := newCityPoolFixture(t)
		h := newCityPoolTicks(t, f)
		_, seat := r9Pool(t, f, h)
		name := seat.Metadata["session_name"]
		h.tick() // the probe finds the seat at rest
		if h.draining(seat) != "" {
			t.Fatalf("drain began before the observation passed")
		}
		// The seat works after the probe answered: a turn is under way.
		h.sp.SetActivity(name, h.clk.Now().Add(time.Second))
		h.clk.Time = h.clk.Time.Add(30 * time.Second)
		h.tick()
		if h.draining(seat) != "" {
			t.Fatalf("drained a seat that showed activity inside the observation window")
		}
		h.clk.Time = h.clk.Time.Add(30 * time.Second)
		h.tick() // a new probe; no activity since
		if h.draining(seat) != "" {
			t.Fatalf("drain began before the second observation passed")
		}
		h.clk.Time = h.clk.Time.Add(30 * time.Second)
		h.tick()
		if h.draining(seat) != "no-wake-reason" {
			t.Fatalf("drain=%q, want no-wake-reason once the observation passed\n%s", h.draining(seat), h.stdout.String())
		}
	})
	t.Run("provider cannot observe activity", func(t *testing.T) {
		f := newCityPoolFixture(t)
		h := newCityPoolTicks(t, f)
		_, seat := r9Pool(t, f, h)
		h.sp.SleepCapabilityValue = runtime.SessionSleepCapabilityTimedOnly
		for tick := 0; tick < 12; tick++ {
			h.tick()
			if !h.isRunning(seat) || h.draining(seat) != "" {
				t.Fatalf("tick %d: running=%v drain=%q", tick, h.isRunning(seat), h.draining(seat))
			}
			h.clk.Time = h.clk.Time.Add(30 * time.Second)
		}
	})
}

// requireKept runs twelve passes thirty seconds apart, past the five-minute
// drain deadline, with the seat's idle probe answering that it is at rest. It
// fails if any pass began a drain of the seat or stopped it.
func (h *cityPoolTicks) requireKept(seat beads.Bead) {
	h.t.Helper()
	for tick := 1; tick <= 12; tick++ {
		h.tick()
		if !h.isRunning(seat) || h.draining(seat) != "" {
			h.t.Fatalf("pass %d: running=%v drain=%q\nstdout:\n%s\nstderr:\n%s", tick, h.isRunning(seat), h.draining(seat), h.stdout.String(), h.stderr.String())
		}
		h.clk.Time = h.clk.Time.Add(30 * time.Second)
	}
}

// attachmentUnreadableProvider is a runtime that cannot read one session's
// attachment: the liveness observation an attachment read makes
// (workerSessionTargetAttachedWithConfig) fails as unavailable, while every
// other observation of that session, its liveness and its activity, succeeds.
type attachmentUnreadableProvider struct {
	*runtime.Fake
	session string
}

func (p attachmentUnreadableProvider) ObserveLivenessWithError(name string, processNames []string) (runtime.Liveness, error) {
	if name == p.session && calledFrom("workerSessionTargetAttachedWithConfig") {
		return runtime.Liveness{}, fmt.Errorf("attachment observation for %s: %w", name, runtime.ErrRuntimeUnavailable)
	}
	return runtime.ObserveLiveness(p.Fake, name, processNames), nil
}

// calledFrom reports whether the function fn of this package is on the
// caller's stack.
func calledFrom(fn string) bool {
	pcs := make([]uintptr, 64)
	frames := goruntime.CallersFrames(pcs[:goruntime.Callers(2, pcs)])
	for {
		frame, more := frames.Next()
		if strings.HasSuffix(frame.Function, "."+fn) {
			return true
		}
		if !more {
			return false
		}
	}
}

// TestCityPoolAttachedPersonKeepsWithheldSeat is order 1 of gf-65ln, on the
// reconciler harness: R9's pool with a person attached to the seat the city
// pool rule withholds. The controller reads the attachment of every live seat
// of an eligible city pool, so the seat wakes "attached" and no drain begins.
// When that attachment cannot be read, the seat's lifecycle is deferred, and
// stderr says so.
func TestCityPoolAttachedPersonKeepsWithheldSeat(t *testing.T) {
	for _, sleepAfterIdle := range []string{"", "1h"} {
		t.Run("attached, sleep_after_idle="+sleepAfterIdle, func(t *testing.T) {
			f := newCityPoolFixture(t)
			f.cfg.Agents[0].SleepAfterIdle = sleepAfterIdle
			h := newCityPoolTicks(t, f)
			_, seat := r9Pool(t, f, h)
			h.sp.SetAttached(seat.Metadata["session_name"], true)
			h.requireKept(seat)
		})
	}
	t.Run("attachment unreadable", func(t *testing.T) {
		f := newCityPoolFixture(t)
		h := newCityPoolTicks(t, f)
		_, seat := r9Pool(t, f, h)
		name := seat.Metadata["session_name"]
		h.rp = attachmentUnreadableProvider{Fake: h.sp, session: name}
		h.requireKept(seat)
		want := fmt.Sprintf("session reconciler: deferring lifecycle for %s after runtime observation failure", name)
		if !strings.Contains(h.stderr.String(), want) {
			t.Fatalf("stderr does not say the drain was deferred (want %q):\n%s", want, h.stderr.String())
		}
	})
}

// TestCityPoolProbeFromItsOwnPassBeginsNoDrain is order 4 of gf-65ln: the
// observation the withheld seat's drain waits for comes from an earlier pass.
// A probe that has answered within the pass that reads it (the state a probe
// launched by this pass and answered before the city pool arm leaves) begins no
// drain that pass; the next pass reads the same probe as from an earlier pass
// and the drain begins.
func TestCityPoolProbeFromItsOwnPassBeginsNoDrain(t *testing.T) {
	f := newCityPoolFixture(t)
	h := newCityPoolTicks(t, f)
	_, seat := r9Pool(t, f, h)
	probe := h.dt.startIdleProbe(seat.ID)
	h.dt.finishIdleProbe(seat.ID, probe, true, h.clk.Now())
	h.tick()
	if got := h.draining(seat); got != "" {
		t.Fatalf("drain=%q began on a probe that answered inside its own pass\n%s", got, h.stdout.String())
	}
	h.clk.Time = h.clk.Time.Add(30 * time.Second)
	h.tick()
	if got := h.draining(seat); got != "no-wake-reason" {
		t.Fatalf("drain=%q on the next pass, want no-wake-reason from the earlier pass's probe\n%s", got, h.stdout.String())
	}
}

// TestCityPoolDrainCarriesWakeReason is order 5 of gf-65ln: the drain of a seat
// the city pool rule withholds names the wake reason in the "Draining session"
// line and in the drain decision's trace payload.
func TestCityPoolDrainCarriesWakeReason(t *testing.T) {
	f := newCityPoolFixture(t)
	h := newCityPoolTicks(t, f)
	_, seat := r9Pool(t, f, h)
	name := seat.Metadata["session_name"]
	h.tick() // launches the idle observation
	h.clk.Time = h.clk.Time.Add(30 * time.Second)

	tracer := newSessionReconcilerTracer(f.root, "fixture", io.Discard)
	now := h.clk.Now()
	if _, err := tracer.armStore.upsertArm(TraceArm{
		ScopeType: TraceArmScopeTemplate, ScopeValue: f.cfg.Agents[0].QualifiedName(), Source: TraceArmSourceManual, Level: TraceModeDetail,
		ArmedAt: now, ExpiresAt: now.Add(15 * time.Minute), LastExtendedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("upsert arm: %v", err)
	}
	cycle := tracer.BeginCycle(TraceTickTriggerPatrol, "controller_tick", now, f.cfg)
	if cycle == nil {
		t.Fatal("BeginCycle returned nil")
	}
	cycle.syncArms(now, f.cfg)
	h.trace = cycle
	h.tick()
	h.trace = nil
	if err := cycle.End(TraceCompletionCompleted, traceRecordPayload{"phase": "tick"}); err != nil {
		t.Fatalf("cycle.End: %v", err)
	}
	if err := tracer.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	if h.draining(seat) != "no-wake-reason" {
		t.Fatalf("drain=%q, want no-wake-reason\n%s", h.draining(seat), h.stdout.String())
	}
	wantLine := fmt.Sprintf("Draining session '%s': no-wake-reason (%s)\n", name, awakeReasonCityPoolUnselected)
	if !strings.Contains(h.stdout.String(), wantLine) {
		t.Errorf("stdout lacks %q:\n%s", wantLine, h.stdout.String())
	}
	records, err := ReadTraceRecords(traceCityRuntimeDir(f.root), TraceFilter{TraceID: cycle.traceID})
	if err != nil {
		t.Fatalf("ReadTraceRecords: %v", err)
	}
	var drains []map[string]any
	for _, rec := range records {
		if rec.SiteCode == TraceSiteReconcilerDrainDecision && rec.SessionName == name && rec.OutcomeCode == TraceOutcomeDrain {
			drains = append(drains, rec.Fields)
		}
	}
	if len(drains) != 1 || drains[0]["wake_reason"] != awakeReasonCityPoolUnselected {
		t.Fatalf("drain decision payloads for %s = %v, want one with wake_reason=%s", name, drains, awakeReasonCityPoolUnselected)
	}
}

// TestCityPoolTwoIdleSeatsAreOrphanDrained is order 6 of gf-65ln: test 10's
// fixture on the reconciler harness. The planner selects no seat, so the
// desired-state overlay leaves both seats out and the not-desired arm drains
// each as orphaned on the first pass; neither reaches the wake pass. It pins
// the base's behavior as it is (gf-7il7 holds it).
func TestCityPoolTwoIdleSeatsAreOrphanDrained(t *testing.T) {
	f := newCityPoolFixture(t)
	f.cfg.Agents[0].MaxActiveSessions = intPtr(2)
	h := newCityPoolTicks(t, f)
	old := h.clk.Now().Add(-24 * time.Hour)
	first := f.liveAt(t, "rig:alpha", old)
	second := f.liveAt(t, "rig:alpha", old)
	h.start(first)
	h.start(second)
	f.route(t, "beta", "waiting")
	h.tick()
	for _, seat := range []beads.Bead{first, second} {
		if got := h.draining(seat); got != "orphaned" {
			t.Errorf("%s drain=%q, want orphaned", seat.Metadata["session_name"], got)
		}
	}
	if t.Failed() {
		t.Logf("stdout:\n%s", h.stdout.String())
	}
}

// TestSelectIdleProbeTargets_NonInteractiveCityPoolSeat is order 3 of gf-65ln:
// a non-interactive seat shows no prompt to the idle probe, so a withheld city
// pool seat of that class takes no probe slot; an interactive one does.
func TestSelectIdleProbeTargets_NonInteractiveCityPoolSeat(t *testing.T) {
	for _, tc := range []struct {
		class config.SessionSleepClass
		want  bool
	}{
		{config.SessionSleepNonInteractive, false},
		{config.SessionSleepInteractiveResume, true},
	} {
		t.Run(string(tc.class), func(t *testing.T) {
			info := session.Info{ID: "seat-id", SessionNameMetadata: "seat"}
			evals := map[string]wakeEvaluation{"seat-id": {
				Reason: awakeReasonCityPoolUnselected,
				Policy: resolvedSessionSleepPolicy{Class: tc.class, Capability: runtime.SessionSleepCapabilityFull},
			}}
			targets := selectIdleProbeTargets([]wakeTarget{{info: info, alive: true}}, evals, newDrainTracker(), map[string]session.Info{"seat-id": info})
			if targets["seat-id"] != tc.want {
				t.Fatalf("probe targets=%v, want seat-id targeted=%v", targets, tc.want)
			}
		})
	}
}
