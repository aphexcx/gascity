package importsvc

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/packman"
)

const (
	toolsSource = "https://github.com/example/tools.git"
	toolsCommit = "abc123"
)

// soft returns a warning of a non-fatal kind (the idle-sleep kind), so strict
// mode lets it through and only the counted comparison decides.
func soft(tag string) string {
	return tag + ": idle_timeout and sleep_after_idle are both set; idle_timeout takes precedence"
}

// gateCity is a city on disk for the load-first tests; snapshot and
// unchanged compare the files an add may write, byte for byte.
type gateCity struct {
	t   *testing.T
	dir string
}

var gateFiles = []string{"city.toml", "pack.toml", "packs.lock", filepath.Join(".gc", "site.toml")}

func newGateCity(t *testing.T) *gateCity {
	t.Helper()
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "city.toml"), "[workspace]\nname = \"demo\"\n")
	writeFile(t, filepath.Join(dir, "pack.toml"), "[pack]\nname = \"demo\"\nschema = 1\n")
	return &gateCity{t: t, dir: dir}
}

func (c *gateCity) snapshot() map[string][]byte {
	c.t.Helper()
	out := map[string][]byte{}
	for _, rel := range gateFiles {
		data, err := os.ReadFile(filepath.Join(c.dir, rel))
		if err != nil && !os.IsNotExist(err) {
			c.t.Fatal(err)
		}
		out[rel] = data
	}
	return out
}

func (c *gateCity) unchanged(before map[string][]byte) {
	c.t.Helper()
	after := c.snapshot()
	for _, rel := range gateFiles {
		if !bytes.Equal(before[rel], after[rel]) || (before[rel] == nil) != (after[rel] == nil) {
			c.t.Errorf("%s changed:\nbefore=%q\nafter=%q", rel, before[rel], after[rel])
		}
	}
}

// declaredImports reads the root pack's [imports] table as fs holds it.
func declaredImports(t *testing.T, fs fsys.FS, cityPath string) map[string]config.Import {
	t.Helper()
	cfg, err := config.Load(fs, filepath.Join(cityPath, "pack.toml"))
	if err != nil {
		t.Fatalf("Load(pack.toml): %v", err)
	}
	return cfg.Imports
}

// lockSources reads packs.lock as fs holds it.
func lockSources(t *testing.T, fs fsys.FS, cityPath string) map[string]packman.LockedPack {
	t.Helper()
	lock, err := packman.ReadLockfile(fs, cityPath)
	if err != nil {
		t.Fatalf("ReadLockfile: %v", err)
	}
	return lock.Packs
}

// gateDeps returns stubbed network seams plus a LoadCity stub whose warnings
// come from warn(imports declared, lock entries) as the composed file system
// holds them, so a test can tell the city as it is, as it would be, and the
// in-between state apart.
func gateDeps(t *testing.T, warn func(imports map[string]config.Import, lock map[string]packman.LockedPack) []string) Deps {
	t.Helper()
	deps := stubDeps(t)
	deps.LoadCity = func(fs fsys.FS, cityPath string) (*config.City, []string, error) {
		cfg := &config.City{}
		cfg.Workspace.Name = "demo"
		return cfg, warn(declaredImports(t, fs, cityPath), lockSources(t, fs, cityPath)), nil
	}
	return deps
}

func TestAddImportRefusesOneMoreCopyOfAnExistingWarning(t *testing.T) {
	city := newGateCity(t)
	deps := gateDeps(t, func(imports map[string]config.Import, _ map[string]packman.LockedPack) []string {
		if _, ok := imports["tools"]; ok {
			return []string{soft("W"), soft("W")}
		}
		return []string{soft("W")}
	})
	deps.NoNewWarnings = true
	before := city.snapshot()
	_, err := AddImportWith(fsys.OSFS{}, city.dir, toolsSource, "", "", deps)
	if !errors.Is(err, ErrDoesNotLoad) {
		t.Fatalf("err = %v, want ErrDoesNotLoad", err)
	}
	city.unchanged(before)
}

func TestAddImportSameWarningsInAnotherOrderAreNotNew(t *testing.T) {
	city := newGateCity(t)
	deps := gateDeps(t, func(imports map[string]config.Import, _ map[string]packman.LockedPack) []string {
		if _, ok := imports["tools"]; ok {
			return []string{soft("W2"), soft("W1")}
		}
		return []string{soft("W1"), soft("W2")}
	})
	deps.NoNewWarnings = true
	res, err := AddImportWith(fsys.OSFS{}, city.dir, toolsSource, "", "", deps)
	if err != nil {
		t.Fatalf("AddImportWith: %v", err)
	}
	if res.AlreadyInstalled {
		t.Fatal("AlreadyInstalled = true for a new import")
	}
	if _, ok := declaredImports(t, fsys.OSFS{}, city.dir)["tools"]; !ok {
		t.Fatal("tools not written")
	}
}

