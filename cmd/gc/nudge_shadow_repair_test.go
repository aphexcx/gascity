package main

import (
	"errors"
	"fmt"
	"slices"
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

// The records are read fifty and closed ten at a time, and a second look at them
// asks the store nothing.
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
	if most := count/nudgeRepairChunk + 1 + count/nudgeRepairBatch + 2; store.calls > most {
		t.Errorf("the drop made %d store calls for %d nudges, want at most %d", store.calls, count, most)
	}
	// On a busy machine the drop's own repair may not get to the end.
	sweeps := now
	sweep := func() {
		t.Helper()
		sweeps = sweeps.Add(2 * nudgeMaintenanceDebounceWindow)
		if err := runNudgeQueueMaintenanceSweep(cityPath, sweeps); err != nil {
			t.Fatal(err)
		}
	}
	for range 100 {
		if state, err := nudgequeue.LoadState(cityPath); err != nil || !nudgeShadowsOwed(&state) {
			break
		}
		sweep()
	}
	requireDeadNudgesSettled(t, cityPath, store, count)
	store.calls = 0
	sweep()
	if store.calls != 0 {
		t.Errorf("the next sweep made %d store calls, want none", store.calls)
	}
}

// slowStore needs time for each call, by a fake clock, and can refuse to close.
type slowStore struct {
	*queueUserStore
	clk           *clock.Fake
	read, perBead time.Duration
	refuse        bool
}

func (s slowStore) List(query beads.ListQuery) ([]beads.Bead, error) {
	s.clk.Advance(s.read)
	return s.queueUserStore.List(query)
}

func (s slowStore) SetMetadataBatch(id string, kvs map[string]string) error {
	s.clk.Advance(s.perBead)
	if s.refuse {
		s.calls++
		return errors.New("the store does not answer")
	}
	return s.queueUserStore.SetMetadataBatch(id, kvs)
}

func (s slowStore) CloseAll(ids []string, metadata map[string]string) (int, error) {
	s.clk.Advance(time.Duration(len(ids)) * s.perBead)
	if s.refuse {
		s.calls++
		return 0, errors.New("the store does not answer")
	}
	return s.queueUserStore.CloseAll(ids, metadata)
}

func (s slowStore) front() *nudgequeue.Store { return nudgeFrontDoor(beads.NudgesStore{Store: s}) }

// A read that takes longer than a repair may take must not be all that every
// repair does: the records would stay open for as long as the store is slow.
func TestRepairGetsOnWithAStoreThatReadsSlowly(t *testing.T) {
	const count = 120
	cityPath, store := deadNudgeCity(t, count)
	now := time.Now()
	clk := &clock.Fake{Time: now}
	slow := slowStore{queueUserStore: store, clk: clk, read: 3 * time.Second}
	for pass := 1; ; pass++ {
		if err := repairNudgeShadows(cityPath, slow.front, now, clk); err != nil {
			t.Fatal(err)
		}
		state, err := nudgequeue.LoadState(cityPath)
		if err != nil {
			t.Fatal(err)
		}
		if !nudgeShadowsOwed(&state) {
			break
		}
		if pass == 3 {
			t.Fatal("records are still owed after three repairs of 120 dead nudges")
		}
	}
	requireDeadNudgesSettled(t, cityPath, store, count)
}

// The caller, an enqueue or the controller's loop, waits for a repair. A store
// that needs its time for each bead must not hold it until the last dead nudge.
func TestRepairStopsWhenItsTimeIsUp(t *testing.T) {
	const count = 1111
	for _, refuse := range []bool{false, true} {
		t.Run(fmt.Sprintf("refuses %v", refuse), func(t *testing.T) {
			cityPath, store := deadNudgeCity(t, count)
			now := time.Now()
			clk := &clock.Fake{Time: now}
			slow := slowStore{queueUserStore: store, clk: clk, perBead: 100 * time.Millisecond, refuse: refuse}
			err := repairNudgeShadows(cityPath, slow.front, now, clk)
			if (err != nil) != refuse {
				t.Errorf("err = %v, want one only from a store that refuses", err)
			}
			// The batch under way is finished, and one bead is tried by itself.
			if took, most := clk.Now().Sub(now), nudgeEnqueueMaintenanceBudget+(nudgeRepairBatch+1)*slow.perBead; took > most {
				t.Errorf("the repair took %s, want at most %s", took, most)
			}
			state, err := nudgequeue.LoadState(cityPath)
			if err != nil || !nudgeShadowsOwed(&state) {
				t.Errorf("nothing is owed any more (%v)", err)
			}
		})
	}
}

