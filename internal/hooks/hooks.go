// Package hooks installs provider-specific agent hook files into working
// directories. Each provider (Claude, Codex, Gemini, Antigravity, OpenCode, Copilot, etc.)
// has its own file format and install location. Hook files are embedded at build time
// and written idempotently — existing files are never overwritten.
package hooks

import (
	"bytes"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	iofs "io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/gastownhall/gascity/internal/bootstrap/packs/core"
	"github.com/gastownhall/gascity/internal/citylayout"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/overlay"
	"github.com/gastownhall/gascity/internal/shellquote"
)

//go:embed config/*
var configFS embed.FS

// supported lists provider names that have hook support wired into
// Gas Town's installer.
var supported = []string{"claude", "codex", "gemini", "antigravity", "kiro", "opencode", "mimocode", "groq", "cerebras", "copilot", "cursor", "pi", "omp", "kimi"}

const (
	managedPiHookVersion       = 10
	managedOpenCodeHookVersion = 7
	managedMimoCodeHookVersion = 3
	managedOmpHookVersion      = 3
)

var (
	piHookVersionPattern       = regexp.MustCompile(`\bGC_PI_HOOK_VERSION\s*=\s*([0-9]+)\b`)
	opencodeHookVersionPattern = regexp.MustCompile(`\bGC_OPENCODE_HOOK_VERSION\s*=\s*([0-9]+)\b`)
	mimocodeHookVersionPattern = regexp.MustCompile(`\bGC_MIMOCODE_HOOK_VERSION\s*=\s*([0-9]+)\b`)
	ompHookVersionPattern      = regexp.MustCompile(`\bGC_OMP_HOOK_VERSION\s*=\s*([0-9]+)\b`)
)

// unwiredHookProviders lists provider names whose own CLIs do expose a
// hook mechanism (per upstream documentation) but for which Gas Town
// has not yet wired hook installation. Tracked as gap 4 of the
// non-Claude provider parity audit (gastownhall/gascity#672):
//
//   - amp: Sourcegraph Amp CLI exposes a plugin system with
//     session.start and tool.call events
//     (https://ampcode.com/manual, Plugin events).
//   - auggie: Augment Auggie CLI exposes SessionStart, SessionEnd,
//     Stop, PreToolUse, PostToolUse hooks configured globally in
//     ~/.augment/settings.json (https://docs.augmentcode.com/cli/overview).
//
// Listing them here lets Validate emit an accurate "hooks not yet
// wired" error rather than the historical "no hook mechanism" claim,
// which is factually wrong against current provider docs.
//
// Nudge delivery is unaffected: the supervisor-hosted dispatcher and
// the legacy per-session poller (cmd/gc/cmd_nudge.go) both deliver
// queued nudges via the worker.Handle abstraction without requiring
// provider hooks, so amp and auggie sessions still drain queued
// nudges. The remaining work is event-driven coordination
// (session-start priming, pre-compaction handoff).
var unwiredHookProviders = []string{"amp", "auggie"}

// SupportedProviders returns the list of provider names with hook support.
func SupportedProviders() []string {
	out := make([]string, len(supported))
	copy(out, supported)
	return out
}

// FamilyResolver maps a raw provider name (which may be a custom wrapper
// alias like "my-fast-claude") to its built-in family name (e.g. "claude").
// A nil resolver (or one that returns "") is treated as identity: the raw
// name is used verbatim for the switch lookup. Provided so callers holding
// a city-providers map can route wrapped aliases to their ancestor's hook
// format without pulling the config package into hooks.
type FamilyResolver func(name string) string

// resolveFamily applies fn to name, falling back to name itself when fn
// is nil or returns "". The identity fallback preserves Install/Validate's
// existing contract for callers that pass raw built-in names directly.
func resolveFamily(fn FamilyResolver, name string) string {
	if fn == nil {
		return name
	}
	if family := fn(name); family != "" {
		return family
	}
	return name
}

// Validate checks that all provider names are supported for hook installation.
// Returns an error listing any unsupported names.
func Validate(providers []string) error {
	return ValidateWithResolver(providers, nil)
}

// ValidateWithResolver is Validate with a FamilyResolver so callers that
// hold city-provider inheritance context can validate wrapped custom
// aliases against the resolved built-in family (e.g. a custom
// "my-fast-claude" with base = "builtin:claude" validates as claude-
// family). Passing a nil resolver is equivalent to Validate.
func ValidateWithResolver(providers []string, resolve FamilyResolver) error {
	sup := make(map[string]bool, len(supported))
	for _, s := range supported {
		sup[s] = true
	}
	unwired := make(map[string]bool, len(unwiredHookProviders))
	for _, u := range unwiredHookProviders {
		unwired[u] = true
	}
	var bad []string
	for _, p := range providers {
		family := resolveFamily(resolve, p)
		if sup[family] {
			continue
		}
		if unwired[family] {
			bad = append(bad, fmt.Sprintf("%s (hooks not yet wired; see gastownhall/gascity#672 gap 4)", p))
		} else {
			bad = append(bad, fmt.Sprintf("%s (unknown)", p))
		}
	}
	if len(bad) > 0 {
		return fmt.Errorf("unsupported install_agent_hooks: %s; supported: %s",
			strings.Join(bad, ", "), strings.Join(supported, ", "))
	}
	return nil
}

// Install writes hook files for the given providers. cityDir is the city root
// (used for city-wide files like Claude settings). workDir is the agent's
// working directory (used for per-project files like Gemini, OpenCode, Copilot).
// Idempotent — existing files are not overwritten.
func Install(fs fsys.FS, cityDir, workDir string, providers []string) error {
	return InstallWithResolver(fs, cityDir, workDir, providers, nil)
}

// InstallWithResolver is Install with a FamilyResolver so callers that
// hold city-provider inheritance context can route wrapped custom
// aliases to their resolved built-in hook handler (e.g. "my-fast-claude"
// with base = "builtin:claude" installs claude-style hooks). Passing a
// nil resolver is equivalent to Install.
func InstallWithResolver(fs fsys.FS, cityDir, workDir string, providers []string, resolve FamilyResolver) error {
	for _, p := range providers {
		family := resolveFamily(resolve, p)
		var err error
		switch family {
		case "claude":
			err = installClaude(fs, cityDir)
		case "codex", "gemini", "antigravity", "kiro", "opencode", "mimocode", "copilot", "cursor", "pi", "omp", "kimi":
			err = installOverlayManaged(fs, cityDir, workDir, family)
		case "groq", "cerebras":
			err = installOverlayManaged(fs, cityDir, workDir, "opencode")
		default:
			return fmt.Errorf("unsupported hook provider %q", p)
		}
		if err != nil {
			return fmt.Errorf("installing %s hooks: %w", p, err)
		}
	}
	return nil
}

func installOverlayManaged(fs fsys.FS, cityDir, workDir, provider string) error {
	if strings.TrimSpace(workDir) == "" {
		return nil
	}
	base := path.Join("overlay", "per-provider", provider)
	if _, err := iofs.Stat(core.PackFS, base); err != nil {
		return fmt.Errorf("provider overlay %q: %w", provider, err)
	}
	return iofs.WalkDir(core.PackFS, base, func(name string, d iofs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if name == base || d.IsDir() {
			return nil
		}
		rel := strings.TrimPrefix(name, base+"/")
		data, err := iofs.ReadFile(core.PackFS, name)
		if err != nil {
			return fmt.Errorf("reading %s: %w", name, err)
		}
		dst := filepath.Join(workDir, filepath.FromSlash(rel))
		if provider == "antigravity" && rel == path.Join(".agents", "hooks.json") {
			return writeJSONOverlayManaged(fs, dst, data)
		}
		if provider == "codex" && rel == path.Join(".codex", "hooks.json") {
			return writeCodexHooksManaged(fs, cityDir, dst, data)
		}
		if overlay.IsMergeablePath(filepath.FromSlash(rel)) {
			if normalized, normErr := overlay.CanonicalJSON(data); normErr == nil {
				data = normalized
			}
			// Entries known by their text would keep an older line of gc's for
			// good. A file that cannot be read or parsed is a person's and stays.
			if installed, err := fs.ReadFile(dst); err == nil {
				if guarded, changed, err := overlay.GuardInstalledLines(installed, data); err == nil && changed {
					return writeManagedData(fs, dst, guarded)
				}
			}
		}
		return writeEmbeddedManaged(fs, dst, data, overlayManagedNeedsUpgrade(provider, rel, data))
	})
}

func writeJSONOverlayManaged(fs fsys.FS, dst string, data []byte) error {
	if existing, err := fs.ReadFile(dst); err == nil {
		merged, mergeErr := overlay.MergeSettingsJSON(existing, data)
		if mergeErr != nil {
			return fmt.Errorf("merging %s: %w", dst, mergeErr)
		}
		if bytes.Equal(merged, existing) {
			return nil
		}
		return writeManagedData(fs, dst, merged)
	} else if _, statErr := fs.Stat(dst); statErr == nil {
		return nil
	}
	if normalized, err := overlay.CanonicalJSON(data); err == nil {
		data = normalized
	}
	return writeManagedData(fs, dst, data)
}

func overlayManagedNeedsUpgrade(provider, rel string, desired []byte) func([]byte) bool {
	if provider == "pi" && rel == path.Join(".pi", "extensions", "gc-hooks.js") {
		return piHookNeedsUpgrade
	}
	if provider == "opencode" && rel == path.Join(".opencode", "plugins", "gascity.js") {
		return opencodeHookNeedsUpgrade
	}
	if provider == "mimocode" && rel == path.Join(".mimocode", "plugin", "gascity.js") {
		return mimocodeHookNeedsUpgrade
	}
	if provider == "omp" && rel == path.Join(".omp", "hooks", "gc-hook.ts") {
		return ompHookNeedsUpgrade
	}
	if provider == "cursor" && rel == path.Join(".cursor", "hooks.json") {
		return func(existing []byte) bool {
			return cursorHookNeedsUpgrade(existing, desired)
		}
	}
	return nil
}

func cursorHookNeedsUpgrade(existing, desired []byte) bool {
	existingCanonical, err := overlay.CanonicalJSON(existing)
	if err != nil {
		return false
	}
	for _, legacy := range cursorHookLegacyVariants(desired) {
		legacyCanonical, err := overlay.CanonicalJSON(legacy)
		if err == nil && bytes.Equal(existingCanonical, legacyCanonical) {
			return true
		}
	}
	return false
}

