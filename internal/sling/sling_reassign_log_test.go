package sling

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/agentutil"
	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/runtime"
)

// bdProgram stands in for the bd program with one ticket. It keeps the status as
// it was written, which a BdStore read turns into Gas City's three, and refuses an
// update whose guards do not match the ticket, as bd does.
type bdProgram struct {
	t      *testing.T
	guards string // what `bd update --help` names
	row    bdProgramRow
}

type bdProgramRow struct {
	ID         string            `json:"id"`
	Title      string            `json:"title"`
	Status     string            `json:"status"`
	IssueType  string            `json:"issue_type"`
	Assignee   string            `json:"assignee"`
	DeferUntil *time.Time        `json:"defer_until,omitempty"`
	Metadata   map[string]string `json:"metadata,omitempty"`
	Revision   int64             `json:"revision,omitempty"`
}

func (p *bdProgram) run(_, _ string, args ...string) ([]byte, error) {
	switch {
	case slices.Contains(args, "--help"):
		return []byte(p.guards), nil
	case slices.Contains(args, "show") && slices.Contains(args, p.row.ID):
		return json.Marshal([]bdProgramRow{p.row})
	case slices.Contains(args, "update"):
		return nil, p.update(args[slices.Index(args, "update")+1:])
	}
	return []byte("[]"), nil
}

func (p *bdProgram) update(args []string) error {
	next := p.row
	next.Metadata = maps.Clone(p.row.Metadata)
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--json", p.row.ID:
			continue
		}
		if i+1 == len(args) {
			p.t.Fatalf("bd update %q: %s has no value", args, args[i])
		}
		value := args[i+1]
		refused := false
		switch args[i] {
		case "--if-revision":
			refused = value != strconv.FormatInt(p.row.Revision, 10)
		case "--if-status":
			refused = value != p.row.Status
		case "--if-assignee":
			refused = value != p.row.Assignee
		case "--status":
			next.Status = value
		case "--assignee":
			next.Assignee = value
		case "--set-metadata":
			key, v, _ := strings.Cut(value, "=")
			next.Metadata[key] = v
		default:
			p.t.Fatalf("bd update %q: unexpected %s", args, args[i])
		}
		if refused {
			return assignmentGuardExit{}
		}
		i++
	}
	if p.row.Revision != 0 {
		next.Revision++
	}
	p.row = next
	return nil
}

// loggedValues reads one line of a reassign log back: every field it names and the
// value that field had.
func loggedValues(t *testing.T, line string) map[string]string {
	t.Helper()
	values := make(map[string]string)
	for rest := line; ; {
		before, after, found := strings.Cut(rest, "=")
		if !found {
			return values
		}
		key := before[strings.LastIndexByte(before, ' ')+1:]
		quoted, err := strconv.QuotedPrefix(after)
		if err != nil {
			t.Fatalf("line %q: the value of %s is not quoted: %v", line, key, err)
		}
		value, err := strconv.Unquote(quoted)
		if err != nil {
			t.Fatalf("line %q: the value of %s: %v", line, key, err)
		}
		if _, twice := values[key]; twice {
			t.Errorf("line %q names %s twice", line, key)
		}
		values[key], rest = value, after[len(quoted):]
	}
}

