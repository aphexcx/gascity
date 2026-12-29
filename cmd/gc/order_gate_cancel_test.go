package main

import (
	"context"
	"errors"
	"io"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/orders"
)

// Models a List queued behind a holder of the native store's list gate.
type queuedOrderListStore struct {
	beads.Store
	release      chan struct{}
	exited       atomic.Bool
	backingCalls atomic.Int32
}

func (s *queuedOrderListStore) List(q beads.ListQuery) ([]beads.Bead, error) {
	return s.ListWithQueueContext(context.Background(), q)
}

func (s *queuedOrderListStore) ListWithQueueContext(ctx context.Context, _ beads.ListQuery) ([]beads.Bead, error) {
	defer s.exited.Store(true)
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.release:
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		s.backingCalls.Add(1)
		return nil, nil
	}
}

func TestOrderGateTimeoutCancelsQueuedDescendantList(t *testing.T) {
	for name, wrap := range retentionProductionWrappers() {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				store := &queuedOrderListStore{Store: beads.NewMemStore(), release: make(chan struct{})}
				idx := newOrderDispatchTrackingIndex(io.Discard, nil)
				idx.entries["scope"] = map[string]orderTrackingSummary{"sample": {openRoots: []beads.Bead{{ID: "root", Type: "molecule", Status: "open"}}}}
				m := &memoryOrderDispatcher{stderr: io.Discard}
				cand := &orderDispatchCandidate{order: orders.Order{Name: "sample"}, scoped: "sample", gateStores: []beads.Store{wrap(store)}, gateStoreKeys: []string{"scope"}}
				if !m.openWorkGateShut(context.Background(), cand, idx, time.Now()) {
					t.Error("non-idempotent order must stay blocked on timeout")
				}
				synctest.Wait()
				if !store.exited.Load() {
					t.Error("timed-out order leaves its list queued on the shared handle")
				}
				close(store.release)
				synctest.Wait()
				if got := store.backingCalls.Load(); got != 0 {
					t.Errorf("abandoned gate performed %d backing reads after its timeout", got)
				}
			})
		})
	}
}

func TestOrderGateCancellationDoesNotPoisonTrackingIndex(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &queuedOrderListStore{Store: beads.NewMemStore(), release: make(chan struct{})}
		idx := newOrderDispatchTrackingIndex(io.Discard, nil)
		stores := []beads.Store{store}
		keys := []string{"scope"}
		_, err := gateOpenWorkContextBounded(context.Background(), orderGateTimeout, "first", func(ctx context.Context) (bool, error) {
			return idx.hasOpenTracking(orderGateStoresWithContext(ctx, stores), keys, "first")
		})
		if err == nil {
			t.Fatal("blocked first read must time out")
		}
		synctest.Wait()
		close(store.release)
		if has, err := idx.hasOpenTracking(stores, keys, "next"); err != nil || has {
			t.Fatalf("later order inherited an expired caller's index failure: has=%v err=%v", has, err)
		}
		if store.backingCalls.Load() != 1 {
			t.Errorf("later order did not get a fresh backing read: %d", store.backingCalls.Load())
		}
	})
}

// orderTickTest runs body on virtual time, with a city folder of its own. A gate
// leaves a read behind when it times out; the bubble ends after the last one.
func orderTickTest(t *testing.T, body func(t *testing.T, cityPath string)) {
	t.Helper()
	cityPath := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		t.Cleanup(func() { <-time.After(time.Hour) })
		body(t, cityPath)
	})
}

// rowCostStore answers a list in the time its rows cost, as a store that reads
// and decodes every matching row does.
type rowCostStore struct {
	beads.Store
	perRow time.Duration
	mu     sync.Mutex
	lists  int
}

func (s *rowCostStore) List(q beads.ListQuery) ([]beads.Bead, error) {
	rows, err := s.Store.List(q)
	countAndDelayGateQuery(&s.mu, &s.lists, time.Duration(len(rows))*s.perRow)
	return rows, err
}

