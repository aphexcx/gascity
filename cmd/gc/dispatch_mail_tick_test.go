package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/mail/beadmail"
	"github.com/gastownhall/gascity/internal/runtime/tmux"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
)

func TestDispatchMailTickEndedSessionForwardAndReturn(t *testing.T) {
	baseTime := time.Date(2026, 12, 9, 4, 0, 0, 0, time.UTC)

	t.Run("forwards_to_live_holder_of_reader_ticket_and_archives_original_once", func(t *testing.T) {
		cityDir := t.TempDir()
		cfg := &config.City{
			Workspace: config.Workspace{Name: "tick-city"},
			Dispatch:  config.DispatchConfig{Confirm: config.DispatchConfirmOn},
			Session:   config.SessionConfig{ParkAlertTo: "mayor"},
			Agents: []config.Agent{
				{Name: "shepherd", Provider: "claude"},
				{Name: "worker-a", Dir: "rig", Provider: "claude"},
				{Name: "worker-b", Dir: "rig", Provider: "claude"},
			},
		}
		store := beads.NewMemStoreFrom(0, []beads.Bead{
			{
				ID:       "t-42",
				Title:    "tracked work",
				Type:     "task",
				Status:   "in_progress",
				Assignee: "sess-new",
				Metadata: map[string]string{beadmeta.SessionIDMetadataKey: "sess-new"},
			},
			makeDispatchSessionBead("sess-shep", "shepherd", "active", map[string]string{
				"alias":    "shepherd",
				"provider": "claude",
			}),
			{
				ID:     "sess-dead",
				Type:   "session",
				Status: "closed",
				Labels: []string{"gc:session"},
				Metadata: map[string]string{
					"alias":                                "rig/worker-a",
					"template":                             "rig/worker-a",
					"state":                                "closed",
					"session_name":                         "sess-dead",
					beadmeta.CurrentClaimBeadIDMetadataKey: "t-42",
				},
			},
			makeDispatchSessionBead("sess-new", "rig/worker-b", "active", map[string]string{
				"alias":                                "rig/worker-b",
				"provider":                             "claude",
				beadmeta.CurrentClaimBeadIDMetadataKey: "t-42",
			}),
			{
				ID:          "m-orig",
				Title:       "ruling on t-42",
				Description: "please adjust plan",
				Type:        "message",
				Status:      "open",
				From:        "shepherd",
				Assignee:    "rig/worker-a",
				CreatedAt:   baseTime,
				Metadata: map[string]string{
					"mail.notify":         "true",
					"mail.reader_session": "sess-dead",
					"mail.reader_ticket":  "t-42",
					"mail.sender_session": "sess-shep",
				},
			},
		}, nil)

		var stdout, stderr bytes.Buffer
		opts := dispatchScanOptions{
			CityPath:     cityDir,
			Cfg:          cfg,
			Now:          baseTime.Add(1 * time.Minute),
			CityStore:    store,
			SessionStore: store,
			MailStore:    store,
		}
		if code := runDispatchTick(opts, &stdout, &stderr); code != 0 {
			t.Fatalf("first tick exit = %d; stderr=%q", code, stderr.String())
		}

		// Original must be marked AND archived in the same pass.
		orig, err := store.Get("m-orig")
		if err != nil {
			t.Fatal(err)
		}
		if orig.Status != "closed" {
			t.Fatalf("original mail status = %q, want closed (archived)", orig.Status)
		}
		if orig.Metadata["mail.returned_at"] == "" {
			t.Fatalf("original mail missing mail.returned_at mark")
		}

		// New holder (rig/worker-b) must have the forwarded message.
		inbox, err := beadmail.New(store).Inbox("rig/worker-b")
		if err != nil {
			t.Fatal(err)
		}
		if len(inbox) != 1 {
			t.Fatalf("rig/worker-b inbox len = %d, want 1 forwarded message", len(inbox))
		}

		// Second tick is a safe no-op (no duplicate forward).
		if code := runDispatchTick(opts, &stdout, &stderr); code != 0 {
			t.Fatalf("second tick exit = %d; stderr=%q", code, stderr.String())
		}
		inbox2, err := beadmail.New(store).Inbox("rig/worker-b")
		if err != nil {
			t.Fatal(err)
		}
		if len(inbox2) != 1 {
			t.Fatalf("after second tick rig/worker-b inbox len = %d, want 1", len(inbox2))
		}
	})

	t.Run("never_forwards_back_to_sender_and_returns_once_archiving_original", func(t *testing.T) {
		cityDir := t.TempDir()
		cfg := &config.City{
			Workspace: config.Workspace{Name: "tick-city"},
			Dispatch:  config.DispatchConfig{Confirm: config.DispatchConfirmOn},
			Session:   config.SessionConfig{ParkAlertTo: "mayor"},
			Agents: []config.Agent{
				{Name: "shepherd", Provider: "claude"},
				{Name: "worker-a", Dir: "rig", Provider: "claude"},
			},
		}
		store := beads.NewMemStoreFrom(0, []beads.Bead{
			{
				ID:       "t-shep",
				Title:    "shepherd ticket",
				Type:     "task",
				Status:   "in_progress",
				Assignee: "sess-shep",
				Metadata: map[string]string{beadmeta.SessionIDMetadataKey: "sess-shep"},
			},
			makeDispatchSessionBead("sess-shep", "shepherd", "active", map[string]string{
				"alias":                                "shepherd",
				"provider":                             "claude",
				beadmeta.CurrentClaimBeadIDMetadataKey: "t-shep",
			}),
			{
				ID:     "sess-dead",
				Type:   "session",
				Status: "closed",
				Labels: []string{"gc:session"},
				Metadata: map[string]string{
					"alias":        "rig/worker-a",
					"template":     "rig/worker-a",
					"state":        "closed",
					"session_name": "sess-dead",
				},
			},
			// A new session starts on the same lane address rig/worker-a!
			makeDispatchSessionBead("sess-lane-next", "rig/worker-a", "active", map[string]string{
				"alias":    "rig/worker-a",
				"provider": "claude",
			}),
			{
				ID:          "m-to-lane",
				Title:       "old lane ruling",
				Description: "must not reach next lane session",
				Type:        "message",
				Status:      "open",
				From:        "shepherd",
				Assignee:    "rig/worker-a",
				CreatedAt:   baseTime,
				Metadata: map[string]string{
					"mail.notify":         "true",
					"mail.reader_session": "sess-dead",
					"mail.reader_ticket":  "t-shep", // held by sender itself -> must NOT forward, must RETURN!
					"mail.sender_session": "sess-shep",
				},
			},
		}, nil)

		var stdout, stderr bytes.Buffer
		opts := dispatchScanOptions{
			CityPath:     cityDir,
			Cfg:          cfg,
			Now:          baseTime.Add(1 * time.Minute),
			CityStore:    store,
			SessionStore: store,
			MailStore:    store,
		}
		if code := runDispatchTick(opts, &stdout, &stderr); code != 0 {
			t.Fatalf("first tick exit = %d; stderr=%q", code, stderr.String())
		}
		// Run tick a second time to assert RETURNED once!
		if code := runDispatchTick(opts, &stdout, &stderr); code != 0 {
			t.Fatalf("second tick exit = %d; stderr=%q", code, stderr.String())
		}

		// Original must be archived so sess-lane-next does NOT see it.
		laneInbox, err := beadmail.New(store).Inbox("rig/worker-a")
		if err != nil {
			t.Fatal(err)
		}
		if len(laneInbox) != 0 {
			t.Fatalf("next lane session still saw %d unread messages (original not archived)", len(laneInbox))
		}

		// Shepherd must receive exactly ONE RETURNED mail naming original ID and subject.
		shepInbox, err := beadmail.New(store).Inbox("shepherd")
		if err != nil {
			t.Fatal(err)
		}
		if len(shepInbox) != 1 {
			t.Fatalf("shepherd inbox len = %d, want 1 RETURNED mail", len(shepInbox))
		}
		if !strings.Contains(shepInbox[0].Subject, "RETURNED") || !strings.Contains(shepInbox[0].Subject, "m-to-lane") {
			t.Fatalf("RETURNED subject = %q, want RETURNED + original ID m-to-lane", shepInbox[0].Subject)
		}
	})

	t.Run("sender_ended_falls_back_to_park_alert_to_and_returned_mail_never_returns", func(t *testing.T) {
		cityDir := t.TempDir()
		cfg := &config.City{
			Workspace: config.Workspace{Name: "tick-city"},
			Dispatch:  config.DispatchConfig{Confirm: config.DispatchConfirmOn},
			Session:   config.SessionConfig{ParkAlertTo: "mayor"},
			Agents: []config.Agent{
				{Name: "mayor", Provider: "claude"},
				{Name: "pool-w", Dir: "rig", Provider: "claude", MaxActiveSessions: intPtr(2)},
			},
		}
		store := beads.NewMemStoreFrom(0, []beads.Bead{
			makeDispatchSessionBead("sess-mayor", "mayor", "active", map[string]string{
				"alias":    "mayor",
				"provider": "claude",
			}),
			{
				ID:     "sess-sender-dead",
				Type:   "session",
				Status: "closed",
				Labels: []string{"gc:session"},
				Metadata: map[string]string{
					"template":     "rig/pool-w",
					"state":        "closed",
					"session_name": "sess-sender-dead",
					"pool_managed": "true",
				},
			},
			{
				ID:     "sess-reader-dead",
				Type:   "session",
				Status: "closed",
				Labels: []string{"gc:session"},
				Metadata: map[string]string{
					"template":     "rig/pool-w",
					"state":        "closed",
					"session_name": "sess-reader-dead",
					"pool_managed": "true",
				},
			},
			{
				ID:          "m-both-dead",
				Title:       "orphan message",
				Description: "sender also ended",
				Type:        "message",
				Status:      "open",
				From:        "sess-sender-dead",
				Assignee:    "sess-reader-dead",
				CreatedAt:   baseTime,
				Metadata: map[string]string{
					"mail.notify":         "true",
					"mail.reader_session": "sess-reader-dead",
					"mail.sender_session": "sess-sender-dead",
				},
			},
		}, nil)

		var stdout, stderr bytes.Buffer
		opts := dispatchScanOptions{
			CityPath:     cityDir,
			Cfg:          cfg,
			Now:          baseTime.Add(1 * time.Minute),
			CityStore:    store,
			SessionStore: store,
			MailStore:    store,
		}
		if code := runDispatchTick(opts, &stdout, &stderr); code != 0 {
			t.Fatalf("tick exit = %d; stderr=%q", code, stderr.String())
		}

		// RETURNED must land in mayor (session.park_alert_to).
		mayorInbox, err := beadmail.New(store).Inbox("mayor")
		if err != nil {
			t.Fatal(err)
		}
		if len(mayorInbox) != 1 || !strings.Contains(mayorInbox[0].Subject, "RETURNED") {
			t.Fatalf("mayor (park_alert_to) inbox = %+v, want 1 RETURNED mail", mayorInbox)
		}

		// Even if mayor also ends later, a RETURNED mail is NEVER itself returned;
		// past claim_bound (3m) it stays overdue in the health file.
		if err := store.Close("sess-mayor"); err != nil {
			t.Fatal(err)
		}
		opts.Now = baseTime.Add(5 * time.Minute)
		if code := runDispatchTick(opts, &stdout, &stderr); code != 0 {
			t.Fatalf("later tick exit = %d; stderr=%q", code, stderr.String())
		}
		retBead, err := store.Get(mayorInbox[0].ID)
		if err != nil {
			t.Fatal(err)
		}
		if retBead.Status != "open" || retBead.Metadata["mail.returned_at"] != "" {
			t.Fatalf("RETURNED mail must never itself be returned: status=%q returned_at=%q", retBead.Status, retBead.Metadata["mail.returned_at"])
		}
		health, ok, err := readDispatchHealth(cityDir)
		if err != nil || !ok {
			t.Fatalf("readDispatchHealth: ok=%v err=%v", ok, err)
		}
		foundOverdue := false
		for _, item := range health.Items {
			if item.Kind == "mail" && item.ID == mayorInbox[0].ID && item.State == string(dispatchItemStateOverdue) {
				foundOverdue = true
			}
		}
		if !foundOverdue {
			t.Fatalf("expected unread RETURNED mail %s overdue in health file, got items=%+v", mayorInbox[0].ID, health.Items)
		}
	})
}