// reassignStores opens every kind of store a ticket can lie in, each with the given
// ticket. A bd store reads blocked and deferred as open.
func reassignStores() map[string]func(*testing.T, beads.Bead) (beads.Store, string) {
	inStore := func(open func(*testing.T) (beads.Store, error)) func(*testing.T, beads.Bead) (beads.Store, string) {
		return func(t *testing.T, ticket beads.Bead) (beads.Store, string) {
			store, err := open(t)
			if err != nil {
				t.Fatal(err)
			}
			if closer, ok := store.(interface{ CloseStore() error }); ok {
				t.Cleanup(func() {
					if err := closer.CloseStore(); err != nil {
						t.Errorf("closing the store: %v", err)
					}
				})
			}
			created, err := store.Create(ticket)
			if err != nil {
				t.Fatal(err)
			}
			if err := store.Update(created.ID, beads.UpdateOpts{Status: &ticket.Status}); err != nil {
				t.Fatal(err)
			}
			return store, created.ID
		}
	}
	inBd := func(guards string, revision int64, cached bool) func(*testing.T, beads.Bead) (beads.Store, string) {
		return func(t *testing.T, ticket beads.Bead) (beads.Store, string) {
			bd := &bdProgram{t: t, guards: guards, row: bdProgramRow{
				ID: "bd-42", Title: ticket.Title, Status: ticket.Status, IssueType: ticket.Type, Assignee: ticket.Assignee,
				DeferUntil: ticket.DeferUntil, Metadata: maps.Clone(ticket.Metadata), Revision: revision,
			}}
			t.Cleanup(func() {
				if bd.row.Status != "open" {
					t.Errorf("bd still holds the ticket as %q, want it open", bd.row.Status)
				}
			})
			var store beads.Store = beads.NewBdStore("/city", bd.run)
			if cached {
				store = beads.NewCachingStoreForTest(store, nil)
			}
			return store, bd.row.ID
		}
	}
	return map[string]func(*testing.T, beads.Bead) (beads.Store, string){
		"memory": inStore(func(*testing.T) (beads.Store, error) { return beads.NewMemStore(), nil }),
		"file": inStore(func(t *testing.T) (beads.Store, error) {
			return beads.OpenFileStore(fsys.OSFS{}, filepath.Join(t.TempDir(), "beads.json"))
		}),
		"sqlite":                     inStore(func(t *testing.T) (beads.Store, error) { return beads.OpenSQLiteStore(t.TempDir()) }),
		"bd, revision":               inBd("--if-revision", 7, false),
		"bd, status and assignee":    inBd("--if-assignee --if-status", 0, false),
		"bd behind a cache":          inBd("--if-revision", 7, true),
		"older bd behind a cache":    inBd("--if-assignee --if-status", 0, true),
		"policy wrapper around a bd": wrapped(inBd("--if-revision", 7, false)),
	}
}

// wrapped puts a store behind a wrapper that names it as the store its writes go to.
func wrapped(open func(*testing.T, beads.Bead) (beads.Store, string)) func(*testing.T, beads.Bead) (beads.Store, string) {
	return func(t *testing.T, ticket beads.Bead) (beads.Store, string) {
		store, id := open(t, ticket)
		return revisionWrapper{beads.WorkStore{Store: store}}, id
	}
}

type revisionWrapper struct{ beads.WorkStore }

func (w revisionWrapper) ConditionalWriterHandle() (beads.ConditionalWriter, bool) {
	return beads.ConditionalWriterFor(w.Store)
}

// heldTicketRecord is all a --reassign to another lane takes from a ticket: the
// route, the nine park and start fields and the ended run's ten fields. Several
// values hold what a line of text could lose.
func heldTicketRecord() map[string]string {
	record := map[string]string{
		beadmeta.RoutedToMetadataKey:          "rig/old \"one\"\nlane",
		beadmeta.ParkedAtMetadataKey:          "2026-12-27T20:00:00Z",
		beadmeta.ParkReasonMetadataKey:        "start failed: says \"no\"\nand again; cleared status=\"open\"",
		beadmeta.ParkFailuresMetadataKey:      "3",
		beadmeta.ParkMailFailedMetadataKey:    "exit 1\r\n\ttab \\ backslash",
		beadmeta.StartFailuresMetadataKey:     "2",
		beadmeta.StartPendingSinceMetadataKey: "2026-12-27T19:58:00Z",
		beadmeta.StartFailedAtMetadataKey:     "2026-12-27T19:59:00Z",
		beadmeta.StartFailureMetadataKey:      " spaces kept, ünïcode too ",
		beadmeta.StartBackoffUntilMetadataKey: "2026-12-27T20:30:00Z",
	}
	for _, key := range RunRecordMetadataKeys {
		record[key] = endedRunRecord()[key]
	}
	record[beadmeta.FailureReasonMetadataKey] = "line one\nsays \"no\""
	return record
}

