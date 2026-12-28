package beads

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	beadslib "github.com/steveyegge/beads"
)

// edgeVerdictRows are a waiter and what it waits on, as bd keeps them.
func edgeVerdictRows() []*beadslib.Issue {
	row := func(id string, status beadslib.Status, edges ...*beadslib.Dependency) *beadslib.Issue {
		for _, dep := range edges {
			dep.IssueID = id
		}
		return &beadslib.Issue{ID: id, Title: id, IssueType: beadslib.TypeTask, Status: status, Dependencies: edges}
	}
	edge := func(typ, target, metadata string) *beadslib.Dependency {
		return &beadslib.Dependency{Type: beadslib.DependencyType(typ), DependsOnID: target, Metadata: metadata}
	}
	under := func(parent string) *beadslib.Dependency { return edge("parent-child", parent, "{}") }
	const pinned = beadslib.Status(bdStatusPinned)
	return []*beadslib.Issue{
		row(
			"w-1", beadslib.StatusOpen,
			edge("blocks", "b-open", ""), edge("blocks", "b-closed", ""), edge("conditional-blocks", "b-pinned", ""), edge("blocks", "other-9", ""),
			edge("waits-for", "s-shut", "{}"), edge("waits-for", "s-done", `{"gate":"all-children"}`),
			edge("waits-for", "s-any", `{"gate":"any-children"}`), edge("waits-for", "s-none", `{"gate":"any-children"}`),
			edge("waits-for", "s-also", `{"gate":"all-children","also_blocks":true}`), edge("waits-for", "s-dotted", "{}"),
			under("p-1"), edge("related", "s-shut-too", ""),
		),
		row("p-1", beadslib.StatusOpen), row("w-2", beadslib.StatusOpen, under("p-1")),
		row("b-open", beadslib.StatusInProgress), row("b-closed", beadslib.StatusClosed), row("b-pinned", pinned),
		row("s-shut", beadslib.StatusClosed), row("s-shut.2", beadslib.StatusOpen, under("s-shut")), row("s-shut.1", beadslib.StatusBlocked, under("s-shut")),
		row("s-done", beadslib.StatusOpen), row("s-done.1", beadslib.StatusClosed, under("s-done")), row("s-done.2", pinned, under("s-done")),
		row("s-any", beadslib.StatusOpen), row("s-any.1", beadslib.StatusClosed, under("s-any")), row("s-any.2", beadslib.StatusOpen, under("s-any")),
		row("s-none", beadslib.StatusOpen), row("s-none.1", pinned, under("s-none")), row("s-none.2", beadslib.StatusOpen, under("s-none")),
		row("s-also", beadslib.StatusOpen), row("s-also.1", beadslib.StatusClosed, under("s-also")),
		// bd's parent filter takes a row for a child by its dotted id, and bd's gate does not.
		row("s-dotted", beadslib.StatusOpen), row("s-dotted.1", beadslib.StatusOpen),
	}
}

// edgeVerdictStorage answers the two searches of a verdict.
type edgeVerdictStorage struct {
	*nativeDoltMemStorage
	find func(ids []string, parent string) []*beadslib.Issue
}

func (s *edgeVerdictStorage) SearchIssues(_ context.Context, _ string, filter beadslib.IssueFilter) ([]*beadslib.Issue, error) {
	if !filter.IncludeDependencies {
		return nil, errors.New("not expected: a search without the edges")
	}
	if filter.ParentID != nil {
		return s.find(nil, *filter.ParentID), nil
	}
	return s.find(filter.IDs, ""), nil
}

