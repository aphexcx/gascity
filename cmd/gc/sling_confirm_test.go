package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	beadslib "github.com/steveyegge/beads"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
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
		MemStore:    beads.NewMemStoreFrom(0, seed, inlineDeps(seed)),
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

// An open blocker refuses the sling before anything is written, whatever else
// keeps the ticket from a worker.
func TestSlingConfirmRefusesABlockedTicketWhateverItsMark(t *testing.T) {
	stubSlingPoke(t, func(string) error { return nil })
	cfg := slingConfirmTestConfig("35ms")
	const refusal = "not slung: t-1 is blocked by t-2 (open)\n"
	shipped := map[string]string{beadmeta.WorkOutcomeMetadataKey: beadmeta.WorkOutcomeShipped, beadmeta.WorkCommitMetadataKey: strings.Repeat("a", 40)}
	for _, tc := range []struct {
		name     string
		meta     map[string]string
		assignee string
		edge     string // the type of t-1's edge to t-2
		inline   bool   // the ticket's row carries its edge
		absent   bool   // t-2 is not in the ticket's store
		offered  bool   // the store has t-1 ready all the same
		met      bool   // the store's own word on t-1 is "not blocked" (bd's projection)
		gaveUp   bool   // t-2 has closed as blocked, which bd's projection does not know
		failed   bool   // t-2 has closed as failed
		closed   bool   // t-1 is closed itself
		force    bool
		reassign bool
		want     string // empty: the ticket is routed
	}{
		{name: "already shipped", meta: shipped, edge: "blocks", inline: true, want: refusal},
		{name: "already shipped, the edge in the store alone", meta: shipped, edge: "blocks", want: refusal},
		{name: "already shipped, taken from its holder", meta: shipped, assignee: "rig/worker-b", edge: "blocks", inline: true, reassign: true, want: refusal},
		{name: "already shipped, behind a gate", meta: shipped, edge: "waits-for", inline: true, want: refusal},
		{name: "no mark", edge: "blocks", inline: true, want: refusal},
		{name: "already shipped, behind a blocker of another store", meta: shipped, edge: "blocks", inline: true, absent: true, want: "not slung: t-1 is blocked by t-2 (could not be read)\n"},
		{name: "a blocker the store counts as met", edge: "blocks", inline: true, offered: true},
		{name: "a gate the store has opened", edge: "waits-for", inline: true, offered: true},
		{name: "already shipped, forced", meta: shipped, edge: "blocks", inline: true, force: true},
		{name: "already shipped, taken up again behind a blocker the store counts as met", meta: shipped, edge: "blocks", inline: true, met: true, reassign: true},
		{name: "closed, behind a blocker the store counts as met", edge: "blocks", inline: true, met: true, closed: true, want: refusal},
		{name: "a blocker that failed, in the store's edges alone", edge: "blocks", failed: true},
		{name: "a blocker that failed", edge: "blocks", inline: true, failed: true, want: "not slung: t-1 is blocked by t-2 (closed, failed)\n"},
		{name: "already shipped, taken up again behind a blocker that gave up", meta: shipped, edge: "blocks", inline: true, met: true, gaveUp: true, reassign: true, want: "not slung: t-1 is blocked by t-2 (closed, gc.work_outcome blocked)\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			edges := []beads.Dep{{IssueID: "t-1", DependsOnID: "t-2", Type: tc.edge}}
			ticket := beads.Bead{ID: "t-1", Title: "ticket", Type: "task", Status: "open", Assignee: tc.assignee, Metadata: maps.Clone(tc.meta)}
			if tc.met {
				ticket.IsBlocked = new(bool)
			}
			if tc.closed {
				ticket.Status = "closed"
			}
			if tc.inline {
				ticket.Dependencies = edges
			}
			seed := []beads.Bead{ticket}
			if !tc.absent {
				seed = append(seed, beads.Bead{ID: "t-2", Title: "blocker", Type: "task", Status: "open"})
			}
			if tc.gaveUp {
				seed[1].Status, seed[1].Metadata = "closed", map[string]string{beadmeta.WorkOutcomeMetadataKey: beadmeta.WorkOutcomeBlocked}
			}
			if tc.failed {
				seed[1].Status, seed[1].Metadata = "closed", map[string]string{beadmeta.OutcomeMetadataKey: "fail"}
			}
			mem := beads.NewMemStoreFrom(10, seed, edges)
			var store beads.Store = mem
			if tc.offered {
				store = &offeringStore{MemStore: mem, offers: []string{"t-1"}}
			}
			rows := func() []beads.Bead {
				all, err := mem.List(beads.ListQuery{AllowScan: true, IncludeClosed: true, TierMode: beads.TierBoth})
				if err != nil {
					t.Fatal(err)
				}
				return all
			}
			before := rows()
			deps, stdout, stderr := makeSlingConfirmDeps(t, cfg, store)
			opts := testOpts(cfg.Agents[0], "t-1")
			opts.Force, opts.Reassign = tc.force, tc.reassign
			code := doSling(opts, deps, store, stdout, stderr)

			if tc.want == "" {
				assertStoreRoutedTo(t, store, "t-1", "rig/worker-a")
				return
			}
			if code != 2 || stdout.String() != tc.want {
				t.Errorf("gc sling = %d, %q; want 2 and %q; stderr=%q", code, stdout.String(), tc.want, stderr.String())
			}
			if after := rows(); !reflect.DeepEqual(after, before) {
				t.Errorf("the store after a refused sling =\n%+v\nwant it unchanged:\n%+v", after, before)
			}
		})
	}
}

// gatedStorage is the storage behind a native Dolt store. It judges an edge as bd
// does: a waits-for edge keeps a ticket back while its target has a child that is
// not done, whatever the target's own status is, and a pinned blocker keeps nothing
// back. A row says nothing of that, as bd's do not.
type gatedStorage struct {
	*wispStepNativeStorage
	blockedErr error // the store cannot say what it keeps back
}

func (s *gatedStorage) row(id string) *beadslib.Issue {
	for _, issue := range s.issues {
		if issue.ID == id {
			return issue
		}
	}
	return nil
}

// keepsBack is bd's is_blocked: a ticket has a reason of its own, or its parent
// hands one down. bd sets it on no closed or pinned row.
func (s *gatedStorage) keepsBack(id string) bool {
	return gatedActive(s.row(id)) && (len(s.reasons(id)) > 0 || slices.ContainsFunc(s.parents(id), s.handsDown))
}

func gatedActive(issue *beadslib.Issue) bool {
	return issue.Status != beadslib.StatusClosed && issue.Status != beadslib.Status("pinned")
}

// reasons are the targets of a ticket's own edges that keep it back. A blocker the
// store has no row for is none.
func (s *gatedStorage) reasons(id string) []string {
	var targets []string
	for _, dep := range s.row(id).Dependencies {
		target := s.row(dep.DependsOnID)
		var keeps bool
		switch dep.Type {
		case beadslib.DepBlocks, beadslib.DependencyType("conditional-blocks"):
			keeps = target != nil && gatedActive(target)
		case beadslib.DependencyType("waits-for"):
			var open, closed bool
			for _, child := range s.issues {
				if slices.Contains(s.parents(child.ID), dep.DependsOnID) {
					open, closed = open || gatedActive(child), closed || child.Status == beadslib.StatusClosed
				}
			}
			keeps = open && (!closed || gatedUnquoted(dep.Metadata, "gate") != "any-children") ||
				target != nil && gatedActive(target) && gatedUnquoted(dep.Metadata, "also_blocks") == "true"
		}
		if keeps {
			targets = append(targets, dep.DependsOnID)
		}
	}
	return targets
}

