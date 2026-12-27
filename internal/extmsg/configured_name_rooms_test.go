package extmsg

import (
	"context"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/session"
)

const (
	seatName     = "gc-seat"
	seatIdentity = "rig/tools.runner"
)

var seatConfigured = map[string]bool{seatIdentity: true}

// makeSeatSession creates a session of the configured named session identity that
// runs under seatName.
func makeSeatSession(t *testing.T, store beads.Store, identity string) string {
	t.Helper()
	id := makeSessionBead(t, store, seatName)
	if err := store.SetMetadataBatch(id, map[string]string{
		session.NamedSessionMetadataKey: "true", session.NamedSessionIdentityMetadata: identity,
	}); err != nil {
		t.Fatalf("stamp session %s: %v", id, err)
	}
	return id
}

// failStart closes a session the way the controller does after a failed start.
func failStart(t *testing.T, store beads.Store, id string) {
	t.Helper()
	if err := store.SetMetadata(id, "state", string(session.StateFailedCreate)); err != nil {
		t.Fatalf("mark session %s failed: %v", id, err)
	}
	closeSession(t, store, id)
}

func closeSession(t *testing.T, store beads.Store, id string) {
	t.Helper()
	if err := store.Close(id); err != nil {
		t.Fatalf("close session %s: %v", id, err)
	}
}

// joinRoom makes sessionID a participant of the room's group.
func joinRoom(t *testing.T, fabric Services, ref ConversationRef, sessionID string) {
	t.Helper()
	const handle = "seat"
	group, err := fabric.Groups.EnsureGroup(context.Background(), testControllerCaller(), EnsureGroupInput{
		RootConversation: ref, Mode: GroupModeLauncher, DefaultHandle: handle,
	})
	if err != nil {
		t.Fatalf("EnsureGroup: %v", err)
	}
	if _, err := fabric.Groups.UpsertParticipant(context.Background(), testControllerCaller(), UpsertParticipantInput{
		GroupID: group.ID, Handle: handle, SessionID: sessionID,
	}); err != nil {
		t.Fatalf("UpsertParticipant(%s): %v", handle, err)
	}
}

func TestReapersKeepRoomsOfConfiguredNameUntilItsNextSession(t *testing.T) {
	t.Run("failed start", func(t *testing.T) { testReapersKeepRooms(t, failStart) })
	t.Run("closed by hand", func(t *testing.T) { testReapersKeepRooms(t, closeSession) })
}

func testReapersKeepRooms(t *testing.T, end func(*testing.T, beads.Store, string)) {
	t.Helper()
	freezeTestClock(t)
	ctx := context.Background()
	store := beads.NewMemStore()
	fabric := NewServices(store)
	bound, grouped := testConversationRef(), testConversationRef()
	grouped.ConversationID = "room-group"
	failed := makeSeatSession(t, store, seatIdentity)
	if _, err := fabric.Bindings.Bind(ctx, testControllerCaller(), BindInput{Conversation: bound, SessionID: failed, Now: testNow()}); err != nil {
		t.Fatal(err)
	}
	joinRoom(t, fabric, grouped, failed)
	end(t, store, failed)

	reap := func() (BindingReapStats, ParticipantReapStats) {
		t.Helper()
		b, err := ReapStaleBindings(ctx, store, seatConfigured, testNow())
		if err != nil {
			t.Fatalf("ReapStaleBindings: %v", err)
		}
		p, err := ReapStaleParticipants(ctx, store, seatConfigured)
		if err != nil {
			t.Fatalf("ReapStaleParticipants: %v", err)
		}
		return b, p
	}
	for sweep := 1; sweep <= 3; sweep++ {
		if b, p := reap(); b.Cleared != 0 || b.Reassigned != 0 || p.Cleared != 0 || p.Reassigned != 0 {
			t.Fatalf("sweep %d between two sessions changed rooms: %+v %+v", sweep, b, p)
		}
	}
	for _, ref := range []ConversationRef{bound, grouped} {
		if got := membershipSessionIDs(t, fabric.Transcript, ref); !sameMembers(got, []string{failed}) {
			t.Fatalf("members of %s between two sessions = %v, want [%s]", ref.ConversationID, got, failed)
		}
	}

	next := makeSeatSession(t, store, seatIdentity)
	if b, p := reap(); b.Reassigned != 1 || p.Reassigned != 1 {
		t.Fatalf("next session did not take the rooms over: %+v %+v", b, p)
	}
	for _, ref := range []ConversationRef{bound, grouped} {
		if got := membershipSessionIDs(t, fabric.Transcript, ref); !sameMembers(got, []string{next}) {
			t.Fatalf("members of %s after the next start = %v, want [%s]", ref.ConversationID, got, next)
		}
	}
}

