package main

import (
	"bytes"
	"cmp"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/sling"
)

const laneStartSecret = "sk-not-for-output"

// seedStartFailures records consecutive failed starts under one episode name,
// through the reconciler's own accrual.
func seedStartFailures(t *testing.T, store beads.Store, name string, failures int, last time.Time) {
	t.Helper()
	ep := session.StartupHealthEpisode{SessionName: name}
	for i := failures; i > 0; i-- {
		ep = session.RecordStartupFailure(ep, session.FailureKindOther, "auth failed: "+laneStartSecret,
			last.Add(-time.Duration(i-1)*time.Minute), defaultMaxWakeAttempts, defaultQuarantineDuration)
	}
	if err := session.NewStore(beads.SessionStore{Store: store}).SaveStartupHealthEpisode(ep); err != nil {
		t.Fatal(err)
	}
}

func slingLaneDeps(t *testing.T, cfg *config.City) (slingDeps, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	deps, stdout, stderr := testDeps(cfg, runtime.NewFake(), newFakeRunner().run)
	deps.Store = slingClaimabilityStore(cfg)
	deps.StartRecords = func() (sling.StartRecords, error) { return readSlingStartRecords(deps) }
	return deps, stdout, stderr
}

// resumeByHand starts sess-1 as gc session attach does, so its record is the one a
// direct resume leaves: active, with no new start on it.
func resumeByHand(t *testing.T, deps *slingDeps) string {
	t.Helper()
	info, err := session.NewStore(beads.SessionStore{Store: deps.Store}).Get("sess-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := session.NewManagerWithOptions(deps.Store, deps.SP).Attach(t.Context(), "sess-1", "agent", runtime.Config{}); err != nil {
		t.Fatal(err)
	}
	return info.SessionName
}

