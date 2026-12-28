package main

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/session"
)

// sessionNudgeExpectedReads is every store read one gc session nudge may make
// against a running target, on every delivery road (gf-zqxj): the exact-id
// probe of the identifier, which finds the bead outright when the identifier
// is a session id and keeps an exact id ahead of any configured name spelled
// the same, and, for a configured named target, the one Get of the bead its
// live runtime names. Nothing is listed or scanned. On a bd-backed box every
// store read is a bd process of one to four seconds, and the call used to make
// 13 to 16 of them before it touched the pane.
func sessionNudgeExpectedReads(identifier, sessionID string) []string {
	if identifier == sessionID {
		return []string{"Get(" + sessionID + ")"}
	}
	return []string{"Get(" + identifier + ")", "Get(" + sessionID + ")"}
}

// nudgeReadCountingStore records every read made through it. Writes pass
// through uncounted: the budget is about look-ups, and the write paths (the
// managed wake's compare-and-set, the queue's shadow bead) keep their own
// fresh reads by design.
type nudgeReadCountingStore struct {
	beads.Store
	mu    sync.Mutex
	reads []string
}

func (s *nudgeReadCountingStore) record(format string, args ...any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reads = append(s.reads, fmt.Sprintf(format, args...))
}

func (s *nudgeReadCountingStore) snapshot() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.reads...)
}

func (s *nudgeReadCountingStore) Get(id string) (beads.Bead, error) {
	s.record("Get(%s)", id)
	return s.Store.Get(id)
}

func (s *nudgeReadCountingStore) List(q beads.ListQuery) ([]beads.Bead, error) {
	s.record("List(ids=%v label=%q type=%q metadata=%v status=%q)", q.IDs, q.Label, q.Type, q.Metadata, q.Status)
	return s.Store.List(q)
}

func (s *nudgeReadCountingStore) ListOpen(status ...string) ([]beads.Bead, error) {
	s.record("ListOpen(%v)", status)
	return s.Store.ListOpen(status...)
}

func (s *nudgeReadCountingStore) Ready(q ...beads.ReadyQuery) ([]beads.Bead, error) {
	s.record("Ready()")
	return s.Store.Ready(q...)
}

func (s *nudgeReadCountingStore) Children(parentID string, opts ...beads.QueryOpt) ([]beads.Bead, error) {
	s.record("Children(%s)", parentID)
	return s.Store.Children(parentID, opts...)
}

func (s *nudgeReadCountingStore) ListByLabel(label string, limit int, opts ...beads.QueryOpt) ([]beads.Bead, error) {
	s.record("ListByLabel(%s)", label)
	return s.Store.ListByLabel(label, limit, opts...)
}

func (s *nudgeReadCountingStore) ListByAssignee(assignee, status string, limit int) ([]beads.Bead, error) {
	s.record("ListByAssignee(%s)", assignee)
	return s.Store.ListByAssignee(assignee, status, limit)
}

func (s *nudgeReadCountingStore) ListByMetadata(filters map[string]string, limit int, opts ...beads.QueryOpt) ([]beads.Bead, error) {
	s.record("ListByMetadata(%v)", filters)
	return s.Store.ListByMetadata(filters, limit, opts...)
}

func (s *nudgeReadCountingStore) GetLocalString(id, key string) (string, error) {
	s.record("GetLocalString(%s,%s)", id, key)
	return s.Store.GetLocalString(id, key)
}

// runningNamedNudgeSession is a city whose configured named session "mayor"
// has a session bead and a live runtime that carries the bead's id, the way a
// box's tmux session carries GC_SESSION_ID.
type runningNamedNudgeSession struct {
	cityDir     string
	cfg         *config.City
	store       beads.Store
	sp          *runtime.Fake
	sessionID   string
	sessionName string
	identity    string
}

