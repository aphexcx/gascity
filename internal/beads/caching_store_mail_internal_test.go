package beads

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// mailReadLog is a backing store that logs each read as "get ID", "list TYPE" or
// "count TYPE".
type mailReadLog struct {
	*MemStore
	mu    sync.Mutex
	reads []string
	hide  bool // deny every row by id, as a store that lost it would

	loaded atomic.Int64 // mail that lists which name no type brought back
	mails  atomic.Int64 // mail that lists of mail brought back
}

func (s *mailReadLog) note(read string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reads = append(s.reads, read)
}

func (s *mailReadLog) Get(id string) (Bead, error) {
	s.note("get " + id)
	if s.hide {
		return Bead{}, ErrNotFound
	}
	return s.MemStore.Get(id)
}

func (s *mailReadLog) List(query ListQuery) ([]Bead, error) {
	s.note("list " + query.Type)
	rows, err := s.MemStore.List(query)
	if query.Type == "message" {
		s.mails.Add(int64(len(rows)))
	}
	if query.Type == "" {
		for _, b := range rows {
			if b.Type == "message" {
				s.loaded.Add(1)
			}
		}
	}
	return rows, err
}

func (s *mailReadLog) Count(_ context.Context, query ListQuery, excludeTypes ...string) (int, error) {
	s.note("count " + query.Type)
	rows, err := s.MemStore.List(query)
	n := 0
	for _, b := range rows {
		if !slices.Contains(excludeTypes, b.Type) {
			n++
		}
	}
	return n, err
}

// taken returns the reads since the last call.
func (s *mailReadLog) taken() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	reads := s.reads
	s.reads = nil
	return reads
}

// announcements logs what a cache announces, as "EVENT ID".
type announcements struct {
	mu  sync.Mutex
	log []string
}

func (a *announcements) record(eventType, id string, _ json.RawMessage) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.log = append(a.log, eventType+" "+id)
}

func (a *announcements) taken() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	log := a.log
	a.log = nil
	return log
}

const (
	mailTestTask    = "gc-task"
	mailTestUnread  = "gc-unread"
	mailTestRead    = "gc-read"
	mailTestThread  = "gc-thread"
	mailTestClosed  = "gc-closed"
	mailTestClaimed = "gc-claimed"
)

var mailTestBorn = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

// mailTestRows is a ledger with one ticket and mail of every kind.
func mailTestRows() []Bead {
	mail := func(id, status, to string, age time.Duration, labels ...string) Bead {
		at := mailTestBorn.Add(-age)
		return Bead{
			ID: id, Title: "mail " + id, Status: status, Type: "message", Assignee: to, From: "sender", Ephemeral: true,
			Labels: labels, Metadata: map[string]string{"mail.to_display": to}, CreatedAt: at, UpdatedAt: at,
		}
	}
	return []Bead{
		{ID: mailTestTask, Title: "work", Status: "open", Type: "task", Assignee: "worker", CreatedAt: mailTestBorn, UpdatedAt: mailTestBorn},
		mail(mailTestUnread, "open", "worker", time.Minute),
		mail(mailTestRead, "open", "worker", 3*time.Hour, "read"),
		mail(mailTestThread, "open", "other", 2*time.Hour, "thread:t1"),
		mail(mailTestClosed, "closed", "worker", 5*time.Hour, "read"),
		mail(mailTestClaimed, "in_progress", "worker", 4*time.Hour),
	}
}

func newMailTestCache(t *testing.T) (*CachingStore, *mailReadLog, *announcements) {
	t.Helper()
	backing := &mailReadLog{MemStore: NewMemStoreFrom(100, mailTestRows(), nil)}
	said := &announcements{}
	cache := NewCachingStoreForTest(backing, said.record)
	if err := cache.Prime(context.Background()); err != nil {
		t.Fatalf("Prime: %v", err)
	}
	backing.taken()
	said.taken()
	return cache, backing, said
}

func heldMail(c *CachingStore) []string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	var held []string
	for id, b := range c.beads {
		if b.Type == "message" {
			held = append(held, id)
		}
	}
	slices.Sort(held)
	return held
}

func aboutMail(lines []string) []string {
	return slices.DeleteFunc(slices.Clone(lines), func(line string) bool {
		return strings.HasSuffix(line, " "+mailTestTask) || line == "list "
	})
}