func TestSlingNamesALaneThatCannotStart(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	old := now.Add(-26 * time.Hour)
	at := func(ts time.Time) string { return ts.Format(time.RFC3339) }
	lane := config.Agent{Name: "worker-e", Dir: "www", MaxActiveSessions: intPtr(1)}
	aliased := lane
	aliased.TmuxAlias = "desk"
	neverParks := lane
	neverParks.MaxStartFailures = intPtr(0)
	scaled := lane
	scaled.MinActiveSessions = intPtr(1)
	scaled.MaxActiveSessions = intPtr(2)
	pool := config.Agent{Name: "worker", Dir: "www", MinActiveSessions: intPtr(0), MaxActiveSessions: intPtr(2)}
	uncapped := config.Agent{Name: "worker", Dir: "www", MinActiveSessions: intPtr(0)}
	parksAfterTwo := lane
	parksAfterTwo.MaxStartFailures = intPtr(2)
	watched := lane
	watched.StartCommand = "agent"
	watched.ProcessNames = []string{"agent"}
	floored := lane
	floored.MinActiveSessions = intPtr(1)
	named := func(mode string) []config.NamedSession {
		return []config.NamedSession{{Name: "worker-e", Template: "worker-e", Dir: "www", Mode: mode}}
	}
	desk := func(mode string) []config.NamedSession {
		return []config.NamedSession{{Name: "desk", Template: "worker-e", Dir: "www", Mode: mode}}
	}
	type run struct {
		name     string // episode name, as the reconciler derives it
		failures int
		last     time.Time
	}
	const laneKey = "www--worker-e-pool"
	held := func(last time.Time) string {
		if until := last.Add(defaultQuarantineDuration); until.After(now) {
			return ", held until " + at(until)
		}
		return ""
	}
	notClaimable := func(lane string, n int, last time.Time) string {
		return "NOT CLAIMABLE: lane " + lane + " cannot start: " + strconv.Itoa(n) + " failed starts in a row, the last at " + at(last) + held(last) +
			"; repair the lane, or sling wk-free to another one"
	}
	assignedNotClaimable := func(assignee string, n int, last time.Time) string {
		return "NOT CLAIMABLE: wk-free is assigned to " + strconv.Quote(assignee) + ", which cannot start: " + strconv.Itoa(n) + " failed starts in a row, the last at " + at(last) + held(last) +
			"; repair it, or re-sling with --reassign to release the ticket"
	}
	warning := func(seat string, n int, last time.Time) string {
		return "warning: " + seat + " has " + strconv.Itoa(n) + " failed starts in a row, the last at " + at(last) + held(last) +
			"; wk-free waits if its next start fails too\n"
	}
	parkedAfter := func(failures int) map[string]string {
		return map[string]string{beadmeta.ParkedAtMetadataKey: at(old), beadmeta.ParkFailuresMetadataKey: strconv.Itoa(failures), beadmeta.ParkReasonMetadataKey: "auth failed: " + laneStartSecret}
	}
	parked := func(assignee string) string {
		return "wk-free is parked after failed starts, so " + strconv.Quote(assignee) + " is not started for it; to re-dispatch: gc sling --reassign www/worker-e wk-free; to release it in place: " +
			"gc bd update wk-free --unset-metadata gc.parked_at --unset-metadata gc.park_reason --unset-metadata gc.park_failures --unset-metadata gc.park_mail_failed"
	}
	cases := []struct {
		name     string
		target   config.Agent
		route    string            // the sling's target when it is not the agent itself
		assignee string            // of a ticket that is routed to the target already
		ticket   map[string]string // what else such a ticket carries
		named    []config.NamedSession
		runs     []run
		sessions []map[string]string
		runtime  func(*testing.T, *slingDeps) // what became of the session's runtime; nil means nothing runs
		blocked  string                       // the NOT CLAIMABLE line; empty means the ticket is slung
		stderr   string
	}{
		{name: "two tickets' worth of failures", target: lane, runs: []run{{laneKey, 10, old}}, blocked: notClaimable("www/worker-e", 10, old)},
		{name: "one ticket parked and tried again", target: lane, runs: []run{{laneKey, 6, old}}, stderr: warning("www/worker-e", 6, old)},
		{name: "one ticket's failures, still held", target: lane, runs: []run{{laneKey, 5, now}}, blocked: notClaimable("www/worker-e", 5, now)},
		{name: "one ticket's failures, hold over", target: lane, runs: []run{{laneKey, 5, old}}, stderr: warning("www/worker-e", 5, old)},
		{name: "below the threshold", target: lane, runs: []run{{laneKey, 4, now}}},
		{name: "a lane that never parks a ticket", target: neverParks, runs: []run{{laneKey, 40, old}}, stderr: warning("www/worker-e", 40, old)},
		{
			name: "started since", target: lane, runs: []run{{laneKey, 39, old}},
			sessions: []map[string]string{{"creation_complete_at": at(old.Add(time.Hour))}},
		},
		{
			// The reconciler still holds back the next session of the slot.
			name: "started since, still held", target: lane, runs: []run{{laneKey, 5, now}},
			sessions: []map[string]string{{"creation_complete_at": at(now.Add(time.Second))}}, blocked: notClaimable("www/worker-e", 5, now),
		},
		{
			name: "started only before", target: lane, runs: []run{{laneKey, 39, old}},
			sessions: []map[string]string{{"creation_complete_at": at(old.Add(-time.Hour))}}, blocked: notClaimable("www/worker-e", 39, old),
		},
		{
			name: "only a manual session started since", target: lane, runs: []run{{laneKey, 39, old}},
			sessions: []map[string]string{{"creation_complete_at": at(old.Add(time.Hour)), "session_origin": "manual"}}, blocked: notClaimable("www/worker-e", 39, old),
		},
		{name: "every slot of a pool", target: pool, runs: []run{{"www--worker-1-pool", 10, old}, {"www--worker-2-pool", 11, old}}, blocked: notClaimable("www/worker", 10, old)},
		{name: "one slot of a pool", target: pool, runs: []run{{"www--worker-2-pool", 10, old}}, stderr: warning("www/worker-2", 10, old)},
		{name: "a route to one slot of a failing pool", target: pool, route: "www/worker-2", runs: []run{{"www--worker-1-pool", 10, old}, {"www--worker-2-pool", 11, old}}, blocked: notClaimable("www/worker", 10, old)},
		{name: "a slot of an uncapped pool", target: uncapped, runs: []run{{"www--worker-3-pool", 19, old}}},
		{name: "aliased lane", target: aliased, runs: []run{{"desk", 10, old}}, blocked: notClaimable("www/worker-e", 10, old)},
		{name: "on-demand named session, pool create", target: lane, named: named("on_demand"), runs: []run{{laneKey, 10, old}}, blocked: notClaimable("www/worker-e", 10, old)},
		{name: "on-demand named session, its own create", target: lane, named: named("on_demand"), runs: []run{{"www--worker-e", 10, old}}, stderr: warning("www/worker-e", 10, old)},
		{
			name: "an ended run does not hide a held session", target: lane, named: named("on_demand"), runs: []run{{laneKey, 39, old}},
			sessions: []map[string]string{{"creation_complete_at": at(old.Add(time.Hour)), "wake_attempts": "5", "quarantined_until": at(now.Add(defaultQuarantineDuration))}},
			blocked:  notClaimable("www/worker-e", 5, now),
		},
		{name: "always-on named session", target: lane, named: named("always"), runs: []run{{"www--worker-e", 10, old}}, blocked: notClaimable("www/worker-e", 10, old)},
		{
			name: "on-demand named session failing beside an always-on one of another name", target: lane, named: slices.Concat(desk("always"), named("on_demand")),
			runs: []run{{"www--worker-e", 10, old}}, blocked: notClaimable("www/worker-e", 10, old),
		},
		{
			// The route is the on-demand session's own name, so the other's failures say nothing.
			name: "on-demand named session healthy beside a failing always-on one of another name", target: lane, named: slices.Concat(desk("always"), named("on_demand")),
			runs: []run{{"www--desk", 10, old}},
		},
		{
			name: "always-on named session failing beside pool slots", target: scaled, named: named("always"), runs: []run{{"www--worker-e", 10, old}},
			stderr: warning("www/worker-e", 10, old),
		},
		{
			name: "always-on named session healthy beside failing pool slots", target: scaled, named: named("always"),
			runs:   []run{{"www--worker-e-1-pool", 10, old}, {"www--worker-e-2-pool", 11, old}},
			stderr: warning("www/worker-e-1", 10, old) + warning("www/worker-e-2", 11, old),
		},
		{
			name: "always-on named session and every pool slot failing", target: scaled, named: named("always"),
			runs:    []run{{"www--worker-e", 12, old}, {"www--worker-e-1-pool", 10, old}, {"www--worker-e-2-pool", 11, old}},
			blocked: notClaimable("www/worker-e", 12, old),
		},
		{
			// Routed work goes to the pool's slots; a named session takes it only under the route's own name.
			name: "always-on named session of another name beside failing pool slots", target: scaled, named: desk("always"),
			runs:    []run{{"www--worker-e-1-pool", 10, old}, {"www--worker-e-2-pool", 11, old}},
			blocked: notClaimable("www/worker-e", 10, old),
		},
		{
			// Its open session holds the lane's one place, so no pool slot starts beside it.
			name: "running always-on named session of a lane with a minimum", target: floored, named: named("always"), runs: []run{{laneKey, 10, old}},
			sessions: []map[string]string{{"creation_complete_at": at(old.Add(-time.Hour)), "configured_named_session": "true", "configured_named_identity": "www/worker-e"}},
		},
		{
			name: "drained always-on named session of a lane with a minimum", target: floored, named: named("always"), runs: []run{{"www--worker-e", 10, old}},
			sessions: []map[string]string{{"state": "drained", "configured_named_session": "true", "configured_named_identity": "www/worker-e"}},
			stderr:   warning("www/worker-e", 10, old),
		},
		{
			// It never takes this route, so its start says nothing about the lane's slot.
			name: "always-on named session of another name started since the pool slot failed", target: floored, named: desk("always"), runs: []run{{laneKey, 10, old}},
			sessions: []map[string]string{{"creation_complete_at": at(old.Add(time.Hour)), "configured_named_session": "true", "configured_named_identity": "www/desk"}},
			blocked:  notClaimable("www/worker-e", 10, old),
		},
		{
			name: "always-on named session of a lane with a minimum, before its first session", target: floored, named: named("always"),
			runs: []run{{laneKey, 10, old}}, stderr: warning("www/worker-e", 10, old),
		},
		{
			name: "a session that will not wake", target: lane,
			sessions: []map[string]string{{"wake_attempts": "5", "quarantined_until": at(now.Add(defaultQuarantineDuration))}}, blocked: notClaimable("www/worker-e", 5, now),
		},
		{
			name: "a manual session that will not wake", target: lane,
			sessions: []map[string]string{{"wake_attempts": "5", "quarantined_until": at(now.Add(defaultQuarantineDuration)), "session_origin": "manual"}},
		},
		{
			name: "assigned to an on-demand named session, only the pool create fails", target: lane, named: desk("on_demand"),
			assignee: "www/desk", runs: []run{{laneKey, 10, old}},
		},
		{
			name: "assigned to an on-demand named session that cannot start", target: lane, named: desk("on_demand"),
			assignee: "www/desk", runs: []run{{"www--desk", 10, old}}, blocked: assignedNotClaimable("www/desk", 10, old),
		},
		{
			name: "assigned by its runtime name to a named session that cannot start", target: lane, named: desk("on_demand"),
			assignee: "www--desk", runs: []run{{"www--desk", 10, old}}, blocked: assignedNotClaimable("www--desk", 10, old),
		},
		{
			name: "assigned to a named session with one ticket's failures", target: lane, named: desk("on_demand"),
			assignee: "www/desk", runs: []run{{"www--desk", 6, old}}, stderr: warning("www/desk", 6, old),
		},
		{
			// The controller starts no pool slot beside it, and it takes no routed work.
			name: "assigned by session id to a held always-on named session of another name", target: floored, named: desk("always"), assignee: "sess-1",
			sessions: []map[string]string{{
				"configured_named_session": "true", "configured_named_identity": "www/desk", "alias": "www/desk",
				"wake_attempts": "5", "quarantined_until": at(now.Add(defaultQuarantineDuration)),
			}},
			blocked: assignedNotClaimable("sess-1", 5, now),
		},
		{
			name: "assigned by session id to a named session that cannot start", target: lane, named: desk("on_demand"), assignee: "sess-1",
			sessions: []map[string]string{{"configured_named_session": "true", "configured_named_identity": "www/desk", "alias": "www/desk"}},
			runs:     []run{{"www--desk", 10, old}}, blocked: assignedNotClaimable("sess-1", 10, old),
		},
		{
			name: "assigned by session id to a manual session that will not wake", target: lane, assignee: "sess-1",
			sessions: []map[string]string{{"wake_attempts": "5", "quarantined_until": at(now.Add(defaultQuarantineDuration)), "session_origin": "manual", "alias": "www/mine"}},
			blocked:  assignedNotClaimable("sess-1", 5, now),
		},
		{
			name: "assigned to a healthy manual session of a lane that cannot start", target: lane, assignee: "www/mine", runs: []run{{laneKey, 10, old}},
			sessions: []map[string]string{{"session_origin": "manual", "alias": "www/mine"}},
		},
		{
			name: "assigned by session id to a held pool session of a lane with another slot", target: pool, assignee: "sess-1",
			sessions: []map[string]string{{"alias": "", "agent_name": "www/worker-1", "wake_attempts": "5", "quarantined_until": at(now.Add(defaultQuarantineDuration))}},
			blocked:  assignedNotClaimable("sess-1", 5, now),
		},
		{
			// Its own wake counter is zero: the run is the slot's, left by the sessions before it.
			name: "assigned by session id to a pool session whose slot is held", target: lane, assignee: "sess-1", runs: []run{{laneKey, 5, now}},
			sessions: []map[string]string{{"pool_managed": "true", "session_name": "worker-e-sess-1"}},
			blocked:  assignedNotClaimable("sess-1", 5, now),
		},
		{
			name: "assigned by session id to a pool session whose slot is held, resumed by hand", target: lane, assignee: "sess-1", runs: []run{{laneKey, 5, now}},
			sessions: []map[string]string{{"pool_managed": "true", "session_name": "worker-e-sess-1"}},
			runtime:  func(t *testing.T, deps *slingDeps) { resumeByHand(t, deps) },
		},
		{
			// The record still says active.
			name: "assigned by session id to a pool session whose slot is held, resumed by hand and gone", target: lane, assignee: "sess-1", runs: []run{{laneKey, 5, now}},
			sessions: []map[string]string{{"pool_managed": "true", "session_name": "worker-e-sess-1"}},
			runtime: func(t *testing.T, deps *slingDeps) {
				if err := deps.SP.Stop(resumeByHand(t, deps)); err != nil {
					t.Fatal(err)
				}
			},
			blocked: assignedNotClaimable("sess-1", 5, now),
		},
		{
			// Its terminal is left. The controller starts such a session again.
			name: "assigned by session id to a pool session whose slot is held, its agent process ended", target: watched, assignee: "sess-1", runs: []run{{laneKey, 5, now}},
			sessions: []map[string]string{{"pool_managed": "true", "session_name": "worker-e-sess-1"}},
			runtime: func(t *testing.T, deps *slingDeps) {
				deps.SP.(*runtime.Fake).Zombies[resumeByHand(t, deps)] = true
			},
			blocked: assignedNotClaimable("sess-1", 5, now),
		},
		{
			name: "assigned by session id to a pool session whose slot is held, the runtime does not say", target: lane, assignee: "sess-1", runs: []run{{laneKey, 5, now}},
			sessions: []map[string]string{{"pool_managed": "true", "session_name": "worker-e-sess-1"}},
			runtime:  func(_ *testing.T, deps *slingDeps) { deps.SP = &probeRuntime{listErr: errors.New("timed out")} },
			stderr:   "gc sling: routed wk-free but could not read whether sess-1 is running\n" + warning("sess-1", 5, now),
		},
		{
			name: "assigned by session id to a pool session whose slot's hold is over", target: lane, assignee: "sess-1", runs: []run{{laneKey, 10, old}},
			sessions: []map[string]string{{"pool_managed": "true", "session_name": "worker-e-sess-1"}},
			stderr:   warning("sess-1", 10, old),
		},
		{
			name: "assigned by session id to a pool session whose slot's hold is over, a ticket parks after two", target: parksAfterTwo, assignee: "sess-1", runs: []run{{laneKey, 5, old}},
			sessions: []map[string]string{{"pool_managed": "true", "session_name": "worker-e-sess-1"}},
			stderr:   warning("sess-1", 5, old),
		},
		{
			name: "parked after two, assigned by session id to a pool session whose slot's hold is over", target: parksAfterTwo, assignee: "sess-1", ticket: parkedAfter(2), runs: []run{{laneKey, 5, old}},
			sessions: []map[string]string{{"pool_managed": "true", "session_name": "worker-e-sess-1"}},
			blocked:  "NOT CLAIMABLE: " + parked("sess-1"),
		},
		{
			name: "parked, assigned by session id to a pool session whose slot's hold is over", target: lane, assignee: "sess-1", ticket: parkedAfter(5), runs: []run{{laneKey, 10, old}},
			sessions: []map[string]string{{"pool_managed": "true", "session_name": "worker-e-sess-1"}},
			blocked:  "NOT CLAIMABLE: " + parked("sess-1"),
		},
		{
			name: "parked, assigned by session id to a pool session with one ticket's failures", target: lane, assignee: "sess-1", ticket: parkedAfter(5), runs: []run{{laneKey, 6, old}},
			sessions: []map[string]string{{"pool_managed": "true", "session_name": "worker-e-sess-1"}},
			blocked:  "NOT CLAIMABLE: " + parked("sess-1"),
		},
		{
			// Two failures park the ticket before they are a run of the slot's.
			name: "parked after two, assigned by session id to a pool session below the threshold", target: parksAfterTwo, assignee: "sess-1", ticket: parkedAfter(2), runs: []run{{laneKey, 2, old}},
			sessions: []map[string]string{{"pool_managed": "true", "session_name": "worker-e-sess-1"}},
			blocked:  "NOT CLAIMABLE: " + parked("sess-1"),
		},
		{
			// The controller starts a session opened by hand again without any ticket.
			name: "parked, assigned by its alias to a manual session", target: lane, assignee: "www/mine", ticket: parkedAfter(5),
			sessions: []map[string]string{{"session_origin": "manual", "alias": "www/mine"}},
		},
		{
			// A live session needs no start, so the park keeps nothing from it.
			name: "parked, assigned by session id to a pool session resumed by hand", target: lane, assignee: "sess-1", ticket: parkedAfter(5), runs: []run{{laneKey, 10, old}},
			sessions: []map[string]string{{"pool_managed": "true", "session_name": "worker-e-sess-1"}},
			runtime:  func(t *testing.T, deps *slingDeps) { resumeByHand(t, deps) },
		},
		{
			name: "parked, assigned by session id to a pool session, the runtime does not say", target: lane, assignee: "sess-1", ticket: parkedAfter(5), runs: []run{{laneKey, 10, old}},
			sessions: []map[string]string{{"pool_managed": "true", "session_name": "worker-e-sess-1"}},
			runtime:  func(_ *testing.T, deps *slingDeps) { deps.SP = &probeRuntime{listErr: errors.New("timed out")} },
			stderr:   "gc sling: routed wk-free but could not read whether sess-1 is running\nwarning: " + parked("sess-1") + "\n",
		},
		{
			name: "parked, assigned by session id to a pool session whose slot is held", target: lane, assignee: "sess-1", ticket: parkedAfter(5), runs: []run{{laneKey, 5, now}},
			sessions: []map[string]string{{"pool_managed": "true", "session_name": "worker-e-sess-1"}},
			blocked:  assignedNotClaimable("sess-1", 5, now),
		},
		{
			// The controller starts a named session for a ticket assigned to its name, a parked one too.
			name: "parked, assigned to a named session with one ticket's failures", target: lane, named: desk("on_demand"), assignee: "www/desk", ticket: parkedAfter(5), runs: []run{{"www--desk", 6, old}},
			stderr: warning("www/desk", 6, old),
		},
		{
			// A backoff ends by itself.
			name: "backed off, assigned by session id to a pool session whose slot's hold is over", target: lane, assignee: "sess-1", runs: []run{{laneKey, 10, old}},
			ticket:   map[string]string{beadmeta.StartBackoffUntilMetadataKey: at(now.Add(time.Hour)), beadmeta.StartFailuresMetadataKey: "4"},
			sessions: []map[string]string{{"pool_managed": "true", "session_name": "worker-e-sess-1"}},
			stderr:   warning("sess-1", 10, old),
		},
		{
			name: "assigned by its runtime name to a pool session whose slot is held", target: lane, assignee: "worker-e-sess-1", runs: []run{{laneKey, 5, now}},
			sessions: []map[string]string{{"pool_managed": "true", "session_name": "worker-e-sess-1"}},
			blocked:  assignedNotClaimable("worker-e-sess-1", 5, now),
		},
		{
			name: "assigned by session id to a pool session while the other slot is held", target: pool, assignee: "sess-1", runs: []run{{"www--worker-2-pool", 5, now}},
			sessions: []map[string]string{{"pool_managed": "true", "session_name": "worker-sess-1", "alias": "", "agent_name": "www/worker-1"}},
		},
		{
			name: "assigned by session id to a pool session that started since its slot failed", target: lane, assignee: "sess-1", runs: []run{{laneKey, 5, now}},
			sessions: []map[string]string{{"pool_managed": "true", "session_name": "worker-e-sess-1", "creation_complete_at": at(now.Add(time.Second))}},
			blocked:  assignedNotClaimable("sess-1", 5, now),
		},
		{
			name: "assigned by session id to a pool session that started since its slot failed, hold over", target: lane, assignee: "sess-1", runs: []run{{laneKey, 10, old}},
			sessions: []map[string]string{{"pool_managed": "true", "session_name": "worker-e-sess-1", "creation_complete_at": at(old.Add(time.Second))}},
		},
		{
			name: "assigned by session id to a named session that started since its last failure", target: lane, named: desk("on_demand"), assignee: "sess-1", runs: []run{{"www--desk", 5, now}},
			sessions: []map[string]string{{"configured_named_session": "true", "configured_named_identity": "www/desk", "alias": "www/desk", "creation_complete_at": at(now.Add(time.Second))}},
			blocked:  assignedNotClaimable("sess-1", 5, now),
		},
		{
			name: "assigned by session id to a named session that started since its last failure, hold over", target: lane, named: desk("on_demand"), assignee: "sess-1", runs: []run{{"www--desk", 10, old}},
			sessions: []map[string]string{{"configured_named_session": "true", "configured_named_identity": "www/desk", "alias": "www/desk", "creation_complete_at": at(old.Add(time.Second))}},
		},
		{
			name: "assigned to a named session that is held, resumed by hand", target: lane, named: desk("on_demand"), assignee: "www/desk", runs: []run{{"www--desk", 10, now}},
			sessions: []map[string]string{{"configured_named_session": "true", "configured_named_identity": "www/desk", "alias": "www/desk", "session_name": "www--desk"}},
			runtime:  func(t *testing.T, deps *slingDeps) { resumeByHand(t, deps) },
		},
		{
			name: "a rate-limited session", target: lane,
			sessions: []map[string]string{{"sleep_reason": "rate_limit", "quarantined_until": at(now.Add(time.Hour))}},
		},
		{name: "no failures", target: lane},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.City{Workspace: config.Workspace{Name: "test-city"}, Agents: []config.Agent{tc.target}, NamedSessions: tc.named}
			deps, stdout, stderr := slingLaneDeps(t, cfg)
			for _, r := range tc.runs {
				seedStartFailures(t, deps.Store, r.name, r.failures, r.last)
			}
			for _, meta := range tc.sessions {
				if _, err := deps.Store.Create(makeDispatchSessionBead("sess-1", tc.target.QualifiedName(), "asleep", meta)); err != nil {
					t.Fatal(err)
				}
			}
			if tc.runtime != nil {
				tc.runtime(t, &deps)
			}
			target := tc.target
			if tc.route != "" {
				resolved, ok := resolveAgentIdentity(cfg, tc.route, "")
				if !ok {
					t.Fatalf("target %q does not resolve", tc.route)
				}
				target = resolved
			}
			if tc.assignee != "" {
				meta := map[string]string{beadmeta.RoutedToMetadataKey: tc.target.QualifiedName()}
				maps.Copy(meta, tc.ticket)
				if err := deps.Store.Update("wk-free", beads.UpdateOpts{Assignee: &tc.assignee, Metadata: meta}); err != nil {
					t.Fatal(err)
				}
			}
			opts := testOpts(target, "wk-free")
			opts.NoConvoy = true
			opts.Force = true // the fixture's ids carry no rig prefix

			code := doSling(opts, deps, deps.Store, stdout, stderr)

			wantCode, wantLine := 0, "Slung wk-free → "+target.QualifiedName()
			if tc.blocked != "" {
				wantCode, wantLine = slingExitNotClaimable, tc.blocked
			}
			lines := strings.Split(strings.TrimRight(stdout.String(), "\n"), "\n")
			if got := lines[len(lines)-1]; code != wantCode || got != wantLine {
				t.Fatalf("doSling = %d, last line %q; want %d, %q; stderr=%q", code, got, wantCode, wantLine, stderr.String())
			}
			if stderr.String() != tc.stderr {
				t.Fatalf("stderr = %q, want %q", stderr.String(), tc.stderr)
			}
			if strings.Contains(stdout.String()+stderr.String(), laneStartSecret) {
				t.Fatal("the recorded provider error text reached the output; it can carry credentials")
			}
			assertStoreRoutedTo(t, deps.Store, "wk-free", tc.target.QualifiedName())
		})
	}
}