func setupRunningNamedNudgeSession(t *testing.T, provider string, managed bool) runningNamedNudgeSession {
	t.Helper()
	t.Setenv("GC_BEADS", "file")
	t.Setenv("GC_SESSION", "fake")
	cityDir := t.TempDir()
	writeNamedSessionCityTOML(t, cityDir)
	if provider != "" {
		writeCatalogFile(t, cityDir, "agents/mayor/agent.toml", fmt.Sprintf("provider = %q\nstart_command = \"echo\"\n", provider))
	}
	t.Setenv("GC_CITY", cityDir)

	prevManaged := nudgeCityUsesManagedReconciler
	nudgeCityUsesManagedReconciler = func(string) bool { return managed }
	t.Cleanup(func() { nudgeCityUsesManagedReconciler = prevManaged })
	prevPoke := nudgePokeController
	nudgePokeController = func(string) error { return nil }
	t.Cleanup(func() { nudgePokeController = prevPoke })

	cfg, err := loadCityConfig(cityDir)
	if err != nil {
		t.Fatalf("loadCityConfig: %v", err)
	}
	store, err := openCityStoreAt(cityDir)
	if err != nil {
		t.Fatalf("openCityStoreAt: %v", err)
	}
	sp := runtime.NewFake()
	target, err := resolveNudgeTargetInCity(cityDir, cfg, store, "mayor", sp)
	if err != nil {
		t.Fatalf("materializing the named session: %v", err)
	}
	if !sp.IsRunning(target.sessionName) {
		if err := sp.Start(context.Background(), target.sessionName, runtime.Config{}); err != nil {
			t.Fatalf("Start(%s): %v", target.sessionName, err)
		}
	}
	if err := sp.SetMeta(target.sessionName, "GC_SESSION_ID", target.sessionID); err != nil {
		t.Fatalf("SetMeta(GC_SESSION_ID): %v", err)
	}
	b, err := store.Get(target.sessionID)
	if err != nil {
		t.Fatalf("Get(%s): %v", target.sessionID, err)
	}
	identity := session.NamedSessionIdentity(b)
	if identity == "" || !session.IsNamedSessionBead(b) {
		t.Fatalf("materialized bead %s is not a configured named session: %+v", b.ID, b.Metadata)
	}
	sp.Calls = nil
	return runningNamedNudgeSession{
		cityDir:     cityDir,
		cfg:         cfg,
		store:       store,
		sp:          sp,
		sessionID:   target.sessionID,
		sessionName: target.sessionName,
		identity:    identity,
	}
}

// nudge runs one gc session nudge's resolve and delivery against store, with
// the fake runtime as both of runSessionNudge's providers.
func (r runningNamedNudgeSession) nudge(t *testing.T, store beads.Store, identifier string, mode nudgeDeliveryMode) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	target, err := resolveSessionNudgeTarget(r.cityDir, r.cfg, cliSessionStore(store, r.cfg, r.cityDir), identifier, r.sp)
	if err != nil {
		return 1, "", "gc session nudge: " + err.Error()
	}
	code := deliverSessionNudgeWithWorker(target, store, r.sp, "hello from the watcher", mode, false, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func fakeCallMethods(sp *runtime.Fake) []string {
	methods := make([]string, 0, len(sp.Calls))
	for _, call := range sp.Calls {
		methods = append(methods, call.Method)
	}
	return methods
}

func fakeTypedInto(sp *runtime.Fake) bool {
	for _, call := range sp.Calls {
		switch call.Method {
		case "Nudge", "NudgeNow", "SendKeys":
			return true
		}
	}
	return false
}

func assertSessionNudgeReadsOnlyTheSessionBead(t *testing.T, counting *nudgeReadCountingStore, identifier, sessionID string) {
	t.Helper()
	reads := counting.snapshot()
	want := sessionNudgeExpectedReads(identifier, sessionID)
	if strings.Join(reads, "\n") != strings.Join(want, "\n") {
		t.Fatalf("one gc session nudge to %q made %d store reads, want exactly %d (each is a bd process on a box):\n  got:  %s\n  want: %s",
			identifier, len(reads), len(want), strings.Join(reads, "\n        "), strings.Join(want, "\n        "))
	}
}

func TestSessionNudgeReadsSessionBeadOnce(t *testing.T) {
	cases := []struct {
		name     string
		provider string
		byID     bool
		mode     nudgeDeliveryMode
		want     string
	}{
		{name: "alias/immediate", mode: nudgeDeliveryImmediate, want: "Nudged mayor"},
		{name: "alias/wait-idle-queued", mode: nudgeDeliveryWaitIdle, want: "Queued nudge for mayor"},
		{name: "alias/wait-idle-claude", provider: "claude", mode: nudgeDeliveryWaitIdle},
		{name: "alias/queue", mode: nudgeDeliveryQueue, want: "Queued nudge for mayor"},
		{name: "id/immediate", byID: true, mode: nudgeDeliveryImmediate, want: "Nudged mayor"},
		{name: "id/wait-idle-queued", byID: true, mode: nudgeDeliveryWaitIdle, want: "Queued nudge for mayor"},
		{name: "id/wait-idle-claude", provider: "claude", byID: true, mode: nudgeDeliveryWaitIdle},
		{name: "id/queue", byID: true, mode: nudgeDeliveryQueue, want: "Queued nudge for mayor"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := setupRunningNamedNudgeSession(t, tc.provider, true)
			identifier := "mayor"
			if tc.byID {
				identifier = r.sessionID
			}
			counting := &nudgeReadCountingStore{Store: r.store}
			code, stdout, stderr := r.nudge(t, counting, identifier, tc.mode)
			if code != 0 {
				t.Fatalf("gc session nudge %s = %d, want 0; stdout=%q stderr=%q", identifier, code, stdout, stderr)
			}
			if tc.want != "" && !strings.Contains(stdout, tc.want) {
				t.Fatalf("stdout = %q, want %q", stdout, tc.want)
			}
			assertSessionNudgeReadsOnlyTheSessionBead(t, counting, identifier, r.sessionID)
		})
	}
}

