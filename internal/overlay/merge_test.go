package overlay

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestIsMergeablePath(t *testing.T) {
	tests := []struct {
		path string
		want bool
	}{
		{".agents/hooks.json", true},
		{".claude/settings.json", true},
		{".gemini/settings.json", true},
		{".codex/hooks.json", true},
		{".cursor/hooks.json", true},
		{".github/hooks/gascity.json", true},
		// Negative cases.
		{".claude/settings.local.json", false},
		{".opencode/config.js", false},
		{"settings.json", false},
		{".claude/hooks.json", false},
		{"", false},
	}
	for _, tt := range tests {
		if got := IsMergeablePath(tt.path); got != tt.want {
			t.Errorf("IsMergeablePath(%q) = %v, want %v", tt.path, got, tt.want)
		}
	}
}

func TestMergeSettingsJSON_UnionHookCategories(t *testing.T) {
	base := `{
		"hooks": {
			"SessionStart": [{"matcher": "", "hooks": [{"type": "command", "command": "start"}]}],
			"Stop": [{"matcher": "", "hooks": [{"type": "command", "command": "stop"}]}]
		}
	}`
	over := `{
		"hooks": {
			"PreToolUse": [{"matcher": "Bash(*foo*)", "hooks": [{"type": "command", "command": "guard"}]}]
		}
	}`

	result, err := MergeSettingsJSON([]byte(base), []byte(over))
	if err != nil {
		t.Fatalf("MergeSettingsJSON: %v", err)
	}

	var doc map[string]any
	if err := json.Unmarshal(result, &doc); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	hooks := doc["hooks"].(map[string]any)

	// All three categories must be present.
	for _, cat := range []string{"SessionStart", "Stop", "PreToolUse"} {
		if _, ok := hooks[cat]; !ok {
			t.Errorf("missing hook category %q after merge", cat)
		}
	}
}

func TestMergeSettingsJSON_CanonicalizesCommandsWithoutHTMLEscaping(t *testing.T) {
	base := `{"hooks":{"SessionStart":[{"matcher":"","hooks":[{"type":"command","command":"export PATH=\"$HOME/bin:$PATH\" && gc prime"}]}]}}`
	over := `{}`

	result, err := MergeSettingsJSON([]byte(base), []byte(over))
	if err != nil {
		t.Fatalf("MergeSettingsJSON: %v", err)
	}

	if bytes.Contains(result, []byte(`\u0026`)) {
		t.Fatalf("merged JSON escaped command operator:\n%s", result)
	}
	if !bytes.Contains(result, []byte(` && gc prime`)) {
		t.Fatalf("merged JSON missing literal command operator:\n%s", result)
	}
}

func TestMergeSettingsJSON_SameMatcherReplacement(t *testing.T) {
	// Crew scenario: overlay changes PreCompact catch-all command.
	base := `{
		"hooks": {
			"PreCompact": [{"matcher": "", "hooks": [{"type": "command", "command": "gc prime"}]}]
		}
	}`
	over := `{
		"hooks": {
			"PreCompact": [{"matcher": "", "hooks": [{"type": "command", "command": "gc handoff --auto \"context cycle\""}]}]
		}
	}`

	result, err := MergeSettingsJSON([]byte(base), []byte(over))
	if err != nil {
		t.Fatalf("MergeSettingsJSON: %v", err)
	}

	var doc map[string]any
	if err := json.Unmarshal(result, &doc); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	hooks := doc["hooks"].(map[string]any)
	arr := hooks["PreCompact"].([]any)
	if len(arr) != 1 {
		t.Fatalf("PreCompact entries = %d, want 1", len(arr))
	}
	entry := arr[0].(map[string]any)
	innerHooks := entry["hooks"].([]any)
	cmd := innerHooks[0].(map[string]any)["command"].(string)
	if cmd != `gc handoff --auto "context cycle"` {
		t.Errorf("PreCompact command = %q, want gc handoff", cmd)
	}
}

func TestMergeSettingsJSON_AppendNewMatcher(t *testing.T) {
	// Witness scenario: overlay adds PreToolUse guards to base that has none.
	base := `{
		"hooks": {
			"SessionStart": [{"matcher": "", "hooks": [{"type": "command", "command": "gc prime"}]}]
		}
	}`
	over := `{
		"hooks": {
			"PreToolUse": [
				{"matcher": "Bash(*foo*)", "hooks": [{"type": "command", "command": "guard1"}]},
				{"matcher": "Bash(*bar*)", "hooks": [{"type": "command", "command": "guard2"}]}
			]
		}
	}`

	result, err := MergeSettingsJSON([]byte(base), []byte(over))
	if err != nil {
		t.Fatalf("MergeSettingsJSON: %v", err)
	}

	var doc map[string]any
	if err := json.Unmarshal(result, &doc); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	hooks := doc["hooks"].(map[string]any)

	// SessionStart preserved from base.
	if _, ok := hooks["SessionStart"]; !ok {
		t.Error("SessionStart missing from base")
	}
	// PreToolUse from overlay.
	arr := hooks["PreToolUse"].([]any)
	if len(arr) != 2 {
		t.Errorf("PreToolUse entries = %d, want 2", len(arr))
	}
}

func TestMergeSettingsJSON_NonHookKeysOverride(t *testing.T) {
	base := `{"version": "1.0", "editorMode": "vim"}`
	over := `{"version": "2.0", "newKey": true}`

	result, err := MergeSettingsJSON([]byte(base), []byte(over))
	if err != nil {
		t.Fatalf("MergeSettingsJSON: %v", err)
	}

	var doc map[string]any
	if err := json.Unmarshal(result, &doc); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}

	if doc["version"] != "2.0" {
		t.Errorf("version = %v, want 2.0", doc["version"])
	}
	if doc["editorMode"] != "vim" {
		t.Errorf("editorMode = %v, want vim (preserved from base)", doc["editorMode"])
	}
	if doc["newKey"] != true {
		t.Errorf("newKey = %v, want true", doc["newKey"])
	}
}

