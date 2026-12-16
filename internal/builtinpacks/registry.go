// Package builtinpacks describes the packs bundled into the gc binary.
package builtinpacks

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/BurntSushi/toml"
	gascitypacks "github.com/gastownhall/gascity-packs"

	"github.com/gastownhall/gascity/examples/bd"
	"github.com/gastownhall/gascity/examples/bd/dolt"
	"github.com/gastownhall/gascity/internal/bootstrap/packs/core"
	"github.com/gastownhall/gascity/internal/fsys"
	gitutil "github.com/gastownhall/gascity/internal/git"
	"github.com/gastownhall/gascity/internal/remotesource"
)

const (
	// Repository is the canonical clone URL for bundled pack imports.
	Repository = "https://github.com/gastownhall/gascity.git"

	// PublicRepository is the wave-one public pack repository. The gc binary
	// can serve its bundled public-pack aliases from the embedded pack set
	// when the network is unavailable during init or doctor repair.
	PublicRepository = "https://github.com/gastownhall/gascity-packs.git"

	// SyntheticCacheNamespace separates bundled synthetic repo caches from
	// ordinary git checkouts that point at the same repository and commit.
	SyntheticCacheNamespace = "bundled-synthetic-v1"

	// canonicalBrowseRef is the branch ref embedded in the dereferenceable
	// GitHub tree URLs CanonicalImportSource authors. It is the browse ref
	// only — the exact pinned commit travels in the import's version field —
	// and matches the ref the public gascity-packs tree sources use.
	canonicalBrowseRef = "main"

	syntheticMarkerFile = ".gc-bundled-pack-cache.toml"
)

// Pack describes a bundled pack and its canonical import source. Bundled
// sources resolve to the pack content embedded in the running gc binary.
type Pack struct {
	Name    string
	Subpath string
	FS      fs.FS
}

// All returns every pack bundled with gc in deterministic order.
//
// The gastown content comes from the gascity-packs Go module (the
// registry repository), not a checked-in copy; its Subpath is retained
// only so legacy gascity.git//examples/... import sources keep resolving
// from the bundled synthetic cache. The canonical gastown source is the
// public gascity-packs one.
func All() []Pack {
	return []Pack{
		{Name: "core", Subpath: "internal/bootstrap/packs/core", FS: core.PackFS},
		{Name: "bd", Subpath: "examples/bd", FS: bd.PackFS},
		{Name: "dolt", Subpath: "examples/bd/dolt", FS: dolt.PackFS},
		{Name: "gastown", Subpath: "examples/gastown/packs/gastown", FS: gascitypacks.Gastown()},
		// The gascity planning pack never lived in gascity.git: it is
		// public-registry-only (empty Subpath), served solely through the
		// PublicRepository alias.
		{Name: "gascity", Subpath: "", FS: gascitypacks.Gascity()},
	}
}

// Source returns the canonical remote import source for a bundled pack.
// Packs that never lived in gascity.git (empty Subpath) are addressed by
// their public registry source.
func Source(name string) (string, bool) {
	pack, ok := ByName(name)
	if !ok {
		return "", false
	}
	if pack.Subpath == "" {
		publicSubpath, ok := publicSubpathForPack(pack.Name)
		if !ok {
			return "", false
		}
		return PublicRepository + "//" + publicSubpath, true
	}
	return Repository + "//" + pack.Subpath, true
}

// CanonicalImportSource returns the source spelling gc writes for NEW
// imports of a bundled pack: a dereferenceable GitHub tree URL pinned to the
// canonical browse ref, matching the authored form documented for
// Import.Source and the form "gc import add" expects. Packs published in the
// public gascity-packs repository resolve to its tree URL (identical to the
// config.PublicGastownPackSource / config.PublicGascityPackSource
// constants); the remaining bundled packs resolve to the gascity.git tree
// URL. The //subpath spelling returned by Source stays the internal
// recognition/cache form; only the authored text changes.
//
// Resolution treats both spellings identically (remotesource.Parse and
// IsSource normalize tree URLs and //subpath forms to the same clone URL +
// subpath), so this only affects how the source reads in pack.toml. The
// FormatGitHubTreeSource fallback to Source keeps a non-GitHub bundled
// repository (should one ever be added) authorable.
func CanonicalImportSource(name string) (string, bool) {
	// Resolve registry identity first: generation must stay tied to an
	// actually-bundled pack, so an unregistered name returns ok=false even
	// if it happens to match publicSubpathForPack (which keys off the name
	// string, not the registry).
	pack, ok := ByName(name)
	if !ok {
		return "", false
	}
	if publicSubpath, ok := publicSubpathForPack(pack.Name); ok {
		if tree, ok := remotesource.FormatGitHubTreeSource(PublicRepository, canonicalBrowseRef, publicSubpath); ok {
			return tree, true
		}
		return PublicRepository + "//" + publicSubpath, true
	}
	if pack.Subpath != "" {
		if tree, ok := remotesource.FormatGitHubTreeSource(Repository, canonicalBrowseRef, pack.Subpath); ok {
			return tree, true
		}
	}
	return Source(name)
}

