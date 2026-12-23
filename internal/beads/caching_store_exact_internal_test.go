package beads

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
)

// countingBD is a bd with a fixed set of rows, by id: their JSON and raw status.
// It logs every program started.
type countingBD struct {
	mu       sync.Mutex
	status   map[string]string
	failList bool // a list by ids fails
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
