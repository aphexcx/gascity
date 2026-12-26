package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/runtime"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/session/sessiontest"
)

// longPass is how long one reconciler pass takes in these tests: longer than
// every start lease, as measured on a loaded city.
const longPass = 20 * time.Minute

// startQueueEnv drives passes over pool sessions that were created together. A
// pass may start one of them.
type startQueueEnv struct {
	*reconcilerTestEnv
	t        *testing.T
	created  int
	assigned []beads.Bead       // the open work a pass sees
	tracker  *asyncStartTracker // set once starts run in the background
}

func newStartQueueEnv(t *testing.T) *startQueueEnv {
	t.Helper()
	env := newReconcilerTestEnv()
	env.cfg = &config.City{Agents: []config.Agent{{Name: "worker", StartCommand: "true"}}}
	env.cfg.Daemon.MaxWakesPerTick = intPtr(1)
	env.startOptions = append(env.startOptions, withDependencyMisses(&dependencyMisses{}))
	return &startQueueEnv{reconcilerTestEnv: env, t: t}
}

// create makes a pending create the way the controller does for pool demand.
func (e *startQueueEnv) create() sessionpkg.Info {
	e.t.Helper()
	return e.createFor("worker")
}

func (e *startQueueEnv) createFor(template string) sessionpkg.Info {
	e.t.Helper()
	e.created++
	name := fmt.Sprintf("%s-%d", template, e.created)
	identity := poolSessionCreateIdentity{AgentName: name, Alias: name, Slot: e.created}
	info, err := createPoolSessionBead(sessionFrontDoor(e.store), template, e.clk.Now(), identity)
	if err != nil {
		e.t.Fatalf("creating pool session: %v", err)
	}
	e.addDesired(info.SessionNameMetadata, template, false)
	return info
}

// dependOn makes worker depend on the given agents and adds them to the city.
func (e *startQueueEnv) dependOn(deps ...config.Agent) {
	for _, dep := range deps {
		dep.StartCommand = "true"
		e.cfg.Agents[0].DependsOn = append(e.cfg.Agents[0].DependsOn, dep.Name)
		e.cfg.Agents = append(e.cfg.Agents, dep)
	}
}

// startInBackground makes the passes start sessions the way the controller does:
// a pass does not wait for its starts. The next one begins when they are done.
func (e *startQueueEnv) startInBackground() {
	e.tracker = &asyncStartTracker{}
	e.startOptions = append(e.startOptions, withAsyncStartExecution(), withAsyncStartTracker(e.tracker))
}

// runPool adds a running pool session of template.
func (e *startQueueEnv) runPool(template string, extra map[string]string) sessionpkg.Info {
	e.t.Helper()
	info := e.createFor(template)
	metadata := map[string]string{
		"state": "active", "pending_create_claim": "", "pending_create_started_at": "", "start_queued_at": "",
	}
	for key, value := range extra {
		metadata[key] = value
	}
	if err := e.store.SetMetadataBatch(info.ID, metadata); err != nil {
		e.t.Fatal(err)
	}
	if err := e.sp.Start(context.Background(), info.SessionNameMetadata, runtime.Config{Command: "true"}); err != nil {
		e.t.Fatal(err)
	}
	return info
}

// runStore adds a running on-demand named session of the agent store.
func (e *startQueueEnv) runStore(extra map[string]string) (beads.Bead, string) {
	e.t.Helper()
	b, name := e.addNamed("store", "on_demand", extra)
	if err := e.sp.Start(context.Background(), name, runtime.Config{Command: "true"}); err != nil {
		e.t.Fatal(err)
	}
	if err := e.store.SetMetadata(b.ID, "state", "active"); err != nil {
		e.t.Fatal(err)
	}
	return b, name
}

// addNamed adds a configured named session of template that sleeps. It is not in
// the desired state: the pass itself finds that the city configures it.
func (e *startQueueEnv) addNamed(template, mode string, extra map[string]string) (beads.Bead, string) {
	e.t.Helper()
	e.cfg.NamedSessions = append(e.cfg.NamedSessions, config.NamedSession{Template: template, Mode: mode})
	spec, ok := findNamedSessionSpec(e.cfg, "", template)
	if !ok {
		e.t.Fatalf("no spec for the named session %s", template)
	}
	b := e.createSessionBead(spec.SessionName, template)
	metadata := map[string]string{
		namedSessionMetadataKey: "true", namedSessionIdentityMetadata: template, namedSessionModeMetadata: mode,
	}
	for key, value := range extra {
		metadata[key] = value
	}
	if err := e.store.SetMetadataBatch(b.ID, metadata); err != nil {
		e.t.Fatal(err)
	}
	return b, spec.SessionName
}

// pass runs the stale check and one reconciler pass, each a long pass after the
// session was last looked at.
func (e *startQueueEnv) pass() {
	e.t.Helper()
	e.passAfter(longPass)
}

func (e *startQueueEnv) passAfter(d time.Duration) {
	e.t.Helper()
	e.clk.Advance(d)
	reapStaleSessionBeads("", e.store, e.sp, e.dt, e.clk, &e.stderr)
	e.reconcileOpen(e.sp)
}

// wantRunning runs passes until the create runs, and fails when that takes more
// than limit of them or the create is given up.
func (e *startQueueEnv) wantRunning(info sessionpkg.Info, limit int, d time.Duration) {
	e.t.Helper()
	for pass := 1; pass <= limit; pass++ {
		e.passAfter(d)
		if e.sp.IsRunning(info.SessionNameMetadata) {
			return
		}
		if b := e.bead(info.ID); b.Status == "closed" {
			e.t.Fatalf("pass %d closed the waiting create as %q\nstderr: %s", pass, b.Metadata["close_reason"], e.stderr.String())
		}
	}
	e.t.Fatalf("the create still waits after %d passes: %v\nstderr: %s", limit, e.bead(info.ID).Metadata, e.stderr.String())
}

func (e *startQueueEnv) reconcileOpen(sp runtime.Provider) {
	e.t.Helper()
	rows, err := loadSessionBeads(e.store)
	if err != nil {
		e.t.Fatalf("loading sessions: %v", err)
	}
	stderr := newSyncBuffer() // starts in the background write to it too
	reconcileSessionBeads(
		context.Background(), rows, e.desiredState, configuredSessionNames(e.cfg, "", e.store), e.cfg, sp,
		e.store, nil, e.assigned, nil, e.dt, e.poolDesired(), false, nil, "",
		nil, e.clk, e.rec, 0, 0, io.Discard, stderr,
		e.startOptions...,
	)
	if e.tracker != nil {
		e.tracker.wg.Wait()
	}
	e.stderr.WriteString(stderr.String())
}

func (e *startQueueEnv) poolDesired() map[string]int {
	wanted := make(map[string]int)
	for _, tp := range e.desiredState {
		wanted[tp.TemplateName]++
	}
	return wanted
}

func (e *startQueueEnv) running(infos []sessionpkg.Info) int {
	n := 0
	for _, info := range infos {
		if e.sp.IsRunning(info.SessionNameMetadata) {
			n++
		}
	}
	return n
}

