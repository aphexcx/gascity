package main

import (
	"maps"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
)

// reassignTriggerFixture routes rig work (prefix "fe") to a single-session
// agent in that rig whose one session bead lives in the city store, under the
// agent's qualified name as its alias (what `gc session new` gives a
// single-session agent's session). The rig holds fe-1, the ticket the session
// last worked, and fe-2, the ticket the operator now slings to the lane with
// --reassign.
type reassignTriggerFixture struct {
	agent     config.Agent
	deps      slingDeps
	cityStore *beads.MemStore
	sessionID string
	stdout    *strings.Builder
	stderr    *strings.Builder
}

const reassignTriggerSessionID = "ss-1"

func newReassignTriggerFixture(t *testing.T, maxActive int, lastTicket beads.Bead, sessionMetadata map[string]string) reassignTriggerFixture {
	t.Helper()
	a := config.Agent{Name: "worker", Dir: "frontend", MaxActiveSessions: intPtr(maxActive)}
	cfg := &config.City{
		Workspace: config.Workspace{Name: "test-city"},
		Agents:    []config.Agent{a},
		Rigs:      []config.Rig{{Name: "frontend", Path: "/frontend", Prefix: "fe"}},
	}
	deps, _, _ := testDeps(cfg, runtime.NewFake(), newFakeRunner().run)
	deps.StoreRef = "rig:frontend"
	deps.Store = beads.NewMemStoreFrom(2, []beads.Bead{
		lastTicket,
		{ID: "fe-2", Title: "next ticket", Type: "task", Status: "open"},
	}, nil)
	metadata := map[string]string{
		"template":       a.QualifiedName(),
		"agent_name":     a.QualifiedName(),
		"alias":          a.QualifiedName(),
		"session_name":   "s-frontend-worker",
		"state":          "asleep",
		"session_origin": "manual",
		"manual_session": "true",
	}
	for k, v := range sessionMetadata {
		metadata[k] = v
	}
	cityStore := beads.NewMemStoreFrom(1, []beads.Bead{{
		ID: reassignTriggerSessionID, Title: a.QualifiedName(), Type: sessionBeadType, Status: "open",
		Labels: []string{sessionBeadLabel}, Metadata: metadata,
	}}, nil)
	previous := slingOpenCityStore
	slingOpenCityStore = func(path string) (beads.Store, error) {
		if path != deps.CityPath {
			t.Fatalf("city path = %q, want %q", path, deps.CityPath)
		}
		return cityStore, nil
	}
	t.Cleanup(func() { slingOpenCityStore = previous })
	return reassignTriggerFixture{agent: a, deps: deps, cityStore: cityStore, sessionID: reassignTriggerSessionID, stdout: &strings.Builder{}, stderr: &strings.Builder{}}
}

func (f reassignTriggerFixture) sling(t *testing.T, reassign bool) {
	t.Helper()
	opts := testOpts(f.agent, "fe-2")
	opts.NoFormula, opts.NoConvoy = true, true
	opts.Reassign = reassign
	if code := doSlingBatch(opts, f.deps, f.deps.Store, f.stdout, f.stderr); code != 0 {
		t.Fatalf("doSlingBatch code = %d; stdout=%s stderr=%s", code, f.stdout.String(), f.stderr.String())
	}
}

func (f reassignTriggerFixture) sessionMetadata(t *testing.T) map[string]string {
	t.Helper()
	b, err := f.cityStore.Get(f.sessionID)
	if err != nil {
		t.Fatalf("get session bead: %v", err)
	}
	return b.Metadata
}

func staleRigTriggerStamp() map[string]string {
	return map[string]string{
		beadmeta.TriggerBeadIDMetadataKey:       "fe-1",
		beadmeta.TriggerBeadStoreRefMetadataKey: "rig:frontend",
		beadmeta.CurrentClaimBeadIDMetadataKey:  "fe-1",
	}
}

// staleRigTriggerStampWith is staleRigTriggerStamp plus further session
// metadata.
func staleRigTriggerStampWith(session map[string]string) map[string]string {
	stamp := staleRigTriggerStamp()
	maps.Copy(stamp, session)
	return stamp
}

// claimedBySession is fe-1 claimed under assignee by the session whose bead
// ID is sessionID, as gc hook --claim leaves it once both its writes land.
func claimedBySession(assignee, sessionID string) beads.Bead {
	return beads.Bead{
		ID: "fe-1", Title: "claimed ticket", Type: "task", Status: "in_progress", Assignee: assignee,
		Metadata: map[string]string{beadmeta.SessionIDMetadataKey: sessionID},
	}
}

