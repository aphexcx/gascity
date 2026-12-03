package fsystest

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/fsys"
)

// WaitForClockPast returns once a file written now gets timestamps later than
// every modification and change time under root (root itself when it is a
// file). A change a test makes next then cannot land in the same timestamp
// granule as what is already there: Linux stamps inodes from a coarse clock, a
// few milliseconds wide, so a file rewritten right after it was created can
// keep identical times and a stat-based check would pass or fail on timing.
//
// It waits on the filesystem clock itself, polling a probe file in a fresh
// temporary directory, rather than sleeping a fixed time.
func WaitForClockPast(t testing.TB, root string) {
	t.Helper()
	var floor int64
	err := filepath.WalkDir(root, func(_ string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		floor = max(floor, newestTimestamp(info))
		return nil
	})
	if err != nil {
		t.Fatalf("reading timestamps under %s: %v", root, err)
	}
	probe := filepath.Join(t.TempDir(), "clock-probe")
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		if err := os.WriteFile(probe, nil, 0o644); err != nil {
			t.Fatalf("writing clock probe: %v", err)
		}
		info, err := os.Lstat(probe)
		if err != nil {
			t.Fatalf("reading clock probe: %v", err)
		}
		if newestTimestamp(info) > floor {
			return
		}
	}
	t.Fatalf("the filesystem clock did not move past the timestamps under %s within 5s", root)
}

func newestTimestamp(info os.FileInfo) int64 {
	newest := info.ModTime().UnixNano()
	if ctime, ok := fsys.ChangeTimeNanos(info); ok {
		newest = max(newest, ctime)
	}
	return newest
}
