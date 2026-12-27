package hooks

import (
	"bytes"
	"io"
	iofs "io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/bootstrap/packs/core"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/overlay"
)

// The two writers of an installed hook file: the install at a controller tick
// and the staging at a session's start.
const (
	roadInstall = "install"
	roadStart   = "session start"
)

// takeRoad lets one writer pass over the hook files in workDir.
func takeRoad(t *testing.T, road, provider, overlayDir, workDir string) {
	t.Helper()
	var err error
	switch road {
	case roadInstall:
		err = Install(fsys.OSFS{}, "/city", workDir, []string{provider})
	case roadStart:
		err = overlay.CopyDirForProviders(overlayDir, workDir, []string{provider}, io.Discard)
	default:
		t.Fatalf("no such road: %q", road)
	}
	if err != nil {
		t.Fatalf("%s: %v", road, err)
	}
}

// coreOverlayDir writes the core pack's overlay to a temp folder, as a city has it.
func coreOverlayDir(t *testing.T) string {
	t.Helper()
	source, err := iofs.Sub(core.PackFS, "overlay")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.CopyFS(dir, source); err != nil {
		t.Fatal(err)
	}
	return dir
}

// guardedCommand puts the GC_BIN guard behind the PATH setup of a line that was
// written without it.
func guardedCommand(t *testing.T, command string) string {
	t.Helper()
	for _, endOfSetup := range []string{`:$PATH"; fi; `, `" && `} {
		if setup, call, found := strings.Cut(command, endOfSetup); found {
			return setup + endOfSetup + `{ [ -x "${GC_BIN:-}" ] || unset GC_BIN; } && ` + call
		}
	}
	t.Fatalf("the line has no PATH setup: %s", command)
	return ""
}

func commandsOf(t *testing.T, data []byte) []string {
	t.Helper()
	var commands []string
	for _, line := range hookLines(t, data) {
		commands = append(commands, line.Command)
	}
	return commands
}

// TestInstalledHookFilesGetTheGuard takes the hook files as gc wrote them before
// their lines carried the GC_BIN guard, kept byte for byte in testdata, and
// lets the writers of a hook file pass over them. Every hook ends with one line,
// the guarded one, and a second pass changes nothing.
func TestInstalledHookFilesGetTheGuard(t *testing.T) {
	overlayDir := coreOverlayDir(t)
	eachOrder := [][]string{{roadInstall}, {roadStart}, {roadInstall, roadStart}, {roadStart, roadInstall}}
	for _, file := range []struct {
		frozen, provider, rel string
		roads                 [][]string
	}{
		// When the install wrote Codex's file, a session's start gives SessionStart
		// a second entry, with or without the guard, and the next install folds the
		// two into one. So these roads end with the install.
		{"codex-installed.json", "codex", ".codex/hooks.json", [][]string{{roadInstall}, {roadStart, roadInstall}, {roadInstall, roadStart, roadInstall}}},
		{"codex-staged.json", "codex", ".codex/hooks.json", [][]string{{roadStart}}},
		{"copilot.json", "copilot", ".github/hooks/gascity.json", eachOrder},
		{"antigravity.json", "antigravity", ".agents/hooks.json", eachOrder},
		{"cursor.json", "cursor", ".cursor/hooks.json", eachOrder},
	} {
		before, err := os.ReadFile(filepath.Join("testdata", "unguarded", file.frozen))
		if err != nil {
			t.Fatal(err)
		}
		var want []string
		for _, command := range commandsOf(t, before) {
			want = append(want, guardedCommand(t, command))
		}
		for _, roads := range file.roads {
			t.Run(file.frozen+"/"+strings.Join(roads, ", then "), func(t *testing.T) {
				workDir := t.TempDir()
				dst := filepath.Join(workDir, filepath.FromSlash(file.rel))
				if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(dst, before, 0o644); err != nil {
					t.Fatal(err)
				}
				for _, road := range roads {
					takeRoad(t, road, file.provider, overlayDir, workDir)
				}
				after, err := os.ReadFile(dst)
				if err != nil {
					t.Fatal(err)
				}
				if got := commandsOf(t, after); !slices.Equal(got, want) {
					t.Errorf("the lines of the file\n got:  %s\n want: %s", strings.Join(got, "\n       "), strings.Join(want, "\n       "))
				}

				takeRoad(t, roads[len(roads)-1], file.provider, overlayDir, workDir)
				again, err := os.ReadFile(dst)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(again, after) {
					t.Errorf("a second pass changed the file\n before: %s\n after:  %s", after, again)
				}
			})
		}
	}
}