// poisonStore cannot close some records, and needs longer to say so than a repair
// may take.
type poisonStore struct {
	*queueUserStore
	clk     *clock.Fake
	beadIDs []string
}

func (s poisonStore) SetMetadataBatch(id string, kvs map[string]string) error {
	if slices.Contains(s.beadIDs, id) {
		s.clk.Advance(time.Minute)
		return errors.New("this record cannot be closed")
	}
	return s.queueUserStore.SetMetadataBatch(id, kvs)
}

func (s poisonStore) CloseAll(ids []string, metadata map[string]string) (int, error) {
	if slices.ContainsFunc(ids, func(id string) bool { return slices.Contains(s.beadIDs, id) }) {
		s.clk.Advance(time.Minute)
		return 0, errors.New("a record of these cannot be closed")
	}
	return s.queueUserStore.CloseAll(ids, metadata)
}

// Records that cannot be closed do not take every repair's time from the others,
// also when each batch has one.
func TestRepairGetsPastRecordsThatCannotBeClosed(t *testing.T) {
	const count = 8
	cityPath, store := deadNudgeCity(t, count)
	now := time.Now()
	clk := &clock.Fake{Time: now}
	state, err := nudgequeue.LoadState(cityPath)
	if err != nil {
		t.Fatal(err)
	}
	poison := poisonStore{queueUserStore: store, clk: clk, beadIDs: []string{state.Dead[0].BeadID, state.Dead[1].BeadID}}
	// Two groups, for the dead of one minute are closed together.
	if err := nudgequeue.WithState(cityPath, func(state *nudgequeue.State) error {
		for i := range state.Dead {
			if i%2 == 1 {
				state.Dead[i].DeadAt = state.Dead[i].DeadAt.Add(-time.Minute)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	front := func() *nudgequeue.Store { return nudgeFrontDoor(beads.NudgesStore{Store: poison}) }
	owed := func() (owed int) {
		state, err := nudgequeue.LoadState(cityPath)
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range state.Dead {
			if owesShadowRepair(item) {
				owed++
			}
		}
		return owed
	}
	// The start is drawn by lot. That 400 draws all fall on the two bad records has
	// no chance worth naming.
	for range 400 {
		if owed() == len(poison.beadIDs) {
			return
		}
		_ = repairNudgeShadows(cityPath, front, now, clk)
	}
	t.Errorf("%d records are still owed, want only the %d that cannot be closed", owed(), len(poison.beadIDs))
}

// deafStore needs a command's whole limit for each call, and then fails.
type deafStore struct {
	*queueUserStore
	clk *clock.Fake
}

func (s deafStore) List(beads.ListQuery) ([]beads.Bead, error) {
	s.calls++
	s.clk.Advance(2 * time.Minute)
	return nil, errors.New("the store does not answer")
}

// A store that does not answer is asked once, not again for the tombstones.
func TestRepairAsksADeafStoreOnce(t *testing.T) {
	cityPath, store := deadNudgeCity(t, 120)
	now := time.Now()
	if err := nudgequeue.WithState(cityPath, func(state *nudgequeue.State) error {
		state.Tombstones = append(state.Tombstones, nudgequeue.Tombstone{ID: "nudge-gone", BeadID: "gone", DeletedAt: now, RepairPending: true})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	clk := &clock.Fake{Time: now}
	front := func() *nudgequeue.Store {
		return nudgeFrontDoor(beads.NudgesStore{Store: deafStore{queueUserStore: store, clk: clk}})
	}
	if err := repairNudgeShadows(cityPath, front, now, clk); err == nil {
		t.Error("the failure is not reported")
	}
	if store.calls != 1 {
		t.Errorf("%d store calls, want one", store.calls)
	}
}

// noReadByIDStore cannot answer a read by ids, and says so at once.
type noReadByIDStore struct{ *queueUserStore }

func (s noReadByIDStore) List(query beads.ListQuery) ([]beads.Bead, error) {
	if len(query.IDs) > 0 {
		return nil, errors.New("the one row asked for cannot be decoded")
	}
	return s.queueUserStore.List(query)
}

// A dead letter whose record cannot be read keeps no tombstone waiting.
func TestRepairComesToTheTombstonesAfterAReadThatFails(t *testing.T) {
	cityPath, store := deadNudgeCity(t, 2)
	now := time.Now()
	if err := nudgequeue.WithState(cityPath, func(state *nudgequeue.State) error {
		dead := state.Dead[1]
		state.Dead = state.Dead[:1]
		state.Tombstones = []nudgequeue.Tombstone{{
			ID: dead.ID, BeadID: dead.BeadID, TerminalState: "expired", TerminalReason: "expired",
			TerminalAt: now, DeletedAt: now, RepairPending: true,
		}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	front := func() *nudgequeue.Store {
		return nudgeFrontDoor(beads.NudgesStore{Store: noReadByIDStore{store}})
	}
	if err := repairNudgeShadows(cityPath, front, now, &clock.Fake{Time: now}); err == nil {
		t.Error("the failure is not reported")
	}
	state, err := nudgequeue.LoadState(cityPath)
	if err != nil || len(state.Tombstones) != 1 || state.Tombstones[0].RepairPending {
		t.Errorf("tombstones %+v (%v), want the one repaired", state.Tombstones, err)
	}
}

// A wait learns from the record that its nudge is dead. An old queue entry names
// no bead, so the record is found by the nudge's own id.
func TestADeadWaitNudgeWithoutABeadIDEndsItsRecord(t *testing.T) {
	for name, kill := range map[string]func(cityPath string, store beads.NudgesStore, id string) error{
		"dropped": func(cityPath string, store beads.NudgesStore, id string) error {
			return recordQueuedNudgeFailureWithStore(cityPath, store, []string{id}, errNudgeManualDrop, time.Now())
		},
		"expired": func(cityPath string, _ beads.NudgesStore, _ string) error {
			return runNudgeQueueMaintenanceSweep(cityPath, time.Now().Add(2*defaultQueuedNudgeTTL))
		},
	} {
		t.Run(name, func(t *testing.T) {
			cityPath, store := deadNudgeCity(t, 0)
			item := newQueuedNudgeWithOptions("worker", "the wait is over", "wait", time.Now(), queuedNudgeOptions{ID: "wait-1"})
			beadID, _, err := ensureQueuedNudgeBead(beads.NudgesStore{Store: store}, item)
			if err != nil {
				t.Fatal(err)
			}
			if err := nudgequeue.WithState(cityPath, func(state *nudgequeue.State) error {
				state.Pending = []queuedNudge{item}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := kill(cityPath, beads.NudgesStore{Store: store}, item.ID); err != nil {
				t.Fatal(err)
			}
			b, err := store.Get(beadID)
			if err != nil || b.Status != "closed" || !nudgequeue.IsTerminalState(b.Metadata["state"]) {
				t.Errorf("record: status %q, state %q (%v); want it closed with the nudge's end", b.Status, b.Metadata["state"], err)
			}
		})
	}
}

// A drain of a session on hold only says that there is nothing, without the wait
// for others' records.
func TestAHeldSessionsDrainRepairsNothing(t *testing.T) {
	cityPath, store := deadNudgeCity(t, 1)
	now := time.Now()
	if err := nudgequeue.SetSessionHold(cityPath, "gc-held", "offline", now); err != nil {
		t.Fatal(err)
	}
	target := nudgeTarget{cityPath: cityPath, agent: config.Agent{Name: "worker"}, sessionID: "gc-held"}
	if items, err := claimFreshQueuedNudgesForTarget(cityPath, target, now); err != nil || len(items) != 0 {
		t.Fatalf("claimed %d nudges, %v; want none for a session on hold", len(items), err)
	}
	if store.calls != 0 {
		t.Errorf("%d store calls, want none", store.calls)
	}
}

// One record that cannot be read keeps no other one open.
func TestRepairPassesOverARecordItCannotRead(t *testing.T) {
	cityPath, store := deadNudgeCity(t, 3)
	partial := partialReadStore{queueUserStore: store}
	now := time.Now()
	front := func() *nudgequeue.Store { return nudgeFrontDoor(beads.NudgesStore{Store: partial}) }
	if err := repairNudgeShadows(cityPath, front, now, clock.Real{}); err != nil {
		t.Fatal(err)
	}
	state, err := nudgequeue.LoadState(cityPath)
	if err != nil {
		t.Fatal(err)
	}
	for i, item := range state.Dead {
		if want := item.ID != "nudge-dead-0"; item.ShadowSettled != want {
			t.Errorf("dead letter %d (%s) settled = %v, want %v", i, item.ID, item.ShadowSettled, want)
		}
	}
}

// partialReadStore cannot decode the record of nudge-dead-0.
type partialReadStore struct{ *queueUserStore }

func (s partialReadStore) List(query beads.ListQuery) ([]beads.Bead, error) {
	rows, err := s.queueUserStore.List(query)
	if err != nil {
		return rows, err
	}
	readable := slices.DeleteFunc(rows, func(b beads.Bead) bool { return b.Metadata["nudge_id"] == "nudge-dead-0" })
	if len(readable) == len(rows) {
		return rows, nil
	}
	return readable, &beads.PartialResultError{Op: "list", Err: errors.New("one row cannot be decoded")}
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
