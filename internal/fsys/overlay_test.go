package fsys_test

import (
	"bytes"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"github.com/gastownhall/gascity/internal/fsys"
)

func writeBaseFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestOverlayReadsThroughAndKeepsWritesInMemory(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(dir, "base.toml")
	target := filepath.Join(dir, "city.toml")
	writeBaseFile(t, base, "from disk\n")
	writeBaseFile(t, target, "old\n")

	ov := fsys.NewOverlay(fsys.OSFS{})
	got, err := ov.ReadFile(base)
	if err != nil || string(got) != "from disk\n" {
		t.Fatalf("ReadFile(base) = %q, %v", got, err)
	}
	if err := fsys.WriteFileAtomic(ov, target, []byte("new\n"), 0o644); err != nil {
		t.Fatalf("WriteFileAtomic: %v", err)
	}
	got, err = ov.ReadFile(target)
	if err != nil || string(got) != "new\n" {
		t.Fatalf("overlay ReadFile(target) = %q, %v; want the written bytes", got, err)
	}
	onDisk, err := os.ReadFile(target)
	if err != nil || string(onDisk) != "old\n" {
		t.Fatalf("disk target = %q, %v; the overlay must not write through", onDisk, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("disk holds %d entries, want only the two base files (no temp file)", len(entries))
	}

	pending := ov.Pending()
	resolvedTarget, err := filepath.EvalSymlinks(target)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].Path != resolvedTarget || !bytes.Equal(pending[0].Data, []byte("new\n")) {
		t.Fatalf("Pending() = %+v, want one entry for %s", pending, resolvedTarget)
	}
	if pending[0].Mode.Perm() != 0o644 {
		t.Fatalf("Pending()[0].Mode = %v, want 0644", pending[0].Mode)
	}
}

