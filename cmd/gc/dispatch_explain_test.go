package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/fsys"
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
			name: "7_not_ready_blocked_failed_dep",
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
					Title:  "failed blocker",
					Type:   "task",
					Status: "closed",
					Metadata: map[string]string{
						beadmeta.OutcomeMetadataKey: "fail",
					},
				},
			},
			wantReason:     dispatchReasonNotReady,
			wantLineSubstr: []string{"not slung:", "t-7 is blocked by t-dep (closed, failed)"},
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
			wantLineSubstr: []string{"not slung:", "t-8 is assigned to mayor; pass --reassign"},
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
			store := beads.NewMemStoreFrom(0, allBeads, nil)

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
					statusIn := in
					statusIn.StatusScan = true
					wantStatusLine := explainDispatch(statusIn).Line
					if !strings.Contains(statusOut.String(), wantStatusLine) {
						t.Errorf("status output missing explain line %q:\n%s", wantStatusLine, statusOut.String())
					}
				} else if strings.Contains(statusOut.String(), tc.bead.ID) {
					t.Errorf("status output unexpectedly listed claimed ticket %s:\n%s", tc.bead.ID, statusOut.String())
				}
			}
		})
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

func TestT1Opus7T2Opus3T2Codex16ExplainWordingEdges(t *testing.T) {
	now := time.Date(2026, 12, 10, 4, 20, 0, 0, time.UTC)

	t.Run("live_holder_moved_to_another_ticket_does_not_say_not_live", func(t *testing.T) {
		store := beads.NewMemStoreFrom(0, []beads.Bead{
			makeDispatchSessionBead("sess-a", "rig/worker-a", "active", map[string]string{
				"current_claim_bead_id": "t-other",
			}),
			{
				ID:        "t-other",
				Title:     "other work",
				Type:      "task",
				Status:    "in_progress",
				Assignee:  "sess-a",
				CreatedAt: now.Add(-5 * time.Minute),
				Metadata: map[string]string{
					beadmeta.SessionIDMetadataKey: "sess-a",
				},
			},
			{
				ID:        "t-1",
				Title:     "old work",
				Type:      "task",
				Status:    "in_progress",
				Assignee:  "sess-a",
				CreatedAt: now.Add(-10 * time.Minute),
				Metadata: map[string]string{
					beadmeta.RoutedToMetadataKey:   "rig/worker-a",
					beadmeta.SessionIDMetadataKey:  "sess-a",
					beadmeta.DispatchAtMetadataKey: now.Add(-10 * time.Minute).Format(time.RFC3339),
				},
			},
		}, nil)
		b, _ := store.Get("t-1")
		exp := explainDispatch(dispatchExplainInput{
			Bead:         b,
			Now:          now,
			SessionStore: store,
			WorkStore:    store,
		})
		if exp.Reason != dispatchReasonHolderGone {
			t.Fatalf("Reason = %q, want holder_gone (line=%q)", exp.Reason, exp.Line)
		}
		if strings.Contains(exp.Line, "not live") {
			t.Errorf("line falsely says 'not live' for live holder that moved to t-other: %q", exp.Line)
		}
		if !strings.Contains(exp.Line, "live") || !strings.Contains(exp.Line, "t-other") {
			t.Errorf("line = %q, want mention of live holder holding t-other", exp.Line)
		}
	})

	t.Run("live_holder_row_names_no_claim_does_not_say_not_live", func(t *testing.T) {
		store := beads.NewMemStoreFrom(0, []beads.Bead{
			makeDispatchSessionBead("sess-a", "rig/worker-a", "active", nil),
			{
				ID:        "t-1",
				Title:     "claimed via bd update",
				Type:      "task",
				Status:    "in_progress",
				Assignee:  "rig/worker-a",
				CreatedAt: now.Add(-5 * time.Minute),
				Metadata: map[string]string{
					beadmeta.RoutedToMetadataKey:   "rig/worker-a",
					beadmeta.DispatchAtMetadataKey: now.Add(-5 * time.Minute).Format(time.RFC3339),
				},
			},
		}, nil)
		b, _ := store.Get("t-1")
		exp := explainDispatch(dispatchExplainInput{
			Bead:         b,
			Now:          now,
			SessionStore: store,
			WorkStore:    store,
		})
		if exp.Reason != dispatchReasonHolderGone {
			t.Fatalf("Reason = %q, want holder_gone (line=%q)", exp.Reason, exp.Line)
		}
		if strings.Contains(exp.Line, "not live") {
			t.Errorf("line falsely says 'not live' when holder is live with empty claim row: %q", exp.Line)
		}
		if !strings.Contains(exp.Line, "row names no claim") {
			t.Errorf("line = %q, want 'row names no claim'", exp.Line)
		}
	})

	t.Run("pool_with_live_busy_session_and_spare_capacity_does_not_say_no_live_session", func(t *testing.T) {
		cfg := &config.City{
			Agents: []config.Agent{
				{Name: "pool", Dir: "rig", MaxActiveSessions: intPtr(2)},
			},
		}
		store := beads.NewMemStoreFrom(0, []beads.Bead{
			makeDispatchSessionBead("sess-1", "rig/pool", "active", map[string]string{
				"current_claim_bead_id": "t-busy",
			}),
			{
				ID:        "t-busy",
				Title:     "busy",
				Type:      "task",
				Status:    "in_progress",
				Assignee:  "sess-1",
				CreatedAt: now.Add(-2 * time.Minute),
				Metadata:  map[string]string{beadmeta.SessionIDMetadataKey: "sess-1"},
			},
			{
				ID:        "t-wait",
				Title:     "waiting",
				Type:      "task",
				Status:    "open",
				CreatedAt: now.Add(-1 * time.Minute),
				Metadata: map[string]string{
					beadmeta.RoutedToMetadataKey:   "rig/pool",
					beadmeta.DispatchAtMetadataKey: now.Add(-1 * time.Minute).Format(time.RFC3339),
				},
			},
		}, nil)
		b, _ := store.Get("t-wait")
		exp := explainDispatch(dispatchExplainInput{
			Bead:         b,
			Now:          now,
			Cfg:          cfg,
			SessionStore: store,
			WorkStore:    store,
		})
		if strings.Contains(exp.Line, "no live session") {
			t.Errorf("line falsely says 'no live session' when 1 of 2 pool sessions is live busy: %q", exp.Line)
		}
		if !strings.Contains(exp.Line, "1 of 2") {
			t.Errorf("line = %q, want spare-capacity wording mentioning '1 of 2'", exp.Line)
		}
	})

	t.Run("parked_ticket_reads_park_reason_and_park_failures", func(t *testing.T) {
		b := beads.Bead{
			ID:        "t-park",
			Title:     "parked",
			Type:      "task",
			Status:    "open",
			CreatedAt: now.Add(-5 * time.Minute),
			Metadata: map[string]string{
				beadmeta.RoutedToMetadataKey:     "rig/worker-a",
				beadmeta.ParkedAtMetadataKey:     now.Add(-2 * time.Minute).Format(time.RFC3339),
				beadmeta.ParkReasonMetadataKey:   "worktree creation refused",
				beadmeta.ParkFailuresMetadataKey: "3",
			},
		}
		exp := explainDispatch(dispatchExplainInput{
			Bead: b,
			Now:  now,
		})
		if exp.Reason != dispatchReasonStartFailed {
			t.Fatalf("Reason = %q, want start_failed (line=%q)", exp.Reason, exp.Line)
		}
		if strings.Contains(exp.Line, "unknown error") {
			t.Errorf("line fell back to 'unknown error' instead of reading gc.park_reason: %q", exp.Line)
		}
		if !strings.Contains(exp.Line, "worktree creation refused") || !strings.Contains(exp.Line, "3 times") {
			t.Errorf("line = %q, want park_reason and '3 times'", exp.Line)
		}
	})

	t.Run("routed_held_ticket_in_status_does_not_say_not_slung", func(t *testing.T) {
		store := beads.NewMemStoreFrom(0, []beads.Bead{
			{
				ID:        "t-held",
				Title:     "force-slung held ticket",
				Type:      "task",
				Status:    "open",
				Labels:    []string{"hold:external"},
				CreatedAt: now.Add(-10 * time.Minute),
				Metadata: map[string]string{
					beadmeta.RoutedToMetadataKey:   "rig/worker-a",
					beadmeta.DispatchAtMetadataKey: now.Add(-10 * time.Minute).Format(time.RFC3339),
				},
			},
		}, nil)
		_, explanations, err := buildDispatchHealth(dispatchScanOptions{
			Cfg:          &config.City{Dispatch: config.DispatchConfig{Confirm: config.DispatchConfirmOn}},
			Now:          now,
			CityStore:    store,
			SessionStore: store,
		})
		if err != nil {
			t.Fatalf("buildDispatchHealth() error = %v", err)
		}
		if len(explanations) != 1 {
			t.Fatalf("len(explanations) = %d, want 1", len(explanations))
		}
		if strings.HasPrefix(explanations[0].Line, "not slung:") {
			t.Errorf("status line for already-routed held ticket starts with 'not slung:': %q", explanations[0].Line)
		}
		if !strings.Contains(explanations[0].Line, "rig/worker-a") || !strings.Contains(explanations[0].Line, "hold:external") {
			t.Errorf("status line = %q, want route target rig/worker-a and hold:external", explanations[0].Line)
		}
	})
}

