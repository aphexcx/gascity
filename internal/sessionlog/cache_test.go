package sessionlog

import (
	"bufio"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func appendLine(t *testing.T, path, line string) int64 {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("open for append: %v", err)
	}
	n, err := f.WriteString(line)
	if closeErr := f.Close(); closeErr != nil && err == nil {
		err = closeErr
	}
	if err != nil {
		t.Fatalf("append write: %v", err)
	}
	return int64(n)
}

func makeMsgLine(uuid, parentUUID, role, content, ts string) string {
	return fmt.Sprintf(
		`{"uuid":%q,"parentUuid":%q,"type":%q,"message":{"role":%q,"content":%q},"timestamp":%q}`+"\n",
		uuid, parentUUID, role, role, content, ts,
	)
}

func TestTranscriptCacheHitAndIncrementalAppend(t *testing.T) {
	resetTranscriptCacheForTest()
	dir := t.TempDir()
	path := filepath.Join(dir, "session-inc.jsonl")

	l1 := makeMsgLine("m1", "", "user", "hello", "2026-06-01T10:00:00Z")
	l2 := makeMsgLine("m2", "m1", "assistant", "world", "2026-06-01T10:00:01Z")
	if err := os.WriteFile(path, []byte(l1+l2), 0o600); err != nil {
		t.Fatalf("write initial file: %v", err)
	}

	s1, err := ReadFile(path, 0)
	if err != nil {
		t.Fatalf("first ReadFile: %v", err)
	}
	if len(s1.Messages) != 2 {
		t.Fatalf("first read len = %d, want 2", len(s1.Messages))
	}
	st1 := snapshotTranscriptCacheStatsForTest()
	if st1.FullReads != 1 || st1.Hits != 0 || st1.IncrementalReads != 0 {
		t.Fatalf("after first read stats = %+v, want full=1 hit=0 inc=0", st1)
	}

	// Second read with unchanged file must hit the cache and read 0 new bytes.
	s2, err := ReadFile(path, 0)
	if err != nil {
		t.Fatalf("second ReadFile: %v", err)
	}
	if len(s2.Messages) != 2 || s2.Messages[1].UUID != "m2" {
		t.Fatalf("second read messages mismatch: %d", len(s2.Messages))
	}
	st2 := snapshotTranscriptCacheStatsForTest()
	if st2.Hits != 1 || st2.FullReads != 1 || st2.IncrementalReads != 0 || st2.BytesRead != st1.BytesRead {
		t.Fatalf("after unchanged read stats = %+v, want hits=1 full=1 inc=0 bytes=%d", st2, st1.BytesRead)
	}

	// Append a third message and verify incremental read consumes only the delta.
	l3 := makeMsgLine("m3", "m2", "user", "appended turn", "2026-06-01T10:00:02Z")
	added := appendLine(t, path, l3)

	s3, err := ReadFile(path, 0)
	if err != nil {
		t.Fatalf("third ReadFile after append: %v", err)
	}
	if len(s3.Messages) != 3 || s3.Messages[2].UUID != "m3" {
		t.Fatalf("after append len = %d, last=%v", len(s3.Messages), s3.Messages[len(s3.Messages)-1].UUID)
	}
	st3 := snapshotTranscriptCacheStatsForTest()
	if st3.FullReads != 1 || st3.IncrementalReads != 1 {
		t.Fatalf("after append stats = %+v, want full=1 inc=1", st3)
	}
	if deltaBytes := st3.BytesRead - st2.BytesRead; deltaBytes != added {
		t.Fatalf("incremental BytesRead delta = %d, want %d", deltaBytes, added)
	}
}

