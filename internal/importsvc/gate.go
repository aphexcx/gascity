package importsvc

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/packman"
	"github.com/gastownhall/gascity/internal/reloadcheck"
)

// The add composes the city as it would be after the import, in memory over
// the city's real files, and loads it the way the running city's reload does
// before anything is written. These are the add's own refusals.
var (
	// ErrDoesNotLoad means the city would not load with the import: the load
	// fails, a reload check refuses it, or (with Deps.NoNewWarnings) it adds a
	// warning the city does not carry today. Nothing is written. HTTP: 422.
	ErrDoesNotLoad = errors.New("the city does not load with this import")
	// ErrChangesOtherPacks means the rebuilt packs.lock changes, drops or adds
	// an entry other than the new import's own, or the state between the
	// lock write and the table write loads differently from the city today.
	// Nothing is written. HTTP: 409.
	ErrChangesOtherPacks = errors.New("the import changes other packs")
	// ErrFetchFailed means resolving or fetching the import's lock closure
	// failed. HTTP: 502.
	ErrFetchFailed = errors.New("import fetch failed")
	// ErrBusy means another add or remove held the city past Deps.LockWait.
	// HTTP: 409.
	ErrBusy = errors.New("another import is in progress for this city")
	// ErrCityNotLoading means the city does not load as it is, before the
	// add, so there is no baseline to check the add against. It is wrapped
	// with ErrScopeLoad. HTTP: 409.
	ErrCityNotLoading = errors.New("the city does not load as it is")
)

// AddOutcome is the one result an add ends with. The words are a contract:
// callers print them and map them to exit codes.
type AddOutcome string

// The add's results.
const (
	OutcomeInstalled         AddOutcome = "installed"
	OutcomeAlreadyInstalled  AddOutcome = "already-installed"
	OutcomeNameTaken         AddOutcome = "name-taken"
	OutcomeDoesNotLoad       AddOutcome = "does-not-load"
	OutcomeChangesOtherPacks AddOutcome = "changes-other-packs"
	OutcomeFetchFailed       AddOutcome = "fetch-failed"
	OutcomeBusy              AddOutcome = "busy"
	OutcomeFailed            AddOutcome = "failed"
)

// AddOutcomes lists every result word.
func AddOutcomes() []AddOutcome {
	return []AddOutcome{
		OutcomeInstalled, OutcomeAlreadyInstalled, OutcomeNameTaken, OutcomeDoesNotLoad,
		OutcomeChangesOtherPacks, OutcomeFetchFailed, OutcomeBusy, OutcomeFailed,
	}
}

// Outcome classifies what AddImportWith returned.
func Outcome(res *AddResult, err error) AddOutcome {
	switch {
	case err == nil && res != nil && res.AlreadyInstalled:
		return OutcomeAlreadyInstalled
	case err == nil:
		return OutcomeInstalled
	case errors.Is(err, ErrBusy):
		return OutcomeBusy
	case errors.Is(err, ErrInvalidSource), errors.Is(err, ErrScopeLoad),
		errors.Is(err, ErrNameDerive), errors.Is(err, ErrReservedPrefix):
		return OutcomeFailed
	case errors.Is(err, ErrImportExists):
		return OutcomeNameTaken
	case errors.Is(err, ErrDoesNotLoad):
		return OutcomeDoesNotLoad
	case errors.Is(err, ErrChangesOtherPacks):
		return OutcomeChangesOtherPacks
	case errors.Is(err, ErrVersionResolveFailed), errors.Is(err, ErrFetchFailed):
		return OutcomeFetchFailed
	default:
		return OutcomeFailed
	}
}

func (d Deps) lockWait() time.Duration {
	if d.LockWait > 0 {
		return d.LockWait
	}
	return DefaultLockWait
}

// Package defaults for the gate's seams; vars so importsvc's own tests can stub
// them, as they stub the packman seams.
var (
	defaultLoadCity       = loadCityPlain
	defaultValidateCaches = config.ValidatePresentRemoteCachesFS
)

func (d Deps) loadCity() func(fsys.FS, string) (*config.City, []string, error) {
	if d.LoadCity != nil {
		return d.LoadCity
	}
	return defaultLoadCity
}

// loadCityPlain composes city.toml with every pack, as config.LoadWithIncludes
// does. Callers that run inside a gc binary pass the reload's own loader.
func loadCityPlain(fs fsys.FS, cityPath string) (*config.City, []string, error) {
	cfg, prov, err := config.LoadWithIncludes(fs, filepath.Join(cityPath, "city.toml"))
	if err != nil {
		return nil, nil, err
	}
	return cfg, prov.Warnings, nil
}

func (d Deps) validateCaches() func(fsys.FS, string) error {
	if d.ValidateCaches != nil {
		return d.ValidateCaches
	}
	return defaultValidateCaches
}

func (d Deps) importClosure() func(string, config.Import, *packman.Lockfile) (map[string]struct{}, error) {
	if d.ImportClosure != nil {
		return d.ImportClosure
	}
	return lockClosureSources
}

