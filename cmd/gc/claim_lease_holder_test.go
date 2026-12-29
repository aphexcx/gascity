package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
)

// leaseWorld is a city with one rig, whose leases are renewed through the runtime's
// own round. Every ticket's lease runs low.
type leaseWorld struct {
	t         *testing.T
	city, rig *leasedStore
	sp        *runtime.Fake
	cr        *CityRuntime
	log       bytes.Buffer
}

func newLeaseWorld(t *testing.T, cfg *config.City, city, rig []beads.Bead) *leaseWorld {
	t.Helper()
	store := func(rows []beads.Bead) *leasedStore {
		s := &leasedStore{MemStore: beads.NewMemStoreFrom(100, rows, nil), clk: clock.Real{}, leases: map[string]time.Time{}, refuse: map[string]error{}}
		for _, row := range rows {
			if row.Status == "in_progress" {
				s.leases[row.ID] = time.Now().Add(time.Minute)
			}
		}
		return s
	}
	w := &leaseWorld{t: t, city: store(city), rig: store(rig), sp: runtime.NewFake()}
	f := &claimLeaseFixture{t: t, cfg: cfg, store: w.city, sp: w.sp}
	w.cr = f.runtime(map[string]beads.Store{"beta": w.rig})
	for _, rows := range [][]beads.Bead{city, rig} {
		for _, row := range rows {
			if name := row.Metadata["session_name"]; name != "" && row.Status == "open" {
				w.start(name, w.sp)
			}
		}
	}
	return w
}

func (w *leaseWorld) start(name string, sp *runtime.Fake) {
	w.t.Helper()
	if err := sp.Start(context.Background(), name, runtime.Config{Command: "true"}); err != nil {
		w.t.Fatal(err)
	}
	sp.SetActivity(name, time.Now())
}

// round has one round over every store and returns the renewals, the rig's marked.
func (w *leaseWorld) round() []string {
	w.t.Helper()
	w.cr.claimLeases.round(context.Background(), w.cr.claimLeaseCity(), func(work func()) { work() }, func(format string, args ...any) {
		fmt.Fprintf(&w.log, format+"\n", args...)
	})
	renewed := w.city.take()
	for _, r := range w.rig.take() {
		renewed = append(renewed, "beta "+r)
	}
	return renewed
}

func (w *leaseWorld) want(want ...string) {
	w.t.Helper()
	if got := w.round(); !slices.Equal(got, want) {
		w.t.Fatalf("renewed %q, want %q; log:\n%s", got, want, w.log.String())
	}
}

// wantLoggedOnce has one more round and wants one line in all, with every word.
func (w *leaseWorld) wantLoggedOnce(words ...string) {
	w.t.Helper()
	w.round()
	log := w.log.String()
	if strings.Count(log, "\n") != 1 {
		w.t.Fatalf("log = %q, want one line for a standing reason", log)
	}
	for _, word := range words {
		if !strings.Contains(log, word) {
			w.t.Errorf("log = %q lacks %q", log, word)
		}
	}
}

func leaseSession(id, name string, extra map[string]string) beads.Bead {
	b := makeDispatchSessionBead(id, "worker", "active", map[string]string{"session_name": name, "alias": "", "agent_name": ""})
	for k, v := range extra {
		b.Metadata[k] = v
	}
	return b
}

// leaseTicket is a ticket in progress. session is what gc hook --claim wrote on it,
// empty for a claim made past the hook.
func leaseTicket(id, assignee, session string, labels ...string) beads.Bead {
	b := beads.Bead{ID: id, Title: id, Type: "task", Status: "in_progress", Assignee: assignee, Labels: labels}
	if session != "" {
		b.Metadata = map[string]string{beadmeta.SessionIDMetadataKey: session}
	}
	return b
}

func leaseConfig() *config.City {
	return &config.City{Agents: []config.Agent{{Name: "worker", ProcessNames: []string{"claude"}}}}
}

