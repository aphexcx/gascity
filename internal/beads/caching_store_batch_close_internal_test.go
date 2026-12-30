package beads

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// verdictStore has the traits of NativeDoltStore that a cache's ready verdicts
// depend on: every listed row carries all of its edges, and is_blocked comes for
// all rows in one read beside the list.
type verdictStore struct {
	Store
	// afterScan runs once, when a full scan has read its rows and the pass does
	// not have them yet: a write that lands while a pass is reading.
	afterScan func()
}

func (s *verdictStore) listIncludesCompleteDependencies() bool { return true }

func (s *verdictStore) List(query ListQuery) ([]Bead, error) {
	rows, err := s.Store.List(query)
	if err != nil {
		return nil, err
	}
	for i := range rows {
		if rows[i].Dependencies, err = s.DepList(rows[i].ID, "down"); err != nil {
			return nil, err
		}
	}
	if hook := s.afterScan; hook != nil && query.AllowScan {
		s.afterScan = nil
		hook()
	}
	return rows, nil
}

func (s *verdictStore) enrichReadyProjectionForCache(items []Bead) ([]Bead, error) {
	enriched := make([]Bead, len(items))
	copy(enriched, items)
	for i, item := range enriched {
		blocked := false
		for _, dep := range item.Dependencies {
			target, err := s.Get(dep.DependsOnID)
			if err != nil {
				return nil, err
			}
			blocked = blocked || (isReadyBlockingDependencyType(dep.Type) && target.Status != "closed")
		}
		enriched[i].IsBlocked = &blocked
	}
	return enriched, nil
}

// verdictCache is a cache over a verdictStore after its first pass. It holds
// idle rows that nothing touches, a row waiting on a blocker, and spare rows for
// a test to change.
type verdictCache struct {
	*CachingStore
	t         *testing.T
	store     *verdictStore
	idle      map[string]bool
	blocker   string
	waiting   string
	spare     []string
	announced []string
}

func newVerdictCache(t *testing.T) *verdictCache {
	t.Helper()
	v := &verdictCache{t: t, store: &verdictStore{Store: NewMemStore()}, idle: make(map[string]bool)}
	for i := range 20 {
		v.idle[v.createElsewhere(fmt.Sprintf("idle %d", i))] = true
	}
	v.blocker, v.waiting = v.createElsewhere("blocker"), v.createElsewhere("waiting")
	v.must(v.store.DepAdd(v.waiting, v.blocker, "blocks"))
	for i := range 3 {
		v.spare = append(v.spare, v.createElsewhere(fmt.Sprintf("spare %d", i)))
	}
	v.CachingStore = NewCachingStoreForTest(v.store, func(eventType, beadID string, _ json.RawMessage) {
		if v.idle[beadID] {
			v.announced = append(v.announced, eventType+" "+beadID)
		}
	})
	v.must(v.Prime(context.Background()))
	v.runReconciliation()
	v.wantVerdictsKept("after a quiet pass")
	return v
}

func (v *verdictCache) must(err error) {
	v.t.Helper()
	if err != nil {
		v.t.Fatal(err)
	}
}

// createElsewhere creates a row past the cache, as another process does.
func (v *verdictCache) createElsewhere(title string) string {
	v.t.Helper()
	b, err := v.store.Create(Bead{Title: title, Type: "task", Labels: []string{title}})
	v.must(err)
	return b.ID
}

// createSeenLive creates a row past the cache, which then learns of it from a
// live list and has no entry of its edges.
func (v *verdictCache) createSeenLive() string {
	v.t.Helper()
	id := v.createElsewhere("seen live")
	_, err := v.List(ListQuery{Label: "seen live", Live: true})
	v.must(err)
	v.mu.RLock()
	defer v.mu.RUnlock()
	_, held := v.beads[id]
	if _, known := v.deps[id]; !held || known {
		v.t.Fatalf("after the live list: row held=%v, edges known=%v; want a row without an entry", held, known)
	}
	return id
}

// passWith runs a pass during which write lands.
func (v *verdictCache) passWith(write func()) {
	v.store.afterScan = write
	v.runReconciliation()
}

func (v *verdictCache) wantVerdictsKept(when string) {
	v.t.Helper()
	v.mu.RLock()
	defer v.mu.RUnlock()
	if !v.depsComplete {
		v.t.Errorf("%s: the dependency list is marked incomplete", when)
	}
	blank := 0
	for id := range v.idle {
		if v.beads[id].IsBlocked == nil {
			blank++
		}
	}
	if blank != 0 {
		v.t.Errorf("%s: %d of %d idle rows lost their blocked verdict", when, blank, len(v.idle))
	}
}

func (v *verdictCache) wantNotOffered(id, when string) {
	v.t.Helper()
	live, err := v.store.Ready()
	v.must(err)
	if hasBead(live, id) {
		v.t.Fatalf("%s: the store itself offers %s", when, id)
	}
	if ready, ok := v.CachedReady(); ok && hasBead(ready, id) {
		v.t.Errorf("%s: the cache offers %s, which waits on %s", when, id, v.blocker)
	}
}