func edgeVerdictJSON(t *testing.T, rows []*beadslib.Issue) []byte {
	t.Helper()
	out, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// A verdict is of one edge: neither the parent of the waiter nor another edge is part
// of it, and a target without a row has none.
func TestReadEdgeVerdictsJudgesEachEdgeByBdsRule(t *testing.T) {
	want := map[string]EdgeVerdict{
		"b-open": {Blocks: true}, "b-closed": {}, "b-pinned": {},
		"s-shut": {Blocks: true, OpenChild: "s-shut.1"}, "s-done": {}, "s-any": {}, "s-none": {Blocks: true, OpenChild: "s-none.2"},
		"s-also": {Blocks: true}, "s-dotted": {},
	}
	rows := edgeVerdictRows()
	find := func(ids []string, parent string) []*beadslib.Issue {
		return slices.DeleteFunc(slices.Clone(rows), func(row *beadslib.Issue) bool {
			if parent == "" {
				return !slices.Contains(ids, row.ID)
			}
			return !strings.HasPrefix(row.ID, parent+".")
		})
	}
	metadata := func(t *testing.T, content string) string {
		t.Helper()
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, ".beads"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, ".beads", "metadata.json"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	const list = "list --json --all --include-infra --include-gates --include-templates --limit 0 "
	bd := func(dir, flag string) *BdStore {
		return NewBdStore(dir, func(_, _ string, args ...string) ([]byte, error) {
			asked := strings.Join(args, " ")
			if ids, ok := strings.CutPrefix(asked, flag+list+"--id "); ok {
				return edgeVerdictJSON(t, find(strings.Split(ids, ","), "")), nil
			}
			if parent, ok := strings.CutPrefix(asked, flag+list+"--parent "); ok {
				return edgeVerdictJSON(t, find(nil, parent)), nil
			}
			return nil, errors.New("not expected: bd " + asked)
		})
	}
	native := newNativeDoltStoreForTest(&edgeVerdictStorage{nativeDoltMemStorage: newNativeDoltMemStorage(), find: find})
	embedded := bd(metadata(t, `{"backend":"dolt","dolt_mode":"embedded"}`), "--readonly ")
	for name, store := range map[string]Store{
		"native": native, "cached": WorkStore{NewCachingStoreForTest(WorkStore{native}, nil)},
		"bd": embedded, "bd in a directory of its own": &BeadsLibStore{BdStore: embedded},
		"bd over a proxied server": bd(metadata(t, `{"backend":"dolt","dolt_mode":"proxied-server"}`), ""),
	} {
		got, err := ReadEdgeVerdicts(store, "w-1")
		if err != nil || !maps.Equal(got, want) {
			t.Errorf("%s: verdicts = %+v, %v; want %+v", name, got, err, want)
		}
		if got, err := ReadEdgeVerdicts(store, "w-2"); err != nil || len(got) != 0 {
			t.Errorf("%s: verdicts on a bead without a blocking edge = %+v, %v; want none", name, got, err)
		}
	}

	if got, err := ReadEdgeVerdicts(NewMemStore(), "w-1"); err != nil || got != nil {
		t.Errorf("a store in memory answers %+v, %v; want nothing", got, err)
	}
	cut := errors.New("the read was cut off")
	failing := NewBdStore(t.TempDir(), func(_, _ string, _ ...string) ([]byte, error) { return nil, cut })
	if got, err := ReadEdgeVerdicts(failing, "w-1"); !errors.Is(err, cut) || got != nil {
		t.Errorf("a store that fails the read answers %+v, %v; want the failure", got, err)
	}
}

// A gate's metadata means what it means to bd's SQL (waitsForGateBlockedSQL in the linked
// library's internal/storage/issueops/blocked_state.go), which compares the unquoted text
// of a key: a true and the text "true" are one, and a key counts in its own spelling alone.
func TestReadEdgeVerdictsReadsTheMetadataOfAGateAsBdDoes(t *testing.T) {
	const open, closed, pinned = beadslib.StatusOpen, beadslib.StatusClosed, beadslib.Status(bdStatusPinned)
	both, done := []beadslib.Status{open, closed}, []beadslib.Status{closed}
	for _, tc := range []struct {
		metadata  string
		spawner   beadslib.Status
		children  []beadslib.Status
		want      EdgeVerdict
		undecided bool // the read is an error
	}{
		{`{"also_blocks":"true"}`, open, done, EdgeVerdict{Blocks: true}, false},
		{`{"also_blocks":"true"}`, open, nil, EdgeVerdict{Blocks: true}, false},
		{`{"also_blocks":"true"}`, closed, done, EdgeVerdict{}, false},
		{`{"also_blocks":"true"}`, pinned, done, EdgeVerdict{}, false},
		{`{"gate":"any-children","also_blocks":"true"}`, open, both, EdgeVerdict{Blocks: true}, false},
		{`{"gate":"any-children","also_blocks":"true"}`, closed, both, EdgeVerdict{}, false},
		{`{"gate":"any-children","also_blocks":true}`, open, both, EdgeVerdict{Blocks: true}, false},
		{`{"also_blocks":"false"}`, open, done, EdgeVerdict{}, false},
		{`{"also_blocks":"TRUE"}`, open, done, EdgeVerdict{}, false},
		{`{"also_blocks":1}`, open, done, EdgeVerdict{}, false},
		{`{"also_blocks":null}`, open, done, EdgeVerdict{}, false},
		{`{"Also_Blocks":true}`, open, done, EdgeVerdict{}, false},
		{`{"Gate":"any-children"}`, open, both, EdgeVerdict{Blocks: true, OpenChild: "s.0"}, false},
		{`{"gate":5,"also_blocks":"true"}`, open, done, EdgeVerdict{Blocks: true}, false},
		{`{"gate":5}`, open, both, EdgeVerdict{Blocks: true, OpenChild: "s.0"}, false},
		{`["also_blocks"]`, open, done, EdgeVerdict{}, false},
		{"", open, both, EdgeVerdict{Blocks: true, OpenChild: "s.0"}, false},
		{"not JSON", open, done, EdgeVerdict{}, true},
	} {
		t.Run(fmt.Sprintf("%s, the spawner is %s, children %v", tc.metadata, tc.spawner, tc.children), func(t *testing.T) {
			waiter := &beadslib.Issue{ID: "w", Status: open, Dependencies: []*beadslib.Dependency{{IssueID: "w", DependsOnID: "s", Type: "waits-for", Metadata: tc.metadata}}}
			rows := []*beadslib.Issue{waiter, {ID: "s", Status: tc.spawner}}
			for i, status := range tc.children {
				id := fmt.Sprintf("s.%d", i)
				rows = append(rows, &beadslib.Issue{ID: id, Status: status, Dependencies: []*beadslib.Dependency{{IssueID: id, DependsOnID: "s", Type: beadslib.DepParentChild}}})
			}
			store := newNativeDoltStoreForTest(&edgeVerdictStorage{nativeDoltMemStorage: newNativeDoltMemStorage(), find: func(ids []string, parent string) []*beadslib.Issue {
				return slices.DeleteFunc(slices.Clone(rows), func(row *beadslib.Issue) bool {
					return !slices.Contains(ids, row.ID) && (parent == "" || !strings.HasPrefix(row.ID, parent+"."))
				})
			}})
			got, err := ReadEdgeVerdicts(store, "w")
			if tc.undecided {
				if err == nil || got != nil {
					t.Errorf("verdicts = %+v, %v; want an error and none", got, err)
				}
				return
			}
			if want := map[string]EdgeVerdict{"s": tc.want}; err != nil || !maps.Equal(got, want) {
				t.Errorf("verdicts = %+v, %v; want %+v", got, err, want)
			}
		})
	}
}

// relationlessStore answers the relation read as a backend without one does.
type relationlessStore struct {
	*MemStore
	err error
}

func (s relationlessStore) DepList(string, string) ([]Dep, error) { return nil, s.err }

// The recorded edges are all of them, also one onto a bead of another store, and a read
// that failed is no empty list.
func TestReadRecordedEdgesLeavesNoneOut(t *testing.T) {
	waiter := &beadslib.Issue{ID: "w-1", Status: beadslib.StatusOpen, Dependencies: []*beadslib.Dependency{
		{IssueID: "w-1", DependsOnID: "other-9", Type: beadslib.DepBlocks}, {IssueID: "w-1", DependsOnID: "p-1", Type: beadslib.DepParentChild},
	}}
	want := []Dep{{IssueID: "w-1", DependsOnID: "other-9", Type: "blocks"}, {IssueID: "w-1", DependsOnID: "p-1", Type: "parent-child"}}
	find := func(ids []string, _ string) []*beadslib.Issue {
		if slices.Contains(ids, "w-1") {
			return []*beadslib.Issue{waiter}
		}
		return nil
	}
	cut := errors.New("the read was cut off")
	native := newNativeDoltStoreForTest(&edgeVerdictStorage{nativeDoltMemStorage: newNativeDoltMemStorage(), find: find})
	bd := NewBdStore(t.TempDir(), func(_, _ string, args ...string) ([]byte, error) {
		if args[0] != "list" {
			return nil, errors.New("not expected: bd " + strings.Join(args, " "))
		}
		return edgeVerdictJSON(t, find(args, "")), nil
	})
	for _, tc := range []struct {
		name  string
		store Store
		id    string
		want  []Dep
		err   error
	}{
		{"native", native, "w-1", want, nil},
		{"native, without the bead", native, "w-2", nil, ErrNotFound},
		{"cached", WorkStore{NewCachingStoreForTest(WorkStore{native}, nil)}, "w-1", want, nil},
		{"bd", bd, "w-1", want, nil},
		{"bd, without the bead", bd, "w-2", nil, ErrNotFound},
		{"bd that fails", NewBdStore(t.TempDir(), func(_, _ string, _ ...string) ([]byte, error) { return nil, cut }), "w-1", nil, cut},
		{"in memory", NewMemStoreFrom(1, []Bead{{ID: "w-1", Status: "open"}}, want), "w-1", want, nil},
		{"a store that fails", relationlessStore{NewMemStore(), cut}, "w-1", nil, cut},
		{"a store without the relation read", relationlessStore{NewMemStore(), errors.New(`operation "IssueRelations" not supported`)}, "w-1", nil, nil},
	} {
		if got, err := ReadRecordedEdges(tc.store, tc.id); !errors.Is(err, tc.err) || !slices.Equal(got, tc.want) {
			t.Errorf("%s: edges = %+v, %v; want %+v, %v", tc.name, got, err, tc.want, tc.err)
		}
	}
}