// lockClosureSources is the set of lock sources the import reaches through
// lock alone: its own source and its nested imports.
func lockClosureSources(cityPath string, imp config.Import, lock *packman.Lockfile) (map[string]struct{}, error) {
	closure, err := packman.LockClosure(cityPath, map[string]config.Import{"import": imp}, lock)
	if err != nil {
		return nil, err
	}
	out := make(map[string]struct{}, len(closure.Packs))
	for source := range closure.Packs {
		out[source] = struct{}{}
	}
	return out, nil
}

// boundImport is the binding name already has in the scope the add targets.
type boundImport struct {
	imp config.Import
	// cityOwned marks a city.toml [imports] override, which owns the
	// effective root binding over pack.toml.
	cityOwned bool
}

// findBoundImport returns the binding name already has in the scope the add
// targets, if any.
func findBoundImport(fs fsys.FS, cityPath, name string, scope *importScopeState) (boundImport, bool, error) {
	if scope.isRootPackScope() {
		overrides, err := loadCityRootImports(fs, cityPath)
		if err != nil {
			return boundImport{}, false, fmt.Errorf("%w: %w", ErrScopeLoad, err)
		}
		if imp, ok := overrides[name]; ok {
			return boundImport{imp: imp, cityOwned: true}, true, nil
		}
	}
	imp, ok := scope.imports[name]
	return boundImport{imp: imp}, ok, nil
}

// alreadyInstalled reports whether the bound import is the requested one: the
// same source and, for a git source, the same commit the request resolves
// to. Anything else bound under the name is ErrImportExists.
func (d Deps) alreadyInstalled(fs fsys.FS, cityPath, name, source, versionConstraint string, gitBacked, localHead bool, b boundImport) (*AddResult, error) {
	bound := b.imp
	owner := ""
	if b.cityOwned {
		owner = " (defined by city.toml [imports], which overrides pack.toml; edit city.toml instead)"
	}
	if bound.Source != source {
		return nil, fmt.Errorf("%w: import %q is bound to %s%s", ErrImportExists, name, bound.Source, owner)
	}
	if !gitBacked && versionConstraint != "" {
		return nil, fmt.Errorf("%w: --version is only valid for git-backed imports", ErrInvalidSource)
	}
	if gitBacked {
		version, err := d.resolveImportVersion(cityPath, source, versionConstraint, gitBacked, localHead)
		if err != nil {
			return nil, err
		}
		resolved, err := d.resolveVersion()(cityPath, source, version)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrVersionResolveFailed, err)
		}
		lock, err := packman.ReadLockfile(fs, cityPath)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrScopeLoad, err)
		}
		locked, ok := lock.Packs[source]
		if !ok {
			return nil, fmt.Errorf("%w: import %q is bound to %s with no packs.lock entry, not at %s%s", ErrImportExists, name, source, resolved.Commit, owner)
		}
		if locked.Commit != resolved.Commit {
			return nil, fmt.Errorf("%w: import %q is bound to %s at %s, not %s%s", ErrImportExists, name, source, locked.Commit, resolved.Commit, owner)
		}
	}
	return &AddResult{
		Name:             name,
		Source:           bound.Source,
		Version:          bound.Version,
		GitBacked:        gitBacked,
		AlreadyInstalled: true,
	}, nil
}

// checkOtherPacks refuses a rebuilt lock that changes or drops any existing
// entry, or adds one outside the new import's own closure: an owner approved
// one pack, not a re-pin of another.
func (d Deps) checkOtherPacks(cityPath string, imp config.Import, oldLock, newLock *packman.Lockfile) error {
	var touched []string
	for source, old := range oldLock.Packs {
		cur, ok := newLock.Packs[source]
		switch {
		case !ok:
			touched = append(touched, "drops "+source)
		case cur.Version != old.Version || cur.Commit != old.Commit:
			touched = append(touched, fmt.Sprintf("re-pins %s from %s to %s", source, old.Commit, cur.Commit))
		}
	}
	var added []string
	for source := range newLock.Packs {
		if _, ok := oldLock.Packs[source]; !ok && source != imp.Source {
			added = append(added, source)
		}
	}
	if len(added) > 0 {
		closure, err := d.importClosure()(cityPath, imp, newLock)
		if err != nil {
			return fmt.Errorf("%w: reading the import's lock closure: %w", ErrInstallFailed, err)
		}
		for _, source := range added {
			if _, own := closure[source]; !own {
				touched = append(touched, "adds "+source)
			}
		}
	}
	if len(touched) == 0 {
		return nil
	}
	sort.Strings(touched)
	return fmt.Errorf("%w: the rebuilt packs.lock %s", ErrChangesOtherPacks, strings.Join(touched, "; "))
}

// newWarnings returns the warnings of after that before does not carry, as
// counted lists: one more copy of an existing warning is new, order is not.
func newWarnings(before, after []string) []string {
	have := make(map[string]int, len(before))
	for _, w := range before {
		have[w]++
	}
	var added []string
	for _, w := range after {
		if have[w] > 0 {
			have[w]--
			continue
		}
		added = append(added, w)
	}
	return added
}

