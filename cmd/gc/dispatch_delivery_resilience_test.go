package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/rollout/gate"
	gcruntime "github.com/gastownhall/gascity/internal/runtime"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
)

type failingGetMemStore struct {
	*beads.MemStore
	err error
}

func (s *failingGetMemStore) Get(string) (beads.Bead, error) { return beads.Bead{}, s.err }

// TestDispatchTickPublishesHealthBeforeMailRecoveryErrors verifies that a
// per-message mail recovery error (either missing return address or a rig-store
// lookup outage) never suppresses writing the health file or emitting
// dispatch.overdue transitions for unrelated items.
func TestDispatchTickPublishesHealthBeforeMailRecoveryErrors(t *testing.T) {
	t.Run("undeliverable_human_mail_with_park_alert_unset", func(t *testing.T) {
		baseTime := time.Date(2026, 12, 10, 4, 0, 0, 0, time.UTC)
		cityDir := t.TempDir()
		cfg := &config.City{
			Workspace: config.Workspace{Name: "tick-health-city"},
			Dispatch:  config.DispatchConfig{Confirm: config.DispatchConfirmOn},
			Agents: []config.Agent{
				{Name: "worker", Provider: "claude"},
				{Name: "other"},
			},
		}
		store := beads.NewMemStoreFrom(0, []beads.Bead{
			{
				ID:        "t-routed",
				Title:     "unrelated routed ticket",
				Type:      "task",
				Status:    "open",
				CreatedAt: baseTime,
				Metadata: map[string]string{
					beadmeta.RoutedToMetadataKey:   "other",
					beadmeta.DispatchAtMetadataKey: baseTime.Format(time.RFC3339),
				},
			},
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
					"provider":     "claude",
				},
			},
			{
				ID:        "m-human",
				Title:     "note from human",
				Type:      "message",
				Status:    "open",
				From:      "human",
				Assignee:  "worker",
				CreatedAt: baseTime,
				Metadata: map[string]string{
					"mail.notify":         "true",
					"mail.reader_session": "sess-dead",
					"mail.sent_at":        baseTime.Format(time.RFC3339),
				},
			},
		}, nil)
		rec := events.NewFake()
		opts := dispatchScanOptions{
			CityPath:     cityDir,
			Cfg:          cfg,
			CityStore:    store,
			SessionStore: store,
			MailStore:    store,
			Events:       rec,
		}
		var stdout, stderr bytes.Buffer
		for _, at := range []time.Duration{4 * time.Minute, 5 * time.Minute} {
			opts.Now = baseTime.Add(at)
			_ = runDispatchTick(opts, &stdout, &stderr)
		}

		health, ok, err := readDispatchHealth(cityDir)
		if err != nil || !ok {
			t.Fatalf("health file not written when mail recovery errored (ok=%v err=%v stderr=%q)", ok, err, stderr.String())
		}
		foundOverdue := false
		for _, item := range health.Items {
			if item.ID == "t-routed" && item.State == string(dispatchItemStateOverdue) {
				foundOverdue = true
			}
		}
		if !foundOverdue {
			t.Fatalf("health file missing overdue t-routed: items=%+v", health.Items)
		}
		overdueEvents := 0
		for _, ev := range rec.Events {
			if ev.Type == events.DispatchOverdue && ev.Subject == "t-routed" {
				overdueEvents++
			}
		}
		if overdueEvents != 1 {
			t.Fatalf("dispatch.overdue events for t-routed = %d, want 1", overdueEvents)
		}
	})

	t.Run("park_alert_set_with_rig_store_read_fault", func(t *testing.T) {
		baseTime := time.Date(2026, 12, 10, 4, 0, 0, 0, time.UTC)
		cityDir := t.TempDir()
		cfg := &config.City{
			Workspace: config.Workspace{Name: "tick-health-rig-fault"},
			Dispatch:  config.DispatchConfig{Confirm: config.DispatchConfirmOn},
			Session:   config.SessionConfig{ParkAlertTo: "coordinator"},
			Rigs:      []config.Rig{{Name: "rig", Prefix: "rg", Path: filepath.Join(cityDir, "rig")}},
			Agents: []config.Agent{
				{Name: "coordinator", Provider: "claude"},
				{Name: "worker-a", Dir: "rig", Provider: "claude"},
				{Name: "other"},
			},
		}
		store := beads.NewMemStoreFrom(0, []beads.Bead{
			{
				ID:        "t-routed",
				Title:     "unrelated routed ticket",
				Type:      "task",
				Status:    "open",
				CreatedAt: baseTime,
				Metadata: map[string]string{
					beadmeta.RoutedToMetadataKey:   "other",
					beadmeta.DispatchAtMetadataKey: baseTime.Format(time.RFC3339),
				},
			},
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
			{
				ID:        "m-ruling",
				Title:     "note on rg-9",
				Type:      "message",
				Status:    "open",
				From:      "coordinator",
				Assignee:  "rig/worker-a",
				CreatedAt: baseTime,
				Metadata: map[string]string{
					"mail.notify":         "true",
					"mail.reader_session": "sess-dead",
					"mail.reader_ticket":  "rg-9",
					"mail.sent_at":        baseTime.Format(time.RFC3339),
				},
			},
		}, nil)
		rigStore := &failingGetMemStore{MemStore: beads.NewMemStore(), err: errors.New("rig store read outage")}
		rec := events.NewFake()
		opts := dispatchScanOptions{
			CityPath:     cityDir,
			Cfg:          cfg,
			CityStore:    store,
			SessionStore: store,
			MailStore:    store,
			RigStores:    map[string]beads.Store{"rig": rigStore},
			Events:       rec,
		}
		var stdout, stderr bytes.Buffer
		for _, at := range []time.Duration{4 * time.Minute, 5 * time.Minute} {
			opts.Now = baseTime.Add(at)
			_ = runDispatchTick(opts, &stdout, &stderr)
		}

		health, ok, err := readDispatchHealth(cityDir)
		if err != nil || !ok {
			t.Fatalf("health file not written under rig read outage (ok=%v err=%v stderr=%q)", ok, err, stderr.String())
		}
		foundOverdue := false
		for _, item := range health.Items {
			if item.ID == "t-routed" && item.State == string(dispatchItemStateOverdue) {
				foundOverdue = true
			}
		}
		if !foundOverdue {
			t.Fatalf("health file missing overdue t-routed under rig fault: items=%+v", health.Items)
		}
		overdueEvents := 0
		for _, ev := range rec.Events {
			if ev.Type == events.DispatchOverdue && ev.Subject == "t-routed" {
				overdueEvents++
			}
		}
		if overdueEvents != 1 {
			t.Fatalf("dispatch.overdue events for t-routed = %d, want 1", overdueEvents)
		}
	})
}

