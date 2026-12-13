package hooks

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/gastownhall/gascity/internal/citylayout"
	"github.com/gastownhall/gascity/internal/fsys"
	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/syntax"
)

// codexHookListingVersion versions the saved listing; a listing of any other
// version is ignored and the launcher inspects again.
const codexHookListingVersion = 1

// codexHookListing is what one launcher inspection established for a session
// workdir: the managed hook keys and hashes Codex listed for exact hooks.json
// bytes, the keys of managed hooks the user had disabled, and the CODEX_HOME
// whose config.toml holds those decisions. A later start reuses it, checked
// against that live config.toml, instead of starting the launcher again. The
// hashes and CODEX_HOME are Codex's own answers; gc never computes a hook
// hash.
//
// InputsSHA256 binds the listing to what gc can see deciding those answers
// (see codexLaunchInputs). What a wrapper script decides internally (its own
// CODEX_HOME, the Codex build it resolves) is not visible to gc: after
// changing those, remove the city's codex-hook-trust cache directory so the
// next start of each lane inspects again.
type codexHookListing struct {
	Version      int                `json:"version"`
	HooksSHA256  string             `json:"hooks_sha256"`
	InputsSHA256 string             `json:"inputs_sha256"`
	CodexHome    string             `json:"codex_home"`
	Records      []codexTrustRecord `json:"records"`
	Disabled     []string           `json:"disabled,omitempty"`
}

// codexHookListingPath names the saved listing for one launcher and workdir
// in the city cache.
func codexHookListingPath(cityDir, launcher, workDir string) string {
	return citylayout.CachePath(cityDir, "codex-hook-trust", sha256Hex([]byte(launcher+"\x00"+workDir))+".json")
}

// codexLaunchInputs digests what, besides the launcher text and the workdir
// that name the listing, decides what the launcher's Codex reports and which
// listed hooks gc trusts:
//   - HOME, CODEX_HOME and every variable the launcher expands, as this
//     process inherited them (pre_start passes the session environment, and
//     the launcher inherits the same);
//   - the executable files the launcher's terminal command runs (see
//     codexLauncherExecutables), so upgrading or editing one inspects again;
//   - the managed-hook allow-list for the city.
//
// It fails when gc cannot name those executables without running the shell;
// such a launcher is inspected on every start and never saved.
func codexLaunchInputs(launcher, cityDir string) (string, error) {
	file, err := parseCodexLauncher(launcher)
	if err != nil {
		return "", err
	}
	executables, ok := codexLauncherExecutables(file)
	if !ok {
		return "", errors.New("gc cannot name the launcher's executable without running the shell, so every start inspects")
	}
	allowed, err := codexManagedHookAllowList(cityDir)
	if err != nil {
		return "", fmt.Errorf("reading managed Codex hooks: %w", err)
	}
	names := map[string]bool{"HOME": true, "CODEX_HOME": true}
	syntax.Walk(file, func(node syntax.Node) bool {
		if param, ok := node.(*syntax.ParamExp); ok && param.Param != nil {
			names[param.Param.Value] = true
		}
		return true
	})
	var inputs strings.Builder
	for _, name := range slices.Sorted(maps.Keys(names)) {
		value, set := os.LookupEnv(name)
		fmt.Fprintf(&inputs, "env %q %t %q\n", name, set, value)
	}
	inputs.WriteString(executables)
	for _, definition := range slices.Sorted(maps.Keys(allowed)) {
		fmt.Fprintf(&inputs, "allow %q\n", definition)
	}
	return sha256Hex([]byte(inputs.String())), nil
}

// codexLauncherExecutables identifies the executable files the launcher's
// terminal command names: its command word and every argument that names an
// executable file (so a pass-through such as env or nice still tracks the
// program it starts). Each is found through PATH and symlinks and identified
// by path, size, mode and modification time. It reports false when gc cannot
// name them without running the shell: a word only the shell can expand, a
// command word that is not an executable file (a builtin such as exec, or a
// path relative to a directory gc does not know), a launcher that assigns
// PATH, or one that defines a shell function.
func codexLauncherExecutables(file *syntax.File) (string, bool) {
	call, err := codexTerminalCall(file)
	if err != nil {
		return "", false
	}
	nameable := true
	syntax.Walk(file, func(node syntax.Node) bool {
		switch n := node.(type) {
		case *syntax.Assign:
			nameable = nameable && (n.Name == nil || n.Name.Value != "PATH")
		case *syntax.Word:
			// export PATH=..., env PATH=... and the like: a word that
			// assigns PATH, whatever command receives it.
			if lit, ok := firstWordPart(n).(*syntax.Lit); ok && strings.HasPrefix(lit.Value, "PATH=") {
				nameable = false
			}
		case *syntax.FuncDecl:
			nameable = false
		}
		return nameable
	})
	if !nameable {
		return "", false
	}
	env := &expand.Config{Env: expand.ListEnviron(os.Environ()...)}
	var identity strings.Builder
	for i, word := range call.Args {
		name, err := expand.Literal(env, word)
		if err != nil {
			return "", false
		}
		path := codexExecutablePath(name)
		if path == "" {
			if i == 0 {
				return "", false
			}
			continue
		}
		info, err := os.Stat(path)
		if err != nil {
			return "", false
		}
		fmt.Fprintf(&identity, "exec %q %d %s %d\n", path, info.Size(), info.Mode(), info.ModTime().UnixNano())
	}
	return identity.String(), true
}

