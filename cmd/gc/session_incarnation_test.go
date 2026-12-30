package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/runtime"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
)

// paneEnvProvider is a Fake whose session metadata is the environment the
// session was launched with, as on tmux. A runtime therefore keeps the instance
// token of its launch for as long as it lives, whatever the row says later.
type paneEnvProvider struct {
	*runtime.Fake
	// deadLooks is how many process checks answer "dead" although the agent
	// works: one look that misses a living process.
	deadLooks int
	// unreadable names metadata keys whose read fails.
	unreadable map[string]bool
}

func (p *paneEnvProvider) Start(ctx context.Context, name string, cfg runtime.Config) error {
	if err := p.Fake.Start(ctx, name, cfg); err != nil {
		return err
	}
	for key, value := range cfg.Env {
		if err := p.SetMeta(name, key, value); err != nil {
			return err
		}
	}
	return nil
}

func (p *paneEnvProvider) ProcessAlive(name string, processNames []string) bool {
	if p.deadLooks > 0 {
		p.deadLooks--
		return false
	}
	return p.Fake.ProcessAlive(name, processNames)
}

func (p *paneEnvProvider) GetMeta(name, key string) (string, error) {
	if p.unreadable[key] {
		return "", runtime.ErrRuntimeUnavailable
	}
	return p.Fake.GetMeta(name, key)
}

const (
	incarnationWorker = "worker-1"
	// testStopWait bounds the wait for a stop that runs beside the pass.
	testStopWait = 10 * time.Second
)

// incarnationEnv is one pool worker on a paneEnvProvider, driven through the
// real reconcile pass.
type incarnationEnv struct {
	*reconcilerTestEnv
	t    *testing.T
	pane *paneEnvProvider
	id   string
	work string
	rec  *capturingRecorder
	dops drainOps
	log  *synchronizedBuffer
}

func newIncarnationEnv(t *testing.T) *incarnationEnv {
	t.Helper()
	base := newReconcilerTestEnv()
	base.cfg = &config.City{Agents: []config.Agent{{Name: "worker", StartCommand: "test-cmd", SleepAfterIdle: config.SessionSleepOff}}}
	base.desiredState[incarnationWorker] = TemplateParams{
		Command:      "test-cmd",
		SessionName:  incarnationWorker,
		TemplateName: "worker",
	}
	tp := base.desiredState[incarnationWorker]
	tp.Hints.ProcessNames = []string{"agent"}
	base.desiredState[incarnationWorker] = tp

	bead := base.createSessionBead(incarnationWorker, "worker")
	base.setSessionMetadata(&bead, map[string]string{
		"pool_managed":              "true",
		"pool_slot":                 "1",
		"state":                     string(sessionpkg.StateStartPending),
		"pending_create_claim":      "true",
		"pending_create_started_at": pendingCreateStartedAtNow(base.clk.Now()),
	})
	work, err := base.store.Create(beads.Bead{Title: "claimed work", Type: "task", Assignee: bead.ID})
	if err != nil {
		t.Fatalf("creating the claimed work: %v", err)
	}
	inProgress := "in_progress"
	if err := base.store.Update(work.ID, beads.UpdateOpts{Status: &inProgress}); err != nil {
		t.Fatalf("claiming the work: %v", err)
	}

	oldPoke := drainAckAsyncStopPokeController
	drainAckAsyncStopPokeController = func(string) error { return nil }
	t.Cleanup(func() { drainAckAsyncStopPokeController = oldPoke })

	rec := &capturingRecorder{}
	base.rec = rec
	pane := &paneEnvProvider{Fake: base.sp, unreadable: map[string]bool{}}
	return &incarnationEnv{
		reconcilerTestEnv: base, t: t, pane: pane, id: bead.ID, work: work.ID, rec: rec,
		dops: newDrainOps(pane), log: &synchronizedBuffer{},
	}
}

func (e *incarnationEnv) row() beads.Bead {
	e.t.Helper()
	row, err := e.store.Get(e.id)
	if err != nil {
		e.t.Fatalf("reading the session row: %v", err)
	}
	return row
}

