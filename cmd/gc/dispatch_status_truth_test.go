package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	beadslib "github.com/steveyegge/beads"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/runtime"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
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

// truthUnsettled is the line of a ticket gc-2 where the records do not say which session
// gc-1 holds it.
const truthUnsettled = "holder_unsettled: gc-2 in progress under gc-1 (more than one store has a session or a ticket of that id, and their records do not say which is meant) after 600 s"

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
	getErr  func(id string) error // of one row, whichever read asks for it
}

func (s *failingReadStore) List(q beads.ListQuery) ([]beads.Bead, error) {
	if s.listErr != nil {
		if err := s.listErr(q); err != nil {
			return nil, err
		}
	}
	for _, id := range q.IDs {
		if s.getErr != nil && s.getErr(id) != nil {
			return nil, s.getErr(id)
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

// Two stores can give one id, and then the session of one proves nothing about a
// ticket of the other.
func TestDispatchStatusDoesNotTakeAnotherStoresSessionForTheHolder(t *testing.T) {
	cfg := truthConfig(truthLane("worker-a"), truthLane("worker-b"))
	cfg.Rigs = []config.Rig{{Name: "beta", Path: "/tmp/beta"}}
	session := func(state, claim string) beads.Bead {
		return makeDispatchSessionBead("gc-1", "rig/worker-b", state, map[string]string{beadmeta.CurrentClaimBeadIDMetadataKey: claim})
	}
	ticket := truthClaimed("gc-2", "rig/worker-a", "gc-1")
	done := beads.Bead{ID: "gc-2", Title: "done", Type: "task", Status: "closed"}
	released := beads.Bead{ID: "gc-2", Title: "released", Type: "task", Status: "open"}
	const gone = "holder_gone: gc-2 in progress under gc-1 (not live) after 600 s"
	for _, tc := range []struct {
		name      string
		city, rig []beads.Bead
		want      []string
	}{
		{"the city's session has ended", []beads.Bead{ticket, session("closed", "")}, []beads.Bead{session("active", "")}, []string{gone}},
		{"the city has no record of its session", []beads.Bead{ticket}, []beads.Bead{session("active", "")}, []string{gone}},
		{"the rig's session holds the rig's ticket of that id", []beads.Bead{ticket, session("closed", "")}, []beads.Bead{session("active", "gc-2"), ticket}, []string{gone + " [city]"}},
		{"the rig's session has ended", []beads.Bead{session("active", "")}, []beads.Bead{ticket, session("closed", "")}, []string{gone}},
		// The note of a last claim outlives the work.
		{"the rig's session is done with the rig's ticket of that id", []beads.Bead{ticket, session("closed", "")}, []beads.Bead{session("active", "gc-2"), done}, []string{gone}},
		{"the rig's session gave the rig's ticket of that id up", []beads.Bead{ticket, session("closed", "")}, []beads.Bead{session("active", "gc-2"), released}, []string{truthUnsettled}},
		{"the city's session is done with the city's ticket of that id", []beads.Bead{session("active", "gc-2"), done}, []beads.Bead{ticket, session("closed", "")}, []string{gone}},
		// A holder that lives in another store is found by what its record says.
		{"the rig's session names the city's ticket", []beads.Bead{ticket, session("closed", "")}, []beads.Bead{session("active", "gc-2")}, nil},
		{"the city's session names the rig's ticket", []beads.Bead{session("active", "gc-2")}, []beads.Bead{ticket, session("closed", "")}, nil},
		// gc keeps the sessions it starts for a rig in the city's store.
		{"the city's session is the only one of that id", []beads.Bead{session("active", "")}, []beads.Bead{ticket}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := truthOptions(t, cfg, truthStore(tc.city...))
			opts.RigStores = map[string]beads.Store{"beta": truthStore(tc.rig...)}
			requireStatusLines(t, truthStatus(t, opts), tc.want...)
		})
	}
}

// A trigger says what a session was started for, in a store it may not name. It is
// no word on a ticket of the same id in another store.
func TestDispatchStatusDoesNotLetATriggerSpeakForAnotherStoresTicket(t *testing.T) {
	cfg := truthConfig(truthLane("worker-a"), truthLane("worker-b"))
	cfg.Rigs = []config.Rig{{Name: "beta", Path: "/tmp/beta"}}
	const gone = "holder_gone: gc-2 in progress under gc-1 (not live) after 600 s"
	// Each store gives its session the id gc-1 and its ticket the id gc-2.
	asleep := func(t *testing.T, store beads.Store) {
		truthCreate(t, store, makeDispatchSessionBead("", "rig/worker-a", "asleep", nil))
		truthCreate(t, store, truthClaimed("", "rig/worker-a", "gc-1"))
	}
	live := func(ticket *beads.Bead) func(*testing.T, beads.Store) {
		return func(t *testing.T, store beads.Store) {
			truthCreate(t, store, makeDispatchSessionBead("", "rig/worker-b", "active", map[string]string{beadmeta.TriggerBeadIDMetadataKey: "gc-2"}))
			if ticket != nil {
				truthCreate(t, store, *ticket)
			}
		}
	}
	held, waiting := truthClaimed("", "", "gc-1"), beads.Bead{Title: "its own", Type: "task"}
	for _, tc := range []struct {
		name      string
		city, rig func(*testing.T, beads.Store)
	}{
		{"the rig's session holds its own", asleep, live(&held)},
		{"the rig's session has not claimed its own", asleep, live(&waiting)},
		{"the rig's own is gone", asleep, live(nil)},
		{"the city's session holds its own", live(&held), asleep},
		{"the city's session has not claimed its own", live(&waiting), asleep},
		{"the city's own is gone", live(nil), asleep},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			city := truthFileStore(t, filepath.Join(dir, "city", "beads.json"))
			rig := truthFileStore(t, filepath.Join(dir, "rig", "beads.json"))
			tc.city(t, city)
			tc.rig(t, rig)
			opts := truthOptions(t, cfg, city)
			opts.RigStores = map[string]beads.Store{"beta": rig}
			requireStatusLines(t, truthStatus(t, opts), gone)
		})
	}

	// gc keeps the sessions it starts for a rig in the city's store, and an older one
	// names no store for its trigger.
	t.Run("the city's session is the only one of that id", func(t *testing.T) {
		started := makeDispatchSessionBead("gc-1", "rig/worker-a", "active", map[string]string{beadmeta.TriggerBeadIDMetadataKey: "gc-2"})
		for _, cfg.Dispatch.Confirm = range []string{"", config.DispatchConfirmOn} {
			opts := truthOptions(t, cfg, truthStore(started, waiting))
			opts.RigStores = map[string]beads.Store{"beta": truthStore(truthClaimed("gc-2", "rig/worker-a", "gc-1"))}
			requireStatusLines(t, truthStatus(t, opts))
		}
	})
}

// Several rigs can be served from the city's own file. A ticket and its session are
// then one row each, whichever rig the session's record names.
func TestDispatchStatusFindsAHolderThroughASecondHandleOnTheCitysStore(t *testing.T) {
	cfg := truthConfig(truthLane("worker-a"))
	cfg.Rigs = []config.Rig{{Name: "beta", Path: "/tmp/beta"}}
	file := filepath.Join(t.TempDir(), "beads.json")
	city := truthFileStore(t, file)
	truthCreate(t, city, makeDispatchSessionBead("", "rig/worker-a", "active", map[string]string{
		beadmeta.CurrentClaimBeadIDMetadataKey: "gc-2", beadmeta.TriggerBeadIDMetadataKey: "gc-2", beadmeta.TriggerBeadStoreRefMetadataKey: "rig:beta",
	}))
	truthCreate(t, city, truthClaimed("", "rig/worker-a", "gc-1"))
	for _, cfg.Dispatch.Confirm = range []string{"", config.DispatchConfirmOn} {
		opts := truthOptions(t, cfg, city)
		opts.RigStores = map[string]beads.Store{"beta": truthFileStore(t, file)}
		requireStatusLines(t, truthStatus(t, opts))
	}
}

// Where each store has a prefix of its own, an id says whose ticket it is: a rig's
// session that was started for a ticket of the city is its holder.
func TestDispatchStatusFindsTheRigSessionStartedForACityTicket(t *testing.T) {
	cfg := truthConfig(truthLane("worker-a"))
	cfg.Workspace.Prefix = "ct"
	cfg.Rigs = []config.Rig{{Name: "beta", Path: "/tmp/beta", Prefix: "bt"}}
	for _, cfg.Dispatch.Confirm = range []string{"", config.DispatchConfirmOn} {
		opts := truthOptions(t, cfg, truthStore(truthClaimed("ct-2", "rig/worker-a", "bt-1")))
		opts.RigStores = map[string]beads.Store{"beta": truthStore(
			makeDispatchSessionBead("bt-1", "rig/worker-a", "active", map[string]string{beadmeta.TriggerBeadIDMetadataKey: "ct-2"}),
		)}
		requireStatusLines(t, truthStatus(t, opts))
	}
}

// A session of a rig can hold a ticket of the city. The rig's own ticket of that id
// says nothing against the one that names the session.
func TestDispatchStatusFindsTheRigSessionACityTicketNames(t *testing.T) {
	cfg := truthConfig(truthLane("worker-a"))
	cfg.Rigs = []config.Rig{{Name: "beta", Path: "/tmp/beta"}, {Name: "delta", Path: "/tmp/delta"}}
	filler, unrelated := beads.Bead{Title: "done", Type: "task", Status: "closed"}, beads.Bead{Title: "unrelated", Type: "task"}
	for _, tc := range []struct {
		name    string
		trigger string // the id the session was started for
	}{{"noted", ""}, {"noted, and started for it", "gc-2"}} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			city := truthFileStore(t, filepath.Join(dir, "city", "beads.json"))
			rig := truthFileStore(t, filepath.Join(dir, "rig", "beads.json"))
			truthCreate(t, city, filler)
			truthCreate(t, city, truthClaimed("", "rig/worker-a", "gc-1"))
			truthCreate(t, rig, makeDispatchSessionBead("", "rig/worker-a", "active", map[string]string{
				beadmeta.CurrentClaimBeadIDMetadataKey: "gc-2", beadmeta.TriggerBeadIDMetadataKey: tc.trigger,
			}))
			truthCreate(t, rig, unrelated)
			for _, cfg.Dispatch.Confirm = range []string{"", config.DispatchConfirmOn} {
				opts := truthOptions(t, cfg, city)
				opts.RigStores = map[string]beads.Store{"beta": rig}
				requireStatusLines(t, truthStatus(t, opts))
			}
		})
	}
}

