package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/gastownhall/gascity/internal/cacheexec"
	"github.com/gastownhall/gascity/internal/fsys"
)

// stagedLockCity is a city whose packs.lock names a cached remote pack, with
// the lock held only in a staged view (an fsys.Overlay) and not on disk.
func stagedLockCity(t *testing.T) (cityDir, cacheDir string, staged *fsys.Overlay, lock []byte) {
	t.Helper()
	const ref = "https://github.com/example/staged.git"
	cityDir, cacheDir = setupLockedPackRefTest(t, ref)
	writeTestFile(t, cacheDir, "pack.toml", "[pack]\nname = \"staged\"\nschema = 2\n")
	writeTestFile(t, cityDir, "city.toml", "[workspace]\nname = \"staged-city\"\n")
	writeTestFile(t, cityDir, "pack.toml", "[pack]\nname = \"staged-city\"\nschema = 2\n\n[imports.staged]\nsource = \""+ref+"\"\nversion = \"sha:"+lockedPackRefCommit+"\"\n")
	lockPath := filepath.Join(cityDir, "packs.lock")
	lock, err := os.ReadFile(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(lockPath); err != nil {
		t.Fatal(err)
	}
	staged = fsys.NewOverlay(fsys.OSFS{})
	if err := staged.WriteFile(lockPath, lock, 0o644); err != nil {
		t.Fatal(err)
	}
	return cityDir, cacheDir, staged, lock
}

// A check of a lock that is not on disk (the add's pre-write cache check)
// registers no checkout for execution; the same check of the lock on disk
// does, as before.
func TestStagedCacheCheckRegistersNoCheckout(t *testing.T) {
	cityDir, cacheDir, staged, lock := stagedLockCity(t)
	if err := ValidatePresentRemoteCachesFS(staged, cityDir); err != nil {
		t.Fatalf("staged cache check: %v", err)
	}
	if cacheexec.HasOwner(cacheDir) {
		t.Fatal("a cache check through a staged view registered the checkout for execution")
	}

	writeTestFile(t, cityDir, "packs.lock", string(lock))
	if err := ValidatePresentRemoteCaches(cityDir); err != nil {
		t.Fatalf("cache check of the lock on disk: %v", err)
	}
	if !cacheexec.HasOwner(cacheDir) {
		t.Fatal("the cache check of the lock on disk no longer registers the checkout")
	}
}

// A load through a staged view composes a city that is not on disk: it
// registers none of the checkouts it resolves. The same load from disk does,
// as before.
func TestStagedLoadRegistersNoCheckout(t *testing.T) {
	cityDir, cacheDir, staged, lock := stagedLockCity(t)
	cfg, _, err := LoadWithIncludes(staged, filepath.Join(cityDir, "city.toml"))
	if err != nil {
		t.Fatalf("staged load: %v", err)
	}
	if dirs := cfg.AllPackDirs(); !containsPath(dirs, cacheDir) {
		t.Fatalf("fixture: the staged load did not compose the cached pack; pack dirs = %v", dirs)
	}
	if cacheexec.HasOwner(cacheDir) {
		t.Fatal("a load through a staged view registered the checkout for execution")
	}

	writeTestFile(t, cityDir, "packs.lock", string(lock))
	if _, _, err := LoadWithIncludes(fsys.OSFS{}, filepath.Join(cityDir, "city.toml")); err != nil {
		t.Fatalf("load from disk: %v", err)
	}
	if !cacheexec.HasOwner(cacheDir) {
		t.Fatal("the load from disk no longer registers the checkout")
	}
}

// A load through a staged view leaves the city's active cache scope as the
// running city published it, even for a checkout an earlier load registered.
// The same load from disk publishes it, as before.
func TestStagedLoadPublishesNoScope(t *testing.T) {
	cityDir, cacheDir, _, lock := stagedLockCity(t)
	writeTestFile(t, cityDir, "packs.lock", string(lock))
	if _, _, err := LoadWithIncludes(fsys.OSFS{}, filepath.Join(cityDir, "city.toml")); err != nil {
		t.Fatalf("load from disk: %v", err)
	}
	if activeScopeAccepts(t, cityDir, cacheDir) {
		t.Fatal("fixture: the load from disk did not publish the checkout in the city's scope")
	}

	cacheexec.PublishScope(cityDir, nil)
	if _, _, err := LoadWithIncludes(fsys.NewOverlay(fsys.OSFS{}), filepath.Join(cityDir, "city.toml")); err != nil {
		t.Fatalf("staged load: %v", err)
	}
	if !activeScopeAccepts(t, cityDir, cacheDir) {
		t.Fatal("a load through a staged view published the city's active scope")
	}
}

func containsPath(dirs []string, want string) bool {
	for _, dir := range dirs {
		if filepath.Clean(dir) == filepath.Clean(want) {
			return true
		}
	}
	return false
}

// activeScopeAccepts reports whether a guarded run of the city passes once
// the cached checkout is gone: true when the city's active scope does not
// hold it. The checkout is put back afterwards.
func activeScopeAccepts(t *testing.T, cityDir, cacheDir string) bool {
	t.Helper()
	aside := cacheDir + ".aside"
	if err := os.Rename(cacheDir, aside); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := os.Rename(aside, cacheDir); err != nil {
			t.Fatal(err)
		}
	}()
	ctx := cacheexec.WithCity(t.Context(), cityDir)
	return cacheexec.ValidateConfiguredShellCommand(ctx, "true", cityDir, []string{}) == nil
}
