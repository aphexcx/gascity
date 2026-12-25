package beads

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// countingBD is a bd with a fixed set of rows, by id: their JSON and raw status.
// It logs every program started.
type countingBD struct {
	mu       sync.Mutex
	status   map[string]string
	garbled  string // the row a list by ids cannot give: bd's answer for it does not parse
	failList bool   // a list by ids fails
	calls    []string
	onList   func() // called at each list by ids
}

func (f *countingBD) row(id string) string {
	return fmt.Sprintf(`{"id":%q,"title":%q,"status":%q,"issue_type":"task","created_at":"2026-01-02T03:04:05Z","updated_at":"2026-01-02T03:04:05Z"}`, id, "title of "+id, f.status[id])
}

func (f *countingBD) run(_, _ string, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	line := strings.Join(args, " ")
	f.calls = append(f.calls, line)
	var ids []string
	switch {
	case args[0] == "show":
		id := args[len(args)-1]
		if _, ok := f.status[id]; !ok {
			return nil, errors.New("exit status 1: no issue found matching " + id)
		}
		ids = []string{id}
	case args[0] == "list" && slices.Contains(args, "--id"):
		if f.onList != nil {
			f.onList()
		}
		if f.failList {
			return nil, errors.New("exit status 1: unknown flag: --id")
		}
		for _, id := range strings.Split(args[slices.Index(args, "--id")+1], ",") {
			if _, ok := f.status[id]; ok {
				ids = append(ids, id)
			}
		}
	case args[0] == "close":
		for _, id := range args {
			if _, ok := f.status[id]; ok {
				f.status[id] = "closed"
				ids = append(ids, id)
			}
		}
	case args[0] == "list":
		for id, status := range f.status {
			if status == "closed" && !slices.Contains(args, "--all") {
				continue
			}
			if slices.Contains(args, "--status=open") && status != "open" {
				continue
			}
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	rows := make([]string, len(ids))
	for i, id := range ids {
		rows[i] = f.row(id)
		if id == f.garbled {
			rows[i] = fmt.Sprintf(`{"id":%q,"title":7}`, id)
		}
	}
	return []byte("[" + strings.Join(rows, ",") + "]"), nil
}

// programs returns the reads of issues started since the last call.
func (f *countingBD) programs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var reads []string
	for _, c := range f.calls {
		if strings.HasPrefix(c, "show") || strings.HasPrefix(c, "list") || strings.HasPrefix(c, "query") {
			reads = append(reads, c)
		}
	}
	f.calls = nil
	return reads
}

// primedCache is a live cache over bd.
func primedCache(t *testing.T, bd *countingBD) *CachingStore {
	t.Helper()
	cache := NewCachingStoreForTest(NewBdStore(t.TempDir(), bd.run), nil)
	if err := cache.Prime(context.Background()); err != nil {
		t.Fatal(err)
	}
	bd.programs()
	return cache
}

// cachedOpen returns the ids of the rows the cache holds as open.
func cachedOpen(c *CachingStore) []string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	var open []Bead
	for _, b := range c.beads {
		if b.Status == "open" {
			open = append(open, b)
		}
	}
	return ids(open)
}

func ids(beads []Bead) []string {
	out := make([]string, len(beads))
	for i, b := range beads {
		out[i] = b.ID
	}
	slices.Sort(out)
	return out
}

// bd leaves blocked and deferred tickets out of its open list, and the cache
// holds them as open. A live open list reads all of them in one more program,
// and still leaves them out of its answer.
func TestLiveOpenListReadsParkedTicketsInOneProgram(t *testing.T) {
	for _, failList := range []bool{false, true} {
		t.Run(fmt.Sprintf("failing list by ids %v", failList), func(t *testing.T) {
			bd := &countingBD{status: map[string]string{"gc-1": "open", "gc-2": "blocked", "gc-3": "deferred", "gc-4": "blocked"}}
			cache := primedCache(t, bd)
			bd.failList = failList

			got, err := cache.List(ListQuery{Status: "open", Live: true})
			if err != nil || !slices.Equal(ids(got), []string{"gc-1"}) {
				t.Fatalf("live open list = %v, %v, want gc-1", ids(got), err)
			}
			want := 2
			if failList {
				want = 5 // the failed list, then each ticket on its own
			}
			if calls := bd.programs(); len(calls) != want {
				t.Errorf("%d programs, want %d:\n%s", len(calls), want, strings.Join(calls, "\n"))
			}
			if held := cachedOpen(cache); len(held) != 4 {
				t.Errorf("the cache holds %v, want all four", held)
			}
		})
	}
}