// The literal episode names above are the ones the reconciler writes under.
func TestLaneEpisodeNamesMatchTheReconciler(t *testing.T) {
	for _, tc := range []struct {
		info session.Info
		name string
		want string
	}{
		{session.Info{
			ID: "sess-x", AgentName: "www/worker-e", Template: "www/worker-e", PoolManaged: true,
			SessionNameMetadata: PoolSessionName("www/worker-e", "sess-x"),
		}, "unkeyed", "www--worker-e-pool"},
		{session.Info{
			ID: "sess-x", AgentName: "www/worker-2", Template: "www/worker", PoolManaged: true,
			SessionNameMetadata: PoolSessionName("www/worker", "sess-x"),
		}, "unkeyed", "www--worker-2-pool"},
		{session.Info{ID: "sess-x", AgentName: "www/worker-e", Template: "www/worker-e", PoolManaged: true, SessionNameMetadata: "desk"}, "desk", "desk"},
		{session.Info{ID: "sess-x", Template: "www/worker-e"}, config.NamedSessionRuntimeName("test-city", config.Workspace{}, "www/worker-e"), "www--worker-e"},
	} {
		if got := startupHealthEpisodeKey(tc.info, tc.name); got != tc.want {
			t.Errorf("startupHealthEpisodeKey(%+v) = %q, want %q", tc.info, got, tc.want)
		}
	}
}

