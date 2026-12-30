package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/doctor"
	"github.com/gastownhall/gascity/internal/mail"
	"github.com/gastownhall/gascity/internal/nudgequeue"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/session"
)

func TestNudgeDeadLetterNotificationAfterCommitOnce(t *testing.T) {
	dir := t.TempDir()
	now := time.Now().UTC()
	store := beads.NudgesStore{Store: beads.NewMemStore()}
	item := newQueuedNudge("worker", "founder line", now)
	if err := enqueueQueuedNudgeWithStore(dir, store, item); err != nil {
		t.Fatal(err)
	}
	var warnings bytes.Buffer
	oldNotify, oldWriter := nudgeDeadLetterNotify, nudgeWarningWriter
	t.Cleanup(func() { nudgeDeadLetterNotify, nudgeWarningWriter = oldNotify, oldWriter })
	nudgeWarningWriter = &warnings
	calls := 0
	nudgeDeadLetterNotify = func(cityPath string, dead queuedNudge, _ io.Writer) error {
		calls++
		// Reacquiring the lock proves the notification is outside it and the
		// committed dead letter is already visible to another queue reader.
		if err := nudgequeue.WithState(cityPath, func(s *nudgequeue.State) error {
			if len(s.Dead) != 1 || s.Dead[0].ID != item.ID || dead.LastError != "draft_ownership_lost" {
				t.Fatalf("notification preceded persistence: %+v", s)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return errors.New("mail unavailable")
	}
	for range 2 {
		if err := recordQueuedNudgeFailureWithStore(dir, store, []string{item.ID}, runtime.ErrNudgeDraftOwnershipLost, now); err != nil {
			t.Fatalf("mail failure blocked transition: %v", err)
		}
	}
	if calls != 1 || !strings.Contains(warnings.String(), "action required") || !strings.Contains(warnings.String(), "mail unavailable") || !strings.Contains(warnings.String(), item.ID) {
		t.Fatalf("calls=%d warnings=%q", calls, warnings.String())
	}
}

func TestNudgeDeadLetterExpiryNotification(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	item := newQueuedNudge("worker", "unowned draft", now)
	item.ExpiresAt = now
	if err := nudgequeue.WithState(dir, func(s *nudgequeue.State) error { s.Pending = []queuedNudge{item}; return nil }); err != nil {
		t.Fatal(err)
	}
	old := nudgeDeadLetterNotify
	t.Cleanup(func() { nudgeDeadLetterNotify = old })
	calls := 0
	nudgeDeadLetterNotify = func(_ string, _ queuedNudge, _ io.Writer) error { calls++; return nil }
	for range 2 {
		if err := withNudgeQueueState(dir, func(s *nudgeQueueState) error {
			return pruneExpiredQueuedNudges(s, nil, now, noMaintenanceDeadline())
		}); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 1 {
		t.Fatalf("expiry notifications=%d, want 1", calls)
	}
	if err := withNudgeQueueState(dir, func(s *nudgeQueueState) error {
		s.Dead = append(s.Dead, queuedNudge{ID: "uncommitted"})
		return errors.New("abort")
	}); err == nil || calls != 1 {
		t.Fatalf("failed transaction notified: calls=%d err=%v", calls, err)
	}
}

func TestNudgeDeadLetterCapReportsLossAfterCommit(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	var warnings bytes.Buffer
	oldWriter, oldLossNotify := nudgeWarningWriter, nudgeDeadLetterLossNotify
	nudgeWarningWriter = &warnings
	t.Cleanup(func() { nudgeWarningWriter, nudgeDeadLetterLossNotify = oldWriter, oldLossNotify })
	calls := 0
	nudgeDeadLetterLossNotify = func(cityPath string, item queuedNudge, _ io.Writer) error {
		calls++
		state, err := nudgequeue.LoadState(cityPath)
		if err != nil || len(state.Dead) != 0 {
			return fmt.Errorf("loss mail preceded commit: %+v: %w", state, err)
		}
		subject, body := nudgeDeadLetterLossMail(item)
		if !strings.Contains(subject, "LOST") || !strings.Contains(body, "n-lost") || strings.Contains(body, "gc nudge replay") {
			return fmt.Errorf("loss mail promises recovery: %s %s", subject, body)
		}
		return nil
	}
	if err := nudgequeue.WithState(dir, func(s *nudgequeue.State) error {
		s.Dead = []queuedNudge{
			{ID: "n-lost", Agent: "worker", Message: "unreplayed input", DeadAt: now.Add(-8 * 24 * time.Hour), LastError: "expired"},
			{ID: "n-replayed", ReplayID: "successor", DeadAt: now.Add(-8 * 24 * time.Hour)},
			{ID: "n-dismissed", DismissedAt: now.Add(-time.Hour), DeadAt: now.Add(-8 * 24 * time.Hour)},
			{ID: "n-replaced", LastError: "superseded", DeadAt: now.Add(-8 * 24 * time.Hour)},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := withNudgeQueueState(dir, func(s *nudgeQueueState) error {
		if err := pruneDeadQueuedNudges("", s, nil, now, noMaintenanceDeadline()); err != nil {
			return err
		}
		return errors.New("abort removal")
	}); err == nil || calls != 0 || warnings.Len() != 0 {
		t.Fatalf("uncommitted removal notified: calls=%d err=%v warnings=%s", calls, err, &warnings)
	}
	for range 2 {
		if err := withNudgeQueueState(dir, func(s *nudgeQueueState) error {
			return pruneDeadQueuedNudges("", s, nil, now, noMaintenanceDeadline())
		}); err != nil {
			t.Fatal(err)
		}
	}
	state, err := nudgequeue.LoadState(dir)
	if err != nil || len(state.Dead) != 0 || calls != 1 || strings.Count(warnings.String(), "retention cap") != 1 || !strings.Contains(warnings.String(), "n-lost") || strings.Contains(warnings.String(), "mail failed") {
		t.Fatalf("cap loss state=%+v err=%v warnings=%s", state, err, &warnings)
	}
}

func TestNudgeDeadLetterRecipient(t *testing.T) {
	lookup := func(id string) (beads.Bead, error) {
		if id != "work-1" {
			t.Fatalf("looked up shadow instead of source bead: %s", id)
		}
		return beads.Bead{Metadata: map[string]string{"escalation_recipient": "reviewer"}}, nil
	}
	item := queuedNudge{BeadID: "shadow", Reference: &nudgeReference{Kind: "bead", ID: "work-1"}}
	if to, err := nudgeDeadLetterRecipient(item, "operator", lookup); err != nil || to != "reviewer" {
		t.Fatalf("bead recipient: to=%q err=%v", to, err)
	}
	for _, ref := range []*nudgeReference{nil, {Kind: "mail", ID: "mail-1"}, {Kind: "bead", ID: "work-1"}} {
		item.Reference = ref
		if to, err := nudgeDeadLetterRecipient(item, "operator", func(string) (beads.Bead, error) { return beads.Bead{}, nil }); err != nil || to != "operator" {
			t.Fatalf("fallback: to=%q err=%v", to, err)
		}
	}
	item.Reference = nil
	if to, err := nudgeDeadLetterRecipient(item, "", lookup); to != "" || err == nil || !strings.Contains(err.Error(), "session.park_alert_to") {
		t.Fatalf("missing recipient: to=%q err=%v", to, err)
	}
	item.Reference = &nudgeReference{Kind: "bead", ID: "missing"}
	failedLookup := func(string) (beads.Bead, error) { return beads.Bead{}, errors.New("store unavailable") }
	if to, err := nudgeDeadLetterRecipient(item, "", failedLookup); to != "" || err == nil || !strings.Contains(err.Error(), "session.park_alert_to") {
		t.Fatalf("failed lookup omitted missing fallback: to=%q err=%v", to, err)
	}
}

func TestNudgeDeadLetterSlowMailCannotStallQueue(t *testing.T) {
	t.Setenv("GC_BEADS", "file")
	oldNotify, oldWriter := nudgeDeadLetterNotify, nudgeWarningWriter
	t.Cleanup(func() { nudgeDeadLetterNotify, nudgeWarningWriter = oldNotify, oldWriter })
	var warnings bytes.Buffer
	nudgeWarningWriter = &warnings
	items := []queuedNudge{{ID: "slow-1"}, {ID: "slow-2"}, {ID: "slow-3"}}
	release := make(chan struct{})
	entered := make(chan struct{}, len(items))
	finished := make(chan struct{}, len(items))
	nudgeDeadLetterNotify = func(_ string, _ queuedNudge, log io.Writer) error {
		entered <- struct{}{}
		select {
		case <-release:
		case <-time.After(2 * nudgeDeadLetterMailBudget):
		}
		_, _ = io.WriteString(log, "late provider diagnostic\n")
		finished <- struct{}{}
		return nil
	}
	dir := t.TempDir()
	now := time.Now()
	for i := range items {
		items[i].Agent = "expired"
		items[i].ExpiresAt = now.Add(-time.Second)
	}
	live := newQueuedNudge("worker", "deliver without waiting for unrelated mail", now)
	if err := nudgequeue.WithState(dir, func(s *nudgeQueueState) error {
		s.Pending = append(append([]queuedNudge{}, items...), live)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	claimed, err := claimDueQueuedNudgesMatching(dir, now, func(item queuedNudge) bool { return item.Agent == "worker" })
	close(release)
	if elapsed := time.Since(start); elapsed > nudgeDeadLetterMailBudget+time.Second {
		t.Fatalf("mail blocked queue for %s", elapsed)
	}
	if err != nil || len(claimed) != 1 || claimed[0].ID != live.ID || !claimed[0].LeaseUntil.After(time.Now()) {
		t.Fatalf("claim did not return with a live lease: items=%+v err=%v", claimed, err)
	}
	if len(entered) != len(items) {
		t.Errorf("attempted %d notifications, want %d", len(entered), len(items))
	}
	before := warnings.String()
	for _, item := range items {
		if !strings.Contains(before, item.ID) || !strings.Contains(before, "deadline exceeded") {
			t.Errorf("missing timeout diagnostic for %s: %s", item.ID, before)
		}
		select {
		case <-finished:
		case <-time.After(time.Second):
			t.Fatal("provider did not finish after release")
		}
	}
	if warnings.String() != before {
		t.Fatalf("provider wrote caller diagnostics after timeout: %s", &warnings)
	}
}

func TestNudgeDeadLetterMailShape(t *testing.T) {
	now := time.Date(2026, 10, 31, 14, 0, 0, 0, time.UTC)
	item := queuedNudge{ID: "n-1", Agent: "worker", SessionID: "s-1", Message: strings.Repeat("界", 300) + "\nPRIVATE SECOND LINE", FirstAttemptAt: now.Add(-time.Minute), DeadAt: now, LastError: "draft_ownership_lost"}
	subject, body := nudgeDeadLetterMail(item)
	if subject != "NUDGE DEAD LETTER session s-1 reason draft_ownership_lost item n-1" {
		t.Fatal(subject)
	}
	for _, value := range []string{"n-1", "worker", "s-1", "draft_ownership_lost", "2026-10-31T13:59:00Z", "2026-10-31T14:00:00Z", "gc nudge replay n-1"} {
		if !strings.Contains(body, value) {
			t.Fatalf("mail omitted %q: %s", value, body)
		}
	}
	if strings.Contains(body, "PRIVATE SECOND LINE") || strings.Count(body, "界") > 160 {
		t.Fatalf("unbounded paste in mail: %s", body)
	}
	item.FirstAttemptAt = time.Time{}
	_, body = nudgeDeadLetterMail(item)
	if !strings.Contains(body, "First attempt: not recorded") {
		t.Fatal(body)
	}
}

func TestNudgeReplayEnqueueAndDryRun(t *testing.T) {
	dir := t.TempDir()
	store := beads.NudgesStore{Store: beads.NewMemStore()}
	now := time.Now()
	dead := newQueuedNudgeWithOptions("worker", "first\r\nsecond\n", "sling", now.Add(-2*time.Hour), queuedNudgeOptions{ID: "n-original", SessionID: "s-1", ContinuationEpoch: "1", Reference: &nudgeReference{Kind: "bead", ID: "work-1"}})
	dead.DeadAt, dead.LastError = now.Add(-2*time.Hour), "draft_ownership_lost"
	beadID, _, err := ensureQueuedNudgeBead(store, dead)
	if err != nil {
		t.Fatal(err)
	}
	dead.BeadID = beadID
	if err := nudgequeue.WithState(dir, func(s *nudgequeue.State) error { s.Dead = []queuedNudge{dead}; return nil }); err != nil {
		t.Fatal(err)
	}
	// Routine maintenance must preserve the recovery command beyond one hour.
	if err := withNudgeQueueState(dir, func(s *nudgeQueueState) error {
		return pruneDeadQueuedNudges("", s, nudgeFrontDoor(store), now, noMaintenanceDeadline())
	}); err != nil {
		t.Fatal(err)
	}
	var out, stderr bytes.Buffer
	if code := doNudgeReplay(dir, store, dead.ID, true, &out, &stderr); code != 0 || !strings.Contains(out.String(), dead.ID) || !strings.Contains(out.String(), "worker") {
		t.Fatalf("dry run code=%d out=%s err=%s", code, &out, &stderr)
	}
	state, err := nudgequeue.LoadState(dir)
	if err != nil || len(state.Pending) != 0 || state.Dead[0].ReplayID != "" {
		t.Fatalf("dry run wrote: %+v %v", state, err)
	}
	out.Reset()
	if code := doNudgeReplay(dir, store, dead.ID, false, &out, &stderr); code != 0 {
		t.Fatalf("replay code=%d err=%s", code, &stderr)
	}
	state, err = nudgequeue.LoadState(dir)
	if err != nil || len(state.Pending) != 1 || len(state.Dead) != 1 {
		t.Fatalf("replay state=%+v err=%v", state, err)
	}
	item := state.Pending[0]
	if item.Message != dead.Message || item.OriginID != dead.ID || state.Dead[0].ReplayID != item.ID || !strings.Contains(out.String(), item.ID) || item.SessionID != dead.SessionID || item.ContinuationEpoch != dead.ContinuationEpoch {
		t.Fatalf("replay lineage/input: %+v", state)
	}
	shadow, found, err := nudgeFrontDoor(store).FindIncludingTerminal(dead.ID)
	if err != nil || !found || !nudgequeue.IsTerminalState(shadow.State) {
		t.Fatalf("retained replay receipt prevented terminal shadow repair: %+v found=%t err=%v", shadow, found, err)
	}
	if code := doNudgeReplay(dir, store, dead.ID, false, &out, &stderr); code == 0 || !strings.Contains(stderr.String(), item.ID) {
		t.Fatalf("repeat replay code=%d err=%s", code, &stderr)
	}
	// A stale concurrent preview must be rejected by the normal enqueue's lock.
	stale, err := nudgequeue.PrepareReplay(&nudgeQueueState{Dead: []queuedNudge{dead}}, dead.ID, "n-racing", now, defaultQueuedNudgeTTL)
	if err != nil {
		t.Fatal(err)
	}
	if err := enqueueQueuedNudgeWithStore(dir, store, stale); err == nil || !strings.Contains(err.Error(), item.ID) {
		t.Fatalf("stale enqueue accepted: %v", err)
	}
}

// A refused replay must retain the dead letter even after delivery rechecks its source.
func TestNudgeReplayRefusesFinalizedSource(t *testing.T) {
	for _, source := range []string{"wait", "mail"} {
		t.Run(source, func(t *testing.T) {
			clearGCEnv(t)
			disableManagedDoltRecoveryForTest(t)
			t.Setenv("GC_BEADS", "file")
			dir := t.TempDir()
			now := time.Now().UTC()
			store, err := openCityStoreAt(dir)
			if err != nil {
				t.Fatal(err)
			}
			nudges := beads.NudgesStore{Store: store}
			sessFront := cliSessionFrontDoor(store, nil, dir)
			mp := mail.NewFake()
			sessionBead, err := store.Create(beads.Bead{
				Type: sessionBeadType, Labels: []string{sessionBeadLabel},
				Metadata: map[string]string{"session_name": "worker", "agent_name": "worker", "continuation_epoch": "1"},
			})
			if err != nil {
				t.Fatal(err)
			}
			var wait session.WaitInfo
			itemID, recovery := "n-mail", "gc mail read"
			var ref *nudgeReference
			if source == "wait" {
				waitBead, err := store.Create(beads.Bead{
					Type: waitBeadType, Labels: []string{waitBeadLabel, "session:" + sessionBead.ID},
					Metadata: map[string]string{
						"session_id": sessionBead.ID, "session_name": "worker", "kind": "deps",
						"state": waitStateReady, "registered_epoch": "1", "delivery_attempt": "1",
					},
				})
				if err != nil {
					t.Fatal(err)
				}
				wait = session.WaitInfoFromBead(waitBead)
				itemID, recovery = waitNudgeID(wait), "gc wait ready"
				ref = &nudgeReference{Kind: "bead", ID: wait.ID}
			} else {
				msg, err := mp.Send("sender", "worker", "subject", "body")
				if err != nil {
					t.Fatal(err)
				}
				ref = &nudgeReference{Kind: "mail", ID: msg.ID}
			}
			item := newQueuedNudgeWithOptions("worker", "preserved reminder", source, now, queuedNudgeOptions{
				ID: itemID, SessionID: sessionBead.ID, ContinuationEpoch: "1", Reference: ref,
			})
			if err := enqueueQueuedNudgeWithStore(dir, nudges, item); err != nil {
				t.Fatal(err)
			}
			if err := recordQueuedNudgeFailureWithStore(dir, nudges, []string{item.ID}, runtime.ErrNudgeDraftOwnershipLost, now); err != nil {
				t.Fatal(err)
			}
			state, err := nudgequeue.LoadState(dir)
			if err != nil || len(state.Dead) != 1 {
				t.Fatalf("dead-letter transition: dead=%d err=%v", len(state.Dead), err)
			}
			if source == "wait" {
				if done, _, err := finalizeReadyWaitFromNudge(sessFront, nudges, wait, now, &state); err != nil || !done {
					t.Fatalf("finalize wait: done=%t err=%v", done, err)
				}
				if updated, err := sessFront.GetWait(wait.ID); err != nil || updated.State != waitStateFailed {
					t.Fatalf("wait state=%q, want failed: %v", updated.State, err)
				}
			} else if _, err := mp.Read(ref.ID); err != nil {
				t.Fatal(err)
			}
			var out, stderr bytes.Buffer
			for _, dryRun := range []bool{true, false} {
				stderr.Reset()
				if code := doNudgeReplay(dir, nudges, item.ID, dryRun, &out, &stderr); code == 0 || !strings.Contains(stderr.String(), recovery) {
					t.Errorf("replay dryRun=%t must refuse and name %s: code=%d err=%s", dryRun, recovery, code, &stderr)
				}
			}
			state, err = nudgequeue.LoadState(dir)
			if err != nil {
				t.Fatal(err)
			}
			if len(state.Pending) != 0 || len(state.InFlight) != 0 {
				t.Errorf("refused replay queued a successor: pending=%d in-flight=%d", len(state.Pending), len(state.InFlight))
			}
			// Run the delivery gate even on RED to expose the discarded successor.
			deliverable, blocked, err := splitQueuedNudgesForDelivery(nudgeTarget{}, sessFront, mp, state.Pending)
			if err != nil {
				t.Fatal(err)
			}
			if err := terminalizeBlockedQueuedNudges(dir, blocked); err != nil {
				t.Fatal(err)
			}
			state, err = nudgequeue.LoadState(dir)
			if err != nil || len(state.Dead) != 1 {
				t.Fatalf("after delivery: dead=%d err=%v", len(state.Dead), err)
			}
			dead := state.Dead[0]
			diagnostic := doctor.NewNudgeDeadLettersCheck().Run(&doctor.CheckContext{CityPath: dir})
			for reason, items := range blocked {
				t.Logf("delivery withdrew %d successor(s): %s", len(items), reason)
			}
			t.Logf("source=%s delivered=%d replay_id=%q unresolved=%t doctor=%q", source, len(deliverable), dead.ReplayID, dead.UnresolvedDeadLetter(), diagnostic.Message)
			if len(deliverable) != 0 || dead.ReplayID != "" || !dead.ReplayedAt.IsZero() || !dead.UnresolvedDeadLetter() || dead.Message != item.Message {
				t.Error("refused replay lost the unresolved input")
			}
			if diagnostic.Status != doctor.StatusWarning || len(diagnostic.Details) != 1 {
				t.Errorf("dead letter disappeared from doctor: %s", diagnostic.Message)
			}
			if code := doNudgeDismiss(dir, item.ID, false, &out, &stderr); code != 0 {
				t.Errorf("dismiss must remain available: %s", &stderr)
			}
		})
	}
}

func TestNudgeDeadLetterSupersessionDoesNotAlertOrReplay(t *testing.T) {
	dir := t.TempDir()
	store := beads.NudgesStore{Store: beads.NewMemStore()}
	now := time.Now()
	oldNotify, oldWriter := nudgeDeadLetterNotify, nudgeWarningWriter
	t.Cleanup(func() { nudgeDeadLetterNotify, nudgeWarningWriter = oldNotify, oldWriter })
	var warnings bytes.Buffer
	nudgeWarningWriter = &warnings
	calls := 0
	nudgeDeadLetterNotify = func(string, queuedNudge, io.Writer) error { calls++; return nil }
	old := newQueuedNudgeWithOptions("worker", "old reminder", "sling", now, queuedNudgeOptions{ID: "n-old", Reference: &nudgeReference{Kind: "bead", ID: "work-1"}})
	newer := old
	newer.ID, newer.Message = "n-new", "new reminder"
	for _, item := range []queuedNudge{old, newer} {
		if err := enqueueQueuedNudgeWithStore(dir, store, item); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 0 || warnings.Len() != 0 {
		t.Errorf("supersession sent failure notification: calls=%d warnings=%s", calls, &warnings)
	}
	var out, stderr bytes.Buffer
	if code := doNudgeReplay(dir, store, old.ID, false, &out, &stderr); code == 0 || !strings.Contains(stderr.String(), "superseded") || !strings.Contains(stderr.String(), old.ID) {
		t.Errorf("superseded replay code=%d err=%s", code, &stderr)
	}
	state, err := nudgequeue.LoadState(dir)
	if err != nil || len(state.Pending) != 1 || state.Pending[0].ID != newer.ID || state.Pending[0].Message != newer.Message {
		t.Fatalf("newer reminder displaced: %+v err=%v", state, err)
	}
}

func TestNudgeReplayDismissalAndDryRun(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	if err := nudgequeue.WithState(dir, func(s *nudgequeue.State) error {
		s.Dead = []queuedNudge{{ID: "n-dismiss", DeadAt: now.Add(-2 * time.Hour), LastError: "expired"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var out, stderr bytes.Buffer
	for _, dryRun := range []bool{true, false} {
		if code := doNudgeDismiss(dir, "n-dismiss", dryRun, &out, &stderr); code != 0 {
			t.Fatalf("dismiss dryRun=%t code=%d: %s", dryRun, code, &stderr)
		}
		state, err := nudgequeue.LoadState(dir)
		if err != nil || len(state.Dead) != 1 || len(state.Pending) != 0 || state.Dead[0].DismissedAt.IsZero() != dryRun {
			t.Fatalf("dismiss dryRun=%t state=%+v err=%v", dryRun, state, err)
		}
	}
	if code := doNudgeReplay(dir, beads.NudgesStore{}, "n-dismiss", true, &out, &stderr); code == 0 || !strings.Contains(stderr.String(), "dismissed") {
		t.Fatalf("dismissed item replayed: code=%d err=%s", code, &stderr)
	}
}

func TestNudgeReplayStartsOnlyLegacyPoller(t *testing.T) {
	for _, mode := range []string{"legacy", "supervisor"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			configText := "[workspace]\nname = \"replay-test\"\n[daemon]\nnudge_dispatcher = \"" + mode + "\"\n"
			if err := os.WriteFile(filepath.Join(dir, "city.toml"), []byte(configText), 0o600); err != nil {
				t.Fatal(err)
			}
			store := beads.NudgesStore{Store: beads.NewMemStore()}
			owner, err := store.Create(beads.Bead{
				Type: session.BeadType, Labels: []string{session.LabelSession},
				Metadata: map[string]string{"session_name": "worker-runtime", "template": "worker", "provider": "codex"},
			})
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			dead := newQueuedNudgeWithOptions("worker", "replay", "session", now, queuedNudgeOptions{SessionID: owner.ID})
			dead.DeadAt = now
			if err := nudgequeue.WithState(dir, func(s *nudgeQueueState) error { s.Dead = []queuedNudge{dead}; return nil }); err != nil {
				t.Fatal(err)
			}
			oldStart, starts := startNudgePoller, 0
			t.Cleanup(func() { startNudgePoller = oldStart })
			startNudgePoller = func(cityPath, agentName, sessionName string) error {
				starts++
				if cityPath != dir || agentName != owner.ID || sessionName != "worker-runtime" {
					t.Fatalf("unexpected poller destination: %q %q %q", cityPath, agentName, sessionName)
				}
				return nil
			}
			var out, stderr bytes.Buffer
			if code := doNudgeReplay(dir, store, dead.ID, true, &out, &stderr); code != 0 || starts != 0 {
				t.Fatalf("dry run started delivery: code=%d starts=%d stderr=%s", code, starts, &stderr)
			}
			if code := doNudgeReplay(dir, store, dead.ID, false, &out, &stderr); code != 0 {
				t.Fatalf("replay failed: %s", &stderr)
			}
			want := 0
			if mode == "legacy" {
				want = 1
			}
			if starts != want {
				t.Fatalf("poller starts=%d, want %d; stderr=%s", starts, want, &stderr)
			}
		})
	}
}

func TestNudgeDeadLetterFirstAttemptExcludesManualDrop(t *testing.T) {
	now := time.Now().UTC()
	item := newQueuedNudge("worker", "never attempted", now)
	for _, cause := range []error{errNudgeManualDrop, errNudgeSessionFenceMismatch} {
		dead, _ := failedQueuedNudge(item, cause, now)
		if !dead.FirstAttemptAt.IsZero() {
			t.Fatalf("%v invented a delivery attempt: %s", cause, dead.FirstAttemptAt)
		}
	}
	item, _ = failedQueuedNudge(item, runtime.ErrNudgeDraftUnowned, now)
	item, _ = failedQueuedNudge(item, runtime.ErrNudgeDraftUnowned, now.Add(time.Second))
	if !item.FirstAttemptAt.Equal(now) {
		t.Fatalf("retry replaced first attempt: %+v", item)
	}
}

func TestNudgeDeadLetterOperatorDropIsDisposition(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	store := beads.NudgesStore{Store: beads.NewMemStore()}
	item := newQueuedNudge("worker", "intentionally discarded", now)
	if err := enqueueQueuedNudgeWithStore(dir, store, item); err != nil {
		t.Fatal(err)
	}
	oldNotify, oldWriter := nudgeDeadLetterNotify, nudgeWarningWriter
	t.Cleanup(func() { nudgeDeadLetterNotify, nudgeWarningWriter = oldNotify, oldWriter })
	var warnings bytes.Buffer
	nudgeWarningWriter = &warnings
	calls := 0
	nudgeDeadLetterNotify = func(string, queuedNudge, io.Writer) error { calls++; return nil }
	if err := recordQueuedNudgeFailureWithStore(dir, store, []string{item.ID}, errNudgeManualDrop, now); err != nil {
		t.Fatal(err)
	}
	if calls != 0 || warnings.Len() != 0 {
		t.Errorf("operator drop sent failure notification: calls=%d warnings=%s", calls, &warnings)
	}
	state, err := nudgequeue.LoadState(dir)
	if err != nil || len(state.Dead) != 1 || !state.Dead[0].DismissedAt.Equal(now) || state.Dead[0].UnresolvedDeadLetter() {
		t.Errorf("drop disposition not persisted: %+v err=%v", state, err)
	}
	var out, stderr bytes.Buffer
	if code := doNudgeReplay(dir, store, item.ID, false, &out, &stderr); code == 0 || !strings.Contains(stderr.String(), "dropped") {
		t.Fatalf("operator drop was replayable: code=%d err=%s", code, &stderr)
	}
}

func TestNudgeDeadLetterExpiredDropRepairsWaitBeforePruning(t *testing.T) {
	for _, delayedRecovery := range []bool{false, true} {
		t.Run(fmt.Sprintf("delayed-recovery=%t", delayedRecovery), func(t *testing.T) {
			dir, now, store, wait := droppedWaitNudgeFixture(t)
			nudges := beads.NudgesStore{Store: store}
			maintain := func(at time.Time) {
				t.Helper()
				if err := withNudgeQueueState(dir, func(state *nudgeQueueState) error {
					return pruneDeadQueuedNudges("", state, nudgeFrontDoor(nudges), at, noMaintenanceDeadline())
				}); err != nil {
					t.Fatal(err)
				}
			}
			later := now.Add(3 * time.Hour)
			if delayedRecovery {
				maintain(now.Add(2 * time.Hour))
				state, err := nudgequeue.LoadState(dir)
				if err != nil || len(state.Dead) != 1 {
					t.Fatalf("receipt lost before repair: state=%+v err=%v", state, err)
				}
				maintain(now.Add(nudgequeue.DeadLetterRetention))
				later = now.Add(nudgequeue.DeadLetterRetention + time.Hour)
			}
			store.failID = ""
			maintain(later)
			state, err := nudgequeue.LoadState(dir)
			if err != nil || len(state.Dead) != 0 {
				t.Fatalf("repaired receipt not pruned: state=%+v err=%v", state, err)
			}
			sessFront := cliSessionFrontDoor(store, nil, dir)
			done, _, err := finalizeReadyWaitFromNudge(sessFront, nudges, wait, later, &state)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := sweepStaleNudgeMail(nudges, beads.MailStore{Store: store}, &state, later, time.Minute, 0, 0); err != nil {
				t.Fatal(err)
			}
			if err := dispatchReadyWaitNudgesWithSnapshot(dir, nil, sessFront, nudges, later, nil); err != nil {
				t.Fatal(err)
			}
			state, err = nudgequeue.LoadState(dir)
			if err != nil || len(state.Pending) != 0 || len(state.InFlight) != 0 {
				t.Fatalf("dropped wait was re-enqueued: dispatch count=%d (want 1), finalized=%t state=%+v err=%v", 1+len(state.Pending)+len(state.InFlight), done, state, err)
			}
			if !done {
				t.Fatal("dropped wait not finalized after delayed repair")
			}
		})
	}
}

func droppedWaitNudgeFixture(t *testing.T) (string, time.Time, *failingTerminalNudgeStore, session.WaitInfo) {
	t.Helper()
	dir := t.TempDir()
	now := time.Now().UTC()
	store := &failingTerminalNudgeStore{MemStore: beads.NewMemStore(), terminalOnly: true}
	nudges := beads.NudgesStore{Store: store}
	sessionBead, err := store.Create(beads.Bead{
		Type: sessionBeadType, Labels: []string{sessionBeadLabel},
		Metadata: map[string]string{"session_name": "worker", "agent_name": "worker", "continuation_epoch": "1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	waitBead, err := store.Create(beads.Bead{
		Type: waitBeadType, Labels: []string{waitBeadLabel, "session:" + sessionBead.ID},
		Metadata: map[string]string{
			"session_id": sessionBead.ID, "session_name": "worker", "kind": "deps",
			"state": waitStateReady, "registered_epoch": "1", "delivery_attempt": "1",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	wait := session.WaitInfoFromBead(waitBead)
	item := newQueuedNudgeWithOptions("worker", "intentionally dropped wait", "wait", now, queuedNudgeOptions{
		ID: waitNudgeID(wait), SessionID: sessionBead.ID, ContinuationEpoch: wait.RegisteredEpoch,
		Reference: &nudgeReference{Kind: "bead", ID: waitBead.ID},
	})
	if err := enqueueQueuedNudgeWithStore(dir, nudges, item); err != nil {
		t.Fatal(err)
	}
	state, err := nudgequeue.LoadState(dir)
	if err != nil || len(state.Pending) != 1 {
		t.Fatalf("initial dispatch count: state=%+v err=%v", state, err)
	}
	store.failID = state.Pending[0].BeadID
	if err := recordQueuedNudgeFailureWithStore(dir, nudges, []string{item.ID}, errNudgeManualDrop, now); err != nil {
		t.Fatal(err)
	}
	if store.terminalFailures == 0 {
		t.Fatal("terminal write failure was not exercised")
	}
	return dir, now, store, wait
}

func TestNudgeDeadLetterCapWaitDispatchBeforeRepair(t *testing.T) {
	dir, now, store, wait := droppedWaitNudgeFixture(t)
	nudges := beads.NudgesStore{Store: store}
	sessFront := cliSessionFrontDoor(store, nil, dir)
	capTime := now.Add(nudgequeue.DeadLetterRetention)
	beforeCap, err := nudgequeue.LoadState(dir)
	if err != nil {
		t.Fatal(err)
	}
	if result, err := sweepStaleNudgeMail(nudges, beads.MailStore{Store: store}, &beforeCap, capTime, time.Minute, 0, 0); err != nil || result.NudgeClosed != 0 {
		t.Fatalf("sweep overwrote terminalization intent before cap conversion: %+v err=%v", result, err)
	}
	var warnings bytes.Buffer
	oldWriter, oldNotify := nudgeWarningWriter, nudgeDeadLetterLossNotify
	t.Cleanup(func() { nudgeWarningWriter, nudgeDeadLetterLossNotify = oldWriter, oldNotify })
	nudgeWarningWriter = &warnings
	mailCalls := 0
	nudgeDeadLetterLossNotify = func(string, queuedNudge, io.Writer) error { mailCalls++; return nil }
	if err := withNudgeQueueState(dir, func(state *nudgeQueueState) error {
		return pruneDeadQueuedNudges("", state, nil, capTime, noMaintenanceDeadline())
	}); err != nil {
		t.Fatal(err)
	}
	state, err := nudgequeue.LoadState(dir)
	if err != nil || len(state.Dead) != 0 {
		t.Fatalf("cap did not persist payload deletion: state=%+v err=%v", state, err)
	}
	if len(state.Tombstones) != 1 || !state.Tombstones[0].RepairPending || !state.Tombstones[0].DeletedAt.Equal(capTime) || !nudgeShadowsOwed(&state) {
		t.Fatalf("pending repair not persisted or maintenance would skip it: %+v", state)
	}
	if !queuedNudgeExists(&state, waitNudgeID(wait)) {
		t.Fatal("enqueue deduplication ignores the tombstone")
	}
	if _, err := nudgequeue.PrepareReplay(&state, waitNudgeID(wait), "replay-expired", capTime, time.Hour); err == nil {
		t.Fatal("expired payload can still be replayed")
	}
	data, err := os.ReadFile(nudgequeue.StatePath(dir))
	if err != nil || bytes.Contains(data, []byte("intentionally dropped wait")) {
		t.Fatalf("expired payload still persisted: %s err=%v", data, err)
	}
	for range 2 {
		if result, err := sweepStaleNudgeMail(nudges, beads.MailStore{Store: store}, &state, capTime, time.Minute, 0, 0); err != nil || result.NudgeClosed != 0 {
			t.Fatalf("stale sweep consumed pending repair: %+v err=%v", result, err)
		}
		if err := dispatchReadyWaitNudgesWithSnapshot(dir, nil, sessFront, nudges, capTime, nil); err != nil {
			t.Fatal(err)
		}
		state, err = nudgequeue.LoadState(dir)
		if err != nil || len(state.Pending) != 0 || len(state.InFlight) != 0 {
			t.Fatalf("dispatch count=%d (want 1) after persisted cap during failed repair: %+v err=%v", 1+len(state.Pending)+len(state.InFlight), state, err)
		}
	}
	updated, err := store.Get(wait.ID)
	if err != nil || updated.Metadata["state"] != waitStateFailed {
		t.Fatalf("tombstone did not finalize the wait: %+v err=%v", updated, err)
	}
	if strings.Count(warnings.String(), "retention cap") != 1 || mailCalls != 0 {
		t.Fatalf("dropped loss must log once without mailing: %s calls=%d", warnings.String(), mailCalls)
	}
	maintain := func(at time.Time) nudgeQueueState {
		t.Helper()
		if err := withNudgeQueueState(dir, func(state *nudgeQueueState) error {
			return pruneDeadQueuedNudges("", state, nudgeFrontDoor(nudges), at, noMaintenanceDeadline())
		}); err != nil {
			t.Fatal(err)
		}
		state, err := nudgequeue.LoadState(dir)
		if err != nil {
			t.Fatal(err)
		}
		return state
	}
	// Metadata can succeed while Close still fails. Neither failure advances
	// the receipt clock, even after another retention window has elapsed.
	state = maintain(capTime.Add(nudgequeue.DeadLetterRetention))
	if len(state.Tombstones) != 1 || !state.Tombstones[0].RepairPending {
		t.Fatalf("unfinished repair expired: %+v", state)
	}
	store.failClose = true
	state = maintain(capTime.Add(2 * nudgequeue.DeadLetterRetention))
	if len(state.Tombstones) != 1 || !state.Tombstones[0].RepairPending {
		t.Fatalf("partial terminalization advanced receipt clock: %+v", state)
	}
	store.failID = ""
	recoveredAt := capTime.Add(3 * nudgequeue.DeadLetterRetention)
	state = maintain(recoveredAt)
	if len(state.Tombstones) != 1 || state.Tombstones[0].RepairPending || !state.Tombstones[0].RepairedAt.Equal(recoveredAt) {
		t.Fatalf("repair did not start receipt retention: %+v", state)
	}
	state = maintain(recoveredAt.Add(nudgequeue.DispositionRetention - time.Nanosecond))
	if len(state.Tombstones) != 1 {
		t.Fatalf("receipt expired before one hour from repair: %+v", state)
	}
	state = maintain(recoveredAt.Add(nudgequeue.DispositionRetention))
	if len(state.Tombstones) != 0 || nudgeShadowsOwed(&state) {
		t.Fatalf("repaired receipt retained after its hour: %+v", state)
	}
	if strings.Count(warnings.String(), "retention cap") != 1 || mailCalls != 0 {
		t.Fatalf("repair retried the loss alert: %s calls=%d", warnings.String(), mailCalls)
	}
}

func TestNudgeDeadLetterMissingShadowTerminalReference(t *testing.T) {
	for _, terminal := range []string{waitStateFailed, "bead-closed"} {
		t.Run(terminal, func(t *testing.T) {
			clearGCEnv(t)
			setWaitTestFileBeads(t)
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "city.toml"), []byte("[workspace]\nname = \"repair-test\"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			store, err := openCityStoreAt(dir)
			if err != nil {
				t.Fatal(err)
			}
			wait, err := store.Create(beads.Bead{Type: waitBeadType, Labels: []string{waitBeadLabel}, Metadata: map[string]string{
				"state": terminal, "session_id": "worker-session",
			}})
			if err != nil {
				t.Fatal(err)
			}
			if terminal == "bead-closed" {
				if err := store.Close(wait.ID); err != nil {
					t.Fatal(err)
				}
			}
			shadowID, _, err := nudgeFrontDoor(beads.NudgesStore{Store: store}).Save(queuedNudge{ID: "missing", Source: "wait"})
			if err != nil {
				t.Fatal(err)
			}
			if err := store.Delete(shadowID); err != nil {
				t.Fatal(err)
			}
			now := time.Now().UTC()
			if err := nudgequeue.WithState(dir, func(state *nudgeQueueState) error {
				state.Tombstones = []nudgequeue.Tombstone{{
					ID: "missing", BeadID: shadowID, Source: "wait", SessionID: "worker-session",
					Reference: &nudgeReference{Kind: "bead", ID: wait.ID}, DeletedAt: now, RepairPending: true,
				}}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			var warnings bytes.Buffer
			oldWriter := nudgeWarningWriter
			nudgeWarningWriter = &warnings
			t.Cleanup(func() { nudgeWarningWriter = oldWriter })
			before := doctor.NewNudgeDeadLettersCheck().Run(&doctor.CheckContext{CityPath: dir})
			if !strings.Contains(before.Message, "1 tombstones awaiting repair") {
				t.Fatalf("missing repair diagnostic: %s", before.Message)
			}
			if err := runNudgeQueueMaintenanceSweep(dir, now); err != nil {
				t.Fatal(err)
			}
			state, err := nudgequeue.LoadState(dir)
			if err != nil || len(state.Tombstones) != 1 || state.Tombstones[0].RepairPending || !state.Tombstones[0].RepairedAt.Equal(now) {
				t.Fatalf("terminal reference left missing shadow pending: %+v err=%v", state.Tombstones, err)
			}
			after := doctor.NewNudgeDeadLettersCheck().Run(&doctor.CheckContext{CityPath: dir})
			if after.Status != doctor.StatusOK || !strings.Contains(warnings.String(), "terminal wait reference") || strings.Count(warnings.String(), "\n") != 1 {
				t.Fatalf("repair not observable: doctor=%s warnings=%s", after.Message, warnings.String())
			}
		})
	}
}

func TestNudgeDeadLetterMissingShadowReferenceStoreOwnership(t *testing.T) {
	dir, cfg := migratedOneShotCLICity(t)
	var opens, closes int
	work := &countingNudgeStore{MemStore: beads.NewMemStore(), closes: &closes}
	sessions := cliSessionStore(work, cfg, dir)
	wait, err := sessions.Create(beads.Bead{Type: waitBeadType, Labels: []string{waitBeadLabel}, Metadata: map[string]string{
		"state": waitStateFailed, "session_id": "worker-session",
	}})
	if err != nil {
		t.Fatal(err)
	}
	oldOpen := openNudgeWorkStore
	openNudgeWorkStore = func(string, string) (beads.Store, error) { opens++; return work, nil }
	t.Cleanup(func() { openNudgeWorkStore = oldOpen })
	now := time.Now().UTC()
	state := nudgeQueueState{Tombstones: []nudgequeue.Tombstone{{
		ID: "missing", Source: "wait", SessionID: "worker-session",
		Reference: &nudgeReference{Kind: "bead", ID: wait.ID}, DeletedAt: now, RepairPending: true,
	}}}
	pruneNudgeTombstones(dir, &state, nudgeFrontDoor(cliNudgesStore(work, cfg, dir)), now, noMaintenanceDeadline(), clock.Real{})
	if state.Tombstones[0].RepairPending {
		t.Fatal("terminal reference in relocated session store was not read")
	}
	if closes != opens {
		t.Fatalf("reference lookup leaked an owned handle: opens=%d closes=%d", opens, closes)
	}
	t.Logf("reference lookup ownership: opens=%d closes=%d", opens, closes)
	requireRoutesServeALiveStore(t, dir, "tombstone reference lookup")
}

func TestNudgeDeadLetterMissingShadowCeiling(t *testing.T) {
	now := time.Now().UTC()
	store := beads.NewMemStore()
	front := nudgeFrontDoor(beads.NudgesStore{Store: store})
	shadowID, _, err := front.Save(queuedNudge{ID: "missing"})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Delete(shadowID); err != nil {
		t.Fatal(err)
	}
	state := nudgeQueueState{Tombstones: []nudgequeue.Tombstone{{ID: "missing", BeadID: shadowID, DeletedAt: now, RepairPending: true}}}
	var warnings bytes.Buffer
	oldWriter := nudgeWarningWriter
	nudgeWarningWriter = &warnings
	t.Cleanup(func() { nudgeWarningWriter = oldWriter })
	ceiling := now.Add(nudgequeue.DeadLetterRetention)
	pruneNudgeTombstones("", &state, front, ceiling.Add(-time.Nanosecond), noMaintenanceDeadline(), clock.Real{})
	if len(state.Tombstones) != 1 || !state.Tombstones[0].RepairPending || warnings.Len() != 0 {
		t.Fatal("missing shadow repaired before the seven-day ceiling")
	}
	pruneNudgeTombstones("", &state, front, ceiling, noMaintenanceDeadline(), clock.Real{})
	if len(state.Tombstones) != 1 || state.Tombstones[0].RepairPending || !state.Tombstones[0].RepairedAt.Equal(ceiling) {
		t.Fatalf("missing shadow still pending at ceiling: %+v", state.Tombstones)
	}
	pruneNudgeTombstones("", &state, front, ceiling.Add(nudgequeue.DispositionRetention-time.Nanosecond), noMaintenanceDeadline(), clock.Real{})
	if len(state.Tombstones) != 1 {
		t.Fatal("repaired receipt expired before one hour")
	}
	pruneNudgeTombstones("", &state, front, ceiling.Add(nudgequeue.DispositionRetention), noMaintenanceDeadline(), clock.Real{})
	if len(state.Tombstones) != 0 || strings.Count(warnings.String(), "missing-shadow ceiling") != 1 || strings.Count(warnings.String(), "\n") != 1 {
		t.Fatalf("receipt lifetime or warning count: tombstones=%+v warnings=%s", state.Tombstones, warnings.String())
	}
}

func TestNudgeDeadLetterMissingShadowCeilingPreservesWaitIntent(t *testing.T) {
	for _, failure := range []string{"wait-write", "hold-write", "reference-read", "operator-suspend"} {
		t.Run(failure, func(t *testing.T) {
			dir, now, store, wait := droppedWaitNudgeFixture(t)
			nudges := beads.NudgesStore{Store: store}
			sessFront := cliSessionFrontDoor(store, nil, dir)
			if err := store.SetMetadataBatch(wait.SessionID, map[string]string{
				"state": "awake", "wait_hold": "true", "sleep_intent": "wait-hold", "sleep_reason": "wait-hold",
			}); err != nil {
				t.Fatal(err)
			}
			capTime := now.Add(nudgequeue.DeadLetterRetention)
			if err := nudgequeue.WithState(dir, func(state *nudgeQueueState) error {
				return pruneDeadQueuedNudges("", state, nil, capTime, noMaintenanceDeadline())
			}); err != nil {
				t.Fatal(err)
			}
			if err := store.Delete(store.failID); err != nil {
				t.Fatal(err)
			}
			store.terminalOnly = false
			store.failID = wait.ID
			if failure == "hold-write" || failure == "operator-suspend" {
				store.failID = wait.SessionID
			}
			referenceUnavailable := failure == "reference-read"
			oldOpen := openNudgeWorkStore
			openNudgeWorkStore = func(string, string) (beads.Store, error) {
				if referenceUnavailable {
					return nil, errors.New("reference store unavailable")
				}
				return store, nil
			}
			t.Cleanup(func() { openNudgeWorkStore = oldOpen })
			maintain := func(at time.Time) nudgeQueueState {
				t.Helper()
				if err := nudgequeue.WithState(dir, func(state *nudgeQueueState) error {
					return pruneDeadQueuedNudges(dir, state, nudgeFrontDoor(nudges), at, noMaintenanceDeadline())
				}); err != nil {
					t.Fatal(err)
				}
				state, err := nudgequeue.LoadState(dir)
				if err != nil {
					t.Fatal(err)
				}
				return state
			}
			ceiling := capTime.Add(nudgequeue.DeadLetterRetention)
			for _, at := range []time.Time{ceiling, ceiling.Add(nudgequeue.DispositionRetention)} {
				state := maintain(at)
				if tombstone, ok := state.Tombstone(waitNudgeID(wait)); !ok || !tombstone.RepairPending {
					t.Error("lost terminal intent while its wait or hold write still fails")
				}
			}
			store.failID = ""
			referenceUnavailable = false
			recoveredAt := ceiling.Add(2 * nudgequeue.DispositionRetention)
			heldUntil := recoveredAt.Add(24 * time.Hour).Format(time.RFC3339)
			if failure == "operator-suspend" {
				if err := store.SetMetadataBatch(wait.SessionID, map[string]string{"sleep_intent": "user-hold", "held_until": heldUntil}); err != nil {
					t.Fatal(err)
				}
			}
			maintain(recoveredAt)
			state := maintain(recoveredAt.Add(nudgequeue.DispositionRetention))
			if len(state.Tombstones) != 0 {
				t.Fatal("completed repair receipt did not expire")
			}
			for range 2 {
				if _, err := prepareWaitWakeStateWithSnapshot(dir, sessFront, store, nudges, recoveredAt, nil); err != nil {
					t.Fatal(err)
				}
				if err := dispatchReadyWaitNudgesWithSnapshot(dir, nil, sessFront, nudges, recoveredAt, nil); err != nil {
					t.Fatal(err)
				}
			}
			state, err := nudgequeue.LoadState(dir)
			if err != nil || len(state.Pending)+len(state.InFlight) != 0 {
				t.Errorf("dispatch count=%d, want 1 after ceiling and receipt expiry: %v", 1+len(state.Pending)+len(state.InFlight), err)
			}
			updated, err := sessFront.GetWait(wait.ID)
			if err != nil || updated.State != waitStateFailed {
				t.Errorf("terminal intent not persisted on wait: %+v err=%v", updated, err)
			}
			owner, err := store.Get(wait.SessionID)
			if failure == "operator-suspend" {
				if err != nil || owner.Metadata["sleep_intent"] != "user-hold" || owner.Metadata["held_until"] != heldUntil {
					t.Errorf("repair erased a newer operator suspension: %+v err=%v", owner.Metadata, err)
				}
			} else if err != nil || owner.Metadata["wait_hold"] != "" || owner.Metadata["sleep_intent"] != "" || owner.Metadata["sleep_reason"] != "" {
				t.Errorf("finalized wait left idle session held: %+v err=%v", owner.Metadata, err)
			}
		})
	}
}

func TestNudgeDeadLetterMissingShadowCeilingPreservesExplicitRetry(t *testing.T) {
	dir, now, store, wait := droppedWaitNudgeFixture(t)
	if err := store.Delete(store.failID); err != nil {
		t.Fatal(err)
	}
	if err := store.SetMetadataBatch(wait.ID, map[string]string{"delivery_attempt": "2", "nudge_id": ""}); err != nil {
		t.Fatal(err)
	}
	oldOpen := openNudgeWorkStore
	openNudgeWorkStore = func(string, string) (beads.Store, error) { return store, nil }
	t.Cleanup(func() { openNudgeWorkStore = oldOpen })
	state := nudgeQueueState{Tombstones: []nudgequeue.Tombstone{{
		ID: waitNudgeID(wait), Source: "wait", SessionID: wait.SessionID,
		Reference: &nudgeReference{Kind: "bead", ID: wait.ID}, DeletedAt: now, RepairPending: true,
	}}}
	pruneNudgeTombstones(dir, &state, nudgeFrontDoor(beads.NudgesStore{Store: store}), now.Add(nudgequeue.DeadLetterRetention), noMaintenanceDeadline(), clock.Real{})
	updated, err := cliSessionFrontDoor(store, nil, dir).GetWait(wait.ID)
	if err != nil || updated.State != waitStateReady || updated.DeliveryAttempt != "2" || state.Tombstones[0].RepairPending {
		t.Fatalf("old tombstone changed an explicit retry or stayed pending: wait=%+v tombstones=%+v err=%v", updated, state.Tombstones, err)
	}
}

func TestNudgeDeadLetterCorruptStateDoesNotResurrectWait(t *testing.T) {
	dir, now, store, wait := droppedWaitNudgeFixture(t)
	nudges := beads.NudgesStore{Store: store}
	sessFront := cliSessionFrontDoor(store, nil, dir)
	capTime := now.Add(nudgequeue.DeadLetterRetention)
	if err := nudgequeue.WithState(dir, func(state *nudgeQueueState) error {
		return pruneDeadQueuedNudges("", state, nil, capTime, noMaintenanceDeadline())
	}); err != nil {
		t.Fatal(err)
	}
	path := nudgequeue.StatePath(dir)
	intact, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	corrupt := []byte("{corrupt queue")
	if err := os.WriteFile(path, corrupt, 0o600); err != nil {
		t.Fatal(err)
	}
	var warnings bytes.Buffer
	oldWriter := nudgeWarningWriter
	nudgeWarningWriter = &warnings
	t.Cleanup(func() { nudgeWarningWriter = oldWriter })
	ready, err := prepareWaitWakeStateWithSnapshot(dir, sessFront, store, nudges, capTime, nil)
	if err != nil || !ready[wait.SessionID] {
		t.Fatalf("corrupt queue prevented preparation: ready=%v err=%v", ready, err)
	}
	if err := dispatchReadyWaitNudgesWithSnapshot(dir, nil, sessFront, nudges, capTime, nil); err != nil {
		t.Fatalf("protected shadow should suppress duplicate dispatch: %v", err)
	}
	if strings.Count(warnings.String(), path) != 2 || strings.Count(warnings.String(), "\n") != 2 {
		t.Fatalf("want one state-load diagnostic per pass: %s", warnings.String())
	}
	shadow, found, err := nudgeFrontDoor(nudges).FindIncludingTerminal(waitNudgeID(wait))
	if err != nil || !found {
		t.Fatalf("protected shadow missing: found=%t err=%v", found, err)
	}
	if err := store.Delete(shadow.BeadID); err != nil {
		t.Fatal(err)
	}
	// With no shadow, dispatch reaches enqueue. The locked queue read must
	// still reject corruption instead of replacing the unreadable authority.
	if err := dispatchReadyWaitNudgesWithSnapshot(dir, nil, sessFront, nudges, capTime, nil); err == nil {
		t.Fatal("enqueue accepted corrupt queue state")
	}
	if data, err := os.ReadFile(path); err != nil || !bytes.Equal(data, corrupt) {
		t.Fatalf("failed enqueue overwrote corrupt state: %q err=%v", data, err)
	}
	if err := os.WriteFile(path, intact, 0o600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := prepareWaitWakeStateWithSnapshot(dir, sessFront, store, nudges, capTime, nil); err != nil {
			t.Fatal(err)
		}
		if err := dispatchReadyWaitNudgesWithSnapshot(dir, nil, sessFront, nudges, capTime, nil); err != nil {
			t.Fatal(err)
		}
	}
	state, err := nudgequeue.LoadState(dir)
	if err != nil || len(state.Pending)+len(state.InFlight) != 0 {
		t.Fatalf("dispatch count=%d, want 1: err=%v", 1+len(state.Pending)+len(state.InFlight), err)
	}
	updated, err := sessFront.GetWait(wait.ID)
	if err != nil || updated.State != waitStateFailed {
		t.Fatalf("restored tombstone did not finalize wait: %+v err=%v", updated, err)
	}
}

func TestNudgeDeadLetterDispatchFinalizationClearsOnlyIdleHold(t *testing.T) {
	for _, tc := range []struct {
		name        string
		tombstone   bool
		anotherWait bool
	}{
		{name: "terminal-shadow"},
		{name: "tombstone", tombstone: true},
		{name: "another-wait", tombstone: true, anotherWait: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, now, store, wait := droppedWaitNudgeFixture(t)
			nudges := beads.NudgesStore{Store: store}
			sessFront := cliSessionFrontDoor(store, nil, dir)
			if err := store.SetMetadataBatch(wait.SessionID, map[string]string{
				"state": "awake", "wait_hold": "true", "sleep_intent": "wait-hold", "sleep_reason": "wait-hold",
			}); err != nil {
				t.Fatal(err)
			}
			ready, err := prepareWaitWakeStateForCity(dir, store, now)
			if err != nil || !ready[wait.SessionID] {
				t.Fatalf("wait should be ready before terminalization: %v err=%v", ready, err)
			}
			if tc.anotherWait {
				if _, err := store.Create(beads.Bead{
					Type: waitBeadType, Labels: []string{waitBeadLabel, "session:" + wait.SessionID},
					Metadata: map[string]string{"session_id": wait.SessionID, "kind": "deps", "state": waitStatePending},
				}); err != nil {
					t.Fatal(err)
				}
			}
			// The terminal result arrives after preparation's chance to clear
			// the hold. Dispatch must finish both halves of that transition.
			at := now.Add(2 * time.Hour)
			front := nudgeFrontDoor(nudges)
			if tc.tombstone {
				at, front = now.Add(nudgequeue.DeadLetterRetention), nil
			} else {
				store.failID = ""
			}
			if err := withNudgeQueueState(dir, func(state *nudgeQueueState) error {
				return pruneDeadQueuedNudges("", state, front, at, noMaintenanceDeadline())
			}); err != nil {
				t.Fatal(err)
			}
			if err := dispatchReadyWaitNudgesWithSnapshot(dir, nil, sessFront, nudges, at, nil); err != nil {
				t.Fatal(err)
			}
			updatedWait, err := store.Get(wait.ID)
			if err != nil || updatedWait.Status != "closed" || updatedWait.Metadata["state"] != waitStateFailed {
				t.Fatalf("dispatch did not finalize the wait: %+v err=%v", updatedWait, err)
			}
			updatedSession, err := store.Get(wait.SessionID)
			if err != nil {
				t.Fatal(err)
			}
			for key, held := range map[string]string{"wait_hold": "true", "sleep_intent": "wait-hold", "sleep_reason": "wait-hold"} {
				want := ""
				if tc.anotherWait {
					want = held
				}
				if got := updatedSession.Metadata[key]; got != want {
					t.Errorf("%s = %q, want %q after dispatch finalization", key, got, want)
				}
			}
		})
	}
}

type slowFailingNudgeLookupStore struct {
	*beads.MemStore
	clk      *clock.Fake
	attempts []string
}

func (s *slowFailingNudgeLookupStore) List(q beads.ListQuery) ([]beads.Bead, error) {
	s.attempts = append(s.attempts, strings.TrimPrefix(q.Label, "nudge:"))
	s.clk.Advance(750 * time.Millisecond)
	return nil, errors.New("shadow lookup unavailable")
}

func TestNudgeDeadLetterCapProgressDespiteSlowRepairs(t *testing.T) {
	for _, budget := range []time.Duration{nudgeEnqueueMaintenanceBudget, nudgeMaintenanceSweepBudget} {
		t.Run(budget.String(), func(t *testing.T) {
			now := time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC)
			clk := &clock.Fake{Time: now}
			store := &slowFailingNudgeLookupStore{MemStore: beads.NewMemStore(), clk: clk}
			state := nudgeQueueState{}
			for i := 0; i < int(budget/(750*time.Millisecond))+5; i++ {
				state.Tombstones = append(state.Tombstones, nudgequeue.Tombstone{
					ID: fmt.Sprintf("repair-%03d", i), BeadID: fmt.Sprintf("shadow-%03d", i), RepairPending: true,
				})
			}
			state.Dead = []queuedNudge{
				{ID: "recent", BeadID: "recent-shadow", DeadAt: now.Add(-time.Hour)},
				{ID: "capped", BeadID: "capped-shadow", Message: "expired secret payload", DeadAt: now.Add(-nudgequeue.DeadLetterRetention)},
			}
			if err := pruneDeadQueuedNudgesWithClock("", &state, nudgeFrontDoor(beads.NudgesStore{Store: store}), now, now.Add(budget), clk); err != nil {
				t.Fatal(err)
			}
			t.Logf("budget=%s lookup_cost=750ms attempts=%d elapsed=%s", budget, len(store.attempts), clk.Now().Sub(now))
			if len(store.attempts) == 0 || !clk.Now().After(now.Add(budget)) {
				t.Fatal("fixture did not exhaust the repair budget")
			}
			if len(state.Dead) != 1 || state.Dead[0].ID != "recent" {
				t.Fatalf("repair backlog starved payload expiry: dead=%+v", state.Dead)
			}
			if tombstone, ok := state.Tombstone("capped"); !ok || !tombstone.RepairPending || !tombstone.DeletedAt.Equal(now) {
				t.Fatalf("cap lost terminalization intent: %+v found=%t", tombstone, ok)
			}
			data, err := json.Marshal(state)
			if err != nil || bytes.Contains(data, []byte("expired secret payload")) {
				t.Fatalf("expired payload survives persistence: err=%v", err)
			}
		})
	}
}

func TestNudgeDeadLetterRepairProgressSurvivesReload(t *testing.T) {
	now := time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC)
	clk := &clock.Fake{Time: now}
	store := &slowFailingNudgeLookupStore{MemStore: beads.NewMemStore(), clk: clk}
	state := nudgeQueueState{Tombstones: []nudgequeue.Tombstone{
		{ID: "old-receipt", RepairedAt: now.Add(-nudgequeue.DispositionRetention)},
	}}
	const backlog = 8
	for i := range backlog {
		state.Tombstones = append(state.Tombstones, nudgequeue.Tombstone{
			ID: fmt.Sprintf("repair-%d", i), BeadID: fmt.Sprintf("shadow-%d", i), RepairPending: true,
		})
	}
	for pass := range 3 {
		at := clk.Now()
		if err := pruneDeadQueuedNudgesWithClock("", &state, nudgeFrontDoor(beads.NudgesStore{Store: store}), at, at.Add(nudgeEnqueueMaintenanceBudget), clk); err != nil {
			t.Fatal(err)
		}
		// Queue writes sort then serialize; reload discards all process memory.
		nudgequeue.SortState(&state)
		data, err := json.Marshal(state)
		if err != nil {
			t.Fatal(err)
		}
		state = nudgeQueueState{}
		if err := json.Unmarshal(data, &state); err != nil {
			t.Fatal(err)
		}
		t.Logf("pass=%d attempts=%v", pass+1, store.attempts)
	}
	if len(state.Tombstones) != backlog {
		t.Fatalf("expired receipt retained or pending repair lost: %+v", state.Tombstones)
	}
	if len(store.attempts) < backlog {
		t.Fatalf("only %d attempts for %d repairs", len(store.attempts), backlog)
	}
	seen := make(map[string]bool)
	for _, id := range store.attempts[:backlog] {
		if seen[id] {
			t.Fatalf("repair repeated before every tombstone got a turn: %v", store.attempts)
		}
		seen[id] = true
	}
}

func TestNudgeDeadLetterDispositionRetention(t *testing.T) {
	now := time.Now()
	state := nudgeQueueState{Dead: []queuedNudge{
		{ID: "unresolved", DeadAt: now.Add(-48 * time.Hour)},
		{ID: "replayed", ReplayID: "successor", DeadAt: now.Add(-48 * time.Hour)},
		{ID: "replay-boundary", ReplayID: "boundary-successor", ReplayedAt: now.Add(-time.Hour), DeadAt: now.Add(-48 * time.Hour)},
		{ID: "recent-replay", ReplayID: "recent-successor", ReplayedAt: now.Add(-time.Hour + time.Nanosecond), DeadAt: now.Add(-48 * time.Hour)},
		{ID: "recent-dismissal", DismissedAt: now.Add(-30 * time.Minute), DeadAt: now.Add(-48 * time.Hour)},
		{ID: "dismissed", DismissedAt: now.Add(-2 * time.Hour), DeadAt: now.Add(-48 * time.Hour)},
		{ID: "superseded", LastError: "superseded", DeadAt: now.Add(-2 * time.Hour)},
	}}
	if err := pruneDeadQueuedNudges("", &state, nil, now, noMaintenanceDeadline()); err != nil {
		t.Fatal(err)
	}
	if len(state.Dead) != 3 || state.Dead[0].ID != "unresolved" || state.Dead[1].ID != "recent-replay" || state.Dead[2].ID != "recent-dismissal" {
		t.Fatalf("disposed items outlived retention or unresolved item vanished: %+v", state.Dead)
	}
	if err := pruneDeadQueuedNudges("", &state, nil, now.Add(time.Hour), noMaintenanceDeadline()); err != nil {
		t.Fatal(err)
	}
	if len(state.Dead) != 1 || state.Dead[0].ID != "unresolved" {
		t.Fatalf("recent receipts were retained forever: %+v", state.Dead)
	}
}

type nudgeReplayBoundaryClock struct{ now time.Time }

func (c *nudgeReplayBoundaryClock) Now() time.Time {
	now := c.now
	c.now = c.now.Add(2 * time.Nanosecond)
	return now
}

func TestNudgeReplayAtCapUsesOneTransactionTime(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	dead := queuedNudge{ID: "n-boundary", Agent: "worker", Message: "last moment recovery", DeadAt: now.Add(-nudgequeue.DeadLetterRetention + time.Nanosecond)}
	state := nudgeQueueState{Dead: []queuedNudge{dead}}
	if err := nudgequeue.WithState(dir, func(s *nudgequeue.State) error { *s = state; return nil }); err != nil {
		t.Fatal(err)
	}
	replay, err := nudgequeue.PrepareReplay(&state, dead.ID, "n-replay", now, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	oldNotify, oldWriter := nudgeDeadLetterLossNotify, nudgeWarningWriter
	t.Cleanup(func() { nudgeDeadLetterLossNotify, nudgeWarningWriter = oldNotify, oldWriter })
	calls := 0
	nudgeDeadLetterLossNotify = func(string, queuedNudge, io.Writer) error { calls++; return nil }
	var warnings bytes.Buffer
	nudgeWarningWriter = &warnings
	if err := enqueueQueuedNudgeWithStoreAndClock(dir, beads.NudgesStore{Store: beads.NewMemStore()}, replay, &nudgeReplayBoundaryClock{now}); err != nil {
		t.Fatal(err)
	}
	state, err = nudgequeue.LoadState(dir)
	if err != nil || len(state.Pending) != 1 || len(state.Dead) != 1 || calls != 0 || warnings.Len() != 0 {
		t.Fatalf("successful replay reported lost: state=%+v err=%v calls=%d warnings=%s", state, err, calls, &warnings)
	}
}

// countingNudgeLookupStore counts the shadow reads a maintenance pass makes.
type countingNudgeLookupStore struct {
	*beads.MemStore
	lookups []string
	fail    map[string]bool
}

func (s *countingNudgeLookupStore) List(q beads.ListQuery) ([]beads.Bead, error) {
	id := strings.TrimPrefix(q.Label, "nudge:")
	s.lookups = append(s.lookups, id)
	if s.fail[id] {
		return nil, errors.New("shadow lookup unavailable")
	}
	return s.MemStore.List(q)
}

// TestSettledDeadLetterShadowIsReadOnce pins the cost of a dead letter that
// waits out its seven days: once a pass has seen its shadow bead closed, later
// passes leave the bead alone. Every enqueue, claim and release runs this pass
// with the queue locked, so a read per dead letter per pass is what made
// senders time out on the lock.
func TestSettledDeadLetterShadowIsReadOnce(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	store := &countingNudgeLookupStore{MemStore: beads.NewMemStore(), fail: map[string]bool{"unread": true}}
	nudges := beads.NudgesStore{Store: store}
	state := nudgeQueueState{}
	for _, id := range []string{"closed", "open", "unread"} {
		item := newQueuedNudgeWithOptions("worker", "text", "session", now.Add(-time.Hour), queuedNudgeOptions{ID: id})
		beadID, _, err := ensureQueuedNudgeBead(nudges, item)
		if err != nil && !store.fail[id] {
			t.Fatal(err)
		}
		if beadID == "" {
			beadID = "shadow-" + id
		}
		item.BeadID, item.DeadAt, item.LastError = beadID, now.Add(-time.Minute), "expired"
		if id == "closed" {
			if err := nudgeFrontDoor(nudges).Terminalize(item, "expired", "expired", "", now); err != nil {
				t.Fatal(err)
			}
		}
		state.Dead = append(state.Dead, item)
	}
	pass := func(at time.Time) []string {
		t.Helper()
		store.lookups = nil
		if err := pruneDeadQueuedNudges("", &state, nudgeFrontDoor(nudges), at, noMaintenanceDeadline()); err != nil {
			t.Fatal(err)
		}
		// Every pass ends in a queue write and the next begins with a read.
		data, err := json.Marshal(state)
		if err != nil {
			t.Fatal(err)
		}
		state = nudgeQueueState{}
		if err := json.Unmarshal(data, &state); err != nil {
			t.Fatal(err)
		}
		slices.Sort(store.lookups)
		return slices.Compact(store.lookups)
	}

	if got := pass(now); !slices.Equal(got, []string{"closed", "open", "unread"}) {
		t.Fatalf("first pass read %v, want every shadow", got)
	}
	if got := pass(now.Add(time.Minute)); !slices.Equal(got, []string{"unread"}) {
		t.Fatalf("second pass read %v, want only the shadow no pass has settled", got)
	}
	if len(state.Dead) != 3 {
		t.Fatalf("dead letters = %+v, want all three kept for recovery", state.Dead)
	}
	// Past its recovery window a settled dead letter goes without a read.
	if got := pass(now.Add(nudgequeue.DeadLetterRetention + time.Hour)); !slices.Equal(got, []string{"unread"}) {
		t.Fatalf("pass at the cap read %v, want only the unsettled shadow", got)
	}
	if len(state.Dead) != 0 || len(state.Tombstones) != 1 || state.Tombstones[0].ID != "unread" {
		t.Fatalf("at the cap: dead=%+v tombstones=%+v, want one repair kept", state.Dead, state.Tombstones)
	}
}

// deadWaitReminder is a session held by one wait whose reminder nobody took.
type deadWaitReminder struct {
	dir       string
	store     *failingTerminalNudgeStore
	nudges    beads.NudgesStore
	sessFront *session.Store
	wait      session.WaitInfo
	id        string
	clk       *clock.Fake
	warnings  bytes.Buffer
}

func newDeadWaitReminder(t *testing.T, waitState string, markers map[string]string) *deadWaitReminder {
	t.Helper()
	store := &failingTerminalNudgeStore{MemStore: beads.NewMemStore()}
	r := &deadWaitReminder{
		dir: t.TempDir(), store: store, nudges: beads.NudgesStore{Store: store},
		clk: &clock.Fake{Time: time.Date(2026, 3, 2, 4, 5, 6, 0, time.UTC)},
	}
	r.sessFront = cliSessionFrontDoor(store, nil, r.dir)
	oldWriter, oldNotify, oldLoss, oldOpen := nudgeWarningWriter, nudgeDeadLetterNotify, nudgeDeadLetterLossNotify, openNudgeWorkStore
	t.Cleanup(func() {
		nudgeWarningWriter, nudgeDeadLetterNotify, nudgeDeadLetterLossNotify, openNudgeWorkStore = oldWriter, oldNotify, oldLoss, oldOpen
	})
	noMail := func(string, queuedNudge, io.Writer) error { return nil }
	nudgeWarningWriter, nudgeDeadLetterNotify, nudgeDeadLetterLossNotify = &r.warnings, noMail, noMail
	openNudgeWorkStore = func(string, string) (beads.Store, error) { return store, nil }

	metadata := map[string]string{"session_name": "worker", "agent_name": "worker", "continuation_epoch": "1", "state": "awake"}
	for key, value := range markers {
		metadata[key] = value
	}
	owner, err := store.Create(beads.Bead{Type: sessionBeadType, Labels: []string{sessionBeadLabel}, Metadata: metadata})
	if err != nil {
		t.Fatal(err)
	}
	r.wait = r.addWait(t, owner.ID, waitState)
	r.id = waitNudgeID(r.wait)
	item := newQueuedNudgeWithOptions("worker", "the wait is over", "wait", r.clk.Now(), queuedNudgeOptions{
		ID: r.id, SessionID: owner.ID, ContinuationEpoch: "1", Reference: &nudgeReference{Kind: "bead", ID: r.wait.ID},
	})
	if err := enqueueQueuedNudgeWithStoreAndClock(r.dir, r.nudges, item, r.clk); err != nil {
		t.Fatal(err)
	}
	return r
}

func (r *deadWaitReminder) addWait(t *testing.T, sessionID, state string) session.WaitInfo {
	t.Helper()
	b, err := r.store.Create(beads.Bead{
		Type: waitBeadType, Labels: []string{waitBeadLabel, "session:" + sessionID},
		Metadata: map[string]string{
			"session_id": sessionID, "session_name": "worker", "state": state, "registered_epoch": "1", "delivery_attempt": "1",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return session.WaitInfoFromBead(b)
}

// tidy is the queue's own pass, which asks no store.
func (r *deadWaitReminder) tidy(t *testing.T) {
	t.Helper()
	if err := withNudgeQueueState(r.dir, func(state *nudgeQueueState) error {
		return tidyNudgeQueue(r.dir, state, r.clk.Now(), r.clk.Now().Add(nudgeEnqueueMaintenanceBudget), r.clk)
	}); err != nil {
		t.Fatal(err)
	}
}

func (r *deadWaitReminder) repair() error {
	return repairNudgeShadows(r.dir, func() *nudgequeue.Store { return nudgeFrontDoor(r.nudges) }, r.clk.Now(), r.clk)
}

// loseRecord lets the reminder expire, leaves it to no repair for seven days and
// deletes its record: what is left of it is a tombstone.
func (r *deadWaitReminder) loseRecord(t *testing.T) {
	t.Helper()
	r.clk.Advance(defaultQueuedNudgeTTL)
	r.tidy(t)
	r.clk.Advance(nudgequeue.DeadLetterRetention)
	r.tidy(t)
	state, err := nudgequeue.LoadState(r.dir)
	if err != nil {
		t.Fatal(err)
	}
	tombstone, ok := state.Tombstone(r.id)
	if !ok || !tombstone.RepairPending {
		t.Fatalf("the reminder left no tombstone to repair: %+v", state)
	}
	if err := r.store.Delete(tombstone.BeadID); err != nil {
		t.Fatal(err)
	}
}

// expireWithRecord lets the reminder expire and the repair close its record.
func (r *deadWaitReminder) expireWithRecord(t *testing.T) {
	t.Helper()
	r.clk.Advance(defaultQueuedNudgeTTL)
	r.tidy(t)
	if err := r.repair(); err != nil {
		t.Fatal(err)
	}
	shadow, found, err := nudgeFrontDoor(r.nudges).FindIncludingTerminal(r.id)
	if err != nil || !found || shadow.State != "expired" || shadow.Open {
		t.Fatalf("the repair did not close the reminder's record: %+v found=%t err=%v", shadow, found, err)
	}
}

// expireWithoutRecordID is expireWithRecord for a reminder whose queue entry
// names no record.
func (r *deadWaitReminder) expireWithoutRecordID(t *testing.T) {
	t.Helper()
	if err := nudgequeue.WithState(r.dir, func(state *nudgeQueueState) error {
		state.Pending[0].BeadID = ""
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	r.expireWithRecord(t)
}

func (r *deadWaitReminder) prepareWaits() error {
	_, err := prepareWaitWakeStateWithSnapshot(r.dir, r.sessFront, r.store, r.nudges, r.clk.Now(), nil)
	return err
}

func (r *deadWaitReminder) dispatchWaits() error {
	return dispatchReadyWaitNudgesWithSnapshot(r.dir, nil, r.sessFront, r.nudges, r.clk.Now(), nil)
}

// lines returns what pass wrote on the warning output, one entry for each line.
func (r *deadWaitReminder) lines(t *testing.T, pass func() error) []string {
	t.Helper()
	r.warnings.Reset()
	if err := pass(); err != nil {
		t.Fatal(err)
	}
	return slices.Collect(strings.Lines(r.warnings.String()))
}

func (r *deadWaitReminder) requireEnd(t *testing.T, wantMarkers map[string]string) {
	t.Helper()
	wait, err := r.store.Get(r.wait.ID)
	if err != nil || wait.Status != "closed" || wait.Metadata["state"] != waitStateFailed ||
		wait.Metadata["nudge_id"] != r.id || wait.Metadata["last_error"] != "expired" {
		t.Errorf("wait: status %q, metadata %v (%v); want it failed by its reminder", wait.Status, wait.Metadata, err)
	}
	owner, err := r.store.Get(r.wait.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"wait_hold", "sleep_intent", "sleep_reason"} {
		if got := owner.Metadata[key]; got != wantMarkers[key] {
			t.Errorf("session's %s = %q, want %q", key, got, wantMarkers[key])
		}
	}
}

func heldByWait() map[string]string {
	return map[string]string{"wait_hold": "true", "sleep_intent": "wait-hold", "sleep_reason": "wait-hold"}
}

// The repair of a tombstone ends the hold of the wait it belongs to. No copy of
// the markers is kept, so its line is what says whose they were.
func TestNudgeTombstoneRepairNamesTheHoldItCleared(t *testing.T) {
	operatorHold := map[string]string{"wait_hold": "true", "sleep_intent": "user-hold", "sleep_reason": "wait-hold"}
	for _, tc := range []struct {
		name        string
		waitState   string
		markers     map[string]string
		anotherWait bool
		wantReason  string
		wantCleared string
		wantMarkers map[string]string
	}{
		{name: "ended wait", waitState: waitStateFailed, markers: heldByWait(), wantReason: "terminal wait reference", wantCleared: ": cleared wait_hold, sleep_intent, sleep_reason"},
		{name: "open wait at the ceiling", waitState: waitStatePending, markers: heldByWait(), wantReason: "seven-day missing-shadow ceiling; wait finalized", wantCleared: ": cleared wait_hold, sleep_intent, sleep_reason"},
		{name: "ended wait, another open", waitState: waitStateFailed, markers: heldByWait(), anotherWait: true, wantReason: "terminal wait reference", wantMarkers: heldByWait()},
		{name: "open wait at the ceiling, another open", waitState: waitStatePending, markers: heldByWait(), anotherWait: true, wantReason: "seven-day missing-shadow ceiling; wait finalized", wantMarkers: heldByWait()},
		{name: "ended wait, another's sleep marker", waitState: waitStateFailed, markers: operatorHold, wantReason: "terminal wait reference", wantCleared: ": cleared wait_hold, sleep_reason", wantMarkers: map[string]string{"sleep_intent": "user-hold"}},
		{name: "ended wait, no markers", waitState: waitStateFailed, wantReason: "terminal wait reference"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newDeadWaitReminder(t, waitStatePending, tc.markers)
			if tc.anotherWait {
				r.addWait(t, r.wait.SessionID, waitStatePending)
			}
			if tc.waitState == waitStateFailed {
				if err := r.sessFront.FailWaitFromNudge(r.wait.ID, r.clk.Now(), r.id, "expired", ""); err != nil {
					t.Fatal(err)
				}
			}
			r.loseRecord(t)
			if tc.waitState == waitStatePending {
				if early := r.lines(t, r.repair); len(early) != 0 {
					t.Errorf("lines before the ceiling: %q", early)
				}
				r.clk.Advance(nudgequeue.DeadLetterRetention)
			}
			got := r.lines(t, r.repair)
			want := fmt.Sprintf("gc nudge: tombstone %q repaired: %s; session %q%s\n", r.id, tc.wantReason, r.wait.SessionID, tc.wantCleared)
			if len(got) != 1 || got[0] != want {
				t.Errorf("lines of the repair:\n got %q\nwant %q", got, want)
			}
			r.requireEnd(t, tc.wantMarkers)
		})
	}
}

// A clear the store refused is not told as done; the pass that does it tells it.
func TestNudgeTombstoneRepairTellsNoHoldItCouldNotClear(t *testing.T) {
	r := newDeadWaitReminder(t, waitStatePending, heldByWait())
	r.loseRecord(t)
	r.clk.Advance(nudgequeue.DeadLetterRetention)
	r.store.failID = r.wait.SessionID
	if got := r.lines(t, r.repair); len(got) != 1 || !strings.Contains(got[0], "retaining terminal intent") || strings.Contains(got[0], "cleared") {
		t.Errorf("lines of the refused clear: %q", got)
	}
	r.requireEnd(t, heldByWait())
	r.store.failID = ""
	want := fmt.Sprintf("gc nudge: tombstone %q repaired: terminal wait reference; session %q: cleared wait_hold, sleep_intent, sleep_reason\n", r.id, r.wait.SessionID)
	if got := r.lines(t, r.repair); len(got) != 1 || got[0] != want {
		t.Errorf("lines of the next repair:\n got %q\nwant %q", got, want)
	}
	r.requireEnd(t, nil)
}

// The wait loop fails a ready wait whose reminder is dead and ends its hold. The
// line is the only trace: a reminder with a record leaves no tombstone.
func TestDeadReminderFailsItsWaitAndNamesTheHoldItCleared(t *testing.T) {
	kills := []struct {
		name string
		kill func(*deadWaitReminder, *testing.T)
	}{
		{"tombstone", (*deadWaitReminder).loseRecord},
		{"queued without a record id", (*deadWaitReminder).expireWithoutRecordID},
		{"with its record", (*deadWaitReminder).expireWithRecord},
	}
	loops := []struct {
		name string
		pass func(*deadWaitReminder) error
	}{
		{"prepare", (*deadWaitReminder).prepareWaits},
		{"dispatch", (*deadWaitReminder).dispatchWaits},
	}
	for _, tc := range []struct {
		name        string
		markers     map[string]string
		anotherWait bool
		wantCleared string
		wantMarkers map[string]string
	}{
		{name: "held", markers: heldByWait(), wantCleared: "wait_hold, sleep_intent, sleep_reason"},
		{name: "another wait open", markers: heldByWait(), anotherWait: true, wantMarkers: heldByWait()},
		{name: "no markers"},
		{name: "operator's sleep marker", markers: map[string]string{"wait_hold": "true", "sleep_intent": "user-hold"}, wantCleared: "wait_hold, sleep_intent"},
		{name: "asleep for another reason", markers: map[string]string{"wait_hold": "true", "sleep_reason": "idle-timeout"}, wantCleared: "wait_hold", wantMarkers: map[string]string{"sleep_reason": "idle-timeout"}},
	} {
		for _, kill := range kills {
			for _, loop := range loops {
				t.Run(tc.name+"/"+kill.name+"/"+loop.name, func(t *testing.T) {
					r := newDeadWaitReminder(t, waitStateReady, tc.markers)
					if tc.anotherWait {
						r.addWait(t, r.wait.SessionID, waitStatePending)
					}
					kill.kill(r, t)
					var want []string
					if tc.wantCleared != "" {
						want = []string{fmt.Sprintf("gc wait: wait %q failed, its reminder is dead; session %q: cleared %s\n", r.wait.ID, r.wait.SessionID, tc.wantCleared)}
					}
					if got := r.lines(t, func() error { return loop.pass(r) }); !slices.Equal(got, want) {
						t.Errorf("lines of the wait loop:\n got %q\nwant %q", got, want)
					}
					r.requireEnd(t, tc.wantMarkers)
					if again := r.lines(t, func() error { return loop.pass(r) }); len(again) != 0 {
						t.Errorf("the next pass wrote %q", again)
					}
				})
			}
		}
	}
}

// Only a dead reminder has a line: a delivered one ends its wait and the hold as
// ordered, and a clear the store refused did not happen.
func TestWaitLoopTellsNoOtherHold(t *testing.T) {
	for name, deliver := range map[string]func(*deadWaitReminder) error{
		"delivered by its record": func(r *deadWaitReminder) error {
			return nudgeFrontDoor(r.nudges).Terminalize(queuedNudge{ID: r.id}, "injected", "", "", r.clk.Now())
		},
		"delivered by the queue": func(r *deadWaitReminder) error {
			return nudgequeue.WithState(r.dir, func(state *nudgeQueueState) error {
				state.OweDeliveredShadows([]nudgequeue.DeliveredShadow{{ID: r.id, Outcome: "injected", DeliveredAt: r.clk.Now()}})
				return nil
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newDeadWaitReminder(t, waitStateReady, heldByWait())
			if err := deliver(r); err != nil {
				t.Fatal(err)
			}
			if got := r.lines(t, r.prepareWaits); len(got) != 0 {
				t.Errorf("lines for a delivered reminder: %q", got)
			}
			if wait, err := r.sessFront.GetWait(r.wait.ID); err != nil || wait.State != waitStateClosed {
				t.Errorf("the delivered reminder left its wait %q (%v)", wait.State, err)
			}
			owner, err := r.store.Get(r.wait.SessionID)
			if err != nil || owner.Metadata["wait_hold"] != "" {
				t.Errorf("the delivered reminder left the session held: %v (%v)", owner.Metadata, err)
			}
		})
	}
	t.Run("clear refused", func(t *testing.T) {
		r := newDeadWaitReminder(t, waitStateReady, heldByWait())
		r.expireWithRecord(t)
		r.store.failID = r.wait.SessionID
		r.warnings.Reset()
		if err := r.prepareWaits(); err == nil {
			t.Error("the refused clear was not returned")
		}
		if r.warnings.Len() != 0 {
			t.Errorf("lines for a clear that failed: %q", r.warnings.String())
		}
		r.requireEnd(t, heldByWait())
	})
}