// MustSource returns the canonical remote import source for a bundled pack.
func MustSource(name string) string {
	source, ok := Source(name)
	if !ok {
		panic("unknown bundled pack " + name)
	}
	return source
}

// ByName returns the bundled pack for name.
func ByName(name string) (Pack, bool) {
	for _, pack := range All() {
		if pack.Name == name {
			return pack, true
		}
	}
	return Pack{}, false
}

// SourceLayout reports the bundled pack name and repository a source
// addresses, normalizing source spellings (tree URLs, //subpath forms)
// the same way IsSource does.
//
// A registered nested subpack (see bundledSubpacks) reports its OWN name,
// never its parent's: callers that ask "is this the gascity pack?" must keep
// answering no for gascity/roles. Callers that need the canonical pin a
// subpack shares with its parent use PinnedWith.
func SourceLayout(source string) (name, repository string, ok bool) {
	normalizedRepo, subpath := splitSource(source)
	for _, layout := range syntheticPackLayouts() {
		if normalizedRepo == layout.Repository && subpath == layout.Subpath {
			return layout.Pack.Name, layout.Repository, true
		}
	}
	for _, layout := range subpackLayouts() {
		if normalizedRepo == layout.Repository && subpath == layout.Subpath {
			return layout.Name, layout.Repository, true
		}
	}
	return "", "", false
}

// NameForSource reports the bundled pack addressed by source. A registered
// nested subpack reports its own name (see SourceLayout).
func NameForSource(source string) (string, bool) {
	name, _, ok := SourceLayout(source)
	return name, ok
}

// bundledSubpack is a pack that lives at a fixed nested path inside a bundled
// pack's tree, such as gascity-packs//gascity/roles inside the gascity pack.
//
// It is recognized by source identity only. It is not a layout: its files are
// already part of the parent's embedded tree, so the parent's materialization
// writes them, the parent's manifest validates them and the parent's content
// hash covers them. Recognizing it therefore adds no files, no cache
// directory (RepoCacheKey strips the subpath, so it shares the parent's
// synthetic cache) and no content-hash change. It is not a bundled pack name
// either: All, ByName, Source and CanonicalImportSource do not know it, so a
// bare "--include gc-roles" still does not resolve.
//
// Only an explicitly registered subpack is bundled. Other paths under a
// bundled pack (gascity/formulas, gascity/roles/agents, ...) are not packs and
// keep the ordinary remote-import path.
type bundledSubpack struct {
	// Name is the identity SourceLayout reports: the subpack's own
	// [pack].name.
	Name string
	// Parent is the bundled pack whose embedded tree contains the subpack and
	// whose canonical pin it shares.
	Parent string
	// Dir is the subpack's directory relative to the parent pack root.
	Dir string
}

// bundledSubpacks lists the registered nested subpacks, in a fixed order.
func bundledSubpacks() []bundledSubpack {
	return []bundledSubpack{
		// The providerless, rig-scoped role agents the gascity formulas route
		// to (config.PublicGascityRolesPackSource): the gascity template's
		// default rig import. Released, pinned and embedded with the gascity
		// pack (ga-73eoo).
		{Name: "gc-roles", Parent: "gascity", Dir: "roles"},
	}
}

// subpackLayout is a bundledSubpack placed in one of its parent's
// repositories.
type subpackLayout struct {
	Repository string
	Subpath    string
	Name       string
	Parent     string
}

// subpackLayouts places every registered subpack under each of its parent's
// synthetic layouts. A parent with several layouts (a legacy gascity.git
// subpath and a public one) yields one entry per layout.
func subpackLayouts() []subpackLayout {
	var out []subpackLayout
	for _, sub := range bundledSubpacks() {
		for _, layout := range syntheticPackLayouts() {
			if layout.Pack.Name != sub.Parent || layout.Subpath == "" {
				continue
			}
			out = append(out, subpackLayout{
				Repository: layout.Repository,
				Subpath:    path.Join(layout.Subpath, sub.Dir),
				Name:       sub.Name,
				Parent:     sub.Parent,
			})
		}
	}
	return out
}