func TestAddImportCityWarningWithCleanPackInstalls(t *testing.T) {
	city := newGateCity(t)
	deps := gateDeps(t, func(map[string]config.Import, map[string]packman.LockedPack) []string {
		return []string{soft("W")}
	})
	deps.NoNewWarnings = true
	if _, err := AddImportWith(fsys.OSFS{}, city.dir, toolsSource, "", "", deps); err != nil {
		t.Fatalf("AddImportWith: %v", err)
	}
}

func TestAddImportNewWarningWithoutFlagInstalls(t *testing.T) {
	city := newGateCity(t)
	deps := gateDeps(t, func(imports map[string]config.Import, _ map[string]packman.LockedPack) []string {
		if _, ok := imports["tools"]; ok {
			return []string{soft("W"), soft("NEW")}
		}
		return []string{soft("W")}
	})
	if _, err := AddImportWith(fsys.OSFS{}, city.dir, toolsSource, "", "", deps); err != nil {
		t.Fatalf("AddImportWith: %v", err)
	}
}

func TestAddImportRefusesAWorkspaceNameChange(t *testing.T) {
	city := newGateCity(t)
	deps := stubDeps(t)
	deps.LoadCity = func(fs fsys.FS, cityPath string) (*config.City, []string, error) {
		cfg := &config.City{}
		cfg.Workspace.Name = "demo"
		if _, ok := declaredImports(t, fs, cityPath)["tools"]; ok {
			cfg.Workspace.Name = "renamed"
		}
		return cfg, nil, nil
	}
	before := city.snapshot()
	_, err := AddImportWith(fsys.OSFS{}, city.dir, toolsSource, "", "", deps)
	if !errors.Is(err, ErrDoesNotLoad) || !strings.Contains(err.Error(), "workspace.name changed") {
		t.Fatalf("err = %v, want ErrDoesNotLoad naming the workspace.name change", err)
	}
	city.unchanged(before)
}

func TestAddImportPassesPackRuntimesToTheCheck(t *testing.T) {
	city := newGateCity(t)
	deps := gateDeps(t, func(map[string]config.Import, map[string]packman.LockedPack) []string { return nil })
	deps.PackRuntimes = func(*config.City) error { return errors.New("runtime \"tmux\" collides with a builtin") }
	before := city.snapshot()
	_, err := AddImportWith(fsys.OSFS{}, city.dir, toolsSource, "", "", deps)
	if !errors.Is(err, ErrDoesNotLoad) {
		t.Fatalf("err = %v, want ErrDoesNotLoad", err)
	}
	city.unchanged(before)
}

func TestAddImportDefaultLoaderLoadsTheCity(t *testing.T) {
	t.Setenv("GC_HOME", t.TempDir())
	city := newGateCity(t)
	pack := filepath.Join(t.TempDir(), "bad")
	writeFileMkdir(t, filepath.Join(pack, "pack.toml"), "[pack]\nname = \"bad\"\nschema = 2\n\n[[service]]\nname = \"svc\"\nkind = \"bogus\"\n")
	before := city.snapshot()
	_, err := AddImportWith(fsys.OSFS{}, city.dir, pack, "", "", Deps{})
	if !errors.Is(err, ErrDoesNotLoad) {
		t.Fatalf("err = %v, want ErrDoesNotLoad from the default loader", err)
	}
	city.unchanged(before)
}

func TestAddImportRefusesAnInBetweenStateThatLoadsDifferently(t *testing.T) {
	city := newGateCity(t)
	deps := gateDeps(t, func(imports map[string]config.Import, lock map[string]packman.LockedPack) []string {
		_, declared := imports["tools"]
		_, locked := lock[toolsSource]
		if locked && !declared {
			return []string{soft("IN-BETWEEN")}
		}
		return nil
	})
	before := city.snapshot()
	_, err := AddImportWith(fsys.OSFS{}, city.dir, toolsSource, "", "", deps)
	if !errors.Is(err, ErrChangesOtherPacks) {
		t.Fatalf("err = %v, want ErrChangesOtherPacks", err)
	}
	city.unchanged(before)
}