// TestCodexHooksWithoutGCBinGuard takes the guard out again of a file that gc
// guarded, and gets the file from before it. A person's line keeps its guard.
func TestCodexHooksWithoutGCBinGuard(t *testing.T) {
	for frozen, road := range map[string]string{"codex-installed.json": roadInstall, "codex-staged.json": roadStart} {
		t.Run(frozen, func(t *testing.T) {
			before, err := os.ReadFile(filepath.Join("testdata", "unguarded", frozen))
			if err != nil {
				t.Fatal(err)
			}
			if got, guarded, err := CodexHooksWithoutGCBinGuard(before); err != nil || guarded || !bytes.Equal(got, before) {
				t.Fatalf("guarded = %v, err = %v for a file without a guard:\n%s", guarded, err, got)
			}
			workDir := t.TempDir()
			dst := filepath.Join(workDir, ".codex", "hooks.json")
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(dst, before, 0o644); err != nil {
				t.Fatal(err)
			}
			takeRoad(t, road, "codex", coreOverlayDir(t), workDir)
			after, err := os.ReadFile(dst)
			if err != nil {
				t.Fatal(err)
			}
			if got, guarded, err := CodexHooksWithoutGCBinGuard(after); err != nil || !guarded || !bytes.Equal(got, before) {
				t.Fatalf("guarded = %v, err = %v, the file without its guards:\n%s\nwant:\n%s", guarded, err, got, before)
			}
		})
	}

	mine := []byte(`{"hooks":{"UserPromptSubmit":[{"hooks":[{"command":"{ [ -x \"${GC_BIN:-}\" ] || unset GC_BIN; } && ./mine.sh","timeout":9007199254740993,"type":"command"}]}]}}`)
	want, err := overlay.CanonicalJSON(mine)
	if err != nil {
		t.Fatal(err)
	}
	if got, guarded, err := CodexHooksWithoutGCBinGuard(mine); err != nil || guarded || !bytes.Equal(got, want) {
		t.Fatalf("guarded = %v, err = %v for a person's own line:\n%s", guarded, err, got)
	}
	if _, _, err := CodexHooksWithoutGCBinGuard([]byte(`{"hooks":`)); err == nil {
		t.Fatal("a broken file gave no error")
	}
}

// TestInstallReplacesOnlyItsOwnUnguardedLines puts a person's lines around gc's
// old one. The install changes the text of gc's line where it stands and nothing
// else: not the time limit a person gave it, and not a line that only contains it.
func TestInstallReplacesOnlyItsOwnUnguardedLines(t *testing.T) {
	const old = `export PATH=\"$PATH:$HOME/go/bin:$HOME/.local/bin\" && \"${GC_BIN:-gc}\" prime --hook`
	const now = `export PATH=\"$PATH:$HOME/go/bin:$HOME/.local/bin\" && { [ -x \"${GC_BIN:-}\" ] || unset GC_BIN; } && \"${GC_BIN:-gc}\" prime --hook`
	const oldCursor = `export PATH=\"$PATH:$HOME/go/bin:$HOME/.local/bin\"; if [ -n \"${BD_BIN:-}\" ]; then export PATH=\"${BD_BIN%/*}:$PATH\"; fi; \"${GC_BIN:-gc}\" prime --hook`
	const nowCursor = `export PATH=\"$PATH:$HOME/go/bin:$HOME/.local/bin\"; if [ -n \"${BD_BIN:-}\" ]; then export PATH=\"${BD_BIN%/*}:$PATH\"; fi; { [ -x \"${GC_BIN:-}\" ] || unset GC_BIN; } && \"${GC_BIN:-gc}\" prime --hook`

	for _, tc := range []struct{ provider, dst, before, after string }{
		{
			"copilot", "/work/.github/hooks/gascity.json",
			`{"version":1,"hooks":{"sessionStart":[{"type":"command","bash":"mine first"},{"type":"command","bash":"` + old + `","timeoutSec":90},{"type":"command","bash":"` + old + ` || true"}]}}`,
			`{"version":1,"hooks":{"sessionStart":[{"type":"command","bash":"mine first"},{"type":"command","bash":"` + now + `","timeoutSec":90},{"type":"command","bash":"` + old + ` || true"}]}}`,
		},
		{
			"cursor", "/work/.cursor/hooks.json",
			`{"version":1,"hooks":{"sessionStart":[{"command":"mine first"},{"command":"` + oldCursor + `"},{"command":"` + oldCursor + ` || true"}]}}`,
			`{"version":1,"hooks":{"sessionStart":[{"command":"mine first"},{"command":"` + nowCursor + `"},{"command":"` + oldCursor + ` || true"}]}}`,
		},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			fs := fsys.NewFake()
			fs.Files[tc.dst] = []byte(tc.before)
			if err := Install(fs, "/city", "/work", []string{tc.provider}); err != nil {
				t.Fatalf("Install: %v", err)
			}
			want, err := overlay.CanonicalJSON([]byte(tc.after))
			if err != nil {
				t.Fatal(err)
			}
			if got := fs.Files[tc.dst]; !bytes.Equal(got, want) {
				t.Errorf("the installed file\n got:  %s\n want: %s", got, want)
			}

			for name, custom := range map[string]string{
				"no line of gc's": `{"version":1,"hooks":{"sessionStart":[{"bash":"mine","command":"mine"}]}}`,
				"not JSON":        `{"version":1,`,
				"no hooks":        `{"version":1}`,
			} {
				fs.Files[tc.dst] = []byte(custom)
				if err := Install(fs, "/city", "/work", []string{tc.provider}); err != nil {
					t.Fatalf("%s: Install: %v", name, err)
				}
				if got := string(fs.Files[tc.dst]); got != custom {
					t.Errorf("%s: the install changed the file to %s", name, got)
				}
			}
		})
	}
}