func (e *startQueueEnv) bead(id string) beads.Bead {
	e.t.Helper()
	b, err := e.store.Get(id)
	if err != nil {
		e.t.Fatalf("store.Get(%s): %v", id, err)
	}
	return b
}

// TestPendingCreatesKeepTheirPlaceThroughLongPasses: creates that only wait for
// their turn survive passes longer than the never-started lease and all start,
// under the bead they were created with.
func TestPendingCreatesKeepTheirPlaceThroughLongPasses(t *testing.T) {
	env := newStartQueueEnv(t)
	var created []sessionpkg.Info
	for range 4 {
		created = append(created, env.create())
	}
	for pass := 1; pass <= len(created); pass++ {
		env.pass()
		if got := env.running(created); got != pass {
			t.Fatalf("after pass %d: %d of the created sessions run, want %d\nstderr: %s", pass, got, pass, env.stderr.String())
		}
	}
	for _, info := range created {
		if b := env.bead(info.ID); b.Status == "closed" {
			t.Errorf("session %s closed as %q while it waited for its turn", info.ID, b.Metadata["close_reason"])
		}
	}
}

// TestSessionCreatedDuringALongPassGetsItsFirstTurn covers a session a user
// asks for just after a pass took its snapshot: the pass that first sees it does
// so long after it was created.
func TestSessionCreatedDuringALongPassGetsItsFirstTurn(t *testing.T) {
	h := newSessionChaosHarness(t, 20261225)
	h.createSessionIntent()
	h.env.clk.Advance(longPass)
	if reaped := reapStaleSessionBeads("", h.env.store, h.env.sp, h.env.dt, h.env.clk, &h.env.stderr); reaped != 0 {
		t.Fatalf("the stale check closed a session no pass had looked at yet")
	}
	h.reconcileTick()
	if !h.env.sp.IsRunning(h.sessionName) {
		b, _ := h.env.store.Get(h.sessionID)
		t.Fatalf("session did not start in the first pass that saw it: status=%q state=%q\nstderr: %s", b.Status, b.Metadata["state"], h.env.stderr.String())
	}
}

// TestPutOffCreateFromAnOlderBuildIsKept: a create without the queue stamp,
// young enough for the age rule, is stamped once a pass puts it off.
func TestPutOffCreateFromAnOlderBuildIsKept(t *testing.T) {
	env := newStartQueueEnv(t)
	first, second := env.create(), env.create()
	for _, info := range []sessionpkg.Info{first, second} {
		if err := env.store.SetMetadataBatch(info.ID, map[string]string{"start_queued_at": ""}); err != nil {
			t.Fatal(err)
		}
	}
	env.clk.Advance(time.Minute)
	env.reconcileOpen(env.sp)
	env.pass()
	if got := env.running([]sessionpkg.Info{first, second}); got != 2 {
		t.Fatalf("%d of 2 sessions run, want both\nstderr: %s", got, env.stderr.String())
	}
}

// TestCreateKeepsItsPlaceWhenThePassCannotSeeTheRuntime: a pass that cannot
// observe the runtime decides nothing about a waiting create.
func TestCreateKeepsItsPlaceWhenThePassCannotSeeTheRuntime(t *testing.T) {
	env := newStartQueueEnv(t)
	info := env.create()
	env.clk.Advance(longPass)
	env.reconcileOpen(&unobservableProvider{Fake: env.sp})
	env.pass()
	if !env.sp.IsRunning(info.SessionNameMetadata) {
		t.Fatalf("session was not started: status=%q\nstderr: %s", env.bead(info.ID).Status, env.stderr.String())
	}
}

// TestPassedOverCreateIsStillCleanedUp: a create a pass reached and did not want
// has no place to keep. Its age counts again and it is rolled back.
func TestPassedOverCreateIsStillCleanedUp(t *testing.T) {
	for _, tc := range []struct {
		name    string
		passes  int // the long passes it may take
		prepare func(env *startQueueEnv, info sessionpkg.Info)
	}{
		{"no longer wanted", 1, func(env *startQueueEnv, info sessionpkg.Info) {
			delete(env.desiredState, info.SessionNameMetadata)
		}},
		{"quarantined", 2, func(env *startQueueEnv, info sessionpkg.Info) {
			until := env.clk.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339)
			if err := env.store.SetMetadata(info.ID, "quarantined_until", until); err != nil {
				t.Fatal(err)
			}
		}},
		{"dependency suspended", 2, func(env *startQueueEnv, _ sessionpkg.Info) {
			env.dependOn(config.Agent{Name: "store", Suspended: true})
		}},
		{"dependency's rig suspended", 2, func(env *startQueueEnv, _ sessionpkg.Info) {
			env.cfg.Rigs = []config.Rig{{Name: "annex", Path: "/annex", SuspendedOnStart: true}}
			env.cfg.Agents[0].DependsOn = []string{"annex/store"}
			env.cfg.Agents = append(env.cfg.Agents, config.Agent{Name: "store", Dir: "annex", StartCommand: "true"})
		}},
		{"dependency quarantined", 2, func(env *startQueueEnv, _ sessionpkg.Info) {
			env.dependOn(config.Agent{Name: "store"})
			until := env.clk.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339)
			if err := env.store.SetMetadata(env.createFor("store").ID, "quarantined_until", until); err != nil {
				t.Fatal(err)
			}
		}},
		// The agent may run one session, and its named one is that. It sleeps, and
		// nothing wakes it.
		{"dependency asleep beside a manual session of its agent", 2, func(env *startQueueEnv, _ sessionpkg.Info) {
			one := 1
			env.dependOn(config.Agent{Name: "store", MaxActiveSessions: &one})
			env.addNamed("store", "on_demand", nil)
			env.runPool("store", map[string]string{"manual_session": "true"})
		}},
		{"dependency's own dependency suspended", 2, func(env *startQueueEnv, _ sessionpkg.Info) {
			env.dependOn(config.Agent{Name: "store", DependsOn: []string{"disk"}})
			env.cfg.Agents = append(env.cfg.Agents, config.Agent{Name: "disk", StartCommand: "true", Suspended: true})
			env.createFor("store")
		}},
		// The pass spends its one start on the first dependency and does not get
		// as far as the create itself.
		{"one dependency starts, another is suspended", 2, func(env *startQueueEnv, _ sessionpkg.Info) {
			env.dependOn(config.Agent{Name: "store"}, config.Agent{Name: "archive", Suspended: true})
			env.createFor("store")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newStartQueueEnv(t)
			info := env.create()
			tc.prepare(env, info)
			for range tc.passes {
				env.pass()
			}
			if b := env.bead(info.ID); b.Status != "closed" {
				t.Fatalf("create still open after %d long passes: state=%q\nstderr: %s", tc.passes, b.Metadata["state"], env.stderr.String())
			}
			if err := sessionpkg.EnsureAliasAvailable(env.store, info.Alias, ""); err != nil {
				t.Fatalf("the create is closed and still holds its alias: %v", err)
			}
		})
	}
}