// A large store used to cost the order at the front of the rotation its turn:
// the gate listed every open row, of which the orders own a handful, and that
// one list outlasted the gate.
func TestOrderAtTheFrontFiresWhenListingEveryOpenRowOutlastsTheGate(t *testing.T) {
	orderTickTest(t, func(t *testing.T, cityPath string) {
		mem := beads.NewMemStore()
		for range 100 {
			if _, err := mem.Create(beads.Bead{Title: "unread mail", Type: "message"}); err != nil {
				t.Fatal(err)
			}
		}
		store := &rowCostStore{Store: mem, perRow: 280 * time.Millisecond}
		ad := buildOrderDispatcherFromListExec([]orders.Order{
			{Name: "front", Trigger: "cooldown", Interval: "3m", Exec: "true"},
		}, store, nil, successfulExec, nil)

		ad.dispatch(context.Background(), cityPath, time.Now())
		ad.drain(context.Background())

		if got := len(trackingBeads(t, mem, "order-run:front")); got != 1 {
			t.Fatalf("the due order at the front ran %d time(s) in the tick, want 1", got)
		}
	})
}

// The index read is the tick's own cost. An answer that comes later than one
// order's gate would wait still serves every order of the tick, from one read.
func TestOrderIndexReadDoesNotSpendTheGateOfTheOrdersAtTheFront(t *testing.T) {
	orderTickTest(t, func(t *testing.T, cityPath string) {
		store := &bothGatesCallCountStore{Store: beads.NewMemStore(), delay: orderGateTimeout + 4*time.Second}
		names := []string{"first", "second", "third"}
		var aa []orders.Order
		for _, name := range names {
			aa = append(aa, orders.Order{Name: name, Trigger: "cooldown", Interval: "3m", Exec: "true"})
		}
		ad := buildOrderDispatcherFromListExec(aa, store, nil, successfulExec, nil)

		ad.dispatch(context.Background(), cityPath, time.Now())
		ad.drain(context.Background())

		for _, name := range names {
			if got := len(trackingBeads(t, store.Store, "order-run:"+name)); got != 1 {
				t.Errorf("order %q ran %d time(s) in the tick, want 1", name, got)
			}
		}
		if got := store.gateCalls(); got != 1 {
			t.Errorf("the tick read the index %d time(s), want 1 for its one store", got)
		}
	})
}

// A store that does not answer costs the tick its limit once. The orders that
// need it are skipped, an idempotent one dispatches anyway, and none of them
// waits for the store again.
func TestOrderIndexReadThatRunsOutOfTimeIsPaidOnce(t *testing.T) {
	orderTickTest(t, func(t *testing.T, cityPath string) {
		store := &bothGatesCallCountStore{Store: beads.NewMemStore(), delay: 10 * time.Minute}
		ad := buildOrderDispatcherFromListExec([]orders.Order{
			{Name: "first", Trigger: "cooldown", Interval: "3m", Exec: "true"},
			{Name: "second", Trigger: "cooldown", Interval: "3m", Exec: "true"},
			{Name: "idempotent", Trigger: "cooldown", Interval: "3m", Exec: "true", Idempotent: true},
			{Name: "ungated", Trigger: "cooldown", Interval: "3m", Exec: "true", NoWorkGate: true},
		}, store, nil, successfulExec, nil)

		start := time.Now()
		ad.dispatch(context.Background(), cityPath, start)
		took := time.Since(start)
		ad.drain(context.Background())

		if took != orderIndexReadTimeout {
			t.Errorf("the tick took %s, want one index limit of %s", took, orderIndexReadTimeout)
		}
		for name, want := range map[string]int{"first": 0, "second": 0, "idempotent": 1, "ungated": 1} {
			if got := len(trackingBeads(t, store.Store, "order-run:"+name)); got != want {
				t.Errorf("order %q ran %d time(s), want %d", name, got, want)
			}
		}
		if got := store.gateCalls(); got != 1 {
			t.Errorf("the store was asked %d time(s), want 1", got)
		}
	})
}