// The start records are advice about a route already written: a store that cannot
// be read, or does not answer, is said on stderr and leaves the sling's own result.
func TestSlingUnreadableStartRecordsLeaveTheResult(t *testing.T) {
	previous := slingStartRecordsTimeout
	slingStartRecordsTimeout = 50 * time.Millisecond
	t.Cleanup(func() { slingStartRecordsTimeout = previous })
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	for _, tc := range []struct {
		name, wantStderr string
		read             func() (sling.StartRecords, error)
	}{
		{
			name:       "failed read",
			read:       func() (sling.StartRecords, error) { return sling.StartRecords{}, errors.New("store contention") },
			wantStderr: "gc sling: routed wk-free but could not read whether mayor can start: store contention\n",
		},
		{
			name: "no answer",
			read: func() (sling.StartRecords, error) {
				<-release
				return sling.StartRecords{}, nil
			},
			wantStderr: "gc sling: routed wk-free but could not read whether mayor can start: no answer within 50ms\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lane := config.Agent{Name: "mayor", MaxActiveSessions: intPtr(1)}
			cfg := &config.City{Workspace: config.Workspace{Name: "test-city"}, Agents: []config.Agent{lane}}
			deps, stdout, stderr := testDeps(cfg, runtime.NewFake(), newFakeRunner().run)
			deps.Store = slingClaimabilityStore(cfg)
			deps.StartRecords = tc.read
			opts := testOpts(lane, "wk-free")
			opts.NoConvoy = true
			if code := doSling(opts, deps, deps.Store, stdout, stderr); code != 0 || stdout.String() != "Slung wk-free → mayor\n" {
				t.Fatalf("doSling = %d, stdout %q; want 0 and the plain result", code, stdout.String())
			}
			if stderr.String() != tc.wantStderr {
				t.Fatalf("stderr = %q, want %q", stderr.String(), tc.wantStderr)
			}
		})
	}
}

