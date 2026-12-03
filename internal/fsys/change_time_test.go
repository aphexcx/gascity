package fsys_test

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/fsys/fsystest"
)

// TestChangeTimeNanosReadsARealFilesChangeTime pins the platform split: a real
// file's stat carries an inode-change time on every Unix, and Windows exposes
// none through os.FileInfo, so there the answer is "not known" rather than a
// stand-in value a caller could mistake for one.
func TestChangeTimeNanosReadsARealFilesChangeTime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "probe")
	if err := os.WriteFile(path, []byte("probe"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("Lstat: %v", err)
	}

	ctime, ok := fsys.ChangeTimeNanos(info)
	if runtime.GOOS == "windows" {
		if ok {
			t.Fatalf("ChangeTimeNanos on Windows = %d, true; want no change time", ctime)
		}
		return
	}
	if !ok {
		t.Fatal("ChangeTimeNanos found no change time on a real Unix file")
	}
	// A file written moments ago changed within the last minute; this rules
	// out reading some other stat field (an inode number, a size, a zero).
	if age := time.Since(time.Unix(0, ctime)); age < -time.Minute || age > time.Minute {
		t.Fatalf("ChangeTimeNanos = %v, want a time near now (age %v)", time.Unix(0, ctime), age)
	}
}

// TestChangeTimeNanosMovesOnChmod pins the property callers rely on it for:
// chmod leaves size and mtime alone but moves the change time.
func TestChangeTimeNanosMovesOnChmod(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows exposes no change time")
	}
	path := filepath.Join(t.TempDir(), "probe")
	if err := os.WriteFile(path, []byte("probe"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	before := changeTimeOf(t, path)
	fsystest.WaitForClockPast(t, path)
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatalf("Chmod: %v", err)
	}
	if after := changeTimeOf(t, path); after == before {
		t.Fatalf("change time %d did not move on chmod", after)
	}
}

// TestChangeTimeNanosReadsTheFakeChangeTime pins the fake's stat shape: the
// in-memory filesystem advances its own change time on every write.
func TestChangeTimeNanosReadsTheFakeChangeTime(t *testing.T) {
	f := fsys.NewFake()
	f.Dirs["/city"] = true
	if err := f.WriteFile("/city/file", []byte("one"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	first, err := f.Stat("/city/file")
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	firstCtime, ok := fsys.ChangeTimeNanos(first)
	if !ok {
		t.Fatal("ChangeTimeNanos found no change time on a fake file")
	}
	if err := f.WriteFile("/city/file", []byte("two"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	second, err := f.Stat("/city/file")
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if secondCtime, _ := fsys.ChangeTimeNanos(second); secondCtime == firstCtime {
		t.Fatalf("fake change time %d did not move on a write", secondCtime)
	}
}

func changeTimeOf(t *testing.T, path string) int64 {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("Lstat(%q): %v", path, err)
	}
	ctime, ok := fsys.ChangeTimeNanos(info)
	if !ok {
		t.Fatalf("ChangeTimeNanos(%q): no change time", path)
	}
	return ctime
}