// TestSlingReassignRestampsManualLaneTrigger is the operator's recovery move:
// the lane's trigger still names a ticket it closed, and `gc sling <lane>
// <ticket> --reassign` must re-aim the lane's session at the new ticket (and
// its store) so the next start prepares that ticket's workspace, dropping the
// claim stamp that named the closed one.
func TestSlingReassignRestampsManualLaneTrigger(t *testing.T) {
	closedTicket := beads.Bead{ID: "fe-1", Title: "finished ticket", Type: "task", Status: "closed"}
	for _, tc := range []struct {
		name       string
		lastTicket beads.Bead
		stamp      map[string]string
	}{
		{name: "stale closed trigger", lastTicket: closedTicket, stamp: staleRigTriggerStamp()},
		{name: "no trigger", lastTicket: closedTicket, stamp: nil},
		{
			// bd update --claim stamps no gc.session_id: the assignee is the claim.
			name:       "trigger claimed by hand",
			lastTicket: beads.Bead{ID: "fe-1", Title: "hand-claimed ticket", Type: "task", Status: "in_progress", Assignee: "hand-claimer"},
			stamp:      staleRigTriggerStamp(),
		},
		{
			// Another session of the agent holds the agent's name as its alias
			// and claimed the ticket under it; this lane has an alias of its own.
			name:       "trigger claimed under the agent's name by the session that holds it as its alias",
			lastTicket: claimedBySession("frontend/worker", "ss-9"),
			stamp:      staleRigTriggerStampWith(map[string]string{"alias": "lane-2"}),
		},
		{
			name:       "trigger claimed under a former alias by the session that holds it now",
			lastTicket: claimedBySession("lane-a", "ss-9"),
			stamp:      staleRigTriggerStampWith(map[string]string{"alias": "lane-2", "alias_history": "lane-a"}),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReassignTriggerFixture(t, 1, tc.lastTicket, tc.stamp)

			f.sling(t, true)

			meta := f.sessionMetadata(t)
			if v := meta[beadmeta.TriggerBeadIDMetadataKey]; v != "fe-2" {
				t.Errorf("trigger = %q, want re-stamped to fe-2; stdout=%s stderr=%s", v, f.stdout.String(), f.stderr.String())
			}
			if v := meta[beadmeta.TriggerBeadStoreRefMetadataKey]; v != "rig:frontend" {
				t.Errorf("trigger store ref = %q, want rig:frontend", v)
			}
			if v := meta[beadmeta.CurrentClaimBeadIDMetadataKey]; v != "" {
				t.Errorf("current claim = %q, want cleared", v)
			}
			if !strings.Contains(f.stdout.String(), "fe-2") || !strings.Contains(f.stdout.String(), "s-frontend-worker") {
				t.Errorf("stdout = %q, want a line naming the re-aimed session and ticket", f.stdout.String())
			}
		})
	}
}

// TestSlingReassignLeavesLaneMidTicket is the must-not: a lane working its own
// open ticket keeps its trigger, and sling says why it left it alone. So does
// a lane already re-aimed at a reopened ticket it has not claimed yet: the
// gc.session_id a past claim left on that ticket is history, not a claim.
func TestSlingReassignLeavesLaneMidTicket(t *testing.T) {
	for _, tc := range []struct {
		name       string
		session    map[string]string
		lastTicket beads.Bead
	}{
		{
			name:       "own claimed ticket",
			lastTicket: claimedBySession("frontend/worker", reassignTriggerSessionID),
		},
		{
			// A claim writes the assignee first and gc.session_id after: the
			// lane's claim under its alias beside an older session's stamp.
			name:       "own claim, an older session's stamp not yet replaced",
			lastTicket: claimedBySession("frontend/worker", "ss-old"),
		},
		{
			name:       "own claim under the agent's name by a lane with an alias of its own",
			session:    map[string]string{"alias": "lane-2"},
			lastTicket: claimedBySession("frontend/worker", reassignTriggerSessionID),
		},
		{
			name: "re-aimed at a reopened ticket, not yet claimed",
			lastTicket: beads.Bead{
				ID: "fe-1", Title: "reopened ticket", Type: "task", Status: "open",
				Metadata: map[string]string{
					"gc.routed_to":                "frontend/worker",
					beadmeta.SessionIDMetadataKey: "ss-old",
				},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReassignTriggerFixture(t, 1, tc.lastTicket, staleRigTriggerStampWith(tc.session))

			f.sling(t, true)

			meta := f.sessionMetadata(t)
			if v := meta[beadmeta.TriggerBeadIDMetadataKey]; v != "fe-1" {
				t.Errorf("trigger = %q, want fe-1 kept for a lane mid-ticket", v)
			}
			if v := meta[beadmeta.CurrentClaimBeadIDMetadataKey]; v != "fe-1" {
				t.Errorf("current claim = %q, want fe-1 kept", v)
			}
			if !strings.Contains(f.stderr.String(), "fe-1") {
				t.Errorf("stderr = %q, want a note that the session still holds fe-1", f.stderr.String())
			}
		})
	}
}