func TestDispatchMailTickPastePolicy(t *testing.T) {
	baseTime := time.Date(2026, 12, 9, 4, 0, 0, 0, time.UTC)
	cfg := &config.City{
		Workspace: config.Workspace{Name: "paste-city"},
		Dispatch:  config.DispatchConfig{Confirm: config.DispatchConfirmOn},
		Agents: []config.Agent{
			{Name: "claude-idle", Dir: "rig", Provider: "claude"},
			{Name: "claude-busy", Dir: "rig", Provider: "claude"},
			{Name: "claude-acp", Dir: "rig", Provider: "claude"},
			{Name: "neon-lane", Dir: "rig", Provider: "gemini"},
			{Name: "codex-lane", Dir: "rig", Provider: "codex"},
		},
	}

	store := beads.NewMemStoreFrom(0, []beads.Bead{
		makeDispatchSessionBead("sess-claude-idle", "rig/claude-idle", "active", map[string]string{
			"alias":              "rig/claude-idle",
			"provider":           "claude",
			"continuation_epoch": "7",
		}),
		makeDispatchSessionBead("sess-claude-busy", "rig/claude-busy", "active", map[string]string{
			"alias":              "rig/claude-busy",
			"provider":           "claude",
			"continuation_epoch": "1",
		}),
		makeDispatchSessionBead("sess-claude-acp", "rig/claude-acp", "active", map[string]string{
			"alias":              "rig/claude-acp",
			"provider":           "claude",
			"transport":          "acp",
			"continuation_epoch": "1",
		}),
		makeDispatchSessionBead("sess-neon", "rig/neon-lane", "active", map[string]string{
			"alias":              "rig/neon-lane",
			"provider":           "gemini",
			"continuation_epoch": "1",
		}),
		makeDispatchSessionBead("sess-codex", "rig/codex-lane", "active", map[string]string{
			"alias":              "rig/codex-lane",
			"provider":           "codex",
			"continuation_epoch": "1",
		}),
		{
			ID: "m-claude-idle", Title: "sub", Type: "message", Status: "open", From: "mayor", Assignee: "rig/claude-idle", CreatedAt: baseTime,
			Metadata: map[string]string{"mail.notify": "true", "mail.reader_session": "sess-claude-idle"},
		},
		{
			ID: "m-claude-busy", Title: "sub", Type: "message", Status: "open", From: "mayor", Assignee: "rig/claude-busy", CreatedAt: baseTime,
			Metadata: map[string]string{"mail.notify": "true", "mail.reader_session": "sess-claude-busy"},
		},
		{
			ID: "m-claude-acp", Title: "sub", Type: "message", Status: "open", From: "mayor", Assignee: "rig/claude-acp", CreatedAt: baseTime,
			Metadata: map[string]string{"mail.notify": "true", "mail.reader_session": "sess-claude-acp"},
		},
		{
			ID: "m-neon", Title: "sub", Type: "message", Status: "open", From: "mayor", Assignee: "rig/neon-lane", CreatedAt: baseTime,
			Metadata: map[string]string{"mail.notify": "true", "mail.reader_session": "sess-neon"},
		},
		{
			ID: "m-codex", Title: "sub", Type: "message", Status: "open", From: "mayor", Assignee: "rig/codex-lane", CreatedAt: baseTime,
			Metadata: map[string]string{"mail.notify": "true", "mail.reader_session": "sess-codex"},
		},
		{
			ID: "m-plain", Title: "sub", Type: "message", Status: "open", From: "mayor", Assignee: "rig/claude-idle", CreatedAt: baseTime,
			Metadata: map[string]string{"mail.reader_session": "sess-claude-idle"},
		},
	}, nil)

	cityDir := t.TempDir()
	probe := func(info sessionpkg.Info) (bool, bool) {
		switch info.ID {
		case "sess-claude-idle", "sess-claude-acp", "sess-codex":
			return true, true
		case "sess-claude-busy":
			return false, true
		default:
			return false, false
		}
	}

	type pastedCall struct {
		sessionID string
		text      string
	}
	var pasted []pastedCall
	pasteFn := func(info sessionpkg.Info, text string) error {
		pasted = append(pasted, pastedCall{sessionID: info.ID, text: text})
		return nil
	}

	var stdout, stderr bytes.Buffer
	opts := dispatchScanOptions{
		CityPath:         cityDir,
		Cfg:              cfg,
		Now:              baseTime.Add(119 * time.Second),
		CityStore:        store,
		SessionStore:     store,
		MailStore:        store,
		SessionIdleProbe: probe,
		MailPasteFunc:    pasteFn,
	}

	// 1. Before 2 minutes (119s): NO paste anywhere!
	if code := runDispatchTick(opts, &stdout, &stderr); code != 0 {
		t.Fatalf("tick at 119s exit = %d; stderr=%q", code, stderr.String())
	}
	if len(pasted) != 0 {
		t.Fatalf("pasted before 2 minutes: calls=%+v", pasted)
	}
	bIdle, _ := store.Get("m-claude-idle")
	if strings.Contains(bIdle.Metadata["mail.attempts"], `"paste"`) {
		t.Fatalf("pasted before 2 minutes: attempts=%q", bIdle.Metadata["mail.attempts"])
	}

	// 2. At 2m05s: ONLY m-claude-idle gets a paste (once for incarnation 7).
	//    Never claude-busy (in turn), never claude-acp (ACP), never neon (Gemini),
	//    never codex (waiting for T6 real-screen run), never m-plain (no mail.notify).
	opts.Now = baseTime.Add(125 * time.Second)
	if code := runDispatchTick(opts, &stdout, &stderr); code != 0 {
		t.Fatalf("tick at 125s exit = %d; stderr=%q", code, stderr.String())
	}
	wantReminder := "You have mail m-claude-idle from mayor: gc mail read m-claude-idle"
	if len(pasted) != 1 || pasted[0].sessionID != "sess-claude-idle" || pasted[0].text != wantReminder {
		t.Fatalf("pasted calls at 125s = %+v, want 1 call to sess-claude-idle with %q", pasted, wantReminder)
	}
	bIdle, _ = store.Get("m-claude-idle")
	if strings.Count(bIdle.Metadata["mail.attempts"], `"paste"`) != 1 {
		t.Fatalf("expected 1 paste attempt on m-claude-idle at 125s, got attempts=%q", bIdle.Metadata["mail.attempts"])
	}
	for _, id := range []string{"m-claude-busy", "m-claude-acp", "m-neon", "m-codex", "m-plain"} {
		b, _ := store.Get(id)
		if strings.Contains(b.Metadata["mail.attempts"], `"paste"`) {
			t.Errorf("mail %s must NOT be pasted, got attempts=%q", id, b.Metadata["mail.attempts"])
		}
	}

	// 3. Running tick again at 2m35s (same incarnation 7): STILL only 1 paste!
	opts.Now = baseTime.Add(155 * time.Second)
	if code := runDispatchTick(opts, &stdout, &stderr); code != 0 {
		t.Fatalf("tick at 155s exit = %d; stderr=%q", code, stderr.String())
	}
	bIdle, _ = store.Get("m-claude-idle")
	if len(pasted) != 1 || strings.Count(bIdle.Metadata["mail.attempts"], `"paste"`) != 1 {
		t.Fatalf("expected at most 1 paste per incarnation, got calls=%d attempts=%q", len(pasted), bIdle.Metadata["mail.attempts"])
	}

	// 4. Handoff to incarnation 8 -> pastes once for incarnation 8 (total 2),
	//    and at 3m10s Neon, ACP, and Codex are reported overdue in the health file.
	if err := store.SetMetadata("sess-claude-idle", "continuation_epoch", "8"); err != nil {
		t.Fatal(err)
	}
	opts.Now = baseTime.Add(190 * time.Second)
	if code := runDispatchTick(opts, &stdout, &stderr); code != 0 {
		t.Fatalf("tick at 190s exit = %d; stderr=%q", code, stderr.String())
	}
	bIdle, _ = store.Get("m-claude-idle")
	if len(pasted) != 2 || strings.Count(bIdle.Metadata["mail.attempts"], `"paste"`) != 2 {
		t.Fatalf("expected 2 paste attempts across incarnations 7 and 8, got calls=%d attempts=%q", len(pasted), bIdle.Metadata["mail.attempts"])
	}
	health, ok, err := readDispatchHealth(cityDir)
	if err != nil || !ok {
		t.Fatalf("readDispatchHealth: ok=%v err=%v", ok, err)
	}
	overdueIDs := make(map[string]bool)
	for _, item := range health.Items {
		if item.Kind == "mail" && item.State == string(dispatchItemStateOverdue) {
			overdueIDs[item.ID] = true
		}
	}
	for _, want := range []string{"m-claude-acp", "m-neon", "m-codex"} {
		if !overdueIDs[want] {
			t.Errorf("expected %s reported overdue in health file, got items=%+v", want, health.Items)
		}
	}
}

