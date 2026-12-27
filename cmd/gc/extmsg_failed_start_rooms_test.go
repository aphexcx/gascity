package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/api"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/extmsg"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/nudgequeue"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/session"
)

var testRoomCaller = extmsg.Caller{Kind: extmsg.CallerController, ID: "test"}

// failedStartRoomsFixture is a city with one configured named session, its real
// API server and controller state, and a fake runtime.
type failedStartRoomsFixture struct {
	*controllerMessageWakeFixture
	rooms extmsg.Services
}

func newFailedStartRoomsFixture(t *testing.T) *failedStartRoomsFixture {
	t.Helper()
	t.Setenv("GC_BEADS", "file")
	f := &controllerMessageWakeFixture{cityPath: t.TempDir(), store: beads.NewMemStore(), sp: runtime.NewFake()}
	path := filepath.Join(f.cityPath, "city.toml")
	if err := os.WriteFile(path, []byte(`[workspace]
name = "wake-city"
[session]
provider = "fake"
[providers.catalog-provider]
command = "echo"
prompt_mode = "none"
[[agent]]
name = "runner"
provider = "catalog-provider"
[[named_session]]
template = "runner"
mode = "on_demand"
`), 0o644); err != nil {
		t.Fatal(err)
	}
	var err error
	f.cfg, _, err = config.LoadWithIncludes(fsys.OSFS{}, path)
	if err != nil {
		t.Fatal(err)
	}
	f.events = &providerMessageResultEvents{Fake: events.NewFake(), done: make(chan events.Event, 4)}
	cs := newControllerState(t.Context(), f.cfg, f.sp, f.events, "wake-city", f.cityPath)
	rooms := extmsg.NewServices(f.store)
	cs.cityBeadStore, cs.extmsgSvc, cs.pokeCh = f.store, &rooms, make(chan struct{}, 4)
	f.server = api.New(cs)
	return &failedStartRoomsFixture{controllerMessageWakeFixture: f, rooms: rooms}
}

// seat returns the open session of the configured name.
func (f *failedStartRoomsFixture) seat(t *testing.T) session.Info {
	t.Helper()
	infos, err := loadOpenSessionInfos(f.store)
	if err != nil {
		t.Fatal(err)
	}
	if len(infos) != 1 || !isNamedSessionInfo(infos[0]) {
		t.Fatalf("open sessions = %+v, want the one named session", infos)
	}
	return infos[0]
}

func (f *failedStartRoomsFixture) reapRooms(t *testing.T, cfg *config.City) {
	t.Helper()
	var stderr strings.Builder
	configured := configuredNamedIdentities(cfg)
	reapStaleExtmsgBindings(t.Context(), beads.SessionStore{Store: f.store}, configured, time.Now(), &stderr)
	reapStaleExtmsgParticipants(t.Context(), beads.SessionStore{Store: f.store}, configured, &stderr)
	if strings.Contains(stderr.String(), "reaping stale") {
		t.Fatalf("reapers failed: %s", stderr.String())
	}
}

func (f *failedStartRoomsFixture) line(t *testing.T, ref extmsg.ConversationRef, id, text string) {
	t.Helper()
	body := fmt.Sprintf(`{"message":{"provider_message_id":%q,"conversation":{"scope_id":%q,"provider":%q,"account_id":%q,"conversation_id":%q,"kind":%q},"actor":{"id":"user-1","display_name":"User","is_bot":false},"text":%q,"received_at":%q}}`,
		id, ref.ScopeID, ref.Provider, ref.AccountID, ref.ConversationID, ref.Kind, text, time.Now().UTC().Format(time.RFC3339))
	req := httptest.NewRequest(http.MethodPost, "/v0/city/wake-city/extmsg/inbound", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-GC-Request", "true")
	rec := httptest.NewRecorder()
	f.server.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("inbound = %d %s", rec.Code, rec.Body.String())
	}
}