// A close that lands while a pass is reading must not cost any other row its
// blocked verdict. The pass took the closed row's missing entry for a hole in the
// dependency list, the next close or delete then blanked every verdict, and the
// pass after that announced every row of the store as updated.
func TestCloseDuringAPassKeepsTheVerdictsOfOtherRows(t *testing.T) {
	closes := map[string]func(v *verdictCache) func(){
		"batch close": func(v *verdictCache) func() {
			return func() {
				_, err := v.CloseAll(v.spare[:2], nil)
				v.must(err)
			}
		},
		"close of a row only a live list brought": func(v *verdictCache) func() {
			id := v.createSeenLive()
			return func() { v.must(v.Close(id)) }
		},
		"batch close of a row only a live list brought": func(v *verdictCache) func() {
			id := v.createSeenLive()
			return func() {
				_, err := v.CloseAll([]string{id}, nil)
				v.must(err)
			}
		},
	}
	changes := map[string]func(v *verdictCache) error{
		"close":  func(v *verdictCache) error { return v.Close(v.spare[2]) },
		"delete": func(v *verdictCache) error { return v.Delete(v.spare[2]) },
	}
	for closeName, prepare := range closes {
		for changeName, change := range changes {
			t.Run(closeName+", then a "+changeName, func(t *testing.T) {
				logged := captureLog(t)
				v := newVerdictCache(t)
				v.passWith(prepare(v))
				v.wantVerdictsKept("after the pass")
				v.must(change(v))
				v.wantVerdictsKept("after the next " + changeName)
				v.runReconciliation()
				if len(v.announced) != 0 {
					t.Errorf("%d announcements for %d idle rows nothing changed", len(v.announced), len(v.idle))
				}
				if strings.Contains(logged.String(), "dependency list incomplete") {
					t.Errorf("a pass that left no hole logged one:\n%s", logged)
				}
			})
		}
	}
}

// A row that waits on another is still waiting when it is closed and reopened,
// whichever close it was and whatever the cache knew of its edges before.
func TestReopenedRowKeepsWaitingAfterAnyClose(t *testing.T) {
	t.Run("batch close between two passes", func(t *testing.T) {
		v := newVerdictCache(t)
		_, err := v.CloseAll([]string{v.waiting}, nil)
		v.must(err)
		if deps := v.deps[v.waiting]; len(deps) != 1 || deps[0].DependsOnID != v.blocker {
			t.Errorf("after the batch close the cache knows the edges %v, want the one onto %s", deps, v.blocker)
		}
		v.must(v.Reopen(v.waiting))
		v.wantNotOffered(v.waiting, "after the reopen")
	})
	t.Run("close during the pass that first read its edge", func(t *testing.T) {
		v := newVerdictCache(t)
		id := v.createSeenLive()
		v.must(v.store.DepAdd(id, v.blocker, "blocks"))
		v.passWith(func() { v.must(v.Close(id)) })
		v.must(v.Reopen(id))
		v.wantNotOffered(id, "after the reopen")
	})
}

// Edges that really are unknown still mark the list, and the pass says so in one
// line: how many rows, and the first id.
func TestPassThatLeavesEdgesUnknownMarksTheListAndLogsIt(t *testing.T) {
	t.Run("open rows without an entry", func(t *testing.T) {
		logged := captureLog(t)
		v := newVerdictCache(t)
		first, second := v.createSeenLive(), v.createElsewhere("seen live")
		_, err := v.List(ListQuery{Label: "seen live", Live: true})
		v.must(err)
		v.passWith(func() {
			for _, id := range []string{second, first} {
				v.must(v.Close(id))
				v.must(v.Reopen(id))
			}
		})
		if v.depsComplete {
			t.Error("the list counts as complete although two open rows have no entry")
		}
		want := "beads cache: dependency list incomplete after a pass: records=2 first=" + first + "\n"
		if got := strings.Count(logged.String(), want); got != 1 {
			t.Errorf("logged %d times, want once: %q\n%s", got, want, logged)
		}
		clear(v.localBeadAt) // the next pass comes long after these writes
		v.runReconciliation()
		if !v.depsComplete {
			t.Error("the next pass did not make the list complete again")
		}
		if got := strings.Count(logged.String(), "dependency list incomplete"); got != 1 {
			t.Errorf("%d lines after a pass that left no hole, want the one from before", got)
		}
	})
	t.Run("a closed row while the list was incomplete already", func(t *testing.T) {
		v := newVerdictCache(t)
		id := v.createSeenLive()
		v.passWith(func() {
			v.must(v.Close(id))
			// A hook patch without edges may be the removal of one.
			patch, err := v.store.Get(v.spare[0])
			v.must(err)
			payload, err := EncodeBeadEventPayload(patch)
			v.must(err)
			v.ApplyEvent("bead.updated", payload)
		})
		if _, known := v.deps[id]; known {
			t.Error("the scan's edges were taken over a mark that may be newer than the scan")
		}
		if v.depsComplete {
			t.Error("the pass took back a mark that may be newer than its scan")
		}
	})
}
