package main

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/mail/beadmail"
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

// endedReaderCity is a city in which "asker" mailed "reader" with notify about
// t-1 and the reader ended before it saw the mail, m-1. "second" is live.
func endedReaderCity(t *testing.T, ticketHolder string) (dispatchScanOptions, *beads.MemStore) {
	t.Helper()
	t.Setenv("GC_BEADS", "file") // a ticket not in the stores below is looked up in the city's folder
	now := time.Date(2026, 12, 9, 4, 0, 0, 0, time.UTC)
	store := beads.NewMemStoreFrom(0, []beads.Bead{
		{ID: "t-1", Title: "work", Type: "task", Status: "in_progress", Assignee: ticketHolder},
		makeDispatchSessionBead("sess-asker", "asker", "active", nil),
		makeDispatchSessionBead("sess-second", "second", "active", map[string]string{"continuation_epoch": "4"}),
		makeDispatchSessionBead("sess-reader", "reader", "closed", map[string]string{beadmeta.CurrentClaimBeadIDMetadataKey: "t-1"}),
		{
			ID: "m-1", Title: "ruling", Type: "message", Status: "open", From: "asker", Assignee: "reader", CreatedAt: now,
			Metadata: map[string]string{"mail.notify": "true", "mail.reader_session": "sess-reader", "mail.reader_ticket": "t-1", "mail.sender_session": "sess-asker"},
		},
	}, nil)
	return dispatchScanOptions{
		CityPath: t.TempDir(),
		Cfg: &config.City{
			Workspace: config.Workspace{Name: "tick-city"},
			Dispatch:  config.DispatchConfig{Confirm: config.DispatchConfirmOn},
		},
		Now: now.Add(time.Minute), CityStore: store, SessionStore: store, MailStore: store,
	}, store
}

func mustTick(t *testing.T, opts dispatchScanOptions) (stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	if code := runDispatchTick(opts, &out, &errOut); code != 0 {
		t.Fatalf("tick = %d; stderr=%q", code, errOut.String())
	}
	return errOut.String()
}

// onlyOpenMail returns the one open message for address.
func onlyOpenMail(t *testing.T, store beads.Store, address string) beads.Bead {
	t.Helper()
	msgs, err := store.List(beads.ListQuery{Type: "message", Status: "open", Assignee: address, TierMode: beads.TierBoth})
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 1 {
		t.Fatalf("%s has %d open mails, want 1: %+v", address, len(msgs), msgs)
	}
	return msgs[0]
}

// A turn that could not be requested is recorded and asked for again, until it
// is requested or the health file reports the mail as overdue.
func TestDispatchTickAsksAgainForATurnItCouldNotRequest(t *testing.T) {
	opts, store := endedReaderCity(t, "sess-second")
	var asked []string
	busy := errors.New("the nudge queue is busy")
	fail := busy
	opts.MailTurnFunc = func(recipient, sender, messageID string) error {
		asked = append(asked, recipient+" "+sender+" "+messageID)
		return fail
	}
	hows := func(m beads.Bead) string {
		var out []string
		for _, a := range parseMailAttempts(m.Metadata["mail.attempts"]) {
			out = append(out, a.How+" "+a.Session+" "+a.Incarnation)
		}
		return strings.Join(out, ", ")
	}
	status := func(m beads.Bead) mailStatusResult {
		sessions, err := sessionFrontDoor(store).List("all", "")
		if err != nil {
			t.Fatal(err)
		}
		return computeMailDeliveryStatus(m, sessions, opts.Cfg, nil, opts.Now)
	}

	stderr := mustTick(t, opts)
	m := onlyOpenMail(t, store, "sess-second")
	want := "sess-second asker " + m.ID
	if len(asked) != 1 || asked[0] != want || !strings.Contains(stderr, m.ID) || !strings.Contains(stderr, busy.Error()) {
		t.Fatalf("asked %q, stderr %q; want one request %q and its error", asked, stderr, want)
	}
	if got := hows(m); got != "notify_failed sess-second 4" {
		t.Fatalf("attempts = %q", got)
	}
	if got := status(m); got.State != mailStatePending || !strings.Contains(got.Detail, "no turn could be requested") {
		t.Fatalf("status = %s, %q; a failed request delivered nothing", got.State, got.Detail)
	}

	fail = nil
	opts.Now = opts.Now.Add(time.Minute)
	mustTick(t, opts)
	m = onlyOpenMail(t, store, "sess-second")
	if got := hows(m); len(asked) != 2 || asked[1] != want || got != "notify_failed sess-second 4, notify sess-second 4" {
		t.Fatalf("second tick: asked %q, attempts %q", asked, got)
	}
	if got := status(m); got.State != mailStateInFlight {
		t.Fatalf("status = %s, %q; want in_flight", got.State, got.Detail)
	}
	opts.Now = opts.Now.Add(time.Minute)
	mustTick(t, opts)
	if len(asked) != 2 {
		t.Fatalf("a requested turn was asked for again: %q", asked)
	}

	t.Run("not_past_claim_bound", func(t *testing.T) {
		opts, store := endedReaderCity(t, "sess-second")
		calls := 0
		opts.MailTurnFunc = func(string, string, string) error { calls++; return busy }
		mustTick(t, opts)
		opts.Now = opts.Now.Add(config.DefaultDispatchClaimBound)
		mustTick(t, opts)
		if calls != 1 {
			t.Fatalf("asked %d times, want once", calls)
		}
		m := onlyOpenMail(t, store, "sess-second")
		health, _, err := readDispatchHealth(opts.CityPath)
		if err != nil {
			t.Fatal(err)
		}
		if len(health.Items) != 1 || health.Items[0].ID != m.ID || health.Items[0].State != string(dispatchItemStateOverdue) {
			t.Fatalf("health items = %+v, want %s overdue", health.Items, m.ID)
		}
	})
}

