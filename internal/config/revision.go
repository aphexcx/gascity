package config

import (
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/pathutil"
)

type revisionSnapshot struct {
	dirHashes      map[string]string
	fileContents   map[string][]byte
	fileKnown      map[string]bool
	conventionDirs []string
}

// Revision computes a deterministic bundle hash from all resolved config
// source files. This serves as a revision identifier — if the revision
// changes, the effective config may have changed and a reload is warranted.
//
// The hash covers the content of all source files listed in Provenance,
// plus pack directory contents for any rigs with packs (including
// plural pack lists and city-level packs).
func Revision(fs fsys.FS, prov *Provenance, cfg *City, cityRoot string) string {
	return ComputeRevisions(fs, prov, cfg, cityRoot).Full
}

// Revisions pairs a config revision with the same hash taken without the
// city's own orders/ folder. When Full changes and NoCityOrders does
// not, the only change is to files in that folder.
type Revisions struct {
	Full         string
	NoCityOrders string
}

// ComputeRevisions computes Revision and, in the same pass, the hash of
// every part except the city's own orders/ folder. Orders folders inside
// pack folders stay in both hashes.
func ComputeRevisions(fs fsys.FS, prov *Provenance, cfg *City, cityRoot string) Revisions {
	full, noCityOrders := sha256.New(), sha256.New()
	h := io.MultiWriter(full, noCityOrders)

	// Hash all config source files in stable order.
	sources := make([]string, len(prov.Sources))
	copy(sources, prov.Sources)
	sort.Strings(sources)
	for _, path := range sources {
		data, ok := prov.sourceContents[path]
		if !ok {
			var err error
			data, err = fs.ReadFile(path)
			if err != nil {
				continue
			}
		}
		h.Write([]byte(path)) //nolint:errcheck // hash.Write never errors
		h.Write([]byte{0})    //nolint:errcheck // hash.Write never errors
		h.Write(data)         //nolint:errcheck // hash.Write never errors
		h.Write([]byte{0})    //nolint:errcheck // hash.Write never errors
	}

	// Hash rig pack directory contents (all pack sources).
	rigs := cfg.Rigs
	for _, r := range rigs {
		for _, ref := range r.Includes {
			topoDir, _ := resolvePackRef(fs, ref, cityRoot, cityRoot, false)
			writeRevisionDirHash(h, prov, "pack:"+r.Name+":"+ref, fs, topoDir)
		}
	}

	// Hash city-level pack directory contents.
	for _, ref := range cfg.Workspace.LegacyIncludes() {
		topoDir, _ := resolvePackRef(fs, ref, cityRoot, cityRoot, false)
		writeRevisionDirHash(h, prov, "city-pack:"+ref, fs, topoDir)
	}

	// Remote PackV2 imports resolve through packs.lock, so lockfile changes
	// can change the effective config even when city.toml/pack.toml stay
	// untouched.
	if tracksPackV2Imports(cfg) {
		lockPath := filepath.Join(cityRoot, "packs.lock")
		if data, known, exists := revisionSnapshotFile(prov, lockPath); known {
			if exists {
				writeRevisionBytes(h, lockPath, data)
			}
		} else if data, err := fs.ReadFile(lockPath); err == nil {
			h.Write([]byte(lockPath)) //nolint:errcheck // hash.Write never errors
			h.Write([]byte{0})        //nolint:errcheck // hash.Write never errors
			h.Write(data)             //nolint:errcheck // hash.Write never errors
			h.Write([]byte{0})        //nolint:errcheck // hash.Write never errors
		}
	}

	// Hash v2-resolved pack directories (populated by ExpandPacks from
	// [imports.X] and [rigs.imports.X]). Without this, editing a file in
	// an imported pack does not change the revision, so the reconciler
	// never notices. Regression guard: gastownhall/gascity#779.
	for _, dir := range cfg.PackDirs {
		if strings.TrimSpace(dir) == "" {
			continue
		}
		writeRevisionDirHash(h, prov, "city-packdir:"+dir, fs, dir)
	}
	rigPackDirNames := make([]string, 0, len(cfg.RigPackDirs))
	for name := range cfg.RigPackDirs {
		rigPackDirNames = append(rigPackDirNames, name)
	}
	sort.Strings(rigPackDirNames)
	for _, rigName := range rigPackDirNames {
		for _, dir := range cfg.RigPackDirs[rigName] {
			if strings.TrimSpace(dir) == "" {
				continue
			}
			writeRevisionDirHash(h, prov, "rig-packdir:"+rigName+":"+dir, fs, dir)
		}
	}
	// Hash convention-discovered city-pack trees so adding or editing
	// agents/commands/doctor content changes the effective revision too.
	cityOrdersDir := filepath.Join(cityRoot, cityOrdersDirName)
	for _, dir := range revisionConventionDirs(prov, fs, cityRoot) {
		w := h
		if dir == cityOrdersDir {
			w = full
		}
		writeRevisionDirHash(w, prov, "city-discovery:"+dir, fs, dir)
	}

	return Revisions{
		Full:         fmt.Sprintf("%x", full.Sum(nil)),
		NoCityOrders: fmt.Sprintf("%x", noCityOrders.Sum(nil)),
	}
}