// A cache that still carries mail, as one did before its scan left mail out, takes
// none of it for closed at the next pass, and asks the store for none of it by id:
// neither when the store still holds the mail nor when it has lost it.
func TestFirstPassAnnouncesNoMailAsClosed(t *testing.T) {
	for _, lost := range []bool{false, true} {
		t.Run(fmt.Sprintf("lost=%v", lost), func(t *testing.T) {
			cache, backing, said := newMailTestCache(t)
			cache.mu.Lock()
			for _, b := range mailTestRows() {
				if b.Type == "message" {
					cache.beads[b.ID] = cloneBead(b)
				}
			}
			for i := range 2000 {
				id := fmt.Sprintf("gc-old-%d", i)
				cache.beads[id] = Bead{ID: id, Title: "old mail", Status: "open", Type: "message", Assignee: "human", Ephemeral: true}
			}
			cache.mu.Unlock()
			backing.hide = lost

			cache.runReconciliation()

			if got := aboutMail(said.taken()); len(got) != 0 {
				t.Errorf("the pass announced %d changes of mail, first %q; want none", len(got), got[0])
			}
			if got := aboutMail(backing.taken()); len(got) != 0 {
				t.Errorf("the pass read %d mails by id, first %q; want none", len(got), got[0])
			}
			if held := heldMail(cache); len(held) != 0 {
				t.Errorf("the cache still holds %d mails after the pass, first %s", len(held), held[0])
			}
			if stats := cache.Stats(); stats.TotalBeads != 1 {
				t.Errorf("the cache holds %d beads after the pass, want the ticket alone", stats.TotalBeads)
			}
		})
	}
}

// The same for mail that a full load finds in memory, which is where the first
// pass of a controller begins.
func TestFullLoadAndPassLeaveMailOut(t *testing.T) {
	backing := &mailReadLog{MemStore: NewMemStoreFrom(100, mailTestRows(), nil)}
	said := &announcements{}
	cache := NewCachingStoreForTest(backing, said.record)
	if err := cache.PrimeActive(); err != nil {
		t.Fatalf("PrimeActive: %v", err)
	}
	if held := heldMail(cache); len(held) != 0 {
		t.Errorf("PrimeActive loaded mail %v", held)
	}
	if err := cache.Prime(context.Background()); err != nil {
		t.Fatalf("Prime: %v", err)
	}
	if held := heldMail(cache); len(held) != 0 {
		t.Errorf("Prime loaded mail %v", held)
	}
	for range 2 {
		cache.runReconciliation()
	}
	if held := heldMail(cache); len(held) != 0 {
		t.Errorf("a pass loaded mail %v", held)
	}
	if got := said.taken(); len(got) != 0 {
		t.Errorf("announced %v over an unchanged store", got)
	}
	if got := aboutMail(backing.taken()); len(got) != 0 {
		t.Errorf("read mail %v by itself", got)
	}
	if got := backing.loaded.Load(); got != 0 {
		t.Errorf("the loads and passes read %d mails from the store, want none", got)
	}
}

// supersetStore answers a scan with the mail it was asked to leave out, as a
// backend may that does not know the field.
type supersetStore struct{ *mailReadLog }

func (s supersetStore) List(query ListQuery) ([]Bead, error) {
	query.ExcludeTypes = nil
	return s.mailReadLog.List(query)
}

func TestScanDropsMailTheBackingDidNotLeaveOut(t *testing.T) {
	backing := supersetStore{&mailReadLog{MemStore: NewMemStoreFrom(100, mailTestRows(), nil)}}
	said := &announcements{}
	cache := NewCachingStoreForTest(backing, said.record)
	if err := cache.PrimeActive(); err != nil {
		t.Fatalf("PrimeActive: %v", err)
	}
	if err := cache.Prime(context.Background()); err != nil {
		t.Fatalf("Prime: %v", err)
	}
	for range 3 { // held, or announced as new at every pass
		if held := heldMail(cache); len(held) != 0 {
			t.Errorf("the cache holds mail %v", held)
		}
		cache.runReconciliation()
	}
	if got := said.taken(); len(got) != 0 {
		t.Errorf("announced %v over an unchanged store", got)
	}
}