// PinnedWith returns the bundled pack whose canonical pin a name reported by
// SourceLayout follows: a registered nested subpack follows its parent, and
// every other name itself. A subpack is released inside its parent's tree, so
// its only embedded content is the parent's, at the parent's pin.
func PinnedWith(name string) string {
	for _, sub := range bundledSubpacks() {
		if sub.Name == name {
			return sub.Parent
		}
	}
	return name
}

type syntheticPackLayout struct {
	Repository string
	Subpath    string
	Pack       Pack
}

func syntheticPackLayouts() []syntheticPackLayout {
	packs := All()
	layouts := make([]syntheticPackLayout, 0, len(packs)+3)
	for _, pack := range packs {
		if pack.Subpath != "" {
			layouts = append(layouts, syntheticPackLayout{
				Repository: Repository,
				Subpath:    pack.Subpath,
				Pack:       pack,
			})
		}
		for _, legacySubpath := range legacySubpathsForPack(pack.Name) {
			layouts = append(layouts, syntheticPackLayout{
				Repository: Repository,
				Subpath:    legacySubpath,
				Pack:       pack,
			})
		}
		if publicSubpath, ok := publicSubpathForPack(pack.Name); ok {
			layouts = append(layouts, syntheticPackLayout{
				Repository: PublicRepository,
				Subpath:    publicSubpath,
				Pack:       pack,
			})
		}
	}
	return layouts
}

// KnownRepository reports whether repository is one of the two repositories
// whose layouts this binary can materialize.
func KnownRepository(repository string) bool {
	return repository == Repository || repository == PublicRepository
}

// layoutsForRepository returns only the layouts addressable from repository's
// cache directory.
//
// A cache directory is keyed on the normalized clone URL with the subpath
// stripped (config.RepoCacheKey), and every import resolves to
// <cache>/<subpath> — never the cache root. So a gascity.git cache directory
// can only ever serve gascity.git subpaths, and the public-repository layouts
// materialized alongside them were unreachable: dead weight that was written to
// disk and then byte-compared on every readiness pass.
func layoutsForRepository(repository string) []syntheticPackLayout {
	all := syntheticPackLayouts()
	scoped := make([]syntheticPackLayout, 0, len(all))
	for _, layout := range all {
		if layout.Repository == repository {
			scoped = append(scoped, layout)
		}
	}
	return scoped
}

func legacySubpathsForPack(name string) []string {
	switch name {
	case "dolt":
		return []string{"examples/dolt"}
	default:
		return nil
	}
}

func publicSubpathForPack(name string) (string, bool) {
	switch name {
	case "gastown", "gascity":
		return name, true
	default:
		return "", false
	}
}

// IsSource reports whether source addresses one of gc's bundled packs.
func IsSource(source string) bool {
	_, ok := NameForSource(source)
	return ok
}

// MaterializeSyntheticRepo writes the running binary's bundled pack tree to dst
// as a synthetic repository cache for commit. Callers pass only a source's
// CANONICAL pin commit (config.IsBundledSourceAtCanonicalPin gates every
// production call site — any other commit on a bundled source is fetched
// from git for real); the marker content hash is what binds the cache to
// the current binary content. The cache is repo-shaped so relative
// imports between bundled pack subpaths resolve like a real checkout. Callers
// must hold any repo-cache write lock for dst and pass only a disposable cache
// directory; existing contents are removed unconditionally before writing.
func MaterializeSyntheticRepo(dst, repository, commit string) error {
	if strings.TrimSpace(commit) == "" {
		return fmt.Errorf("commit is required")
	}
	if !KnownRepository(repository) {
		return fmt.Errorf("unknown bundled pack repository %q", repository)
	}
	if err := validateSyntheticDestination(dst); err != nil {
		return err
	}
	if err := os.RemoveAll(dst); err != nil {
		return fmt.Errorf("removing stale bundled pack cache %q: %w", dst, err)
	}
	for _, layout := range layoutsForRepository(repository) {
		target := filepath.Join(dst, filepath.FromSlash(layout.Subpath))
		if err := materializeFS(layout.Pack.FS, target); err != nil {
			return fmt.Errorf("materializing bundled pack %q at %s: %w", layout.Pack.Name, layout.Subpath, err)
		}
	}
	hash, err := SyntheticContentHash()
	if err != nil {
		return err
	}
	marker := syntheticMarker{
		Schema:      syntheticMarkerSchema,
		Repository:  repository,
		Commit:      commit,
		ContentHash: hash,
	}
	data, err := toml.Marshal(marker)
	if err != nil {
		return fmt.Errorf("marshaling bundled pack cache marker: %w", err)
	}
	if err := fsys.WriteFileAtomic(fsys.OSFS{}, filepath.Join(dst, syntheticMarkerFile), data, 0o644); err != nil {
		return fmt.Errorf("writing bundled pack cache marker: %w", err)
	}
	return nil
}

