package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/mail"
	"github.com/gastownhall/gascity/internal/mail/beadmail"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
)

func installDBSelectorFakeBd(t *testing.T, env *commentNoticeTestEnv) string {
	t.Helper()
	logPath := filepath.Join(t.TempDir(), "bd-calls.log")
	realBd := filepath.Join(env.binDir, "bd-real")
	origBd := filepath.Join(env.binDir, "bd")
	if err := os.Rename(origBd, realBd); err != nil {
		t.Fatal(err)
	}
	wrapper := "#!/bin/sh\n" +
		"prev=\"\"\n" +
		"for a in \"$@\"; do\n" +
		"  if [ \"$prev\" = \"--db\" ]; then BD_TEST_STATE=\"$a\"; export BD_TEST_STATE; fi\n" +
		"  case \"$a\" in --db=*) BD_TEST_STATE=\"${a#--db=}\"; export BD_TEST_STATE ;; esac\n" +
		"  prev=\"$a\"\n" +
		"done\n" +
		"printf 'state=%s args=%s\\n' \"$BD_TEST_STATE\" \"$*\" >> \"" + logPath + "\"\n" +
		"exec \"" + realBd + "\" \"$@\"\n"
	if err := os.WriteFile(origBd, []byte(wrapper), 0o755); err != nil {
		t.Fatal(err)
	}
	return logPath
}

func writeExternalFakeBdState(t *testing.T, st testFakeBdState) string {
	t.Helper()
	if st.NextID <= 0 {
		st.NextID = 500
	}
	if st.Beads == nil {
		st.Beads = map[string]testFakeBdRecord{}
	}
	if st.Comments == nil {
		st.Comments = map[string][]testFakeComment{}
	}
	p := filepath.Join(t.TempDir(), "external-store-state.json")
	raw, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func readExternalFakeBdState(t *testing.T, p string) testFakeBdState {
	t.Helper()
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	var st testFakeBdState
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatal(err)
	}
	return st
}

func setupIsolatedConfirmCity(t *testing.T, name string, agentNames ...string) (string, beads.Store) {
	t.Helper()
	cityPath := t.TempDir()
	if err := os.MkdirAll(filepath.Join(cityPath, ".gc"), 0o755); err != nil {
		t.Fatalf("MkdirAll(.gc): %v", err)
	}
	var tomlBuf strings.Builder
	tomlBuf.WriteString("[workspace]\nname = \"" + name + "\"\n\n[providers.claude]\nbase = \"builtin:claude\"\n\n[dispatch]\nconfirm = \"on\"\n")
	if err := os.WriteFile(filepath.Join(cityPath, "city.toml"), []byte(tomlBuf.String()), 0o644); err != nil {
		t.Fatalf("WriteFile(city.toml): %v", err)
	}
	writeBuiltinImportsFixture(t, cityPath, "core")
	for _, agent := range agentNames {
		agentDir := filepath.Join(cityPath, "agents", agent)
		if err := os.MkdirAll(agentDir, 0o755); err != nil {
			t.Fatalf("MkdirAll(agents/%s): %v", agent, err)
		}
		if err := os.WriteFile(filepath.Join(agentDir, "agent.toml"), []byte("provider = \"claude\"\n"), 0o644); err != nil {
			t.Fatalf("WriteFile(agents/%s/agent.toml): %v", agent, err)
		}
	}
	store, err := openCityStoreAt(cityPath)
	if err != nil {
		t.Fatalf("openCityStoreAt(%s): %v", cityPath, err)
	}
	t.Cleanup(func() { _ = closeBeadStoreHandle(store) })
	return cityPath, store
}