// TestCreateKeepsItsPlaceWhileItsDependencyComesUp: a session cannot start before
// what it depends on. While that is on its way, waiting for it is waiting for a
// turn, however long the passes.
func TestCreateKeepsItsPlaceWhileItsDependencyComesUp(t *testing.T) {
	t.Run("one start per pass", func(t *testing.T) {
		env := newStartQueueEnv(t)
		env.dependOn(config.Agent{Name: "store", DependsOn: []string{"disk"}})
		env.cfg.Agents = append(env.cfg.Agents, config.Agent{Name: "disk", StartCommand: "true"})
		started := []sessionpkg.Info{env.create(), env.createFor("store"), env.createFor("disk")}
		for pass := 1; pass <= len(started); pass++ {
			env.pass()
			if got := env.running(started); got != pass {
				t.Fatalf("after pass %d: %d sessions run, want %d\nstderr: %s", pass, got, pass, env.stderr.String())
			}
		}
		if b := env.bead(started[0].ID); b.Status == "closed" {
			t.Fatalf("the waiting create was closed as %q", b.Metadata["close_reason"])
		}
	})
	t.Run("its start is under way", func(t *testing.T) {
		env := newStartQueueEnv(t)
		env.dependOn(config.Agent{Name: "store"})
		info, dep := env.create(), env.createFor("store")
		env.clk.Advance(longPass)
		if err := env.store.SetMetadataBatch(dep.ID, map[string]string{
			"state": "creating", "start_queued_at": "", "last_woke_at": env.clk.Now().UTC().Format(time.RFC3339),
		}); err != nil {
			t.Fatal(err)
		}
		env.reconcileOpen(env.sp)
		if err := env.sp.Start(context.Background(), dep.SessionNameMetadata, runtime.Config{Command: "true"}); err != nil {
			t.Fatal(err)
		}
		if err := env.store.SetMetadataBatch(dep.ID, map[string]string{
			"state": "active", "pending_create_claim": "", "pending_create_started_at": "",
		}); err != nil {
			t.Fatal(err)
		}
		env.pass()
		if !env.sp.IsRunning(info.SessionNameMetadata) {
			t.Fatalf("session was not started: status=%q\nstderr: %s", env.bead(info.ID).Status, env.stderr.String())
		}
	})
	t.Run("it is a named session the pass brings back itself", func(t *testing.T) {
		env := newStartQueueEnv(t)
		env.dependOn(config.Agent{Name: "store"})
		env.cfg.NamedSessions = []config.NamedSession{{Template: "store", Mode: "always"}}
		spec, ok := findNamedSessionSpec(env.cfg, "", "store")
		if !ok {
			t.Fatal("precondition: no spec for the named session")
		}
		info, dep := env.create(), env.createSessionBead(spec.SessionName, "store")
		if err := env.store.SetMetadataBatch(dep.ID, map[string]string{
			namedSessionMetadataKey: "true", namedSessionIdentityMetadata: "store", namedSessionModeMetadata: "always",
		}); err != nil {
			t.Fatal(err)
		}
		env.pass()
		if !env.sp.IsRunning(spec.SessionName) {
			t.Fatalf("precondition: the pass did not start the named session\nstderr: %s", env.stderr.String())
		}
		env.pass()
		if !env.sp.IsRunning(info.SessionNameMetadata) {
			t.Fatalf("session was not started: status=%q\nstderr: %s", env.bead(info.ID).Status, env.stderr.String())
		}
	})
	t.Run("its runtime cannot be observed for one pass", func(t *testing.T) {
		env := newStartQueueEnv(t)
		env.dependOn(config.Agent{Name: "store"})
		info, dep := env.create(), env.createFor("store")
		env.clk.Advance(longPass)
		env.reconcileOpen(&oneUnobservableProvider{Fake: env.sp, name: dep.SessionNameMetadata})
		env.pass()
		env.pass()
		if !env.sp.IsRunning(info.SessionNameMetadata) {
			t.Fatalf("session was not started: status=%q\nstderr: %s", env.bead(info.ID).Status, env.stderr.String())
		}
	})
	t.Run("its runtime cannot be observed for many short passes", func(t *testing.T) {
		env := newStartQueueEnv(t)
		env.dependOn(config.Agent{Name: "store"})
		info, dep := env.create(), env.createFor("store")
		for range 4 * dependencyMissLimit {
			env.clk.Advance(time.Minute)
			env.reconcileOpen(&oneUnobservableProvider{Fake: env.sp, name: dep.SessionNameMetadata})
		}
		env.wantRunning(info, 2, time.Minute)
	})
}

// TestCreateKeepsItsPlaceWhileItsDependencyIsMadeAnew: the pass gives the
// dependency's own create up. The next one makes another.
func TestCreateKeepsItsPlaceWhileItsDependencyIsMadeAnew(t *testing.T) {
	env := newStartQueueEnv(t)
	env.dependOn(config.Agent{Name: "store"})
	info, dep := env.create(), env.createFor("store")
	if err := env.store.SetMetadata(dep.ID, "start_queued_at", ""); err != nil {
		t.Fatal(err)
	}
	env.pass()
	if b := env.bead(dep.ID); b.Status != "closed" {
		t.Fatalf("precondition: the old create of the dependency is still open: %v", b.Metadata)
	}
	delete(env.desiredState, dep.SessionNameMetadata)
	env.createFor("store")
	env.pass()
	env.pass()
	if !env.sp.IsRunning(info.SessionNameMetadata) {
		t.Fatalf("session was not started: status=%q\nstderr: %s", env.bead(info.ID).Status, env.stderr.String())
	}
}

// TestCreateKeepsItsPlaceThroughHoursOfHealthyPasses: every start succeeds, and
// still it takes the passes hours to get to the last dependency. The time a
// create has waited is no sign that its dependency never comes.
func TestCreateKeepsItsPlaceThroughHoursOfHealthyPasses(t *testing.T) {
	t.Run("a chain of dependencies", func(t *testing.T) {
		env := newStartQueueEnv(t)
		env.startInBackground()
		info := env.create()
		const length = dependencyMissLimit + 2
		for i := range length {
			env.cfg.Agents[i].DependsOn = []string{fmt.Sprintf("dep-%d", i)}
			env.cfg.Agents = append(env.cfg.Agents, config.Agent{Name: fmt.Sprintf("dep-%d", i), StartCommand: "true"})
			env.createFor(fmt.Sprintf("dep-%d", i))
		}
		env.wantRunning(info, length+1, 41*time.Minute)
	})
	t.Run("a dependency behind the city's own seats", func(t *testing.T) {
		env := newStartQueueEnv(t)
		env.startInBackground()
		env.cfg.Daemon.MaxWakesPerTick = nil // the default, five
		env.dependOn(config.Agent{Name: "store"})
		for i := range 16 {
			seat := fmt.Sprintf("seat-%d", i)
			env.cfg.Agents = append(env.cfg.Agents, config.Agent{Name: seat, StartCommand: "true"})
			env.addNamed(seat, "always", nil)
		}
		info := env.create()
		env.createFor("store")
		env.wantRunning(info, 5, 35*time.Minute)
	})
}

