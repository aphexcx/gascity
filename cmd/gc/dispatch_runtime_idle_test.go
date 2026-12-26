package main

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
)

// writeWakeScopeCity writes a city whose HQ store mints "hq" ids and whose two
// rigs mint "fe" and "be" ids, and returns the city path.
func writeWakeScopeCity(t *testing.T) string {
	t.Helper()
	cityPath := t.TempDir()
	for _, rig := range []string{"frontend", "backend"} {
		if err := os.MkdirAll(filepath.Join(cityPath, rig), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(cityPath, "city.toml"), []byte(`[workspace]
name = "demo"
prefix = "hq"

[beads]
provider = "file"

[[rigs]]
name = "frontend"
path = "frontend"
prefix = "fe"

[[rigs]]
name = "backend"
path = "backend"
prefix = "be"
`), 0o644); err != nil {
		t.Fatal(err)
	}
	return cityPath
}

// stubServeFollowLoop gives runWorkflowServeFollow a real file-backed event
// provider and fakes its queue: list answers the n-th drain's listing (from 1),
// and every control bead it hands out is dispatched by dispatch.
func stubServeFollowLoop(t *testing.T, list func(n int, ep *events.FileRecorder) []hookBead, dispatch func(beadID string) error) {
	t.Helper()
	prevList, prevControl, prevProvider := workflowServeList, controlDispatcherServe, workflowServeOpenEventsProvider
	t.Cleanup(func() {
		workflowServeList, controlDispatcherServe, workflowServeOpenEventsProvider = prevList, prevControl, prevProvider
	})
	ep := newTestProvider(t, t.TempDir())
	workflowServeOpenEventsProvider = func(io.Writer) (events.Provider, error) { return ep, nil }
	listed := 0
	workflowServeList = func(_, _, _ string, _ map[string]string) ([]hookBead, error) {
		listed++
		return list(listed, ep), nil
	}
	controlDispatcherServe = func(_, _ string, beadID string, _ io.Writer, _ io.Writer) error {
		return dispatch(beadID)
	}
}

// setServeFollowTimings pins the follow loop's sweep and backoff cap for one
// test and turns off wake coalescing, so each relevant event wakes exactly one
// drain.
func setServeFollowTimings(t *testing.T, sweep, maxIdle time.Duration) {
	t.Helper()
	prevSweep, prevMax, prevDebounce := workflowServeWakeSweepInterval, workflowServeMaxIdleSleep, workflowServeWakeDebounce
	t.Cleanup(func() {
		workflowServeWakeSweepInterval, workflowServeMaxIdleSleep, workflowServeWakeDebounce = prevSweep, prevMax, prevDebounce
	})
	workflowServeWakeSweepInterval, workflowServeMaxIdleSleep, workflowServeWakeDebounce = sweep, maxIdle, 0
}

// runServeFollowUntilStopped runs the follow loop and fails the test if it is
// still running after a generous bound, so a wake that never comes fails
// instead of hanging the package.
func runServeFollowUntilStopped(t *testing.T, agent config.Agent, cityPath, storePath, workQuery string) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- runWorkflowServeFollow(agent, cityPath, storePath, workQuery, nil, io.Discard) }()
	select {
	case err := <-done:
		return err
	case <-time.After(60 * time.Second):
		t.Fatal("the follow loop never woke for the event that should wake it")
		return nil
	}
}

// traceLinesWith returns the trace lines that contain marker.
func traceLinesWith(t *testing.T, tracePath, marker string) []string {
	t.Helper()
	data, err := os.ReadFile(tracePath)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var out []string
	for _, line := range strings.Split(string(data), "\n") {
		if strings.Contains(line, marker) {
			out = append(out, line)
		}
	}
	return out
}

var errServeTestStop = errors.New("test: stop the serve loop")

