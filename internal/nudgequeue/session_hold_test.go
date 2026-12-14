package nudgequeue

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

func heldState(t *testing.T, dir string) State {
	t.Helper()
	state, err := LoadState(dir)
	if err != nil {
		t.Fatal(err)
	}
	return state
}

func TestSessionHoldPersistsAndOrdersDeliveries(t *testing.T) {
	dir := t.TempDir()
	now := time.Now().UTC()
	if err := SetSessionHold(dir, "target", "unavailable", now); err != nil {
		t.Fatal(err)
	}
	for _, source := range []string{"session", "chat", "order"} {
		item := HeldDelivery{SessionID: "target", Source: source, Message: source, CreatedAt: now}
		if held, err := HoldDelivery(dir, item); !held || err != nil {
			t.Fatalf("hold %s: %t, %v", source, held, err)
		}
		item.SessionID = "other"
		if held, err := HoldDelivery(dir, item); held || err != nil {
			t.Fatalf("other session: %t, %v", held, err)
		}
	}
	if err := SetSessionHold(dir, "target", "still unavailable", now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	// Read a fresh snapshot, as a new process would.
	state := heldState(t, dir)
	h := state.SessionHolds["target"]
	if h == nil || !h.Since.Equal(now) || h.Reason != "still unavailable" || len(h.Pending) != 3 {
		t.Fatalf("reloaded hold = %+v", h)
	}
	state.Pending = []Item{{SessionID: "target", ID: "already-queued"}}
	if got := ClaimDueBatch(&state, now.Add(72*time.Hour), time.Minute, func(Item) bool { return true }); len(got) != 0 {
		t.Fatalf("ordinary dispatcher bypassed hold: %+v", got)
	}
	refused := errors.New("turn refused")
	release := now.Add(2 * time.Hour)
	err := ReleaseSessionHold(dir, "target", release, func(turn ReplayTurn) error {
		if !turn.Header || !strings.Contains(turn.Message, now.Format(time.RFC3339)) ||
			!strings.Contains(turn.Message, release.Format(time.RFC3339)) || !strings.Contains(turn.Message, "3 held") {
			t.Fatalf("first turn = %+v", turn)
		}
		return refused
	})
	if !errors.Is(err, refused) || len(heldState(t, dir).SessionHolds["target"].Pending) != 3 {
		t.Fatalf("refused header must preserve every item: %v", err)
	}
	var turns []string
	err = ReleaseSessionHold(dir, "target", release, func(turn ReplayTurn) error {
		if turn.Header {
			turns = append(turns, "header")
		} else {
			turns = append(turns, turn.Message)
		}
		return nil
	})
	if err != nil || !slices.Equal(turns, []string{"header", "session", "chat", "order"}) {
		t.Fatalf("turns = %q, err = %v", turns, err)
	}
	state = heldState(t, dir)
	if state.SessionHolds["target"] != nil || len(state.HoldHistory) != 3 {
		t.Fatalf("after release: %+v", state)
	}
}

func TestSessionHoldReplayBoundsAndRetention(t *testing.T) {
	dir := t.TempDir()
	now := time.Now().UTC()
	if err := SetSessionHold(dir, "target", "offline", now.Add(-72*time.Hour)); err != nil {
		t.Fatal(err)
	}
	add := func(source, key, text string, age time.Duration) {
		t.Helper()
		item := HeldDelivery{SessionID: "target", Source: source, Key: key, Message: text, CreatedAt: now.Add(-age)}
		if held, err := HoldDelivery(dir, item); err != nil || !held {
			t.Fatalf("hold %s: %v, %t", text, err, held)
		}
	}
	add("chat", "old", "expired", 48*time.Hour+time.Nanosecond)
	add("chat", "exact", "boundary", 48*time.Hour)
	for _, source := range []string{"order", "session"} {
		add(source, "key", "first", time.Hour)
		add(source, "key", "last "+source, time.Hour)
	}
	for i := range 50 {
		add("chat", "", fmt.Sprint(i), 0)
	}
	var turns []string
	if err := ReleaseSessionHold(dir, "target", now, func(turn ReplayTurn) error {
		turns = append(turns, turn.Message)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(turns) != 50 || !slices.Equal(turns[1:4], []string{"boundary", "last order", "last session"}) || turns[49] != "45" {
		t.Fatalf("turns = %q", turns)
	}
	for _, summary := range []string{"chat: 4 over limit", "chat: 1 older than 48h", "order: 1 superseded", "session: 1 superseded"} {
		if !strings.Contains(turns[0], summary) {
			t.Errorf("missing %q in %q", summary, turns[0])
		}
	}
	history := heldState(t, dir).HoldHistory
	if len(history) != 56 {
		t.Fatalf("retained %d records", len(history))
	}
	for i, item := range history {
		if item.CreatedAt.IsZero() || item.Message == "" || item.Source == "" || item.SessionID != "target" {
			t.Fatalf("incomplete record: %+v", item)
		}
		if i == 0 || i == 2 || i == 4 || i >= 52 {
			if item.Outcome != "listed" || item.Reason == "" || i < 52 && item.Key == "" {
				t.Errorf("missing disposition: %+v", item)
			}
		} else if item.Outcome != "replayed" {
			t.Errorf("unexpected disposition: %+v", item)
		}
	}
}

func TestSessionHoldRefusedEmptyHeaderKeepsHold(t *testing.T) {
	dir := t.TempDir()
	now := time.Now().UTC()
	if err := SetSessionHold(dir, "target", "offline", now); err != nil {
		t.Fatal(err)
	}
	err := ReleaseSessionHold(dir, "target", now, func(ReplayTurn) error { return errors.New("refused") })
	if err == nil || heldState(t, dir).SessionHolds["target"] == nil {
		t.Fatalf("refused empty header released session: %v", err)
	}
}

func TestSessionHoldReleaseCheckpoint(t *testing.T) {
	dir := t.TempDir()
	now := time.Now().UTC()
	if err := SetSessionHold(dir, "target", "offline", now); err != nil {
		t.Fatal(err)
	}
	add := func(text string) {
		t.Helper()
		if held, err := HoldDelivery(dir, HeldDelivery{SessionID: "target", Source: "chat", Message: text, CreatedAt: now}); !held || err != nil {
			t.Fatalf("capture %q: %t, %v", text, held, err)
		}
	}
	add("one")
	add("two")
	err := ReleaseSessionHold(dir, "target", now, func(turn ReplayTurn) error {
		switch {
		case turn.Header:
			add("three")
			if err := ReleaseSessionHold(dir, "target", now, func(ReplayTurn) error {
				t.Fatal("concurrent replay")
				return nil
			}); err == nil {
				t.Fatal("second release succeeded")
			}
		case turn.Message == "two":
			return errors.New("lost idle signal")
		}
		return nil
	})
	state := heldState(t, dir)
	pending := state.SessionHolds["target"].Pending
	if err == nil || len(pending) != 2 || pending[0].Message != "two" || pending[1].Message != "three" ||
		len(state.HoldHistory) != 1 || state.HoldHistory[0].Message != "one" {
		t.Fatalf("interrupted release: %+v, %v", state, err)
	}
}