// ValidateHistoricalSyntheticRepo checks an existing bundled cache's marker
// against its content-addressed directory, including the historical binary's
// content hash and marker schema. It preserves the marker-only resolution
// contract of ValidateSyntheticRepoFast without requiring the current binary's
// content. Callers must separately authorize the historical path from persisted
// workflow provenance. The boolean reports whether a synthetic marker exists.
func ValidateHistoricalSyntheticRepo(dir string) (bool, error) {
	data, err := os.ReadFile(filepath.Join(dir, syntheticMarkerFile))
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return true, fmt.Errorf("reading historical bundled cache marker: %w", err)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return true, err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return true, fmt.Errorf("historical bundled cache %q is not a canonical directory", dir)
	}
	var marker syntheticMarker
	if _, err := toml.Decode(string(data), &marker); err != nil {
		return true, fmt.Errorf("parsing historical bundled cache marker: %w", err)
	}
	if marker.Schema != syntheticMarkerSchema || !KnownRepository(marker.Repository) {
		return true, fmt.Errorf("historical bundled cache %q has an unsupported identity", dir)
	}
	commit, commitErr := hex.DecodeString(marker.Commit)
	rawHash, prefixed := strings.CutPrefix(marker.ContentHash, "sha256:")
	content, contentErr := hex.DecodeString(rawHash)
	if commitErr != nil || (len(commit) != 20 && len(commit) != 32) || !prefixed || contentErr != nil || len(content) != sha256.Size {
		return true, fmt.Errorf("historical bundled cache %q has an invalid commit or content hash", dir)
	}
	component := fmt.Sprintf("%s+schema%d", marker.ContentHash, marker.Schema)
	// Both accepted URL spellings normalize to the same marker repository,
	// while the cache address preserves the clone URL's optional .git suffix.
	for _, source := range []string{marker.Repository, strings.TrimSuffix(marker.Repository, ".git")} {
		identity := SyntheticCacheNamespace + "\x00" + source + "\x00" + marker.Commit + "\x00" + component
		key := fmt.Sprintf("%x", sha256.Sum256([]byte(identity)))
		if filepath.Base(dir) == key {
			return true, nil
		}
	}
	return true, fmt.Errorf("historical bundled cache %q does not match its marker address", dir)
}

// ValidateSyntheticRepoFast verifies that dir is a synthetic bundled-pack cache
// for the current binary content and the source's canonical pin commit without
// walking the materialized file set. It is the resolution-path variant: callers
// on the hot pack-resolution path use it to gate cache hits cheaply. Full
// file-set and file-content integrity is verified only by ValidateSyntheticRepo
// and ValidateSyntheticRepoStamped.
func ValidateSyntheticRepoFast(dir, repository, commit string) error {
	_, err := checkSyntheticMarker(dir, repository, commit)
	return err
}

// ValidateSyntheticRepo verifies that dir is a synthetic bundled-pack cache
// created for the current binary content and the source's canonical pin
// commit (the only commit production callers materialize).
//
// It always runs the full check: a walk of the whole tree against the allowed
// file set, and a mode check and byte compare of every expected file. It is the
// variant for repair and inspection, which must not take an earlier verdict's
// word. A passing check records a verdict that ValidateSyntheticRepoStamped
// reuses; a failing one withdraws any verdict recorded for dir.
func ValidateSyntheticRepo(dir, repository, commit string) error {
	return validateSyntheticRepo(dir, repository, commit, false)
}