func TestTranscriptCacheTornTailRecoversOnFlush(t *testing.T) {
	resetTranscriptCacheForTest()
	dir := t.TempDir()
	path := filepath.Join(dir, "session-torn.jsonl")

	l1 := makeMsgLine("m1", "", "user", "first", "2026-06-01T10:00:00Z")
	l2Full := makeMsgLine("m2", "m1", "assistant", "completed after flush", "2026-06-01T10:00:01Z")
	split := len(l2Full) / 2
	if err := os.WriteFile(path, []byte(l1+l2Full[:split]), 0o600); err != nil {
		t.Fatalf("write torn file: %v", err)
	}

	s1, err := ReadFile(path, 0)
	if err != nil {
		t.Fatalf("ReadFile with torn tail: %v", err)
	}
	if len(s1.Messages) != 1 {
		t.Fatalf("torn read len = %d, want 1", len(s1.Messages))
	}
	if !s1.Diagnostics.MalformedTail || s1.Diagnostics.MalformedLineCount != 1 {
		t.Fatalf("torn diagnostics = %+v, want MalformedTail=true MalformedLineCount=1", s1.Diagnostics)
	}

	// Finish flushing the line.
	appendLine(t, path, l2Full[split:])

	s2, err := ReadFile(path, 0)
	if err != nil {
		t.Fatalf("ReadFile after flush: %v", err)
	}
	if len(s2.Messages) != 2 || s2.Messages[1].UUID != "m2" {
		t.Fatalf("flushed read len = %d, want 2", len(s2.Messages))
	}
	if s2.Diagnostics.MalformedTail || s2.Diagnostics.MalformedLineCount != 0 {
		t.Fatalf("flushed diagnostics = %+v, want clean", s2.Diagnostics)
	}
	st := snapshotTranscriptCacheStatsForTest()
	if st.FullReads != 1 || st.IncrementalReads != 1 {
		t.Fatalf("stats = %+v, want full=1 inc=1", st)
	}
}