func TestAddImportRefusesALockRebuildThatTouchesAnotherEntry(t *testing.T) {
	tests := []struct {
		name     string
		existing map[string]packman.LockedPack
		rebuilt  map[string]packman.LockedPack
	}{
		{
			name:     "drop",
			existing: map[string]packman.LockedPack{"https://example.com/old.git": {Version: "1.0.0", Commit: "old1"}},
			rebuilt:  map[string]packman.LockedPack{toolsSource: {Version: "1.4.2", Commit: toolsCommit}},
		},
		{
			name:     "re-pin",
			existing: map[string]packman.LockedPack{"https://example.com/old.git": {Version: "1.0.0", Commit: "old1"}},
			rebuilt: map[string]packman.LockedPack{
				toolsSource:                   {Version: "1.4.2", Commit: toolsCommit},
				"https://example.com/old.git": {Version: "2.0.0", Commit: "old2"},
			},
		},
		{
			name:     "add another",
			existing: map[string]packman.LockedPack{},
			rebuilt: map[string]packman.LockedPack{
				toolsSource:                     {Version: "1.4.2", Commit: toolsCommit},
				"https://example.com/stray.git": {Version: "1.0.0", Commit: "stray"},
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			city := newGateCity(t)
			if err := packman.WriteLockfile(fsys.OSFS{}, city.dir, &packman.Lockfile{Schema: packman.LockfileSchema, Packs: tc.existing}); err != nil {
				t.Fatal(err)
			}
			deps := gateDeps(t, func(map[string]config.Import, map[string]packman.LockedPack) []string { return nil })
			deps.SyncLock = func(string, map[string]config.Import, packman.InstallMode) (*packman.Lockfile, error) {
				return &packman.Lockfile{Schema: packman.LockfileSchema, Packs: tc.rebuilt}, nil
			}
			// The new import's own closure is the lock entry for its source.
			deps.ImportClosure = func(string, config.Import, *packman.Lockfile) (map[string]struct{}, error) {
				return map[string]struct{}{toolsSource: {}}, nil
			}
			before := city.snapshot()
			_, err := AddImportWith(fsys.OSFS{}, city.dir, toolsSource, "", "", deps)
			if !errors.Is(err, ErrChangesOtherPacks) {
				t.Fatalf("err = %v, want ErrChangesOtherPacks", err)
			}
			city.unchanged(before)
		})
	}
}

func TestAddImportFailingCacheCheckWritesNothing(t *testing.T) {
	city := newGateCity(t)
	deps := gateDeps(t, func(map[string]config.Import, map[string]packman.LockedPack) []string { return nil })
	var checked []byte
	deps.ValidateCaches = func(fs fsys.FS, cityPath string) error {
		data, err := fs.ReadFile(filepath.Join(cityPath, "packs.lock"))
		if err != nil {
			return err
		}
		checked = data
		return errors.New("cached import has local worktree changes")
	}
	before := city.snapshot()
	_, err := AddImportWith(fsys.OSFS{}, city.dir, toolsSource, "", "", deps)
	if err == nil {
		t.Fatal("AddImportWith succeeded over a failing cache check")
	}
	if !strings.Contains(string(checked), toolsSource) {
		t.Fatalf("the cache check read %q, want the would-be packs.lock", checked)
	}
	city.unchanged(before)
}

func TestAddImportAlreadyInstalledAndNameTaken(t *testing.T) {
	city := newGateCity(t)
	writeFile(t, filepath.Join(city.dir, "pack.toml"), "[pack]\nname = \"demo\"\nschema = 1\n\n[imports.tools]\nsource = \""+toolsSource+"\"\nversion = \"sha:"+toolsCommit+"\"\n")
	if err := packman.WriteLockfile(fsys.OSFS{}, city.dir, &packman.Lockfile{Schema: packman.LockfileSchema, Packs: map[string]packman.LockedPack{
		toolsSource: {Version: "sha:" + toolsCommit, Commit: toolsCommit},
	}}); err != nil {
		t.Fatal(err)
	}
	deps := gateDeps(t, func(map[string]config.Import, map[string]packman.LockedPack) []string { return nil })
	deps.ResolveVersion = func(_, _, constraint string) (packman.ResolvedVersion, error) {
		return packman.ResolvedVersion{Version: constraint, Commit: strings.TrimPrefix(constraint, "sha:")}, nil
	}
	deps.SyncLock = func(string, map[string]config.Import, packman.InstallMode) (*packman.Lockfile, error) {
		t.Fatal("SyncLock ran for a name that is already bound")
		return nil, nil
	}
	before := city.snapshot()

	res, err := AddImportWith(fsys.OSFS{}, city.dir, toolsSource, "", "sha:"+toolsCommit, deps)
	if err != nil || res == nil || !res.AlreadyInstalled || res.Name != "tools" {
		t.Fatalf("same source and commit: res=%+v err=%v, want AlreadyInstalled", res, err)
	}
	city.unchanged(before)

	_, err = AddImportWith(fsys.OSFS{}, city.dir, toolsSource, "", "sha:def456", deps)
	if !errors.Is(err, ErrImportExists) {
		t.Fatalf("same source, another commit: err = %v, want ErrImportExists", err)
	}
	_, err = AddImportWith(fsys.OSFS{}, city.dir, "https://github.com/example/other.git", "tools", "sha:"+toolsCommit, deps)
	if !errors.Is(err, ErrImportExists) {
		t.Fatalf("another source: err = %v, want ErrImportExists", err)
	}
	city.unchanged(before)
}