// A rig's tickets are served by sessions recorded in the city's store. When that
// store cannot be opened the read fails; it never answers from the rig's store,
// where no start record can be.
func TestReadSlingStartRecordsReadsTheCityStoreForARig(t *testing.T) {
	lane := config.Agent{Name: "worker", Dir: "rig", MaxActiveSessions: intPtr(1)}
	cfg := &config.City{Workspace: config.Workspace{Name: "test-city"}, Agents: []config.Agent{lane}}
	city := beads.NewMemStore()
	seedStartFailures(t, city, "rig--worker-pool", 5, time.Now())
	var openErr error
	previous := slingOpenCityStore
	slingOpenCityStore = func(string) (beads.Store, error) { return city, openErr }
	t.Cleanup(func() { slingOpenCityStore = previous })
	deps := slingDeps{Cfg: cfg, CityPath: t.TempDir(), StoreRef: "rig:rig", Store: beads.NewMemStore()}

	records, err := readSlingStartRecords(deps)
	if err != nil || len(records.Episodes) != 1 || records.Episodes[0].ConsecutiveCount != 5 {
		t.Fatalf("records = %+v err = %v, want the city's one episode", records, err)
	}
	openErr = errors.New("server away")
	if _, err := readSlingStartRecords(deps); err == nil || !strings.Contains(err.Error(), "server away") {
		t.Fatalf("err = %v, want the failed open reported", err)
	}
}

