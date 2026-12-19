package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/bootstrap/packs/core"
	"github.com/gastownhall/gascity/internal/shellquote"
)

// writeCodexHookTrustFixture writes a lane hooks.json from the bundled overlay
// and a fake Codex app-server launcher that lists those managed hooks with
// CODEX_HOME under dir. It returns the launcher.
func writeCodexHookTrustFixture(t *testing.T, dir, workDir string) string {
	t.Helper()
	raw, err := core.PackFS.ReadFile("overlay/per-provider/codex/.codex/hooks.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(workDir, ".codex"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, ".codex", "hooks.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Hooks map[string][]struct {
			Hooks []struct{ Command string }
		}
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(workDir, ".codex", "hooks.json")
	var listed []map[string]any
	for _, event := range []struct{ name, label, key string }{
		{"SessionStart", "sessionStart", "session_start"},
		{"PreCompact", "preCompact", "pre_compact"},
		{"UserPromptSubmit", "userPromptSubmit", "user_prompt_submit"},
	} {
		for g, entry := range doc.Hooks[event.name] {
			for h, hook := range entry.Hooks {
				key := fmt.Sprintf("%s:%s:%d:%d", source, event.key, g, h)
				listed = append(listed, map[string]any{
					"key": key, "currentHash": "sha256:" + strings.Repeat(fmt.Sprintf("%x", len(listed)%16), 64),
					"sourcePath": source, "eventName": event.label, "handlerType": "command",
					"command": hook.Command, "enabled": true, "timeoutSec": 600,
				})
			}
		}
	}
	payload, err := json.Marshal(map[string]any{"data": []any{map[string]any{"cwd": workDir, "hooks": listed}}})
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(dir, "home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "hooks-list.json"), payload, 0o600); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "codex")
	body := `#!/bin/sh
read -r request || exit 22
printf '{"id":1,"result":{"codexHome":"%s"}}\n' "$FAKE_CODEX_DIR/home"
read -r request || exit 23
read -r request || exit 24
printf '{"id":2,"result":%s}\n' "$(cat "$FAKE_CODEX_DIR/hooks-list.json")"
`
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	return "FAKE_CODEX_DIR=" + shellquote.Quote(dir) + " " + shellquote.Quote(script)
}

func runInternalCodexHookTrust(t *testing.T, launcher, cityDir, workDir string) (string, string, error) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	cmd := newInternalCodexHookTrustCmd(&stdout, &stderr)
	cmd.SetArgs([]string{"--launcher", launcher, "--city-dir", cityDir, "--workdir", workDir})
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	err := cmd.Execute()
	return stdout.String(), stderr.String(), err
}

func TestInternalCodexHookTrustReportsWhichPathSettledTrust(t *testing.T) {
	cityDir, workDir := t.TempDir(), t.TempDir()
	launcher := writeCodexHookTrustFixture(t, t.TempDir(), workDir)

	out, stderr, err := runInternalCodexHookTrust(t, launcher, cityDir, workDir)
	if err != nil || !strings.Contains(out, "appended 4 managed hook trust record(s)") || !strings.Contains(out, "(launcher started: no saved listing)") {
		t.Fatalf("first start must inspect and say why: out=%q stderr=%q err=%v", out, stderr, err)
	}
	out, stderr, err = runInternalCodexHookTrust(t, launcher, cityDir, workDir)
	if err != nil || !strings.Contains(out, "managed hook trust already on record") || !strings.Contains(out, "launcher not started") {
		t.Fatalf("restart must verify on record: out=%q stderr=%q err=%v", out, stderr, err)
	}
	empty := t.TempDir()
	out, _, err = runInternalCodexHookTrust(t, launcher, cityDir, empty)
	if err != nil || out != "codex-hook-trust: no Codex hooks file in "+empty+"\n" {
		t.Fatalf("no hooks file: out=%q err=%v", out, err)
	}
}

func TestInternalCodexHookTrustWarnsWhenListingCannotBeSaved(t *testing.T) {
	cityDir, workDir := t.TempDir(), t.TempDir()
	launcher := writeCodexHookTrustFixture(t, t.TempDir(), workDir)
	if err := os.MkdirAll(filepath.Join(cityDir, ".gc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cityDir, ".gc", "cache"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	out, stderr, err := runInternalCodexHookTrust(t, launcher, cityDir, workDir)
	if err != nil || !strings.Contains(out, "appended 4") || !strings.Contains(stderr, "warning: saving Codex hook listing") || !strings.Contains(stderr, "the next start inspects again") {
		t.Fatalf("an unsaved listing must warn and still succeed: out=%q stderr=%q err=%v", out, stderr, err)
	}
}
