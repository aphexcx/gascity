//go:build unix

package events

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// newIdleTailWatcher records n events and returns a watcher already positioned
// at the end of the active log, as a follower that starts from LatestSeq is.
func newIdleTailWatcher(t testing.TB, path string, n int) (*FileRecorder, *fileWatcher) {
	t.Helper()
	rec, err := NewFileRecorder(path, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rec.Close() })
	for i := 0; i < n; i++ {
		rec.Record(Event{Type: BeadCreated, Actor: "human", Subject: fmt.Sprintf("seed-%d", i)})
	}
	latest, err := rec.LatestSeq()
	if err != nil {
		t.Fatal(err)
	}
	w, err := rec.Watch(context.Background(), latest)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Close() })
	return rec, w.(*fileWatcher)
}

// pollOnce runs the per-poll pipeline Next runs once no event is buffered.
func pollOnce(t testing.TB, w *fileWatcher) {
	t.Helper()
	if cont, err := w.stepRotation(); err != nil || cont {
		t.Fatalf("stepRotation = (%t, %v), want (false, nil) on an unrotated log", cont, err)
	}
	if err := w.stepTail(); err != nil {
		t.Fatalf("stepTail: %v", err)
	}
}

// TestWatcherIdlePollDoesNotOpenAnUnchangedLog pins that a poll over a log
// that has not grown since the last read costs one stat and nothing more. A
// follower polls four times a second for as long as its session lives, and on
// an idle city every one of those polls used to open, stat, seek, read and
// close the active log only to find no new bytes.
//
// The log is made unreadable once the watcher sits at its end: a stat still
// answers, but any open fails loudly, so a nil error proves the poll never
// opened the file.
func TestWatcherIdlePollDoesNotOpenAnUnchangedLog(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root opens a mode-0 file, so the unreadable log cannot show an open")
	}
	path := filepath.Join(t.TempDir(), "events.jsonl")
	_, w := newIdleTailWatcher(t, path, 3)

	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0o644) })

	for i := 0; i < 3; i++ {
		if cont, err := w.stepRotation(); err != nil || cont {
			t.Fatalf("poll %d: stepRotation = (%t, %v), want (false, nil)", i, cont, err)
		}
		if err := w.stepTail(); err != nil {
			t.Fatalf("poll %d: stepTail on an unchanged log = %v, want nil: the idle poll opened the log", i, err)
		}
	}
	if len(w.buf) != 0 {
		t.Fatalf("idle polls buffered %d events, want 0", len(w.buf))
	}
}

// TestWatcherIdlePollStillDeliversTheNextAppend is the other half of the
// skip: once the log grows past the read offset, the very next poll reads
// it, so an idle follower still sees a new event one poll after it lands.
func TestWatcherIdlePollStillDeliversTheNextAppend(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	rec, w := newIdleTailWatcher(t, path, 3)

	pollOnce(t, w)
	pollOnce(t, w)
	if len(w.buf) != 0 {
		t.Fatalf("idle polls buffered %d events, want 0", len(w.buf))
	}

	rec.Record(Event{Type: BeadClosed, Actor: "human", Subject: "fresh-1"})
	pollOnce(t, w)
	if len(w.buf) != 1 || w.buf[0].Subject != "fresh-1" {
		t.Fatalf("poll after an append buffered %+v, want the one event fresh-1", w.buf)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	w.ctx = ctx
	got, err := w.Next()
	if err != nil || got.Subject != "fresh-1" {
		t.Fatalf("Next = (%+v, %v), want fresh-1", got, err)
	}
}

// BenchmarkWatcherIdlePoll measures one poll of a follower sitting at the end
// of a 100 MiB active log that does not grow: the cost an idle city pays four
// times a second per watcher.
func BenchmarkWatcherIdlePoll(b *testing.B) {
	const target = 100 << 20
	path := filepath.Join(b.TempDir(), "events.jsonl")
	writeSyntheticEventLog(b, path, target)
	_, w := newIdleTailWatcher(b, path, 1)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		pollOnce(b, w)
	}
}

// writeSyntheticEventLog fills path with well-formed event lines until it holds
// at least size bytes, so the benchmark's log has the shape of a real one.
func writeSyntheticEventLog(tb testing.TB, path string, size int64) {
	tb.Helper()
	f, err := os.Create(path)
	if err != nil {
		tb.Fatal(err)
	}
	bw := bufio.NewWriterSize(f, 1<<20)
	var written int64
	for seq := uint64(1); written < size; seq++ {
		n, err := fmt.Fprintf(bw, `{"seq":%d,"type":"bead.updated","ts":"2026-01-01T00:00:00Z","actor":"bench","subject":"bx-%07d","payload":{"id":"bx-%07d","status":"open"}}`+"\n", seq, seq, seq)
		if err != nil {
			tb.Fatal(err)
		}
		written += int64(n)
	}
	if err := bw.Flush(); err != nil {
		tb.Fatal(err)
	}
	if err := f.Close(); err != nil {
		tb.Fatal(err)
	}
}