// Two cities on one ledger may each run an "overseer". The name on a claim then says
// nothing; the session that the claim itself names does.
func TestClaimLeaseRoundGoesByTheSessionThatClaimed(t *testing.T) {
	overseer := leaseSession("gc-s1", "city--overseer", map[string]string{"configured_named_identity": "overseer", "alias": "overseer"})
	for name, tc := range map[string]struct {
		identity, session string
		labels            []string
		want              bool
	}{
		"its own claim":                              {"", "gc-s1", nil, true},
		"its own claim of its city's ticket":         {"here", "gc-s1", []string{"owner:here"}, true},
		"its own claim of a ticket handed over":      {"here", "gc-s1", []string{"owner:there", "handoff:here"}, true},
		"another session's claim":                    {"", "xy-s9", nil, false},
		"another session's, no label, federated":     {"here", "xy-s9", nil, false},
		"another session's, handed to both cities":   {"here", "xy-s9", []string{"owner:there", "handoff:here"}, false},
		"another session's of another city's ticket": {"", "xy-s9", []string{"owner:there"}, false},
		"its own claim of another city's ticket":     {"here", "gc-s1", []string{"owner:there"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := leaseConfig()
			cfg.Federation.Identity = tc.identity
			w := newLeaseWorld(t, cfg, []beads.Bead{overseer}, []beads.Bead{leaseTicket("bt-1", "overseer", tc.session, tc.labels...)})
			var want []string
			if tc.want {
				want = []string{"beta bt-1 by overseer"}
			}
			w.want(want...)
		})
	}
}

// A claim made past the hook names no session. A name that another city can have too
// then needs something else that says whose claim it is.
func TestClaimLeaseRoundWantsProofForANameAlone(t *testing.T) {
	overseer := func(extra map[string]string) beads.Bead {
		meta := map[string]string{"configured_named_identity": "overseer", "alias": "overseer"}
		for k, v := range extra {
			meta[k] = v
		}
		return leaseSession("gc-s1", "city--overseer", meta)
	}
	for name, tc := range map[string]struct {
		identity, assignee string
		session            beads.Bead
		labels             []string
		want               bool
	}{
		"a name alone":                               {"here", "overseer", overseer(nil), nil, false},
		"a name alone, no federation":                {"", "overseer", overseer(nil), nil, false},
		"a name on another city's ticket":            {"", "overseer", overseer(nil), []string{"owner:there"}, false},
		"the session's id":                           {"", "gc-s1", overseer(nil), nil, true},
		"the city's own ticket":                      {"here", "overseer", overseer(nil), []string{"owner:here"}, true},
		"the city's own ticket, handed to another":   {"here", "overseer", overseer(nil), []string{"owner:here", "handoff:there"}, false},
		"another city's ticket, handed over":         {"here", "overseer", overseer(nil), []string{"owner:there", "handoff:here"}, false},
		"the session's record names it":              {"", "overseer", overseer(map[string]string{"current_claim_bead_id": "gc-1"}), nil, true},
		"the session's record names another":         {"", "overseer", overseer(map[string]string{"current_claim_bead_id": "gc-2"}), nil, false},
		"a name it had, on the city's own ticket":    {"here", "before", overseer(map[string]string{"alias_history": "before"}), []string{"owner:here"}, false},
		"a name it had, and its record names it":     {"", "before", overseer(map[string]string{"alias_history": "before", "current_claim_bead_id": "gc-1"}), nil, true},
		"a name of nobody, on the city's own ticket": {"here", "nobody", overseer(nil), []string{"owner:here"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := leaseConfig()
			cfg.Federation.Identity = tc.identity
			w := newLeaseWorld(t, cfg, []beads.Bead{tc.session, leaseTicket("gc-1", tc.assignee, "", tc.labels...)}, nil)
			var want []string
			if tc.want {
				want = []string{"gc-1 by " + tc.assignee}
			}
			w.want(want...)
		})
	}

	w := newLeaseWorld(t, leaseConfig(), []beads.Bead{overseer(nil), leaseTicket("gc-1", "overseer", "")}, nil)
	w.want()
	w.wantLoggedOnce("gc-1", "overseer", "no session")

	w = newLeaseWorld(t, leaseConfig(), []beads.Bead{overseer(nil), leaseTicket("gc-1", "overseer", "xy-s9")}, nil)
	w.want()
	w.wantLoggedOnce("gc-1", "overseer", "xy-s9")

	// A session that this city has a record of held its ticket earlier, and one that it
	// knows nothing of is another city's, which may claim a ticket labeled for this one
	// when it has no identity itself. The rig's store proves nothing: it is shared.
	cfg := leaseConfig()
	cfg.Federation.Identity = "here"
	ended := beads.Bead{ID: "gc-s0", Title: "ended", Type: "session", Status: "closed", Labels: []string{sessionBeadLabel}}
	ticket := leaseTicket("bt-1", "overseer", "gc-s0", "owner:here")
	newLeaseWorld(t, cfg, []beads.Bead{overseer(nil), ended}, []beads.Bead{ticket}).want("beta bt-1 by overseer")
	w = newLeaseWorld(t, cfg, []beads.Bead{overseer(nil)}, []beads.Bead{ticket, ended})
	w.want()
	w.wantLoggedOnce("bt-1", "overseer", "gc-s0")
}