// ValidateSyntheticRepoStamped verifies dir exactly as ValidateSyntheticRepo
// does, but skips the full check while the tree's stat stamp still matches the
// one a passing full check recorded, in this process or (where the platform
// gives a change time) in an earlier one, through a receipt beside dir.
//
// It is the variant for the read path, which asks this question in every
// process and several times in one. The marker checks run every time. The stamp
// lstats every expected file and directory and reads no directory and no file
// content, and any edit, chmod, deletion, or added entry moves it; see
// syntheticTreeReceipt.
func ValidateSyntheticRepoStamped(dir, repository, commit string) error {
	return validateSyntheticRepo(dir, repository, commit, true)
}

func validateSyntheticRepo(dir, repository, commit string, reuseVerdict bool) error {
	marker, err := checkSyntheticMarker(dir, repository, commit)
	if err != nil {
		return err
	}
	// The stamp is taken before the tree is read. A write racing the full check
	// can then only leave a stamp that no longer matches the tree, which costs
	// one more full check; it can never make a stamp vouch for bytes the check
	// did not see.
	receipt, durable, stampErr := syntheticTreeReceipt(dir, repository, marker)
	if reuseVerdict && stampErr == nil && syntheticRepoVerified(dir, receipt, durable) {
		return nil
	}
	syntheticRepoFullChecks.Add(1)
	if err := validateSyntheticRepoTree(dir, repository); err != nil {
		if revokeErr := revokeSyntheticVerification(dir); revokeErr != nil {
			return errors.Join(err, revokeErr)
		}
		return err
	}
	if stampErr == nil {
		recordSyntheticVerification(dir, receipt, durable)
	}
	return nil
}

// checkSyntheticMarker verifies dir's root and marker: a real directory whose
// marker names the caller's repository and commit and the running binary's
// content hash. It reads the marker and nothing else in the tree.
func checkSyntheticMarker(dir, repository, commit string) (syntheticMarker, error) {
	info, err := os.Lstat(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return syntheticMarker{}, fmt.Errorf("missing bundled pack cache marker")
		}
		return syntheticMarker{}, fmt.Errorf("checking bundled pack cache root: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return syntheticMarker{}, fmt.Errorf("bundled pack cache root %q is a symlink", dir)
	}
	if !info.IsDir() {
		return syntheticMarker{}, fmt.Errorf("bundled pack cache root %q is not a directory", dir)
	}
	data, err := os.ReadFile(filepath.Join(dir, syntheticMarkerFile))
	if err != nil {
		if os.IsNotExist(err) {
			return syntheticMarker{}, fmt.Errorf("missing bundled pack cache marker")
		}
		return syntheticMarker{}, fmt.Errorf("reading bundled pack cache marker: %w", err)
	}
	var marker syntheticMarker
	if _, err := toml.Decode(string(data), &marker); err != nil {
		return syntheticMarker{}, fmt.Errorf("parsing bundled pack cache marker: %w", err)
	}
	if !KnownRepository(repository) {
		// The fast variant never consults the layout set, so an unknown
		// repository would be accepted on the marker fields alone; and for the
		// full check it collapses the layout set to empty, so the allowed-path
		// set is just the marker and the per-pack compare loop never runs — a
		// directory holding nothing but a well-formed marker would validate.
		// MaterializeSyntheticRepo has always rejected this on the write side;
		// the read side must match.
		return syntheticMarker{}, fmt.Errorf("unknown bundled pack repository %q", repository)
	}
	if marker.Schema != syntheticMarkerSchema {
		return syntheticMarker{}, fmt.Errorf("unsupported bundled pack cache marker schema %d", marker.Schema)
	}
	// The caller supplies the repository it resolved this cache directory for,
	// exactly as it supplies the commit. Trusting the marker's own value instead
	// would leave a cache materialized for the wrong repository validating
	// cleanly and then failing later at import resolution.
	if marker.Repository != repository {
		return syntheticMarker{}, fmt.Errorf("bundled pack cache repository %q does not match %q", marker.Repository, repository)
	}
	if !gitutil.SameCommit(marker.Commit, commit) {
		return syntheticMarker{}, fmt.Errorf("bundled pack cache commit %q does not match %q", marker.Commit, commit)
	}
	wantHash, err := syntheticContentHashOnce()
	if err != nil {
		return syntheticMarker{}, err
	}
	if marker.ContentHash != wantHash {
		return syntheticMarker{}, fmt.Errorf("bundled pack cache content hash %q does not match current binary %q", marker.ContentHash, wantHash)
	}
	return marker, nil
}

