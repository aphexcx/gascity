//go:build darwin

package tmux

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestFetchProcessSnapshotDarwinZeroPSExec verifies that Darwin process-table
// snapshotting reads process metadata natively without execing `ps`.
func TestFetchProcessSnapshotDarwinZeroPSExec(t *testing.T) {
	binDir := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "ps-exec.log")
	wrapper := fmt.Sprintf("#!/bin/sh\necho ps >> %q\nexec /bin/ps \"$@\"\n", logPath)
	psPath := filepath.Join(binDir, "ps")
	if err := os.WriteFile(psPath, []byte(wrapper), 0o755); err != nil {
		t.Fatalf("WriteFile(ps wrapper): %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	snap, err := fetchProcessSnapshot(context.Background())
	if err != nil {
		t.Fatalf("fetchProcessSnapshot: %v", err)
	}

	selfPID := strconv.Itoa(os.Getpid())
	selfProc, ok := snap.byPID[selfPID]
	if !ok {
		t.Fatalf("snapshot missing current process PID %s", selfPID)
	}
	if wantPPID := strconv.Itoa(os.Getppid()); selfProc.PPID != wantPPID {
		t.Fatalf("self PPID = %q, want %q", selfProc.PPID, wantPPID)
	}
	if selfProc.Command == "" {
		t.Fatalf("self Command is empty for PID %s", selfPID)
	}

	data, readErr := os.ReadFile(logPath)
	psExecs := 0
	if readErr == nil {
		for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
			if line != "" {
				psExecs++
			}
		}
	}
	t.Logf("MEASURE darwin_process_snapshot: pids=%d ps_execs=%d self_comm=%q", len(snap.byPID), psExecs, selfProc.Command)
	if psExecs != 0 {
		t.Fatalf("ps exec count = %d, want 0 on Darwin", psExecs)
	}
}

func BenchmarkFetchProcessSnapshotDarwin(b *testing.B) {
	ctx := context.Background()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		snap, err := fetchProcessSnapshot(ctx)
		if err != nil {
			b.Fatalf("fetchProcessSnapshot: %v", err)
		}
		if len(snap.byPID) == 0 {
			b.Fatal("empty process snapshot")
		}
	}
}

func BenchmarkFetchProcessSnapshotDarwinForPanes(b *testing.B) {
	ctx := context.Background()
	panePIDs := []string{strconv.Itoa(os.Getpid())}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		snap, err := fetchProcessSnapshotForPanes(ctx, panePIDs)
		if err != nil {
			b.Fatalf("fetchProcessSnapshotForPanes: %v", err)
		}
		if len(snap.byPID) == 0 {
			b.Fatal("empty process snapshot")
		}
	}
}

func TestFetchProcessSnapshotDarwinForPanesResolvesSelfAndZeroPSExec(t *testing.T) {
	binDir := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "ps-exec.log")
	wrapper := fmt.Sprintf("#!/bin/sh\necho ps >> %q\nexec /bin/ps \"$@\"\n", logPath)
	if err := os.WriteFile(filepath.Join(binDir, "ps"), []byte(wrapper), 0o755); err != nil {
		t.Fatalf("WriteFile(ps wrapper): %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	selfPID := strconv.Itoa(os.Getpid())
	snap, err := fetchProcessSnapshotForPanes(context.Background(), []string{selfPID})
	if err != nil {
		t.Fatalf("fetchProcessSnapshotForPanes: %v", err)
	}
	proc, ok := snap.byPID[selfPID]
	if !ok {
		t.Fatalf("missing self PID %s", selfPID)
	}
	if proc.Args == "" {
		t.Fatalf("expected non-empty Args for pane PID %s", selfPID)
	}
	if _, err := os.Stat(logPath); !os.IsNotExist(err) {
		t.Fatalf("expected zero ps execs, log stat err=%v", err)
	}
}
