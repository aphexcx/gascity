package hooks

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/gastownhall/gascity/internal/bootstrap/packs/core"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/runtime"
	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/syntax"
)

type codexTrustRecord struct {
	Key  string `json:"key"`
	Hash string `json:"hash"`
}

// codexHookState is one [hooks.state."<key>"] decision in Codex's config.toml.
type codexHookState struct {
	TrustedHash string `toml:"trusted_hash"`
	Enabled     *bool  `toml:"enabled"`
}

// CodexHookTrustOutcome says how one TrustCodexManagedHooks pass settled trust.
type CodexHookTrustOutcome int

const (
	// CodexHookTrustNoHooksFile means the workdir has no .codex/hooks.json, so
	// there was nothing to trust and nothing ran.
	CodexHookTrustNoHooksFile CodexHookTrustOutcome = iota
	// CodexHookTrustVerified means the saved listing still held: every managed
	// hook Codex last listed is still trusted on record, so the launcher was
	// not started.
	CodexHookTrustVerified
	// CodexHookTrustInspected means the launcher was started to list hooks and
	// any missing trust was appended.
	CodexHookTrustInspected
)

// CodexHookTrustResult reports one TrustCodexManagedHooks pass.
type CodexHookTrustResult struct {
	// Outcome says which path settled trust.
	Outcome CodexHookTrustOutcome
	// Appended counts trust records newly written to Codex's config.
	Appended int
	// InspectReason says why the saved listing did not settle trust when
	// Outcome is CodexHookTrustInspected.
	InspectReason string
	// ListingErr is a failure to save this inspection's listing for later
	// starts. The trust itself is recorded; the next start inspects again.
	ListingErr error
}

type codexHook struct {
	Key                    string  `json:"key"`
	CurrentHash            string  `json:"currentHash"`
	SourcePath             string  `json:"sourcePath"`
	EventName              string  `json:"eventName"`
	HandlerType            string  `json:"handlerType"`
	Command                string  `json:"command"`
	Matcher                *string `json:"matcher"`
	Async                  bool    `json:"async"`
	Enabled                bool    `json:"enabled"`
	TimeoutSec             uint64  `json:"timeoutSec"`
	StatusMessage          *string `json:"statusMessage"`
	AdditionalContextLimit *uint64 `json:"additionalContextLimit"`
	TrustStatus            string  `json:"trustStatus"`
}