func (e *incarnationEnv) rowMeta(key string) string { return e.row().Metadata[key] }

func (e *incarnationEnv) paneMeta(key string) string {
	e.t.Helper()
	value, err := e.pane.Fake.GetMeta(incarnationWorker, key)
	if err != nil {
		e.t.Fatalf("reading %s from the pane: %v", key, err)
	}
	return value
}

// pass runs one reconcile pass and waits for the stops it queued.
func (e *incarnationEnv) pass() {
	e.t.Helper()
	stops := &asyncStartTracker{}
	var claimed []beads.Bead
	if work, err := e.store.Get(e.work); err != nil {
		e.t.Fatalf("reading the claimed work: %v", err)
	} else if work.Status != "closed" {
		claimed = append(claimed, work)
	}
	reconcileSessionBeads(
		context.Background(), []beads.Bead{e.row()}, e.desiredState,
		configuredSessionNames(e.cfg, "", e.store), e.cfg, e.pane,
		e.store, e.dops, claimed, nil, e.dt, map[string]int{"worker": 1}, false, nil, "",
		nil, e.clk, e.rec, 0, 0, e.log, e.log,
		append(e.startOptions, withAsyncDrainAckStopTracker(stops))...,
	)
	stops.wait(testStopWait)
}

// restartController drops everything a controller holds in memory.
func (e *incarnationEnv) restartController() {
	e.dt = newDrainTracker()
	e.dops = newDrainOps(e.pane)
}

// finishAndAcknowledge closes the work and acknowledges the drain from inside
// the pane, with the environment the pane was launched with.
func (e *incarnationEnv) finishAndAcknowledge() {
	e.t.Helper()
	if err := e.store.Close(e.work); err != nil {
		e.t.Fatalf("closing the work: %v", err)
	}
	e.t.Setenv("GC_TMUX_SESSION", incarnationWorker)
	e.t.Setenv("GC_SESSION_NAME", incarnationWorker)
	e.t.Setenv("GC_INSTANCE_TOKEN", e.paneMeta("GC_INSTANCE_TOKEN"))
	if err := e.dops.setDrainAck(incarnationWorker); err != nil {
		e.t.Fatalf("setDrainAck: %v", err)
	}
}

// finalize runs the tick step that ends acknowledged sessions.
func (e *incarnationEnv) finalize() {
	e.t.Helper()
	tracker := &asyncStartTracker{}
	info := e.sessionInfo(e.id)
	finalizeDrainAckStopPendingSessions(
		"", e.cfg, e.pane, beads.SessionStore{Store: e.store}, nil,
		[]sessionpkg.Info{info}, e.dops, e.dt, tracker, cityAlert{}, e.clk, e.rec, e.log,
	)
	tracker.wait(testStopWait)
}

func (e *incarnationEnv) crashEvents() int {
	n := 0
	for _, event := range e.rec.events {
		if event.Type == events.SessionCrashed {
			n++
		}
	}
	return n
}

// wakeOverLivingPane starts the session and then misses its process for one
// look: the row falls asleep, the same pass wakes it, and the start finds the
// pane at work.
func (e *incarnationEnv) wakeOverLivingPane() {
	e.t.Helper()
	e.pass()
	if !e.pane.IsRunning(incarnationWorker) {
		e.t.Fatalf("setup: the session did not start; stderr: %s", e.log.String())
	}
	if got, want := e.rowMeta("instance_token"), e.paneMeta("GC_INSTANCE_TOKEN"); got == "" || got != want {
		e.t.Fatalf("setup: after the first start row and pane differ")
	}
	e.pane.SetPeekOutput(incarnationWorker, "the agent works on")
	starts := e.sp.CountCalls("Start", incarnationWorker)
	generation := e.rowMeta("generation")

	e.clk.Time = e.clk.Time.Add(2 * time.Hour) // no rapid crash: it has worked for a while
	e.pane.deadLooks = 1
	e.pass()

	if e.crashEvents() != 1 {
		e.t.Fatalf("setup: crash events = %d, want the one missed look", e.crashEvents())
	}
	if got := e.rowMeta("generation"); got == generation {
		e.t.Fatalf("setup: generation is still %s, the session was not woken; stderr: %s", got, e.log.String())
	}
	if got := e.sp.CountCalls("Start", incarnationWorker); got != starts {
		e.t.Fatalf("setup: Start calls = %d, want %d: the pane was alive", got, starts)
	}
	if got := e.sp.CountCalls("Stop", incarnationWorker); got != 0 {
		e.t.Fatalf("setup: Stop calls = %d, want 0", got)
	}
}