// validateSyntheticRepoTree is the full check of a cache whose marker already
// passed: the file-set walk, then every pack's files.
func validateSyntheticRepoTree(dir, repository string) error {
	if err := validateSyntheticRepoFileSet(dir, repository); err != nil {
		return err
	}
	for _, layout := range layoutsForRepository(repository) {
		if err := validatePackFiles(layout.Pack, filepath.Join(dir, filepath.FromSlash(layout.Subpath))); err != nil {
			return err
		}
	}
	return nil
}

// MaterializedFileMode returns the filesystem mode used for bundled pack files
// when they are materialized from embed.FS.
func MaterializedFileMode(path string) os.FileMode {
	for _, suffix := range []string{".sh", ".py", ".bash"} {
		if strings.HasSuffix(path, suffix) {
			return 0o755
		}
	}
	return 0o644
}

// SyntheticContentHash returns a stable hash of all bundled pack file content
// and modes.
func SyntheticContentHash() (string, error) {
	var entries []string
	for _, layout := range syntheticPackLayouts() {
		pack := layout.Pack
		manifest, err := manifestForPack(pack)
		if err != nil {
			return "", fmt.Errorf("hashing bundled pack %q: %w", pack.Name, err)
		}
		paths := make([]string, 0, len(manifest))
		for rel := range manifest {
			paths = append(paths, rel)
		}
		sort.Strings(paths)
		for _, rel := range paths {
			file := manifest[rel]
			sum := sha256.Sum256(file.data)
			entries = append(entries, fmt.Sprintf("%s/%s %04o %x", layout.Subpath, rel, file.perm.Perm(), sum[:]))
		}
	}
	sort.Strings(entries)
	sum := sha256.Sum256([]byte(strings.Join(entries, "\n")))
	return fmt.Sprintf("sha256:%x", sum[:]), nil
}

// syntheticContentHashOnce memoizes SyntheticContentHash. The hash derives
// entirely from embedded pack data, so it is identical for the life of the
// process and is computed at most once.
var syntheticContentHashOnce = sync.OnceValues(SyntheticContentHash)

// SyntheticCacheKeyComponent returns the running binary's bundled-pack content
// hash for inclusion in the synthetic repo cache key, binding each cache
// directory to the binary content that materialized it. Two gc binaries with
// different embedded pack content therefore resolve to different cache
// directories instead of overwriting one shared marker — the citywide
// "bundled pack cache content hash does not match current binary" wedge that
// recurs whenever a deploy leaves two binary versions running side by side.
//
// The marker SCHEMA is folded in for the same reason. A schema change alters
// the on-disk layout a binary expects without altering the embedded content that
// produced it, so two generations would otherwise share one directory and each
// reject the other's marker — re-materializing the whole tree on every
// invocation, in both directions, for as long as the rollout lasted. Binding the
// key to the schema costs one materialization per generation instead, which is
// what this mechanism already does for a content change.
//
// It returns "" only when the embedded pack set cannot be hashed, which is a
// build-integrity failure that MaterializeSyntheticRepo and ValidateSyntheticRepo
// surface with full context on the next cache operation. Callers fold the
// component into the key only when non-empty, degrading to the legacy
// (content-independent) key rather than failing to resolve a path; this keeps
// the pure cache-key function panic-free without hiding a genuinely broken
// binary.
func SyntheticCacheKeyComponent() string {
	hash, err := syntheticContentHashOnce()
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%s+schema%d", hash, syntheticMarkerSchema)
}

// syntheticMarkerSchema is the marker format version. Schema 1 markers recorded
// a hardcoded repository and a cache holding every repository's layouts; they
// are rejected so the cache re-materializes scoped to its own repository. That
// is the ordinary self-heal path, not a migration.
const syntheticMarkerSchema = 2

type syntheticMarker struct {
	Schema      int    `toml:"schema"`
	Repository  string `toml:"repository"`
	Commit      string `toml:"commit"`
	ContentHash string `toml:"content_hash"`
}

type fileEntry struct {
	data []byte
	perm os.FileMode
}

