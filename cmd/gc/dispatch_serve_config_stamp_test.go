package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/fsys"
)

// The serve config memo keeps a loaded config while every file it came from
// still looks as it did when the load ended. These tests change those files in
// ways a stat of size and modification time cannot see, and delete a file while
// the load reads it. They use no helper newer than the change they guard, so
// the same file runs against the code before it.
//
// A case that starts from writeServeConfigCity runs on the fixture's clock:
// everything the test wrote before a load is older than the memo's timestamp
// slack, so only the change the case makes can send the next drain to load
// again. The slack case writes its own city and runs on the wall clock.

const serveConfigRigAlpha = `
[[rigs]]
name = "alpha"
prefix = "al"
`

// writeServeConfigRigRootCity writes a city whose city.toml names rig alpha's
// root, and returns the city path and that root. The load looks for a pack.toml
// in a rig root city.toml names. Only a city with no schema-2 pack.toml may
// name one, so this city has no pack.toml.
func writeServeConfigRigRootCity(t *testing.T) (cityPath, rigPath string) {
	t.Helper()
	cityPath, _ = writeServeConfigCity(t)
	if err := os.Remove(filepath.Join(cityPath, "pack.toml")); err != nil {
		t.Fatal(err)
	}
	rigPath = filepath.Join(cityPath, "rigs", "alpha")
	if err := os.MkdirAll(rigPath, 0o755); err != nil {
		t.Fatal(err)
	}
	writeServeConfigFile(t, filepath.Join(cityPath, "city.toml"), serveConfigCityToml+serveConfigRigAlpha+"path = \"rigs/alpha\"\n")
	return cityPath, rigPath
}

func serveConfigSiteBinding(rigPath string) string {
	return fmt.Sprintf("[[rig]]\nname = \"alpha\"\npath = %q\n", rigPath)
}

func serveConfigProvider(name string) string {
	return fmt.Sprintf("\n[providers.%s]\nbase = \"builtin:claude\"\n", name)
}

// serveConfigLoadsDuring returns how many full config loads fn ran.
//
// Not for parallel tests: loadCityConfigCalls is process-wide.
func serveConfigLoadsDuring(fn func()) int64 {
	before := loadCityConfigCalls.Load()
	fn()
	return loadCityConfigCalls.Load() - before
}

// loadServeConfigAndKeepIt loads the city's config, then checks that the call
// after it keeps that config. The load is trusted, so whatever sends a later
// drain to load again is the change the test makes after it.
func loadServeConfigAndKeepIt(t *testing.T, cityPath string) *config.City {
	t.Helper()
	cfg := workflowServeCityConfig(cityPath)
	if cfg == nil {
		t.Fatal("no config from a valid city")
	}
	if loads := serveConfigLoadsDuring(func() { workflowServeCityConfig(cityPath) }); loads != 0 {
		t.Fatalf("the call right after the first load loaded %d more times, want 0: that load was not trusted, so this test cannot tell what its change does", loads)
	}
	return cfg
}

// writeServeConfigTwins writes two files of the same size and gives both the
// same modification time, so a stat of size and mtime cannot tell them apart.
func writeServeConfigTwins(t *testing.T, pathA, contentA, pathB, contentB string) {
	t.Helper()
	if len(contentA) != len(contentB) {
		t.Fatalf("twins differ in size: %d and %d bytes", len(contentA), len(contentB))
	}
	writeServeConfigFile(t, pathA, contentA)
	writeServeConfigFile(t, pathB, contentB)
	same := time.Now().Add(-time.Hour).Truncate(time.Second)
	for _, path := range []string{pathA, pathB} {
		if err := os.Chtimes(path, same, same); err != nil {
			t.Fatal(err)
		}
	}
}

// linkServeConfigFile makes link a symlink to target, replacing whatever link
// was. It swaps a new link into place by rename, as a deploy that retargets a
// symlink atomically does.
func linkServeConfigFile(t *testing.T, link, target string) {
	t.Helper()
	tmp := link + ".swap"
	if err := os.Symlink(target, tmp); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, link); err != nil {
		t.Fatal(err)
	}
}