// Where two stores have a ticket that names the session, none of them is its ticket
// for being read first.
func TestDispatchStatusTakesNoTicketForTheOrderOfTheStores(t *testing.T) {
	noted := makeDispatchSessionBead("gc-1", "rig/worker-a", "active", map[string]string{beadmeta.CurrentClaimBeadIDMetadataKey: "gc-2"})
	mine := truthClaimed("gc-2", "rig/worker-b", "gc-1")
	byHand := beads.Bead{ID: "gc-2", Title: "claimed by hand", Type: "task", Status: "in_progress", Assignee: "gc-1"}
	somebodys := beads.Bead{ID: "gc-2", Title: "another", Type: "task", Status: "in_progress", Assignee: "somebody"}
	released := beads.Bead{ID: "gc-2", Title: "released", Type: "task", Status: "open"}
	done := beads.Bead{ID: "gc-2", Title: "done", Type: "task", Status: "closed"}
	drained := makeDispatchSessionBead("gc-1", "rig/worker-a", "drained", map[string]string{beadmeta.CurrentClaimBeadIDMetadataKey: "gc-2"})
	waiting := truthTicket("gc-9", "rig/worker-a", nil)
	const (
		open = truthUnsettled
		idle = "not claimed after 600 s: gc-9 (gc-1 is active and has not run its claim)"
	)
	for _, tc := range []struct {
		name        string
		confirm     string
		city        []beads.Bead
		beta, delta []beads.Bead
		want        []string
	}{
		{"a rig's session and two others' tickets", "", []beads.Bead{mine}, []beads.Bead{noted}, []beads.Bead{mine}, []string{open + " [city]", open + " [rig delta]"}},
		{"the city's session and two rigs' tickets", config.DispatchConfirmOn, []beads.Bead{noted}, []beads.Bead{mine}, []beads.Bead{mine}, []string{open + " [rig beta]", open + " [rig delta]"}},
		{"the city's session and two rigs' tickets, without the switch", "", []beads.Bead{noted}, []beads.Bead{mine}, []beads.Bead{mine}, []string{open + " [rig beta]", open + " [rig delta]"}},
		{"a lane behind them", "", []beads.Bead{noted, waiting}, []beads.Bead{mine}, []beads.Bead{mine}, []string{open + " [rig beta]", open + " [rig delta]", "queued: gc-9 behind gc-2 (in more than one store) on gc-1"}},
		{"two rigs' tickets that do not name it", "", []beads.Bead{noted, waiting}, []beads.Bead{somebodys}, []beads.Bead{released}, []string{idle}},
		{"one of them names it", "", []beads.Bead{noted, waiting}, []beads.Bead{somebodys}, []beads.Bead{mine}, []string{"queued: gc-9 behind gc-2 (in progress) on gc-1"}},
		{"a drained session of one that is done or released", "", []beads.Bead{drained, waiting}, []beads.Bead{done}, []beads.Bead{released}, []string{"not claimed after 600 s: gc-9 (gc-1 is asleep; no wake requested)"}},
		{"one of them names it for its assignee", "", []beads.Bead{noted, waiting}, []beads.Bead{released}, []beads.Bead{byHand}, []string{"queued: gc-9 behind gc-2 (in progress) on gc-1"}},
	} {
		for _, swapped := range []bool{false, true} {
			// The rigs are read in the order of their names, whatever the configuration
			// says, so the rows change places.
			name, beta, delta, want := tc.name, tc.beta, tc.delta, slices.Clone(tc.want)
			if swapped {
				name, beta, delta = name+", the rigs the other way round", tc.delta, tc.beta
				for i := range want {
					want[i] = strings.NewReplacer("[rig beta]", "[rig delta]", "[rig delta]", "[rig beta]").Replace(want[i])
				}
				slices.Sort(want)
			}
			t.Run(name, func(t *testing.T) {
				cfg := truthConfig(truthLane("worker-a"), truthLane("worker-b"))
				cfg.Dispatch.Confirm = tc.confirm
				cfg.Rigs = []config.Rig{{Name: "beta", Path: "/tmp/beta"}, {Name: "delta", Path: "/tmp/delta"}}
				opts := truthOptions(t, cfg, truthStore(tc.city...))
				opts.RigStores = map[string]beads.Store{"beta": truthStore(beta...), "delta": truthStore(delta...)}
				got := truthStatus(t, opts)
				slices.Sort(got)
				requireStatusLines(t, got, want...)
			})
		}
	}
}

// A session holds no ticket of another store that names somebody else, whatever its
// own record says of that id, and also when no other store has one.
func TestDispatchStatusKeepsAnotherStoresTicketUnderTheHolderItNames(t *testing.T) {
	cfg := truthConfig(truthLane("worker-a"), truthLane("worker-b"))
	cfg.Rigs = []config.Rig{{Name: "beta", Path: "/tmp/beta"}}
	cfg.Dispatch.Confirm = config.DispatchConfirmOn
	byHand := truthClaimed("gc-2", "rig/worker-a", "")
	byHand.Assignee = "desk"
	byName := truthClaimed("gc-2", "rig/worker-a", "")
	byName.Metadata[beadmeta.SessionNameMetadataKey] = "desk"
	desk := makeDispatchSessionBead("sess-desk", "rig/worker-a", "asleep", map[string]string{"session_name": "desk", "alias": "desk"})
	started, startedInRig := map[string]string{beadmeta.TriggerBeadIDMetadataKey: "gc-2"}, map[string]string{beadmeta.TriggerBeadIDMetadataKey: "gc-2", beadmeta.TriggerBeadStoreRefMetadataKey: "rig:beta"}
	claimed := map[string]string{beadmeta.CurrentClaimBeadIDMetadataKey: "gc-2"}
	for _, tc := range []struct {
		name   string
		ticket beads.Bead
		record map[string]string // of the live session
		beside bool              // that session is of the ticket's own store
	}{
		{"it was started for that id", byHand, started, false},
		{"it was started for that very ticket", byHand, startedInRig, false},
		{"it claimed that id last", byHand, claimed, false},
		{"it was started for that id, and the ticket records another's name alone", byName, started, false},
		{"it was started for that very ticket, and the ticket records another's name alone", byName, startedInRig, false},
		{"it claimed that id last, and the ticket records another's name alone", byName, claimed, false},
		{"it is of the ticket's store, and the ticket records another's name alone", byName, started, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			city, rig := truthStore(), []beads.Bead{tc.ticket, desk}
			if live := makeDispatchSessionBead("sess-live", "rig/worker-b", "active", tc.record); tc.beside {
				rig = append(rig, live)
			} else {
				city = truthStore(live)
			}
			opts := truthOptions(t, cfg, city)
			opts.RigStores = map[string]beads.Store{"beta": truthStore(rig...)}
			requireStatusLines(t, truthStatus(t, opts), "holder_gone: gc-2 in progress under desk (not live) after 600 s")
			health, _, err := buildDispatchHealth(opts)
			if err != nil {
				t.Fatal(err)
			}
			if len(health.Items) != 1 || health.Items[0].ID != "gc-2" || health.Items[0].Reason != string(dispatchReasonHolderGone) {
				t.Errorf("items of the health file = %+v, want gc-2 without its holder", health.Items)
			}
		})
	}
}

// gc keeps the sessions it starts for a rig in the city's store. Such a session holds
// the rig's ticket it was started for until the ticket names somebody else, and a ticket
// can name it in every form that work is assigned to a session in.
func TestDispatchStatusLeavesARigsTicketWithTheSessionStartedForIt(t *testing.T) {
	cfg := truthConfig(truthLane("worker-a"), truthLane("worker-b"))
	cfg.Rigs = []config.Rig{{Name: "beta", Path: "/tmp/beta"}}
	cfg.Dispatch.Confirm = config.DispatchConfirmOn
	other := makeDispatchSessionBead("sess-other", "rig/worker-b", "asleep", map[string]string{"session_name": "other", "alias": "desk"})
	for _, tc := range []struct {
		name               string
		assignee, recorded string            // of the ticket
		session            map[string]string // what the record of the session says beside
		beside             []beads.Bead      // in the rig's store
		want               []string
	}{
		{"it names nobody", "", "", nil, nil, nil},
		{"it is assigned to the session's configured identity", "rig/front", "", map[string]string{"alias": "", "configured_named_identity": "rig/front"}, nil, nil},
		{"it is assigned to a former alias of the session", "desk", "", map[string]string{"alias_history": "desk"}, nil, nil},
		{"it is assigned to a name that nobody has, and records the session's", "lead", "live", nil, nil, nil},
		{
			"it is assigned to a former alias that is another session's by now", "desk", "live",
			map[string]string{"alias_history": "desk"},
			[]beads.Bead{other},
			[]string{"holder_gone: gc-2 in progress under desk (not live) after 600 s"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ticket := truthClaimed("gc-2", "rig/worker-a", "")
			ticket.Assignee, ticket.Metadata[beadmeta.SessionNameMetadataKey] = tc.assignee, tc.recorded
			record := map[string]string{"session_name": "live", beadmeta.TriggerBeadIDMetadataKey: "gc-2", beadmeta.TriggerBeadStoreRefMetadataKey: "rig:beta"}
			maps.Copy(record, tc.session)
			opts := truthOptions(t, cfg, truthStore(makeDispatchSessionBead("sess-live", "rig/worker-a", "active", record)))
			opts.RigStores = map[string]beads.Store{"beta": truthStore(append(tc.beside, ticket)...)}
			requireStatusLines(t, truthStatus(t, opts), tc.want...)
		})
	}
}

