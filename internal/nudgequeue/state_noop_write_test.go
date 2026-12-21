package nudgequeue

import (
	"bytes"
	"os"
	"syscall"
	"testing"
	"time"
)

func fileInode(t *testing.T, path string) uint64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		t.Skip("platform os.FileInfo.Sys() is not *syscall.Stat_t")
	}
	return st.Ino
}

func TestWithStateCompactsAndSkipsRewriteWhenUnchanged(t *testing.T) {
	city := t.TempDir()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	if err := WithState(city, func(state *State) error {
		state.Pending = append(state.Pending, Item{
			ID:        "nudge-1",
			Agent:     "worker",
			SessionID: "sess-1",
			Source:    "controller",
			Message:   "hello",
			CreatedAt: now,
			ExpiresAt: now.Add(time.Hour),
		})
		return nil
	}); err != nil {
		t.Fatalf("initial WithState: %v", err)
	}

	raw, err := os.ReadFile(StatePath(city))
	if err != nil {
		t.Fatalf("read state.json: %v", err)
	}
	if bytes.Contains(raw, []byte("\n  \"")) {
		t.Fatalf("state.json is pretty-printed (%d bytes), want compact JSON", len(raw))
	}

	inoBefore := fileInode(t, StatePath(city))

	if err := WithState(city, func(_ *State) error {
		return nil
	}); err != nil {
		t.Fatalf("no-op WithState: %v", err)
	}

	inoAfter := fileInode(t, StatePath(city))
	if inoAfter != inoBefore {
		t.Fatalf("no-op WithState replaced state.json inode (%d -> %d); want unchanged file", inoBefore, inoAfter)
	}
}

func TestWithStateSkipsQueueRewriteWhenOnlyHoldsChange(t *testing.T) {
	city := t.TempDir()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	if err := WithState(city, func(state *State) error {
		state.Pending = append(state.Pending, Item{
			ID:        "nudge-2",
			Agent:     "worker",
			SessionID: "sess-1",
			Source:    "controller",
			Message:   "hello",
			CreatedAt: now,
			ExpiresAt: now.Add(time.Hour),
		})
		return nil
	}); err != nil {
		t.Fatalf("seed WithState: %v", err)
	}

	inoBefore := fileInode(t, StatePath(city))

	if err := SetSessionHold(city, "sess-1", "test hold", now); err != nil {
		t.Fatalf("SetSessionHold: %v", err)
	}

	inoAfter := fileInode(t, StatePath(city))
	if inoAfter != inoBefore {
		t.Fatalf("SetSessionHold replaced unchanged state.json inode (%d -> %d); want unchanged file", inoBefore, inoAfter)
	}
}