// A rig's control dispatcher reads its own rig's ledger. Another rig's bead
// changes and the city store's mail and session churn cannot change what it
// can dispatch, so they must not wake it: on a busy city they arrived every
// second or two, held its backoff at the 1 s floor and turned every one into a
// full ready re-scan. Its own rig's bead events still wake it at once.
func TestWorkflowServeFollowWakesOnlyForItsOwnRigsBeads(t *testing.T) {
	cityPath := writeWakeScopeCity(t)
	tracePath := filepath.Join(t.TempDir(), "trace.log")
	t.Setenv("GC_WORKFLOW_TRACE", tracePath)
	// No sweep can fire and no wake coalesces: a second drain happens only
	// because one event woke the loop, and the trace names that event.
	setServeFollowTimings(t, time.Hour, time.Hour)
	stubServeFollowLoop(t, func(n int, ep *events.FileRecorder) []hookBead {
		if n == 1 {
			ep.Record(events.Event{Type: events.BeadUpdated, Actor: "worker", Subject: "be-a1b2c"})
			ep.Record(events.Event{Type: events.BeadCreated, Actor: "worker", Subject: "hq-wisp-x1y2z3"})
			ep.Record(events.Event{Type: events.BeadClosed, Actor: "worker", Subject: "fe-k3m4n"})
			return nil
		}
		return []hookBead{{ID: "fe-stop"}}
	}, func(string) error { return errServeTestStop })

	agent := config.Agent{Name: config.ControlDispatcherAgentName, Dir: "frontend"}
	err := runServeFollowUntilStopped(t, agent, cityPath, filepath.Join(cityPath, "frontend"), workflowServeControlReadyQuery(agent))
	if !errors.Is(err, errServeTestStop) {
		t.Fatalf("runWorkflowServeFollow = %v, want the test's stop", err)
	}

	wakes := traceLinesWith(t, tracePath, "serve wake-event")
	if len(wakes) != 1 || !strings.Contains(wakes[0], "subject=fe-k3m4n") {
		t.Fatalf("wake-event lines = %q, want exactly one, for the dispatcher's own rig's bead fe-k3m4n: another rig's bead (be-) or a city-store bead (hq-) woke it", wakes)
	}
}

// The sweep is the backstop for every change no event reports, including a
// dependency in another rig that unblocks one of this rig's control beads: a
// bead the loop was not woken for is still dispatched by the next sweep.
func TestWorkflowServeFollowSweepStillFindsWorkNoEventWoke(t *testing.T) {
	cityPath := writeWakeScopeCity(t)
	tracePath := filepath.Join(t.TempDir(), "trace.log")
	t.Setenv("GC_WORKFLOW_TRACE", tracePath)
	setServeFollowTimings(t, time.Millisecond, time.Millisecond)
	var dispatched []string
	stubServeFollowLoop(t, func(n int, ep *events.FileRecorder) []hookBead {
		if n == 1 {
			ep.Record(events.Event{Type: events.BeadClosed, Actor: "worker", Subject: "be-dep1"})
			return nil
		}
		return []hookBead{{ID: "fe-ctl1"}}
	}, func(beadID string) error {
		dispatched = append(dispatched, beadID)
		return errServeTestStop
	})

	agent := config.Agent{Name: config.ControlDispatcherAgentName, Dir: "frontend"}
	err := runServeFollowUntilStopped(t, agent, cityPath, filepath.Join(cityPath, "frontend"), workflowServeControlReadyQuery(agent))
	if !errors.Is(err, errServeTestStop) {
		t.Fatalf("runWorkflowServeFollow = %v, want the test's stop", err)
	}
	if len(dispatched) != 1 || dispatched[0] != "fe-ctl1" {
		t.Fatalf("dispatched = %q, want the sweep to dispatch fe-ctl1", dispatched)
	}
}

// An idle dispatcher wrote five trace lines every one to four seconds
// (idle-exit, wait, wake-sweep, and the events it ignored), which is most of
// what its trace file ever held. Those lines are now written only under
// GC_WORKFLOW_TRACE_VERBOSE=1.
func TestWorkflowServeFollowTracesAnIdleCycleOnlyWhenVerbose(t *testing.T) {
	for _, verbose := range []bool{false, true} {
		t.Run(map[bool]string{false: "default", true: "verbose"}[verbose], func(t *testing.T) {
			tracePath := filepath.Join(t.TempDir(), "trace.log")
			t.Setenv("GC_WORKFLOW_TRACE", tracePath)
			if verbose {
				t.Setenv("GC_WORKFLOW_TRACE_VERBOSE", "1")
			} else {
				t.Setenv("GC_WORKFLOW_TRACE_VERBOSE", "")
			}
			setServeFollowTimings(t, time.Millisecond, time.Millisecond)
			stubServeFollowLoop(t, func(n int, _ *events.FileRecorder) []hookBead {
				if n == 1 {
					return nil
				}
				return []hookBead{{ID: "gc-stop"}}
			}, func(string) error { return errServeTestStop })

			agent := config.Agent{Name: config.ControlDispatcherAgentName}
			err := runServeFollowUntilStopped(t, agent, t.TempDir(), t.TempDir(), agent.EffectiveWorkQuery())
			if !errors.Is(err, errServeTestStop) {
				t.Fatalf("runWorkflowServeFollow = %v, want the test's stop", err)
			}
			for _, marker := range []string{"serve idle-exit", "serve wait ", "serve wake-sweep"} {
				got := len(traceLinesWith(t, tracePath, marker)) > 0
				if got != verbose {
					t.Errorf("trace has %q = %t, want %t with GC_WORKFLOW_TRACE_VERBOSE=%t", marker, got, verbose, verbose)
				}
			}
			if len(traceLinesWith(t, tracePath, "serve process bead=gc-stop")) != 1 {
				t.Errorf("trace lacks the dispatch line for gc-stop; dispatch lines are always written")
			}
		})
	}
}