// TestUpgradeCodexHookCommandGuardsGCBinCalls names the shapes a managed Codex
// command can have on disk. A call by GC_BIN gets the guard once, behind the PATH
// export and in front of every variable, and a plain gc keeps its shape.
func TestUpgradeCodexHookCommandGuardsGCBinCalls(t *testing.T) {
	const (
		path  = `export PATH="$PATH:$HOME/go/bin:$HOME/.local/bin" && `
		older = `export PATH="$HOME/go/bin:$HOME/.local/bin:$PATH" && `
		guard = `{ [ -x "${GC_BIN:-}" ] || unset GC_BIN; } && `
		start = `GC_MANAGED_SESSION_HOOK=1 GC_HOOK_EVENT_NAME=SessionStart "${GC_BIN:-gc}" --city '/city' prime --hook --hook-format codex`
		nudge = `"${GC_BIN:-gc}" --city '/city' hook run --timeout 15s --timeout-exit-code 0 -- nudge drain --inject --hook-format codex`
		cycle = `"${GC_BIN:-gc}" --city '/city' handoff --auto --hook-format codex "context cycle"`
	)
	for _, tc := range []struct{ name, event, command, want string }{
		{"no guard yet", "SessionStart", path + start, path + guard + start},
		{"the guard is there", "SessionStart", path + guard + start, ""},
		{"another city, guarded", "PreCompact", path + guard + `"${GC_BIN:-gc}" --city '/old' handoff --auto --hook-format codex "context cycle"`, path + guard + cycle},
		{"a person's variable", "SessionStart", path + `FOO=1 ` + start, path + guard + `FOO=1 ` + start},
		{"a person's variable, guarded", "SessionStart", path + guard + `FOO=1 ` + start, ""},
		{"the older PATH order", "UserPromptSubmit", older + nudge, older + guard + nudge},
		{"no PATH export", "UserPromptSubmit", nudge, guard + nudge},
		{"an event gc has no line for", "Stop", path + nudge, path + guard + nudge},
		{"an event gc has no line for, guarded", "Stop", path + guard + cycle, ""},
		{"a plain gc", "UserPromptSubmit", older + `gc nudge drain --inject`, older + `gc --city '/city' hook run --timeout 15s --timeout-exit-code 0 -- nudge drain --inject --hook-format codex`},
		{"a line of another event", "PreCompact", path + start, ""},
		{"a person's own line", "UserPromptSubmit", `FOO=1 "${GC_BIN:-gc}" mail check --inject --hook-format codex`, ""},
		{"a person's own line, guarded", "UserPromptSubmit", guard + `FOO=1 "${GC_BIN:-gc}" mail check --inject --hook-format codex`, ""},
		{"a longer line", "UserPromptSubmit", path + nudge + ` || true`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, changed := upgradeCodexHookCommand(tc.event, tc.command, "/city")
			if changed != (tc.want != "") {
				t.Fatalf("changed = %v for %s", changed, tc.command)
			}
			if changed && got != tc.want {
				t.Errorf("the command\n got:  %s\n want: %s", got, tc.want)
			}
		})
	}
}

// A guarded prompt line of a Claude settings file is no older form: the --city a
// person gave it stays.
func TestUpgradeClaudeFileLeavesGuardedPromptLines(t *testing.T) {
	existing := []byte(`{"hooks":{"UserPromptSubmit":[{"matcher":"","hooks":[{"type":"command","command":"export PATH=\"$PATH:$HOME/go/bin:$HOME/.local/bin\" && { [ -x \"${GC_BIN:-}\" ] || unset GC_BIN; } && \"${GC_BIN:-gc}\" --city /mine hook run --timeout 15s --timeout-exit-code 0 -- nudge drain --inject"}]}]}}`)
	got, changed, err := upgradeClaudeFile(existing)
	if err != nil || changed {
		t.Fatalf("changed = %v, err = %v, file: %s", changed, err, got)
	}
}
