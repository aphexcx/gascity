package main

import (
	"bytes"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/fsys"
)

// The tests of this file hold gc dispatch status, gc mail status and gc mail
// sent to the truth about a ticket, a session and a mail in any city, so the
// switch ([dispatch] confirm) is off unless a test says otherwise.

var truthNow = time.Date(2026, 12, 9, 4, 20, 30, 0, time.UTC)

func truthConfig(agents ...config.Agent) *config.City {
	return &config.City{Workspace: config.Workspace{Name: "truth-city"}, Agents: agents}
}

func truthLane(name string) config.Agent {
	return config.Agent{Name: name, Dir: "rig", MaxActiveSessions: intPtr(1)}
}

// truthTicket is an open ticket routed 600 seconds before truthNow.
func truthTicket(id, route string, meta map[string]string) beads.Bead {
	all := map[string]string{
		beadmeta.RoutedToMetadataKey: route,
		dispatchAtMetadataKey:        truthNow.Add(-600 * time.Second).Format(time.RFC3339),
	}
	maps.Copy(all, meta)
	return beads.Bead{ID: id, Title: "ticket " + id, Type: "task", Status: "open", Metadata: all}
}

// truthClaimed is a ticket in progress under a session.
func truthClaimed(id, route, sessionID string) beads.Bead {
	b := truthTicket(id, route, map[string]string{beadmeta.SessionIDMetadataKey: sessionID})
	b.Status, b.Assignee = "in_progress", sessionID
	return b
}

func truthStore(rows ...beads.Bead) *beads.MemStore { return beads.NewMemStoreFrom(100, rows, nil) }

func truthOptions(t *testing.T, cfg *config.City, store beads.Store) dispatchScanOptions {
	t.Helper()
	return dispatchScanOptions{
		CityPath: t.TempDir(), Cfg: cfg, Now: truthNow,
		CityStore: store, SessionStore: store, MailStore: store,
	}
}

// truthStatus runs gc dispatch status and returns the lines below the first,
// which is about the health file.
func truthStatus(t *testing.T, opts dispatchScanOptions) []string {
	t.Helper()
	var stdout, stderr bytes.Buffer
	if code := runDispatchStatus(opts, &stdout, &stderr); code != 0 {
		t.Fatalf("gc dispatch status = %d; stderr=%q", code, stderr.String())
	}
	return strings.Split(strings.TrimSpace(stdout.String()), "\n")[1:]
}