// gatedUnquoted is JSON_UNQUOTE(JSON_EXTRACT(metadata, '$.key')), by which bd's SQL reads
// a gate (waitsForGateBlockedSQL): a true and the text "true" are one, and a key counts
// in its own spelling alone.
func gatedUnquoted(metadata, key string) string {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(cmp.Or(metadata, "{}")), &fields); err != nil {
		return ""
	}
	var text string
	if err := json.Unmarshal(fields[key], &text); err == nil {
		return text
	}
	return string(fields[key])
}

func (s *gatedStorage) parents(id string) []string {
	var parents []string
	for _, dep := range s.row(id).Dependencies {
		if dep.Type == beadslib.DepParentChild && s.row(dep.DependsOnID) != nil {
			parents = append(parents, dep.DependsOnID)
		}
	}
	return parents
}

// handsDown reports whether a parent keeps its children back: something outside its
// own subtree holds it, or its own parent hands a hold down.
func (s *gatedStorage) handsDown(parent string) bool {
	var below func(id string) bool
	below = func(id string) bool {
		return s.row(id) != nil && slices.ContainsFunc(s.parents(id), func(up string) bool { return up == parent || below(up) })
	}
	return gatedActive(s.row(parent)) &&
		(slices.ContainsFunc(s.reasons(parent), func(target string) bool { return !below(target) }) || slices.ContainsFunc(s.parents(parent), s.handsDown))
}

func (s *gatedStorage) GetReadyWork(context.Context, beadslib.WorkFilter) ([]*beadslib.Issue, error) {
	var ready []*beadslib.Issue
	for _, issue := range s.issues {
		if issue.Status == beadslib.StatusOpen && !s.keepsBack(issue.ID) {
			ready = append(ready, issue)
		}
	}
	return ready, nil
}

func (s *gatedStorage) IsBlocked(_ context.Context, id string) (bool, []string, error) { //nolint:unparam // beads.BlockedQuerier sets the signature
	return s.keepsBack(id), nil, s.blockedErr
}

func (s *gatedStorage) IsBlockedBatch(_ context.Context, ids []string) (map[string]bool, error) {
	blocked := make(map[string]bool, len(ids))
	for _, id := range ids {
		if s.row(id) != nil {
			blocked[id] = s.keepsBack(id)
		}
	}
	return blocked, s.blockedErr
}

func (s *gatedStorage) GetDependenciesWithMetadata(_ context.Context, id string) ([]*beadslib.IssueWithDependencyMetadata, error) {
	var out []*beadslib.IssueWithDependencyMetadata
	for _, dep := range s.row(id).Dependencies {
		if target := s.row(dep.DependsOnID); target != nil {
			out = append(out, &beadslib.IssueWithDependencyMetadata{Issue: *target, DependencyType: dep.Type})
		}
	}
	return out, nil
}

func (s *gatedStorage) GetIssue(_ context.Context, id string) (*beadslib.Issue, error) {
	return s.row(id), nil
}

func (s *gatedStorage) UpdateIssue(_ context.Context, id string, updates map[string]any, _ string) error {
	issue := s.row(id)
	for field, value := range updates {
		switch field {
		case "assignee":
			issue.Assignee = value.(string)
		case "status":
			issue.Status = beadslib.Status(value.(string))
		case "metadata":
			issue.Metadata = value.(json.RawMessage)
		default:
			return fmt.Errorf("a sling writes %s", field)
		}
	}
	return nil
}

func (s *gatedStorage) UpdateIssueChecked(ctx context.Context, id string, updates map[string]any, actor string, _ beadslib.UpdateIssueOptions) error {
	return s.UpdateIssue(ctx, id, updates, actor)
}

func (s *gatedStorage) RunInTransaction(_ context.Context, _ string, fn func(beadslib.Transaction) error) error {
	return fn(gatedTransaction{storage: s})
}

type gatedTransaction struct {
	beadslib.Transaction
	storage *gatedStorage
}

func (tx gatedTransaction) GetIssue(ctx context.Context, id string) (*beadslib.Issue, error) {
	return tx.storage.GetIssue(ctx, id)
}

func (tx gatedTransaction) UpdateIssue(ctx context.Context, id string, updates map[string]any, actor string) error {
	return tx.storage.UpdateIssue(ctx, id, updates, actor)
}

// Only the store can say whether a gate is open or a pinned blocker is met, and it
// says so of a ticket too that another mark keeps out of its ready list.
func TestSlingConfirmLetsAGateThroughThatTheStoreHasOpened(t *testing.T) {
	stubSlingPoke(t, func(string) error { return nil })
	shipped := `{"` + beadmeta.WorkOutcomeMetadataKey + `":"` + beadmeta.WorkOutcomeShipped + `","` + beadmeta.WorkCommitMetadataKey + `":"` + strings.Repeat("a", 40) + `"}`
	later := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	type edges = map[string]beadslib.DependencyType // of the ticket, by their targets
	gate, plain := edges{"t-2": beadslib.DependencyType("waits-for")}, edges{"t-2": beadslib.DepBlocks}
	const (
		open, closed, pinned = beadslib.StatusOpen, beadslib.StatusClosed, beadslib.Status("pinned")
		refusal              = "not slung: t-1 is blocked by t-2 (open)\n"
	)
	deferral := "not slung: t-1 is deferred until " + later.Format(time.RFC3339) + "\n"
	for _, tc := range []struct {
		name    string
		meta    string
		until   *time.Time
		status  beadslib.Status // of the ticket, open where it says none
		blocker beadslib.Status // of t-2
		child   beadslib.Status // of the one ticket below t-2
		edges   edges
		err     error
		want    string // empty: the ticket is routed
	}{
		{name: "shipped, the gate is open", meta: shipped, blocker: open, child: closed, edges: gate},
		{name: "shipped, the gate is shut", meta: shipped, blocker: open, child: open, edges: gate, want: refusal},
		{name: "no mark, the gate is open", blocker: open, child: closed, edges: gate},
		{name: "no mark, the gate is shut", blocker: open, child: open, edges: gate, want: refusal},
		{name: "marked blocked by hand, the gate is open", status: "blocked", blocker: open, child: closed, edges: gate},
		{name: "marked blocked by hand, the gate is shut", status: "blocked", blocker: open, child: open, edges: gate, want: refusal},
		{name: "marked blocked by hand, the blocker is pinned", status: "blocked", blocker: pinned, child: closed, edges: plain},
		{name: "marked blocked by hand, the blocker is open", status: "blocked", blocker: open, child: closed, edges: plain, want: refusal},
		{name: "pinned itself, the blocker is open", status: pinned, blocker: open, child: closed, edges: plain, want: refusal},
		{name: "pinned itself and shipped, the blocker is open", meta: shipped, status: pinned, blocker: open, child: closed, edges: plain, want: refusal},
		{name: "deferred, the gate is open", until: &later, blocker: open, child: closed, edges: gate, want: deferral},
		{name: "shipped, the blocker is pinned", meta: shipped, blocker: pinned, child: closed, edges: plain},
		{name: "deferred, the blocker is pinned", until: &later, blocker: pinned, child: closed, edges: plain, want: deferral},
		{name: "shipped, the blocker is open", meta: shipped, blocker: open, child: closed, edges: plain, want: refusal},
		{
			name: "shipped, a plain blocker beside an open gate", meta: shipped, blocker: open, child: closed,
			edges: edges{"t-2": beadslib.DependencyType("waits-for"), "t-4": beadslib.DepBlocks}, want: "not slung: t-1 is blocked by t-4 (open)\n",
		},
		{
			name: "shipped, the store cannot say", meta: shipped, blocker: open, child: closed, edges: gate, err: errors.New("the read was cut off"),
			want: "not slung: t-1 is blocked by t-2 (open); whether its store counts that as met could not be read: native ready projection: the read was cut off\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			made := time.Now().UTC().Add(-time.Hour)
			issue := func(id string, status beadslib.Status, on edges) *beadslib.Issue {
				row := &beadslib.Issue{ID: id, Title: id, IssueType: beadslib.TypeTask, Status: status, Priority: 2, CreatedAt: made, UpdatedAt: made}
				for _, target := range slices.Sorted(maps.Keys(on)) {
					row.Dependencies = append(row.Dependencies, &beadslib.Dependency{IssueID: id, DependsOnID: target, Type: on[target]})
				}
				return row
			}
			ticket := issue("t-1", cmp.Or(tc.status, open), tc.edges)
			ticket.Metadata, ticket.DeferUntil = json.RawMessage(tc.meta), tc.until
			storage := &gatedStorage{blockedErr: tc.err, wispStepNativeStorage: &wispStepNativeStorage{issues: []*beadslib.Issue{
				ticket, issue("t-2", tc.blocker, nil), issue("t-3", tc.child, edges{"t-2": beadslib.DepParentChild}), issue("t-4", open, nil),
			}}}
			cfg := slingConfirmTestConfig("35ms")
			store := wrapStoreWithBeadPolicies(beads.NewNativeDoltStoreWithStorage(storage, "test"), cfg)
			if b, err := store.Get("t-1"); err != nil || b.IsBlocked != nil {
				t.Fatalf("the ticket's row = %+v, %v; want one that says nothing of its edges", b, err)
			}
			rows := func() string {
				all, err := json.Marshal(storage.issues)
				if err != nil {
					t.Fatal(err)
				}
				return string(all)
			}
			before := rows()
			deps, stdout, stderr := makeSlingConfirmDeps(t, cfg, store)
			opts := testOpts(cfg.Agents[0], "t-1")
			opts.Reassign, opts.NoConvoy = true, true
			code := doSling(opts, deps, store, stdout, stderr)

			if tc.want == "" {
				if b, err := store.Get("t-1"); err != nil || b.Metadata[beadmeta.RoutedToMetadataKey] != "rig/worker-a" {
					t.Errorf("gc sling --reassign = %d, %q %q; the ticket = %+v, %v; want it routed to rig/worker-a", code, stdout.String(), stderr.String(), b, err)
				}
				return
			}
			if code != 2 || stdout.String() != tc.want {
				t.Errorf("gc sling --reassign = %d, %q %q; want 2 and %q", code, stdout.String(), stderr.String(), tc.want)
			}
			if after := rows(); after != before {
				t.Errorf("the store after a refused sling =\n%s\nwant it unchanged:\n%s", after, before)
			}
		})
	}
}