// serveConfigFileGoneMidLoad makes path a FIFO that hands content to the first
// reader that opens it and is deleted before that reader can finish. A load
// that reads path therefore reads content from a file that is gone when the
// load ends.
func serveConfigFileGoneMidLoad(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(path, 0o644); err != nil {
		t.Fatalf("making the FIFO %s: %v", path, err)
	}
	done := make(chan error, 1)
	go func() {
		// Opening a FIFO to write waits for a reader: once it returns, the
		// load has the file open and is about to read it.
		f, err := os.OpenFile(path, os.O_WRONLY, 0)
		if err != nil {
			done <- err
			return
		}
		if err := os.Remove(path); err != nil {
			_ = f.Close()
			done <- err
			return
		}
		_, err = f.WriteString(content)
		if closeErr := f.Close(); err == nil {
			err = closeErr
		}
		done <- err
	}()
	t.Cleanup(func() {
		// A load that never opened the FIFO leaves the writer waiting in its
		// open; opening the read end releases it, and its write then fails.
		if r, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0); err == nil {
			_ = r.Close()
		}
		if err := <-done; err != nil {
			t.Errorf("no load read %s while it existed: %v", path, err)
		}
	})
}

// serveConfigRigAlphaPath returns the path cfg gives rig alpha.
func serveConfigRigAlphaPath(t *testing.T, cfg *config.City) string {
	t.Helper()
	for _, rig := range cfg.Rigs {
		if rig.Name == "alpha" {
			return rig.Path
		}
	}
	t.Fatal("config has no rig alpha")
	return ""
}