// cursorHookLegacyVariants regenerates the most recently released managed
// .cursor/hooks.json (#3457), derived from today's desired document so the
// match stays independent of JSON formatting. Documents released before #3457
// differ in the command body, not just the PATH prologue, so no transformation
// of today's document reproduces them; they are intentionally left
// un-upgraded rather than nonexistent, and adopting one is a deliberate
// widening decision rather than a correction. Only released shapes belong
// here: each variant widens the set of on-disk files installOverlayManaged
// silently overwrites as managed, so a variant no workspace can be holding
// costs safety and buys nothing.
func cursorHookLegacyVariants(desired []byte) [][]byte {
	const (
		gcAware       = `\"${GC_BIN:-gc}\"`
		gcBare        = `gc`
		workspacePath = `export PATH=\"$PATH:$HOME/go/bin:$HOME/.local/bin\"; if [ -n \"${BD_BIN:-}\" ]; then export PATH=\"${BD_BIN%/*}:$PATH\"; fi; `
		oldPath       = `export PATH=\"$HOME/go/bin:$HOME/.local/bin:$PATH\"`
	)
	variants := make([][]byte, 0, 1)
	// Every managed hooks.json released to date uses a bare gc command and
	// prepends provider tool paths with &&. The BD_BIN clause and the
	// GC_BIN-aware commands are introduced by this change, so no released
	// document carries them and no unreleased intermediate shape needs its
	// own variant. Pre-#3457 released documents are out of scope here by
	// choice, not because they do not exist. A document with today's lines but
	// without their GC_BIN guard needs no variant: installOverlayManaged gives
	// each such line its guard.
	guard := strings.ReplaceAll(overlay.GCBinGuard, `"`, `\"`)
	legacy := bytes.ReplaceAll(desired, []byte(guard), nil)
	legacy = bytes.ReplaceAll(legacy, []byte(workspacePath), []byte(oldPath+` && `))
	legacy = bytes.ReplaceAll(legacy, []byte(gcAware), []byte(gcBare))
	if !bytes.Equal(legacy, desired) {
		variants = append(variants, legacy)
	}
	return variants
}

func piHookNeedsUpgrade(existing []byte) bool {
	content := string(existing)
	if !strings.Contains(content, "Gas City hooks for Pi Coding Agent") {
		return false
	}
	if piHookVersion(content) < managedPiHookVersion ||
		!strings.Contains(content, "gc prime --hook") ||
		!strings.Contains(content, "gc hook --inject") ||
		!strings.Contains(content, "gc handoff --auto") ||
		!strings.Contains(content, "mirrorTempCounter") ||
		!strings.Contains(content, "GC_PROVIDER_SESSION_ID") ||
		!strings.Contains(content, "GC_PROVIDER_SESSION_ID_REQUIRED") ||
		!strings.Contains(content, "GC_MANAGED_SESSION_HOOK") ||
		!strings.Contains(content, "GC_HOOK_EVENT_NAME") ||
		!strings.Contains(content, "pendingPrimeContext") ||
		!strings.Contains(content, `stdio: ["ignore", "pipe", "inherit"]`) {
		return true
	}
	for _, marker := range []string{
		"module.exports = {",
		`"session.created"`,
		`"session.compacted"`,
		`"session.deleted"`,
		`"experimental.chat.system.transform"`,
	} {
		if strings.Contains(content, marker) {
			return true
		}
	}
	return false
}

func piHookVersion(content string) int {
	match := piHookVersionPattern.FindStringSubmatch(content)
	if len(match) != 2 {
		return 0
	}
	version, err := strconv.Atoi(match[1])
	if err != nil {
		return 0
	}
	return version
}

func opencodeHookNeedsUpgrade(existing []byte) bool {
	content := string(existing)
	if !strings.Contains(content, "Gas City hooks for OpenCode.") {
		return false
	}
	if opencodeHookVersion(content) < managedOpenCodeHookVersion ||
		!strings.Contains(content, `const gc = env.GC_BIN || "gc";`) ||
		!strings.Contains(content, `PATH: [process.env.PATH, PATH_SUFFIX].filter(Boolean).join(":"),`) ||
		!strings.Contains(content, `"experimental.session.compacting"`) ||
		!strings.Contains(content, `runWithWarning(directory, "handoff", "--auto", "context cycle")`) ||
		!strings.Contains(content, "output.context.push(handoff)") ||
		!strings.Contains(content, "logRunFailure") ||
		!strings.Contains(content, "logRunStderr(stderr);") ||
		!strings.Contains(content, "GC_PROVIDER_SESSION_ID") ||
		!strings.Contains(content, "GC_PROVIDER_SESSION_ID_REQUIRED") ||
		// The child's stdin must be closed or gc blocks on it (#5562).
		!strings.Contains(content, "pending.child.stdin?.end();") {
		return true
	}
	for _, marker := range []string{
		`run(directory, "handoff", "context cycle")`,
		`"session", "reset"`,
		`"session.deleted"`,
	} {
		if strings.Contains(content, marker) {
			return true
		}
	}
	return false
}

func opencodeHookVersion(content string) int {
	match := opencodeHookVersionPattern.FindStringSubmatch(content)
	if len(match) != 2 {
		return 0
	}
	version, err := strconv.Atoi(match[1])
	if err != nil {
		return 0
	}
	return version
}

// mimocodeHookNeedsUpgrade reports whether an existing managed MiMo Code
// plugin predates the current managed version. Files without the managed
// header are user-authored and never upgraded.
func mimocodeHookNeedsUpgrade(existing []byte) bool {
	content := string(existing)
	if !strings.Contains(content, "Gas City hooks for MiMo Code.") {
		return false
	}
	return mimocodeHookVersion(content) < managedMimoCodeHookVersion
}

func mimocodeHookVersion(content string) int {
	match := mimocodeHookVersionPattern.FindStringSubmatch(content)
	if len(match) != 2 {
		return 0
	}
	version, err := strconv.Atoi(match[1])
	if err != nil {
		return 0
	}
	return version
}

func ompHookNeedsUpgrade(existing []byte) bool {
	content := string(existing)
	if !strings.Contains(content, "Gas City hooks for Oh My Pi (OMP).") {
		return false
	}
	if ompHookVersion(content) < managedOmpHookVersion ||
		!strings.Contains(content, "gascityOmpExtension") ||
		!strings.Contains(content, "GC_PROVIDER_SESSION_ID") ||
		!strings.Contains(content, "GC_PROVIDER_SESSION_ID_REQUIRED") ||
		!strings.Contains(content, `pi.on("session_start"`) ||
		!strings.Contains(content, `pi.on("session_compact"`) ||
		!strings.Contains(content, `pi.on("before_agent_start"`) ||
		!strings.Contains(content, "logRunFailure") ||
		!strings.Contains(content, `stdio: ["ignore", "pipe", "inherit"]`) {
		return true
	}
	for _, marker := range []string{
		"export default {",
		`"session.created"`,
		`"session.compacted"`,
		`"experimental.chat.system.transform"`,
	} {
		if strings.Contains(content, marker) {
			return true
		}
	}
	return false
}

func ompHookVersion(content string) int {
	match := ompHookVersionPattern.FindStringSubmatch(content)
	if len(match) != 2 {
		return 0
	}
	version, err := strconv.Atoi(match[1])
	if err != nil {
		return 0
	}
	return version
}

// installClaude writes the runtime settings file (.gc/settings.json) in the
// city directory. The legacy hooks/claude.json file remains user-owned unless
// gc can prove it is safe to update a stale generated copy.
//
// Source precedence for user-authored Claude settings:
//  1. <city>/.claude/settings.json
//  2. <city>/hooks/claude.json
//  3. <city>/.gc/settings.json
//
// The selected source is merged over embedded defaults so new default hooks
// still land for users with custom settings.
func installClaude(fs fsys.FS, cityDir string) error {
	files, err := readClaudeSettingsFiles(fs, cityDir)
	if err != nil {
		return err
	}
	data, sourceKind, err := desiredClaudeSettings(cityDir, files)
	if err != nil {
		return err
	}
	if normalized, err := overlay.CanonicalJSON(data); err == nil {
		data = normalized
	}

	// Next to a .claude/settings.json the hook file is no source: data holds
	// nothing of it, and what the city wrote in it would be lost under data.
	if sourceKind == claudeSettingsSourceLegacyHook ||
		(sourceKind != claudeSettingsSourceCityDotClaude && claudeFileNeedsUpgrade(files.hook.data)) {
		return writeClaudeSettings(fs, data, files.hook, files.runtime)
	}
	return writeClaudeSettings(fs, data, files.runtime)
}

// claudeSettingsFile is one settings file as the install read it.
type claudeSettingsFile struct {
	path   string
	exists bool
	data   []byte
}

// claudeSettingsFiles are the files an install takes the city's settings from. Each
// is read once, before anything is written, and what that read gave decides which
// file is the source, whether the hook file is old and which file has to be written.
type claudeSettingsFiles struct {
	city, hook, runtime claudeSettingsFile
}

// readClaudeSettingsFiles fails when a file is there and cannot be read: the install
// must not take the city's settings for missing and write others in their place. Next
// to a .claude/settings.json the hook file has no part in the install and is not read.
func readClaudeSettingsFiles(fs fsys.FS, cityDir string) (claudeSettingsFiles, error) {
	var files claudeSettingsFiles
	var err error
	if files.city, err = readClaudeSettingsFile(fs, citylayout.ClaudeSettingsPath(cityDir)); err != nil {
		return claudeSettingsFiles{}, err
	}
	if !files.city.exists {
		if files.hook, err = readClaudeSettingsFile(fs, citylayout.ClaudeHookFilePath(cityDir)); err != nil {
			return claudeSettingsFiles{}, err
		}
	}
	if files.runtime, err = readClaudeSettingsFile(fs, filepath.Join(cityDir, ".gc", "settings.json")); err != nil {
		return claudeSettingsFiles{}, err
	}
	return files, nil
}

func readClaudeSettingsFile(fs fsys.FS, path string) (claudeSettingsFile, error) {
	data, err := fs.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return claudeSettingsFile{path: path}, nil
	}
	if err != nil {
		return claudeSettingsFile{}, fmt.Errorf("reading %s: %w", path, err)
	}
	return claudeSettingsFile{path: path, exists: true, data: data}, nil
}

func readEmbedded(embedPath ...string) ([]byte, error) {
	path := "config/claude.json"
	if len(embedPath) > 0 && embedPath[0] != "" {
		path = embedPath[0]
	}
	data, err := configFS.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading embedded %s: %w", path, err)
	}
	return data, nil
}