// conventionRevisionInputs is the state of the city root's convention
// discovery trees (agents/, formulas/, ...) hashed BEFORE a load reads them.
//
// Hashing these trees after the load would race with config edits: an edit
// landing between the loader's read and the hash pairs the pre-edit content
// with the post-edit revision, so a long-running caller would publish stale
// config under a revision that already matches disk and never reload. Hashed
// first, an edit that lands mid-load can only leave the revision older than
// the content, which the next revision comparison turns into a reload.
type conventionRevisionInputs struct {
	dirs   []string
	hashes map[string]string
}

// captureConventionRevisionInputs hashes the city root's convention trees.
// Call it before the load reads them.
func captureConventionRevisionInputs(fs fsys.FS, cityRoot string) *conventionRevisionInputs {
	in := &conventionRevisionInputs{
		dirs:   existingConventionDiscoveryDirsFS(fs, cityRoot),
		hashes: make(map[string]string),
	}
	for _, dir := range in.dirs {
		in.hashes[dir] = packContentHashRecursive(fs, dir, false)
	}
	return in
}

func (p *Provenance) captureRevisionSnapshot(fs fsys.FS, cfg *City, cityRoot string, mode CacheValidationMode, conventions *conventionRevisionInputs) {
	if p == nil || cfg == nil {
		return
	}
	p.recordMissingSourceContents(fs)
	snap := &revisionSnapshot{
		dirHashes:    make(map[string]string),
		fileContents: make(map[string][]byte),
		fileKnown:    make(map[string]bool),
	}
	recordDir := func(label, dir string) {
		snap.dirHashes[label] = packContentHashRecursive(fs, dir, false)
	}

	for _, r := range cfg.Rigs {
		for _, ref := range r.Includes {
			topoDir, _ := resolvePackRef(fs, ref, cityRoot, cityRoot, false, mode)
			recordDir("pack:"+r.Name+":"+ref, topoDir)
		}
	}
	for _, ref := range cfg.Workspace.LegacyIncludes() {
		topoDir, _ := resolvePackRef(fs, ref, cityRoot, cityRoot, false, mode)
		recordDir("city-pack:"+ref, topoDir)
	}
	if tracksPackV2Imports(cfg) {
		lockPath := filepath.Join(cityRoot, "packs.lock")
		snap.fileKnown[lockPath] = true
		if data, err := fs.ReadFile(lockPath); err == nil {
			snap.fileContents[lockPath] = cloneBytes(data)
		}
	}
	for _, dir := range cfg.PackDirs {
		if strings.TrimSpace(dir) == "" {
			continue
		}
		recordDir("city-packdir:"+dir, dir)
	}
	rigPackDirNames := make([]string, 0, len(cfg.RigPackDirs))
	for name := range cfg.RigPackDirs {
		rigPackDirNames = append(rigPackDirNames, name)
	}
	sort.Strings(rigPackDirNames)
	for _, rigName := range rigPackDirNames {
		for _, dir := range cfg.RigPackDirs[rigName] {
			if strings.TrimSpace(dir) == "" {
				continue
			}
			recordDir("rig-packdir:"+rigName+":"+dir, dir)
		}
	}
	if conventions == nil {
		conventions = captureConventionRevisionInputs(fs, cityRoot)
	}
	snap.conventionDirs = append([]string(nil), conventions.dirs...)
	for _, dir := range snap.conventionDirs {
		snap.dirHashes["city-discovery:"+dir] = conventions.hashes[dir]
	}
	p.revisionSnapshot = snap
}