func TestMergeSettingsJSON_CursorFormat_CommandIdentity(t *testing.T) {
	base := `{
		"hooks": {
			"PreToolUse": [{"command": "lint.sh", "on": "save"}]
		}
	}`
	over := `{
		"hooks": {
			"PreToolUse": [
				{"command": "lint.sh", "on": "always"},
				{"command": "format.sh", "on": "save"}
			]
		}
	}`

	result, err := MergeSettingsJSON([]byte(base), []byte(over))
	if err != nil {
		t.Fatalf("MergeSettingsJSON: %v", err)
	}

	var doc map[string]any
	if err := json.Unmarshal(result, &doc); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}

	arr := doc["hooks"].(map[string]any)["PreToolUse"].([]any)
	if len(arr) != 2 {
		t.Fatalf("PreToolUse entries = %d, want 2 (replace + append)", len(arr))
	}
	// lint.sh replaced in-place.
	first := arr[0].(map[string]any)
	if first["on"] != "always" {
		t.Errorf("lint.sh 'on' = %v, want 'always'", first["on"])
	}
	// format.sh appended.
	second := arr[1].(map[string]any)
	if second["command"] != "format.sh" {
		t.Errorf("second entry command = %v, want format.sh", second["command"])
	}
}

func TestMergeSettingsJSON_BashIdentity(t *testing.T) {
	base := `{
		"hooks": {
			"Stop": [{"bash": "cleanup.sh"}]
		}
	}`
	over := `{
		"hooks": {
			"Stop": [{"bash": "cleanup.sh", "timeout": 30}]
		}
	}`

	result, err := MergeSettingsJSON([]byte(base), []byte(over))
	if err != nil {
		t.Fatalf("MergeSettingsJSON: %v", err)
	}

	var doc map[string]any
	if err := json.Unmarshal(result, &doc); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}

	arr := doc["hooks"].(map[string]any)["Stop"].([]any)
	if len(arr) != 1 {
		t.Fatalf("Stop entries = %d, want 1 (replaced)", len(arr))
	}
	entry := arr[0].(map[string]any)
	if entry["timeout"] != float64(30) {
		t.Errorf("timeout = %v, want 30", entry["timeout"])
	}
}

func TestMergeSettingsJSON_EmptyBase(t *testing.T) {
	over := `{"hooks": {"Stop": [{"matcher": "", "hooks": []}]}}`
	result, err := MergeSettingsJSON([]byte(`{}`), []byte(over))
	if err != nil {
		t.Fatalf("MergeSettingsJSON: %v", err)
	}

	var doc map[string]any
	if err := json.Unmarshal(result, &doc); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	if _, ok := doc["hooks"].(map[string]any)["Stop"]; !ok {
		t.Error("Stop hook missing")
	}
}

func TestMergeSettingsJSON_EmptyOverlay(t *testing.T) {
	base := `{"hooks": {"Stop": [{"matcher": "", "hooks": []}]}}`
	result, err := MergeSettingsJSON([]byte(base), []byte(`{}`))
	if err != nil {
		t.Fatalf("MergeSettingsJSON: %v", err)
	}

	var doc map[string]any
	if err := json.Unmarshal(result, &doc); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	if _, ok := doc["hooks"].(map[string]any)["Stop"]; !ok {
		t.Error("Stop hook from base missing after empty overlay")
	}
}

func TestMergeSettingsJSON_InvalidBase(t *testing.T) {
	_, err := MergeSettingsJSON([]byte(`not json`), []byte(`{}`))
	if err == nil {
		t.Error("expected error for invalid base JSON")
	}
}

func TestMergeSettingsJSON_InvalidOverlay(t *testing.T) {
	_, err := MergeSettingsJSON([]byte(`{}`), []byte(`not json`))
	if err == nil {
		t.Error("expected error for invalid overlay JSON")
	}
}

func TestMergeSettingsJSON_NullOverlayIsNotObject(t *testing.T) {
	_, err := MergeSettingsJSON([]byte(`{}`), []byte(`null`))
	if err == nil {
		t.Fatal("expected error for null overlay JSON")
	}
	if !IsOverlayObjectShapeError(err) {
		t.Fatalf("expected overlay object-shape error, got %v", err)
	}
}

func TestMergeSettingsJSON_WitnessScenario(t *testing.T) {
	// Full witness scenario: base has 4 default hooks, overlay adds PreToolUse only.
	base := `{
		"hooks": {
			"SessionStart": [{"matcher": "", "hooks": [{"type": "command", "command": "gc prime"}]}],
			"PreCompact": [{"matcher": "", "hooks": [{"type": "command", "command": "gc prime"}]}],
			"UserPromptSubmit": [{"matcher": "", "hooks": [{"type": "command", "command": "gc mail check --inject"}]}],
			"Stop": [{"matcher": "", "hooks": [{"type": "command", "command": "gc hook --inject"}]}]
		}
	}`
	over := `{
		"hooks": {
			"PreToolUse": [
				{"matcher": "Bash(*bd mol pour*patrol*)", "hooks": [{"type": "command", "command": "echo BLOCKED && exit 2"}]},
				{"matcher": "Bash(*bd mol pour *mol-witness*)", "hooks": [{"type": "command", "command": "echo BLOCKED && exit 2"}]}
			]
		}
	}`

	result, err := MergeSettingsJSON([]byte(base), []byte(over))
	if err != nil {
		t.Fatalf("MergeSettingsJSON: %v", err)
	}

	var doc map[string]any
	if err := json.Unmarshal(result, &doc); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	hooks := doc["hooks"].(map[string]any)

	// All 5 categories present.
	for _, cat := range []string{"SessionStart", "PreCompact", "UserPromptSubmit", "Stop", "PreToolUse"} {
		if _, ok := hooks[cat]; !ok {
			t.Errorf("missing category %q", cat)
		}
	}
	// PreToolUse has 2 entries.
	arr := hooks["PreToolUse"].([]any)
	if len(arr) != 2 {
		t.Errorf("PreToolUse entries = %d, want 2", len(arr))
	}
}