// A file the config came from can change in ways its size and modification time
// do not show, and it can change or go away while the load is reading it. Each
// case does one of those after (or during) a load, and the next drain must load
// the config again.
//
// Not parallel: loadCityConfigCalls is process-wide.
func TestServeConfigStampDetectsEveryContentChangeAndMidLoadMutation(t *testing.T) {
	cases := []struct {
		name string
		// prepare writes the city, loads its config, and makes the case's
		// change. It returns the city path and the config the load gave.
		prepare func(t *testing.T) (cityPath string, loaded *config.City)
		// next, when set, checks the config the next drain is handed.
		next func(t *testing.T, loaded, next *config.City)
	}{
		{
			name: "i city.toml symlink retargeted to an equal-size file with the same mtime",
			prepare: func(t *testing.T) (string, *config.City) {
				cityPath, _ := writeServeConfigCity(t)
				a, b := filepath.Join(cityPath, "conf", "city-a.toml"), filepath.Join(cityPath, "conf", "city-b.toml")
				writeServeConfigTwins(t, a, serveConfigCityToml+serveConfigProvider("pa"), b, serveConfigCityToml+serveConfigProvider("pb"))
				cityToml := filepath.Join(cityPath, "city.toml")
				linkServeConfigFile(t, cityToml, a)
				loaded := loadServeConfigAndKeepIt(t, cityPath)
				linkServeConfigFile(t, cityToml, b)
				return cityPath, loaded
			},
			next: wantServeConfigProviderMoved,
		},
		{
			name: "i include fragment symlink retargeted to an equal-size file with the same mtime",
			prepare: func(t *testing.T) (string, *config.City) {
				cityPath, _ := writeServeConfigCity(t)
				writeServeConfigFile(t, filepath.Join(cityPath, "city.toml"), "include = [\"conf/extra.toml\"]\n\n"+serveConfigCityToml)
				a, b := filepath.Join(cityPath, "conf", "extra-a.toml"), filepath.Join(cityPath, "conf", "extra-b.toml")
				writeServeConfigTwins(t, a, serveConfigProvider("pa"), b, serveConfigProvider("pb"))
				fragment := filepath.Join(cityPath, "conf", "extra.toml")
				linkServeConfigFile(t, fragment, a)
				loaded := loadServeConfigAndKeepIt(t, cityPath)
				linkServeConfigFile(t, fragment, b)
				return cityPath, loaded
			},
			next: wantServeConfigProviderMoved,
		},
		{
			name: "i site binding symlink retargeted to an equal-size file with the same mtime",
			prepare: func(t *testing.T) (string, *config.City) {
				cityPath, _ := writeServeConfigCity(t)
				writeServeConfigFile(t, filepath.Join(cityPath, "city.toml"), serveConfigCityToml+serveConfigRigAlpha)
				a, b := filepath.Join(cityPath, "conf", "site-a.toml"), filepath.Join(cityPath, "conf", "site-b.toml")
				writeServeConfigTwins(t,
					a, serveConfigSiteBinding(filepath.Join(cityPath, "rigs", "aa")),
					b, serveConfigSiteBinding(filepath.Join(cityPath, "rigs", "bb")))
				site := config.SiteBindingPath(cityPath)
				if err := os.MkdirAll(filepath.Dir(site), 0o755); err != nil {
					t.Fatal(err)
				}
				linkServeConfigFile(t, site, a)
				loaded := loadServeConfigAndKeepIt(t, cityPath)
				linkServeConfigFile(t, site, b)
				return cityPath, loaded
			},
			next: func(t *testing.T, loaded, next *config.City) {
				if got := filepath.Base(serveConfigRigAlphaPath(t, loaded)); got != "aa" {
					t.Fatalf("the first load bound rig alpha to %q, want .../aa", got)
				}
				if got := filepath.Base(serveConfigRigAlphaPath(t, next)); got != "bb" {
					t.Fatalf("the next drain bound rig alpha to %q, want .../bb from the retargeted site binding", got)
				}
			},
		},
		{
			name: "ii city.toml replaced by rename with an equal-size file under the old mtime",
			prepare: func(t *testing.T) (string, *config.City) {
				cityPath, _ := writeServeConfigCity(t)
				cityToml := filepath.Join(cityPath, "city.toml")
				writeServeConfigFile(t, cityToml, serveConfigCityToml+serveConfigProvider("pa"))
				loaded := loadServeConfigAndKeepIt(t, cityPath)
				old, err := os.Stat(cityToml)
				if err != nil {
					t.Fatal(err)
				}
				// rsync -a: write a temporary file, give it the source's
				// mtime, and rename it over the old one.
				tmp := cityToml + ".tmp"
				writeServeConfigFile(t, tmp, serveConfigCityToml+serveConfigProvider("pb"))
				if err := os.Chtimes(tmp, old.ModTime(), old.ModTime()); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(tmp, cityToml); err != nil {
					t.Fatal(err)
				}
				return cityPath, loaded
			},
			next: wantServeConfigProviderMoved,
		},
		{
			name: "ii city.toml rewritten in place to an equal size with its mtime put back",
			prepare: func(t *testing.T) (string, *config.City) {
				cityPath, _ := writeServeConfigCity(t)
				cityToml := filepath.Join(cityPath, "city.toml")
				writeServeConfigFile(t, cityToml, serveConfigCityToml+serveConfigProvider("pa"))
				loaded := loadServeConfigAndKeepIt(t, cityPath)
				old, err := os.Stat(cityToml)
				if err != nil {
					t.Fatal(err)
				}
				// cp -p onto an existing file: same inode, new bytes, the
				// source's mtime.
				writeServeConfigFile(t, cityToml, serveConfigCityToml+serveConfigProvider("pb"))
				if err := os.Chtimes(cityToml, old.ModTime(), old.ModTime()); err != nil {
					t.Fatal(err)
				}
				return cityPath, loaded
			},
			next: wantServeConfigProviderMoved,
		},
		{
			name: "iii include fragment deleted while the load reads it",
			prepare: func(t *testing.T) (string, *config.City) {
				cityPath, _ := writeServeConfigCity(t)
				writeServeConfigFile(t, filepath.Join(cityPath, "city.toml"), "include = [\"conf/extra.toml\"]\n\n"+serveConfigCityToml)
				serveConfigFileGoneMidLoad(t, filepath.Join(cityPath, "conf", "extra.toml"), serveConfigProvider("pa"))
				loaded := workflowServeCityConfig(cityPath)
				if !hasServeConfigProvider(loaded, "pa") {
					t.Fatal("the load did not read the fragment before it was deleted")
				}
				return cityPath, loaded
			},
		},
		{
			name: "iii site binding deleted while the load reads it",
			prepare: func(t *testing.T) (string, *config.City) {
				cityPath, _ := writeServeConfigCity(t)
				writeServeConfigFile(t, filepath.Join(cityPath, "city.toml"), serveConfigCityToml+serveConfigRigAlpha)
				bound := filepath.Join(cityPath, "rigs", "bound")
				serveConfigFileGoneMidLoad(t, config.SiteBindingPath(cityPath), serveConfigSiteBinding(bound))
				loaded := workflowServeCityConfig(cityPath)
				if got := serveConfigRigAlphaPath(t, loaded); got != bound {
					t.Fatalf("the load bound rig alpha to %q, want %q from the site binding it read", got, bound)
				}
				return cityPath, loaded
			},
			next: func(t *testing.T, _, next *config.City) {
				if got := serveConfigRigAlphaPath(t, next); got != "" {
					t.Fatalf("the next drain still binds rig alpha to %q from a site binding that is gone", got)
				}
			},
		},
		{
			name: "iv city.toml stamped a coarse clock tick before the load began",
			prepare: func(t *testing.T) (string, *config.City) {
				configureIsolatedRuntimeEnv(t)
				cityPath := t.TempDir()
				cityToml := filepath.Join(cityPath, "city.toml")
				writeServeConfigFile(t, cityToml, serveConfigCityToml)
				// A kernel that stamps file times from a coarse clock (Linux's
				// CLOCK_REALTIME_COARSE, or a filesystem that keeps whole
				// seconds) can stamp a write that lands after a load began with
				// a time before it. A file stamped that close to the load may
				// still change unseen.
				stamped := time.Now().Add(-4 * time.Millisecond)
				if err := os.Chtimes(cityToml, stamped, stamped); err != nil {
					t.Fatal(err)
				}
				return cityPath, workflowServeCityConfig(cityPath)
			},
		},
		{
			name: "v a stat error on the site binding is not an absence",
			prepare: func(t *testing.T) (string, *config.City) {
				if os.Geteuid() == 0 {
					t.Skip("root ignores directory permissions")
				}
				cityPath, _ := writeServeConfigCity(t)
				runtimeDir := filepath.Dir(config.SiteBindingPath(cityPath))
				if err := os.MkdirAll(runtimeDir, 0o755); err != nil {
					t.Fatal(err)
				}
				loaded := loadServeConfigAndKeepIt(t, cityPath)
				// The site binding was absent. Now nothing can tell whether it
				// still is.
				if err := os.Chmod(runtimeDir, 0); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(runtimeDir, 0o755) })
				return cityPath, loaded
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cityPath, loaded := tc.prepare(t)
			forgetServeConfigOnCleanup(t, cityPath)
			if loaded == nil {
				t.Fatal("no config from the first load")
			}
			var next *config.City
			if loads := serveConfigLoadsDuring(func() { next = workflowServeCityConfig(cityPath) }); loads != 1 {
				t.Fatalf("the next drain loaded the config %d times, want 1: it kept a config its files no longer match", loads)
			}
			if tc.next != nil {
				tc.next(t, loaded, next)
			}
		})
	}
}