// gatedBd is the bd command over the rows of a gatedStorage, in its embedded mode. Like
// bd it refuses the sql verb there; its blocked list leaves out a ticket none of whose
// blockers it can name, which are the ones neither closed nor pinned, or else a parent
// (GetBlockedIssuesInTx in the linked library's internal/storage/issueops/blocked.go);
// and show and dep list name no blocker without a row (internal/workapi/detail.go,
// cmd/bd/dep.go), where list has every edge as it is stored.
type gatedBd struct {
	*gatedStorage
	failsOnce map[string]bool // the commands that fail when they are first given
}

func newGatedBdStore(t *testing.T, bd gatedBd) *beads.BdStore {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".beads"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".beads", "metadata.json"), []byte(`{"backend":"dolt","dolt_mode":"embedded"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return beads.NewBdStore(dir, bd.run)
}

func (bd gatedBd) run(_, _ string, args ...string) ([]byte, error) {
	args = slices.DeleteFunc(slices.Clone(args), func(arg string) bool { return arg == "--readonly" || arg == "--json" })
	command := strings.Join(args, " ")
	if bd.failsOnce[command] {
		delete(bd.failsOnce, command)
		return nil, errors.New("the read was cut off")
	}
	flag := func(name string) (string, bool) {
		for i, arg := range args {
			if value, ok := strings.CutPrefix(arg, name+"="); ok {
				return value, true
			}
			if arg == name && i+1 < len(args) {
				return args[i+1], true
			}
		}
		return "", false
	}
	pick := func(keep func(*beadslib.Issue) bool) ([]byte, error) {
		return json.Marshal(slices.DeleteFunc(slices.Clone(bd.issues), func(issue *beadslib.Issue) bool { return !keep(issue) }))
	}
	switch args[0] {
	case "version":
		return []byte("bd version 1.4.0"), nil
	case "sql":
		return nil, errors.New("'bd sql' is not yet supported in embedded mode")
	case "query": // the wisps
		return []byte("[]"), nil
	case "list":
		ids, byID := flag("--id")
		parent, below := flag("--parent")
		status, inState := flag("--status")
		return pick(func(issue *beadslib.Issue) bool {
			return (!byID || slices.Contains(strings.Split(ids, ","), issue.ID)) &&
				(!below || slices.Contains(bd.parents(issue.ID), parent)) && (!inState || string(issue.Status) == status)
		})
	case "ready":
		return pick(func(issue *beadslib.Issue) bool {
			return issue.Status == beadslib.StatusOpen && !bd.keepsBack(issue.ID)
		})
	case "blocked":
		return pick(func(issue *beadslib.Issue) bool {
			return bd.keepsBack(issue.ID) && (len(bd.parents(issue.ID)) > 0 || slices.ContainsFunc(issue.Dependencies, func(dep *beadslib.Dependency) bool {
				target := bd.row(dep.DependsOnID)
				return dep.Type != beadslib.DepParentChild && target != nil && gatedActive(target)
			}))
		})
	case "show":
		return bd.show(args[len(args)-1])
	case "dep":
		var near []map[string]any
		for _, dep := range bd.row(args[2]).Dependencies {
			if target := bd.row(dep.DependsOnID); target != nil {
				near = append(near, map[string]any{"id": target.ID, "title": target.Title, "status": target.Status, "issue_type": target.IssueType, "dependency_type": dep.Type})
			}
		}
		return json.Marshal(near)
	case "update":
		return bd.update(args[1:])
	}
	return nil, fmt.Errorf("not expected: bd %s", command)
}

func (bd gatedBd) show(id string) ([]byte, error) {
	if bd.row(id) == nil {
		return nil, errors.New("no issue found matching " + id)
	}
	row, near := *bd.row(id), []map[string]any{}
	for _, dep := range row.Dependencies {
		if target := bd.row(dep.DependsOnID); target != nil {
			near = append(near, map[string]any{"id": target.ID, "dependency_type": dep.Type})
		}
	}
	row.Dependencies = nil
	raw, err := json.Marshal(row)
	if err != nil {
		return nil, err
	}
	var shown map[string]any
	if err := json.Unmarshal(raw, &shown); err != nil {
		return nil, err
	}
	shown["dependencies"] = near
	return json.Marshal([]any{shown})
}

func (bd gatedBd) update(args []string) ([]byte, error) {
	var issue *beadslib.Issue
	meta := map[string]any{}
	for i := 0; i < len(args); i++ {
		if row := bd.row(args[i]); row != nil {
			issue = row
			if len(row.Metadata) > 0 {
				if err := json.Unmarshal(row.Metadata, &meta); err != nil {
					return nil, err
				}
			}
		}
	}
	if issue == nil {
		return nil, fmt.Errorf("not expected: bd update %q", args)
	}
	for i := 0; i+1 < len(args); i++ {
		switch args[i] {
		case "--set-metadata":
			key, value, _ := strings.Cut(args[i+1], "=")
			meta[key] = value
		case "--status":
			issue.Status = beadslib.Status(args[i+1])
		case "--assignee":
			issue.Assignee = args[i+1]
		}
	}
	raw, err := json.Marshal(meta)
	if err != nil {
		return nil, err
	}
	issue.Metadata = raw
	return bd.show(issue.ID)
}

func gatedIssue(id string, status beadslib.Status, edges ...*beadslib.Dependency) *beadslib.Issue {
	made := time.Now().UTC().Add(-time.Hour)
	for _, dep := range edges {
		dep.IssueID = id
	}
	return &beadslib.Issue{ID: id, Title: id, IssueType: beadslib.TypeTask, Status: status, Priority: 2, CreatedAt: made, UpdatedAt: made, Dependencies: edges}
}

func gatedEdge(typ beadslib.DependencyType, target, metadata string) *beadslib.Dependency {
	return &beadslib.Dependency{DependsOnID: target, Type: typ, Metadata: metadata}
}

// The store's word on a ticket covers all of it, its parents included. A sling needs
// it of each edge: a gate that is shut keeps the ticket back whatever its spawner is,
// one that is open does not for a parent that is held, and a blocker of another store
// is none that the store has judged.
func TestSlingConfirmJudgesEachEdgeOfATicketAlone(t *testing.T) {
	stubSlingPoke(t, func(string) error { return nil })
	const (
		open, closed, pinned = beadslib.StatusOpen, beadslib.StatusClosed, beadslib.Status("pinned")
		waitsFor             = beadslib.DependencyType("waits-for")
		shut                 = "not slung: t-1 is blocked by t-2 (closed, but its child t-3 is open)\n"
		held                 = "NOT CLAIMABLE: t-1 is blocked by t-6 (open task t-7)\n"
		heldAtGate           = "NOT CLAIMABLE: t-1 is blocked by t-6 (open), which is held by t-7 (open)\n"
	)
	shipped := `{"` + beadmeta.WorkOutcomeMetadataKey + `":"` + beadmeta.WorkOutcomeShipped + `","` + beadmeta.WorkCommitMetadataKey + `":"` + strings.Repeat("a", 40) +
		`","` + beadmeta.SessionIDMetadataKey + `":"sess-old"}`
	type edges = []*beadslib.Dependency
	type rows = []*beadslib.Issue
	gate := func(metadata string) *beadslib.Dependency { return gatedEdge(waitsFor, "t-2", metadata) }
	under := func(parent string) *beadslib.Dependency { return gatedEdge(beadslib.DepParentChild, parent, "") }
	on := func(blocker string) *beadslib.Dependency { return gatedEdge(beadslib.DepBlocks, blocker, "") }
	// t-6 is a parent that waits on t-7.
	heldParent := func(more ...*beadslib.Issue) rows {
		return append(rows{gatedIssue("t-6", open, on("t-7")), gatedIssue("t-7", open)}, more...)
	}
	parentAtGate := func(more ...*beadslib.Issue) rows {
		return append(rows{gatedIssue("t-6", open, gatedEdge(waitsFor, "t-7", "")), gatedIssue("t-7", open), gatedIssue("t-8", open, under("t-7"))}, more...)
	}
	for _, tc := range []struct {
		name     string
		meta     string
		status   beadslib.Status // of the ticket, open where it says none
		edges    edges           // of the ticket
		rows     rows
		reassign bool
		want     string // the refusal, empty when the ticket is routed
		after    string // what the sling says of a routed ticket, where a parent holds it
	}{
		{name: "a shut gate, its spawner has closed", edges: edges{gate("")}, rows: rows{gatedIssue("t-2", closed), gatedIssue("t-3", open, under("t-2"))}, want: shut},
		{name: "a shut gate, its spawner has closed, shipped", meta: shipped, reassign: true, edges: edges{gate("")}, rows: rows{gatedIssue("t-2", closed), gatedIssue("t-3", open, under("t-2"))}, want: shut},
		{name: "an open gate, its spawner has closed", edges: edges{gate("")}, rows: rows{gatedIssue("t-2", closed), gatedIssue("t-3", closed, under("t-2"))}},
		{name: "an open gate, its spawner has closed, shipped", meta: shipped, reassign: true, edges: edges{gate("")}, rows: rows{gatedIssue("t-2", closed), gatedIssue("t-3", closed, under("t-2"))}},
		{
			name: "a gate that one child opens, its spawner has closed, shipped", meta: shipped, reassign: true, edges: edges{gate(`{"gate":"any-children"}`)},
			rows: rows{gatedIssue("t-2", closed), gatedIssue("t-3", open, under("t-2")), gatedIssue("t-4", closed, under("t-2"))},
		},
		{
			name: "a gate that one child opens and none has", edges: edges{gate(`{"gate":"any-children"}`)},
			rows: rows{gatedIssue("t-2", closed), gatedIssue("t-3", open, under("t-2")), gatedIssue("t-4", pinned, under("t-2"))}, want: shut,
		},
		{
			name: "a gate that waits for its spawner too", edges: edges{gate(`{"gate":"all-children","also_blocks":true}`)},
			rows: rows{gatedIssue("t-2", open), gatedIssue("t-3", closed, under("t-2"))}, want: "not slung: t-1 is blocked by t-2 (open)\n",
		},
		{
			name: "a gate that waits for its spawner too, by a text", edges: edges{gate(`{"also_blocks":"true"}`)},
			rows: rows{gatedIssue("t-2", open), gatedIssue("t-3", closed, under("t-2"))}, want: "not slung: t-1 is blocked by t-2 (open)\n",
		},
		{
			name: "a gate that waits for its spawner too, by a text, shipped", meta: shipped, reassign: true, edges: edges{gate(`{"also_blocks":"true"}`)},
			rows: rows{gatedIssue("t-2", open), gatedIssue("t-3", closed, under("t-2"))}, want: "not slung: t-1 is blocked by t-2 (open)\n",
		},
		{
			name: "a gate that one child has opened and that waits for its spawner too, by a text", edges: edges{gate(`{"gate":"any-children","also_blocks":"true"}`)},
			rows: rows{gatedIssue("t-2", open), gatedIssue("t-3", open, under("t-2")), gatedIssue("t-4", closed, under("t-2"))}, want: "not slung: t-1 is blocked by t-2 (open)\n",
		},
		{
			name: "a gate that one child has opened and that waits for its spawner too, by a text, shipped", meta: shipped, reassign: true,
			edges: edges{gate(`{"gate":"any-children","also_blocks":"true"}`)},
			rows:  rows{gatedIssue("t-2", open), gatedIssue("t-3", open, under("t-2")), gatedIssue("t-4", closed, under("t-2"))}, want: "not slung: t-1 is blocked by t-2 (open)\n",
		},
		{
			name: "a gate whose metadata is not JSON, shipped", meta: shipped, reassign: true, edges: edges{gate("not JSON")},
			rows: rows{gatedIssue("t-2", open), gatedIssue("t-3", closed, under("t-2"))},
			want: "not slung: t-1 is blocked by t-2 (open); whether its store counts that as met could not be read: reading the gate of t-1 on t-2: its metadata is not JSON\n",
		},
		{name: "an open gate under a held parent", edges: edges{gate(""), under("t-6")}, rows: heldParent(gatedIssue("t-2", open), gatedIssue("t-3", closed, under("t-2"))), after: held},
		{
			name: "an open gate under a held parent, shipped", meta: shipped, reassign: true, edges: edges{gate(""), under("t-6")},
			rows: heldParent(gatedIssue("t-2", open), gatedIssue("t-3", closed, under("t-2"))), after: held,
		},
		{
			name: "an open gate under a held parent, marked blocked by hand", status: "blocked", reassign: true, edges: edges{gate(""), under("t-6")},
			rows: heldParent(gatedIssue("t-2", open), gatedIssue("t-3", closed, under("t-2"))), after: held,
		},
		{name: "no edge but a held parent", edges: edges{under("t-6")}, rows: heldParent(), after: held},
		{name: "an open gate under a parent at a shut gate", edges: edges{gate(""), under("t-6")}, rows: parentAtGate(gatedIssue("t-2", open), gatedIssue("t-3", closed, under("t-2"))), after: heldAtGate},
		{
			name: "an open gate under a parent at a shut gate, its spawner has closed", edges: edges{gate(""), under("t-6")},
			rows: parentAtGate(gatedIssue("t-2", closed), gatedIssue("t-3", closed, under("t-2"))), after: heldAtGate,
		},
		{name: "no edge but a parent at a shut gate", edges: edges{under("t-6")}, rows: parentAtGate(), after: heldAtGate},
		{name: "a pinned blocker under a held parent", edges: edges{on("t-2"), under("t-6")}, rows: heldParent(gatedIssue("t-2", pinned))},
		{
			name: "a shut gate under a held parent", edges: edges{gate(""), under("t-6")},
			rows: heldParent(gatedIssue("t-2", open), gatedIssue("t-3", open, under("t-2"))), want: "not slung: t-1 is blocked by t-2 (open)\n",
		},
		{name: "a blocker of another store, shipped", meta: shipped, reassign: true, edges: edges{on("other-9")}, want: "not slung: t-1 is blocked by other-9 (could not be read)\n"},
		{name: "a blocker of another store, marked blocked by hand", status: "blocked", edges: edges{on("other-9")}, want: "not slung: t-1 is blocked by other-9 (could not be read)\n"},
		{
			name: "a blocker of another store under a held parent", edges: edges{on("other-9"), under("t-6")},
			rows: heldParent(), want: "not slung: t-1 is blocked by other-9 (could not be read)\n",
		},
		{name: "a blocker of another store, which the store leaves out of its word", edges: edges{on("other-9")}, want: "not slung: t-1 is blocked by other-9 (could not be read)\n"},
		{
			name: "a blocker of another store beside one that is done", edges: edges{on("t-2"), on("other-9")},
			rows: rows{gatedIssue("t-2", closed)}, want: "not slung: t-1 is blocked by other-9 (could not be read)\n",
		},
		{
			name: "a conditional blocker of another store, which the store leaves out of its word", edges: edges{gatedEdge(beadslib.DependencyType("conditional-blocks"), "other-9", "")},
			want: "not slung: t-1 is blocked by other-9 (could not be read)\n",
		},
		{name: "a pinned blocker, shipped", meta: shipped, reassign: true, edges: edges{on("t-2")}, rows: rows{gatedIssue("t-2", pinned)}},
		{name: "a pinned blocker", edges: edges{on("t-2")}, rows: rows{gatedIssue("t-2", pinned)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ticket := gatedIssue("t-1", cmp.Or(tc.status, open), tc.edges...)
			ticket.Metadata = json.RawMessage(tc.meta)
			if tc.reassign {
				ticket.Assignee = "rig/worker-b"
			}
			storage := &gatedStorage{wispStepNativeStorage: &wispStepNativeStorage{issues: append(rows{ticket}, tc.rows...)}}
			cfg := slingConfirmTestConfig("35ms")
			store := wrapStoreWithBeadPolicies(beads.NewNativeDoltStoreWithStorage(storage, "test"), cfg)
			stored := func() string {
				all, err := json.Marshal(storage.issues)
				if err != nil {
					t.Fatal(err)
				}
				return string(all)
			}
			before := stored()
			defer setSlingConfirmFlags(false, true)()
			deps, stdout, stderr := makeSlingConfirmDeps(t, cfg, store)
			opts := testOpts(cfg.Agents[0], "t-1")
			opts.Reassign, opts.NoConvoy = tc.reassign, true
			code := doSling(opts, deps, store, stdout, stderr)

			if tc.want != "" {
				if code != 2 || stdout.String() != tc.want {
					t.Errorf("gc sling = %d, %q %q; want 2 and %q", code, stdout.String(), stderr.String(), tc.want)
				}
				if after := stored(); after != before {
					t.Errorf("the store after a refused sling =\n%s\nwant it unchanged:\n%s", after, before)
				}
				return
			}
			if b, err := store.Get("t-1"); err != nil || b.Metadata[beadmeta.RoutedToMetadataKey] != "rig/worker-a" {
				t.Errorf("gc sling = %d, %q %q; the ticket = %+v, %v; want it routed to rig/worker-a", code, stdout.String(), stderr.String(), b, err)
			}
			if tc.after != "" && (code != slingExitNotClaimable || !strings.Contains(stdout.String(), tc.after)) {
				t.Errorf("gc sling = %d, %q %q; want %d and %q", code, stdout.String(), stderr.String(), slingExitNotClaimable, tc.after)
			}
		})
	}
}

// What bd leaves out of an answer says nothing: a blocker that show and dep list do not
// name, a read that failed, and a gate that keeps a ticket or its parent back without a
// line in bd's blocked list.
func TestSlingConfirmTakesNoSilenceOfBdForAnAnswer(t *testing.T) {
	stubSlingPoke(t, func(string) error { return nil })
	const (
		open, closed, pinned = beadslib.StatusOpen, beadslib.StatusClosed, beadslib.Status("pinned")
		waitsFor             = beadslib.DependencyType("waits-for")
		foreign              = "not slung: t-1 is blocked by other-9 (could not be read)\n"
		unread               = "not slung: t-1 may be blocked: its dependencies could not be read: "
	)
	shipped := `{"` + beadmeta.WorkOutcomeMetadataKey + `":"` + beadmeta.WorkOutcomeShipped + `","` + beadmeta.WorkCommitMetadataKey + `":"` + strings.Repeat("a", 40) +
		`","` + beadmeta.SessionIDMetadataKey + `":"sess-old"}`
	type edges = []*beadslib.Dependency
	type rows = []*beadslib.Issue
	on := func(blocker string) *beadslib.Dependency { return gatedEdge(beadslib.DepBlocks, blocker, "") }
	gate := func(spawner string) *beadslib.Dependency { return gatedEdge(waitsFor, spawner, "") }
	under := func(parent string) *beadslib.Dependency { return gatedEdge(beadslib.DepParentChild, parent, "") }
	edgesOfTicket := []string{"dep list t-1", "list --all --include-infra --include-gates --include-templates --limit 0 --id t-1"}
	asleep := makeDispatchSessionBead("sess-a", "rig/worker-a", "asleep", nil)
	for _, tc := range []struct {
		name     string
		meta     string
		reassign bool
		edges    edges // of the ticket
		rows     rows
		fails    []string // the commands that fail once
		want     string   // how the refusal begins, empty when the ticket is routed
		after    string   // what the sling says of a routed ticket that a parent holds
	}{
		{name: "a blocker of another store", edges: edges{on("other-9")}, want: foreign},
		{name: "a blocker of another store, shipped", meta: shipped, reassign: true, edges: edges{on("other-9")}, want: foreign},
		{name: "a blocker of another store beside one that is done", edges: edges{on("other-9"), on("t-2")}, rows: rows{gatedIssue("t-2", closed)}, want: foreign},
		{
			name: "a blocker of another store beside one that is done, shipped", meta: shipped, reassign: true,
			edges: edges{on("other-9"), on("t-2")}, rows: rows{gatedIssue("t-2", closed)}, want: foreign,
		},
		{name: "a blocker of another store, and a read of the edges that failed", edges: edges{on("other-9")}, fails: edgesOfTicket, want: unread},
		{name: "a blocker of another store, and a read of the edges that failed, shipped", meta: shipped, reassign: true, edges: edges{on("other-9")}, fails: edgesOfTicket, want: unread},
		{name: "no edge, and a read of the edges that failed", fails: edgesOfTicket, want: unread},
		{name: "no edge", meta: shipped, reassign: true},
		{name: "a blocker that is done, shipped", meta: shipped, reassign: true, edges: edges{on("t-2")}, rows: rows{gatedIssue("t-2", closed)}},
		{name: "a pinned blocker", edges: edges{on("t-2")}, rows: rows{gatedIssue("t-2", pinned)}},
		{name: "a pinned blocker, shipped", meta: shipped, reassign: true, edges: edges{on("t-2")}, rows: rows{gatedIssue("t-2", pinned)}},
		{
			name: "a shut gate, its spawner is pinned", edges: edges{gate("t-2")},
			rows: rows{gatedIssue("t-2", pinned), gatedIssue("t-3", open, under("t-2"))}, want: "not slung: t-1 is blocked by t-2 (open)\n",
		},
		{
			name: "a shut gate, its spawner is pinned, shipped", meta: shipped, reassign: true, edges: edges{gate("t-2")},
			rows: rows{gatedIssue("t-2", pinned), gatedIssue("t-3", open, under("t-2"))}, want: "not slung: t-1 is blocked by t-2 (open)\n",
		},
		{name: "an open gate, its spawner is pinned, shipped", meta: shipped, reassign: true, edges: edges{gate("t-2")}, rows: rows{gatedIssue("t-2", pinned), gatedIssue("t-3", closed, under("t-2"))}},
		{
			name: "an open gate under a parent at a gate whose spawner has closed", edges: edges{gate("t-2"), under("t-6")},
			rows: rows{
				gatedIssue("t-2", open), gatedIssue("t-3", closed, under("t-2")),
				gatedIssue("t-6", open, gate("t-7")), gatedIssue("t-7", closed), gatedIssue("t-8", open, under("t-7")),
			},
			after: "NOT CLAIMABLE: t-1 is blocked by t-6 (open), which is held by t-7 (closed, but its child t-8 is open)\n",
		},
		{
			name: "an open gate under a parent whose own parent is at such a gate", edges: edges{gate("t-2"), under("t-5")},
			rows: rows{
				gatedIssue("t-2", open), gatedIssue("t-3", closed, under("t-2")), gatedIssue("t-5", open, under("t-6")),
				gatedIssue("t-6", open, gate("t-7")), gatedIssue("t-7", closed), gatedIssue("t-8", open, under("t-7")),
			},
			after: "NOT CLAIMABLE: t-1 is blocked by t-5 (open), which is held by t-7 (closed, but its child t-8 is open)\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ticket := gatedIssue("t-1", open, tc.edges...)
			ticket.Metadata = json.RawMessage(tc.meta)
			if tc.reassign {
				ticket.Assignee = "rig/worker-b"
			}
			session := gatedIssue(asleep.ID, open)
			session.IssueType, session.Labels = "session", asleep.Labels
			var err error
			if session.Metadata, err = json.Marshal(asleep.Metadata); err != nil {
				t.Fatal(err)
			}
			storage := &gatedStorage{wispStepNativeStorage: &wispStepNativeStorage{issues: append(rows{ticket, session}, tc.rows...)}}
			cfg := slingConfirmTestConfig("35ms")
			failsOnce := map[string]bool{}
			for _, command := range tc.fails {
				failsOnce[command] = true
			}
			store := wrapStoreWithBeadPolicies(newGatedBdStore(t, gatedBd{gatedStorage: storage, failsOnce: failsOnce}), cfg)
			stored := func() string {
				all, err := json.Marshal(storage.issues)
				if err != nil {
					t.Fatal(err)
				}
				return string(all)
			}
			before := stored()
			defer setSlingConfirmFlags(false, true)()
			deps, stdout, stderr := makeSlingConfirmDeps(t, cfg, store)
			opts := testOpts(cfg.Agents[0], "t-1")
			opts.Reassign, opts.NoConvoy = tc.reassign, true
			code := doSling(opts, deps, store, stdout, stderr)

			if tc.want != "" {
				if code != 2 || !strings.HasPrefix(stdout.String(), tc.want) {
					t.Errorf("gc sling = %d, %q %q; want 2 and %q", code, stdout.String(), stderr.String(), tc.want)
				}
				if after := stored(); after != before {
					t.Errorf("the store after a refused sling =\n%s\nwant it unchanged:\n%s", after, before)
				}
				return
			}
			if !strings.Contains(string(ticket.Metadata), `"`+beadmeta.RoutedToMetadataKey+`":"rig/worker-a"`) {
				t.Errorf("gc sling = %d, %q %q; the ticket = %s; want it routed to rig/worker-a", code, stdout.String(), stderr.String(), ticket.Metadata)
			}
			if tc.after == "" {
				return
			}
			if code != slingExitNotClaimable || !strings.Contains(stdout.String(), tc.after) {
				t.Errorf("gc sling = %d, %q %q; want %d and %q", code, stdout.String(), stderr.String(), slingExitNotClaimable, tc.after)
			}
			if strings.Contains(string(session.Metadata), `"wake_request"`) {
				t.Errorf("the session of the lane = %s; want no wake for a ticket that nobody can claim", session.Metadata)
			}
		})
	}
}