// Every road on which one mail reaches the cache leaves it out, and the pass after
// it has nothing to say or to ask about mail.
func TestNoRoadKeepsMailInTheCache(t *testing.T) {
	event := func(t *testing.T, eventType string, b Bead) func(*CachingStore) error {
		t.Helper()
		payload, err := EncodeBeadEventPayload(b)
		if err != nil {
			t.Fatal(err)
		}
		return func(c *CachingStore) error { c.ApplyEvent(eventType, payload); return nil }
	}
	rows := make(map[string]Bead)
	for _, b := range mailTestRows() {
		rows[b.ID] = b
	}
	closed := rows[mailTestUnread]
	closed.Status = "closed"
	open := "open"
	roads := map[string]func(*CachingStore) error{
		"event created": event(t, "bead.created", rows[mailTestUnread]),
		"event updated": event(t, "bead.updated", rows[mailTestRead]),
		"event closed":  event(t, "bead.closed", closed),
		"event updated without type": func(c *CachingStore) error {
			c.ApplyEvent("bead.updated", json.RawMessage(`{"id":"gc-read","title":"x"}`))
			return nil
		},
		"snapshot of another cache": func(c *CachingStore) error {
			payload, err := EncodeBeadEventPayload(rows[mailTestUnread])
			c.ApplyEventSnapshot("bead.updated", payload)
			return err
		},
		"live inbox": func(c *CachingStore) error {
			_, err := c.List(ListQuery{Type: "message", Status: "open", Live: true, TierMode: TierBoth})
			return err
		},
		"live open list": func(c *CachingStore) error {
			_, err := c.List(ListQuery{Status: "open", Live: true, TierMode: TierBoth})
			return err
		},
		"get": func(c *CachingStore) error { _, err := c.Get(mailTestUnread); return err },
		"get of a marked row": func(c *CachingStore) error {
			c.mu.Lock()
			c.markDirtyLocked(mailTestUnread)
			c.mu.Unlock()
			_, err := c.Get(mailTestUnread)
			return err
		},
		"list over a marked row": func(c *CachingStore) error {
			c.mu.Lock()
			c.markDirtyLocked(mailTestUnread)
			c.mu.Unlock()
			_, err := c.List(ListQuery{Status: "open", TierMode: TierBoth})
			return err
		},
		"create": func(c *CachingStore) error {
			_, err := c.Create(Bead{Title: "new", Type: "message", Assignee: "worker"})
			return err
		},
		"update":         func(c *CachingStore) error { return c.Update(mailTestUnread, UpdateOpts{Labels: []string{"read"}}) },
		"metadata":       func(c *CachingStore) error { return c.SetMetadata(mailTestUnread, "k", "v") },
		"metadata batch": func(c *CachingStore) error { return c.SetMetadataBatch(mailTestUnread, map[string]string{"k": "v"}) },
		"close":          func(c *CachingStore) error { return c.Close(mailTestUnread) },
		"close all": func(c *CachingStore) error {
			_, err := c.CloseAll([]string{mailTestUnread, mailTestRead}, map[string]string{"close_reason": "swept"})
			return err
		},
		"reopen":        func(c *CachingStore) error { return c.Reopen(mailTestClosed) },
		"status update": func(c *CachingStore) error { return c.Update(mailTestClaimed, UpdateOpts{Status: &open}) },
		"transaction": func(c *CachingStore) error {
			return c.Tx("mail", func(tx Tx) error { return tx.SetMetadataBatch(mailTestUnread, map[string]string{"k": "v"}) })
		},
		"dependency":  func(c *CachingStore) error { return c.DepAdd(mailTestUnread, mailTestTask, "related") },
		"edges alone": func(c *CachingStore) error { _, err := c.DepList(mailTestUnread, "down"); return err },
		"delete":      func(c *CachingStore) error { return c.Delete(mailTestUnread) },
	}
	for name, road := range roads {
		t.Run(name, func(t *testing.T) {
			cache, backing, said := newMailTestCache(t)
			if err := road(cache); err != nil {
				t.Fatalf("road: %v", err)
			}
			if held := heldMail(cache); len(held) != 0 {
				t.Errorf("the cache holds mail %v", held)
			}
			cache.mu.RLock()
			complete := cache.depsComplete
			cache.mu.RUnlock()
			if !complete {
				t.Error("one mail left the cached edges of all work incomplete")
			}
			backing.taken()
			said.taken()
			cache.runReconciliation()
			if got := aboutMail(said.taken()); len(got) != 0 {
				t.Errorf("the pass announced %v", got)
			}
			if got := aboutMail(backing.taken()); len(got) != 0 {
				t.Errorf("the pass read %v", got)
			}
			if held := heldMail(cache); len(held) != 0 {
				t.Errorf("the cache holds mail %v after the pass", held)
			}
			if _, ok := cache.CachedList(ListQuery{Status: "open", TierMode: TierBoth}); !ok {
				t.Error("after the pass the cache declines a question about work")
			}
		})
	}
}

