package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
)

// stubSlingPoke replaces slingPokeController for the duration of a test.
func stubSlingPoke(t *testing.T, fn func(string) error) {
	t.Helper()
	orig := slingPokeController
	slingPokeController = fn
	t.Cleanup(func() { slingPokeController = orig })
}

// pokeHookStore wraps a beads.Store and runs an optional hook when gc.routed_to
// is written, or on live reads after routing, so tests can simulate concurrent
// session claims and mid-wait claim releases deterministically without sleeps.
type slingConfirmTestStore struct {
	*beads.MemStore
	mu          sync.Mutex
	onRoute     func(id string, store beads.Store)
	onGet       func(id string, getCount int, store beads.Store)
	routedFired map[string]bool
	getCounts   map[string]int
}

func newSlingConfirmTestStore(seed []beads.Bead) *slingConfirmTestStore {
	return &slingConfirmTestStore{
		MemStore:    beads.NewMemStoreFrom(0, seed, nil),
		routedFired: make(map[string]bool),
		getCounts:   make(map[string]int),
	}
}

func (s *slingConfirmTestStore) SetMetadata(id, key, value string) error {
	if err := s.MemStore.SetMetadata(id, key, value); err != nil {
		return err
	}
	if key == beadmeta.RoutedToMetadataKey {
		s.mu.Lock()
		fn := s.onRoute
		already := s.routedFired[id]
		if !already {
			s.routedFired[id] = true
		}
		s.mu.Unlock()
		if fn != nil && !already {
			fn(id, s.MemStore)
		}
	}
	return nil
}

func (s *slingConfirmTestStore) Get(id string) (beads.Bead, error) {
	s.mu.Lock()
	s.getCounts[id]++
	count := s.getCounts[id]
	fn := s.onGet
	s.mu.Unlock()
	if fn != nil {
		fn(id, count, s.MemStore)
	}
	return s.MemStore.Get(id)
}

func slingConfirmTestConfig(claimBound string) *config.City {
	return &config.City{
		Workspace: config.Workspace{Name: "confirm-city"},
		Dispatch: config.DispatchConfig{
			Confirm:    config.DispatchConfirmOn,
			ClaimBound: claimBound,
		},
		Agents: []config.Agent{
			{Name: "worker-a", Dir: "rig", MaxActiveSessions: intPtr(1)},
			{Name: "worker-b", Dir: "rig", MaxActiveSessions: intPtr(1)},
			{Name: "worker-c", Dir: "rig", MaxActiveSessions: intPtr(1)},
			{Name: "worker-d", Dir: "rig", MaxActiveSessions: intPtr(1)},
			{Name: "worker-e", Dir: "rig", MaxActiveSessions: intPtr(1)},
			{Name: "worker-f", Dir: "rig", MaxActiveSessions: intPtr(1)},
			{Name: "pool-w", Dir: "rig", MaxActiveSessions: intPtr(2)},
		},
	}
}

func makeSlingConfirmDeps(t *testing.T, cfg *config.City, store beads.Store) (slingDeps, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	cityDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(cityDir, ".gc"), 0o755); err != nil {
		t.Fatal(err)
	}
	runner := newFakeRunner()
	sp := runtime.NewFake()
	deps, stdout, stderr := testDeps(cfg, sp, runner.run)
	deps.CityPath = cityDir
	deps.Store = store
	return deps, stdout, stderr
}