func TestTranscriptCacheInvalidatesOnTruncate(t *testing.T) {
	resetTranscriptCacheForTest()
	dir := t.TempDir()
	path := filepath.Join(dir, "session-trunc.jsonl")

	l1 := makeMsgLine("m1", "", "user", "one", "2026-06-01T10:00:00Z")
	l2 := makeMsgLine("m2", "m1", "assistant", "two", "2026-06-01T10:00:01Z")
	l3 := makeMsgLine("m3", "m2", "user", "three", "2026-06-01T10:00:02Z")
	if err := os.WriteFile(path, []byte(l1+l2+l3), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	s1, err := ReadFile(path, 0)
	if err != nil || len(s1.Messages) != 3 {
		t.Fatalf("initial read: len=%d err=%v", len(s1.Messages), err)
	}

	// Truncate back to just l1.
	if err := os.WriteFile(path, []byte(l1), 0o600); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	s2, err := ReadFile(path, 0)
	if err != nil {
		t.Fatalf("read after truncate: %v", err)
	}
	if len(s2.Messages) != 1 || s2.Messages[0].UUID != "m1" {
		t.Fatalf("after truncate len = %d, want 1", len(s2.Messages))
	}
	st := snapshotTranscriptCacheStatsForTest()
	if st.FullReads != 2 {
		t.Fatalf("after truncate FullReads = %d, want 2", st.FullReads)
	}
}

func TestTranscriptCacheInvalidatesOnAtomicRotate(t *testing.T) {
	resetTranscriptCacheForTest()
	dir := t.TempDir()
	path := filepath.Join(dir, "session-rotate.jsonl")

	l1 := makeMsgLine("m1", "", "user", "old session content", "2026-06-01T10:00:00Z")
	if err := os.WriteFile(path, []byte(l1), 0o600); err != nil {
		t.Fatalf("write old: %v", err)
	}
	s1, err := ReadFile(path, 0)
	if err != nil || len(s1.Messages) != 1 || s1.Messages[0].UUID != "m1" {
		t.Fatalf("initial read failed: %+v err=%v", s1, err)
	}

	// Replace atomically with a new inode whose size is larger than the old file.
	tmp := filepath.Join(dir, "session-rotate.jsonl.new")
	n1 := makeMsgLine("n1", "", "user", "rotated session line one", "2026-06-01T11:00:00Z")
	n2 := makeMsgLine("n2", "n1", "assistant", "rotated session line two", "2026-06-01T11:00:01Z")
	if err := os.WriteFile(tmp, []byte(n1+n2), 0o600); err != nil {
		t.Fatalf("write tmp: %v", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatalf("rename: %v", err)
	}

	s2, err := ReadFile(path, 0)
	if err != nil {
		t.Fatalf("read after rotate: %v", err)
	}
	if len(s2.Messages) != 2 || s2.Messages[0].UUID != "n1" || s2.Messages[1].UUID != "n2" {
		t.Fatalf("after rotate messages = %d first=%q, want n1..n2", len(s2.Messages), s2.Messages[0].UUID)
	}
	st := snapshotTranscriptCacheStatsForTest()
	if st.FullReads != 2 || st.IncrementalReads != 0 {
		t.Fatalf("after rotate stats = %+v, want full=2 inc=0", st)
	}
}

func TestTranscriptCacheInvalidatesOnSameSizeRewrite(t *testing.T) {
	resetTranscriptCacheForTest()
	dir := t.TempDir()
	path := filepath.Join(dir, "session-rewrite.jsonl")

	l1 := makeMsgLine("m1", "", "user", "aaaa", "2026-06-01T10:00:00Z")
	if err := os.WriteFile(path, []byte(l1), 0o600); err != nil {
		t.Fatalf("write initial: %v", err)
	}
	fixedTime := time.Date(2026, 6, 1, 10, 0, 5, 0, time.UTC)
	if err := os.Chtimes(path, fixedTime, fixedTime); err != nil {
		t.Fatalf("chtimes: %v", err)
	}

	s1, err := ReadFile(path, 0)
	if err != nil || len(s1.Messages) != 1 || s1.Messages[0].TextContent() != "aaaa" {
		t.Fatalf("initial read mismatch: err=%v", err)
	}

	// Overwrite in place with identical size AND identical mtime but different bytes.
	l2 := makeMsgLine("m1", "", "user", "zzzz", "2026-06-01T10:00:00Z")
	if len(l2) != len(l1) {
		t.Fatalf("test setup: len(l1)=%d != len(l2)=%d", len(l1), len(l2))
	}
	f, err := os.OpenFile(path, os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("open in-place: %v", err)
	}
	if _, err := f.WriteAt([]byte(l2), 0); err != nil {
		_ = f.Close()
		t.Fatalf("writeAt: %v", err)
	}
	_ = f.Close()
	if err := os.Chtimes(path, fixedTime, fixedTime); err != nil {
		t.Fatalf("restore chtimes: %v", err)
	}

	s2, err := ReadFile(path, 0)
	if err != nil {
		t.Fatalf("read after same-size rewrite: %v", err)
	}
	if len(s2.Messages) != 1 || s2.Messages[0].TextContent() != "zzzz" {
		t.Fatalf("same-size rewrite returned stale content %q, want zzzz", s2.Messages[0].TextContent())
	}
}

func TestTranscriptCacheUnsampledInteriorEdits(t *testing.T) {
	const ts = "2026-06-01T10:00:00Z"
	for _, name := range []string{"restored mtime", "edit then append"} {
		t.Run(name, func(t *testing.T) {
			cache := newTranscriptCache()
			path := filepath.Join(t.TempDir(), "session.jsonl")
			initial := makeMsgLine("a", "", "user", "first", ts) +
				makeMsgLine("b", "a", "assistant", "old", ts) +
				makeMsgLine("c", "b", "user", "last", ts)
			if err := os.WriteFile(path, []byte(initial), 0o600); err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if !fileIdentityFromInfo(info).hasID {
				t.Skip("cache reuse requires a file identity")
			}
			if _, _, err := cache.readEntries(path); err != nil {
				t.Fatal(err)
			}
			edited := strings.Replace(initial, "old", "new", 1)
			if err := os.WriteFile(path, []byte(edited), 0o600); err != nil {
				t.Fatal(err)
			}
			want := 3
			if name == "restored mtime" {
				if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
					t.Fatal(err)
				}
			} else {
				appendLine(t, path, makeMsgLine("d", "c", "assistant", "appended", ts))
				want++
			}
			got, _, err := cache.readEntries(path)
			if err != nil || len(got) != want {
				t.Fatalf("read %d entries, want %d: %v", len(got), want, err)
			}
			if got[1].TextContent() != "old" || (want == 4 && got[3].TextContent() != "appended") {
				t.Fatalf("unexpected sampled result: middle=%q last=%q", got[1].TextContent(), got[want-1].TextContent())
			}
		})
	}
}

func checkAgainstFreshParse(t *testing.T, cache *transcriptCache, path string) {
	t.Helper()
	for _, raw := range []bool{false, true} {
		got, err := cache.readSession(path, raw, 0, "", "")
		if err != nil {
			t.Fatal(err)
		}
		want, err := newTranscriptCache().readSession(path, raw, 0, "", "")
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("raw=%t cached branch (%d messages, fork=%t) differs from fresh parse (%d messages, fork=%t)",
				raw, len(got.Messages), got.HasBranches, len(want.Messages), want.HasBranches)
		}
	}
}

