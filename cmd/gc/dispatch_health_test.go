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
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/fsys"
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

func TestDispatchUnopenableRigStoreReportsDegradedAndListsOtherTickets(t *testing.T) {
	setupCityWithBrokenRig := func(t *testing.T, seedValidStores bool) (cityDir string) {
		t.Helper()
		root := t.TempDir()
		cityDir = filepath.Join(root, "city")
		rig1Dir := filepath.Join(root, "rig1")
		rig2Dir := filepath.Join(root, "rig2")
		for _, dir := range []string{
			filepath.Join(cityDir, ".gc"),
			filepath.Join(rig1Dir, ".gc"),
			filepath.Join(rig2Dir, ".gc"),
		} {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
		}

		// Write a truncated/corrupt file bead store in rig1 so opening rig1 fails.
		if err := os.WriteFile(filepath.Join(rig1Dir, ".gc", "beads.json"), []byte(`{"seq":1,"beads":[{"id":`), 0o644); err != nil {
			t.Fatal(err)
		}

		// Seed city store and rig2 store as valid file stores.
		cityStore, err := beads.OpenFileStore(fsys.OSFS{}, filepath.Join(cityDir, ".gc", "beads.json"))
		if err != nil {
			t.Fatalf("open city file store: %v", err)
		}
		rig2Store, err := beads.OpenFileStore(fsys.OSFS{}, filepath.Join(rig2Dir, ".gc", "beads.json"))
		if err != nil {
			t.Fatalf("open rig2 file store: %v", err)
		}
		if seedValidStores {
			oldTime := time.Now().UTC().Add(-10 * time.Minute).Format(time.RFC3339)
			if _, err := cityStore.Create(beads.Bead{
				Title: "city routed work",
				Type:  "task",
				Metadata: map[string]string{
					beadmeta.RoutedToMetadataKey: "lane",
					dispatchAtMetadataKey:        oldTime,
				},
			}); err != nil {
				t.Fatalf("seed city ticket: %v", err)
			}
			// Advance rig2's sequence so its routed ticket ID does not collide
			// with the city store's gc-1 in the merged scan map.
			if seedDummy, err := rig2Store.Create(beads.Bead{
				Title: "rig2 seed",
				Type:  "task",
			}); err != nil {
				t.Fatalf("seed rig2 dummy: %v", err)
			} else if err := rig2Store.Close(seedDummy.ID); err != nil {
				t.Fatalf("close rig2 dummy: %v", err)
			}
			if _, err := rig2Store.Create(beads.Bead{
				Title: "rig2 routed work",
				Type:  "task",
				Metadata: map[string]string{
					beadmeta.RoutedToMetadataKey: "rig2/worker",
					dispatchAtMetadataKey:        oldTime,
				},
			}); err != nil {
				t.Fatalf("seed rig2 ticket: %v", err)
			}
		}

		cityToml := "[workspace]\nname = \"rigfail-city\"\n\n[beads]\nprovider = \"file\"\n\n[dispatch]\nconfirm = \"on\"\n\n[[agent]]\nname = \"lane\"\nmax_active_sessions = 1\n\n[[agent]]\nname = \"worker\"\ndir = \"rig2\"\nmax_active_sessions = 1\n\n[[rigs]]\nname = \"rig1\"\npath = \"" + rig1Dir + "\"\n\n[[rigs]]\nname = \"rig2\"\npath = \"" + rig2Dir + "\"\n"
		if err := os.WriteFile(filepath.Join(cityDir, "city.toml"), []byte(cityToml), 0o644); err != nil {
			t.Fatal(err)
		}

		setCwd(t, cityDir)
		t.Setenv("GC_CITY", cityDir)
		t.Setenv("GC_CITY_PATH", cityDir)
		t.Setenv("GC_BEADS", "file")
		t.Setenv("GC_SESSION", "fake")
		origCityFlag := cityFlag
		cityFlag = cityDir
		t.Cleanup(func() { cityFlag = origCityFlag })
		return cityDir
	}

	firstLine := func(s string) string {
		line, _, _ := strings.Cut(s, "\n")
		return line
	}

	t.Run("broken_rig_with_no_other_tickets_marks_health_non_ok_and_status_names_scope", func(t *testing.T) {
		cityDir := setupCityWithBrokenRig(t, false)

		var tickOut, tickErr bytes.Buffer
		if code := cmdDispatchTick(&tickOut, &tickErr); code != 0 {
			t.Fatalf("cmdDispatchTick exit = %d, stderr=%q", code, tickErr.String())
		}

		raw, err := os.ReadFile(dispatchHealthPath(cityDir))
		if err != nil {
			t.Fatalf("read health file: %v", err)
		}
		var decoded map[string]any
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatalf("decode health JSON: %v\n%s", err, raw)
		}
		if decoded["state"] == dispatchHealthStateOK {
			t.Fatalf("health state = %q with unopenable rig1, want non-ok:\n%s", decoded["state"], raw)
		}
		if !strings.Contains(string(raw), "rig rig1") {
			t.Fatalf("health file did not name skipped scope 'rig rig1':\n%s", raw)
		}
		if strings.Contains(string(raw), cityDir) {
			t.Fatalf("health file leaked filesystem path %q:\n%s", cityDir, raw)
		}

		var statusOut, statusErr bytes.Buffer
		if code := cmdDispatchStatus(&statusOut, &statusErr); code != 0 {
			t.Fatalf("cmdDispatchStatus exit = %d, stderr=%q", code, statusErr.String())
		}
		line := firstLine(statusOut.String())
		if strings.HasPrefix(line, "dispatch check ok") {
			t.Fatalf("status first line = %q, must not claim ok when rig1 was skipped", line)
		}
		if !strings.Contains(line, "skipped") || !strings.Contains(line, "rig rig1") {
			t.Fatalf("status first line = %q, want skipped scope 'rig rig1'", line)
		}
	})

	t.Run("broken_rig_still_lists_other_rig_and_city_tickets", func(t *testing.T) {
		cityDir := setupCityWithBrokenRig(t, true)

		var tickOut, tickErr bytes.Buffer
		if code := cmdDispatchTick(&tickOut, &tickErr); code != 0 {
			t.Fatalf("cmdDispatchTick exit = %d, stderr=%q", code, tickErr.String())
		}
		raw, err := os.ReadFile(dispatchHealthPath(cityDir))
		if err != nil {
			t.Fatalf("read health file: %v", err)
		}
		if !strings.Contains(string(raw), "rig rig1") {
			t.Fatalf("health file missing skipped scope 'rig rig1':\n%s", raw)
		}

		var statusOut, statusErr bytes.Buffer
		if code := cmdDispatchStatus(&statusOut, &statusErr); code != 0 {
			t.Fatalf("cmdDispatchStatus exit = %d, stderr=%q", code, statusErr.String())
		}
		out := statusOut.String()
		line := firstLine(out)
		if !strings.Contains(line, "skipped") || !strings.Contains(line, "rig rig1") {
			t.Fatalf("status first line = %q, want skipped scope 'rig rig1'", line)
		}
		if !strings.Contains(out, "lane is asleep") || !strings.Contains(out, "rig2/worker is asleep") {
			t.Fatalf("status output missing tickets from healthy city/rig2 stores:\n%s", out)
		}
	})

	t.Run("status_without_health_file_still_names_skipped_scope", func(t *testing.T) {
		_ = setupCityWithBrokenRig(t, false)

		var statusOut, statusErr bytes.Buffer
		if code := cmdDispatchStatus(&statusOut, &statusErr); code != 0 {
			t.Fatalf("cmdDispatchStatus exit = %d, stderr=%q", code, statusErr.String())
		}
		line := firstLine(statusOut.String())
		if !strings.Contains(line, "the check is not running") {
			t.Fatalf("status first line = %q, want 'the check is not running'", line)
		}
		if !strings.Contains(line, "skipped") || !strings.Contains(line, "rig rig1") {
			t.Fatalf("status first line = %q, want skipped scope 'rig rig1'", line)
		}
	})
}