func materializeFS(src fs.FS, dst string) error {
	manifest, err := manifestForFS(src)
	if err != nil {
		return err
	}
	for rel, file := range manifest {
		target := filepath.Join(dst, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		if err := fsys.WriteFileIfContentOrModeChangedAtomic(fsys.OSFS{}, target, file.data, file.perm); err != nil {
			return err
		}
	}
	return nil
}

// validatePackFiles verifies a materialized pack against the embedded manifest:
// every expected file present, with the expected mode and content. It reads
// every file on every call; skipping a check of an unchanged cache is the stat
// stamp's job (ValidateSyntheticRepoStamped), never this function's, so the
// full check stays full.
//
// It does not walk dst looking for unexpected files. validateSyntheticRepoFileSet
// already walks the whole cache once against the union of that repository's
// layout manifests, and that union check strictly subsumes a per-pack one:
// ValidateSyntheticRepo calls validatePackFiles for exactly the layouts the
// union is built from, so a file unexpected for its own pack is absent from the
// union too. Keeping both meant about nine traversals of the same tree per call.
func validatePackFiles(pack Pack, dst string) error {
	manifest, err := manifestForPack(pack)
	if err != nil {
		return fmt.Errorf("reading bundled pack %q manifest: %w", pack.Name, err)
	}
	rels := make([]string, 0, len(manifest))
	for rel := range manifest {
		rels = append(rels, rel)
	}
	sort.Strings(rels)

	for _, rel := range rels {
		want := manifest[rel]
		target := filepath.Join(dst, filepath.FromSlash(rel))
		info, err := os.Lstat(target)
		if err != nil {
			return fmt.Errorf("checking bundled pack cache %q file %s: %w", pack.Name, rel, err)
		}
		if !info.Mode().IsRegular() || info.Mode().Perm() != want.perm.Perm() {
			return fmt.Errorf("bundled pack cache %q file %s has mode %s, expected %s", pack.Name, rel, info.Mode().Perm(), want.perm.Perm())
		}
	}
	for _, rel := range rels {
		target := filepath.Join(dst, filepath.FromSlash(rel))
		got, err := os.ReadFile(target)
		if err != nil {
			return fmt.Errorf("reading bundled pack cache %q file %s: %w", pack.Name, rel, err)
		}
		if !bytes.Equal(got, manifest[rel].data) {
			return fmt.Errorf("bundled pack cache %q file %s content differs from current binary", pack.Name, rel)
		}
	}
	return nil
}

func validateSyntheticRepoFileSet(dir, repository string) error {
	allowedFiles, allowedDirs, err := syntheticRepoAllowedPaths(repository)
	if err != nil {
		return err
	}
	firstUnexpectedDir := ""
	if err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == dir {
			return nil
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("bundled pack cache contains symlink %s", rel)
		}
		if entry.IsDir() {
			if _, ok := allowedDirs[rel]; ok {
				return nil
			}
			if firstUnexpectedDir == "" {
				firstUnexpectedDir = rel
			}
			return nil
		}
		if _, ok := allowedFiles[rel]; ok {
			return nil
		}
		return fmt.Errorf("bundled pack cache contains unexpected file %s", rel)
	}); err != nil {
		return fmt.Errorf("validating bundled pack cache file set: %w", err)
	}
	if firstUnexpectedDir != "" {
		return fmt.Errorf("validating bundled pack cache file set: bundled pack cache contains unexpected directory %s", firstUnexpectedDir)
	}
	return nil
}

// syntheticRepoAllowedPaths returns the file and directory sets a materialized
// synthetic repo for repository may contain.
//
// The set is scoped to one repository. A cache directory is keyed on the
// normalized clone URL with the subpath stripped, and imports resolve to
// <cache>/<subpath> rather than the cache root, so a cache for one repository
// can only ever serve that repository's subpaths. Admitting another
// repository's layouts here would widen the allowed set to paths this cache can
// never legitimately contain.
//
// A repository's set derives entirely from content embedded in the running
// binary, so it is memoized for the process lifetime the same way manifestCache
// memoizes the per-pack manifests it is built from. Rebuilding it per call
// re-walked every bundled pack's embed.FS on every config load. Callers must
// treat the returned maps as read-only.
func syntheticRepoAllowedPaths(repository string) (map[string]struct{}, map[string]struct{}, error) {
	if !KnownRepository(repository) {
		// Not memoized, so the memo's key set stays bounded by the repositories
		// this binary embeds layouts for. An unknown repository yields the
		// marker-only set, which is why ValidateSyntheticRepo rejects it before
		// reaching here rather than relying on this set to be non-empty.
		return computeSyntheticRepoAllowedPaths(repository)
	}
	if cached, ok := syntheticRepoAllowedPathsCache.Load(repository); ok {
		sets := cached.(syntheticRepoPathSets)
		return sets.files, sets.dirs, sets.err
	}
	files, dirs, err := computeSyntheticRepoAllowedPaths(repository)
	syntheticRepoAllowedPathsCache.Store(repository, syntheticRepoPathSets{files: files, dirs: dirs, err: err})
	return files, dirs, err
}