func (p *Provenance) recordMissingSourceContents(fs fsys.FS) {
	if p == nil {
		return
	}
	for _, path := range p.Sources {
		if _, ok := p.sourceContents[path]; ok {
			continue
		}
		data, err := fs.ReadFile(path)
		if err != nil {
			continue
		}
		p.recordSource(path, data)
	}
}

func writeRevisionDirHash(h io.Writer, prov *Provenance, label string, fs fsys.FS, dir string) {
	topoHash, ok := revisionSnapshotDirHash(prov, label)
	if !ok {
		topoHash = packContentHashRecursive(fs, dir, false)
	}
	writeRevisionBytes(h, label, []byte(topoHash))
}

func writeRevisionBytes(h io.Writer, label string, data []byte) {
	h.Write([]byte(label)) //nolint:errcheck // hash.Write never errors
	h.Write([]byte{0})     //nolint:errcheck // hash.Write never errors
	h.Write(data)          //nolint:errcheck // hash.Write never errors
	h.Write([]byte{0})     //nolint:errcheck // hash.Write never errors
}

func revisionSnapshotDirHash(prov *Provenance, label string) (string, bool) {
	if prov == nil || prov.revisionSnapshot == nil {
		return "", false
	}
	v, ok := prov.revisionSnapshot.dirHashes[label]
	return v, ok
}

func revisionSnapshotFile(prov *Provenance, path string) ([]byte, bool, bool) {
	if prov == nil || prov.revisionSnapshot == nil || !prov.revisionSnapshot.fileKnown[path] {
		return nil, false, false
	}
	data, exists := prov.revisionSnapshot.fileContents[path]
	return data, true, exists
}

func revisionConventionDirs(prov *Provenance, fs fsys.FS, cityRoot string) []string {
	if prov == nil || prov.revisionSnapshot == nil {
		return existingConventionDiscoveryDirsFS(fs, cityRoot)
	}
	return append([]string(nil), prov.revisionSnapshot.conventionDirs...)
}

func cloneBytes(data []byte) []byte {
	cp := make([]byte, len(data))
	copy(cp, data)
	return cp
}

// WatchTarget describes a filesystem path that should be watched for config
// changes and how much of its subtree participates in discovery.
type WatchTarget struct {
	Path                string
	Recursive           bool
	DiscoverConventions bool
	// Entries names the entries directly below Path that the loader reads or
	// looks for; a change of any other entry there changes no configuration.
	// Nil says nothing about the entries, so each of them counts.
	Entries []string
}

// WatchTargets returns the set of paths that should be watched for config
// changes. Config source directories are shallow; city roots discover
// convention subdirectories and name the entries that count; pack roots and
// convention roots are recursive.
func WatchTargets(prov *Provenance, cfg *City, cityRoot string) []WatchTarget {
	seen := make(map[string]int)
	var targets []WatchTarget

	addTarget := func(path string, recursive, discoverConventions bool) {
		if path == "" {
			return
		}
		if idx, ok := seen[path]; ok {
			targets[idx].Recursive = targets[idx].Recursive || recursive
			targets[idx].DiscoverConventions = targets[idx].DiscoverConventions || discoverConventions
			return
		}
		seen[path] = len(targets)
		targets = append(targets, WatchTarget{
			Path:                path,
			Recursive:           recursive,
			DiscoverConventions: discoverConventions,
		})
	}

	if prov != nil {
		for _, src := range prov.Sources {
			dir := filepath.Dir(src)
			addTarget(dir, false, pathutil.SamePath(dir, cityRoot))
		}
	}

	for _, r := range cfg.Rigs {
		for _, ref := range r.Includes {
			topoDir, ok := revisionPackDir(ref, cityRoot, cityRoot)
			if !ok {
				continue
			}
			addTarget(topoDir, true, false)
		}
	}

	for _, ref := range cfg.Workspace.LegacyIncludes() {
		topoDir, ok := revisionPackDir(ref, cityRoot, cityRoot)
		if !ok {
			continue
		}
		addTarget(topoDir, true, false)
	}

	for _, dir := range cfg.PackDirs {
		if strings.TrimSpace(dir) == "" {
			continue
		}
		addTarget(dir, true, false)
	}
	rigNames := make([]string, 0, len(cfg.RigPackDirs))
	for rigName := range cfg.RigPackDirs {
		rigNames = append(rigNames, rigName)
	}
	sort.Strings(rigNames)
	for _, rigName := range rigNames {
		for _, dir := range cfg.RigPackDirs[rigName] {
			if strings.TrimSpace(dir) == "" {
				continue
			}
			addTarget(dir, true, false)
		}
	}

	for _, dir := range existingConventionDiscoveryDirsOS(cityRoot) {
		addTarget(dir, true, false)
	}

	for i := range targets {
		if targets[i].DiscoverConventions {
			targets[i].Entries = cityRootConfigEntries(prov, cityRoot)
		}
	}

	sort.Slice(targets, func(i, j int) bool {
		return targets[i].Path < targets[j].Path
	})
	return targets
}