func writeEmbeddedManaged(fs fsys.FS, dst string, data []byte, needsUpgrade func([]byte) bool) error {
	var backup []byte
	if existing, err := fs.ReadFile(dst); err == nil {
		if needsUpgrade == nil || !needsUpgrade(existing) {
			return nil
		}
		backup = append([]byte(nil), existing...)
	} else if _, statErr := fs.Stat(dst); statErr == nil {
		// File exists but isn't readable. Preserve it rather than clobbering it.
		return nil
	}

	dir := filepath.Dir(dst)
	if err := fs.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("creating %s: %w", dir, err)
	}
	if backup != nil {
		backupPath, err := nextManagedBackupPath(fs, dst)
		if err != nil {
			return err
		}
		if err := fs.WriteFile(backupPath, backup, 0o644); err != nil {
			return fmt.Errorf("backing up %s to %s: %w", dst, backupPath, err)
		}
	}

	if err := fs.WriteFile(dst, data, 0o644); err != nil {
		return fmt.Errorf("writing %s: %w", dst, err)
	}
	return nil
}

func nextManagedBackupPath(fs fsys.FS, dst string) (string, error) {
	base := dst + ".bak"
	for i := 0; ; i++ {
		candidate := base
		if i > 0 {
			candidate = fmt.Sprintf("%s.%d", base, i)
		}
		if _, err := fs.Stat(candidate); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return candidate, nil
			}
			return "", fmt.Errorf("checking backup %s: %w", candidate, err)
		}
	}
}

type claudeSettingsSourceKind int

const (
	claudeSettingsSourceNone claudeSettingsSourceKind = iota
	claudeSettingsSourceCityDotClaude
	claudeSettingsSourceLegacyHook
	claudeSettingsSourceLegacyRuntime
)

func desiredClaudeSettings(cityDir string, files claudeSettingsFiles) ([]byte, claudeSettingsSourceKind, error) {
	base, err := readEmbedded("config/claude.json")
	if err != nil {
		return nil, claudeSettingsSourceNone, err
	}

	overridePath, overrideData, sourceKind := claudeSettingsOverride(files, base)
	if sourceKind == claudeSettingsSourceNone {
		return base, claudeSettingsSourceNone, nil
	}
	if len(overrideData) == 0 {
		if sourceKind == claudeSettingsSourceCityDotClaude {
			return nil, claudeSettingsSourceNone, fmt.Errorf("empty Claude settings from %s (file present but zero bytes)", overridePath)
		}
		return base, claudeSettingsSourceNone, nil
	}

	// Apply targeted in-place upgrades to legacy forms of managed gascity
	// hook commands and matchers in the user's override before merging
	// with the embedded base. Custom hook events and custom commands are
	// preserved semantically: command strings and hook entries are not
	// modified, though MarshalCanonicalJSON may re-order keys or arrays
	// when an upgrade rewrite is applied. The previous "use base instead"
	// path discarded user customizations along with stale managed-hook
	// bytes; this path patches the managed bytes while keeping
	// customizations intact.
	upgrade := upgradeClaudeFile
	if sourceKind == claudeSettingsSourceCityDotClaude {
		// A session in the city's root reads .claude/settings.json beside
		// .gc/settings.json, and Claude Code runs a command that stands in both
		// once only while the two texts are the same. gc never writes the first
		// file, so an old line in it stays as it is in the second.
		upgrade = func(data []byte) ([]byte, bool, error) { return upgradeClaudeFileTo(data, nil) }
	}
	upgradedOverride, _, upgradeErr := upgrade(overrideData)
	if upgradeErr != nil {
		// Distinguish a malformed user file from a gascity-side
		// MarshalCanonicalJSON failure. JSON parse errors point at the
		// user's override; the canonical recovery is to skip the merge
		// and surface a clear, actionable error that names the file —
		// previously this path silently re-assigned the malformed bytes
		// and crashed downstream with a cryptic "merging ... : invalid
		// character" error from MergeSettingsJSON. Marshal failures
		// shouldn't happen on user data (we already parsed it
		// successfully above) so they indicate a gascity bug worth
		// surfacing too. See gastownhall/gascity#2109.
		var syntaxErr *json.SyntaxError
		if errors.As(upgradeErr, &syntaxErr) {
			return nil, claudeSettingsSourceNone, fmt.Errorf("invalid Claude settings override at %s: invalid JSON; fix or remove the file to proceed with install: %w", overridePath, upgradeErr)
		}
		return nil, claudeSettingsSourceNone, fmt.Errorf("upgrading Claude settings from %s: %w", overridePath, upgradeErr)
	}

	upgradedOverride, err = withEachClaudeCallOnce(cityDir, upgradedOverride, overrideData, base, sourceKind == claudeSettingsSourceCityDotClaude)
	if err != nil {
		return nil, claudeSettingsSourceNone, fmt.Errorf("merging Claude settings from %s: %w", overridePath, err)
	}
	base, err = withoutClaudeLinesOf(cityDir, upgradedOverride, base)
	if err != nil {
		return nil, claudeSettingsSourceNone, fmt.Errorf("merging Claude settings from %s: %w", overridePath, err)
	}
	merged, err := overlay.MergeSettingsJSON(base, upgradedOverride, overlay.WithWrapBareHooks())
	if err != nil {
		if overlay.IsOverlayObjectShapeError(err) {
			return nil, claudeSettingsSourceNone, fmt.Errorf("invalid Claude settings override at %s: Claude settings override is not a JSON object; expected a JSON object; fix or remove the file to proceed with install: %w", overridePath, err)
		}
		return nil, claudeSettingsSourceNone, fmt.Errorf("merging Claude settings from %s: %w", overridePath, err)
	}
	return merged, sourceKind, nil
}

// withEachClaudeCallOnce returns the city's settings with each call of the template's
// lines once per event and matcher, whatever texts of it the city's file holds. The
// matchers that leave nothing out count as one. source is the file as it was read, and
// settings what the upgrade made of it, entry for entry; project says that it is the
// project's file.
//
// Of two texts in the project's file the one that stays has the words it has there, if
// they make the same call: a session in the city's root runs both of them, and a third
// would be one more. An entry that repeats another whole goes too, bare or wrapped: the
// next install would take it out.
func withEachClaudeCallOnce(cityDir string, settings, source, template []byte, project bool) ([]byte, error) {
	var doc, read, base any
	if err := errors.Join(json.Unmarshal(settings, &doc), json.Unmarshal(source, &read), json.Unmarshal(template, &base)); err != nil {
		return nil, fmt.Errorf("parsing Claude settings: %w", err)
	}
	type scope struct{ matcher, arguments string }
	events, changed := claudeHookEvents(doc), false
	for event := range events {
		entries, ok := events[event].([]any)
		if !ok {
			continue
		}
		readEntries, _ := claudeHookEvents(read)[event].([]any)
		stays := make(map[scope]claudeCall)
		second := make(map[int][]int) // entry → its hooks that go
		for _, call := range claudeCallsOf(cityDir, event, entries, readEntries, claudeHookEvents(base)[event], project) {
			at := scope{call.matcher, call.arguments}
			if other, ok := stays[at]; ok {
				if call.rank >= other.rank {
					call, other = other, call
				}
				second[other.entry] = append(second[other.entry], other.hook)
				if project && call.sameAsRead {
					hooks, _ := claudeEntryHooks(jsonObject(entries[call.entry]))
					jsonObject(hooks[call.hook])["command"] = call.read
				}
			}
			stays[at] = call
		}
		if len(second) > 0 {
			events[event], changed = withoutHooks(entries, second), true
			entries, _ = events[event].([]any)
		}
		if once := withoutRepeatedEntries(entries); len(once) < len(entries) {
			events[event], changed = once, true
		}
	}
	if !changed {
		return settings, nil
	}
	return overlay.MarshalCanonicalJSON(doc)
}

// claudeCall is a hook under an event of the city's file that makes the call of a line
// of the template.
type claudeCall struct {
	entry, hook        int // where it stands
	matcher, arguments string
	rank               int    // of two texts of one call the lower stays, or the first
	read               string // the command as the file has it
	sameAsRead         bool   // the upgrade has not made another call of it
}

// claudeCallsOf returns the hooks of entries that make a call the template has under the
// event. In doubt a hook is none: a call for another city is another call, and so is one
// with something before or after it.
//
// The text with a field of the city's own, a timeout for one, ranks first, then the
// template's. gc never writes the project's file, and a session in the city's root reads
// it beside gc's. So a text there that only the upgrade made ranks last, or that session
// would run it as one more.
func claudeCallsOf(cityDir, event string, entries, readEntries []any, template any, project bool) []claudeCall {
	lines := make(map[string]string) // arguments → the template's line
	for _, entry := range jsonObjects(template) {
		for _, hook := range jsonObjects(entry["hooks"]) {
			line, _ := hook["command"].(string)
			if arguments, ok := overlay.GCCall(event, line, cityDir); ok {
				lines[arguments] = line
			}
		}
	}
	var calls []claudeCall
	for i := range entries {
		entry := jsonObject(entries[i])
		matcher, ok := claudeMatcher(entry)
		if !ok {
			continue
		}
		hooks, _ := claudeEntryHooks(entry)
		readHooks, _ := claudeEntryHooks(jsonObject(readEntries[i]))
		for j := range hooks {
			hook := jsonObject(hooks[j])
			command, _ := hook["command"].(string)
			read, _ := jsonObject(readHooks[j])["command"].(string)
			arguments, isCall := overlay.GCCall(event, command, cityDir)
			readArguments, _ := overlay.GCCall(event, read, cityDir)
			line, ofTemplate := lines[arguments]
			if !isCall || !ofTemplate || hook["type"] != "command" {
				continue
			}
			call := claudeCall{entry: i, hook: j, matcher: matcher, arguments: arguments, read: read, sameAsRead: arguments == readArguments}
			if project && read != command {
				call.rank += 4
			}
			if !hasOwnFields(entry) && !hasOwnFields(hook) {
				call.rank += 2
			}
			if command != line {
				call.rank++
			}
			calls = append(calls, call)
		}
	}
	return calls
}

// hasOwnFields reports whether a hook, or an entry, has a field that no call of gc's in
// the template has.
func hasOwnFields(object map[string]any) bool {
	for field := range object {
		if !slices.Contains([]string{"matcher", "hooks", "type", "command"}, field) {
			return true
		}
	}
	return false
}