func TestMergeSettingsJSON_CrewScenario(t *testing.T) {
	// Full crew scenario: base has 4 hooks, overlay overrides PreCompact only.
	base := `{
		"hooks": {
			"SessionStart": [{"matcher": "", "hooks": [{"type": "command", "command": "gc prime"}]}],
			"PreCompact": [{"matcher": "", "hooks": [{"type": "command", "command": "gc prime"}]}],
			"UserPromptSubmit": [{"matcher": "", "hooks": [{"type": "command", "command": "gc mail check --inject"}]}],
			"Stop": [{"matcher": "", "hooks": [{"type": "command", "command": "gc hook --inject"}]}]
		}
	}`
	over := `{
		"hooks": {
			"PreCompact": [{"matcher": "", "hooks": [{"type": "command", "command": "gc handoff --auto \"context cycle\""}]}]
		}
	}`

	result, err := MergeSettingsJSON([]byte(base), []byte(over))
	if err != nil {
		t.Fatalf("MergeSettingsJSON: %v", err)
	}

	var doc map[string]any
	if err := json.Unmarshal(result, &doc); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	hooks := doc["hooks"].(map[string]any)

	// All 4 categories still present.
	for _, cat := range []string{"SessionStart", "PreCompact", "UserPromptSubmit", "Stop"} {
		if _, ok := hooks[cat]; !ok {
			t.Errorf("missing category %q", cat)
		}
	}
	// PreCompact replaced.
	arr := hooks["PreCompact"].([]any)
	if len(arr) != 1 {
		t.Fatalf("PreCompact entries = %d, want 1", len(arr))
	}
	entry := arr[0].(map[string]any)
	innerHooks := entry["hooks"].([]any)
	cmd := innerHooks[0].(map[string]any)["command"].(string)
	if cmd != `gc handoff --auto "context cycle"` {
		t.Errorf("PreCompact command = %q, want gc handoff", cmd)
	}
}

func TestMergeSettingsJSON_BackwardCompat_FullOverlay(t *testing.T) {
	// When overlay contains all hooks (legacy full copy), result equals overlay content.
	full := `{
		"hooks": {
			"SessionStart": [{"matcher": "", "hooks": [{"type": "command", "command": "gc prime"}]}],
			"PreCompact": [{"matcher": "", "hooks": [{"type": "command", "command": "gc handoff --auto \"context cycle\""}]}],
			"UserPromptSubmit": [{"matcher": "", "hooks": [{"type": "command", "command": "gc mail check --inject"}]}],
			"Stop": [{"matcher": "", "hooks": [{"type": "command", "command": "gc hook --inject"}]}]
		}
	}`
	base := `{
		"hooks": {
			"SessionStart": [{"matcher": "", "hooks": [{"type": "command", "command": "gc prime"}]}],
			"PreCompact": [{"matcher": "", "hooks": [{"type": "command", "command": "gc prime"}]}],
			"UserPromptSubmit": [{"matcher": "", "hooks": [{"type": "command", "command": "gc mail check --inject"}]}],
			"Stop": [{"matcher": "", "hooks": [{"type": "command", "command": "gc hook --inject"}]}]
		}
	}`

	result, err := MergeSettingsJSON([]byte(base), []byte(full))
	if err != nil {
		t.Fatalf("MergeSettingsJSON: %v", err)
	}

	// Parse both and compare structurally.
	var resultDoc, fullDoc map[string]any
	if err := json.Unmarshal(result, &resultDoc); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	if err := json.Unmarshal([]byte(full), &fullDoc); err != nil {
		t.Fatalf("unmarshal full: %v", err)
	}

	// Re-marshal both for string comparison (normalized).
	resultNorm, _ := json.Marshal(resultDoc)
	fullNorm, _ := json.Marshal(fullDoc)
	if string(resultNorm) != string(fullNorm) {
		t.Errorf("full overlay merge produced different result:\ngot:  %s\nwant: %s", resultNorm, fullNorm)
	}
}

func TestMergeSettingsJSON_NoIdentityAlwaysAppends(t *testing.T) {
	base := `{
		"hooks": {
			"Stop": [{"custom": "field1"}]
		}
	}`
	over := `{
		"hooks": {
			"Stop": [{"custom": "field2"}]
		}
	}`

	result, err := MergeSettingsJSON([]byte(base), []byte(over))
	if err != nil {
		t.Fatalf("MergeSettingsJSON: %v", err)
	}

	var doc map[string]any
	if err := json.Unmarshal(result, &doc); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}

	arr := doc["hooks"].(map[string]any)["Stop"].([]any)
	if len(arr) != 2 {
		t.Errorf("Stop entries = %d, want 2 (both appended since no identity)", len(arr))
	}
}

// maHookEntry is the wrapper shape used by packs like model-advisor: a Claude
// hook entry with NO top-level "matcher" and the command nested inside an inner
// "hooks" array. Before the dedup fix this shape had no identity key and was
// appended unconditionally on every re-projection, accumulating without bound.
const maHookEntry = `{"hooks":[{"type":"command","command":"bash $CLAUDE_PROJECT_DIR/packs/model-advisor/hooks/capture-invocation.sh"}]}`