func TestT3Opus1UnstampedLaneMailWaitsWhenPreviousSessionClosed(t *testing.T) {
	baseTime := time.Date(2026, 12, 10, 4, 0, 0, 0, time.UTC)
	cityDir := t.TempDir()
	cfg := &config.City{
		Workspace: config.Workspace{Name: "t3-opus1"},
		Dispatch:  config.DispatchConfig{Confirm: config.DispatchConfirmOn},
		Session:   config.SessionConfig{ParkAlertTo: "mayor"},
		Agents: []config.Agent{
			{Name: "shepherd", Provider: "claude"},
			{Name: "worker", Provider: "claude"},
		},
	}
	store := beads.NewMemStoreFrom(0, []beads.Bead{
		makeDispatchSessionBead("sess-shep", "shepherd", "active", map[string]string{"alias": "shepherd", "provider": "claude"}),
		{
			ID:     "sess-old-worker",
			Type:   "session",
			Status: "closed",
			Labels: []string{"gc:session"},
			Metadata: map[string]string{
				"alias":        "worker",
				"template":     "worker",
				"state":        "closed",
				"session_name": "sess-old-worker",
			},
		},
		{
			ID:          "m-lane-pending",
			Title:       "ruling",
			Description: "for the next live session of worker",
			Type:        "message",
			Status:      "open",
			From:        "shepherd",
			Assignee:    "worker",
			CreatedAt:   baseTime,
			Metadata: map[string]string{
				"mail.notify":         "true",
				"mail.sent_at":        baseTime.Format(time.RFC3339),
				"mail.sender_session": "sess-shep",
			},
		},
	}, nil)

	var stdout, stderr bytes.Buffer
	opts := dispatchScanOptions{
		Cfg:          cfg,
		CityPath:     cityDir,
		CityStore:    store,
		SessionStore: store,
		MailStore:    store,
		Now:          baseTime.Add(10 * time.Second),
	}
	if code := runDispatchTick(opts, &stdout, &stderr); code != 0 {
		t.Fatalf("runDispatchTick exit=%d stderr=%q", code, stderr.String())
	}
	orig, err := store.Get("m-lane-pending")
	if err != nil {
		t.Fatal(err)
	}
	if orig.Status != "open" || orig.Metadata["mail.returned_at"] != "" {
		t.Fatalf("unstamped lane mail was wrongly returned/archived when only a previous session was closed: status=%q meta=%v", orig.Status, orig.Metadata)
	}
	allMsgs, _ := store.List(beads.ListQuery{Type: "message", IncludeClosed: true, TierMode: beads.FederatedReadTier})
	for _, m := range allMsgs {
		if strings.HasPrefix(m.Title, "RETURNED ") {
			t.Fatalf("unexpected RETURNED mail created for unstamped lane mail: %+v", m)
		}
	}
	st := computeMailDeliveryStatus(orig, []sessionpkg.Info{{ID: "sess-old-worker", Alias: "worker", Template: "worker", Closed: true, State: sessionpkg.StateClosed}}, cfg, nil, baseTime.Add(10*time.Second))
	if strings.Contains(st.Line, "sess-old-worker") {
		t.Fatalf("status blamed prior closed session for unstamped lane mail: %q", st.Line)
	}
}