// blockingLoad returns a LoadCity stub that, on its first call, signals entered
// and waits for release: the add holding the city lock is parked mid-check.
func blockingLoad(entered, release chan struct{}) func(fsys.FS, string) (*config.City, []string, error) {
	first := make(chan struct{}, 1)
	first <- struct{}{}
	return func(fsys.FS, string) (*config.City, []string, error) {
		select {
		case <-first:
			close(entered)
			<-release
		default:
		}
		cfg := &config.City{}
		cfg.Workspace.Name = "demo"
		return cfg, nil, nil
	}
}

func TestAddAndRemoveEndBusyWhileAnotherAddHoldsTheCity(t *testing.T) {
	city := newGateCity(t)
	entered, release := make(chan struct{}), make(chan struct{})
	holder := stubDeps(t)
	holder.LoadCity = blockingLoad(entered, release)
	done := make(chan error, 1)
	go func() {
		_, err := AddImportWith(fsys.OSFS{}, city.dir, toolsSource, "", "", holder)
		done <- err
	}()
	<-entered

	waiter := gateDeps(t, func(map[string]config.Import, map[string]packman.LockedPack) []string { return nil })
	waiter.LockWait = 50 * time.Millisecond
	start := time.Now()
	_, err := AddImportWith(fsys.OSFS{}, city.dir, "https://github.com/example/other.git", "other", "", waiter)
	if !errors.Is(err, ErrBusy) {
		t.Fatalf("second add err = %v, want ErrBusy", err)
	}
	if time.Since(start) < 50*time.Millisecond {
		t.Fatalf("second add ended busy after %v, before its wait ran out", time.Since(start))
	}
	_, err = RemoveImportWith(fsys.OSFS{}, city.dir, "tools", waiter)
	if !errors.Is(err, ErrBusy) {
		t.Fatalf("remove err = %v, want ErrBusy", err)
	}

	close(release)
	if err := <-done; err != nil {
		t.Fatalf("holding add: %v", err)
	}
}

func writeFileMkdir(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, path, content)
}

// recordingFS passes every call to the OS file system and records the base
// name of each atomic write's target, in order.
type recordingFS struct {
	fsys.OSFS
	renamed *[]string
}

func (r recordingFS) Rename(oldpath, newpath string) error {
	*r.renamed = append(*r.renamed, filepath.Base(newpath))
	return os.Rename(oldpath, newpath)
}

// Class test for path aliasing between the staged overlay (which holds paths
// with symlinks resolved) and the add's own readers and writers: a city
// reached through a symlink must still write packs.lock before its import
// table, and its after-load must see the staged table.
func TestAddImportThroughASymlinkedCityPathKeepsTheWriteOrder(t *testing.T) {
	actual := newGateCity(t)
	link := filepath.Join(t.TempDir(), "city-link")
	if err := os.Symlink(actual.dir, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	deps := stubDeps(t)
	sawStaged := false
	deps.LoadCity = func(fs fsys.FS, cityPath string) (*config.City, []string, error) {
		if _, ok := declaredImports(t, fs, cityPath)["tools"]; ok {
			sawStaged = true
		}
		cfg := &config.City{}
		cfg.Workspace.Name = "demo"
		return cfg, nil, nil
	}
	var renamed []string
	if _, err := AddImportWith(recordingFS{renamed: &renamed}, link, toolsSource, "", "", deps); err != nil {
		t.Fatalf("AddImportWith: %v", err)
	}
	if !sawStaged {
		t.Fatal("the after-load did not see the staged pack.toml through the city's link path")
	}
	lockAt, packAt := -1, -1
	for i, name := range renamed {
		switch name {
		case "packs.lock":
			lockAt = i
		case "pack.toml":
			packAt = i
		}
	}
	if lockAt < 0 || packAt < 0 || lockAt > packAt {
		t.Fatalf("write order = %v, want packs.lock before pack.toml", renamed)
	}
}

// The city lock leaves nothing behind: a standalone pack root gains no .gc/
// directory (which gc would then take for a legacy city).
func TestAddImportInAPackRootCreatesNoRuntimeDirectory(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("the windows lock is a file under .gc/")
	}
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "pack.toml"), "[pack]\nname = \"standalone\"\nschema = 1\n")
	if _, err := AddImportWith(fsys.OSFS{}, dir, toolsSource, "", "", stubDeps(t)); err != nil {
		t.Fatalf("AddImportWith: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".gc")); !os.IsNotExist(err) {
		t.Fatalf("the add created %s (stat err = %v)", filepath.Join(dir, ".gc"), err)
	}
}