type codexHooksList struct {
	Data []struct {
		Cwd    string      `json:"cwd"`
		Hooks  []codexHook `json:"hooks"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	} `json:"data"`
}

// TrustCodexManagedHooks records trust for exact bundled Gas City hooks before
// the first turn. The configured launcher reports its own CODEX_HOME and hook
// hashes; neither is inferred from the supervisor's environment. Existing
// decisions and unrelated configuration are preserved. No model turn runs.
//
// Starting the launcher can cost seconds (a wrapper may log in or resolve a
// package before Codex runs), so each inspection that leaves every managed
// hook trusted is saved in the city cache (see codexHookListing). A later
// start skips the launcher only when that listing still holds: the same
// launcher, workdir, hooks.json bytes and launch inputs, and every listed hash
// still trusted in that CODEX_HOME's live config.toml. Any other state
// inspects again.
func TrustCodexManagedHooks(ctx context.Context, launcher, cityDir, workDir string) (CodexHookTrustResult, error) {
	result := CodexHookTrustResult{Outcome: CodexHookTrustNoHooksFile}
	hooksPath := filepath.Join(workDir, ".codex", "hooks.json")
	hooksFile, err := os.ReadFile(hooksPath)
	if errors.Is(err, os.ErrNotExist) {
		return result, nil
	} else if err != nil {
		return result, fmt.Errorf("reading Codex hooks: %w", err)
	}
	listingPath := codexHookListingPath(cityDir, launcher, workDir)
	inputs, inputsErr := codexLaunchInputs(launcher, cityDir)
	if inputsErr != nil {
		result.InspectReason = inputsErr.Error()
	} else if result.InspectReason = codexTrustOnRecord(listingPath, hooksFile, inputs); result.InspectReason == "" {
		result.Outcome = CodexHookTrustVerified
		return result, nil
	}
	result.Outcome = CodexHookTrustInspected
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	home, listed, err := inspectCodexHooks(ctx, launcher, workDir)
	if err != nil {
		return result, err
	}
	records, disabled, err := managedCodexTrustRecords(listed, cityDir, workDir)
	if err != nil || len(records) == 0 {
		// An empty listing is never saved: Codex lists nothing for an
		// untrusted project and the managed hooks once it is trusted.
		return result, err
	}
	if !filepath.IsAbs(home) {
		return result, fmt.Errorf("codex initialize returned a non-absolute codexHome")
	}
	if result.Appended, err = recordCodexTrust(home, records); err != nil {
		return result, err
	}
	if inputsErr == nil {
		result.ListingErr = saveCodexHookListing(listingPath, hooksPath, hooksFile, codexHookListing{
			InputsSHA256: inputs,
			CodexHome:    home,
			Records:      records,
			Disabled:     disabled,
		})
	}
	return result, nil
}

// codexConfigPath is CODEX_HOME's config.toml, resolved through a symlink so
// symlinked user configuration is read and updated at its actual target.
func codexConfigPath(home string) (string, error) {
	configPath := filepath.Join(home, "config.toml")
	if target, err := filepath.EvalSymlinks(configPath); err == nil {
		return target, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("resolving Codex config: %w", err)
	}
	return configPath, nil
}

// recordCodexTrust appends trust for records to CODEX_HOME's config.toml and
// returns how many records it appended.
func recordCodexTrust(home string, records []codexTrustRecord) (int, error) {
	configPath, err := codexConfigPath(home)
	if err != nil {
		return 0, err
	}
	// Lock the existing directory inode, not a status/lock file. Atomic rename
	// replaces config.toml's inode, so locking the config file would not serialize
	// two Gas City starts. No network or Codex process runs while holding this lock.
	dir, err := os.Open(filepath.Dir(configPath))
	if err != nil {
		return 0, fmt.Errorf("opening Codex config directory: %w", err)
	}
	defer dir.Close() //nolint:errcheck // closes the directory lock
	if err := syscall.Flock(int(dir.Fd()), syscall.LOCK_EX); err != nil {
		return 0, fmt.Errorf("locking Codex config directory: %w", err)
	}
	defer syscall.Flock(int(dir.Fd()), syscall.LOCK_UN) //nolint:errcheck // close also releases it
	existing, err := os.ReadFile(configPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return 0, fmt.Errorf("reading Codex config: %w", err)
	}
	updated, count, err := appendCodexTrust(existing, records)
	if err != nil || count == 0 {
		return count, err
	}
	mode := os.FileMode(0o600)
	if info, err := os.Stat(configPath); err == nil {
		mode = info.Mode().Perm()
	}
	// Refuse a concurrent editor save rather than overwrite its changes.
	latest, err := os.ReadFile(configPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return 0, fmt.Errorf("rechecking Codex config: %w", err)
	}
	if !bytes.Equal(latest, existing) {
		return 0, fmt.Errorf("codex config changed while adding hook trust; retry startup")
	}
	if err := fsys.WriteFileAtomic(fsys.OSFS{}, configPath, updated, mode); err != nil {
		return 0, fmt.Errorf("recording Codex hook trust: %w", err)
	}
	return count, nil
}

// codexHookStates reads the [hooks.state] decisions from Codex config TOML.
func codexHookStates(config []byte) (map[string]codexHookState, error) {
	var cfg struct {
		Hooks struct {
			State map[string]codexHookState
		}
	}
	if _, err := toml.Decode(string(config), &cfg); err != nil {
		return nil, err
	}
	return cfg.Hooks.State, nil
}

func appendCodexTrust(existing []byte, records []codexTrustRecord) ([]byte, int, error) {
	states, err := codexHookStates(existing)
	if err != nil {
		return existing, 0, fmt.Errorf("parsing Codex hook trust: %w", err)
	}
	var suffix strings.Builder
	count := 0
	seen := make(map[string]bool)
	for _, record := range records {
		if seen[record.Key] {
			continue
		}
		seen[record.Key] = true
		hash, err := hex.DecodeString(strings.TrimPrefix(record.Hash, "sha256:"))
		if record.Key == "" || !strings.HasPrefix(record.Hash, "sha256:") || err != nil || len(hash) != 32 {
			return existing, 0, fmt.Errorf("codex returned an invalid hook trust record")
		}
		if state, ok := states[record.Key]; ok {
			if state.Enabled != nil && !*state.Enabled {
				return existing, 0, fmt.Errorf("codex hook %q was explicitly disabled; preserving user decision", record.Key)
			}
			if state.TrustedHash == record.Hash {
				continue
			}
			return existing, 0, fmt.Errorf("codex hook %q has an existing trust decision; review its changed definition with /hooks", record.Key)
		}
		fmt.Fprintf(&suffix, "\n[hooks.state.%s]\ntrusted_hash = %s\n", strconv.Quote(record.Key), strconv.Quote(record.Hash))
		count++
	}
	if count == 0 {
		return existing, 0, nil
	}
	updated := append(bytes.Clone(existing), suffix.String()...)
	if _, err := codexHookStates(updated); err != nil {
		return existing, 0, fmt.Errorf("validating appended Codex hook trust: %w", err)
	}
	return updated, count, nil
}

// codexManagedHookAllowList is the set of hook definitions gc trusts on the
// user's behalf for cityDir, each as event, matcher and command joined by NUL.
func codexManagedHookAllowList(cityDir string) (map[string]bool, error) {
	raw, err := core.PackFS.ReadFile("overlay/per-provider/codex/.codex/hooks.json")
	if err != nil {
		return nil, err
	}
	normalized, _, err := normalizeCodexHookCommands(raw, cityDir)
	if err != nil {
		return nil, err
	}
	// Accept the actual bundled overlay and the installer's normalized form.
	// Do not infer ownership from a command prefix: custom hooks remain subject
	// to the user's review, including commands that append shell instructions.
	allowed := make(map[string]bool)
	eventNames := map[string]string{"SessionStart": "sessionStart", "PreCompact": "preCompact", "UserPromptSubmit": "userPromptSubmit"}
	for _, data := range [][]byte{raw, normalized} {
		var doc struct {
			Hooks map[string][]struct {
				Matcher string `json:"matcher"`
				Hooks   []struct {
					Command string `json:"command"`
				} `json:"hooks"`
			} `json:"hooks"`
		}
		if err := json.Unmarshal(data, &doc); err != nil {
			return nil, err
		}
		for event, entries := range doc.Hooks {
			for _, entry := range entries {
				for _, hook := range entry.Hooks {
					allowed[eventNames[event]+"\x00"+entry.Matcher+"\x00"+hook.Command] = true
				}
			}
		}
	}
	return allowed, nil
}

// managedCodexTrustRecords picks the bundled Gas City hooks out of Codex's
// listing for workDir. records are the enabled ones, which gc trusts; disabled
// are the keys of the ones the user disabled, a decision gc preserves and
// never trusts over.
func managedCodexTrustRecords(listed codexHooksList, cityDir, workDir string) (records []codexTrustRecord, disabled []string, err error) {
	allowed, err := codexManagedHookAllowList(cityDir)
	if err != nil {
		return nil, nil, err
	}
	found := false
	for _, result := range listed.Data {
		if filepath.Clean(result.Cwd) != filepath.Clean(workDir) {
			continue
		}
		found = true
		if len(result.Errors) != 0 {
			return nil, nil, fmt.Errorf("codex could not load hooks for %q: %s", workDir, result.Errors[0].Message)
		}
		for _, hook := range result.Hooks {
			matcher := ""
			if hook.Matcher != nil {
				matcher = *hook.Matcher
			}
			if filepath.Clean(hook.SourcePath) != filepath.Join(workDir, ".codex", "hooks.json") ||
				hook.HandlerType != "command" || hook.Async || hook.TimeoutSec != 600 ||
				hook.StatusMessage != nil || hook.AdditionalContextLimit != nil ||
				!allowed[hook.EventName+"\x00"+matcher+"\x00"+hook.Command] {
				continue
			}
			if !hook.Enabled {
				disabled = append(disabled, hook.Key)
				continue
			}
			records = append(records, codexTrustRecord{Key: hook.Key, Hash: hook.CurrentHash})
		}
	}
	if !found {
		return nil, nil, fmt.Errorf("codex hooks/list omitted working directory %q", workDir)
	}
	return records, disabled, nil
}

func inspectCodexHooks(ctx context.Context, launcher, workDir string) (home string, listed codexHooksList, resultErr error) {
	defer func() {
		if resultErr != nil {
			resultErr = fmt.Errorf("inspecting Codex launcher %q: %w", launcher, resultErr)
		}
	}()
	command, err := codexInspectionCommand(launcher)
	if err != nil {
		return "", listed, err
	}
	// Reuse the runtime shell launch path (subprocess.Start and tmux pre_start),
	// inheriting the pre-start environment and evaluating the configured shell
	// expressions in the session workdir, including account selection.
	cmd := runtime.ShellCommand(ctx, command)
	cmd.Dir = workDir
	cmd.WaitDelay = time.Second
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	in, err := cmd.StdinPipe()
	if err != nil {
		return "", listed, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return "", listed, err
	}
	if err := cmd.Start(); err != nil {
		return "", listed, fmt.Errorf("starting Codex hook inspection: %w", err)
	}
	defer func() {
		_ = in.Close()
		_ = cmd.Wait()
	}()
	enc, dec := json.NewEncoder(in), json.NewDecoder(out)
	params := struct {
		ClientInfo struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"clientInfo"`
		Capabilities struct {
			ExperimentalAPI bool `json:"experimentalApi"`
		} `json:"capabilities"`
	}{}
	params.ClientInfo.Name, params.ClientInfo.Version = "gascity-hook-trust", "1"
	params.Capabilities.ExperimentalAPI = true
	var init struct {
		CodexHome string `json:"codexHome"`
	}
	if err := codexHookRPC(enc, dec, 1, "initialize", params, &init); err != nil {
		return "", listed, err
	}
	if err := enc.Encode(struct {
		Method string `json:"method"`
	}{"initialized"}); err != nil {
		return "", listed, err
	}
	if err := codexHookRPC(enc, dec, 2, "hooks/list", struct {
		Cwds []string `json:"cwds"`
	}{[]string{workDir}}, &listed); err != nil {
		return "", listed, err
	}
	return init.CodexHome, listed, nil
}