func requireStatusLines(t *testing.T, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("gc dispatch status lines:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func truthFileStore(t *testing.T, path string) *beads.FileStore {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	store, err := beads.OpenFileStore(fsys.OSFS{}, path)
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func truthCreate(t *testing.T, store beads.Store, b beads.Bead) beads.Bead {
	t.Helper()
	status, assignee := b.Status, b.Assignee
	b.ID, b.Status = "", ""
	created, err := store.Create(b)
	if err != nil {
		t.Fatal(err)
	}
	if status != "" && status != "open" {
		if err := store.Update(created.ID, beads.UpdateOpts{Status: &status, Assignee: &assignee}); err != nil {
			t.Fatal(err)
		}
	}
	return created
}

// failingReadStore fails the reads a test names and serves every other one.
type failingReadStore struct {
	beads.Store
	listErr func(beads.ListQuery) error
	getErr  func(id string) error
}

func (s *failingReadStore) List(q beads.ListQuery) ([]beads.Bead, error) {
	if s.listErr != nil {
		if err := s.listErr(q); err != nil {
			return nil, err
		}
	}
	return s.Store.List(q)
}

func (s *failingReadStore) Get(id string) (beads.Bead, error) {
	if s.getErr != nil {
		if err := s.getErr(id); err != nil {
			return beads.Bead{}, err
		}
	}
	return s.Store.Get(id)
}

// The scan reads the stores gc ready and the session census read.

func TestDispatchStatusReadsTheGraphStoreOfASplitCity(t *testing.T) {
	work := truthStore(truthTicket("gc-1", "rig/worker-a", nil))
	graph := truthStore(
		truthTicket("gcg-7", "rig/worker-b", nil),
		// A migration leaves the city's own copy of a ticket behind.
		truthTicket("gc-1", "rig/worker-a", nil),
	)
	opts := truthOptions(t, truthConfig(truthLane("worker-a"), truthLane("worker-b")), work)
	opts.SessionStore, opts.MailStore = graph, graph
	routes := splitRoutes(graph)
	registerResidencyRoutes(opts.CityPath, routes, func() beads.Store { return work })
	t.Cleanup(func() { unregisterResidencyRoutes(opts.CityPath, routes) })

	requireStatusLines(t, truthStatus(t, opts),
		"not claimed after 600 s: gc-1 (lane rig/worker-a is asleep; no live session)",
		"not claimed after 600 s: gcg-7 (lane rig/worker-b is asleep; no live session)",
	)
}

func TestDispatchStatusFindsAHolderInTheStoreOfARig(t *testing.T) {
	cfg := truthConfig(truthLane("worker-a"))
	cfg.Rigs = []config.Rig{{Name: "beta", Path: "/tmp/beta"}}
	rig := truthStore(
		truthClaimed("bt-1", "rig/worker-a", "bt-sess"),
		truthTicket("bt-2", "rig/worker-a", nil),
		makeDispatchSessionBead("bt-sess", "rig/worker-a", "active", map[string]string{
			beadmeta.CurrentClaimBeadIDMetadataKey: "bt-1",
		}),
	)
	opts := truthOptions(t, cfg, truthStore())
	opts.RigStores = map[string]beads.Store{"beta": rig}

	// bt-1 is claimed, so only the ticket behind it is listed.
	got := truthStatus(t, opts)
	if len(got) != 1 || !strings.HasPrefix(got[0], "queued: bt-2 behind bt-1 (") || !strings.HasSuffix(got[0], " on bt-sess") {
		t.Fatalf("status lines = %q, want bt-2 queued behind bt-1 on bt-sess and nothing about bt-1", got)
	}
}

// A ticket is its id in its own store.

func TestDispatchStatusKeepsTwoTicketsOfOneIDApart(t *testing.T) {
	dir := t.TempDir()
	cityFile := filepath.Join(dir, "city", "beads.json")
	city := truthFileStore(t, cityFile)
	rig := truthFileStore(t, filepath.Join(dir, "rig", "beads.json"))
	cfg := truthConfig(truthLane("worker-a"), truthLane("worker-b"))
	cfg.Rigs = []config.Rig{{Name: "beta", Path: "/tmp/beta"}, {Name: "same", Path: "/tmp/same"}}
	first := truthCreate(t, city, truthTicket("", "rig/worker-a", nil))
	second := truthCreate(t, rig, truthTicket("", "rig/worker-b", nil))
	if first.ID != second.ID {
		t.Fatalf("ids %s and %s: the two stores must give the same one", first.ID, second.ID)
	}
	opts := truthOptions(t, cfg, city)
	// The second handle on the city's own file is no second store.
	opts.RigStores = map[string]beads.Store{"beta": rig, "same": truthFileStore(t, cityFile)}

	got := truthStatus(t, opts)
	if len(got) != 2 || !strings.Contains(got[0], first.ID) || !strings.Contains(got[0], "rig/worker-a") ||
		!strings.Contains(got[1], second.ID) || !strings.Contains(got[1], "rig/worker-b") || !strings.Contains(got[1], "rig beta") {
		t.Fatalf("status lines = %q, want %s once for each of the two stores", got, first.ID)
	}
}

func TestDispatchStatusLooksABlockerAndAClaimUpInTheTicketsOwnStore(t *testing.T) {
	cfg := truthConfig(truthLane("worker-a"), truthLane("worker-b"))
	cfg.Rigs = []config.Rig{{Name: "beta", Path: "/tmp/beta"}}

	t.Run("blocker", func(t *testing.T) {
		done := beads.Bead{ID: "gc-1", Title: "done", Type: "task", Status: "closed"}
		waiting := truthTicket("gc-2", "rig/worker-b", nil)
		waiting.Dependencies = []beads.Dep{{IssueID: "gc-2", DependsOnID: "gc-1", Type: "blocks"}}
		rig := beads.NewMemStoreFrom(2, []beads.Bead{done, waiting}, waiting.Dependencies)
		opts := truthOptions(t, cfg, truthStore(beads.Bead{ID: "gc-1", Title: "another", Type: "task", Status: "open"}))
		opts.RigStores = map[string]beads.Store{"beta": rig}
		requireStatusLines(t, truthStatus(t, opts),
			"not claimed after 600 s: gc-2 (lane rig/worker-b is asleep; no live session)")
	})

	t.Run("claim", func(t *testing.T) {
		city := truthStore(
			truthClaimed("gc-1", "rig/worker-a", "sess-a"),
			makeDispatchSessionBead("sess-a", "rig/worker-a", "active", map[string]string{beadmeta.CurrentClaimBeadIDMetadataKey: "gc-1"}),
			makeDispatchSessionBead("sess-b", "rig/worker-b", "active", map[string]string{beadmeta.CurrentClaimBeadIDMetadataKey: "gc-1"}),
		)
		opts := truthOptions(t, cfg, city)
		opts.RigStores = map[string]beads.Store{"beta": truthStore(
			truthClaimed("gc-1", "rig/worker-b", "sess-b"),
			truthTicket("gc-2", "rig/worker-b", nil),
		)}
		got := truthStatus(t, opts)
		if len(got) != 1 || !strings.HasPrefix(got[0], "queued: gc-2 behind gc-1 (") || !strings.HasSuffix(got[0], " on sess-b") {
			t.Fatalf("status lines = %q, want gc-2 queued behind the gc-1 of its own store on sess-b", got)
		}
	})
}

// The tick records its events with the switch on only.
func TestDispatchTickRecordsAnOverdueEventForEachStoresTicket(t *testing.T) {
	cfg := truthConfig(truthLane("worker-a"), truthLane("worker-b"))
	cfg.Dispatch.Confirm = config.DispatchConfirmOn
	cfg.Rigs = []config.Rig{{Name: "beta", Path: "/tmp/beta"}}
	city, rig := truthStore(truthTicket("gc-1", "rig/worker-a", nil)), truthStore(truthTicket("gc-1", "rig/worker-b", nil))
	opts := truthOptions(t, cfg, city)
	opts.RigStores = map[string]beads.Store{"beta": rig}

	tick := func() []string {
		rec := events.NewFake()
		opts.Events = rec
		var stdout, stderr bytes.Buffer
		if code := runDispatchTick(opts, &stdout, &stderr); code != 0 {
			t.Fatalf("gc dispatch tick = %d; stderr=%q", code, stderr.String())
		}
		var got []string
		for _, ev := range rec.Events {
			if ev.Type == events.DispatchOverdue {
				got = append(got, ev.Subject+" "+ev.Message)
			}
		}
		return got
	}
	if got, want := tick(), []string{"gc-1 overdue:ticket:lane_asleep", "gc-1 overdue:ticket:lane_asleep"}; !slices.Equal(got, want) {
		t.Fatalf("events of the first tick = %q, want %q", got, want)
	}
	if err := rig.Close("gc-1"); err != nil {
		t.Fatal(err)
	}
	if got, want := tick(), []string{"gc-1 cleared:ticket"}; !slices.Equal(got, want) {
		t.Fatalf("events once the rig's ticket is closed = %q, want %q", got, want)
	}
}

// One rig that cannot be read is named, and the first line comes first.

func TestDispatchStatusSkipsARigWhoseListFails(t *testing.T) {
	broken := errors.New("the rig's store is down")
	for name, fails := range map[string]func(beads.ListQuery) error{
		"every list":       func(beads.ListQuery) error { return broken },
		"the open rows":    func(q beads.ListQuery) error { return failWhen(q.Status == "open", broken) },
		"the claimed rows": func(q beads.ListQuery) error { return failWhen(q.Status == "in_progress", broken) },
	} {
		t.Run(name, func(t *testing.T) {
			cfg := truthConfig(truthLane("worker-a"))
			cfg.Rigs = []config.Rig{{Name: "beta", Path: "/tmp/beta"}}
			opts := truthOptions(t, cfg, truthStore(truthTicket("gc-1", "rig/worker-a", nil)))
			opts.RigStores = map[string]beads.Store{"beta": &failingReadStore{Store: truthStore(), listErr: fails}}
			var stdout, stderr bytes.Buffer
			if code := runDispatchStatus(opts, &stdout, &stderr); code != 0 {
				t.Fatalf("gc dispatch status = %d; stdout=%q stderr=%q", code, stdout.String(), stderr.String())
			}
			want := "the check is not running (health file missing; skipped=rig beta)\n" +
				"not claimed after 600 s: gc-1 (lane rig/worker-a is asleep; no live session)\n"
			if stdout.String() != want {
				t.Fatalf("gc dispatch status =\n%s\nwant:\n%s", stdout.String(), want)
			}
		})
	}
}

func failWhen(yes bool, err error) error {
	if yes {
		return err
	}
	return nil
}

func TestDispatchStatusPrintsTheFirstLineBeforeAFailure(t *testing.T) {
	down := errors.New("the store is down")
	always := func(beads.ListQuery) error { return down }
	cfg := truthConfig(truthLane("worker-a"))
	for name, breakIt := range map[string]func(*dispatchScanOptions){
		"tickets":  func(o *dispatchScanOptions) { o.CityStore = &failingReadStore{Store: o.CityStore, listErr: always} },
		"sessions": func(o *dispatchScanOptions) { o.SessionStore = &failingReadStore{Store: truthStore(), listErr: always} },
		"mail":     func(o *dispatchScanOptions) { o.MailStore = &failingReadStore{Store: truthStore(), listErr: always} },
	} {
		t.Run(name, func(t *testing.T) {
			opts := truthOptions(t, cfg, truthStore(truthTicket("gc-1", "rig/worker-a", nil)))
			breakIt(&opts)
			var stdout, stderr bytes.Buffer
			code := runDispatchStatus(opts, &stdout, &stderr)
			if code != 1 || !strings.Contains(stderr.String(), down.Error()) {
				t.Errorf("gc dispatch status = %d, stderr=%q; want 1 and the failure", code, stderr.String())
			}
			if !strings.HasPrefix(stdout.String(), "the check is not running (health file missing)\n") {
				t.Errorf("stdout = %q, want the line about the health file first", stdout.String())
			}
		})
	}

	t.Run("a city store that does not open", func(t *testing.T) {
		cityDir := truthCity(t, "fake", "")
		if err := os.WriteFile(filepath.Join(cityDir, ".gc", "beads.json"), []byte(`{"seq":1,"beads":[{"id":`), 0o644); err != nil {
			t.Fatal(err)
		}
		var stdout, stderr bytes.Buffer
		if code := cmdDispatchStatus(&stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "opening bead store") {
			t.Errorf("gc dispatch status = %d, stderr=%q; want 1 and the store that does not open", code, stderr.String())
		}
		if stdout.String() != "the check is not running (health file missing)\n" {
			t.Errorf("stdout = %q, want the line about the health file", stdout.String())
		}
	})
}

// truthCity is a city of file stores with a lane "lane" and the given runtime,
// for the tests that go through the command itself.
func truthCity(t *testing.T, sessionProvider, moreToml string) string {
	t.Helper()
	cityDir := filepath.Join(t.TempDir(), "city")
	if err := os.MkdirAll(filepath.Join(cityDir, ".gc"), 0o755); err != nil {
		t.Fatal(err)
	}
	toml := "[workspace]\nname = \"truth-city\"\n\n[beads]\nprovider = \"file\"\n\n[[agent]]\nname = \"lane\"\nmax_active_sessions = 1\n" + moreToml
	if err := os.WriteFile(filepath.Join(cityDir, "city.toml"), []byte(toml), 0o644); err != nil {
		t.Fatal(err)
	}
	setCwd(t, cityDir)
	t.Setenv("GC_CITY", cityDir)
	t.Setenv("GC_CITY_PATH", cityDir)
	t.Setenv("GC_BEADS", "file")
	t.Setenv("GC_SESSION", sessionProvider)
	previous := cityFlag
	cityFlag = cityDir
	t.Cleanup(func() { cityFlag = previous })
	return cityDir
}

func truthCommandLines(t *testing.T) []string {
	t.Helper()
	var stdout, stderr bytes.Buffer
	if code := cmdDispatchStatus(&stdout, &stderr); code != 0 {
		t.Fatalf("gc dispatch status = %d; stderr=%q", code, stderr.String())
	}
	return strings.Split(strings.TrimSpace(stdout.String()), "\n")[1:]
}

// A record that says "active" is no running session.

func TestDispatchStatusAsksTheRuntimeAboutAHolder(t *testing.T) {
	setup := func(t *testing.T, provider, state string) (ticket, waiting, sess beads.Bead) {
		cityDir := truthCity(t, provider, "")
		store := truthFileStore(t, filepath.Join(cityDir, ".gc", "beads.json"))
		sess = truthCreate(t, store, makeDispatchSessionBead("", "lane", state, map[string]string{"session_name": "truth-lane"}))
		ticket = truthCreate(t, store, truthClaimed("", "lane", sess.ID))
		if err := store.SetMetadata(sess.ID, beadmeta.CurrentClaimBeadIDMetadataKey, ticket.ID); err != nil {
			t.Fatal(err)
		}
		return ticket, truthCreate(t, store, truthTicket("", "lane", nil)), sess
	}
	lineOf := func(lines []string, id string) string {
		for _, line := range lines {
			if strings.Contains(line, ": "+id+" ") {
				return line
			}
		}
		return ""
	}

	t.Run("the runtime has exited", func(t *testing.T) {
		ticket, waiting, sess := setup(t, "fake", "active")
		lines := truthCommandLines(t)
		if got := lineOf(lines, ticket.ID); !strings.HasPrefix(got, "holder_gone: "+ticket.ID+" in progress under "+sess.ID) || !strings.Contains(got, "runtime is not running") {
			t.Errorf("line of the claimed ticket = %q, want holder_gone and its runtime; all: %q", got, lines)
		}
		if got := lineOf(lines, waiting.ID); !strings.HasPrefix(got, "not claimed after") || !strings.Contains(got, "runtime is not running") {
			t.Errorf("line of the waiting ticket = %q, want its lane's runtime not running; all: %q", got, lines)
		}
	})
	t.Run("the session is still being created", func(t *testing.T) {
		ticket, _, sess := setup(t, "fake", "creating")
		lines := truthCommandLines(t)
		if got := lineOf(lines, ticket.ID); !strings.Contains(got, sess.ID) || !strings.Contains(got, "still starting") {
			t.Errorf("line of the claimed ticket = %q, want a session that is still starting; all: %q", got, lines)
		}
	})
	t.Run("a runtime that cannot answer proves nothing", func(t *testing.T) {
		ticket, waiting, _ := setup(t, "fail", "active")
		lines := truthCommandLines(t)
		if got := lineOf(lines, ticket.ID); got != "" {
			t.Errorf("line of the claimed ticket = %q, want none: its record stands", got)
		}
		if got := lineOf(lines, waiting.ID); !strings.HasPrefix(got, "queued: "+waiting.ID+" behind "+ticket.ID) {
			t.Errorf("line of the waiting ticket = %q, want it queued behind %s", got, ticket.ID)
		}
	})
}

func TestDispatchStatusTellsAStartingSessionFromARunningOne(t *testing.T) {
	opts := truthOptions(t, truthConfig(truthLane("worker-a")), truthStore(
		truthTicket("gc-1", "rig/worker-a", nil),
		makeDispatchSessionBead("sess-a", "rig/worker-a", "creating", nil),
	))
	requireStatusLines(t, truthStatus(t, opts),
		"not claimed after 600 s: gc-1 (sess-a is still starting)")
}

// The ticket's own store says whether it is ready.

// offeringStore is a store whose Ready offers what a test names, as bd's does
// for a gate it holds open.
type offeringStore struct {
	*beads.MemStore
	offers []string
}

func (s *offeringStore) Ready(q ...beads.ReadyQuery) ([]beads.Bead, error) {
	rows, err := s.MemStore.Ready(q...)
	for _, id := range s.offers {
		b, getErr := s.Get(id)
		if getErr != nil {
			return nil, getErr
		}
		rows = append(rows, b)
	}
	return rows, err
}

func TestDispatchStatusAsksTheStoreWhetherATicketIsReady(t *testing.T) {
	cfg := truthConfig(truthLane("worker-a"))
	asleep := func(id string) string {
		return "not claimed after 600 s: " + id + " (lane rig/worker-a is asleep; no live session)"
	}
	fileCity := func(t *testing.T, depType string) (*beads.FileStore, beads.Bead, beads.Bead) {
		store := truthFileStore(t, filepath.Join(t.TempDir(), "beads.json"))
		ticket := truthCreate(t, store, truthTicket("", "rig/worker-a", nil))
		blocker := truthCreate(t, store, beads.Bead{Title: "blocker", Type: "task"})
		if err := store.DepAdd(ticket.ID, blocker.ID, depType); err != nil {
			t.Fatal(err)
		}
		return store, ticket, blocker
	}

	t.Run("an open blocker", func(t *testing.T) {
		store, ticket, blocker := fileCity(t, "blocks")
		requireStatusLines(t, truthStatus(t, truthOptions(t, cfg, store)),
			"not claimed after 600 s: "+ticket.ID+" (it is blocked by "+blocker.ID+" (open))")
	})
	t.Run("a blocker closed as blocked", func(t *testing.T) {
		store, ticket, blocker := fileCity(t, "blocks")
		if err := store.SetMetadata(blocker.ID, beadmeta.WorkOutcomeMetadataKey, beadmeta.WorkOutcomeBlocked); err != nil {
			t.Fatal(err)
		}
		if err := store.Close(blocker.ID); err != nil {
			t.Fatal(err)
		}
		requireStatusLines(t, truthStatus(t, truthOptions(t, cfg, store)),
			"not claimed after 600 s: "+ticket.ID+" (it is blocked by "+blocker.ID+" (closed, gc.work_outcome blocked))")
	})
	t.Run("a blocker that is done", func(t *testing.T) {
		store, ticket, blocker := fileCity(t, "blocks")
		if err := store.Close(blocker.ID); err != nil {
			t.Fatal(err)
		}
		requireStatusLines(t, truthStatus(t, truthOptions(t, cfg, store)), asleep(ticket.ID))
	})
	t.Run("a gate the store holds shut", func(t *testing.T) {
		store, ticket, blocker := fileCity(t, "waits-for")
		requireStatusLines(t, truthStatus(t, truthOptions(t, cfg, store)),
			"not claimed after 600 s: "+ticket.ID+" (it is blocked by "+blocker.ID+" (open))")
	})
	t.Run("a gate the store has opened", func(t *testing.T) {
		ticket := truthTicket("gc-1", "rig/worker-a", nil)
		ticket.Dependencies = []beads.Dep{{IssueID: "gc-1", DependsOnID: "gc-2", Type: "waits-for"}}
		store := beads.NewMemStoreFrom(2, []beads.Bead{ticket, {ID: "gc-2", Title: "spawner", Type: "task", Status: "open"}}, ticket.Dependencies)
		requireStatusLines(t, truthStatus(t, truthOptions(t, cfg, &offeringStore{MemStore: store, offers: []string{"gc-1"}})), asleep("gc-1"))
	})
	t.Run("a blocker that is nowhere", func(t *testing.T) {
		ticket := truthTicket("gc-1", "rig/worker-a", nil)
		dep := beads.Dep{IssueID: "gc-1", DependsOnID: "gc-2", Type: "blocks"}
		store := beads.NewMemStoreFrom(2, []beads.Bead{ticket}, []beads.Dep{dep})
		requireStatusLines(t, truthStatus(t, truthOptions(t, cfg, store)),
			"not claimed after 600 s: gc-1 (it is blocked by gc-2 (not found))")
	})
}

// A blocker that closed as failed holds nothing back in the store, so a routed
// ticket behind it is no blocked one. gc sling still refuses to route such a
// ticket (TestSlingConfirmOverExplainFixtures).
func TestDispatchStatusDoesNotCallATicketBlockedThatTheStoreOffers(t *testing.T) {
	ticket := truthTicket("gc-1", "rig/worker-a", nil)
	ticket.Dependencies = []beads.Dep{{IssueID: "gc-1", DependsOnID: "gc-2", Type: "blocks"}}
	failed := beads.Bead{ID: "gc-2", Title: "blocker", Type: "task", Status: "closed", Metadata: map[string]string{"gc.outcome": "fail"}}
	store := beads.NewMemStoreFrom(2, []beads.Bead{ticket, failed}, ticket.Dependencies)
	cfg := truthConfig(truthLane("worker-a"))
	requireStatusLines(t, truthStatus(t, truthOptions(t, cfg, store)),
		"not claimed after 600 s: gc-1 (lane rig/worker-a is asleep; no live session)")
}

// unreadyStore cannot say which tickets are ready.
type unreadyStore struct{ *beads.MemStore }

func (unreadyStore) Ready(...beads.ReadyQuery) ([]beads.Bead, error) {
	return nil, errors.New("the ready read failed")
}

func TestDispatchStatusSaysWhenReadinessCouldNotBeRead(t *testing.T) {
	store := &unreadyStore{truthStore(truthTicket("gc-1", "rig/worker-a", nil))}
	cfg := truthConfig(truthLane("worker-a"))
	requireStatusLines(t, truthStatus(t, truthOptions(t, cfg, store)),
		"not claimed after 600 s: gc-1 (lane rig/worker-a is asleep; no live session); whether it is blocked could not be read: reading the ready tickets: the ready read failed")
}

// An older workflow root names its lane in gc.run_target.

func TestDispatchStatusListsAWorkflowRootByItsRunTarget(t *testing.T) {
	root := func(id string, meta map[string]string) beads.Bead {
		all := map[string]string{
			beadmeta.KindMetadataKey:      beadmeta.KindWorkflow,
			beadmeta.RunTargetMetadataKey: "rig/worker-a",
			beadmeta.RoutedToMetadataKey:  "",
		}
		maps.Copy(all, meta)
		return truthTicket(id, "", all)
	}
	opts := truthOptions(t, truthConfig(truthLane("worker-a")), truthStore(
		root("gc-1", nil),
		// No worker can claim these.
		root("gc-2", map[string]string{beadmeta.WorkflowExpandedMetadataKey: "true"}),
		root("gc-3", map[string]string{beadmeta.InstantiatingMetadataKey: "true"}),
		root("gc-4", map[string]string{beadmeta.DeferredRoutedToMetadataKey: "rig/worker-a"}),
		root("gc-5", map[string]string{beadmeta.KindMetadataKey: "scope"}),
	))
	requireStatusLines(t, truthStatus(t, opts),
		"not claimed after 600 s: gc-1 (lane rig/worker-a is asleep; no live session)")
}

// The pool's own cap decides whether another session can claim.

// truthBusy gives rig/pool a running session for each ticket named.
func truthBusy(ids ...string) []beads.Bead {
	var rows []beads.Bead
	for _, id := range ids {
		rows = append(rows,
			truthClaimed("held-"+id, "", "sess-"+id),
			makeDispatchSessionBead("sess-"+id, "rig/pool", "active", map[string]string{beadmeta.CurrentClaimBeadIDMetadataKey: "held-" + id}))
	}
	return rows
}

func TestDispatchStatusReadsAPoolsCapacityFromTheConfig(t *testing.T) {
	const room = "not claimed after 600 s: gc-1 (rig/pool has "
	for _, tc := range []struct {
		name                 string
		agent, rig, city     *int
		busy                 []string
		wantPrefix, wantTail string
	}{
		{"no cap at all", nil, nil, nil, []string{"a"}, room + "1 busy session", "no other has started)"},
		{"a cap from the rig with room", nil, intPtr(3), nil, []string{"a", "b"}, room + "2 busy sessions", "no other has started)"},
		{"a cap from the rig, full", nil, intPtr(2), nil, []string{"a", "b"}, "queued: gc-1 in rig/pool (2 of 2 sessions hold tickets: ", "held-a, held-b)"},
		{"a cap from the workspace with room", nil, nil, intPtr(2), []string{"a"}, room + "1 busy session", "no other has started)"},
		{"a cap from the workspace, full", nil, nil, intPtr(1), []string{"a"}, "queued: gc-1 behind held-a (", " on sess-a"},
		{"the agent's own cap comes first", intPtr(1), intPtr(3), intPtr(3), []string{"a"}, "queued: gc-1 behind held-a (", " on sess-a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := truthConfig(config.Agent{Name: "pool", Dir: "rig", MaxActiveSessions: tc.agent})
			cfg.Rigs = []config.Rig{{Name: "rig", Path: "/tmp/rig", MaxActiveSessions: tc.rig}}
			cfg.Workspace.MaxActiveSessions = tc.city
			store := truthStore(append(truthBusy(tc.busy...), truthTicket("gc-1", "rig/pool", nil))...)
			got := truthStatus(t, truthOptions(t, cfg, store))
			if len(got) != 1 || !strings.HasPrefix(got[0], tc.wantPrefix) || !strings.HasSuffix(got[0], tc.wantTail) {
				t.Fatalf("status lines = %q, want one %q ... %q", got, tc.wantPrefix, tc.wantTail)
			}
		})
	}
}

// An always-on named session serves its template's work in place of a pool, so no
// other session will start for a ticket, cap or no cap.
func TestDispatchStatusKnowsAnAlwaysOnSeatIsTheOnlyOne(t *testing.T) {
	cfg := truthConfig(config.Agent{Name: "pool", Dir: "rig"})
	cfg.NamedSessions = []config.NamedSession{{Template: "pool", Dir: "rig", Mode: "always"}}
	ticket := truthTicket("gc-1", "rig/pool", nil)

	got := truthStatus(t, truthOptions(t, cfg, truthStore(append(truthBusy("a"), ticket)...)))
	if len(got) != 1 || !strings.HasPrefix(got[0], "queued: gc-1 behind held-a (") {
		t.Errorf("status lines with the seat busy = %q, want gc-1 queued behind held-a", got)
	}
	held := makeDispatchSessionBead("sess-a", "rig/pool", "asleep", map[string]string{"wait_hold": "true"})
	requireStatusLines(t, truthStatus(t, truthOptions(t, cfg, truthStore(held, ticket))),
		"queued: gc-1 on rig/pool (sess-a is held)")

	// A minimum of the template's own starts pool sessions beside the seat.
	cfg.Agents[0].MinActiveSessions = intPtr(1)
	requireStatusLines(t, truthStatus(t, truthOptions(t, cfg, truthStore(append(truthBusy("a"), ticket)...))),
		"not claimed after 600 s: gc-1 (rig/pool has 1 busy session and room for more; no other has started)")
}

func TestDispatchStatusOneSlotDoesNotSpeakForAPool(t *testing.T) {
	held := makeDispatchSessionBead("sess-a", "rig/pool", "asleep", map[string]string{"held_until": truthNow.Add(time.Hour).Format(time.RFC3339)})
	bound := makeDispatchSessionBead("sess-a", "rig/pool", "drained", map[string]string{beadmeta.CurrentClaimBeadIDMetadataKey: "gc-0"})
	done := beads.Bead{ID: "gc-0", Title: "done", Type: "task", Status: "closed"}
	sleeping := makeDispatchSessionBead("sess-b", "rig/pool", "asleep", nil)
	canWake := "not claimed after 600 s: gc-1 (sess-b is asleep; no wake requested)"
	for _, tc := range []struct {
		name string
		rows []beads.Bead
		want string
	}{
		{"one held, one sleeping", []beads.Bead{held, sleeping}, canWake},
		{"one bound, one sleeping", []beads.Bead{done, bound, sleeping}, canWake},
		{"one held, one slot free", []beads.Bead{held}, "not claimed after 600 s: gc-1 (lane rig/pool is asleep; no live session)"},
		{"one held, one busy", append(truthBusy("c"), held), "queued: gc-1 on rig/pool (sess-a is held until " + held.Metadata["held_until"] + ")"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := truthConfig(config.Agent{Name: "pool", Dir: "rig", MaxActiveSessions: intPtr(2)})
			store := truthStore(append(tc.rows, truthTicket("gc-1", "rig/pool", nil))...)
			requireStatusLines(t, truthStatus(t, truthOptions(t, cfg, store)), tc.want)
		})
	}
}

