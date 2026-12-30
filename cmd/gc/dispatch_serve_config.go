package main

import (
	"errors"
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

// workflowServeConfigTimestampSlack is how long after a file's last write or
// change a load does not trust the file. File times come from the kernel's
// clock at the granularity the filesystem keeps: Linux stamps them from a
// coarse clock that runs up to a tick behind the wall clock, and some
// filesystems keep whole seconds. Two writes inside one such step can leave a
// stat of the file unchanged, so a file written this close to a load may still
// change unseen.
//
// Left open: FAT keeps modification times in 2 s steps and no change time, so
// this slack does not cover it. Raising it would keep every city's edits
// untrusted longer for a filesystem a city does not run on.
const workflowServeConfigTimestampSlack = time.Second

// workflowServeConfigNow is the clock a load's start is read from.
var workflowServeConfigNow = time.Now

// workflowServeConfigs holds, per city, the config this process's drains read.
var workflowServeConfigs = struct {
	mu     sync.Mutex
	byCity map[string]*workflowServeConfigEntry
}{byCity: make(map[string]*workflowServeConfigEntry)}

// workflowServeConfigEntry is the last config that loaded for one city, the
// files it was composed from, and how each of them stood when that load ended
// (stamps, index for index with files). trusted is false when the next call
// must load again: the last load failed, or a file it came from could not be
// shown unchanged while the load read it.
type workflowServeConfigEntry struct {
	cfg         *config.City
	files       []string
	stamps      []configFileStamp
	trusted     bool
	lastErr     string
	lastStatErr string
}

// configFileStamp is one file's identity as a stat sees it. Two stamps of a
// path are equal only if nothing wrote, replaced, retargeted or removed the
// file between them, up to the granularity of its timestamps, which
// workflowServeConfigTimestampSlack covers.
type configFileStamp struct {
	// link is the target the path names when it is a symlink, else empty.
	link string
	// linkCtime is the symlink's own change time, from the lstat that found it
	// (0 for a path that is not a symlink, or where the platform has none).
	// Swapping a new link into place gives it a new one, so it shows a retarget
	// even when the new target is a file that settled long ago.
	linkCtime int64
	// info is the file the path resolves to, nil when it resolves to none. Its
	// device and inode (os.SameFile), size and modification time are compared.
	info os.FileInfo
	// ctime is info's change time (fsys.ChangeTimeNanos), 0 where the platform
	// has none. A write, rename or chmod moves it and nothing sets it back, so
	// it shows an edit that kept the size and put the modification time back.
	ctime int64
}

// statConfigFile stamps path: one lstat, and for a symlink a readlink and a
// stat of what it points to. A path that does not exist, or a symlink to
// nothing, is a stamp with no file. Any other error is returned: a file that
// cannot be stat'ed may have changed.
func statConfigFile(path string) (configFileStamp, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return configFileStamp{}, nil
	}
	if err != nil {
		return configFileStamp{}, err
	}
	var stamp configFileStamp
	if info.Mode()&os.ModeSymlink != 0 {
		if stamp.link, err = os.Readlink(path); err != nil {
			return configFileStamp{}, err
		}
		stamp.linkCtime, _ = fsys.ChangeTimeNanos(info)
		info, err = os.Stat(path)
		if errors.Is(err, os.ErrNotExist) {
			return stamp, nil
		}
		if err != nil {
			return configFileStamp{}, err
		}
	}
	stamp.info = info
	stamp.ctime, _ = fsys.ChangeTimeNanos(info)
	return stamp, nil
}

// sameAs reports whether two stamps of one path show the same file unchanged.
func (s configFileStamp) sameAs(o configFileStamp) bool {
	if s.link != o.link || s.linkCtime != o.linkCtime || (s.info == nil) != (o.info == nil) {
		return false
	}
	if s.info == nil {
		return true
	}
	return os.SameFile(s.info, o.info) &&
		s.info.Size() == o.info.Size() &&
		s.info.ModTime().Equal(o.info.ModTime()) &&
		s.ctime == o.ctime
}