// The ticket's first red test. A session that works through a missed look and a
// controller restart acknowledges its drain, and the drain ends it.
func TestAcknowledgedDrainEndsASessionThatWasWokenOverItsLivingPane(t *testing.T) {
	e := newIncarnationEnv(t)
	e.wakeOverLivingPane()

	e.restartController()
	e.finishAndAcknowledge()
	e.pass()
	e.finalize()

	if e.pane.IsRunning(incarnationWorker) {
		t.Fatalf("the session still runs after it acknowledged its drain; stderr: %s", e.log.String())
	}
	if got := e.row().Status; got != "closed" {
		t.Fatalf("session row status = %q, want closed", got)
	}
}

// After a start, row and pane hold one incarnation: the pane's, because a
// living process cannot be given another.
func TestStartOverALivingPaneRecordsThePanesIncarnation(t *testing.T) {
	e := newIncarnationEnv(t)
	e.wakeOverLivingPane()

	for row, pane := range map[string]string{
		"instance_token":     "GC_INSTANCE_TOKEN",
		"continuation_epoch": "GC_CONTINUATION_EPOCH",
	} {
		if got, want := e.rowMeta(row), e.paneMeta(pane); got != want {
			t.Errorf("row %s differs from pane %s after the start", row, pane)
		}
	}
	if got := e.rowMeta("state"); got != string(sessionpkg.StateActive) {
		t.Errorf("state = %q, want active", got)
	}
}

// The controller starts sessions beside the pass and commits them later. The row
// has to come through that road with the pane's token too.
func TestAsyncStartOverALivingPaneCommitsThePanesIncarnation(t *testing.T) {
	e := newIncarnationEnv(t)
	e.pass()
	e.clk.Time = e.clk.Time.Add(2 * time.Hour)
	e.pane.SetPeekOutput(incarnationWorker, "the agent works on")
	generation := e.rowMeta("generation")
	first := e.paneMeta("GC_INSTANCE_TOKEN")
	starts := &asyncStartTracker{}
	e.startOptions = append(e.startOptions, withAsyncStartExecution(), withAsyncStartTracker(starts))

	e.pane.deadLooks = 1
	e.pass()
	if !starts.wait(testStopWait) {
		t.Fatal("the start did not end")
	}

	if got := e.rowMeta("generation"); got == generation {
		t.Fatalf("setup: the session was not woken; log: %s", e.log.String())
	}
	if e.paneMeta("GC_INSTANCE_TOKEN") != first {
		t.Error("the pane was started again")
	}
	if got, want := e.rowMeta("instance_token"), e.paneMeta("GC_INSTANCE_TOKEN"); got != want {
		t.Errorf("the committed row does not name the pane's token; log: %s", e.log.String())
	}
	if got := e.rowMeta("state"); got != string(sessionpkg.StateActive) {
		t.Errorf("state = %q, want active: the start is done", got)
	}
	if !e.pane.IsRunning(incarnationWorker) {
		t.Error("the session was stopped")
	}
}