func TestTranscriptCacheRandomInPlaceEdits(t *testing.T) {
	cache := newTranscriptCache()
	path := filepath.Join(t.TempDir(), "edit.jsonl")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close() //nolint:errcheck
	var offsets []int64
	var pos int64
	parent := ""
	for i := range 32 {
		id := fmt.Sprintf("node-%d", i)
		line := makeMsgLine(id, parent, "user", "original", "2026-06-01T10:00:00Z")
		offsets = append(offsets, pos+int64(strings.Index(line, "original")))
		n, err := f.WriteString(line)
		if err != nil {
			t.Fatal(err)
		}
		pos += int64(n)
		parent = id
	}
	checkAgainstFreshParse(t, cache, path)
	rng := rand.New(rand.NewPCG(1, 2))
	for i := range 24 {
		offset := offsets[1+rng.IntN(len(offsets)-2)]
		if _, err := f.WriteAt([]byte(fmt.Sprintf("%08d", i)), offset); err != nil {
			t.Fatal(err)
		}
		stamp := time.Unix(1700000000+int64(i), 0)
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatal(err)
		}
		checkAgainstFreshParse(t, cache, path)
	}
}

func TestTranscriptCacheForwardReferences(t *testing.T) {
	for _, field := range []string{"parentUuid", "logicalParentUuid"} {
		t.Run(field, func(t *testing.T) {
			cache := newTranscriptCache()
			path := filepath.Join(t.TempDir(), "forward.jsonl")
			if err := os.WriteFile(path, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			parent := ""
			for i := range 8 {
				root, child, late := fmt.Sprintf("root%d", i), fmt.Sprintf("child%d", i), fmt.Sprintf("late%d", i)
				// Equal timestamps make the length of a newly connected
				// logical branch decide which tip wins.
				lines := []string{
					fmt.Sprintf(`{"uuid":%q,%q:%q,"type":"user","timestamp":"2026-06-01T10:00:01Z"}`+"\n", child, field, late),
					makeMsgLine(root, parent, "user", "root", "2026-06-01T10:00:01Z"),
					makeMsgLine(late, root, "assistant", "late parent", "2026-06-01T10:00:01Z"),
				}
				for _, line := range lines {
					appendLine(t, path, line)
					checkAgainstFreshParse(t, cache, path)
				}
				parent = child
			}
		})
	}
}

func TestTranscriptCacheIncompleteCRLF(t *testing.T) {
	path := filepath.Join(t.TempDir(), "partial.jsonl")
	line := `{"uuid":"one","type":"user"}`
	if err := os.WriteFile(path, []byte(line+"\r"), 0o600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		entries, err := ReadFileRecords(path)
		if err != nil || len(entries) != 1 || string(entries[0].Raw) != line {
			t.Fatalf("partial CRLF: entries=%v err=%v", entries, err)
		}
		appendLine(t, path, "\n")
	}
}

func cacheSmallTranscript(t *testing.T, cache *transcriptCache, dir string, i int) string {
	t.Helper()
	path := filepath.Join(dir, fmt.Sprintf("%02d.jsonl", i))
	line := makeMsgLine("a", "", "user", "hello", "2026-06-01T10:00:00Z")
	if err := os.WriteFile(path, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := cache.readEntries(path); err != nil {
		t.Fatal(err)
	}
	return path
}

func growPastAdmissionLimit(t *testing.T, f *os.File, start int64, line string) {
	t.Helper()
	// Sparse, malformed padding keeps this fixture cheap to parse.
	for offset := start + (1 << 16) - 1; offset < transcriptCacheMaxBytes/3; offset += 1 << 16 {
		if _, err := f.WriteAt([]byte{'\n'}, offset); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.WriteAt([]byte("\n"+line), transcriptCacheMaxBytes/3); err != nil {
		t.Fatal(err)
	}
}

func TestTranscriptCacheAdmission(t *testing.T) {
	t.Run("rejected reads preserve a full cache", func(t *testing.T) {
		cache := newTranscriptCache()
		dir := t.TempDir()
		line := makeMsgLine("a", "", "user", "hello", "2026-06-01T10:00:00Z")
		for i := range transcriptCacheMaxEntries {
			cacheSmallTranscript(t, cache, dir, i)
		}
		oldest, size := cache.lru.Back(), cache.totalBytes
		check := func(path string) {
			t.Helper()
			if len(cache.loading) != 0 || cache.slots[path] != nil || cache.lru.Back() != oldest ||
				cache.totalBytes != size || len(cache.slots) != transcriptCacheMaxEntries {
				t.Errorf("read of %s displaced a good entry or retained a rejected slot", filepath.Base(path))
			}
		}
		if _, err := cache.readView(dir, false, 0, "", ""); err == nil {
			t.Fatal("directory read succeeded")
		}
		check(dir)

		path := filepath.Join(dir, "large.jsonl")
		f, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = f.Close() })
		if err := f.Truncate(maxParseLineBytes + 1); err != nil {
			t.Fatal(err)
		}
		if _, _, err := cache.readEntries(path); !errors.Is(err, bufio.ErrTooLong) {
			t.Fatalf("overlong line: got %v, want ErrTooLong", err)
		}
		check(path)

		growPastAdmissionLimit(t, f, 0, line)
		entries, _, err := cache.readEntries(path)
		if err != nil || len(entries) != 1 || entries[0].TextContent() != "hello" {
			t.Fatalf("oversized read returned %d entries: %v", len(entries), err)
		}
		check(path)
	})
	t.Run("failed opens", func(t *testing.T) {
		cache := newTranscriptCache()
		path := filepath.Join(t.TempDir(), "absent")
		if _, err := cache.readSession(path, false, 0, "", ""); err == nil {
			t.Fatal("expected open failure")
		}
		if _, _, err := cache.readEntries(path); err == nil {
			t.Fatal("expected open failure")
		}
		if len(cache.slots) != 0 {
			t.Fatal("failed open consumed a cache slot")
		}
	})
	t.Run("oversize", func(t *testing.T) {
		cache := newTranscriptCache()
		slot := cache.getOrCreateSlot("large")
		slot.cur = &cachedTranscript{size: transcriptCacheMaxBytes/3 + 1}
		cache.finishRefresh(slot, nil)
		if cache.totalBytes != 0 || len(cache.slots) != 0 || cache.lru.Len() != 0 || len(cache.loading) != 0 {
			t.Fatalf("retained oversized slot: %d bytes", cache.totalBytes)
		}
	})
	t.Run("heap estimate", func(t *testing.T) {
		cache := newTranscriptCache()
		path, _ := writeSizedJSONLTranscript(t, t.TempDir(), 1<<16)
		if _, err := cache.readSession(path, false, 0, "", ""); err != nil {
			t.Fatal(err)
		}
		if cache.totalBytes < 2*cache.bytesRead.Load() {
			t.Fatalf("only charged %d for %d file bytes", cache.totalBytes, cache.bytesRead.Load())
		}
	})
}

func TestTranscriptCacheEvictsPendingLoad(t *testing.T) {
	for _, reader := range []string{"readView", "readEntries"} {
		t.Run(reader, func(t *testing.T) {
			cache := newTranscriptCache()
			path := filepath.Join(t.TempDir(), "pending.jsonl")
			line := makeMsgLine("a", "", "user", "hello", "2026-06-01T10:00:00Z")
			if err := os.WriteFile(path, []byte(line), 0o600); err != nil {
				t.Fatal(err)
			}
			f, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = f.Close() })
			info, err := f.Stat()
			if err != nil {
				t.Fatal(err)
			}

			// Pause the first load with its descriptor open and slot locked.
			// A second reader sees the unlink before the scan can be admitted.
			slot := cache.getOrCreateSlot(path)
			slot.mu.Lock()
			defer slot.mu.Unlock()
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if reader == "readView" {
				_, err = cache.readView(path, false, 0, "", "")
			} else {
				_, _, err = cache.readEntries(path)
			}
			if !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("second read = %v, want ErrNotExist", err)
			}
			err = cache.refreshSlotLocked(slot, f, fileIdentityFromInfo(info), info.Size(), info.ModTime().UnixNano(), true)
			cache.finishRefresh(slot, err)
			if err != nil || len(slot.cur.entries) != 1 {
				t.Fatalf("first load failed to read the open file: %v", err)
			}
			if cache.slots[path] != nil || cache.loading[path] != nil || cache.lru.Len() != 0 || cache.totalBytes != 0 {
				t.Errorf("removed file admitted after eviction: %d bytes", cache.totalBytes)
			}
		})
	}
}