// What one of the "missing" records has become since reaches the cache.
func TestLiveOpenListNoticesClosedAndDeletedRecords(t *testing.T) {
	bd := &countingBD{status: map[string]string{"gc-1": "open", "gc-2": "open", "gc-3": "open", "gc-4": "blocked"}}
	cache := primedCache(t, bd)
	bd.status["gc-2"] = "closed"
	delete(bd.status, "gc-3")

	if _, err := cache.List(ListQuery{Status: "open", Live: true}); err != nil {
		t.Fatal(err)
	}
	if calls := bd.programs(); len(calls) != 2 {
		t.Errorf("%d programs, want 2:\n%s", len(calls), strings.Join(calls, "\n"))
	}
	if held := cachedOpen(cache); !slices.Equal(held, []string{"gc-1", "gc-4"}) {
		t.Errorf("the cache holds %v as open, want gc-1 and gc-4", held)
	}
}

// manyDeleted is a live cache over 1,501 open tickets, of which bd has lost all
// but one since.
func manyDeleted(t *testing.T) (*countingBD, *CachingStore, *[]string) {
	t.Helper()
	bd := &countingBD{status: map[string]string{"gc-0": "open"}}
	for i := range 1500 {
		bd.status[fmt.Sprintf("gc-gone-%d", i)] = "open"
	}
	var closed []string
	cache := NewCachingStoreForTest(NewBdStore(t.TempDir(), bd.run), func(eventType, id string, _ json.RawMessage) {
		if eventType == "bead.closed" {
			closed = append(closed, id)
		}
	})
	if err := cache.Prime(context.Background()); err != nil {
		t.Fatal(err)
	}
	bd.status = map[string]string{"gc-0": "open"}
	bd.programs()
	return bd, cache, &closed
}

func TestReconcileVerifiesDeletedRecordsInBatches(t *testing.T) {
	bd, cache, closed := manyDeleted(t)
	cache.runReconciliation()
	// Two for the full list, one for each table, and one for each 500 ids.
	if calls := bd.programs(); len(calls) > 5 {
		t.Errorf("%d programs, want at most 5", len(calls))
	}
	if held := cachedOpen(cache); !slices.Equal(held, []string{"gc-0"}) || len(*closed) != 1500 {
		t.Errorf("the cache holds %d records and announced %d closes, want 1 and 1500", len(held), len(*closed))
	}
}

// A pass whose cache is stopped or replaced while it checks a batch reads no
// further one. It keeps what it has learned: the records of that batch are gone
// and announced, and nobody else would announce them. The others stay cached.
func TestStoppedReconcileKeepsTheBatchItRead(t *testing.T) {
	bd, cache, closed := manyDeleted(t)
	bd.onList = cache.StopReconciler
	cache.runReconciliation()
	if calls := bd.programs(); len(calls) != 3 {
		t.Errorf("%d programs, want 3: two for the full list and the batch that was running", len(calls))
	}
	if held := cachedOpen(cache); len(held) != 1001 || len(*closed) != 500 {
		t.Errorf("the stopped pass left %d records and announced %d closes, want 1001 and 500", len(held), len(*closed))
	}
	if deferred := cache.Stats().ReconcileCloseDeferrals; deferred != 1000 {
		t.Errorf("%d records count as deferred, want the 1000 that were not read", deferred)
	}
}