// The adoption barrier gives a living pane a new row: the row names the pane's
// token, the pane goes on naming the row it was launched for. The token the row
// held before the wake proves that the pane is its own.
func TestStartOverAnAdoptedPaneIsDone(t *testing.T) {
	e := newIncarnationEnv(t)
	e.pass()
	mustSetMeta(t, e.sp, incarnationWorker, "GC_SESSION_ID", "gc-row-that-was-lost")
	e.clk.Time = e.clk.Time.Add(2 * time.Hour)
	e.pane.SetPeekOutput(incarnationWorker, "the agent works on")
	generation := e.rowMeta("generation")
	first := e.paneMeta("GC_INSTANCE_TOKEN")

	e.pane.deadLooks = 1
	e.pass()

	if got := e.rowMeta("generation"); got == generation {
		t.Fatalf("setup: the session was not woken; log: %s", e.log.String())
	}
	if e.paneMeta("GC_INSTANCE_TOKEN") != first {
		t.Error("the pane was started again")
	}
	if got, want := e.rowMeta("instance_token"), e.paneMeta("GC_INSTANCE_TOKEN"); got != want {
		t.Errorf("the row lost the token of its adopted pane; log: %s", e.log.String())
	}
	if got := e.rowMeta("state"); got != string(sessionpkg.StateActive) {
		t.Errorf("state = %q, want active", got)
	}
}

// The ticket's second red test. The agent acknowledged; whatever keeps the
// session alive, nobody may tell it that it did not.
func TestNoReminderCallsAnAcknowledgedDrainUnacknowledged(t *testing.T) {
	e := newDrainReminderEnv(t)
	mustSetMeta(t, e.sp, e.name, "GC_INSTANCE_TOKEN", "tok-of-the-running-pane")
	t.Setenv("GC_TMUX_SESSION", e.name)
	t.Setenv("GC_INSTANCE_TOKEN", "tok-of-the-running-pane")
	if err := (&providerDrainOps{sp: e.sp}).setDrainAck(e.name); err != nil {
		t.Fatalf("setDrainAck: %v", err)
	}

	tracker := &asyncStartTracker{}
	for range 4 {
		finalizeDrainAckStopPendingSessions(
			"", &config.City{Agents: []config.Agent{{Name: "worker"}}}, e.sp, beads.SessionStore{Store: e.store}, nil,
			[]sessionpkg.Info{e.info()}, nil, newDrainTracker(), tracker, cityAlert{}, e.clk, events.Discard, e.out,
		)
		e.clk.Time = e.clk.Time.Add(drainReminderInterval)
	}
	tracker.wait(testStopWait)

	for _, nudge := range e.nudges() {
		if strings.Contains(nudge.Message, "unacknowledged") {
			t.Errorf("the session was told: %q", nudge.Message)
		}
	}
	if got := e.out.String(); strings.Contains(got, "unacked") || strings.Contains(got, "unacknowledged") {
		t.Errorf("the log calls the drain unacknowledged: %s", got)
	}
}

// A controller that ends between the wake's write and the start leaves a row
// with a token no process holds. The next controller meets the living pane
// first: no start follows, so the pass has to settle the row.
func TestPassSettlesAWakeWhoseControllerEndedBeforeTheStart(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		acknowledged, dropped bool
	}{
		{name: "working"},
		{name: "acknowledged while nobody listened", acknowledged: true},
		{name: "no longer wanted", dropped: true},
		{name: "acknowledged and no longer wanted", acknowledged: true, dropped: true},
	} {
		acknowledged := tc.acknowledged
		t.Run(tc.name, func(t *testing.T) {
			e := newIncarnationEnv(t)
			e.pass()
			e.clk.Time = e.clk.Time.Add(2 * time.Hour)
			if _, _, _, err := preWakeCommit(e.sessionInfo(e.id), sessionFrontDoor(e.store), e.clk); err != nil {
				t.Fatalf("preWakeCommit: %v", err)
			}
			if e.rowMeta("instance_token") == e.paneMeta("GC_INSTANCE_TOKEN") {
				t.Fatal("setup: the wake wrote no new token")
			}
			e.restartController()
			if tc.dropped {
				delete(e.desiredState, incarnationWorker)
			}
			if acknowledged {
				e.finishAndAcknowledge()
			}

			e.pass()

			if got, want := e.rowMeta("instance_token"), e.paneMeta("GC_INSTANCE_TOKEN"); !acknowledged && got != want {
				t.Error("the row does not name the running pane's token")
			}
			if got := e.rowMeta("pending_create_started_at"); got != "" {
				t.Errorf("the wake's mark is still on the row: %q", got)
			}
			if acknowledged {
				e.finalize()
				if e.pane.IsRunning(incarnationWorker) || e.row().Status != "closed" {
					t.Errorf("running = %v, row = %s; want the drain to end the session; log: %s", e.pane.IsRunning(incarnationWorker), e.row().Status, e.log.String())
				}
			}
		})
	}
}