// A mail question is answered as the store answers it, at once after another
// process changed the mail, with one read of the store for each question.
func TestMailQuestionsAreAnsweredByTheStore(t *testing.T) {
	questions := map[string]ListQuery{
		"inbox":              {Type: "message", Status: "open", Assignees: []string{"worker"}, Live: true, TierMode: TierBoth},
		"all open":           {Type: "message", TierMode: TierBoth},
		"open by status":     {Type: "message", Status: "open", TierMode: TierBoth},
		"claimed":            {Type: "message", Status: "in_progress", TierMode: TierBoth},
		"thread":             {Type: "message", Label: "thread:t1", Sort: SortCreatedAsc, TierMode: TierBoth},
		"read before a date": {Type: "message", Label: "read", CreatedBefore: mailTestBorn.Add(-time.Hour), Limit: 1, Sort: SortCreatedAsc, TierMode: TierBoth, BDListOnly: true},
		"with closed":        {Type: "message", IncludeClosed: true, Sort: SortCreatedDesc, TierMode: TierBoth},
		"closed":             {Type: "message", Status: "closed", TierMode: TierBoth},
		"by metadata":        {Type: "message", Metadata: map[string]string{"mail.to_display": "other"}, TierMode: TierBoth},
		"by ids":             {IDs: []string{mailTestUnread, mailTestThread}, TierMode: TierBoth},
	}
	byID := func(rows []Bead) []string {
		var out []string
		for _, b := range rows {
			out = append(out, fmt.Sprintf("%s %s %v", b.ID, b.Status, b.Labels))
		}
		slices.Sort(out)
		return out
	}
	for name, query := range questions {
		t.Run(name, func(t *testing.T) {
			cache, backing, _ := newMailTestCache(t)
			// Another process reads one mail, answers a thread and archives a third,
			// and nothing tells the controller.
			if err := backing.Update(mailTestUnread, UpdateOpts{Labels: []string{"read"}}); err != nil {
				t.Fatal(err)
			}
			if _, err := backing.Create(Bead{Title: "answer", Type: "message", Assignee: "worker", Labels: []string{"thread:t1"}, Metadata: map[string]string{"mail.to_display": "other"}, Ephemeral: true}); err != nil {
				t.Fatal(err)
			}
			if err := backing.Close(mailTestRead); err != nil {
				t.Fatal(err)
			}
			want, err := backing.MemStore.List(query)
			if err != nil {
				t.Fatal(err)
			}
			backing.taken()

			got, err := cache.List(query)
			if err != nil {
				t.Fatalf("List: %v", err)
			}
			if !slices.Equal(byID(got), byID(want)) {
				t.Errorf("List =\n  %v\nthe store says\n  %v", byID(got), byID(want))
			}
			if reads := backing.taken(); len(reads) != 1 {
				t.Errorf("one question cost the reads %v, want one", reads)
			}
			if query.Limit == 0 {
				n, err := cache.Count(context.Background(), query)
				if err != nil || n != len(want) {
					t.Errorf("Count = %d, %v; the store holds %d", n, err, len(want))
				}
				if reads := backing.taken(); len(reads) != 1 {
					t.Errorf("one count cost the reads %v, want one", reads)
				}
			}
			if !query.Live {
				if rows, ok := cache.CachedList(query); ok {
					t.Errorf("CachedList answered %v, want it to decline", byID(rows))
				}
			}
		})
	}

	t.Run("one by id", func(t *testing.T) {
		cache, backing, _ := newMailTestCache(t)
		if err := backing.Update(mailTestUnread, UpdateOpts{Labels: []string{"read"}}); err != nil {
			t.Fatal(err)
		}
		got, err := cache.Get(mailTestUnread)
		if err != nil || !slices.Contains(got.Labels, "read") {
			t.Fatalf("Get = %+v, %v; want the store's row, which is read", got, err)
		}
		if reads := backing.taken(); !slices.Equal(reads, []string{"get " + mailTestUnread}) {
			t.Errorf("one question cost the reads %v", reads)
		}
		if err := backing.Delete(mailTestUnread); err != nil {
			t.Fatal(err)
		}
		if _, err := cache.Get(mailTestUnread); !errors.Is(err, ErrNotFound) {
			t.Errorf("Get of a deleted mail = %v, want ErrNotFound", err)
		}
	})

	t.Run("cache alone", func(t *testing.T) {
		cache, backing, _ := newMailTestCache(t)
		query := ListQuery{Type: "message", Status: "open", TierMode: TierBoth}
		if rows, err := cache.Handles().Cached.List(query); !errors.Is(err, ErrCacheUnavailable) {
			t.Errorf("Cached.List = %v, %v; want ErrCacheUnavailable", rows, err)
		}
		if rows, _, ok := cache.ObservedList(query); ok {
			t.Errorf("ObservedList = %v, want it to decline", rows)
		}
		if reads := backing.taken(); len(reads) != 0 {
			t.Errorf("a cache-only question read the store: %v", reads)
		}
		// A controller that has just started does not wait for its full load to
		// hear that the cache holds no mail.
		cold := NewCachingStoreForTest(backing, nil)
		if _, err := cold.Handles().Cached.List(query); !errors.Is(err, ErrCacheUnavailable) {
			t.Errorf("Cached.List of a cold cache = %v, want ErrCacheUnavailable", err)
		}
		if reads := backing.taken(); len(reads) != 0 {
			t.Errorf("a mail question loaded the cold cache: %v", reads)
		}
	})
}

