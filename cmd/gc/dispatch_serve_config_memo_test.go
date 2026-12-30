package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/fsys"
)

func forgetServeConfigOnCleanup(t *testing.T, cityPath string) {
	t.Helper()
	t.Cleanup(func() {
		workflowServeConfigs.mu.Lock()
		delete(workflowServeConfigs.byCity, filepath.Clean(cityPath))
		workflowServeConfigs.mu.Unlock()
	})
}

// setServeConfigClock fixes the clock the memo reads a load's start from, for
// one test.
func setServeConfigClock(t *testing.T, now func() time.Time) {
	t.Helper()
	prev := workflowServeConfigNow
	workflowServeConfigNow = now
	t.Cleanup(func() { workflowServeConfigNow = prev })
}

// settleServeConfigClock runs the memo's clock one timestamp slack ahead of the
// wall clock for one test. A file the test wrote before a load is then older
// than the slack when the load starts, as a city's files are in a running city,
// so the test sees a load kept or loaded again by what its files hold, not by
// how recently it wrote them. A file stamped after the load began is still not
// trusted.
func settleServeConfigClock(t *testing.T) {
	t.Helper()
	setServeConfigClock(t, func() time.Time { return time.Now().Add(workflowServeConfigTimestampSlack) })
}

// countServeConfigLoads calls workflowServeCityConfig n times and returns how
// many full config loads those calls ran.
//
// Not for parallel tests: loadCityConfigCalls is process-wide.
func countServeConfigLoads(t *testing.T, cityPath string, n int) int64 {
	t.Helper()
	before := loadCityConfigCalls.Load()
	for i := 0; i < n; i++ {
		if workflowServeCityConfig(cityPath) == nil {
			t.Fatalf("call %d: no config", i+1)
		}
	}
	return loadCityConfigCalls.Load() - before
}

// A file whose modification time is not before the load began may have changed
// while the load read it, so the config that load produced is not trusted and
// the next call loads again. Once the file is older than a load, that load's
// config is kept.
func TestServeConfigIsLoadedAgainWhileAFileItCameFromIsNewerThanTheLoad(t *testing.T) {
	cityPath, _ := writeServeConfigCity(t)
	forgetServeConfigOnCleanup(t, cityPath)
	cityToml := filepath.Join(cityPath, "city.toml")
	future := time.Now().Add(time.Hour)
	if err := os.Chtimes(cityToml, future, future); err != nil {
		t.Fatal(err)
	}
	if loads := countServeConfigLoads(t, cityPath, 3); loads != 3 {
		t.Fatalf("loads = %d, want 3: city.toml is newer than every load, so no load can be trusted", loads)
	}

	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(cityToml, past, past); err != nil {
		t.Fatal(err)
	}
	if loads := countServeConfigLoads(t, cityPath, 3); loads != 1 {
		t.Fatalf("loads = %d, want 1: the first load after the file settled is kept", loads)
	}
}

// A broken config is retried on every call, and the error is traced once, not
// once per drain.
func TestServeConfigTracesALoadErrorOnce(t *testing.T) {
	cityPath, _ := writeServeConfigCity(t)
	forgetServeConfigOnCleanup(t, cityPath)
	tracePath := filepath.Join(t.TempDir(), "trace.log")
	t.Setenv("GC_WORKFLOW_TRACE", tracePath)

	first := workflowServeCityConfig(cityPath)
	if first == nil {
		t.Fatal("no config from a valid city")
	}
	writeServeConfigFile(t, filepath.Join(cityPath, "city.toml"), "[workspace\nname = \n")
	before := loadCityConfigCalls.Load()
	for i := 0; i < 3; i++ {
		if got := workflowServeCityConfig(cityPath); got != first {
			t.Fatalf("call %d on a broken city.toml returned %p, want the config loaded before (%p)", i+1, got, first)
		}
	}
	if loads := loadCityConfigCalls.Load() - before; loads != 3 {
		t.Fatalf("loads while broken = %d, want 3: a broken config is tried again on every call", loads)
	}
	if lines := traceLinesWith(t, tracePath, "serve config-load-error"); len(lines) != 1 {
		t.Fatalf("config-load-error trace lines = %q, want exactly one", lines)
	}
}