func TestTranscriptCacheTransientRefreshError(t *testing.T) {
	cache := newTranscriptCache()
	path := cacheSmallTranscript(t, cache, t.TempDir(), 0)
	slot := cache.getOrCreateSlot(path)
	slot.mu.Lock()
	defer slot.mu.Unlock()
	before, size := slot.cur, cache.totalBytes
	cache.finishRefresh(slot, os.ErrDeadlineExceeded)
	if cache.slots[path] != slot || slot.cur != before || cache.totalBytes != size {
		t.Error("transient read failure discarded a cached snapshot")
	}
}

func TestTranscriptCacheEvictsObsoleteSlot(t *testing.T) {
	readView := func(path string) ([]*Entry, error) {
		sess, err := ReadFile(path, 0)
		if err != nil {
			return nil, err
		}
		return sess.Messages, nil
	}
	for _, reader := range []struct {
		name string
		read func(string) ([]*Entry, error)
	}{{"ReadFile", readView}, {"ReadFileRecords", ReadFileRecords}} {
		for _, change := range []string{"growth", "directory", "missing", "overlong"} {
			t.Run(reader.name+"/"+change, func(t *testing.T) {
				resetTranscriptCacheForTest()
				t.Cleanup(resetTranscriptCacheForTest)
				cache := defaultTranscriptCache
				dir := t.TempDir()
				var small []string
				for i := range transcriptCacheMaxEntries - 1 {
					small = append(small, cacheSmallTranscript(t, cache, dir, i))
				}
				wantBytes := cache.totalBytes
				path, count := writeSizedJSONLTranscript(t, dir, 1<<20)
				if _, err := reader.read(path); err != nil {
					t.Fatal(err)
				}
				if cache.slots[path] == nil || len(cache.slots) != transcriptCacheMaxEntries || cache.totalBytes <= wantBytes {
					t.Fatal("expected a full cache including the large transcript")
				}

				switch change {
				case "overlong":
					// Append a sparse, unterminated line within the admission bound.
					if err := os.Truncate(path, cache.slots[path].cur.size+maxParseLineBytes+1); err != nil {
						t.Fatal(err)
					}
				case "growth":
					f, err := os.OpenFile(path, os.O_WRONLY, 0)
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = f.Close() })
					line := makeMsgLine("last", fmt.Sprintf("msg-%06d", count), "user", "new", "2026-06-01T12:01:00Z")
					growPastAdmissionLimit(t, f, cache.slots[path].cur.size, line)
				default:
					if err := os.Remove(path); err != nil {
						t.Fatal(err)
					}
					if change == "directory" {
						if err := os.Mkdir(path, 0o700); err != nil {
							t.Fatal(err)
						}
					}
				}
				entries, err := reader.read(path)
				if change == "growth" {
					if err != nil || len(entries) != count+1 || entries[count].UUID != "last" {
						t.Fatalf("expected fresh contents, got %d entries, error %v", len(entries), err)
					}
				} else if err == nil || (change == "missing" && !errors.Is(err, os.ErrNotExist)) ||
					(change == "overlong" && !errors.Is(err, bufio.ErrTooLong)) {
					t.Fatalf("unexpected error for %s: %v", change, err)
				}
				if cache.slots[path] != nil || cache.totalBytes != wantBytes || cache.lru.Len() != len(small) {
					t.Errorf("obsolete slot retained: %d bytes, want %d", cache.totalBytes, wantBytes)
				}
				next := cacheSmallTranscript(t, cache, dir, len(small))
				if cache.slots[next] == nil {
					t.Error("next valid transcript was not admitted")
				}
				for _, good := range small {
					if cache.slots[good] == nil {
						t.Errorf("next admission evicted %s", filepath.Base(good))
					}
				}
			})
		}
	}
}