func TestT3Opus5PasteSlotClaimedBeforePasteBlocksConcurrentTick(t *testing.T) {
	baseTime := time.Date(2026, 12, 10, 4, 0, 0, 0, time.UTC)
	cityDir := t.TempDir()
	cfg := &config.City{
		Workspace: config.Workspace{Name: "t3-opus5"},
		Dispatch:  config.DispatchConfig{Confirm: config.DispatchConfirmOn},
		Agents:    []config.Agent{{Name: "worker", Provider: "claude"}},
	}
	store := beads.NewMemStoreFrom(0, []beads.Bead{
		makeDispatchSessionBead("sess-worker", "worker", "active", map[string]string{
			"alias":              "worker",
			"provider":           "claude",
			"continuation_epoch": "4",
		}),
		{
			ID:        "m-race",
			Title:     "urgent",
			Type:      "message",
			Status:    "open",
			From:      "shepherd",
			Assignee:  "worker",
			CreatedAt: baseTime,
			Metadata: map[string]string{
				"mail.notify":         "true",
				"mail.reader_session": "sess-worker",
				"mail.sent_at":        baseTime.Format(time.RFC3339),
			},
		},
	}, nil)

	entered := make(chan struct{})
	release := make(chan struct{})
	var pasteCalls atomic.Int32
	opts := dispatchScanOptions{
		Cfg:          cfg,
		CityPath:     cityDir,
		CityStore:    store,
		SessionStore: store,
		MailStore:    store,
		Now:          baseTime.Add(150 * time.Second),
		SessionIdleProbe: func(sessionpkg.Info) (bool, bool) {
			return true, true
		},
		MailPasteFunc: func(sessionpkg.Info, string) error {
			n := pasteCalls.Add(1)
			if n == 1 {
				close(entered)
				<-release
			}
			return nil
		},
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		var errBuf bytes.Buffer
		_ = runDispatchMailTick(opts, &errBuf)
	}()

	<-entered
	var errBuf2 bytes.Buffer
	_ = runDispatchMailTick(opts, &errBuf2)
	close(release)
	wg.Wait()

	if got := pasteCalls.Load(); got != 1 {
		t.Fatalf("concurrent ticks invoked pasteFn %d times, want 1 (paste slot must be claimed before pasteFn)", got)
	}
}