// A sling reads the ticket of a drained session where the status reads it, and not the
// copy that a migration left in the city's work ledger.
func TestSlingConfirmExplainsADrainedSessionAsTheStatusDoes(t *testing.T) {
	stubSlingPoke(t, func(string) error { return nil })
	left := beads.Bead{ID: "gc-2", Title: "moved", Type: "task", Status: "open"}
	moved := left
	moved.Status = "closed"
	noted, started := map[string]string{beadmeta.CurrentClaimBeadIDMetadataKey: "gc-2"}, map[string]string{beadmeta.TriggerBeadIDMetadataKey: "gc-2"}
	for _, tc := range []struct {
		name   string
		record map[string]string
		copies []beads.Bead // in the work ledger
	}{
		{"by its last claim", noted, []beads.Bead{left}},
		{"by the ticket it was started for", started, []beads.Bead{left}},
		{"by its last claim, without a copy", noted, nil},
		{"by the ticket it was started for, without a copy", started, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := slingConfirmTestConfig("35ms")
			work := truthStore(append(tc.copies, beads.Bead{ID: "gc-7", Title: "ticket", Type: "task", Status: "open"})...)
			graph := truthStore(moved, makeDispatchSessionBead("sess-a", "rig/worker-a", "drained", tc.record))
			deps, stdout, stderr := makeSlingConfirmDeps(t, cfg, work)
			routes := splitRoutes(graph)
			registerResidencyRoutes(deps.CityPath, routes, func() beads.Store { return work })
			cliStorageRoutesEntryFor(deps.CityPath).resolve(func() *storageRoutes { return routes })
			t.Cleanup(func() { unregisterResidencyRoutes(deps.CityPath, routes) })
			opts := testOpts(cfg.Agents[0], "gc-7")
			opts.NoConvoy = true
			const want = "not claimed: gc-7 (sess-a is bound to gc-2 (closed) and drains at each wake)\n"
			if code := doSling(opts, deps, work, stdout, stderr); code != 3 || stdout.String() != want {
				t.Errorf("gc sling = %d, %q %q; want 3 and %q", code, stdout.String(), stderr.String(), want)
			}
		})
	}
}

