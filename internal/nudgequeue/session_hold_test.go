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

// TestHoldWaitingDuringRelease: a line that waited elsewhere goes to the place of its
// time, also when a release has begun and has sent no line yet.
func TestHoldWaitingDuringRelease(t *testing.T) {
	const id = "s-1"
	now := time.Now()
	line := func(message string, at time.Duration) HeldDelivery {
		return HeldDelivery{SessionID: id, Source: "chat", Key: message, Message: message, CreatedAt: now.Add(at)}
	}
	for _, during := range []bool{false, true} {
		city := t.TempDir()
		if err := SetSessionHold(city, id, "pause", now); err != nil {
			t.Fatal(err)
		}
		if held, err := HoldDelivery(city, line("later", time.Second)); err != nil || !held {
			t.Fatalf("held=%t err=%v", held, err)
		}
		waiting := func() {
			if held, err := HoldWaiting(city, id, []HeldDelivery{line("earlier", 0)}, time.Second); err != nil || !held {
				t.Fatalf("held=%t err=%v", held, err)
			}
		}
		if !during {
			waiting()
		}
		var sent []string
		release := func() {
			err := ReleaseSessionHold(city, id, now, func(turn ReplayTurn) error {
				if turn.Header {
					if during && len(sent) == 0 {
						waiting()
					}
					return nil
				}
				sent = append(sent, turn.Message)
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
		}
		release()
		release() // what came while the first one ran
		if got, want := strings.Join(sent, " "), "earlier later"; got != want {
			t.Errorf("during a release: %t: sent %q, want %q, each once", during, got, want)
		}
	}
}

// TestReleaseWithWaitingLines: a running release gives the lines that were sent before
// it began, in their order, and leaves those that were sent after. It cuts off as many
// lines as it sent, from the front, so from its first line on nothing is put there.
func TestReleaseWithWaitingLines(t *testing.T) {
	const id = "s-1"
	now := time.Now()
	line := func(message string, at time.Duration) HeldDelivery {
		return HeldDelivery{SessionID: id, Source: "chat", Key: message, Message: message, CreatedAt: now.Add(at)}
	}
	before, after := line("before", -4*time.Minute), line("after", time.Minute)
	refused := errors.New("refused")
	for name, tc := range map[string]struct {
		// moves comes with the text of the turn that is being sent: "" is the header.
		moves func(t *testing.T, city, sent string)
		fails string // the line that the session refuses; "header" is the header
		sent  []string
		left  []string
	}{
		"it is moved while the header is sent": {
			moves: func(t *testing.T, city, sent string) {
				if sent == "" {
					wait(t, city, before)
				}
			},
			sent: []string{"before", "first", "second"},
		},
		"it was sent between two others": {
			moves: func(t *testing.T, city, sent string) {
				if sent == "" {
					wait(t, city, line("between", -150*time.Second))
				}
			},
			sent: []string{"first", "between", "second"},
		},
		"it was sent after all others and before the release": {
			moves: func(t *testing.T, city, sent string) {
				if sent == "" {
					arrive(t, city, after)
					wait(t, city, line("last", -time.Minute))
				}
			},
			sent: []string{"first", "second", "last"}, left: []string{"after"},
		},
		"another one comes after the release began": {
			moves: func(t *testing.T, city, sent string) {
				if sent == "" {
					arrive(t, city, after)
					wait(t, city, before)
					wait(t, city, line("after too", 2*time.Minute))
				}
			},
			sent: []string{"before", "first", "second"}, left: []string{"after", "after too"},
		},
		"it is moved while the first line is sent": {
			moves: func(t *testing.T, city, sent string) {
				if sent == "first" {
					arrive(t, city, after)
					wait(t, city, before)
				}
			},
			sent: []string{"first", "second"}, left: []string{"after", "before"},
		},
		"the header is refused": {
			moves: func(t *testing.T, city, sent string) {
				if sent == "" {
					wait(t, city, before)
				}
			},
			fails: "header", left: []string{"before", "first", "second"},
		},
		"the line after it is refused": {
			moves: func(t *testing.T, city, sent string) {
				if sent == "" {
					wait(t, city, before)
				}
			},
			fails: "first", sent: []string{"before"}, left: []string{"first", "second"},
		},
		"a later line of its key replaces it": {
			moves: func(t *testing.T, city, sent string) {
				if sent == "" {
					old := line("replaced", -4*time.Minute)
					old.Key = "first"
					wait(t, city, old)
				}
			},
			sent: []string{"first", "second"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			city := t.TempDir()
			if err := SetSessionHold(city, id, "pause", now.Add(-5*time.Minute)); err != nil {
				t.Fatal(err)
			}
			arrive(t, city, line("first", -3*time.Minute))
			arrive(t, city, line("second", -2*time.Minute))
			var sent []string
			err := ReleaseSessionHold(city, id, now, func(turn ReplayTurn) error {
				if turn.Header {
					tc.moves(t, city, "")
					if tc.fails == "header" {
						return refused
					}
					return nil
				}
				tc.moves(t, city, turn.Message)
				if tc.fails == turn.Message {
					return refused
				}
				sent = append(sent, turn.Message)
				return nil
			})
			if (err != nil) != (tc.fails != "") {
				t.Fatalf("release: %v", err)
			}
			if !slices.Equal(sent, tc.sent) {
				t.Errorf("the release gave %q, want %q", sent, tc.sent)
			}
			var left []string
			state := heldState(t, city)
			if h := state.SessionHolds[id]; h != nil {
				for _, d := range h.Pending {
					left = append(left, d.Message)
					if d.PossibleRepeat {
						t.Errorf("%q was never sent and is marked as a possible repeat", d.Message)
					}
				}
			}
			if !slices.Equal(left, tc.left) {
				t.Errorf("still held: %q, want %q", left, tc.left)
			}
			// The next release gives the rest, and nothing twice.
			sent = nil
			if err := ReleaseSessionHold(city, id, now.Add(time.Hour), func(turn ReplayTurn) error {
				if !turn.Header {
					sent = append(sent, turn.Message)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(sent, tc.left) || heldState(t, city).SessionHolds[id] != nil {
				t.Errorf("the next release gave %q, want %q and no hold after it", sent, tc.left)
			}
		})
	}
}

// TestReleaseLimitWithAWaitingLine: a release gives 49 lines at most, and its header
// says which others it only lists. A line that joins behind the header can push
// another over the limit. Nobody was told of that one, so it stays for the next release.
func TestReleaseLimitWithAWaitingLine(t *testing.T) {
	const id = "s-1"
	now := time.Now()
	line := func(message string, at time.Duration) HeldDelivery {
		return HeldDelivery{SessionID: id, Source: "chat", Key: message, Message: message, CreatedAt: now.Add(at)}
	}
	for name, arrivals := range map[string]int{"it fits": 48, "it pushes one over": 49, "some were over before": 60} {
		t.Run(name, func(t *testing.T) {
			city := t.TempDir()
			if err := SetSessionHold(city, id, "pause", now.Add(-time.Hour)); err != nil {
				t.Fatal(err)
			}
			want := []string{"waited"}
			for i := range arrivals {
				want = append(want, fmt.Sprint(i))
				arrive(t, city, line(fmt.Sprint(i), time.Duration(i-arrivals)*time.Second))
			}
			var sent []string
			release := func() (n int) {
				if err := ReleaseSessionHold(city, id, now, func(turn ReplayTurn) error {
					if !turn.Header {
						sent = append(sent, turn.Message)
						n++
					} else if len(sent) == 0 {
						wait(t, city, line("waited", -time.Hour))
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				return n
			}
			if n := release(); n != 49 {
				t.Errorf("the first release gave %d lines", n)
			}
			if left := arrivals + 1 - 49; left > 0 {
				if n := release(); n != left {
					t.Errorf("the second release gave %d lines, want the %d that were left", n, left)
				}
			}
			if !slices.Equal(sent, want) {
				t.Errorf("given: %q, want each once: %q", sent, want)
			}
			if heldState(t, city).SessionHolds[id] != nil {
				t.Error("still held")
			}
		})
	}
}

// arrive is a line that is sent to a held session.
func arrive(t *testing.T, city string, line HeldDelivery) {
	t.Helper()
	if held, err := HoldDelivery(city, line); err != nil || !held {
		t.Fatalf("%s: held=%t err=%v", line.Message, held, err)
	}
}

// wait is a line that waited elsewhere and is moved into the hold.
func wait(t *testing.T, city string, line HeldDelivery) {
	t.Helper()
	if held, err := HoldWaiting(city, line.SessionID, []HeldDelivery{line}, time.Second); err != nil || !held {
		t.Fatalf("%s: held=%t err=%v", line.Message, held, err)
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