// withoutHooks returns the entries without some of their hooks, and without an entry
// that has no hook left by it. gone holds the hooks by the place of their entry.
func withoutHooks(entries []any, gone map[int][]int) []any {
	var rest []any
	for i, entry := range entries {
		if len(gone[i]) > 0 {
			hooks, _ := claudeEntryHooks(jsonObject(entry))
			var left []any
			for j, hook := range hooks {
				if !slices.Contains(gone[i], j) {
					left = append(left, hook)
				}
			}
			if len(left) == 0 {
				continue
			}
			jsonObject(entry)["hooks"] = left
		}
		rest = append(rest, entry)
	}
	return rest
}

// withoutRepeatedEntries returns the entries without each that says the same as one before
// it, whether it wraps its hook or is a bare one.
func withoutRepeatedEntries(entries []any) []any {
	var once []any
	seen := make(map[string]bool)
	for _, entry := range entries {
		whole := entry
		if object := jsonObject(entry); object != nil {
			if _, bare := claudeEntryHooks(object); bare {
				whole = map[string]any{"matcher": "", "hooks": []any{entry}}
			}
		}
		// This cannot fail for what was parsed from JSON.
		text, _ := overlay.MarshalCanonicalJSON(whole)
		if !seen[string(text)] {
			once = append(once, entry)
		}
		seen[string(text)] = true
	}
	return once
}

// claudeHookEvents returns the events of a parsed settings file, or none.
func claudeHookEvents(settings any) map[string]any {
	events, _ := jsonObject(settings)["hooks"].(map[string]any)
	return events
}

// claudeMatcher returns the matcher of an entry, and "" for each that leaves nothing out:
// none at all, "*" and ".*". It has no answer for a matcher that is no text.
func claudeMatcher(entry map[string]any) (string, bool) {
	value, ok := entry["matcher"]
	if !ok || value == "*" || value == ".*" {
		return "", true
	}
	matcher, ok := value.(string)
	return matcher, ok
}

// withoutClaudeLinesOf returns the template without each line that the city's file
// holds itself, in today's text or an older one, in an entry that runs every time: a
// bare one, one without a matcher or one whose matcher leaves nothing out. The merge
// tells entries apart by their matcher and would let the template's stand beside it.
func withoutClaudeLinesOf(cityDir string, city, template []byte) ([]byte, error) {
	var base map[string]any
	if err := json.Unmarshal(template, &base); err != nil {
		return nil, fmt.Errorf("parsing the Claude template: %w", err)
	}
	var cityRoot any // the merge says so when it is no object
	if err := json.Unmarshal(city, &cityRoot); err != nil {
		return nil, fmt.Errorf("parsing the city's Claude settings: %w", err)
	}
	currentLines, err := oldClaudeLines()
	if err != nil {
		return nil, err
	}

	cityDoc, _ := cityRoot.(map[string]any)
	cityEvents, _ := cityDoc["hooks"].(map[string]any)
	events, _ := base["hooks"].(map[string]any)
	for event, entries := range events {
		var held []string
		calls := make(map[string]bool) // the arguments of the calls of gc the city makes itself
		for _, entry := range jsonObjects(cityEvents[event]) {
			if matcher, ok := claudeMatcher(entry); !ok || matcher != "" {
				continue
			}
			hooks, _ := claudeEntryHooks(entry)
			for _, hook := range jsonObjects(hooks) {
				if command, ok := hook["command"].(string); ok {
					held = append(held, command)
					if arguments, ok := overlay.GCCall(event, command, cityDir); ok && hook["type"] == "command" {
						calls[arguments] = true
					}
				}
			}
		}
		kept := []any{}
		for _, entry := range jsonObjects(entries) {
			hooks := slices.DeleteFunc(jsonObjects(entry["hooks"]), func(hook map[string]any) bool {
				line, _ := hook["command"].(string)
				if arguments, ok := overlay.GCCall(event, line, cityDir); ok && calls[arguments] {
					return true
				}
				return slices.ContainsFunc(held, func(command string) bool {
					return isTextOfClaudeLine(event, command, line, currentLines)
				})
			})
			if len(hooks) > 0 {
				entry["hooks"] = hooks
				kept = append(kept, entry)
			}
		}
		events[event] = kept
	}
	return overlay.MarshalCanonicalJSON(base)
}

// isTextOfClaudeLine reports whether command makes the same call of gc as the
// template's line of the event, in the text of today or in an older one.
func isTextOfClaudeLine(event, command, line string, currentLines map[claudeLine]string) bool {
	if command == line || currentLines[claudeLine{event, command}] == line {
		return true
	}
	if !isLegacyGCManagedCommand(event, command) {
		return false
	}
	for _, call := range []string{" prime --hook", " handoff ", " nudge drain --inject", " mail check --inject"} {
		if strings.Contains(command, call) && strings.Contains(line, call) {
			return true
		}
	}
	return false
}

// claudeEntryHooks returns the hooks of one entry under an event. A bare entry, one
// with neither a matcher nor hooks, is a hook itself.
func claudeEntryHooks(entry map[string]any) (hooks []any, bare bool) {
	_, hasMatcher := entry["matcher"]
	_, hasHooks := entry["hooks"]
	if !hasMatcher && !hasHooks {
		return []any{entry}, true
	}
	hooks, _ = entry["hooks"].([]any)
	return hooks, false
}

// jsonObject returns a JSON object, or none for anything else.
func jsonObject(value any) map[string]any {
	object, _ := value.(map[string]any)
	return object
}

// jsonObjects returns the objects of a JSON array and passes over anything else.
func jsonObjects(array any) []map[string]any {
	items, _ := array.([]any)
	var objects []map[string]any
	for _, item := range items {
		if object, ok := item.(map[string]any); ok {
			objects = append(objects, object)
		}
	}
	return objects
}

func claudeSettingsOverride(files claudeSettingsFiles, base []byte) (string, []byte, claudeSettingsSourceKind) {
	if files.city.exists {
		return files.city.path, files.city.data, claudeSettingsSourceCityDotClaude
	}
	// The previous !claudeFileNeedsUpgrade gates here forced cities whose
	// settings.json had stale managed-hook commands AND user customizations
	// to fall through to the "use base" branch, silently discarding their
	// customizations. desiredClaudeSettings now patches stale managed
	// commands in-place via upgradeClaudeFile before merging with base, so
	// customizations survive while managed commands get upgraded.
	if files.hook.exists && (!files.runtime.exists || !bytes.Equal(files.hook.data, files.runtime.data)) {
		return files.hook.path, files.hook.data, claudeSettingsSourceLegacyHook
	}
	if files.runtime.exists && !bytes.Equal(files.runtime.data, base) {
		return files.runtime.path, files.runtime.data, claudeSettingsSourceLegacyRuntime
	}
	return "", nil, claudeSettingsSourceNone
}

func writeCodexHooksManaged(fs fsys.FS, cityDir, dst string, data []byte) error {
	if normalized, _, err := normalizeCodexHookCommands(data, cityDir); err == nil {
		data = normalized
	}
	// The next session start has to know gc's own hooks again, by the words and the matcher
	// they get here. That this cannot be noted is no reason to fail an install that has done
	// its work: the start then leaves them in beside the pack's, until the next install.
	var root any
	existing, err := fs.ReadFile(dst)
	if err != nil {
		if _, statErr := fs.Stat(dst); statErr == nil {
			return nil
		}
		noteStaged := overlay.FollowStagedHooks(fs, dst, cityDir, nil)
		if err := writeManagedData(fs, dst, data); err != nil {
			return err
		}
		if json.Unmarshal(data, &root) == nil {
			_ = noteStaged(root)
		}
		return nil
	}
	if json.Unmarshal(existing, &root) != nil {
		return nil
	}
	noteStaged := overlay.FollowStagedHooks(fs, dst, cityDir, root)
	upgraded, changed, err := upgradeCodexHookDoc(root, existing, data, cityDir)
	if err != nil || !changed {
		return nil
	}
	if err := writeManagedData(fs, dst, upgraded); err != nil {
		return err
	}
	_ = noteStaged(root)
	return nil
}

func writeManagedData(fs fsys.FS, dst string, data []byte) error {
	dir := filepath.Dir(dst)
	if err := fs.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("creating %s: %w", dir, err)
	}
	if err := fs.WriteFile(dst, data, 0o644); err != nil {
		return fmt.Errorf("writing %s: %w", dst, err)
	}
	return nil
}

func upgradeCodexHooks(existing, desired []byte, cityDir string) ([]byte, bool, error) {
	var root any
	if err := json.Unmarshal(existing, &root); err != nil {
		return nil, false, err
	}
	return upgradeCodexHookDoc(root, existing, desired, cityDir)
}

// upgradeCodexHookDoc is upgradeCodexHooks for root, the parsed file existing, which it
// changes in place.
func upgradeCodexHookDoc(root any, existing, desired []byte, cityDir string) ([]byte, bool, error) {
	hasManagedCommand := codexHookValueHasManagedCommand(root, "")
	needsPreCompact := codexHookDocCanAddPreCompact(root)
	changed := upgradeCodexHookValue(root, "", cityDir)
	if desiredCodexPreCompactHook(desired) != nil && normalizeCodexManagedHookEntries(root) {
		changed = true
	}
	if addCodexPreCompactHook(root, desired, cityDir) {
		changed = true
	}
	data, err := overlay.MarshalCanonicalJSON(root)
	if err != nil {
		return nil, false, err
	}
	if hasManagedCommand && !needsPreCompact && !bytes.Equal(data, existing) {
		changed = true
	}
	return data, changed, nil
}

func normalizeCodexHookCommands(existing []byte, cityDir string) ([]byte, bool, error) {
	var root any
	if err := json.Unmarshal(existing, &root); err != nil {
		return nil, false, err
	}
	hasManagedCommand := codexHookValueHasManagedCommand(root, "")
	changed := upgradeCodexHookValue(root, "", cityDir)
	if normalizeCodexManagedHookEntries(root) {
		changed = true
	}
	data, err := overlay.MarshalCanonicalJSON(root)
	if err != nil {
		return nil, false, err
	}
	if hasManagedCommand && !bytes.Equal(data, existing) {
		changed = true
	}
	return data, changed, nil
}

// CodexHooksMissingManagedPreCompact reports whether data is a Gas City
// managed Codex hooks document that can be upgraded with a PreCompact hook.
func CodexHooksMissingManagedPreCompact(data []byte) bool {
	var root any
	if err := json.Unmarshal(data, &root); err != nil {
		return false
	}
	return codexHookDocCanAddPreCompact(root)
}