// The wait of gc sling runs with the switch on only: it goes on while another
// session of the pool can still claim the ticket.
func TestSlingConfirmWaitsWhileThePoolHasRoom(t *testing.T) {
	stubSlingPoke(t, func(string) error { return nil })
	pool := config.Agent{Name: "pool", Dir: "rig"}
	cfg := slingConfirmTestConfig("5s")
	cfg.Agents = append(cfg.Agents, pool)
	store := newSlingConfirmTestStore(append(truthBusy("a"),
		beads.Bead{ID: "t-1", Title: "ticket", Type: "task", Status: "open"},
		makeDispatchSessionBead("sess-b", "rig/pool", "asleep", nil)))
	reads := 0
	store.onGet = func(id string, _ int, st beads.Store) {
		routed, err := st.Get("t-1")
		if err != nil || id != "t-1" || routed.Metadata[dispatchAtMetadataKey] == "" {
			return
		}
		if reads++; reads != 4 {
			return
		}
		// A second session starts and claims it while the sling waits.
		status, assignee := "in_progress", "sess-b"
		_ = st.SetMetadataBatch("sess-b", map[string]string{"state": "active", beadmeta.CurrentClaimBeadIDMetadataKey: "t-1"})
		_ = st.Update("t-1", beads.UpdateOpts{Status: &status, Assignee: &assignee})
		_ = st.SetMetadata("t-1", beadmeta.SessionIDMetadataKey, "sess-b")
	}
	deps, stdout, stderr := makeSlingConfirmDeps(t, cfg, store)
	if code := doSling(testOpts(pool, "t-1"), deps, store, stdout, stderr); code != 0 || !strings.Contains(stdout.String(), "claimed: t-1 by sess-b") {
		t.Fatalf("gc sling = %d, stdout=%q stderr=%q; want 0 and the claim of sess-b", code, stdout.String(), stderr.String())
	}
}