func TestSlingConfirmOverExplainFixtures(t *testing.T) {
	now := time.Now().UTC()
	heldUntil := now.Add(45 * time.Minute).Format(time.RFC3339)
	nextTry := now.Add(15 * time.Minute).Format(time.RFC3339)
	busySince := time.Date(2026, 12, 9, 4, 2, 0, 0, time.UTC)
	startedAgo := now.Add(-150 * time.Second).Format(time.RFC3339)

	type fixtureCase struct {
		name           string
		target         config.Agent
		bead           beads.Bead
		extraBeads     []beads.Bead
		sessions       []beads.Bead
		reassign       bool
		force          bool
		pokeErr        error
		onRoute        func(id string, st beads.Store)
		onWakeClaim    string // session ID that claims ticket after wake_request=explicit is written
		wantExit       int
		wantLineSubstr []string
		checkStore     func(t *testing.T, st beads.Store)
	}

	cfg := slingConfirmTestConfig("35ms")
	agentByName := func(name string) config.Agent {
		for _, a := range cfg.Agents {
			if a.Name == name {
				return a
			}
		}
		t.Fatalf("unknown test agent %q", name)
		return config.Agent{}
	}

	cases := []fixtureCase{
		{
			name:   "1_claimed",
			target: agentByName("worker-a"),
			bead:   beads.Bead{ID: "t-1", Title: "claim lands", Type: "task", Status: "open"},
			sessions: []beads.Bead{
				makeDispatchSessionBead("sess-1", "rig/worker-a", "active", nil),
			},
			onRoute: func(id string, st beads.Store) {
				status := "in_progress"
				assignee := "sess-1"
				_ = st.Update(id, beads.UpdateOpts{Status: &status, Assignee: &assignee})
				_ = st.SetMetadata(id, beadmeta.SessionIDMetadataKey, "sess-1")
				_ = st.SetMetadata("sess-1", beadmeta.CurrentClaimBeadIDMetadataKey, id)
			},
			wantExit:       0,
			wantLineSubstr: []string{"claimed:", "t-1", "by sess-1", "after"},
		},
		{
			name:   "2a_lane_asleep_woken_and_claimed",
			target: agentByName("worker-a"),
			bead:   beads.Bead{ID: "t-2a", Title: "wake and claim", Type: "task", Status: "open"},
			sessions: []beads.Bead{
				makeDispatchSessionBead("sess-2a", "rig/worker-a", "asleep", map[string]string{
					"sleep_reason": "drained",
				}),
			},
			onWakeClaim:    "sess-2a",
			wantExit:       0,
			wantLineSubstr: []string{"claimed:", "t-2a", "by sess-2a", "the lane was asleep; wake requested"},
		},
		{
			name:   "2b_lane_asleep_unclaimed",
			target: agentByName("worker-a"),
			bead:   beads.Bead{ID: "t-2b", Title: "asleep no claim", Type: "task", Status: "open"},
			sessions: []beads.Bead{
				makeDispatchSessionBead("sess-2b", "rig/worker-a", "asleep", map[string]string{
					"sleep_reason": "drained",
				}),
			},
			wantExit:       3,
			wantLineSubstr: []string{"not claimed after", "t-2b", "sess-2b is asleep; wake requested"},
			checkStore: func(t *testing.T, st beads.Store) {
				sess, err := st.Get("sess-2b")
				if err != nil {
					t.Fatal(err)
				}
				if sess.Metadata["wake_request"] != "explicit" {
					t.Errorf("wake_request = %q, want explicit", sess.Metadata["wake_request"])
				}
				if sess.Metadata["sleep_reason"] != "drained" {
					t.Errorf("sleep_reason mutated to %q, want drained", sess.Metadata["sleep_reason"])
				}
			},
		},
		{
			name:   "3_lane_held",
			target: agentByName("worker-b"),
			bead:   beads.Bead{ID: "t-3", Title: "held lane", Type: "task", Status: "open"},
			sessions: []beads.Bead{
				makeDispatchSessionBead("sess-3", "rig/worker-b", "asleep", map[string]string{
					"held_until":   heldUntil,
					"sleep_reason": "user-hold",
				}),
			},
			wantExit:       3,
			wantLineSubstr: []string{"queued:", "t-3", "held until", heldUntil, "user-hold"},
			checkStore: func(t *testing.T, st beads.Store) {
				sess, err := st.Get("sess-3")
				if err != nil {
					t.Fatal(err)
				}
				if sess.Metadata["held_until"] != heldUntil {
					t.Errorf("held_until was modified: %q", sess.Metadata["held_until"])
				}
				if sess.Metadata["wake_request"] != "" {
					t.Errorf("wake_request = %q, want empty for held lane", sess.Metadata["wake_request"])
				}
			},
		},
		{
			name:   "4_lane_busy",
			target: agentByName("worker-c"),
			bead:   beads.Bead{ID: "t-4", Title: "busy lane", Type: "task", Status: "open"},
			extraBeads: []beads.Bead{
				{
					ID:        "t-active",
					Title:     "active ticket",
					Type:      "task",
					Status:    "in_progress",
					Assignee:  "sess-4",
					UpdatedAt: busySince,
					Metadata: map[string]string{
						beadmeta.RoutedToMetadataKey:  "rig/worker-c",
						beadmeta.SessionIDMetadataKey: "sess-4",
						"gc.claimed_at":               busySince.Format(time.RFC3339),
					},
				},
			},
			sessions: []beads.Bead{
				makeDispatchSessionBead("sess-4", "rig/worker-c", "active", map[string]string{
					beadmeta.CurrentClaimBeadIDMetadataKey: "t-active",
				}),
			},
			wantExit:       3,
			wantLineSubstr: []string{"queued:", "t-4", "behind t-active", "in progress since 04:02Z"},
		},
		{
			name:   "5_pool_full",
			target: agentByName("pool-w"),
			bead:   beads.Bead{ID: "t-5", Title: "full pool", Type: "task", Status: "open"},
			extraBeads: []beads.Bead{
				{
					ID:       "t-pa",
					Title:    "pool a",
					Type:     "task",
					Status:   "in_progress",
					Assignee: "sess-5a",
					Metadata: map[string]string{beadmeta.SessionIDMetadataKey: "sess-5a"},
				},
				{
					ID:       "t-pb",
					Title:    "pool b",
					Type:     "task",
					Status:   "in_progress",
					Assignee: "sess-5b",
					Metadata: map[string]string{beadmeta.SessionIDMetadataKey: "sess-5b"},
				},
			},
			sessions: []beads.Bead{
				makeDispatchSessionBead("sess-5a", "rig/pool-w", "active", map[string]string{
					"pool_managed":                         "true",
					beadmeta.CurrentClaimBeadIDMetadataKey: "t-pa",
				}),
				makeDispatchSessionBead("sess-5b", "rig/pool-w", "active", map[string]string{
					"pool_managed":                         "true",
					beadmeta.CurrentClaimBeadIDMetadataKey: "t-pb",
				}),
			},
			wantExit:       3,
			wantLineSubstr: []string{"queued:", "t-5", "in rig/pool-w", "2 of 2 sessions hold tickets", "t-pa", "t-pb"},
		},
		{
			name:   "7a_not_ready_blocked_dep",
			target: agentByName("worker-a"),
			bead: beads.Bead{
				ID:     "t-7a",
				Title:  "blocked ticket",
				Type:   "task",
				Status: "open",
				Dependencies: []beads.Dep{
					{IssueID: "t-7a", DependsOnID: "t-dep", Type: "blocks"},
				},
			},
			extraBeads: []beads.Bead{
				{
					ID:     "t-dep",
					Title:  "failed blocker",
					Type:   "task",
					Status: "closed",
					Metadata: map[string]string{
						beadmeta.OutcomeMetadataKey: "fail",
					},
				},
			},
			wantExit:       2,
			wantLineSubstr: []string{"not slung:", "t-7a is blocked by t-dep (closed, failed)"},
			checkStore: func(t *testing.T, st beads.Store) {
				b, err := st.Get("t-7a")
				if err != nil {
					t.Fatal(err)
				}
				if b.Metadata[beadmeta.RoutedToMetadataKey] != "" {
					t.Errorf("blocked ticket got routed to %q", b.Metadata[beadmeta.RoutedToMetadataKey])
				}
			},
		},
		{
			name:           "7b_not_ready_deferred",
			target:         agentByName("worker-a"),
			bead:           beads.Bead{ID: "t-7b", Title: "deferred ticket", Type: "task", Status: "deferred"},
			wantExit:       2,
			wantLineSubstr: []string{"not slung:", "t-7b", "deferred"},
		},
		{
			name:           "7c_not_ready_hold_label",
			target:         agentByName("worker-a"),
			bead:           beads.Bead{ID: "t-7c", Title: "held label ticket", Type: "task", Status: "open", Labels: []string{beadmeta.HoldMayorLabel}},
			wantExit:       2,
			wantLineSubstr: []string{"not slung:", "t-7c", beadmeta.HoldMayorLabel},
		},
		{
			name:   "7d_not_ready_blocked_force_routes",
			target: agentByName("worker-a"),
			force:  true,
			bead: beads.Bead{
				ID:     "t-7d",
				Title:  "forced blocked ticket",
				Type:   "task",
				Status: "open",
				Dependencies: []beads.Dep{
					{IssueID: "t-7d", DependsOnID: "t-dep", Type: "blocks"},
				},
			},
			extraBeads: []beads.Bead{
				{ID: "t-dep", Title: "open blocker", Type: "task", Status: "open"},
			},
			sessions: []beads.Bead{
				makeDispatchSessionBead("sess-7d", "rig/worker-a", "active", nil),
			},
			onRoute: func(id string, st beads.Store) {
				status := "in_progress"
				assignee := "sess-7d"
				_ = st.Update(id, beads.UpdateOpts{Status: &status, Assignee: &assignee})
				_ = st.SetMetadata(id, beadmeta.SessionIDMetadataKey, "sess-7d")
				_ = st.SetMetadata("sess-7d", beadmeta.CurrentClaimBeadIDMetadataKey, id)
			},
			wantExit:       0,
			wantLineSubstr: []string{"claimed:", "t-7d", "by sess-7d"},
		},
		{
			name:           "8_assigned_to_holder_fixed_lane",
			target:         agentByName("worker-a"),
			bead:           beads.Bead{ID: "t-8", Title: "assigned ticket", Type: "task", Status: "open", Assignee: "mayor"},
			wantExit:       2,
			wantLineSubstr: []string{"not slung:", "t-8 is assigned to mayor; pass --reassign"},
		},
		{
			name:     "9_already_routed_assignee_cleared_and_woken",
			target:   agentByName("worker-a"),
			reassign: true,
			bead: beads.Bead{
				ID:       "t-9",
				Title:    "already routed ticket",
				Type:     "task",
				Status:   "open",
				Assignee: "mayor",
				Metadata: map[string]string{
					beadmeta.RoutedToMetadataKey: "rig/worker-a",
				},
			},
			sessions: []beads.Bead{
				makeDispatchSessionBead("sess-9", "rig/worker-a", "asleep", map[string]string{
					"sleep_reason": "drained",
				}),
			},
			wantExit:       3,
			wantLineSubstr: []string{"already routed", "assignee cleared", "lane asleep", "wake requested"},
			checkStore: func(t *testing.T, st beads.Store) {
				b, err := st.Get("t-9")
				if err != nil {
					t.Fatal(err)
				}
				if b.Assignee != "" {
					t.Errorf("assignee not cleared: %q", b.Assignee)
				}
				sess, err := st.Get("sess-9")
				if err != nil {
					t.Fatal(err)
				}
				if sess.Metadata["wake_request"] != "explicit" {
					t.Errorf("wake_request = %q, want explicit", sess.Metadata["wake_request"])
				}
			},
		},
		{
			name:     "9b_already_routed_claimed_during_wait",
			target:   agentByName("worker-a"),
			reassign: true,
			bead: beads.Bead{
				ID:       "t-9b",
				Title:    "already routed claimed",
				Type:     "task",
				Status:   "open",
				Assignee: "mayor",
				Metadata: map[string]string{
					beadmeta.RoutedToMetadataKey: "rig/worker-a",
				},
			},
			sessions: []beads.Bead{
				makeDispatchSessionBead("sess-9b", "rig/worker-a", "asleep", map[string]string{
					"sleep_reason": "drained",
				}),
			},
			onWakeClaim:    "sess-9b",
			wantExit:       0,
			wantLineSubstr: []string{"claimed:", "t-9b", "by sess-9b", "the lane was asleep; wake requested"},
		},
		{
			name:   "10_workspace_bound",
			target: agentByName("worker-d"),
			bead:   beads.Bead{ID: "t-10", Title: "workspace bound", Type: "task", Status: "open"},
			extraBeads: []beads.Bead{
				{ID: "t-old", Title: "old closed", Type: "task", Status: "closed"},
			},
			sessions: []beads.Bead{
				makeDispatchSessionBead("sess-10", "rig/worker-d", "drained", map[string]string{
					beadmeta.CurrentClaimBeadIDMetadataKey: "t-old",
				}),
			},
			wantExit:       3,
			wantLineSubstr: []string{"not claimed:", "sess-10 is bound to t-old (closed) and drains at each wake"},
			checkStore: func(t *testing.T, st beads.Store) {
				sess, err := st.Get("sess-10")
				if err != nil {
					t.Fatal(err)
				}
				if sess.Metadata[beadmeta.CurrentClaimBeadIDMetadataKey] != "t-old" {
					t.Errorf("stale session binding was altered: %q", sess.Metadata[beadmeta.CurrentClaimBeadIDMetadataKey])
				}
				if sess.Metadata["wake_request"] != "" {
					t.Errorf("workspace_bound session should not get wake_request, got %q", sess.Metadata["wake_request"])
				}
			},
		},
		{
			name:   "11_session_started_no_claim",
			target: agentByName("worker-e"),
			bead:   beads.Bead{ID: "t-11", Title: "idle session", Type: "task", Status: "open"},
			sessions: []beads.Bead{
				makeDispatchSessionBead("sess-11", "rig/worker-e", "active", map[string]string{
					"awake_started_at": startedAgo,
				}),
			},
			wantExit:       3,
			wantLineSubstr: []string{"not claimed after", "sess-11 started", "has not run its claim"},
		},
		{
			name:   "12_start_failed",
			target: agentByName("worker-f"),
			bead: beads.Bead{
				ID:     "t-12",
				Title:  "start failed",
				Type:   "task",
				Status: "open",
				Metadata: map[string]string{
					beadmeta.StartFailuresMetadataKey:     "2",
					beadmeta.StartFailureMetadataKey:      "spawn exited 1",
					beadmeta.StartBackoffUntilMetadataKey: nextTry,
				},
			},
			wantExit:       3,
			wantLineSubstr: []string{"not claimed:", "start failed twice:", "spawn exited 1", "next try " + nextTry},
		},
		{
			name:           "13_controller_unreachable",
			target:         agentByName("worker-a"),
			bead:           beads.Bead{ID: "t-13", Title: "controller down", Type: "task", Status: "open"},
			pokeErr:        errors.New("connection refused"),
			wantExit:       3,
			wantLineSubstr: []string{"routed; the controller did not answer the poke: connection refused"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stubSlingPoke(t, func(string) error { return tc.pokeErr })

			all := append([]beads.Bead{tc.bead}, tc.extraBeads...)
			all = append(all, tc.sessions...)
			store := newSlingConfirmTestStore(all)
			store.onRoute = tc.onRoute
			if tc.onWakeClaim != "" {
				sessID := tc.onWakeClaim
				beadID := tc.bead.ID
				store.onGet = func(id string, _ int, st beads.Store) {
					if id != beadID {
						return
					}
					sb, err := st.Get(sessID)
					if err != nil || sb.Metadata["wake_request"] != "explicit" {
						return
					}
					_ = st.SetMetadata(sessID, "state", "active")
					_ = st.SetMetadata(sessID, beadmeta.CurrentClaimBeadIDMetadataKey, beadID)
					status := "in_progress"
					assignee := sessID
					_ = st.Update(beadID, beads.UpdateOpts{Status: &status, Assignee: &assignee})
					_ = st.SetMetadata(beadID, beadmeta.SessionIDMetadataKey, sessID)
				}
			}

			deps, stdout, stderr := makeSlingConfirmDeps(t, cfg, store)
			opts := testOpts(tc.target, tc.bead.ID)
			opts.Reassign = tc.reassign
			opts.Force = tc.force

			code := doSling(opts, deps, store, stdout, stderr)
			if code != tc.wantExit {
				t.Fatalf("doSling exit = %d, want %d; stdout=%q stderr=%q", code, tc.wantExit, stdout.String(), stderr.String())
			}
			line := strings.TrimSpace(stdout.String())
			for _, sub := range tc.wantLineSubstr {
				if !strings.Contains(line, sub) {
					t.Errorf("stdout line = %q, missing %q", line, sub)
				}
			}
			if tc.checkStore != nil {
				tc.checkStore(t, store.MemStore)
			}
		})
	}
}

