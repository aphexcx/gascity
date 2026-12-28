package main

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/hooks"
	"github.com/gastownhall/gascity/internal/runtime"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
)

// generatedHookFilesAdded recognizes only an absent-to-present probe of an
// unchanged configured hook overlay. Reconstructing the old fingerprint keeps
// simultaneous operator changes, removals, and edits on the ordinary drift path.
func generatedHookFilesAdded(storedHash, storedJSON string, current runtime.Config) bool {
	var stored runtime.BreakdownV1
	if json.Unmarshal([]byte(storedJSON), &stored) != nil || stored.Version != runtime.FingerprintVersion {
		return false
	}
	previous := make(map[string]bool, len(stored.CopyFiles))
	for _, entry := range stored.CopyFiles {
		previous[entry.RelDst] = true
	}
	before := current
	before.CopyFiles = nil
	added := false
	for _, entry := range current.CopyFiles {
		if previous[entry.RelDst] {
			before.CopyFiles = append(before.CopyFiles, entry)
			continue
		}
		if !generatedHookMatchesOverlay(entry, current, stored.OverlaySources) {
			return false
		}
		added = true
	}
	return added && runtime.CoreFingerprint(before) == storedHash
}

// codexHookGuardAdded recognizes a session whose started configuration differs
// from current only by the GC_BIN guard in gc's own lines of its Codex hook
// file. It takes the guard out of the file as it is now, puts the hash of the
// result in the place of the file's hash, and asks for the fingerprint the
// session started with. Any other change, in the file or beside it, leaves
// another fingerprint and stays on the ordinary drift path.
func codexHookGuardAdded(storedHash, storedJSON string, current runtime.Config) bool {
	var stored runtime.BreakdownV1
	if json.Unmarshal([]byte(storedJSON), &stored) != nil || stored.Version != runtime.FingerprintVersion {
		return false
	}
	before := current
	before.CopyFiles = slices.Clone(current.CopyFiles)
	guarded := false
	for i, entry := range before.CopyFiles {
		if unguarded, ok := unguardedCodexHookHash(entry, current.WorkDir); ok {
			before.CopyFiles[i].ContentHash = unguarded
			guarded = true
		}
	}
	return guarded && runtime.CoreFingerprint(before) == storedHash
}

// unguardedCodexHookHash returns the content hash entry had before gc put the
// GC_BIN guard into it. It answers only for workDir's Codex hook file, and only
// while the file still holds what entry was hashed from.
func unguardedCodexHookHash(entry runtime.CopyEntry, workDir string) (string, bool) {
	if !entry.Probed || workDir == "" || filepath.Clean(entry.Src) != filepath.Join(workDir, ".codex", "hooks.json") {
		return "", false
	}
	data, err := os.ReadFile(entry.Src)
	if err != nil {
		return "", false
	}
	if hash, err := runtime.HashHookSettingsJSON(data); err != nil || hash != entry.ContentHash {
		return "", false
	}
	plain, guarded, err := hooks.CodexHooksWithoutGCBinGuard(data)
	if err != nil || !guarded {
		return "", false
	}
	hash, err := runtime.HashHookSettingsJSON(plain)
	return hash, err == nil
}