// Two stores can give two sessions one id. gc hook --claim writes the session's name
// beside the id, and where the two differ in it the name says whose the ticket is.
func TestDispatchStatusTellsTwoSessionsOfOneIDApartByTheirNames(t *testing.T) {
	const gone = "holder_gone: gc-2 in progress under gc-1 (not live) after 600 s"
	under := func(name string) beads.Bead {
		b := truthClaimed("", "rig/worker-a", "gc-1")
		b.Metadata[beadmeta.SessionNameMetadataKey] = name
		if name != "" {
			b.Assignee = name
		}
		return b
	}
	unrelated := beads.Bead{Title: "unrelated", Type: "task"}
	finished := truthClaimed("", "rig/worker-a", "gc-1")
	finished.Status = "closed"
	for _, tc := range []struct {
		name          string
		city          beads.Bead  // the ticket gc-2 of the city
		rig           *beads.Bead // the ticket gc-2 of the rig
		cityIs, rigIs string      // the states of their sessions gc-1; the rig's noted gc-2
		cityNoted     string      // the last claim of the city's
		want          []string
	}{
		{"it names the rig's session", under("sess-rig"), &unrelated, "asleep", "active", "", nil},
		{"it names the rig's session, and the rig has no such ticket", under("sess-rig"), nil, "asleep", "active", "", nil},
		{"it names the rig's session, which has ended", under("sess-rig"), &unrelated, "active", "closed", "", []string{gone}},
		{"it names the rig's session, and the city's has retired", under("sess-rig"), &unrelated, "retired", "active", "", nil},
		{"it names the city's session", under("sess-city"), &unrelated, "asleep", "active", "", []string{gone}},
		{"it names the city's session, and the rig has no such ticket", under("sess-city"), nil, "asleep", "active", "", []string{gone}},
		{"it names the city's session, which has ended", under("sess-city"), nil, "closed", "active", "", []string{gone}},
		{"it names the city's session, which has retired", under("sess-city"), &unrelated, "retired", "active", "", []string{gone}},
		{"it names the city's session, which has retired, and the rig has no such ticket", under("sess-city"), nil, "retired", "active", "", []string{gone}},
		{"it records no name", under(""), &unrelated, "asleep", "active", "", []string{truthUnsettled}},
		{"it records no name, and the city's session has retired", under(""), &unrelated, "retired", "active", "", []string{truthUnsettled}},
		{"it records no name, and both sessions claimed that id last", under(""), nil, "asleep", "active", "gc-2", []string{truthUnsettled}},
		{"it records no name, and the city's session runs", under(""), &unrelated, "active", "active", "", []string{truthUnsettled}},
		{"it records no name, and the city's session claimed that id last and runs", under(""), &unrelated, "active", "active", "gc-2", nil},
		{"it records no name, and the rig's session alone claimed that id", under(""), nil, "asleep", "active", "", nil},
		{"it records no name, and the rig's session finished its own ticket of that id", under(""), &finished, "asleep", "active", "", []string{gone}},
	} {
		for _, confirm := range []string{"", config.DispatchConfirmOn} {
			t.Run(tc.name+", confirm "+confirm, func(t *testing.T) {
				cfg := truthConfig(truthLane("worker-a"), truthLane("worker-b"))
				cfg.Rigs = []config.Rig{{Name: "beta", Path: "/tmp/beta"}}
				cfg.Dispatch.Confirm = confirm
				dir := t.TempDir()
				city := truthFileStore(t, filepath.Join(dir, "city", "beads.json"))
				rig := truthFileStore(t, filepath.Join(dir, "rig", "beads.json"))
				if tc.cityIs == "retired" {
					// gc empties the name of a configured session that has ended.
					retired := truthCreate(t, city, truthNamed("", "rig/front", "active", map[string]string{"session_name": "sess-city"}))
					if err := sessionpkg.NewManagerWithOptions(city, runtime.NewFake()).Close(retired.ID); err != nil {
						t.Fatal(err)
					}
					if b, err := city.Get(retired.ID); err != nil || b.Status != "closed" || b.Metadata["session_name"] != "" {
						t.Fatalf("the session of the city = %+v, %v; want it closed, without its name", b, err)
					}
				} else {
					truthCreate(t, city, makeDispatchSessionBead("", "rig/worker-b", tc.cityIs, map[string]string{
						"session_name": "sess-city", beadmeta.CurrentClaimBeadIDMetadataKey: tc.cityNoted,
					}))
				}
				truthCreate(t, city, tc.city)
				truthCreate(t, rig, makeDispatchSessionBead("", "rig/worker-a", tc.rigIs, map[string]string{
					"session_name": "sess-rig", beadmeta.CurrentClaimBeadIDMetadataKey: "gc-2",
				}))
				if tc.rig != nil {
					truthCreate(t, rig, *tc.rig)
				}
				opts := truthOptions(t, cfg, city)
				opts.RigStores = map[string]beads.Store{"beta": rig}
				requireStatusLines(t, truthStatus(t, opts), tc.want...)
				health, _, err := buildDispatchHealth(opts)
				if err != nil {
					t.Fatal(err)
				}
				var reasons, want []string
				for _, item := range health.Items {
					reasons = append(reasons, item.Reason)
				}
				for _, line := range tc.want {
					reason, _, _ := strings.Cut(line, ":")
					want = append(want, reason)
				}
				if !slices.Equal(reasons, want) {
					t.Errorf("reasons in the health file = %q, want %q", reasons, want)
				}
			})
		}
	}
}

// The recorded name decides between two sessions of one id wherever the other one was:
// gc keeps the sessions it starts for a rig in the city's store, and empties the name of a
// configured one that has ended. What a session's record says of another store's ticket
// is no claim to this one.
func TestDispatchStatusLetsTheNameDecideAlsoAgainstARetiredSession(t *testing.T) {
	const gone = "holder_gone: gc-2 in progress under gc-1 (not live) after 600 s"
	under := func(name string) *beads.Bead {
		b := truthClaimed("", "rig/worker-a", "gc-1")
		b.Metadata[beadmeta.SessionNameMetadataKey] = name
		return &b
	}
	noted := map[string]string{beadmeta.CurrentClaimBeadIDMetadataKey: "gc-2"}
	started := func(store string) map[string]string {
		return map[string]string{
			beadmeta.CurrentClaimBeadIDMetadataKey: "gc-2", beadmeta.TriggerBeadIDMetadataKey: "gc-2", beadmeta.TriggerBeadStoreRefMetadataKey: store,
		}
	}
	for _, tc := range []struct {
		name          string
		cityIs, rigIs string            // the states of the sessions gc-1, sess-city and sess-rig
		cityHas       map[string]string // what their records say beside
		rigHas        map[string]string
		city, rig     *beads.Bead // their tickets gc-2
		want          []string
	}{
		{"the rig's ticket names the city's session, which has retired", "retired", "active", noted, nil, nil, under("sess-city"), []string{gone}},
		{"the rig's ticket names the city's session, which has retired, and the rig's noted that id", "retired", "active", noted, noted, nil, under("sess-city"), []string{gone}},
		{"each ticket names the other store's session, and the rig's has retired", "active", "retired", noted, noted, under("sess-rig"), under("sess-city"), []string{gone + " [city]"}},
		{"the rig's ticket records no name, and its own session was started for the city's", "active", "asleep", started("rig:beta"), started("city:truth-city"), nil, under(""), nil},
	} {
		for _, confirm := range []string{"", config.DispatchConfirmOn} {
			t.Run(tc.name+", confirm "+confirm, func(t *testing.T) {
				cfg := truthConfig(truthLane("worker-a"), truthLane("worker-b"))
				cfg.Rigs = []config.Rig{{Name: "beta", Path: "/tmp/beta"}}
				cfg.Dispatch.Confirm = confirm
				dir := t.TempDir()
				city := truthFileStore(t, filepath.Join(dir, "city", "beads.json"))
				rig := truthFileStore(t, filepath.Join(dir, "rig", "beads.json"))
				for _, side := range []struct {
					store    beads.Store
					name, is string
					has      map[string]string
					ticket   *beads.Bead
				}{{city, "sess-city", tc.cityIs, tc.cityHas, tc.city}, {rig, "sess-rig", tc.rigIs, tc.rigHas, tc.rig}} {
					record := map[string]string{"session_name": side.name}
					maps.Copy(record, side.has)
					if side.is == "retired" {
						s := truthCreate(t, side.store, truthNamed("", "rig/front", "active", record))
						if err := sessionpkg.NewManagerWithOptions(side.store, runtime.NewFake()).Close(s.ID); err != nil {
							t.Fatal(err)
						}
					} else {
						truthCreate(t, side.store, makeDispatchSessionBead("", "rig/worker-b", side.is, record))
					}
					if side.ticket != nil {
						truthCreate(t, side.store, *side.ticket)
					}
				}
				opts := truthOptions(t, cfg, city)
				opts.RigStores = map[string]beads.Store{"beta": rig}
				requireStatusLines(t, truthStatus(t, opts), tc.want...)
			})
		}
	}
}

// A ticket whose holder the records do not settle is no overdue one: a session that
// runs can hold it. One that was overdue before stays so until they do.
func TestDispatchTickCallsNoUnsettledHolderOverdue(t *testing.T) {
	cfg := truthConfig(truthLane("worker-a"), truthLane("worker-b"))
	cfg.Rigs = []config.Rig{{Name: "beta", Path: "/tmp/beta"}}
	cfg.Dispatch.Confirm = config.DispatchConfirmOn
	for _, tc := range []struct {
		name      string
		was       []dispatchHealthItem
		wantState string
		overdue   int
	}{
		{"at the first look", nil, string(dispatchItemStateQueued), 0},
		{
			"after a look that called it overdue",
			[]dispatchHealthItem{{Kind: "ticket", ID: "gc-2", State: string(dispatchItemStateOverdue), Reason: "holder_gone"}},
			string(dispatchItemStateOverdue), 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := truthOptions(t, cfg, truthStore(makeDispatchSessionBead("gc-1", "rig/worker-b", "asleep", map[string]string{"session_name": "sess-city"}), truthClaimed("gc-2", "rig/worker-a", "gc-1")))
			opts.RigStores = map[string]beads.Store{"beta": truthStore(
				makeDispatchSessionBead("gc-1", "rig/worker-a", "active", map[string]string{"session_name": "sess-rig", beadmeta.CurrentClaimBeadIDMetadataKey: "gc-2"}),
				beads.Bead{ID: "gc-2", Title: "unrelated", Type: "task", Status: "open"},
			)}
			recorder := events.NewFake()
			opts.Events = recorder
			if tc.was != nil {
				if err := writeDispatchHealth(opts.CityPath, dispatchHealth{CheckedAt: truthNow.Add(-time.Minute).Format(time.RFC3339), StoresNamed: true, OverdueCount: 1, Items: tc.was}); err != nil {
					t.Fatal(err)
				}
			}
			var stdout, stderr bytes.Buffer
			if code := runDispatchTick(opts, &stdout, &stderr); code != 0 {
				t.Fatalf("gc dispatch tick = %d; stderr=%q", code, stderr.String())
			}
			health, _, err := readDispatchHealth(opts.CityPath)
			if err != nil {
				t.Fatal(err)
			}
			if len(health.Items) != 1 || health.Items[0].Reason != "holder_unsettled" || health.Items[0].State != tc.wantState || health.OverdueCount != tc.overdue {
				t.Errorf("the health file = %+v, want gc-2 as holder_unsettled and %s", health, tc.wantState)
			}
			if len(recorder.Events) != 0 {
				t.Errorf("events = %+v, want none", recorder.Events)
			}
		})
	}
}

