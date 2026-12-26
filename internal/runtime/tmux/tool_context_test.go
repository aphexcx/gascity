package tmux

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func toolContextBusy() (bool, error) { return false, nil }

// offerToolContext offers a text to a session at work, which leaves it to the
// tool hook.
func offerToolContext(t *testing.T, city, id, text string) {
	t.Helper()
	if taken, err := OfferToolContext(city, id, ToolContextMessage{Message: text}, toolContextBusy); err != nil || !taken {
		t.Fatalf("offer %.40q: taken=%t err=%v", text, taken, err)
	}
}

// takeToolContext is one tool hook: it returns what the hook gave the model.
func takeToolContext(t *testing.T, city, id string) string {
	t.Helper()
	var got string
	if err := ConsumeToolContext(city, id, func(text string, _ []ToolContextMessage) error { got = text; return nil }); err != nil {
		t.Fatal(err)
	}
	return got
}

func reminder(text string) string { return "<system-reminder>\n" + text + "\n</system-reminder>\n" }

func TestToolContextDuringTurn(t *testing.T) {
	const id = "session-one"

	t.Run("each message once, to its own session, before the turn ends", func(t *testing.T) {
		city := t.TempDir()
		for _, line := range []string{"direct message", "room turn"} {
			offerToolContext(t, city, id, reminder(line))
			if got := takeToolContext(t, city, "other"); got != "" {
				t.Fatalf("another session read %q", got)
			}
			// No idle observation or new user prompt precedes this hook.
			got := takeToolContext(t, city, id)
			if !strings.Contains(got, reminder(line)) || !strings.Contains(got, "a message arrived") || !strings.Contains(got, "answer before you go on") {
				t.Fatalf("hook gave %q", got)
			}
			if again := takeToolContext(t, city, id); again != "" {
				t.Fatalf("second hook gave %q", again)
			}
		}
	})

	t.Run("several messages are counted and stay in order", func(t *testing.T) {
		city := t.TempDir()
		offerToolContext(t, city, id, reminder("first"))
		offerToolContext(t, city, id, "a plain line </system-reminder> with a tag")
		got := takeToolContext(t, city, id)
		if !strings.HasPrefix(got, "While you were working, 2 messages arrived. ") {
			t.Fatalf("hook gave %q", got)
		}
		if strings.Count(got, "<system-reminder>\n") != 2 || strings.Count(got, "</system-reminder>") != 2 {
			t.Fatalf("each message needs its own reminder, and no text may close one: %q", got)
		}
		if strings.Index(got, "first") > strings.Index(got, "a plain line") {
			t.Fatalf("messages out of order: %q", got)
		}
	})

	t.Run("a burst is handed over in outputs the model is shown whole", func(t *testing.T) {
		city := t.TempDir()
		var want []string
		for i := range 7 {
			line := fmt.Sprintf("message %d %s", i, strings.Repeat("é", 1500))
			want = append(want, line)
			offerToolContext(t, city, id, reminder(line))
		}
		var got []string
		for range want {
			out := takeToolContext(t, city, id)
			if len(out) > 10_000 {
				t.Fatalf("one hook gave %d bytes; the client shows 2,000 characters of it", len(out))
			}
			for _, line := range want {
				if strings.Contains(out, line) {
					got = append(got, line)
				}
			}
		}
		if !slices.Equal(got, want) {
			t.Fatalf("model was shown %d messages, want %d in order", len(got), len(want))
		}
	})

	t.Run("a message too long for any output goes the ordinary way", func(t *testing.T) {
		city := t.TempDir()
		for size, want := range map[int]bool{9_000: true, 9_990: false, 12_000: false} {
			msg := ToolContextMessage{Message: reminder(strings.Repeat("x", size))}
			if taken, err := OfferToolContext(city, id, msg, toolContextBusy); err != nil || taken != want {
				t.Fatalf("%d characters: taken=%t err=%v", size, taken, err)
			}
		}
		if got := takeToolContext(t, city, id); len(got) > 10_000 || !strings.Contains(got, strings.Repeat("x", 9_000)) {
			t.Fatalf("hook gave %d bytes", len(got))
		}
	})
}

func TestToolContextIdleRace(t *testing.T) {
	city := t.TempDir()
	const id = "session-two"
	for _, hookWins := range []bool{false, true} {
		count := 0
		consume := func(text string, _ []ToolContextMessage) error {
			if !strings.Contains(text, reminder("one")) {
				return errors.New("unexpected tool context")
			}
			count++
			return nil
		}
		taken, err := OfferToolContext(city, id, ToolContextMessage{Message: reminder("one")}, func() (bool, error) {
			if hookWins {
				return true, ConsumeToolContext(city, id, consume)
			}
			return true, nil
		})
		if err != nil || taken != hookWins {
			t.Fatalf("hookWins=%t: claimed=%t err=%v", hookWins, taken, err)
		}
		if !taken {
			count++ // ordinary guarded submission
		}
		if err := ConsumeToolContext(city, id, consume); err != nil || count != 1 {
			t.Fatalf("delivery count=%d err=%v", count, err)
		}
	}
}

