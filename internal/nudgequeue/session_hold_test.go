package nudgequeue

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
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

func TestSessionHoldSurvivesOlderQueueWriter(t *testing.T) {
	dir, now := t.TempDir(), time.Now().UTC()
	for _, id := range []string{"released", "paused", "other"} {
		if err := SetSessionHold(dir, id, "maintenance", now); err != nil {
			t.Fatal(err)
		}
		for _, text := range []string{"one", "two"} {
			item := HeldDelivery{SessionID: id, Source: "chat", Message: text, Key: text, CreatedAt: now}
			if held, err := HoldDelivery(dir, item); !held || err != nil {
				t.Fatalf("hold %q: %t, %v", text, held, err)
			}
		}
	}
	if err := ReleaseSessionHold(dir, "released", now, func(ReplayTurn) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := WithState(dir, func(s *State) error {
		s.Pending = []Item{{ID: "ordinary"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	before := heldState(t, dir)
	if len(before.SessionHolds) != 2 || len(before.HoldHistory) != 2 {
		t.Fatalf("before rewrite: %+v", before)
	}
	data := rewriteQueueAsOlderWriter(t, dir)
	after := heldState(t, dir)
	if len(after.Pending) != 2 || !reflect.DeepEqual(before.SessionHolds, after.SessionHolds) || !reflect.DeepEqual(before.HoldHistory, after.HoldHistory) {
		t.Errorf("queue rewrite changed held deliveries: %+v", after)
	}
	if strings.Contains(string(data), "session_holds") || strings.Contains(string(data), "hold_history") {
		t.Error("queue file contains hold data")
	}
	records, err := os.ReadFile(filepath.Join(filepath.Dir(StatePath(dir)), "holds.json"))
	if err != nil {
		t.Fatal(err)
	}
	var history struct {
		Released []struct {
			SessionID  string    `json:"session_id"`
			Since      time.Time `json:"since"`
			Reason     string    `json:"reason"`
			ReleasedAt time.Time `json:"released_at"`
		} `json:"released_holds"`
	}
	if err := json.Unmarshal(records, &history); err != nil {
		t.Fatal(err)
	}
	if len(history.Released) != 1 {
		t.Fatalf("hold history = %+v", history.Released)
	}
	record := history.Released[0]
	if record.SessionID != "released" || !record.Since.Equal(now) || record.Reason != "maintenance" || record.ReleasedAt.Before(now) || record.ReleasedAt.After(time.Now()) {
		t.Fatalf("released hold = %+v", record)
	}
}

// An older writer round-trips only the queue fields it knows.
func rewriteQueueAsOlderWriter(t *testing.T, dir string) []byte {
	t.Helper()
	data, err := os.ReadFile(StatePath(dir))
	if err != nil {
		t.Fatal(err)
	}
	var queue struct {
		Pending []Item `json:"pending"`
	}
	if err := json.Unmarshal(data, &queue); err != nil {
		t.Fatal(err)
	}
	queue.Pending = append(queue.Pending, Item{ID: "added"})
	updated, err := json.Marshal(queue)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(StatePath(dir), updated, 0o600); err != nil {
		t.Fatal(err)
	}
	return data
}

func TestSessionHoldReplayAfterCheckpointFailure(t *testing.T) {
	dir, now := t.TempDir(), time.Now().UTC()
	if err := SetSessionHold(dir, "target", "paused", now); err != nil {
		t.Fatal(err)
	}
	item := HeldDelivery{SessionID: "target", Source: "chat", Message: "payload", CreatedAt: now}
	if held, err := HoldDelivery(dir, item); !held || err != nil {
		t.Fatalf("hold: %t, %v", held, err)
	}
	// Make the lock unavailable only after the payload has been sent.
	lock := LockPath(dir)
	err := ReleaseSessionHold(dir, "target", now, func(turn ReplayTurn) error {
		if !turn.Header {
			if err := os.Rename(lock, lock+".saved"); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(lock, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		return nil
	})
	if err == nil {
		t.Fatal("checkpoint failure was not reported")
	}
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(lock+".saved", lock); err != nil {
		t.Fatal(err)
	}
	if err := WithState(dir, func(s *State) error {
		s.SessionHolds["target"].LeaseUntil = now.Add(-time.Hour)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := ReleaseSessionHold(dir, "target", now, func(turn ReplayTurn) error {
		if !turn.Header && (!strings.Contains(turn.Message, "possible repeat") || !strings.Contains(turn.Message, item.Message)) {
			t.Errorf("unmarked retry after failed checkpoint: %q", turn.Message)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	state := heldState(t, dir)
	if len(state.HoldHistory) != 1 || state.HoldHistory[0].Message != item.Message {
		t.Fatalf("original payload missing: %+v", state.HoldHistory)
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

// TestSessionHoldReleaseDropsAWithdrawnDelivery pins that a release goes on past
// a payload its sender withdrew: it leaves the hold and is recorded as not sent,
// with the reason. The sender is told what each payload refers to.
func TestSessionHoldReleaseDropsAWithdrawnDelivery(t *testing.T) {
	dir, now := t.TempDir(), time.Now().UTC()
	if err := SetSessionHold(dir, "target", "paused", now); err != nil {
		t.Fatal(err)
	}
	for _, d := range []HeldDelivery{
		{Message: "gone", Reference: &Reference{Kind: "mail", ID: "m1"}},
		{Message: "stands", Reference: &Reference{Kind: "mail", ID: "m2"}},
		{Message: "refers to nothing"},
		{Message: "gone too", Reference: &Reference{Kind: "mail", ID: "m1"}},
	} {
		d.SessionID, d.Source, d.CreatedAt = "target", "session", now
		if held, err := HoldDelivery(dir, d); !held || err != nil {
			t.Fatalf("hold %q: %t, %v", d.Message, held, err)
		}
	}
	err := ReleaseSessionHold(dir, "target", now, func(turn ReplayTurn) error {
		if !turn.Header && turn.Source != "session" {
			t.Errorf("source of %q = %q, want session", turn.Message, turn.Source)
		}
		if turn.Reference != nil && turn.Reference.ID == "m1" {
			return fmt.Errorf("%w: mail-missing", ErrReplayWithdrawn)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	state := heldState(t, dir)
	if state.SessionHolds["target"] != nil {
		t.Fatalf("the session is still held: %+v", state.SessionHolds["target"])
	}
	var outcomes []string
	for _, d := range state.HoldHistory {
		outcomes = append(outcomes, d.Message+": "+d.Outcome+" "+d.Reason)
	}
	withdrawn := "withdrawn " + ErrReplayWithdrawn.Error() + ": mail-missing"
	if want := []string{"gone: " + withdrawn, "stands: replayed ", "refers to nothing: replayed ", "gone too: " + withdrawn}; !slices.Equal(outcomes, want) {
		t.Fatalf("history = %q, want %q", outcomes, want)
	}
}
