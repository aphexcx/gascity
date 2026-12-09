package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
)

func TestDispatchHealthBoundsQueuedInTurnVsCodexGemini(t *testing.T) {
	baseTime := time.Date(2026, 12, 9, 4, 0, 0, 0, time.UTC)
	cfg := &config.City{
		Workspace: config.Workspace{Name: "bounds-city"},
		Dispatch:  config.DispatchConfig{Confirm: config.DispatchConfirmOn},
		Agents: []config.Agent{
			{Name: "worker-busy", Dir: "rig", MaxActiveSessions: intPtr(1)},
			{Name: "claude-lane", Dir: "rig", Provider: "claude", MaxActiveSessions: intPtr(1)},
			{Name: "codex-lane", Dir: "rig", Provider: "codex", MaxActiveSessions: intPtr(1)},
			{Name: "gemini-lane", Dir: "rig", Provider: "gemini", MaxActiveSessions: intPtr(1)},
		},
	}

	// Probe reports EVERY live session as busy (idle=false, known=true).
	// Rule 4: ONLY Claude gets the 30-minute in_turn grace; Codex and Gemini
	// mail turn overdue at 3 minutes (claim_bound).
	allBusyProbe := func(_ sessionpkg.Info) (bool, bool) {
		return false, true
	}

	seedStore := func() beads.Store {
		return beads.NewMemStoreFrom(0, []beads.Bead{
			// Active ticket holding worker-busy.
			{
				ID:       "t-hold",
				Title:    "holding ticket",
				Type:     "task",
				Status:   "in_progress",
				Assignee: "sess-busy",
				Metadata: map[string]string{
					beadmeta.SessionIDMetadataKey: "sess-busy",
					"gc.claimed_at":               baseTime.Format(time.RFC3339),
				},
			},
			// Queued ticket behind worker-busy.
			{
				ID:     "t-queued",
				Title:  "queued ticket",
				Type:   "task",
				Status: "open",
				Metadata: map[string]string{
					beadmeta.RoutedToMetadataKey: "rig/worker-busy",
					dispatchAtMetadataKey:        baseTime.Format(time.RFC3339),
				},
			},
			// Notified mail to Claude session.
			{
				ID:        "m-claude",
				Title:     "ruling subject claude",
				Type:      "message",
				Status:    "open",
				Assignee:  "sess-claude",
				CreatedAt: baseTime,
				Metadata: map[string]string{
					"mail.notify":         "true",
					"mail.reader_session": "sess-claude",
				},
			},
			// Notified mail to Codex session.
			{
				ID:        "m-codex",
				Title:     "ruling subject codex",
				Type:      "message",
				Status:    "open",
				Assignee:  "sess-codex",
				CreatedAt: baseTime,
				Metadata: map[string]string{
					"mail.notify":         "true",
					"mail.reader_session": "sess-codex",
				},
			},
			// Notified mail to Gemini session.
			{
				ID:        "m-gemini",
				Title:     "ruling subject gemini",
				Type:      "message",
				Status:    "open",
				Assignee:  "sess-gemini",
				CreatedAt: baseTime,
				Metadata: map[string]string{
					"mail.notify":         "true",
					"mail.reader_session": "sess-gemini",
				},
			},
			makeDispatchSessionBead("sess-busy", "rig/worker-busy", "active", map[string]string{
				beadmeta.CurrentClaimBeadIDMetadataKey: "t-hold",
				"provider":                             "claude",
			}),
			makeDispatchSessionBead("sess-claude", "rig/claude-lane", "active", map[string]string{
				"provider":           "claude",
				"continuation_epoch": "7",
			}),
			makeDispatchSessionBead("sess-codex", "rig/codex-lane", "active", map[string]string{
				"provider":           "codex",
				"continuation_epoch": "3",
			}),
			makeDispatchSessionBead("sess-gemini", "rig/gemini-lane", "active", map[string]string{
				"provider":           "gemini",
				"continuation_epoch": "4",
			}),
		}, nil)
	}

	itemByID := func(h dispatchHealth, id string) *dispatchHealthItem {
		for i := range h.Items {
			if h.Items[i].ID == id {
				return &h.Items[i]
			}
		}
		return nil
	}

	t.Run("at_2m59s_nothing_overdue", func(t *testing.T) {
		store := seedStore()
		h, _, err := buildDispatchHealth(dispatchScanOptions{
			CityPath:         t.TempDir(),
			Cfg:              cfg,
			Now:              baseTime.Add(2*time.Minute + 59*time.Second),
			CityStore:        store,
			SessionStore:     store,
			MailStore:        store,
			SessionIdleProbe: allBusyProbe,
		})
		if err != nil {
			t.Fatal(err)
		}
		if h.State != dispatchHealthStateOK {
			t.Fatalf("State = %q, want %q", h.State, dispatchHealthStateOK)
		}
		if h.OverdueCount != 0 {
			t.Fatalf("OverdueCount = %d, want 0", h.OverdueCount)
		}
		if h.QueuedCount != 1 {
			t.Fatalf("QueuedCount = %d, want 1", h.QueuedCount)
		}
		if h.InTurnCount != 1 {
			t.Fatalf("InTurnCount = %d, want 1 (Claude only)", h.InTurnCount)
		}
		if item := itemByID(h, "m-claude"); item == nil || item.State != string(dispatchItemStateInTurn) || item.Incarnation != "7" {
			t.Fatalf("m-claude item = %+v, want in_turn incarnation=7", item)
		}
	})

	t.Run("at_3m00s_codex_and_gemini_overdue_while_queued_and_claude_in_turn_wait", func(t *testing.T) {
		store := seedStore()
		h, _, err := buildDispatchHealth(dispatchScanOptions{
			CityPath:         t.TempDir(),
			Cfg:              cfg,
			Now:              baseTime.Add(3 * time.Minute),
			CityStore:        store,
			SessionStore:     store,
			MailStore:        store,
			SessionIdleProbe: allBusyProbe,
		})
		if err != nil {
			t.Fatal(err)
		}
		if h.State != dispatchHealthStateOverdue {
			t.Fatalf("State = %q, want %q", h.State, dispatchHealthStateOverdue)
		}
		if h.OverdueCount != 2 {
			t.Fatalf("OverdueCount = %d, want 2 (m-codex + m-gemini)", h.OverdueCount)
		}
		if h.QueuedCount != 1 {
			t.Fatalf("QueuedCount = %d, want 1 (t-queued)", h.QueuedCount)
		}
		if h.InTurnCount != 1 {
			t.Fatalf("InTurnCount = %d, want 1 (m-claude)", h.InTurnCount)
		}
		for _, id := range []string{"m-codex", "m-gemini"} {
			item := itemByID(h, id)
			if item == nil || item.State != string(dispatchItemStateOverdue) {
				t.Fatalf("%s item = %+v, want overdue at 3m", id, item)
			}
		}
		if item := itemByID(h, "m-codex"); item.Incarnation != "3" {
			t.Errorf("m-codex incarnation = %q, want 3 (continuation_epoch)", item.Incarnation)
		}
		if item := itemByID(h, "m-gemini"); item.Incarnation != "4" {
			t.Errorf("m-gemini incarnation = %q, want 4 (continuation_epoch)", item.Incarnation)
		}
		if item := itemByID(h, "t-queued"); item == nil || item.State != string(dispatchItemStateQueued) {
			t.Fatalf("t-queued item = %+v, want queued at 3m", item)
		}
		if item := itemByID(h, "m-claude"); item == nil || item.State != string(dispatchItemStateInTurn) {
			t.Fatalf("m-claude item = %+v, want in_turn at 3m", item)
		}
	})

	t.Run("at_29m59s_queued_and_claude_still_not_overdue", func(t *testing.T) {
		store := seedStore()
		h, _, err := buildDispatchHealth(dispatchScanOptions{
			CityPath:         t.TempDir(),
			Cfg:              cfg,
			Now:              baseTime.Add(29*time.Minute + 59*time.Second),
			CityStore:        store,
			SessionStore:     store,
			MailStore:        store,
			SessionIdleProbe: allBusyProbe,
		})
		if err != nil {
			t.Fatal(err)
		}
		if h.QueuedCount != 1 || h.InTurnCount != 1 || h.OverdueCount != 2 {
			t.Fatalf("counts at 29m59s = overdue:%d queued:%d in_turn:%d, want 2/1/1", h.OverdueCount, h.QueuedCount, h.InTurnCount)
		}
	})

	t.Run("at_30m00s_queued_and_claude_in_turn_become_overdue", func(t *testing.T) {
		store := seedStore()
		h, _, err := buildDispatchHealth(dispatchScanOptions{
			CityPath:         t.TempDir(),
			Cfg:              cfg,
			Now:              baseTime.Add(30 * time.Minute),
			CityStore:        store,
			SessionStore:     store,
			MailStore:        store,
			SessionIdleProbe: allBusyProbe,
		})
		if err != nil {
			t.Fatal(err)
		}
		if h.State != dispatchHealthStateOverdue {
			t.Fatalf("State = %q, want %q", h.State, dispatchHealthStateOverdue)
		}
		if h.OverdueCount != 4 || h.QueuedCount != 0 || h.InTurnCount != 0 {
			t.Fatalf("counts at 30m = overdue:%d queued:%d in_turn:%d, want 4/0/0", h.OverdueCount, h.QueuedCount, h.InTurnCount)
		}
		for _, id := range []string{"t-queued", "m-claude", "m-codex", "m-gemini"} {
			item := itemByID(h, id)
			if item == nil || item.State != string(dispatchItemStateOverdue) {
				t.Fatalf("%s item = %+v, want overdue at 30m", id, item)
			}
		}
	})
}