func TestSlingConfirmClaimSemantics(t *testing.T) {
	stubSlingPoke(t, func(string) error { return nil })
	cfg := slingConfirmTestConfig("40ms")
	target := cfg.Agents[0]

	t.Run("reopened_after_old_claim_not_claimed_until_live_session_holds_it", func(t *testing.T) {
		oldClaimedAt := time.Now().UTC().Add(-10 * time.Minute).Format(time.RFC3339)
		reopened := beads.Bead{
			ID:     "t-reopen",
			Title:  "reopened ticket",
			Type:   "task",
			Status: "open",
			Metadata: map[string]string{
				beadmeta.SessionIDMetadataKey: "sess-old",
				beadmeta.ClaimedAtMetadataKey: oldClaimedAt,
			},
		}
		sessOld := makeDispatchSessionBead("sess-old", "rig/worker-a", "closed", map[string]string{
			beadmeta.CurrentClaimBeadIDMetadataKey: "t-reopen",
		})
		sessNew := makeDispatchSessionBead("sess-new", "rig/worker-a", "active", nil)

		// Without a new live claim, must NOT report "claimed after 0 s".
		store1 := newSlingConfirmTestStore([]beads.Bead{reopened, sessOld, sessNew})
		deps1, stdout1, stderr1 := makeSlingConfirmDeps(t, cfg, store1)
		code1 := doSling(testOpts(target, "t-reopen"), deps1, store1, stdout1, stderr1)
		if code1 != 3 {
			t.Fatalf("unclaimed reopened exit = %d, want 3; stdout=%q stderr=%q", code1, stdout1.String(), stderr1.String())
		}
		if strings.Contains(stdout1.String(), "claimed:") {
			t.Fatalf("reopened ticket falsely reported claimed from stale metadata: %q", stdout1.String())
		}

		// When live sess-new claims it mid-wait, it reports claimed by sess-new.
		store2 := newSlingConfirmTestStore([]beads.Bead{reopened, sessOld, sessNew})
		var polls int
		store2.onGet = func(id string, _ int, st beads.Store) {
			if id != "t-reopen" {
				return
			}
			b, err := st.Get(id)
			if err != nil || b.Metadata[beadmeta.RoutedToMetadataKey] == "" {
				return
			}
			polls++
			if polls == 2 {
				status := "in_progress"
				assignee := "sess-new"
				_ = st.Update(id, beads.UpdateOpts{Status: &status, Assignee: &assignee})
				_ = st.SetMetadata(id, beadmeta.SessionIDMetadataKey, "sess-new")
				_ = st.SetMetadata("sess-new", beadmeta.CurrentClaimBeadIDMetadataKey, id)
			}
		}
		deps2, stdout2, stderr2 := makeSlingConfirmDeps(t, cfg, store2)
		code2 := doSling(testOpts(target, "t-reopen"), deps2, store2, stdout2, stderr2)
		if code2 != 0 {
			t.Fatalf("claimed reopened exit = %d, want 0; stdout=%q stderr=%q", code2, stdout2.String(), stderr2.String())
		}
		if !strings.Contains(stdout2.String(), "claimed: t-reopen by sess-new") {
			t.Fatalf("stdout = %q, want claimed by sess-new", stdout2.String())
		}
	})

	t.Run("claim_released_inside_wait_is_not_claimed", func(t *testing.T) {
		ticket := beads.Bead{ID: "t-rel", Title: "released inside wait", Type: "task", Status: "open"}
		sess := makeDispatchSessionBead("sess-rel", "rig/worker-a", "active", nil)

		// Session claims AND releases back to open right after route (leaving fresh
		// gc.claimed_at and gc.session_id, but status=open and empty current_claim_bead_id).
		store := newSlingConfirmTestStore([]beads.Bead{ticket, sess})
		store.onRoute = func(id string, st beads.Store) {
			_ = st.SetMetadata(id, beadmeta.ClaimedAtMetadataKey, time.Now().UTC().Format(time.RFC3339))
			_ = st.SetMetadata(id, beadmeta.SessionIDMetadataKey, "sess-rel")
			openStatus := "open"
			empty := ""
			_ = st.Update(id, beads.UpdateOpts{Status: &openStatus, Assignee: &empty})
			_ = st.SetMetadata("sess-rel", beadmeta.CurrentClaimBeadIDMetadataKey, "")
		}
		deps, stdout, stderr := makeSlingConfirmDeps(t, cfg, store)
		code := doSling(testOpts(target, "t-rel"), deps, store, stdout, stderr)
		if code != 3 {
			t.Fatalf("released-in-wait exit = %d, want 3; stdout=%q stderr=%q", code, stdout.String(), stderr.String())
		}
		if strings.Contains(stdout.String(), "claimed:") {
			t.Fatalf("released ticket must not report claimed: %q", stdout.String())
		}

		// Even if work bead stays in_progress with gc.session_id=sess-rel, if
		// sess-rel's own row no longer names the ticket (released), it is NOT claimed.
		store2 := newSlingConfirmTestStore([]beads.Bead{ticket, sess})
		store2.onRoute = func(id string, st beads.Store) {
			inProg := "in_progress"
			assignee := "sess-rel"
			_ = st.Update(id, beads.UpdateOpts{Status: &inProg, Assignee: &assignee})
			_ = st.SetMetadata(id, beadmeta.SessionIDMetadataKey, "sess-rel")
			_ = st.SetMetadata("sess-rel", beadmeta.CurrentClaimBeadIDMetadataKey, "")
		}
		deps2, stdout2, stderr2 := makeSlingConfirmDeps(t, cfg, store2)
		code2 := doSling(testOpts(target, "t-rel"), deps2, store2, stdout2, stderr2)
		if code2 != 3 {
			t.Fatalf("session-row-released exit = %d, want 3; stdout=%q stderr=%q", code2, stdout2.String(), stderr2.String())
		}
		if strings.Contains(stdout2.String(), "claimed:") {
			t.Fatalf("session whose own row released claim must not report claimed: %q", stdout2.String())
		}
	})

	t.Run("held_quarantined_suspended_waiting_lanes_lift_no_hold_and_record_no_wake", func(t *testing.T) {
		future := time.Now().UTC().Add(30 * time.Minute).Format(time.RFC3339)
		subcases := []struct {
			name    string
			state   string
			meta    map[string]string
			wantSub []string
		}{
			{
				name:    "held",
				state:   "asleep",
				meta:    map[string]string{"held_until": future, "sleep_reason": "user-hold"},
				wantSub: []string{"queued:", "held until", future, "user-hold"},
			},
			{
				name:    "quarantined",
				state:   "asleep",
				meta:    map[string]string{"quarantined_until": future, "sleep_reason": "quarantine"},
				wantSub: []string{"queued:", future, "quarantine"},
			},
			{
				name:    "wait_hold",
				state:   "asleep",
				meta:    map[string]string{"wait_hold": "true", "sleep_reason": "wait-hold"},
				wantSub: []string{"queued:", "wait-hold"},
			},
			{
				name:    "suspended",
				state:   "suspended",
				meta:    map[string]string{"suspended_at": "2026-12-09T09:00:00Z"},
				wantSub: []string{"queued:", "suspended"},
			},
		}

		for _, sc := range subcases {
			t.Run(sc.name, func(t *testing.T) {
				ticket := beads.Bead{ID: "t-h-" + sc.name, Title: "held test", Type: "task", Status: "open"}
				sess := makeDispatchSessionBead("sess-h-"+sc.name, "rig/worker-a", sc.state, sc.meta)
				store := newSlingConfirmTestStore([]beads.Bead{ticket, sess})
				deps, stdout, stderr := makeSlingConfirmDeps(t, cfg, store)

				code := doSling(testOpts(target, ticket.ID), deps, store, stdout, stderr)
				if code != 3 {
					t.Fatalf("exit = %d, want 3; stdout=%q stderr=%q", code, stdout.String(), stderr.String())
				}
				for _, sub := range sc.wantSub {
					if !strings.Contains(stdout.String(), sub) {
						t.Errorf("stdout = %q, missing %q", stdout.String(), sub)
					}
				}
				afterSess, err := store.Get(sess.ID)
				if err != nil {
					t.Fatal(err)
				}
				if afterSess.Metadata["wake_request"] != "" {
					t.Errorf("wake_request = %q, want empty", afterSess.Metadata["wake_request"])
				}
				for k, want := range sc.meta {
					if got := afterSess.Metadata[k]; got != want {
						t.Errorf("session metadata %q changed from %q to %q", k, want, got)
					}
				}
			})
		}
	})
}