// One slow store costs the orders of the other stores its limit and no more,
// and an answer that comes after the limit still serves the orders that ask
// later in the tick.
func TestOrderIndexReadsRunSideBySideAndCountWhenLate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mem := beads.NewMemStore()
		if _, err := orders.NewStore(beads.OrdersStore{Store: mem}).CreateRun("sample", orders.RunOpts{}); err != nil {
			t.Fatal(err)
		}
		const late = 5 * time.Second
		slow := &bothGatesCallCountStore{Store: mem, delay: orderIndexReadTimeout + late}
		idx := newOrderDispatchTrackingIndex(io.Discard, []orders.Order{{Name: "sample"}})

		start := time.Now()
		idx.readStores(context.Background(), []orderIndexStore{
			{store: slow, key: "slow"}, {store: slow, key: "slow too"}, {store: mem, key: "quick"},
		})
		if took := time.Since(start); took != orderIndexReadTimeout {
			t.Errorf("two slow stores took %s, want %s", took, orderIndexReadTimeout)
		}
		if open, err := idx.hasOpenTracking([]beads.Store{mem}, []string{"quick"}, "sample"); err != nil || !open {
			t.Errorf("the quick store answers open=%v err=%v, want the open run", open, err)
		}
		if _, err := idx.hasOpenTracking([]beads.Store{slow}, []string{"slow"}, "sample"); !isGateContentionTimeout(err) {
			t.Errorf("the slow store answers err=%v, want a gate time-out", err)
		}
		<-time.After(late)
		synctest.Wait()
		if open, err := idx.hasOpenTracking([]beads.Store{slow}, []string{"slow"}, "sample"); err != nil || !open {
			t.Errorf("after its late answer the slow store says open=%v err=%v, want the open run", open, err)
		}
		if got := slow.gateCalls(); got != 2 {
			t.Errorf("the slow stores were read %d time(s), want 2, once each", got)
		}
	})
}

// A bd-backed store answers the index with one bd program that filters by label.
// Other reads of both tiers take two, one of which lists every open ephemeral row.
func TestOrderIndexAsksABdStoreOnce(t *testing.T) {
	var calls []string
	store := beads.NewBdStore(t.TempDir(), func(_, _ string, args ...string) ([]byte, error) {
		calls = append(calls, strings.Join(args, " "))
		return []byte(`[{"id":"gc-1","title":"run","status":"open","issue_type":"task","labels":["order-run:sample","order-tracking"]}]`), nil
	})
	idx := newOrderDispatchTrackingIndex(io.Discard, []orders.Order{{Name: "sample"}})

	open, err := idx.hasOpenTracking([]beads.Store{store}, []string{"store"}, "sample")
	if err != nil || !open {
		t.Errorf("the index says open=%v err=%v, want the open run", open, err)
	}
	if len(calls) != 1 || !strings.Contains(calls[0], "label=order-tracking OR label=order-run:sample") {
		t.Errorf("bd was called with %q, want one read by label", calls)
	}
}

// A run that somebody put into a status of their own, or pinned, is unfinished
// work like any other that is not closed. bd list leaves such rows out unless it
// is told otherwise.
func TestOrderIsNotDispatchedAgainWhileItsRunIsParked(t *testing.T) {
	for _, status := range []string{"open", "parked", "pinned", "closed"} {
		for plane, ephemeral := range map[string]bool{"issues": false, "wisps": true} {
			t.Run(status+"/"+plane, func(t *testing.T) {
				orderTickTest(t, func(t *testing.T, cityPath string) {
					bd := &bdStandIn{}
					bd.add(beads.Bead{
						ID: "gc-root", Title: "run", Type: "task", Status: status, Ephemeral: ephemeral,
						Labels:   []string{orders.RunLabel("sample")},
						Metadata: map[string]string{beadmeta.KindMetadataKey: beadmeta.KindWisp},
					})
					var newRuns atomic.Int32
					store := beads.NewBdStore(cityPath, func(dir, name string, args ...string) ([]byte, error) {
						if args[0] == "create" {
							newRuns.Add(1)
						}
						return bd.run(dir, name, args...)
					})
					m := newOneDispatchPerTick(store, nil, "sample")
					tickOrders(t, m, cityPath, time.Second)

					want := int32(0)
					if status == "closed" {
						want = 1
					}
					if got := newRuns.Load(); got != want {
						t.Errorf("with its last run %s, the order was dispatched %d time(s), want %d; bd was asked:\n%s", status, got, want, strings.Join(bd.listings, "\n"))
					}
				})
			})
		}
	}
}