// syntheticRepoAllowedPathsCache memoizes the allowed-path sets by repository.
// Entries are read-only once stored.
var syntheticRepoAllowedPathsCache sync.Map

type syntheticRepoPathSets struct {
	files map[string]struct{}
	dirs  map[string]struct{}
	err   error
}

func computeSyntheticRepoAllowedPaths(repository string) (map[string]struct{}, map[string]struct{}, error) {
	files := map[string]struct{}{syntheticMarkerFile: {}}
	dirs := make(map[string]struct{})
	for _, layout := range layoutsForRepository(repository) {
		subpath := filepath.ToSlash(layout.Subpath)
		manifest, err := manifestForPack(layout.Pack)
		if err != nil {
			return nil, nil, fmt.Errorf("reading bundled pack %q manifest: %w", layout.Pack.Name, err)
		}
		for rel := range manifest {
			full := path.Join(subpath, rel)
			files[full] = struct{}{}
			for dir := path.Dir(full); dir != "." && dir != "/"; dir = path.Dir(dir) {
				dirs[dir] = struct{}{}
			}
		}
	}
	return files, dirs, nil
}

// manifestCache memoizes per-pack manifests by pack name. A pack's manifest is a
// pure function of content embedded in the running binary, so it cannot change
// within a process. Rebuilding it re-read every bundled file on every call.
// Entries are read-only once stored.
var manifestCache sync.Map

type syntheticManifestResult struct {
	manifest map[string]fileEntry
	err      error
}

// manifestForPack returns the memoized manifest for a bundled pack.
func manifestForPack(pack Pack) (map[string]fileEntry, error) {
	if cached, ok := manifestCache.Load(pack.Name); ok {
		entry := cached.(syntheticManifestResult)
		return entry.manifest, entry.err
	}
	manifest, err := manifestForFS(pack.FS)
	manifestCache.Store(pack.Name, syntheticManifestResult{manifest: manifest, err: err})
	return manifest, err
}

func manifestForFS(src fs.FS) (map[string]fileEntry, error) {
	manifest := make(map[string]fileEntry)
	if err := fs.WalkDir(src, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		data, err := fs.ReadFile(src, path)
		if err != nil {
			return fmt.Errorf("reading %s: %w", path, err)
		}
		manifest[filepath.ToSlash(path)] = fileEntry{
			data: data,
			perm: MaterializedFileMode(path),
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if len(manifest) == 0 {
		return nil, fmt.Errorf("bundled pack manifest is empty")
	}
	if _, ok := manifest["pack.toml"]; !ok {
		return nil, fmt.Errorf("bundled pack manifest is missing pack.toml")
	}
	return manifest, nil
}

// RepositoryForSource reports the bundled-pack repository that source's clone
// URL normalizes to, and whether it is one this binary can materialize.
//
// It answers only "which cache directory does this belong to". The subpath is
// deliberately ignored, so ok is true for any subpath under a known repository,
// including one that addresses no bundled pack. Whether source actually names a
// bundled pack layout is a separate question, answered by IsSource /
// SourceLayout; callers that need both gate on both.
//
// Callers pair it with a cache directory: the directory is keyed on the same
// normalized clone URL, so the repository is what scopes which layouts that
// directory may hold.
func RepositoryForSource(source string) (string, bool) {
	repository, _ := splitSource(source)
	if !KnownRepository(repository) {
		return "", false
	}
	return repository, true
}

func splitSource(source string) (repository, subpath string) {
	parsed := remotesource.Parse(source)
	return normalizeRepository(parsed.CloneURL), strings.Trim(parsed.Subpath, "/")
}

func normalizeRepository(repo string) string {
	repo = strings.TrimRight(strings.TrimSpace(repo), "/")
	if strings.HasPrefix(repo, "github.com/") {
		repo = "https://" + repo
	}
	if repo == "https://github.com/gastownhall/gascity" {
		return Repository
	}
	if repo == "https://github.com/gastownhall/gascity-packs" {
		return PublicRepository
	}
	return repo
}

func validateSyntheticDestination(dst string) error {
	if strings.TrimSpace(dst) == "" {
		return fmt.Errorf("refusing to materialize synthetic repo to unsafe path %q", dst)
	}
	clean := filepath.Clean(dst)
	root := filepath.VolumeName(clean) + string(filepath.Separator)
	if clean == "." || clean == root {
		return fmt.Errorf("refusing to materialize synthetic repo to unsafe path %q", dst)
	}
	return nil
}