// CodexHooksNeedManagedUpgrade reports whether data is a recognizable Gas City
// managed Codex hooks document that would be upgraded to current managed form
// for cityDir, including explicit --city rebinding and missing PreCompact.
func CodexHooksNeedManagedUpgrade(data []byte, cityDir string) bool {
	var root any
	if err := json.Unmarshal(data, &root); err != nil {
		return false
	}
	return applyCodexManagedHookUpgrade(root, nil, cityDir)
}

func applyCodexManagedHookUpgrade(root any, desired []byte, cityDir string) bool {
	changed := upgradeCodexHookValue(root, "", cityDir)
	if addCodexPreCompactHook(root, desired, cityDir) {
		changed = true
	}
	return changed
}

func codexHookValueHasManagedCommand(v any, event string) bool {
	switch node := v.(type) {
	case map[string]any:
		for key, val := range node {
			if key == "hooks" {
				if hooksMap, ok := val.(map[string]any); ok {
					for eventName, eventVal := range hooksMap {
						if codexHookValueHasManagedCommand(eventVal, eventName) {
							return true
						}
					}
					continue
				}
			}
			if key == "command" {
				if command, ok := val.(string); ok && codexHookCommandLooksManaged(event, command) {
					return true
				}
				continue
			}
			if codexHookValueHasManagedCommand(val, event) {
				return true
			}
		}
	case []any:
		for _, elem := range node {
			if codexHookValueHasManagedCommand(elem, event) {
				return true
			}
		}
	}
	return false
}

func upgradeCodexHookValue(v any, event, cityDir string) bool {
	return rewriteCodexHookCommands(v, event, func(event, command string) (string, bool) {
		return upgradeCodexHookCommand(event, command, cityDir)
	})
}

// CodexHooksWithoutGCBinGuard returns a Codex hooks document with
// overlay.GCBinGuard taken out of every command line of gc's own, in canonical
// form, and whether there was a guard to take out. It shows what the file was
// before gc guarded it. A command that is not gc's keeps its text.
func CodexHooksWithoutGCBinGuard(data []byte) ([]byte, bool, error) {
	var root any
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&root); err != nil {
		return nil, false, fmt.Errorf("reading Codex hooks: %w", err)
	}
	guarded := rewriteCodexHookCommands(root, "", func(event, command string) (string, bool) {
		if !codexHookCommandLooksManaged(event, command) {
			return "", false
		}
		prefix := managedPathPrefix(command)
		body, found := strings.CutPrefix(strings.TrimPrefix(command, prefix), overlay.GCBinGuard)
		return prefix + body, found
	})
	plain, err := overlay.MarshalCanonicalJSON(root)
	if err != nil {
		return nil, false, fmt.Errorf("writing Codex hooks: %w", err)
	}
	return plain, guarded, nil
}

// rewriteCodexHookCommands hands every command below v to rewrite, with the
// event it belongs to, and stores the text it returns with true. It reports
// whether a command changed.
func rewriteCodexHookCommands(v any, event string, rewrite func(event, command string) (string, bool)) bool {
	switch node := v.(type) {
	case map[string]any:
		changed := false
		for key, val := range node {
			if key == "hooks" {
				if hooksMap, ok := val.(map[string]any); ok {
					for eventName, eventVal := range hooksMap {
						if rewriteCodexHookCommands(eventVal, eventName, rewrite) {
							changed = true
						}
					}
					continue
				}
			}
			if key == "command" {
				if command, ok := val.(string); ok {
					if rewritten, did := rewrite(event, command); did {
						node[key] = rewritten
						changed = true
					}
				}
				continue
			}
			if rewriteCodexHookCommands(val, event, rewrite) {
				changed = true
			}
		}
		return changed
	case []any:
		changed := false
		for _, elem := range node {
			if rewriteCodexHookCommands(elem, event, rewrite) {
				changed = true
			}
		}
		return changed
	default:
		return false
	}
}

func normalizeCodexManagedHookEntries(root any) bool {
	doc, ok := root.(map[string]any)
	if !ok {
		return false
	}
	hooksMap, ok := doc["hooks"].(map[string]any)
	if !ok {
		return false
	}
	changed := false
	for event, entriesValue := range hooksMap {
		entries, ok := entriesValue.([]any)
		if !ok {
			continue
		}
		normalized := entries[:0]
		seenManaged := map[string]bool{}
		for _, entry := range entries {
			if codexGeneratedHookEntry(entry, event) {
				if event == "SessionStart" && normalizeCodexManagedSessionStartEntry(entry) {
					changed = true
				}
				keyData, err := overlay.MarshalCanonicalJSON(entry)
				if err == nil {
					key := string(keyData)
					if seenManaged[key] {
						changed = true
						continue
					}
					seenManaged[key] = true
				}
			}
			normalized = append(normalized, entry)
		}
		if len(normalized) != len(entries) {
			hooksMap[event] = normalized
		}
	}
	return changed
}

// codexGeneratedHookEntry reports whether entry is a group as gc writes it: a
// matcher gc gives the event and nothing but gc's own command lines. A person
// who picked another matcher, or put a command, a field or a variable of their
// own into the group, chose when these commands run, so the group is theirs.
func codexGeneratedHookEntry(entry any, event string) bool {
	group, ok := entry.(map[string]any)
	if !ok {
		return false
	}
	for key := range group {
		if key != "matcher" && key != "hooks" {
			return false
		}
	}
	if matcher, present := group["matcher"]; present && matcher != "" &&
		(event != "SessionStart" || matcher != "startup") {
		return false
	}
	lines, ok := group["hooks"].([]any)
	if !ok || len(lines) == 0 {
		return false
	}
	for _, line := range lines {
		hook, ok := line.(map[string]any)
		if !ok || len(hook) != 2 || hook["type"] != "command" {
			return false
		}
		command, ok := hook["command"].(string)
		if !ok || !codexHookCommandLooksManaged(event, command) {
			return false
		}
		prefix, _, _, _, _ := parseManagedGCCommand(command)
		if strings.TrimSuffix(prefix, overlay.GCBinGuard) != managedPathPrefix(command) {
			return false // a variable of a person's stands in front of the call
		}
	}
	return true
}

func normalizeCodexManagedSessionStartEntry(entry any) bool {
	entryMap, ok := entry.(map[string]any)
	if !ok {
		return false
	}
	if matcher, ok := entryMap["matcher"].(string); !ok || matcher != "startup" {
		entryMap["matcher"] = "startup"
		return true
	}
	return false
}

func codexHookCommandLooksManaged(event, command string) bool {
	_, _, env, args, ok := parseManagedGCCommand(command)
	if !ok || markedByAPerson(event, env) {
		return false
	}
	switch event {
	case "SessionStart":
		return codexSessionStartArgsMatch(env, args) || codexLegacySessionStartRunArgsMatch(args)
	case "PreCompact":
		return codexPreCompactArgsMatch(args)
	case "UserPromptSubmit":
		return codexManagedPromptArgsMatch(args, "codex")
	default:
		return codexSessionStartArgsMatch(env, args) ||
			codexLegacySessionStartRunArgsMatch(args) ||
			codexPreCompactArgsMatch(args) ||
			codexManagedPromptArgsMatch(args, "codex")
	}
}

// markedByAPerson reports whether the variables before a call of gc under one of these two
// events name an event. gc marks only its start line, and the upgrade would take the mark
// off.
func markedByAPerson(event string, env map[string]string) bool {
	_, marked := env["GC_HOOK_EVENT_NAME"]
	return marked && (event == "PreCompact" || event == "UserPromptSubmit")
}

func upgradeCodexHookCommand(event, command, cityDir string) (string, bool) {
	guarded := guardGCBinCall(command)
	prefix, gcToken, env, args, ok := parseManagedGCCommand(guarded)
	if !ok || markedByAPerson(event, env) {
		return "", false
	}
	switch event {
	case "SessionStart":
		if !codexSessionStartArgsMatch(env, args) && !codexLegacySessionStartRunArgsMatch(args) {
			return "", false
		}
		desired := sessionStartCurrentFormBody(cityDir, gcToken)
		return prefix + desired, strings.TrimPrefix(command, prefix) != desired
	case "PreCompact":
		if !codexPreCompactArgsMatch(args) {
			return "", false
		}
		desired := preCompactCurrentFormBody(cityDir, gcToken)
		return prefix + desired, strings.TrimPrefix(command, prefix) != desired
	case "UserPromptSubmit":
		upgraded, _ := upgradeManagedPromptHookCommand(guarded, "codex", cityDir)
		return upgraded, upgraded != "" && upgraded != command
	default:
		if upgraded, _ := upgradeManagedPromptHookCommand(guarded, "codex", cityDir); upgraded != "" && upgraded != command {
			return upgraded, true
		}
		if codexSessionStartArgsMatch(env, args) || codexLegacySessionStartRunArgsMatch(args) {
			desired := sessionStartCurrentFormBody(cityDir, gcToken)
			return prefix + desired, strings.TrimPrefix(command, prefix) != desired
		}
		if codexPreCompactArgsMatch(args) {
			desired := preCompactCurrentFormBody(cityDir, gcToken)
			return prefix + desired, strings.TrimPrefix(command, prefix) != desired
		}
		return "", false
	}
}

// guardGCBinCall puts overlay.GCBinGuard behind the PATH export of a managed
// command that calls gc by GC_BIN and does not have the guard yet. Any other
// command comes back as it is.
func guardGCBinCall(command string) string {
	_, gcToken, _, _, ok := parseManagedGCCommand(command)
	if !ok || gcToken != managedGCBinInvocation {
		return command
	}
	prefix := managedPathPrefix(command)
	body := strings.TrimPrefix(command, prefix)
	if strings.HasPrefix(body, overlay.GCBinGuard) {
		return command
	}
	return prefix + overlay.GCBinGuard + body
}

// managedPathPrefix returns the PATH export gc put in front of command, or "".
func managedPathPrefix(command string) string {
	for _, prefix := range []string{canonicalGCPathPrefix, canonicalGCPathPrefixAppend} {
		if strings.HasPrefix(command, prefix) {
			return prefix
		}
	}
	return ""
}

func managedPromptHookRunPrefix(cityDir, gcToken string) string {
	return gcToken + ` ` + codexCityFlag(cityDir) + `hook run --timeout 15s --timeout-exit-code 0 -- `
}