// A sling takes the assignee of a rig's ticket for the session that has the name now, as
// the status does: the lane is free of a ticket that has gone to another session.
func TestSlingConfirmTakesAnAssigneeForTheSessionThatHasTheNameNow(t *testing.T) {
	stubSlingPoke(t, func(string) error { return nil })
	previous := slingOpenCityStore
	t.Cleanup(func() { slingOpenCityStore = previous })
	for _, tc := range []struct {
		name     string
		moved    bool   // the alias is another session's by now
		recorded string // the session name on the ticket
		want     string
	}{
		{"a former alias", false, "", "queued: bt-7 behind bt-2 (in progress) on sess-live\n"},
		{"a former alias that is another session's by now", true, "", "not claimed after 0 s: bt-7 (sess-live is active and has not run its claim)\n"},
		{"another session's alias beside the name of this one", true, "live", "not claimed after 0 s: bt-7 (sess-live is active and has not run its claim)\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := slingConfirmTestConfig("35ms")
			cfg.Rigs = []config.Rig{{Name: "rig", Path: "/tmp/beta", Prefix: "bt"}}
			held := truthClaimed("bt-2", "rig/worker-a", "")
			held.Assignee, held.Metadata[beadmeta.SessionNameMetadataKey] = "desk", tc.recorded
			sessions := []beads.Bead{makeDispatchSessionBead("sess-live", "rig/worker-a", "active", map[string]string{
				"session_name": "live", "alias_history": "desk", beadmeta.TriggerBeadIDMetadataKey: "bt-2", beadmeta.TriggerBeadStoreRefMetadataKey: "rig:rig",
			})}
			if tc.moved {
				sessions = append(sessions, makeDispatchSessionBead("sess-other", "rig/worker-b", "asleep", map[string]string{"session_name": "other", "alias": "desk"}))
			}
			city, rig := truthStore(sessions...), truthStore(held, beads.Bead{ID: "bt-7", Title: "ticket", Type: "task", Status: "open"})
			slingOpenCityStore = func(string) (beads.Store, error) { return city, nil }
			defer setSlingConfirmFlags(false, true)()
			deps, stdout, stderr := makeSlingConfirmDeps(t, cfg, rig)
			deps.StoreRef = "rig:rig"
			opts := testOpts(cfg.Agents[0], "bt-7")
			opts.NoConvoy = true
			if code := doSling(opts, deps, rig, stdout, stderr); code != 0 || stdout.String() != tc.want {
				t.Errorf("gc sling --no-wait = %d, %q %q; want 0 and %q", code, stdout.String(), stderr.String(), tc.want)
			}
		})
	}
}