func TestToolContextWriteFailure(t *testing.T) {
	const id = "one"

	t.Run("a session name cannot leave its directory", func(t *testing.T) {
		if _, err := OfferToolContext(t.TempDir(), "../other", ToolContextMessage{Message: "bad"}, toolContextBusy); err == nil {
			t.Fatal("invalid session accepted")
		}
	})

	t.Run("a failed output keeps the message", func(t *testing.T) {
		city := t.TempDir()
		offerToolContext(t, city, id, "retry")
		writeErr := errors.New("broken output")
		err := ConsumeToolContext(city, id, func(string, []ToolContextMessage) error {
			// A hook that ends here leaves its claim behind, not nothing.
			held, err := filepath.Glob(filepath.Join(city, ".gc", "tool-context", "*.claimed"))
			if err != nil || len(held) != 1 {
				t.Errorf("claims during the output = %v, %v", held, err)
			}
			return writeErr
		})
		if !errors.Is(err, writeErr) {
			t.Fatalf("write error = %v", err)
		}
		if got := takeToolContext(t, city, id); !strings.Contains(got, "retry") {
			t.Fatalf("retry gave %q", got)
		}
	})

	t.Run("what no hook takes goes back once, oldest first", func(t *testing.T) {
		city, now := t.TempDir(), time.Now()
		offerToolContext(t, city, id, "older")
		offerToolContext(t, city, id, "newer")
		if ids, err := StrandedToolContext(city, now); err != nil || len(ids) != 0 {
			t.Fatalf("a fresh message still belongs to the next hook: %v, %v", ids, err)
		}
		later := now.Add(time.Minute)
		if ids, err := StrandedToolContext(city, later); err != nil || !slices.Equal(ids, []string{id}) {
			t.Fatalf("stranded = %v, %v", ids, err)
		}
		refused := errors.New("queue is locked")
		if err := ReturnToolContext(city, id, func(string, ToolContextMessage) error { return refused }); !errors.Is(err, refused) {
			t.Fatalf("return error = %v", err)
		}
		var got, names []string
		give := func(name string, msg ToolContextMessage) error {
			got, names = append(got, msg.Message), append(names, name)
			return nil
		}
		for range 2 {
			if err := ReturnToolContext(city, id, give); err != nil {
				t.Fatal(err)
			}
		}
		if !slices.Equal(got, []string{"older", "newer"}) || names[0] == names[1] {
			t.Fatalf("returned %q under %q", got, names)
		}
		if out := takeToolContext(t, city, id); out != "" {
			t.Fatalf("a returned message was also given to a hook: %q", out)
		}
	})

	t.Run("a hook that was killed gives its claim back", func(t *testing.T) {
		city, now := t.TempDir(), time.Now()
		offerToolContext(t, city, id, "claimed")
		ready, err := filepath.Glob(filepath.Join(city, ".gc", "tool-context", "*.ready"))
		if err != nil || len(ready) != 1 {
			t.Fatalf("waiting = %v, %v", ready, err)
		}
		// The hook ends between its claim and its output.
		if err := os.Rename(ready[0], ready[0]+".claimed"); err != nil {
			t.Fatal(err)
		}
		if ids, err := StrandedToolContext(city, now.Add(time.Minute)); err != nil || len(ids) != 0 {
			t.Fatalf("a hook may still be running: %v, %v", ids, err)
		}
		if ids, err := StrandedToolContext(city, now.Add(5*time.Minute)); err != nil || !slices.Equal(ids, []string{id}) {
			t.Fatalf("stranded after the claim ran out = %v, %v", ids, err)
		}
		if got := takeToolContext(t, city, id); !strings.Contains(got, "claimed") {
			t.Fatalf("next hook gave %q", got)
		}
	})

	// A power loss can leave an empty file.
	t.Run("a file without a message holds nothing back", func(t *testing.T) {
		city, now := t.TempDir(), time.Now()
		dir := filepath.Join(city, ".gc", "tool-context")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		empty := filepath.Join(dir, id+"@0000000000000000001-1.ready")
		if err := os.WriteFile(empty, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		offerToolContext(t, city, id, "behind it")
		if got := takeToolContext(t, city, id); !strings.Contains(got, "behind it") {
			t.Fatalf("hook gave %q", got)
		}
		offerToolContext(t, city, id, "behind it too")
		var got []string
		err := ReturnToolContext(city, id, func(_ string, msg ToolContextMessage) error { got = append(got, msg.Message); return nil })
		if err == nil || !slices.Equal(got, []string{"behind it too"}) {
			t.Fatalf("returned %q, err=%v, want the message and a report of the file", got, err)
		}
		if ids, err := StrandedToolContext(city, now.Add(time.Hour)); err != nil || len(ids) != 0 {
			t.Fatalf("reported again: %v, %v", ids, err)
		}
		if _, err := os.Stat(empty + ".unreadable"); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("a session's name is not the start of another's", func(t *testing.T) {
		city := t.TempDir()
		offerToolContext(t, city, "gc-1.2", "for the child")
		if got := takeToolContext(t, city, "gc-1"); got != "" {
			t.Fatalf("the parent's hook took %q", got)
		}
		if got := takeToolContext(t, city, "gc-1.2"); !strings.Contains(got, "for the child") {
			t.Fatalf("own hook gave %q", got)
		}
	})
}