func TestSlingConfirmNotSlungNoWaitWorkflowAndJSON(t *testing.T) {
	stubSlingPoke(t, func(string) error { return nil })

	t.Run("not_slung_writes_no_route_convoy_or_stamp", func(t *testing.T) {
		cfg := slingConfirmTestConfig("35ms")
		target := cfg.Agents[0]
		blocked := beads.Bead{
			ID:     "t-ns-1",
			Title:  "blocked",
			Type:   "task",
			Status: "open",
			Dependencies: []beads.Dep{
				{IssueID: "t-ns-1", DependsOnID: "t-blk", Type: "blocks"},
			},
		}
		blocker := beads.Bead{ID: "t-blk", Title: "open blocker", Type: "task", Status: "open"}
		assigned := beads.Bead{ID: "t-ns-2", Title: "held by mayor", Type: "task", Status: "open", Assignee: "mayor"}

		for _, id := range []string{"t-ns-1", "t-ns-2"} {
			store := newSlingConfirmTestStore([]beads.Bead{blocked, blocker, assigned})
			deps, stdout, stderr := makeSlingConfirmDeps(t, cfg, store)
			opts := testOpts(target, id)
			opts.NoConvoy = false // verify auto-convoy is NOT created

			code := doSlingBatchWithJSON(opts, deps, store, false, stdout, stdout, stderr)
			if code != 2 {
				t.Fatalf("sling(%s) exit = %d, want 2; stdout=%q stderr=%q", id, code, stdout.String(), stderr.String())
			}
			b, err := store.Get(id)
			if err != nil {
				t.Fatal(err)
			}
			for _, key := range []string{beadmeta.RoutedToMetadataKey, dispatchAtMetadataKey, dispatchByMetadataKey} {
				if v := b.Metadata[key]; v != "" {
					t.Errorf("%s gained %s=%q on not-slung refusal", id, key, v)
				}
			}
			all, err := store.List(beads.ListQuery{AllowScan: true, IncludeClosed: true})
			if err != nil {
				t.Fatal(err)
			}
			for _, row := range all {
				if row.Type == "convoy" {
					t.Errorf("unexpected convoy %s created on not-slung refusal", row.ID)
				}
			}
		}
	})

	t.Run("no_wait_flag_and_remote_help", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		cmd := newSlingCmd(&out, &errBuf)
		if cmd.Flags().Lookup("wait") == nil {
			t.Fatal("gc sling missing --wait flag")
		}
		noWaitFlag := cmd.Flags().Lookup("no-wait")
		if noWaitFlag == nil {
			t.Fatal("gc sling missing --no-wait flag")
		}
		if !strings.Contains(strings.ToLower(noWaitFlag.Usage), "remote") {
			t.Errorf("--no-wait help should note remote path prints far city's answer as today, got %q", noWaitFlag.Usage)
		}

		// End-to-end --no-wait on a city with a 3m claim_bound must return at once with exit 0.
		cityDir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(cityDir, ".gc"), 0o755); err != nil {
			t.Fatal(err)
		}
		cityToml := `[workspace]
name = "nowait-city"

[beads]
provider = "file"

[dispatch]
confirm = "on"
claim_bound = "3m"

[[agent]]
name = "worker"
max_active_sessions = 1
`
		if err := os.WriteFile(filepath.Join(cityDir, "city.toml"), []byte(cityToml), 0o644); err != nil {
			t.Fatal(err)
		}
		store, err := openStoreAtForCity(cityDir, cityDir)
		if err != nil {
			t.Fatal(err)
		}
		ticket, err := store.Create(beads.Bead{Title: "nowait task", Type: "task"})
		if err != nil {
			t.Fatal(err)
		}
		sess, err := store.Create(beads.Bead{
			Title:  "asleep worker",
			Type:   "session",
			Labels: []string{"gc:session"},
			Metadata: map[string]string{
				"template":     "worker",
				"alias":        "worker",
				"agent_name":   "worker",
				"state":        "asleep",
				"sleep_reason": "drained",
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Chdir(cityDir)
		t.Setenv("GC_CITY_PATH", cityDir)
		t.Setenv("GC_CITY", cityDir)
		origCityFlag := cityFlag
		cityFlag = cityDir
		t.Cleanup(func() { cityFlag = origCityFlag })

		var runOut, runErr bytes.Buffer
		runCmd := newSlingCmd(&runOut, &runErr)
		runCmd.SetArgs([]string{"--no-wait", "worker", ticket.ID})
		start := time.Now()
		err = runCmd.Execute()
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("gc sling --no-wait returned error %v (code %d); stdout=%q stderr=%q", err, commandExitCode(err), runOut.String(), runErr.String())
		}
		if elapsed > 5*time.Second {
			t.Fatalf("--no-wait took %v, want immediate return", elapsed)
		}
		if !strings.Contains(runOut.String(), ticket.ID) || !strings.Contains(runOut.String(), "asleep") {
			t.Fatalf("--no-wait stdout = %q, want explain read line naming ticket and lane state", runOut.String())
		}
		updatedSess, err := store.Get(sess.ID)
		if err != nil {
			t.Fatal(err)
		}
		if updatedSess.Metadata["wake_request"] != "explicit" {
			t.Errorf("asleep session wake_request = %q, want explicit", updatedSess.Metadata["wake_request"])
		}
	})

	t.Run("workflow_step_sling_returns_at_once_with_exit_0", func(t *testing.T) {
		// ClaimBound is 3m, so waiting would time out; workflow-step sling must return immediately with exit 0.
		cfg := slingConfirmTestConfig("3m")
		target := cfg.Agents[0]
		stepBead := beads.Bead{
			ID:       "wf-step-1",
			Title:    "workflow step",
			Type:     "task",
			Status:   "in_progress",
			Assignee: "sess-caller",
			Metadata: map[string]string{
				beadmeta.RootBeadIDMetadataKey: "wf-root-1",
				beadmeta.StepIDMetadataKey:     "dispatch-child",
				beadmeta.SessionIDMetadataKey:  "sess-caller",
			},
		}
		callerSess := makeDispatchSessionBead("sess-caller", "rig/worker-b", "active", map[string]string{
			beadmeta.CurrentClaimBeadIDMetadataKey: "wf-step-1",
		})
		targetSess := makeDispatchSessionBead("sess-target", "rig/worker-a", "asleep", map[string]string{
			"sleep_reason": "drained",
		})
		ticket := beads.Bead{ID: "t-wf", Title: "child work", Type: "task", Status: "open"}
		store := newSlingConfirmTestStore([]beads.Bead{stepBead, callerSess, targetSess, ticket})
		t.Setenv("GC_SESSION_ID", "sess-caller")

		deps, stdout, stderr := makeSlingConfirmDeps(t, cfg, store)
		start := time.Now()
		code := doSling(testOpts(target, "t-wf"), deps, store, stdout, stderr)
		elapsed := time.Since(start)
		if code != 0 {
			t.Fatalf("workflow-step sling exit = %d, want 0; stdout=%q stderr=%q", code, stdout.String(), stderr.String())
		}
		if elapsed > 5*time.Second {
			t.Fatalf("workflow-step sling waited %v, want immediate return", elapsed)
		}
		if !strings.Contains(stdout.String(), "t-wf") || !strings.Contains(stdout.String(), "asleep") {
			t.Fatalf("workflow-step sling stdout = %q, want read line", stdout.String())
		}
	})

	t.Run("json_gains_claim_object_and_keeps_existing_fields", func(t *testing.T) {
		cfg := slingConfirmTestConfig("35ms")
		target := cfg.Agents[0]

		// Busy lane -> routed=true, convoy_id present, exit 3, claim object populated.
		busyWork := beads.Bead{
			ID:       "t-busy-j",
			Title:    "busy work",
			Type:     "task",
			Status:   "in_progress",
			Assignee: "sess-j",
			Metadata: map[string]string{beadmeta.SessionIDMetadataKey: "sess-j"},
		}
		sessJ := makeDispatchSessionBead("sess-j", "rig/worker-a", "active", map[string]string{
			beadmeta.CurrentClaimBeadIDMetadataKey: "t-busy-j",
		})
		ticket := beads.Bead{ID: "t-json-1", Title: "json task", Type: "task", Status: "open"}
		store := newSlingConfirmTestStore([]beads.Bead{busyWork, sessJ, ticket})
		deps, _, stderr := makeSlingConfirmDeps(t, cfg, store)
		var jsonOut bytes.Buffer
		opts := testOpts(target, "t-json-1")
		opts.NoConvoy = false

		code := doSlingBatchWithJSON(opts, deps, store, true, &bytes.Buffer{}, &jsonOut, stderr)
		if code != 3 {
			t.Fatalf("json queued sling exit = %d, want 3; out=%q err=%q", code, jsonOut.String(), stderr.String())
		}
		var payload map[string]any
		if err := json.Unmarshal(jsonOut.Bytes(), &payload); err != nil {
			t.Fatalf("invalid JSON %q: %v", jsonOut.String(), err)
		}
		// Existing fields keep their meaning.
		if payload["schema_version"] != "1" {
			t.Errorf("schema_version = %v, want 1", payload["schema_version"])
		}
		if payload["success"] != true {
			t.Errorf("success = %v, want true", payload["success"])
		}
		if payload["target"] != "rig/worker-a" {
			t.Errorf("target = %v, want rig/worker-a", payload["target"])
		}
		if payload["bead_id"] != "t-json-1" {
			t.Errorf("bead_id = %v, want t-json-1", payload["bead_id"])
		}
		if payload["routed"] != true {
			t.Errorf("routed = %v, want true", payload["routed"])
		}
		if payload["convoy_id"] == "" || payload["convoy_id"] == nil {
			t.Errorf("convoy_id missing: %v", payload)
		}
		// New claim object has all expected fields.
		claimObj, ok := payload["claim"].(map[string]any)
		if !ok {
			t.Fatalf("claim object missing or not an object: %v", payload)
		}
		if claimObj["state"] != "queued" {
			t.Errorf("claim.state = %v, want queued", claimObj["state"])
		}
		if claimObj["session"] != "sess-j" {
			t.Errorf("claim.session = %v, want sess-j", claimObj["session"])
		}
		if _, hasAfter := claimObj["after_s"]; !hasAfter {
			t.Errorf("claim.after_s missing: %v", claimObj)
		}
		if claimObj["reason"] != string(dispatchReasonLaneBusy) {
			t.Errorf("claim.reason = %v, want %s", claimObj["reason"], dispatchReasonLaneBusy)
		}
		if claimObj["action"] == "" || claimObj["action"] == nil {
			t.Errorf("claim.action empty: %v", claimObj)
		}
		if claimObj["behind"] != "t-busy-j" {
			t.Errorf("claim.behind = %v, want t-busy-j", claimObj["behind"])
		}

		// Not-slung JSON -> exit 2, ok=false with base error object (Mayor Form 1).
		assigned := beads.Bead{ID: "t-json-2", Title: "assigned", Type: "task", Status: "open", Assignee: "mayor"}
		store2 := newSlingConfirmTestStore([]beads.Bead{assigned})
		deps2, _, stderr2 := makeSlingConfirmDeps(t, cfg, store2)
		var jsonOut2 bytes.Buffer
		code2 := doSlingBatchWithJSON(testOpts(target, "t-json-2"), deps2, store2, true, &bytes.Buffer{}, &jsonOut2, stderr2)
		if code2 != 2 {
			t.Fatalf("json not-slung exit = %d, want 2; out=%q err=%q", code2, jsonOut2.String(), stderr2.String())
		}
		var payload2 map[string]any
		if err := json.Unmarshal(jsonOut2.Bytes(), &payload2); err != nil {
			t.Fatalf("invalid not-slung JSON %q: %v", jsonOut2.String(), err)
		}
		if payload2["ok"] != false {
			t.Errorf("not-slung JSON ok = %v, want false", payload2["ok"])
		}
		errObj2, ok := payload2["error"].(map[string]any)
		if !ok || errObj2["code"] != string(dispatchReasonAssigned) || errObj2["exit_code"] != float64(2) {
			t.Errorf("not-slung error = %v, want code=assigned exit_code=2", payload2["error"])
		}

		// Claimed JSON -> exit 0, routed=true, success=true, claim.state=claimed.
		ready := beads.Bead{ID: "t-json-3", Title: "claimed", Type: "task", Status: "open"}
		sess3 := makeDispatchSessionBead("sess-j3", "rig/worker-a", "active", nil)
		store3 := newSlingConfirmTestStore([]beads.Bead{ready, sess3})
		store3.onRoute = func(id string, st beads.Store) {
			status := "in_progress"
			assignee := "sess-j3"
			_ = st.Update(id, beads.UpdateOpts{Status: &status, Assignee: &assignee})
			_ = st.SetMetadata(id, beadmeta.SessionIDMetadataKey, "sess-j3")
			_ = st.SetMetadata("sess-j3", beadmeta.CurrentClaimBeadIDMetadataKey, id)
		}
		deps3, _, stderr3 := makeSlingConfirmDeps(t, cfg, store3)
		var jsonOut3 bytes.Buffer
		code3 := doSlingBatchWithJSON(testOpts(target, "t-json-3"), deps3, store3, true, &bytes.Buffer{}, &jsonOut3, stderr3)
		if code3 != 0 {
			t.Fatalf("json claimed exit = %d, want 0; out=%q err=%q", code3, jsonOut3.String(), stderr3.String())
		}
		var payload3 map[string]any
		if err := json.Unmarshal(jsonOut3.Bytes(), &payload3); err != nil {
			t.Fatalf("invalid claimed JSON %q: %v", jsonOut3.String(), err)
		}
		claim3, ok := payload3["claim"].(map[string]any)
		if !ok || claim3["state"] != "claimed" || claim3["session"] != "sess-j3" || claim3["reason"] != string(dispatchReasonClaimed) {
			t.Errorf("claimed claim = %v, want state=claimed session=sess-j3 reason=claimed", payload3["claim"])
		}
	})
}