func TestOverlayStatAndReadDirSeeWrittenFiles(t *testing.T) {
	dir := t.TempDir()
	writeBaseFile(t, filepath.Join(dir, "a.toml"), "a")
	ov := fsys.NewOverlay(fsys.OSFS{})
	if err := ov.MkdirAll(filepath.Join(dir, ".gc"), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := ov.WriteFile(filepath.Join(dir, ".gc", "site.toml"), []byte("site"), 0o644); err != nil {
		t.Fatalf("WriteFile in a new directory: %v", err)
	}
	if err := ov.WriteFile(filepath.Join(dir, "b.toml"), []byte("bb"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	info, err := ov.Stat(filepath.Join(dir, "b.toml"))
	if err != nil || info.Size() != 2 || info.IsDir() {
		t.Fatalf("Stat(b.toml) = %v, %v", info, err)
	}
	if info, err := ov.Lstat(filepath.Join(dir, ".gc")); err != nil || !info.IsDir() {
		t.Fatalf("Lstat(.gc) = %v, %v; want a directory", info, err)
	}
	entries, err := ov.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if !sort.StringsAreSorted(names) {
		t.Fatalf("ReadDir names not sorted: %v", names)
	}
	want := []string{".gc", "a.toml", "b.toml"}
	if len(names) != len(want) {
		t.Fatalf("ReadDir = %v, want %v", names, want)
	}
	for i := range want {
		if names[i] != want[i] {
			t.Fatalf("ReadDir = %v, want %v", names, want)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, ".gc")); !os.IsNotExist(err) {
		t.Fatalf("MkdirAll reached the disk: %v", err)
	}
}

func TestOverlayWriteNeedsAParentDirectory(t *testing.T) {
	ov := fsys.NewOverlay(fsys.OSFS{})
	err := ov.WriteFile(filepath.Join(t.TempDir(), "missing", "x.toml"), []byte("x"), 0o644)
	if err == nil {
		t.Fatal("WriteFile under a missing directory succeeded")
	}
}

func TestOverlayNeverRemovesOrRenamesBaseFiles(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "keep.toml")
	writeBaseFile(t, path, "keep")
	ov := fsys.NewOverlay(fsys.OSFS{})
	if err := ov.Remove(path); err == nil {
		t.Fatal("Remove of a base file succeeded")
	}
	if err := ov.Rename(path, filepath.Join(dir, "moved.toml")); err == nil {
		t.Fatal("Rename of a base file succeeded")
	}
	if err := ov.Chmod(path, 0o600); err == nil {
		t.Fatal("Chmod of a base file succeeded")
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "keep" {
		t.Fatalf("base file = %q, %v; want it untouched", data, err)
	}
	if len(ov.Pending()) != 0 {
		t.Fatalf("Pending() = %+v, want none", ov.Pending())
	}
}

// A path absent from both layers answers as the OS would, so a caller that
// forgives "not there" (the site binding writer removing an empty file) does
// so through the overlay too. A base file is there: refusing to change it is
// never a not-exist answer.
func TestOverlayAnswersNotExistForAPathAbsentFromBothLayers(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing.toml")
	kept := filepath.Join(dir, "keep.toml")
	writeBaseFile(t, kept, "keep")
	ov := fsys.NewOverlay(fsys.OSFS{})
	for name, call := range map[string]func(string) error{
		"Remove": ov.Remove,
		"Chmod":  func(p string) error { return ov.Chmod(p, 0o600) },
		"Rename": func(p string) error { return ov.Rename(p, filepath.Join(dir, "moved.toml")) },
	} {
		if err := call(missing); !os.IsNotExist(err) {
			t.Errorf("%s(absent) = %v, want an error os.IsNotExist accepts", name, err)
		}
		if err := call(kept); err == nil || os.IsNotExist(err) {
			t.Errorf("%s(base file) = %v, want a refusal that is not not-exist", name, err)
		}
	}
}

// Removing a directory the overlay made refuses while it holds a child
// directory, as it does while it holds a child file.
func TestOverlayRemoveRefusesADirectoryWithAChildDirectory(t *testing.T) {
	dir := t.TempDir()
	parent := filepath.Join(dir, "made")
	child := filepath.Join(parent, "child")
	ov := fsys.NewOverlay(fsys.OSFS{})
	if err := ov.MkdirAll(child, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := ov.Remove(parent); err == nil {
		t.Fatal("Remove of a directory holding a child directory succeeded")
	}
	if info, err := ov.Stat(child); err != nil || !info.IsDir() {
		t.Fatalf("Stat(child) = %v, %v; want the child directory kept", info, err)
	}
}

// A directory the overlay made exists: changing it otherwise than by Remove
// is refused, never answered as not-exist.
func TestOverlayRefusesToChangeADirectoryItHolds(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "made")
	ov := fsys.NewOverlay(fsys.OSFS{})
	if err := ov.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := ov.Chmod(dir, 0o700); err == nil || os.IsNotExist(err) {
		t.Errorf("Chmod(held directory) = %v, want a refusal that is not not-exist", err)
	}
	if err := ov.Rename(dir, dir+"-moved"); err == nil || os.IsNotExist(err) {
		t.Errorf("Rename(held directory) = %v, want a refusal that is not not-exist", err)
	}
}

func TestOverlayRemoveDropsAPendingWrite(t *testing.T) {
	dir := t.TempDir()
	ov := fsys.NewOverlay(fsys.OSFS{})
	path := filepath.Join(dir, "tmp.toml")
	if err := ov.WriteFile(path, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ov.Remove(path); err != nil {
		t.Fatalf("Remove(pending) = %v", err)
	}
	if _, err := ov.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("Stat after Remove = %v, want not-exist", err)
	}
	if len(ov.Pending()) != 0 {
		t.Fatalf("Pending() = %+v, want none", ov.Pending())
	}
}

func TestOverlayResolvesSymlinksFromBase(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "repo", "pack.toml")
	writeBaseFile(t, target, "[pack]\n")
	link := filepath.Join(dir, "pack.toml")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	ov := fsys.NewOverlay(fsys.OSFS{})
	got, err := fsys.ResolveSymlinks(ov, link)
	if err != nil {
		t.Fatalf("ResolveSymlinks: %v", err)
	}
	want, err := filepath.EvalSymlinks(target)
	if err != nil {
		t.Fatal(err)
	}
	gotResolved, err := filepath.EvalSymlinks(got)
	if err != nil {
		t.Fatal(err)
	}
	if gotResolved != want {
		t.Fatalf("ResolveSymlinks = %q, want %q", got, target)
	}
}

// A writer that resolves symlinks first (pack.toml may be a link, and a city
// path may cross one, as macOS /var does) and a reader that does not must see
// the same file.
func TestOverlayKeysPathsByTheirResolvedForm(t *testing.T) {
	dir := t.TempDir()
	realDir := filepath.Join(dir, "real")
	writeBaseFile(t, filepath.Join(realDir, "city.toml"), "old city\n")
	writeBaseFile(t, filepath.Join(dir, "repo", "pack.toml"), "old pack\n")
	linkDir := filepath.Join(dir, "linked")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.Symlink(filepath.Join(dir, "repo", "pack.toml"), filepath.Join(realDir, "pack.toml")); err != nil {
		t.Fatal(err)
	}

	ov := fsys.NewOverlay(fsys.OSFS{})
	if err := fsys.WriteFileAtomic(ov, filepath.Join(realDir, "city.toml"), []byte("new city\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	target, err := fsys.ResolveSymlinks(ov, filepath.Join(linkDir, "pack.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if err := fsys.WriteFileAtomic(ov, target, []byte("new pack\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{
		filepath.Join(linkDir, "city.toml"):     "new city\n",
		filepath.Join(realDir, "city.toml"):     "new city\n",
		filepath.Join(linkDir, "pack.toml"):     "new pack\n",
		filepath.Join(realDir, "pack.toml"):     "new pack\n",
		filepath.Join(dir, "repo", "pack.toml"): "new pack\n",
	} {
		got, err := ov.ReadFile(path)
		if err != nil || string(got) != want {
			t.Errorf("ReadFile(%s) = %q, %v; want %q", path, got, err, want)
		}
	}
	if n := len(ov.Pending()); n != 2 {
		t.Fatalf("Pending() holds %d files, want 2: %+v", n, ov.Pending())
	}
}

func TestIsOSBacked(t *testing.T) {
	osfs := fsys.OSFS{}
	tests := []struct {
		name string
		fs   fsys.FS
		want bool
	}{
		{"OSFS", fsys.OSFS{}, true},
		{"*OSFS", &osfs, true},
		{"overlay over OSFS", fsys.NewOverlay(fsys.OSFS{}), true},
		{"overlay over overlay over OSFS", fsys.NewOverlay(fsys.NewOverlay(fsys.OSFS{})), true},
		{"Fake", fsys.NewFake(), false},
		{"overlay over Fake", fsys.NewOverlay(fsys.NewFake()), false},
	}
	for _, tc := range tests {
		if got := fsys.IsOSBacked(tc.fs); got != tc.want {
			t.Errorf("IsOSBacked(%s) = %v, want %v", tc.name, got, tc.want)
		}
	}
}