// parseCodexLauncher parses the configured launcher as POSIX shell.
func parseCodexLauncher(launcher string) (*syntax.File, error) {
	file, err := syntax.NewParser(syntax.Variant(syntax.LangPOSIX)).Parse(strings.NewReader(launcher), "launcher")
	if err != nil {
		return nil, fmt.Errorf("parsing launcher: %w", err)
	}
	return file, nil
}

// codexTerminalCall is the launcher's terminal command: the last statement,
// followed through any &&, || or | chain. It is the command the runtime
// appends provider arguments to.
func codexTerminalCall(file *syntax.File) (*syntax.CallExpr, error) {
	if len(file.Stmts) == 0 {
		return nil, fmt.Errorf("codex hook inspection requires an executable launcher")
	}
	stmt := file.Stmts[len(file.Stmts)-1]
	for {
		if stmt.Background || stmt.Negated {
			return nil, fmt.Errorf("codex inspection requires a foreground terminal command")
		}
		binary, ok := stmt.Cmd.(*syntax.BinaryCmd)
		if !ok {
			break
		}
		stmt = binary.Y
	}
	call, ok := stmt.Cmd.(*syntax.CallExpr)
	if !ok || len(call.Args) == 0 {
		return nil, fmt.Errorf("codex inspection requires a terminal executable command")
	}
	return call, nil
}