// TestDispatchMailTickRetriesNotSubmittedReminder verifies that a reminder
// paste returning ErrNudgeNotSubmitted (left in input line) releases the paste
// slot and stays retryable on the next tick in the same incarnation.
func TestDispatchMailTickRetriesNotSubmittedReminder(t *testing.T) {
	baseTime := time.Date(2026, 12, 10, 4, 0, 0, 0, time.UTC)
	cfg := &config.City{
		Workspace: config.Workspace{Name: "paste-retry-city"},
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
			ID:        "m-remind",
			Title:     "follow-up note",
			Type:      "message",
			Status:    "open",
			From:      "coordinator",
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
		CityPath:         t.TempDir(),
		CityStore:        store,
		SessionStore:     store,
		MailStore:        store,
		Now:              baseTime.Add(150 * time.Second),
		SessionIdleProbe: func(sessionpkg.Info) (bool, bool) { return true, true },
		MailPasteFunc: func(sessionpkg.Info, string) error {
			calls++
			if calls == 1 {
				return fmt.Errorf("%w: session %q", gcruntime.ErrNudgeNotSubmitted, "worker")
			}
			return nil
		},
	}
	var errBuf bytes.Buffer
	_ = runDispatchMailTick(opts, &errBuf)
	opts.Now = baseTime.Add(165 * time.Second)
	_ = runDispatchMailTick(opts, &errBuf)

	if calls != 2 {
		t.Fatalf("paste calls after ErrNudgeNotSubmitted = %d, want 2 (reminder must stay retryable in same incarnation)", calls)
	}
}