// Work is assigned to a session under more names than its id, and the switch changes
// nothing in who holds it. Who has a name now comes before who had it.
func TestDispatchStatusFindsAHolderByEveryNameItIsAssignedUnder(t *testing.T) {
	const gone = "holder_gone: gc-2 in progress under desk (not live) after 600 s"
	for _, tc := range []struct {
		name     string
		assignee string
		recorded string            // the session name on the ticket
		session  map[string]string // what the record of the rig's live session says beside
		other    map[string]string // the record of a sleeping session of the city, nil for none
		want     []string
	}{
		{"a former alias", "desk", "", map[string]string{"alias_history": "lead,desk"}, nil, nil},
		{"its configured identity", "rig/front", "", map[string]string{"alias": "", "configured_named_identity": "rig/front"}, nil, nil},
		{"a name that nobody has, beside its own", "desk", "sess-rig", nil, nil, nil},
		{"its own name alone", "", "sess-rig", nil, nil, nil},
		{"a former alias that is another's alias by now", "desk", "", map[string]string{"alias_history": "desk"}, map[string]string{"alias": "desk"}, []string{gone}},
		{"a former alias that is another's configured identity", "desk", "", map[string]string{"alias_history": "desk"}, map[string]string{"configured_named_identity": "desk"}, []string{gone}},
		{"a former alias, beside another's name", "desk", "sess-city", map[string]string{"alias_history": "desk"}, map[string]string{}, []string{gone}},
	} {
		for _, confirm := range []string{"", config.DispatchConfirmOn} {
			t.Run(tc.name+", confirm "+confirm, func(t *testing.T) {
				cfg := truthConfig(truthLane("worker-a"), truthLane("worker-b"))
				cfg.Workspace.Prefix = "ct"
				cfg.Rigs = []config.Rig{{Name: "beta", Path: "/tmp/beta", Prefix: "bt"}}
				cfg.Dispatch.Confirm = confirm
				dir := t.TempDir()
				city := truthFileStore(t, filepath.Join(dir, "city", "beads.json"))
				rig := truthFileStore(t, filepath.Join(dir, "rig", "beads.json"))
				truthCreate(t, city, beads.Bead{Title: "done", Type: "task", Status: "closed"})
				ticket := truthClaimed("", "rig/worker-a", "")
				ticket.Assignee, ticket.Metadata[beadmeta.SessionNameMetadataKey] = tc.assignee, tc.recorded
				truthCreate(t, city, ticket)
				if tc.other != nil {
					record := map[string]string{"session_name": "sess-city"}
					maps.Copy(record, tc.other)
					truthCreate(t, city, makeDispatchSessionBead("", "rig/worker-b", "asleep", record))
				}
				record := map[string]string{"session_name": "sess-rig", beadmeta.TriggerBeadIDMetadataKey: "gc-2"}
				maps.Copy(record, tc.session)
				truthCreate(t, rig, makeDispatchSessionBead("", "rig/worker-a", "active", record))
				opts := truthOptions(t, cfg, city)
				opts.RigStores = map[string]beads.Store{"beta": rig}
				requireStatusLines(t, truthStatus(t, opts), tc.want...)
			})
		}
	}
}

// File stores give their tickets ids under no prefix of theirs. A rig that has read
// its own store and has no ticket of the id its session was started for leaves the
// one of another store that names the session.
func TestDispatchStatusFindsTheOnlyTicketARigSessionWasStartedFor(t *testing.T) {
	const gone = "holder_gone: gc-2 in progress under gc-1 (not live) after 600 s"
	for _, tc := range []struct {
		name   string
		unread bool   // the rig's store does not answer for the id
		holder string // the session the city's ticket names
		want   []string
	}{
		{"it names the session", false, "gc-1", nil},
		{"it names another", false, "gc-7", []string{strings.Replace(gone, "gc-1", "gc-7", 1)}},
		{"it names nobody", false, "", []string{strings.Replace(gone, "gc-1", "unknown", 1)}},
		{"the rig's store cannot be read for it", true, "gc-1", []string{gone}},
	} {
		for _, confirm := range []string{"", config.DispatchConfirmOn} {
			t.Run(tc.name+", confirm "+confirm, func(t *testing.T) {
				cfg := truthConfig(truthLane("worker-a"))
				cfg.Workspace.Prefix = "ct"
				cfg.Rigs = []config.Rig{{Name: "beta", Path: "/tmp/beta", Prefix: "bt"}}
				cfg.Dispatch.Confirm = confirm
				dir := t.TempDir()
				city := truthFileStore(t, filepath.Join(dir, "city", "beads.json"))
				rig := truthFileStore(t, filepath.Join(dir, "rig", "beads.json"))
				truthCreate(t, city, beads.Bead{Title: "done", Type: "task", Status: "closed"})
				ticket := truthClaimed("", "rig/worker-a", tc.holder)
				if tc.holder != "" {
					ticket.Metadata[beadmeta.SessionNameMetadataKey] = "sess-rig"
				}
				truthCreate(t, city, ticket)
				truthCreate(t, rig, makeDispatchSessionBead("", "rig/worker-a", "active", map[string]string{
					"session_name": "sess-rig", beadmeta.TriggerBeadIDMetadataKey: "gc-2",
				}))
				opts := truthOptions(t, cfg, city)
				opts.RigStores = map[string]beads.Store{"beta": rig}
				if tc.unread {
					opts.RigStores["beta"] = &failingReadStore{Store: rig, getErr: func(id string) error {
						if id == "gc-2" {
							return errors.New("the read was cut off")
						}
						return nil
					}}
				}
				requireStatusLines(t, truthStatus(t, opts), tc.want...)
			})
		}
	}
}

// A migration leaves a copy of a ticket in the city's work ledger. What a drained
// session is bound to is the ticket itself, whichever store the check starts from.
func TestDispatchStatusExplainsADrainedSessionAlikeForEveryStoresTicket(t *testing.T) {
	left := beads.Bead{ID: "gc-2", Title: "moved", Type: "task", Status: "open"}
	claimed := left
	claimed.Status, claimed.Assignee = "in_progress", "sess-a"
	moved := left
	moved.Status = "closed"
	noted := map[string]string{beadmeta.CurrentClaimBeadIDMetadataKey: "gc-2"}
	for _, tc := range []struct {
		name   string
		left   beads.Bead
		record map[string]string
	}{
		{"by its last claim", left, noted},
		{"by its last claim, which the copy shows under way", claimed, noted},
		{"by the ticket it was started for", left, map[string]string{beadmeta.TriggerBeadIDMetadataKey: "gc-2"}},
		{"by the ticket it was started for in a named store", left, map[string]string{beadmeta.TriggerBeadIDMetadataKey: "gc-2", beadmeta.TriggerBeadStoreRefMetadataKey: "city:truth-city"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			work := truthStore(tc.left, truthTicket("gc-7", "rig/worker-a", nil))
			graph := truthStore(moved, truthTicket("gcg-7", "rig/worker-a", nil), makeDispatchSessionBead("sess-a", "rig/worker-a", "drained", tc.record))
			opts := truthOptions(t, truthConfig(truthLane("worker-a")), work)
			opts.SessionStore, opts.MailStore = graph, graph
			routes := splitRoutes(graph)
			registerResidencyRoutes(opts.CityPath, routes, func() beads.Store { return work })
			t.Cleanup(func() { unregisterResidencyRoutes(opts.CityPath, routes) })
			requireStatusLines(t, truthStatus(t, opts),
				"not claimed: gc-7 (sess-a is bound to gc-2 (closed) and drains at each wake)",
				"not claimed: gcg-7 (sess-a is bound to gc-2 (closed) and drains at each wake)",
			)
		})
	}
}

// A gate that the store has opened is not what keeps a ticket back under a parent
// that is held: the status names the parent, and what holds it.
func TestDispatchStatusNamesTheHeldParentAndNoOpenGate(t *testing.T) {
	const open, closed = beadslib.StatusOpen, beadslib.StatusClosed
	gate := func(spawner string) *beadslib.Dependency {
		return gatedEdge(beadslib.DependencyType("waits-for"), spawner, "")
	}
	under := func(parent string) *beadslib.Dependency { return gatedEdge(beadslib.DepParentChild, parent, "") }
	const held = "t-6 (open), which is held by t-7 (open)"
	for _, tc := range []struct {
		name           string
		spawner, child beadslib.Status // of the ticket's own gate
		holds          *beadslib.Dependency
		want           string
	}{
		{"the parent waits on a ticket", open, closed, gatedEdge(beadslib.DepBlocks, "t-7", ""), held},
		{"the parent waits at a gate", open, closed, gate("t-7"), held},
		{"the parent waits at a gate, and the ticket's spawner has closed", closed, closed, gate("t-7"), held},
		{"the ticket's own gate is shut too", open, open, gate("t-7"), "t-2 (open)"},
	} {
		for _, confirm := range []string{"", config.DispatchConfirmOn} {
			t.Run(tc.name+", confirm "+confirm, func(t *testing.T) {
				ticket := gatedIssue("t-1", open, gate("t-2"), under("t-6"))
				meta, err := json.Marshal(truthTicket("t-1", "rig/worker-a", nil).Metadata)
				if err != nil {
					t.Fatal(err)
				}
				ticket.Metadata = meta
				store := beads.NewNativeDoltStoreWithStorage(&gatedStorage{wispStepNativeStorage: &wispStepNativeStorage{issues: []*beadslib.Issue{
					ticket, gatedIssue("t-2", tc.spawner), gatedIssue("t-3", tc.child, under("t-2")),
					gatedIssue("t-6", open, tc.holds), gatedIssue("t-7", open), gatedIssue("t-8", open, under("t-7")),
				}}}, "test")
				cfg := truthConfig(truthLane("worker-a"))
				cfg.Dispatch.Confirm = confirm
				requireStatusLines(t, truthStatus(t, truthOptions(t, cfg, store)), "not claimed after 600 s: t-1 (it is blocked by "+tc.want+")")
			})
		}
	}
}