func TestT1OpusR2_1InertDoctorHelperRemoved(t *testing.T) {
	src, err := os.ReadFile("dispatch_explain.go")
	if err != nil {
		t.Fatalf("ReadFile(dispatch_explain.go): %v", err)
	}
	if strings.Contains(string(src), "doctorIdleInstancesForExplain") {
		t.Errorf("dispatch_explain.go still contains inert doctorIdleInstancesForExplain helper")
	}

	now := time.Date(2026, 12, 10, 4, 20, 0, 0, time.UTC)
	store := beads.NewMemStoreFrom(0, []beads.Bead{
		makeDispatchSessionBead("sess-2", "rig/worker-a", "active", map[string]string{"session_name": "z-name"}),
		makeDispatchSessionBead("sess-1", "rig/worker-a", "active", map[string]string{"session_name": "a-name"}),
		{
			ID:        "t-1",
			Title:     "routed",
			Type:      "task",
			Status:    "open",
			CreatedAt: now.Add(-5 * time.Minute),
			Metadata:  map[string]string{beadmeta.RoutedToMetadataKey: "rig/worker-a"},
		},
	}, nil)
	b, _ := store.Get("t-1")
	exp := explainDispatch(dispatchExplainInput{Bead: b, Now: now, SessionStore: store, WorkStore: store})
	if exp.Reason != dispatchReasonSessionStartedNoClaim {
		t.Fatalf("Reason = %q, want session_started_no_claim", exp.Reason)
	}
	if got := strings.Join(exp.IdleInstances, ","); got != "a-name,z-name" {
		t.Fatalf("IdleInstances = %q, want a-name,z-name", got)
	}
}

