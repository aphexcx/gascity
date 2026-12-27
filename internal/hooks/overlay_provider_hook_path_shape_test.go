package hooks

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	iofs "io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/bootstrap/packs/core"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/shellquote"
)

// claudeHookPrefix opens every line of the Claude template: the home folders
// behind $PATH, then a guard that drops a GC_BIN no one can run, so that
// "${GC_BIN:-gc}" finds the gc on PATH instead of failing on a dead path.
const claudeHookPrefix = canonicalGCPathPrefixAppend + `{ [ -x "${GC_BIN:-}" ] || unset GC_BIN; } && `

// TestOverlayProviderHookCommandsAppendPathAndUseGCBinVar expresses the
// acceptance criteria for ga-5korc0: the codex, copilot, and antigravity
// hook overlay files must APPEND $HOME/go/bin:$HOME/.local/bin to PATH
// (never prepend it ahead of the caller's own PATH) and must invoke
// "${GC_BIN:-gc}" instead of a bare `gc`, behind the guard that drops a GC_BIN
// no one can run, matching the shape the cursor overlay uses. Prepending lets a stale, pre-af7ad8a0fe
// PATH-shadowing `gc` binary win over a freshly built test binary inside
// CI/integration test harnesses (see TestCleanInstallTutorialPath), since
// installOverlayManaged (hooks.go) writes these files verbatim on a fresh
// install.
func TestOverlayProviderHookCommandsAppendPathAndUseGCBinVar(t *testing.T) {
	codexGot := extractCodexOverlayCommands(t)
	codexWant := map[string]string{
		"codex SessionStart":                  `export PATH="$PATH:$HOME/go/bin:$HOME/.local/bin" && { [ -x "${GC_BIN:-}" ] || unset GC_BIN; } && GC_MANAGED_SESSION_HOOK=1 GC_HOOK_EVENT_NAME=SessionStart "${GC_BIN:-gc}" prime --hook --hook-format codex`,
		"codex PreCompact":                    `export PATH="$PATH:$HOME/go/bin:$HOME/.local/bin" && { [ -x "${GC_BIN:-}" ] || unset GC_BIN; } && "${GC_BIN:-gc}" handoff --auto --hook-format codex "context cycle"`,
		"codex UserPromptSubmit[nudge drain]": `export PATH="$PATH:$HOME/go/bin:$HOME/.local/bin" && { [ -x "${GC_BIN:-}" ] || unset GC_BIN; } && "${GC_BIN:-gc}" hook run --timeout 15s --timeout-exit-code 0 -- nudge drain --inject --hook-format codex`,
		"codex UserPromptSubmit[mail check]":  `export PATH="$PATH:$HOME/go/bin:$HOME/.local/bin" && { [ -x "${GC_BIN:-}" ] || unset GC_BIN; } && "${GC_BIN:-gc}" hook run --timeout 15s --timeout-exit-code 0 -- mail check --inject --hook-format codex`,
	}
	assertOverlayCommands(t, codexGot, codexWant)

	copilotGot := extractCopilotOverlayCommands(t)
	copilotWant := map[string]string{
		"copilot sessionStart":                     `export PATH="$PATH:$HOME/go/bin:$HOME/.local/bin" && { [ -x "${GC_BIN:-}" ] || unset GC_BIN; } && "${GC_BIN:-gc}" prime --hook`,
		"copilot preCompact":                       `export PATH="$PATH:$HOME/go/bin:$HOME/.local/bin" && { [ -x "${GC_BIN:-}" ] || unset GC_BIN; } && "${GC_BIN:-gc}" handoff --auto "context cycle"`,
		"copilot userPromptSubmitted[nudge drain]": `export PATH="$PATH:$HOME/go/bin:$HOME/.local/bin" && { [ -x "${GC_BIN:-}" ] || unset GC_BIN; } && "${GC_BIN:-gc}" hook run --timeout 15s --timeout-exit-code 0 -- nudge drain --inject`,
		"copilot userPromptSubmitted[mail check]":  `export PATH="$PATH:$HOME/go/bin:$HOME/.local/bin" && { [ -x "${GC_BIN:-}" ] || unset GC_BIN; } && "${GC_BIN:-gc}" hook run --timeout 15s --timeout-exit-code 0 -- mail check --inject`,
	}
	assertOverlayCommands(t, copilotGot, copilotWant)

	antigravityGot := extractAntigravityOverlayCommands(t)
	antigravityWant := map[string]string{
		"antigravity gascity-prime":       `export PATH="$PATH:$HOME/go/bin:$HOME/.local/bin:/opt/homebrew/bin:/usr/local/bin" && { [ -x "${GC_BIN:-}" ] || unset GC_BIN; } && GC_PROVIDER_SESSION_ID_REQUIRED=antigravity GC_PROVIDER_SESSION_ID="${ANTIGRAVITY_CONVERSATION_ID:-}" GC_MANAGED_SESSION_HOOK=1 GC_HOOK_EVENT_NAME=SessionStart "${GC_BIN:-gc}" prime --hook --hook-format antigravity`,
		"antigravity gascity-nudge-drain": `export PATH="$PATH:$HOME/go/bin:$HOME/.local/bin:/opt/homebrew/bin:/usr/local/bin" && { [ -x "${GC_BIN:-}" ] || unset GC_BIN; } && "${GC_BIN:-gc}" hook run --timeout 15s --timeout-exit-code 0 -- nudge drain --inject --hook-format antigravity`,
		"antigravity gascity-mail-check":  `export PATH="$PATH:$HOME/go/bin:$HOME/.local/bin:/opt/homebrew/bin:/usr/local/bin" && { [ -x "${GC_BIN:-}" ] || unset GC_BIN; } && "${GC_BIN:-gc}" hook run --timeout 15s --timeout-exit-code 0 -- mail check --inject --hook-format antigravity`,
	}
	assertOverlayCommands(t, antigravityGot, antigravityWant)

	const cursorPrefix = `export PATH="$PATH:$HOME/go/bin:$HOME/.local/bin"; if [ -n "${BD_BIN:-}" ]; then export PATH="${BD_BIN%/*}:$PATH"; fi; { [ -x "${GC_BIN:-}" ] || unset GC_BIN; } && `
	cursorGot := map[string]string{}
	for _, line := range hookLines(t, readOverlayFile(t, "overlay/per-provider/cursor/.cursor/hooks.json")) {
		cursorGot[line.Where] = line.Command
	}
	cursorWant := map[string]string{
		"hooks.sessionStart[0]":       cursorPrefix + `"${GC_BIN:-gc}" prime --hook`,
		"hooks.preCompact[0]":         cursorPrefix + `"${GC_BIN:-gc}" handoff --auto "context cycle"`,
		"hooks.beforeSubmitPrompt[0]": cursorPrefix + `"${GC_BIN:-gc}" hook run --timeout 15s --timeout-exit-code 0 -- nudge drain --inject`,
		"hooks.beforeSubmitPrompt[1]": cursorPrefix + `"${GC_BIN:-gc}" hook run --timeout 15s --timeout-exit-code 0 -- mail check --inject`,
	}
	assertOverlayCommands(t, cursorGot, cursorWant)
}