// A read that ran out of its time and then fails is still a read that ran out
// of its time: no order asks the store again on its own.
func TestOrderIndexReadThatFailsLateStaysTimedOut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const late = 5 * time.Second
		store := &bothGatesCallCountStore{
			Store: &gateErrorStore{Store: beads.NewMemStore(), err: errors.New("connection refused")},
			delay: orderIndexReadTimeout + late,
		}
		idx := newOrderDispatchTrackingIndex(io.Discard, []orders.Order{{Name: "sample"}})
		idx.readStores(context.Background(), []orderIndexStore{{store: store, key: "store"}})
		<-time.After(late)
		synctest.Wait()

		_, err := idx.hasOpenWork([]beads.Store{store}, []string{"store"}, "sample", nil, func(beads.Store, string) (bool, error) {
			t.Error("the gate asks the store again for one order")
			return false, nil
		})
		if !isGateContentionTimeout(err) {
			t.Errorf("the gate answers err=%v, want a time-out", err)
		}
	})
}

// The index asks for the rows of the tick's orders alone. For each of those
// orders it must say what a read of every open row says, whichever tier the
// rows are in and whether the store filters by label itself or in Go.
func TestOrderIndexOfTheOrdersRowsEqualsTheIndexOfEveryOpenRow(t *testing.T) {
	tick := []orders.Order{
		{Name: "open-run"},
		{Name: "open-run", Rig: "rig-a"},
		{Name: "moving-run"},
		{Name: "workflow"},
		{Name: "moving-workflow"},
		{Name: "closed-run"},
		{Name: "idle"},
	}
	run := func(scoped string) []string { return []string{orders.RunLabel(scoped), labelOrderTracking} }
	workflow := map[string]string{beadmeta.KindMetadataKey: beadmeta.KindWorkflow}
	rows := []struct {
		bead   beads.Bead
		status string
	}{
		{bead: beads.Bead{Title: "run", Labels: run("open-run")}},
		{bead: beads.Bead{Title: "rig run", Labels: run("open-run:rig:rig-a")}},
		{bead: beads.Bead{Title: "run in progress", Labels: run("moving-run")}, status: "in_progress"},
		{bead: beads.Bead{Title: "root", Metadata: workflow, Labels: []string{orders.RunLabel("workflow")}}},
		{bead: beads.Bead{Title: "root in progress", Metadata: workflow, Labels: []string{orders.RunLabel("moving-workflow")}}, status: "in_progress"},
		{bead: beads.Bead{Title: "finished run", Labels: run("closed-run")}, status: "closed"},
		{bead: beads.Bead{Title: "run of an order outside the tick", Labels: []string{orders.RunLabel("elsewhere")}}},
		{bead: beads.Bead{Title: "unread mail", Type: "message"}},
		{bead: beads.Bead{Title: "work", Labels: []string{"order:open-run", "order-run"}}},
	}
	const rowsOfTheTick = 5

	for name, open := range map[string]func(*testing.T) beads.Store{
		"store that picks in Go": func(*testing.T) beads.Store { return beads.NewMemStore() },
		"store that filters":     newClaimRouteClassStore,
	} {
		for tier, ephemeral := range map[string]bool{"issues": false, "wisps": true} {
			t.Run(name+"/"+tier, func(t *testing.T) {
				store := open(t)
				for _, row := range rows {
					row.bead.Ephemeral = ephemeral
					created, err := store.Create(row.bead)
					if err != nil {
						t.Fatal(err)
					}
					if row.status != "" {
						if err := store.Update(created.ID, beads.UpdateOpts{Status: &row.status}); err != nil {
							t.Fatal(err)
						}
					}
				}
				live := beads.HandlesFor(store).Live
				every, err := live.List(beads.ListQuery{AllowScan: true, TierMode: beads.TierBoth})
				if err != nil {
					t.Fatal(err)
				}
				want := foldOrderRunBeads(every)
				if !want["open-run"].openTracking || !want["open-run:rig:rig-a"].openTracking ||
					want["moving-run"].openTracking || !want["moving-run"].openWorkTracking ||
					len(want["workflow"].openRoots) != 1 || len(want["moving-workflow"].openRoots) != 1 {
					t.Fatalf("the read of every open row does not show the seeded runs: %+v", want)
				}

				idx := newOrderDispatchTrackingIndex(io.Discard, tick)
				got, err := idx.entriesForStore(store, "store")
				if err != nil {
					t.Fatal(err)
				}
				for _, a := range tick {
					if scoped := a.ScopedName(); !reflect.DeepEqual(got[scoped], want[scoped]) {
						t.Errorf("order %q: the narrow read says %+v, the full read %+v", scoped, got[scoped], want[scoped])
					}
				}
				narrow, err := live.List(beads.ListQuery{LabelsAny: idx.labels, TierMode: beads.TierBoth})
				if err != nil {
					t.Fatal(err)
				}
				if len(narrow) != rowsOfTheTick {
					t.Errorf("the narrow read returned %d of %d open rows, want the %d of the tick's orders", len(narrow), len(every), rowsOfTheTick)
				}
			})
		}
	}
}

