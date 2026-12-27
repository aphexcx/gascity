package overlay

import (
	"os"
	"testing"
)

func TestGCCall(t *testing.T) {
	const (
		prepended = `export PATH="$HOME/go/bin:$HOME/.local/bin:$PATH" && `
		appended  = `export PATH="$PATH:$HOME/go/bin:$HOME/.local/bin" && `
		cursor    = `export PATH="$PATH:$HOME/go/bin:$HOME/.local/bin"; if [ -n "${BD_BIN:-}" ]; then export PATH="${BD_BIN%/*}:$PATH"; fi; `
		marked    = `GC_MANAGED_SESSION_HOOK=1 GC_HOOK_EVENT_NAME=SessionStart `
		limit     = `hook run --timeout 15s --timeout-exit-code 0 -- `
		cycle     = `handoff --auto 'context cycle'`
	)
	for _, tc := range []struct {
		name, event, command string
		want                 string // "" if gc's own words do not make the command
	}{
		{"a plain line", "SessionStart", `gc prime --hook`, `prime --hook`},
		{"PATH before", "PreCompact", prepended + `gc handoff --auto "context cycle"`, cycle},
		{"PATH after, by GC_BIN", "PreCompact", appended + `"${GC_BIN:-gc}" handoff --auto "context cycle"`, cycle},
		{"with the guard", "PreCompact", appended + GCBinGuard + `"${GC_BIN:-gc}" handoff --auto "context cycle"`, cycle},
		{"Gemini's program", "SessionStart", GCBinGuard + `"${GC_BIN-gc}" prime --hook --hook-format gemini`, `prime --hook --hook-format gemini`},
		{"Cursor's line", "sessionStart", cursor + GCBinGuard + `"${GC_BIN:-gc}" prime --hook`, `prime --hook`},
		{"a managed start", "SessionStart", appended + GCBinGuard + marked + `"${GC_BIN:-gc}" prime --hook`, `prime --hook`},
		{"a managed start in this city", "SessionStart", marked + `gc --city '/a city' prime --hook`, `prime --hook`},
		{"a managed start in another city", "SessionStart", marked + `gc --city /b prime --hook`, `--city /b prime --hook`},
		{"a managed start under another event", "PreCompact", marked + `gc prime --hook`, ""},
		{"another call marked as a start", "SessionStart", marked + `gc handoff --auto "context cycle"`, ""},
		{"half of the marks", "SessionStart", `GC_HOOK_EVENT_NAME=SessionStart gc prime --hook`, ""},
		{"a variable of a person's", "SessionStart", `FOO=1 gc prime --hook`, ""},
		{"a wrapper", "SessionStart", `wrapper gc prime --hook`, ""},
		{"another program", "SessionStart", `gcx prime --hook`, ""},
		{"no arguments", "SessionStart", `gc `, ""},
		{"a comment", "SessionStart", `gc prime --hook # mine`, `prime --hook`},
		{"a prompt line in its time limit", "UserPromptSubmit", `gc ` + limit + `nudge drain --inject`, `nudge drain --inject`},
		{"the other one", "UserPromptSubmit", `gc ` + limit + `mail check --inject --hook-format codex`, `mail check --inject --hook-format codex`},
		{"a handoff in that time limit", "PreCompact", `gc ` + limit + `handoff --auto "context cycle"`, limit + cycle},
		{"a prompt line in another time limit", "UserPromptSubmit", `gc hook run --timeout 5s --timeout-exit-code 0 -- nudge drain --inject`, `hook run --timeout 5s --timeout-exit-code 0 -- nudge drain --inject`},
		{"this city", "UserPromptSubmit", `gc --city '/a city' ` + limit + `nudge drain --inject`, `nudge drain --inject`},
		{"this city, after an equals sign", "PreCompact", `gc --city="/a city" handoff --auto "context cycle"`, cycle},
		{"this city, behind the verb", "PreCompact", `gc handoff --auto --city '/a city' "context cycle"`, cycle},
		{"a city that is not gc's own to read", "UserPromptSubmit", `gc hook run -- own --city '/a city'`, `hook run -- own --city '/a city'`},
		{"another city", "PreCompact", `gc --city /b handoff --auto "context cycle"`, `--city /b ` + cycle},
		{"a city by a relative path", "PreCompact", `gc --city . handoff --auto "context cycle"`, `--city . ` + cycle},
		{"a city and nothing to call", "PreCompact", `gc --city '/a city'`, `--city '/a city'`},
		{"a command after it", "SessionStart", `gc prime --hook && own`, ""},
		{"a second line", "SessionStart", "gc prime --hook\nown", ""},
		{"an escaped blank", "PreCompact", `gc handoff --auto context\ cycle`, ""},
		{"a command in a word", "PreCompact", "gc handoff --auto `cycle`", ""},
		{"a pattern", "SessionStart", `gc prime --hook*`, ""},
		{"a home folder", "SessionStart", `gc prime ~/hook`, ""},
		{"an open quote", "PreCompact", `gc handoff --auto "context cycle`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := GCCall(tc.event, tc.command, "/a city")
			if got != tc.want || ok != (tc.want != "") {
				t.Errorf("GCCall(%q, %q) = %q, %t, want %q", tc.event, tc.command, got, ok, tc.want)
			}
		})
	}

	// A relative path is one of the folder the hook runs in, not of this process.
	here, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd: %v", err)
	}
	if got, _ := GCCall("SessionStart", `gc --city . prime --hook`, here); got != `--city . prime --hook` {
		t.Errorf("GCCall with a relative city = %q, want the city in it", got)
	}
}