type t1CountingStore struct {
	beads.Store
	gets  atomic.Int64
	lists atomic.Int64
}

func (s *t1CountingStore) Get(id string) (beads.Bead, error) {
	s.gets.Add(1)
	return s.Store.Get(id)
}

func (s *t1CountingStore) List(q beads.ListQuery) ([]beads.Bead, error) {
	s.lists.Add(1)
	return s.Store.List(q)
}

type t1FailOpenListStore struct {
	beads.Store
	failStatus string
	err        error
}

func (s *t1FailOpenListStore) List(q beads.ListQuery) ([]beads.Bead, error) {
	if s.failStatus == "" || q.Status == s.failStatus {
		return nil, s.err
	}
	return s.Store.List(q)
}

func TestT1Opus8BuildDispatchHealthCachesSessionClaimsPerScan(t *testing.T) {
	now := time.Date(2026, 12, 10, 4, 20, 0, 0, time.UTC)
	var rows []beads.Bead
	var agents []config.Agent
	for i := 0; i < 10; i++ {
		lane := fmt.Sprintf("rig/worker-%d", i)
		sessID := fmt.Sprintf("sess-%d", i)
		busyID := fmt.Sprintf("t-busy-%d", i)
		agents = append(agents, config.Agent{Name: fmt.Sprintf("worker-%d", i), Dir: "rig", Provider: "claude", MaxActiveSessions: intPtr(1)})
		rows = append(rows,
			makeDispatchSessionBead(sessID, lane, "active", map[string]string{
				"provider_family":       "claude",
				"current_claim_bead_id": busyID,
			}),
			beads.Bead{
				ID:        busyID,
				Title:     "busy",
				Type:      "task",
				Status:    "in_progress",
				Assignee:  sessID,
				CreatedAt: now.Add(-10 * time.Minute),
				Metadata:  map[string]string{beadmeta.SessionIDMetadataKey: sessID},
			},
		)
		for j := 0; j < 5; j++ {
			rows = append(rows, beads.Bead{
				ID:        fmt.Sprintf("t-q-%d-%d", i, j),
				Title:     "queued",
				Type:      "task",
				Status:    "open",
				CreatedAt: now.Add(-5 * time.Minute),
				Metadata: map[string]string{
					beadmeta.RoutedToMetadataKey:   lane,
					beadmeta.DispatchAtMetadataKey: now.Add(-5 * time.Minute).Format(time.RFC3339),
				},
			})
		}
	}
	for m := 0; m < 5; m++ {
		rows = append(rows, beads.Bead{
			ID:        fmt.Sprintf("msg-%d", m),
			Title:     "mail",
			Type:      "message",
			Status:    "open",
			Assignee:  "rig/worker-0",
			CreatedAt: now.Add(-5 * time.Minute),
			Metadata: map[string]string{
				"mail.notify":         "true",
				"mail.reader_session": "sess-0",
				"mail.sent_at":        now.Add(-5 * time.Minute).Format(time.RFC3339),
			},
		})
	}
	base := beads.NewMemStoreFrom(0, rows, nil)
	counted := &t1CountingStore{Store: base}
	var probeCalls atomic.Int64
	_, _, err := buildDispatchHealth(dispatchScanOptions{
		Cfg:          &config.City{Dispatch: config.DispatchConfig{Confirm: config.DispatchConfirmOn}, Agents: agents},
		Now:          now,
		CityStore:    counted,
		SessionStore: counted,
		MailStore:    counted,
		SessionIdleProbe: func(sessionpkg.Info) (bool, bool) {
			probeCalls.Add(1)
			return false, true
		},
	})
	if err != nil {
		t.Fatalf("buildDispatchHealth() error = %v", err)
	}
	if gets := counted.gets.Load(); gets > 30 {
		t.Errorf("buildDispatchHealth made %d Get calls for 50 queued tickets on 10 lanes, want <= 30 (per-scan session cache)", gets)
	}
	if probes := probeCalls.Load(); probes != 1 {
		t.Errorf("SessionIdleProbe called %d times for 5 messages to 1 session, want 1", probes)
	}
}