// The command itself supplies the reader, so an operator's sling names the lane.
func TestCmdSlingNamesALaneThatCannotStart(t *testing.T) {
	configureIsolatedRuntimeEnv(t)
	t.Setenv("GC_BEADS", "file")
	cityDir := t.TempDir()
	if err := ensureScopedFileStoreLayout(cityDir); err != nil {
		t.Fatal(err)
	}
	if err := ensurePersistedScopeLocalFileStore(cityDir); err != nil {
		t.Fatal(err)
	}
	const cityToml = "[workspace]\nname = \"test-city\"\n\n[[agent]]\nname = \"worker\"\nmax_active_sessions = 1\n"
	if err := os.WriteFile(filepath.Join(cityDir, "city.toml"), []byte(cityToml), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(cityDir)
	t.Setenv("GC_CITY_PATH", cityDir)
	store, err := openCityStoreAt(cityDir)
	if err != nil {
		t.Fatal(err)
	}
	seedStartFailures(t, store, "worker-pool", 5, time.Now())

	var stdout, stderr bytes.Buffer
	code := cmdSling([]string{"worker", "ship feature"}, false, false, false, "", nil, "", true, false, false, "", false, false, false, "", "", &stdout, &stderr)
	if code != slingExitNotClaimable || !strings.Contains(stdout.String(), "NOT CLAIMABLE: lane worker cannot start: 5 failed starts in a row") {
		t.Fatalf("cmdSling = %d, want %d and the lane named; stdout=%q stderr=%q", code, slingExitNotClaimable, stdout.String(), stderr.String())
	}
}

// A one-session lane does not refuse a ticket somebody else holds the way a pool
// does, so the sling must say that the lane will not claim it.
func TestSlingNamesAForeignAssignee(t *testing.T) {
	lane := config.Agent{Name: "worker", MaxActiveSessions: intPtr(1)}
	named := []config.NamedSession{
		{Name: "worker-desk", Template: "worker"}, {Name: "worker.night", Template: "worker"}, {Name: "boss", Template: "boss"},
	}
	cases := []struct {
		name, assignee string
		status         string // open when empty
		slingQuery     string
		reassign       bool
		wantLine       string
		wantCode       int
	}{
		{
			name: "another agent", assignee: "mayor", wantCode: slingExitNotClaimable,
			wantLine: `NOT CLAIMABLE: wk-1 is assigned to "mayor", so worker will not claim it; re-sling with --reassign to release it`,
		},
		{
			name: "another agent's named session", assignee: "boss", wantCode: slingExitNotClaimable,
			wantLine: `NOT CLAIMABLE: wk-1 is assigned to "boss", so worker will not claim it; re-sling with --reassign to release it`,
		},
		{
			// A --reassign refuses a ticket in progress, so the line must not name it.
			name: "in progress with another agent", assignee: "mayor", status: "in_progress", wantCode: slingExitNotClaimable,
			wantLine: `NOT CLAIMABLE: wk-1 is in progress with "mayor", so worker will not claim it; its holder has to release or close it (gc releases it when the holder's session has ended)`,
		},
		{name: "in progress with the target's own session", assignee: "sess-own", status: "in_progress", wantLine: "Slung wk-1 → worker"},
		{name: "in progress with the target's own named session", assignee: "worker-desk", status: "in_progress", wantLine: "Slung wk-1 → worker"},
		{
			// It is older than the import's removal and still carries the agent's name from then.
			name: "in progress with the target's own session under an older import name", assignee: "sess-old", status: "in_progress", wantLine: "Slung wk-1 → worker",
		},
		{name: "the target's own session under an older import name", assignee: "sess-old", wantLine: "Slung wk-1 → worker"},
		{
			name: "in progress with a session of another agent", assignee: "sess-boss", status: "in_progress", wantCode: slingExitNotClaimable,
			wantLine: `NOT CLAIMABLE: wk-1 is in progress with "sess-boss", so worker will not claim it; its holder has to release or close it (gc releases it when the holder's session has ended)`,
		},
		{
			name: "in progress, an agent whose own sling_query assigns", assignee: "mayor", status: "in_progress",
			slingQuery: "bd update {} --assignee=mayor", wantLine: "Slung wk-1 → worker",
		},
		{name: "released", assignee: "mayor", reassign: true, wantLine: "Slung wk-1 → worker"},
		{name: "an agent whose own sling_query assigns", assignee: "mayor", slingQuery: "bd update {} --assignee=mayor", wantLine: "Slung wk-1 → worker"},
		{name: "the target itself", assignee: "worker", wantLine: "Slung wk-1 → worker"},
		{name: "the target's own named session", assignee: "worker-desk", wantLine: "Slung wk-1 → worker"},
		{name: "the target's own named session, by its runtime name", assignee: "worker__night", wantLine: "Slung wk-1 → worker"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.City{Workspace: config.Workspace{Name: "test-city"}, Agents: []config.Agent{lane, {Name: "boss"}}, NamedSessions: named}
			deps, stdout, stderr := testDeps(cfg, runtime.NewFake(), newFakeRunner().run)
			deps.Store = wrapStoreWithBeadPolicies(beads.NewMemStoreFrom(0, []beads.Bead{
				{ID: "wk-1", Title: "work", Type: "task", Status: cmp.Or(tc.status, "open"), Assignee: tc.assignee},
				makeDispatchSessionBead("sess-own", "worker", "active", nil),
				makeDispatchSessionBead("sess-old", "gc.worker", "active", nil),
				makeDispatchSessionBead("sess-boss", "gc.boss", "active", nil),
			}, nil), cfg)
			target := lane
			target.SlingQuery = tc.slingQuery
			opts := testOpts(target, "wk-1")
			opts.NoConvoy = true
			opts.Reassign = tc.reassign
			opts.Force = true

			code := doSling(opts, deps, deps.Store, stdout, stderr)

			lines := strings.Split(strings.TrimRight(stdout.String(), "\n"), "\n")
			if code != tc.wantCode || lines[len(lines)-1] != tc.wantLine {
				t.Fatalf("doSling = %d, last line %q; want %d, %q; stderr=%q", code, lines[len(lines)-1], tc.wantCode, tc.wantLine, stderr.String())
			}
			if tc.slingQuery == "" {
				assertStoreRoutedTo(t, deps.Store, "wk-1", "worker")
			}
		})
	}
}