// TestCommentNoticeSkipsPreClaimAndHolderCommentsWithPerAuthorSender verifies
// that pre-claim comments and the holder's own comments are never mailed as
// notices, that each external post-claim comment produces one notice attributed
// to its own author, and that fake-bd call counts stay bounded.
func TestCommentNoticeSkipsPreClaimAndHolderCommentsWithPerAuthorSender(t *testing.T) {
	t.Run("pre_claim_and_holder_comments_skipped_single_external_notice", func(t *testing.T) {
		ticket := makeFakeWorkRecord("t-1", "in_progress", "worker", "sess-worker")
		ticket.Metadata[beadmeta.ClaimedAtMetadataKey] = "2026-12-10T03:30:00Z"

		env := setupCommentNoticeCity(t, true, testFakeBdState{
			Beads: map[string]testFakeBdRecord{
				"sess-worker":   makeFakeSessionRecord("sess-worker", "worker", "worker", "active", "t-1"),
				"sess-reviewer": makeFakeSessionRecord("sess-reviewer", "reviewer", "reviewer", "active", ""),
				"t-1":           ticket,
			},
			Comments: map[string][]testFakeComment{
				"t-1": {
					{ID: "c-pre-1", IssueID: "t-1", Author: "coordinator", Text: "PRE-CLAIM setup one", CreatedAt: "2026-12-10T03:10:00Z"},
					{ID: "c-pre-2", IssueID: "t-1", Author: "reviewer", Text: "PRE-CLAIM setup two", CreatedAt: "2026-12-10T03:20:00Z"},
				},
			},
		})

		// Holder posts two progress comments after claiming.
		t.Setenv("GC_SESSION_ID", "sess-worker")
		t.Setenv("BEADS_ACTOR", "worker")
		var stdout, stderr bytes.Buffer
		for _, text := range []string{"HOLDER-OWN progress one", "HOLDER-OWN progress two"} {
			if code := doBd([]string{"comments", "add", "t-1", text}, &stdout, &stderr); code != 0 {
				t.Fatalf("holder comment add exit=%d stderr=%q", code, stderr.String())
			}
		}
		if msgs := env.messageBeads(t); len(msgs) != 0 {
			t.Fatalf("holder comments sent %d notice(s), want 0", len(msgs))
		}

		// Reviewer posts one post-claim comment.
		t.Setenv("GC_SESSION_ID", "sess-reviewer")
		t.Setenv("BEADS_ACTOR", "reviewer")
		stdout.Reset()
		stderr.Reset()
		if code := doBd([]string{"comments", "add", "t-1", "REVIEWER post-claim question"}, &stdout, &stderr); code != 0 {
			t.Fatalf("reviewer comment add exit=%d stderr=%q", code, stderr.String())
		}

		msgs := env.messageBeads(t)
		if len(msgs) != 1 {
			t.Fatalf("got %d notices, want exactly 1 (pre-claim and holder comments must not be mailed)", len(msgs))
		}
		m := msgs[0]
		if strings.Contains(m.Title+m.Description, "PRE-CLAIM") || strings.Contains(m.Title+m.Description, "HOLDER-OWN") {
			t.Fatalf("notice carried pre-claim or holder comment text: title=%q body=%q", m.Title, m.Description)
		}
		if !strings.Contains(m.Title+m.Description, "REVIEWER post-claim question") {
			t.Fatalf("notice missing reviewer comment: title=%q body=%q", m.Title, m.Description)
		}
		if m.From != "reviewer" || m.Metadata[mailSenderSessionMetadataKey] != "sess-reviewer" {
			t.Fatalf("notice sender = (%q, session=%q), want (reviewer, sess-reviewer)", m.From, m.Metadata[mailSenderSessionMetadataKey])
		}
	})

	t.Run("multi_author_backlog_attributes_each_comment_to_its_own_author", func(t *testing.T) {
		ticket := makeFakeWorkRecord("t-1", "in_progress", "worker", "sess-worker")
		ticket.Metadata[beadmeta.ClaimedAtMetadataKey] = "2026-12-10T03:30:00Z"

		env := setupCommentNoticeCity(t, true, testFakeBdState{
			Beads: map[string]testFakeBdRecord{
				"sess-worker":      makeFakeSessionRecord("sess-worker", "worker", "worker", "active", "t-1"),
				"sess-coordinator": makeFakeSessionRecord("sess-coordinator", "coordinator", "coordinator", "active", ""),
				"sess-reviewer":    makeFakeSessionRecord("sess-reviewer", "reviewer", "reviewer", "active", ""),
				"t-1":              ticket,
			},
			Comments: map[string][]testFakeComment{
				"t-1": {
					{ID: "c-1", IssueID: "t-1", Author: "coordinator", Text: "coordinator note", CreatedAt: "2026-12-10T03:35:00Z"},
				},
			},
		})

		t.Setenv("GC_SESSION_ID", "sess-reviewer")
		t.Setenv("BEADS_ACTOR", "reviewer")
		var stdout, stderr bytes.Buffer
		if code := doBd([]string{"comments", "add", "t-1", "reviewer note"}, &stdout, &stderr); code != 0 {
			t.Fatalf("reviewer comment add exit=%d stderr=%q", code, stderr.String())
		}

		msgs := env.messageBeads(t)
		if len(msgs) != 2 {
			t.Fatalf("got %d notices for 2 external authors, want 2", len(msgs))
		}
		var coordMsg, revMsg *testFakeBdRecord
		for i := range msgs {
			if strings.Contains(msgs[i].Title+msgs[i].Description, "coordinator note") {
				coordMsg = &msgs[i]
			}
			if strings.Contains(msgs[i].Title+msgs[i].Description, "reviewer note") {
				revMsg = &msgs[i]
			}
		}
		if coordMsg == nil || revMsg == nil {
			t.Fatalf("missing expected per-author notices: %+v", msgs)
		}
		if coordMsg.From != "coordinator" || coordMsg.Metadata[mailSenderSessionMetadataKey] != "sess-coordinator" {
			t.Fatalf("earlier comment attributed to (%q, session=%q), want (coordinator, sess-coordinator)",
				coordMsg.From, coordMsg.Metadata[mailSenderSessionMetadataKey])
		}
		if revMsg.From != "reviewer" || revMsg.Metadata[mailSenderSessionMetadataKey] != "sess-reviewer" {
			t.Fatalf("latest comment attributed to (%q, session=%q), want (reviewer, sess-reviewer)",
				revMsg.From, revMsg.Metadata[mailSenderSessionMetadataKey])
		}
	})

	t.Run("bd_call_count_does_not_double_after_pre_claim_and_holder_comments", func(t *testing.T) {
		ticket := makeFakeWorkRecord("t-1", "in_progress", "worker", "sess-worker")
		ticket.Metadata[beadmeta.ClaimedAtMetadataKey] = "2026-12-10T03:30:00Z"

		env := setupCommentNoticeCity(t, true, testFakeBdState{
			Beads: map[string]testFakeBdRecord{
				"sess-worker":   makeFakeSessionRecord("sess-worker", "worker", "worker", "active", "t-1"),
				"sess-reviewer": makeFakeSessionRecord("sess-reviewer", "reviewer", "reviewer", "active", ""),
				"t-1":           ticket,
			},
			Comments: map[string][]testFakeComment{
				"t-1": {
					{ID: "c-pre", IssueID: "t-1", Author: "reviewer", Text: "pre-claim note", CreatedAt: "2026-12-10T03:10:00Z"},
				},
			},
		})
		logPath := installDBSelectorFakeBd(t, env)

		t.Setenv("GC_SESSION_ID", "sess-worker")
		t.Setenv("BEADS_ACTOR", "worker")
		var stdout, stderr bytes.Buffer
		if code := doBd([]string{"comments", "add", "t-1", "holder progress note"}, &stdout, &stderr); code != 0 {
			t.Fatalf("holder comment add exit=%d stderr=%q", code, stderr.String())
		}
		// Reset call log before the non-holder comment to measure its bd call count.
		if err := os.WriteFile(logPath, nil, 0o600); err != nil {
			t.Fatal(err)
		}

		t.Setenv("GC_SESSION_ID", "sess-reviewer")
		t.Setenv("BEADS_ACTOR", "reviewer")
		stdout.Reset()
		stderr.Reset()
		if code := doBd([]string{"comments", "add", "t-1", "reviewer follow-up"}, &stdout, &stderr); code != 0 {
			t.Fatalf("reviewer comment add exit=%d stderr=%q", code, stderr.String())
		}

		raw, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatal(err)
		}
		lines := 0
		for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
			if strings.TrimSpace(line) != "" {
				lines++
			}
		}
		const maxBaseBdCalls = 44
		if lines > maxBaseBdCalls {
			t.Fatalf("non-holder comment after pre-claim + holder comments ran %d bd calls, want <= %d", lines, maxBaseBdCalls)
		}
	})
}

