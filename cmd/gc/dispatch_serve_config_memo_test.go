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
	files := workflowServeConfigFiles(cityPath, cfg, sources)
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