// Found, missing and unreadable are three answers.

func TestDispatchStatusSaysWhetherASessionsOldTicketWasFound(t *testing.T) {
	cfg := truthConfig(truthLane("worker-a"))
	live := makeDispatchSessionBead("sess-a", "rig/worker-a", "active", map[string]string{"gc.trigger_bead_id": "gc-old"})
	drained := makeDispatchSessionBead("sess-a", "rig/worker-a", "drained", map[string]string{"gc.trigger_bead_id": "gc-old"})
	unreadable := func(rows ...beads.Bead) beads.Store {
		return &failingReadStore{Store: truthStore(rows...), getErr: func(id string) error { return failWhen(id == "gc-old", errors.New("the read timed out")) }}
	}
	ticket := truthTicket("gc-1", "rig/worker-a", nil)
	for _, tc := range []struct {
		name         string
		store        beads.Store
		want         []string
		wantNoneOf   []string
		wantStartsBy string
	}{
		{"live, ticket deleted", truthStore(ticket, live), []string{"sess-a", "gc-old", "not found"}, []string{"behind"}, "not claimed after 600 s: gc-1"},
		{"live, ticket unreadable", unreadable(ticket, live), []string{"sess-a", "gc-old", "could not be read"}, []string{"not found", "in progress"}, "queued: gc-1 behind gc-old"},
		{"drained, ticket deleted", truthStore(ticket, drained), []string{"sess-a is bound to gc-old", "not found"}, []string{"closed"}, "not claimed"},
		{"drained, ticket unreadable", unreadable(ticket, drained), []string{"sess-a", "gc-old", "could not be read"}, []string{"closed", "drains at each wake", "not found"}, "not claimed"},
		{
			"drained, ticket closed", truthStore(ticket, drained, beads.Bead{ID: "gc-old", Title: "old", Type: "task", Status: "closed"}),
			[]string{"sess-a is bound to gc-old (closed) and drains at each wake"},
			nil, "not claimed",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := truthStatus(t, truthOptions(t, cfg, tc.store))
			if len(got) != 1 || !strings.HasPrefix(got[0], tc.wantStartsBy) {
				t.Fatalf("status lines = %q, want one that starts with %q", got, tc.wantStartsBy)
			}
			for _, want := range tc.want {
				if !strings.Contains(got[0], want) {
					t.Errorf("status line = %q, want %q in it", got[0], want)
				}
			}
			for _, not := range tc.wantNoneOf {
				if strings.Contains(got[0], not) {
					t.Errorf("status line = %q, want no %q in it", got[0], not)
				}
			}
		})
	}
}