func hasServeConfigProvider(cfg *config.City, name string) bool {
	if cfg == nil {
		return false
	}
	_, ok := cfg.Providers[name]
	return ok
}

func wantServeConfigProviderMoved(t *testing.T, loaded, next *config.City) {
	t.Helper()
	if !hasServeConfigProvider(loaded, "pa") || hasServeConfigProvider(loaded, "pb") {
		t.Fatal("the first load did not read the file the case started from")
	}
	if !hasServeConfigProvider(next, "pb") || hasServeConfigProvider(next, "pa") {
		t.Fatal("the next drain was handed the config from before the change")
	}
}

// The city's own pack.toml is optional. One that appears after the config
// loaded is a change: the next drain loads the config again and sees the
// imports it declares.
func TestServeConfigIsLoadedAgainWhenTheCityPackTomlAppears(t *testing.T) {
	cityPath, importedPack := writeServeConfigCity(t)
	forgetServeConfigOnCleanup(t, cityPath)
	packToml := filepath.Join(cityPath, "pack.toml")
	content, err := os.ReadFile(packToml)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(packToml); err != nil {
		t.Fatal(err)
	}
	importedDir := filepath.Dir(importedPack)
	importsExtra := func(cfg *config.City) bool {
		return slices.ContainsFunc(cfg.PackDirs, func(dir string) bool { return samePath(dir, importedDir) })
	}

	loaded := loadServeConfigAndKeepIt(t, cityPath)
	if importsExtra(loaded) {
		t.Fatal("a city with no pack.toml already imports the pack its pack.toml declares")
	}
	writeServeConfigFile(t, packToml, string(content))
	var next *config.City
	if loads := serveConfigLoadsDuring(func() { next = workflowServeCityConfig(cityPath) }); loads != 1 {
		t.Fatalf("the drain after the city's pack.toml appeared loaded the config %d times, want 1", loads)
	}
	if !importsExtra(next) {
		t.Fatal("the drain after the city's pack.toml appeared does not import the pack it declares")
	}
}