func TestDispatchHealthWrittenByRenameAndOmitsTitlesSubjectsBodies(t *testing.T) {
	now := time.Date(2026, 12, 9, 4, 20, 30, 0, time.UTC)
	cityDir := t.TempDir()
	cfg := &config.City{
		Workspace: config.Workspace{Name: "rename-city"},
		Dispatch:  config.DispatchConfig{Confirm: config.DispatchConfirmOn},
		Agents:    []config.Agent{{Name: "worker-a", Dir: "rig", MaxActiveSessions: intPtr(1)}},
	}

	const (
		sentinelTicketTitle = "SENTINEL-TICKET-TITLE-NEVER-IN-HEALTH"
		sentinelTicketDesc  = "SENTINEL-TICKET-DESC-NEVER-IN-HEALTH"
		sentinelMailSubject = "SENTINEL-MAIL-SUBJECT-NEVER-IN-HEALTH"
		sentinelMailBody    = "SENTINEL-MAIL-BODY-NEVER-IN-HEALTH"
	)

	store := beads.NewMemStoreFrom(0, []beads.Bead{
		{
			ID:          "t-priv",
			Title:       sentinelTicketTitle,
			Description: sentinelTicketDesc,
			Type:        "task",
			Status:      "open",
			Metadata: map[string]string{
				beadmeta.RoutedToMetadataKey: "rig/worker-a",
				dispatchAtMetadataKey:        now.Add(-240 * time.Second).UTC().Format(time.RFC3339),
			},
		},
		{
			ID:          "m-priv",
			Title:       sentinelMailSubject,
			Description: sentinelMailBody,
			Type:        "message",
			Status:      "open",
			Assignee:    "sess-priv",
			CreatedAt:   now.Add(-240 * time.Second),
			Metadata: map[string]string{
				"mail.notify":         "true",
				"mail.reader_session": "sess-priv",
			},
		},
		makeDispatchSessionBead("sess-priv", "rig/worker-a", "active", map[string]string{
			"provider":           "codex",
			"continuation_epoch": "2",
		}),
	}, nil)

	opts := dispatchScanOptions{
		CityPath:     cityDir,
		Cfg:          cfg,
		Now:          now,
		CityStore:    store,
		SessionStore: store,
		MailStore:    store,
	}

	var stdout, stderr bytes.Buffer
	if code := runDispatchTick(opts, &stdout, &stderr); code != 0 {
		t.Fatalf("first runDispatchTick exit = %d, stderr=%q", code, stderr.String())
	}

	healthPath := dispatchHealthPath(cityDir)
	info1, err := os.Stat(healthPath)
	if err != nil {
		t.Fatalf("stat health file: %v", err)
	}
	raw, err := os.ReadFile(healthPath)
	if err != nil {
		t.Fatalf("read health file: %v", err)
	}

	// Verify valid JSON with IDs and reason codes only.
	var decoded dispatchHealth
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("invalid health JSON: %v\n%s", err, raw)
	}
	if decoded.OverdueCount != 2 {
		t.Fatalf("OverdueCount = %d, want 2", decoded.OverdueCount)
	}
	for _, forbidden := range []string{sentinelTicketTitle, sentinelTicketDesc, sentinelMailSubject, sentinelMailBody} {
		if strings.Contains(string(raw), forbidden) {
			t.Fatalf("health file leaked private text %q:\n%s", forbidden, raw)
		}
	}

	// Run tick a second time and verify atomic replacement by rename (new inode,
	// no temp files left behind in .gc/dispatch).
	opts.Now = now.Add(30 * time.Second)
	if code := runDispatchTick(opts, &stdout, &stderr); code != 0 {
		t.Fatalf("second runDispatchTick exit = %d, stderr=%q", code, stderr.String())
	}
	info2, err := os.Stat(healthPath)
	if err != nil {
		t.Fatalf("stat health file after second tick: %v", err)
	}
	st1, ok1 := info1.Sys().(*syscall.Stat_t)
	st2, ok2 := info2.Sys().(*syscall.Stat_t)
	if ok1 && ok2 && st1.Ino == st2.Ino {
		t.Fatalf("health file inode unchanged (%d == %d), expected atomic temp-file rename", st1.Ino, st2.Ino)
	}
	entries, err := os.ReadDir(filepath.Dir(healthPath))
	if err != nil {
		t.Fatalf("readdir .gc/dispatch: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "never-silent-health.json" {
		t.Fatalf("unexpected files in .gc/dispatch: %v", entries)
	}
}