// A sling scans the city's sessions alone. A rig's own session that runs and holds the
// rig's ticket leaves a session of the city of the same id free all the same.
func TestSlingConfirmLeavesARigsTicketWithTheRigsOwnSession(t *testing.T) {
	stubSlingPoke(t, func(string) error { return nil })
	previous := slingOpenCityStore
	t.Cleanup(func() { slingOpenCityStore = previous })
	cfg := slingConfirmTestConfig("35ms")
	cfg.Rigs = []config.Rig{{Name: "rig", Path: "/tmp/beta"}}
	noted := map[string]string{beadmeta.CurrentClaimBeadIDMetadataKey: "gc-2"}
	city := truthStore(makeDispatchSessionBead("gc-1", "rig/worker-a", "active", noted), beads.Bead{ID: "gc-2", Title: "released", Type: "task", Status: "open"})
	rig := truthStore(
		makeDispatchSessionBead("gc-1", "rig/worker-b", "active", noted), truthClaimed("gc-2", "rig/worker-b", "gc-1"),
		beads.Bead{ID: "gc-7", Title: "ticket", Type: "task", Status: "open"},
	)
	slingOpenCityStore = func(string) (beads.Store, error) { return city, nil }
	defer setSlingConfirmFlags(false, true)()
	deps, stdout, stderr := makeSlingConfirmDeps(t, cfg, rig)
	deps.StoreRef = "rig:rig"
	opts := testOpts(cfg.Agents[0], "gc-7")
	opts.NoConvoy, opts.Force = true, true // a file store's ids carry no rig's prefix
	const want = "not claimed after 0 s: gc-7 (gc-1 is active and has not run its claim)\n"
	if code := doSling(opts, deps, rig, stdout, stderr); code != 0 || stdout.String() != want {
		t.Errorf("gc sling --no-wait = %d, %q %q; want 0 and %q", code, stdout.String(), stderr.String(), want)
	}
}