// slowWalkStore outlasts the gate on the subtree walk of one wisp root while
// slow is set, and answers everything else at once.
type slowWalkStore struct {
	beads.Store
	rootID string
	slow   atomic.Bool
	mu     sync.Mutex
	walks  int
	begun  []time.Time // when each walk began
}

func (s *slowWalkStore) List(q beads.ListQuery) ([]beads.Bead, error) {
	if s.slow.Load() && q.Metadata[beadmeta.RootBeadIDMetadataKey] == s.rootID {
		s.mu.Lock()
		s.begun = append(s.begun, time.Now())
		s.mu.Unlock()
		countAndDelayGateQuery(&s.mu, &s.walks, 2*orderGateTimeout)
	}
	return s.Store.List(q)
}

// newSlowWalkOrders builds a dispatcher over always-due orders, one dispatch
// per tick. The order named slow has a finished run with a slow subtree walk. The
// returned function lists the runs so far, in order.
func newSlowWalkOrders(t *testing.T, slow string, names ...string) (*memoryOrderDispatcher, *slowWalkStore, func() string) {
	t.Helper()
	mem := beads.NewMemStore()
	root, err := mem.Create(beads.Bead{Title: "finished run", Type: "molecule", Labels: []string{orders.RunLabel(slow)}})
	if err != nil {
		t.Fatal(err)
	}
	store := &slowWalkStore{Store: mem, rootID: root.ID}
	store.slow.Store(true)
	var mu sync.Mutex
	var ran []string
	record := func(_ context.Context, command, _ string, _ []string) ([]byte, error) {
		mu.Lock()
		defer mu.Unlock()
		ran = append(ran, command)
		return nil, nil
	}
	m := newOneDispatchPerTick(store, record, names...)
	return m, store, func() string {
		mu.Lock()
		defer mu.Unlock()
		return strings.Join(ran, " ")
	}
}

func newOneDispatchPerTick(store beads.Store, exec ExecRunner, names ...string) *memoryOrderDispatcher {
	var aa []orders.Order
	for _, name := range names {
		aa = append(aa, orders.Order{Name: name, Trigger: "cooldown", Interval: "1ms", Exec: name})
	}
	m := buildOrderDispatcherFromListExec(aa, store, nil, exec, events.Discard).(*memoryOrderDispatcher)
	m.maxDispatchesPerTick = 1
	return m
}

func tickOrders(t *testing.T, m *memoryOrderDispatcher, cityPath string, after time.Duration) {
	t.Helper()
	<-time.After(after)
	m.dispatch(context.Background(), cityPath, time.Now())
	drainOrderDispatch(t, m)
}

// An order the gate skipped on a time-out goes first on the next tick, also
// when that tick still finds it in the backoff the time-out armed. The rest of
// the rotation goes on from where it was.
func TestOrderSkippedOnAGateTimeoutGoesFirstOnTheNextTick(t *testing.T) {
	orderTickTest(t, func(t *testing.T, cityPath string) {
		m, store, ran := newSlowWalkOrders(t, "a", "a", "b", "c", "d")

		tickOrders(t, m, cityPath, time.Second) // a's gate times out; b runs
		tickOrders(t, m, cityPath, time.Second) // a is in its backoff; c runs
		store.slow.Store(false)
		tickOrders(t, m, cityPath, orderGateBackoffDuration) // a runs before d
		tickOrders(t, m, cityPath, time.Second)
		tickOrders(t, m, cityPath, time.Second)

		if got, want := ran(), "b c a d a"; got != want {
			t.Fatalf("orders ran in the order %q, want %q", got, want)
		}
	})
}