func TestBdReopenRoutedTicketLine(t *testing.T) {
	disableManagedDoltRecoveryForTest(t)

	setupReopenCity := func(t *testing.T, confirmOn bool) {
		t.Helper()
		cityDir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(cityDir, ".beads"), 0o700); err != nil {
			t.Fatal(err)
		}
		setCwd(t, cityDir)
		tomlBody := "[workspace]\n"
		if confirmOn {
			tomlBody += "\n[dispatch]\nconfirm = \"on\"\n"
		}
		if err := os.WriteFile(filepath.Join(cityDir, "city.toml"), []byte(tomlBody), 0o644); err != nil {
			t.Fatal(err)
		}
		writeBuiltinImportsFixture(t, cityDir, "core", "bd")

		binDir := t.TempDir()
		stubBd := filepath.Join(binDir, "bd")
		script := `#!/bin/sh
if [ "$1" = "show" ]; then
  case "$*" in
    *t-routed*)
      echo '[{"id":"t-routed","title":"routed work","status":"open","issue_type":"task","metadata":{"gc.routed_to":"rig/worker-a"}}]'
      exit 0
      ;;
    *t-plain*)
      echo '[{"id":"t-plain","title":"plain work","status":"open","issue_type":"task","metadata":{}}]'
      exit 0
      ;;
  esac
  exit 1
fi
if [ "$1" = "reopen" ] && [ "$2" = "t-fail" ]; then
  echo "not found" >&2
  exit 1
fi
echo "bd:$*"
`
		if err := os.WriteFile(stubBd, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		t.Setenv("GC_CITY", cityDir)
		t.Setenv("GC_CITY_PATH", cityDir)
		t.Setenv("GC_WORK_RECORD_ENFORCE", "")

		origCityFlag := cityFlag
		origRigFlag := rigFlag
		cityFlag = cityDir
		rigFlag = ""
		t.Cleanup(func() {
			cityFlag = origCityFlag
			rigFlag = origRigFlag
		})
	}

	t.Run("confirm_on_routed_ticket_prints_reopen_line", func(t *testing.T) {
		setupReopenCity(t, true)
		var stdout, stderr bytes.Buffer
		code := doBd([]string{"reopen", "t-routed"}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("doBd exit = %d, want 0; stderr=%q", code, stderr.String())
		}
		want := "bd:reopen t-routed\nstill routed to rig/worker-a; not dispatched: sling it\n"
		if stdout.String() != want {
			t.Fatalf("stdout = %q, want %q", stdout.String(), want)
		}
	})

	t.Run("confirm_on_unrouted_ticket_adds_no_line", func(t *testing.T) {
		setupReopenCity(t, true)
		var stdout, stderr bytes.Buffer
		code := doBd([]string{"reopen", "t-plain"}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("doBd exit = %d, want 0; stderr=%q", code, stderr.String())
		}
		if got, want := stdout.String(), "bd:reopen t-plain\n"; got != want {
			t.Fatalf("stdout = %q, want %q", got, want)
		}
	})

	t.Run("confirm_on_failed_reopen_adds_no_line", func(t *testing.T) {
		setupReopenCity(t, true)
		var stdout, stderr bytes.Buffer
		code := doBd([]string{"reopen", "t-fail"}, &stdout, &stderr)
		if code != 1 {
			t.Fatalf("doBd exit = %d, want 1", code)
		}
		if strings.Contains(stdout.String(), "still routed") {
			t.Fatalf("failed reopen printed extra line: %q", stdout.String())
		}
	})

	t.Run("confirm_off_routed_ticket_adds_no_line", func(t *testing.T) {
		setupReopenCity(t, false)
		var stdout, stderr bytes.Buffer
		code := doBd([]string{"reopen", "t-routed"}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("doBd exit = %d, want 0; stderr=%q", code, stderr.String())
		}
		if got, want := stdout.String(), "bd:reopen t-routed\n"; got != want {
			t.Fatalf("stdout = %q, want %q", got, want)
		}
	})
}

func TestT2Opus4NotSlungJSONMatchesWriteJSONErrorEnvelope(t *testing.T) {
	stubSlingPoke(t, func(string) error { return nil })
	cfg := &config.City{
		Workspace: config.Workspace{Name: "t2-json"},
		Dispatch:  config.DispatchConfig{Confirm: config.DispatchConfirmOn, ClaimBound: "100ms"},
		Agents:    []config.Agent{{Name: "worker-a", Dir: "rig", MaxActiveSessions: intPtr(1)}},
	}
	store := beads.NewMemStoreFrom(0, []beads.Bead{
		{ID: "t-held", Title: "held", Type: "task", Status: "open", Labels: []string{"hold:external"}},
	}, nil)
	deps, _, stderr := makeSlingConfirmDeps(t, cfg, store)
	var jsonOut bytes.Buffer
	code := doSlingBatchWithJSON(testOpts(cfg.Agents[0], "t-held"), deps, store, true, &bytes.Buffer{}, &jsonOut, stderr)
	if code != 2 {
		t.Fatalf("not-slung --json exit = %d, want 2; out=%q stderr=%q", code, jsonOut.String(), stderr.String())
	}
	var env map[string]any
	if err := json.Unmarshal(jsonOut.Bytes(), &env); err != nil {
		t.Fatalf("invalid JSON %q: %v", jsonOut.String(), err)
	}
	if okVal, _ := env["ok"].(bool); okVal {
		t.Fatalf("not-slung --json ok = true, want false (Mayor Form 1): %s", jsonOut.String())
	}
	errObj, hasErr := env["error"].(map[string]any)
	if !hasErr || errObj["code"] == "" || errObj["message"] == "" {
		t.Fatalf("not-slung --json missing error object (Mayor Form 1): %s", jsonOut.String())
	}
}