func stopEntries(t *testing.T, merged []byte) []any {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(merged, &doc); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	hooks, ok := doc["hooks"].(map[string]any)
	if !ok {
		t.Fatalf("result has no hooks object: %s", merged)
	}
	arr, ok := hooks["Stop"].([]any)
	if !ok {
		t.Fatalf("result has no Stop array: %s", merged)
	}
	return arr
}

func TestMergeSettingsJSON_MatcherlessWrapper_DedupsIdenticalCommand(t *testing.T) {
	// Regression: overlay re-projects a Stop hook that already exists in the
	// target. The matcherless wrapper must be deduped by its inner command(s),
	// not appended again. (Bug: 60-1000+ duplicate capture-invocation.sh hooks.)
	base := `{"hooks":{"Stop":[` + maHookEntry + `]}}`
	over := `{"hooks":{"Stop":[` + maHookEntry + `]}}`

	result, err := MergeSettingsJSON([]byte(base), []byte(over))
	if err != nil {
		t.Fatalf("MergeSettingsJSON: %v", err)
	}
	if got := len(stopEntries(t, result)); got != 1 {
		t.Errorf("Stop entries = %d, want 1 (identical command must not duplicate)", got)
	}
}

func TestMergeSettingsJSON_MatcherlessWrapper_IdempotentAcrossManyMerges(t *testing.T) {
	// N re-projections of the same overlay must converge to exactly 1 copy,
	// not N copies. This is the session-start accumulation that broke prod.
	doc := []byte(`{"hooks":{"Stop":[` + maHookEntry + `]}}`)
	merged := doc
	for i := 0; i < 25; i++ {
		var err error
		merged, err = MergeSettingsJSON(merged, doc)
		if err != nil {
			t.Fatalf("merge iteration %d: %v", i, err)
		}
	}
	if got := len(stopEntries(t, merged)); got != 1 {
		t.Errorf("Stop entries after 25 merges = %d, want 1 (idempotent)", got)
	}
}

func TestMergeSettingsJSON_MatcherlessWrapper_DistinctCommandsCoexist(t *testing.T) {
	// A genuinely different matcherless command must still be added, and two
	// distinct commands must coexist (dedup keys on command content, not shape).
	other := `{"hooks":[{"type":"command","command":"bash $CLAUDE_PROJECT_DIR/packs/other/hooks/run.sh"}]}`
	base := `{"hooks":{"Stop":[` + maHookEntry + `]}}`
	over := `{"hooks":{"Stop":[` + other + `]}}`

	result, err := MergeSettingsJSON([]byte(base), []byte(over))
	if err != nil {
		t.Fatalf("MergeSettingsJSON: %v", err)
	}
	if got := len(stopEntries(t, result)); got != 2 {
		t.Errorf("Stop entries = %d, want 2 (distinct commands coexist)", got)
	}
}

func TestMergeSettingsJSON_MatcherlessWrapper_PreservesCoreHook(t *testing.T) {
	// Core (non-overlay) hooks projected by gc itself use a "matcher" wrapper.
	// Merging a matcherless pack hook must preserve the core entry and append
	// the pack entry exactly once (ordering: core first).
	core := `{"matcher":"","hooks":[{"type":"command","command":"gc hook --inject"}]}`
	base := `{"hooks":{"Stop":[` + core + `]}}`
	over := `{"hooks":{"Stop":[` + maHookEntry + `]}}`

	result, err := MergeSettingsJSON([]byte(base), []byte(over))
	if err != nil {
		t.Fatalf("MergeSettingsJSON: %v", err)
	}
	arr := stopEntries(t, result)
	if len(arr) != 2 {
		t.Fatalf("Stop entries = %d, want 2 (core preserved + pack appended)", len(arr))
	}
	first, _ := arr[0].(map[string]any)
	if _, hasMatcher := first["matcher"]; !hasMatcher {
		t.Errorf("core hook (with matcher) must remain first; got %v", arr[0])
	}
	// Re-merging the overlay again must not add a third entry.
	result2, err := MergeSettingsJSON(result, []byte(over))
	if err != nil {
		t.Fatalf("second MergeSettingsJSON: %v", err)
	}
	if got := len(stopEntries(t, result2)); got != 2 {
		t.Errorf("Stop entries after re-merge = %d, want 2 (still idempotent with core present)", got)
	}
}

func TestMergeSettingsJSON_MatcherlessWrapper_RealWorldRecovery(t *testing.T) {
	// Reproduce the observed corrupt state: a Stop array already bloated with
	// many identical matcherless entries. Re-projecting the overlay must not
	// grow it further (the fix is forward-looking; it stops accumulation).
	bloat := make([]string, 50)
	for i := range bloat {
		bloat[i] = maHookEntry
	}
	base := `{"hooks":{"Stop":[` + joinJSON(bloat) + `]}}`
	over := `{"hooks":{"Stop":[` + maHookEntry + `]}}`

	result, err := MergeSettingsJSON([]byte(base), []byte(over))
	if err != nil {
		t.Fatalf("MergeSettingsJSON: %v", err)
	}
	// The overlay's single copy collapses into the existing duplicates: count
	// must not increase past the pre-existing bloat (no new append).
	if got := len(stopEntries(t, result)); got > 50 {
		t.Errorf("Stop entries = %d, want <= 50 (overlay must not append to existing bloat)", got)
	}
}

func joinJSON(parts []string) string {
	out := ""
	for i, p := range parts {
		if i > 0 {
			out += ","
		}
		out += p
	}
	return out
}