// cityRootConfigEntries names what the loader reads directly in the city root:
// the sources of this load, the files it looks for even when they are absent,
// and the convention folders. A config file that is a link to a file beside it
// counts under both names, because a write reports the file it lands in.
func cityRootConfigEntries(prov *Provenance, cityRoot string) []string {
	names := append([]string{packFile, "packs.lock"}, conventionDiscoveryDirNames...)
	for _, src := range prov.Sources {
		if pathutil.SamePath(filepath.Dir(src), cityRoot) {
			names = append(names, filepath.Base(src))
		}
	}
	for _, name := range names {
		resolved, err := filepath.EvalSymlinks(filepath.Join(cityRoot, name))
		if err == nil && pathutil.SamePath(filepath.Dir(resolved), cityRoot) {
			names = append(names, filepath.Base(resolved))
		}
	}
	return appendUnique(nil, names...)
}

func revisionPackDir(ref, declDir, cityRoot string) (string, bool) {
	if strings.TrimSpace(ref) == "" {
		return "", false
	}
	// Watch targets name real directories, so they resolve against the disk.
	dir, err := resolvePackRef(fsys.OSFS{}, ref, declDir, cityRoot, false)
	if err != nil || strings.TrimSpace(dir) == "" {
		return "", false
	}
	return dir, true
}

// WatchDirs returns the deduplicated paths from WatchTargets.
func WatchDirs(prov *Provenance, cfg *City, cityRoot string) []string {
	targets := WatchTargets(prov, cfg, cityRoot)
	dirs := make([]string, len(targets))
	for i, target := range targets {
		dirs[i] = target.Path
	}
	return dirs
}

func tracksPackV2Imports(cfg *City) bool {
	if cfg == nil {
		return false
	}
	if len(cfg.Imports) > 0 || len(cfg.PackDirs) > 0 || len(cfg.RigPackDirs) > 0 {
		return true
	}
	for _, rig := range cfg.Rigs {
		if len(rig.Imports) > 0 {
			return true
		}
	}
	return false
}

// cityOrdersDirName is the convention folder that holds the city's own orders.
const cityOrdersDirName = "orders"

var conventionDiscoveryDirNames = []string{"agents", "commands", "doctor", "formulas", cityOrdersDirName, "template-fragments", "skills", "mcp"}

// ConventionDiscoveryDirNames returns the fixed top-level directory names
// whose contents participate in convention-based pack discovery.
func ConventionDiscoveryDirNames() []string {
	return append([]string(nil), conventionDiscoveryDirNames...)
}

func existingConventionDiscoveryDirsFS(fs fsys.FS, cityRoot string) []string {
	var dirs []string
	for _, name := range conventionDiscoveryDirNames {
		dir := filepath.Join(cityRoot, name)
		if info, err := fs.Stat(dir); err == nil && info.IsDir() {
			dirs = append(dirs, dir)
		}
	}
	return dirs
}

func existingConventionDiscoveryDirsOS(cityRoot string) []string {
	var dirs []string
	for _, name := range conventionDiscoveryDirNames {
		dir := filepath.Join(cityRoot, name)
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			dirs = append(dirs, dir)
		}
	}
	return dirs
}