type unsupportedCASMemStore struct {
	*beads.MemStore
}

func (s *unsupportedCASMemStore) UpdateIfMatch(string, int64, beads.UpdateOpts) error {
	return beads.ErrConditionalWriteUnsupported
}

// TestSlingWakeAndMailConditionalWritePolicy verifies that a sling to an asleep
// lane records wake_request=explicit when the store does not support conditional
// writes (and policy allows fallback), and that mail metadata CAS writes fail
// closed when require mode is stamped on an incapable store.
func TestSlingWakeAndMailConditionalWritePolicy(t *testing.T) {
	t.Run("sling_to_asleep_lane_on_unsupported_cas_store_records_wake", func(t *testing.T) {
		stubSlingPoke(t, func(string) error { return nil })
		cfg := &config.City{
			Workspace: config.Workspace{Name: "wake-fallback-city"},
			Dispatch:  config.DispatchConfig{Confirm: config.DispatchConfirmOn, ClaimBound: "60ms"},
			Agents:    []config.Agent{{Name: "worker-a", Dir: "rig", MaxActiveSessions: intPtr(1)}},
		}
		mem := beads.NewMemStoreFrom(0, []beads.Bead{
			{ID: "t-wake", Title: "wake test", Type: "task", Status: "open"},
			makeDispatchSessionBead("sess-asleep", "rig/worker-a", "asleep", map[string]string{
				"alias": "rig/worker-a",
			}),
		}, nil)
		unsupported := &unsupportedCASMemStore{MemStore: mem}
		deps, stdout, stderr := makeSlingConfirmDeps(t, cfg, unsupported)
		_ = doSlingBatchWithJSON(testOpts(cfg.Agents[0], "t-wake"), deps, unsupported, false, stdout, stdout, stderr)

		got, err := mem.Get("sess-asleep")
		if err != nil {
			t.Fatalf("Get(sess-asleep): %v", err)
		}
		if wr := got.Metadata["wake_request"]; wr != string(sessionpkg.WakeCauseExplicit) {
			t.Fatalf("asleep session wake_request = %q, want %q (stderr=%q stdout=%q)",
				wr, sessionpkg.WakeCauseExplicit, stderr.String(), stdout.String())
		}
	})

	t.Run("mail_metadata_cas_fails_closed_under_require_mode_on_incapable_store", func(t *testing.T) {
		bd := beads.NewBdStore(t.TempDir(), func(_, _ string, args ...string) ([]byte, error) {
			if len(args) >= 2 && args[1] == "--help" {
				return []byte("usage: bd " + args[0] + " [--json]\n"), nil
			}
			if len(args) > 0 && args[0] == "show" {
				return []byte(`[{"id":"m-1","title":"hi","type":"message","status":"open","metadata":{"mail.notify":"true"}}]`), nil
			}
			return []byte(`{}`), nil
		})
		opened, err := beads.OpenStoreAtForCity(context.Background(), beads.StoreOpenOptions{
			ScopeRoot:         t.TempDir(),
			CityPath:          t.TempDir(),
			Provider:          "bd",
			ConditionalWrites: gate.Require,
			OpenBdStore:       func() (beads.Store, error) { return bd, nil },
		})
		if err != nil {
			t.Fatalf("OpenStore(require): %v", err)
		}
		_, err = updateMailMetadataCAS(opened.Store, "m-1", func(beads.Bead) (map[string]string, bool, error) {
			return map[string]string{mailAckKindMetadataKey: mailAckKindRead}, true, nil
		})
		if !beads.IsConditionalWritesRequired(err) {
			t.Fatalf("updateMailMetadataCAS(require incapable) err = %v, want ConditionalWritesRequiredError", err)
		}
	})
}