type failOnceArchiveAndStampStore struct {
	*beads.MemStore
	failArchiveOnce atomic.Bool
	failStampTarget string
	failStampOnce   atomic.Bool
}

func (s *failOnceArchiveAndStampStore) Close(id string) error {
	if s.failArchiveOnce.CompareAndSwap(true, false) {
		return errors.New("injected archive failure")
	}
	return s.MemStore.Close(id)
}

func (s *failOnceArchiveAndStampStore) SetMetadataBatch(id string, kvs map[string]string) error {
	if s.failStampTarget != "" && id != s.failStampTarget && s.failStampOnce.CompareAndSwap(true, false) {
		return errors.New("injected recovery stamp failure")
	}
	return s.MemStore.SetMetadataBatch(id, kvs)
}

func TestT3Opus7Codex18PartialRecoveryResumesArchiveAndFailsOnStampError(t *testing.T) {
	baseTime := time.Date(2026, 12, 10, 4, 0, 0, 0, time.UTC)
	cfg := &config.City{
		Workspace: config.Workspace{Name: "t3-opus7"},
		Dispatch:  config.DispatchConfig{Confirm: config.DispatchConfirmOn},
		Session:   config.SessionConfig{ParkAlertTo: "mayor"},
		Agents: []config.Agent{
			{Name: "shepherd", Provider: "claude"},
			{Name: "worker", Provider: "claude"},
		},
	}

	t.Run("archive_failure_resumes_on_next_tick_without_duplicate_return", func(t *testing.T) {
		cityDir := t.TempDir()
		mem := beads.NewMemStoreFrom(0, []beads.Bead{
			makeDispatchSessionBead("sess-shep", "shepherd", "active", map[string]string{"alias": "shepherd", "provider": "claude"}),
			{
				ID:     "sess-dead",
				Type:   "session",
				Status: "closed",
				Labels: []string{"gc:session"},
				Metadata: map[string]string{
					"alias":        "worker",
					"template":     "worker",
					"state":        "closed",
					"session_name": "sess-dead",
				},
			},
			{
				ID:        "m-orig",
				Title:     "ruling",
				Type:      "message",
				Status:    "open",
				From:      "shepherd",
				Assignee:  "worker",
				CreatedAt: baseTime,
				Metadata: map[string]string{
					"mail.notify":         "true",
					"mail.reader_session": "sess-dead",
					"mail.sender_session": "sess-shep",
					"mail.sent_at":        baseTime.Format(time.RFC3339),
				},
			},
		}, nil)
		store := &failOnceArchiveAndStampStore{MemStore: mem}
		store.failArchiveOnce.Store(true)

		opts := dispatchScanOptions{
			Cfg:          cfg,
			CityPath:     cityDir,
			CityStore:    store,
			SessionStore: store,
			MailStore:    store,
			Now:          baseTime.Add(10 * time.Second),
		}
		var errBuf bytes.Buffer
		firstErr := runDispatchMailTick(opts, &errBuf)
		if firstErr == nil {
			t.Fatalf("first tick with failed archive returned nil error, want non-nil failure")
		}
		// Second tick must finish archiving m-orig and NOT create a second RETURNED mail.
		opts.Now = baseTime.Add(20 * time.Second)
		if err := runDispatchMailTick(opts, &errBuf); err != nil {
			t.Fatalf("second tick failed: %v", err)
		}
		orig, _ := mem.Get("m-orig")
		if orig.Status != "closed" {
			t.Fatalf("m-orig status = %q after retry tick, want closed (archived)", orig.Status)
		}
		all, _ := mem.List(beads.ListQuery{Type: "message", IncludeClosed: true, TierMode: beads.FederatedReadTier})
		returns := 0
		for _, m := range all {
			if strings.HasPrefix(m.Title, "RETURNED m-orig:") {
				returns++
			}
		}
		if returns != 1 {
			t.Fatalf("RETURNED mail count = %d, want 1", returns)
		}
	})

	t.Run("recovery_stamp_failure_does_not_retire_original", func(t *testing.T) {
		cityDir := t.TempDir()
		mem := beads.NewMemStoreFrom(0, []beads.Bead{
			makeDispatchSessionBead("sess-shep", "shepherd", "active", map[string]string{"alias": "shepherd", "provider": "claude"}),
			{
				ID:     "sess-dead",
				Type:   "session",
				Status: "closed",
				Labels: []string{"gc:session"},
				Metadata: map[string]string{
					"alias":        "worker",
					"template":     "worker",
					"state":        "closed",
					"session_name": "sess-dead",
				},
			},
			{
				ID:        "m-orig",
				Title:     "ruling",
				Type:      "message",
				Status:    "open",
				From:      "shepherd",
				Assignee:  "worker",
				CreatedAt: baseTime,
				Metadata: map[string]string{
					"mail.notify":         "true",
					"mail.reader_session": "sess-dead",
					"mail.sender_session": "sess-shep",
					"mail.sent_at":        baseTime.Format(time.RFC3339),
				},
			},
		}, nil)
		store := &failOnceArchiveAndStampStore{MemStore: mem, failStampTarget: "m-orig"}
		store.failStampOnce.Store(true)

		opts := dispatchScanOptions{
			Cfg:          cfg,
			CityPath:     cityDir,
			CityStore:    store,
			SessionStore: store,
			MailStore:    store,
			Now:          baseTime.Add(10 * time.Second),
		}
		var errBuf bytes.Buffer
		if err := runDispatchMailTick(opts, &errBuf); err == nil {
			t.Fatalf("expected non-nil error when stamping recovery mail failed")
		}
		orig, _ := mem.Get("m-orig")
		if orig.Status != "open" {
			t.Fatalf("m-orig was retired despite failed recovery stamp: status=%q meta=%v", orig.Status, orig.Metadata)
		}
	})
}

type failingGetWorkStore struct {
	*beads.MemStore
	err error
}

func (s *failingGetWorkStore) Get(id string) (beads.Bead, error) {
	if s.err != nil {
		return beads.Bead{}, s.err
	}
	return s.MemStore.Get(id)
}