func TestReapStaleParticipantsClosesRoomsOfFailedStartOnceNameLeavesConfig(t *testing.T) {
	for _, tc := range []struct {
		name       string
		end        func(*testing.T, beads.Store, string)
		configured map[string]bool
		cleared    int
	}{
		{"failed start, name removed", failStart, nil, 1},
		{"failed start, name configured", failStart, seatConfigured, 0},
		{"other end, name removed", closeSession, nil, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			freezeTestClock(t)
			store := beads.NewMemStore()
			fabric := NewServices(store)
			first, second := testConversationRef(), testConversationRef()
			second.ConversationID = "room-2"
			id := makeSeatSession(t, store, seatIdentity)
			joinRoom(t, fabric, first, id)
			joinRoom(t, fabric, second, id)
			tc.end(t, store, id)

			stats, err := ReapStaleParticipants(context.Background(), store, tc.configured)
			if err != nil {
				t.Fatal(err)
			}
			want := []string{id}
			if tc.cleared > 0 {
				want = nil
			}
			if stats.Cleared != tc.cleared || stats.Reassigned != 0 {
				t.Errorf("stats = %+v, want Cleared=%d", stats, tc.cleared)
			}
			for _, ref := range []ConversationRef{first, second} {
				if got := membershipSessionIDs(t, fabric.Transcript, ref); !sameMembers(got, want) {
					t.Errorf("members of %s = %v, want %v", ref.ConversationID, got, want)
				}
			}
		})
	}
}

// TestKeptRoomsGoOnlyToTheSameIdentity pins that a room never changes seats: not
// through a shorthand of the name in the config, and not through a runtime session
// name that another seat uses too.
func TestKeptRoomsGoOnlyToTheSameIdentity(t *testing.T) {
	const bare, other = "runner", "other/tools.runner"
	for _, tc := range []struct {
		name       string
		ended      string
		configured string
		live       string
		kept       bool
	}{
		{"the config has a longer name for the shorthand", bare, seatIdentity, "", false},
		{"another seat runs under the same runtime name", seatIdentity, other, other, false},
		{"another seat runs under the same runtime name, the ended one is configured", seatIdentity, seatIdentity, other, true},
		{"a session without an identity runs under the same runtime name", seatIdentity, seatIdentity, "none", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			freezeTestClock(t)
			ctx := context.Background()
			store := beads.NewMemStore()
			fabric := NewServices(store)
			bound, grouped := testConversationRef(), testConversationRef()
			grouped.ConversationID = "room-group"
			ended := makeSeatSession(t, store, tc.ended)
			if _, err := fabric.Bindings.Bind(ctx, testControllerCaller(), BindInput{Conversation: bound, SessionID: ended, Now: testNow()}); err != nil {
				t.Fatal(err)
			}
			joinRoom(t, fabric, grouped, ended)
			failStart(t, store, ended)
			switch tc.live {
			case "":
			case "none":
				makeSessionBead(t, store, seatName)
			default:
				makeSeatSession(t, store, tc.live)
			}

			// Before the sweep, routing must not name the other session either.
			for _, ref := range []ConversationRef{bound, grouped} {
				result, err := HandleInboundNormalized(ctx, InboundDeps{Services: fabric}, defaultRouteTestMessage(ref))
				if err != nil {
					t.Fatal(err)
				}
				if result.TargetSessionID != ended {
					t.Errorf("line in %s goes to %q, want the ended %q", ref.ConversationID, result.TargetSessionID, ended)
				}
			}
			configured := map[string]bool{tc.configured: true}
			if _, err := ReapStaleBindings(ctx, store, configured, testNow()); err != nil {
				t.Fatalf("ReapStaleBindings: %v", err)
			}
			if _, err := ReapStaleParticipants(ctx, store, configured); err != nil {
				t.Fatalf("ReapStaleParticipants: %v", err)
			}
			var want []string
			if tc.kept {
				want = []string{ended}
			}
			for _, ref := range []ConversationRef{bound, grouped} {
				if got := membershipSessionIDs(t, fabric.Transcript, ref); !sameMembers(got, want) {
					t.Errorf("members of %s = %v, want %v", ref.ConversationID, got, want)
				}
			}
		})
	}
}