// The note of a session's last claim is an id alone.
func TestDispatchStatusFindsTheTicketASessionsNoteMeans(t *testing.T) {
	cfg := truthConfig(truthLane("worker-a"))
	cfg.Rigs = []config.Rig{{Name: "beta", Path: "/tmp/beta"}}
	noted := makeDispatchSessionBead("sess-a", "rig/worker-a", "active", map[string]string{beadmeta.CurrentClaimBeadIDMetadataKey: "gc-2"})
	somebodys := beads.Bead{ID: "gc-2", Title: "another", Type: "task", Status: "in_progress", Assignee: "somebody"}
	before := truthClaimed("gc-2", "", "sess-a")
	before.Status = "closed"
	waiting := truthTicket("gc-9", "rig/worker-a", nil)
	for _, on := range []string{"", config.DispatchConfirmOn} {
		cfg.Dispatch.Confirm = on
		for _, tc := range []struct {
			name      string
			city, rig []beads.Bead
			want      []string
		}{
			{"the rig's, beside one somebody else holds", []beads.Bead{noted, somebodys}, []beads.Bead{truthClaimed("gc-2", "rig/worker-a", "sess-a")}, nil},
			{"the rig's, beside one the session did before", []beads.Bead{noted, before}, []beads.Bead{truthClaimed("gc-2", "rig/worker-a", "sess-a")}, nil},
			{
				"the city's, which is done, beside one somebody else holds",
				[]beads.Bead{noted, waiting, {ID: "gc-2", Title: "done", Type: "task", Status: "closed"}},
				[]beads.Bead{somebodys},
				[]string{"not claimed after 600 s: gc-9 (sess-a is active and has not run its claim)"},
			},
		} {
			t.Run(tc.name+", confirm "+on, func(t *testing.T) {
				opts := truthOptions(t, cfg, truthStore(tc.city...))
				opts.RigStores = map[string]beads.Store{"beta": truthStore(tc.rig...)}
				requireStatusLines(t, truthStatus(t, opts), tc.want...)
			})
		}
	}
}

// A migration leaves a copy of a session in the city's own store, where it stays
// open for good.
func TestDispatchHealthJudgesAReaderByTheStoreOfTheSessions(t *testing.T) {
	mail := beads.Bead{
		ID: "gc-2", Title: "a mail", Type: "message", Status: "open", From: "asker", Assignee: "gc-1",
		CreatedAt: truthNow.Add(-time.Hour), Metadata: map[string]string{
			"mail.notify": "true", "mail.reader_session": "gc-1", "mail.ack_at": truthNow.Add(-time.Hour).Format(time.RFC3339),
			"mail.ack_session": "gc-1", "mail.ack_incarnation": "1", "mail.ack_kind": "injected",
		},
	}
	opts := truthOptions(t, truthConfig(truthLane("worker-a")), truthStore(makeDispatchSessionBead("gc-1", "rig/worker-a", "active", nil)))
	opts.SessionStore = truthStore(makeDispatchSessionBead("gc-1", "rig/worker-a", "closed", nil))
	opts.MailStore = truthStore(mail)
	health, _, err := buildDispatchHealth(opts)
	if err != nil {
		t.Fatal(err)
	}
	if len(health.Items) != 1 || health.Items[0].Reason != string(dispatchReasonHolderGone) {
		t.Errorf("items of the health file = %+v, want gc-2 without a reader", health.Items)
	}
}

func TestDispatchHealthDoesNotTakeAnotherStoresSessionForTheReader(t *testing.T) {
	cfg := truthConfig(truthLane("worker-a"), truthLane("worker-b"))
	cfg.Rigs = []config.Rig{{Name: "beta", Path: "/tmp/beta"}}
	mail := beads.Bead{
		ID: "gc-2", Title: "a mail", Type: "message", Status: "open", From: "asker", Assignee: "gc-1",
		CreatedAt: truthNow.Add(-time.Hour), Metadata: map[string]string{
			"mail.notify": "true", "mail.reader_session": "gc-1", "mail.ack_at": truthNow.Add(-time.Hour).Format(time.RFC3339),
			"mail.ack_session": "gc-1", "mail.ack_incarnation": "1", "mail.ack_kind": "injected",
		},
	}
	opts := truthOptions(t, cfg, truthStore(mail, makeDispatchSessionBead("gc-1", "rig/worker-a", "closed", nil)))
	opts.RigStores = map[string]beads.Store{"beta": truthStore(makeDispatchSessionBead("gc-1", "rig/worker-b", "active", nil))}

	health, _, err := buildDispatchHealth(opts)
	if err != nil {
		t.Fatal(err)
	}
	if len(health.Items) != 1 || health.Items[0].ID != "gc-2" || health.Items[0].Reason != string(dispatchReasonHolderGone) {
		t.Errorf("items of the health file = %+v, want gc-2 without a reader", health.Items)
	}
	var stdout, stderr bytes.Buffer
	if code := runMailStatus(opts, "gc-2", false, &stdout, &stderr); code != 0 || !strings.Contains(stdout.String(), "overdue (reader_not_live)") {
		t.Errorf("gc mail status = %d, %q %q; want the same answer", code, stdout.String(), stderr.String())
	}
}