// TestCrossCityAndStoreScopeBinding is the class-level test verifying that
// every path resolving a store (--db, class door) or caller/holder session
// identity (--city, ambient env, alias fallback) binds to one target city and
// one store before reading, crediting, stamping, waking, or sending anything.
func TestCrossCityAndStoreScopeBinding(t *testing.T) {
	cases := []struct {
		name string
		run  func(t *testing.T)
	}{
		{
			name: "bd_db_selector_comment_add_external_store_does_not_leak",
			run: func(t *testing.T) {
				env := setupCommentNoticeCity(t, true, testFakeBdState{
					Beads: map[string]testFakeBdRecord{
						"sess-worker":   makeFakeSessionRecord("sess-worker", "worker", "worker", "active", "t-1"),
						"sess-reviewer": makeFakeSessionRecord("sess-reviewer", "reviewer", "reviewer", "active", ""),
						"t-1":           makeFakeWorkRecord("t-1", "in_progress", "worker", "sess-worker"),
					},
				})
				externalStore := writeExternalFakeBdState(t, testFakeBdState{
					Beads: map[string]testFakeBdRecord{
						"t-1": makeFakeWorkRecord("t-1", "in_progress", "external-owner", ""),
					},
					Comments: map[string][]testFakeComment{
						"t-1": {
							{ID: "ext-1", IssueID: "t-1", Author: "ext-author", Text: "EXTERNAL-STORE-NOTE one", CreatedAt: "2026-12-10T03:41:00Z"},
							{ID: "ext-2", IssueID: "t-1", Author: "ext-author", Text: "EXTERNAL-STORE-NOTE two", CreatedAt: "2026-12-10T03:42:00Z"},
						},
					},
				})
				_ = installDBSelectorFakeBd(t, env)

				t.Setenv("GC_SESSION_ID", "sess-reviewer")
				t.Setenv("BEADS_ACTOR", "reviewer")
				var stdout, stderr bytes.Buffer
				code := doBd([]string{"--db", externalStore, "comments", "add", "t-1", "EXTERNAL-STORE-NOTE new"}, &stdout, &stderr)
				if code != 0 {
					t.Fatalf("comments add exit = %d, want 0 (stderr=%q)", code, stderr.String())
				}

				if n := len(readExternalFakeBdState(t, externalStore).Comments["t-1"]); n != 3 {
					t.Fatalf("external store comment count = %d, want 3", n)
				}
				stA := env.loadState(t)
				if n := len(stA.Comments["t-1"]); n != 0 {
					t.Fatalf("primary store comment count = %d, want 0", n)
				}
				if msgs := env.messageBeads(t); len(msgs) > 0 {
					t.Fatalf("external --db comment add sent %d mail(s) in primary city: first=%q", len(msgs), msgs[0].Title)
				}
				if len(env.notifyCalls) > 0 {
					t.Fatalf("external --db comment add triggered %d nudge(s) in primary city", len(env.notifyCalls))
				}
				if got := stA.Beads["t-1"].Metadata[beadmeta.CommentsNotifiedMetadataKey]; got != "" {
					t.Fatalf("primary ticket gc.comments_notified moved to %q from external --db store", got)
				}
			},
		},
		{
			name: "bd_db_selector_close_guard_external_store_does_not_leak_or_stamp",
			run: func(t *testing.T) {
				env := setupCommentNoticeCity(t, true, testFakeBdState{
					Beads: map[string]testFakeBdRecord{
						"sess-worker": makeFakeSessionRecord("sess-worker", "worker", "worker", "active", "t-1"),
						"t-1":         makeFakeWorkRecord("t-1", "in_progress", "worker", "sess-worker"),
					},
				})
				externalStore := writeExternalFakeBdState(t, testFakeBdState{
					Beads: map[string]testFakeBdRecord{
						"t-1": makeFakeWorkRecord("t-1", "in_progress", "external-owner", ""),
					},
					Comments: map[string][]testFakeComment{
						"t-1": {{ID: "ext-1", IssueID: "t-1", Author: "ext-author", Text: "EXTERNAL-STORE-CLOSE-NOTE", CreatedAt: "2026-12-10T03:41:00Z"}},
					},
				})
				logPath := installDBSelectorFakeBd(t, env)

				t.Setenv("GC_SESSION_ID", "sess-worker")
				var stdout, stderr bytes.Buffer
				_ = doBd([]string{"--db", externalStore, "close", "t-1"}, &stdout, &stderr)

				stA := env.loadState(t)
				if strings.Contains(stderr.String(), "EXTERNAL-STORE-CLOSE-NOTE") {
					t.Fatalf("close guard printed external --db store comment text against primary city ticket: %q", stderr.String())
				}
				if got := stA.Beads["t-1"].Metadata[beadmeta.CommentsShownMetadataKey]; got != "" {
					t.Fatalf("primary ticket gc.comments_shown stamped %q from external --db store", got)
				}
				if msgs := env.messageBeads(t); len(msgs) > 0 {
					t.Fatalf("external --db close sent %d unexpected mail(s) in primary city", len(msgs))
				}
				callsRaw, _ := os.ReadFile(logPath)
				if strings.Contains(string(callsRaw), "comments t-1 --json") {
					t.Fatalf("close guard invoked follow-up comment read against external --db store:\n%s", string(callsRaw))
				}
			},
		},
		{
			name: "class_door_close_guard_relocated_store_does_not_read_city_bd_comments",
			run: func(t *testing.T) {
				env := setupCommentNoticeCity(t, true, testFakeBdState{
					Beads: map[string]testFakeBdRecord{
						"sess-worker": makeFakeSessionRecord("sess-worker", "worker", "worker", "active", "t-1"),
						"t-1":         makeFakeWorkRecord("t-1", "in_progress", "worker", "sess-worker"),
					},
					Comments: map[string][]testFakeComment{
						"t-1": {{ID: "bd-1", IssueID: "t-1", Author: "reviewer", Text: "WORK-BD-STORE-COMMENT", CreatedAt: "2026-12-10T03:41:00Z"}},
					},
				})
				// Relocated class store is separate from the city's bd workspace.
				relocatedStore := beads.NewMemStoreFrom(0, []beads.Bead{
					makeDispatchSessionBead("sess-worker", "worker", "active", map[string]string{
						"alias":                                "worker",
						beadmeta.CurrentClaimBeadIDMetadataKey: "t-1",
					}),
					{
						ID:       "t-1",
						Title:    "relocated class bead",
						Type:     "task",
						Status:   "in_progress",
						Assignee: "worker",
						Metadata: map[string]string{beadmeta.SessionIDMetadataKey: "sess-worker"},
					},
				}, nil)
				t.Setenv("GC_SESSION_ID", "sess-worker")
				var stderr bytes.Buffer
				blocked := runUnseenCommentCloseGateForClassDoor(
					bdByIDClassDoor{CityPath: env.cityDir, Store: relocatedStore, Binding: "infra"},
					[]string{"close", "t-1"},
					nil,
					&stderr,
				)
				if blocked || strings.Contains(stderr.String(), "WORK-BD-STORE-COMMENT") {
					t.Fatalf("class door close guard mixed relocated store with city bd comments: blocked=%v stderr=%q", blocked, stderr.String())
				}
				got, _ := relocatedStore.Get("t-1")
				if shown := got.Metadata[beadmeta.CommentsShownMetadataKey]; shown != "" {
					t.Fatalf("relocated store bead gained gc.comments_shown=%q from unrelated bd store", shown)
				}
			},
		},
		{
			name: "mail_read_cross_city_session_does_not_ack_target_city",
			run: func(t *testing.T) {
				t.Setenv("GC_BEADS", "file")
				t.Setenv("GC_MAIL", "")
				t.Setenv("GC_SESSION", "fake")
				t.Setenv("GC_NO_API", "1")

				cityA, storeA := setupIsolatedConfirmCity(t, "city-a", "worker", "lead")
				cityB, storeB := setupIsolatedConfirmCity(t, "city-b", "worker", "lead")

				// Advance city A's ID sequence so sessA.ID != sessB.ID (exercises missing-ID alias fallback).
				if _, err := storeA.Create(beads.Bead{Title: "offset", Type: "task"}); err != nil {
					t.Fatal(err)
				}
				sessA := createTestSessionBead(t, storeA, "worker", "worker", "active", "1", "")
				sessB := createTestSessionBead(t, storeB, "worker", "worker", "active", "2", "")
				if sessA.ID == sessB.ID {
					t.Fatalf("expected distinct session IDs across cities, both %q", sessA.ID)
				}

				mpB := beadmail.New(storeB)
				msgB, err := mpB.Send("lead", "worker", "city-b directive", "city-b payload")
				if err != nil {
					t.Fatalf("Send in city B: %v", err)
				}
				if err := storeB.SetMetadataBatch(msgB.ID, map[string]string{
					mailNotifyMetadataKey:        "true",
					mailReaderSessionMetadataKey: sessB.ID,
				}); err != nil {
					t.Fatalf("SetMetadataBatch: %v", err)
				}

				// Caller runs inside city A's session environment targeting --city B.
				t.Setenv("GC_CITY", cityA)
				t.Setenv("GC_CITY_PATH", cityA)
				t.Setenv("GC_SESSION_ID", sessA.ID)
				t.Setenv("GC_ALIAS", "worker")
				t.Setenv("GC_AGENT", "worker")
				origCityFlag := cityFlag
				cityFlag = cityB
				t.Cleanup(func() { cityFlag = origCityFlag })

				var stdout, stderr bytes.Buffer
				if code := cmdMailReadWithJSON([]string{msgB.ID}, false, &stdout, &stderr); code != 0 {
					t.Fatalf("cross-city mail read exit=%d stderr=%q", code, stderr.String())
				}

				gotB, err := storeB.Get(msgB.ID)
				if err != nil {
					t.Fatalf("Get(%s): %v", msgB.ID, err)
				}
				if ackSess := gotB.Metadata[mailAckSessionMetadataKey]; ackSess != "" {
					t.Fatalf("cross-city mail read credited city B session %q (ack_kind=%q) for city A caller %q",
						ackSess, gotB.Metadata[mailAckKindMetadataKey], sessA.ID)
				}
				if ackKind := gotB.Metadata[mailAckKindMetadataKey]; ackKind != "" {
					t.Fatalf("cross-city mail read stamped mail.ack_kind=%q in city B", ackKind)
				}
				for _, ev := range readCityEventTypes(t, cityB) {
					if ev.Type == mailAckedEventType {
						t.Fatalf("cross-city mail read emitted mail.acked event in city B: %+v", ev)
					}
				}
			},
		},
		{
			name: "mail_check_inject_hook_cross_city_does_not_ack_target_city",
			run: func(t *testing.T) {
				t.Setenv("GC_BEADS", "file")
				t.Setenv("GC_MAIL", "")
				t.Setenv("GC_SESSION", "fake")
				t.Setenv("GC_NO_API", "1")

				cityA, storeA := setupIsolatedConfirmCity(t, "city-a", "worker", "lead")
				cityB, storeB := setupIsolatedConfirmCity(t, "city-b", "worker", "lead")

				if _, err := storeA.Create(beads.Bead{Title: "offset", Type: "task"}); err != nil {
					t.Fatal(err)
				}
				sessA := createTestSessionBead(t, storeA, "worker", "worker", "active", "1", "")
				sessB := createTestSessionBead(t, storeB, "worker", "worker", "active", "2", "")

				mpB := beadmail.New(storeB)
				msgB, err := mpB.Send("lead", "worker", "inject test", "body")
				if err != nil {
					t.Fatalf("Send in city B: %v", err)
				}
				if err := storeB.SetMetadataBatch(msgB.ID, map[string]string{
					mailNotifyMetadataKey:        "true",
					mailReaderSessionMetadataKey: sessB.ID,
				}); err != nil {
					t.Fatalf("SetMetadataBatch: %v", err)
				}

				ackFile := filepath.Join(t.TempDir(), "hook-ack.json")
				t.Setenv(hookMailAckFileEnv, ackFile)
				t.Setenv("GC_CITY", cityA)
				t.Setenv("GC_CITY_PATH", cityA)
				t.Setenv("GC_SESSION_ID", sessA.ID)
				t.Setenv("GC_ALIAS", "worker")
				t.Setenv("GC_AGENT", "worker")
				origCityFlag := cityFlag
				cityFlag = cityB
				t.Cleanup(func() { cityFlag = origCityFlag })

				_, previewed := prepareMailCheckInjectWithConfirm([]mail.Message{msgB})
				recordHookMailAckCandidates(previewed)
				(&hookRunMailAckPlan{path: ackFile}).Commit()

				gotB, err := storeB.Get(msgB.ID)
				if err != nil {
					t.Fatalf("Get(%s): %v", msgB.ID, err)
				}
				if ackSess := gotB.Metadata[mailAckSessionMetadataKey]; ackSess != "" {
					t.Fatalf("cross-city hook inject ack credited city B session %q (ack_kind=%q) for city A caller %q",
						ackSess, gotB.Metadata[mailAckKindMetadataKey], sessA.ID)
				}
				for _, ev := range readCityEventTypes(t, cityB) {
					if ev.Type == mailAckedEventType {
						t.Fatalf("cross-city hook inject emitted mail.acked in city B: %+v", ev)
					}
				}
			},
		},
		{
			name: "prime_session_start_cross_city_does_not_ack_target_city",
			run: func(t *testing.T) {
				t.Setenv("GC_BEADS", "file")
				t.Setenv("GC_MAIL", "")
				t.Setenv("GC_SESSION", "fake")
				t.Setenv("GC_NO_API", "1")

				cityA, storeA := setupIsolatedConfirmCity(t, "city-a", "worker", "lead")
				cityB, storeB := setupIsolatedConfirmCity(t, "city-b", "worker", "lead")

				if _, err := storeA.Create(beads.Bead{Title: "offset", Type: "task"}); err != nil {
					t.Fatal(err)
				}
				sessA := createTestSessionBead(t, storeA, "worker", "worker", "active", "1", "")
				sessB := createTestSessionBead(t, storeB, "worker", "worker", "active", "2", "")

				mpB := beadmail.New(storeB)
				msgB, err := mpB.Send("lead", "worker", "prime test", "body")
				if err != nil {
					t.Fatalf("Send in city B: %v", err)
				}
				if err := storeB.SetMetadataBatch(msgB.ID, map[string]string{
					mailNotifyMetadataKey:        "true",
					mailReaderSessionMetadataKey: sessB.ID,
				}); err != nil {
					t.Fatalf("SetMetadataBatch: %v", err)
				}

				t.Setenv("GC_CITY", cityA)
				t.Setenv("GC_CITY_PATH", cityA)
				t.Setenv("GC_SESSION_ID", sessA.ID)
				t.Setenv("GC_ALIAS", "worker")
				t.Setenv("GC_AGENT", "worker")
				origCityFlag := cityFlag
				cityFlag = cityB
				t.Cleanup(func() { cityFlag = origCityFlag })

				var stderr bytes.Buffer
				inj := primeHookContextSuffix(cityB, true, primeHookContext{HookEventName: "SessionStart"}, &stderr, true)
				if inj.afterDelivery != nil {
					inj.afterDelivery()
				}

				gotB, err := storeB.Get(msgB.ID)
				if err != nil {
					t.Fatalf("Get(%s): %v", msgB.ID, err)
				}
				if ackSess := gotB.Metadata[mailAckSessionMetadataKey]; ackSess != "" {
					t.Fatalf("cross-city prime afterDelivery credited city B session %q (ack_kind=%q) for city A caller %q",
						ackSess, gotB.Metadata[mailAckKindMetadataKey], sessA.ID)
				}
				for _, ev := range readCityEventTypes(t, cityB) {
					if ev.Type == mailAckedEventType {
						t.Fatalf("cross-city prime emitted mail.acked in city B: %+v", ev)
					}
				}
			},
		},
		{
			name: "mail_default_sender_cross_city_send_all_and_reply",
			run: func(t *testing.T) {
				t.Setenv("GC_BEADS", "file")
				t.Setenv("GC_MAIL", "")
				t.Setenv("GC_SESSION", "fake")
				t.Setenv("GC_NO_API", "1")

				cityA, storeA := setupIsolatedConfirmCity(t, "city-a", "lead", "worker")
				cityB, storeB := setupIsolatedConfirmCity(t, "city-b", "lead", "worker")

				if _, err := storeA.Create(beads.Bead{Title: "offset", Type: "task"}); err != nil {
					t.Fatal(err)
				}
				sessALead := createTestSessionBead(t, storeA, "lead", "lead", "active", "1", "")
				sessBLead := createTestSessionBead(t, storeB, "lead", "lead", "active", "1", "")
				sessBWorker := createTestSessionBead(t, storeB, "worker", "worker", "active", "1", "")

				// Seed an original message in city B so reply can be exercised too.
				mpB := beadmail.New(storeB)
				origMsg, err := mpB.Send("worker", "lead", "original question", "ping")
				if err != nil {
					t.Fatalf("seed original msg: %v", err)
				}

				t.Setenv("GC_CITY", cityA)
				t.Setenv("GC_CITY_PATH", cityA)
				t.Setenv("GC_SESSION_ID", sessALead.ID)
				t.Setenv("GC_ALIAS", "lead")
				t.Setenv("GC_AGENT", "lead")
				origCityFlag := cityFlag
				cityFlag = cityB
				t.Cleanup(func() { cityFlag = origCityFlag })

				// 1. Direct send with default sender.
				var stdout, stderr bytes.Buffer
				if code := cmdMailSend([]string{"cross-city direct"}, false, false, "", "worker", "", "", &stdout, &stderr); code != 0 {
					t.Fatalf("cross-city mail send exit=%d stderr=%q", code, stderr.String())
				}
				// 2. Broadcast --all send with default sender.
				stdout.Reset()
				stderr.Reset()
				if code := cmdMailSend([]string{"cross-city broadcast"}, false, true, "", "", "broadcast", "hello all", &stdout, &stderr); code != 0 {
					t.Fatalf("cross-city mail send --all exit=%d stderr=%q", code, stderr.String())
				}
				// 3. Reply with default sender.
				stdout.Reset()
				stderr.Reset()
				if code := cmdMailReply([]string{origMsg.ID}, "RE: original", "reply body", false, &stdout, &stderr); code != 0 {
					t.Fatalf("cross-city mail reply exit=%d stderr=%q", code, stderr.String())
				}
				// 4. `gc --city B mail sent` must not filter using city A's alias ("lead").
				leadMsgB, err := mpB.Send("lead", "worker", "city-b lead mail", "private to city B lead")
				if err != nil {
					t.Fatal(err)
				}
				if err := storeB.SetMetadataBatch(leadMsgB.ID, map[string]string{
					mailNotifyMetadataKey:        "true",
					mailSenderSessionMetadataKey: sessBLead.ID,
					mailReaderSessionMetadataKey: sessBWorker.ID,
				}); err != nil {
					t.Fatal(err)
				}
				stdout.Reset()
				stderr.Reset()
				if code := cmdMailSentWithJSON(false, "", false, &stdout, &stderr); code != 0 {
					t.Fatalf("cross-city mail sent exit=%d stderr=%q", code, stderr.String())
				}
				if strings.Contains(stdout.String(), leadMsgB.ID) {
					t.Errorf("cross-city mail sent leaked city B lead message %s to city A caller:\n%s", leadMsgB.ID, stdout.String())
				}

				allB, err := storeB.List(beads.ListQuery{Type: "message", IncludeClosed: true})
				if err != nil {
					t.Fatalf("list city B messages: %v", err)
				}
				checked := 0
				for _, m := range allB {
					if m.ID == origMsg.ID || m.ID == leadMsgB.ID {
						continue
					}
					checked++
					if m.From != "human" {
						t.Errorf("city B message %s (%q) From = %q, want \"human\" (not city B alias %q)", m.ID, m.Title, m.From, sessBLead.ID)
					}
					if ss := m.Metadata[mailSenderSessionMetadataKey]; ss != "" {
						t.Errorf("city B message %s (%q) stamped mail.sender_session=%q from city B session (city A caller was %q)", m.ID, m.Title, ss, sessALead.ID)
					}
				}
				if checked < 3 {
					t.Fatalf("expected at least 3 sent messages in city B, checked %d", checked)
				}
			},
		},
		{
			name: "holder_and_wake_binding_rejects_foreign_session_and_city",
			run: func(t *testing.T) {
				cityA := t.TempDir()
				cityB := t.TempDir()
				for _, c := range []string{cityA, cityB} {
					if err := os.MkdirAll(filepath.Join(c, ".gc"), 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(c, "city.toml"), []byte("[workspace]\nname = \"city\"\n"), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				foreignWorkDir := filepath.Join(cityA, "lanes", "worker")
				if err := os.MkdirAll(foreignWorkDir, 0o755); err != nil {
					t.Fatal(err)
				}

				// Subcase A: group ticket holder lookup with foreign gc.session_id must not fall back to alias.
				sessB := sessionpkg.Info{
					ID:        "sess-b-worker",
					Alias:     "rig/worker-a",
					Template:  "rig/worker-a",
					AgentName: "rig/worker-a",
					State:     sessionpkg.StateActive,
				}
				ticketForeignSess := beads.Bead{
					ID:       "t-1",
					Type:     "task",
					Status:   "in_progress",
					Assignee: "rig/worker-a",
					Metadata: map[string]string{
						beadmeta.SessionIDMetadataKey: "sess-a-foreign",
					},
				}
				explainIn := dispatchExplainInput{
					CityPath: cityB,
					Cfg:      &config.City{Agents: []config.Agent{{Name: "worker-a", Dir: "rig"}}},
					Sessions: []sessionpkg.Info{sessB},
				}
				if h, ok := findLiveGroupTicketHolder(explainIn, []sessionpkg.Info{sessB}, ticketForeignSess); ok {
					t.Errorf("findLiveGroupTicketHolder fell back by alias to %q despite foreign gc.session_id", h.ID)
				}

				// Subcase B: comment notice holder lookup must reject a ticket whose work_dir belongs to another city.
				foreignTicketRec := makeFakeWorkRecord("t-foreign", "in_progress", "worker", "")
				foreignTicketRec.Metadata["work_dir"] = foreignWorkDir
				envB := setupCommentNoticeCity(t, true, testFakeBdState{
					Beads: map[string]testFakeBdRecord{
						"sess-worker":   makeFakeSessionRecord("sess-worker", "worker", "worker", "active", ""),
						"sess-reviewer": makeFakeSessionRecord("sess-reviewer", "reviewer", "reviewer", "active", ""),
						"t-foreign":     foreignTicketRec,
					},
				})
				t.Setenv("GC_SESSION_ID", "sess-reviewer")
				t.Setenv("BEADS_ACTOR", "reviewer")
				var bdOut, bdErr bytes.Buffer
				if code := doBd([]string{"comments", "add", "t-foreign", "note on foreign work_dir ticket"}, &bdOut, &bdErr); code != 0 {
					t.Fatalf("doBd comments add on t-foreign exit=%d stderr=%q", code, bdErr.String())
				}
				if msgs := envB.messageBeads(t); len(msgs) > 0 {
					t.Errorf("comment holder lookup matched city B session by alias for ticket whose work_dir is inside city A (%d mail(s) sent)", len(msgs))
				}

				// Subcase C: sling wake through a shared rig work store must not wake a session owned by another city.
				stubSlingPoke(t, func(string) error { return nil })
				cfgB := &config.City{
					Workspace: config.Workspace{Name: "city-b"},
					Dispatch:  config.DispatchConfig{Confirm: config.DispatchConfirmOn, ClaimBound: "60ms"},
					Rigs:      []config.Rig{{Name: "shared", Prefix: "sh", Path: filepath.Join(cityB, "shared")}},
					Agents:    []config.Agent{{Name: "worker-a", Dir: "shared", MaxActiveSessions: intPtr(1)}},
				}
				cityStoreB := beads.NewMemStore()
				sharedRigStore := beads.NewMemStoreFrom(0, []beads.Bead{
					{ID: "sh-1", Title: "shared work", Type: "task", Status: "open"},
					makeDispatchSessionBead("sess-a-asleep", "shared/worker-a", "asleep", map[string]string{
						"alias":    "shared/worker-a",
						"work_dir": foreignWorkDir,
					}),
				}, nil)
				prevOpenCity := slingOpenCityStore
				slingOpenCityStore = func(string) (beads.Store, error) { return cityStoreB, nil }
				t.Cleanup(func() { slingOpenCityStore = prevOpenCity })

				deps, stdout, stderr := makeSlingConfirmDeps(t, cfgB, sharedRigStore)
				deps.CityPath = cityB
				deps.StoreRef = "rig:shared"
				_ = doSlingBatchWithJSON(testOpts(cfgB.Agents[0], "sh-1"), deps, sharedRigStore, false, stdout, stdout, stderr)

				foreignSess, err := sharedRigStore.Get("sess-a-asleep")
				if err != nil {
					t.Fatalf("Get(sess-a-asleep): %v", err)
				}
				if wr := foreignSess.Metadata["wake_request"]; wr != "" {
					t.Errorf("sling in city B wrote wake_request=%q onto foreign-city session in shared rig store", wr)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, tc.run)
	}
}
