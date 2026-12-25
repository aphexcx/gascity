package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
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
	t       *testing.T
	created int
}

func newStartQueueEnv(t *testing.T) *startQueueEnv {
	t.Helper()
	env := newReconcilerTestEnv()
	env.cfg = &config.City{Agents: []config.Agent{{Name: "worker", StartCommand: "true"}}}
	env.cfg.Daemon.MaxWakesPerTick = intPtr(1)
	return &startQueueEnv{reconcilerTestEnv: env, t: t}
}

// create makes a pending create the way the controller does for pool demand.
func (e *startQueueEnv) create() sessionpkg.Info {
	e.t.Helper()
	e.created++
	identity := poolSessionCreateIdentity{AgentName: fmt.Sprintf("worker-%d", e.created), Slot: e.created}
	info, err := createPoolSessionBead(sessionFrontDoor(e.store), "worker", e.clk.Now(), identity)
	if err != nil {
		e.t.Fatalf("creating pool session: %v", err)
	}
	e.addDesired(info.SessionNameMetadata, "worker", false)
	return info
}

// pass runs the stale check and one reconciler pass, each a long pass after the
// session was last looked at.
func (e *startQueueEnv) pass() {
	e.t.Helper()
	e.clk.Advance(longPass)
	reapStaleSessionBeads("", e.store, e.sp, e.dt, e.clk, &e.stderr)
	e.reconcileOpen(e.sp)
}

func (e *startQueueEnv) reconcileOpen(sp runtime.Provider) {
	e.t.Helper()
	rows, err := loadSessionBeads(e.store)
	if err != nil {
		e.t.Fatalf("loading sessions: %v", err)
	}
	reconcileSessionBeads(
		context.Background(), rows, e.desiredState, configuredSessionNames(e.cfg, "", e.store), e.cfg, sp,
		e.store, nil, nil, nil, e.dt, map[string]int{"worker": len(e.desiredState)}, false, nil, "",
		nil, e.clk, e.rec, 0, 0, &e.stdout, &e.stderr,
		e.startOptions...,
	)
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