// A rig with no includes or imports takes its root as its pack once the root
// holds a pack.toml. A rig's pack.toml that appears after the config loaded is
// a change: the next drain loads the config again and sees what the pack
// declares.
func TestServeConfigIsLoadedAgainWhenARigsOwnPackTomlAppears(t *testing.T) {
	cityPath, rigPath := writeServeConfigRigRootCity(t)
	forgetServeConfigOnCleanup(t, cityPath)

	loaded := loadServeConfigAndKeepIt(t, cityPath)
	if hasServeConfigProvider(loaded, "rigprobe") {
		t.Fatal("the config has the provider rig alpha's pack declares before that pack.toml exists")
	}
	writeServeConfigFile(t, filepath.Join(rigPath, "pack.toml"), "[pack]\nname = \"alpha\"\nschema = 2\n"+serveConfigProvider("rigprobe"))
	var next *config.City
	if loads := serveConfigLoadsDuring(func() { next = workflowServeCityConfig(cityPath) }); loads != 1 {
		t.Fatalf("the drain after rig alpha's pack.toml appeared loaded the config %d times, want 1", loads)
	}
	if !hasServeConfigProvider(next, "rigprobe") {
		t.Fatal("the drain after rig alpha's pack.toml appeared does not have the provider that pack declares")
	}
}

// settleServeConfigClockAfterFixture pins the memo's clock so that a load
// counts every file written before this call as settled and every file
// changed from now on as not. It writes a probe file until the filesystem
// stamps it later than the newest of paths, then runs the memo one timestamp
// slack ahead of that stamp. A filesystem whose clock runs in coarse steps
// stamps the probe and the fixture alike until a step passes, so this waits
// for that step, not for a fixed time.
func settleServeConfigClockAfterFixture(t *testing.T, paths ...string) {
	t.Helper()
	var newest int64
	for _, path := range paths {
		info, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		ctime, ok := fsys.ChangeTimeNanos(info)
		if !ok {
			t.Skipf("this platform reports no change time for %s", path)
		}
		newest = max(newest, ctime, info.ModTime().UnixNano())
	}
	probe := filepath.Join(t.TempDir(), "clock-probe")
	deadline := time.Now().Add(10 * time.Second)
	for {
		writeServeConfigFile(t, probe, "probe\n")
		info, err := os.Stat(probe)
		if err != nil {
			t.Fatal(err)
		}
		if ctime, _ := fsys.ChangeTimeNanos(info); ctime > newest {
			settledBy := time.Unix(0, ctime)
			setServeConfigClock(t, func() time.Time { return settledBy.Add(workflowServeConfigTimestampSlack) })
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the filesystem clock did not pass the fixture's newest stamp (%d) within 10 s", newest)
		}
	}
}

// A city's first load stats only the files every city may come from before it
// reads anything, so an include fragment is first stat'ed after the load. A
// symlinked fragment retargeted while that load reads it then points at its
// new target, which may be long settled, while the config holds what the old
// target held. Swapping a symlink into place gives the link itself a new change
// time, so a stamp that keeps the link's own change time shows that the link
// was retargeted within the slack, and the next drain loads again.
//
// Not parallel: loadCityConfigCalls is process-wide.
func TestServeConfigTrustsNoFirstLoadWhileAnIncludeLinkIsRetargetedMidLoad(t *testing.T) {
	configureIsolatedRuntimeEnv(t)
	cityPath := t.TempDir()
	forgetServeConfigOnCleanup(t, cityPath)
	cityToml := filepath.Join(cityPath, "city.toml")
	writeServeConfigFile(t, cityToml, "include = [\"conf/extra.toml\"]\n\n"+serveConfigCityToml)
	targetB := filepath.Join(cityPath, "conf", "extra-b.toml")
	writeServeConfigFile(t, targetB, serveConfigProvider("pb"))
	// The fragment first points at a FIFO, so the test acts while the load
	// has the fragment open.
	fifo := filepath.Join(cityPath, "conf", "extra-a.fifo")
	if err := syscall.Mkfifo(fifo, 0o644); err != nil {
		t.Fatalf("making the FIFO %s: %v", fifo, err)
	}
	fragment := filepath.Join(cityPath, "conf", "extra.toml")
	linkServeConfigFile(t, fragment, fifo)
	settleServeConfigClockAfterFixture(t, cityToml, targetB, fifo, fragment)

	done := make(chan error, 1)
	go func() {
		// Opening a FIFO to write waits for a reader: once it returns, the
		// load has the fragment open.
		f, err := os.OpenFile(fifo, os.O_WRONLY, 0)
		if err != nil {
			done <- err
			return
		}
		// Retarget the fragment by swapping a new link into place, then hand
		// the load the old target's content.
		swap := fragment + ".swap"
		err = os.Symlink(targetB, swap)
		if err == nil {
			err = os.Rename(swap, fragment)
		}
		if err != nil {
			_ = f.Close()
			done <- err
			return
		}
		_, err = f.WriteString(serveConfigProvider("pa"))
		if closeErr := f.Close(); err == nil {
			err = closeErr
		}
		done <- err
	}()
	t.Cleanup(func() {
		// A load that never opened the FIFO leaves the writer waiting in its
		// open; opening the read end releases it.
		if r, err := os.OpenFile(fifo, os.O_RDONLY|syscall.O_NONBLOCK, 0); err == nil {
			_ = r.Close()
		}
	})

	loaded := workflowServeCityConfig(cityPath)
	if err := <-done; err != nil {
		t.Fatalf("retargeting the fragment while the load read it: %v", err)
	}
	if !hasServeConfigProvider(loaded, "pa") {
		t.Fatal("the first load did not read the fragment's first target")
	}
	var next *config.City
	loads := serveConfigLoadsDuring(func() { next = workflowServeCityConfig(cityPath) })
	if loads != 1 || !hasServeConfigProvider(next, "pb") {
		t.Fatalf("the drain after the first load loaded %d times (want 1) and has the retargeted fragment's provider: %t (want true); the config from before the retarget was kept",
			loads, hasServeConfigProvider(next, "pb"))
	}
}