func firstWordPart(word *syntax.Word) syntax.WordPart {
	if len(word.Parts) == 0 {
		return nil
	}
	return word.Parts[0]
}

// codexExecutablePath resolves name the way the launcher's shell would find an
// executable file (an absolute path, or a bare name on PATH), through
// symlinks. It returns "" for anything else, including a relative path.
func codexExecutablePath(name string) string {
	if name == "" || (strings.Contains(name, "/") && !filepath.IsAbs(name)) {
		return ""
	}
	path, err := exec.LookPath(name)
	if err != nil {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		path = resolved
	}
	return path
}

// codexTrustOnRecord returns "" when the saved listing still holds for the
// current hooks.json bytes, launch inputs and live Codex config, and otherwise
// why it does not. Any doubt counts as not holding, so the launcher inspects
// and reports real errors itself.
func codexTrustOnRecord(listingPath string, hooksFile []byte, inputs string) string {
	data, err := os.ReadFile(listingPath)
	if errors.Is(err, os.ErrNotExist) {
		return "no saved listing"
	} else if err != nil {
		return fmt.Sprintf("reading saved listing: %v", err)
	}
	var listing codexHookListing
	if err := json.Unmarshal(data, &listing); err != nil || listing.Version != codexHookListingVersion ||
		len(listing.Records) == 0 || !filepath.IsAbs(listing.CodexHome) {
		return "saved listing is malformed or from another version"
	}
	if listing.HooksSHA256 != sha256Hex(hooksFile) {
		return "hooks.json changed since the saved listing"
	}
	if listing.InputsSHA256 != inputs {
		return "launch inputs changed since the saved listing"
	}
	configPath, err := codexConfigPath(listing.CodexHome)
	if err != nil {
		return err.Error()
	}
	config, err := os.ReadFile(configPath)
	if err != nil {
		return fmt.Sprintf("reading Codex config: %v", err)
	}
	states, err := codexHookStates(config)
	if err != nil {
		return fmt.Sprintf("parsing Codex hook trust: %v", err)
	}
	for _, record := range listing.Records {
		state, ok := states[record.Key]
		if !ok || state.TrustedHash != record.Hash || (state.Enabled != nil && !*state.Enabled) {
			return fmt.Sprintf("trust for %s is missing, changed or disabled", record.Key)
		}
	}
	for _, key := range listing.Disabled {
		if state, ok := states[key]; !ok || state.Enabled == nil || *state.Enabled {
			return fmt.Sprintf("managed hook %s is no longer disabled", key)
		}
	}
	return ""
}

// saveCodexHookListing saves what this inspection established. Codex read
// hooks.json while the launcher ran; when the file no longer has the bytes
// read before the launcher started, the listing could pair those bytes with
// another version's hashes, so nothing is saved and the next start inspects
// the current file. An edit undone before this check cannot be seen here.
//
// listing carries the inspection's inputs digest, CODEX_HOME, records and
// disabled keys; the version and hooks.json digest are set here.
func saveCodexHookListing(listingPath, hooksPath string, hooksFile []byte, listing codexHookListing) error {
	current, err := os.ReadFile(hooksPath)
	if err != nil {
		return fmt.Errorf("rereading Codex hooks: %w", err)
	}
	if !bytes.Equal(current, hooksFile) {
		return nil
	}
	listing.Version = codexHookListingVersion
	listing.HooksSHA256 = sha256Hex(hooksFile)
	data, err := json.Marshal(listing)
	if err != nil {
		return fmt.Errorf("encoding Codex hook listing: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(listingPath), 0o700); err != nil {
		return fmt.Errorf("saving Codex hook listing: %w", err)
	}
	if err := fsys.WriteFileAtomic(fsys.OSFS{}, listingPath, data, 0o600); err != nil {
		return fmt.Errorf("saving Codex hook listing: %w", err)
	}
	return nil
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