func TestT3Codex2LookupErrorsLeaveEndedReaderMailPending(t *testing.T) {
	baseTime := time.Date(2026, 12, 10, 4, 0, 0, 0, time.UTC)
	cityDir := t.TempDir()
	cfg := &config.City{
		Workspace: config.Workspace{Name: "t3-codex2"},
		Dispatch:  config.DispatchConfig{Confirm: config.DispatchConfirmOn},
		Session:   config.SessionConfig{ParkAlertTo: "mayor"},
		Rigs:      []config.Rig{{Name: "rig", Prefix: "rg", Path: filepath.Join(cityDir, "rig")}},
		Agents: []config.Agent{
			{Name: "shepherd", Provider: "claude"},
			{Name: "worker-a", Dir: "rig", Provider: "claude"},
			{Name: "worker-b", Dir: "rig", Provider: "claude"},
		},
	}
	cityStore := beads.NewMemStoreFrom(0, []beads.Bead{
		makeDispatchSessionBead("sess-shep", "shepherd", "active", map[string]string{"alias": "shepherd", "provider": "claude"}),
		{
			ID:     "sess-dead",
			Type:   "session",
			Status: "closed",
			Labels: []string{"gc:session"},
			Metadata: map[string]string{
				"alias":                                "rig/worker-a",
				"template":                             "rig/worker-a",
				"state":                                "closed",
				"session_name":                         "sess-dead",
				beadmeta.CurrentClaimBeadIDMetadataKey: "rg-9",
			},
		},
		makeDispatchSessionBead("sess-live", "rig/worker-b", "active", map[string]string{
			"alias":                                "rig/worker-b",
			"provider":                             "claude",
			beadmeta.CurrentClaimBeadIDMetadataKey: "rg-9",
		}),
		{
			ID:        "m-outage",
			Title:     "ruling on rg-9",
			Type:      "message",
			Status:    "open",
			From:      "shepherd",
			Assignee:  "rig/worker-a",
			CreatedAt: baseTime,
			Metadata: map[string]string{
				"mail.notify":         "true",
				"mail.reader_session": "sess-dead",
				"mail.reader_ticket":  "rg-9",
				"mail.sender_session": "sess-shep",
				"mail.sent_at":        baseTime.Format(time.RFC3339),
			},
		},
	}, nil)
	rigStore := &failingGetWorkStore{MemStore: beads.NewMemStore(), err: errors.New("temporary rig outage")}

	opts := dispatchScanOptions{
		Cfg:          cfg,
		CityPath:     cityDir,
		CityStore:    cityStore,
		SessionStore: cityStore,
		MailStore:    cityStore,
		RigStores:    map[string]beads.Store{"rig": rigStore},
		Now:          baseTime.Add(10 * time.Second),
	}
	var errBuf bytes.Buffer
	_ = runDispatchMailTick(opts, &errBuf)

	orig, _ := cityStore.Get("m-outage")
	if orig.Status != "open" || orig.Metadata["mail.returned_at"] != "" {
		t.Fatalf("store outage wrongly returned/archived m-outage instead of leaving pending: status=%q meta=%v", orig.Status, orig.Metadata)
	}
}

func TestT3Codex5TickForwardPreservesThreadAndReplyTo(t *testing.T) {
	baseTime := time.Date(2026, 12, 10, 4, 0, 0, 0, time.UTC)
	cityDir := t.TempDir()
	cfg := &config.City{
		Workspace: config.Workspace{Name: "t3-codex5-fwd"},
		Dispatch:  config.DispatchConfig{Confirm: config.DispatchConfirmOn},
		Agents: []config.Agent{
			{Name: "shepherd", Provider: "claude"},
			{Name: "worker-a", Provider: "claude"},
			{Name: "worker-b", Provider: "claude"},
		},
	}
	store := beads.NewMemStoreFrom(0, []beads.Bead{
		{ID: "t-7", Title: "work", Type: "task", Status: "in_progress", Assignee: "sess-b", Metadata: map[string]string{beadmeta.SessionIDMetadataKey: "sess-b"}},
		makeDispatchSessionBead("sess-shep", "shepherd", "active", map[string]string{"alias": "shepherd", "provider": "claude"}),
		{
			ID:     "sess-a",
			Type:   "session",
			Status: "closed",
			Labels: []string{"gc:session"},
			Metadata: map[string]string{
				"alias":        "worker-a",
				"template":     "worker-a",
				"state":        "closed",
				"session_name": "sess-a",
			},
		},
		makeDispatchSessionBead("sess-b", "worker-b", "active", map[string]string{
			"alias":                                "worker-b",
			"provider":                             "claude",
			beadmeta.CurrentClaimBeadIDMetadataKey: "t-7",
		}),
		{
			ID:          "m-reply-orig",
			Title:       "Re: design",
			Description: "follow-up body",
			Type:        "message",
			Status:      "open",
			From:        "shepherd",
			Assignee:    "worker-a",
			CreatedAt:   baseTime,
			Labels:      []string{"thread:thr-keep-99", "reply-to:m-root"},
			Metadata: map[string]string{
				"mail.notify":         "true",
				"mail.reader_session": "sess-a",
				"mail.reader_ticket":  "t-7",
				"mail.sender_session": "sess-shep",
				"mail.sent_at":        baseTime.Format(time.RFC3339),
			},
		},
	}, nil)

	opts := dispatchScanOptions{
		Cfg:          cfg,
		CityPath:     cityDir,
		CityStore:    store,
		SessionStore: store,
		MailStore:    store,
		Now:          baseTime.Add(10 * time.Second),
	}
	var errBuf bytes.Buffer
	if err := runDispatchMailTick(opts, &errBuf); err != nil {
		t.Fatalf("runDispatchMailTick: %v", err)
	}
	mp := beadmail.New(store)
	inboxB, err := mp.Inbox("worker-b")
	if err != nil || len(inboxB) != 1 {
		t.Fatalf("worker-b inbox = %+v err=%v, want 1 forwarded message", inboxB, err)
	}
	if inboxB[0].ThreadID != "thr-keep-99" || inboxB[0].ReplyTo != "m-root" {
		t.Fatalf("forwarded message lost conversation links: ThreadID=%q ReplyTo=%q, want thr-keep-99 / m-root", inboxB[0].ThreadID, inboxB[0].ReplyTo)
	}
}

