package main

import (
	"bytes"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
)

func makeDispatchSessionBead(id, template, state string, extra map[string]string) beads.Bead {
	meta := map[string]string{
		"template":           template,
		"alias":              template,
		"agent_name":         template,
		"state":              state,
		"session_name":       id,
		"continuation_epoch": "1",
	}
	for k, v := range extra {
		meta[k] = v
	}
	status := "open"
	if state == "closed" {
		status = "closed"
	}
	return beads.Bead{
		ID:       id,
		Title:    "session " + id,
		Type:     "session",
		Status:   status,
		Labels:   []string{"gc:session"},
		Metadata: meta,
	}
}

// inlineDeps gives a seeded store the edges its rows carry, as a store that
// serves such rows has them.
func inlineDeps(rows []beads.Bead) []beads.Dep {
	var deps []beads.Dep
	for _, b := range rows {
		deps = append(deps, b.Dependencies...)
	}
	return deps
}

func TestExplainDispatchTable(t *testing.T) {
	now := time.Date(2026, 12, 9, 4, 20, 30, 0, time.UTC)
	heldUntil := now.Add(45 * time.Minute).UTC().Format(time.RFC3339)
	nextTry := now.Add(2 * time.Minute).UTC().Format(time.RFC3339)
	busySince := time.Date(2026, 12, 9, 4, 2, 0, 0, time.UTC)
	dispatched180 := now.Add(-180 * time.Second).UTC().Format(time.RFC3339)
	dispatched62 := now.Add(-62 * time.Second).UTC().Format(time.RFC3339)
	started150 := now.Add(-150 * time.Second).UTC().Format(time.RFC3339)

	baseCfg := &config.City{
		Workspace: config.Workspace{Name: "test-city"},
		Dispatch:  config.DispatchConfig{Confirm: config.DispatchConfirmOn},
		Agents: []config.Agent{
			{Name: "worker-a", Dir: "rig", MaxActiveSessions: intPtr(1)},
			{Name: "worker-b", Dir: "rig", MaxActiveSessions: intPtr(1)},
			{Name: "worker-c", Dir: "rig", MaxActiveSessions: intPtr(1)},
			{Name: "worker-d", Dir: "rig", MaxActiveSessions: intPtr(1)},
			{Name: "worker-e", Dir: "rig", MaxActiveSessions: intPtr(1)},
			{Name: "worker-f", Dir: "rig", MaxActiveSessions: intPtr(1)},
			{Name: "pool-w", Dir: "rig", MaxActiveSessions: intPtr(2)},
			{Name: "grp-a", Dir: "rig", MaxActiveSessions: intPtr(1)},
			{Name: "grp-b", Dir: "rig", MaxActiveSessions: intPtr(1)},
			{Name: "grp-c", Dir: "rig", MaxActiveSessions: intPtr(1)},
		},
	}

	type explainCase struct {
		name           string
		bead           beads.Bead
		extraBeads     []beads.Bead
		sessions       []beads.Bead
		configureInput func(*dispatchExplainInput)
		wantReason     dispatchReason
		wantLineSubstr []string
		wantExit       int
		wantInStatus   bool
		wantInHealth   bool
		wantHealthSt   dispatchItemState
	}

	cases := []explainCase{
		{
			name: "1_claimed",
			bead: beads.Bead{
				ID:       "t-1",
				Title:    "claimed work",
				Type:     "task",
				Status:   "in_progress",
				Assignee: "sess-1",
				Metadata: map[string]string{
					beadmeta.RoutedToMetadataKey:  "rig/worker-a",
					beadmeta.SessionIDMetadataKey: "sess-1",
					dispatchAtMetadataKey:         dispatched62,
				},
			},
			sessions: []beads.Bead{
				makeDispatchSessionBead("sess-1", "rig/worker-a", "active", map[string]string{
					beadmeta.CurrentClaimBeadIDMetadataKey: "t-1",
				}),
			},
			wantReason:     dispatchReasonClaimed,
			wantLineSubstr: []string{"claimed:", "t-1", "by sess-1", "after 62 s"},
			wantExit:       0,
			wantInStatus:   false,
			wantInHealth:   false,
		},
		{
			name: "2_lane_asleep_with_a_wake_of_its_last_run",
			bead: beads.Bead{
				ID:     "t-2",
				Title:  "asleep lane work",
				Type:   "task",
				Status: "open",
				Metadata: map[string]string{
					beadmeta.RoutedToMetadataKey: "rig/worker-a",
					dispatchAtMetadataKey:        dispatched180,
				},
			},
			sessions: []beads.Bead{
				makeDispatchSessionBead("sess-2", "rig/worker-a", "asleep", map[string]string{
					"sleep_reason":      "idle",
					"wake_request":      "explicit",
					"wake_requested_at": "2026-12-01T08:00:00Z",
					"slept_at":          "2026-12-01T09:00:00Z",
				}),
			},
			wantReason:     dispatchReasonLaneAsleep,
			wantLineSubstr: []string{"t-2", "asleep", "no wake requested"},
			wantExit:       3,
			wantInStatus:   true,
			wantInHealth:   true,
			wantHealthSt:   dispatchItemStateOverdue,
		},
		{
			name: "2_lane_asleep",
			bead: beads.Bead{
				ID:     "t-2",
				Title:  "asleep lane work",
				Type:   "task",
				Status: "open",
				Metadata: map[string]string{
					beadmeta.RoutedToMetadataKey: "rig/worker-a",
					dispatchAtMetadataKey:        dispatched180,
				},
			},
			sessions: []beads.Bead{
				makeDispatchSessionBead("sess-2", "rig/worker-a", "asleep", map[string]string{
					"sleep_reason": "drained",
					"wake_request": "explicit",
				}),
			},
			wantReason:     dispatchReasonLaneAsleep,
			wantLineSubstr: []string{"t-2", "asleep", "wake requested"},
			wantExit:       3,
			wantInStatus:   true,
			wantInHealth:   true,
			wantHealthSt:   dispatchItemStateOverdue,
		},
		{
			name: "3_lane_held",
			bead: beads.Bead{
				ID:     "t-3",
				Title:  "held lane work",
				Type:   "task",
				Status: "open",
				Metadata: map[string]string{
					beadmeta.RoutedToMetadataKey: "rig/worker-b",
					dispatchAtMetadataKey:        dispatched180,
				},
			},
			sessions: []beads.Bead{
				makeDispatchSessionBead("sess-3", "rig/worker-b", "asleep", map[string]string{
					"held_until":   heldUntil,
					"sleep_reason": "user-hold",
				}),
			},
			wantReason:     dispatchReasonLaneHeld,
			wantLineSubstr: []string{"queued:", "t-3", "held until", heldUntil, "user-hold"},
			wantExit:       3,
			wantInStatus:   true,
			wantInHealth:   true,
			wantHealthSt:   dispatchItemStateQueued,
		},
		{
			name: "4_lane_busy",
			bead: beads.Bead{
				ID:     "t-4",
				Title:  "queued behind busy lane",
				Type:   "task",
				Status: "open",
				Metadata: map[string]string{
					beadmeta.RoutedToMetadataKey: "rig/worker-c",
					dispatchAtMetadataKey:        dispatched180,
				},
			},
			extraBeads: []beads.Bead{
				{
					ID:        "t-active",
					Title:     "active work",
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
			wantReason:     dispatchReasonLaneBusy,
			wantLineSubstr: []string{"queued:", "t-4", "behind t-active", "in progress since 04:02Z"},
			wantExit:       3,
			wantInStatus:   true,
			wantInHealth:   true,
			wantHealthSt:   dispatchItemStateQueued,
		},
		{
			name: "5_pool_full",
			bead: beads.Bead{
				ID:     "t-5",
				Title:  "queued in full pool",
				Type:   "task",
				Status: "open",
				Metadata: map[string]string{
					beadmeta.RoutedToMetadataKey: "rig/pool-w",
					dispatchAtMetadataKey:        dispatched180,
				},
			},
			extraBeads: []beads.Bead{
				{
					ID:       "t-pa",
					Title:    "pool work a",
					Type:     "task",
					Status:   "in_progress",
					Assignee: "sess-5a",
					Metadata: map[string]string{beadmeta.SessionIDMetadataKey: "sess-5a"},
				},
				{
					ID:       "t-pb",
					Title:    "pool work b",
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
			wantReason:     dispatchReasonPoolFull,
			wantLineSubstr: []string{"queued:", "t-5", "in rig/pool-w", "2 of 2 sessions hold tickets", "t-pa", "t-pb"},
			wantExit:       3,
			wantInStatus:   true,
			wantInHealth:   true,
			wantHealthSt:   dispatchItemStateQueued,
		},
		{
			name: "6_group_picked",
			bead: beads.Bead{
				ID:     "t-6",
				Title:  "group routed work",
				Type:   "task",
				Status: "open",
				Metadata: map[string]string{
					dispatchAtMetadataKey: dispatched62,
				},
			},
			extraBeads: []beads.Bead{
				{
					ID:       "t-ga",
					Title:    "group work a",
					Type:     "task",
					Status:   "in_progress",
					Assignee: "sess-ga",
					Metadata: map[string]string{beadmeta.SessionIDMetadataKey: "sess-ga"},
				},
				{
					ID:       "t-gb",
					Title:    "group work b",
					Type:     "task",
					Status:   "in_progress",
					Assignee: "sess-gb",
					Metadata: map[string]string{beadmeta.SessionIDMetadataKey: "sess-gb"},
				},
			},
			sessions: []beads.Bead{
				makeDispatchSessionBead("sess-ga", "rig/grp-a", "active", map[string]string{
					beadmeta.CurrentClaimBeadIDMetadataKey: "t-ga",
				}),
				makeDispatchSessionBead("sess-gb", "rig/grp-b", "active", map[string]string{
					beadmeta.CurrentClaimBeadIDMetadataKey: "t-gb",
				}),
			},
			configureInput: func(in *dispatchExplainInput) {
				in.GroupName = "builders"
				in.GroupMembers = []string{"rig/grp-a", "rig/grp-b", "rig/grp-c"}
			},
			wantReason:     dispatchReasonGroupPicked,
			wantLineSubstr: []string{"picked:", "lane rig/grp-c of builders", "rig/grp-a holds t-ga", "rig/grp-b holds t-gb"},
			wantExit:       0,
			wantInStatus:   false,
			wantInHealth:   false,
		},
		{
			name: "7_not_ready_blocked_dep",
			bead: beads.Bead{
				ID:     "t-7",
				Title:  "blocked work",
				Type:   "task",
				Status: "open",
				Dependencies: []beads.Dep{
					{IssueID: "t-7", DependsOnID: "t-dep", Type: "blocks"},
				},
				Metadata: map[string]string{
					beadmeta.RoutedToMetadataKey: "rig/worker-a",
					dispatchAtMetadataKey:        dispatched180,
				},
			},
			extraBeads: []beads.Bead{
				{
					ID:     "t-dep",
					Title:  "blocker closed as blocked",
					Type:   "task",
					Status: "closed",
					Metadata: map[string]string{
						beadmeta.WorkOutcomeMetadataKey: beadmeta.WorkOutcomeBlocked,
					},
				},
			},
			wantReason:     dispatchReasonNotReady,
			wantLineSubstr: []string{"not claimed after 180 s: t-7 (it is blocked by t-dep (closed, gc.work_outcome blocked))"},
			wantExit:       2,
			wantInStatus:   true,
			wantInHealth:   true,
			wantHealthSt:   dispatchItemStateOverdue,
		},
		{
			name: "8_assigned_to_holder",
			bead: beads.Bead{
				ID:       "t-8",
				Title:    "assigned work",
				Type:     "task",
				Status:   "open",
				Assignee: "mayor",
				Metadata: map[string]string{
					beadmeta.RoutedToMetadataKey: "rig/worker-a",
					dispatchAtMetadataKey:        dispatched180,
				},
			},
			wantReason:     dispatchReasonAssigned,
			wantLineSubstr: []string{"not claimed after 180 s: t-8 (it is assigned to mayor; gc sling --reassign releases it)"},
			wantExit:       2,
			wantInStatus:   true,
			wantInHealth:   true,
			wantHealthSt:   dispatchItemStateOverdue,
		},
		{
			name: "9_already_routed",
			bead: beads.Bead{
				ID:     "t-9",
				Title:  "re-slung work",
				Type:   "task",
				Status: "open",
				Metadata: map[string]string{
					beadmeta.RoutedToMetadataKey: "rig/worker-a",
					dispatchAtMetadataKey:        dispatched62,
				},
			},
			sessions: []beads.Bead{
				makeDispatchSessionBead("sess-9", "rig/worker-a", "asleep", nil),
			},
			configureInput: func(in *dispatchExplainInput) {
				in.AlreadyRouted = true
				in.AssigneeCleared = true
				in.WakeRequested = true
			},
			wantReason:     dispatchReasonAlreadyRouted,
			wantLineSubstr: []string{"already routed", "assignee cleared", "lane asleep", "wake requested"},
			wantExit:       3,
			wantInStatus:   false,
			wantInHealth:   false,
		},
		{
			name: "10_workspace_bound_to_old_ticket",
			bead: beads.Bead{
				ID:     "t-10",
				Title:  "blocked by stale workspace session",
				Type:   "task",
				Status: "open",
				Metadata: map[string]string{
					beadmeta.RoutedToMetadataKey: "rig/worker-d",
					dispatchAtMetadataKey:        dispatched180,
				},
			},
			extraBeads: []beads.Bead{
				{
					ID:     "t-old",
					Title:  "closed ticket",
					Type:   "task",
					Status: "closed",
				},
			},
			sessions: []beads.Bead{
				makeDispatchSessionBead("sess-10", "rig/worker-d", "drained", map[string]string{
					beadmeta.CurrentClaimBeadIDMetadataKey: "t-old",
				}),
			},
			wantReason:     dispatchReasonWorkspaceBound,
			wantLineSubstr: []string{"not claimed:", "sess-10 is bound to t-old (closed) and drains at each wake"},
			wantExit:       3,
			wantInStatus:   true,
			wantInHealth:   true,
			wantHealthSt:   dispatchItemStateOverdue,
		},
		{
			name: "11_session_started_no_claim",
			bead: beads.Bead{
				ID:     "t-11",
				Title:  "unclaimed by live idle session",
				Type:   "task",
				Status: "open",
				Metadata: map[string]string{
					beadmeta.RoutedToMetadataKey: "rig/worker-e",
					dispatchAtMetadataKey:        dispatched180,
				},
			},
			sessions: []beads.Bead{
				makeDispatchSessionBead("sess-11", "rig/worker-e", "active", map[string]string{
					"awake_started_at": started150,
				}),
			},
			wantReason:     dispatchReasonSessionStartedNoClaim,
			wantLineSubstr: []string{"not claimed after 180 s:", "sess-11 started 150 s ago and has not run its claim"},
			wantExit:       3,
			wantInStatus:   true,
			wantInHealth:   true,
			wantHealthSt:   dispatchItemStateOverdue,
		},
		{
			name: "12_start_failed",
			bead: beads.Bead{
				ID:     "t-12",
				Title:  "start failed work",
				Type:   "task",
				Status: "open",
				Metadata: map[string]string{
					beadmeta.RoutedToMetadataKey:          "rig/worker-f",
					dispatchAtMetadataKey:                 dispatched180,
					beadmeta.StartFailuresMetadataKey:     "2",
					beadmeta.StartFailureMetadataKey:      "spawn exited 1",
					beadmeta.StartBackoffUntilMetadataKey: nextTry,
				},
			},
			wantReason:     dispatchReasonStartFailed,
			wantLineSubstr: []string{"not claimed:", "start failed twice:", "spawn exited 1", "next try " + nextTry},
			wantExit:       3,
			wantInStatus:   true,
			wantInHealth:   true,
			wantHealthSt:   dispatchItemStateOverdue,
		},
		{
			name: "13_controller_unreachable",
			bead: beads.Bead{
				ID:     "t-13",
				Title:  "controller down work",
				Type:   "task",
				Status: "open",
				Metadata: map[string]string{
					beadmeta.RoutedToMetadataKey: "rig/worker-a",
					dispatchAtMetadataKey:        dispatched180,
				},
			},
			configureInput: func(in *dispatchExplainInput) {
				in.PokeErr = errors.New("connection refused")
			},
			wantReason:     dispatchReasonControllerUnreachable,
			wantLineSubstr: []string{"routed; the controller did not answer the poke: connection refused"},
			wantExit:       3,
			wantInStatus:   false,
			wantInHealth:   false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cityDir := t.TempDir()
			allBeads := append([]beads.Bead{tc.bead}, tc.extraBeads...)
			allBeads = append(allBeads, tc.sessions...)
			store := beads.NewMemStoreFrom(0, allBeads, inlineDeps(allBeads))

			in := dispatchExplainInput{
				Bead:         tc.bead,
				Now:          now,
				Cfg:          baseCfg,
				CityPath:     cityDir,
				SessionStore: store,
				WorkStore:    store,
			}
			if tc.configureInput != nil {
				tc.configureInput(&in)
			}

			exp := explainDispatch(in)
			if exp.Reason != tc.wantReason {
				t.Fatalf("explainDispatch().Reason = %q, want %q (line=%q)", exp.Reason, tc.wantReason, exp.Line)
			}
			if exp.ExitCode != tc.wantExit {
				t.Errorf("explainDispatch().ExitCode = %d, want %d", exp.ExitCode, tc.wantExit)
			}
			for _, sub := range tc.wantLineSubstr {
				if !strings.Contains(exp.Line, sub) {
					t.Errorf("explainDispatch().Line = %q, missing %q", exp.Line, sub)
				}
			}

			// Verify status command and health file agree with explain on the
			// exact same fixture store (for store-driven cases without sling-only inputs).
			if tc.configureInput == nil {
				opts := dispatchScanOptions{
					CityPath:     cityDir,
					Cfg:          baseCfg,
					Now:          now,
					CityStore:    store,
					SessionStore: store,
					MailStore:    store,
				}
				health, _, err := buildDispatchHealth(opts)
				if err != nil {
					t.Fatalf("buildDispatchHealth: %v", err)
				}
				var foundItem *dispatchHealthItem
				for i := range health.Items {
					if health.Items[i].ID == tc.bead.ID {
						foundItem = &health.Items[i]
						break
					}
				}
				if tc.wantInHealth {
					if foundItem == nil {
						t.Fatalf("health items missing %s: %+v", tc.bead.ID, health.Items)
					}
					if foundItem.Reason != string(exp.Reason) {
						t.Errorf("health item reason = %q, want %q (must match explain)", foundItem.Reason, exp.Reason)
					}
					if foundItem.State != string(tc.wantHealthSt) {
						t.Errorf("health item state = %q, want %q", foundItem.State, tc.wantHealthSt)
					}
				} else if foundItem != nil {
					t.Fatalf("unexpected health item for %s: %+v", tc.bead.ID, foundItem)
				}

				var statusOut, statusErr bytes.Buffer
				code := runDispatchStatus(opts, &statusOut, &statusErr)
				if code != 0 {
					t.Fatalf("runDispatchStatus exit = %d, stderr = %q", code, statusErr.String())
				}
				if tc.wantInStatus {
					if !strings.Contains(statusOut.String(), exp.Line) {
						t.Errorf("status output missing explain line %q:\n%s", exp.Line, statusOut.String())
					}
				} else if strings.Contains(statusOut.String(), tc.bead.ID) {
					t.Errorf("status output unexpectedly listed claimed ticket %s:\n%s", tc.bead.ID, statusOut.String())
				}
			}
		})
	}
}

// idReads counts the reads of one ticket by its id.
type idReads struct {
	*beads.MemStore
	ids []string
}

func (s *idReads) List(q beads.ListQuery) ([]beads.Bead, error) {
	s.ids = append(s.ids, q.IDs...)
	return s.MemStore.List(q)
}

func TestDispatchHealthTakesABlockerFromTheRowsAtHand(t *testing.T) {
	rows := []beads.Bead{{ID: "gc-9", Title: "blocker", Type: "task", Status: "open"}}
	for _, id := range []string{"gc-1", "gc-2", "gc-3"} {
		ticket := truthTicket(id, "rig/worker-a", nil)
		ticket.Dependencies = []beads.Dep{{IssueID: id, DependsOnID: "gc-9", Type: "blocks"}}
		rows = append(rows, ticket)
	}
	store := &idReads{MemStore: beads.NewMemStoreFrom(9, rows, inlineDeps(rows))}
	lines := truthStatus(t, truthOptions(t, truthConfig(truthLane("worker-a")), store))
	if len(lines) != 3 || !strings.Contains(lines[2], "gc-3 (it is blocked by gc-9 (open))") {
		t.Fatalf("status lines = %q, want three tickets blocked by gc-9", lines)
	}
	if want := []string{"gc-1", "gc-2", "gc-3"}; !slices.Equal(store.ids, want) {
		t.Errorf("tickets read by id = %v, want each blocked one once and its blocker never", store.ids)
	}
}

// Before it routes, gc sling refuses by the ticket's own edges when the store
// cannot say what is ready, and routes a ticket that has none.
func TestExplainBeforeTheRouteWhenReadinessCannotBeRead(t *testing.T) {
	cfg := truthConfig(truthLane("worker-a"))
	cfg.Dispatch.Confirm = config.DispatchConfirmOn
	free, blocked := truthTicket("gc-1", "", nil), truthTicket("gc-2", "", nil)
	blocked.Dependencies = []beads.Dep{{IssueID: "gc-2", DependsOnID: "gc-1", Type: "blocks"}}
	store := &unreadyStore{truthStore(free, blocked)}
	for _, tc := range []struct {
		ticket beads.Bead
		want   dispatchReason
	}{{free, dispatchReasonLaneAsleep}, {blocked, dispatchReasonNotReady}} {
		exp := explainDispatch(dispatchExplainInput{
			Bead: tc.ticket, Now: truthNow, Cfg: cfg, SessionStore: store, WorkStore: store, TargetOverride: "rig/worker-a", BeforeRoute: true,
		})
		if exp.Reason != tc.want {
			t.Errorf("%s: reason = %s (%q), want %s", tc.ticket.ID, exp.Reason, exp.Line, tc.want)
		}
	}
}

func TestExplainNoDispatchAtUsesUpdatedAtAndSaysAbout(t *testing.T) {
	now := time.Date(2026, 12, 9, 4, 20, 30, 0, time.UTC)
	updatedAt := now.Add(-210 * time.Second)
	startedAt := now.Add(-150 * time.Second).UTC().Format(time.RFC3339)

	cfg := &config.City{
		Agents: []config.Agent{{Name: "worker-a", Dir: "rig", MaxActiveSessions: intPtr(1)}},
	}
	ticket := beads.Bead{
		ID:        "t-legacy",
		Title:     "ticket slung before T2",
		Type:      "task",
		Status:    "open",
		UpdatedAt: updatedAt,
		Metadata: map[string]string{
			beadmeta.RoutedToMetadataKey: "rig/worker-a",
		},
	}
	sess := makeDispatchSessionBead("sess-legacy", "rig/worker-a", "active", map[string]string{
		"awake_started_at": startedAt,
	})
	store := beads.NewMemStoreFrom(0, []beads.Bead{ticket, sess}, nil)

	exp := explainDispatch(dispatchExplainInput{
		Bead:         ticket,
		Now:          now,
		Cfg:          cfg,
		SessionStore: store,
		WorkStore:    store,
	})
	if !exp.AgeApprox {
		t.Fatal("AgeApprox = false when gc.dispatch_at is absent, want true")
	}
	if exp.AgeSeconds != 210 {
		t.Fatalf("AgeSeconds = %d, want 210 from UpdatedAt", exp.AgeSeconds)
	}
	if !strings.Contains(exp.Line, "about 210 s") {
		t.Fatalf("Line = %q, want 'about 210 s'", exp.Line)
	}
}

func TestExplainHolderGoneAndStaleClaimKeysNotClaimed(t *testing.T) {
	now := time.Date(2026, 12, 9, 4, 20, 30, 0, time.UTC)
	dispatched := now.Add(-240 * time.Second).UTC().Format(time.RFC3339)
	cfg := &config.City{
		Dispatch: config.DispatchConfig{Confirm: config.DispatchConfirmOn},
		Agents:   []config.Agent{{Name: "worker-a", Dir: "rig", MaxActiveSessions: intPtr(1)}},
	}

	for _, deadState := range []string{"closed", "asleep", "drained", "missing"} {
		t.Run("holder_"+deadState, func(t *testing.T) {
			ticket := beads.Bead{
				ID:       "t-gone",
				Title:    "in progress with dead holder",
				Type:     "task",
				Status:   "in_progress",
				Assignee: "sess-dead",
				Metadata: map[string]string{
					beadmeta.RoutedToMetadataKey:  "rig/worker-a",
					beadmeta.SessionIDMetadataKey: "sess-dead",
					"gc.claimed_at":               now.Add(-300 * time.Second).UTC().Format(time.RFC3339),
					dispatchAtMetadataKey:         dispatched,
				},
			}
			rows := []beads.Bead{ticket}
			if deadState != "missing" {
				rows = append(rows, makeDispatchSessionBead("sess-dead", "rig/worker-a", deadState, map[string]string{
					beadmeta.CurrentClaimBeadIDMetadataKey: "t-gone",
				}))
			}
			store := beads.NewMemStoreFrom(0, rows, nil)

			exp := explainDispatch(dispatchExplainInput{
				Bead:         ticket,
				Now:          now,
				Cfg:          cfg,
				SessionStore: store,
				WorkStore:    store,
			})
			if exp.Reason != dispatchReasonHolderGone {
				t.Fatalf("Reason = %q, want %q (line=%q)", exp.Reason, dispatchReasonHolderGone, exp.Line)
			}
			if !strings.Contains(exp.Line, "holder_gone") || !strings.Contains(exp.Line, "sess-dead") {
				t.Fatalf("Line = %q, want holder_gone and sess-dead", exp.Line)
			}

			opts := dispatchScanOptions{
				CityPath:     t.TempDir(),
				Cfg:          cfg,
				Now:          now,
				CityStore:    store,
				SessionStore: store,
				MailStore:    store,
			}
			health, _, err := buildDispatchHealth(opts)
			if err != nil {
				t.Fatalf("buildDispatchHealth: %v", err)
			}
			if len(health.Items) != 1 || health.Items[0].Reason != string(dispatchReasonHolderGone) {
				t.Fatalf("health items = %+v, want one holder_gone item", health.Items)
			}
			var out, errBuf bytes.Buffer
			if code := runDispatchStatus(opts, &out, &errBuf); code != 0 {
				t.Fatalf("runDispatchStatus = %d, stderr=%q", code, errBuf.String())
			}
			if !strings.Contains(out.String(), "holder_gone") {
				t.Fatalf("status output missing holder_gone:\n%s", out.String())
			}
		})
	}

	t.Run("reopened_stale_claim_keys_not_claimed", func(t *testing.T) {
		ticket := beads.Bead{
			ID:     "t-reopened",
			Title:  "reopened after prior claim",
			Type:   "task",
			Status: "open",
			Metadata: map[string]string{
				beadmeta.RoutedToMetadataKey:  "rig/worker-a",
				beadmeta.SessionIDMetadataKey: "sess-old",
				"gc.claimed_at":               now.Add(-600 * time.Second).UTC().Format(time.RFC3339),
				dispatchAtMetadataKey:         dispatched,
			},
		}
		sessOld := makeDispatchSessionBead("sess-old", "rig/worker-a", "closed", map[string]string{
			beadmeta.CurrentClaimBeadIDMetadataKey: "t-reopened",
		})
		store := beads.NewMemStoreFrom(0, []beads.Bead{ticket, sessOld}, nil)

		exp := explainDispatch(dispatchExplainInput{
			Bead:         ticket,
			Now:          now,
			Cfg:          cfg,
			SessionStore: store,
			WorkStore:    store,
		})
		if exp.Reason == dispatchReasonClaimed {
			t.Fatalf("reopened ticket with stale gc.claimed_at/gc.session_id must not explain as claimed: %+v", exp)
		}
	})
}

func TestExplainStatusAndTickAreReadOnlyAndUseSeparateSessionStore(t *testing.T) {
	now := time.Date(2026, 12, 9, 4, 20, 30, 0, time.UTC)
	cityDir := t.TempDir()
	cfg := &config.City{
		Workspace: config.Workspace{Name: "split-city"},
		Dispatch:  config.DispatchConfig{Confirm: config.DispatchConfirmOn},
		Agents:    []config.Agent{{Name: "worker-a", Dir: "rig", MaxActiveSessions: intPtr(1)}},
	}
	workBead := beads.Bead{
		ID:     "t-split",
		Title:  "work in work store",
		Type:   "task",
		Status: "open",
		Metadata: map[string]string{
			beadmeta.RoutedToMetadataKey: "rig/worker-a",
			dispatchAtMetadataKey:        now.Add(-200 * time.Second).UTC().Format(time.RFC3339),
		},
	}
	busyBead := beads.Bead{
		ID:       "t-busy",
		Title:    "held in work store",
		Type:     "task",
		Status:   "in_progress",
		Assignee: "sess-relocated",
		Metadata: map[string]string{
			beadmeta.SessionIDMetadataKey: "sess-relocated",
			"gc.claimed_at":               now.Add(-5 * time.Minute).UTC().Format(time.RFC3339),
		},
	}
	sessBead := makeDispatchSessionBead("sess-relocated", "rig/worker-a", "active", map[string]string{
		beadmeta.CurrentClaimBeadIDMetadataKey: "t-busy",
	})

	// Work store has NO sessions; session store has the session row (split topology).
	workStore := beads.NewMemStoreFrom(0, []beads.Bead{workBead, busyBead}, nil)
	sessStore := beads.NewMemStoreFrom(0, []beads.Bead{sessBead}, nil)

	beforeWork, err := workStore.Get("t-split")
	if err != nil {
		t.Fatal(err)
	}
	beforeSess, err := sessStore.Get("sess-relocated")
	if err != nil {
		t.Fatal(err)
	}

	opts := dispatchScanOptions{
		CityPath:     cityDir,
		Cfg:          cfg,
		Now:          now,
		CityStore:    workStore,
		SessionStore: sessStore,
		MailStore:    workStore,
	}

	var tickOut, tickErr bytes.Buffer
	if code := runDispatchTick(opts, &tickOut, &tickErr); code != 0 {
		t.Fatalf("runDispatchTick exit = %d, stderr=%q", code, tickErr.String())
	}
	var statusOut, statusErr bytes.Buffer
	if code := runDispatchStatus(opts, &statusOut, &statusErr); code != 0 {
		t.Fatalf("runDispatchStatus exit = %d, stderr=%q", code, statusErr.String())
	}
	// Must have found the session in the relocated session store (lane_busy, not lane_asleep).
	if !strings.Contains(statusOut.String(), "queued: t-split behind t-busy") {
		t.Fatalf("status did not read session from relocated SessionStore:\n%s", statusOut.String())
	}

	// Read-only invariant: neither work store nor session store changed.
	afterWork, err := workStore.Get("t-split")
	if err != nil {
		t.Fatal(err)
	}
	afterSess, err := sessStore.Get("sess-relocated")
	if err != nil {
		t.Fatal(err)
	}
	if afterWork.Revision != beforeWork.Revision || afterWork.Status != beforeWork.Status || len(afterWork.Metadata) != len(beforeWork.Metadata) {
		t.Fatalf("work bead mutated: before=%+v after=%+v", beforeWork, afterWork)
	}
	if afterSess.Revision != beforeSess.Revision || afterSess.Status != beforeSess.Status || len(afterSess.Metadata) != len(beforeSess.Metadata) {
		t.Fatalf("session bead mutated: before=%+v after=%+v", beforeSess, afterSess)
	}

	// Verify health file exists at the exact expected path.
	if gotPath, wantPath := dispatchHealthPath(cityDir), filepath.Join(cityDir, ".gc", "dispatch", "never-silent-health.json"); gotPath != wantPath {
		t.Fatalf("dispatchHealthPath = %q, want %q", gotPath, wantPath)
	}
}

// Verify sessionpkg import stays referenced in test helpers if needed.
var _ = sessionpkg.Info{}