// Everything a --reassign takes from a ticket can be read back from its reassign
// log exactly as it stood: the holder, a blocked or deferred status, the route the
// sling writes over, the park and start fields and the ended run's record. What
// the release leaves on the ticket is what it always left.
func TestReassignLogReadsBackEverythingTheReleaseTakes(t *testing.T) {
	const (
		holder  = `the "old" holder`
		earlier = `2026-12-01T00:00:00Z reassigned by sess-earlier; cleared assignee="somebody"`
	)
	expired := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for name, open := range reassignStores() {
		for _, hold := range []struct {
			name, status string
			deferUntil   *time.Time
		}{
			{name: "blocked", status: "blocked"},
			{name: "deferred", status: "deferred"},
			{name: "deferred until a time that is over", status: "deferred", deferUntil: &expired},
		} {
			t.Run(name+"/"+hold.name, func(t *testing.T) {
				since, taken := time.Now(), heldTicketRecord()
				metadata := maps.Clone(taken)
				metadata[beadmeta.ReassignLogMetadataKey] = earlier
				metadata["unrelated"] = "keep"
				store, id := open(t, beads.Bead{
					Title: "work", Type: "task", Status: hold.status, Assignee: holder, DeferUntil: hold.deferUntil, Metadata: metadata,
				})
				deps := testDeps(&config.City{Workspace: config.Workspace{Name: "test"}}, runtime.NewFake(), newFakeRunner().run)
				deps.Store, deps.Router, deps.Actor = store, storeRouter{store}, "sess-caller"
				opts := testOpts(config.Agent{Name: "worker", MaxActiveSessions: intPtr(1)}, id)
				opts.Reassign, opts.NoConvoy = true, true

				if _, err := DoSling(opts, deps, store); err != nil {
					t.Fatalf("DoSling: %v", err)
				}

				got, err := store.Get(id)
				if err != nil {
					t.Fatal(err)
				}
				log := got.Metadata[beadmeta.ReassignLogMetadataKey]
				line, kept := strings.CutPrefix(log, earlier+"\n")
				if !kept || strings.Contains(line, "\n") {
					t.Fatalf("reassign log = %q, want the earlier line and one more", log)
				}
				stamp, rest, _ := strings.Cut(line, " ")
				if at, err := time.Parse(time.RFC3339, stamp); err != nil || at.Before(since.Truncate(time.Second)) || at.After(time.Now()) {
					t.Errorf("time %q is not the time of the reassignment (%v)", stamp, err)
				}
				if !strings.HasPrefix(rest, "reassigned by sess-caller; ") {
					t.Errorf("line %q does not name who reassigned the ticket", line)
				}
				want := maps.Clone(taken)
				want["assignee"], want["status"] = holder, hold.status
				if values := loggedValues(t, line); !maps.Equal(values, want) {
					for _, key := range slices.Sorted(maps.Keys(want)) {
						if value, ok := values[key]; !ok || value != want[key] {
							t.Errorf("%s reads back as %q (in the log: %v), want %q", key, value, ok, want[key])
						}
						delete(values, key)
					}
					if len(values) > 0 {
						t.Errorf("the line names what was not on the ticket: %q", values)
					}
				}

				if got.Assignee != "" || got.Status != "open" || !beads.IsReadyCandidate(got, time.Now()) {
					t.Errorf("ticket = status %q assignee %q, want it open, free and ready", got.Status, got.Assignee)
				}
				left := maps.Clone(got.Metadata)
				maps.DeleteFunc(left, func(_, value string) bool { return value == "" })
				if wantLeft := (beads.StringMap{
					beadmeta.RoutedToMetadataKey: "worker", beadmeta.ReassignLogMetadataKey: log, "unrelated": "keep",
				}); !reflect.DeepEqual(left, wantLeft) {
					t.Errorf("metadata after the release = %q, want %q", left, wantLeft)
				}
			})
		}
	}
}

