package tmux

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestToolContextOpenAndClosed: a message is left only while somebody looks after
// it, and none slips in behind the last look.
func TestToolContextOpenAndClosed(t *testing.T) {
	const id = "session-one"
	offer := func(city string, idle func() (bool, error)) bool {
		t.Helper()
		taken, err := OfferToolContext(city, id, ToolContextMessage{Message: "a line"}, idle)
		if err != nil {
			t.Fatal(err)
		}
		return taken
	}
	city := t.TempDir()
	dir := filepath.Join(city, ".gc", "tool-context")

	if waiting, err := CloseToolContext(city); waiting || err != nil {
		t.Fatalf("a city that never had a message: waiting=%t err=%v", waiting, err)
	}
	if offer(city, toolContextBusy) {
		t.Fatal("left a message that nobody looks after")
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("made the folder: %v", err)
	}

	for range 2 {
		if err := OpenToolContext(city); err != nil {
			t.Fatal(err)
		}
	}
	// The folder is closed while the sender looks at the session: the look that
	// follows the closing sees the message.
	if !offer(city, func() (bool, error) {
		if waiting, err := CloseToolContext(city); !waiting || err != nil {
			t.Errorf("a message that is being left: waiting=%t err=%v", waiting, err)
		}
		return false, nil
	}) {
		t.Fatal("took back a message that the last look saw")
	}
	if offer(city, toolContextBusy) {
		t.Fatal("left a message in a closed folder")
	}
	if got := takeToolContext(t, city, id); !strings.Contains(got, "a line") {
		t.Fatalf("hook gave %q", got)
	}
	// What was put aside for a person to look at keeps nobody busy.
	if err := os.WriteFile(filepath.Join(dir, id+"@0001-a.ready.unreadable"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if waiting, err := CloseToolContext(city); waiting || err != nil {
		t.Fatalf("nothing waits: waiting=%t err=%v", waiting, err)
	}
}