// TestCreateKeepsItsPlaceWhileItsDependencyIsRestarted: a pass takes the
// dependency down for a fresh start of it, and the next pass makes that start. A
// busy dependency can ask for that again before every other pass, for hours, and
// then no pass finds it up when it comes to the create.
func TestCreateKeepsItsPlaceWhileItsDependencyIsRestarted(t *testing.T) {
	set := func(env *startQueueEnv, id string, metadata map[string]string) {
		if err := env.store.SetMetadataBatch(id, metadata); err != nil {
			env.t.Fatal(err)
		}
	}
	restart := map[string]string{"restart_requested": "true"}
	// Each makes the dependency's session, and returns what asks for its restart.
	for name, dependency := range map[string]func(env *startQueueEnv) (session string, ask func()){
		"named session hands off": func(env *startQueueEnv) (string, func()) {
			dep, session := env.runStore(nil)
			return session, func() { set(env, dep.ID, restart) }
		},
		"pool session asks and ends": func(env *startQueueEnv) (string, func()) {
			dep := env.runPool("store", map[string]string{"dependency_only": "true"})
			return dep.SessionNameMetadata, func() {
				set(env, dep.ID, restart)
				if err := env.sp.Stop(dep.SessionNameMetadata); err != nil && !runtime.IsSessionGone(err) {
					env.t.Fatal(err)
				}
			}
		},
		"named session gets its next task": func(env *startQueueEnv) (string, func()) {
			dep, session := env.runStore(map[string]string{"wake_mode": "fresh", "currently_processing_bead_id": "gone"})
			return session, func() {
				for _, done := range env.assigned {
					if err := env.store.Close(done.ID); err != nil {
						env.t.Fatal(err)
					}
				}
				work, err := env.store.Create(beads.Bead{Title: "next", Type: "task"})
				if err != nil {
					env.t.Fatal(err)
				}
				status := "in_progress"
				if err := env.store.Update(work.ID, beads.UpdateOpts{Status: &status, Assignee: &dep.ID}); err != nil {
					env.t.Fatal(err)
				}
				env.assigned = []beads.Bead{env.bead(work.ID)}
			}
		},
	} {
		for _, restarts := range []int{1, dependencyMissLimit} {
			t.Run(fmt.Sprintf("%s, %d times", name, restarts), func(t *testing.T) {
				env := newStartQueueEnv(t)
				env.dependOn(config.Agent{Name: "store"})
				env.cfg.Agents = append(env.cfg.Agents, config.Agent{Name: "other", StartCommand: "true"})
				env.createFor("other") // takes the one start of the first pass
				info := env.create()
				session, ask := dependency(env)
				for restart := 1; restart <= restarts; restart++ {
					ask()
					env.pass()
					if env.sp.IsRunning(session) {
						t.Fatalf("precondition: the pass did not end the dependency\nstderr: %s", env.stderr.String())
					}
					if b := env.bead(info.ID); b.Status == "closed" || env.sp.IsRunning(info.SessionNameMetadata) {
						t.Fatalf("restart %d: the create is %s\nstderr: %s", restart, b.Status, env.stderr.String())
					}
					if restart < restarts {
						env.pass()
						if !env.sp.IsRunning(session) {
							t.Fatalf("precondition: the pass did not start the dependency again\nstderr: %s", env.stderr.String())
						}
					}
				}
				env.wantRunning(info, 3, longPass)
			})
		}
	}
}

// TestCreateKeepsItsPlaceWhenItsDependencyEndsDuringThePass: a pass looks at the
// dependency when it goes through all sessions, and again when it comes to the
// create. In a large city many minutes lie between the two looks.
func TestCreateKeepsItsPlaceWhenItsDependencyEndsDuringThePass(t *testing.T) {
	for _, lost := range []error{nil, runtime.ErrRuntimeUnavailable} {
		t.Run(fmt.Sprintf("second look: %v", lost), func(t *testing.T) {
			env := newStartQueueEnv(t)
			env.dependOn(config.Agent{Name: "store"})
			info, dep := env.create(), env.runPool("store", nil)
			env.clk.Advance(longPass)
			env.reconcileOpen(&seenOnceProvider{Fake: env.sp, name: dep.SessionNameMetadata, lost: lost})
			if strings.Contains(env.stderr.String(), "skipping lifecycle reconciliation") || env.sp.IsRunning(info.SessionNameMetadata) {
				t.Fatalf("precondition: the first look did not see the dependency up, or the second did\nstderr: %s", env.stderr.String())
			}
			// The next pass makes the dependency's session anew.
			delete(env.desiredState, dep.SessionNameMetadata)
			env.createFor("store")
			env.wantRunning(info, 3, longPass)
		})
	}
}

// seenOnceProvider reports one of its sessions alive once. By the next look it has
// ended, or the runtime cannot be read any more.
type seenOnceProvider struct {
	*runtime.Fake
	name string
	lost error
	seen bool
}

func (p *seenOnceProvider) ObserveLivenessWithError(name string, processNames []string) (runtime.Liveness, error) {
	if name == p.name && p.seen && p.lost != nil {
		return runtime.Liveness{}, p.lost
	}
	liveness, err := runtime.ObserveLivenessWithError(p.Fake, name, processNames)
	if name == p.name && liveness.Alive {
		p.seen = true
		_ = p.Stop(name)
	}
	return liveness, err
}

// TestCreateKeepsItsPlaceWhileAnEndedDependencyIsReplaced drives the regular
// controller with its own desired state. A pool session that ended keeps its name
// until a pass closes it, and only the next one can make another. The create is
// older than the never-started lease, as with slow passes.
func TestCreateKeepsItsPlaceWhileAnEndedDependencyIsReplaced(t *testing.T) {
	ago := func(d time.Duration) string { return time.Now().Add(-d).UTC().Format(time.RFC3339) }
	for name, ended := range map[string]map[string]string{
		"idle":    {"state": "asleep", "sleep_reason": "idle", "slept_at": ago(time.Minute), "dependency_only": "true"},
		"drained": {"state": "asleep", "sleep_reason": "drained", "slept_at": ago(time.Minute)},
		"crashed": {"state": "active", "last_woke_at": ago(time.Hour), "creation_complete_at": ago(time.Hour)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("GC_BEADS", "file")
			store := beads.NewMemStore()
			cr, sp, _ := canonicalPoolRuntime(t, &config.City{
				Workspace: config.Workspace{Name: "test-city"},
				Agents: []config.Agent{
					{Name: "worker", StartCommand: "true", MaxActiveSessions: intPtr(1), DependsOn: []string{"store"}},
					{Name: "store", StartCommand: "true", MaxActiveSessions: intPtr(1)},
				},
			}, store)
			stderr := newSyncBuffer()
			cr.stderr = stderr
			create := func(template string, extra map[string]string) sessionpkg.Info {
				info, err := createPoolSessionBead(sessionFrontDoor(store), template, time.Now().Add(-2*pendingCreateNeverStartedTimeout),
					poolSessionCreateIdentity{AgentName: template, Alias: template})
				if err != nil {
					t.Fatal(err)
				}
				if err := store.SetMetadataBatch(info.ID, extra); err != nil {
					t.Fatal(err)
				}
				return info
			}
			ended["pending_create_claim"], ended["pending_create_started_at"], ended["start_queued_at"] = "", "", ""
			create("store", ended)
			info := create("worker", map[string]string{"manual_session": "true"})
			var dirty atomic.Bool
			lastProvider, running := "", make(map[string]bool)
			for tick := 1; tick <= 5 && !sp.IsRunning(info.SessionNameMetadata); tick++ {
				cr.tick(t.Context(), &dirty, &lastProvider, cr.cityPath, &running, "poke")
				cr.asyncStarts.wg.Wait()
				cr.asyncStops.wg.Wait()
				if b, err := store.Get(info.ID); err != nil || b.Status == "closed" {
					t.Fatalf("tick %d closed the waiting create as %q (%v)\nstderr: %s", tick, b.Metadata["close_reason"], err, stderr.String())
				}
			}
			if !sp.IsRunning(info.SessionNameMetadata) {
				t.Fatalf("the create was not started\nstderr: %s", stderr.String())
			}
		})
	}
}