// The events a waiting dispatcher ignores are traced only under the verbose
// switch; the event that wakes it is always traced.
func TestWaitForWorkflowWakeTracesIgnoredEventsOnlyWhenVerbose(t *testing.T) {
	for _, verbose := range []bool{false, true} {
		t.Run(map[bool]string{false: "default", true: "verbose"}[verbose], func(t *testing.T) {
			tracePath := filepath.Join(t.TempDir(), "trace.log")
			t.Setenv("GC_WORKFLOW_TRACE", tracePath)
			if verbose {
				t.Setenv("GC_WORKFLOW_TRACE_VERBOSE", "1")
			} else {
				t.Setenv("GC_WORKFLOW_TRACE_VERBOSE", "")
			}
			eventCh := make(chan workflowWatchResult, 2)
			eventCh <- workflowWatchResult{evt: events.Event{Type: events.SessionUpdated, Subject: "s-1"}}
			eventCh <- workflowWatchResult{evt: events.Event{Type: events.BeadClosed, Actor: "worker", Subject: "gc-9"}}

			if wake, err := waitForRelevantWorkflowWakeWithTrace(eventCh, time.Hour, 0); err != nil || !wake {
				t.Fatalf("wait = (%t, %v), want a wake for the bead event", wake, err)
			}
			if got := len(traceLinesWith(t, tracePath, "serve ignore-event")) > 0; got != verbose {
				t.Errorf("trace has an ignore-event line = %t, want %t", got, verbose)
			}
			if len(traceLinesWith(t, tracePath, "serve wake-event type=bead.closed subject=gc-9")) != 1 {
				t.Errorf("trace lacks the wake-event line for gc-9; the event that wakes the loop is always traced")
			}
		})
	}
}