func TestT2Opus5NoWaitAndOrderStillRefuseBlockedOrAssigned(t *testing.T) {
	stubSlingPoke(t, func(string) error { return nil })
	cfg := &config.City{
		Workspace: config.Workspace{Name: "t2-nowait"},
		Dispatch:  config.DispatchConfig{Confirm: config.DispatchConfirmOn, ClaimBound: "2s"},
		Agents:    []config.Agent{{Name: "worker-a", Dir: "rig", MaxActiveSessions: intPtr(1)}},
	}

	t.Run("no_wait_refuses_blocked_and_assigned_at_exit_2", func(t *testing.T) {
		defer setSlingConfirmFlags(false, true)()
		for _, seed := range []beads.Bead{
			{ID: "t-blk", Title: "held", Type: "task", Status: "open", Labels: []string{"hold:external"}},
			{ID: "t-asg", Title: "assigned", Type: "task", Status: "open", Assignee: "other-holder"},
		} {
			store := beads.NewMemStoreFrom(0, []beads.Bead{seed}, nil)
			deps, stdout, stderr := makeSlingConfirmDeps(t, cfg, store)
			code := doSling(testOpts(cfg.Agents[0], seed.ID), deps, store, stdout, stderr)
			if code != 2 {
				t.Fatalf("--no-wait %s exit = %d, want 2; stdout=%q stderr=%q", seed.ID, code, stdout.String(), stderr.String())
			}
			got, _ := store.Get(seed.ID)
			if got.Metadata[beadmeta.RoutedToMetadataKey] != "" {
				t.Fatalf("--no-wait %s routed despite refusal: gc.routed_to=%q", seed.ID, got.Metadata[beadmeta.RoutedToMetadataKey])
			}
		}
	})

	t.Run("order_env_refuses_blocked_and_returns_immediately_for_ready", func(t *testing.T) {
		t.Setenv("GC_ORDER_OUTCOME_FILE", filepath.Join(t.TempDir(), "outcome.json"))
		store := beads.NewMemStoreFrom(0, []beads.Bead{
			{ID: "t-blk", Title: "held", Type: "task", Status: "open", Labels: []string{"hold:external"}},
			{ID: "t-ready", Title: "ready", Type: "task", Status: "open"},
			makeDispatchSessionBead("sess-asleep", "rig/worker-a", "asleep", nil),
		}, nil)
		deps, stdout, stderr := makeSlingConfirmDeps(t, cfg, store)
		codeBlk := doSling(testOpts(cfg.Agents[0], "t-blk"), deps, store, stdout, stderr)
		if codeBlk != 2 {
			t.Fatalf("order env blocked exit = %d, want 2; stdout=%q", codeBlk, stdout.String())
		}
		gotBlk, _ := store.Get("t-blk")
		if gotBlk.Metadata[beadmeta.RoutedToMetadataKey] != "" {
			t.Fatalf("order env blocked routed despite refusal: %q", gotBlk.Metadata[beadmeta.RoutedToMetadataKey])
		}
		start := time.Now()
		stdout.Reset()
		codeReady := doSling(testOpts(cfg.Agents[0], "t-ready"), deps, store, stdout, stderr)
		if codeReady != 0 || time.Since(start) > time.Second {
			t.Fatalf("order env ready exit = %d elapsed=%v, want exit 0 without waiting; stdout=%q", codeReady, time.Since(start), stdout.String())
		}
	})
}

type timestampedWriter struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	firstAt time.Time
}

func (w *timestampedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.firstAt.IsZero() && len(p) > 0 {
		w.firstAt = time.Now()
	}
	return w.buf.Write(p)
}

func TestT2Opus7PrintsRoutedStatusBeforeWait(t *testing.T) {
	stubSlingPoke(t, func(string) error { return nil })
	cfg := &config.City{
		Workspace: config.Workspace{Name: "t2-prewait"},
		Dispatch:  config.DispatchConfig{Confirm: config.DispatchConfirmOn, ClaimBound: "200ms"},
		Agents:    []config.Agent{{Name: "worker-a", Dir: "rig", MaxActiveSessions: intPtr(1)}},
	}
	store := beads.NewMemStoreFrom(0, []beads.Bead{
		{ID: "t-wait", Title: "waiting work", Type: "task", Status: "open"},
		makeDispatchSessionBead("sess-a", "rig/worker-a", "asleep", nil),
	}, nil)
	deps, _, stderr := makeSlingConfirmDeps(t, cfg, store)
	out := &timestampedWriter{}
	started := time.Now()
	code := doSling(testOpts(cfg.Agents[0], "t-wait"), deps, store, out, stderr)
	if code != 3 {
		t.Fatalf("doSling exit = %d, want 3; stdout=%q stderr=%q", code, out.buf.String(), stderr.String())
	}
	if out.firstAt.IsZero() || out.firstAt.Sub(started) > 120*time.Millisecond {
		t.Fatalf("human stdout remained completely silent until wait ended (first write after %v, bound=200ms); stdout=%q",
			out.firstAt.Sub(started), out.buf.String())
	}
	if !strings.Contains(out.buf.String(), "t-wait") || !strings.Contains(out.buf.String(), "rig/worker-a") {
		t.Fatalf("stdout = %q, want routed ticket and lane printed before wait", out.buf.String())
	}
}

type t2FaultyConfirmStore struct {
	*beads.MemStore
	mu             sync.Mutex
	failGetID      string
	failGetAfter   int
	getCount       int
	failBatchID    string
	failBatchCalls int
}

func (s *t2FaultyConfirmStore) Get(id string) (beads.Bead, error) {
	s.mu.Lock()
	if id == s.failGetID {
		s.getCount++
		if s.getCount > s.failGetAfter {
			s.mu.Unlock()
			return beads.Bead{}, errors.New("backend read failed")
		}
	}
	s.mu.Unlock()
	return s.MemStore.Get(id)
}

func (s *t2FaultyConfirmStore) SetMetadataBatch(id string, kvs map[string]string) error {
	s.mu.Lock()
	if id == s.failBatchID {
		s.failBatchCalls++
		s.mu.Unlock()
		return errors.New("metadata batch write refused")
	}
	s.mu.Unlock()
	return s.MemStore.SetMetadataBatch(id, kvs)
}

func TestT2Opus8Codex12StoreErrorsSurfacedOnConfirmReadAndWrites(t *testing.T) {
	stubSlingPoke(t, func(string) error { return nil })
	cfg := &config.City{
		Workspace: config.Workspace{Name: "t2-errs"},
		Dispatch:  config.DispatchConfig{Confirm: config.DispatchConfirmOn, ClaimBound: "50ms"},
		Agents:    []config.Agent{{Name: "worker-a", Dir: "rig", MaxActiveSessions: intPtr(1)}},
	}

	t.Run("mid_wait_ticket_get_error_surfaced_with_bead_id", func(t *testing.T) {
		mem := beads.NewMemStoreFrom(0, []beads.Bead{
			{ID: "t-err", Title: "work", Type: "task", Status: "open"},
			makeDispatchSessionBead("sess-a", "rig/worker-a", "active", nil),
		}, nil)
		// Let pre-route and sling.DoSling read t-err cleanly, then fail post-route reads.
		fs := &t2FaultyConfirmStore{MemStore: mem, failGetID: "t-err", failGetAfter: 4}
		deps, stdout, stderr := makeSlingConfirmDeps(t, cfg, fs)
		code := doSling(testOpts(cfg.Agents[0], "t-err"), deps, fs, stdout, stderr)
		if code != 3 {
			t.Fatalf("exit = %d, want 3; stdout=%q stderr=%q", code, stdout.String(), stderr.String())
		}
		combined := stdout.String() + "\n" + stderr.String()
		if !strings.Contains(combined, "t-err") || !strings.Contains(combined, "backend read failed") {
			t.Fatalf("mid-wait Get error swallowed or empty bead printed; stdout=%q stderr=%q", stdout.String(), stderr.String())
		}
	})

	t.Run("stamp_and_wake_write_errors_surfaced_with_ids", func(t *testing.T) {
		defer setSlingConfirmFlags(false, true)()
		mem := beads.NewMemStoreFrom(0, []beads.Bead{
			{ID: "t-stamp", Title: "work", Type: "task", Status: "open"},
			makeDispatchSessionBead("sess-a", "rig/worker-a", "asleep", nil),
		}, nil)
		fs := &t2FaultyConfirmStore{MemStore: mem, failBatchID: "t-stamp"}
		deps, stdout, stderr := makeSlingConfirmDeps(t, cfg, fs)
		_ = doSling(testOpts(cfg.Agents[0], "t-stamp"), deps, fs, stdout, stderr)
		if !strings.Contains(stderr.String(), "t-stamp") || !strings.Contains(stderr.String(), "metadata batch write refused") {
			t.Fatalf("failed dispatch stamp write not reported on stderr: stderr=%q stdout=%q", stderr.String(), stdout.String())
		}
	})
}

func TestT2Opus9WaitPollIntervalAtLeastTwoSeconds(t *testing.T) {
	got := slingConfirmPollInterval(3 * time.Minute)
	if got < 2*time.Second || got > 5*time.Second {
		t.Fatalf("slingConfirmPollInterval(3m) = %v, want between 2s and 5s", got)
	}
	if short := slingConfirmPollInterval(100 * time.Millisecond); short != 25*time.Millisecond {
		t.Fatalf("slingConfirmPollInterval(100ms) = %v, want 25ms (bound/4 preserved for short bounds)", short)
	}
}