func upgradeManagedPromptHookCommand(command, hookFormat, cityDir string) (string, bool) {
	prefix, gcToken, _, args, ok := parseManagedGCCommand(command)
	if !ok {
		return "", false
	}
	target, ok := codexManagedPromptTargetArgs(args, hookFormat)
	if !ok {
		return "", false
	}
	desired := managedPromptHookRunPrefix(cityDir, gcToken) + target
	return prefix + desired, strings.TrimPrefix(command, prefix) != desired
}

func codexCityFlag(cityDir string) string {
	cityDir = strings.TrimSpace(cityDir)
	if cityDir == "" {
		return ""
	}
	return `--city ` + shellquote.Quote(cityDir) + ` `
}

func isCodexSessionStartCommandBody(body string) bool {
	env, args, ok := parseGCCommandBody(body)
	if !ok {
		return false
	}
	if event, ok := env["GC_HOOK_EVENT_NAME"]; ok && event != "SessionStart" {
		return false
	}
	if len(args) == 2 && args[0] == "prime" && args[1] == "--hook" {
		return true
	}
	return len(args) == 4 && args[0] == "prime" && args[1] == "--hook" && args[2] == "--hook-format" && args[3] == "codex"
}

func isCodexPreCompactCommandBody(body string) bool {
	_, args, ok := parseGCCommandBody(body)
	if !ok || len(args) < 2 || args[0] != "handoff" {
		return false
	}
	switch {
	case len(args) == 2 && args[1] == "context cycle":
		return true
	case len(args) == 3 && args[1] == "--auto" && args[2] == "context cycle":
		return true
	case len(args) == 5 && args[1] == "--auto" && args[2] == "--hook-format" && args[3] == "codex" && args[4] == "context cycle":
		return true
	default:
		return false
	}
}

func codexManagedPromptTarget(body, hookFormat string) bool {
	_, args, ok := parseGCCommandBody(body)
	if !ok {
		return false
	}
	if len(args) >= 3 && args[0] == "nudge" && args[1] == "drain" && args[2] == "--inject" {
		_, ok := managedPromptTarget("nudge drain --inject", args[3:], hookFormat)
		return ok
	}
	if len(args) >= 3 && args[0] == "mail" && args[1] == "check" && args[2] == "--inject" {
		_, ok := managedPromptTarget("mail check --inject", args[3:], hookFormat)
		return ok
	}
	if len(args) < 8 || args[0] != "hook" || args[1] != "run" {
		return false
	}
	if args[2] != "--timeout" || args[3] != "15s" || args[4] != "--timeout-exit-code" || args[5] != "0" || args[6] != "--" {
		return false
	}
	targetArgs := args[7:]
	switch {
	case len(targetArgs) >= 3 && targetArgs[0] == "nudge" && targetArgs[1] == "drain" && targetArgs[2] == "--inject":
		_, ok := managedPromptTarget("nudge drain --inject", targetArgs[3:], hookFormat)
		return ok
	case len(targetArgs) >= 3 && targetArgs[0] == "mail" && targetArgs[1] == "check" && targetArgs[2] == "--inject":
		_, ok := managedPromptTarget("mail check --inject", targetArgs[3:], hookFormat)
		return ok
	default:
		return false
	}
}

func managedPromptTarget(base string, rest []string, hookFormat string) (string, bool) {
	if len(rest) == 0 {
		if hookFormat == "" {
			return base, true
		}
		return base + ` --hook-format ` + hookFormat, true
	}
	if hookFormat == "" {
		return "", false
	}
	if len(rest) == 2 && rest[0] == "--hook-format" && rest[1] == hookFormat {
		return base + ` --hook-format ` + hookFormat, true
	}
	return "", false
}

func parseGCCommandBody(body string) (map[string]string, []string, bool) {
	tokens := shellquote.Split(body)
	if len(tokens) == 0 {
		return nil, nil, false
	}
	env := map[string]string{}
	i := 0
	for i < len(tokens) && strings.Contains(tokens[i], "=") && !strings.HasPrefix(tokens[i], "=") {
		key, value, ok := strings.Cut(tokens[i], "=")
		if !ok || key == "" {
			break
		}
		if !isManagedGCCommandEnvKey(key) {
			return nil, nil, false
		}
		env[key] = value
		i++
	}
	if i >= len(tokens) || tokens[i] != "gc" {
		return nil, nil, false
	}
	args := tokens[i+1:]
	if len(args) >= 2 && args[0] == "--city" {
		args = args[2:]
	} else if len(args) >= 1 && strings.HasPrefix(args[0], "--city=") {
		args = args[1:]
	}
	return env, args, true
}

func isManagedGCCommandEnvKey(key string) bool {
	switch key {
	case "GC_MANAGED_SESSION_HOOK", "GC_HOOK_EVENT_NAME":
		return true
	default:
		return false
	}
}

// parseManagedGCCommand cuts a hook command that gc wrote into the text in front
// of the managed environment (PATH export, GC_BIN guard, extra environment), the
// gc token, the environment and gc's arguments without --city.
func parseManagedGCCommand(command string) (string, string, map[string]string, []string, bool) {
	pathPrefix := managedPathPrefix(command)
	prefix := pathPrefix
	body := strings.TrimPrefix(command, pathPrefix)
	if rest, guarded := strings.CutPrefix(body, overlay.GCBinGuard); guarded {
		prefix += overlay.GCBinGuard
		body = rest
	}
	tokens := shellquote.Split(body)
	if len(tokens) == 0 {
		return "", "", nil, nil, false
	}
	env := map[string]string{}
	var envTokens []string
	var extraEnvTokens []string
	i := 0
	hasManagedEnv := false
	for i < len(tokens) && strings.Contains(tokens[i], "=") && !strings.HasPrefix(tokens[i], "=") {
		key, value, ok := strings.Cut(tokens[i], "=")
		if !ok || key == "" {
			break
		}
		if isManagedGCCommandEnvKey(key) {
			hasManagedEnv = true
		} else {
			extraEnvTokens = append(extraEnvTokens, tokens[i])
		}
		env[key] = value
		envTokens = append(envTokens, tokens[i])
		i++
	}
	var gcToken string
	switch {
	case i < len(tokens) && tokens[i] == "gc":
		gcToken = "gc"
	case i < len(tokens) && tokens[i] == managedGCBinToken:
		gcToken = managedGCBinInvocation
	default:
		return "", "", nil, nil, false
	}
	if len(envTokens) > 0 && pathPrefix == "" && !hasManagedEnv {
		return "", "", nil, nil, false
	}
	if len(extraEnvTokens) > 0 {
		prefix += shellquote.Join(extraEnvTokens) + " "
	}
	args := tokens[i+1:]
	if len(args) >= 2 && args[0] == "--city" {
		args = args[2:]
	} else if len(args) >= 1 && strings.HasPrefix(args[0], "--city=") {
		args = args[1:]
	}
	return prefix, gcToken, env, args, true
}

func codexSessionStartArgsMatch(env map[string]string, args []string) bool {
	if event, ok := env["GC_HOOK_EVENT_NAME"]; ok && event != "SessionStart" {
		return false
	}
	if len(args) == 2 && args[0] == "prime" && args[1] == "--hook" {
		return true
	}
	return len(args) == 4 && args[0] == "prime" && args[1] == "--hook" && args[2] == "--hook-format" && args[3] == "codex"
}

func codexLegacySessionStartRunArgsMatch(args []string) bool {
	if len(args) < 8 || args[0] != "hook" || args[1] != "run" {
		return false
	}
	if args[2] != "--timeout" || args[3] != "15s" || args[4] != "--timeout-exit-code" || args[5] != "0" || args[6] != "--" {
		return false
	}
	targetArgs := args[7:]
	return len(targetArgs) == 2 && targetArgs[0] == "prime" && targetArgs[1] == "--hook" ||
		(len(targetArgs) == 4 && targetArgs[0] == "prime" && targetArgs[1] == "--hook" && targetArgs[2] == "--hook-format" && targetArgs[3] == "codex")
}

func codexPreCompactArgsMatch(args []string) bool {
	if len(args) < 2 || args[0] != "handoff" {
		return false
	}
	switch {
	case len(args) == 2 && args[1] == "context cycle":
		return true
	case len(args) == 3 && args[1] == "--auto" && args[2] == "context cycle":
		return true
	case len(args) == 5 && args[1] == "--auto" && args[2] == "--hook-format" && args[3] == "codex" && args[4] == "context cycle":
		return true
	default:
		return false
	}
}

func codexManagedPromptArgsMatch(args []string, hookFormat string) bool {
	_, ok := codexManagedPromptTargetArgs(args, hookFormat)
	if ok {
		return true
	}
	if hookFormat != "" {
		_, ok = codexManagedPromptTargetArgs(args, "")
	}
	return ok
}

func codexManagedPromptTargetArgs(args []string, hookFormat string) (string, bool) {
	if len(args) >= 3 && args[0] == "nudge" && args[1] == "drain" && args[2] == "--inject" {
		return managedPromptTarget("nudge drain --inject", args[3:], hookFormat)
	}
	if len(args) >= 3 && args[0] == "mail" && args[1] == "check" && args[2] == "--inject" {
		return managedPromptTarget("mail check --inject", args[3:], hookFormat)
	}
	if len(args) < 8 || args[0] != "hook" || args[1] != "run" {
		return "", false
	}
	if args[2] != "--timeout" || args[3] != "15s" || args[4] != "--timeout-exit-code" || args[5] != "0" || args[6] != "--" {
		return "", false
	}
	targetArgs := args[7:]
	switch {
	case len(targetArgs) >= 3 && targetArgs[0] == "nudge" && targetArgs[1] == "drain" && targetArgs[2] == "--inject":
		return managedPromptTarget("nudge drain --inject", targetArgs[3:], hookFormat)
	case len(targetArgs) >= 3 && targetArgs[0] == "mail" && targetArgs[1] == "check" && targetArgs[2] == "--inject":
		return managedPromptTarget("mail check --inject", targetArgs[3:], hookFormat)
	default:
		return "", false
	}
}

func addCodexPreCompactHook(root any, desired []byte, cityDir string) bool {
	if !codexHookDocCanAddPreCompact(root) {
		return false
	}
	doc := root.(map[string]any)
	hooksMap := doc["hooks"].(map[string]any)
	preCompact := desiredCodexPreCompactHook(desired)
	if preCompact == nil {
		return false
	}
	if prefix, gcToken, ok := findCodexManagedCommandShape(root); ok {
		rewriteCodexCommands(preCompact, guardGCBinCall(prefix+preCompactCurrentFormBody(cityDir, gcToken)))
	}
	hooksMap["PreCompact"] = preCompact
	return true
}

