package eventstest

import (
	"os"
	"path/filepath"
	"testing"
)

// CountArchiveReads returns how many of the event archives in dir a read opens.
// It puts a damaged file of the same size, time and mode in the place of one
// archive after the other and calls readFails, which performs the read and
// reports whether it failed: a read that opens the damaged archive cannot
// succeed. Every archive is back in place when CountArchiveReads returns.
func CountArchiveReads(tb testing.TB, dir string, readFails func() bool) int {
	tb.Helper()
	archives, err := filepath.Glob(filepath.Join(dir, "events.jsonl.archive-*.gz"))
	if err != nil {
		tb.Fatalf("listing archives: %v", err)
	}
	if len(archives) == 0 {
		tb.Fatalf("no event archives in %s", dir)
	}
	opened := 0
	for _, archive := range archives {
		info, err := os.Stat(archive)
		if err != nil {
			tb.Fatal(err)
		}
		whole, err := os.ReadFile(archive)
		if err != nil {
			tb.Fatal(err)
		}
		replaceArchive(tb, archive, make([]byte, len(whole)), info)
		if readFails() {
			opened++
		}
		replaceArchive(tb, archive, whole, info)
	}
	return opened
}

func replaceArchive(tb testing.TB, path string, data []byte, like os.FileInfo) {
	tb.Helper()
	if err := os.WriteFile(path, data, like.Mode().Perm()); err != nil {
		tb.Fatal(err)
	}
	if err := os.Chtimes(path, like.ModTime(), like.ModTime()); err != nil {
		tb.Fatal(err)
	}
}
