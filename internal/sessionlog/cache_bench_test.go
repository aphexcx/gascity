package sessionlog

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func writeSizedJSONLTranscript(tb testing.TB, dir string, targetBytes int) (string, int) {
	tb.Helper()
	path := filepath.Join(dir, "large-session.jsonl")
	f, err := os.Create(path)
	if err != nil {
		tb.Fatalf("create transcript: %v", err)
	}
	defer f.Close() //nolint:errcheck

	payload := strings.Repeat("transcript message body segment ", 64) // ~2 KiB per line
	written := 0
	count := 0
	parent := ""
	for written < targetBytes {
		count++
		id := fmt.Sprintf("msg-%06d", count)
		role := "assistant"
		if count%2 == 1 {
			role = "user"
		}
		line := fmt.Sprintf(
			`{"uuid":%q,"parentUuid":%q,"type":%q,"message":{"role":%q,"content":%q},"timestamp":"2026-06-01T12:00:00Z"}`+"\n",
			id, parent, role, role, payload,
		)
		n, err := f.WriteString(line)
		if err != nil {
			tb.Fatalf("write line %d: %v", count, err)
		}
		written += n
		parent = id
	}
	if err := f.Close(); err != nil {
		tb.Fatalf("close transcript: %v", err)
	}
	return path, count
}

func TestReadFileUnchangedAvoidsReparseAllocations(t *testing.T) {
	const fileSize = 2 * 1024 * 1024 // 2 MiB JSONL
	path, wantCount := writeSizedJSONLTranscript(t, t.TempDir(), fileSize)

	sess, err := ReadFile(path, 0)
	if err != nil {
		t.Fatalf("initial ReadFile: %v", err)
	}
	if len(sess.Messages) != wantCount {
		t.Fatalf("initial message count = %d, want %d", len(sess.Messages), wantCount)
	}

	// Every reader owns its mutable fields. Measure the unavoidable copy
	// separately so the original reparse budget still covers cache work.
	var baseline, before, after runtime.MemStats
	runtime.ReadMemStats(&baseline)
	cloned := cloneEntries(sess.Messages)
	runtime.ReadMemStats(&before)
	runtime.KeepAlive(cloned)
	stats := snapshotTranscriptCacheStatsForTest()
	sess2, err := ReadFile(path, 0)
	if err != nil {
		t.Fatalf("second ReadFile: %v", err)
	}
	runtime.ReadMemStats(&after)

	if len(sess2.Messages) != wantCount {
		t.Fatalf("second message count = %d, want %d", len(sess2.Messages), wantCount)
	}
	allocBytes := after.TotalAlloc - before.TotalAlloc
	t.Logf("unchanged ReadFile on %d-byte JSONL allocated %d bytes", fileSize, allocBytes)
	copyBytes := before.TotalAlloc - baseline.TotalAlloc
	if copyBytes > 3*fileSize || allocBytes > copyBytes+fileSize/4 {
		t.Fatalf("unchanged ReadFile allocated %d bytes including %d bytes for owned entries", allocBytes, copyBytes)
	}
	if next := snapshotTranscriptCacheStatsForTest(); next.BytesRead != stats.BytesRead || next.Hits != stats.Hits+1 {
		t.Fatalf("expected a cache hit with no parsing: before=%+v after=%+v", stats, next)
	}
}

func BenchmarkReadFile50MBUnchanged(b *testing.B) {
	path, wantCount := writeSizedJSONLTranscript(b, b.TempDir(), 50*1024*1024)
	sess, err := ReadFile(path, 0)
	if err != nil {
		b.Fatalf("warmup ReadFile: %v", err)
	}
	if len(sess.Messages) != wantCount {
		b.Fatalf("warmup count = %d, want %d", len(sess.Messages), wantCount)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		got, err := ReadFile(path, 0)
		if err != nil {
			b.Fatalf("ReadFile: %v", err)
		}
		if len(got.Messages) != wantCount {
			b.Fatalf("count = %d, want %d", len(got.Messages), wantCount)
		}
	}
}

func BenchmarkReadFile50MBAppend(b *testing.B) {
	path, count := writeSizedJSONLTranscript(b, b.TempDir(), 50*1024*1024)
	if _, err := ReadFile(path, 0); err != nil {
		b.Fatalf("warmup ReadFile: %v", err)
	}
	parent := fmt.Sprintf("msg-%06d", count)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		count++
		id := fmt.Sprintf("msg-%06d", count)
		line := fmt.Sprintf(
			`{"uuid":%q,"parentUuid":%q,"type":"assistant","message":{"role":"assistant","content":"incremental turn %d"},"timestamp":"2026-06-01T12:00:01Z"}`+"\n",
			id, parent, i,
		)
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			b.Fatalf("open append: %v", err)
		}
		if _, err := f.WriteString(line); err != nil {
			_ = f.Close()
			b.Fatalf("append write: %v", err)
		}
		if err := f.Close(); err != nil {
			b.Fatalf("append close: %v", err)
		}
		parent = id
		b.StartTimer()

		got, err := ReadFile(path, 0)
		if err != nil {
			b.Fatalf("ReadFile after append: %v", err)
		}
		if len(got.Messages) != count {
			b.Fatalf("count = %d, want %d", len(got.Messages), count)
		}
	}
}