// findCodexManagedCommandShape scans an existing managed Codex hooks doc for
// any recognized managed command and reports the shape (PATH-prefix and gc
// invocation token) it uses, so a newly-added hook (PreCompact) can be
// reconstructed in the same shape instead of always emitting the embedded
// overlay's shape verbatim. The prefix is re-derived from the original
// command text via direct HasPrefix checks against the two known constants,
// not from parseManagedGCCommand's combined prefix return, so that any extra
// env tokens a user added to an existing managed command never leak into the
// freshly-added command.
func findCodexManagedCommandShape(v any) (string, string, bool) {
	var prefix, gcToken string
	var found bool
	var walk func(any, string)
	walk = func(node any, event string) {
		if found {
			return
		}
		switch n := node.(type) {
		case map[string]any:
			for key, val := range n {
				if found {
					return
				}
				if key == "hooks" {
					if hooksMap, ok := val.(map[string]any); ok {
						for eventName, eventVal := range hooksMap {
							walk(eventVal, eventName)
						}
						continue
					}
				}
				if key == "command" {
					if command, ok := val.(string); ok && codexHookCommandLooksManaged(event, command) {
						prefix = managedPathPrefix(command)
						if _, token, _, _, ok := parseManagedGCCommand(command); ok {
							gcToken = token
							found = true
						}
					}
					continue
				}
				walk(val, event)
			}
		case []any:
			for _, elem := range n {
				walk(elem, event)
			}
		}
	}
	walk(v, "")
	return prefix, gcToken, found
}

// rewriteCodexCommands overwrites every "command" leaf found in v in place
// with command, walking arbitrary managed-hook JSON structure (a single hook
// entry, an event's entry list, or a full hooks map).
func rewriteCodexCommands(v any, command string) {
	switch n := v.(type) {
	case map[string]any:
		for key, val := range n {
			if key == "command" {
				if _, ok := val.(string); ok {
					n[key] = command
				}
				continue
			}
			rewriteCodexCommands(val, command)
		}
	case []any:
		for _, elem := range n {
			rewriteCodexCommands(elem, command)
		}
	}
}

func codexHookDocCanAddPreCompact(root any) bool {
	doc, ok := root.(map[string]any)
	if !ok || !codexHookDocLooksManaged(doc) {
		return false
	}
	hooksMap, ok := doc["hooks"].(map[string]any)
	if !ok {
		return false
	}
	if _, exists := hooksMap["PreCompact"]; exists {
		return false
	}
	return true
}

func codexHookDocLooksManaged(doc map[string]any) bool {
	var found bool
	var walk func(any)
	walk = func(v any) {
		if found {
			return
		}
		switch node := v.(type) {
		case map[string]any:
			if hooksMap, ok := node["hooks"].(map[string]any); ok {
				for eventName, val := range hooksMap {
					if codexHookValueHasManagedCommand(val, eventName) {
						found = true
						return
					}
				}
			}
			for _, val := range node {
				walk(val)
			}
		case []any:
			for _, val := range node {
				walk(val)
			}
		}
	}
	walk(doc)
	return found
}

func desiredCodexPreCompactHook(desired []byte) any {
	if len(desired) == 0 {
		var err error
		desired, err = iofs.ReadFile(core.PackFS, path.Join("overlay", "per-provider", "codex", ".codex", "hooks.json"))
		if err != nil {
			return nil
		}
	}
	var doc struct {
		Hooks map[string]any `json:"hooks"`
	}
	if err := json.Unmarshal(desired, &doc); err != nil {
		return nil
	}
	return doc.Hooks["PreCompact"]
}

// writeClaudeSettings brings each of files to data and leaves one alone that holds it
// already. What it has to know of a file it asks before the first write. The data
// goes to a temp file and is renamed into place, so that another install, or a
// session that starts, reads the old file or the new one and never half of one. An
// existing file keeps its mode, and a link stays: the file it points to is written.
func writeClaudeSettings(fs fsys.FS, data []byte, files ...claudeSettingsFile) error {
	type write struct {
		path, target string
		mode         os.FileMode
	}
	var writes []write
	for _, file := range files {
		if file.exists && bytes.Equal(file.data, data) {
			continue
		}
		target, err := fsys.ResolveSymlinks(fs, file.path)
		if err != nil {
			return fmt.Errorf("writing %s: %w", file.path, err)
		}
		mode := os.FileMode(0o644)
		if file.exists {
			info, err := fs.Stat(target)
			if err != nil {
				return fmt.Errorf("reading the mode of %s: %w", file.path, err)
			}
			mode = info.Mode().Perm()
		}
		writes = append(writes, write{path: file.path, target: target, mode: mode})
	}
	for _, w := range writes {
		dir := filepath.Dir(w.path)
		if err := fs.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("creating %s: %w", dir, err)
		}
		if err := fsys.WriteFileAtomic(fs, w.target, data, w.mode); err != nil {
			return fmt.Errorf("writing %s: %w", w.path, err)
		}
	}
	return nil
}

// claudeFileNeedsUpgrade reports whether the existing settings.json contains
// known legacy forms of managed gascity hook commands or matchers that would
// be patched by upgradeClaudeFile. Used by installClaude to decide whether
// to overwrite the legacy hook-file path; claudeSettingsOverride no
// longer gates on this since desiredClaudeSettings applies the upgrade
// in-place before merge.
//
// The previous implementation enumerated 16 byte-exact transforms of the
// embedded template and matched the user's bytes against that set. Any
// custom addition (e.g. an extra Stop hook entry) defeated every variant
// match, so cities with customizations never received upstream fixes —
// most notably the PreCompact `--auto` patch from commit 7b3b913a, which
// landed weeks before this rewrite but never propagated to cities like
// pipex-city that had drifted from the canonical embedded shape.
func claudeFileNeedsUpgrade(existing []byte) bool {
	_, changed, err := upgradeClaudeFile(existing)
	if err != nil {
		return false
	}
	return changed
}

// upgradeClaudeFile parses the existing Claude settings.json and patches
// known legacy forms of managed gascity hook commands and matchers to their
// current shape. Walks the hook events so upgrades can be event-aware
// (e.g. SessionStart matcher upgrade, PreCompact command upgrade); custom
// hook events and custom commands are preserved semantically — their
// command strings and entry contents are untouched, though
// MarshalCanonicalJSON may reorder keys or arrays when an upgrade
// rewrite is applied.
//
// Returns the (possibly re-marshaled) JSON bytes and whether any patch
// was applied.
func upgradeClaudeFile(existing []byte) ([]byte, bool, error) {
	currentLines, err := oldClaudeLines()
	if err != nil {
		return nil, false, err
	}
	return upgradeClaudeFileTo(existing, currentLines)
}

// upgradeClaudeFileTo is upgradeClaudeFile with the lines of the last step given:
// see upgradeClaudeHookEntry. Without any, an old line of the template stays.
func upgradeClaudeFileTo(existing []byte, currentLines map[claudeLine]string) ([]byte, bool, error) {
	var root any
	if err := json.Unmarshal(existing, &root); err != nil {
		return nil, false, err
	}
	rootMap, ok := root.(map[string]any)
	if !ok {
		return existing, false, nil
	}
	hooks, ok := rootMap["hooks"].(map[string]any)
	if !ok {
		return existing, false, nil
	}
	changed := false
	for event, entries := range hooks {
		entriesArr, ok := entries.([]any)
		if !ok {
			continue
		}
		for _, entry := range entriesArr {
			entryMap, ok := entry.(map[string]any)
			if !ok {
				continue
			}
			if upgradeClaudeHookEntry(event, entryMap, currentLines) {
				changed = true
			}
		}
	}
	if !changed {
		return existing, false, nil
	}
	data, err := overlay.MarshalCanonicalJSON(root)
	if err != nil {
		return nil, false, err
	}
	return data, true, nil
}

// upgradeClaudeHookEntry applies event-aware upgrades to a single
// {matcher, hooks: [...]} entry under one of the hook event arrays, or to a bare
// entry, which is a hook itself.
//
// Upgrade applies only when the entry is identifiable as a GC-managed
// legacy entry — at least one hook command must match a known legacy
// form via isLegacyGCManagedCommand. User-authored entries that happen
// to share an empty matcher or a wrapper that prefixes "gc prime --hook"
// are left untouched.
//
// currentLines is oldClaudeLines: a command that is one of its keys, whole,
// becomes the template's line.
func upgradeClaudeHookEntry(event string, entry map[string]any, currentLines map[claudeLine]string) bool {
	hookCmds, bare := claudeEntryHooks(entry)

	// First pass: identify whether this entry has the GC-managed legacy
	// shape (via at least one recognizable legacy command body), and
	// upgrade any commands that match a known legacy form.
	changed := false
	hasManagedCommand := false
	for _, h := range hookCmds {
		hMap, ok := h.(map[string]any)
		if !ok {
			continue
		}
		cmd, ok := hMap["command"].(string)
		if !ok {
			continue
		}
		if isLegacyGCManagedCommand(event, cmd) {
			hasManagedCommand = true
		}
		upgraded, didUpgrade := upgradeClaudeHookCommand(event, cmd)
		if !didUpgrade {
			upgraded = cmd
		}
		// Last, because the upgrade above may have just written one of these lines.
		if current, ok := currentLines[claudeLine{event, upgraded}]; ok {
			upgraded = current
		}
		if upgraded != cmd {
			hMap["command"] = upgraded
			changed = true
		}
	}

	// Second pass: normalize matcher only when the entry is identifiably
	// GC-managed. Blocks user-authored SessionStart entries with
	// matcher:"" from being silently rewritten to "startup".
	if event == "SessionStart" && hasManagedCommand {
		if bare {
			hook := maps.Clone(entry)
			clear(entry)
			entry["matcher"], entry["hooks"] = "", []any{hook}
		}
		if matcher, ok := entry["matcher"].(string); ok && matcher == "" {
			entry["matcher"] = "startup"
			changed = true
		}
	}
	return changed
}

// canonicalGCPathPrefix is the env-setup prefix gc prepended to its managed
// hook commands before canonicalGCPathPrefixAppend. Legacy command bodies
// always appear either bare or with this prefix; user-wrapped variants never
// have this exact prefix.
const canonicalGCPathPrefix = `export PATH="$HOME/go/bin:$HOME/.local/bin:$PATH" && `