func TestMergeSettingsJSON_EmptyArrayPreservesBase(t *testing.T) {
	// Union-only semantics: an empty overlay array does NOT remove base entries.
	base := `{
		"hooks": {
			"SessionStart": [{"matcher": "", "hooks": [{"type": "command", "command": "gc prime"}]}]
		}
	}`
	over := `{
		"hooks": {
			"SessionStart": []
		}
	}`

	result, err := MergeSettingsJSON([]byte(base), []byte(over))
	if err != nil {
		t.Fatalf("MergeSettingsJSON: %v", err)
	}

	var doc map[string]any
	if err := json.Unmarshal(result, &doc); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}

	arr := doc["hooks"].(map[string]any)["SessionStart"].([]any)
	if len(arr) != 1 {
		t.Errorf("SessionStart entries = %d, want 1 (base preserved with empty overlay)", len(arr))
	}
}

func TestWrapsBareHooks(t *testing.T) {
	tests := []struct {
		path string
		want bool
	}{
		{".claude/settings.json", true},
		// Other providers keep bare entries verbatim.
		{".gemini/settings.json", false},
		{".codex/hooks.json", false},
		{".cursor/hooks.json", false},
		{".github/hooks/gascity.json", false},
		{"settings.json", false},
		{"", false},
	}
	for _, tt := range tests {
		if got := WrapsBareHooks(tt.path); got != tt.want {
			t.Errorf("WrapsBareHooks(%q) = %v, want %v", tt.path, got, tt.want)
		}
	}
}

// preToolUse is a small helper to pull the PreToolUse array out of a merged
// settings document.
func preToolUse(t *testing.T, merged []byte) []any {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(merged, &doc); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	hooks, ok := doc["hooks"].(map[string]any)
	if !ok {
		t.Fatalf("no hooks map in result: %s", merged)
	}
	arr, ok := hooks["PreToolUse"].([]any)
	if !ok {
		t.Fatalf("no PreToolUse array in result: %s", merged)
	}
	return arr
}

func innerCommand(t *testing.T, entry any) string {
	t.Helper()
	m, ok := entry.(map[string]any)
	if !ok {
		t.Fatalf("entry is not an object: %v", entry)
	}
	inner, ok := m["hooks"].([]any)
	if !ok || len(inner) == 0 {
		t.Fatalf("entry has no wrapped hooks array: %v", m)
	}
	return inner[0].(map[string]any)["command"].(string)
}

func TestMergeSettingsJSON_WrapBareHooks_NormalizesOverlayBareEntry(t *testing.T) {
	// A bare {type,command} entry from the overlay is the exact shape the ubs
	// pack shipped; with WithWrapBareHooks it must become valid Claude form.
	base := `{}`
	over := `{"hooks":{"PreToolUse":[{"type":"command","command":"scan"}]}}`

	result, err := MergeSettingsJSON([]byte(base), []byte(over), WithWrapBareHooks())
	if err != nil {
		t.Fatalf("MergeSettingsJSON: %v", err)
	}
	arr := preToolUse(t, result)
	if len(arr) != 1 {
		t.Fatalf("PreToolUse entries = %d, want 1", len(arr))
	}
	entry := arr[0].(map[string]any)
	if entry["matcher"] != "" {
		t.Errorf("matcher = %v, want empty string", entry["matcher"])
	}
	if got := innerCommand(t, entry); got != "scan" {
		t.Errorf("inner command = %q, want scan", got)
	}
}

func TestMergeSettingsJSON_WrapBareHooks_NormalizesBaseBareEntry(t *testing.T) {
	// Models the accumulated agent file: a stale bare entry already in the
	// destination (base) plus the overlay's wrapped entry. After merge both
	// must be valid (carry a "hooks" array) — no /doctor error.
	base := `{"hooks":{"PreToolUse":[{"type":"command","command":"scan"}]}}`
	over := `{"hooks":{"PreToolUse":[{"matcher":"Bash","hooks":[{"type":"command","command":"scan"}]}]}}`

	result, err := MergeSettingsJSON([]byte(base), []byte(over), WithWrapBareHooks())
	if err != nil {
		t.Fatalf("MergeSettingsJSON: %v", err)
	}
	arr := preToolUse(t, result)
	if len(arr) != 2 {
		t.Fatalf("PreToolUse entries = %d, want 2", len(arr))
	}
	for i, e := range arr {
		m := e.(map[string]any)
		if _, ok := m["hooks"]; !ok {
			t.Errorf("entry[%d] = %v lacks a hooks array (invalid Claude shape)", i, m)
		}
	}
}

func TestMergeSettingsJSON_WrapBareHooks_PreservesDistinctBareEntries(t *testing.T) {
	// Two distinct bare commands must both survive (no collapse / data loss).
	base := `{"hooks":{"PreToolUse":[{"type":"command","command":"a"}]}}`
	over := `{"hooks":{"PreToolUse":[{"type":"command","command":"b"}]}}`

	result, err := MergeSettingsJSON([]byte(base), []byte(over), WithWrapBareHooks())
	if err != nil {
		t.Fatalf("MergeSettingsJSON: %v", err)
	}
	arr := preToolUse(t, result)
	if len(arr) != 2 {
		t.Fatalf("PreToolUse entries = %d, want 2 (no data loss)", len(arr))
	}
	seen := map[string]bool{}
	for _, e := range arr {
		seen[innerCommand(t, e)] = true
	}
	if !seen["a"] || !seen["b"] {
		t.Errorf("expected both commands a and b preserved, got %v", seen)
	}
}

func TestMergeSettingsJSON_WrapBareHooks_LeavesWrappedUnchanged(t *testing.T) {
	base := `{}`
	over := `{"hooks":{"PreToolUse":[{"matcher":"Bash","hooks":[{"type":"command","command":"scan"}]}]}}`

	result, err := MergeSettingsJSON([]byte(base), []byte(over), WithWrapBareHooks())
	if err != nil {
		t.Fatalf("MergeSettingsJSON: %v", err)
	}
	arr := preToolUse(t, result)
	if len(arr) != 1 {
		t.Fatalf("PreToolUse entries = %d, want 1", len(arr))
	}
	if arr[0].(map[string]any)["matcher"] != "Bash" {
		t.Errorf("matcher = %v, want Bash (already-wrapped entry must be unchanged)", arr[0].(map[string]any)["matcher"])
	}
}

