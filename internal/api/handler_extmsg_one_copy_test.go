package api

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/extmsg"
	"github.com/gastownhall/gascity/internal/session"
)

// linesReceived counts the live pastes of text per session name.
func linesReceived(fs *fakeState, text string) map[string]int {
	got := map[string]int{}
	for _, call := range fs.sp.SnapshotCalls() {
		if call.Method == "Nudge" && strings.Contains(call.Message, text) {
			got[call.Name]++
		}
	}
	return got
}

func postLine(t *testing.T, fs *fakeState, srv *Server, ref extmsg.ConversationRef, id, text string) {
	t.Helper()
	rec := postExtMsg(t, fs, srv, "/extmsg/inbound", map[string]any{"message": map[string]any{
		"provider_message_id": id, "conversation": conversationBody(ref),
		"actor": map[string]any{"id": "user-1", "display_name": "User", "is_bot": false},
		"text":  text, "received_at": time.Now().UTC().Format(time.RFC3339),
	}})
	if rec.Code != http.StatusOK {
		t.Fatalf("inbound status = %d: %s", rec.Code, rec.Body.String())
	}
	srv.waitForBackground()
}

func joinRoomGroup(t *testing.T, services *extmsg.Services, ref extmsg.ConversationRef, sessionID string) {
	t.Helper()
	caller := extmsg.Caller{Kind: extmsg.CallerController, ID: "test"}
	group, err := services.Groups.EnsureGroup(context.Background(), caller, extmsg.EnsureGroupInput{
		RootConversation: ref, Mode: extmsg.GroupModeLauncher, DefaultHandle: "seat",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := services.Groups.UpsertParticipant(context.Background(), caller, extmsg.UpsertParticipantInput{
		GroupID: group.ID, Handle: "seat", SessionID: sessionID,
	}); err != nil {
		t.Fatal(err)
	}
}

func TestInboundRoomBoundByNameAndSessionIDSendsOneCopy(t *testing.T) {
	fs, srv, services, ref := newExtMsgAgentBindingFixture(t)
	id, err := srv.resolveSessionIDMaterializingNamed(fs.cityBeadStore, "myrig/worker")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := services.Bindings.Bind(t.Context(), extmsg.Caller{Kind: extmsg.CallerController, ID: "test"}, extmsg.BindInput{
		Conversation: ref, AgentName: "myrig/worker",
	}); err != nil {
		t.Fatal(err)
	}
	joinRoomGroup(t, services, ref, id)

	postLine(t, fs, srv, ref, "one-copy", "one line")
	b, err := fs.cityBeadStore.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	if got := linesReceived(fs, "one line"); len(got) != 1 || got[b.Metadata["session_name"]] != 1 {
		t.Fatalf("copies per session = %v, want one for %s", got, b.Metadata["session_name"])
	}
}

// TestInboundBetweenTwoSessionsOfANamedSeat covers the time after a failed start
// in which the rooms still name the ended session: the line goes to the seat's
// next session, once. A seat that left the config gets no successor, and neither
// does one whose old name is only a shorthand of a configured name.
func TestInboundBetweenTwoSessionsOfANamedSeat(t *testing.T) {
	for _, room := range []string{"binding", "group", "binding and group", "name and group"} {
		for _, seat := range []string{"configured", "removed", "replaced by a longer name"} {
			t.Run(seat+"/"+room, func(t *testing.T) {
				fs, srv, services, ref := newExtMsgAgentBindingFixture(t)
				failed, err := srv.resolveSessionIDMaterializingNamed(fs.cityBeadStore, "myrig/worker")
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(room, "binding") {
					if _, err := services.Bindings.Bind(t.Context(), extmsg.Caller{Kind: extmsg.CallerController, ID: "test"}, extmsg.BindInput{Conversation: ref, SessionID: failed}); err != nil {
						t.Fatal(err)
					}
				}
				if strings.Contains(room, "name") {
					if _, err := services.Bindings.Bind(t.Context(), extmsg.Caller{Kind: extmsg.CallerController, ID: "test"}, extmsg.BindInput{Conversation: ref, AgentName: "myrig/worker"}); err != nil {
						t.Fatal(err)
					}
				}
				if strings.Contains(room, "group") {
					joinRoomGroup(t, services, ref, failed)
				}
				old, err := fs.cityBeadStore.Get(failed)
				if err != nil {
					t.Fatal(err)
				}
				if err := fs.sp.Stop(old.Metadata["session_name"]); err != nil {
					t.Fatal(err)
				}
				// The rollback of a failed start also clears an explicit name.
				end := map[string]string{"state": string(session.StateFailedCreate), "session_name": ""}
				switch seat {
				case "removed":
					fs.cfg.NamedSessions = nil
				case "replaced by a longer name":
					end[session.NamedSessionIdentityMetadata] = "worker"
					imported := fs.cfg.Agents[0]
					imported.Dir, imported.BindingName = "", "tools"
					fs.cfg.Agents = append(fs.cfg.Agents, imported)
					fs.cfg.NamedSessions = []config.NamedSession{{BindingName: "tools", Template: imported.Name}}
				}
				if err := fs.cityBeadStore.SetMetadataBatch(failed, end); err != nil {
					t.Fatal(err)
				}
				if err := fs.cityBeadStore.Close(failed); err != nil {
					t.Fatal(err)
				}

				postLine(t, fs, srv, ref, "gap-line", "line in the gap")
				next, err := session.ResolveSessionID(fs.cityBeadStore, "myrig/worker")
				if seat != "configured" {
					if err == nil {
						t.Fatalf("a seat that is gone got a new session %s", next)
					}
					if got := linesReceived(fs, "line in the gap"); len(got) != 0 {
						t.Fatalf("copies per session = %v, want none", got)
					}
					return
				}
				if err != nil || next == failed {
					t.Fatalf("next session = %q, %v", next, err)
				}
				b, err := fs.cityBeadStore.Get(next)
				if err != nil {
					t.Fatal(err)
				}
				if got := linesReceived(fs, "line in the gap"); len(got) != 1 || got[b.Metadata["session_name"]] != 1 {
					t.Fatalf("copies per session = %v, want one for %s", got, b.Metadata["session_name"])
				}
			})
		}
	}
}