// A sling to a template wakes a session that serves it.
func TestSlingConfirmWakesOnlyASeatOfTheLane(t *testing.T) {
	stubSlingPoke(t, func(string) error { return nil })
	named := func(name, mode string) config.NamedSession {
		return config.NamedSession{Name: name, Template: "pool", Dir: "rig", Mode: mode}
	}
	until := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
	for _, tc := range []struct {
		name     string
		agent    config.Agent
		named    []config.NamedSession
		sessions []beads.Bead
		wantLine string
		woken    string
	}{
		{
			"an on-demand session beside a held seat",
			config.Agent{},
			[]config.NamedSession{named("front", "always"), named("desk", "on_demand")},
			[]beads.Bead{truthNamed("sess-front", "rig/front", "asleep", map[string]string{"held_until": until}), truthNamed("sess-desk", "rig/desk", "asleep", nil)},
			"queued: t-1 on rig/pool (sess-front is held until " + until + ")", "",
		},
		{
			"an on-demand session beside pool slots and an always-on one of another name",
			config.Agent{MinActiveSessions: intPtr(1), MaxActiveSessions: intPtr(2)},
			[]config.NamedSession{named("front", "always"), named("desk", "on_demand")},
			[]beads.Bead{truthNamed("sess-front", "rig/front", "asleep", nil), truthNamed("sess-desk", "rig/desk", "asleep", nil)},
			"(lane rig/pool is asleep; no live session)", "",
		},
		{
			"an on-demand session beside pool slots",
			config.Agent{MaxActiveSessions: intPtr(2)},
			[]config.NamedSession{named("desk", "on_demand")},
			[]beads.Bead{truthNamed("sess-desk", "rig/desk", "asleep", nil)},
			"(lane rig/pool is asleep; no live session)", "",
		},
		{
			"an on-demand session under the name of the route",
			config.Agent{MaxActiveSessions: intPtr(2)},
			[]config.NamedSession{named("pool", "on_demand")},
			[]beads.Bead{truthNamed("sess-own", "rig/pool", "asleep", nil)},
			"(sess-own is asleep; wake requested)", "sess-own",
		},
		{
			"an on-demand session under the name of the route beside a held seat of another name",
			config.Agent{MaxActiveSessions: intPtr(2)},
			[]config.NamedSession{named("front", "always"), named("pool", "on_demand")},
			[]beads.Bead{truthNamed("sess-front", "rig/front", "asleep", map[string]string{"held_until": until}), truthNamed("sess-own", "rig/pool", "asleep", nil)},
			"(sess-own is asleep; wake requested)", "sess-own",
		},
		{
			"an on-demand session under the name of the route beside an idle seat of another name",
			config.Agent{MaxActiveSessions: intPtr(2)},
			[]config.NamedSession{named("front", "always"), named("pool", "on_demand")},
			[]beads.Bead{truthNamed("sess-front", "rig/front", "active", nil), truthNamed("sess-own", "rig/pool", "asleep", nil)},
			"(sess-own is asleep; wake requested)", "sess-own",
		},
		{
			"an on-demand session under the name of the route beside a held seat and an idle session opened by hand",
			config.Agent{MaxActiveSessions: intPtr(2)},
			[]config.NamedSession{named("front", "always"), named("pool", "on_demand")},
			[]beads.Bead{truthNamed("sess-front", "rig/front", "asleep", map[string]string{"held_until": until}), truthNamed("sess-own", "rig/pool", "asleep", nil), truthByHand("active", nil)},
			"(sess-own is asleep; wake requested)", "sess-own",
		},
		{
			"an on-demand session under the name of the route beside an idle pool session without a name",
			config.Agent{MaxActiveSessions: intPtr(2)},
			[]config.NamedSession{named("front", "always"), named("pool", "on_demand")},
			[]beads.Bead{truthNamed("sess-own", "rig/pool", "asleep", nil), makeDispatchSessionBead("sess-left", "rig/pool", "active", map[string]string{"alias": "", "pool_managed": "true"})},
			"(sess-own is asleep; wake requested)", "sess-own",
		},
		{
			"the always-on session under the name of the route alone, beside an idle session opened by hand",
			config.Agent{MaxActiveSessions: intPtr(2)},
			[]config.NamedSession{named("pool", "always")},
			[]beads.Bead{truthNamed("sess-own", "rig/pool", "asleep", nil), truthByHand("active", nil)},
			"(sess-own is asleep; wake requested)", "sess-own",
		},
		{
			"the always-on seat beside busy pool slots",
			config.Agent{MinActiveSessions: intPtr(1), MaxActiveSessions: intPtr(2)},
			[]config.NamedSession{named("pool", "always")},
			append(truthBusy("a", "b"), truthNamed("sess-seat", "rig/pool", "asleep", nil)),
			"(sess-seat is asleep; wake requested)", "sess-seat",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.agent.Name, tc.agent.Dir = "pool", "rig"
			cfg := slingConfirmTestConfig("35ms")
			cfg.Agents, cfg.NamedSessions = []config.Agent{tc.agent}, tc.named
			store := newSlingConfirmTestStore(append(tc.sessions, beads.Bead{ID: "t-1", Title: "ticket", Type: "task", Status: "open"}))
			defer setSlingConfirmFlags(false, true)()
			deps, stdout, stderr := makeSlingConfirmDeps(t, cfg, store)
			if code := doSling(testOpts(tc.agent, "t-1"), deps, store, stdout, stderr); code != 0 || !strings.Contains(stdout.String(), tc.wantLine) {
				t.Errorf("gc sling --no-wait = %d, %q %q; want 0 and %q", code, stdout.String(), stderr.String(), tc.wantLine)
			}
			for _, row := range tc.sessions {
				if row.Type != "session" {
					continue
				}
				b, err := store.Get(row.ID)
				if err != nil {
					t.Fatal(err)
				}
				if got, want := b.Metadata["wake_request"] != "", row.ID == tc.woken; got != want {
					t.Errorf("wake requested of %s = %v, want %v", row.ID, got, want)
				}
			}
		})
	}
}

