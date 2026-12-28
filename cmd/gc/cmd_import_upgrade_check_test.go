package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/packman"
)

// upgradeFixture is a city whose packs.lock holds one pack at v1.0.0, while the
// pack's repository has v1.1.0 to offer.
type upgradeFixture struct {
	*gateFixture
	source         string
	oldRev, newRev string
}

func newUpgradeFixture(t *testing.T) *upgradeFixture {
	t.Helper()
	f := &upgradeFixture{gateFixture: newGateFixture(t)}
	f.source, f.oldRev = f.gitPack("tools", nil)
	f.write(filepath.Join(f.city, "pack.toml"), fmt.Sprintf("[pack]\nname = \"gate\"\nschema = 2\n\n[imports.tools]\nsource = %q\nversion = \"^1.0\"\n", f.source))
	if r := f.importCmd("upgrade"); r.code != 0 {
		t.Fatalf("fixture: the first gc import upgrade: %s", r)
	}
	if got := f.lockedCommit(); got != f.oldRev {
		t.Fatalf("fixture: locked commit = %s, want %s", got, f.oldRev)
	}
	work := filepath.Join(f.root, "git-work", "tools")
	f.write(filepath.Join(work, "NEW.md"), "new\n")
	mustGitImport(t, work, "add", "-A")
	mustGitImport(t, work, "commit", "-m", "second")
	mustGitImport(t, work, "tag", "-a", "v1.1.0", "-m", "release v1.1.0")
	mustGitImport(t, work, "push", "--tags", strings.TrimPrefix(f.source, "file://"), "HEAD")
	f.newRev = gitOutputImport(t, work, "rev-parse", "HEAD")
	return f
}

func (f *upgradeFixture) lockedCommit() string {
	f.t.Helper()
	return f.readLock().Packs[f.source].Commit
}

// cache is the checkout of the pack at commit in gc's pack cache.
func (f *upgradeFixture) cache(commit string) string {
	f.t.Helper()
	cacheRoot, err := config.GlobalRepoCacheRoot()
	if err != nil {
		f.t.Fatal(err)
	}
	return filepath.Join(cacheRoot, config.RepoCacheKey(f.source, commit))
}

// damage makes the check refuse the checkout of the pack at commit.
func (f *upgradeFixture) damage(commit string) {
	f.t.Helper()
	f.write(filepath.Join(f.cache(commit), "pack.toml"), "[pack]\nname = \"changed\"\nschema = 2\n")
}

// upgradeForms are the two forms of the command: every import, or one by name.
var upgradeForms = map[string][]string{
	"all":   {"upgrade"},
	"tools": {"upgrade", "tools"},
}

// The config watcher reads a new packs.lock a moment after the write, so an
// upgrade writes it last: a cache the new lock names and the check refuses
// leaves the old lock in place.
func TestImportUpgradeRefusedCheckLeavesTheLockAsItWas(t *testing.T) {
	for name, args := range upgradeForms {
		t.Run(name, func(t *testing.T) {
			f := newUpgradeFixture(t)
			// The sync repairs what it finds, so the damage comes right after it.
			prevAll, prevOne := syncImports, syncImportsSelective
			t.Cleanup(func() { syncImports, syncImportsSelective = prevAll, prevOne })
			syncImports = func(cityRoot string, imports map[string]config.Import, mode packman.InstallMode) (*packman.Lockfile, error) {
				lock, err := prevAll(cityRoot, imports, mode)
				f.damage(f.newRev)
				return lock, err
			}
			syncImportsSelective = func(cityRoot string, imports map[string]config.Import, sources map[string]struct{}) (*packman.Lockfile, error) {
				lock, err := prevOne(cityRoot, imports, sources)
				f.damage(f.newRev)
				return lock, err
			}

			before := f.snapshot()
			r := f.importCmd(args...)
			f.assertUnchanged(before)
			if r.code == 0 {
				t.Fatalf("the upgrade succeeded over a cache that its check refuses\n%s", r)
			}
			if strings.TrimSpace(r.stdout) != "" {
				t.Errorf("stdout reports a result for a refused upgrade\n%s", r)
			}
			for _, want := range []string{"gc import upgrade: ", "has local worktree changes", "packs.lock was not changed"} {
				if !strings.Contains(r.stderr, want) {
					t.Errorf("stderr lacks %q\n%s", want, r)
				}
			}
		})
	}
}

// Nothing runs between the write of packs.lock and the end of the command: a
// second check there would hold back the soft reload that follows an upgrade.
// The damage lands with the write, so a check after it would fail the command.
func TestImportUpgradeChecksNothingAfterTheLockWrite(t *testing.T) {
	for name, args := range upgradeForms {
		t.Run(name, func(t *testing.T) {
			f := newUpgradeFixture(t)
			prevWrite := writeImportLockfile
			t.Cleanup(func() { writeImportLockfile = prevWrite })
			writeImportLockfile = func(fs fsys.FS, cityRoot string, lock *packman.Lockfile) error {
				err := prevWrite(fs, cityRoot, lock)
				if !fsys.IsStaged(fs) {
					f.damage(f.newRev)
				}
				return err
			}

			r := f.importCmd(args...)
			if r.code != 0 {
				t.Fatalf("a check after the write failed the upgrade\n%s", r)
			}
			if err := config.ValidatePresentRemoteCaches(f.city); err == nil {
				t.Fatal("fixture: the check accepts the damaged checkout")
			}
			if got := f.lockedCommit(); got != f.newRev {
				t.Fatalf("locked commit = %s, want %s", got, f.newRev)
			}
			if !strings.Contains(r.stdout, "Upgraded") {
				t.Fatalf("stdout does not report the upgrade\n%s", r)
			}
		})
	}
}

// An upgrade is also how a damaged cache is mended: the check it makes before
// the write sees the caches as the upgrade leaves them, not as it found them.
func TestImportUpgradeStillRepairsDamagedCaches(t *testing.T) {
	tests := []struct {
		name   string
		damage func(f *upgradeFixture)
	}{
		{"checkout of the old version changed", func(f *upgradeFixture) { f.damage(f.oldRev) }},
		{"checkout of the old version gone", func(f *upgradeFixture) {
			if err := os.RemoveAll(f.cache(f.oldRev)); err != nil {
				f.t.Fatal(err)
			}
		}},
		{"checkout of the new version left half made", func(f *upgradeFixture) {
			f.write(filepath.Join(f.cache(f.newRev), "stray"), "x\n")
		}},
	}
	for _, tc := range tests {
		for form, args := range upgradeForms {
			t.Run(tc.name+"/"+form, func(t *testing.T) {
				f := newUpgradeFixture(t)
				tc.damage(f)
				if r := f.importCmd(args...); r.code != 0 {
					t.Fatalf("the upgrade does not repair: %s", r)
				}
				if got := f.lockedCommit(); got != f.newRev {
					t.Fatalf("locked commit = %s, want %s", got, f.newRev)
				}
				if err := config.ValidatePresentRemoteCaches(f.city); err != nil {
					t.Fatalf("the caches after the upgrade: %v", err)
				}

				// The version stays, its checkout is damaged: the same command mends it.
				f.damage(f.newRev)
				if r := f.importCmd(args...); r.code != 0 {
					t.Fatalf("the upgrade does not repair the version it keeps: %s", r)
				}
				if err := config.ValidatePresentRemoteCaches(f.city); err != nil {
					t.Fatalf("the caches after the second upgrade: %v", err)
				}
			})
		}
	}
}