// A question about work stays in memory, and says so by leaving mail out.
func TestWorkQuestionsStayInMemory(t *testing.T) {
	cache, backing, _ := newMailTestCache(t)
	for name, query := range map[string]ListQuery{
		"open":           {Status: "open", TierMode: TierBoth},
		"everything":     {AllowScan: true, TierMode: TierBoth},
		"by assignee":    {Assignee: "worker", TierMode: TierBoth},
		"typed":          {Type: "task", TierMode: TierBoth},
		"by ids":         {IDs: []string{mailTestTask}, TierMode: TierBoth},
		"typed, by ids":  {Type: "task", IDs: []string{mailTestTask, "gc-gone"}, TierMode: TierBoth},
		"excluding mail": {Status: "open", ExcludeTypes: []string{"message"}, TierMode: TierBoth},
	} {
		rows, err := cache.List(query)
		if err != nil || len(rows) != 1 || rows[0].ID != mailTestTask {
			t.Errorf("%s: List = %v, %v; want the ticket", name, rows, err)
		}
		if reads := backing.taken(); len(reads) != 0 {
			t.Errorf("%s: read the store: %v", name, reads)
		}
	}
}

// ListWithMail is the whole answer to a question that names no type.
func TestListWithMailAddsWhatTheCacheLeavesOut(t *testing.T) {
	cache, backing, _ := newMailTestCache(t)
	for name, query := range map[string]ListQuery{
		"open, newest first": {Status: "open", Sort: SortCreatedDesc, TierMode: TierBoth},
		"two of them":        {Status: "open", Sort: SortCreatedDesc, Limit: 2, TierMode: TierBoth},
		"by assignee":        {Assignee: "worker", Sort: SortCreatedAsc, TierMode: TierBoth},
		"in progress":        {Status: "in_progress", Sort: SortCreatedAsc, TierMode: TierBoth},
		"typed":              {Type: "task", Sort: SortCreatedAsc, TierMode: TierBoth},
		"with closed":        {Assignee: "worker", IncludeClosed: true, Sort: SortCreatedAsc, TierMode: TierBoth},
	} {
		want, err := backing.MemStore.List(query)
		if err != nil {
			t.Fatal(err)
		}
		for reader, list := range map[string]func(ListQuery) ([]Bead, error){"cache": cache.List, "store": backing.MemStore.List} {
			got, err := ListWithMail(list, query)
			if err != nil {
				t.Fatalf("%s over the %s: %v", name, reader, err)
			}
			ids := func(rows []Bead) []string {
				var out []string
				for _, b := range rows {
					out = append(out, b.ID)
				}
				return out
			}
			if !slices.Equal(ids(got), ids(want)) {
				t.Errorf("%s over the %s = %v, want %v", name, reader, ids(got), ids(want))
			}
		}
	}

	// Mail that cannot be read makes the answer a partial one; it hides no work.
	broken := errors.New("store down")
	rows, err := ListWithMail(func(query ListQuery) ([]Bead, error) {
		if query.Type == "message" {
			return nil, broken
		}
		return cache.List(query)
	}, ListQuery{Status: "open", TierMode: TierBoth})
	if len(rows) != 1 || !IsPartialResult(err) || !errors.Is(err, broken) {
		t.Errorf("with unreadable mail = %v, %v; want the ticket and a partial result", rows, err)
	}
}

