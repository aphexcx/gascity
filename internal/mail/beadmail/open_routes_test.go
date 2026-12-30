package beadmail

import (
	"errors"
	"reflect"
	"slices"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/mail"
)

// listRecorder records the list queries a provider sends.
type listRecorder struct {
	beads.Store
	queries chan beads.ListQuery
	err     error
}

func (r *listRecorder) List(q beads.ListQuery) ([]beads.Bead, error) {
	r.queries <- q
	if r.err != nil {
		return nil, r.err
	}
	return r.Store.List(q)
}

func routeFixture(t *testing.T) *listRecorder {
	t.Helper()
	store := &listRecorder{Store: beads.NewMemStore(), queries: make(chan beads.ListQuery, 16)}
	for _, m := range []struct {
		title, to string
		labels    []string
		closed    bool
	}{
		{"by id", "gcs-1", nil, false},
		{"by alias", "worker", nil, false},
		{"read", "worker", []string{"read"}, false},
		{"handoff", "gcs-1", []string{mail.AutoHandoffLabel, mail.ArchiveAfterInjectLabel}, false},
		{"read handoff", "gcs-1", []string{"read", mail.AutoHandoffLabel, mail.ArchiveAfterInjectLabel}, false},
		{"archived", "worker", nil, true},
		{"someone else's", "other", nil, false},
	} {
		b, err := store.Create(beads.Bead{Title: m.title, Type: messageBeadType, Assignee: m.to, Labels: m.labels, Ephemeral: true})
		if err != nil {
			t.Fatal(err)
		}
		if m.closed {
			if err := store.Close(b.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	return store
}

func subjects(messages []mail.Message) []string {
	var out []string
	for _, m := range messages {
		out = append(out, m.Subject)
	}
	slices.Sort(out)
	return out
}

func TestOpenRoutesReadsTheMailOfTheseRoutesAlone(t *testing.T) {
	store := routeFixture(t)
	open, err := New(store).OpenRoutes([]string{"gcs-1", "worker", " worker ", ""})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := subjects(open.Unread()), []string{"by alias", "by id", "handoff"}; !slices.Equal(got, want) {
		t.Errorf("Unread = %q, want %q", got, want)
	}
	if got, want := subjects(open.AutoHandoffs()), []string{"handoff"}; !slices.Equal(got, want) {
		t.Errorf("AutoHandoffs = %q, want %q", got, want)
	}
	if got, want := subjects(open.For([]string{"worker"}).Unread()), []string{"by alias"}; !slices.Equal(got, want) {
		t.Errorf("For(worker) = %q, want %q", got, want)
	}
	close(store.queries)
	var asked []string
	for q := range store.queries {
		asked = append(asked, q.Assignee)
		if !q.BDListOnly || q.Type != messageBeadType || q.Status != "open" || len(q.Assignees) != 0 {
			t.Errorf("query = %+v, want one route's open messages in one bd list", q)
		}
	}
	slices.Sort(asked)
	if want := []string{"gcs-1", "worker"}; !slices.Equal(asked, want) {
		t.Errorf("asked for %q, want each route once: %q", asked, want)
	}
}

func TestOpenRoutesReadsManyRoutesInOneList(t *testing.T) {
	store := routeFixture(t)
	open, err := New(store).OpenRoutes([]string{"gcs-1", "worker", "old-name", "older-name"})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := subjects(open.Unread()), []string{"by alias", "by id", "handoff"}; !slices.Equal(got, want) {
		t.Errorf("Unread = %q, want %q", got, want)
	}
	if got := len(store.queries); got != 1 {
		t.Errorf("%d lists, want 1", got)
	}
}

func TestOpenRoutesReportsAFailedRead(t *testing.T) {
	store := routeFixture(t)
	store.err = errors.New("i/o timeout")
	if _, err := New(store).OpenRoutes([]string{"gcs-1", "worker"}); !errors.Is(err, store.err) {
		t.Errorf("err = %v, want the store's", err)
	}
	open, err := New(store).OpenRoutes(nil)
	if err != nil || len(open.Unread()) != 0 {
		t.Errorf("no routes: %v, %v, want nothing and no read", open.Unread(), err)
	}
}

// GetMany answers for each id as Get does, from one list of exactly those ids,
// and leaves out only the ids that list did not return.
func TestGetManyAnswersAsGetInOneRead(t *testing.T) {
	store := beads.NewMemStore()
	p := New(store)
	unread, err := p.Send("a", "b", "", "unread")
	if err != nil {
		t.Fatal(err)
	}
	closed, err := p.Send("a", "b", "", "archived")
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Archive(closed.ID); err != nil {
		t.Fatal(err)
	}
	task, err := store.Create(beads.Bead{Title: "a task", Type: "task"})
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{unread.ID, closed.ID, task.ID, "gc-none"}
	queries := make(chan beads.ListQuery, 4)
	got, err := New(&listRecorder{Store: store, queries: queries}).GetMany(ids)
	if err != nil {
		t.Fatal(err)
	}
	if len(queries) != 1 || !slices.Equal((<-queries).IDs, ids) {
		t.Error("want one list, of the four ids")
	}
	for _, id := range ids[:3] {
		msg, err := p.Get(id)
		if want := (GetResult{Message: msg, Err: err}); !reflect.DeepEqual(got[id], want) {
			t.Errorf("GetMany[%s] = %+v, want Get's %+v", id, got[id], want)
		}
	}
	if err := got[closed.ID].Err; !errors.Is(err, mail.ErrNotFound) {
		t.Errorf("archived message: err = %v, want mail.ErrNotFound", err)
	}
	if answer, ok := got["gc-none"]; ok || len(got) != 3 {
		t.Errorf("%d answers, one for an id the store does not have: %+v", len(got), answer)
	}
	if none, err := New(&listRecorder{Store: store, queries: queries}).GetMany(nil); len(none) != 0 || err != nil || len(queries) != 0 {
		t.Errorf("for no ids: %v, %v after %d lists, want nothing and no list", none, err, len(queries))
	}
}

// twoRowStore holds one id in two rows: an open message, then a closed copy.
type twoRowStore struct{ beads.Store }

func (twoRowStore) List(beads.ListQuery) ([]beads.Bead, error) {
	return []beads.Bead{
		{ID: "gc-1", Type: messageBeadType, Status: "open", Title: "unread"},
		{ID: "gc-1", Type: messageBeadType, Status: "closed", Title: "unread"},
	}, nil
}

func TestGetManyKeepsTheFirstRowOfAnID(t *testing.T) {
	got, err := New(twoRowStore{}).GetMany([]string{"gc-1"})
	if err != nil {
		t.Fatal(err)
	}
	if answer := got["gc-1"]; answer.Err != nil || answer.Message.Subject != "unread" {
		t.Errorf("answer = %+v, want the open message", answer)
	}
}

// One id that is no bead id made a bd-backed store read all it holds.
func TestGetManyAsksABdStoreForBeadIDsAlone(t *testing.T) {
	var asked [][]string
	store := beads.NewBdStore(t.TempDir(), func(_, _ string, args ...string) ([]byte, error) {
		asked = append(asked, args)
		return []byte("[]"), nil
	})
	odd := []string{"gcm-1 gcm-2", "", "-all", "../gcm-3", "gcm-4,gcm-5"}
	if _, err := New(store).GetMany(append(odd, "gcm-1", "gcm-1.2")); err != nil {
		t.Fatal(err)
	}
	if len(asked) != 1 || !slices.Contains(asked[0], "gcm-1,gcm-1.2") {
		t.Errorf("bd was asked %q, want one list of the two ids", asked)
	}
	asked = nil
	if got, err := New(store).GetMany(odd); len(got) != 0 || err != nil || len(asked) != 0 {
		t.Errorf("for no bead id: %v, %v after bd %q, want nothing and no bd", got, err, asked)
	}
}