// Codex 0.153.3 rejects --profile and other TUI options on app-server.
// Hook keys/hashes are definition-based; inspect through the same launcher
// and CODEX_HOME, retaining config overrides but omitting runtime-only flags.
func codexInspectionCommand(launcher string) (string, error) {
	file, err := parseCodexLauncher(launcher)
	if err != nil {
		return "", err
	}
	// The runtime appends provider arguments to the terminal command. Keep
	// shell setup, assignments, quoting, expansions, redirects and operators
	// intact; only adapt that terminal invocation to the app-server protocol.
	call, err := codexTerminalCall(file)
	if err != nil {
		return "", err
	}
	args := call.Args[:1:1]
	for i := 1; i < len(call.Args); i++ {
		parts, complete := codexStaticWordPrefix(call.Args[i].Parts)
		fields, err := expand.Fields(nil, &syntax.Word{Parts: parts})
		if err != nil {
			return "", fmt.Errorf("reading launcher option: %w", err)
		}
		word := ""
		if len(fields) == 1 {
			word = fields[0]
		}
		// An expansion after a known --option= prefix is its value. An
		// expansion within the option name cannot be classified statically.
		if !complete && !strings.Contains(word, "=") {
			word = ""
		}
		switch word {
		case "-p", "--profile", "-m", "--model", "-a", "--ask-for-approval", "-s", "--sandbox", "--add-dir", "-i", "--image":
			if i+1 == len(call.Args) {
				return "", fmt.Errorf("codex launcher option %s has no value", word)
			}
			i++
			continue
		case "--dangerously-bypass-approvals-and-sandbox", "--full-auto", "--no-alt-screen", "--search":
			continue
		case "-c", "--config", "--enable", "--disable":
			if i+1 == len(call.Args) {
				return "", fmt.Errorf("codex launcher option %s has no value", word)
			}
			args = append(args, call.Args[i], call.Args[i+1])
			i++
			continue
		}
		name, _, hasValue := strings.Cut(word, "=")
		if hasValue && (name == "--profile" || name == "--model" || name == "--ask-for-approval" || name == "--sandbox" || name == "--add-dir" || name == "--image") {
			continue
		}
		args = append(args, call.Args[i])
	}
	args = append(args, &syntax.Word{Parts: []syntax.WordPart{&syntax.Lit{Value: "app-server"}}})
	call.Args = args
	var command strings.Builder
	if err := syntax.NewPrinter().Print(&command, file); err != nil {
		return "", fmt.Errorf("rendering inspection launcher: %w", err)
	}
	return command.String(), nil
}