// A reader that walks the general list page by page sees every open row once, in
// order, and the total on each page, and reads of the mail what the pages show.
func TestListPageWithMailReadsThePagesShareOfTheMail(t *testing.T) {
	var ledger []Bead
	for i := range 300 {
		b := Bead{ID: fmt.Sprintf("gc-%03d", (i*7)%300), Title: "mail", Status: "open", Type: "message", Ephemeral: true}
		b.CreatedAt = mailTestBorn.Add(-time.Duration(i/5) * time.Second) // five of one instant
		if i%10 == 3 {
			b.Type, b.Ephemeral = "task", false
		}
		ledger = append(ledger, b)
	}
	backing := &mailReadLog{MemStore: NewMemStoreFrom(1000, ledger, nil)}
	cache := NewCachingStoreForTest(backing, nil)
	if err := cache.Prime(context.Background()); err != nil {
		t.Fatal(err)
	}
	everything := ListQuery{AllowScan: true, Sort: SortCreatedDesc, TierMode: TierBoth}
	want, err := backing.MemStore.List(everything)
	if err != nil {
		t.Fatal(err)
	}
	const tickets = 30
	for _, limit := range []int{1, 4, 5, 7, 299, 300, 1000} {
		for name, store := range map[string]Store{"cache": cache, "store": backing} {
			var walked []Bead
			var seek *SeekBoundary
			for {
				backing.mails.Store(0)
				rows, left, err := ListPageWithMail(store, everything, seek, limit)
				if err != nil {
					t.Fatal(err)
				}
				if read := backing.mails.Load(); read > int64(3*(limit+1)+10) {
					t.Fatalf("a page of %d read %d mails", limit, read)
				} else if name == "store" && read != 0 {
					t.Fatalf("a store that answered with its mail was asked for %d mails again", read)
				}
				if len(rows)+left != len(want) {
					t.Fatalf("a page of %d over the %s: %d rows and %d left, want %d in all", limit, name, len(rows), left, len(want))
				}
				page := slices.DeleteFunc(rows, func(b Bead) bool { return seek != nil && !seek.After(b, SortCreatedDesc) })
				if more := len(walked)+limit < len(want); more != (len(page) > limit) {
					t.Fatalf("a page of %d over the %s after %d rows: %d rows to show, and there are more: %v", limit, name, len(walked), len(page), more)
				}
				page = page[:min(len(page), limit)]
				if len(page) == 0 {
					break
				}
				walked = append(walked, page...)
				seek = &SeekBoundary{CreatedAt: page[len(page)-1].CreatedAt, ID: page[len(page)-1].ID}
			}
			if !slices.EqualFunc(walked, want, func(a, b Bead) bool { return a.ID == b.ID }) {
				t.Errorf("pages of %d over the %s: walked %d rows, want the %d of the store in its order", limit, name, len(walked), len(want))
			}
		}
	}

	// Mail that the store counted and cannot list is no part of the total.
	rows, left, err := ListPageWithMail(failingMailList{backing}, everything, nil, 5)
	if len(rows) != tickets || left != 0 || !IsPartialResult(err) {
		t.Errorf("with unreadable mail: %d rows, %d left, %v; want the tickets and a partial result", len(rows), left, err)
	}
}

// A mail the store has to skip is missing from the walk, and no other row is.
func TestListPageWithMailWalksPastADamagedMail(t *testing.T) {
	var ledger []Bead
	for i := range 40 {
		ledger = append(ledger, Bead{
			ID: fmt.Sprintf("gc-%02d", i), Title: "mail", Status: "open", Type: "message", Ephemeral: true,
			CreatedAt: mailTestBorn.Add(-time.Duration(i/8) * time.Second),
		})
	}
	store := damagedRowStore{MemStore: NewMemStoreFrom(100, ledger, nil), damaged: "gc-10"}
	var walked []string
	var seek *SeekBoundary
	for {
		rows, left, err := ListPageWithMail(store, ListQuery{AllowScan: true, TierMode: TierBoth}, seek, 5)
		if err != nil && !IsPartialResult(err) {
			t.Fatal(err)
		}
		if len(rows)+left != 40 {
			t.Fatalf("after %d rows: %d and %d left, want the 40 the store counts", len(walked), len(rows), left)
		}
		rows = rows[:min(len(rows), 5)]
		if len(rows) == 0 {
			break
		}
		for _, b := range rows {
			walked = append(walked, b.ID)
		}
		seek = &SeekBoundary{CreatedAt: rows[len(rows)-1].CreatedAt, ID: rows[len(rows)-1].ID}
	}
	if len(walked) != 39 || slices.Contains(walked, "gc-10") || len(slices.Compact(slices.Sorted(slices.Values(walked)))) != 39 {
		t.Errorf("walked %d rows %v, want the 39 whole ones once each", len(walked), walked)
	}
}