func TestTranscriptCacheForkAndCompactBoundaryFallback(t *testing.T) {
	resetTranscriptCacheForTest()
	dir := t.TempDir()
	path := filepath.Join(dir, "session-fork.jsonl")

	l1 := makeMsgLine("m1", "", "user", "root", "2026-06-01T10:00:00Z")
	l2 := makeMsgLine("m2", "m1", "assistant", "branch A", "2026-06-01T10:00:01Z")
	if err := os.WriteFile(path, []byte(l1+l2), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := ReadFile(path, 0); err != nil {
		t.Fatalf("initial read: %v", err)
	}

	// Append a sibling fork from m1 with newer timestamp, then a compact boundary.
	l3 := makeMsgLine("m3", "m1", "assistant", "branch B", "2026-06-01T10:00:05Z")
	cb := `{"uuid":"cb1","parentUuid":"","logicalParentUuid":"m3","type":"system","subtype":"compact_boundary","message":{"role":"system","content":"Compacted"},"timestamp":"2026-06-01T10:00:06Z"}` + "\n"
	l4 := makeMsgLine("m4", "cb1", "user", "after compact", "2026-06-01T10:00:07Z")
	appendLine(t, path, l3+cb+l4)

	cachedSess, err := ReadFile(path, 0)
	if err != nil {
		t.Fatalf("cached ReadFile after fork: %v", err)
	}

	// Compare against a clean cold read.
	resetTranscriptCacheForTest()
	freshSess, err := ReadFile(path, 0)
	if err != nil {
		t.Fatalf("fresh ReadFile: %v", err)
	}
	if !cachedSess.HasBranches || cachedSess.HasBranches != freshSess.HasBranches {
		t.Fatalf("HasBranches cached=%v fresh=%v, want true", cachedSess.HasBranches, freshSess.HasBranches)
	}
	if len(cachedSess.Messages) != len(freshSess.Messages) {
		t.Fatalf("len cached=%d fresh=%d", len(cachedSess.Messages), len(freshSess.Messages))
	}
	for i := range freshSess.Messages {
		if cachedSess.Messages[i].UUID != freshSess.Messages[i].UUID {
			t.Fatalf("msg[%d] cached=%q fresh=%q", i, cachedSess.Messages[i].UUID, freshSess.Messages[i].UUID)
		}
	}
}

func TestTranscriptCacheMutationIsolation(t *testing.T) {
	resetTranscriptCacheForTest()
	dir := t.TempDir()
	path := filepath.Join(dir, "session-iso.jsonl")

	l1 := `{"uuid":"m1","parentUuid":"","type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"tool-1","name":"Bash"}]},"timestamp":"2026-06-01T10:00:00Z"}` + "\n"
	if err := os.WriteFile(path, []byte(l1), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	s1, err := ReadFile(path, 0)
	if err != nil {
		t.Fatalf("first read: %v", err)
	}
	if len(s1.Messages) != 1 || !s1.OrphanedToolUseIDs["tool-1"] {
		t.Fatalf("unexpected first session: len=%d orphaned=%v", len(s1.Messages), s1.OrphanedToolUseIDs)
	}

	// Mutate caller's slice and map.
	s1.Messages[0].Type = "modified"
	s1.Messages[0].Message[0] = '!'
	s1.Messages[0].Raw[0] = '!'
	s1.Messages[0] = nil
	delete(s1.OrphanedToolUseIDs, "tool-1")
	s1.OrphanedToolUseIDs["bogus"] = true

	s2, err := ReadFile(path, 0)
	if err != nil {
		t.Fatalf("second read: %v", err)
	}
	if len(s2.Messages) != 1 || s2.Messages[0] == nil || s2.Messages[0].UUID != "m1" {
		t.Fatalf("cached messages corrupted by caller mutation")
	}
	if !s2.OrphanedToolUseIDs["tool-1"] || s2.OrphanedToolUseIDs["bogus"] {
		t.Fatalf("cached OrphanedToolUseIDs corrupted: %v", s2.OrphanedToolUseIDs)
	}
	if e := s2.Messages[0]; e.Type != "assistant" || e.Message[0] != '{' || string(e.Raw)+"\n" != l1 {
		t.Fatal("caller mutation leaked into cached message")
	}
	records, err := ReadFileRecords(path)
	if err != nil {
		t.Fatal(err)
	}
	records[0].Raw[0] = '!'
	again, err := ReadFileRecords(path)
	if err != nil || string(again[0].Raw)+"\n" != l1 {
		t.Fatalf("record mutation leaked: %v", err)
	}
}

func TestTranscriptCacheSmallFileGrowth(t *testing.T) {
	resetTranscriptCacheForTest()
	dir := t.TempDir()
	path := filepath.Join(dir, "session-small.jsonl")

	// Start with a file strictly smaller than sampleBytes (64 bytes).
	tiny := `{"uuid":"u1","type":"user"}` + "\n"
	if len(tiny) >= sampleBytes {
		t.Fatalf("expected tiny line < %d bytes, got %d", sampleBytes, len(tiny))
	}
	if err := os.WriteFile(path, []byte(tiny), 0o600); err != nil {
		t.Fatalf("write tiny: %v", err)
	}
	if _, err := ReadFile(path, 0); err != nil {
		t.Fatalf("read tiny: %v", err)
	}

	// Grow past 64 bytes via incremental append.
	appendLine(t, path, makeMsgLine("u2", "u1", "assistant", "now well past sixty-four bytes of transcript", "2026-06-01T10:00:01Z"))
	s2, err := ReadFile(path, 0)
	if err != nil || len(s2.Messages) != 2 {
		t.Fatalf("read after grow: len=%d err=%v", len(s2.Messages), err)
	}

	// Unchanged read after growing past 64 bytes MUST hit cache.
	stBefore := snapshotTranscriptCacheStatsForTest()
	s3, err := ReadFile(path, 0)
	if err != nil || len(s3.Messages) != 2 {
		t.Fatalf("read unchanged after grow: len=%d err=%v", len(s3.Messages), err)
	}
	stAfter := snapshotTranscriptCacheStatsForTest()
	if stAfter.Hits != stBefore.Hits+1 {
		t.Fatalf("expected cache hit after small-file growth, stats before=%+v after=%+v", stBefore, stAfter)
	}
}

func TestTranscriptCacheLRUEviction(t *testing.T) {
	resetTranscriptCacheForTest()
	dir := t.TempDir()

	total := transcriptCacheMaxEntries + 4
	for i := 0; i < total; i++ {
		p := filepath.Join(dir, fmt.Sprintf("session-%02d.jsonl", i))
		line := makeMsgLine("m1", "", "user", fmt.Sprintf("msg %d", i), "2026-06-01T10:00:00Z")
		if err := os.WriteFile(p, []byte(line), 0o600); err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
		if _, err := ReadFile(p, 0); err != nil {
			t.Fatalf("read %d: %v", i, err)
		}
	}

	defaultTranscriptCache.mu.Lock()
	slotCount := len(defaultTranscriptCache.slots)
	defaultTranscriptCache.mu.Unlock()
	if slotCount > transcriptCacheMaxEntries {
		t.Fatalf("cache slots = %d, exceeds max %d", slotCount, transcriptCacheMaxEntries)
	}
}

func TestTranscriptCacheConcurrentReadsAndAppends(t *testing.T) {
	resetTranscriptCacheForTest()
	dir := t.TempDir()
	path := filepath.Join(dir, "session-race.jsonl")

	l1 := makeMsgLine("m0", "", "user", "seed", "2026-06-01T10:00:00Z")
	if err := os.WriteFile(path, []byte(l1), 0o600); err != nil {
		t.Fatalf("write seed: %v", err)
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 64)

	// Writer appends 20 messages sequentially.
	wg.Add(1)
	go func() {
		defer wg.Done()
		parent := "m0"
		for i := 1; i <= 20; i++ {
			id := fmt.Sprintf("m%d", i)
			ts := time.Date(2026, 6, 1, 10, 0, i, 0, time.UTC).Format(time.RFC3339)
			line := makeMsgLine(id, parent, "assistant", fmt.Sprintf("turn %d", i), ts)
			f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
			if err != nil {
				errCh <- err
				return
			}
			_, wErr := f.WriteString(line)
			_ = f.Close()
			if wErr != nil {
				errCh <- wErr
				return
			}
			parent = id
		}
	}()

	// Concurrent readers exercise ReadFile and ReadFileRaw simultaneously.
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func(raw bool) {
			defer wg.Done()
			for i := 0; i < 25; i++ {
				var err error
				if raw {
					_, err = ReadFileRaw(path, 0)
				} else {
					_, err = ReadFile(path, 1)
				}
				if err != nil {
					errCh <- err
					return
				}
			}
		}(r%2 == 0)
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent error: %v", err)
	}

	final, err := ReadFile(path, 0)
	if err != nil {
		t.Fatalf("final read: %v", err)
	}
	if len(final.Messages) != 21 {
		t.Fatalf("final len = %d, want 21", len(final.Messages))
	}
}
