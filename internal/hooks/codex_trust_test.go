package hooks

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/gastownhall/gascity/internal/bootstrap/packs/core"
	"github.com/gastownhall/gascity/internal/overlay"
	"github.com/gastownhall/gascity/internal/shellquote"
)

func TestAppendCodexTrustPreservesConfig(t *testing.T) {
	// The incident's MCP transport is valid TOML but rejected by Codex's
	// config/batchWrite. Trust must not rewrite or validate unrelated settings.
	original := []byte("# operator comment\n[mcp_servers.node_repl]\ntransport = 'unknown-app-transport'\n")
	record := codexTrustRecord{Key: "/lane/.codex/hooks.json:session_start:0:0", Hash: "sha256:" + strings.Repeat("a", 64)}
	got, count, err := appendCodexTrust(original, []codexTrustRecord{record})
	if err != nil || count != 1 {
		t.Fatalf("append: count=%d err=%v", count, err)
	}
	if !bytes.HasPrefix(got, original) {
		t.Fatal("existing user configuration was rewritten")
	}
	var parsed struct {
		Hooks struct {
			State map[string]struct {
				TrustedHash string `toml:"trusted_hash"`
			}
		}
	}
	if _, err := toml.Decode(string(got), &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed.Hooks.State[record.Key].TrustedHash != record.Hash {
		t.Fatal("missing exact Codex trust record")
	}
	again, count, err := appendCodexTrust(got, []codexTrustRecord{record})
	if err != nil || count != 0 || !bytes.Equal(again, got) {
		t.Fatalf("repeat must be a byte-preserving no-op: count=%d err=%v", count, err)
	}
}

func TestAppendCodexTrustPreservesExistingDecision(t *testing.T) {
	record := codexTrustRecord{Key: "/lane/.codex/hooks.json:session_start:0:0", Hash: "sha256:" + strings.Repeat("a", 64)}
	for _, existing := range []string{
		"[hooks.state.\"/lane/.codex/hooks.json:session_start:0:0\"]\nenabled = false\n",
		"[hooks.state.\"/lane/.codex/hooks.json:session_start:0:0\"]\ntrusted_hash = 'sha256:old'\n",
		"[broken",
	} {
		got, count, err := appendCodexTrust([]byte(existing), []codexTrustRecord{record})
		if err == nil || count != 0 || !bytes.Equal(got, []byte(existing)) {
			t.Fatalf("must preserve existing decision/malformed config: count=%d err=%v got=%q", count, err, got)
		}
	}
}

func TestManagedCodexTrustRequiresExactBundledDefinition(t *testing.T) {
	work := t.TempDir()
	raw, err := core.PackFS.ReadFile("overlay/per-provider/codex/.codex/hooks.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Hooks map[string][]struct{ Hooks []struct{ Command string } }
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	command := doc.Hooks["SessionStart"][0].Hooks[0].Command
	original := codexHook{Key: "managed", CurrentHash: "sha256:" + strings.Repeat("a", 64), SourcePath: filepath.Join(work, ".codex", "hooks.json"), EventName: "sessionStart", HandlerType: "command", Command: command, Enabled: true, TimeoutSec: 600}
	for _, kind := range []string{"bundled", "appended shell", "user hook", "disabled", "async", "timeout", "matcher"} {
		t.Run(kind, func(t *testing.T) {
			hook := original
			switch kind {
			case "appended shell":
				hook.Command += "; echo custom"
			case "user hook":
				hook.SourcePath = "/home/.codex/hooks.json"
			case "disabled":
				hook.Enabled = false
			case "async":
				hook.Async = true
			case "timeout":
				hook.TimeoutSec = 1
			case "matcher":
				matcher := "custom"
				hook.Matcher = &matcher
			}
			payload, err := json.Marshal(map[string]any{"data": []any{map[string]any{"cwd": work, "hooks": []codexHook{hook}}}})
			if err != nil {
				t.Fatal(err)
			}
			var listed codexHooksList
			if err := json.Unmarshal(payload, &listed); err != nil {
				t.Fatal(err)
			}
			records, err := managedCodexTrustRecords(listed, t.TempDir(), work)
			if err != nil {
				t.Fatal(err)
			}
			want := 0
			if kind == "bundled" {
				want = 1
			}
			if len(records) != want {
				t.Fatalf("trusted %d definitions, want %d", len(records), want)
			}
		})
	}
	if _, err := managedCodexTrustRecords(codexHooksList{}, t.TempDir(), work); err == nil {
		t.Fatal("missing inspection must fail")
	}
}

// listCodexHooks lists the hooks of a work folder as Codex does: each under the
// place it has in the file, with a hash of what it says.
func listCodexHooks(t *testing.T, work string) codexHooksList {
	t.Helper()
	file := filepath.Join(work, ".codex", "hooks.json")
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Hooks map[string][]struct {
			Matcher *string
			Hooks   []struct {
				Command string
				Timeout uint64
			}
		}
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	var hooks []codexHook
	for event, groups := range doc.Hooks {
		for g, group := range groups {
			for l, line := range group.Hooks {
				if line.Timeout == 0 {
					line.Timeout = 600
				}
				hooks = append(hooks, codexHook{
					Key:         fmt.Sprintf("%s:%s:%d:%d", file, event, g, l),
					CurrentHash: fmt.Sprintf("sha256:%x", sha256.Sum256(fmt.Appendf(nil, "%s %d", line.Command, line.Timeout))),
					SourcePath:  file, EventName: strings.ToLower(event[:1]) + event[1:], HandlerType: "command",
					Command: line.Command, Matcher: group.Matcher, Enabled: true, TimeoutSec: line.Timeout,
				})
			}
		}
	}
	payload, err := json.Marshal(map[string]any{"data": []any{map[string]any{"cwd": work, "hooks": hooks}}})
	if err != nil {
		t.Fatal(err)
	}
	var listed codexHooksList
	if err := json.Unmarshal(payload, &listed); err != nil {
		t.Fatal(err)
	}
	return listed
}

// Codex files a decision under the place a hook has. What a person puts into
// the file must not bring a line of gc's to a place where another hook was
// trusted, or every start from then on is refused. And it must not take the
// place of gc's prime: Codex runs no line but gc's own until the person has
// reviewed it, and the session would start without its prime.
func TestAPersonsCodexHookLeavesTheStartTrusted(t *testing.T) {
	raw, err := core.PackFS.ReadFile("overlay/per-provider/codex/.codex/hooks.json")
	if err != nil {
		t.Fatal(err)
	}
	shipped, rel := t.TempDir(), filepath.Join(".codex", "hooks.json")
	write := func(t *testing.T, dir string, data []byte) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(dir, ".codex"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, rel), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(shipped, overlay.PerProviderDir, "codex"), raw)

	notes := map[string]any{"type": "command", "command": "./notes.sh"}
	ownGroup := map[string]any{"matcher": "", "hooks": []any{notes}}
	inGroup := func(edit func(lines []any) []any) func([]any) []any {
		return func(groups []any) []any {
			group := groups[0].(map[string]any)
			group["hooks"] = edit(group["hooks"].([]any))
			return groups
		}
	}
	for _, tc := range []struct {
		name, trace string
		edit        func(groups []any) []any
		lines       map[string]int // how many of gc's four lines are trusted then, if not all
	}{
		{"a command in front", "notes.sh", inGroup(func(lines []any) []any { return slices.Insert(lines, 0, any(notes)) }), nil},
		{"a command behind the first line", "notes.sh", inGroup(func(lines []any) []any { return slices.Insert(lines, 1, any(notes)) }), nil},
		{"a command behind", "notes.sh", inGroup(func(lines []any) []any { return append(lines, notes) }), nil},
		{"a time limit on the first line", `"timeout": 30`, inGroup(func(lines []any) []any {
			lines[0].(map[string]any)["timeout"] = 30
			return lines
		}), map[string]int{
			// The person's line stands for gc's, so that no second handoff mail is sent.
			"PreCompact": 3,
			// The person's line stands for gc's, so that no second nudge is sent.
			"UserPromptSubmit": 3,
		}},
		{"a variable in the first line", "NOTES=1 ", inGroup(func(lines []any) []any {
			line := lines[0].(map[string]any)
			line["command"] = "NOTES=1 " + line["command"].(string)
			return lines
		}), nil},
		{"a group in front", "notes.sh", func(groups []any) []any { return []any{ownGroup, groups[0]} }, nil},
		{"a group behind", "notes.sh", func(groups []any) []any { return append(groups, ownGroup) }, nil},
		{"a trusted group from before gc came", "notes.sh", nil, nil},
	} {
		for _, event := range []string{"SessionStart", "PreCompact", "UserPromptSubmit"} {
			t.Run(tc.name+"/"+event, func(t *testing.T) {
				work := t.TempDir()
				var config []byte
				want := 4
				start := func() string {
					t.Helper()
					if err := overlay.CopyDirForProviders(shipped, work, []string{"codex"}, io.Discard); err != nil {
						t.Fatal(err)
					}
					records, err := managedCodexTrustRecords(listCodexHooks(t, work), "", work)
					if err != nil || len(records) != want {
						t.Fatalf("gc's lines in the file: %d of 4, %v, want %d", len(records), err, want)
					}
					if config, _, err = appendCodexTrust(config, records); err != nil {
						t.Fatalf("the start is refused: %v", err)
					}
					data, err := os.ReadFile(filepath.Join(work, rel))
					if err != nil {
						t.Fatal(err)
					}
					return string(data)
				}
				if tc.edit == nil {
					data, err := json.Marshal(map[string]any{"hooks": map[string]any{event: []any{ownGroup}}})
					if err != nil {
						t.Fatal(err)
					}
					write(t, work, data)
					own := listCodexHooks(t, work).Data[0].Hooks[0]
					if config, _, err = appendCodexTrust(nil, []codexTrustRecord{{Key: own.Key, Hash: own.CurrentHash}}); err != nil {
						t.Fatal(err)
					}
				} else {
					var doc map[string]map[string][]any
					if err := json.Unmarshal([]byte(start()), &doc); err != nil {
						t.Fatal(err)
					}
					doc["hooks"][event] = tc.edit(doc["hooks"][event])
					data, err := json.Marshal(doc)
					if err != nil {
						t.Fatal(err)
					}
					write(t, work, data)
				}
				if n, ok := tc.lines[event]; ok {
					want = n
				}
				first := start()
				if !strings.Contains(first, tc.trace) {
					t.Errorf("the start took out what the person wrote:\n%s", first)
				}
				if second := start(); second != first {
					t.Errorf("the next start changed the file\n before: %s\n after:  %s", first, second)
				}
			})
		}
	}
}

func TestCodexInspectionKeepsLauncherAndDropsRuntimeFlags(t *testing.T) {
	got, err := codexInspectionCommand(`CODEX_HOME='/account home' '/wrapper path/codex' -p city --dangerously-bypass-approvals-and-sandbox --model gpt-6-astra -c 'features.hooks=true'`)
	want := "CODEX_HOME='/account home' '/wrapper path/codex' -c 'features.hooks=true' app-server"
	if err != nil || strings.TrimSpace(got) != want {
		t.Fatalf("command=%q err=%v", got, err)
	}
	for _, invalid := range []string{"", "codex --profile", "codex &", "'unclosed"} {
		if _, err := codexInspectionCommand(invalid); err == nil {
			t.Fatalf("accepted unsupported launcher %q", invalid)
		}
	}
}

func TestCodexInspectionPreservesShellLaunchers(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	bin := filepath.Join(home, ".local", "bin", "codex")
	if err := os.MkdirAll(filepath.Dir(bin), 0o700); err != nil {
		t.Fatal(err)
	}
	// A protocol fixture proves the shell actually expands the executable and
	// account home, rather than only comparing a rendered command string.
	script := `#!/bin/sh
[ "$#" = 1 ] && [ "$1" = app-server ] || exit 21
read -r request || exit 22
printf '{"id":1,"result":{"codexHome":"%s"}}\n' "$CODEX_HOME"
read -r request || exit 23
read -r request || exit 24
printf '{"id":2,"result":{"data":[]}}\n'
`
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, launcher string }{
		{"executable expansion", `CODEX_HOME="$HOME/.codex-team" "$HOME/.local/bin/codex" -p city`},
		{"home expansion", `CODEX_HOME="$HOME/.codex-team" ` + shellquote.Quote(bin) + ` --model=gpt-6-astra`},
		{"shell operator", `export CODEX_HOME="$HOME/.codex-team"; test -d "$HOME" && "$HOME/.local/bin/codex" --full-auto`},
		{"quoted options", `CODEX_HOME="$HOME/.codex-team" "$HOME/.local/bin/codex" --profile="city" '--model' "$MODEL" "--full-auto"`},
		{"expanded option values", `CODEX_HOME="$HOME/.codex-team" "$HOME/.local/bin/codex" --model="$MODEL" "--profile=$PROFILE"`},
		{"escaped options", `CODEX_HOME="$HOME/.codex-team" "$HOME/.local/bin/codex" --pro\file\=city --mo\del="$MODEL"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, _, err := inspectCodexHooks(t.Context(), tc.launcher, home)
			if err != nil || got != filepath.Join(home, ".codex-team") {
				t.Fatalf("inspection home=%q err=%v", got, err)
			}
		})
	}
}

func TestCodexInspectionFailureNamesLauncher(t *testing.T) {
	launcher := "exit 27"
	_, _, err := inspectCodexHooks(context.Background(), launcher, t.TempDir())
	if err == nil || !strings.Contains(err.Error(), launcher) {
		t.Fatalf("inspection must name the failed launcher: %v", err)
	}
}