// The controller starts a named session for its qualified or runtime name only, so
// a ticket assigned to the bare name of an imported one waits for nobody.
func TestSlingNamesABareNamedSessionAssignee(t *testing.T) {
	lane := config.Agent{Name: "lead", BindingName: "ops", MaxActiveSessions: intPtr(1)}
	cfg := &config.City{
		Workspace: config.Workspace{Name: "test-city"}, Agents: []config.Agent{lane},
		NamedSessions: []config.NamedSession{{Name: "desk", Template: "lead", BindingName: "ops"}},
	}
	for assignee, wantLine := range map[string]string{
		"ops.desk":  "Slung wk-1 → ops.lead",
		"ops__desk": "Slung wk-1 → ops.lead",
		"desk":      `NOT CLAIMABLE: wk-1 is assigned to "desk", so ops.lead will not claim it; re-sling with --reassign to release it`,
	} {
		t.Run(assignee, func(t *testing.T) {
			deps, stdout, stderr := testDeps(cfg, runtime.NewFake(), newFakeRunner().run)
			deps.Store = wrapStoreWithBeadPolicies(beads.NewMemStoreFrom(0, []beads.Bead{
				{ID: "wk-1", Title: "work", Type: "task", Status: "open", Assignee: assignee},
			}, nil), cfg)
			opts := testOpts(lane, "wk-1")
			opts.NoConvoy = true
			opts.Force = true
			doSling(opts, deps, deps.Store, stdout, stderr)
			lines := strings.Split(strings.TrimRight(stdout.String(), "\n"), "\n")
			if got := lines[len(lines)-1]; got != wantLine {
				t.Fatalf("last line %q, want %q; stderr=%q", got, wantLine, stderr.String())
			}
		})
	}
}