func TestT1Codex1DispatchScansRelocatedGraphAndRigSessions(t *testing.T) {
	t.Run("relocated_graph_store_overdue_step_scanned", func(t *testing.T) {
		configureIsolatedRuntimeEnv(t)
		t.Setenv("GC_BEADS", "file")
		t.Setenv("GC_SESSION", "fake")

		cityDir := t.TempDir()
		graphDir := filepath.Join(t.TempDir(), "graph-binding")
		if err := ensureScopedFileStoreLayout(cityDir); err != nil {
			t.Fatal(err)
		}
		if err := ensurePersistedScopeLocalFileStore(cityDir); err != nil {
			t.Fatal(err)
		}
		cityTOML := fmt.Sprintf(`%s
[workspace]
prefix = "ct"

[beads]
provider = "file"

[dispatch]
confirm = "on"
claim_bound = "1m"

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

[[agent]]
name = "worker-a"
max_active_sessions = 1
`, builtinImportsTOML("core"), config.StorageProviderSQLiteBeads, graphDir)
		if err := os.WriteFile(filepath.Join(cityDir, "city.toml"), []byte(cityTOML), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cityDir, ".gc", "site.toml"), []byte("workspace_name = \"split-disp\"\nworkspace_prefix = \"ct\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		writeBuiltinImportsLock(t, cityDir, "core")

		t.Chdir(cityDir)
		t.Setenv("GC_CITY", cityDir)
		t.Setenv("GC_CITY_PATH", cityDir)
		resetCLIStorageRoutes(t)
		origCityFlag := cityFlag
		cityFlag = cityDir
		t.Cleanup(func() { cityFlag = origCityFlag })

		stubInfraControllerPing(t, 0)
		cfgLoaded, err := loadCityConfigWithoutBuiltinPackRefresh(cityDir, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		var migLog bytes.Buffer
		if rep := migrateInfraClasses(t, cityDir, cfgLoaded, &migLog); rep.Outcome != infraMigrationConverged {
			t.Fatalf("migrateInfraClasses outcome=%s log=%s", rep.Outcome, migLog.String())
		}

		cityStore, err := openCityStoreAt(cityDir)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = closeBeadStoreHandle(cityStore) }()

		// Put an overdue routed step ONLY in the relocated graph binding.
		graphStore, relocated := graphClassBinding(cliStorageRoutes(cityDir))
		if !relocated || graphStore == nil {
			t.Fatalf("expected relocated graph binding")
		}
		step, err := graphStore.Create(beads.Bead{
			Title: "relocated step",
			Type:  "task",
			Metadata: map[string]string{
				beadmeta.RoutedToMetadataKey:   "worker-a",
				beadmeta.DispatchAtMetadataKey: time.Now().UTC().Add(-5 * time.Minute).Format(time.RFC3339),
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		var tickOut, tickErr bytes.Buffer
		if code := cmdDispatchTick(&tickOut, &tickErr); code != 0 {
			t.Fatalf("cmdDispatchTick exit = %d, stderr=%q", code, tickErr.String())
		}
		health, exists, err := readDispatchHealth(cityDir)
		if err != nil || !exists {
			t.Fatalf("readDispatchHealth: exists=%v err=%v", exists, err)
		}
		if health.OverdueCount != 1 || len(health.Items) != 1 || health.Items[0].ID != step.ID {
			t.Fatalf("relocated graph step omitted from health: OverdueCount=%d items=%+v (want %s)", health.OverdueCount, health.Items, step.ID)
		}
	})

	t.Run("rig_resident_session_holder_recognized", func(t *testing.T) {
		now := time.Date(2026, 12, 10, 4, 20, 0, 0, time.UTC)
		cityStore := beads.NewMemStore()
		rigStore := beads.NewMemStoreFrom(0, []beads.Bead{
			makeDispatchSessionBead("sess-rig", "rig/worker-a", "active", map[string]string{
				"current_claim_bead_id": "rig-1",
			}),
			{
				ID:        "rig-1",
				Title:     "rig claimed work",
				Type:      "task",
				Status:    "in_progress",
				Assignee:  "sess-rig",
				CreatedAt: now.Add(-10 * time.Minute),
				Metadata: map[string]string{
					beadmeta.RoutedToMetadataKey:   "rig/worker-a",
					beadmeta.SessionIDMetadataKey:  "sess-rig",
					beadmeta.DispatchAtMetadataKey: now.Add(-10 * time.Minute).Format(time.RFC3339),
				},
			},
		}, nil)
		health, explanations, err := buildDispatchHealth(dispatchScanOptions{
			Cfg:          &config.City{Dispatch: config.DispatchConfig{Confirm: config.DispatchConfirmOn}},
			Now:          now,
			CityStore:    cityStore,
			RigStores:    map[string]beads.Store{"rig": rigStore},
			SessionStore: cityStore,
		})
		if err != nil {
			t.Fatalf("buildDispatchHealth() error = %v", err)
		}
		if health.OverdueCount != 0 || len(explanations) != 0 {
			t.Fatalf("rig-resident holder reported gone: OverdueCount=%d explanations=%+v", health.OverdueCount, explanations)
		}
	})
}

func TestT1Codex2CollidingIDsAcrossIndependentStoresNotCollapsed(t *testing.T) {
	now := time.Date(2026, 12, 10, 4, 20, 0, 0, time.UTC)
	cityStore := beads.NewMemStoreFrom(0, []beads.Bead{
		{
			ID:        "gc-1",
			Title:     "city task",
			Type:      "task",
			Status:    "open",
			CreatedAt: now.Add(-10 * time.Minute),
			Metadata: map[string]string{
				beadmeta.RoutedToMetadataKey:   "city-worker",
				beadmeta.DispatchAtMetadataKey: now.Add(-10 * time.Minute).Format(time.RFC3339),
			},
		},
	}, nil)
	rigStore := beads.NewMemStoreFrom(0, []beads.Bead{
		{
			ID:        "gc-1",
			Title:     "rig task",
			Type:      "task",
			Status:    "open",
			CreatedAt: now.Add(-10 * time.Minute),
			Metadata: map[string]string{
				beadmeta.RoutedToMetadataKey:   "rig/worker-a",
				beadmeta.DispatchAtMetadataKey: now.Add(-10 * time.Minute).Format(time.RFC3339),
			},
		},
	}, nil)
	health, explanations, err := buildDispatchHealth(dispatchScanOptions{
		Cfg:          &config.City{Dispatch: config.DispatchConfig{Confirm: config.DispatchConfirmOn}},
		Now:          now,
		CityStore:    cityStore,
		RigStores:    map[string]beads.Store{"rig": rigStore},
		SessionStore: cityStore,
	})
	if err != nil {
		t.Fatalf("buildDispatchHealth() error = %v", err)
	}
	if health.OverdueCount != 2 || len(explanations) != 2 {
		t.Fatalf("colliding gc-1 across independent city and rig stores collapsed: OverdueCount=%d len(explanations)=%d (items=%+v)", health.OverdueCount, len(explanations), health.Items)
	}
	// Identical store handle passed twice must still deduplicate to 1.
	healthSame, _, err := buildDispatchHealth(dispatchScanOptions{
		Cfg:          &config.City{Dispatch: config.DispatchConfig{Confirm: config.DispatchConfirmOn}},
		Now:          now,
		CityStore:    cityStore,
		RigStores:    map[string]beads.Store{"same": cityStore},
		SessionStore: cityStore,
	})
	if err != nil {
		t.Fatalf("buildDispatchHealth(same handle) error = %v", err)
	}
	if healthSame.OverdueCount != 1 {
		t.Fatalf("duplicate store handle was not deduplicated: OverdueCount=%d, want 1", healthSame.OverdueCount)
	}
}

func TestT1Codex3NotifiedMailFromSendReplyEntersHealthCheck(t *testing.T) {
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
	cityTOML := builtinImportsTOML("core") + `
[workspace]
prefix = "ct"

[beads]
provider = "file"

[dispatch]
confirm = "on"
claim_bound = "1m"

[providers.codex]
base = "builtin:codex"

[[agent]]
name = "codex-worker"
provider = "codex"
max_active_sessions = 1
`
	if err := os.WriteFile(filepath.Join(cityDir, "city.toml"), []byte(cityTOML), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cityDir, ".gc", "site.toml"), []byte("workspace_name = \"mail-health\"\nworkspace_prefix = \"ct\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeBuiltinImportsLock(t, cityDir, "core")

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

	_, err = store.Create(beads.Bead{
		Title:  "codex-worker",
		Type:   "session",
		Labels: []string{"gc:session"},
		Metadata: map[string]string{
			"template":           "codex-worker",
			"alias":              "codex-worker",
			"agent_name":         "codex-worker",
			"state":              "active",
			"provider_family":    "codex",
			"session_name":       "codex-sess",
			"continuation_epoch": "1",
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	var sendOut, sendErr bytes.Buffer
	code := cmdMailSend(
		[]string{"codex-worker", "urgent ping"},
		true,
		false,
		"human",
		"",
		"",
		"",
		&sendOut,
		&sendErr,
	)
	if code != 0 {
		t.Fatalf("cmdMailSend(--notify) exit = %d, stdout=%q stderr=%q", code, sendOut.String(), sendErr.String())
	}

	// Also verify peer-notified mail via `gc mail notify --peer` enters the
	// dispatch health check when confirm = "on".
	peerMsg, err := store.Create(beads.Bead{
		Title:       "peer ping",
		Description: "body",
		Type:        "message",
		From:        "peer-city/sender",
		Assignee:    "codex-worker",
		Labels:      []string{"mail"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var notifyOut, notifyErr bytes.Buffer
	if nCode := cmdMailNotify(peerMsg.ID, "peer-city", false, &notifyOut, &notifyErr); nCode != 0 {
		t.Fatalf("cmdMailNotify(--peer) exit = %d, stdout=%q stderr=%q", nCode, notifyOut.String(), notifyErr.String())
	}

	cfg, err := loadCityConfigWithoutBuiltinPackRefresh(cityDir, &sendErr)
	if err != nil {
		t.Fatal(err)
	}
	health, _, err := buildDispatchHealth(dispatchScanOptions{
		CityPath:     cityDir,
		Cfg:          cfg,
		Now:          time.Now().UTC().Add(5 * time.Minute),
		CityStore:    store,
		SessionStore: store,
		MailStore:    store,
	})
	if err != nil {
		t.Fatalf("buildDispatchHealth() error = %v", err)
	}
	if health.OverdueCount != 2 || len(health.Items) != 2 {
		t.Fatalf("notified mail (send --notify + mail notify --peer) missing from health check: OverdueCount=%d items=%+v (want 2 including peerMsg %s)", health.OverdueCount, health.Items, peerMsg.ID)
	}
}

func TestT1Codex4RigWorkListErrorDegradesAndStatusPrintsFreshnessOnScanError(t *testing.T) {
	now := time.Date(2026, 12, 10, 4, 20, 0, 0, time.UTC)

	t.Run("rig_list_error_degrades_into_skipped_scopes_preserving_city_overdue", func(t *testing.T) {
		cityStore := beads.NewMemStoreFrom(0, []beads.Bead{
			{
				ID:        "city-1",
				Title:     "city overdue",
				Type:      "task",
				Status:    "open",
				CreatedAt: now.Add(-10 * time.Minute),
				Metadata: map[string]string{
					beadmeta.RoutedToMetadataKey:   "city-worker",
					beadmeta.DispatchAtMetadataKey: now.Add(-10 * time.Minute).Format(time.RFC3339),
				},
			},
		}, nil)
		badRig := &t1FailOpenListStore{
			Store:      beads.NewMemStore(),
			failStatus: "open",
			err:        errors.New("disk I/O error"),
		}
		health, explanations, err := buildDispatchHealth(dispatchScanOptions{
			Cfg:          &config.City{Dispatch: config.DispatchConfig{Confirm: config.DispatchConfirmOn}},
			Now:          now,
			CityStore:    cityStore,
			RigStores:    map[string]beads.Store{"badrig": badRig},
			SessionStore: cityStore,
		})
		if err != nil {
			t.Fatalf("rig open-list error aborted whole scan: %v", err)
		}
		if health.OverdueCount != 1 || len(explanations) != 1 {
			t.Fatalf("healthy city overdue item lost: OverdueCount=%d len(explanations)=%d", health.OverdueCount, len(explanations))
		}
		if !strings.Contains(strings.Join(health.SkippedScopes, ","), "rig badrig") {
			t.Fatalf("SkippedScopes = %v, want 'rig badrig'", health.SkippedScopes)
		}
	})

	t.Run("status_prints_freshness_line_even_when_scan_errors", func(t *testing.T) {
		cityDir := t.TempDir()
		if err := writeDispatchHealth(cityDir, dispatchHealth{
			State:        dispatchHealthStateOK,
			CheckedAt:    now.Add(-10 * time.Second).Format(time.RFC3339),
			BoundSeconds: 180,
		}); err != nil {
			t.Fatal(err)
		}
		badMail := &t1FailOpenListStore{
			Store: beads.NewMemStore(),
			err:   errors.New("mail backend down"),
		}
		var out, errBuf bytes.Buffer
		code := runDispatchStatus(dispatchScanOptions{
			CityPath:     cityDir,
			Cfg:          &config.City{Dispatch: config.DispatchConfig{Confirm: config.DispatchConfirmOn}},
			Now:          now,
			CityStore:    beads.NewMemStore(),
			SessionStore: beads.NewMemStore(),
			MailStore:    badMail,
		}, &out, &errBuf)
		if code == 0 {
			t.Fatalf("expected non-zero exit on scan error")
		}
		if !strings.Contains(out.String(), "dispatch check ok") {
			t.Fatalf("runDispatchStatus withheld freshness line on scan error; stdout=%q stderr=%q", out.String(), errBuf.String())
		}
	})
}

func TestT1Codex8LegacyWorkflowRootRunTargetScannedAndExplained(t *testing.T) {
	now := time.Date(2026, 12, 10, 4, 20, 0, 0, time.UTC)
	store := beads.NewMemStoreFrom(0, []beads.Bead{
		{
			ID:        "wf-root-1",
			Title:     "unexpanded workflow root",
			Type:      "task",
			Status:    "open",
			CreatedAt: now.Add(-10 * time.Minute),
			Metadata: map[string]string{
				beadmeta.KindMetadataKey:       beadmeta.KindWorkflow,
				beadmeta.RunTargetMetadataKey:  "rig/worker-a",
				beadmeta.DispatchAtMetadataKey: now.Add(-10 * time.Minute).Format(time.RFC3339),
			},
		},
	}, nil)
	health, explanations, err := buildDispatchHealth(dispatchScanOptions{
		Cfg:          &config.City{Dispatch: config.DispatchConfig{Confirm: config.DispatchConfirmOn}},
		Now:          now,
		CityStore:    store,
		SessionStore: store,
	})
	if err != nil {
		t.Fatalf("buildDispatchHealth() error = %v", err)
	}
	if health.OverdueCount != 1 || len(explanations) != 1 || explanations[0].Target != "rig/worker-a" {
		t.Fatalf("legacy workflow root with gc.run_target omitted: OverdueCount=%d explanations=%+v", health.OverdueCount, explanations)
	}
}

func TestT1Codex14SubSecondClaimBoundComparedWithoutTruncation(t *testing.T) {
	now := time.Date(2026, 12, 10, 4, 20, 1, 0, time.UTC)
	cfg := &config.City{
		Dispatch: config.DispatchConfig{
			Confirm:    config.DispatchConfirmOn,
			ClaimBound: "500ms",
		},
	}
	store := beads.NewMemStoreFrom(0, []beads.Bead{
		{
			ID:        "t-fresh",
			Title:     "100ms old",
			Type:      "task",
			Status:    "open",
			CreatedAt: now.Add(-100 * time.Millisecond),
			Metadata: map[string]string{
				beadmeta.RoutedToMetadataKey:   "rig/worker-a",
				beadmeta.DispatchAtMetadataKey: now.Add(-100 * time.Millisecond).Format(time.RFC3339Nano),
			},
		},
		{
			ID:        "t-overdue",
			Title:     "750ms old",
			Type:      "task",
			Status:    "open",
			CreatedAt: now.Add(-750 * time.Millisecond),
			Metadata: map[string]string{
				beadmeta.RoutedToMetadataKey:   "rig/worker-a",
				beadmeta.DispatchAtMetadataKey: now.Add(-750 * time.Millisecond).Format(time.RFC3339Nano),
			},
		},
		{
			ID:        "m-fresh",
			Title:     "100ms mail",
			Type:      "message",
			Status:    "open",
			Assignee:  "rig/worker-a",
			CreatedAt: now.Add(-100 * time.Millisecond),
			Metadata: map[string]string{
				"mail.notify":  "true",
				"mail.sent_at": now.Add(-100 * time.Millisecond).Format(time.RFC3339Nano),
			},
		},
		{
			ID:        "m-overdue",
			Title:     "750ms mail",
			Type:      "message",
			Status:    "open",
			Assignee:  "rig/worker-a",
			CreatedAt: now.Add(-750 * time.Millisecond),
			Metadata: map[string]string{
				"mail.notify":  "true",
				"mail.sent_at": now.Add(-750 * time.Millisecond).Format(time.RFC3339Nano),
			},
		},
	}, nil)

	health, _, err := buildDispatchHealth(dispatchScanOptions{
		Cfg:          cfg,
		Now:          now,
		CityStore:    store,
		SessionStore: store,
		MailStore:    store,
	})
	if err != nil {
		t.Fatalf("buildDispatchHealth() error = %v", err)
	}
	if health.OverdueCount != 2 {
		t.Fatalf("500ms claim_bound: OverdueCount = %d (items=%+v), want 2 (only 750ms ticket and 750ms mail)", health.OverdueCount, health.Items)
	}
	gotIDs := make(map[string]bool)
	for _, it := range health.Items {
		gotIDs[it.ID] = true
	}
	if !gotIDs["t-overdue"] || !gotIDs["m-overdue"] || gotIDs["t-fresh"] || gotIDs["m-fresh"] {
		t.Fatalf("unexpected overdue IDs under 500ms bound: %+v", health.Items)
	}
}

func TestT1Codex15UnreadableHealthFileReportsUnreadableNotMissing(t *testing.T) {
	cityDir := t.TempDir()
	healthPath := dispatchHealthPath(cityDir)
	if err := os.MkdirAll(healthPath, 0o755); err != nil {
		t.Fatal(err)
	}
	line := dispatchHealthStatusLine(cityDir, time.Now().UTC(), nil)
	if strings.Contains(line, "health file missing") || !strings.Contains(line, "health file unreadable") {
		t.Fatalf("dispatchHealthStatusLine on directory = %q, want 'health file unreadable' (not missing)", line)
	}
}