// The command does not open the store of a suspended rig, so a ticket that may
// be there is unread and not missing.
func TestDispatchStatusCallsATicketOfASuspendedRigUnread(t *testing.T) {
	rigDir := filepath.Join(t.TempDir(), "beta")
	cityDir := truthCity(t, "fail", "\n[[rigs]]\nname = \"beta\"\npath = \""+rigDir+"\"\nsuspended = true\n")
	truthFileStore(t, filepath.Join(rigDir, ".gc", "beads.json"))
	store := truthFileStore(t, filepath.Join(cityDir, ".gc", "beads.json"))
	truthCreate(t, store, makeDispatchSessionBead("", "lane", "drained", map[string]string{"gc.trigger_bead_id": "bt-9"}))
	truthCreate(t, store, truthTicket("", "lane", nil))

	got := truthCommandLines(t)
	if len(got) != 1 || !strings.Contains(got[0], "bt-9") || !strings.Contains(got[0], "rig beta") ||
		strings.Contains(got[0], "closed") || strings.Contains(got[0], "drains at each wake") {
		t.Fatalf("status lines = %q, want bt-9 unread because rig beta was not opened", got)
	}
}

// gc sling opens the store of its own ticket and the city's sessions, no more. A
// ticket it does not find there may be in another rig, so a session that was
// started for one is busy with it.
func TestSlingTakesASessionOfAnotherRigsTicketForBusy(t *testing.T) {
	for name, meta := range map[string]map[string]string{
		"started for it":             {"gc.trigger_bead_id": "bt-1"},
		"started for it and claimed": {"gc.trigger_bead_id": "bt-1", beadmeta.CurrentClaimBeadIDMetadataKey: "bt-1"},
	} {
		t.Run(name, func(t *testing.T) {
			store := truthStore(makeDispatchSessionBead("sess-a", "rig/worker-a", "active", meta))
			cfg := truthConfig(truthLane("worker-a"))
			cfg.Dispatch.Confirm = config.DispatchConfirmOn
			in := dispatchExplainInput{Bead: truthTicket("gc-1", "rig/worker-a", nil), Now: truthNow, Cfg: cfg, SessionStore: store, WorkStore: store, Force: true}
			if id, busy := dispatchLaneBusyClaim(in, loadDispatchSessions(in), "rig/worker-a"); !busy || id != "bt-1" {
				t.Errorf("the lane group finds %q, %v; want the lane busy with bt-1", id, busy)
			}
			if exp := explainDispatch(in); exp.Reason != dispatchReasonLaneBusy || exp.Behind != "bt-1" {
				t.Errorf("explanation = %s %q, want the ticket queued behind bt-1", exp.Reason, exp.Line)
			}
			in.AlreadyRouted = true
			if exp := explainDispatch(in); !strings.Contains(exp.Line, "lane busy") {
				t.Errorf("explanation of a second sling = %q, want the lane busy", exp.Line)
			}
		})
	}
}