// slotRouter writes the route as the built-in router does for a slot of a pool: the
// pool's own.
type slotRouter struct {
	store beads.Store
	cfg   *config.City
}

func (r slotRouter) Route(_ context.Context, req RouteRequest) error {
	return r.store.SetMetadata(req.BeadID, beadmeta.RoutedToMetadataKey, agentutil.NormalizePoolRouteTarget(r.cfg, req.Target))
}

// The route is kept when the sling writes another one over it, and only then.
func TestReassignLogKeepsARouteThatIsWrittenOver(t *testing.T) {
	pool := config.Agent{Name: "pool", MinActiveSessions: intPtr(0), MaxActiveSessions: intPtr(3)}
	slot := pool
	slot.Name, slot.PoolName = "pool-2", "pool"
	for name, tc := range map[string]struct {
		target config.Agent
		route  string
		want   []string
	}{
		"another lane":              {config.Agent{Name: "worker", MaxActiveSessions: intPtr(1)}, "elsewhere", []string{`reassigned by sess-caller; old route gc.routed_to="elsewhere"`}},
		"the same lane":             {config.Agent{Name: "worker", MaxActiveSessions: intPtr(1)}, "worker", nil},
		"the pool, by a slot of it": {slot, "pool", nil},
		"no route":                  {config.Agent{Name: "worker", MaxActiveSessions: intPtr(1)}, "", nil},
	} {
		for _, target := range []string{"wk-1", "cv-1"} {
			t.Run(name+", "+target, func(t *testing.T) {
				since := time.Now()
				store := beads.NewMemStoreFrom(0, []beads.Bead{
					{ID: "cv-1", Title: "convoy", Type: "convoy", Status: "open"},
					{ID: "wk-1", Title: "work", Type: "task", Status: "open", ParentID: "cv-1", Metadata: map[string]string{beadmeta.RoutedToMetadataKey: tc.route}},
				}, []beads.Dep{{IssueID: "wk-1", DependsOnID: "cv-1", Type: "parent-child"}})
				deps := testDeps(&config.City{Workspace: config.Workspace{Name: "test"}, Agents: []config.Agent{pool}}, runtime.NewFake(), newFakeRunner().run)
				deps.Store, deps.Router, deps.Actor = store, slotRouter{store, deps.Cfg}, "sess-caller"
				opts := testOpts(tc.target, target)
				opts.Reassign, opts.NoConvoy = true, true
				for range 2 {
					if _, err := DoSlingBatch(opts, deps, store); err != nil {
						t.Fatalf("DoSlingBatch: %v", err)
					}
					if got := reassignLogLines(t, store, "wk-1", since); !slices.Equal(got, tc.want) {
						t.Fatalf("reassign log = %q, want %q", got, tc.want)
					}
				}
			})
		}
	}
}

// A lane's own sling_query can write any route, or none, so whatever route the ticket
// has counts as lost, the lane's own name too. A route that stays in place is named
// once.
func TestReassignLogKeepsTheRouteBeforeALanesOwnSlingQuery(t *testing.T) {
	since := time.Now()
	store := beads.NewMemStoreFrom(0, []beads.Bead{
		{ID: "wk-1", Title: "work", Type: "task", Status: "open", Metadata: map[string]string{beadmeta.RoutedToMetadataKey: "worker"}},
	}, nil)
	deps := testDeps(&config.City{Workspace: config.Workspace{Name: "test"}}, runtime.NewFake(), func(string, string, map[string]string) (string, error) {
		return "", store.SetMetadata("wk-1", beadmeta.RoutedToMetadataKey, "worker-queue")
	})
	deps.Store, deps.Actor = store, "sess-caller"
	opts := testOpts(config.Agent{Name: "worker", MaxActiveSessions: intPtr(1), SlingQuery: "route-by-hand {}"}, "wk-1")
	opts.Reassign, opts.NoConvoy = true, true
	first := `reassigned by sess-caller; old route gc.routed_to="worker"`
	second := `reassigned by sess-caller; old route gc.routed_to="worker-queue"`
	for _, want := range [][]string{{first}, {first, second}, {first, second}} {
		if _, err := DoSling(opts, deps, store); err != nil {
			t.Fatalf("DoSling: %v", err)
		}
		if got := reassignLogLines(t, store, "wk-1", since); !slices.Equal(got, want) {
			t.Fatalf("reassign log = %q, want %q", got, want)
		}
	}
}