// copies counts every copy of text gc handed on: pasted live or put in the queue.
func (f *failedStartRoomsFixture) copies(t *testing.T, text string) int {
	t.Helper()
	n := 0
	for _, call := range f.sp.SnapshotCalls() {
		if call.Method == "Nudge" && strings.Contains(call.Message, text) {
			n++
		}
	}
	queue, err := nudgequeue.LoadState(f.cityPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range append(queue.Pending, queue.InFlight...) {
		if strings.Contains(item.Message, text) {
			n++
		}
	}
	return n
}

func testRoom(id string) extmsg.ConversationRef {
	return extmsg.ConversationRef{ScopeID: "city", Provider: "slack", AccountID: "acct", ConversationID: id, Kind: extmsg.ConversationRoom}
}

func bindRoom(t *testing.T, rooms extmsg.Services, ref extmsg.ConversationRef, sessionID string) {
	t.Helper()
	if _, err := rooms.Bindings.Bind(t.Context(), testRoomCaller, extmsg.BindInput{Conversation: ref, SessionID: sessionID, Now: time.Now()}); err != nil {
		t.Fatal(err)
	}
}

func joinRoom(t *testing.T, rooms extmsg.Services, ref extmsg.ConversationRef, sessionID string) {
	t.Helper()
	group, err := rooms.Groups.EnsureGroup(t.Context(), testRoomCaller, extmsg.EnsureGroupInput{RootConversation: ref, Mode: extmsg.GroupModeLauncher, DefaultHandle: "seat"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rooms.Groups.UpsertParticipant(t.Context(), testRoomCaller, extmsg.UpsertParticipantInput{GroupID: group.ID, Handle: "seat", SessionID: sessionID}); err != nil {
		t.Fatal(err)
	}
}

func roomMembers(t *testing.T, rooms extmsg.Services, ref extmsg.ConversationRef) []string {
	t.Helper()
	members, err := rooms.Transcript.ListMemberships(t.Context(), testRoomCaller, ref)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, m := range members {
		ids = append(ids, m.SessionID)
	}
	return ids
}

// failedStartCloses are the controller's two ways to close a session whose start
// failed.
var failedStartCloses = map[string]func(*testing.T, beads.Store, session.Info){
	"rollback": func(t *testing.T, store beads.Store, info session.Info) {
		t.Helper()
		if rollbackPendingCreate(info, sessionFrontDoor(store), time.Now().UTC(), io.Discard) == nil {
			t.Fatal("the failed start was not rolled back")
		}
	},
	"close": func(t *testing.T, store beads.Store, info session.Info) {
		t.Helper()
		if !closeFailedCreateBead(sessionFrontDoor(store), info.ID, time.Now().UTC(), io.Discard) {
			t.Fatal("the failed start was not closed")
		}
	},
}

// TestRoomsOfNamedSessionOutliveFailedStart gives the seat 15 rooms, 12 of them
// bound to its session and 14 joined by it.
func TestRoomsOfNamedSessionOutliveFailedStart(t *testing.T) {
	for how, fail := range failedStartCloses {
		for _, when := range []string{"after the next start", "between the two sessions"} {
			t.Run(how+"/"+when, func(t *testing.T) {
				f := newFailedStartRoomsFixture(t)
				f.post(t, "/session/runner/submit", `{"message":"setup"}`, events.RequestResultSessionSubmit)
				first := f.seat(t)
				unbound := testRoom("unbound")
				copies := map[extmsg.ConversationRef]int{unbound: 0}
				for i := range 15 {
					room := testRoom(fmt.Sprintf("seat-%02d", i))
					copies[room] = 1
					if i < 12 {
						bindRoom(t, f.rooms, room, first.ID)
					}
					if i > 0 {
						joinRoom(t, f.rooms, room, first.ID)
					}
				}
				bindRoom(t, f.rooms, unbound, first.ID)
				if _, err := f.rooms.Bindings.Unbind(t.Context(), extmsg.Caller{Kind: extmsg.CallerController, ID: "api"}, extmsg.UnbindInput{Conversation: &unbound, Now: time.Now()}); err != nil {
					t.Fatal(err)
				}

				fail(t, f.store, first)
				for range 3 {
					f.reapRooms(t, f.cfg)
				}
				send := func() {
					for room := range copies {
						f.line(t, room, "line-"+room.ConversationID, "line for the "+room.ConversationID+" room")
					}
				}
				if when == "between the two sessions" {
					send()
				}
				f.post(t, "/session/runner/submit", `{"message":"wake"}`, events.RequestResultSessionSubmit)
				f.reconcile(t)
				next := f.seat(t)
				if next.ID == first.ID || !f.sp.IsRunning(next.SessionName) {
					t.Fatalf("no new running session after the failed start: %+v", next)
				}
				f.reapRooms(t, f.cfg)
				if when == "after the next start" {
					send()
				}

				for ref, want := range copies {
					if got := f.copies(t, "line for the "+ref.ConversationID+" room"); got != want {
						t.Errorf("%s room: %d copies handed on, want %d", ref.ConversationID, got, want)
					}
					if got := roomMembers(t, f.rooms, ref); len(got) != want || want == 1 && got[0] != next.ID {
						t.Errorf("%s room members = %v, want %d of %s", ref.ConversationID, got, want, next.ID)
					}
				}
			})
		}
	}
}

// TestRoomsOfFailedStartCloseWithoutAConfiguredName covers the sessions whose rooms
// no later session takes over.
func TestRoomsOfFailedStartCloseWithoutAConfiguredName(t *testing.T) {
	for how, fail := range failedStartCloses {
		t.Run(how+"/pool worker", func(t *testing.T) {
			store := beads.NewMemStore()
			rooms := extmsg.NewServices(store)
			b, err := store.Create(beads.Bead{Title: "worker", Type: sessionBeadType, Labels: []string{sessionBeadLabel}, Metadata: map[string]string{
				"session_name": "worker-1", "state": "creating", "pending_create_claim": "true",
			}})
			if err != nil {
				t.Fatal(err)
			}
			bound, grouped := testRoom("bound"), testRoom("grouped")
			bindRoom(t, rooms, bound, b.ID)
			joinRoom(t, rooms, grouped, b.ID)
			fail(t, store, sessionInfoFromBead(b))
			for _, ref := range []extmsg.ConversationRef{bound, grouped} {
				if got := roomMembers(t, rooms, ref); len(got) != 0 {
					t.Errorf("%s room members = %v, want none right after the close", ref.ConversationID, got)
				}
			}
		})
		for _, why := range []string{"name removed from the config", "record deleted"} {
			t.Run(how+"/"+why, func(t *testing.T) {
				f := newFailedStartRoomsFixture(t)
				f.post(t, "/session/runner/submit", `{"message":"setup"}`, events.RequestResultSessionSubmit)
				seat := f.seat(t)
				bound, grouped := testRoom("bound"), testRoom("grouped")
				bindRoom(t, f.rooms, bound, seat.ID)
				joinRoom(t, f.rooms, grouped, seat.ID)
				fail(t, f.store, seat)
				f.reapRooms(t, f.cfg)
				for _, ref := range []extmsg.ConversationRef{bound, grouped} {
					if got := roomMembers(t, f.rooms, ref); len(got) != 1 {
						t.Fatalf("%s room members = %v, want the seat's while its name is configured", ref.ConversationID, got)
					}
				}
				cfg := f.cfg
				if why == "record deleted" {
					if err := f.store.Delete(seat.ID); err != nil {
						t.Fatal(err)
					}
				} else {
					cfg = &config.City{}
				}
				f.reapRooms(t, cfg)
				for _, ref := range []extmsg.ConversationRef{bound, grouped} {
					if got := roomMembers(t, f.rooms, ref); len(got) != 0 {
						t.Errorf("%s room members = %v, want none: %s", ref.ConversationID, got, why)
					}
				}
			})
		}
	}
}