// damagedRowStore answers as the native store does over one row it cannot decode:
// untyped lists leave mail out, as a cache's do, and a list of mail that holds the
// row lacks it and says so.
type damagedRowStore struct {
	*MemStore
	damaged string
}

func (s damagedRowStore) Count(_ context.Context, query ListQuery, _ ...string) (int, error) {
	rows, err := s.MemStore.List(query)
	return len(rows), err
}

func (s damagedRowStore) List(query ListQuery) ([]Bead, error) {
	if query.Type == "" {
		query.ExcludeTypes = []string{"message"}
	}
	rows, err := s.MemStore.List(query)
	whole := slices.DeleteFunc(slices.Clone(rows), func(b Bead) bool { return b.ID == s.damaged })
	if len(whole) < len(rows) {
		err = &PartialResultError{Op: "list", Err: errors.New("one row skipped")}
	}
	return whole, err
}

// failingMailList is a store whose untyped lists leave mail out, as a cache's do,
// and which can count its mail but not list it.
type failingMailList struct{ *mailReadLog }

func (s failingMailList) List(query ListQuery) ([]Bead, error) {
	if query.Type == "message" {
		return nil, errors.New("store down")
	}
	query.ExcludeTypes = []string{"message"}
	return s.mailReadLog.List(query)
}

// What this process does to a mail is announced as before: once, by the write.
func TestOwnMailWritesAreStillAnnounced(t *testing.T) {
	cache, _, said := newMailTestCache(t)
	created, err := cache.Create(Bead{Title: "new", Type: "message", Assignee: "worker"})
	if err != nil {
		t.Fatal(err)
	}
	if err := cache.Update(created.ID, UpdateOpts{Labels: []string{"read"}}); err != nil {
		t.Fatal(err)
	}
	if err := cache.Close(created.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := cache.CloseAll([]string{mailTestUnread, mailTestRead}, nil); err != nil {
		t.Fatal(err)
	}
	if err := cache.Delete(mailTestThread); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"bead.created " + created.ID, "bead.updated " + created.ID, "bead.closed " + created.ID,
		"bead.closed " + mailTestRead, "bead.closed " + mailTestUnread, "bead.deleted " + mailTestThread,
	}
	got := said.taken()
	slices.Sort(got[3:5])
	if !slices.Equal(got, want) {
		t.Errorf("announced\n  %v\nwant\n  %v", got, want)
	}
	cache.runReconciliation()
	if again := said.taken(); len(again) != 0 {
		t.Errorf("the pass announced them again: %v", again)
	}
}

// A ticket that waits for a mail is freed by the event that the mail closed, and a
// new or changed mail costs no ticket its verdict.
func TestMailEventsAndTicketsThatWaitForMail(t *testing.T) {
	blocked := true
	for _, tc := range []struct {
		event, status string
		cleared       bool
	}{
		{"bead.created", "open", false},
		{"bead.updated", "open", false},
		{"bead.updated", "closed", true},
		{"bead.closed", "closed", true},
		{"bead.deleted", "open", true},
	} {
		t.Run(tc.event+" "+tc.status, func(t *testing.T) {
			cache, backing, _ := newMailTestCache(t)
			cache.mu.Lock()
			waiting := cache.beads[mailTestTask]
			waiting.IsBlocked = &blocked
			cache.beads[mailTestTask] = waiting
			cache.deps[mailTestTask] = []Dep{{IssueID: mailTestTask, DependsOnID: mailTestUnread, Type: "blocks"}}
			cache.mu.Unlock()
			mail, err := backing.MemStore.Get(mailTestUnread)
			if err != nil {
				t.Fatal(err)
			}
			mail.Status = tc.status
			payload, err := EncodeBeadEventPayload(mail)
			if err != nil {
				t.Fatal(err)
			}
			backing.taken()

			cache.ApplyEvent(tc.event, payload)

			cache.mu.RLock()
			verdict := cache.beads[mailTestTask].IsBlocked
			complete := cache.depsComplete
			cache.mu.RUnlock()
			if cleared := verdict == nil; cleared != tc.cleared {
				t.Errorf("the ticket's verdict was cleared: %v, want %v", cleared, tc.cleared)
			}
			if !complete {
				t.Error("the event of a mail left the cached edges incomplete")
			}
			if reads := backing.taken(); len(reads) != 0 {
				t.Errorf("the event of a mail read the store: %v", reads)
			}
		})
	}
}