func sameWarnings(a, b []string) bool {
	return len(a) == len(b) && len(newWarnings(a, b)) == 0
}

// checkCity loads the city as it is, as it would be after the add (staged),
// and in the state a watching city could reload between the two writes
// (between: the old tables with the new lock), and refuses what the city's
// own reload would refuse.
func (d Deps) checkCity(fs, staged, between fsys.FS, cityPath string) error {
	load := d.loadCity()
	beforeCfg, beforeWarnings, err := load(fs, cityPath)
	if err != nil {
		return fmt.Errorf("%w: %w: %w", ErrScopeLoad, ErrCityNotLoading, err)
	}
	opts := reloadcheck.Options{
		Strict:              true,
		LockedWorkspaceName: reloadcheck.WorkspaceName(beforeCfg, cityPath),
		CityPath:            cityPath,
		PackRuntimes:        d.PackRuntimes,
	}

	afterCfg, afterWarnings, err := load(staged, cityPath)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrDoesNotLoad, err)
	}
	if err := reloadcheck.Validate(afterCfg, afterWarnings, opts); err != nil {
		return fmt.Errorf("%w: %w", ErrDoesNotLoad, describeStrict(err))
	}
	if d.NoNewWarnings {
		if added := newWarnings(beforeWarnings, afterWarnings); len(added) > 0 {
			return fmt.Errorf("%w: it adds %d warning(s): %s", ErrDoesNotLoad, len(added), strings.Join(added, "; "))
		}
	}

	midCfg, midWarnings, err := load(between, cityPath)
	if err != nil {
		return fmt.Errorf("%w: between the packs.lock write and the import table write the city would not load: %w", ErrChangesOtherPacks, err)
	}
	if err := reloadcheck.Validate(midCfg, midWarnings, opts); err != nil {
		return fmt.Errorf("%w: between the packs.lock write and the import table write: %w", ErrChangesOtherPacks, describeStrict(err))
	}
	if !sameWarnings(beforeWarnings, midWarnings) {
		changed := append(newWarnings(beforeWarnings, midWarnings), newWarnings(midWarnings, beforeWarnings)...)
		return fmt.Errorf("%w: between the packs.lock write and the import table write the city loads with other warnings: %s", ErrChangesOtherPacks, strings.Join(changed, "; "))
	}
	return nil
}

// describeStrict spells out the warnings behind a strict refusal so the
// operator sees them.
func describeStrict(err error) error {
	var strictErr *reloadcheck.StrictWarningsError
	if errors.As(err, &strictErr) {
		return fmt.Errorf("%w: %s", err, strings.Join(strictErr.Fatal, "; "))
	}
	return err
}

// commitStaged writes the staged files to fs: packs.lock first, then the
// import tables, so a city that reloads between the two writes sees only a
// lock entry no table names yet. When a write fails, every file already
// written is put back byte for byte.
func commitStaged(fs fsys.FS, cityPath string, pending []fsys.PendingFile) error {
	// The overlay holds each file at its symlink-resolved path, so the lock is
	// found by its resolved path too (a city reached through a link, as macOS
	// /var is, would otherwise write its tables first).
	lockPath, err := fsys.ResolveSymlinks(fs, filepath.Join(cityPath, packman.LockfileName))
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInstallFailed, err)
	}
	sort.SliceStable(pending, func(i, j int) bool {
		return pending[i].Path == lockPath && pending[j].Path != lockPath
	})
	type previous struct {
		path    string
		data    []byte
		mode    os.FileMode
		existed bool
	}
	var written []previous
	putBack := func() error {
		var errs []error
		for i := len(written) - 1; i >= 0; i-- {
			p := written[i]
			if p.existed {
				errs = append(errs, fsys.WriteFileAtomic(fs, p.path, p.data, p.mode))
			} else {
				errs = append(errs, fs.Remove(p.path))
			}
		}
		return errors.Join(errs...)
	}
	for _, f := range pending {
		prev := previous{path: f.Path, mode: f.Mode}
		data, err := fs.ReadFile(f.Path)
		switch {
		case err == nil:
			if bytes.Equal(data, f.Data) {
				continue
			}
			prev.data, prev.existed = data, true
			if info, statErr := fs.Stat(f.Path); statErr == nil {
				prev.mode = info.Mode().Perm()
			}
		case !os.IsNotExist(err):
			return errors.Join(fmt.Errorf("%w: reading %s: %w", ErrInstallFailed, f.Path, err), putBack())
		}
		if err := fs.MkdirAll(filepath.Dir(f.Path), 0o755); err != nil {
			return errors.Join(fmt.Errorf("%w: %w", ErrInstallFailed, err), putBack())
		}
		if err := fsys.WriteFileAtomic(fs, f.Path, f.Data, f.Mode); err != nil {
			return errors.Join(fmt.Errorf("%w: writing %s: %w", ErrInstallFailed, f.Path, err), putBack())
		}
		written = append(written, prev)
	}
	return nil
}