// A ticket the lane's own session is working on needs no start, so failed starts
// of the lane say nothing about it.
func TestSlingOfATicketTheLaneIsWorkingOnIsPlain(t *testing.T) {
	lane := config.Agent{Name: "worker", MaxActiveSessions: intPtr(1)}
	cfg := &config.City{Workspace: config.Workspace{Name: "test-city"}, Agents: []config.Agent{lane}}
	deps, stdout, stderr := slingLaneDeps(t, cfg)
	deps.Store = wrapStoreWithBeadPolicies(beads.NewMemStoreFrom(0, []beads.Bead{
		{ID: "wk-1", Title: "work", Type: "task", Status: "in_progress", Assignee: "sess-own"},
		makeDispatchSessionBead("sess-own", "worker", "active", nil),
	}, nil), cfg)
	deps.StartRecords = func() (sling.StartRecords, error) { return readSlingStartRecords(deps) }
	seedStartFailures(t, deps.Store, "worker-pool", 10, time.Now())
	opts := testOpts(lane, "wk-1")
	opts.NoConvoy = true
	opts.Force = true

	code := doSling(opts, deps, deps.Store, stdout, stderr)

	if code != 0 || stdout.String() != "Slung wk-1 → worker\n" {
		t.Fatalf("doSling = %d, stdout %q; want 0 and the plain result; stderr=%q", code, stdout.String(), stderr.String())
	}
}

// The pool's demand count reads no session or outcome record: a ticket an ended
// or failed run left behind counts like a fresh one. Only gc.work_outcome=shipped
// leaves it out, and the controller names that ticket.
func TestPoolDemandCountsATicketWithAnEndedRunRecord(t *testing.T) {
	store := beads.NewMemStoreFrom(0, []beads.Bead{
		{ID: "wk-fresh", Title: "fresh", Type: "task", Status: "open", Metadata: map[string]string{beadmeta.RoutedToMetadataKey: "worker"}},
		{ID: "wk-ended", Title: "ended", Type: "task", Status: "open", Metadata: map[string]string{
			beadmeta.RoutedToMetadataKey:     "worker",
			beadmeta.SessionIDMetadataKey:    "sess-ended",
			beadmeta.SessionNameMetadataKey:  "worker-sess-ended",
			beadmeta.ClaimedAtMetadataKey:    "2026-12-14T03:18:19Z",
			beadmeta.OutcomeMetadataKey:      beadmeta.OutcomeFail,
			beadmeta.FailureClassMetadataKey: "upstream-pin-pending",
		}},
	}, nil)
	counts, _, errs := defaultScaleCheckCounts([]defaultScaleCheckTarget{{template: "worker", storeKey: "city", store: store}})
	if len(errs) != 0 || counts["worker"] != 2 {
		t.Fatalf("counts = %v errs = %v, want both tickets counted", counts, errs)
	}
}