func TestMergeSettingsJSON_NoWrap_LeavesBareEntries(t *testing.T) {
	// Without the option, Codex/Cursor-style bare entries are preserved verbatim
	// (merged by command identity), never wrapped.
	base := `{"hooks":{"PreToolUse":[{"command":"lint.sh"}]}}`
	over := `{"hooks":{"PreToolUse":[{"command":"lint.sh","on":"always"}]}}`

	result, err := MergeSettingsJSON([]byte(base), []byte(over))
	if err != nil {
		t.Fatalf("MergeSettingsJSON: %v", err)
	}
	arr := preToolUse(t, result)
	if len(arr) != 1 {
		t.Fatalf("PreToolUse entries = %d, want 1 (replaced by identity)", len(arr))
	}
	if _, wrapped := arr[0].(map[string]any)["hooks"]; wrapped {
		t.Errorf("bare entry was wrapped without WithWrapBareHooks: %v", arr[0])
	}
}

// A managed line that gained the GC_BIN guard takes the place of the same line
// without it, in the files whose entries are known by their text.
func TestMergeSettingsJSON_GuardedLineReplacesTheUnguardedOne(t *testing.T) {
	const old = `export X=1 && \"${GC_BIN:-gc}\" prime`
	const now = `export X=1 && { [ -x \"${GC_BIN:-}\" ] || unset GC_BIN; } && \"${GC_BIN:-gc}\" prime`
	for _, key := range []string{"command", "bash"} {
		entry := func(text string) string { return `{"` + key + `":"` + text + `"}` }
		doc := func(entries ...string) string {
			return `{"hooks":{"start":[` + strings.Join(entries, ",") + `]}}`
		}
		for _, tc := range []struct{ name, base, over, want string }{
			{"in its place", doc(entry("before"), entry(old), entry("after")), doc(entry(now)), doc(entry("before"), entry(now), entry("after"))},
			{"once when both are there", doc(entry(now), entry("mine"), entry(old)), doc(entry(now)), doc(entry(now), entry("mine"))},
			{"once when the old one comes first", doc(entry(old), entry("mine"), entry(now)), doc(entry(now)), doc(entry("mine"), entry(now))},
			{"a longer line stays", doc(entry(old + " || true")), doc(entry(now)), doc(entry(old+" || true"), entry(now))},
			{"another event stays", `{"hooks":{"stop":[` + entry(old) + `]}}`, doc(entry(now)), `{"hooks":{"start":[` + entry(now) + `],"stop":[` + entry(old) + `]}}`},
			{"lines that never had a guard", doc(entry("plain")), doc(entry("other")), doc(entry("plain"), entry("other"))},
		} {
			t.Run(key+"/"+tc.name, func(t *testing.T) {
				got, err := MergeSettingsJSON([]byte(tc.base), []byte(tc.over))
				if err != nil {
					t.Fatalf("MergeSettingsJSON: %v", err)
				}
				want, err := CanonicalJSON([]byte(tc.want))
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(got, want) {
					t.Errorf("the merged file\n got:  %s\n want: %s", got, want)
				}
			})
		}
	}
}

