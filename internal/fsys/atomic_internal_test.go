package fsys

import (
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

type pausedRenameFS struct {
	FS
	ready  chan string
	resume chan struct{}
}

func (f pausedRenameFS) Rename(oldpath, newpath string) error {
	f.ready <- oldpath
	<-f.resume
	return f.FS.Rename(oldpath, newpath)
}

func TestWriteFileAtomic_OverlappingWritesWithReversedClock(t *testing.T) {
	const path = "/config"
	fs := NewFake()
	first := pausedRenameFS{fs, make(chan string), make(chan struct{})}
	done := make(chan error)
	// Keep host process probes out of both bubbles.
	alive := func(pid int) bool { return pid == os.Getpid() }

	// Each bubble starts at the same instant. The first writer samples one
	// nanosecond later but takes the earlier counter, so their sums coincide.
	go func() {
		var err error
		synctest.Test(t, func(*testing.T) {
			synctest.Sleep(time.Nanosecond)
			err = writeFileAtomic(first, path, []byte("first"), 0o600, alive)
		})
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("first write returned before rename: %v", err)
	case tmp := <-first.ready:
		if pid, ok := parseAtomicTempPID(strings.TrimPrefix(tmp, path+".tmp.")); !ok || pid != os.Getpid() {
			t.Errorf("cannot identify live writer of %q", tmp)
		}
	}
	// A failure in the second bubble calls FailNow on the outer test.
	// Always release the first writer and wait for its rename to finish.
	defer func() {
		close(first.resume)
		if err := <-done; err != nil {
			t.Errorf("first write: %v", err)
			return
		}
		if len(fs.Files) != 1 || string(fs.Files[path]) != "first" || fs.Modes[path] != 0o600 {
			t.Errorf("expected only the last rename's contents and mode, got files %q, modes %v", fs.Files, fs.Modes)
		}
	}()
	synctest.Test(t, func(t *testing.T) {
		if err := writeFileAtomic(fs, path, []byte("second"), 0o644, alive); err != nil {
			t.Errorf("second write: %v", err)
		}
	})
}

func TestWriteFileAtomic_SweepsOrphanFromBeforeEpoch(t *testing.T) {
	const path = "/config"
	const deadPID = 123
	counter := time.Unix(-1, 0).UnixNano()
	suffix := nextAtomicTempSuffix(deadPID, &counter)
	if pid, ok := parseAtomicTempPID(suffix); !ok || pid != deadPID {
		t.Errorf("cannot identify dead writer of %q", suffix)
	}
	fs := NewFake()
	orphan := path + ".tmp." + suffix
	if err := fs.WriteFile(orphan, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	sweepDeadAtomicOrphans(fs, path, func(pid int) bool { return pid != deadPID })
	if _, ok := fs.Files[orphan]; ok {
		t.Errorf("dead writer's orphan %q was not swept", orphan)
	}
}

func TestWriteFileIfContentOrModeChangedAtomic_RewritesWhenIdentityChanges(t *testing.T) {
	fs := &identityChangingFS{data: []byte("#!/bin/sh\n")}

	if err := WriteFileIfContentOrModeChangedAtomic(fs, "/script.sh", fs.data, 0o755); err != nil {
		t.Fatalf("WriteFileIfContentOrModeChangedAtomic: %v", err)
	}

	if !fs.renamed {
		t.Fatalf("identity-changing file was not rewritten")
	}
}

func TestWriteFileIfChangedAtomic_RewritesWhenIdentityChanges(t *testing.T) {
	fs := &identityChangingFS{data: []byte("hello = true\n")}

	if err := WriteFileIfChangedAtomic(fs, "/config.toml", fs.data, 0o644); err != nil {
		t.Fatalf("WriteFileIfChangedAtomic: %v", err)
	}

	if !fs.renamed {
		t.Fatalf("identity-changing file was not rewritten")
	}
}

func TestWriteFileIfContentOrModeChangedAtomic_RewritesWithoutSnapshotIdentity(t *testing.T) {
	fs := &noIdentitySnapshotFS{data: []byte("#!/bin/sh\n")}

	if err := WriteFileIfContentOrModeChangedAtomic(fs, "/script.sh", fs.data, 0o755); err != nil {
		t.Fatalf("WriteFileIfContentOrModeChangedAtomic: %v", err)
	}

	if !fs.renamed {
		t.Fatalf("no-identity snapshot was not rewritten")
	}
}

func TestWriteFileIfChangedAtomic_RewritesWithoutSnapshotIdentity(t *testing.T) {
	fs := &noIdentitySnapshotFS{data: []byte("hello = true\n")}

	if err := WriteFileIfChangedAtomic(fs, "/config.toml", fs.data, 0o644); err != nil {
		t.Fatalf("WriteFileIfChangedAtomic: %v", err)
	}

	if !fs.renamed {
		t.Fatalf("no-identity snapshot was not rewritten")
	}
}

func TestDeviceAndInode(t *testing.T) {
	info := identityFileInfo{id: fileIdentity{dev: 7, ino: 11}}
	if dev, ino, ok := DeviceAndInode(info); !ok || dev != 7 || ino != 11 {
		t.Fatalf("DeviceAndInode = (%d, %d, %t), want (7, 11, true)", dev, ino, ok)
	}
}

func TestFileIdentityFromSys_NormalizesSignedDeviceField(t *testing.T) {
	id, ok := fileIdentityFromSys(struct {
		Dev int32
		Ino uint64
	}{
		Dev: 7,
		Ino: 11,
	})
	if !ok {
		t.Fatalf("fileIdentityFromSys returned ok=false for signed Dev field")
	}

	want := fileIdentity{dev: 7, ino: 11}
	if id != want {
		t.Fatalf("fileIdentityFromSys = %#v, want %#v", id, want)
	}
}

func TestFileIdentityFromSys_NormalizesSignedDeviceFieldPointer(t *testing.T) {
	id, ok := fileIdentityFromSys(&struct {
		Dev int32
		Ino uint64
	}{
		Dev: 7,
		Ino: 11,
	})
	if !ok {
		t.Fatalf("fileIdentityFromSys returned ok=false for pointer-shaped signed Dev field")
	}

	want := fileIdentity{dev: 7, ino: 11}
	if id != want {
		t.Fatalf("fileIdentityFromSys = %#v, want %#v", id, want)
	}
}

func TestFileIdentityFromSys_PreservesNegativeSignedDeviceFieldBits(t *testing.T) {
	id, ok := fileIdentityFromSys(struct {
		Dev int32
		Ino uint64
	}{
		Dev: -1,
		Ino: 11,
	})
	if !ok {
		t.Fatalf("fileIdentityFromSys returned ok=false for negative signed Dev field")
	}

	dev := int32(-1)
	want := fileIdentity{dev: uint64(dev), ino: 11}
	if id != want {
		t.Fatalf("fileIdentityFromSys = %#v, want %#v", id, want)
	}
}

type identityChangingFS struct {
	data        []byte
	snapshotErr error
	renamed     bool
	lstats      int
}

func (f *identityChangingFS) MkdirAll(string, os.FileMode) error { return nil }

func (f *identityChangingFS) WriteFile(string, []byte, os.FileMode) error { return nil }

func (f *identityChangingFS) ReadFile(string) ([]byte, error) { return f.data, nil }

func (f *identityChangingFS) Stat(string) (os.FileInfo, error) {
	return identityFileInfo{mode: 0o755, id: fileIdentity{dev: 1, ino: 1}}, nil
}

func (f *identityChangingFS) Lstat(string) (os.FileInfo, error) {
	f.lstats++
	id := fileIdentity{dev: 1, ino: 1}
	if f.lstats > 1 {
		id = fileIdentity{dev: 1, ino: 2}
	}
	return identityFileInfo{mode: 0o755, id: id}, nil
}

func (f *identityChangingFS) ReadDir(string) ([]os.DirEntry, error) { return nil, nil }

func (f *identityChangingFS) Rename(string, string) error {
	f.renamed = true
	return nil
}

func (f *identityChangingFS) Remove(string) error { return nil }

func (f *identityChangingFS) Chmod(string, os.FileMode) error { return nil }

func (f *identityChangingFS) readRegularFileSnapshot(string) (regularFileSnapshot, error) {
	if f.snapshotErr != nil {
		return regularFileSnapshot{}, f.snapshotErr
	}
	return regularFileSnapshot{
		data:  f.data,
		id:    fileIdentity{dev: 1, ino: 1},
		hasID: true,
	}, nil
}

type identityFileInfo struct {
	mode os.FileMode
	id   fileIdentity
}

func (i identityFileInfo) Name() string       { return "script.sh" }
func (i identityFileInfo) Size() int64        { return int64(len("#!/bin/sh\n")) }
func (i identityFileInfo) Mode() os.FileMode  { return i.mode }
func (i identityFileInfo) ModTime() time.Time { return time.Time{} }
func (i identityFileInfo) IsDir() bool        { return false }
func (i identityFileInfo) Sys() any           { return struct{ Dev, Ino uint64 }{i.id.dev, i.id.ino} }

var _ FS = (*identityChangingFS)(nil)

type noIdentitySnapshotFS struct {
	data        []byte
	snapshotErr error
	renamed     bool
}

func (f *noIdentitySnapshotFS) MkdirAll(string, os.FileMode) error { return nil }

func (f *noIdentitySnapshotFS) WriteFile(string, []byte, os.FileMode) error { return nil }

func (f *noIdentitySnapshotFS) ReadFile(string) ([]byte, error) { return f.data, nil }

func (f *noIdentitySnapshotFS) Stat(string) (os.FileInfo, error) {
	return identityFileInfo{mode: 0o755, id: fileIdentity{dev: 1, ino: 1}}, nil
}

func (f *noIdentitySnapshotFS) Lstat(string) (os.FileInfo, error) {
	return identityFileInfo{mode: 0o755, id: fileIdentity{dev: 1, ino: 1}}, nil
}

func (f *noIdentitySnapshotFS) ReadDir(string) ([]os.DirEntry, error) { return nil, nil }

func (f *noIdentitySnapshotFS) Rename(string, string) error {
	f.renamed = true
	return nil
}

func (f *noIdentitySnapshotFS) Remove(string) error { return nil }

func (f *noIdentitySnapshotFS) Chmod(string, os.FileMode) error { return nil }

func (f *noIdentitySnapshotFS) readRegularFileSnapshot(string) (regularFileSnapshot, error) {
	if f.snapshotErr != nil {
		return regularFileSnapshot{}, f.snapshotErr
	}
	return regularFileSnapshot{data: f.data}, nil
}

var _ FS = (*noIdentitySnapshotFS)(nil)