// The command itself opens the city store once and builds its session
// providers from the config and the resolved session record: it never lists
// every session to route the provider (the listing that costs a
// bd list --label=gc:session --limit 0 and a wisp scan on a box).
func TestRunSessionNudgeOpensTheStoreOnceAndListsNoSessions(t *testing.T) {
	for _, byID := range []bool{false, true} {
		name := "alias"
		if byID {
			name = "id"
		}
		t.Run(name, func(t *testing.T) {
			r := setupRunningNamedNudgeSession(t, "", true)
			identifier := "mayor"
			if byID {
				identifier = r.sessionID
			}
			counting := &nudgeReadCountingStore{}
			opens := 0
			prevOpen := openNudgeWorkStore
			openNudgeWorkStore = func(storePath, cityPath string) (beads.Store, error) {
				opens++
				store, err := prevOpen(storePath, cityPath)
				if err != nil {
					return nil, err
				}
				counting.Store = store
				return counting, nil
			}
			t.Cleanup(func() { openNudgeWorkStore = prevOpen })
			prevBuild := buildSessionProviderByName
			buildSessionProviderByName = func(*config.City, string, config.SessionConfig, string, string) (runtime.Provider, error) {
				return r.sp, nil
			}
			t.Cleanup(func() { buildSessionProviderByName = prevBuild })
			prevSnapshot := openSessionProviderStore
			openSessionProviderStore = func(string) (beads.Store, error) {
				t.Errorf("gc session nudge opened a store to list every session for its provider")
				return nil, fmt.Errorf("no session listing in gc session nudge")
			}
			t.Cleanup(func() { openSessionProviderStore = prevSnapshot })

			var stdout, stderr bytes.Buffer
			code := runSessionNudge(identifier, "hello from the watcher", nudgeDeliveryImmediate, false, "", "", "", &stdout, &stderr)
			if code != 0 || !strings.Contains(stdout.String(), "Nudged mayor") {
				t.Fatalf("runSessionNudge(%s) = %d; stdout=%q stderr=%q", identifier, code, stdout.String(), stderr.String())
			}
			if opens != 1 {
				t.Fatalf("store opens = %d, want 1", opens)
			}
			assertSessionNudgeReadsOnlyTheSessionBead(t, counting, identifier, r.sessionID)
		})
	}
}