// generatedHookFilesRewritten recognizes a session whose started configuration
// differs from current only in the content of generated hook files that were
// there at its start and now hold just what gc writes for them. It answers for a
// session that is not running: such a session has none of the old files loaded,
// and its next start reads the present ones. What a running session loaded
// cannot be told from the files, so generatedHookFilesAdded stays its only test.
//
// An install switched on or off since the start leaves gc's own text as well. That
// is a change of the configuration, and the fingerprint does not see each of them,
// so the installs recorded at the start have to be today's too.
//
// An error means that hook files are the whole difference and that nobody could
// tell whether they are gc's own.
func generatedHookFilesRewritten(storedHash, storedJSON string, current runtime.Config, cityPath string, providers map[string]config.ProviderSpec) (bool, error) {
	var stored runtime.BreakdownV1
	if json.Unmarshal([]byte(storedJSON), &stored) != nil || stored.Version != runtime.FingerprintVersion {
		return false, nil
	}
	started := make(map[string]string, len(stored.CopyFiles))
	for _, entry := range stored.CopyFiles {
		started[entry.RelDst] = entry.ContentHash
	}
	before := current
	before.CopyFiles = slices.Clone(current.CopyFiles)
	rewritten := make(map[string]string)
	for i, entry := range before.CopyFiles {
		startedHash, ok := started[entry.RelDst]
		if !ok || startedHash == entry.ContentHash {
			continue
		}
		rel := generatedHookPath(entry, current.WorkDir)
		if rel == "" {
			return false, nil
		}
		rewritten[rel] = entry.ContentHash
		before.CopyFiles[i].ContentHash = startedHash
	}
	if len(rewritten) == 0 || runtime.CoreFingerprint(before) != storedHash {
		return false, nil
	}
	// No record means that an earlier gc started the session. What was selected
	// then is unknown, so the other checks decide alone until its next start.
	if stored.InstallAgentHooks != nil && !slices.Equal(stored.InstallAgentHooks, runtime.HookInstallSelection(current)) {
		return false, nil
	}
	return hookFilesAreGenerated(rewritten, current, cityPath, providers)
}

// hookComparisonHoldLimit bounds how long a comparison of hook files that keeps
// failing holds a sleeping session back. A passing fault is over by then, and a
// lasting one is no reason to keep a wanted session from its wake.
const hookComparisonHoldLimit = 2 * time.Minute

// holdForHookComparison reports whether a sleeping session whose hook files could
// not be compared waits for another pass. The time counts from the first failure
// after the start the session is judged by and is kept on its row, so a restart of
// the controller does not begin it anew. That first failure also puts the cause
// among the events.
func holdForHookComparison(info sessionpkg.Info, sessFront *sessionpkg.Store, clk clock.Clock, rec events.Recorder, displayName string, cause error, stderr io.Writer) bool {
	key := "hook-files:" + info.StartedConfigHash
	first := info.ConfigDriftDeferredKey != key
	_, hold, err := boundedNamedSessionConfigDriftDeferral(info, sessFront, clk, key, "hook_files_uncompared", hookComparisonHoldLimit)
	if err != nil {
		fmt.Fprintf(stderr, "session reconciler: recording the failed comparison of %s's hook files: %v\n", info.SessionNameMetadata, err) //nolint:errcheck
		return true
	}
	if first {
		rec.Record(events.Event{
			Type:      events.SessionUpdated,
			Actor:     "gc",
			Subject:   displayName,
			SessionID: info.ID,
			Message: fmt.Sprintf("its changed hook files cannot be compared with gc's own: %v; it stays asleep for up to %s, then it may wake and go on with its conversation uncompared",
				cause, hookComparisonHoldLimit),
		})
	}
	return hold
}

// hookFilesAreGenerated reports whether each file, given by its path in the work
// folder and its content hash, holds what a controller pass writes into an empty
// work folder. It writes them there with the pass's own staging and install, for
// no single template says it: overlays are staged over each other, and the install
// binds some files to the city. Of the overlays it copies these files alone, so
// that nothing else in them can fail it. A file that also holds something else,
// such as hooks of a person's own or a line the install does not bring up to date,
// is not gc's own.
func hookFilesAreGenerated(files map[string]string, cfg runtime.Config, cityPath string, providers map[string]config.ProviderSpec) (generated bool, err error) {
	dir, err := os.MkdirTemp("", "gc-hook-files-")
	if err != nil {
		return false, fmt.Errorf("creating a folder for gc's own hook files: %w", err)
	}
	defer func() {
		if rmErr := os.RemoveAll(dir); rmErr != nil && err == nil {
			err = fmt.Errorf("removing the folder of gc's own hook files: %w", rmErr)
		}
	}()
	cfg.WorkDir, cfg.CopyFiles = dir, nil
	if err := runtime.StageSessionWorkDirWithWarnings(cfg, io.Discard, runtime.WithOnlyFiles(slices.Collect(maps.Keys(files)))); err != nil {
		return false, fmt.Errorf("staging gc's own hook files: %w", err)
	}
	family := func(name string) string { return config.BuiltinFamily(name, providers) }
	install := slices.DeleteFunc(slices.Clone(cfg.InstallAgentHooks), func(name string) bool {
		return !installMayWriteHookFile(hooks.ResolveFamily(family, name), files)
	})
	if err := hooks.InstallWithResolver(fsys.OSFS{}, cityPath, dir, install, family); err != nil {
		return false, fmt.Errorf("installing gc's own hook files: %w", err)
	}
	for rel, hash := range files {
		if hash == "" || runtime.HashHookSettingsContent(filepath.Join(dir, rel), rel) != hash {
			return false, nil
		}
	}
	return true, nil
}