// The files a config is checked against: the load's sources, the pack.toml of
// every imported pack, packs.lock and the site binding, whether or not the last
// two exist yet.
func TestServeConfigFilesNameEveryFileTheConfigComesFrom(t *testing.T) {
	cityPath, importedPack := writeServeConfigCity(t)
	forgetServeConfigOnCleanup(t, cityPath)
	cfg, sources, err := loadCityConfigFSWithSources(fsys.OSFS{}, filepath.Join(cityPath, "city.toml"), skipRevisionSnapshot)
	if err != nil {
		t.Fatalf("loading the city: %v", err)
	}
	files, _ := workflowServeConfigFiles(cityPath, cfg, sources)
	for _, want := range []string{
		filepath.Join(cityPath, "city.toml"),
		filepath.Join(cityPath, "pack.toml"),
		importedPack,
		filepath.Join(cityPath, "packs.lock"),
		config.SiteBindingPath(cityPath),
	} {
		if !slices.ContainsFunc(files, func(got string) bool { return samePath(got, want) }) {
			t.Errorf("config files %q do not name %s", files, want)
		}
	}
}

// A file that appears where there was none is a change: packs.lock and the site
// binding are listed before they exist.
func TestServeConfigIsLoadedAgainWhenAListedFileAppears(t *testing.T) {
	cityPath, _ := writeServeConfigCity(t)
	forgetServeConfigOnCleanup(t, cityPath)
	if loads := countServeConfigLoads(t, cityPath, 2); loads != 1 {
		t.Fatalf("loads = %d, want 1", loads)
	}
	writeServeConfigFile(t, filepath.Join(cityPath, "packs.lock"), "schema = 1\n")
	if loads := countServeConfigLoads(t, cityPath, 2); loads != 1 {
		t.Fatalf("loads after packs.lock appeared = %d, want 1 (one reload, then kept)", loads)
	}
}

// A file written or changed within the timestamp slack of a load's start could
// change again without its stamp changing, so that load is not kept. Once every
// file is older than the slack, the next load is kept.
func TestServeConfigKeepsALoadOnlyOnceItsFilesAreOlderThanTheTimestampSlack(t *testing.T) {
	cityPath, _ := writeServeConfigCity(t)
	forgetServeConfigOnCleanup(t, cityPath)
	// Written last, city.toml is the newest file the config comes from.
	cityToml := filepath.Join(cityPath, "city.toml")
	writeServeConfigFile(t, cityToml, serveConfigCityToml)
	info, err := os.Stat(cityToml)
	if err != nil {
		t.Fatal(err)
	}
	changed := info.ModTime()
	if ctime, ok := fsys.ChangeTimeNanos(info); ok && ctime > changed.UnixNano() {
		changed = time.Unix(0, ctime)
	}

	setServeConfigClock(t, func() time.Time { return changed.Add(workflowServeConfigTimestampSlack) })
	if loads := countServeConfigLoads(t, cityPath, 3); loads != 3 {
		t.Fatalf("loads = %d, want 3: each load began one slack after city.toml changed, which is still inside it", loads)
	}
	settled := time.Now().Add(workflowServeConfigTimestampSlack)
	setServeConfigClock(t, func() time.Time { return settled })
	if loads := countServeConfigLoads(t, cityPath, 3); loads != 1 {
		t.Fatalf("loads = %d, want 1: every file is older than the slack, so the first load is kept", loads)
	}
}

// A file the config may come from that cannot be stat'ed may have changed. The
// load is not kept, so every call loads again, and the error is traced once,
// not once per drain. Once the file can be stat'ed again, a load is kept.
func TestServeConfigTracesAStatErrorOnceAndLoadsAgainUntilItClears(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	cityPath, rigPath := writeServeConfigRigRootCity(t)
	forgetServeConfigOnCleanup(t, cityPath)
	tracePath := filepath.Join(t.TempDir(), "trace.log")
	t.Setenv("GC_WORKFLOW_TRACE", tracePath)
	// The load cannot see into the rig's root, finds no pack.toml there and
	// goes on without one. Whether the rig has a pack.toml is then unknown.
	if err := os.Chmod(rigPath, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(rigPath, 0o755) })

	if loads := countServeConfigLoads(t, cityPath, 3); loads != 3 {
		t.Fatalf("loads while the rig's pack.toml cannot be stat'ed = %d, want 3", loads)
	}
	if lines := traceLinesWith(t, tracePath, "serve config-stat-error"); len(lines) != 1 {
		t.Fatalf("config-stat-error trace lines = %q, want exactly one", lines)
	}
	if err := os.Chmod(rigPath, 0o755); err != nil {
		t.Fatal(err)
	}
	if loads := countServeConfigLoads(t, cityPath, 3); loads != 1 {
		t.Fatalf("loads once the rig's pack.toml can be stat'ed = %d, want 1", loads)
	}
}