func TestT2Opus11Codex4PokeFailureStillRecordsDurableWake(t *testing.T) {
	stubSlingPoke(t, func(string) error { return errors.New("controller socket refused") })
	cfg := &config.City{
		Workspace: config.Workspace{Name: "t2-poke"},
		Dispatch:  config.DispatchConfig{Confirm: config.DispatchConfirmOn, ClaimBound: "100ms"},
		Agents:    []config.Agent{{Name: "worker-a", Dir: "rig", MaxActiveSessions: intPtr(1)}},
	}
	store := beads.NewMemStoreFrom(0, []beads.Bead{
		{ID: "t-poke", Title: "work", Type: "task", Status: "open"},
		makeDispatchSessionBead("sess-asleep", "rig/worker-a", "asleep", nil),
	}, nil)
	deps, stdout, stderr := makeSlingConfirmDeps(t, cfg, store)
	code := doSling(testOpts(cfg.Agents[0], "t-poke"), deps, store, stdout, stderr)
	if code != 3 {
		t.Fatalf("poke failure exit = %d, want 3; stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), "controller did not answer the poke") {
		t.Fatalf("stdout = %q, want controller poke diagnostic", stdout.String())
	}
	sess, _ := store.Get("sess-asleep")
	if sess.Metadata["wake_request"] != "explicit" {
		t.Fatalf("durable wake_request dropped on poke error: wake_request=%q, want explicit", sess.Metadata["wake_request"])
	}
}

func TestT2Codex2BaseDomainRefusalsPrecedeConfirmNotReady(t *testing.T) {
	t.Setenv("GC_BEADS", "file")
	stubSlingPoke(t, func(string) error { return nil })
	cfg := &config.City{
		Workspace: config.Workspace{Name: "t2-order", Prefix: "hq"},
		Dispatch:  config.DispatchConfig{Confirm: config.DispatchConfirmOn, ClaimBound: "100ms"},
		Rigs: []config.Rig{
			{Name: "alpha", Prefix: "al", Path: "/tmp/alpha"},
			{Name: "beta", Prefix: "be", Path: "/tmp/beta"},
		},
		Agents: []config.Agent{
			{Name: "worker-b", Dir: "beta", MaxActiveSessions: intPtr(1)},
		},
	}

	t.Run("cross_rig_refusal_wins_over_hold_label", func(t *testing.T) {
		store := beads.NewMemStoreFrom(0, []beads.Bead{
			{ID: "al-1", Title: "alpha held bead", Type: "task", Status: "open", Labels: []string{"hold:external"}},
		}, nil)
		deps, stdout, stderr := makeSlingConfirmDeps(t, cfg, store)
		code := doSling(testOpts(cfg.Agents[0], "al-1"), deps, store, stdout, stderr)
		if code != 1 || !strings.Contains(stderr.String(), "refusing cross-rig route") {
			t.Fatalf("cross-rig + hold exit=%d stderr=%q stdout=%q, want exit 1 cross-rig refusal", code, stderr.String(), stdout.String())
		}
	})

	t.Run("scheduled_deferral_reassign_error_wins_over_not_ready", func(t *testing.T) {
		future := time.Now().UTC().Add(2 * time.Hour)
		store := beads.NewMemStoreFrom(0, []beads.Bead{
			{ID: "be-1", Title: "scheduled", Type: "task", Status: "deferred", DeferUntil: &future, Assignee: "old"},
		}, nil)
		deps, stdout, stderr := makeSlingConfirmDeps(t, cfg, store)
		deps.StoreRef = "rig:beta"
		opts := testOpts(cfg.Agents[0], "be-1")
		opts.Reassign = true
		code := doSling(opts, deps, store, stdout, stderr)
		if code != 1 || !strings.Contains(stderr.String(), "clear the scheduled deferral before reassignment") {
			t.Fatalf("scheduled reassign exit=%d stderr=%q stdout=%q, want exit 1 scheduled deferral refusal", code, stderr.String(), stdout.String())
		}
	})
}

func TestT2Codex5PoolSlotCanonicalIdentityAndRigLocalSessionFallback(t *testing.T) {
	stubSlingPoke(t, func(string) error { return nil })
	cfg := &config.City{
		Workspace: config.Workspace{Name: "t2-pool-id"},
		Dispatch:  config.DispatchConfig{Confirm: config.DispatchConfirmOn, ClaimBound: "60ms"},
		Agents: []config.Agent{
			{Name: "worker", Dir: "rig", MaxActiveSessions: intPtr(2)},
		},
	}
	store := beads.NewMemStoreFrom(0, []beads.Bead{
		{ID: "t-slot", Title: "work", Type: "task", Status: "open"},
		makeDispatchSessionBead("sess-pool-sleep", "rig/worker", "asleep", nil),
	}, nil)
	// Pool slot target "rig/worker-2" with PoolName="rig/worker".
	slotTarget := config.Agent{
		Name:              "worker-2",
		Dir:               "rig",
		PoolName:          "rig/worker",
		MaxActiveSessions: intPtr(2),
	}
	deps, stdout, stderr := makeSlingConfirmDeps(t, cfg, store)
	defer setSlingConfirmFlags(false, true)()
	code := doSling(testOpts(slotTarget, "t-slot"), deps, store, stdout, stderr)
	if code != 0 {
		t.Fatalf("pool slot sling exit = %d, want 0; stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	sess, _ := store.Get("sess-pool-sleep")
	if sess.Metadata["wake_request"] != "explicit" {
		t.Fatalf("pool slot sling missed canonical template rig/worker sleeper: wake_request=%q stdout=%q", sess.Metadata["wake_request"], stdout.String())
	}
}

func TestT2Codex7ControllerStepGCBeadIDAndCrossRigClaim(t *testing.T) {
	stubSlingPoke(t, func(string) error { return nil })
	cfg := &config.City{
		Workspace: config.Workspace{Name: "t2-step"},
		Dispatch:  config.DispatchConfig{Confirm: config.DispatchConfirmOn, ClaimBound: "2s"},
		Agents:    []config.Agent{{Name: "worker-a", Dir: "rig", MaxActiveSessions: intPtr(1)}},
	}
	store := beads.NewMemStoreFrom(0, []beads.Bead{
		{
			ID:     "step-check-1",
			Title:  "ralph check step",
			Type:   "task",
			Status: "in_progress",
			Metadata: map[string]string{
				beadmeta.RootBeadIDMetadataKey: "wf-1",
				beadmeta.StepIDMetadataKey:     "check",
			},
		},
		{ID: "t-child", Title: "work", Type: "task", Status: "open"},
		makeDispatchSessionBead("sess-a", "rig/worker-a", "asleep", nil),
	}, nil)

	t.Setenv("GC_BEAD_ID", "step-check-1")
	t.Setenv("GC_SESSION_ID", "")
	t.Setenv("GC_ORDER_OUTCOME_FILE", "")

	deps, stdout, stderr := makeSlingConfirmDeps(t, cfg, store)
	start := time.Now()
	code := doSling(testOpts(cfg.Agents[0], "t-child"), deps, store, stdout, stderr)
	if code != 0 || time.Since(start) > time.Second {
		t.Fatalf("GC_BEAD_ID workflow step waited or failed: exit=%d elapsed=%v stdout=%q", code, time.Since(start), stdout.String())
	}
}

func TestT2Codex8BdReopenOutputFlagParsing(t *testing.T) {
	cases := []struct {
		name         string
		args         []string
		wantSuppress bool
	}{
		{name: "format_equals_json", args: []string{"reopen", "t-1", "--format=json"}, wantSuppress: true},
		{name: "format_space_json", args: []string{"reopen", "t-1", "--format", "json"}, wantSuppress: true},
		{name: "quiet_short", args: []string{"reopen", "-q", "t-1"}, wantSuppress: true},
		{name: "quiet_long", args: []string{"reopen", "--quiet", "t-1"}, wantSuppress: true},
		{name: "json_false_shows_reminder", args: []string{"reopen", "--json=false", "t-1"}, wantSuppress: false},
		{name: "quiet_false_shows_reminder", args: []string{"reopen", "--quiet=false", "t-1"}, wantSuppress: false},
		{name: "json_then_json_false_shows", args: []string{"reopen", "--json", "--json=false", "t-1"}, wantSuppress: false},
	}
	cfg := &config.City{Dispatch: config.DispatchConfig{Confirm: config.DispatchConfirmOn}}
	store := beads.NewMemStoreFrom(0, []beads.Bead{
		{ID: "t-1", Title: "routed", Type: "task", Status: "open", Metadata: map[string]string{beadmeta.RoutedToMetadataKey: "rig/worker-a"}},
	}, nil)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			maybePrintBdReopenRoutedLine(0, tc.args, cfg, "", execStoreTarget{}, store, nil, &out)
			gotSuppressed := out.Len() == 0
			if gotSuppressed != tc.wantSuppress {
				t.Fatalf("args=%v suppressed=%v (out=%q), want suppressed=%v", tc.args, gotSuppressed, out.String(), tc.wantSuppress)
			}
		})
	}
}