// TestSlingReassignOntoReopenedTicketSurvivesControllerClear is the reopen
// road end to end: a ticket another session once claimed is released (open,
// unassigned, its gc.session_id left behind), `gc sling --reassign` aims the
// lane at it, and the controller's stale-trigger clear must keep that aim
// until the lane wakes and claims it.
func TestSlingReassignOntoReopenedTicketSurvivesControllerClear(t *testing.T) {
	f := newReassignTriggerFixture(t, 1,
		beads.Bead{ID: "fe-1", Title: "finished ticket", Type: "task", Status: "closed"},
		staleRigTriggerStamp())
	if err := f.deps.Store.Update("fe-2", beads.UpdateOpts{Metadata: map[string]string{
		"gc.routed_to":                "frontend/worker",
		beadmeta.SessionIDMetadataKey: "ss-old",
	}}); err != nil {
		t.Fatalf("seed fe-2's past claim: %v", err)
	}

	f.sling(t, true)

	if v := f.sessionMetadata(t)[beadmeta.TriggerBeadIDMetadataKey]; v != "fe-2" {
		t.Fatalf("trigger after sling = %q, want fe-2; stdout=%s stderr=%s", v, f.stdout.String(), f.stderr.String())
	}
	snapshot, err := loadSessionBeadSnapshot(f.cityStore)
	if err != nil {
		t.Fatalf("load session snapshot: %v", err)
	}
	info, ok := snapshot.FindInfoByID(f.sessionID)
	if !ok {
		t.Fatalf("session %s missing from snapshot", f.sessionID)
	}
	bp := &agentBuildParams{
		cityName:               "test-city",
		beadStore:              f.cityStore,
		sessionCensusRigStores: map[string]beads.Store{"frontend": f.deps.Store},
	}

	got, err := clearStaleManualSessionTrigger(bp, info)
	if err != nil {
		t.Fatalf("clearStaleManualSessionTrigger: %v", err)
	}

	if got.TriggerBeadID != "fe-2" {
		t.Errorf("trigger after controller clear = %q, want fe-2 kept", got.TriggerBeadID)
	}
	meta := f.sessionMetadata(t)
	if v := meta[beadmeta.TriggerBeadIDMetadataKey]; v != "fe-2" {
		t.Errorf("durable trigger = %q, want fe-2 kept", v)
	}
	if v := meta[beadmeta.TriggerBeadStoreRefMetadataKey]; v != "rig:frontend" {
		t.Errorf("durable trigger store ref = %q, want rig:frontend kept", v)
	}
}

// TestSlingReassignLeavesOtherSessionShapesAlone: only a manual session of a
// single-session agent is re-stamped. Pool-managed sessions take their trigger
// from pool dispatch every tick, multi-slot pools have no one session to aim,
// and a plain sling without --reassign changes no session.
func TestSlingReassignLeavesOtherSessionShapesAlone(t *testing.T) {
	poolManaged := staleRigTriggerStamp()
	poolManaged["session_origin"] = "ephemeral"
	poolManaged["manual_session"] = ""
	poolManaged[poolManagedMetadataKey] = boolMetadata(true)
	for _, tc := range []struct {
		name      string
		maxActive int
		stamp     map[string]string
		reassign  bool
	}{
		{name: "multi-slot pool", maxActive: 2, stamp: staleRigTriggerStamp(), reassign: true},
		{name: "pool-managed session", maxActive: 1, stamp: poolManaged, reassign: true},
		{name: "without --reassign", maxActive: 1, stamp: staleRigTriggerStamp(), reassign: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReassignTriggerFixture(t, tc.maxActive,
				beads.Bead{ID: "fe-1", Title: "finished ticket", Type: "task", Status: "closed"},
				tc.stamp)

			f.sling(t, tc.reassign)

			meta := f.sessionMetadata(t)
			if v := meta[beadmeta.TriggerBeadIDMetadataKey]; v != "fe-1" {
				t.Errorf("trigger = %q, want fe-1 untouched", v)
			}
			if v := meta[beadmeta.CurrentClaimBeadIDMetadataKey]; v != "fe-1" {
				t.Errorf("current claim = %q, want fe-1 untouched", v)
			}
		})
	}
}