// With a bd before 1.4.0 the last ticket gc shows is the one a later bd update
// without an id changes: after a sling that is the ticket it routed.
func TestSlingConfirmLeavesTheRoutedTicketLastTouched(t *testing.T) {
	stubSlingPoke(t, func(string) error { return nil })
	ledger := newSlingBdLedger()
	ledger.add("wk-1", "task")
	ledger.add("wk-done", "task")
	ledger.rows["wk-done"]["status"] = "closed"
	ledger.add("wk-sess", "session")
	ledger.rows["wk-sess"]["labels"] = []string{"gc:session"}
	ledger.rows["wk-sess"]["metadata"] = map[string]any{
		"template": "rig/worker-a", "session_name": "wk-sess", "state": "active", beadmeta.CurrentClaimBeadIDMetadataKey: "wk-done",
	}
	cfg := slingConfirmTestConfig("35ms")
	deps, stdout, stderr := makeSlingConfirmDeps(t, cfg, beads.NewBdStore(t.TempDir(), ledger.run))
	opts := testOpts(cfg.Agents[0], "wk-1")
	opts.Force, opts.NoConvoy = true, true
	defer setSlingConfirmFlags(false, true)()

	if code := doSling(opts, deps, deps.Store, stdout, stderr); code != 0 || !strings.Contains(stdout.String(), "wk-sess") {
		t.Fatalf("gc sling = %d, stdout=%q stderr=%q; want 0 and the session of the lane; bd calls: %q", code, stdout.String(), stderr.String(), ledger.calls)
	}
	if ledger.lastTouched != "wk-1" {
		t.Errorf("a bare bd update after the sling would change %s, want wk-1; bd calls: %q", ledger.lastTouched, ledger.calls)
	}
}

// A sling that a session runs asks whether that session is inside a workflow step,
// in the city's store, where the session has touched a ticket of its own last.
func TestSlingConfirmFromASessionLeavesTheCitysLastTouchedAlone(t *testing.T) {
	stubSlingPoke(t, func(string) error { return nil })
	city, rig := newSlingBdLedger(), newSlingBdLedger()
	rig.add("wk-1", "task")
	city.add("gc-last", "task")
	city.add("gc-step", "task")
	city.rows["gc-step"]["metadata"] = map[string]any{beadmeta.StepIDMetadataKey: "s1"}
	city.add("gc-me", "session")
	city.rows["gc-me"]["labels"] = []string{"gc:session"}
	city.rows["gc-me"]["metadata"] = map[string]any{
		"template": "rig/worker-b", "session_name": "gc-me", "state": "active", beadmeta.CurrentClaimBeadIDMetadataKey: "gc-step",
	}
	city.lastTouched = "gc-last"
	cityStore := beads.NewBdStore(t.TempDir(), city.run)
	original := slingOpenCityStore
	slingOpenCityStore = func(string) (beads.Store, error) { return cityStore, nil }
	t.Cleanup(func() { slingOpenCityStore = original })
	t.Setenv("GC_SESSION_ID", "gc-me")

	cfg := slingConfirmTestConfig("5s")
	cfg.Rigs = []config.Rig{{Name: "rig", Path: "/tmp/rig"}}
	deps, stdout, stderr := makeSlingConfirmDeps(t, cfg, beads.NewBdStore(t.TempDir(), rig.run))
	deps.StoreRef = "rig:rig"
	opts := testOpts(cfg.Agents[0], "wk-1")
	opts.Force, opts.NoConvoy = true, true
	// Inside a workflow step the sling does not wait, and its exit is 0.
	if code := doSling(opts, deps, deps.Store, stdout, stderr); code != 0 {
		t.Fatalf("gc sling = %d, stdout=%q stderr=%q; want 0 without a wait", code, stdout.String(), stderr.String())
	}
	if city.lastTouched != "gc-last" {
		t.Errorf("a bare bd update in the city after the sling would change %s, want gc-last; bd calls: %q", city.lastTouched, city.calls)
	}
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

		// Not-slung JSON -> exit 2, routed=false, success=false, claim.state=not_slung.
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
		if payload2["routed"] != false || payload2["success"] != false {
			t.Errorf("not-slung JSON routed/success = %v/%v, want false/false", payload2["routed"], payload2["success"])
		}
		claim2, ok := payload2["claim"].(map[string]any)
		if !ok || claim2["state"] != "not_slung" || claim2["reason"] != string(dispatchReasonAssigned) {
			t.Errorf("not-slung claim = %v, want state=not_slung reason=assigned", payload2["claim"])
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