// serveConfigRigPaths returns the path cfg gives each rig, in order.
func serveConfigRigPaths(cfg *config.City) []string {
	paths := make([]string, 0, len(cfg.Rigs))
	for _, rig := range cfg.Rigs {
		paths = append(paths, rig.Path)
	}
	return paths
}

// The memo hands every drain and the follow loop's wake scope one shared
// config. Building the wake scope resolves the rig paths it matches against,
// and a resolve in place writes into the config every other caller reads: a
// data race for any caller that reads it at the same time. The config must
// come out of the memo with its rig paths already resolved, so that no caller
// writes to it. Run with -race, the reader beside the wake scope also shows
// that no write happens.
//
// Not parallel: the memo and loadCityConfigCalls are process-wide.
func TestServeConfigRigPathsAreResolvedOnceSoNoCallerWritesTheSharedConfig(t *testing.T) {
	cityPath, rigPath := writeServeConfigRigRootCity(t)
	forgetServeConfigOnCleanup(t, cityPath)
	cfg := workflowServeCityConfig(cityPath)
	if cfg == nil {
		t.Fatal("no config from a valid city")
	}
	loaded := serveConfigRigPaths(cfg)
	query := workflowServeControlReadyQuery(config.Agent{Name: config.ControlDispatcherAgentName, Dir: "alpha"})

	var wg sync.WaitGroup
	var read []string
	wg.Add(2)
	go func() {
		defer wg.Done()
		workflowServeWakeScope(cityPath, rigPath, query)
	}()
	go func() {
		defer wg.Done()
		read = serveConfigRigPaths(workflowServeCityConfig(cityPath))
	}()
	wg.Wait()

	for i, path := range loaded {
		if !filepath.IsAbs(path) {
			t.Errorf("rig %d's path in the memoized config is %q, want it resolved against the city at load", i, path)
		}
	}
	if after := serveConfigRigPaths(cfg); !slices.Equal(after, loaded) {
		t.Errorf("building the wake scope rewrote the shared config's rig paths from %q to %q", loaded, after)
	}
	if !slices.Equal(read, loaded) {
		t.Errorf("a drain reading beside the wake scope saw rig paths %q, want %q as loaded", read, loaded)
	}
}

// The user-global implicit-import file can add imports to any city's config.
// One that appears after the config loaded is a change, like a pack.toml that
// appears: the next drain loads the config again.
//
// Not parallel: loadCityConfigCalls is process-wide.
func TestServeConfigIsLoadedAgainWhenTheImplicitImportFileAppears(t *testing.T) {
	cityPath, _ := writeServeConfigCity(t)
	forgetServeConfigOnCleanup(t, cityPath)
	gcHome := os.Getenv("GC_HOME")
	if gcHome == "" {
		t.Fatal("the fixture gives the test no GC_HOME to hold an implicit-import file")
	}
	loadServeConfigAndKeepIt(t, cityPath)

	writeServeConfigFile(t, filepath.Join(gcHome, "implicit-import.toml"), "schema = 1\n")
	if loads := serveConfigLoadsDuring(func() { workflowServeCityConfig(cityPath) }); loads != 1 {
		t.Fatalf("the drain after the implicit-import file appeared loaded %d times, want 1", loads)
	}
}