// A batch may bring back all rows but one. When the stop comes with it, the one
// is not asked for again, and every close the others confirm is announced once.
func TestStoppedReconcileAnnouncesTheClosesOfAPartialBatch(t *testing.T) {
	bd := &countingBD{status: map[string]string{"gc-0": "open", "gc-garbled": "open"}}
	var want []string
	for i := range 50 {
		id := fmt.Sprintf("gc-closed-%d", i)
		bd.status[id] = "open"
		want = append(want, id)
	}
	slices.Sort(want)
	var closed []string
	cache := NewCachingStoreForTest(NewBdStore(t.TempDir(), bd.run), func(eventType, id string, _ json.RawMessage) {
		if eventType == "bead.closed" {
			closed = append(closed, id)
		}
	})
	if err := cache.Prime(context.Background()); err != nil {
		t.Fatal(err)
	}
	for id := range bd.status {
		if id != "gc-0" {
			bd.status[id] = "closed"
		}
	}
	bd.programs()
	bd.garbled, bd.onList = "gc-garbled", cache.StopReconciler

	cache.runReconciliation()

	if calls := bd.programs(); len(calls) != 3 {
		t.Errorf("%d programs, want 3: two for the full list and the batch that was running:\n%s", len(calls), strings.Join(calls, "\n"))
	}
	slices.Sort(closed)
	if !slices.Equal(closed, want) {
		t.Errorf("the pass announced %d closes %v, want each of the 50 it confirmed once", len(closed), closed)
	}
	if held := cachedOpen(cache); !slices.Equal(held, []string{"gc-0", "gc-garbled"}) {
		t.Errorf("the cache holds %v as open, want gc-0 and gc-garbled, which no read confirmed closed", held)
	}
	if deferred := cache.Stats().ReconcileCloseDeferrals; deferred != 1 {
		t.Errorf("%d records count as deferred, want 1", deferred)
	}
}

// A live list looks for the stop too: when its list by ids fails as the stop
// comes, it does not go on to ask for the records one by one.
func TestStoppedLiveListReadsNoRecordOnItsOwn(t *testing.T) {
	bd := &countingBD{status: map[string]string{"gc-1": "open", "gc-2": "blocked", "gc-3": "deferred", "gc-4": "blocked"}}
	cache := primedCache(t, bd)
	bd.failList, bd.onList = true, cache.StopReconciler

	got, err := cache.List(ListQuery{Status: "open", Live: true})
	if err != nil || !slices.Equal(ids(got), []string{"gc-1"}) {
		t.Fatalf("live open list = %v, %v, want gc-1", ids(got), err)
	}
	if calls := bd.programs(); len(calls) != 2 {
		t.Errorf("%d programs, want 2: the list and the list by ids that failed:\n%s", len(calls), strings.Join(calls, "\n"))
	}
	if held := cachedOpen(cache); len(held) != 4 {
		t.Errorf("the cache holds %v, want all four", held)
	}
}

// CloseAll reads its own closes back in one program, also when the cache's owner
// is told to stop while it closes: nobody else would announce them.
func TestCloseAllReadsItsClosesBackInOneProgram(t *testing.T) {
	for _, stopped := range []bool{false, true} {
		t.Run(fmt.Sprintf("stopped %v", stopped), func(t *testing.T) {
			bd := &countingBD{status: map[string]string{"gc-0": "open", "gc-1": "open", "gc-2": "open", "gc-3": "open"}}
			var announced []string
			cache := NewCachingStoreForTest(NewBdStore(t.TempDir(), bd.run), func(eventType, id string, _ json.RawMessage) {
				if eventType == "bead.closed" {
					announced = append(announced, id)
				}
			})
			if err := cache.Prime(context.Background()); err != nil {
				t.Fatal(err)
			}
			bd.programs()
			if stopped {
				cache.StopReconciler()
			}

			want := []string{"gc-1", "gc-2", "gc-3"}
			if n, err := cache.CloseAll(want, nil); n != 3 || err != nil {
				t.Fatalf("CloseAll = %d, %v, want 3 and no error", n, err)
			}
			if calls := bd.programs(); len(calls) != 1 {
				t.Errorf("%d programs, want the one list of the closed tickets:\n%s", len(calls), strings.Join(calls, "\n"))
			}
			slices.Sort(announced)
			if !slices.Equal(announced, want) {
				t.Errorf("announced %v as closed, want %v", announced, want)
			}
			if held := cachedOpen(cache); !slices.Equal(held, []string{"gc-0"}) {
				t.Errorf("the cache holds %v as open, want gc-0", held)
			}
		})
	}
}

// A busy store is written more often than a full scan is due. The first pass
// after the prime must come all the same: it clears what the cache holds about
// deleted records, which every cached read asks the store for until then.
func TestFirstReconcileIsDueHoweverBusyTheStoreIs(t *testing.T) {
	cache := primedCache(t, &countingBD{status: map[string]string{"gc-1": "open"}})
	due := time.Now().Add(cacheReconcileIntervalSmall)
	cache.mu.Lock()
	cache.markFreshLocked(due.Add(-time.Second)) // a write a second before
	cache.mu.Unlock()
	if delay := cache.nextReconcileDelay(due); delay != 0 {
		t.Errorf("the first pass is due in %s, want now", delay)
	}
}