// settledBefore reports whether the file was last written and last changed
// before t, and for a symlink whether the link itself was. A path with no file
// and no link has nothing to settle.
func (s configFileStamp) settledBefore(t time.Time) bool {
	if s.linkCtime >= t.UnixNano() {
		return false
	}
	if s.info == nil {
		return true
	}
	return s.info.ModTime().Before(t) && s.ctime < t.UnixNano()
}

// restat stats every file the entry watches, or, until a load has succeeded,
// the files every city's config may come from (workflowServeCityFiles). keep
// reports whether the entry is trusted and every file still matches its stamp.
// When it is not, before holds each file's stamp as it stands now, for the load
// that follows to compare against; a file that could not be stat'ed maps to
// nil.
func (e *workflowServeConfigEntry) restat(cityPath string) (keep bool, before map[string]*configFileStamp) {
	files := e.files
	if files == nil {
		files = workflowServeCityFiles(cityPath)
	}
	keep = e.trusted
	for i, path := range files {
		stamp, err := statConfigFile(path)
		if keep && err == nil && stamp.sameAs(e.stamps[i]) {
			continue
		}
		if before == nil {
			before = make(map[string]*configFileStamp, len(files))
		}
		if keep {
			// Every file before this one matched its stamp, so those stamps
			// are how the files stand now.
			keep = false
			for j := range files[:i] {
				unchanged := e.stamps[j]
				before[files[j]] = &unchanged
			}
		}
		if err != nil {
			before[path] = nil
			continue
		}
		before[path] = &stamp
	}
	return keep, before
}

// workflowServeCityConfig returns the city config for a serve process's drain.
//
// The first call loads it. Each later call stats the files the loaded config
// was composed from (workflowServeConfigFiles) and returns the same config
// while every one of them is unchanged: the same file (device and inode) at the
// same size, modification time and change time, and for a symlink the same
// target through the same link (its own change time unchanged). An edit to any
// of them, a replace or retarget, a file that appears
// where there was none, or one that goes away loads the config again, so an
// edit to city.toml or to an imported pack reaches the next drain without a
// restart.
//
// A load is trusted only when it can show that what it read is what its files
// still hold. Its files are stat'ed before it starts and again once it has
// finished, and the load is not trusted, so the next call loads again, when a
// file differs between the two, when a file the load read is gone after it,
// when a file cannot be stat'ed, or when a file was written or changed within
// workflowServeConfigTimestampSlack of the load's start.
//
// A load that fails keeps the config that loaded before it: a city.toml caught
// mid-edit, or broken by one, must not change which store the dispatcher
// opens. The failure goes to the workflow trace, once per distinct error, and
// every call after it loads again until one succeeds. Until a load has
// succeeded there is no config, and the drain gets nil. A file that cannot be
// stat'ed after a load is traced the same way.
//
// The lock is held across the load, so callers that race a change wait for
// one load instead of each running their own.
//
// Every caller shares the returned config and must treat it as read-only. Its
// rig paths come back resolved against the city, so a caller that resolves
// them again (resolveRigPaths) writes nothing.
func workflowServeCityConfig(cityPath string) *config.City {
	key := filepath.Clean(cityPath)
	workflowServeConfigs.mu.Lock()
	defer workflowServeConfigs.mu.Unlock()
	entry := workflowServeConfigs.byCity[key]
	if entry == nil {
		entry = &workflowServeConfigEntry{}
		workflowServeConfigs.byCity[key] = entry
	}
	loadStart := workflowServeConfigNow()
	keep, before := entry.restat(cityPath)
	if keep {
		return entry.cfg
	}

	cfg, sources, err := loadCityConfigFSWithSources(fsys.OSFS{}, filepath.Join(cityPath, "city.toml"), skipRevisionSnapshot, io.Discard)
	if err != nil {
		entry.trusted = false
		if msg := err.Error(); msg != entry.lastErr {
			entry.lastErr = msg
			workflowTracef("serve config-load-error city=%s kept_previous=%t err=%v", cityPath, entry.cfg != nil, err)
		}
		return entry.cfg
	}
	// Every caller gets this one config, so none may write to it. Rig paths are
	// the one field callers resolve in place (rigForDir via the wake scope);
	// resolved here, those calls find nothing left to write.
	resolveRigPaths(cityPath, cfg.Rigs)
	entry.cfg, entry.lastErr = cfg, ""
	files, read := workflowServeConfigFiles(cityPath, cfg, sources)
	stamps, err := settleServeConfigLoad(files, read, before, loadStart)
	entry.files, entry.stamps, entry.trusted = files, stamps, stamps != nil
	if err == nil {
		entry.lastStatErr = ""
	} else if msg := err.Error(); msg != entry.lastStatErr {
		entry.lastStatErr = msg
		workflowTracef("serve config-stat-error city=%s err=%v", cityPath, err)
	}
	return cfg
}