// A pane waiting on a permission prompt is the mid-prompt case: the immediate
// nudge is refused without typing and the wait-idle nudge is queued behind the
// prompt, both after the same reads as a delivered nudge.
func TestSessionNudgePendingPromptReadsSessionBeadOnce(t *testing.T) {
	for _, mode := range []nudgeDeliveryMode{nudgeDeliveryImmediate, nudgeDeliveryWaitIdle} {
		t.Run(string(mode), func(t *testing.T) {
			r := setupRunningNamedNudgeSession(t, "", true)
			r.sp.SetPendingInteraction(r.sessionName, &runtime.PendingInteraction{
				RequestID: "req-1",
				Kind:      "approval",
				Prompt:    "Allow the tool call?",
			})
			counting := &nudgeReadCountingStore{Store: r.store}
			code, stdout, stderr := r.nudge(t, counting, "mayor", mode)
			if fakeTypedInto(r.sp) {
				t.Fatalf("typed into a pane waiting on a permission prompt; runtime calls: %v", fakeCallMethods(r.sp))
			}
			switch mode {
			case nudgeDeliveryImmediate:
				if code != 1 || !strings.Contains(stderr, "permission prompt") {
					t.Fatalf("immediate nudge = %d, want 1 with a permission-prompt refusal; stdout=%q stderr=%q", code, stdout, stderr)
				}
			case nudgeDeliveryWaitIdle:
				if code != 0 || !strings.Contains(stdout, "Queued nudge for mayor") {
					t.Fatalf("wait-idle nudge = %d, want 0 and queued; stdout=%q stderr=%q", code, stdout, stderr)
				}
			}
			assertSessionNudgeReadsOnlyTheSessionBead(t, counting, "mayor", r.sessionID)
		})
	}
}

// The generation fence decides on the live runtime as it is at delivery, not
// as it was when the target was resolved: a runtime that changed generation
// after the one session read is still never typed into.
func TestSessionNudgeGenerationFenceReadsLiveRuntimeAfterResolve(t *testing.T) {
	t.Run("managed city queues and wakes", func(t *testing.T) {
		r := setupRunningNamedNudgeSession(t, "", true)
		sessStore := cliSessionStore(r.store, r.cfg, r.cityDir)
		target, err := resolveSessionNudgeTarget(r.cityDir, r.cfg, sessStore, "mayor", r.sp)
		if err != nil {
			t.Fatalf("resolveSessionNudgeTarget: %v", err)
		}
		if err := r.sp.SetMeta(r.sessionName, "GC_SESSION_ID", "gc-next-generation"); err != nil {
			t.Fatalf("SetMeta: %v", err)
		}
		var stdout, stderr bytes.Buffer
		code := deliverSessionNudgeWithWorker(target, r.store, r.sp, "hello", nudgeDeliveryImmediate, false, &stdout, &stderr)
		if fakeTypedInto(r.sp) {
			t.Fatalf("typed into a runtime of another generation; runtime calls: %v", fakeCallMethods(r.sp))
		}
		if code != 0 || !strings.Contains(stdout.String(), "Queued nudge for mayor") {
			t.Fatalf("deliver = %d, want 0 and queued behind a managed wake; stdout=%q stderr=%q", code, stdout.String(), stderr.String())
		}
		pending, _, _, err := listQueuedNudgesForTarget(r.cityDir, target, time.Now())
		if err != nil {
			t.Fatalf("listQueuedNudgesForTarget: %v", err)
		}
		if len(pending) != 1 {
			t.Fatalf("pending = %d, want the one nudge kept for the wake", len(pending))
		}
	})
	t.Run("unmanaged city refuses", func(t *testing.T) {
		r := setupRunningNamedNudgeSession(t, "", false)
		sessStore := cliSessionStore(r.store, r.cfg, r.cityDir)
		target, err := resolveSessionNudgeTarget(r.cityDir, r.cfg, sessStore, "mayor", r.sp)
		if err != nil {
			t.Fatalf("resolveSessionNudgeTarget: %v", err)
		}
		if err := r.sp.SetMeta(r.sessionName, "GC_SESSION_ID", "gc-next-generation"); err != nil {
			t.Fatalf("SetMeta: %v", err)
		}
		var stdout, stderr bytes.Buffer
		code := deliverSessionNudgeWithWorker(target, r.store, r.sp, "hello", nudgeDeliveryImmediate, false, &stdout, &stderr)
		if fakeTypedInto(r.sp) {
			t.Fatalf("typed into a runtime of another generation; runtime calls: %v", fakeCallMethods(r.sp))
		}
		if code != 1 || !strings.Contains(stderr.String(), "no longer matches session generation") {
			t.Fatalf("deliver = %d, want 1 with a generation refusal; stdout=%q stderr=%q", code, stdout.String(), stderr.String())
		}
	})
	t.Run("continuation epoch", func(t *testing.T) {
		r := setupRunningNamedNudgeSession(t, "", false)
		if err := r.store.SetMetadata(r.sessionID, "continuation_epoch", "7"); err != nil {
			t.Fatalf("SetMetadata(continuation_epoch): %v", err)
		}
		sessStore := cliSessionStore(r.store, r.cfg, r.cityDir)
		target, err := resolveSessionNudgeTarget(r.cityDir, r.cfg, sessStore, "mayor", r.sp)
		if err != nil {
			t.Fatalf("resolveSessionNudgeTarget: %v", err)
		}
		if target.continuationEpoch != "7" {
			t.Fatalf("continuationEpoch = %q, want 7", target.continuationEpoch)
		}
		if err := r.sp.SetMeta(r.sessionName, "GC_CONTINUATION_EPOCH", "8"); err != nil {
			t.Fatalf("SetMeta: %v", err)
		}
		var stdout, stderr bytes.Buffer
		code := deliverSessionNudgeWithWorker(target, r.store, r.sp, "hello", nudgeDeliveryImmediate, false, &stdout, &stderr)
		if fakeTypedInto(r.sp) {
			t.Fatalf("typed into a runtime of another continuation epoch; runtime calls: %v", fakeCallMethods(r.sp))
		}
		if code != 1 || !strings.Contains(stderr.String(), "no longer matches session generation") {
			t.Fatalf("deliver = %d, want 1 with a generation refusal; stdout=%q stderr=%q", code, stdout.String(), stderr.String())
		}
	})
}