// TestKeptRoomsCloseOnceTheSessionRecordIsGone covers a kept room whose session
// record was deleted, or purged with the old closed sessions, before a next session
// came: it closes, and the default route takes the room without a group.
func TestKeptRoomsCloseOnceTheSessionRecordIsGone(t *testing.T) {
	freezeTestClock(t)
	ctx := context.Background()
	store := beads.NewMemStore()
	fabric := NewServices(store)
	bound, grouped := testConversationRef(), testConversationRef()
	grouped.ConversationID = "room-group"
	ended := makeSeatSession(t, store, seatIdentity)
	if _, err := fabric.Bindings.Bind(ctx, testControllerCaller(), BindInput{Conversation: bound, SessionID: ended, Now: testNow()}); err != nil {
		t.Fatal(err)
	}
	joinRoom(t, fabric, grouped, ended)
	failStart(t, store, ended)

	for _, gone := range []bool{false, true} {
		want := []string{ended}
		if gone {
			want = nil
			if err := store.Delete(ended); err != nil {
				t.Fatal(err)
			}
		}
		b, err := ReapStaleBindings(ctx, store, seatConfigured, testNow())
		if err != nil {
			t.Fatalf("ReapStaleBindings: %v", err)
		}
		p, err := ReapStaleParticipants(ctx, store, seatConfigured)
		if err != nil {
			t.Fatalf("ReapStaleParticipants: %v", err)
		}
		if cleared := b.Cleared == 1 && p.Cleared == 1; cleared != gone {
			t.Errorf("record gone = %v: stats %+v %+v", gone, b, p)
		}
		for _, ref := range []ConversationRef{bound, grouped} {
			if got := membershipSessionIDs(t, fabric.Transcript, ref); !sameMembers(got, want) {
				t.Errorf("record gone = %v: members of %s = %v, want %v", gone, ref.ConversationID, got, want)
			}
		}
	}
	result, err := HandleInboundNormalized(ctx, InboundDeps{
		Services:                    fabric,
		DefaultAgentForConversation: func(ConversationRef) string { return "myrig/frontdesk" },
	}, defaultRouteTestMessage(bound))
	if err != nil || result.TargetAgentName != "myrig/frontdesk" {
		t.Fatalf("line in the closed room = %+v, %v; want the default route", result, err)
	}
}

// TestRoomsFollowTheNameWhenTheSessionRecordIsGone covers a session that was deleted
// and started again between two sweeps: without a record to compare, the stable name
// alone finds the next session.
func TestRoomsFollowTheNameWhenTheSessionRecordIsGone(t *testing.T) {
	freezeTestClock(t)
	ctx := context.Background()
	store := beads.NewMemStore()
	fabric := NewServices(store)
	bound, grouped := testConversationRef(), testConversationRef()
	grouped.ConversationID = "room-group"
	ended := makeSeatSession(t, store, seatIdentity)
	if _, err := fabric.Bindings.Bind(ctx, testControllerCaller(), BindInput{Conversation: bound, SessionID: ended, Now: testNow()}); err != nil {
		t.Fatal(err)
	}
	joinRoom(t, fabric, grouped, ended)
	closeSession(t, store, ended)
	if err := store.Delete(ended); err != nil {
		t.Fatal(err)
	}
	next := makeSeatSession(t, store, seatIdentity)

	for _, ref := range []ConversationRef{bound, grouped} {
		result, err := HandleInboundNormalized(ctx, InboundDeps{Services: fabric}, defaultRouteTestMessage(ref))
		if err != nil || result.TargetSessionID != next {
			t.Errorf("line in %s = %+v, %v; want it for %s", ref.ConversationID, result, err, next)
		}
	}
	if b, err := ReapStaleBindings(ctx, store, seatConfigured, testNow()); err != nil || b.Reassigned != 1 {
		t.Errorf("ReapStaleBindings = %+v, %v; want the binding moved", b, err)
	}
	if p, err := ReapStaleParticipants(ctx, store, seatConfigured); err != nil || p.Reassigned != 1 {
		t.Errorf("ReapStaleParticipants = %+v, %v; want the participant moved", p, err)
	}
	for _, ref := range []ConversationRef{bound, grouped} {
		if got := membershipSessionIDs(t, fabric.Transcript, ref); !sameMembers(got, []string{next}) {
			t.Errorf("members of %s = %v, want [%s]", ref.ConversationID, got, next)
		}
	}
}

// TestReapersPassARoomWhoseNameSeveralEndedSessionsCarry covers a room bound and
// joined by session name whose session ended before a sweep put the id there. An
// ambiguous record must not stop the sweep for the rooms after it.
func TestReapersPassARoomWhoseNameSeveralEndedSessionsCarry(t *testing.T) {
	freezeTestClock(t)
	ctx := context.Background()
	store := beads.NewMemStore()
	fabric := NewServices(store)
	bound, grouped := testConversationRef(), testConversationRef()
	grouped.ConversationID = "room-group"
	closeSession(t, store, makeSeatSession(t, store, seatIdentity))
	live := makeSeatSession(t, store, seatIdentity)
	if _, err := fabric.Bindings.Bind(ctx, testControllerCaller(), BindInput{Conversation: bound, SessionID: seatName, Now: testNow()}); err != nil {
		t.Fatal(err)
	}
	joinRoom(t, fabric, grouped, seatName)
	closeSession(t, store, live)

	if b, err := ReapStaleBindings(ctx, store, seatConfigured, testNow()); err != nil || b.Cleared != 1 {
		t.Errorf("ReapStaleBindings = %+v, %v; want the binding cleared", b, err)
	}
	if p, err := ReapStaleParticipants(ctx, store, seatConfigured); err != nil || p.Cleared != 0 {
		t.Errorf("ReapStaleParticipants = %+v, %v; want the participant left alone", p, err)
	}
}