// codexStaticWordPrefix retains only literal syntax for option recognition.
// Expansion nodes are never evaluated here; the original word remains intact
// for retained arguments and is evaluated only by the runtime shell.
func codexStaticWordPrefix(parts []syntax.WordPart) ([]syntax.WordPart, bool) {
	var prefix []syntax.WordPart
	for _, part := range parts {
		switch p := part.(type) {
		case *syntax.Lit, *syntax.SglQuoted:
			prefix = append(prefix, part)
		case *syntax.DblQuoted:
			inner, complete := codexStaticWordPrefix(p.Parts)
			quoted := *p
			quoted.Parts = inner
			prefix = append(prefix, &quoted)
			if !complete {
				return prefix, false
			}
		default:
			return prefix, false
		}
	}
	return prefix, true
}

func codexHookRPC(enc *json.Encoder, dec *json.Decoder, id int, method string, params, result any) error {
	if err := enc.Encode(struct {
		ID     int    `json:"id"`
		Method string `json:"method"`
		Params any    `json:"params"`
	}{id, method, params}); err != nil {
		return fmt.Errorf("codex %s: %w", method, err)
	}
	for {
		var reply struct {
			ID     int             `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := dec.Decode(&reply); err != nil {
			if errors.Is(err, io.EOF) {
				return fmt.Errorf("codex %s ended before responding", method)
			}
			return fmt.Errorf("reading Codex %s: %w", method, err)
		}
		if reply.ID != id {
			continue
		}
		if reply.Error != nil {
			return fmt.Errorf("codex %s: %s", method, reply.Error.Message)
		}
		if err := json.Unmarshal(reply.Result, result); err != nil {
			return fmt.Errorf("decoding Codex %s: %w", method, err)
		}
		return nil
	}
}