// The live-runtime shortcut accepts only the configured named session's own
// canonical bead. Anything else takes the full resolution, which finds the
// canonical bead exactly as before.
func TestResolveSessionNudgeTargetFallsBackWhenLiveRuntimeIsNotCanonical(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, r runningNamedNudgeSession)
	}{
		{
			name: "runtime names another identity's bead",
			setup: func(t *testing.T, r runningNamedNudgeSession) {
				other, err := r.store.Create(beads.Bead{
					Title:  "other named session",
					Type:   session.BeadType,
					Labels: []string{session.LabelSession},
					Metadata: map[string]string{
						"session_name":                       r.sessionName,
						"template":                           "mayor",
						session.NamedSessionMetadataKey:      "true",
						session.NamedSessionIdentityMetadata: "someone-else",
					},
				})
				if err != nil {
					t.Fatalf("Create: %v", err)
				}
				if err := r.sp.SetMeta(r.sessionName, "GC_SESSION_ID", other.ID); err != nil {
					t.Fatalf("SetMeta: %v", err)
				}
			},
		},
		{
			name: "runtime names a closed canonical-looking bead",
			setup: func(t *testing.T, r runningNamedNudgeSession) {
				stale, err := r.store.Create(beads.Bead{
					Title:  "stale named session",
					Type:   session.BeadType,
					Labels: []string{session.LabelSession},
					Metadata: map[string]string{
						"session_name":                       r.sessionName,
						"template":                           "mayor",
						session.NamedSessionMetadataKey:      "true",
						session.NamedSessionIdentityMetadata: r.identity,
					},
				})
				if err != nil {
					t.Fatalf("Create: %v", err)
				}
				if err := r.store.Close(stale.ID); err != nil {
					t.Fatalf("Close: %v", err)
				}
				if err := r.sp.SetMeta(r.sessionName, "GC_SESSION_ID", stale.ID); err != nil {
					t.Fatalf("SetMeta: %v", err)
				}
			},
		},
		{
			name: "runtime names a bead that does not exist",
			setup: func(t *testing.T, r runningNamedNudgeSession) {
				if err := r.sp.SetMeta(r.sessionName, "GC_SESSION_ID", "gc-missing"); err != nil {
					t.Fatalf("SetMeta: %v", err)
				}
			},
		},
		{
			name: "no live runtime",
			setup: func(t *testing.T, r runningNamedNudgeSession) {
				if err := r.sp.Stop(r.sessionName); err != nil {
					t.Fatalf("Stop: %v", err)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := setupRunningNamedNudgeSession(t, "", true)
			tc.setup(t, r)
			sessStore := cliSessionStore(r.store, r.cfg, r.cityDir)
			target, err := resolveSessionNudgeTarget(r.cityDir, r.cfg, sessStore, "mayor", r.sp)
			if err != nil {
				t.Fatalf("resolveSessionNudgeTarget: %v", err)
			}
			if target.sessionID != r.sessionID {
				t.Fatalf("resolved session %q, want the canonical bead %q", target.sessionID, r.sessionID)
			}
			if target.resolvedSession == nil || target.resolvedSession.ID != r.sessionID {
				t.Fatalf("resolvedSession = %+v, want the canonical bead's record", target.resolvedSession)
			}
		})
	}
}

