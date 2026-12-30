package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/mail"
	"github.com/gastownhall/gascity/internal/mail/beadmail"
)

func mailRouteLedger() *beads.MemStore {
	at := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	rows := []beads.Bead{
		{ID: "gc-1", Title: "ticket", Status: "open", Type: "task", Assignee: "worker", CreatedAt: at.Add(-90 * time.Second)},
		{ID: "gc-2", Title: "done", Status: "closed", Type: "task", CreatedAt: at.Add(-time.Hour)},
	}
	for i := range 6 {
		b := beads.Bead{
			ID: fmt.Sprintf("gc-%d", 10+i), Title: "mail", Status: "open", Type: "message", From: "sender", Assignee: "worker",
			Ephemeral: true, Labels: []string{"thread:t1"}, CreatedAt: at.Add(-time.Duration(i) * time.Minute),
		}
		switch i {
		case 1:
			b.Labels = append(b.Labels, "read")
			b.Metadata = map[string]string{mail.ReadMetadataKey: "true"}
		case 5:
			b.Status = "closed"
		}
		rows = append(rows, b)
	}
	return beads.NewMemStoreFrom(100, rows, nil)
}

// The mail routes and the general bead list answer through a controller's cache,
// which holds no mail, as they do over the store itself, also after another process
// changed the mail.
func TestMailRoutesAnswerThroughTheCacheAsFromTheStore(t *testing.T) {
	paths := []string{
		"/mail?agent=worker", "/mail?agent=worker&status=all", "/mail?agent=worker&status=all&limit=2", "/mail/count?agent=worker",
		"/mail/thread/t1", "/mail/gc-10", "/mail/gc-11", "/mail/gc-15", "/mail/gc-1", "/mail/gc-99",
		"/beads", "/beads?limit=2", "/beads?assignee=worker", "/beads?status=open", "/beads?label=thread:t1", "/beads?type=message",
		"/beads?type=task", "/beads?all=true", "/bead/gc-10",
	}
	ledger := &countingLedger{MemStore: mailRouteLedger()}
	cache := beads.NewCachingStoreForTest(ledger, nil)
	if err := cache.Prime(context.Background()); err != nil {
		t.Fatal(err)
	}
	answers := func(store beads.Store) map[string]string {
		state := newFakeState(t)
		state.stores = map[string]beads.Store{"myrig": store}
		state.cityBeadStore = store
		state.cityMailProv = beadmail.New(store)
		handler := newTestCityHandler(t, state)
		get := func(path string) (int, map[string]any) {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequest("GET", cityURL(state, path), nil))
			var body map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("GET %s: %v in %s", path, err, rec.Body.String())
			}
			// Only the cache projects a ticket's readiness.
			items, _ := body["items"].([]any)
			for _, item := range items {
				if row, ok := item.(map[string]any); ok {
					delete(row, "is_blocked")
				}
			}
			return rec.Code, body
		}
		out := make(map[string]string)
		for _, path := range paths {
			code, body := get(path)
			line, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			out[path] = fmt.Sprintf("%d %s", code, line)
			// Follow a cut list to its end.
			for next, _ := body["next_cursor"].(string); next != ""; next, _ = body["next_cursor"].(string) {
				_, body = get(path + "&cursor=" + next)
				if line, err = json.Marshal(body); err != nil {
					t.Fatal(err)
				}
				out[path] += "\n" + string(line)
			}
		}
		return out
	}
	compare := func(when string) {
		t.Helper()
		want, got := answers(ledger), answers(cache)
		for _, path := range paths {
			if got[path] != want[path] {
				t.Errorf("%s, GET %s: through the cache\n  %s\nfrom the store\n  %s", when, path, got[path], want[path])
			}
		}
	}
	compare("at first")
	ledger.cannotCount = true
	compare("over a store that cannot count")
	ledger.cannotCount = false

	other := beadmail.New(ledger)
	if _, err := other.Send("sender", "worker", "new", "body"); err != nil {
		t.Fatal(err)
	}
	if err := other.MarkRead("gc-10"); err != nil {
		t.Fatal(err)
	}
	if err := other.Archive("gc-12"); err != nil {
		t.Fatal(err)
	}
	compare("after another process")
}

// Mail that cannot be read leaves the general list a partial answer with its work.
func TestBeadListIsPartialWhenItsMailCannotBeRead(t *testing.T) {
	state := newFakeState(t)
	ledger := mailRouteLedger()
	store := &unreadableMailStore{MemStore: ledger}
	cache := beads.NewCachingStoreForTest(store, nil)
	if err := cache.Prime(context.Background()); err != nil {
		t.Fatal(err)
	}
	state.stores = map[string]beads.Store{"myrig": cache}
	rec := httptest.NewRecorder()
	newTestCityHandler(t, state).ServeHTTP(rec, httptest.NewRequest("GET", cityURL(state, "/beads"), nil))
	var body struct {
		Items         []beads.Bead `json:"items"`
		Partial       bool         `json:"partial"`
		PartialErrors []string     `json:"partial_errors"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	ids := make([]string, 0, len(body.Items))
	for _, b := range body.Items {
		ids = append(ids, b.ID)
	}
	if rec.Code != 200 || !body.Partial || len(body.PartialErrors) != 1 || !slices.Equal(ids, []string{"gc-1"}) {
		t.Errorf("GET /beads = %d, partial %v %v, items %v; want the ticket and a partial answer", rec.Code, body.Partial, body.PartialErrors, ids)
	}
}

// countingLedger counts as the native store does.
type countingLedger struct {
	*beads.MemStore
	cannotCount bool
}

func (s *countingLedger) Count(_ context.Context, query beads.ListQuery, excludeTypes ...string) (int, error) {
	if s.cannotCount || query.Status == "open" || len(excludeTypes) > 0 {
		return 0, beads.ErrCountUnsupported
	}
	rows, err := s.List(query)
	return len(rows), err
}

type unreadableMailStore struct{ *beads.MemStore }

func (s *unreadableMailStore) List(query beads.ListQuery) ([]beads.Bead, error) {
	if query.Type == "message" {
		return nil, fmt.Errorf("listing mail: store down")
	}
	return s.MemStore.List(query)
}