func TestT2Codex9ConvoyChildHoldRefusedAndFormulaWait(t *testing.T) {
	stubSlingPoke(t, func(string) error { return nil })
	cfg := &config.City{
		Workspace: config.Workspace{Name: "t2-convoy"},
		Dispatch:  config.DispatchConfig{Confirm: config.DispatchConfirmOn, ClaimBound: "100ms"},
		Agents:    []config.Agent{{Name: "worker-a", Dir: "rig", MaxActiveSessions: intPtr(1)}},
	}
	store := beads.NewMemStoreFrom(0, []beads.Bead{
		{ID: "cv-1", Title: "convoy", Type: "convoy", Status: "open"},
		{ID: "t-c1", Title: "held child", Type: "task", Status: "open", ParentID: "cv-1", Labels: []string{"hold:external"}},
		{ID: "t-c2", Title: "ready child", Type: "task", Status: "open", ParentID: "cv-1"},
	}, nil)
	deps, stdout, stderr := makeSlingConfirmDeps(t, cfg, store)
	code := doSlingBatchWithJSON(testOpts(cfg.Agents[0], "cv-1"), deps, store, false, stdout, stdout, stderr)
	if code != 2 {
		t.Fatalf("convoy with held child exit = %d, want 2; stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	c1, _ := store.Get("t-c1")
	c2, _ := store.Get("t-c2")
	if c1.Metadata[beadmeta.RoutedToMetadataKey] != "" || c2.Metadata[beadmeta.RoutedToMetadataKey] != "" {
		t.Fatalf("convoy with held child routed children despite refusal: c1=%q c2=%q",
			c1.Metadata[beadmeta.RoutedToMetadataKey], c2.Metadata[beadmeta.RoutedToMetadataKey])
	}
}

func TestT2Codex10IdempotentRetryPreservesDispatchStamps(t *testing.T) {
	stubSlingPoke(t, func(string) error { return nil })
	cfg := &config.City{
		Workspace: config.Workspace{Name: "t2-idem"},
		Dispatch:  config.DispatchConfig{Confirm: config.DispatchConfirmOn, ClaimBound: "1m"},
		Agents:    []config.Agent{{Name: "worker-a", Dir: "rig", MaxActiveSessions: intPtr(1)}},
	}
	origAt := "2026-12-10T01:00:00Z"
	origBy := "original-actor"
	store := beads.NewMemStoreFrom(0, []beads.Bead{
		{
			ID:     "t-idem",
			Title:  "overdue routed",
			Type:   "task",
			Status: "open",
			Metadata: map[string]string{
				beadmeta.RoutedToMetadataKey:   "rig/worker-a",
				beadmeta.DispatchAtMetadataKey: origAt,
				beadmeta.DispatchByMetadataKey: origBy,
			},
		},
	}, nil)
	defer setSlingConfirmFlags(false, true)()
	deps, stdout, stderr := makeSlingConfirmDeps(t, cfg, store)
	opts := testOpts(cfg.Agents[0], "t-idem")
	opts.NoConvoy = true
	code := doSling(opts, deps, store, stdout, stderr)
	if code != 0 {
		t.Fatalf("idempotent --no-wait exit = %d, want 0; stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	got, _ := store.Get("t-idem")
	if got.Metadata[beadmeta.DispatchAtMetadataKey] != origAt || got.Metadata[beadmeta.DispatchByMetadataKey] != origBy {
		t.Fatalf("idempotent retry overwrote dispatch history: at=%q (want %q) by=%q (want %q)",
			got.Metadata[beadmeta.DispatchAtMetadataKey], origAt,
			got.Metadata[beadmeta.DispatchByMetadataKey], origBy)
	}
}

func TestT2Codex13ExpiredBackoffContinuesWaitingAndNoPostDeadlineAccept(t *testing.T) {
	now := time.Now().UTC()
	expired := now.Add(-1 * time.Minute).Format(time.RFC3339)
	b := beads.Bead{
		ID:     "t-backoff",
		Status: "open",
		Metadata: map[string]string{
			beadmeta.StartFailuresMetadataKey:     "1",
			beadmeta.StartFailureMetadataKey:      "transient error",
			beadmeta.StartBackoffUntilMetadataKey: expired,
		},
	}
	exp := dispatchExplanation{BeadID: "t-backoff", Reason: dispatchReasonStartFailed}
	if shouldReturnImmediatelyAfterRoute(exp, b, now.Add(30*time.Second)) {
		t.Fatalf("expired start backoff (not parked) returned immediately instead of waiting for eligible retry")
	}
}

func TestT2Codex14ReopenReminderHonorsDBFlagAndClassOwnedPath(t *testing.T) {
	t.Run("db_flag_does_not_read_unrelated_guard_store", func(t *testing.T) {
		cfg := &config.City{Dispatch: config.DispatchConfig{Confirm: config.DispatchConfirmOn}}
		unrelatedGuard := beads.NewMemStoreFrom(0, []beads.Bead{
			{ID: "t-1", Title: "wrong db row", Type: "task", Status: "open", Metadata: map[string]string{beadmeta.RoutedToMetadataKey: "rig/wrong-lane"}},
		}, nil)
		otherDB := filepath.Join(t.TempDir(), "other.db")
		var out bytes.Buffer
		maybePrintBdReopenRoutedLine(0, []string{"--db", otherDB, "reopen", "t-1"}, cfg, "", execStoreTarget{}, unrelatedGuard, nil, &out)
		if strings.Contains(out.String(), "rig/wrong-lane") {
			t.Fatalf("--db redirected reopen printed unrelated guardStore lane: %q", out.String())
		}
	})

	t.Run("class_owned_reopen_prints_routed_reminder", func(t *testing.T) {
		configureIsolatedRuntimeEnv(t)
		t.Setenv("GC_BEADS", "file")
		t.Setenv("GC_SESSION", "fake")
		cityDir := t.TempDir()
		if err := ensureScopedFileStoreLayout(cityDir); err != nil {
			t.Fatal(err)
		}
		if err := ensurePersistedScopeLocalFileStore(cityDir); err != nil {
			t.Fatal(err)
		}
		infraDir := filepath.Join(t.TempDir(), "infra")
		cityTOML := fmt.Sprintf(`%s
[workspace]
prefix = "ct"

[beads]
provider = "file"

[dispatch]
confirm = "on"

[storage.classes]
work = "work"
graph = "infra"
sessions = "infra"
messaging = "infra"
orders = "infra"
nudges = "infra"

[storage.bindings.infra]
provider = %q
path = %q
`, builtinImportsTOML("core"), config.StorageProviderSQLiteBeads, infraDir)
		if err := os.WriteFile(filepath.Join(cityDir, "city.toml"), []byte(cityTOML), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cityDir, ".gc", "site.toml"), []byte("workspace_name = \"reopen-split\"\nworkspace_prefix = \"ct\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		writeBuiltinImportsLock(t, cityDir, "core")
		t.Chdir(cityDir)
		t.Setenv("GC_CITY", cityDir)
		t.Setenv("GC_CITY_PATH", cityDir)
		resetCLIStorageRoutes(t)
		origCityFlag, origRigFlag := cityFlag, rigFlag
		cityFlag, rigFlag = cityDir, ""
		t.Cleanup(func() { cityFlag, rigFlag = origCityFlag, origRigFlag })

		stubInfraControllerPing(t, 0)
		cfgLoaded, err := loadCityConfigWithoutBuiltinPackRefresh(cityDir, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		var migLog bytes.Buffer
		if rep := migrateInfraClasses(t, cityDir, cfgLoaded, &migLog); rep.Outcome != infraMigrationConverged {
			t.Fatalf("migrateInfraClasses: %s %s", rep.Outcome, migLog.String())
		}
		graphStore, ok := graphClassBinding(cliStorageRoutes(cityDir))
		if !ok || graphStore == nil {
			t.Fatal("expected graph class binding")
		}
		step, err := graphStore.Create(beads.Bead{
			Title: "routed step",
			Type:  "task",
			Metadata: map[string]string{
				beadmeta.RoutedToMetadataKey: "rig/worker-a",
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := graphStore.Close(step.ID); err != nil {
			t.Fatal(err)
		}
		var stdout, stderr bytes.Buffer
		code := doBd([]string{"reopen", step.ID}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("class-owned doBd reopen exit = %d, stderr=%q", code, stderr.String())
		}
		if !strings.Contains(stdout.String(), "still routed to rig/worker-a; not dispatched: sling it") {
			t.Fatalf("class-owned reopen omitted reminder: stdout=%q", stdout.String())
		}
	})
}

func TestT2Codex15ClosedPoolSessionWarningRunsOnExit3(t *testing.T) {
	configureIsolatedRuntimeEnv(t)
	t.Setenv("GC_BEADS", "file")
	t.Setenv("GC_SESSION", "fake")
	stubSlingPoke(t, func(string) error { return nil })

	cityDir := t.TempDir()
	if err := ensureScopedFileStoreLayout(cityDir); err != nil {
		t.Fatal(err)
	}
	if err := ensurePersistedScopeLocalFileStore(cityDir); err != nil {
		t.Fatal(err)
	}
	cityTOML := `[workspace]
name = "t2-warn-city"

[dispatch]
confirm = "on"
claim_bound = "40ms"

[[agent]]
name = "worker"
max_active_sessions = 1
`
	if err := os.WriteFile(filepath.Join(cityDir, "city.toml"), []byte(cityTOML), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(cityDir)
	t.Setenv("GC_CITY", cityDir)
	t.Setenv("GC_CITY_PATH", cityDir)
	origCityFlag := cityFlag
	cityFlag = cityDir
	t.Cleanup(func() { cityFlag = origCityFlag })

	store, err := openCityStoreAt(cityDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = closeBeadStoreHandle(store) }()

	holder, err := store.Create(beads.Bead{
		Type:   sessionpkg.BeadType,
		Labels: []string{sessionpkg.LabelSession},
		Metadata: map[string]string{
			"session_name":          "worker",
			"session_origin":        "unknown",
			"session_name_explicit": "true",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(holder.ID); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	code := cmdSling([]string{"worker", "ship feature"}, false, false, false, "", nil, "", true, false, false, "", false, false, false, "", "", &stdout, &stderr)
	if code != 3 {
		t.Fatalf("cmdSling exit = %d, want 3 (routed, unclaimed); stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	want := fmt.Sprintf("warning: pool \"worker\" cannot create its next session: name \"worker\" is held by closed session bead %s", holder.ID)
	if !strings.Contains(stderr.String(), want) {
		t.Fatalf("closed pool session reservation warning suppressed on exit 3: stderr=%q", stderr.String())
	}
}
