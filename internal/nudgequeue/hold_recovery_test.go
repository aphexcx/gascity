package nudgequeue

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestHoldRecoversDeliveredItemsOnceInArrivalOrder(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 1, 3, 10, 0, 0, 0, time.UTC)
	answer := now.Add(-time.Minute)
	const target = "test-session"
	if err := WithState(dir, func(state *State) error {
		for _, tc := range []struct {
			id, session, source, outcome string
			arrived, delivered           time.Duration
		}{
			{"before", target, "session", "injected", -90, -61},
			{"at-answer", target, "session", "injected", -84, -60},
			{"paste", target, "chat", "delivered", -40, -39},
			{"hook", target, "session", "accepted_for_injection", -70, -32},
			{"other", "other-session", "session", "injected", -30, -25},
			{"mail", target, "mail", "injected", -27, -24},
			{"unobserved", target, "session", "injected_unobserved", -25, -22},
			{"plain", target, "session", "injected", -15, -10},
		} {
			state.RecordDelivery(HeldDelivery{
				Message: tc.id, SessionID: tc.session, Source: tc.source, Outcome: tc.outcome,
				CreatedAt: now.Add(tc.arrived * time.Second), DeliveredAt: now.Add(tc.delivered * time.Second),
			})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := SetSessionHold(dir, target, "offline", now); err != nil {
		t.Fatal(err)
	}
	if held, err := HoldDelivery(dir, HeldDelivery{SessionID: target, Message: "during", CreatedAt: now}); !held || err != nil {
		t.Fatalf("held = %t, err = %v", held, err)
	}
	for range 2 {
		if err := SetSessionHoldWithRecovery(dir, target, "offline", now, answer); err != nil {
			t.Fatal(err)
		}
	}
	state := heldState(t, dir)
	var messages []string
	for i, item := range state.SessionHolds[target].Pending {
		messages = append(messages, item.Message)
		if i < 3 && item.Outcome != "re-queued" {
			t.Errorf("missing re-queued mark on %+v", item)
		}
	}
	if !slices.Equal(messages, []string{"hook", "paste", "plain", "during"}) {
		t.Errorf("recovered %v, want hook, paste, plain, during", messages)
	}
	var marked int
	for _, d := range state.Deliveries {
		if !d.RequeuedAt.IsZero() {
			marked++
		}
	}
	if marked != 3 {
		t.Errorf("got %d receipts marked re-queued, want 3", marked)
	}
}

func TestDeliveryReceiptsSurviveOlderQueueWriter(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 1, 3, 10, 0, 0, 0, time.UTC)
	cutoff := now.Add(-time.Minute)
	receipts := []HeldDelivery{
		{SessionID: "paused", Source: "session", Message: "nudge", Outcome: "injected", CreatedAt: cutoff, DeliveredAt: now},
		{SessionID: "live", Source: "chat", Message: "paste", Outcome: "delivered", CreatedAt: cutoff, DeliveredAt: now},
	}
	if err := WithState(dir, func(s *State) error {
		for _, d := range receipts {
			s.RecordDelivery(d)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := SetSessionHoldWithRecovery(dir, "paused", "offline", now, cutoff); err != nil {
		t.Fatal(err)
	}
	receipts[0].RequeuedAt = now
	if got := heldState(t, dir).Deliveries; !slices.Equal(got, receipts) {
		t.Fatalf("before queue rewrite: receipts = %+v, want %+v", got, receipts)
	}
	data := rewriteQueueAsOlderWriter(t, dir)
	if strings.Contains(string(data), `"deliveries"`) {
		t.Error("queue file contains delivery receipts")
	}
	if got := heldState(t, dir).Deliveries; !slices.Equal(got, receipts) {
		t.Errorf("after queue rewrite: receipts = %+v, want %+v", got, receipts)
	}
	later := now.Add(time.Minute)
	for _, d := range receipts {
		if err := SetSessionHoldWithRecovery(dir, d.SessionID, "offline", later, cutoff); err != nil {
			t.Fatal(err)
		}
	}
	receipts[1].RequeuedAt = later
	state := heldState(t, dir)
	if !slices.Equal(state.Deliveries, receipts) {
		t.Errorf("after recovery: receipts = %+v, want %+v", state.Deliveries, receipts)
	}
	for _, d := range receipts {
		d.Outcome = "re-queued"
		if got := state.SessionHolds[d.SessionID].Pending; !slices.Equal(got, []HeldDelivery{d}) {
			t.Errorf("pending for %q = %+v, want one copy of %+v", d.SessionID, got, d)
		}
	}
}

func TestHoldRecoveryPreservesOlderReceiptsOutsideActiveQueue(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 1, 3, 10, 0, 0, 0, time.UTC)
	old := HeldDelivery{
		SessionID: "target", Message: "original", Source: "session", Key: "example",
		CreatedAt: now.Add(-51 * time.Hour), DeliveredAt: now.Add(-50 * time.Hour),
		RequeuedAt: now.Add(-49 * time.Hour), Outcome: "injected",
	}
	for _, d := range []HeldDelivery{old, {SessionID: "target", Message: "recent", DeliveredAt: now, Outcome: "injected"}} {
		if err := WithState(dir, func(s *State) error {
			s.RecordDelivery(d)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if got := heldState(t, dir).Deliveries; len(got) != 1 || got[0].Message != "recent" {
		t.Fatalf("active receipts = %+v", got)
	}
	files, err := filepath.Glob(filepath.Join(filepath.Dir(StatePath(dir)), "receipts", "*.json"))
	if err != nil || len(files) != 1 {
		t.Fatalf("receipt archives = %v, %v", files, err)
	}
	data, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	var archived []HeldDelivery
	if err := json.Unmarshal(data, &archived); err != nil || !slices.Equal(archived, []HeldDelivery{old}) {
		t.Fatalf("archived receipts = %+v, %v", archived, err)
	}
}

func TestHoldRecoveryWindow(t *testing.T) {
	now := time.Date(2026, 1, 3, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name        string
		start, edge time.Time
	}{
		{"no answer since start", now.Add(-time.Hour), now.Add(-time.Hour)},
		{"48 hour bound", now.Add(-72 * time.Hour), now.Add(-48 * time.Hour)},
		{"unreadable transcript", time.Time{}, now.Add(-time.Hour)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := WithState(dir, func(state *State) error {
				for i := range 52 {
					at := tc.edge.Add(time.Duration(2*i-1) * time.Second)
					state.RecordDelivery(HeldDelivery{
						SessionID: "target", Source: "session", Message: "payload", Outcome: "injected", CreatedAt: at, DeliveredAt: at,
					})
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := SetSessionHoldWithRecovery(dir, "target", "offline", now, tc.start); err != nil {
				t.Fatal(err)
			}
			h := heldState(t, dir).SessionHolds["target"]
			header, plan := planRelease(h, now)
			if tc.start.IsZero() {
				if len(plan) != 0 || !strings.Contains(header, "transcript unavailable") {
					t.Fatalf("want only a diagnostic header, got %q and %d items", header, len(plan))
				}
				return
			}
			if len(plan) != 51 || !plan[0].CreatedAt.After(tc.edge) || !strings.Contains(header, "session: 2 over limit") {
				t.Fatalf("window or cap violated: %s", header)
			}
		})
	}
}