// installMayWriteHookFile reports whether the install of a provider family can
// write one of files. Claude's writes into the city folder and none of them. For a
// family without a row in orderedWorkDirHookProviders the answer is yes, because
// the install maps some of these onto another one's files.
func installMayWriteHookFile(family string, files map[string]string) bool {
	if family == "claude" {
		return false
	}
	for _, provider := range orderedWorkDirHookProviders {
		if provider.name == family {
			return slices.ContainsFunc(provider.relPaths, func(rel string) bool { _, ok := files[rel]; return ok })
		}
	}
	return true
}

// preserveGeneratedHookSourceBaseline keeps the actual startup evidence across
// successive repairs. Another source may have changed before its first probe, and
// today's hook installs may not be those of the start. What the start did not
// record stays unrecorded.
func preserveGeneratedHookSourceBaseline(patch map[string]string, storedJSON string) error {
	var stored, updated runtime.BreakdownV1
	if err := json.Unmarshal([]byte(storedJSON), &stored); err != nil {
		return fmt.Errorf("reading startup evidence: %w", err)
	}
	if err := json.Unmarshal([]byte(patch["core_hash_breakdown"]), &updated); err != nil {
		return fmt.Errorf("reading repaired hash breakdown: %w", err)
	}
	updated.OverlaySources = stored.OverlaySources
	updated.InstallAgentHooks = stored.InstallAgentHooks
	data, err := json.Marshal(updated)
	if err != nil {
		return fmt.Errorf("preserving startup evidence: %w", err)
	}
	patch["core_hash_breakdown"] = string(data)
	return nil
}

// generatedHookPath returns the path in the work folder of the generated hook
// file entry was probed from, or "" when entry is no such file.
func generatedHookPath(entry runtime.CopyEntry, workDir string) string {
	if workDir == "" {
		return ""
	}
	for _, provider := range orderedWorkDirHookProviders {
		for _, rel := range provider.relPaths {
			if filepath.Clean(entry.Src) == filepath.Join(workDir, rel) {
				return rel
			}
		}
	}
	return ""
}

func generatedHookMatchesOverlay(entry runtime.CopyEntry, cfg runtime.Config, baseline map[string]string) bool {
	if !entry.Probed || entry.ContentHash == "" {
		return false
	}
	rel := generatedHookPath(entry, cfg.WorkDir)
	if rel == "" {
		return false
	}
	dirs := append(append([]string(nil), cfg.PackOverlayDirs...), cfg.OverlayDir)
	var source, sourceDir string
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		for _, provider := range runtime.EffectiveOverlayProviderNames(cfg) {
			providerDir := filepath.Join(dir, "per-provider", provider)
			candidate := filepath.Join(providerDir, rel)
			if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() {
				source = candidate
				sourceDir = providerDir
			}
		}
	}
	// A match against today's overlay alone cannot establish what the running
	// process loaded. Old snapshots without source evidence fail closed as drift.
	return source != "" && baseline[sourceDir] != "" &&
		baseline[sourceDir] == runtime.OverlaySourceHashes(cfg)[sourceDir] &&
		runtime.HashHookSettingsContent(source, rel) == entry.ContentHash
}