// An identifier that is an exact session id resolves to that session even when
// a configured named session matches the same string and its runtime is live:
// the exact id keeps the precedence it has in every other resolution, so the
// live-runtime road can never redirect a nudge meant for that id.
func TestResolveSessionNudgeTargetExactIDBeatsLiveConfiguredName(t *testing.T) {
	r := setupRunningNamedNudgeSession(t, "", true)
	canonical, err := r.store.Get(r.sessionID)
	if err != nil {
		t.Fatalf("Get(%s): %v", r.sessionID, err)
	}
	mem := beads.NewMemStore()
	mem.HonorExplicitIDs = true
	if _, err := mem.Create(canonical); err != nil {
		t.Fatalf("Create(canonical): %v", err)
	}
	identifiers := []string{"mayor"}
	if r.sessionName != "mayor" {
		identifiers = append(identifiers, r.sessionName)
	}
	for _, identifier := range identifiers {
		t.Run(identifier, func(t *testing.T) {
			if spec, ok, err := findNamedSessionSpecForTarget(r.cfg, config.EffectiveCityName(r.cfg, filepath.Base(r.cityDir)), identifier); err != nil || !ok {
				t.Fatalf("%q does not name the configured session (ok %v, err %v): the collision is not set up", identifier, ok, err)
			} else if spec.SessionName != r.sessionName {
				t.Fatalf("spec runtime name %q, want %q", spec.SessionName, r.sessionName)
			}
			if _, err := mem.Get(identifier); err != nil {
				if _, err := mem.Create(beads.Bead{
					ID:       identifier,
					Title:    "a manual session whose id is " + identifier,
					Type:     session.BeadType,
					Labels:   []string{session.LabelSession},
					Metadata: map[string]string{"session_name": "manual-a", "template": "mayor"},
				}); err != nil {
					t.Fatalf("Create(%s): %v", identifier, err)
				}
			}
			target, err := resolveSessionNudgeTarget(r.cityDir, r.cfg, mem, identifier, r.sp)
			if err != nil {
				t.Fatalf("resolveSessionNudgeTarget(%q): %v", identifier, err)
			}
			if target.sessionID != identifier {
				t.Fatalf("resolved session %q, want the session whose id is %q (the live configured session is %q)", target.sessionID, identifier, r.sessionID)
			}
		})
	}
}

// Only the one-shot gc session nudge carries its resolved record. The generic
// resolver also serves the long-lived nudge poller, which must re-read the
// session on every tick.
func TestResolveNudgeTargetInCityDoesNotCarrySessionRecord(t *testing.T) {
	r := setupRunningNamedNudgeSession(t, "", true)
	target, err := resolveNudgeTargetInCity(r.cityDir, r.cfg, r.store, "mayor", r.sp)
	if err != nil {
		t.Fatalf("resolveNudgeTargetInCity: %v", err)
	}
	if target.resolvedSession != nil {
		t.Fatalf("resolvedSession = %+v, want nil for the generic resolver", target.resolvedSession)
	}
}
