package main

import (
	"testing"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/session"
)

// TestSessionTriggerStaleJudgesClaimByLiveClaimState pins whose claim a
// trigger's target carries. The assignee is the live claim. Under a name only
// this session holds (bead ID, session_name, configured named identity,
// current alias) it is this session's own, even while gc.session_id still
// names an older session: a claim writes the assignee before the stamp. Under
// a name other sessions may hold too (the template and agent_name, which can
// name the agent rather than this session; a former alias, free for another
// session to take) the claim's gc.session_id decides, compared with this
// session's bead ID alone. gc.session_id is a durable back-reference that
// neither a reopen nor an orphan release clears, so it names a claimant only
// while the bead is in_progress.
func TestSessionTriggerStaleJudgesClaimByLiveClaimState(t *testing.T) {
	// aliased is a manual session of the agent frontend/worker under an alias
	// of its own, lane-2, renamed once from lane-a.
	aliased := session.Info{
		ID:                  "ss-1",
		SessionNameMetadata: "s-frontend-worker",
		Alias:               "lane-2",
		AliasHistory:        []string{"lane-a"},
		Template:            "frontend/worker",
		AgentName:           "frontend/worker",
		TriggerBeadID:       "fe-1",
	}
	// lane is the shape a single-session lane takes: its alias is the agent's
	// qualified name, and its claims are assigned under that name.
	lane := aliased
	lane.Alias = "frontend/worker"
	lane.AliasHistory = nil
	stamp := func(sessionID string) map[string]string {
		return map[string]string{beadmeta.SessionIDMetadataKey: sessionID}
	}
	pastClaim, ownClaim, otherClaim := stamp("ss-old"), stamp("ss-1"), stamp("ss-9")
	for _, tc := range []struct {
		name string
		info session.Info
		bead beads.Bead
		want bool
	}{
		{name: "reopened, unassigned, past claim by another session", info: aliased, bead: beads.Bead{Status: "open", Metadata: pastClaim}, want: false},
		{name: "open, unassigned, never claimed", info: aliased, bead: beads.Bead{Status: "open"}, want: false},
		{name: "claimed by hand under another identity", info: aliased, bead: beads.Bead{Status: "in_progress", Assignee: "hand-claimer"}, want: true},
		{name: "claimed by another session", info: aliased, bead: beads.Bead{Status: "in_progress", Assignee: "ss-2", Metadata: stamp("ss-2")}, want: true},
		{name: "assigned to another identity before its claim", info: aliased, bead: beads.Bead{Status: "open", Assignee: "hand-claimer"}, want: true},
		{name: "claimed by hand after this session's past claim", info: aliased, bead: beads.Bead{Status: "in_progress", Assignee: "hand-claimer", Metadata: ownClaim}, want: true},
		{name: "in_progress, unassigned, another session's stamp", info: aliased, bead: beads.Bead{Status: "in_progress", Metadata: pastClaim}, want: true},
		{name: "in_progress, unassigned, this session's stamp", info: aliased, bead: beads.Bead{Status: "in_progress", Metadata: ownClaim}, want: false},
		{name: "in_progress, unassigned, no stamp", info: aliased, bead: beads.Bead{Status: "in_progress"}, want: false},
		{name: "in_progress, unassigned, stamp is this session's alias, not its bead ID", info: aliased, bead: beads.Bead{Status: "in_progress", Metadata: stamp("lane-2")}, want: true},
		{name: "claimed under this session's bead ID after a past claim", info: aliased, bead: beads.Bead{Status: "in_progress", Assignee: "ss-1", Metadata: pastClaim}, want: false},
		{name: "claimed under this session's name", info: aliased, bead: beads.Bead{Status: "in_progress", Assignee: "s-frontend-worker"}, want: false},
		{name: "claimed under this session's alias", info: aliased, bead: beads.Bead{Status: "in_progress", Assignee: "lane-2"}, want: false},
		{name: "claimed under this session's alias, an older session's stamp not yet replaced", info: aliased, bead: beads.Bead{Status: "in_progress", Assignee: "lane-2", Metadata: pastClaim}, want: false},
		{name: "claimed under the agent's name by another session", info: aliased, bead: beads.Bead{Status: "in_progress", Assignee: "frontend/worker", Metadata: otherClaim}, want: true},
		{name: "claimed under the agent's name by this session", info: aliased, bead: beads.Bead{Status: "in_progress", Assignee: "frontend/worker", Metadata: ownClaim}, want: false},
		{name: "claimed under the agent's name, no stamp to say whose", info: aliased, bead: beads.Bead{Status: "in_progress", Assignee: "frontend/worker"}, want: false},
		{name: "assigned under the agent's name, not claimed, a past claim's stamp", info: aliased, bead: beads.Bead{Status: "open", Assignee: "frontend/worker", Metadata: pastClaim}, want: false},
		{name: "claimed under a former alias by the session that holds it now", info: aliased, bead: beads.Bead{Status: "in_progress", Assignee: "lane-a", Metadata: otherClaim}, want: true},
		{name: "claimed under a former alias by this session", info: aliased, bead: beads.Bead{Status: "in_progress", Assignee: "lane-a", Metadata: ownClaim}, want: false},
		{name: "closed", info: aliased, bead: beads.Bead{Status: "closed", Metadata: ownClaim}, want: true},
		{name: "lane claimed under its alias, the agent's name, with its own stamp", info: lane, bead: beads.Bead{Status: "in_progress", Assignee: "frontend/worker", Metadata: ownClaim}, want: false},
		{name: "lane claimed under its alias, the agent's name, an older session's stamp not yet replaced", info: lane, bead: beads.Bead{Status: "in_progress", Assignee: "frontend/worker", Metadata: pastClaim}, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bead := tc.bead
			bead.ID, bead.Title, bead.Type = "fe-1", "ticket", "task"
			store := beads.NewMemStoreFrom(1, []beads.Bead{bead}, nil)
			if got := sessionTriggerStale(store, tc.info); got != tc.want {
				t.Errorf("sessionTriggerStale(%+v) = %v, want %v", bead, got, tc.want)
			}
		})
	}
}

// TestSessionTriggerTargetStore pins which store a stamped ref is read from.
// Anything this function cannot place returns nil, and nil keeps the stamp.
func TestSessionTriggerTargetStore(t *testing.T) {
	cityStore := beads.NewMemStore()
	rigStore := beads.NewMemStore()
	rigStores := map[string]beads.Store{"frontend": rigStore}
	for _, tc := range []struct {
		storeRef string
		want     beads.Store
	}{
		{storeRef: "", want: cityStore},
		{storeRef: "city", want: cityStore},
		{storeRef: "city:test-city", want: cityStore},
		{storeRef: "rig:frontend", want: rigStore},
		{storeRef: " rig:frontend ", want: rigStore},
		{storeRef: "rig:backend", want: nil},
		{storeRef: "rig:", want: nil},
		{storeRef: "frontend", want: nil},
		{storeRef: "city:other-city", want: nil},
		{storeRef: "class:worker", want: nil},
	} {
		if got := sessionTriggerTargetStore(cityStore, rigStores, tc.storeRef, "test-city"); got != tc.want {
			t.Errorf("sessionTriggerTargetStore(%q) = %v, want %v", tc.storeRef, got, tc.want)
		}
	}
}
