package main

import (
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/fsys"
)

// A control dispatcher's drain reads the city config to open the scope store
// its ready cache primes from (tryControlReadyFromCacheOrFallback). Composing
// that config (city.toml, every imported pack, convention discovery, the
// builtin-pack check) costs thousands of system calls, and an idle dispatcher
// drains every few seconds. workflowServeCityConfig loads it once per serve
// process and loads it again only when a file it came from changes.

// workflowServeConfigs holds, per city, the config this process's drains read.
var workflowServeConfigs = struct {
	mu     sync.Mutex
	byCity map[string]*workflowServeConfigEntry
}{byCity: make(map[string]*workflowServeConfigEntry)}

// workflowServeConfigEntry is the last config that loaded for one city, and the
// files it was composed from as they stood when it loaded. stamps is nil when
// the entry must not be trusted: the last load failed, or a file it came from
// changed while it was being read.
type workflowServeConfigEntry struct {
	cfg     *config.City
	stamps  []configFileStamp
	lastErr string
}

// configFileStamp records one file's state: absent, or present with a size and
// a modification time.
type configFileStamp struct {
	path    string
	exists  bool
	size    int64
	modTime time.Time
}

func statConfigFile(path string) configFileStamp {
	info, err := os.Stat(path)
	if err != nil {
		return configFileStamp{path: path}
	}
	return configFileStamp{path: path, exists: true, size: info.Size(), modTime: info.ModTime()}
}

// unchanged reports whether every file still looks as it did at the last load.
func (e *workflowServeConfigEntry) unchanged() bool {
	if e.stamps == nil {
		return false
	}
	for _, want := range e.stamps {
		got := statConfigFile(want.path)
		if got.exists != want.exists || got.size != want.size || !got.modTime.Equal(want.modTime) {
			return false
		}
	}
	return true
}

// workflowServeCityConfig returns the city config for a serve process's drain.
//
// The first call loads it. Each later call stats the files the loaded config
// was composed from (workflowServeConfigFiles) and returns the same config
// while every one of them is unchanged. An edit to any of them, a file that
// appears where there was none, or one that goes away loads the config again,
// so an edit to city.toml or to an imported pack reaches the next drain without
// a restart.
//
// A file whose modification time is not earlier than the moment its load began
// may have changed while the load read it. The entry is then not trusted and
// the next call loads again, so a load that raced an edit cannot pin the
// config to the content from before the edit.
//
// A load that fails keeps the config that loaded before it: a city.toml caught
// mid-edit, or broken by one, must not change which store the dispatcher
// opens. The failure goes to the workflow trace, once per distinct error, and
// every call after it loads again until one succeeds. Until a load has
// succeeded there is no config, and the drain gets nil.
//
// The lock is held across the load, so callers that race a change wait for
// one load instead of each running their own.
func workflowServeCityConfig(cityPath string) *config.City {
	key := filepath.Clean(cityPath)
	workflowServeConfigs.mu.Lock()
	defer workflowServeConfigs.mu.Unlock()
	entry := workflowServeConfigs.byCity[key]
	if entry != nil && entry.unchanged() {
		return entry.cfg
	}
	if entry == nil {
		entry = &workflowServeConfigEntry{}
		workflowServeConfigs.byCity[key] = entry
	}

	loadStart := time.Now()
	cfg, sources, err := loadCityConfigFSWithSources(fsys.OSFS{}, filepath.Join(cityPath, "city.toml"), skipRevisionSnapshot, io.Discard)
	if err != nil {
		entry.stamps = nil
		if msg := err.Error(); msg != entry.lastErr {
			entry.lastErr = msg
			workflowTracef("serve config-load-error city=%s kept_previous=%t err=%v", cityPath, entry.cfg != nil, err)
		}
		return entry.cfg
	}
	entry.cfg, entry.lastErr = cfg, ""
	entry.stamps = make([]configFileStamp, 0, len(sources))
	for _, path := range workflowServeConfigFiles(cityPath, cfg, sources) {
		stamp := statConfigFile(path)
		if stamp.exists && !stamp.modTime.Before(loadStart) {
			entry.stamps = nil
			break
		}
		entry.stamps = append(entry.stamps, stamp)
	}
	return cfg
}

// workflowServeConfigFiles lists the files a loaded config was composed from:
// the load's own sources (city.toml, the city's pack.toml, its fragments), the
// pack.toml of every pack the city and its rigs import, packs.lock, and the
// site binding. A file listed here may be absent; its appearing counts as a
// change.
//
// Files a pack or the city discovers by convention (agents/, formulas/,
// orders/, prompt templates) are not listed. Nothing the drain reads from the
// config comes from them: it reads the rigs, the beads and Dolt settings, the
// issue prefixes and the feature flags, all of which city.toml, the site
// binding or a pack.toml declare.
func workflowServeConfigFiles(cityPath string, cfg *config.City, sources []string) []string {
	seen := make(map[string]bool)
	var files []string
	add := func(path string) {
		path = filepath.Clean(path)
		if seen[path] {
			return
		}
		seen[path] = true
		files = append(files, path)
	}
	addPack := func(dir string) {
		if strings.TrimSpace(dir) != "" {
			add(filepath.Join(dir, "pack.toml"))
		}
	}
	for _, path := range sources {
		add(path)
	}
	add(filepath.Join(cityPath, "packs.lock"))
	add(config.SiteBindingPath(cityPath))
	for _, dir := range cfg.PackDirs {
		addPack(dir)
	}
	rigs := make([]string, 0, len(cfg.RigPackDirs))
	for rig := range cfg.RigPackDirs {
		rigs = append(rigs, rig)
	}
	sort.Strings(rigs)
	for _, rig := range rigs {
		for _, dir := range cfg.RigPackDirs[rig] {
			addPack(dir)
		}
	}
	return files
}