func TestT1Codex6DeadRuntimeAndPendingCreateNotLive(t *testing.T) {
	now := time.Date(2026, 12, 10, 4, 20, 0, 0, time.UTC)

	t.Run("creating_and_start_pending_not_live", func(t *testing.T) {
		for _, state := range []string{"creating", "start-pending"} {
			t.Run(state, func(t *testing.T) {
				store := beads.NewMemStoreFrom(0, []beads.Bead{
					makeDispatchSessionBead("sess-pending", "rig/worker-a", state, map[string]string{
						"current_claim_bead_id": "t-1",
					}),
					{
						ID:        "t-1",
						Title:     "pending claim",
						Type:      "task",
						Status:    "in_progress",
						Assignee:  "sess-pending",
						CreatedAt: now.Add(-5 * time.Minute),
						Metadata: map[string]string{
							beadmeta.RoutedToMetadataKey:  "rig/worker-a",
							beadmeta.SessionIDMetadataKey: "sess-pending",
						},
					},
				}, nil)
				b, _ := store.Get("t-1")
				exp := explainDispatch(dispatchExplainInput{
					Bead:         b,
					Now:          now,
					SessionStore: store,
					WorkStore:    store,
				})
				if exp.Reason == dispatchReasonClaimed {
					t.Errorf("state=%q classified as claimed, want holder_gone (line=%q)", state, exp.Line)
				}
			})
		}
	})

	t.Run("dead_runtime_session_reported_holder_gone_by_dispatch_status", func(t *testing.T) {
		configureIsolatedRuntimeEnv(t)
		t.Setenv("GC_BEADS", "file")

		cityDir := t.TempDir()
		if err := ensureScopedFileStoreLayout(cityDir); err != nil {
			t.Fatal(err)
		}
		if err := ensurePersistedScopeLocalFileStore(cityDir); err != nil {
			t.Fatal(err)
		}

		// Exec session provider that reports every session as NOT running.
		scriptPath := filepath.Join(cityDir, "dead-session-provider.sh")
		script := "#!/bin/sh\ncase \"$1\" in\n  is-running) printf 'false\\n'; exit 0 ;;\n  *) exit 0 ;;\nesac\n"
		if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}

		cityTOML := fmt.Sprintf("%s\n[workspace]\nprefix = \"ct\"\n\n[beads]\nprovider = \"file\"\n\n[session]\nprovider = %q\n\n[dispatch]\nconfirm = \"on\"\n\n[[agent]]\nname = \"worker-a\"\nmax_active_sessions = 1\n",
			builtinImportsTOML("core"), "exec:"+scriptPath)
		if err := os.WriteFile(filepath.Join(cityDir, "city.toml"), []byte(cityTOML), 0o644); err != nil {
			t.Fatal(err)
		}
		siteTOML := "workspace_name = \"dead-rt\"\nworkspace_prefix = \"ct\"\n"
		if err := os.WriteFile(filepath.Join(cityDir, ".gc", "site.toml"), []byte(siteTOML), 0o644); err != nil {
			t.Fatal(err)
		}
		writeBuiltinImportsLock(t, cityDir, "core")

		store, err := openStoreAtForCity(cityDir, cityDir)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = closeBeadStoreHandle(store) }()

		sess, err := store.Create(beads.Bead{
			Title:  "worker-a",
			Type:   "session",
			Labels: []string{"gc:session"},
			Metadata: map[string]string{
				"template":           "worker-a",
				"alias":              "worker-a",
				"agent_name":         "worker-a",
				"state":              "active",
				"session_name":       "dead-sess-proc",
				"continuation_epoch": "1",
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		ticket, err := store.Create(beads.Bead{
			Title:    "stale claimed work",
			Type:     "task",
			Assignee: sess.ID,
			Metadata: map[string]string{
				beadmeta.RoutedToMetadataKey:   "worker-a",
				beadmeta.SessionIDMetadataKey:  sess.ID,
				beadmeta.DispatchAtMetadataKey: time.Now().UTC().Add(-10 * time.Minute).Format(time.RFC3339),
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		inProg := "in_progress"
		if err := store.Update(ticket.ID, beads.UpdateOpts{Status: &inProg}); err != nil {
			t.Fatal(err)
		}
		if err := store.SetMetadata(sess.ID, "current_claim_bead_id", ticket.ID); err != nil {
			t.Fatal(err)
		}

		t.Chdir(cityDir)
		t.Setenv("GC_CITY", cityDir)
		t.Setenv("GC_CITY_PATH", cityDir)
		t.Setenv("GC_SESSION", "exec:"+scriptPath)
		origCityFlag := cityFlag
		cityFlag = cityDir
		t.Cleanup(func() { cityFlag = origCityFlag })

		var out, errBuf bytes.Buffer
		if code := cmdDispatchStatus(&out, &errBuf); code != 0 {
			t.Fatalf("cmdDispatchStatus exit = %d, stderr=%q", code, errBuf.String())
		}
		if !strings.Contains(out.String(), "holder_gone:") || !strings.Contains(out.String(), ticket.ID) {
			t.Fatalf("dead runtime session disappeared as claimed; status output:\n%s", out.String())
		}
	})
}

func TestT1Codex7T2Codex1ReadinessUsesStoreDepsAndBlockedOutcome(t *testing.T) {
	now := time.Date(2026, 12, 10, 4, 20, 0, 0, time.UTC)

	t.Run("file_store_DepAdd_blocks_edge", func(t *testing.T) {
		fsStore, err := beads.OpenFileStore(fsys.OSFS{}, filepath.Join(t.TempDir(), "beads.json"))
		if err != nil {
			t.Fatal(err)
		}
		blocker, err := fsStore.Create(beads.Bead{Title: "blocker", Type: "task"})
		if err != nil {
			t.Fatal(err)
		}
		target, err := fsStore.Create(beads.Bead{
			Title:    "blocked task",
			Type:     "task",
			Metadata: map[string]string{beadmeta.RoutedToMetadataKey: "rig/worker-a"},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := fsStore.DepAdd(target.ID, blocker.ID, "blocks"); err != nil {
			t.Fatal(err)
		}
		loaded, err := fsStore.Get(target.ID)
		if err != nil {
			t.Fatal(err)
		}
		exp := explainDispatch(dispatchExplainInput{
			Bead:      loaded,
			Now:       now,
			WorkStore: fsStore,
		})
		if exp.Reason != dispatchReasonNotReady {
			t.Fatalf("FileStore DepAdd blocks edge: Reason = %q, want not_ready (line=%q)", exp.Reason, exp.Line)
		}
		if !strings.Contains(exp.Line, blocker.ID) {
			t.Errorf("line = %q, want blocker ID %s", exp.Line, blocker.ID)
		}
	})

	t.Run("closed_blocker_with_work_outcome_blocked", func(t *testing.T) {
		store := beads.NewMemStoreFrom(0, []beads.Bead{
			{
				ID:     "t-blocker",
				Title:  "blocked blocker",
				Type:   "task",
				Status: "closed",
				Metadata: map[string]string{
					beadmeta.WorkOutcomeMetadataKey: "blocked",
				},
			},
			{
				ID:     "t-child",
				Title:  "dependent",
				Type:   "task",
				Status: "open",
				Dependencies: []beads.Dep{
					{IssueID: "t-child", DependsOnID: "t-blocker", Type: "blocks"},
				},
			},
		}, nil)
		b, _ := store.Get("t-child")
		exp := explainDispatch(dispatchExplainInput{
			Bead:      b,
			Now:       now,
			WorkStore: store,
		})
		if exp.Reason != dispatchReasonNotReady {
			t.Fatalf("closed blocker with gc.work_outcome=blocked: Reason = %q, want not_ready (line=%q)", exp.Reason, exp.Line)
		}
	})

	t.Run("is_blocked_and_indefinitely_deferred_normalized_fields", func(t *testing.T) {
		b1 := beads.Bead{ID: "t-bd-blk", Type: "task", Status: "open", IsBlocked: boolPtr(true)}
		exp1 := explainDispatch(dispatchExplainInput{Bead: b1, Now: now})
		if exp1.Reason != dispatchReasonNotReady {
			t.Errorf("IsBlocked=true: Reason = %q, want not_ready (line=%q)", exp1.Reason, exp1.Line)
		}

		b2 := beads.Bead{ID: "t-indef-def", Type: "task", Status: "open", IndefinitelyDeferred: true}
		exp2 := explainDispatch(dispatchExplainInput{Bead: b2, Now: now})
		if exp2.Reason != dispatchReasonNotReady {
			t.Errorf("IndefinitelyDeferred=true: Reason = %q, want not_ready (line=%q)", exp2.Reason, exp2.Line)
		}
	})

	t.Run("waits_for_satisfied_by_store_readiness_not_falsely_refused", func(t *testing.T) {
		store := beads.NewMemStoreFrom(0, []beads.Bead{
			{ID: "t-spawner", Title: "spawner", Type: "task", Status: "open"},
			{
				ID:        "t-gate",
				Title:     "waits-for gate",
				Type:      "task",
				Status:    "open",
				IsBlocked: boolPtr(false),
				Dependencies: []beads.Dep{
					{IssueID: "t-gate", DependsOnID: "t-spawner", Type: "waits-for"},
				},
			},
		}, nil)
		b, _ := store.Get("t-gate")
		exp := explainDispatch(dispatchExplainInput{
			Bead:           b,
			Now:            now,
			WorkStore:      store,
			TargetOverride: "rig/worker-a",
		})
		if exp.Reason == dispatchReasonNotReady {
			t.Errorf("waits-for with IsBlocked=false falsely refused as not_ready: %q", exp.Line)
		}
	})
}

func TestT1Codex9T2Codex6PoolCapacityAndAvailableSlotNotSuppressed(t *testing.T) {
	now := time.Date(2026, 12, 10, 4, 20, 0, 0, time.UTC)

	t.Run("unlimited_pool_with_one_busy_session_is_not_lane_busy", func(t *testing.T) {
		cfg := &config.City{
			Agents: []config.Agent{
				{Name: "pool", Dir: "rig"}, // nil MaxActiveSessions => unlimited
			},
		}
		store := beads.NewMemStoreFrom(0, []beads.Bead{
			makeDispatchSessionBead("sess-1", "rig/pool", "active", map[string]string{"current_claim_bead_id": "t-busy"}),
			{ID: "t-busy", Type: "task", Status: "in_progress", Assignee: "sess-1", Metadata: map[string]string{beadmeta.SessionIDMetadataKey: "sess-1"}},
			{ID: "t-next", Type: "task", Status: "open", Metadata: map[string]string{beadmeta.RoutedToMetadataKey: "rig/pool"}},
		}, nil)
		b, _ := store.Get("t-next")
		exp := explainDispatch(dispatchExplainInput{Bead: b, Now: now, Cfg: cfg, SessionStore: store, WorkStore: store})
		if exp.Reason == dispatchReasonLaneBusy || exp.Queued {
			t.Fatalf("unlimited pool with 1 busy session returned Reason=%q Queued=%v (line=%q), want spare capacity (not queued/lane_busy)", exp.Reason, exp.Queued, exp.Line)
		}
	})

	t.Run("rig_inherited_cap_two_with_one_busy_session_is_not_lane_busy", func(t *testing.T) {
		cfg := &config.City{
			Rigs:   []config.Rig{{Name: "rig", MaxActiveSessions: intPtr(2)}},
			Agents: []config.Agent{{Name: "pool", Dir: "rig"}},
		}
		store := beads.NewMemStoreFrom(0, []beads.Bead{
			makeDispatchSessionBead("sess-1", "rig/pool", "active", map[string]string{"current_claim_bead_id": "t-busy"}),
			{ID: "t-busy", Type: "task", Status: "in_progress", Assignee: "sess-1", Metadata: map[string]string{beadmeta.SessionIDMetadataKey: "sess-1"}},
			{ID: "t-next", Type: "task", Status: "open", Metadata: map[string]string{beadmeta.RoutedToMetadataKey: "rig/pool"}},
		}, nil)
		b, _ := store.Get("t-next")
		exp := explainDispatch(dispatchExplainInput{Bead: b, Now: now, Cfg: cfg, SessionStore: store, WorkStore: store})
		if exp.Reason == dispatchReasonLaneBusy || exp.Queued {
			t.Fatalf("rig-inherited cap=2 with 1 busy returned Reason=%q Queued=%v (line=%q), want not queued", exp.Reason, exp.Queued, exp.Line)
		}
	})

	t.Run("bounded_pool_with_one_held_and_one_asleep_slot_picks_asleep_not_held", func(t *testing.T) {
		cfg := &config.City{
			Agents: []config.Agent{{Name: "pool", Dir: "rig", MaxActiveSessions: intPtr(2)}},
		}
		store := beads.NewMemStoreFrom(0, []beads.Bead{
			makeDispatchSessionBead("sess-held", "rig/pool", "asleep", map[string]string{
				"held_until": now.Add(30 * time.Minute).Format(time.RFC3339),
			}),
			makeDispatchSessionBead("sess-asleep", "rig/pool", "asleep", nil),
			{ID: "t-next", Type: "task", Status: "open", Metadata: map[string]string{beadmeta.RoutedToMetadataKey: "rig/pool"}},
		}, nil)
		b, _ := store.Get("t-next")
		exp := explainDispatch(dispatchExplainInput{Bead: b, Now: now, Cfg: cfg, SessionStore: store, WorkStore: store})
		if exp.Reason != dispatchReasonLaneAsleep || exp.SessionID != "sess-asleep" {
			t.Fatalf("bounded pool with 1 held + 1 asleep returned Reason=%q SessionID=%q (line=%q), want lane_asleep targeting sess-asleep", exp.Reason, exp.SessionID, exp.Line)
		}
	})
}

func TestT1Codex10MissingTriggerBeadNotConfirmedWorkOrClosedWorkspace(t *testing.T) {
	now := time.Date(2026, 12, 10, 4, 20, 0, 0, time.UTC)

	t.Run("live_session_with_missing_trigger_bead_not_reported_busy", func(t *testing.T) {
		store := beads.NewMemStoreFrom(0, []beads.Bead{
			makeDispatchSessionBead("sess-a", "rig/worker-a", "active", map[string]string{
				"gc.trigger_bead_id": "t-deleted",
			}),
			{ID: "t-next", Type: "task", Status: "open", Metadata: map[string]string{beadmeta.RoutedToMetadataKey: "rig/worker-a"}},
		}, nil)
		b, _ := store.Get("t-next")
		exp := explainDispatch(dispatchExplainInput{Bead: b, Now: now, SessionStore: store, WorkStore: store})
		if exp.Reason == dispatchReasonLaneBusy || exp.Behind == "t-deleted" {
			t.Fatalf("missing trigger bead reported as confirmed busy work: Reason=%q Behind=%q Line=%q", exp.Reason, exp.Behind, exp.Line)
		}
	})

	t.Run("drained_session_with_missing_trigger_bead_not_reported_workspace_bound", func(t *testing.T) {
		store := beads.NewMemStoreFrom(0, []beads.Bead{
			makeDispatchSessionBead("sess-a", "rig/worker-a", "drained", map[string]string{
				"gc.trigger_bead_id": "t-deleted",
			}),
			{ID: "t-next", Type: "task", Status: "open", Metadata: map[string]string{beadmeta.RoutedToMetadataKey: "rig/worker-a"}},
		}, nil)
		b, _ := store.Get("t-next")
		exp := explainDispatch(dispatchExplainInput{Bead: b, Now: now, SessionStore: store, WorkStore: store})
		if exp.Reason == dispatchReasonWorkspaceBound {
			t.Fatalf("missing trigger bead on drained session reported as workspace_bound (closed): Line=%q", exp.Line)
		}
	})
}

func TestT1Codex11RenamedLiveHolderFoundViaAssigneeIdentities(t *testing.T) {
	now := time.Date(2026, 12, 10, 4, 20, 0, 0, time.UTC)
	store := beads.NewMemStoreFrom(0, []beads.Bead{
		makeDispatchSessionBead("sess-1", "rig/worker-new", "active", map[string]string{
			"alias":                     "rig/worker-new",
			"alias_history":             "rig/worker-old",
			"configured_named_identity": "rig/named-lane",
			"current_claim_bead_id":     "t-1",
		}),
		{
			ID:        "t-1",
			Title:     "in progress under old alias",
			Type:      "task",
			Status:    "in_progress",
			Assignee:  "rig/worker-old",
			CreatedAt: now.Add(-5 * time.Minute),
			Metadata: map[string]string{
				beadmeta.RoutedToMetadataKey: "rig/worker-new",
			},
		},
	}, nil)
	sessions, err := sessionFrontDoor(store).List("", "")
	if err != nil {
		t.Fatal(err)
	}
	if s, ok := findDispatchSession(sessions, "rig/worker-old"); !ok || s.ID != "sess-1" {
		t.Fatalf("findDispatchSession(alias_history=%q) = (%q, %v), want (sess-1, true)", "rig/worker-old", s.ID, ok)
	}
	if s, ok := findDispatchSession(sessions, "rig/named-lane"); !ok || s.ID != "sess-1" {
		t.Fatalf("findDispatchSession(configured_named_identity=%q) = (%q, %v), want (sess-1, true)", "rig/named-lane", s.ID, ok)
	}
	b, _ := store.Get("t-1")
	exp := explainDispatch(dispatchExplainInput{Bead: b, Now: now, SessionStore: store, WorkStore: store})
	if exp.Reason != dispatchReasonClaimed || exp.SessionID != "sess-1" {
		t.Fatalf("renamed live holder matched via AliasHistory: Reason=%q SessionID=%q (line=%q), want claimed by sess-1", exp.Reason, exp.SessionID, exp.Line)
	}
}

func TestT2Opus1Opus2Codex3ExplainClaimRequiresOwnClaimAndTargetLane(t *testing.T) {
	now := time.Date(2026, 12, 10, 4, 20, 0, 0, time.UTC)

	t.Run("trigger_only_without_current_claim_not_claimed", func(t *testing.T) {
		store := beads.NewMemStoreFrom(0, []beads.Bead{
			makeDispatchSessionBead("sess-a", "rig/worker-a", "active", map[string]string{
				"gc.trigger_bead_id": "t-1",
			}),
			{
				ID:        "t-1",
				Title:     "manually marked in_progress",
				Type:      "task",
				Status:    "in_progress",
				Assignee:  "human",
				CreatedAt: now.Add(-5 * time.Minute),
				Metadata:  map[string]string{beadmeta.RoutedToMetadataKey: "rig/worker-a"},
			},
		}, nil)
		b, _ := store.Get("t-1")
		exp := explainDispatch(dispatchExplainInput{Bead: b, Now: now, SessionStore: store, WorkStore: store})
		if exp.Reason == dispatchReasonClaimed {
			t.Fatalf("trigger-only session without current_claim_bead_id returned claimed: %q", exp.Line)
		}
	})

	t.Run("live_claim_on_other_lane_refused_for_different_target_override", func(t *testing.T) {
		store := beads.NewMemStoreFrom(0, []beads.Bead{
			makeDispatchSessionBead("sess-b", "rig/worker-b", "active", map[string]string{
				"current_claim_bead_id": "t-1",
			}),
			{
				ID:        "t-1",
				Title:     "held by worker-b",
				Type:      "task",
				Status:    "in_progress",
				Assignee:  "sess-b",
				CreatedAt: now.Add(-5 * time.Minute),
				Metadata: map[string]string{
					beadmeta.RoutedToMetadataKey:  "rig/worker-b",
					beadmeta.SessionIDMetadataKey: "sess-b",
				},
			},
		}, nil)
		b, _ := store.Get("t-1")
		exp := explainDispatch(dispatchExplainInput{
			Bead:           b,
			Now:            now,
			SessionStore:   store,
			WorkStore:      store,
			TargetOverride: "rig/worker-a",
		})
		if exp.Reason == dispatchReasonClaimed || exp.ExitCode != 2 {
			t.Fatalf("slinging ticket held by rig/worker-b to rig/worker-a returned Reason=%q ExitCode=%d (line=%q), want exit 2 refusal", exp.Reason, exp.ExitCode, exp.Line)
		}
	})
}