// The words say what was found.

func TestDispatchStatusWordsAreTrue(t *testing.T) {
	parked := func(meta map[string]string) beads.Bead {
		all := map[string]string{beadmeta.ParkedAtMetadataKey: truthNow.Add(-time.Minute).Format(time.RFC3339)}
		maps.Copy(all, meta)
		return truthTicket("gc-1", "rig/worker-a", all)
	}
	assigned := truthTicket("gc-1", "rig/worker-a", nil)
	assigned.Assignee = "mayor"
	blocked := truthTicket("gc-1", "rig/worker-a", nil)
	blocked.Dependencies = []beads.Dep{{IssueID: "gc-1", DependsOnID: "gc-2", Type: "blocks"}}
	for _, tc := range []struct {
		name  string
		store beads.Store
		want  string
	}{
		{
			"a live holder that moved on",
			truthStore(truthClaimed("gc-1", "rig/worker-a", "sess-a"), truthClaimed("gc-2", "", "sess-a"),
				makeDispatchSessionBead("sess-a", "rig/worker-a", "active", map[string]string{beadmeta.CurrentClaimBeadIDMetadataKey: "gc-2"})),
			"holder_gone: gc-1 in progress under sess-a (live, but it holds gc-2 now) after 600 s",
		},
		{
			"a holder that ended, whose lane runs a new session",
			truthStore(truthClaimed("gc-1", "rig/worker-a", "sess-old"),
				makeDispatchSessionBead("sess-old", "rig/worker-a", "closed", map[string]string{"alias": ""}),
				makeDispatchSessionBead("sess-new", "rig/worker-a", "active", map[string]string{"alias": "sess-old"})),
			"holder_gone: gc-1 in progress under sess-old (not live) after 600 s",
		},
		{
			"a pool below its cap with a busy session",
			truthStore(append(truthBusy("a"), truthTicket("gc-1", "rig/pool", nil))...),
			"not claimed after 600 s: gc-1 (rig/pool has 1 busy session and room for more; no other has started)",
		},
		{
			"a parked ticket",
			truthStore(parked(map[string]string{
				beadmeta.ParkFailuresMetadataKey: "3", beadmeta.StartFailureMetadataKey: "exit 1",
				beadmeta.ParkReasonMetadataKey: "exit 1 (the start before it: no such worktree)",
			})),
			"not claimed: gc-1 start failed 3 times: exit 1 (the start before it: no such worktree); parked",
		},
		{
			"a parked ticket with the reason alone",
			truthStore(parked(map[string]string{beadmeta.ParkReasonMetadataKey: "no such worktree", beadmeta.ParkFailuresMetadataKey: "3"})),
			"not claimed: gc-1 start failed 3 times: no such worktree; parked",
		},
		{
			"a routed ticket that is blocked",
			beads.NewMemStoreFrom(2, []beads.Bead{blocked, {ID: "gc-2", Title: "blocker", Type: "task", Status: "open"}}, blocked.Dependencies),
			"not claimed after 600 s: gc-1 (it is blocked by gc-2 (open))",
		},
		{
			"a routed ticket that is assigned",
			truthStore(assigned),
			"not claimed after 600 s: gc-1 (it is assigned to mayor; gc sling --reassign releases it)",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := truthConfig(truthLane("worker-a"), config.Agent{Name: "pool", Dir: "rig", MaxActiveSessions: intPtr(3)})
			requireStatusLines(t, truthStatus(t, truthOptions(t, cfg, tc.store)), tc.want)
		})
	}
}