// stageHookGroups stages a provider's hook file that ships the groups over for
// event onto a work folder that has the groups base, and returns the groups the
// folder has then.
func stageHookGroups(t *testing.T, provider, rel, event, base, over string) string {
	t.Helper()
	src, dst := t.TempDir(), t.TempDir()
	for file, groups := range map[string]string{
		filepath.Join(src, PerProviderDir, provider, rel): over,
		filepath.Join(dst, rel):                           base,
	} {
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(`{"hooks":{"`+event+`":`+groups+`}}`), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var before []byte
	for start := 1; start <= 2; start++ {
		if err := CopyDirForProviders(src, dst, []string{provider}, io.Discard); err != nil {
			t.Fatal(err)
		}
		after, err := os.ReadFile(filepath.Join(dst, rel))
		if err != nil {
			t.Fatal(err)
		}
		if start == 2 && !bytes.Equal(after, before) {
			t.Fatalf("the second start changed the file\n before: %s\n after:  %s", before, after)
		}
		before = after
	}
	var doc struct {
		Hooks map[string]json.RawMessage `json:"hooks"`
	}
	if err := json.Unmarshal(before, &doc); err != nil {
		t.Fatal(err)
	}
	return canonicalText(t, string(doc.Hooks[event]))
}

func canonicalText(t *testing.T, text string) string {
	t.Helper()
	data, err := CanonicalJSON([]byte(text))
	if err != nil {
		t.Fatalf("%v\n%s", err, text)
	}
	return string(data)
}

// hookLine is a command hook in JSON, with more fields when given.
func hookLine(t *testing.T, command string, more ...string) string {
	t.Helper()
	text, err := json.Marshal(command)
	if err != nil {
		t.Fatal(err)
	}
	return `{"type":"command","command":` + string(text) + strings.Join(more, "") + `}`
}

func hookGroup(lines ...string) string {
	return `[{"matcher":"","hooks":[` + strings.Join(lines, ",") + `]}]`
}

const (
	codexPath      = `export PATH="$PATH:$HOME/go/bin:$HOME/.local/bin" && `
	codexPrime     = codexPath + GCBinGuard + `GC_MANAGED_SESSION_HOOK=1 GC_HOOK_EVENT_NAME=SessionStart "${GC_BIN:-gc}" prime --hook --hook-format codex`
	codexHandoff   = codexPath + GCBinGuard + `"${GC_BIN:-gc}" handoff --auto --hook-format codex "context cycle"`
	codexNudges    = codexPath + GCBinGuard + `"${GC_BIN:-gc}" hook run --timeout 15s --timeout-exit-code 0 -- nudge drain --inject --hook-format codex`
	codexMail      = codexPath + GCBinGuard + `"${GC_BIN:-gc}" hook run --timeout 15s --timeout-exit-code 0 -- mail check --inject --hook-format codex`
	codexInstalled = codexPath + GCBinGuard + `GC_MANAGED_SESSION_HOOK=1 GC_HOOK_EVENT_NAME=SessionStart "${GC_BIN:-gc}" --city '/it'\''s a city' prime --hook --hook-format codex`
)

// A start stages gc's Codex hook file over the one in the work folder. A person
// may have put something of their own into a group with gc's matcher: only gc's
// own lines are replaced there.
func TestStagedCodexGroupKeepsWhatIsAPersons(t *testing.T) {
	line := func(command string, more ...string) string { return hookLine(t, command, more...) }
	const (
		mine     = "./notes.sh > log"
		variable = codexPath + `NOTES=1 "${GC_BIN:-gc}" prime --hook --hook-format codex`
		ownPath  = `export PATH="/opt/tools:$PATH:$HOME/go/bin:$HOME/.local/bin" && "${GC_BIN:-gc}" prime --hook --hook-format codex`
		mail     = `gc mail send boss -m "up"`
	)
	installed := `[{"matcher":"startup","hooks":[` + line(codexInstalled) + `]},` // the groups after it follow
	prime, prompt := hookGroup(line(codexPrime)), hookGroup(line(codexNudges), line(codexMail))
	twoGroups := func(first, second string) string {
		return strings.TrimSuffix(hookGroup(first), "]") + "," + strings.TrimPrefix(hookGroup(second), "[")
	}
	for _, tc := range []struct{ name, base, over, want string }{
		{"a command behind gc's", hookGroup(line(codexInstalled), line(mine)), prime, hookGroup(line(codexPrime), line(mine))},
		{"a command in front of gc's", hookGroup(line(mine), line(codexInstalled)), prime, hookGroup(line(codexPrime), line(mine))},
		{"a command between two of gc's", hookGroup(line(codexNudges), line(mine), line(codexMail)), prompt, hookGroup(line(codexNudges), line(codexMail), line(mine))},
		{"a command, and gc ships one line more", hookGroup(line(codexNudges), line(mine)), prompt, hookGroup(line(codexNudges), line(codexMail), line(mine))},
		{"a group without a line of gc's", hookGroup(line(mine)), prime, twoGroups(line(mine), line(codexPrime))},
		{"a group of their own behind gc's", twoGroups(line(codexInstalled), line(mine)), prime, twoGroups(line(codexPrime), line(mine))},
		{"a group of their own in front of gc's", twoGroups(line(mine), line(codexInstalled)), prime, twoGroups(line(mine), line(codexPrime))},
		{
			"a group of their own behind the one gc installed", installed + hookGroup(line(mine))[1:], prime,
			installed + twoGroups(line(codexPrime), line(mine))[1:],
		},
		{
			"a field on gc's call", hookGroup(line(codexInstalled, `,"timeout":30`)), prime,
			twoGroups(line(codexInstalled, `,"timeout":30`), line(codexPrime)),
		},
		{
			"a field on one of gc's two calls", hookGroup(line(codexNudges, `,"timeout":30`), line(codexMail)), prompt,
			hookGroup(line(codexNudges), line(codexMail), line(codexNudges, `,"timeout":30`)),
		},
		{"a variable in front of gc's call", hookGroup(line(variable)), prime, twoGroups(line(variable), line(codexPrime))},
		{"a path in front of gc's call", hookGroup(line(ownPath)), prime, twoGroups(line(ownPath), line(codexPrime))},
		{"a pipe behind gc's call", hookGroup(line(codexPrime + " | tee log")), prime, twoGroups(line(codexPrime+" | tee log"), line(codexPrime))},
		{"another call of gc", hookGroup(line(codexInstalled), line(mail)), prime, hookGroup(line(codexPrime), line(mail))},
		{"a call that gc ships for another event", hookGroup(line(codexInstalled), line(codexMail)), prime, hookGroup(line(codexPrime), line(codexMail))},
		{
			"a field of the group", `[{"matcher":"","note":"mine","hooks":[` + line(codexInstalled) + `]}]`, prime,
			`[{"matcher":"","note":"mine","hooks":[` + line(codexPrime) + `]}]`,
		},
		{"nothing, in gc's own group", hookGroup(line(codexInstalled)), prime, prime},
		{
			"a command, but a pack ships the group with a line of its own", hookGroup(line(codexInstalled), line(mine)),
			hookGroup(line(codexPrime), line("./pack.sh")), hookGroup(line(codexPrime), line("./pack.sh")),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			event := "SessionStart"
			if tc.over == prompt {
				event = "UserPromptSubmit"
			}
			if got, want := stageHookGroups(t, "codex", ".codex/hooks.json", event, tc.base, tc.over), canonicalText(t, tc.want); got != want {
				t.Errorf("the staged groups\n got:  %s\n want: %s", got, want)
			}
		})
	}
}