// A pane outlives the agent in it, and a runtime's name can be taken by another
// session. Neither proves the holder alive.
func TestClaimLeaseRoundWantsTheHoldersOwnAgentAlive(t *testing.T) {
	const name = "worker-1"
	record := func(t *testing.T, w *leaseWorld, key, value string) {
		t.Helper()
		if err := w.sp.SetMeta(name, key, value); err != nil {
			t.Fatal(err)
		}
	}
	for why, tc := range map[string]struct {
		arrange func(*testing.T, *leaseWorld)
		want    bool
		logged  string
	}{
		"its agent runs": {func(*testing.T, *leaseWorld) {}, true, ""},
		"its agent runs and the runtime names it": {func(t *testing.T, w *leaseWorld) {
			record(t, w, "GC_SESSION_ID", "gc-s1")
			record(t, w, "GC_CITY_PATH", w.cr.cityPath+"/")
		}, true, ""},
		"its agent has exited": {func(_ *testing.T, w *leaseWorld) {
			w.sp.Zombies[name] = true
			w.sp.SetAttached(name, true)
		}, false, "its agent has ended"},
		"another session has its name": {func(t *testing.T, w *leaseWorld) {
			record(t, w, "GC_SESSION_ID", "gc-s2")
		}, false, "gc-s2"},
		"another city's session has its name": {func(t *testing.T, w *leaseWorld) {
			record(t, w, "GC_CITY_PATH", "/cities/there")
		}, false, "/cities/there"},
		"the runtime is gone": {func(t *testing.T, w *leaseWorld) {
			if err := w.sp.Stop(name); err != nil {
				t.Fatal(err)
			}
		}, false, ""},
	} {
		t.Run(why, func(t *testing.T) {
			w := newLeaseWorld(t, leaseConfig(), []beads.Bead{leaseSession("gc-s1", name, nil), leaseTicket("gc-1", "gc-s1", "gc-s1")}, nil)
			tc.arrange(t, w)
			if tc.want {
				w.want("gc-1 by gc-s1")
			} else {
				w.want()
			}
			if tc.logged != "" {
				w.wantLoggedOnce(name, "gc-1", tc.logged)
			} else if w.log.Len() != 0 {
				t.Fatalf("log = %q, want nothing", w.log.String())
			}
		})
	}
}

// blindRuntime cannot tell whether its sessions live.
type blindRuntime struct{ *runtime.Fake }

func (blindRuntime) ObserveLivenessWithError(string, []string) (runtime.Liveness, error) {
	return runtime.Liveness{}, errors.New("no answer from the server")
}

func TestClaimLeaseRoundReportsARuntimeThatCannotTell(t *testing.T) {
	w := newLeaseWorld(t, leaseConfig(), []beads.Bead{leaseSession("gc-s1", "worker-1", nil), leaseTicket("gc-1", "gc-s1", "gc-s1")}, nil)
	w.cr.sp = blindRuntime{w.sp}
	w.want()
	w.wantLoggedOnce("worker-1", "gc-1", "no answer from the server")
	w.cr.sp = w.sp
	w.want("gc-1 by gc-s1")
}