// oneUnobservableProvider cannot say whether one of its sessions runs.
type oneUnobservableProvider struct {
	*runtime.Fake
	name string
}

func (p *oneUnobservableProvider) ObserveLivenessWithError(name string, processNames []string) (runtime.Liveness, error) {
	if name == p.name {
		return runtime.Liveness{}, runtime.ErrRuntimeUnavailable
	}
	return runtime.ObserveLivenessWithError(p.Fake, name, processNames)
}

// TestCreateDoesNotWaitForeverForAFailingDependency: the dependency is started
// again in every pass and never comes up. The create gives its alias and its
// pool slot back in the end.
func TestCreateDoesNotWaitForeverForAFailingDependency(t *testing.T) {
	env := newStartQueueEnv(t)
	env.dependOn(config.Agent{Name: "store"})
	info := env.create()
	for waited := time.Duration(0); waited < 24*time.Hour; waited += longPass {
		dep := env.createFor("store")
		env.sp.StartErrors[dep.SessionNameMetadata] = errors.New("provider start failure")
		env.pass()
		delete(env.desiredState, dep.SessionNameMetadata)
		if env.bead(info.ID).Status == "closed" {
			if waited < time.Hour {
				t.Fatalf("the create was given up after %s, while its dependency was being started", waited+longPass)
			}
			return
		}
	}
	t.Fatalf("the create still waits after a day\nstderr: %s", env.stderr.String())
}