func TestT3Codex6ForwardedAndReturnedMailRequestRecipientTurn(t *testing.T) {
	baseTime := time.Date(2026, 12, 10, 4, 0, 0, 0, time.UTC)
	cityPath, store := setupMailAckTestCity(t, true, "shepherd", "worker-a", "worker-b")
	// Add codex provider so worker-b is an idle codex session (not paste-eligible).
	if err := os.WriteFile(filepath.Join(cityPath, "city.toml"), []byte("[workspace]\nname = \"t3-codex6\"\n\n[providers.claude]\nbase = \"builtin:claude\"\n\n[providers.codex]\nbase = \"builtin:codex\"\n\n[dispatch]\nconfirm = \"on\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cityPath, "agents", "worker-b", "agent.toml"), []byte("provider = \"codex\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadCityConfigWithoutBuiltinPackRefresh(cityPath, bytes.NewBuffer(nil))
	if err != nil {
		t.Fatal(err)
	}

	shep := createTestSessionBead(t, store, "shepherd", "shepherd", "active", "1", "")
	deadA := createTestSessionBead(t, store, "worker-a", "worker-a", "closed", "1", "t-6")
	if err := store.Close(deadA.ID); err != nil {
		t.Fatal(err)
	}
	liveB := createTestSessionBead(t, store, "worker-b", "worker-b", "active", "2", "t-6")
	_ = store.SetMetadata(liveB.ID, "provider", "codex")
	ticket, err := store.Create(beads.Bead{
		Title:    "codex ticket",
		Type:     "task",
		Assignee: liveB.ID,
		Metadata: map[string]string{beadmeta.SessionIDMetadataKey: liveB.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	inProg := "in_progress"
	if err := store.Update(ticket.ID, beads.UpdateOpts{Status: &inProg}); err != nil {
		t.Fatal(err)
	}
	_ = store.SetMetadata(liveB.ID, beadmeta.CurrentClaimBeadIDMetadataKey, ticket.ID)

	mp := beadmail.New(store)
	mFwdOrig, err := mp.Send("shepherd", "worker-a", "forward me", "need codex turn")
	if err != nil {
		t.Fatal(err)
	}
	_ = store.SetMetadataBatch(mFwdOrig.ID, map[string]string{
		"mail.notify":         "true",
		"mail.reader_session": deadA.ID,
		"mail.reader_ticket":  ticket.ID,
		"mail.sender_session": shep.ID,
		"mail.sent_at":        baseTime.Format(time.RFC3339),
	})
	mRetOrig, err := mp.Send("shepherd", "worker-a", "return me", "no ticket")
	if err != nil {
		t.Fatal(err)
	}
	_ = store.SetMetadataBatch(mRetOrig.ID, map[string]string{
		"mail.notify":         "true",
		"mail.reader_session": deadA.ID,
		"mail.sender_session": shep.ID,
		"mail.sent_at":        baseTime.Format(time.RFC3339),
	})

	opts := dispatchScanOptions{
		Cfg:          cfg,
		CityPath:     cityPath,
		CityStore:    store,
		SessionStore: store,
		MailStore:    store,
		Now:          baseTime.Add(10 * time.Second),
	}
	var errBuf bytes.Buffer
	if err := runDispatchMailTick(opts, &errBuf); err != nil {
		t.Fatalf("runDispatchMailTick: %v", err)
	}

	inboxB, _ := mp.Inbox("worker-b")
	if len(inboxB) != 1 {
		t.Fatalf("worker-b inbox = %+v, want 1 forwarded message", inboxB)
	}
	fwdBead, _ := store.Get(inboxB[0].ID)
	if !strings.Contains(fwdBead.Metadata["mail.attempts"], `"notify"`) {
		t.Fatalf("forwarded message %s never requested recipient turn (missing notify attempt): meta=%v", fwdBead.ID, fwdBead.Metadata)
	}
	inboxShep, _ := mp.Inbox("shepherd")
	if len(inboxShep) != 1 {
		t.Fatalf("shepherd inbox = %+v, want 1 RETURNED message", inboxShep)
	}
	retBead, _ := store.Get(inboxShep[0].ID)
	if !strings.Contains(retBead.Metadata["mail.attempts"], `"notify"`) {
		t.Fatalf("RETURNED message %s never requested sender turn (missing notify attempt): meta=%v", retBead.ID, retBead.Metadata)
	}
}

func TestT3Codex8CanonicalReadPreventsForwardAndReturn(t *testing.T) {
	baseTime := time.Date(2026, 12, 10, 4, 0, 0, 0, time.UTC)
	cityDir := t.TempDir()
	cfg := &config.City{
		Workspace: config.Workspace{Name: "t3-codex8"},
		Dispatch:  config.DispatchConfig{Confirm: config.DispatchConfirmOn},
		Session:   config.SessionConfig{ParkAlertTo: "mayor"},
		Agents: []config.Agent{
			{Name: "shepherd", Provider: "claude"},
			{Name: "worker-a", Provider: "claude"},
		},
	}
	store := beads.NewMemStoreFrom(0, []beads.Bead{
		makeDispatchSessionBead("sess-shep", "shepherd", "active", map[string]string{"alias": "shepherd", "provider": "claude"}),
		{
			ID:     "sess-a",
			Type:   "session",
			Status: "closed",
			Labels: []string{"gc:session"},
			Metadata: map[string]string{
				"alias":        "worker-a",
				"template":     "worker-a",
				"state":        "closed",
				"session_name": "sess-a",
			},
		},
	}, nil)
	mp := beadmail.New(store)
	m, err := mp.Send("shepherd", "worker-a", "already read", "done")
	if err != nil {
		t.Fatal(err)
	}
	_ = store.SetMetadataBatch(m.ID, map[string]string{
		"mail.notify":         "true",
		"mail.reader_session": "sess-a",
		"mail.sender_session": "sess-shep",
		"mail.sent_at":        baseTime.Format(time.RFC3339),
	})
	// Canonical mark-read sets the "read" label and mail.read=true without mail.ack_kind.
	if err := mp.MarkRead(m.ID); err != nil {
		t.Fatal(err)
	}

	opts := dispatchScanOptions{
		Cfg:          cfg,
		CityPath:     cityDir,
		CityStore:    store,
		SessionStore: store,
		MailStore:    store,
		Now:          baseTime.Add(10 * time.Second),
	}
	var errBuf bytes.Buffer
	if err := runDispatchMailTick(opts, &errBuf); err != nil {
		t.Fatalf("runDispatchMailTick: %v", err)
	}
	orig, _ := store.Get(m.ID)
	if orig.Metadata["mail.returned_at"] != "" || orig.Status == "closed" {
		t.Fatalf("already-read mail was wrongly returned/archived by tick: status=%q meta=%v", orig.Status, orig.Metadata)
	}
	st := computeMailDeliveryStatus(orig, nil, cfg, nil, baseTime.Add(5*time.Minute))
	if st.State != mailStateAcked {
		t.Fatalf("computeMailDeliveryStatus(marked-read) = %q (%q), want acked", st.State, st.Line)
	}
}

func TestT3Codex9PasteHandlesDeliveredUnobservedAndNotDelivered(t *testing.T) {
	baseTime := time.Date(2026, 12, 10, 4, 0, 0, 0, time.UTC)

	t.Run("delivered_unobserved_records_paste_attempt_and_does_not_repeat", func(t *testing.T) {
		cityDir := t.TempDir()
		cfg := &config.City{
			Workspace: config.Workspace{Name: "t3-codex9-unobs"},
			Dispatch:  config.DispatchConfig{Confirm: config.DispatchConfirmOn},
			Agents:    []config.Agent{{Name: "worker", Provider: "claude"}},
		}
		store := beads.NewMemStoreFrom(0, []beads.Bead{
			makeDispatchSessionBead("sess-worker", "worker", "active", map[string]string{
				"alias":              "worker",
				"provider":           "claude",
				"continuation_epoch": "3",
			}),
			{
				ID:        "m-unobs",
				Title:     "ruling",
				Type:      "message",
				Status:    "open",
				From:      "shepherd",
				Assignee:  "worker",
				CreatedAt: baseTime,
				Metadata: map[string]string{
					"mail.notify":         "true",
					"mail.reader_session": "sess-worker",
					"mail.sent_at":        baseTime.Format(time.RFC3339),
				},
			},
		}, nil)
		calls := 0
		opts := dispatchScanOptions{
			Cfg:              cfg,
			CityPath:         cityDir,
			CityStore:        store,
			SessionStore:     store,
			MailStore:        store,
			Now:              baseTime.Add(150 * time.Second),
			SessionIdleProbe: func(sessionpkg.Info) (bool, bool) { return true, true },
			MailPasteFunc: func(sessionpkg.Info, string) error {
				calls++
				return tmux.ErrNudgeSubmitDeliveredUnobserved
			},
		}
		var errBuf bytes.Buffer
		_ = runDispatchMailTick(opts, &errBuf)
		opts.Now = baseTime.Add(165 * time.Second)
		_ = runDispatchMailTick(opts, &errBuf)

		if calls != 1 {
			t.Fatalf("ErrNudgeSubmitDeliveredUnobserved pasted %d times across 2 ticks, want 1", calls)
		}
		b, _ := store.Get("m-unobs")
		if !strings.Contains(b.Metadata["mail.attempts"], `"paste"`) {
			t.Fatalf("expected paste attempt recorded for ErrNudgeSubmitDeliveredUnobserved, got meta=%v", b.Metadata)
		}
	})

	t.Run("live_only_nudge_not_delivered_does_not_consume_paste_attempt", func(t *testing.T) {
		cityPath, store := setupMailAckTestCity(t, true, "worker")
		cfg, err := loadCityConfigWithoutBuiltinPackRefresh(cityPath, bytes.NewBuffer(nil))
		if err != nil {
			t.Fatal(err)
		}
		workerSess := createTestSessionBead(t, store, "worker", "worker", "active", "5", "")
		mp := beadmail.New(store)
		m, err := mp.Send("mayor", "worker", "ruling", "check this")
		if err != nil {
			t.Fatal(err)
		}
		_ = store.SetMetadataBatch(m.ID, map[string]string{
			"mail.notify":         "true",
			"mail.reader_session": workerSess.ID,
			"mail.sent_at":        baseTime.Format(time.RFC3339),
		})
		// Default pasteFunc uses GC_SESSION=fake where the session is NOT started
		// in the fresh fake provider, so NudgeWakeLiveOnly returns Delivered=false, err=nil.
		opts := dispatchScanOptions{
			Cfg:              cfg,
			CityPath:         cityPath,
			CityStore:        store,
			SessionStore:     store,
			MailStore:        store,
			Now:              baseTime.Add(150 * time.Second),
			SessionIdleProbe: func(sessionpkg.Info) (bool, bool) { return true, true },
		}
		var errBuf bytes.Buffer
		_ = runDispatchMailTick(opts, &errBuf)
		b, _ := store.Get(m.ID)
		if strings.Contains(b.Metadata["mail.attempts"], `"paste"`) {
			t.Fatalf("undelivered live-only nudge (Delivered=false, err=nil) wrongly consumed paste attempt: meta=%v", b.Metadata)
		}
	})
}

func TestT3Codex13UnrelatedDedupKeyDoesNotSuppressRecovery(t *testing.T) {
	baseTime := time.Date(2026, 12, 10, 4, 0, 0, 0, time.UTC)
	cityDir := t.TempDir()
	cfg := &config.City{
		Workspace: config.Workspace{Name: "t3-codex13"},
		Dispatch:  config.DispatchConfig{Confirm: config.DispatchConfirmOn},
		Agents: []config.Agent{
			{Name: "shepherd", Provider: "claude"},
			{Name: "worker-a", Provider: "claude"},
			{Name: "worker-b", Provider: "claude"},
		},
	}
	store := beads.NewMemStoreFrom(0, []beads.Bead{
		{ID: "t-13", Title: "work", Type: "task", Status: "in_progress", Assignee: "sess-b", Metadata: map[string]string{beadmeta.SessionIDMetadataKey: "sess-b"}},
		makeDispatchSessionBead("sess-shep", "shepherd", "active", map[string]string{"alias": "shepherd", "provider": "claude"}),
		{
			ID:     "sess-a",
			Type:   "session",
			Status: "closed",
			Labels: []string{"gc:session"},
			Metadata: map[string]string{
				"alias":        "worker-a",
				"template":     "worker-a",
				"state":        "closed",
				"session_name": "sess-a",
			},
		},
		makeDispatchSessionBead("sess-b", "worker-b", "active", map[string]string{
			"alias":                                "worker-b",
			"provider":                             "claude",
			beadmeta.CurrentClaimBeadIDMetadataKey: "t-13",
		}),
		{
			ID:          "m-real",
			Title:       "real ruling",
			Description: "important body",
			Type:        "message",
			Status:      "open",
			From:        "shepherd",
			Assignee:    "worker-a",
			CreatedAt:   baseTime,
			Metadata: map[string]string{
				"mail.notify":         "true",
				"mail.reader_session": "sess-a",
				"mail.reader_ticket":  "t-13",
				"mail.sender_session": "sess-shep",
				"mail.sent_at":        baseTime.Format(time.RFC3339),
			},
		},
	}, nil)

	// Unrelated caller places an open message with caller dedup key "forwarded:m-real".
	mp := beadmail.New(store)
	if _, _, err := mp.SendDeduped("other", "worker-b", "unrelated", "decoy", "forwarded:m-real"); err != nil {
		t.Fatal(err)
	}

	opts := dispatchScanOptions{
		Cfg:          cfg,
		CityPath:     cityDir,
		CityStore:    store,
		SessionStore: store,
		MailStore:    store,
		Now:          baseTime.Add(10 * time.Second),
	}
	var errBuf bytes.Buffer
	if err := runDispatchMailTick(opts, &errBuf); err != nil {
		t.Fatalf("runDispatchMailTick: %v", err)
	}
	inboxB, _ := mp.Inbox("worker-b")
	foundReal := false
	for _, m := range inboxB {
		if m.Subject == "real ruling" && m.Body == "important body" {
			foundReal = true
		}
	}
	if !foundReal {
		t.Fatalf("unrelated caller --dedup key suppressed forwarding of m-real! worker-b inbox=%+v", inboxB)
	}
}
