package main

import (
	"testing"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/session"
)

// TestSessionTriggerStaleJudgesClaimByLiveClaimState pins whose claim a
// trigger's target carries. gc.session_id is a durable back-reference that
// neither a reopen nor an orphan release clears, so it names a claimant only
// while the bead is in_progress with no assignee; an assignee is the live
// claim and is judged against this session's own identities.
func TestSessionTriggerStaleJudgesClaimByLiveClaimState(t *testing.T) {
	info := session.Info{
		ID:                  "ss-1",
		SessionNameMetadata: "s-frontend-worker",
		Alias:               "lane-alias",
		Template:            "frontend/worker",
		TriggerBeadID:       "fe-1",
	}
	pastClaim := map[string]string{beadmeta.SessionIDMetadataKey: "ss-old"}
	ownClaim := map[string]string{beadmeta.SessionIDMetadataKey: "ss-1"}
	for _, tc := range []struct {
		name string
		bead beads.Bead
		want bool
	}{
		{name: "reopened, unassigned, past claim by another session", bead: beads.Bead{Status: "open", Metadata: pastClaim}, want: false},
		{name: "open, unassigned, never claimed", bead: beads.Bead{Status: "open"}, want: false},
		{name: "claimed by hand under another identity", bead: beads.Bead{Status: "in_progress", Assignee: "hand-claimer"}, want: true},
		{name: "claimed by another session", bead: beads.Bead{Status: "in_progress", Assignee: "ss-2", Metadata: map[string]string{beadmeta.SessionIDMetadataKey: "ss-2"}}, want: true},
		{name: "assigned to another identity before its claim", bead: beads.Bead{Status: "open", Assignee: "hand-claimer"}, want: true},
		{name: "claimed by hand after this session's past claim", bead: beads.Bead{Status: "in_progress", Assignee: "hand-claimer", Metadata: ownClaim}, want: true},
		{name: "in_progress, unassigned, another session's stamp", bead: beads.Bead{Status: "in_progress", Metadata: pastClaim}, want: true},
		{name: "in_progress, unassigned, this session's stamp", bead: beads.Bead{Status: "in_progress", Metadata: ownClaim}, want: false},
		{name: "in_progress, unassigned, no stamp", bead: beads.Bead{Status: "in_progress"}, want: false},
		{name: "claimed under this session's bead ID after a past claim", bead: beads.Bead{Status: "in_progress", Assignee: "ss-1", Metadata: pastClaim}, want: false},
		{name: "claimed under this session's name", bead: beads.Bead{Status: "in_progress", Assignee: "s-frontend-worker"}, want: false},
		{name: "claimed under this session's alias", bead: beads.Bead{Status: "in_progress", Assignee: "lane-alias"}, want: false},
		{name: "claimed under this session's agent", bead: beads.Bead{Status: "in_progress", Assignee: "frontend/worker"}, want: false},
		{name: "closed", bead: beads.Bead{Status: "closed", Metadata: ownClaim}, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bead := tc.bead
			bead.ID, bead.Title, bead.Type = "fe-1", "ticket", "task"
			store := beads.NewMemStoreFrom(1, []beads.Bead{bead}, nil)
			if got := sessionTriggerStale(store, info); got != tc.want {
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