// canonicalGCPathPrefixAppend is the current-form env-setup prefix: it
// appends the gc install dirs to PATH instead of prepending them, so a
// pre-existing "gc" already on the user's PATH is never shadowed by a
// stale binary under $HOME/go/bin or $HOME/.local/bin (gc-af7ad8a0fe).
// Recognized alongside canonicalGCPathPrefix by parseManagedGCCommand (the
// Codex/prompt-hook upgrade path); the Claude legacy helpers
// (commandBodyAfterCanonicalPrefix, isLegacyGCManagedCommand) still strip
// only the prepend form.
const canonicalGCPathPrefixAppend = `export PATH="$PATH:$HOME/go/bin:$HOME/.local/bin" && `

// managedGCBinToken is the dequoted form of the current-form gc invocation
// token as shellquote.Split tokenizes it (quotes stripped, no $ expansion).
// managedGCBinInvocation is the same token in its quoted, source-text form,
// used when reconstructing a command string. Both forms are recognized on
// parse; which one round-trips on upgrade depends on which shape the
// original command already used (shape-preserving upgrades never flip a
// bare "gc" to "${GC_BIN:-gc}" or vice versa; oldClaudeLines is no such
// upgrade, it takes the template's line as it is).
const (
	managedGCBinToken      = `${GC_BIN:-gc}`
	managedGCBinInvocation = `"${GC_BIN:-gc}"`
)

// claudeLine is one hook command of a Claude settings file and its event.
type claudeLine struct{ event, command string }

// oldClaudeLines maps each of the five lines of the Claude template before
// today's to the line the template has today for the same call. The old lines
// stand here as they were written; the present ones are read from the template,
// so they are written down once. The call's arguments find the template's line:
// if the template changes them, the row needs words to find it by.
var oldClaudeLines = sync.OnceValues(func() (map[claudeLine]string, error) {
	data, err := readEmbedded()
	if err != nil {
		return nil, err
	}
	var template struct {
		Hooks map[string][]struct {
			Hooks []struct {
				Command string `json:"command"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(data, &template); err != nil {
		return nil, fmt.Errorf("parsing the Claude template: %w", err)
	}
	lines := map[claudeLine]string{}
	for _, old := range []struct{ event, start, args string }{
		{"SessionStart", canonicalGCPathPrefix + `GC_MANAGED_SESSION_HOOK=1 GC_HOOK_EVENT_NAME=SessionStart gc `, `prime --hook --hook-format codex`},
		{"SessionStart", canonicalGCPathPrefixAppend + managedGCBinInvocation + ` `, `hook run --timeout 5s --timeout-exit-code 0 --optional-pack -- slack context-reset`},
		{"PreCompact", canonicalGCPathPrefix + `gc `, `handoff --auto "context cycle"`},
		{"UserPromptSubmit", canonicalGCPathPrefix + `gc `, `hook run --timeout 15s --timeout-exit-code 0 -- nudge drain --inject`},
		{"UserPromptSubmit", canonicalGCPathPrefix + `gc `, `hook run --timeout 15s --timeout-exit-code 0 -- mail check --inject`},
	} {
		line := claudeLine{old.event, old.start + old.args}
		for _, entry := range template.Hooks[old.event] {
			for _, hook := range entry.Hooks {
				if strings.Contains(hook.Command, old.args) {
					lines[line] = hook.Command
				}
			}
		}
		if lines[line] == "" {
			return nil, fmt.Errorf("the Claude template has no %s line with %q", old.event, old.args)
		}
	}
	return lines, nil
})

// commandBodyAfterCanonicalPrefix returns the portion of command following
// the canonical gc PATH-export prefix if present, else returns command
// unchanged. Used to anchor legacy-form matching against the post-prefix
// body without matching arbitrary user-authored prefixes.
func commandBodyAfterCanonicalPrefix(command string) string {
	return strings.TrimPrefix(command, canonicalGCPathPrefix)
}

// isLegacyGCManagedCommand reports whether a hook command body matches a
// known legacy form (or the already-upgraded current SessionStart form)
// that gc previously generated. Used to gate matcher normalization in
// upgradeClaudeHookEntry — user-authored commands that wrap,
// suffix-append, or otherwise extend the legacy form (e.g.
// "my-wrapper gc prime --hook --foo", "gc prime --hook --foo",
// `gc prime --hook && my-extra-step`, or the current-form preamble
// with extra trailing args appended) return false and are left alone.
// All recognition paths require exact-body match — gc has only ever
// emitted these tokens as the complete command body, never with
// trailing args.
//
// What only a person writes into such a call makes it theirs too, see hasOwnTarget.
func isLegacyGCManagedCommand(event, command string) bool {
	if hasOwnTarget(event, command) {
		return false
	}
	body := commandBodyAfterCanonicalPrefix(command)
	switch event {
	case "PreCompact":
		return equalsLegacyCommandBody(body, "gc prime --hook") ||
			equalsLegacyCommandBody(body, `gc handoff "context cycle"`) ||
			equalsLegacyCommandBody(body, `gc handoff --auto "context cycle"`) ||
			isCodexPreCompactCommandBody(body)
	case "SessionStart":
		return equalsLegacyCommandBody(body, "gc prime --hook") ||
			equalsLegacyCommandBody(body, "gc prime --hook --hook-format codex") ||
			equalsLegacyCommandBody(body, sessionStartPreviousManagedFormBody) ||
			isCodexSessionStartCommandBody(body)
	case "UserPromptSubmit":
		return equalsLegacyCommandBody(body, `gc nudge drain --inject`) ||
			equalsLegacyCommandBody(body, `gc mail check --inject`) ||
			codexManagedPromptTarget(body, "")
	}
	return false
}

// hasOwnTarget reports whether a hook command calls gc for a city it names, or with the
// mark of an event. gc has never written a city into Claude's settings, and marks only
// the start of a session.
func hasOwnTarget(event, command string) bool {
	words := shellquote.Split(command)
	for i, word := range words {
		if marked, ok := strings.CutPrefix(word, "GC_HOOK_EVENT_NAME="); ok && (marked != event || event != "SessionStart") {
			return true
		}
		program := i > 0 && (words[i-1] == "gc" || words[i-1] == managedGCBinToken)
		if program && (word == "--city" || strings.HasPrefix(word, "--city=")) {
			return true
		}
	}
	return false
}

// sessionStartCurrentFormBody is the canonical current-form managed
// SessionStart command body (post-canonical-PATH-prefix). Recognized
// via exact-body match in isLegacyGCManagedCommand so an already-upgraded
// entry still gates matcher normalization, without matching user
// commands that prefix-collide with the GC_MANAGED_SESSION_HOOK= or
// full env-var preamble. If gc ever extends the current-form command
// with additional arguments, update this constant alongside the
// emission site so legacy detection remains tight.
func sessionStartCurrentFormBody(cityDir, gcToken string) string {
	return `GC_MANAGED_SESSION_HOOK=1 GC_HOOK_EVENT_NAME=SessionStart ` + gcToken + ` ` + codexCityFlag(cityDir) + `prime --hook --hook-format codex`
}

const sessionStartPreviousManagedFormBody = `GC_MANAGED_SESSION_HOOK=1 GC_HOOK_EVENT_NAME=SessionStart gc prime --hook`

// preCompactCurrentFormBody is the canonical current-form managed PreCompact
// command body (post-canonical-PATH-prefix). If gc ever extends this command
// with additional arguments, update this constant alongside the emission site.
func preCompactCurrentFormBody(cityDir, gcToken string) string {
	return gcToken + ` ` + codexCityFlag(cityDir) + `handoff --auto --hook-format codex "context cycle"`
}

// equalsLegacyCommandBody reports whether the command body is exactly the
// legacy token. gc historically emitted these tokens as the complete
// command body (possibly with the canonical PATH-export prefix), never
// with trailing arguments or chained commands. Treating any deviation —
// wrappers, suffix-appended flags, "&&" chains, suffix-token collisions
// like "gc prime --hookable" — as user authorship and leaving the
// command alone is the only safe classification for an upgrade pass that
// silently rewrites managed entries.
func equalsLegacyCommandBody(command, token string) bool {
	return command == token
}

// upgradeClaudeHookCommand returns the upgraded form of an event-scoped
// command if it matches a known legacy shape via exact-body match.
// Returns ("", false) when no upgrade applies.
//
// The match anchors against the command body following the canonical
// gc PATH-export prefix (or against the bare body if there is no
// prefix), and requires that body to equal a known legacy form
// verbatim. This permits gc's own legacy commands (which always carry
// the canonical PATH prefix and have no trailing args) to upgrade,
// while blocking wrapped variants ("my-wrapper gc prime --hook --foo")
// and suffix-appended variants ("gc prime --hook --foo",
// `gc prime --hook && my-step`) from matching and being silently
// rewritten.
func upgradeClaudeHookCommand(event, command string) (string, bool) {
	body := commandBodyAfterCanonicalPrefix(command)
	switch event {
	case "PreCompact":
		// Older legacy: PreCompact used `gc prime --hook` before
		// `gc handoff` was introduced. Upgrade to the current
		// `gc handoff --auto "context cycle"` form. Tested first
		// because it changes the same trailing token the bare-handoff
		// form would otherwise patch.
		if equalsLegacyCommandBody(body, `gc prime --hook`) {
			return strings.Replace(command, `gc prime --hook`, `gc handoff --auto "context cycle"`, 1), true
		}
		// Legacy: bare `gc handoff "context cycle"` (no --auto)
		// requests a controller restart on every Claude Code
		// compaction event, killing the session (gc-flp1). Upstream
		// fix landed in commit 7b3b913a; this patches existing cities.
		if equalsLegacyCommandBody(body, `gc handoff "context cycle"`) {
			return strings.Replace(command, `gc handoff "context cycle"`, `gc handoff --auto "context cycle"`, 1), true
		}
	case "SessionStart":
		// Legacy: bare `gc prime --hook` without the
		// GC_MANAGED_SESSION_HOOK / GC_HOOK_EVENT_NAME env vars the
		// current managed form expects.
		if equalsLegacyCommandBody(body, `gc prime --hook`) ||
			equalsLegacyCommandBody(body, `gc prime --hook --hook-format codex`) ||
			equalsLegacyCommandBody(body, sessionStartPreviousManagedFormBody) {
			prefix := strings.TrimSuffix(command, body)
			return prefix + sessionStartCurrentFormBody("", "gc"), true
		}
	case "UserPromptSubmit":
		// A guarded line is the current form, whatever a person added to it. One with a
		// target of its own is a person's, and would lose that here.
		if strings.Contains(command, overlay.GCBinGuard) || hasOwnTarget(event, command) {
			return "", false
		}
		return upgradeManagedPromptHookCommand(command, "", "")
	}
	return "", false
}
