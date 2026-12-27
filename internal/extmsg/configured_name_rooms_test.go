package extmsg

import (
	"context"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/session"
)

const seatName = "gc-seat"

var seatConfigured = map[string]bool{seatName: true}

// failStart closes a session the way the controller does after a failed start.
func failStart(t *testing.T, store beads.Store, id string) {
	t.Helper()
	if err := store.SetMetadata(id, "state", string(session.StateFailedCreate)); err != nil {
		t.Fatalf("mark session %s failed: %v", id, err)
	}
	if err := store.Close(id); err != nil {
		t.Fatalf("close session %s: %v", id, err)
	}
}

// joinRoom makes sessionID a participant of the room's group.
func joinRoom(t *testing.T, fabric Services, ref ConversationRef, handle, sessionID string) ConversationGroupRecord {
	t.Helper()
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
	return group
}

func TestReapersKeepRoomsOfConfiguredNameUntilItsNextSession(t *testing.T) {
	freezeTestClock(t)
	ctx := context.Background()
	store := beads.NewMemStore()
	fabric := NewServices(store)
	bound, grouped := testConversationRef(), testConversationRef()
	grouped.ConversationID = "room-group"
	failed := makeSessionBead(t, store, seatName)
	if _, err := fabric.Bindings.Bind(ctx, testControllerCaller(), BindInput{Conversation: bound, SessionID: failed, Now: testNow()}); err != nil {
		t.Fatal(err)
	}
	joinRoom(t, fabric, grouped, "seat", failed)
	failStart(t, store, failed)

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

	next := makeSessionBead(t, store, seatName)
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
		{"other end, name removed", func(t *testing.T, store beads.Store, id string) {
			t.Helper()
			if err := store.Close(id); err != nil {
				t.Fatal(err)
			}
		}, nil, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			freezeTestClock(t)
			store := beads.NewMemStore()
			fabric := NewServices(store)
			first, second := testConversationRef(), testConversationRef()
			second.ConversationID = "room-2"
			id := makeSessionBead(t, store, seatName)
			joinRoom(t, fabric, first, "seat", id)
			joinRoom(t, fabric, second, "seat", id)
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

// TestDefaultRouteAndEmptyGroups pins which empty groups the default route may
// take. Adapters hold a room quiet with a group that has no participant, so only
// a room whose last participant's session ended is open to it.
func TestDefaultRouteAndEmptyGroups(t *testing.T) {
	ctx := context.Background()
	endSession := func(t *testing.T, store beads.Store, id string) {
		t.Helper()
		if err := CloseSessionBindings(ctx, store, id, testNow()); err != nil {
			t.Fatalf("CloseSessionBindings: %v", err)
		}
	}
	remove := func(t *testing.T, fabric Services, group ConversationGroupRecord, handle string) {
		t.Helper()
		if err := fabric.Groups.RemoveParticipant(ctx, Caller{Kind: CallerController, ID: "api"}, RemoveParticipantInput{GroupID: group.ID, Handle: handle}); err != nil {
			t.Fatalf("RemoveParticipant: %v", err)
		}
	}
	bind := func(t *testing.T, fabric Services, input BindInput) {
		t.Helper()
		input.Now = testNow()
		if _, err := fabric.Bindings.Bind(ctx, testControllerCaller(), input); err != nil {
			t.Fatalf("Bind: %v", err)
		}
	}
	unbind := func(t *testing.T, fabric Services, ref ConversationRef) {
		t.Helper()
		if _, err := fabric.Bindings.Unbind(ctx, Caller{Kind: CallerController, ID: "api"}, UnbindInput{Conversation: &ref, Now: testNow()}); err != nil {
			t.Fatalf("Unbind: %v", err)
		}
	}
	for _, tc := range []struct {
		name    string
		prepare func(*testing.T, beads.Store, Services, ConversationRef)
		routed  bool
	}{
		{"its only participant's session ended", func(t *testing.T, store beads.Store, fabric Services, ref ConversationRef) {
			joinRoom(t, fabric, ref, "seat", "sess-a")
			endSession(t, store, "sess-a")
		}, true},
		{"the sessions of both participants ended", func(t *testing.T, store beads.Store, fabric Services, ref ConversationRef) {
			joinRoom(t, fabric, ref, "seat", "sess-a")
			joinRoom(t, fabric, ref, "other", "sess-b")
			endSession(t, store, "sess-a")
			endSession(t, store, "sess-b")
		}, true},
		{"never had a participant", func(t *testing.T, _ beads.Store, fabric Services, ref ConversationRef) {
			if _, err := fabric.Groups.EnsureGroup(ctx, testControllerCaller(), EnsureGroupInput{RootConversation: ref, Mode: GroupModeLauncher}); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"a person removed the participant", func(t *testing.T, _ beads.Store, fabric Services, ref ConversationRef) {
			remove(t, fabric, joinRoom(t, fabric, ref, "seat", "sess-a"), "seat")
		}, false},
		{"one session ended, then a person removed the last participant", func(t *testing.T, store beads.Store, fabric Services, ref ConversationRef) {
			joinRoom(t, fabric, ref, "seat", "sess-a")
			group := joinRoom(t, fabric, ref, "other", "sess-b")
			endSession(t, store, "sess-a")
			remove(t, fabric, group, "other")
		}, false},
		{"the participant's session ended, then a person unbound the agent that was left", func(t *testing.T, store beads.Store, fabric Services, ref ConversationRef) {
			bind(t, fabric, BindInput{Conversation: ref, AgentName: "myrig/other"})
			joinRoom(t, fabric, ref, "seat", "sess-a")
			endSession(t, store, "sess-a")
			unbind(t, fabric, ref)
		}, false},
		{"the participant's session ended, then a person bound and unbound the room", func(t *testing.T, store beads.Store, fabric Services, ref ConversationRef) {
			joinRoom(t, fabric, ref, "seat", "sess-a")
			endSession(t, store, "sess-a")
			bind(t, fabric, BindInput{Conversation: ref, AgentName: "myrig/other"})
			unbind(t, fabric, ref)
		}, false},
		{"a person removed the participant whose session had ended", func(t *testing.T, store beads.Store, fabric Services, ref ConversationRef) {
			group := joinRoom(t, fabric, ref, "seat", "sess-a")
			endSession(t, store, "sess-a")
			remove(t, fabric, group, "seat")
		}, false},
		{"a person removed the participant, then the bound session ended", func(t *testing.T, store beads.Store, fabric Services, ref ConversationRef) {
			bind(t, fabric, BindInput{Conversation: ref, SessionID: "sess-b"})
			remove(t, fabric, joinRoom(t, fabric, ref, "seat", "sess-a"), "seat")
			endSession(t, store, "sess-b")
		}, false},
		{"held without a participant, then the session a person bound to it ended", func(t *testing.T, store beads.Store, fabric Services, ref ConversationRef) {
			if _, err := fabric.Groups.EnsureGroup(ctx, testControllerCaller(), EnsureGroupInput{RootConversation: ref, Mode: GroupModeLauncher}); err != nil {
				t.Fatal(err)
			}
			bind(t, fabric, BindInput{Conversation: ref, SessionID: "sess-b"})
			endSession(t, store, "sess-b")
		}, false},
		{"the participant's session ended, then the bound session ended", func(t *testing.T, store beads.Store, fabric Services, ref ConversationRef) {
			bind(t, fabric, BindInput{Conversation: ref, SessionID: "sess-b"})
			joinRoom(t, fabric, ref, "seat", "sess-a")
			endSession(t, store, "sess-a")
			endSession(t, store, "sess-b")
		}, true},
		{"the participant's session ended, then the reaper ended the binding of a closed session", func(t *testing.T, store beads.Store, fabric Services, ref ConversationRef) {
			id := makeSessionBead(t, store, "gc-gone")
			bind(t, fabric, BindInput{Conversation: ref, SessionID: id})
			joinRoom(t, fabric, ref, "seat", "sess-a")
			endSession(t, store, "sess-a")
			if err := store.Close(id); err != nil {
				t.Fatal(err)
			}
			if _, err := ReapStaleBindings(ctx, store, nil, testNow()); err != nil {
				t.Fatal(err)
			}
		}, true},
		{"the room was declared again after the session ended", func(t *testing.T, store beads.Store, fabric Services, ref ConversationRef) {
			joinRoom(t, fabric, ref, "seat", "sess-a")
			endSession(t, store, "sess-a")
			if _, err := fabric.Groups.EnsureGroup(ctx, testControllerCaller(), EnsureGroupInput{RootConversation: ref, Mode: GroupModeLauncher}); err != nil {
				t.Fatal(err)
			}
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			freezeTestClock(t)
			store := beads.NewMemStore()
			fabric := NewServices(store)
			ref := testConversationRef()
			tc.prepare(t, store, fabric, ref)
			result, err := HandleInboundNormalized(ctx, InboundDeps{
				Services:                    fabric,
				DefaultAgentForConversation: func(ConversationRef) string { return "myrig/frontdesk" },
			}, defaultRouteTestMessage(ref))
			if err != nil {
				t.Fatal(err)
			}
			if got := result.TargetAgentName == "myrig/frontdesk"; got != tc.routed || result.routed() != tc.routed {
				t.Fatalf("default-routed = %v (agent %q, session %q), want %v", got, result.TargetAgentName, result.TargetSessionID, tc.routed)
			}
		})
	}
}

func TestDefaultRouteTakesARoomBackOnlyOnce(t *testing.T) {
	freezeTestClock(t)
	ctx := context.Background()
	store := beads.NewMemStore()
	fabric := NewServices(store)
	ref := testConversationRef()
	joinRoom(t, fabric, ref, "seat", "sess-a")
	if err := CloseSessionBindings(ctx, store, "sess-a", testNow()); err != nil {
		t.Fatal(err)
	}
	deps := InboundDeps{
		Services:                    fabric,
		DefaultAgentForConversation: func(ConversationRef) string { return "myrig/frontdesk" },
	}
	first, err := HandleInboundNormalized(ctx, deps, defaultRouteTestMessage(ref))
	if err != nil || first.TargetAgentName != "myrig/frontdesk" {
		t.Fatalf("first line = %+v, %v; want the default route", first, err)
	}
	if _, err := fabric.Bindings.Unbind(ctx, testControllerCaller(), UnbindInput{Conversation: &ref, Now: testNow().Add(time.Second)}); err != nil {
		t.Fatal(err)
	}
	second, err := HandleInboundNormalized(ctx, deps, defaultRouteTestMessage(ref))
	if err != nil || second.routed() {
		t.Fatalf("line after a person unbound the room = %+v, %v; want it unrouted", second, err)
	}
}
