package main

import (
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
)

// When a control dispatcher's ready snapshot is primed again. These tests use
// no helper newer than the change they guard, so the same file runs against
// the code before it.

// ageControlReadyCache moves dir's primed snapshot back by age, as if it had
// been primed that long ago.
func ageControlReadyCache(t *testing.T, dir string, age time.Duration) {
	t.Helper()
	controlReadyCacheRegistry.mu.Lock()
	defer controlReadyCacheRegistry.mu.Unlock()
	entry, ok := controlReadyCacheRegistry.byDir[dir]
	if !ok {
		t.Fatalf("no primed snapshot for %q", dir)
	}
	entry.primedAt = entry.primedAt.Add(-age)
}

// dropControlReadySnapshotOnCleanup removes dir's snapshot from the
// process-wide registry when the test ends.
func dropControlReadySnapshotOnCleanup(t *testing.T, dir string) {
	t.Helper()
	t.Cleanup(func() {
		controlReadyCacheRegistry.mu.Lock()
		delete(controlReadyCacheRegistry.byDir, dir)
		controlReadyCacheRegistry.mu.Unlock()
	})
}

// The sweep is how the loop finds a change that publishes no event, such as a
// worker's raw bd write closing a step bead. A snapshot that outlived one
// capped sleep would hide such a change from the next sweep and dispatch it
// later, so the sweep one capped sleep after a prime reads the ledgers again.
func TestIdleSweepAtTheBackoffCapReadsTheLedgersAgain(t *testing.T) {
	dir := t.TempDir()
	primes := 0
	installControlReadyCacheSourcesFn(t, dir, func(_, _ string, _ *config.City) ([]beads.Store, []beads.Store, error) {
		primes++
		store := newCloseCountingStore(t, false)
		return []beads.Store{store}, []beads.Store{store}, nil
	})
	query := workflowServeControlReadyQuery(config.Agent{Name: config.ControlDispatcherAgentName})

	if _, _, err := tryControlReadyFromCacheOrFallback(query, dir, nil); err != nil {
		t.Fatalf("first listing: %v", err)
	}
	// The next idle drain starts one capped sleep after this one ended.
	ageControlReadyCache(t, dir, workflowServeMaxIdleSleep)
	if _, _, err := tryControlReadyFromCacheOrFallback(query, dir, nil); err != nil {
		t.Fatalf("listing one idle sweep later: %v", err)
	}

	if primes != 2 {
		t.Fatalf("primes = %d, want 2: the idle sweep %s after a prime answered from that prime instead of reading the ledgers", primes, workflowServeMaxIdleSleep)
	}
}

// After a cycle processes a control bead, the drain lists again. That listing
// must read the ledger the cycle just wrote. Answered from the snapshot primed
// before the write, it offers the bead it just closed again; the dispatch of a
// closed bead is a no-op that counts as progress, so the drain kept offering it
// until the snapshot aged out.
func TestServeDrainListsAgainAfterItProcessesABead(t *testing.T) {
	cityDir, store := setUpControlReadyFileStoreCity(t)
	noBDOnPathForTest(t)
	dropControlReadySnapshotOnCleanup(t, cityDir)
	prevControl, prevPoll := controlDispatcherServe, workflowServeIdlePollInterval
	t.Cleanup(func() { controlDispatcherServe, workflowServeIdlePollInterval = prevControl, prevPoll })
	workflowServeIdlePollInterval = time.Millisecond

	agentCfg := config.Agent{Name: config.ControlDispatcherAgentName, Dir: "gascity"}
	ready, err := store.Create(beads.Bead{Assignee: agentCfg.QualifiedName(), Type: "task"})
	if err != nil {
		t.Fatalf("create ready control bead: %v", err)
	}
	var offered []string
	controlDispatcherServe = func(_, _ string, beadID string, _ io.Writer, _ io.Writer) error {
		offered = append(offered, beadID)
		if len(offered) > 1 {
			return fmt.Errorf("offered %s again after closing it", beadID)
		}
		return store.Close(beadID)
	}

	if _, err := drainWorkflowServeWork(agentCfg, cityDir, cityDir, workflowServeControlReadyQuery(agentCfg), nil, nil, io.Discard); err != nil {
		t.Fatalf("drainWorkflowServeWork = %v (offered %q), want one dispatch of %s and an idle exit", err, offered, ready.ID)
	}
	if len(offered) != 1 || offered[0] != ready.ID {
		t.Fatalf("offered = %q, want exactly [%s]", offered, ready.ID)
	}
}

// A bead event from the dispatcher's own ledger wakes the follow loop so the
// next drain finds what changed. Answered from a snapshot primed before the
// change, that drain finds nothing and the loop goes back to sleep with the
// new work undispatched.
func TestServeFollowListsAgainAfterAnEventWake(t *testing.T) {
	cityDir, store := setUpControlReadyFileStoreCity(t)
	noBDOnPathForTest(t)
	dropControlReadySnapshotOnCleanup(t, cityDir)
	// No sweep fires: the second drain happens only because the event woke the
	// loop.
	setServeFollowTimings(t, time.Hour, time.Hour, 0)
	prevList, prevControl, prevProvider := workflowServeList, controlDispatcherServe, workflowServeOpenEventsProvider
	t.Cleanup(func() {
		workflowServeList, controlDispatcherServe, workflowServeOpenEventsProvider = prevList, prevControl, prevProvider
	})
	ep := newTestProvider(t, t.TempDir())
	workflowServeOpenEventsProvider = func(io.Writer) (events.Provider, error) { return ep, nil }

	agentCfg := config.Agent{Name: config.ControlDispatcherAgentName, Dir: "gascity"}
	var created string
	listings := 0
	workflowServeList = func(cityPath, workQuery, dir string, env map[string]string) ([]hookBead, error) {
		queue, err := nextWorkflowServeBeads(cityPath, workQuery, dir, env)
		listings++
		if listings == 1 {
			// The first listing primed a snapshot of an empty queue. A worker
			// now creates a ready control bead, and the bus reports it.
			bead, createErr := store.Create(beads.Bead{Assignee: agentCfg.QualifiedName(), Type: "task"})
			if createErr != nil {
				return nil, createErr
			}
			created = bead.ID
			ep.Record(events.Event{Type: events.BeadCreated, Actor: "worker", Subject: bead.ID})
		}
		return queue, err
	}
	var dispatched []string
	controlDispatcherServe = func(_, _ string, beadID string, _ io.Writer, _ io.Writer) error {
		dispatched = append(dispatched, beadID)
		return errServeTestStop
	}

	done := make(chan error, 1)
	go func() {
		done <- runWorkflowServeFollow(agentCfg, cityDir, cityDir, workflowServeControlReadyQuery(agentCfg), nil, io.Discard)
	}()
	select {
	case err := <-done:
		if !errors.Is(err, errServeTestStop) {
			t.Fatalf("runWorkflowServeFollow = %v, want the test's stop", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatalf("after %d listings the bead %s the event reported was never dispatched: the drain the event woke answered from the snapshot primed before it", listings, created)
	}
	if len(dispatched) != 1 || dispatched[0] != created {
		t.Fatalf("dispatched = %q, want [%s]", dispatched, created)
	}
}