// A sling whose route write fails leaves the old route on the ticket. A further
// --reassign adds no line for that same route alone.
func TestReassignLogNamesARouteThatStaysOnlyOnce(t *testing.T) {
	since := time.Now()
	store := beads.NewMemStoreFrom(0, []beads.Bead{
		{ID: "wk-1", Title: "work", Type: "task", Status: "open", Metadata: map[string]string{beadmeta.RoutedToMetadataKey: "elsewhere"}},
	}, nil)
	deps := testDeps(&config.City{Workspace: config.Workspace{Name: "test"}}, runtime.NewFake(), newFakeRunner().run)
	deps.Store, deps.Router, deps.Actor = store, failingRouter{}, "sess-caller"
	opts := testOpts(config.Agent{Name: "worker", MaxActiveSessions: intPtr(1)}, "wk-1")
	opts.Reassign, opts.NoConvoy = true, true
	reassign := func() {
		t.Helper()
		if _, err := DoSling(opts, deps, store); err == nil {
			t.Fatal("DoSling succeeded over a failing route write")
		}
	}

	want := []string{`reassigned by sess-caller; old route gc.routed_to="elsewhere"`}
	for range 3 {
		reassign()
		if got := reassignLogLines(t, store, "wk-1", since); !slices.Equal(got, want) {
			t.Fatalf("reassign log = %q, want %q", got, want)
		}
	}

	holder := "next holder"
	if err := store.Update("wk-1", beads.UpdateOpts{Assignee: &holder}); err != nil {
		t.Fatal(err)
	}
	reassign()
	want = append(want, fmt.Sprintf(`reassigned by sess-caller; cleared assignee=%q; old route gc.routed_to="elsewhere"`, holder))
	if got := reassignLogLines(t, store, "wk-1", since); !slices.Equal(got, want) {
		t.Fatalf("reassign log = %q, want %q", got, want)
	}
}

// When the ticket's own status cannot be read, the release stops before it writes
// anything: it never clears a hold it cannot name.
func TestReassignWithAnUnreadableStatusWritesNothing(t *testing.T) {
	down := errors.New("ledger unavailable")
	for _, guards := range []string{"--if-revision", "--if-assignee --if-status"} {
		t.Run(guards, func(t *testing.T) {
			bd := &bdProgram{t: t, guards: guards, row: bdProgramRow{
				ID: "bd-42", Title: "work", Status: "blocked", IssueType: "task", Assignee: "human", Metadata: map[string]string{}, Revision: 7,
			}}
			before, reads := bd.row, 0
			store := beads.NewBdStore("/city", func(dir, name string, args ...string) ([]byte, error) {
				if slices.Contains(args, "show") {
					if reads++; reads > 1 {
						return nil, down
					}
				}
				return bd.run(dir, name, args...)
			})
			read, err := store.Get(bd.row.ID)
			if err != nil {
				t.Fatal(err)
			}
			if err := reopenForReassignInStore(store, bd.row.ID, read, "worker", "sess-caller"); !errors.Is(err, down) {
				t.Errorf("release = %v, want the failed read", err)
			}
			if !reflect.DeepEqual(bd.row, before) {
				t.Errorf("ticket after the refused release = %+v, want %+v", bd.row, before)
			}
		})
	}
}
