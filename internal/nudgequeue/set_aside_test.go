package nudgequeue

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// holdQueueLock takes the queue's lock as another process would and returns the
// call that gives it back.
func holdQueueLock(t *testing.T, cityPath string) (release func()) {
	t.Helper()
	if err := WithState(cityPath, func(*State) error { return nil }); err != nil {
		t.Fatal(err)
	}
	holder, err := os.OpenFile(LockPath(cityPath), os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = holder.Close() })
	if err := syscall.Flock(int(holder.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	return func() {
		if err := syscall.Flock(int(holder.Fd()), syscall.LOCK_UN); err != nil {
			t.Fatal(err)
		}
	}
}

func itemIDs(items []Item) []string {
	ids := make([]string, len(items))
	for i, item := range items {
		ids[i] = item.ID
	}
	return ids
}

func setAsideFiles(t *testing.T, cityPath string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(filepath.Dir(StatePath(cityPath)), "aside-*"))
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// TestSetAsideNudgeIsPendingUntilTheQueueTakesIt pins what setting a nudge aside
// promises while another process holds the lock: every reader sees it pending,
// and the next change of the queue takes it in, once, however many follow.
func TestSetAsideNudgeIsPendingUntilTheQueueTakesIt(t *testing.T) {
	cityPath := t.TempDir()
	if err := WithState(cityPath, func(state *State) error {
		state.Pending = append(state.Pending, Item{ID: "queued", CreatedAt: time.Unix(1, 0)})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	release := holdQueueLock(t, cityPath)
	aside := Item{ID: "aside", Agent: "worker", Message: "You have mail", CreatedAt: time.Unix(2, 0), Reference: &Reference{Kind: "mail", ID: "gc-1"}}
	if err := SetAside(cityPath, aside); err != nil {
		t.Fatalf("SetAside under a held lock: %v", err)
	}

	want := []string{"queued", "aside"}
	for name, load := range map[string]func(string) (State, error){"LoadState": LoadState, "LoadQueueOnly": LoadQueueOnly} {
		state, err := load(cityPath)
		if err != nil || !slices.Equal(itemIDs(state.Pending), want) {
			t.Fatalf("%s: pending = %v, %v; want %v", name, itemIDs(state.Pending), err, want)
		}
	}
	release()

	refused := errors.New("refused")
	if err := WithState(cityPath, func(*State) error { return refused }); !errors.Is(err, refused) {
		t.Fatalf("err = %v, want the change's own", err)
	}
	if got := setAsideFiles(t, cityPath); len(got) != 1 {
		t.Fatalf("files after a change that failed = %v, want the nudge still aside", got)
	}
	for range 2 {
		if err := WithState(cityPath, func(state *State) error {
			if !slices.Equal(itemIDs(state.Pending), want) {
				t.Errorf("pending under the lock = %v, want %v", itemIDs(state.Pending), want)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if got := setAsideFiles(t, cityPath); len(got) != 0 {
		t.Fatalf("files after the queue took the nudge = %v, want none", got)
	}
	data, err := os.ReadFile(StatePath(cityPath))
	if err != nil || strings.Count(string(data), `"id":"aside"`) != 1 || !strings.Contains(string(data), `"id":"gc-1"`) {
		t.Fatalf("queue file = %s, %v; want the nudge in it once, with its reference", data, err)
	}
}

// TestSetAsideNudgeTheQueueKnowsIsNotQueuedAgain covers a process that ended
// after it wrote the queue and before it removed the file.
func TestSetAsideNudgeTheQueueKnowsIsNotQueuedAgain(t *testing.T) {
	for name, known := range map[string]func(*State){
		"pending":   func(s *State) { s.Pending = []Item{{ID: "aside"}} },
		"in flight": func(s *State) { s.InFlight = []Item{{ID: "aside", LeaseUntil: time.Now().Add(time.Hour)}} },
		"dead":      func(s *State) { s.Dead = []Item{{ID: "aside", DeadAt: time.Now()}} },
		"tombstone": func(s *State) { s.Tombstones = []Tombstone{{ID: "aside", RepairPending: true}} },
	} {
		t.Run(name, func(t *testing.T) {
			cityPath := t.TempDir()
			if err := WithState(cityPath, func(state *State) error { known(state); return nil }); err != nil {
				t.Fatal(err)
			}
			if err := SetAside(cityPath, Item{ID: "aside"}); err != nil {
				t.Fatal(err)
			}
			if err := WithState(cityPath, func(state *State) error {
				if n := len(state.Pending) + len(state.InFlight) + len(state.Dead) + len(state.Tombstones); n != 1 {
					t.Errorf("the queue holds the nudge %d times: %+v", n, state)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if got := setAsideFiles(t, cityPath); len(got) != 0 {
				t.Fatalf("files = %v, want none", got)
			}
		})
	}
}

// TestSetAsideFileThatCannotBeRead pins that a damaged file is named, and that
// the empty one a power cut can leave does not stop the city's nudges.
func TestSetAsideFileThatCannotBeRead(t *testing.T) {
	cityPath := t.TempDir()
	if err := SetAside(cityPath, Item{ID: "cut-off"}); err != nil {
		t.Fatal(err)
	}
	file := setAsideFiles(t, cityPath)[0]
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := WithState(cityPath, func(state *State) error {
		if len(state.Pending) != 0 {
			t.Errorf("pending = %+v, want nothing from an empty file", state.Pending)
		}
		return nil
	}); err != nil {
		t.Fatalf("empty file: %v", err)
	}
	if got := setAsideFiles(t, cityPath); len(got) != 0 {
		t.Fatalf("files = %v, want the empty one removed", got)
	}
	if err := os.WriteFile(file, []byte("{cut"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadState(cityPath); err == nil || !strings.Contains(err.Error(), filepath.Base(file)) {
		t.Fatalf("damaged file: err = %v, want one that names it", err)
	}
}

func TestSetAsideRefusesAnIDThatIsNoFileName(t *testing.T) {
	cityPath := t.TempDir()
	for _, id := range []string{"", "../state", "a/b"} {
		if err := SetAside(cityPath, Item{ID: id}); err == nil {
			t.Errorf("SetAside took the id %q", id)
		}
	}
}