// TestWorkflowWakeScopeDropsOnlyBeadsOfLedgersTheDispatcherDoesNotRead pins
// the scope's verdict per id for a dispatcher of the "frontend" rig: its own
// ledger and the graph binding wake it, every ledger the city can place
// elsewhere does not, and an id the city cannot place still does.
func TestWorkflowWakeScopeDropsOnlyBeadsOfLedgersTheDispatcherDoesNotRead(t *testing.T) {
	cityPath := writeWakeScopeCity(t)
	if err := os.MkdirAll(filepath.Join(cityPath, "frontend-ops"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadCityConfig(cityPath, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Rigs = append(cfg.Rigs, config.Rig{Name: "frontend-ops", Path: "frontend-ops", Prefix: "fe-ops"})
	agent := config.Agent{Name: config.ControlDispatcherAgentName, Dir: "frontend"}
	scope := newWorkflowWakeScope(cityPath, filepath.Join(cityPath, "frontend"), workflowServeControlReadyQuery(agent), cfg)

	for _, tc := range []struct {
		subject string
		wakes   bool
	}{
		{"fe-k3m4n", true},
		{"fe-wisp-k3m4n9", true},
		{"FE-K3M4N", true},
		{"fe-k3m4n.2", true},
		{"gcg-7xq2", true},          // graph binding
		{"zz-a1b2c", true},          // no ledger the city knows
		{"", true},                  // no id at all
		{"be-a1b2c", false},         // another rig
		{"hq-wisp-x1y2z3", false},   // the city store's mail and sessions
		{"gcs-a1b2", false},         // the sessions class store
		{"gcm-a1b2", false},         // the messaging class store
		{"fe-ops-a1b2c", false},     // a rig whose prefix extends this one
		{"fe-ops-wisp-a1b2", false}, // ... and its wisps
	} {
		evt := events.Event{Type: events.BeadUpdated, Subject: tc.subject}
		if got := !scope.excludes(evt); got != tc.wakes {
			t.Errorf("bead event for %q wakes = %t, want %t", tc.subject, got, tc.wakes)
		}
	}
	if scope.excludes(events.Event{Type: events.SessionUpdated, Subject: "be-a1b2c"}) {
		t.Errorf("the scope dropped a non-bead event; only bead events are judged, the wait ignores the rest")
	}
}

func TestWorkflowWakeScopePrefersNestedRigOverParentListedFirst(t *testing.T) {
	cityPath := t.TempDir()
	nested := filepath.Join("outer", "nested")
	storePath := filepath.Join(cityPath, nested)
	if err := os.MkdirAll(filepath.Join(storePath, "subdir"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := &config.City{Rigs: []config.Rig{
		{Name: "outer", Path: "outer", Prefix: "out"},
		{Name: "nested", Path: nested, Prefix: "in"},
		{Name: "unrelated", Path: "longer-unrelated-path", Prefix: "other"},
	}}
	agent := config.Agent{Name: config.ControlDispatcherAgentName, Dir: "nested"}
	for _, dir := range []string{storePath, filepath.Join(storePath, "subdir")} {
		scope := newWorkflowWakeScope(cityPath, dir, workflowServeControlReadyQuery(agent), cfg)
		if scope.excludes(events.Event{Type: events.BeadCreated, Subject: "in-1"}) {
			t.Errorf("%s: nested rig's own event dropped, got %s", dir, scope)
		}
		if !scope.excludes(events.Event{Type: events.BeadCreated, Subject: "out-1"}) {
			t.Errorf("%s: nested rig woke for its parent, got %s", dir, scope)
		}
	}
}

// A dispatcher on the city store treats the city's ids as its own, and the
// rigs' ids as foreign.
func TestWorkflowWakeScopeOfACityDispatcherOwnsTheCityPrefix(t *testing.T) {
	for _, tc := range []struct {
		name   string
		linked bool
	}{
		{"direct", false},
		{"symlink", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cityPath := writeWakeScopeCity(t)
			if tc.linked {
				link := filepath.Join(t.TempDir(), "city-link")
				if err := os.Symlink(cityPath, link); err != nil {
					t.Skipf("cannot create symlink: %v", err)
				}
				cityPath = link
			}
			cfg, err := loadCityConfig(cityPath, io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			agent := config.Agent{Name: config.ControlDispatcherAgentName}
			scope := newWorkflowWakeScope(cityPath, cityPath, workflowServeControlReadyQuery(agent), cfg)
			if !scope.owners["hq"] || scope.excludes(events.Event{Type: events.BeadCreated, Subject: "hq-wisp-x1y2z3"}) {
				t.Errorf("expected the city prefix to wake the dispatcher, got %s", scope)
			}
			if !scope.excludes(events.Event{Type: events.BeadCreated, Subject: "fe-k3m4n"}) {
				t.Errorf("a city dispatcher woke for a rig's bead event, got %s", scope)
			}
		})
	}
}

func TestWorkflowWakeScopeRigContainingCityTakesPrecedence(t *testing.T) {
	parent := t.TempDir()
	city := filepath.Join(parent, "city")
	beadsDir := filepath.Join(city, ".beads")
	if err := os.MkdirAll(beadsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(beadsDir, "config.yaml"), []byte("issue_prefix: hx\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, rigPath string
		ownsRecorded  bool
	}{
		{"at city", city, true},
		{"above city", parent, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.City{
				Workspace: config.Workspace{Prefix: "hq"},
				Rigs:      []config.Rig{{Name: "outer", Path: tc.rigPath, Prefix: "out"}},
			}
			query := workflowServeControlReadyQuery(config.Agent{Name: config.ControlDispatcherAgentName})
			scope := newWorkflowWakeScope(city, city, query, cfg)
			if !scope.owners["out"] || scope.owners["hx"] != tc.ownsRecorded {
				t.Errorf("expected rig ownership and recorded prefix ownership %t, got %s", tc.ownsRecorded, scope)
			}
			if !scope.excludes(events.Event{Type: events.BeadCreated, Subject: "hq-1"}) {
				t.Errorf("unexpected wake for the configured city prefix, got %s", scope)
			}
		})
	}
}

// The store's own recorded prefix counts as the dispatcher's even when the
// city config names a different one for the rig.
func TestWorkflowWakeScopeOwnsTheStoresRecordedPrefix(t *testing.T) {
	cityPath := writeWakeScopeCity(t)
	if err := os.MkdirAll(filepath.Join(cityPath, "frontend", ".beads"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cityPath, "frontend", ".beads", "config.yaml"), []byte("issue_prefix: fx\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadCityConfig(cityPath, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	agent := config.Agent{Name: config.ControlDispatcherAgentName, Dir: "frontend"}
	scope := newWorkflowWakeScope(cityPath, filepath.Join(cityPath, "frontend"), workflowServeControlReadyQuery(agent), cfg)
	for _, id := range []string{"fx-a1b2c", "fe-a1b2c"} {
		if scope.excludes(events.Event{Type: events.BeadClosed, Subject: id}) {
			t.Errorf("bead event for %q dropped; the store's recorded prefix and the configured one are both the dispatcher's", id)
		}
	}
}

func TestWorkflowWakeScopeOwnsConfiguredAndRecordedPrefixes(t *testing.T) {
	for _, tc := range []struct {
		name, dir, configured, recorded string
	}{
		{"city", "", "hq", "hx"},
		{"rig", "frontend", "fe", "fx"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cityPath := writeWakeScopeCity(t)
			storePath := filepath.Join(cityPath, tc.dir)
			beadsDir := filepath.Join(storePath, ".beads")
			if err := os.MkdirAll(beadsDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(beadsDir, "config.yaml"), []byte("issue_prefix: "+tc.recorded+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			cfg, err := loadCityConfig(cityPath, io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			agent := config.Agent{Name: config.ControlDispatcherAgentName, Dir: tc.dir}
			scope := newWorkflowWakeScope(cityPath, storePath, workflowServeControlReadyQuery(agent), cfg)
			for _, prefix := range []string{tc.configured, tc.recorded} {
				evt := events.Event{Type: events.BeadCreated, Subject: prefix + "-1"}
				// Unknown prefixes also wake the dispatcher, so check ownership too.
				if scope.excludes(evt) || !scope.owners[prefix] {
					t.Errorf("expected %q to wake its dispatcher, got %s", evt.Subject, scope)
				}
			}
			if !scope.excludes(events.Event{Type: events.BeadCreated, Subject: "be-1"}) {
				t.Errorf("unexpected wake for another rig's bead, got %s", scope)
			}
		})
	}
}

// Nothing is scoped where the dispatcher's ledgers are not known: a custom
// work_query may read any store, and a dispatcher with no config has no
// prefixes to compare.
func TestWorkflowWakeScopeScopesNothingItCannotName(t *testing.T) {
	cityPath := writeWakeScopeCity(t)
	cfg, err := loadCityConfig(cityPath, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	unbound := filepath.Join(cityPath, "unbound")
	if err := os.Mkdir(unbound, 0o755); err != nil {
		t.Fatal(err)
	}
	query := workflowServeControlReadyQuery(config.Agent{Name: config.ControlDispatcherAgentName})
	foreign := events.Event{Type: events.BeadUpdated, Subject: "be-a1b2c"}
	for name, scope := range map[string]workflowWakeScope{
		"outside all rigs":  newWorkflowWakeScope(cityPath, unbound, query, cfg),
		"custom work_query": newWorkflowWakeScope(cityPath, filepath.Join(cityPath, "frontend"), "bd ready --json --limit=1", cfg),
		"no config":         newWorkflowWakeScope(cityPath, filepath.Join(cityPath, "frontend"), workflowServeControlReadyQuery(config.Agent{Name: config.ControlDispatcherAgentName, Dir: "frontend"}), nil),
		"unreadable city":   workflowServeWakeScope(t.TempDir(), t.TempDir(), query),
	} {
		if len(scope.owners) != 0 {
			t.Errorf("%s: expected an unscoped loop, got %s", name, scope)
		}
		if scope.excludes(foreign) {
			t.Errorf("%s: dropped another rig's bead event; an unscoped loop wakes on every bead event", name)
		}
	}
}