// A ticket whose type another process changed to mail leaves the cache as a
// change, never as a close.
func TestTicketThatBecomesMailLeavesTheCache(t *testing.T) {
	cache, backing, said := newMailTestCache(t)
	message := "message"
	if err := backing.Update(mailTestTask, UpdateOpts{Type: &message}); err != nil {
		t.Fatal(err)
	}
	cache.runReconciliation()
	if got := said.taken(); !slices.Equal(got, []string{"bead.updated " + mailTestTask}) {
		t.Errorf("announced %v, want one update", got)
	}
	if held := heldMail(cache); len(held) != 0 {
		t.Errorf("the cache holds mail %v", held)
	}
	cache.runReconciliation()
	if got := said.taken(); len(got) != 0 {
		t.Errorf("the next pass announced %v", got)
	}
}

// A mail that a live list read just before this process changed it stays in the
// answer; one this process deleted meanwhile does not come back.
func TestLiveListKeepsMailChangedMeanwhile(t *testing.T) {
	for _, tc := range []struct {
		name  string
		write func(*CachingStore) error
		stays bool
	}{
		{"marked read", func(c *CachingStore) error { return c.Update(mailTestUnread, UpdateOpts{Labels: []string{"read"}}) }, true},
		{"deleted", func(c *CachingStore) error { return c.Delete(mailTestUnread) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			racing := &racingListStore{MemStore: NewMemStoreFrom(100, mailTestRows(), nil)}
			cache := NewCachingStoreForTest(racing, nil)
			if err := cache.Prime(context.Background()); err != nil {
				t.Fatal(err)
			}
			racing.afterList = func() {
				racing.afterList = nil
				if err := tc.write(cache); err != nil {
					t.Error(err)
				}
			}
			rows, err := cache.List(ListQuery{Status: "open", Live: true, TierMode: TierBoth})
			if err != nil {
				t.Fatal(err)
			}
			there := slices.ContainsFunc(rows, func(b Bead) bool { return b.ID == mailTestUnread })
			if there != tc.stays {
				t.Errorf("the mail is in the answer: %v, want %v", there, tc.stays)
			}
			if held := heldMail(cache); len(held) != 0 {
				t.Errorf("the cache holds mail %v", held)
			}
		})
	}
}

// A mail that another writer changes while a marked row is read again is there.
func TestGetKeepsMailChangedMeanwhile(t *testing.T) {
	racing := &racingListStore{MemStore: NewMemStoreFrom(100, mailTestRows(), nil)}
	cache := NewCachingStoreForTest(racing, nil)
	if err := cache.Prime(context.Background()); err != nil {
		t.Fatal(err)
	}
	cache.mu.Lock()
	cache.markDirtyLocked(mailTestUnread)
	cache.mu.Unlock()
	racing.afterGet = func() {
		racing.afterGet = nil
		if err := cache.SetMetadata(mailTestUnread, "k", "v"); err != nil {
			t.Error(err)
		}
	}
	if got, err := cache.Get(mailTestUnread); err != nil || got.ID != mailTestUnread {
		t.Errorf("Get = %+v, %v; want the mail", got, err)
	}
}

// racingListStore runs afterList and afterGet between a read and its answer.
type racingListStore struct {
	*MemStore
	afterList, afterGet func()
}

func (s *racingListStore) Get(id string) (Bead, error) {
	b, err := s.MemStore.Get(id)
	if s.afterGet != nil {
		s.afterGet()
	}
	return b, err
}

func (s *racingListStore) List(query ListQuery) ([]Bead, error) {
	rows, err := s.MemStore.List(query)
	if s.afterList != nil {
		s.afterList()
	}
	return rows, err
}