// TestStoreLocalIDsScopedAcrossMultipleStores verifies that store-local bead
// IDs colliding across two stores do not collide in comment recovery keys,
// skipped-scope health preservation, overdue transitions, or group load counts.
func TestStoreLocalIDsScopedAcrossMultipleStores(t *testing.T) {
	t.Run("comment_recovery_key_differs_across_rig_stores", func(t *testing.T) {
		t.Setenv("GC_BEADS", "file")
		t.Setenv("GC_MAIL", "")
		t.Setenv("GC_SESSION", "fake")
		t.Setenv("GC_NO_API", "1")
		cityDir := t.TempDir()
		rig1Dir := filepath.Join(cityDir, "rig1")
		rig2Dir := filepath.Join(cityDir, "rig2")
		for _, d := range []string{rig1Dir, rig2Dir} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := ensureScopedFileStoreLayout(cityDir); err != nil {
			t.Fatal(err)
		}
		for _, d := range []string{cityDir, rig1Dir, rig2Dir} {
			if err := ensurePersistedScopeLocalFileStore(d); err != nil {
				t.Fatal(err)
			}
		}
		cfg := &config.City{
			Workspace: config.Workspace{Name: "multi-store-city"},
			Dispatch:  config.DispatchConfig{Confirm: config.DispatchConfirmOn},
			Rigs: []config.Rig{
				{Name: "rig1", Prefix: "t", Path: rig1Dir},
				{Name: "rig2", Prefix: "t", Path: rig2Dir},
			},
			Agents: []config.Agent{
				{Name: "worker", Dir: "rig1"},
				{Name: "worker", Dir: "rig2"},
				{Name: "reviewer"},
			},
		}
		cityStore, err := openStoreAtForCityWithConfig(cityDir, cityDir, cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = closeBeadStoreHandle(cityStore) }()
		rig1Store, err := openStoreAtForCityWithConfig(rig1Dir, cityDir, cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = closeBeadStoreHandle(rig1Store) }()
		rig2Store, err := openStoreAtForCityWithConfig(rig2Dir, cityDir, cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = closeBeadStoreHandle(rig2Store) }()

		sess1 := createTestSessionBead(t, cityStore, "rig1/worker", "rig1/worker", "active", "1", "t-1")
		sess2 := createTestSessionBead(t, cityStore, "rig2/worker", "rig2/worker", "active", "1", "t-1")
		sessRev := createTestSessionBead(t, cityStore, "reviewer", "reviewer", "active", "1", "")
		t1, err := rig1Store.Create(beads.Bead{Title: "rig1 ticket", Type: "task", Assignee: "rig1/worker"})
		if err != nil {
			t.Fatal(err)
		}
		t2, err := rig2Store.Create(beads.Bead{Title: "rig2 ticket", Type: "task", Assignee: "rig2/worker"})
		if err != nil {
			t.Fatal(err)
		}
		if t1.ID != t2.ID {
			t.Fatalf("expected matching store-local IDs across rig stores, got %q and %q", t1.ID, t2.ID)
		}
		origFactory := commentNoticeNudgeFactory
		commentNoticeNudgeFactory = func(string) nudgeFunc { return func(string, string) error { return nil } }
		t.Cleanup(func() { commentNoticeNudgeFactory = origFactory })

		h1, err := sessionFrontDoor(cityStore).Get(sess1.ID)
		if err != nil {
			t.Fatal(err)
		}
		h2, err := sessionFrontDoor(cityStore).Get(sess2.ID)
		if err != nil {
			t.Fatal(err)
		}
		var stderr bytes.Buffer
		deliverCommentNotice(cityDir, cfg, rig1Store, cityStore, cityStore, t1, h1,
			[]bdCommentRecord{{ID: "c-1", Author: "reviewer", Text: "rig1 note"}},
			sessRev.ID, "reviewer", "rig1 note", nil, &stderr)
		deliverCommentNotice(cityDir, cfg, rig2Store, cityStore, cityStore, t2, h2,
			[]bdCommentRecord{{ID: "c-1", Author: "reviewer", Text: "rig2 note"}},
			sessRev.ID, "reviewer", "rig2 note", nil, &stderr)

		msgs, err := cityStore.List(beads.ListQuery{Type: "message", IncludeClosed: true})
		if err != nil {
			t.Fatal(err)
		}
		if len(msgs) != 2 {
			t.Fatalf("got %d comment notices across two rig stores sharing ticket ID %q and comment ID c-1, want 2 (second notice was dedup-suppressed by unscoped recovery key)", len(msgs), t1.ID)
		}
	})

	t.Run("health_preservation_and_overdue_transitions_scoped_by_store", func(t *testing.T) {
		cfg := &config.City{
			Dispatch: config.DispatchConfig{Confirm: config.DispatchConfirmOn},
			Rigs: []config.Rig{
				{Name: "rig1", Prefix: "t"},
				{Name: "rig2", Prefix: "t"},
			},
		}
		prev := dispatchHealth{
			State:        dispatchHealthStateOverdue,
			OverdueCount: 2,
			Items: []dispatchHealthItem{
				{Kind: "ticket", ID: "t-1", Scope: "rig:rig1", State: string(dispatchItemStateOverdue), Reason: "unclaimed"},
				{Kind: "ticket", ID: "t-1", Scope: "rig:rig2", State: string(dispatchItemStateOverdue), Reason: "unclaimed"},
			},
		}
		// rig:rig2 is skipped on this tick; rig:rig1 is still present.
		curr := dispatchHealth{
			State:         dispatchHealthStateOverdue,
			OverdueCount:  1,
			SkippedScopes: []string{"rig:rig2"},
			Items: []dispatchHealthItem{
				{Kind: "ticket", ID: "t-1", Scope: "rig:rig1", State: string(dispatchItemStateOverdue), Reason: "unclaimed"},
			},
		}
		merged := preserveSkippedScopeOverdueItems(cfg, prev, true, curr)
		if merged.OverdueCount != 2 || len(merged.Items) != 2 {
			t.Fatalf("preserveSkippedScopeOverdueItems dropped rig:rig2 t-1 due to bare ID collision with rig:rig1 t-1: items=%+v", merged.Items)
		}

		// Overdue transitions: rig:rig2 t-1 becomes overdue while rig:rig1 t-1 was already overdue.
		rec := events.NewFake()
		prevOne := dispatchHealth{
			State:        dispatchHealthStateOverdue,
			OverdueCount: 1,
			Items: []dispatchHealthItem{
				{Kind: "ticket", ID: "t-1", Scope: "rig:rig1", State: string(dispatchItemStateOverdue), Reason: "unclaimed"},
			},
		}
		currBoth := dispatchHealth{
			State:        dispatchHealthStateOverdue,
			OverdueCount: 2,
			Items: []dispatchHealthItem{
				{Kind: "ticket", ID: "t-1", Scope: "rig:rig1", State: string(dispatchItemStateOverdue), Reason: "unclaimed"},
				{Kind: "ticket", ID: "t-1", Scope: "rig:rig2", State: string(dispatchItemStateOverdue), Reason: "unclaimed"},
			},
		}
		emitDispatchOverdueTransitions(dispatchScanOptions{Cfg: cfg, Events: rec}, prevOne, true, currBoth)
		if len(rec.Events) != 1 {
			t.Fatalf("overdue transition for second store's t-1 emitted %d events, want 1", len(rec.Events))
		}
	})

	t.Run("group_load_counts_distinguish_same_id_across_two_stores", func(t *testing.T) {
		cityDir := t.TempDir()
		rig1Dir := filepath.Join(cityDir, "rig1")
		rig2Dir := filepath.Join(cityDir, "rig2")
		store1 := beads.NewMemStoreFrom(0, []beads.Bead{
			{
				ID:       "t-1",
				Title:    "rig1 bead",
				Type:     "task",
				Status:   "open",
				Metadata: map[string]string{beadmeta.RoutedToMetadataKey: "worker-a"},
			},
		}, nil)
		store2 := beads.NewMemStoreFrom(0, []beads.Bead{
			{
				ID:       "t-1",
				Title:    "rig2 bead",
				Type:     "task",
				Status:   "open",
				Metadata: map[string]string{beadmeta.RoutedToMetadataKey: "worker-a"},
			},
			{
				ID:       "t-2",
				Title:    "worker-b bead",
				Type:     "task",
				Status:   "open",
				Metadata: map[string]string{beadmeta.RoutedToMetadataKey: "worker-b"},
			},
		}, nil)
		cfg := &config.City{
			Rigs: []config.Rig{
				{Name: "rig1", Prefix: "t", Path: rig1Dir},
				{Name: "rig2", Prefix: "t", Path: rig2Dir},
			},
			Agents: []config.Agent{
				{Name: "worker-a"},
				{Name: "worker-b"},
			},
			LaneGroups: []config.LaneGroup{
				{Name: "all", Lanes: []string{"worker-a", "worker-b"}},
			},
		}
		// worker-a holds TWO distinct routed tickets (store1/t-1 and store2/t-1),
		// while worker-b holds ONE (store2/t-2). All-busy least-loaded must pick worker-b!
		workItems, err := loadLaneGroupWorkBeadsMulti([]beads.Store{store1, store2})
		if err != nil {
			t.Fatalf("loadLaneGroupWorkBeadsMulti: %v", err)
		}
		res := pickSlingLaneGroup(slingGroupPickInput{
			Cfg:       cfg,
			CityPath:  cityDir,
			Group:     cfg.LaneGroups[0],
			Bead:      beads.Bead{ID: "t-new", Type: "task", Status: "open"},
			BeadID:    "t-new",
			WorkStore: store1,
			WorkBeads: workItems,
		})
		if res.Refused || res.PickedLane != "worker-b" {
			t.Fatalf("all-busy least-loaded picked %q (refused=%v line=%q), want worker-b (worker-a has load 2 across two stores)",
				res.PickedLane, res.Refused, res.Line)
		}
	})
}

