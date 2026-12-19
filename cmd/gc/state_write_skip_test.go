//go:build !windows

package main

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func testFileInode(t *testing.T, path string) uint64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		t.Skip("platform FileInfo.Sys() is not *syscall.Stat_t")
	}
	return st.Ino
}

func TestWriteDispatchHealthSkipsUnchanged(t *testing.T) {
	cityDir := t.TempDir()
	health := dispatchHealth{
		State:        dispatchHealthStateOK,
		CheckedAt:    "2026-06-01T12:00:00Z",
		BoundSeconds: 180,
		Items:        []dispatchHealthItem{},
	}
	if err := writeDispatchHealth(cityDir, health); err != nil {
		t.Fatalf("first writeDispatchHealth: %v", err)
	}
	path := dispatchHealthPath(cityDir)
	inoBefore := testFileInode(t, path)

	if err := writeDispatchHealth(cityDir, health); err != nil {
		t.Fatalf("second writeDispatchHealth: %v", err)
	}
	inoAfter := testFileInode(t, path)
	if inoAfter != inoBefore {
		t.Fatalf("writeDispatchHealth replaced unchanged file inode (%d -> %d)", inoBefore, inoAfter)
	}
	checkPrivateModeRepair(t, path, func() error { return writeDispatchHealth(cityDir, health) })
}

func TestSaveDriftRestartHistorySkipsUnchanged(t *testing.T) {
	path := filepath.Join(t.TempDir(), driftRestartHistoryFile)
	attempts := []time.Time{
		time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC),
		time.Date(2026, 6, 1, 12, 0, 10, 0, time.UTC),
	}
	if err := saveDriftRestartHistory(path, attempts); err != nil {
		t.Fatalf("first saveDriftRestartHistory: %v", err)
	}
	inoBefore := testFileInode(t, path)

	if err := saveDriftRestartHistory(path, attempts); err != nil {
		t.Fatalf("second saveDriftRestartHistory: %v", err)
	}
	inoAfter := testFileInode(t, path)
	if inoAfter != inoBefore {
		t.Fatalf("saveDriftRestartHistory replaced unchanged file inode (%d -> %d)", inoBefore, inoAfter)
	}
	checkPrivateModeRepair(t, path, func() error { return saveDriftRestartHistory(path, attempts) })
}

func checkPrivateModeRepair(t *testing.T, path string, write func() error) {
	t.Helper()
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := write(); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("unchanged state retained mode %o, want 600", got)
	}
}

func TestWriteProviderScopeOwnershipJournalSkipsUnchanged(t *testing.T) {
	cityDir := t.TempDir()
	journal := providerScopeOwnershipJournal{
		Version: 1,
		Scopes: map[string]providerScopeOwnershipEntry{
			"city": {
				ScopePath:      cityDir,
				LifecycleOwner: providerScopeLifecycleOwner,
				State:          providerScopeReady,
			},
		},
	}
	if err := writeProviderScopeOwnershipJournal(cityDir, journal); err != nil {
		t.Fatalf("first writeProviderScopeOwnershipJournal: %v", err)
	}
	path := providerScopeOwnershipPath(cityDir)
	inoBefore := testFileInode(t, path)

	if err := writeProviderScopeOwnershipJournal(cityDir, journal); err != nil {
		t.Fatalf("second writeProviderScopeOwnershipJournal: %v", err)
	}
	inoAfter := testFileInode(t, path)
	if inoAfter != inoBefore {
		t.Fatalf("writeProviderScopeOwnershipJournal replaced unchanged file inode (%d -> %d)", inoBefore, inoAfter)
	}
}

func TestWriteDoltRuntimeStateFileSkipsUnchanged(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dolt-state.json")
	state := doltRuntimeState{
		Running:   true,
		PID:       12345,
		Port:      3307,
		DataDir:   "/tmp/dolt",
		StartedAt: "2026-06-01T12:00:00Z",
	}
	if err := writeDoltRuntimeStateFile(path, state); err != nil {
		t.Fatalf("first writeDoltRuntimeStateFile: %v", err)
	}
	inoBefore := testFileInode(t, path)

	if err := writeDoltRuntimeStateFile(path, state); err != nil {
		t.Fatalf("second writeDoltRuntimeStateFile: %v", err)
	}
	inoAfter := testFileInode(t, path)
	if inoAfter != inoBefore {
		t.Fatalf("writeDoltRuntimeStateFile replaced unchanged file inode (%d -> %d)", inoBefore, inoAfter)
	}
}

func TestSessionReconcilerTraceArmStoreRemoveNoopSkipsRewrite(t *testing.T) {
	cityDir := t.TempDir()
	store := newSessionReconcilerTraceArmStore(cityDir)
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	if _, err := store.upsertArm(TraceArm{
		ScopeType:      TraceArmScopeTemplate,
		ScopeValue:     "worker",
		Source:         TraceArmSourceManual,
		Level:          TraceModeDetail,
		ArmedAt:        now,
		ExpiresAt:      now.Add(10 * time.Minute),
		LastExtendedAt: now,
		UpdatedAt:      now,
	}); err != nil {
		t.Fatalf("upsertArm: %v", err)
	}
	path := filepath.Join(store.rootDir, sessionReconcilerTraceArmsFile)
	inoBefore := testFileInode(t, path)

	if _, err := store.remove(TraceArmScopeTemplate, "nonexistent", false); err != nil {
		t.Fatalf("no-op remove: %v", err)
	}
	inoAfter := testFileInode(t, path)
	if inoAfter != inoBefore {
		t.Fatalf("no-op trace arm remove replaced arms.json inode (%d -> %d)", inoBefore, inoAfter)
	}
}

func TestWriteNudgePollerPIDSkipsUnchanged(t *testing.T) {
	path := filepath.Join(t.TempDir(), "worker.pid")
	if err := writeNudgePollerPID(path, 4242); err != nil {
		t.Fatalf("first writeNudgePollerPID: %v", err)
	}
	inoBefore := testFileInode(t, path)

	if err := writeNudgePollerPID(path, 4242); err != nil {
		t.Fatalf("second writeNudgePollerPID: %v", err)
	}
	inoAfter := testFileInode(t, path)
	if inoAfter != inoBefore {
		t.Fatalf("writeNudgePollerPID replaced unchanged file inode (%d -> %d)", inoBefore, inoAfter)
	}
}