func TestDispatchStatusFirstLineWhenHealthMissingOrStale(t *testing.T) {
	now := time.Date(2026, 12, 9, 4, 20, 30, 0, time.UTC)
	cfg := &config.City{
		Workspace: config.Workspace{Name: "stale-city"},
		Dispatch:  config.DispatchConfig{Confirm: config.DispatchConfirmOn},
	}
	store := beads.NewMemStore()

	firstLine := func(s string) string {
		line, _, _ := strings.Cut(s, "\n")
		return line
	}

	t.Run("missing_health_file", func(t *testing.T) {
		cityDir := t.TempDir()
		var out, errBuf bytes.Buffer
		code := runDispatchStatus(dispatchScanOptions{
			CityPath:     cityDir,
			Cfg:          cfg,
			Now:          now,
			CityStore:    store,
			SessionStore: store,
			MailStore:    store,
		}, &out, &errBuf)
		if code != 0 {
			t.Fatalf("exit = %d, stderr=%q", code, errBuf.String())
		}
		line := firstLine(out.String())
		if !strings.Contains(line, "the check is not running") {
			t.Fatalf("first line = %q, want 'the check is not running'", line)
		}
	})

	t.Run("fresh_at_90s", func(t *testing.T) {
		cityDir := t.TempDir()
		if err := writeDispatchHealth(cityDir, dispatchHealth{
			State:        dispatchHealthStateOK,
			CheckedAt:    now.Add(-90 * time.Second).UTC().Format(time.RFC3339),
			BoundSeconds: 180,
			Items:        []dispatchHealthItem{},
		}); err != nil {
			t.Fatal(err)
		}
		var out, errBuf bytes.Buffer
		code := runDispatchStatus(dispatchScanOptions{
			CityPath:     cityDir,
			Cfg:          cfg,
			Now:          now,
			CityStore:    store,
			SessionStore: store,
			MailStore:    store,
		}, &out, &errBuf)
		if code != 0 {
			t.Fatalf("exit = %d, stderr=%q", code, errBuf.String())
		}
		line := firstLine(out.String())
		if strings.Contains(line, "the check is not running") {
			t.Fatalf("first line at 90s = %q, should be fresh (<= 90s)", line)
		}
	})

	t.Run("stale_at_91s", func(t *testing.T) {
		cityDir := t.TempDir()
		if err := writeDispatchHealth(cityDir, dispatchHealth{
			State:        dispatchHealthStateOK,
			CheckedAt:    now.Add(-91 * time.Second).UTC().Format(time.RFC3339),
			BoundSeconds: 180,
			Items:        []dispatchHealthItem{},
		}); err != nil {
			t.Fatal(err)
		}
		var out, errBuf bytes.Buffer
		code := runDispatchStatus(dispatchScanOptions{
			CityPath:     cityDir,
			Cfg:          cfg,
			Now:          now,
			CityStore:    store,
			SessionStore: store,
			MailStore:    store,
		}, &out, &errBuf)
		if code != 0 {
			t.Fatalf("exit = %d, stderr=%q", code, errBuf.String())
		}
		line := firstLine(out.String())
		if !strings.Contains(line, "the check is not running") {
			t.Fatalf("first line at 91s = %q, want 'the check is not running'", line)
		}
	})
}