// TestDisabledDispatchTickRootCommandWritesNoShimOrPackCache exercises
// `gc dispatch tick` through the root cobra command on a bd-provider city with
// no generated bd shim and a fresh GC_HOME, asserting exit 0 and zero files
// written anywhere under the city or GC_HOME.
func TestDisabledDispatchTickRootCommandWritesNoShimOrPackCache(t *testing.T) {
	configureIsolatedRuntimeEnv(t)
	gcHome := t.TempDir()
	t.Setenv("GC_HOME", gcHome)
	t.Setenv("GC_BEADS", "bd")
	t.Setenv("GC_SESSION", "fake")
	t.Setenv("GC_NO_API", "1")

	cityDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(cityDir, ".gc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(cityDir, ".beads"), 0o700); err != nil {
		t.Fatal(err)
	}
	cityTOML := "[workspace]\nname = \"bd-tick-ro\"\nprefix = \"ct\"\n\n[beads]\nprovider = \"bd\"\n\n[[agent]]\nname = \"worker-a\"\nmax_active_sessions = 1\n"
	if err := os.WriteFile(filepath.Join(cityDir, "city.toml"), []byte(cityTOML), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cityDir, ".gc", "site.toml"), []byte("workspace_name = \"bd-tick-ro\"\nworkspace_prefix = \"ct\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Ensure .gc/scripts/gc-beads-bd.sh does NOT exist before the tick.

	snapshot := func(root string) map[string]int64 {
		snap := make(map[string]int64)
		_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			rel, _ := filepath.Rel(root, p)
			if d.IsDir() {
				snap[rel+"/"] = -1
			} else if info, statErr := d.Info(); statErr == nil {
				snap[rel] = info.Size()
			}
			return nil
		})
		return snap
	}

	cityBefore := snapshot(cityDir)
	homeBefore := snapshot(gcHome)

	t.Chdir(cityDir)
	t.Setenv("GC_CITY", "")
	t.Setenv("GC_CITY_PATH", "")
	t.Setenv("GC_CITY_ROOT", "")
	origCityFlag := cityFlag
	origRigFlag := rigFlag
	cityFlag = ""
	rigFlag = ""
	t.Cleanup(func() {
		cityFlag = origCityFlag
		rigFlag = origRigFlag
	})

	var stdout, stderr bytes.Buffer
	code := run([]string{"--city", cityDir, "dispatch", "tick"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("root gc --city <bd-city> dispatch tick exit = %d, want 0; stderr=%q", code, stderr.String())
	}
	cityAfter := snapshot(cityDir)
	if !reflect.DeepEqual(cityBefore, cityAfter) {
		var added []string
		for k := range cityAfter {
			if _, ok := cityBefore[k]; !ok {
				added = append(added, k)
			}
		}
		t.Fatalf("disabled root gc dispatch tick wrote files inside bd city: added=%v", added)
	}
	homeAfter := snapshot(gcHome)
	if !reflect.DeepEqual(homeBefore, homeAfter) {
		var added []string
		for k := range homeAfter {
			if _, ok := homeBefore[k]; !ok {
				added = append(added, k)
			}
		}
		t.Fatalf("disabled root gc dispatch tick wrote builtin pack cache under GC_HOME: added=%v", added)
	}
}