// The mail verbs answer about mail, and only from what they could read.

func TestMailStatusRefusesABeadThatIsNoMail(t *testing.T) {
	opts := truthOptions(t, truthConfig(), truthStore(truthTicket("gc-1", "rig/worker-a", nil)))
	for _, jsonOut := range []bool{false, true} {
		var stdout, stderr bytes.Buffer
		if code := runMailStatus(opts, "gc-1", jsonOut, &stdout, &stderr); code == 0 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "gc-1") {
			t.Errorf("gc mail status of a task (json %v) = %d, stdout=%q stderr=%q; want a refusal that names gc-1", jsonOut, code, stdout.String(), stderr.String())
		}
	}
}

func TestMailVerbsSayWhenTheSessionsCannotBeRead(t *testing.T) {
	down := errors.New("the sessions are unreadable")
	mail := beads.Bead{
		ID: "gc-1", Title: "a mail", Type: "message", Status: "open", From: "asker", Assignee: "sess-a",
		CreatedAt: truthNow.Add(-time.Hour), Metadata: map[string]string{
			"mail.notify": "true", "mail.reader_session": "sess-a", "mail.ack_at": truthNow.Add(-time.Hour).Format(time.RFC3339),
			"mail.ack_session": "sess-a", "mail.ack_incarnation": "1", "mail.ack_kind": "injected",
		},
	}
	opts := truthOptions(t, truthConfig(), truthStore(mail, makeDispatchSessionBead("sess-a", "rig/worker-a", "active", nil)))
	verbs := map[string]func(dispatchScanOptions, bool, *bytes.Buffer, *bytes.Buffer) int{
		"gc mail status": func(o dispatchScanOptions, jsonOut bool, stdout, stderr *bytes.Buffer) int {
			return runMailStatus(o, "gc-1", jsonOut, stdout, stderr)
		},
		"gc mail sent": func(o dispatchScanOptions, jsonOut bool, stdout, stderr *bytes.Buffer) int {
			return runMailSent(o, false, "asker", jsonOut, stdout, stderr)
		},
	}
	for name, run := range verbs {
		var stdout, stderr bytes.Buffer
		if code := run(opts, false, &stdout, &stderr); code != 0 || !strings.Contains(stdout.String(), "acked") {
			t.Fatalf("%s = %d, stdout=%q stderr=%q; want the mail acknowledged", name, code, stdout.String(), stderr.String())
		}
		broken := opts
		broken.SessionStore = &failingReadStore{Store: opts.SessionStore, listErr: func(beads.ListQuery) error { return down }}
		for _, jsonOut := range []bool{false, true} {
			stdout.Reset()
			stderr.Reset()
			if code := run(broken, jsonOut, &stdout, &stderr); code == 0 || stdout.Len() != 0 || !strings.Contains(stderr.String(), down.Error()) {
				t.Errorf("%s with unreadable sessions (json %v) = %d, stdout=%q stderr=%q; want the failure and no state", name, jsonOut, code, stdout.String(), stderr.String())
			}
		}
	}
}
