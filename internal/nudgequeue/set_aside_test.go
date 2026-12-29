package nudgequeue

import (
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"reflect"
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
	if got := queueFile(t, cityPath); !slices.Equal(itemIDs(got.Pending), want) {
		t.Fatalf("queue file after a change that failed = %v, want %v", itemIDs(got.Pending), want)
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

// queueFile returns the queue file as it is on the disk, without the nudges that
// wait beside it.
func queueFile(t *testing.T, cityPath string) (state State) {
	t.Helper()
	data, err := os.ReadFile(StatePath(cityPath))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatal(err)
	}
	return state
}

// refusedFiles returns the contents of the files the queue could not take in, by
// the name each had beside the queue.
func refusedFiles(t *testing.T, cityPath string) map[string]string {
	t.Helper()
	dir := filepath.Join(filepath.Dir(StatePath(cityPath)), "refused")
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	files := make(map[string]string)
	for _, entry := range entries {
		_, name, _ := strings.Cut(entry.Name(), "-")
		if entry.IsDir() {
			files[name] = "a folder"
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		files[name] = string(data)
	}
	return files
}

// captureLog returns what the test logs from here on.
func captureLog(t *testing.T) *strings.Builder {
	t.Helper()
	var out strings.Builder
	log.SetOutput(&out)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return &out
}

// TestSetAsideFileIsRemovedOnceTheQueueFileHoldsIt pins the first of the two
// cases in which a file is removed: the queue holds the same nudge with the same
// text, on the disk and before anything else happens to it. A process that ended
// between the two writes left both.
func TestSetAsideFileIsRemovedOnceTheQueueFileHoldsIt(t *testing.T) {
	aside := Item{ID: "aside", Message: "You have mail", Reference: &Reference{Kind: "mail", ID: "gc-1"}}
	for name, known := range map[string]func(*State){
		"new":       func(*State) {},
		"pending":   func(s *State) { s.Pending = []Item{aside} },
		"in flight": func(s *State) { s.InFlight = []Item{aside}; s.InFlight[0].LeaseUntil = time.Now().Add(time.Hour) },
		"dead":      func(s *State) { s.Dead = []Item{aside}; s.Dead[0].DeadAt = time.Now() },
	} {
		t.Run(name, func(t *testing.T) {
			cityPath := t.TempDir()
			if err := WithState(cityPath, func(state *State) error { known(state); return nil }); err != nil {
				t.Fatal(err)
			}
			if err := SetAside(cityPath, aside); err != nil {
				t.Fatal(err)
			}
			if err := WithState(cityPath, func(state *State) error {
				if files := setAsideFiles(t, cityPath); len(files) != 0 {
					t.Errorf("files as the change begins = %v, want none", files)
				}
				for where, s := range map[string]State{"change": *state, "queue file": queueFile(t, cityPath)} {
					if held := slices.Concat(s.Pending, s.InFlight, s.Dead); len(held) != 1 || held[0].ID != aside.ID || held[0].Message != aside.Message {
						t.Errorf("%s: the queue holds %+v, want the nudge once", where, held)
					}
				}
				*state = State{} // whatever the change does with it
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if refused := refusedFiles(t, cityPath); len(refused) != 0 {
				t.Errorf("refused = %v, want none", refused)
			}
		})
	}
}

// TestEmptySetAsideFileIsRemoved pins the second: a power cut can leave a file
// with nothing in it.
func TestEmptySetAsideFileIsRemoved(t *testing.T) {
	cityPath := t.TempDir()
	if err := SetAside(cityPath, Item{ID: "cut-off"}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(setAsideFiles(t, cityPath)[0], nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := WithState(cityPath, func(state *State) error {
		if len(state.Pending) != 0 {
			t.Errorf("pending = %+v, want nothing from an empty file", state.Pending)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if files, refused := setAsideFiles(t, cityPath), refusedFiles(t, cityPath); len(files)+len(refused) != 0 {
		t.Fatalf("files = %v, refused = %v; want the empty one removed", files, refused)
	}
}

// TestDamagedSetAsideFileIsKeptApart pins that a file nobody can read stops no
// other nudge of the city, and that it is kept and named, not removed.
func TestDamagedSetAsideFileIsKeptApart(t *testing.T) {
	const damaged = "aside-damaged.json"
	for name, content := range map[string]string{
		"cut":            "{cut",
		"no nudge":       "null",
		"another's ID":   `{"id":"queued"}`,
		"cannot be read": "a folder",
	} {
		t.Run(name, func(t *testing.T) {
			cityPath := t.TempDir()
			if err := WithState(cityPath, func(state *State) error {
				state.Pending = append(state.Pending, Item{ID: "queued", CreatedAt: time.Unix(1, 0)})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := SetAside(cityPath, Item{ID: "healthy", CreatedAt: time.Unix(2, 0)}); err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(filepath.Dir(StatePath(cityPath)), damaged)
			put := func() error { return os.WriteFile(file, []byte(content), 0o600) }
			if content == "a folder" {
				put = func() error { return os.Mkdir(file, 0o700) }
			}
			if err := put(); err != nil {
				t.Fatal(err)
			}

			want := []string{"queued", "healthy"}
			for name, load := range map[string]func(string) (State, error){"LoadState": LoadState, "LoadQueueOnly": LoadQueueOnly} {
				state, err := load(cityPath)
				if err != nil || !slices.Equal(itemIDs(state.Pending), want) {
					t.Errorf("%s: pending = %v, %v; want %v", name, itemIDs(state.Pending), err, want)
				}
			}
			logged := captureLog(t)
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
			if files := setAsideFiles(t, cityPath); len(files) != 0 {
				t.Errorf("files = %v, want none beside the queue", files)
			}
			if refused := refusedFiles(t, cityPath); len(refused) != 1 || refused[damaged] != content {
				t.Errorf("refused = %v, want %s with %q", refused, damaged, content)
			}
			if n := strings.Count(logged.String(), damaged); n == 0 || strings.Count(logged.String(), "\n") != 1 {
				t.Errorf("log = %q, want one line that names the file", logged)
			}
		})
	}
}

// TestSetAsideFileWithAnotherTextIsKeptApart pins that a file whose nudge the
// queue has under another text, or has kept no text of, is neither queued, which
// could deliver it twice, nor removed.
func TestSetAsideFileWithAnotherTextIsKeptApart(t *testing.T) {
	mail := func(id string) *Reference { return &Reference{Kind: "mail", ID: id} }
	held := Item{ID: "aside", Message: "You have mail", Reference: mail("gc-1")}
	for name, tt := range map[string]struct {
		known func(*State)
		aside Item
	}{
		"text":      {func(s *State) { s.Pending = []Item{held} }, Item{ID: "aside", Message: "Something else", Reference: mail("gc-1")}},
		"mail":      {func(s *State) { s.Pending = []Item{held} }, Item{ID: "aside", Message: "You have mail", Reference: mail("gc-2")}},
		"tombstone": {func(s *State) { s.Tombstones = []Tombstone{{ID: "aside", RepairPending: true}} }, held},
	} {
		t.Run(name, func(t *testing.T) {
			cityPath := t.TempDir()
			if err := WithState(cityPath, func(state *State) error { tt.known(state); return nil }); err != nil {
				t.Fatal(err)
			}
			before := queueFile(t, cityPath)
			if err := SetAside(cityPath, tt.aside); err != nil {
				t.Fatal(err)
			}
			content, err := os.ReadFile(setAsideFiles(t, cityPath)[0])
			if err != nil {
				t.Fatal(err)
			}
			captureLog(t)
			if err := WithState(cityPath, func(*State) error { return nil }); err != nil {
				t.Fatal(err)
			}
			if after := queueFile(t, cityPath); !reflect.DeepEqual(after, before) {
				t.Errorf("queue = %+v, want %+v", after, before)
			}
			if files := setAsideFiles(t, cityPath); len(files) != 0 {
				t.Errorf("files = %v, want none beside the queue", files)
			}
			if refused := refusedFiles(t, cityPath); len(refused) != 1 || refused["aside-aside.json"] != string(content) {
				t.Errorf("refused = %v, want the file as it was, %s", refused, content)
			}
		})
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