// An order whose gate times out on every tick keeps its own turn and nobody
// else's: the others still share the budget in rotation.
func TestOrderThatAlwaysTimesOutDoesNotHoldTheRotation(t *testing.T) {
	orderTickTest(t, func(t *testing.T, cityPath string) {
		m, store, ran := newSlowWalkOrders(t, "a", "a", "b", "c", "d")

		for range 5 {
			tickOrders(t, m, cityPath, orderGateBackoffDuration+time.Second)
		}

		if got, want := ran(), "b c d b c"; got != want {
			t.Fatalf("orders ran in the order %q, want %q", got, want)
		}
		store.mu.Lock()
		defer store.mu.Unlock()
		if store.walks != 5 {
			t.Fatalf("the slow gate was tried %d time(s) in 5 ticks, want 5", store.walks)
		}
	})
}

// The kept turn does not wear the store out. However often the city ticks, and
// also over a reload, an order whose gate timed out is not tried again before
// the backoff of its last try has run out.
func TestOrderThatTimedOutIsNotTriedAgainInItsBackoff(t *testing.T) {
	orderTickTest(t, func(t *testing.T, cityPath string) {
		names := []string{"a", "b", "c", "d"}
		m, store, _ := newSlowWalkOrders(t, "a", names...)
		cr := &CityRuntime{od: m}

		const ticks = 60
		for tick := range ticks {
			if tick%7 == 0 {
				cr.replaceOrderDispatcher(newOneDispatchPerTick(store, m.execRun, names...))
			}
			tickOrders(t, cr.od.(*memoryOrderDispatcher), cityPath, 2*time.Second)
		}

		store.mu.Lock()
		defer store.mu.Unlock()
		if len(store.begun) < 3 {
			t.Fatalf("the slow gate was tried %d time(s) in %d ticks, too few to compare", len(store.begun), ticks)
		}
		for i, begun := range store.begun[1:] {
			if since, pause := begun.Sub(store.begun[i]), orderGateTimeout+orderGateBackoffDuration; since < pause {
				t.Errorf("try %d began %s after the one before it, want %s or more", i+2, since, pause)
			}
		}
	})
}

// A tick that does not use up its budget has taken every order. One that a
// time-out skipped goes first on the next tick, also when nothing ran behind
// it, or nothing ran at all.
func TestOrderSkippedInATickThatLeavesBudgetGoesFirst(t *testing.T) {
	for _, tc := range []struct {
		name   string
		notDue int // how many of a and b the first tick finds not due, from b on
		want   string
	}{
		{name: "nothing ran", notDue: 2, want: "slow"},
		{name: "another order ran", notDue: 1, want: "a slow"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orderTickTest(t, func(t *testing.T, cityPath string) {
				m, store, ran := newSlowWalkOrders(t, "slow", "a", "b", "slow")
				for i := 2 - tc.notDue; i < 2; i++ {
					run, err := orders.NewStore(beads.OrdersStore{Store: store}).CreateRun(m.aa[i].ScopedName(), orders.RunOpts{})
					if err != nil {
						t.Fatal(err)
					}
					if err := store.Close(run.ID); err != nil {
						t.Fatal(err)
					}
					m.aa[i].Interval = "20s"
				}

				m.maxDispatchesPerTick = 2
				tickOrders(t, m, cityPath, time.Second) // slow's gate times out
				store.slow.Store(false)
				m.maxDispatchesPerTick = 1
				tickOrders(t, m, cityPath, orderGateBackoffDuration) // now all three are due

				if got := ran(); got != tc.want {
					t.Fatalf("orders ran in the order %q, want %q", got, tc.want)
				}
			})
		})
	}
}

// A reload rebuilds the dispatcher. The turn an order kept survives it, as the
// rotation cursor does.
func TestOrderKeepsTheTurnAGateTimeoutCostItAcrossAReload(t *testing.T) {
	orderTickTest(t, func(t *testing.T, cityPath string) {
		m, store, ran := newSlowWalkOrders(t, "a", "a", "b", "c", "d")
		tickOrders(t, m, cityPath, time.Second) // a's gate times out; b runs
		store.slow.Store(false)

		names := []string{"new", "d", "c", "b", "a"}
		cr := &CityRuntime{od: m}
		cr.replaceOrderDispatcher(newOneDispatchPerTick(store, m.execRun, names...))
		next := cr.od.(*memoryOrderDispatcher)
		tickOrders(t, next, cityPath, orderGateBackoffDuration)

		if got, want := ran(), "b a"; got != want {
			t.Fatalf("orders ran in the order %q, want %q", got, want)
		}
	})
}
