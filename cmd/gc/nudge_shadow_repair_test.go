package main

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/nudgequeue"
)

// queueUserStore is a store that uses the nudge queue during each of its calls,
// as another gc process does while this one waits for the store.
type queueUserStore struct {
	*beads.MemStore
	use   func(call string)
	calls int
}

func (s *queueUserStore) called(call string) {
	s.calls++
	s.use(call)
}

func (s *queueUserStore) List(query beads.ListQuery) ([]beads.Bead, error) {
	s.called("List")
	return s.MemStore.List(query)
}

func (s *queueUserStore) SetMetadataBatch(id string, kvs map[string]string) error {
	s.called("SetMetadataBatch")
	return s.MemStore.SetMetadataBatch(id, kvs)
}

func (s *queueUserStore) Close(id string) error {
	s.called("Close")
	return s.MemStore.Close(id)
}

func (s *queueUserStore) CloseAll(ids []string, metadata map[string]string) (int, error) {
	s.called("CloseAll")
	return s.MemStore.CloseAll(ids, metadata)
}

// deadNudgeCity is a queue with count dead letters whose shadow beads are still
// open, and one nudge waiting for a worker.
func deadNudgeCity(t *testing.T, count int) (string, *queueUserStore) {
	t.Helper()
	clearGCEnv(t)
	cityPath := t.TempDir()
	store := &queueUserStore{MemStore: beads.NewMemStore(), use: func(string) {}}
	previous := openOwnedNudgeBeadStore
	openOwnedNudgeBeadStore = func(string) (beads.NudgesStore, beads.Store) { return beads.NudgesStore{Store: store}, nil }
	t.Cleanup(func() { openOwnedNudgeBeadStore = previous })
	now := time.Now()
	if err := nudgequeue.WithState(cityPath, func(state *nudgequeue.State) error {
		for i := range count {
			item := newQueuedNudgeWithOptions("other", "too late", "session", now.Add(-time.Hour), queuedNudgeOptions{ID: fmt.Sprintf("nudge-dead-%d", i)})
			id, _, err := ensureQueuedNudgeBead(beads.NudgesStore{Store: store.MemStore}, item)
			if err != nil {
				return err
			}
			item.BeadID, item.LastError, item.DeadAt = id, "expired", now.Add(-time.Minute)
			state.Dead = append(state.Dead, item)
		}
		state.Pending = append(state.Pending, newQueuedNudge("worker", "hello", now.Add(-time.Minute)))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return cityPath, store
}

func requireDeadNudgesSettled(t *testing.T, cityPath string, store *queueUserStore, count int) {
	t.Helper()
	state, err := nudgequeue.LoadState(cityPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Dead) < count || nudgeShadowsOwed(&state) {
		t.Errorf("%d dead letters, records still owed: %v; want all %d kept and settled", len(state.Dead), nudgeShadowsOwed(&state), count)
	}
	for _, item := range state.Dead {
		if b, err := store.Get(item.BeadID); err != nil || b.Status != "closed" || b.Metadata["state"] == "queued" {
			t.Errorf("the record of %s: status %q, state %q (%v); want it closed", item.ID, b.Status, b.Metadata["state"], err)
		}
	}
}

// Whoever closes the records of dead nudges, others can use the queue meanwhile.
// On 2026-12-26 the records of 1,111 dropped nudges were read with the queue
// locked. That took nineteen minutes, and wakes were lost.
func TestDeadNudgesAreRepairedWithTheQueueFree(t *testing.T) {
	now := time.Now()
	for name, run := range map[string]func(cityPath string) error{
		"the supervisor's sweep": func(cityPath string) error { return runNudgeQueueMaintenanceSweep(cityPath, now) },
		"a poller with nothing to deliver": func(cityPath string) error {
			_, err := claimDueQueuedNudgesMatching(cityPath, now, func(queuedNudge) bool { return false })
			return err
		},
		"an enqueue": func(cityPath string) error {
			return enqueueQueuedNudge(cityPath, newQueuedNudge("worker", "again", now))
		},
		"a release":          func(cityPath string) error { return releaseQueuedNudgeClaims(cityPath, []string{"nudge-none"}) },
		"an acknowledgement": func(cityPath string) error { return ackQueuedNudges(cityPath, []string{"nudge-none"}) },
		"a failure": func(cityPath string) error {
			return recordQueuedNudgeFailure(cityPath, []string{"nudge-none"}, errNudgeSessionFenceMismatch, now)
		},
		"gc nudge status": func(cityPath string) error {
			target := nudgeTarget{cityPath: cityPath, agent: config.Agent{Name: "worker"}}
			_, _, _, err := listQueuedNudgesForTarget(cityPath, target, now)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			cityPath, store := deadNudgeCity(t, 3)
			store.use = func(call string) {
				if err := nudgequeue.WithStateWait(cityPath, 100*time.Millisecond, func(*nudgequeue.State) error { return nil }); err != nil {
					t.Errorf("the queue cannot be used during %s: %v", call, err)
				}
			}
			if err := run(cityPath); err != nil {
				t.Fatal(err)
			}
			requireDeadNudgesSettled(t, cityPath, store, 3)
		})
	}
}

// The records are read together and closed together, however many there are, and
// a second look at them asks the store nothing.
func TestManyDeadNudgesTakeFewStoreCalls(t *testing.T) {
	const count = 1111
	now := time.Now()
	cityPath, store := deadNudgeCity(t, 0)
	var ids []string
	if err := nudgequeue.WithState(cityPath, func(state *nudgequeue.State) error {
		for i := range count {
			item := newQueuedNudgeWithOptions("worker", "a mail waits", "session", now.Add(-time.Hour), queuedNudgeOptions{ID: fmt.Sprintf("nudge-%d", i)})
			id, err := store.Create(beads.Bead{Title: item.ID, Type: nudgeBeadType, Labels: []string{nudgeBeadLabel}, Metadata: map[string]string{"nudge_id": item.ID, "state": "queued"}})
			if err != nil {
				return err
			}
			item.BeadID = id.ID
			state.Pending = append(state.Pending, item)
			ids = append(ids, item.ID)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	dropped, err := recordQueuedNudgeFailureDetailed(cityPath, beads.NudgesStore{Store: store}, ids, errNudgeManualDrop, now)
	if err != nil || len(dropped) != count {
		t.Fatalf("dropped %d, %v; want %d", len(dropped), err, count)
	}
	if store.calls > 2 {
		t.Errorf("the drop made %d store calls, want one read and one close", store.calls)
	}
	requireDeadNudgesSettled(t, cityPath, store, count)
	store.calls = 0
	if err := runNudgeQueueMaintenanceSweep(cityPath, now); err != nil {
		t.Fatal(err)
	}
	if store.calls != 0 {
		t.Errorf("the next sweep made %d store calls, want none", store.calls)
	}
}

// refusingStore takes no batch, and a minute passes with each call.
type refusingStore struct {
	*queueUserStore
	clk *clock.Fake
}

func (s refusingStore) CloseAll([]string, map[string]string) (int, error) {
	s.clk.Advance(time.Minute)
	s.calls++
	return 0, errors.New("the store does not answer")
}

// A store that fails is asked no longer than a repair may take, however many
// nudges are dead: the supervisor hands out no nudge meanwhile.
func TestRepairGivesUpOnAStoreThatFails(t *testing.T) {
	cityPath, store := deadNudgeCity(t, 50)
	now := time.Now()
	clk := &clock.Fake{Time: now}
	failing := refusingStore{queueUserStore: store, clk: clk}
	front := func() *nudgequeue.Store { return nudgeFrontDoor(beads.NudgesStore{Store: failing}) }
	if err := repairNudgeShadows(cityPath, front, now, clk); err == nil {
		t.Error("the failure is not reported")
	}
	if store.calls != 2 {
		t.Errorf("%d store calls, want the read and the one batch that failed", store.calls)
	}
	if state, err := nudgequeue.LoadState(cityPath); err != nil || !nudgeShadowsOwed(&state) {
		t.Errorf("the records are not owed any more (%v)", err)
	}
}

// Every poller and every enqueue comes by the dead letters. One of them does the
// work.
func TestOneProcessRepairsDeadNudgesAtATime(t *testing.T) {
	cityPath, store := deadNudgeCity(t, 2)
	release, mine, err := tryNudgeRepairLock(cityPath)
	if err != nil || !mine {
		t.Fatalf("the repair lock: %v, %v; want it", mine, err)
	}
	if err := runNudgeQueueMaintenanceSweep(cityPath, time.Now()); err != nil {
		t.Fatal(err)
	}
	if store.calls != 0 {
		t.Errorf("%d store calls while another process repairs, want none", store.calls)
	}
	release()
	if err := runNudgeQueueMaintenanceSweep(cityPath, time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	requireDeadNudgesSettled(t, cityPath, store, 2)
}

// What the queue gains while the store is at work is kept.
func TestRepairKeepsWhatTheQueueGainsMeanwhile(t *testing.T) {
	cityPath, store := deadNudgeCity(t, 1)
	now := time.Now()
	if err := nudgequeue.WithState(cityPath, func(state *nudgequeue.State) error {
		dead := state.Dead[0]
		state.Dead = nil
		state.Tombstones = []nudgequeue.Tombstone{{
			ID: dead.ID, BeadID: dead.BeadID, TerminalState: "expired", TerminalReason: "expired",
			TerminalAt: now, DeletedAt: now, RepairPending: true,
		}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	added := false
	store.use = func(string) {
		if added {
			return
		}
		added = true
		if err := nudgequeue.WithState(cityPath, func(state *nudgequeue.State) error {
			state.Tombstones = append(state.Tombstones, nudgequeue.Tombstone{ID: "nudge-later", BeadID: "gone", DeletedAt: now, RepairPending: true})
			state.Pending = append(state.Pending, newQueuedNudge("worker", "later", now))
			return nil
		}); err != nil {
			t.Error(err)
		}
	}
	front := func() *nudgequeue.Store { return nudgeFrontDoor(beads.NudgesStore{Store: store}) }
	if err := repairNudgeShadows(cityPath, front, now, clock.Real{}); err != nil {
		t.Fatal(err)
	}
	state, err := nudgequeue.LoadState(cityPath)
	if err != nil {
		t.Fatal(err)
	}
	first, _ := state.Tombstone("nudge-dead-0")
	later, kept := state.Tombstone("nudge-later")
	if first.RepairPending || first.RepairedAt.IsZero() {
		t.Errorf("tombstone %+v, want it repaired", first)
	}
	if !kept || !later.RepairPending || len(state.Pending) != 2 {
		t.Errorf("the later tombstone %+v (kept %v), %d nudges waiting; want it owed and both nudges there", later, kept, len(state.Pending))
	}
}