// settleServeConfigLoad stats the files a finished load's config came from and
// returns their stamps when the load can be trusted, nil when it cannot. It
// cannot when a file:
//   - was stat'ed before the load (before) and now differs, or could not be
//     stat'ed then: it may have changed while the load read it;
//   - was read by the load (files[:read]) and is now gone;
//   - was written or changed within workflowServeConfigTimestampSlack of
//     loadStart, so a change after this stat could leave the stamp as it is;
//   - cannot be stat'ed now. That error is returned.
//
// Left open: a site binding or packs.lock that is absent when the load starts,
// is created and read during it, and is removed before this stat has no file
// both times. The loader does not name either as a source, so nothing shows it
// was read. That takes a file created and deleted within one load, on a city
// that has neither. A running city has both.
func settleServeConfigLoad(files []string, read int, before map[string]*configFileStamp, loadStart time.Time) ([]configFileStamp, error) {
	settledBy := loadStart.Add(-workflowServeConfigTimestampSlack)
	stamps := make([]configFileStamp, len(files))
	for i, path := range files {
		stamp, err := statConfigFile(path)
		if err != nil {
			return nil, err
		}
		pre, statted := before[path]
		switch {
		case statted && (pre == nil || !pre.sameAs(stamp)):
			return nil, nil
		case i < read && stamp.info == nil:
			return nil, nil
		case !stamp.settledBefore(settledBy):
			return nil, nil
		}
		stamps[i] = stamp
	}
	return stamps, nil
}

// workflowServeCityFiles lists the files any city's config may come from,
// whatever the config says: city.toml, the city's pack.toml, packs.lock, the
// site binding and the user-global implicit-import file. They are watched
// whether or not they exist, and a city's first load stats them before it
// reads anything.
func workflowServeCityFiles(cityPath string) []string {
	files := []string{
		filepath.Join(cityPath, "city.toml"),
		filepath.Join(cityPath, "pack.toml"),
		filepath.Join(cityPath, "packs.lock"),
		config.SiteBindingPath(cityPath),
	}
	if implicit := config.ImplicitImportPath(); implicit != "" {
		files = append(files, implicit)
	}
	return files
}

// workflowServeConfigFiles lists the files a loaded config was composed from.
// files[:read] are the files the load read: its own sources (city.toml, the
// city's pack.toml, its fragments) and the pack.toml of every pack the city and
// its rigs import. After them come the files the config may come from whether
// or not they exist, so that one appearing counts as a change: the city's files
// (workflowServeCityFiles) and each rig's own pack.toml, which a rig with no
// includes or imports takes as its pack once it exists.
//
// Files a pack or the city discovers by convention (agents/, formulas/,
// orders/, prompt templates) are not listed. Nothing the drain reads from the
// config comes from them: it reads the rigs, the beads and Dolt settings, the
// issue prefixes and the feature flags, all of which city.toml, the site
// binding or a pack.toml declare.
//
// Left open: a rig's own pack.toml is watched at the root the loaded config
// gives the rig. On a legacy city (no schema-2 pack.toml) whose city.toml names
// a rig root that its site binding overrides, the load looks for that file at
// the root city.toml names instead. A schema-2 city cannot name a rig root in
// city.toml, and a pack.toml declares none of the fields a drain reads.
func workflowServeConfigFiles(cityPath string, cfg *config.City, sources []string) (files []string, read int) {
	seen := make(map[string]bool)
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
	read = len(files)
	for _, path := range workflowServeCityFiles(cityPath) {
		add(path)
	}
	for _, rig := range cfg.Rigs {
		dir := strings.TrimSpace(rig.Path)
		if dir == "" {
			continue
		}
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(cityPath, dir)
		}
		addPack(dir)
	}
	return files, read
}