// TestClaudeTemplateHookCommandsAppendPathAndUseGCBinVar holds the Claude
// template to the shape the overlay providers use, with the GC_BIN guard behind
// the PATH export. It walks every event of the embedded file, so a hook line
// added later is held too.
func TestClaudeTemplateHookCommandsAppendPathAndUseGCBinVar(t *testing.T) {
	lines := claudeTemplateLines(t)
	if len(lines) == 0 {
		t.Fatal("the Claude template has no hook line")
	}
	for _, line := range lines {
		for _, fault := range hookCommandShapeFaults(line.Command) {
			t.Errorf("%s: %s\n line: %s", line.Where, fault, line.Command)
		}
	}
}

// TestHookCommandsFindGC runs every hook line of the providers whose lines carry
// the GC_BIN guard, each with the shell its provider names, and asks which gc
// answered, and with which arguments. Each gc is a stand-in that writes down its
// own path and its arguments. PATH and HOME name temp folders only and nothing
// else is in the environment, so no real gc can be reached.
func TestHookCommandsFindGC(t *testing.T) {
	claude, err := readEmbedded()
	if err != nil {
		t.Fatalf("readEmbedded: %v", err)
	}
	claudeTools, err := readEmbedded("config/claude-tool-hooks.json")
	if err != nil {
		t.Fatalf("readEmbedded: %v", err)
	}
	installed := fsys.NewFake()
	if err := Install(installed, "/city", "/work", []string{"codex"}); err != nil {
		t.Fatalf("Install: %v", err)
	}
	nudge := []string{"hook", "run", "--timeout", "15s", "--timeout-exit-code", "0", "--", "nudge", "drain", "--inject"}
	mail := []string{"hook", "run", "--timeout", "15s", "--timeout-exit-code", "0", "--", "mail", "check", "--inject"}
	with := func(args []string, more ...string) []string { return append(slices.Clone(args), more...) }
	inCity := func(args ...string) []string { return append([]string{"--city", "/city"}, args...) }
	templates := []struct {
		name     string
		data     []byte
		shell    string
		wantArgs map[string][]string
	}{
		{"claude", claude, "/bin/sh", map[string][]string{
			"hooks.PreCompact[0].hooks[0]":       {"handoff", "--auto", "context cycle"},
			"hooks.SessionStart[0].hooks[0]":     {"prime", "--hook", "--hook-format", "codex"},
			"hooks.SessionStart[1].hooks[0]":     {"hook", "run", "--timeout", "5s", "--timeout-exit-code", "0", "--optional-pack", "--", "slack", "context-reset"},
			"hooks.UserPromptSubmit[0].hooks[0]": nudge,
			"hooks.UserPromptSubmit[0].hooks[1]": mail,
		}},
		{"claude tool hooks", claudeTools, "/bin/sh", map[string][]string{
			"hooks.PostToolUse[0].hooks[0]":        {"nudge", "drain", "--tool-hook"},
			"hooks.PostToolUseFailure[0].hooks[0]": {"nudge", "drain", "--tool-hook"},
			"hooks.Stop[0].hooks[0]":               {"nudge", "drain", "--tool-hook"},
		}},
		{"codex", readOverlayFile(t, "overlay/per-provider/codex/.codex/hooks.json"), "/bin/sh", map[string][]string{
			"hooks.PreCompact[0].hooks[0]":       {"handoff", "--auto", "--hook-format", "codex", "context cycle"},
			"hooks.SessionStart[0].hooks[0]":     {"prime", "--hook", "--hook-format", "codex"},
			"hooks.UserPromptSubmit[0].hooks[0]": with(nudge, "--hook-format", "codex"),
			"hooks.UserPromptSubmit[0].hooks[1]": with(mail, "--hook-format", "codex"),
		}},
		{"codex installed", installed.Files["/work/.codex/hooks.json"], "/bin/sh", map[string][]string{
			"hooks.PreCompact[0].hooks[0]":       inCity("handoff", "--auto", "--hook-format", "codex", "context cycle"),
			"hooks.SessionStart[0].hooks[0]":     inCity("prime", "--hook", "--hook-format", "codex"),
			"hooks.UserPromptSubmit[0].hooks[0]": inCity(with(nudge, "--hook-format", "codex")...),
			"hooks.UserPromptSubmit[0].hooks[1]": inCity(with(mail, "--hook-format", "codex")...),
		}},
		{"copilot", readOverlayFile(t, "overlay/per-provider/copilot/.github/hooks/gascity.json"), "/bin/bash", map[string][]string{
			"hooks.preCompact[0]":          {"handoff", "--auto", "context cycle"},
			"hooks.sessionStart[0]":        {"prime", "--hook"},
			"hooks.userPromptSubmitted[0]": nudge,
			"hooks.userPromptSubmitted[1]": mail,
		}},
		{"antigravity", readOverlayFile(t, "overlay/per-provider/antigravity/.agents/hooks.json"), "/bin/sh", map[string][]string{
			"gascity-mail-check.PreInvocation[0]":  with(mail, "--hook-format", "antigravity"),
			"gascity-nudge-drain.PreInvocation[0]": with(nudge, "--hook-format", "antigravity"),
			"gascity-prime.PreInvocation[0]":       {"prime", "--hook", "--hook-format", "antigravity"},
		}},
		{"cursor", readOverlayFile(t, "overlay/per-provider/cursor/.cursor/hooks.json"), "/bin/sh", map[string][]string{
			"hooks.beforeSubmitPrompt[0]": nudge,
			"hooks.beforeSubmitPrompt[1]": mail,
			"hooks.preCompact[0]":         {"handoff", "--auto", "context cycle"},
			"hooks.sessionStart[0]":       {"prime", "--hook"},
		}},
	}

	// The blank in the folder's name makes an unquoted expansion fail.
	root := filepath.Join(t.TempDir(), "two words")
	calls := filepath.Join(root, "calls")
	folder := func(name string) string {
		t.Helper()
		path := filepath.Join(root, name)
		if err := os.MkdirAll(path, 0o755); err != nil {
			t.Fatal(err)
		}
		return path
	}
	standIn := func(name string, mode os.FileMode) string {
		t.Helper()
		path := filepath.Join(folder(name), "gc")
		script := "#!/bin/sh\nprintf '%s\\n' \"$0\" \"$@\" >> " + shellquote.Quote(calls) + "\n"
		if err := os.WriteFile(path, []byte(script), mode); err != nil {
			t.Fatal(err)
		}
		return path
	}
	pinned := standIn("pinned", 0o755)
	notRunnable := standIn("not runnable", 0o644)
	gone := filepath.Join(root, "gone", "gc")
	first := standIn("first", 0o755)
	second := standIn("second", 0o755)
	standIn("home/go/bin", 0o755)

	// A tool hook calls gc only when a message waits for its session.
	if err := os.WriteFile(filepath.Join(folder(".gc/tool-context"), "gc-1@0001-a.ready"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	messageWaits := []string{"GC_TOOL_CONTEXT=1", "GC_CITY_PATH=" + root, "GC_SESSION_ID=gc-1"}

	twoOnPath := []string{
		"PATH=" + filepath.Dir(first) + string(os.PathListSeparator) + filepath.Dir(second),
		"HOME=" + filepath.Join(root, "home"),
	}
	nowhere := []string{"PATH=" + folder("empty"), "HOME=" + folder("empty home")}

	for _, tc := range []struct {
		name string
		env  []string
		want string // the gc that answers; "" when none can
	}{
		{"a GC_BIN runs", append(slices.Clone(twoOnPath), "GC_BIN="+pinned), pinned},
		{"b GC_BIN is gone", append(slices.Clone(twoOnPath), "GC_BIN="+gone), first},
		{"b GC_BIN cannot be run", append(slices.Clone(twoOnPath), "GC_BIN="+notRunnable), first},
		{"c GC_BIN is unset", twoOnPath, first},
		{"c GC_BIN is empty", append(slices.Clone(twoOnPath), "GC_BIN="), first},
		{"d no gc and GC_BIN is unset", nowhere, ""},
		{"d no gc and GC_BIN is gone", append(slices.Clone(nowhere), "GC_BIN="+gone), ""},
	} {
		for _, template := range templates {
			if tc.want == "" && template.name == "antigravity" {
				// Its lines also look in /opt/homebrew/bin and /usr/local/bin,
				// where the machine may have a real gc.
				continue
			}
			lines := hookLines(t, template.data)
			if len(lines) != len(template.wantArgs) {
				t.Fatalf("%s has %d hook lines and this test knows the arguments of %d", template.name, len(lines), len(template.wantArgs))
			}
			for _, line := range lines {
				t.Run(template.name+"/"+tc.name+"/"+line.Where, func(t *testing.T) {
					args, known := template.wantArgs[line.Where]
					if !known {
						t.Fatalf("this test does not know the arguments of the line: %s", line.Command)
					}
					if err := os.RemoveAll(calls); err != nil {
						t.Fatal(err)
					}
					var stderr bytes.Buffer
					cmd := exec.Command(template.shell, "-c", line.Command)
					cmd.Env = slices.Concat(tc.env, messageWaits)
					cmd.Dir = root
					cmd.Stderr = &stderr
					runErr := cmd.Run()
					called, err := os.ReadFile(calls)
					if err != nil && !errors.Is(err, os.ErrNotExist) {
						t.Fatal(err)
					}

					if tc.want == "" {
						var exit *exec.ExitError
						if !errors.As(runErr, &exit) {
							t.Errorf("the hook ended with %v, want an exit code that is not 0", runErr)
						}
						if !strings.Contains(stderr.String(), "gc: ") {
							t.Errorf("stderr = %q, want the shell's message about gc", stderr.String())
						}
						if len(called) != 0 {
							t.Errorf("a gc answered: %q", called)
						}
						return
					}
					if runErr != nil {
						t.Errorf("the hook ended with %v, want exit 0; stderr: %s", runErr, stderr.String())
					}
					if want := strings.Join(append([]string{tc.want}, args...), "\n") + "\n"; string(called) != want {
						t.Errorf("the gc that answered and its arguments\n got:  %q\n want: %q", called, want)
					}
				})
			}
		}
	}
}

// claudeTemplateLines returns every hook command that gc has for Claude: those of
// the template, and the tool hooks that are installed only when asked for.
func claudeTemplateLines(t *testing.T) []claudeHookLine {
	t.Helper()
	var lines []claudeHookLine
	for _, path := range []string{"config/claude.json", "config/claude-tool-hooks.json"} {
		data, err := readEmbedded(path)
		if err != nil {
			t.Fatalf("readEmbedded: %v", err)
		}
		lines = append(lines, claudeHookLines(t, data)...)
	}
	return lines
}

// hookLine is one shell command of a provider's hook file and its place in it.
type hookLine struct {
	Where, Command string
}

// hookLines returns every shell command of a provider's hook file, whatever the
// file's shape: the text of each "command" or "bash" key, ordered by its place.
func hookLines(t *testing.T, data []byte) []hookLine {
	t.Helper()
	var doc any
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatalf("parsing hook file: %v", err)
	}
	var lines []hookLine
	var walk func(where string, node any)
	walk = func(where string, node any) {
		switch n := node.(type) {
		case map[string]any:
			for _, key := range slices.Sorted(maps.Keys(n)) {
				if command, ok := n[key].(string); ok && (key == "command" || key == "bash") {
					lines = append(lines, hookLine{Where: where, Command: command})
					continue
				}
				walk(strings.TrimPrefix(where+"."+key, "."), n[key])
			}
		case []any:
			for i, elem := range n {
				walk(fmt.Sprintf("%s[%d]", where, i), elem)
			}
		}
	}
	walk("", doc)
	return lines
}

// claudeHookLine is one command of a Claude settings file and its place in it.
type claudeHookLine struct {
	Event, Where, Command string
}

// claudeHookLines returns every hook command of a Claude settings file, in the
// order of the event names. An entry it cannot read fails the test instead of
// being passed over.
func claudeHookLines(t *testing.T, data []byte) []claudeHookLine {
	t.Helper()
	var settings struct {
		Hooks map[string][]claudeHookEntry `json:"hooks"`
	}
	if err := json.Unmarshal(data, &settings); err != nil {
		t.Fatalf("parsing Claude settings: %v", err)
	}
	var lines []claudeHookLine
	for _, event := range slices.Sorted(maps.Keys(settings.Hooks)) {
		for i, entry := range settings.Hooks[event] {
			if len(entry.Hooks) == 0 {
				t.Errorf("%s[%d] has no hooks", event, i)
			}
			for j, hook := range entry.Hooks {
				where := fmt.Sprintf("%s[%d].hooks[%d]", event, i, j)
				if hook.Type != "command" || hook.Command == "" {
					t.Errorf("%s is not a command hook: %+v", where, hook)
				}
				lines = append(lines, claudeHookLine{Event: event, Where: where, Command: hook.Command})
			}
		}
	}
	return lines
}

// plainGC matches gc as a word of its own, wherever it stands in a command.
var plainGC = regexp.MustCompile(`\bgc\b`)

// hookCommandShapeFaults says what is wrong with the way a managed hook command
// finds gc. The session's start puts the running gc in GC_BIN; a plain gc, or a
// home folder ahead of $PATH, lets another gc on the machine answer instead, and
// without the guard a GC_BIN that is gone stops the hook.
func hookCommandShapeFaults(command string) []string {
	var faults []string
	body, ok := strings.CutPrefix(command, claudeHookPrefix)
	if !ok || strings.Contains(body, "PATH=") {
		faults = append(faults, "does not start with the PATH export and the GC_BIN guard, once: "+claudeHookPrefix)
	}
	rest := strings.ReplaceAll(body, managedGCBinInvocation, "")
	if rest == body {
		faults = append(faults, "does not call "+managedGCBinInvocation)
	}
	// The city's folder of that name is no call.
	if plainGC.MatchString(strings.ReplaceAll(rest, "/.gc/", "/")) {
		faults = append(faults, "calls plain gc")
	}
	return faults
}

func assertOverlayCommands(t *testing.T, got, want map[string]string) {
	t.Helper()
	for label, wantCmd := range want {
		gotCmd, ok := got[label]
		if !ok {
			t.Errorf("%s: missing from parsed overlay file", label)
			continue
		}
		if gotCmd != wantCmd {
			t.Errorf("%s: command shape mismatch\n got:  %s\n want: %s", label, gotCmd, wantCmd)
		}
	}
}

func readOverlayFile(t *testing.T, relPath string) []byte {
	t.Helper()
	data, err := iofs.ReadFile(core.PackFS, relPath)
	if err != nil {
		t.Fatalf("reading %s from core.PackFS: %v", relPath, err)
	}
	return data
}

// extractCodexOverlayCommands parses .codex/hooks.json's
// {"hooks": {"<Event>": [{"matcher": "...", "hooks": [{"type":"command","command":"..."}]}]}}
// shape and returns a label->command map for every managed hook entry.
func extractCodexOverlayCommands(t *testing.T) map[string]string {
	t.Helper()
	data := readOverlayFile(t, "overlay/per-provider/codex/.codex/hooks.json")

	var parsed struct {
		Hooks map[string][]struct {
			Matcher string `json:"matcher"`
			Hooks   []struct {
				Type    string `json:"type"`
				Command string `json:"command"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("parsing codex overlay hooks.json: %v", err)
	}

	get := func(event string, hookIdx int) string {
		blocks := parsed.Hooks[event]
		if len(blocks) == 0 || hookIdx >= len(blocks[0].Hooks) {
			t.Fatalf("codex overlay: %s[0].hooks[%d] not found", event, hookIdx)
		}
		return blocks[0].Hooks[hookIdx].Command
	}

	return map[string]string{
		"codex SessionStart":                  get("SessionStart", 0),
		"codex PreCompact":                    get("PreCompact", 0),
		"codex UserPromptSubmit[nudge drain]": get("UserPromptSubmit", 0),
		"codex UserPromptSubmit[mail check]":  get("UserPromptSubmit", 1),
	}
}

// extractCopilotOverlayCommands parses .github/hooks/gascity.json's
// {"hooks": {"<event>": [{"type":"command","bash":"...","timeoutSec":30}]}}
// shape and returns a label->command map for every managed hook entry.
func extractCopilotOverlayCommands(t *testing.T) map[string]string {
	t.Helper()
	data := readOverlayFile(t, "overlay/per-provider/copilot/.github/hooks/gascity.json")

	var parsed struct {
		Hooks map[string][]struct {
			Type       string `json:"type"`
			Bash       string `json:"bash"`
			TimeoutSec int    `json:"timeoutSec"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("parsing copilot overlay gascity.json: %v", err)
	}

	get := func(event string, idx int) string {
		entries := parsed.Hooks[event]
		if idx >= len(entries) {
			t.Fatalf("copilot overlay: %s[%d] not found", event, idx)
		}
		return entries[idx].Bash
	}

	return map[string]string{
		"copilot sessionStart":                     get("sessionStart", 0),
		"copilot preCompact":                       get("preCompact", 0),
		"copilot userPromptSubmitted[nudge drain]": get("userPromptSubmitted", 0),
		"copilot userPromptSubmitted[mail check]":  get("userPromptSubmitted", 1),
	}
}

// extractAntigravityOverlayCommands parses .agents/hooks.json's
// {"<tool-name>": {"PreInvocation": [{"type":"command","command":"...","timeout":30}]}}
// shape and returns a label->command map for every managed hook entry.
func extractAntigravityOverlayCommands(t *testing.T) map[string]string {
	t.Helper()
	data := readOverlayFile(t, "overlay/per-provider/antigravity/.agents/hooks.json")

	var parsed map[string]map[string][]struct {
		Type    string `json:"type"`
		Command string `json:"command"`
		Timeout int    `json:"timeout"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("parsing antigravity overlay hooks.json: %v", err)
	}

	get := func(tool string) string {
		entries := parsed[tool]["PreInvocation"]
		if len(entries) == 0 {
			t.Fatalf("antigravity overlay: %s.PreInvocation not found", tool)
		}
		return entries[0].Command
	}

	return map[string]string{
		"antigravity gascity-prime":       get("gascity-prime"),
		"antigravity gascity-nudge-drain": get("gascity-nudge-drain"),
		"antigravity gascity-mail-check":  get("gascity-mail-check"),
	}
}