// bd show, in every release before 1.4.0, records the ticket it shows as the one
// a later bd update without an id changes.
func TestDispatchStatusLeavesTheLastTouchedTicketAlone(t *testing.T) {
	ledger := newSlingBdLedger()
	row := func(id, typ, status, assignee string, meta map[string]any) {
		ledger.add(id, typ)
		ledger.rows[id]["status"], ledger.rows[id]["assignee"], ledger.rows[id]["metadata"] = status, assignee, meta
		if typ == "session" {
			ledger.rows[id]["labels"] = []string{"gc:session"}
		}
	}
	session := func(id, lane, state string, more map[string]any) {
		meta := map[string]any{"template": lane, "session_name": id, "state": state}
		maps.Copy(meta, more)
		row(id, "session", "open", "", meta)
	}
	row("bt-last", "task", "open", "", map[string]any{})
	row("bt-done", "task", "closed", "", map[string]any{})
	row("bt-1", "task", "open", "", map[string]any{beadmeta.RoutedToMetadataKey: "rig/worker-a"})
	row("bt-2", "task", "open", "", map[string]any{beadmeta.RoutedToMetadataKey: "rig/worker-b"})
	row("bt-3", "task", "in_progress", "bt-gone", map[string]any{beadmeta.RoutedToMetadataKey: "rig/worker-a", beadmeta.SessionIDMetadataKey: "bt-gone"})
	session("bt-live", "rig/worker-a", "active", map[string]any{beadmeta.CurrentClaimBeadIDMetadataKey: "bt-done"})
	session("bt-old", "rig/worker-b", "drained", map[string]any{beadmeta.CurrentClaimBeadIDMetadataKey: "bt-done"})
	ledger.lastTouched = "bt-last"

	cfg := truthConfig(truthLane("worker-a"), truthLane("worker-b"))
	cfg.Rigs = []config.Rig{{Name: "beta", Path: "/tmp/beta"}}
	opts := truthOptions(t, cfg, truthStore())
	opts.RigStores = map[string]beads.Store{"beta": beads.NewBdStore(t.TempDir(), ledger.run)}
	got := truthStatus(t, opts)
	if len(got) != 3 || !strings.Contains(got[0], "bt-live") || !strings.Contains(got[1], "bt-old is bound to bt-done (closed)") || !strings.HasPrefix(got[2], "holder_gone: bt-3") {
		t.Errorf("status lines = %q, want bt-1 beside bt-live, bt-2 behind bt-old and bt-3 without its holder", got)
	}
	if ledger.lastTouched != "bt-last" {
		t.Errorf("a bare bd update after gc dispatch status would change %s, want bt-last; bd calls: %q", ledger.lastTouched, ledger.calls)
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

	if got, want := truthTick(t, opts), []string{"gc-1 overdue:ticket:lane_asleep", "gc-1 overdue:ticket:lane_asleep [rig beta]"}; !slices.Equal(got, want) {
		t.Fatalf("events of the first tick = %q, want %q", got, want)
	}
	if err := rig.Close("gc-1"); err != nil {
		t.Fatal(err)
	}
	if got, want := truthTick(t, opts), []string{"gc-1 cleared:ticket [rig beta]"}; !slices.Equal(got, want) {
		t.Fatalf("events once the rig's ticket is closed = %q, want %q", got, want)
	}
	if err := city.Close("gc-1"); err != nil {
		t.Fatal(err)
	}
	if got, want := truthTick(t, opts), []string{"gc-1 cleared:ticket"}; !slices.Equal(got, want) {
		t.Fatalf("events once the city's ticket is closed = %q, want %q", got, want)
	}
}

// truthTick runs gc dispatch tick and returns the overdue events it recorded.
func truthTick(t *testing.T, opts dispatchScanOptions) []string {
	t.Helper()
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

// A scope the check did not read says nothing about its tickets.
func TestDispatchTickKeepsAnOverdueTicketItCouldNotReadAgain(t *testing.T) {
	cfg := truthConfig(truthLane("worker-a"))
	cfg.Dispatch.Confirm = config.DispatchConfirmOn
	cfg.Rigs = []config.Rig{{Name: "beta", Path: "/tmp/beta"}}
	for name, breakIt := range map[string]func(opts *dispatchScanOptions, down *bool){
		"its list fails":         func(_ *dispatchScanOptions, down *bool) { *down = true },
		"its store did not open": func(o *dispatchScanOptions, _ *bool) { o.RigStores, o.SkippedScopes = nil, []string{"rig beta"} },
		"the rig is suspended":   func(o *dispatchScanOptions, _ *bool) { o.RigStores, o.UnopenedScopes = nil, []string{"rig beta"} },
	} {
		t.Run(name, func(t *testing.T) {
			down := false
			rig := truthStore(truthTicket("bt-1", "rig/worker-a", nil))
			good := truthOptions(t, cfg, truthStore())
			good.RigStores = map[string]beads.Store{"beta": &failingReadStore{Store: rig, listErr: func(beads.ListQuery) error { return failWhen(down, errors.New("the rig's store is down")) }}}
			broken := good
			tick := func(readable bool) []string {
				if down = false; readable {
					return truthTick(t, good)
				}
				breakIt(&broken, &down)
				return truthTick(t, broken)
			}

			if got := tick(true); len(got) != 1 || !strings.HasPrefix(got[0], "bt-1 overdue:ticket") {
				t.Fatalf("events of the first tick = %q, want bt-1 overdue", got)
			}
			for range 2 {
				if got := tick(false); len(got) != 0 {
					t.Errorf("events of a tick that did not read the rig = %q, want none", got)
				}
			}
			health, _, err := readDispatchHealth(good.CityPath)
			if err != nil {
				t.Fatal(err)
			}
			if health.OverdueCount != 0 || health.State == dispatchHealthStateOverdue {
				t.Errorf("health after it = %+v, want no ticket counted that the check did not read", health)
			}
			raw, err := os.ReadFile(dispatchHealthPath(good.CityPath))
			if err != nil {
				t.Fatal(err)
			}
			if want := `"read_at": "` + truthNow.Format(time.RFC3339) + `"`; !strings.Contains(string(raw), want) {
				t.Errorf("health file = %s, want bt-1 with %s, the last time it was read", raw, want)
			}
			if got := tick(true); len(got) != 0 {
				t.Errorf("events of the next good tick = %q, want none: bt-1 did not change", got)
			}

			tick(false)
			if err := rig.Close("bt-1"); err != nil {
				t.Fatal(err)
			}
			if got := tick(false); len(got) != 0 {
				t.Errorf("events before the rig is read again = %q, want none", got)
			}
			if got := tick(true); len(got) != 1 || !strings.HasPrefix(got[0], "bt-1 cleared:ticket") {
				t.Errorf("events of the tick that reads it closed = %q, want bt-1 cleared once", got)
			}
			if got := tick(true); len(got) != 0 {
				t.Errorf("events after that = %q, want none", got)
			}
		})
	}
}

// Nor does it say anything about a ticket of another store that waits behind it.
func TestDispatchTickJudgesNoTicketByARigItCouldNotRead(t *testing.T) {
	cfg := truthConfig(truthLane("worker-a"))
	cfg.Dispatch.Confirm = config.DispatchConfirmOn
	cfg.Rigs = []config.Rig{{Name: "beta", Path: "/tmp/beta"}}
	down := errors.New("the rig's store is down")
	claim := map[string]string{beadmeta.CurrentClaimBeadIDMetadataKey: "gc-1"}
	for _, tc := range []struct {
		name      string
		city, rig []beads.Bead
		first     string // the event of the first good tick
	}{
		{
			"behind an idle session whose own ticket is the rig's",
			[]beads.Bead{truthTicket("gc-1", "rig/worker-a", nil), makeDispatchSessionBead("sess-a", "rig/worker-a", "active", map[string]string{
				"gc.trigger_bead_id": "bt-1", "gc.trigger_bead_store_ref": "rig:beta",
			})},
			[]beads.Bead{{ID: "bt-1", Title: "done", Type: "task", Status: "closed"}},
			"gc-1 overdue:ticket",
		},
		{
			"held by a session of the rig",
			[]beads.Bead{truthClaimed("gc-1", "rig/worker-a", "bt-sess")},
			[]beads.Bead{makeDispatchSessionBead("bt-sess", "rig/worker-a", "active", claim)},
			"",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			city, broken := truthStore(tc.city...), false
			opts := truthOptions(t, cfg, city)
			opts.RigStores = map[string]beads.Store{"beta": &failingReadStore{Store: truthStore(tc.rig...), listErr: func(beads.ListQuery) error { return failWhen(broken, down) }}}
			if got := strings.Join(truthTick(t, opts), "; "); !strings.HasPrefix(got, tc.first) || (got == "") != (tc.first == "") {
				t.Fatalf("events of the first tick = %q, want %q", got, tc.first)
			}
			for _, broken = range []bool{true, true, false, true, false} {
				if got := truthTick(t, opts); len(got) != 0 {
					t.Errorf("events with the rig unreadable %v = %q, want none: gc-1 did not change", broken, got)
				}
				health, _, err := readDispatchHealth(opts.CityPath)
				if err != nil {
					t.Fatal(err)
				}
				// The store of gc-1 was read, so it counts as what it was.
				if got := health.OverdueCount == 1; got != (tc.first != "") {
					t.Errorf("health with the rig unreadable %v = %+v, want gc-1 counted as overdue: %v", broken, health, tc.first != "")
				}
			}
			if tc.first == "" {
				return
			}
			broken = true
			if err := city.Close("gc-1"); err != nil {
				t.Fatal(err)
			}
			if got := truthTick(t, opts); !slices.Equal(got, []string{"gc-1 cleared:ticket"}) {
				t.Errorf("events once gc-1 is closed in the store that was read = %q, want it cleared", got)
			}
		})
	}
}

// A store that was not read hides no holder that cannot live in it.
func TestDispatchTickReportsAGoneHolderBesideARigItCouldNotRead(t *testing.T) {
	for _, tc := range []struct {
		name     string
		prefix   string // of the city's own ids
		holder   string
		sessions []beads.Bead
	}{
		{"its id is the city's, and its record is gone", "gc", "gc-55", nil},
		{"its record in the city says it has ended", "", "sess-a", []beads.Bead{makeDispatchSessionBead("sess-a", "rig/worker-a", "closed", nil)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := truthConfig(truthLane("worker-a"))
			cfg.Workspace.Prefix = tc.prefix
			cfg.Dispatch.Confirm = config.DispatchConfirmOn
			cfg.Rigs = []config.Rig{{Name: "beta", Path: "/tmp/beta", Prefix: "bt"}}
			opts := truthOptions(t, cfg, truthStore(append(tc.sessions, truthClaimed("gc-1", "rig/worker-a", tc.holder))...))
			opts.RigStores = map[string]beads.Store{"beta": &failingReadStore{Store: truthStore(), listErr: func(beads.ListQuery) error { return errors.New("down") }}}
			if got := truthTick(t, opts); !slices.Equal(got, []string{"gc-1 overdue:ticket:holder_gone"}) {
				t.Errorf("events of the first tick = %q, want gc-1 overdue", got)
			}
			if got := truthTick(t, opts); len(got) != 0 {
				t.Errorf("events of the next = %q, want none", got)
			}
		})
	}
}

// A health file of an older gc names no store.
func TestDispatchTickKnowsTheTicketsOfAnOlderHealthFile(t *testing.T) {
	cfg := truthConfig(truthLane("worker-a"))
	cfg.Dispatch.Confirm = config.DispatchConfirmOn
	cfg.Rigs = []config.Rig{{Name: "beta", Path: "/tmp/beta", Prefix: "bt"}}
	older := func(t *testing.T, opts dispatchScanOptions, ids ...string) {
		t.Helper()
		var items []string
		for _, id := range ids {
			items = append(items, `{"kind":"ticket","id":"`+id+`","target":"rig/worker-a","state":"overdue","reason":"lane_asleep","age_seconds":590,"bound_seconds":180}`)
		}
		path := dispatchHealthPath(opts.CityPath)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		file := `{"state":"overdue","checked_at":"` + truthNow.Add(-10*time.Second).Format(time.RFC3339) + `","overdue_count":1,"items":[` + strings.Join(items, ",") + `]}`
		if err := os.WriteFile(path, []byte(file), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	setup := func(t *testing.T, rig ...beads.Bead) dispatchScanOptions {
		opts := truthOptions(t, cfg, truthStore(truthTicket("gc-1", "rig/worker-a", nil)))
		opts.RigStores = map[string]beads.Store{"beta": truthStore(rig...)}
		return opts
	}

	t.Run("the tickets did not change", func(t *testing.T) {
		opts := setup(t, truthTicket("bt-1", "rig/worker-a", nil))
		older(t, opts, "bt-1", "gc-1")
		for range 2 {
			if got := truthTick(t, opts); len(got) != 0 {
				t.Errorf("events = %q, want none", got)
			}
		}
	})
	t.Run("one was closed and one is new", func(t *testing.T) {
		opts := setup(t, truthTicket("bt-2", "rig/worker-a", nil))
		older(t, opts, "bt-1", "gc-1")
		if got := truthTick(t, opts); len(got) != 2 || !strings.HasPrefix(got[0], "bt-2 overdue:ticket") || got[1] != "bt-1 cleared:ticket" {
			t.Errorf("events = %q, want bt-2 overdue and bt-1 cleared", got)
		}
	})
	t.Run("the rig cannot be read", func(t *testing.T) {
		opts := setup(t, truthTicket("bt-1", "rig/worker-a", nil))
		older(t, opts, "bt-1", "gc-1")
		broken := opts
		broken.RigStores, broken.SkippedScopes = nil, []string{"rig beta"}
		for _, o := range []dispatchScanOptions{broken, opts} {
			if got := truthTick(t, o); len(got) != 0 {
				t.Errorf("events = %q, want none", got)
			}
		}
	})
	t.Run("a new file's own ticket is the city's", func(t *testing.T) {
		opts := setup(t)
		truthTick(t, opts)
		if err := opts.CityStore.Close("gc-1"); err != nil {
			t.Fatal(err)
		}
		opts.RigStores = map[string]beads.Store{"beta": truthStore(truthTicket("gc-1", "rig/worker-a", nil))}
		if got := truthTick(t, opts); len(got) != 2 || !strings.HasPrefix(got[0], "gc-1 overdue:ticket") || got[1] != "gc-1 cleared:ticket" {
			t.Errorf("events = %q, want the rig's gc-1 overdue and the city's cleared", got)
		}
	})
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

// bd's blocked list, which gives the verdict in bd's embedded mode, leaves out a ticket
// that only a gate with a closed or a pinned spawner keeps back.
func TestDispatchStatusNamesAGateThatBdsBlockedListLeavesOut(t *testing.T) {
	const open, closed, pinned = beadslib.StatusOpen, beadslib.StatusClosed, beadslib.Status("pinned")
	gate := func(spawner string) *beadslib.Dependency {
		return gatedEdge(beadslib.DependencyType("waits-for"), spawner, "")
	}
	under := func(parent string) *beadslib.Dependency { return gatedEdge(beadslib.DepParentChild, parent, "") }
	for _, tc := range []struct {
		name  string
		edges []*beadslib.Dependency // of the ticket
		rows  []*beadslib.Issue
		want  string
	}{
		{
			"the parent's, its spawner has closed",
			[]*beadslib.Dependency{gate("t-2"), under("t-6")},
			[]*beadslib.Issue{
				gatedIssue("t-2", open), gatedIssue("t-3", closed, under("t-2")),
				gatedIssue("t-6", open, gate("t-7")), gatedIssue("t-7", closed), gatedIssue("t-8", open, under("t-7")),
			},
			"t-6 (open), which is held by t-7 (closed, but its child t-8 is open)",
		},
		{
			"the parent's, its spawner is pinned",
			[]*beadslib.Dependency{gate("t-2"), under("t-6")},
			[]*beadslib.Issue{
				gatedIssue("t-2", open), gatedIssue("t-3", closed, under("t-2")),
				gatedIssue("t-6", open, gate("t-7")), gatedIssue("t-7", pinned), gatedIssue("t-8", open, under("t-7")),
			},
			"t-6 (open), which is held by t-7 (open)",
		},
		{
			"its own, the spawner is pinned",
			[]*beadslib.Dependency{gate("t-2")},
			[]*beadslib.Issue{gatedIssue("t-2", pinned), gatedIssue("t-3", open, under("t-2"))},
			"t-2 (open)",
		},
	} {
		for _, confirm := range []string{"", config.DispatchConfirmOn} {
			t.Run(tc.name+", confirm "+confirm, func(t *testing.T) {
				ticket := gatedIssue("t-1", open, tc.edges...)
				meta, err := json.Marshal(truthTicket("t-1", "rig/worker-a", nil).Metadata)
				if err != nil {
					t.Fatal(err)
				}
				ticket.Metadata = meta
				store := newGatedBdStore(t, gatedBd{gatedStorage: &gatedStorage{wispStepNativeStorage: &wispStepNativeStorage{issues: append([]*beadslib.Issue{ticket}, tc.rows...)}}})
				cfg := truthConfig(truthLane("worker-a"))
				cfg.Dispatch.Confirm = confirm
				requireStatusLines(t, truthStatus(t, truthOptions(t, cfg, store)), "not claimed after 600 s: t-1 (it is blocked by "+tc.want+")")
			})
		}
	}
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

// truthNamed is a session of rig/pool under a configured name.
func truthNamed(id, identity, state string, more map[string]string) beads.Bead {
	meta := map[string]string{"alias": identity, "agent_name": identity, "configured_named_session": "true", "configured_named_identity": identity}
	maps.Copy(meta, more)
	return makeDispatchSessionBead(id, "rig/pool", state, meta)
}

// truthByHand is a session of rig/pool that an operator opened under an alias of
// their own (gc session new rig/pool --alias helper).
func truthByHand(state string, more map[string]string) beads.Bead {
	meta := map[string]string{"session_origin": "manual"}
	maps.Copy(meta, more)
	maps.Copy(meta, map[string]string{"alias": "helper", "configured_named_session": "", "configured_named_identity": ""})
	return makeDispatchSessionBead("sess-hand", "rig/pool", state, meta)
}

// An on-demand named session is started for the work assigned to it. Where
// always-on seats serve the template, work routed there is not for it.
func TestDispatchStatusLeavesAnOnDemandSessionOutOfTheLane(t *testing.T) {
	cfg := truthConfig(config.Agent{Name: "pool", Dir: "rig"})
	cfg.NamedSessions = []config.NamedSession{
		{Name: "front", Template: "pool", Dir: "rig", Mode: "always"},
		{Name: "desk", Template: "pool", Dir: "rig", Mode: "on_demand"},
	}
	until := truthNow.Add(time.Hour).Format(time.RFC3339)
	held := truthNamed("sess-front", "rig/front", "asleep", map[string]string{"held_until": until})
	asleep := truthNamed("sess-desk", "rig/desk", "asleep", nil)
	busy := func(id, identity string) []beads.Bead {
		return []beads.Bead{
			truthClaimed("held-"+id, "", id),
			truthNamed(id, identity, "active", map[string]string{beadmeta.CurrentClaimBeadIDMetadataKey: "held-" + id}),
		}
	}
	ticket := truthTicket("gc-1", "rig/pool", nil)
	for _, tc := range []struct {
		name string
		rows []beads.Bead
		want string
	}{
		{"the seat is held", []beads.Bead{held, asleep, ticket}, "queued: gc-1 on rig/pool (sess-front is held until " + until + ")"},
		{"the seat sleeps and the other works", append(busy("sess-desk", "rig/desk"), truthNamed("sess-front", "rig/front", "asleep", nil), ticket), "not claimed after 600 s: gc-1 (sess-front is asleep; no wake requested)"},
		{"the other alone has a record", []beads.Bead{asleep, ticket}, "not claimed after 600 s: gc-1 (lane rig/pool is asleep; no live session)"},
		{"the ticket names the other", []beads.Bead{held, asleep, truthTicket("gc-1", "rig/desk", nil)}, "not claimed after 600 s: gc-1 (sess-desk is asleep; no wake requested)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requireStatusLines(t, truthStatus(t, truthOptions(t, cfg, truthStore(tc.rows...))), tc.want)
		})
	}

	t.Run("the ticket is assigned to the other", func(t *testing.T) {
		assigned := ticket
		assigned.Assignee = "rig/desk"
		store := truthStore(held, asleep, assigned)
		on := *cfg
		on.Dispatch.Confirm = config.DispatchConfirmOn
		// gc sling asks like this after the route.
		exp := explainDispatch(dispatchExplainInput{
			Bead: assigned, Now: truthNow, Cfg: &on, CityPath: t.TempDir(), SessionStore: store, WorkStore: store, Force: true, Reassign: true,
		})
		if exp.Reason != dispatchReasonLaneAsleep || exp.SessionID != "sess-desk" {
			t.Errorf("explanation = %s of %q (%s), want sess-desk asleep", exp.Reason, exp.SessionID, exp.Line)
		}
	})
}

// A session's own name wins: work routed to it is its own, also where the route is
// the name of a template that an always-on session of another name serves.
func TestDispatchStatusNamesTheSessionWhoseOwnNameIsTheRoute(t *testing.T) {
	cfg := truthConfig(config.Agent{Name: "pool", Dir: "rig", MaxActiveSessions: intPtr(2)})
	cfg.NamedSessions = []config.NamedSession{
		{Name: "front", Template: "pool", Dir: "rig", Mode: "always"},
		{Name: "pool", Template: "pool", Dir: "rig", Mode: "on_demand"},
	}
	held := truthNamed("sess-front", "rig/front", "asleep", map[string]string{"held_until": truthNow.Add(time.Hour).Format(time.RFC3339)})
	idle := truthNamed("sess-front", "rig/front", "active", nil)
	asleep := truthNamed("sess-own", "rig/pool", "asleep", nil)
	own := truthNamed("sess-own", "rig/pool", "active", map[string]string{beadmeta.CurrentClaimBeadIDMetadataKey: "held-own"})
	for _, tc := range []struct {
		name string
		rows []beads.Bead
		want string
	}{
		{"the other is held", []beads.Bead{held, asleep}, "not claimed after 600 s: gc-1 (sess-own is asleep; no wake requested)"},
		{"the other is idle", []beads.Bead{idle, asleep}, "not claimed after 600 s: gc-1 (sess-own is asleep; no wake requested)"},
		{"it works", []beads.Bead{held, own, truthClaimed("held-own", "", "sess-own")}, "queued: gc-1 behind held-own (in progress) on sess-own"},
		{"it has no record", []beads.Bead{held}, "not claimed after 600 s: gc-1 (lane rig/pool is asleep; no live session)"},
		{"one opened by hand is idle", []beads.Bead{held, asleep, truthByHand("active", nil)}, "not claimed after 600 s: gc-1 (sess-own is asleep; no wake requested)"},
		{"one opened by hand is held", []beads.Bead{asleep, truthByHand("asleep", held.Metadata)}, "not claimed after 600 s: gc-1 (sess-own is asleep; no wake requested)"},
		{
			"one opened by hand works",
			[]beads.Bead{asleep, truthClaimed("held-hand", "", "sess-hand"), truthByHand("active", map[string]string{beadmeta.CurrentClaimBeadIDMetadataKey: "held-hand"})},
			"not claimed after 600 s: gc-1 (sess-own is asleep; no wake requested)",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requireStatusLines(t, truthStatus(t, truthOptions(t, cfg, truthStore(append(tc.rows, truthTicket("gc-1", "rig/pool", nil))...))), tc.want)
		})
	}
}

// The status and the start check of gc sling count the same seats.
func TestDispatchStatusCountsTheSeatsTheStartCheckCounts(t *testing.T) {
	named := func(name, mode string) config.NamedSession {
		return config.NamedSession{Name: name, Template: "pool", Dir: "rig", Mode: mode}
	}
	for _, tc := range []struct {
		name     string
		agent    config.Agent
		named    []config.NamedSession
		sessions []beads.Bead // beside the busy ones
		seats    int
	}{
		{"pool slots alone", config.Agent{MaxActiveSessions: intPtr(3)}, nil, nil, 3},
		{"pool slots and an on-demand session", config.Agent{MaxActiveSessions: intPtr(2)}, []config.NamedSession{named("desk", "on_demand")}, nil, 2},
		{"always-on sessions alone", config.Agent{MaxActiveSessions: intPtr(5)}, []config.NamedSession{named("front", "always"), named("back", "always"), named("desk", "on_demand")}, nil, 2},
		{
			"an on-demand session under the name of the route beside an always-on one",
			config.Agent{MaxActiveSessions: intPtr(2)},
			[]config.NamedSession{named("front", "always"), named("pool", "on_demand")},
			[]beads.Bead{truthClaimed("held-sess-own", "", "sess-own"), truthNamed("sess-own", "rig/pool", "active", map[string]string{beadmeta.CurrentClaimBeadIDMetadataKey: "held-sess-own"})},
			1,
		},
		{"beside a minimum", config.Agent{MinActiveSessions: intPtr(1), MaxActiveSessions: intPtr(2)}, []config.NamedSession{named("pool", "always")}, nil, 3},
		{"beside a scale check", config.Agent{ScaleCheck: "echo 1", MaxActiveSessions: intPtr(2)}, []config.NamedSession{named("pool", "always")}, nil, 3},
		{"beside a minimum, under a name of its own", config.Agent{MinActiveSessions: intPtr(1), MaxActiveSessions: intPtr(2)}, []config.NamedSession{named("front", "always"), named("desk", "on_demand")}, nil, 2},
		{"a one-session lane before its named session", config.Agent{MinActiveSessions: intPtr(1), MaxActiveSessions: intPtr(1)}, []config.NamedSession{named("pool", "always")}, nil, 2},
		{
			"a one-session lane that its named session holds",
			config.Agent{MinActiveSessions: intPtr(1), MaxActiveSessions: intPtr(1)},
			[]config.NamedSession{named("pool", "always")},
			[]beads.Bead{truthClaimed("held-sess-named", "", "sess-named"), truthNamed("sess-named", "rig/pool", "active", map[string]string{beadmeta.CurrentClaimBeadIDMetadataKey: "held-sess-named"})},
			1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.agent.Name, tc.agent.Dir = "pool", "rig"
			cfg := truthConfig(tc.agent)
			cfg.NamedSessions = tc.named
			seats, err := laneSeats(cfg, "truth-city", t.TempDir(), tc.agent, "", sessionInfosFromBeads(tc.sessions))
			if err != nil {
				t.Fatal(err)
			}
			if len(seats) != tc.seats {
				t.Fatalf("the start check counts %d seats, want %d", len(seats), tc.seats)
			}
			line := func(busy int) string {
				// The on-demand session of the template works all the while.
				rows := append(slices.Clone(tc.sessions), truthTicket("gc-1", "rig/pool", nil), truthClaimed("held-desk", "", "sess-desk"))
				if slices.ContainsFunc(tc.named, func(n config.NamedSession) bool { return n.Name == "desk" }) {
					rows = append(rows, truthNamed("sess-desk", "rig/desk", "active", map[string]string{beadmeta.CurrentClaimBeadIDMetadataKey: "held-desk"}))
				}
				for i := range busy {
					rows = append(rows, truthBusy(string(rune('a'+i)))...)
				}
				got := truthStatus(t, truthOptions(t, cfg, truthStore(rows...)))
				if len(got) != 1 {
					t.Fatalf("status lines = %q, want one", got)
				}
				return got[0]
			}
			others := tc.seats
			if len(tc.sessions) > 0 {
				others--
			}
			if got := line(others); !strings.HasPrefix(got, "queued: gc-1 ") {
				t.Errorf("status with all %d seats busy = %q, want gc-1 queued", tc.seats, got)
			}
			if others == 0 {
				return
			}
			if got := line(others - 1); strings.HasPrefix(got, "queued") {
				t.Errorf("status with %d of %d seats busy = %q, want room for gc-1", others-1, tc.seats, got)
			}
		})
	}
}

// An agent is its full name. The order in which agents are declared says nothing.
func TestDispatchStatusTakesTheCapOfTheAgentTheRouteNames(t *testing.T) {
	city, rig, other := config.Agent{Name: "worker", MaxActiveSessions: intPtr(1)}, config.Agent{Name: "worker", Dir: "rig"}, config.Agent{Name: "worker", Dir: "other"}
	busy := []beads.Bead{
		truthClaimed("held-a", "", "sess-a"),
		makeDispatchSessionBead("sess-a", "worker", "active", map[string]string{beadmeta.CurrentClaimBeadIDMetadataKey: "held-a"}),
	}
	const queued, room = "queued: gc-1 behind held-a (", "not claimed after 600 s: gc-1 (worker has 1 busy session and room for more"
	for _, tc := range []struct {
		name   string
		agents []config.Agent
		want   string
	}{
		{"the rig's first", []config.Agent{rig, city}, queued},
		{"the city's first", []config.Agent{city, rig}, queued},
		{"a bare name that fits one agent", []config.Agent{rig}, room},
		{"a bare name that fits two", []config.Agent{rig, other}, queued},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := truthStore(append(slices.Clone(busy), truthTicket("gc-1", "worker", nil))...)
			if got := truthStatus(t, truthOptions(t, truthConfig(tc.agents...), store)); len(got) != 1 || !strings.HasPrefix(got[0], tc.want) {
				t.Errorf("status lines = %q, want one %q", got, tc.want)
			}
		})
	}
	// A mail goes back to its sender's own lane.
	if addr, _ := resolveReturnRecipient(truthConfig(rig, city), nil, beads.Bead{From: "worker"}, ""); addr != "worker" {
		t.Errorf("a mail from worker goes back to %q, want worker", addr)
	}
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

// The record of a session names the store of the ticket it was started for.
func TestDispatchStatusLooksASessionsTicketUpInTheStoreItsRecordNames(t *testing.T) {
	cfg := truthConfig(truthLane("worker-a"))
	cfg.Workspace.Prefix = "gc"
	cfg.Rigs = []config.Rig{{Name: "beta", Path: "/tmp/beta", Prefix: "gc"}}
	session := func(state, ref string, more map[string]string) beads.Bead {
		meta := map[string]string{"gc.trigger_bead_id": "gc-1", "gc.trigger_bead_store_ref": ref}
		maps.Copy(meta, more)
		return makeDispatchSessionBead("sess-a", "rig/worker-a", state, meta)
	}
	mine := truthClaimed("gc-1", "", "sess-a")
	another := beads.Bead{ID: "gc-1", Title: "another", Type: "task", Status: "open"}
	waiting := truthTicket("gc-2", "rig/worker-a", nil)
	claim := map[string]string{beadmeta.CurrentClaimBeadIDMetadataKey: "gc-1"}
	for _, tc := range []struct {
		name       string
		city, rig  []beads.Bead // no rows of the rig: its store was not opened
		wantPrefix string
		wantSuffix string
	}{
		{"its store is the city", []beads.Bead{mine, session("active", "city", nil)}, []beads.Bead{another, waiting}, "queued: gc-2 behind gc-1 (in progress", " on sess-a"},
		{"its store is the city, by the city's name", []beads.Bead{mine, session("active", "city:truth-city", claim)}, []beads.Bead{another, waiting}, "queued: gc-2 behind gc-1 (in progress", " on sess-a"},
		{"its store is the rig", []beads.Bead{another, waiting, session("active", "rig:beta", nil)}, []beads.Bead{mine}, "queued: gc-2 behind gc-1 (in progress", " on sess-a"},
		{"the rig was not read", []beads.Bead{waiting, session("active", "rig:beta", nil)}, nil, "queued: gc-2 behind gc-1 (could not be read: rig beta)", " on sess-a"},
		{"the rig was not read, beside a ticket of that id", []beads.Bead{another, waiting, session("active", "rig:beta", claim)}, nil, "queued: gc-2 behind gc-1 (could not be read: rig beta)", " on sess-a"},
		{"a drained session of a rig that was not read", []beads.Bead{waiting, session("drained", "rig:beta", nil)}, nil, "not claimed: gc-2 (sess-a is drained and names gc-1, which could not be read: rig beta)", ""},
		{"the rig does not have it", []beads.Bead{another, waiting, session("active", "rig:beta", nil)}, []beads.Bead{{ID: "gc-9", Title: "other", Type: "task", Status: "open"}}, "not claimed after 600 s: gc-2 (sess-a is active and has not run its claim; its own ticket gc-1 was not found)", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := truthOptions(t, cfg, truthStore(tc.city...))
			if tc.rig == nil {
				opts.UnopenedScopes = []string{"rig beta"}
			} else {
				opts.RigStores = map[string]beads.Store{"beta": truthStore(tc.rig...)}
			}
			if got := truthStatus(t, opts); len(got) != 1 || !strings.HasPrefix(got[0], tc.wantPrefix) || !strings.HasSuffix(got[0], tc.wantSuffix) {
				t.Errorf("status lines = %q, want one %q ... %q", got, tc.wantPrefix, tc.wantSuffix)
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
	another := beads.Bead{ID: "bt-1", Title: "another", Type: "task", Status: "open"}
	for name, rows := range map[string][]beads.Bead{
		"started for it":             {makeDispatchSessionBead("sess-a", "rig/worker-a", "active", map[string]string{"gc.trigger_bead_id": "bt-1"})},
		"started for it and claimed": {makeDispatchSessionBead("sess-a", "rig/worker-a", "active", map[string]string{"gc.trigger_bead_id": "bt-1", beadmeta.CurrentClaimBeadIDMetadataKey: "bt-1"})},
		"another ticket of its id is here": {another, makeDispatchSessionBead("sess-a", "rig/worker-a", "active", map[string]string{
			"gc.trigger_bead_id": "bt-1", "gc.trigger_bead_store_ref": "rig:beta",
		})},
	} {
		t.Run(name, func(t *testing.T) {
			store := truthStore(rows...)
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

// Each read is a program of its own on a bd store.
func TestSlingReadsAGroupsTicketFromTheRowsAtHand(t *testing.T) {
	held := truthClaimed("gc-1", "rig/worker-a", "ct-sess")
	sessions := &idReads{MemStore: truthStore(makeDispatchSessionBead("ct-sess", "rig/worker-a", "active", map[string]string{beadmeta.CurrentClaimBeadIDMetadataKey: "gc-1"}))}
	work := &idReads{MemStore: truthStore(held)}
	cfg := truthConfig(truthLane("worker-a"))
	cfg.Workspace.Prefix = "ct"
	cfg.Rigs = []config.Rig{{Name: "rig", Path: "/tmp/rig", Prefix: "gc"}}
	in := dispatchExplainInput{
		Bead: truthTicket("gc-2", "rig/worker-a", nil), Now: truthNow, Cfg: cfg, SessionStore: sessions, WorkStore: work,
		RigStores: map[string]beads.Store{"rig": work}, WorkByID: map[string]beads.Bead{"gc-1": held},
	}
	if id, busy := dispatchLaneBusyClaim(in, loadDispatchSessions(in), "rig/worker-a"); !busy || id != "gc-1" {
		t.Errorf("the lane group finds %q, %v; want the lane busy with gc-1", id, busy)
	}
	if got := slices.Concat(sessions.ids, work.ids); !slices.Equal(got, []string{"ct-sess"}) {
		t.Errorf("rows read by id = %q, want the session alone", got)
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
	shipped := truthTicket("gc-1", "rig/worker-a", map[string]string{beadmeta.WorkOutcomeMetadataKey: beadmeta.WorkOutcomeShipped})
	shipped.Dependencies = blocked.Dependencies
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
			"a routed ticket that is blocked and still marked shipped",
			beads.NewMemStoreFrom(2, []beads.Bead{shipped, {ID: "gc-2", Title: "blocker", Type: "task", Status: "open"}}, shipped.Dependencies),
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