// A start that cannot read the runtime it took over is not done. The next pass
// reads it and settles the row.
func TestStartOverAnUnreadablePaneIsNotDoneUntilThePaneIsRead(t *testing.T) {
	e := newIncarnationEnv(t)
	e.pass()
	e.clk.Time = e.clk.Time.Add(2 * time.Hour)
	wokenAtFirst := strings.Count(e.log.String(), "Woke session")
	e.pane.SetPeekOutput(incarnationWorker, "the agent works on")
	e.pane.unreadable["GC_INSTANCE_TOKEN"] = true
	e.pane.deadLooks = 1
	e.pass()

	if got := strings.Count(e.log.String(), "Woke session"); got != wokenAtFirst {
		t.Errorf("the start was reported as done although the pane could not be read; log: %s", e.log.String())
	}
	if !strings.Contains(e.log.String(), "outcome=deferred") || !strings.Contains(e.log.String(), "GC_INSTANCE_TOKEN") {
		t.Errorf("the log does not say why the start is not done: %s", e.log.String())
	}

	e.pass() // still unreadable: the mark has to outlast the pass
	if got := e.rowMeta("pending_create_started_at"); got == "" {
		t.Error("the wake's mark is gone although the pane was never read")
	}

	delete(e.pane.unreadable, "GC_INSTANCE_TOKEN")
	e.pass()
	if got, want := e.rowMeta("instance_token"), e.paneMeta("GC_INSTANCE_TOKEN"); got != want {
		t.Error("the row does not name the running pane's token after a readable pass")
	}
	if got := e.sp.CountCalls("Stop", incarnationWorker); got != 0 {
		t.Errorf("Stop calls = %d, want 0", got)
	}
}