// A holder is looked for where gc keeps sessions, under every name that is its own.
func TestClaimLeaseRoundFindsEveryHolder(t *testing.T) {
	named := leaseConfig()
	named.Workspace.Name = "lease-city"
	named.Agents[0].Dir = "beta"
	named.NamedSessions = []config.NamedSession{{Name: "overseer", Template: "worker", Dir: "beta"}}
	runtimeName := config.NamedSessionRuntimeName(config.EffectiveCityName(named, ""), named.Workspace, "beta/overseer")
	one := 1
	singleton := leaseConfig()
	singleton.Agents[0].MaxActiveSessions = &one
	pool := map[string]string{"pool_managed": "true", "session_origin": "ephemeral"}
	pooled := func(extra map[string]string) map[string]string {
		meta := map[string]string{}
		for _, m := range []map[string]string{pool, extra} {
			for k, v := range m {
				meta[k] = v
			}
		}
		return meta
	}
	for name, tc := range map[string]struct {
		cfg       *config.City
		city, rig []beads.Bead
		want      []string
	}{
		"a session of the city, for a rig's ticket": {
			nil,
			[]beads.Bead{leaseSession("gc-s1", "worker-1", nil)},
			[]beads.Bead{leaseTicket("bt-1", "gc-s1", "gc-s1")},
			[]string{"beta bt-1 by gc-s1"},
		},
		"a session that the rig keeps": {
			nil, nil,
			[]beads.Bead{leaseSession("bt-s1", "worker-1", nil), leaseTicket("bt-1", "bt-s1", ""), leaseTicket("bt-2", "bt-s1", "bt-s1")},
			[]string{"beta bt-1 by bt-s1", "beta bt-2 by bt-s1"},
		},
		"a rig's session whose record names the city's ticket": {
			nil,
			[]beads.Bead{leaseTicket("gc-1", "bt-s1", "bt-s1")},
			[]beads.Bead{leaseSession("bt-s1", "worker-1", map[string]string{"current_claim_bead_id": "gc-1"})},
			[]string{"gc-1 by bt-s1"},
		},
		// Two stores can give one id.
		"a rig's session with the id of the city's, which has ended": {
			nil,
			[]beads.Bead{{ID: "gc-s1", Title: "ended", Type: "session", Status: "closed", Labels: []string{sessionBeadLabel}}, leaseTicket("gc-1", "gc-s1", "gc-s1")},
			[]beads.Bead{leaseSession("gc-s1", "worker-1", nil)},
			nil,
		},
		// A release leaves the session that held a ticket before on it, and a claim made
		// past the hook does not write its own.
		"a session that claimed by hand after another": {
			nil,
			[]beads.Bead{
				{ID: "gc-s0", Title: "ended", Type: "session", Status: "closed", Labels: []string{sessionBeadLabel}},
				leaseSession("gc-s1", "worker-1", nil), leaseTicket("gc-1", "gc-s1", "gc-s0"),
			},
			[]beads.Bead{leaseTicket("bt-1", "gc-s1", "gc-s0")},
			[]string{"gc-1 by gc-s1", "beta bt-1 by gc-s1"},
		},
		"a name it had when it claimed": {
			nil,
			[]beads.Bead{
				leaseSession("gc-s1", "worker-1", map[string]string{"session_origin": "manual", "alias": "now", "alias_history": "before,first"}),
				leaseTicket("gc-1", "before", "gc-s1"), leaseTicket("gc-2", "now", "gc-s1"), leaseTicket("gc-3", "first", "gc-s1"), leaseTicket("gc-4", "never", "gc-s1"),
			},
			nil,
			[]string{"gc-1 by before", "gc-2 by now", "gc-3 by first"},
		},
		"a name it had, in a pool of one": {
			singleton,
			[]beads.Bead{leaseSession("gc-s1", "worker-1", pooled(map[string]string{"alias": "worker", "alias_history": "worker-prev"})), leaseTicket("gc-1", "worker-prev", "gc-s1")},
			nil,
			[]string{"gc-1 by worker-prev"},
		},
		// The next session in the seat has that name too.
		"a pool seat's name": {
			nil,
			[]beads.Bead{leaseSession("gc-s1", "worker-gc-s1", pooled(map[string]string{"alias": "worker-1", "alias_history": "worker-0", "pool_slot": "1"})), leaseTicket("gc-1", "worker-1", "gc-s1"), leaseTicket("gc-2", "worker-0", "gc-s1")},
			nil,
			nil,
		},
		"a named session whose record lacks the name": {
			named,
			[]beads.Bead{leaseSession("gc-s1", runtimeName, map[string]string{"configured_named_session": "true", "template": "beta/worker"}), leaseTicket("gc-1", "beta/overseer", "gc-s1")},
			nil,
			[]string{"gc-1 by beta/overseer"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := tc.cfg
			if cfg == nil {
				cfg = leaseConfig()
			}
			newLeaseWorld(t, cfg, tc.city, tc.rig).want(tc.want...)
		})
	}
}