// Every Codex line gc has shipped gives way to the present one, so none of them
// is taken for a person's and stays for good.
func TestStagedCodexGroupReplacesEveryLineGCShipped(t *testing.T) {
	const (
		first   = `export PATH="$HOME/.local/bin:$HOME/go/bin:$PATH" && `
		second  = `export PATH="$HOME/go/bin:$HOME/.local/bin:$PATH" && `
		skew    = `case "$_gcbd_skew" in *"schema version mismatch"*|*"Unable to open database"*) printf '%s\n' "$_gcbd_skew" >&2; exit 1 ;; esac; `
		marked  = `GC_MANAGED_SESSION_HOOK=1 GC_HOOK_EVENT_NAME=SessionStart `
		bounded = `hook run --timeout 15s --timeout-exit-code 0 -- `
	)
	for _, tc := range []struct {
		event, now string
		shipped    []string
	}{
		{"SessionStart", codexPrime, []string{
			first + marked + `gc prime --hook --hook-format codex`,
			second + `gc prime --hook`,
			second + `gc prime --hook --hook-format codex`,
			second + marked + `gc prime --hook --hook-format codex`,
			second + `_gcbd_skew=$(bd doctor 2>&1); ` + skew + marked + `gc prime --hook --hook-format codex`,
			second + `if command -v timeout >/dev/null 2>&1; then _gcbd_skew=$(timeout 10 bd doctor 2>&1); elif command -v gtimeout >/dev/null 2>&1; then _gcbd_skew=$(gtimeout 10 bd doctor 2>&1); else _gcbd_skew=$(bd doctor 2>&1); fi; ` + skew + marked + `gc prime --hook --hook-format codex`,
			codexPath + marked + `"${GC_BIN:-gc}" prime --hook --hook-format codex`,
			codexInstalled, codexPrime,
		}},
		{"PreCompact", codexHandoff, []string{
			first + `gc handoff --auto --hook-format codex "context cycle"`,
			second + `gc handoff --auto "context cycle"`,
			second + `gc handoff --auto --hook-format codex "context cycle"`,
			codexPath + `"${GC_BIN:-gc}" --city /city handoff --auto --hook-format codex "context cycle"`,
			codexHandoff,
		}},
		{"UserPromptSubmit", codexNudges, []string{
			first + `gc ` + bounded + `nudge drain --inject --hook-format codex`,
			second + `gc nudge drain --inject`,
			second + `gc nudge drain --inject --hook-format codex`,
			second + `gc mail check --inject`,
			second + `gc mail check --inject --hook-format codex`,
			second + `gc ` + bounded + `mail check --inject --hook-format codex`,
			codexNudges, codexMail,
		}},
		{"Stop", second + `gc hook --inject --hook-format codex`, []string{second + `gc hook --inject`}},
	} {
		for _, old := range tc.shipped {
			got := stageHookGroups(t, "codex", ".codex/hooks.json", tc.event, hookGroup(hookLine(t, old), hookLine(t, "mine")), hookGroup(hookLine(t, tc.now)))
			if want := canonicalText(t, hookGroup(hookLine(t, tc.now), hookLine(t, "mine"))); got != want {
				t.Errorf("%s, the line %s\n got:  %s\n want: %s", tc.event, old, got, want)
			}
		}
	}
}

// A start stages the file of every pack, one after the other, and each start does
// so again. Without anything of a person's in it, the file is the one that whole
// groups replacing each other give, so gc's lines are where they were trusted.
func TestStagedCodexFilesOfSeveralPacks(t *testing.T) {
	object := func(matcher, command string) string {
		return `{"matcher":"` + matcher + `","hooks":[` + hookLine(t, command) + `]}`
	}
	const earlier = `export PATH="$HOME/go/bin:$HOME/.local/bin:$PATH" && GC_MANAGED_SESSION_HOOK=1 GC_HOOK_EVENT_NAME=SessionStart gc prime --hook --hook-format codex`
	core, own := object("", codexPrime), object("", "./pack.sh")
	installed, town := object("startup", codexInstalled), object("startup", earlier)
	for _, tc := range []struct {
		name, base   string
		packs, wants []string
	}{
		{"gc's lines in two groups, and a pack with an earlier form of them", installed + "," + installed, []string{core, town}, []string{installed, town, core}},
		{"a line of the pack's own", "", []string{core, own}, []string{own}},
		{"a line of the pack's own, in front of gc's file", "", []string{own, core}, []string{own, core}},
		{"a line of the pack's own, and a person's group", object("", "mine"), []string{core, own}, []string{object("", "mine"), own}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			work := t.TempDir()
			file := filepath.Join(work, ".codex", "hooks.json")
			write := func(file, groups string) {
				if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(file, []byte(`{"hooks":{"SessionStart":[`+groups+`]}}`), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			write(file, tc.base)
			var dirs []string
			for _, groups := range tc.packs {
				dirs = append(dirs, t.TempDir())
				write(filepath.Join(dirs[len(dirs)-1], ".codex", "hooks.json"), groups)
			}
			want := canonicalText(t, `{"hooks":{"SessionStart":[`+strings.Join(tc.wants, ",")+`]}}`)
			for start := 1; start <= 4; start++ {
				for _, dir := range dirs {
					if err := CopyDirForProviders(dir, work, []string{"codex"}, io.Discard); err != nil {
						t.Fatal(err)
					}
				}
				got, err := os.ReadFile(file)
				if err != nil {
					t.Fatal(err)
				}
				if string(got) != want {
					t.Fatalf("after start %d\n got:  %s\n want: %s", start, got, want)
				}
			}
		})
	}
}

// The other providers' files merge as they did: a group takes the place of the
// one with its matcher, whoever wrote what is in that.
func TestStagedGroupsOfOtherProvidersReplaceWholeGroups(t *testing.T) {
	for provider, rel := range map[string]string{"claude": ".claude/settings.json", "gemini": ".gemini/settings.json"} {
		over := hookGroup(hookLine(t, codexPrime))
		if got, want := stageHookGroups(t, provider, rel, "SessionStart", hookGroup(hookLine(t, codexInstalled), hookLine(t, "mine")), over), canonicalText(t, over); got != want {
			t.Errorf("%s: the staged groups\n got:  %s\n want: %s", rel, got, want)
		}
	}
}