// A tick that was cut off after it stored the forward and before it marked it
// leaves mail nothing would follow up. The next tick finishes it.
func TestDispatchTickFinishesAForwardThatWasCutOff(t *testing.T) {
	opts, store := endedReaderCity(t, "sess-second")
	stored, err := beadmail.New(store).Send("asker", "second", "ruling", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetMetadata(stored.ID, "mail.dedup_key", "forwarded:m-1"); err != nil {
		t.Fatal(err)
	}
	var asked []string
	opts.MailTurnFunc = func(recipient, _, messageID string) error {
		asked = append(asked, recipient+" "+messageID)
		return nil
	}
	mustTick(t, opts)
	m := onlyOpenMail(t, store, "second")
	if m.ID != stored.ID || m.Metadata["mail.notify"] != "true" || m.Metadata["mail.reader_session"] != "sess-second" {
		t.Fatalf("forward = %s %v, want %s marked for sess-second", m.ID, m.Metadata, stored.ID)
	}
	if len(asked) != 1 || asked[0] != "sess-second "+stored.ID {
		t.Fatalf("asked %q, want one turn for %s", asked, stored.ID)
	}
	if original, err := store.Get("m-1"); err != nil || original.Status != "closed" {
		t.Fatalf("the original is %q (%v), want archived", original.Status, err)
	}

	// Cut off later, before the original was archived: the turn was requested.
	open := "open"
	if err := store.Update("m-1", beads.UpdateOpts{Status: &open}); err != nil {
		t.Fatal(err)
	}
	if err := store.SetMetadataBatch("m-1", map[string]string{"mail.returned_at": "", "mail.returned_to": "", "mail.returned_reason": ""}); err != nil {
		t.Fatal(err)
	}
	mustTick(t, opts)
	if original, err := store.Get("m-1"); err != nil || original.Status != "closed" {
		t.Fatalf("the original is %q (%v), want archived again", original.Status, err)
	}
	onlyOpenMail(t, store, "second")
	if len(asked) != 1 {
		t.Fatalf("asked %q, want no second turn for %s", asked, stored.ID)
	}
}

// unreadableBead fails every read of one bead by its ID.
type unreadableBead struct {
	beads.Store
	id string
}

func (s unreadableBead) Get(id string) (beads.Bead, error) {
	if id == s.id {
		return beads.Bead{}, errors.New("store is down")
	}
	return s.Store.Get(id)
}

// A ticket that cannot be read may have a holder, so its mail waits.
func TestDispatchTickKeepsMailWhoseTicketCannotBeRead(t *testing.T) {
	opts, store := endedReaderCity(t, "sess-second")
	opts.CityStore = unreadableBead{Store: store, id: "t-1"}
	opts.RigStores = map[string]beads.Store{"rig": beads.NewMemStore()}
	opts.MailTurnFunc = func(string, string, string) error { t.Error("asked for a turn"); return nil }
	if stderr := mustTick(t, opts); !strings.Contains(stderr, "m-1") || !strings.Contains(stderr, "store is down") {
		t.Fatalf("stderr = %q, want the mail and the read error", stderr)
	}
	if m := onlyOpenMail(t, store, "reader"); m.ID != "m-1" || m.Metadata["mail.returned_at"] != "" {
		t.Fatalf("the original = %s %v, want it untouched", m.ID, m.Metadata)
	}
	opts.CityStore = store
	opts.MailTurnFunc = func(string, string, string) error { return nil }
	mustTick(t, opts)
	onlyOpenMail(t, store, "sess-second")
}

// Mail returned to a person waits to be read: no turn is asked for, and no
// bound makes it overdue.
func TestDispatchTickReturnsMailToAPerson(t *testing.T) {
	opts, store := endedReaderCity(t, "")
	if err := store.Close("sess-asker"); err != nil {
		t.Fatal(err)
	}
	opts.Cfg.Session.ParkAlertTo = "human"
	opts.MailTurnFunc = func(string, string, string) error { t.Error("asked for a person's turn"); return nil }
	mustTick(t, opts)
	m := onlyOpenMail(t, store, "human")
	if _, set := m.Metadata["mail.notify"]; set || !strings.HasPrefix(m.Title, "RETURNED m-1") {
		t.Fatalf("returned mail = %q %v, want it unmarked for a turn", m.Title, m.Metadata)
	}
	// Mail that was marked before this rule is not tracked either.
	if err := store.SetMetadata(m.ID, "mail.notify", "true"); err != nil {
		t.Fatal(err)
	}
	opts.Now = opts.Now.Add(time.Hour)
	mustTick(t, opts)
	if health, _, err := readDispatchHealth(opts.CityPath); err != nil || health.State != dispatchHealthStateOK || len(health.Items) != 0 {
		t.Fatalf("health = %+v (%v), want nothing overdue", health, err)
	}
}

// failingWrites refuses to write one metadata key.
type failingWrites struct {
	beads.Store
	key string
}

func (s failingWrites) SetMetadata(id, key, value string) error {
	if key == s.key {
		return errors.New("store is down")
	}
	return s.Store.SetMetadata(id, key, value)
}

func (s failingWrites) SetMetadataBatch(id string, kvs map[string]string) error {
	if _, ok := kvs[s.key]; ok {
		return errors.New("store is down")
	}
	return s.Store.SetMetadataBatch(id, kvs)
}

// A forward whose original is still open is met twice in one tick, as open mail
// and as the original's forward. Its turn is asked for once, also when that
// cannot be recorded.
func TestDispatchTickAsksOnceForAForwardMetTwice(t *testing.T) {
	opts, store := endedReaderCity(t, "sess-second")
	forward, _, err := beadmail.New(store).SendDeduped("asker", "sess-second", "ruling", "", "forwarded:m-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetMetadataBatch(forward.ID, map[string]string{
		"mail.notify": "true", "mail.reader_session": "sess-second", "mail.sent_at": opts.Now.Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}
	opts.MailStore = failingWrites{Store: store, key: "mail.attempts"}
	var asked []string
	opts.MailTurnFunc = func(_, _, messageID string) error {
		asked = append(asked, messageID)
		return nil
	}
	stderr := mustTick(t, opts)
	if len(asked) != 1 || asked[0] != forward.ID || !strings.Contains(stderr, "store is down") {
		t.Fatalf("asked %q, stderr %q; want one turn for %s and the write error", asked, stderr, forward.ID)
	}
}

// A request wakes a sleeping session and starts a lane that has none, so one
// that failed is made again for these too.
func TestDispatchTickAsksAgainForAReaderThatSleeps(t *testing.T) {
	for _, tc := range []struct {
		name, state, recipient string
	}{
		{name: "asleep", state: "asleep", recipient: "sess-desk"},
		{name: "no_session", recipient: "desk"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts, store := endedReaderCity(t, "")
			if err := store.Close("sess-asker"); err != nil {
				t.Fatal(err)
			}
			opts.Cfg.Session.ParkAlertTo = "desk"
			if tc.state != "" {
				if _, err := store.Create(makeDispatchSessionBead("sess-desk", "desk", tc.state, nil)); err != nil {
					t.Fatal(err)
				}
			}
			var asked []string
			fail := errors.New("the nudge queue is busy")
			opts.MailTurnFunc = func(recipient, _, _ string) error {
				asked = append(asked, recipient)
				return fail
			}
			mustTick(t, opts)
			fail = nil
			for range 2 {
				opts.Now = opts.Now.Add(time.Minute)
				mustTick(t, opts)
			}
			if len(asked) != 2 {
				t.Fatalf("asked %q, want the failed request made once more", asked)
			}
			for _, recipient := range asked {
				if recipient != tc.recipient && recipient != "desk" {
					t.Errorf("asked %q, want %s", recipient, tc.recipient)
				}
			}
		})
	}
}