// TestCreateGivesUpADependencyThatNeverComesUp: the ways a dependency can stay
// away that no failed start of it shows. The create ends its wait for each.
func TestCreateGivesUpADependencyThatNeverComesUp(t *testing.T) {
	// open returns the open session of template, made anew when there is none.
	open := func(env *startQueueEnv, last *sessionpkg.Info, template string) sessionpkg.Info {
		if last.ID != "" && env.bead(last.ID).Status != "closed" {
			return *last
		}
		delete(env.desiredState, last.SessionNameMetadata)
		*last = env.createFor(template)
		return *last
	}
	for _, tc := range []struct {
		name string
		pass func(env *startQueueEnv) func()
	}{
		{"it ends before a pass looks at it", func(env *startQueueEnv) func() {
			var dep sessionpkg.Info
			return func() {
				name := open(env, &dep, "store").SessionNameMetadata
				env.pass()
				if err := env.sp.Stop(name); err != nil && !runtime.IsSessionGone(err) {
					env.t.Fatal(err)
				}
			}
		}},
		{"no pass can observe it", func(env *startQueueEnv) func() {
			dep := env.createFor("store")
			return func() {
				env.clk.Advance(longPass)
				env.reconcileOpen(&oneUnobservableProvider{Fake: env.sp, name: dep.SessionNameMetadata})
			}
		}},
		{"what it depends on itself never starts", func(env *startQueueEnv) func() {
			env.cfg.Agents[1].DependsOn = []string{"disk"}
			env.cfg.Agents = append(env.cfg.Agents, config.Agent{Name: "disk", StartCommand: "true"})
			var store, disk sessionpkg.Info
			return func() {
				open(env, &store, "store")
				env.sp.StartErrors[open(env, &disk, "disk").SessionNameMetadata] = errors.New("provider start failure")
				env.pass()
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newStartQueueEnv(t)
			env.dependOn(config.Agent{Name: "store"})
			info := env.create()
			pass := tc.pass(env)
			for waited := longPass; waited <= 2*dependencyWaitLimit; waited += longPass {
				pass()
				if env.bead(info.ID).Status == "closed" {
					if waited <= dependencyWaitLimit {
						t.Fatalf("the create was given up after %s", waited)
					}
					return
				}
			}
			t.Fatalf("the create still waits after %s\nstderr: %s", 2*dependencyWaitLimit, env.stderr.String())
		})
	}
}

// TestRunningStartOfADependencyIsNoMiss: the passes were slow and are fast again,
// so many of them see one and the same start of the dependency still running.
func TestRunningStartOfADependencyIsNoMiss(t *testing.T) {
	env := newStartQueueEnv(t)
	env.dependOn(config.Agent{Name: "store"})
	info, dep := env.create(), env.createFor("store")
	env.clk.Advance(2 * dependencyWaitLimit)
	if err := env.store.SetMetadataBatch(dep.ID, map[string]string{
		"state": "creating", "start_queued_at": "", "last_woke_at": env.clk.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}
	for range 2 * dependencyMissLimit {
		env.passAfter(time.Second)
	}
	if err := env.sp.Start(context.Background(), dep.SessionNameMetadata, runtime.Config{Command: "true"}); err != nil {
		t.Fatal(err)
	}
	if err := env.store.SetMetadataBatch(dep.ID, map[string]string{
		"state": "active", "pending_create_claim": "", "pending_create_started_at": "",
	}); err != nil {
		t.Fatal(err)
	}
	env.wantRunning(info, 1, time.Second)
}

// TestForgottenDependencyMisses: what a dependency missed counts only while it
// stays away and a create waits for it.
func TestForgottenDependencyMisses(t *testing.T) {
	for _, tc := range []struct {
		name   string
		forget func(env *startQueueEnv)
	}{
		{"it came up", func(env *startQueueEnv) {
			env.createFor("store")
			env.pass() // starts it
			env.pass() // finds it up
		}},
		{"it came up and ended while the next pass ran", func(env *startQueueEnv) {
			dep := env.createFor("store")
			env.pass()
			env.clk.Advance(longPass)
			env.reconcileOpen(&seenOnceProvider{Fake: env.sp, name: dep.SessionNameMetadata})
			if env.sp.IsRunning(dep.SessionNameMetadata) {
				env.t.Fatal("precondition: the dependency still runs")
			}
		}},
		{"nothing waited for it", func(env *startQueueEnv) {
			for name, tp := range env.desiredState {
				if tp.TemplateName == "worker" {
					delete(env.desiredState, name)
				}
			}
			env.pass()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newStartQueueEnv(t)
			misses := &dependencyMisses{}
			env.startOptions = append(env.startOptions, withDependencyMisses(misses))
			env.dependOn(config.Agent{Name: "store"})
			env.create()
			for range dependencyMissLimit - 1 {
				dep := env.createFor("store")
				env.sp.StartErrors[dep.SessionNameMetadata] = errors.New("provider start failure")
				env.pass()
				delete(env.desiredState, dep.SessionNameMetadata)
			}
			if got := misses.byTemplate["store"]; got != dependencyMissLimit-1 {
				t.Fatalf("precondition: %d misses, want %d\nstderr: %s", got, dependencyMissLimit-1, env.stderr.String())
			}
			tc.forget(env)
			if got := misses.byTemplate["store"]; got != 0 {
				t.Fatalf("%d misses are still held against the dependency\nstderr: %s", got, env.stderr.String())
			}
		})
	}
}

// TestControllerRemembersDependencyMisses drives the controller's own tick, with
// the tick of the control dispatcher after each: that one sees none of these
// sessions and must not make the controller forget.
func TestControllerRemembersDependencyMisses(t *testing.T) {
	t.Setenv("GC_BEADS", "file")
	env := newStartQueueEnv(t)
	env.dependOn(config.Agent{Name: "store"})
	env.cfg.Agents = append(env.cfg.Agents, config.Agent{Name: config.ControlDispatcherAgentName, StartCommand: "true"})
	env.clk.Time = time.Now()
	info := env.create()
	if err := env.store.SetMetadata(info.ID, "start_queued_at", time.Now().Add(-2*dependencyWaitLimit).UTC().Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	stderr := newSyncBuffer()
	cr := &CityRuntime{
		cityPath: t.TempDir(), cityName: "test-city", cfg: env.cfg, sp: env.sp, dops: newDrainOps(env.sp),
		standaloneCityStore: env.store, sessionDrains: newDrainTracker(),
		rec: events.Discard, stdout: io.Discard, stderr: stderr,
	}
	for tick := 1; tick <= dependencyMissLimit+1; tick++ {
		dep := env.createFor("store")
		env.sp.StartErrors[dep.SessionNameMetadata] = errors.New("provider start failure")
		cr.beadReconcileTick(t.Context(), DesiredStateResult{
			State: env.desiredState, ScaleCheckCounts: env.poolDesired(),
		}, cr.loadSessionBeadSnapshot(), nil, false)
		cr.asyncStarts.wg.Wait()
		cr.controlDispatcherTick(t.Context())
		cr.asyncStarts.wg.Wait()
		if env.sp.CountCalls("Start", dep.SessionNameMetadata) != 1 {
			t.Fatalf("precondition: tick %d did not try the dependency\nstderr: %s", tick, stderr.String())
		}
		delete(env.desiredState, dep.SessionNameMetadata)
		if waits := env.bead(info.ID).Metadata["start_queued_at"] != ""; waits != (tick <= dependencyMissLimit) {
			t.Fatalf("after tick %d the create waits = %t\nstderr: %s", tick, waits, stderr.String())
		}
	}
}

// TestQueuedCreateIsJudgedByItsAgeOutsideThePasses: only a pass ends the wait of
// a queued create, and none may come: the controller is stopped, or cannot start
// it. So the commands an operator reaches for go by its age.
func TestQueuedCreateIsJudgedByItsAgeOutsideThePasses(t *testing.T) {
	const old, young = 15 * time.Minute, 2 * time.Minute
	setup := func(t *testing.T, age time.Duration) (*startQueueEnv, sessionpkg.Info) {
		env := newStartQueueEnv(t)
		env.clk.Time = time.Now().Add(-age) // the wake command reads the real clock
		info := env.create()
		if b := env.bead(info.ID); b.Metadata["start_queued_at"] == "" {
			t.Fatalf("precondition: a new create is not queued: %v", b.Metadata)
		}
		env.clk.Advance(age)
		return env, info
	}
	wake := func(env *startQueueEnv, id string, cfg *config.City) int {
		return doSessionWake(id, io.Discard, &env.stderr, false, sessionWakeDeps{store: env.store, cfg: cfg, now: time.Now})
	}
	for age, stuck := range map[time.Duration]bool{old: true, young: false} {
		t.Run(age.String(), func(t *testing.T) {
			t.Run("wake", func(t *testing.T) {
				env, info := setup(t, age)
				code := wake(env, info.ID, env.cfg)
				if got := code != 0; got != stuck {
					t.Fatalf("exit %d, want a refusal: %t\nstderr: %s", code, stuck, env.stderr.String())
				}
				if want := `has been in state "start-pending" since`; strings.Contains(env.stderr.String(), want) != stuck {
					t.Fatalf("stderr = %q, want %q in it: %t", env.stderr.String(), want, stuck)
				}
			})
			t.Run("wake without a runnable template", func(t *testing.T) {
				env, info := setup(t, age)
				if code := wake(env, info.ID, &config.City{Agents: []config.Agent{{Name: "other"}}}); code != 0 {
					t.Fatalf("exit %d\nstderr: %s", code, env.stderr.String())
				}
				b := env.bead(info.ID)
				if healed := b.Metadata["state"] == "asleep" && b.Metadata["pending_create_claim"] == ""; healed != stuck {
					t.Fatalf("state=%q claim=%q, want it healed: %t", b.Metadata["state"], b.Metadata["pending_create_claim"], stuck)
				}
			})
			t.Run("reset", func(t *testing.T) {
				env, info := setup(t, age)
				rolledBack, err := rescuePendingCreateForReset(env.store, env.sp, time.Minute, info.ID, env.clk, &env.stderr)
				if err != nil || rolledBack != stuck {
					t.Fatalf("rescue = (%t, %v), want (%t, nil)\nstderr: %s", rolledBack, err, stuck, env.stderr.String())
				}
				if held := sessionpkg.EnsureAliasAvailable(env.store, info.Alias, "") != nil; held == stuck {
					t.Fatalf("alias %q held = %t, want %t", info.Alias, held, !stuck)
				}
			})
		})
	}
}

// TestSurplusQueuedCreateAges: demand dropped to one session while two waited.
// The create demand no longer selects ages as before; the other keeps its place.
func TestSurplusQueuedCreateAges(t *testing.T) {
	env := newStartQueueEnv(t)
	many := 5
	env.cfg.Agents[0].MaxActiveSessions = &many
	wanted, surplus := env.create(), env.create()
	delete(env.desiredState, surplus.SessionNameMetadata)
	bp := newAgentBuildParams("test-city", t.TempDir(), env.cfg, env.sp, env.clk.Now(), env.store, &env.stderr)
	discoverSessionBeads(bp, env.cfg, env.desiredState, &env.stderr)
	if _, ok := env.desiredState[surplus.SessionNameMetadata]; !ok {
		t.Fatalf("precondition: the open create was not rediscovered\nstderr: %s", env.stderr.String())
	}
	env.pass()
	if !env.sp.IsRunning(wanted.SessionNameMetadata) {
		t.Errorf("the selected create did not start\nstderr: %s", env.stderr.String())
	}
	if b := env.bead(surplus.ID); b.Status != "closed" {
		t.Errorf("surplus create still open: state=%q\nstderr: %s", b.Metadata["state"], env.stderr.String())
	}
}

// TestQueuedOnDemandSeatGetsItsTurn: mail, a config change or a step assigned to
// the seat itself can be what an on-demand seat was created or restarted for,
// and none of them shows as demand on its row. So its place in the queue does
// not depend on demand that a pass can see.
func TestQueuedOnDemandSeatGetsItsTurn(t *testing.T) {
	for name, prepare := range map[string]func(now time.Time) sessionpkg.MetadataPatch{
		"created": func(time.Time) sessionpkg.MetadataPatch { return nil },
		"restarted for new config": func(now time.Time) sessionpkg.MetadataPatch {
			return sessionpkg.ConfigDriftResetPatch(sessionpkg.StateStartPending, "conversation-1", now)
		},
	} {
		t.Run(name, func(t *testing.T) {
			env := newStartQueueEnv(t)
			env.cfg.NamedSessions = []config.NamedSession{{Template: "worker", Mode: "on_demand"}}
			info := env.create()
			metadata := sessionpkg.MetadataPatch{
				namedSessionMetadataKey: "true", namedSessionIdentityMetadata: "worker", namedSessionModeMetadata: "on_demand",
			}
			for key, value := range prepare(env.clk.Now()) {
				metadata[key] = value
			}
			if err := env.store.SetMetadataBatch(info.ID, metadata); err != nil {
				t.Fatal(err)
			}
			env.pass()
			if !env.sp.IsRunning(info.SessionNameMetadata) {
				t.Fatalf("the seat did not start: status=%q\nstderr: %s", env.bead(info.ID).Status, env.stderr.String())
			}
		})
	}
}

// TestCreateDeferredByTheRuntimeKeepsItsPlace: its turn came after a long wait,
// but the runtime could not be read. That is no verdict on the create.
func TestCreateDeferredByTheRuntimeKeepsItsPlace(t *testing.T) {
	env := newStartQueueEnv(t)
	info := env.create()
	env.sp.StartErrors[info.SessionNameMetadata] = runtime.ErrRuntimeUnavailable
	env.pass()
	delete(env.sp.StartErrors, info.SessionNameMetadata)
	env.pass()
	if !env.sp.IsRunning(info.SessionNameMetadata) {
		t.Fatalf("session was not started: status=%q\nstderr: %s", env.bead(info.ID).Status, env.stderr.String())
	}
}

// TestDeadPaneOfAHandedOffLaneIsNoCorpse: a lane asks for its restart and its
// process ends before the controller stops it. The pane is cleaned up; the lane
// waits for its fresh start.
func TestDeadPaneOfAHandedOffLaneIsNoCorpse(t *testing.T) {
	for name, tc := range map[string]struct {
		metadata map[string]string
		want     string
	}{
		"restart asked for": {map[string]string{"restart_requested": "true"}, "open"},
		"reset committed":   {map[string]string{"reset_committed_at": "2026-03-01T19:00:00Z"}, "open"},
		"crashed":           {nil, "closed"},
	} {
		t.Run(name, func(t *testing.T) {
			store := beads.NewMemStore()
			metadata := map[string]string{"session_name": "worker-1", "template": "worker", "state": "active", "instance_token": "token-1"}
			for key, value := range tc.metadata {
				metadata[key] = value
			}
			lane, err := store.Create(beads.Bead{Title: "worker", Type: sessionBeadType, Labels: []string{sessionBeadLabel}, Metadata: metadata})
			if err != nil {
				t.Fatal(err)
			}
			sp := newDeadRuntimeArtifactProvider()
			sp.visible["worker-1"], sp.dead["worker-1"] = true, true
			for key, value := range map[string]string{"GC_SESSION_ID": lane.ID, "GC_INSTANCE_TOKEN": "token-1"} {
				if err := sp.SetMeta("worker-1", key, value); err != nil {
					t.Fatal(err)
				}
			}
			var stderr bytes.Buffer
			cleanupDeadRuntimeSessionCorpses("", store, nil, &config.City{}, newSessionBeadSnapshot([]beads.Bead{lane}), nil, sp, clock.Real{}, &stderr)
			if sp.stopCalls["worker-1"] != 1 {
				t.Errorf("dead pane stopped %d times, want once\nstderr: %s", sp.stopCalls["worker-1"], stderr.String())
			}
			if b, err := store.Get(lane.ID); err != nil || b.Status != tc.want {
				t.Errorf("status = %q (%v), want %q\nstderr: %s", b.Status, err, tc.want, stderr.String())
			}
		})
	}
}

// TestFailedCreateIsStillCleanedUp: a create whose start was tried and failed is
// closed, whatever its place in the queue was.
func TestFailedCreateIsStillCleanedUp(t *testing.T) {
	env := newStartQueueEnv(t)
	info := env.create()
	env.sp.StartErrors[info.SessionNameMetadata] = errors.New("provider start failure")
	env.pass()
	if b := env.bead(info.ID); b.Status != "closed" {
		t.Fatalf("failed create still open: state=%q\nstderr: %s", b.Metadata["state"], env.stderr.String())
	}
}

// TestConfiguredSeatsStartFirstWhenStartsAreLimited: one start is allowed and
// sessions that slept longer wait too. A configured named session goes first. One
// that must wait for its dependency brings that dependency forward, but not past
// another seat.
func TestConfiguredSeatsStartFirstWhenStartsAreLimited(t *testing.T) {
	for _, tc := range []struct {
		name       string
		dependsOn  []string
		secondSeat bool
		want       string
	}{
		{name: "seat", want: "front-desk"},
		{name: "what the seat depends on", dependsOn: []string{"store"}, want: "store"},
		{name: "another seat before that", dependsOn: []string{"store"}, secondSeat: true, want: "back-desk"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Date(2026, 3, 8, 12, 0, 0, 0, time.UTC)
			one := 1
			cfg := &config.City{
				Agents: []config.Agent{
					{Name: "worker", StartCommand: "true"},
					{Name: "store", StartCommand: "true"},
					{Name: "front-desk", StartCommand: "true", DependsOn: tc.dependsOn},
					{Name: "back-desk", StartCommand: "true"},
				},
				Daemon: config.DaemonConfig{MaxWakesPerTick: &one},
			}
			store := beads.NewMemStore()
			desired := make(map[string]TemplateParams)
			candidate := func(name string, lastWoke time.Time, configured bool) startCandidate {
				b, err := store.Create(beads.Bead{
					Title: name, Type: sessionBeadType, Labels: []string{sessionBeadLabel},
					Metadata: map[string]string{
						"session_name": name, "template": name, "generation": "1", "continuation_epoch": "1",
						"instance_token": "token-" + name, "state": "asleep",
						"slept_at": lastWoke.Format(time.RFC3339),
					},
				})
				if err != nil {
					t.Fatal(err)
				}
				tp := TemplateParams{Command: "true", SessionName: name, TemplateName: name}
				desired[name] = tp
				return startCandidate{info: sessiontest.SeedBead(t, b), tp: tp, configured: configured}
			}
			// The seats slept last, so the fairness order alone puts them behind.
			candidates := []startCandidate{
				candidate("worker", now.Add(-3*time.Hour), false),
				candidate("store", now.Add(-2*time.Hour), false),
				candidate("front-desk", now.Add(-time.Hour), true),
			}
			if tc.secondSeat {
				candidates = append(candidates, candidate("back-desk", now.Add(-time.Minute), true))
			}
			sp := runtime.NewFake()
			executePlannedStarts(context.Background(), candidates, cfg, desired, sp, store, "test-city",
				&clock.Fake{Time: now}, events.Discard, 0, io.Discard, io.Discard,
				withStartStabilityWaiter(immediateStartStabilityWaiter),
				withSessionStaleKeyDetectionWaiter(immediateSessionStaleKeyDetectionWaiter))
			for _, name := range []string{"worker", "store", "front-desk", "back-desk"} {
				if got := sp.IsRunning(name); got != (name == tc.want) {
					t.Errorf("%s running = %t, want only %s started", name, got, tc.want)
				}
			}
		})
	}
}

// TestReapStaleSessionBeads_KeepsSessionsThatMayHoldClaims: every start attempt
// writes state=creating, so a failed restart leaves a session that holds work in
// the state of a first start that never finished.
func TestReapStaleSessionBeads_KeepsSessionsThatMayHoldClaims(t *testing.T) {
	for _, tc := range []struct {
		name     string
		metadata map[string]string
		reaped   bool
	}{
		// The record of a lane that handed off and whose restart then failed.
		{name: "handed off, restart failed", metadata: map[string]string{
			"creation_complete_at": "2026-03-01T10:00:00Z", "continuation_reset_pending": "true",
			"reset_committed_at": "2026-03-01T19:00:00Z", "pending_create_started_at": "2026-03-01T19:15:00Z",
		}},
		{name: "reset committed, conversation kept", metadata: map[string]string{"reset_committed_at": "2026-03-01T19:00:00Z"}},
		{name: "reset asked for, not committed", metadata: map[string]string{"restart_requested": "true"}},
		{name: "fresh conversation pending", metadata: map[string]string{"continuation_reset_pending": "true"}},
		{name: "ran before, restart failed", metadata: map[string]string{"creation_complete_at": "2026-03-01T10:00:00Z"}},
		{name: "never started", reaped: true},
		{name: "never started, attempt recorded", metadata: map[string]string{"pending_create_started_at": "2026-03-01T19:15:00Z"}, reaped: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := beads.NewMemStore()
			metadata := map[string]string{"session_name": "worker-1", "state": "creating"}
			for key, value := range tc.metadata {
				metadata[key] = value
			}
			session, err := store.Create(beads.Bead{Title: "worker", Type: sessionBeadType, Labels: []string{sessionBeadLabel}, Metadata: metadata})
			if err != nil {
				t.Fatal(err)
			}
			clk := &clock.Fake{Time: session.CreatedAt.Add(24 * time.Hour)}
			var stderr bytes.Buffer
			got := reapStaleSessionBeads("", store, runtime.NewFake(), nil, clk, &stderr)
			if want := map[bool]int{true: 1}[tc.reaped]; got != want {
				t.Fatalf("reapStaleSessionBeads() = %d, want %d\nstderr: %s", got, want, stderr.String())
			}
		})
	}
}

// TestHandedOffLaneSurvivesAFailedRestart is the road that closed lanes in a
// loaded city: the handoff stops the lane, its restart fails, and the next pass,
// long after, runs the stale check first. The lane keeps its bead and its work
// and is started again.
func TestHandedOffLaneSurvivesAFailedRestart(t *testing.T) {
	env, lane, name := newHandoffScenario(t, false, map[string]string{"creation_complete_at": "2026-03-08T11:00:00Z"})
	work := env.assignedWork[0]
	env.clk.Time = lane.CreatedAt.Add(24 * time.Hour)
	env.sp.StartErrors[name] = errors.New("running pre_start: exit status 1; stderr: preparation in flight")

	env.reconcileHandoff(lane)

	stopped, err := env.store.Get(lane.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stopped.Metadata["state"] != "creating" || stopped.Metadata["continuation_reset_pending"] != "true" {
		t.Fatalf("precondition: state=%q continuation_reset_pending=%q, want a failed restart with its reset pending\nstderr: %s",
			stopped.Metadata["state"], stopped.Metadata["continuation_reset_pending"], env.stderr.String())
	}
	delete(env.sp.StartErrors, name)
	env.clk.Advance(longPass)
	if reaped := reapStaleSessionBeads("", env.store, env.sp, env.dt, env.clk, &env.stderr); reaped != 0 {
		t.Fatalf("the stale check closed %d session(s) with a reset pending", reaped)
	}
	env.reconcileHandoff(stopped)
	if !env.sp.IsRunning(name) {
		t.Fatalf("lane was not started again\nstderr: %s", env.stderr.String())
	}
	if got, err := env.store.Get(work.ID); err != nil || got.Assignee != lane.ID {
		t.Fatalf("work is assigned to %q (%v), want still the lane %q", got.Assignee, err, lane.ID)
	}
}

// TestPreBootReapKeepsSessionsWithAnUnfinishedReset: a lane that handed off just
// before the host went down still waits for its fresh start. A crashed session
// also carries continuation_reset_pending; that alone keeps nothing.
func TestPreBootReapKeepsSessionsWithAnUnfinishedReset(t *testing.T) {
	boot := time.Now().Add(-10 * time.Minute)
	withHostBootTime(t, boot, nil)
	row := func(id string, extra map[string]string) beads.Bead {
		metadata := map[string]string{"session_name": "s-" + id, "template": "worker", "state": "asleep"}
		for key, value := range extra {
			metadata[key] = value
		}
		return beads.Bead{ID: id, Status: "open", Type: sessionBeadType, CreatedAt: boot.Add(-time.Hour), Metadata: metadata}
	}
	store, snapshot := preBootReapFixture([]beads.Bead{
		row("committed", map[string]string{"continuation_reset_pending": "true", "reset_committed_at": boot.Add(-time.Minute).UTC().Format(time.RFC3339)}),
		row("requested", map[string]string{"continuation_reset_pending": "true", "restart_requested": "true", "state": "active"}),
		row("crashed", map[string]string{"continuation_reset_pending": "true"}),
	})
	var stderr bytes.Buffer
	reapPreBootSessionBeads(store, workLegs{}, snapshot, nil, clock.Real{}, &stderr)
	for id, want := range map[string]string{"committed": "open", "requested": "open", "crashed": "closed"} {
		b, err := store.Get(id)
		if err != nil {
			t.Fatal(err)
		}
		if b.Status != want {
			t.Errorf("%s: status = %q, want %q\nstderr: %s", id, b.Status, want, strings.TrimSpace(stderr.String()))
		}
	}
}