// startOverRunning runs one start against a runtime that is already up. The
// runtime names owner and holds "tok-running"; the row holds "tok-woken".
func startOverRunning(t *testing.T, owner string) (beads.Store, *runtime.Fake, startResult) {
	t.Helper()
	store := beads.NewMemStore()
	row, err := store.Create(beads.Bead{
		Title: "worker", Type: sessionBeadType, Labels: []string{sessionBeadLabel},
		Metadata: map[string]string{
			"session_name": incarnationWorker, "template": "worker", "state": "creating",
			"generation": "3", "continuation_epoch": "3", "instance_token": "tok-woken",
			"pending_create_started_at": "2026-03-08T12:00:00Z",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if owner == "" {
		owner = row.ID
	}
	sp := runtime.NewFake()
	if err := sp.Start(context.Background(), incarnationWorker, runtime.Config{}); err != nil {
		t.Fatal(err)
	}
	mustSetMeta(t, sp, incarnationWorker, "GC_SESSION_ID", owner)
	mustSetMeta(t, sp, incarnationWorker, "GC_INSTANCE_TOKEN", "tok-running")
	mustSetMeta(t, sp, incarnationWorker, "GC_CONTINUATION_EPOCH", "2")
	results := executePreparedStartWave(context.Background(), []preparedStart{{
		candidate: startCandidate{
			info: seedSessionInfo(row),
			tp:   TemplateParams{Command: "test-cmd", SessionName: incarnationWorker, TemplateName: "worker"},
		},
		cfg: runtime.Config{Command: "test-cmd"},
	}}, sp, store, testStopWait)
	return store, sp, results[0]
}

// A runtime of another session under the row's name is never taken over: the
// start is not done, and the row does not learn the other session's token.
func TestStartOverAnotherSessionsRuntimeIsNotDone(t *testing.T) {
	store, sp, result := startOverRunning(t, "gc-another-session")

	if !errors.Is(result.err, errRuntimeOfAnotherSession) {
		t.Fatalf("err = %v, want %v", result.err, errRuntimeOfAnotherSession)
	}
	row, err := store.Get(result.prepared.candidate.info.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got := row.Metadata["instance_token"]; got != "tok-woken" {
		t.Errorf("instance_token = %q, want the row's own", got)
	}
	if !sp.IsRunning(incarnationWorker) {
		t.Error("the other session's runtime was stopped")
	}
}

// A start whose result is thrown away stops the runtime it launched. One it only
// took over was at work before, and stays.
func TestDiscardedStartLeavesTheRuntimeItTookOver(t *testing.T) {
	store, sp, result := startOverRunning(t, "")
	if result.err != nil || !result.adoptedRuntime {
		t.Fatalf("setup: err=%v adopted=%v", result.err, result.adoptedRuntime)
	}
	if err := store.SetMetadata(result.prepared.candidate.info.ID, "command", "another-command"); err != nil {
		t.Fatal(err)
	}

	if commitAsyncStartResultWithContext(context.Background(), result, sp, store, clock.Real{}, events.Discard, 0, ioDiscard{}, ioDiscard{}, nil) {
		t.Fatal("setup: the result with a changed command was committed")
	}

	if !sp.IsRunning(incarnationWorker) {
		t.Error("discarding the start stopped a session that was at work before it")
	}
}

// While a start of the session runs, the row's token is that start's own. The
// pass must not change it under the start.
func TestPassLeavesTheRowOfARunningStartAlone(t *testing.T) {
	e := newIncarnationEnv(t)
	e.pass()
	e.clk.Time = e.clk.Time.Add(2 * time.Hour)
	if _, _, _, err := preWakeCommit(e.sessionInfo(e.id), sessionFrontDoor(e.store), e.clk); err != nil {
		t.Fatalf("preWakeCommit: %v", err)
	}
	woken := e.rowMeta("instance_token")
	starts := &asyncStartTracker{}
	ended := starts.holdStart(e.id)
	e.startOptions = append(e.startOptions, withAsyncStartTracker(starts))

	e.pass()
	if got := e.rowMeta("instance_token"); got != woken {
		t.Error("the pass changed the token of a start that still runs")
	}

	ended()
	e.pass()
	if got, want := e.rowMeta("instance_token"), e.paneMeta("GC_INSTANCE_TOKEN"); got != want {
		t.Error("the row does not name the running pane's token after the start ended")
	}
}

// A held create claim has its own rule: a runtime of an earlier generation is
// not recovered. The settling must not turn it into the claim's runtime.
func TestSettlingLeavesACreateClaimWithItsOwnRule(t *testing.T) {
	store, sp, result := startOverRunning(t, "gc-another-session") // only its fixture
	id := result.prepared.candidate.info.ID
	mustSetMeta(t, sp, incarnationWorker, "GC_SESSION_ID", id)
	mustSetMeta(t, sp, incarnationWorker, "GC_RUNTIME_EPOCH", "2")
	if err := store.SetMetadata(id, "pending_create_claim", "true"); err != nil {
		t.Fatal(err)
	}
	front := sessionFrontDoor(store)
	info, err := front.Get(id)
	if err != nil {
		t.Fatal(err)
	}

	if patch := settleUnconfirmedWake(info, incarnationWorker, sp, front, ioDiscard{}); len(patch) != 0 {
		t.Errorf("patch = %v; want the claim left alone", patch)
	}
	after, err := front.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	if after.InstanceToken != info.InstanceToken || after.PendingCreateStartedAt == "" {
		t.Error("the claim's row was written")
	}
}
