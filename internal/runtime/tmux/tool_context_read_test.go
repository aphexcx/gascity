package tmux

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestToolContextReadThatFailsOnce: a message that could not be read once is read
// again, and only a file that was read and holds no message is put aside.
func TestToolContextReadThatFailsOnce(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a file without permission")
	}
	const id = "one"
	files := func(t *testing.T, city, pattern string) []string {
		t.Helper()
		paths, err := filepath.Glob(filepath.Join(city, ".gc", "tool-context", pattern))
		if err != nil {
			t.Fatal(err)
		}
		return paths
	}
	giveBack := func(city string) (got []string, err error) {
		err = ReturnToolContext(city, id, func(_ string, msg ToolContextMessage) error {
			got = append(got, msg.Message)
			return nil
		})
		return got, err
	}

	t.Run("a good message", func(t *testing.T) {
		city := toolContextCity(t)
		offerToolContext(t, city, id, "a good line")
		if err := os.Chmod(files(t, city, "*.ready")[0], 0); err != nil {
			t.Fatal(err)
		}
		offerToolContext(t, city, id, "behind it")
		if got, err := giveBack(city); err == nil || !slices.Equal(got, []string{"behind it"}) {
			t.Fatalf("returned %q, err=%v; want the line behind and a report", got, err)
		}
		// Whatever the file is called now, it can be read again.
		for _, path := range files(t, city, id+"@*") {
			if err := os.Chmod(path, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if ids, err := StrandedToolContext(city, time.Now().Add(time.Minute)); err != nil || !slices.Equal(ids, []string{id}) {
			t.Fatalf("the next look finds %v, %v", ids, err)
		}
		if got, err := giveBack(city); err != nil || !slices.Equal(got, []string{"a good line"}) {
			t.Fatalf("returned %q, err=%v; want the good line", got, err)
		}
		if got, err := giveBack(city); err != nil || len(got) != 0 {
			t.Fatalf("returned again %q, err=%v", got, err)
		}
	})

	for _, content := range []string{"", "no json", "{}", "null", `{"message":""}`} {
		t.Run("no message: "+content, func(t *testing.T) {
			city := toolContextCity(t)
			path := filepath.Join(city, ".gc", "tool-context", id+"@0000000000000000001-1.ready")
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			offerToolContext(t, city, id, "behind it")
			if got := takeToolContext(t, city, id); !strings.HasPrefix(got, "While you were working, a message arrived.") || !strings.Contains(got, "behind it") {
				t.Fatalf("hook gave %q", got)
			}
			offerToolContext(t, city, id, "behind it too")
			if got, err := giveBack(city); err == nil || !slices.Equal(got, []string{"behind it too"}) {
				t.Fatalf("returned %q, err=%v; want the line behind and a report", got, err)
			}
			if got, err := giveBack(city); err != nil || len(got) != 0 {
				t.Fatalf("reported again: %q, %v", got, err)
			}
			if aside := files(t, city, "*.unreadable"); len(aside) != 1 {
				t.Fatalf("put aside: %v", aside)
			}
		})
	}
}
