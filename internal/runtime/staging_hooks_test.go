package runtime

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// hookFileRoad is one road a hook file takes from a layer into the work folder.
type hookFileRoad struct {
	name     string
	provider string
	inLayer  string
	inFolder string
}

var (
	claudeRoad = hookFileRoad{"Claude, universal", "claude", ".claude/settings.json", ".claude/settings.json"}
	hookRoads  = []hookFileRoad{
		claudeRoad,
		{"Claude, per provider", "claude", "per-provider/claude/.claude/settings.json", ".claude/settings.json"},
		{"Codex", "codex", "per-provider/codex/.codex/hooks.json", ".codex/hooks.json"},
		{"Gemini", "gemini", "per-provider/gemini/.gemini/settings.json", ".gemini/settings.json"},
	}
)

// hookFolder is a work folder with a pack and an agent's own overlay over it, all of
// whose hooks stand under PreToolUse.
type hookFolder struct {
	t                 *testing.T
	road              hookFileRoad
	work, pack, agent string
	warnings          bytes.Buffer
}

func newHookFolder(t *testing.T, road hookFileRoad) *hookFolder {
	t.Helper()
	return &hookFolder{t: t, road: road, work: t.TempDir(), pack: t.TempDir(), agent: t.TempDir()}
}

func (f *hookFolder) file() string { return filepath.Join(f.work, f.road.inFolder) }

// stagingCity is the city of the sessions that start in a hookFolder.
const stagingCity = "/a city/of ours"

// hookMatcher is Bash, or Edit for a command that begins with "edit".
func hookMatcher(command string) string {
	if strings.HasPrefix(command, "edit") {
		return "Edit"
	}
	return "Bash"
}

// hookEntry is a wrapped command under its matcher. A command that begins with "own" is
// a person's and has a timeout, so that a test sees whether its fields stay.
func hookEntry(command string) map[string]any {
	hook := map[string]any{"type": "command", "command": command}
	if strings.HasPrefix(command, "own") {
		hook["timeout"] = 7
	}
	return map[string]any{"matcher": hookMatcher(command), "hooks": []any{hook}}
}

func (f *hookFolder) write(path string, commands []string) {
	f.t.Helper()
	entries := []any{}
	for _, command := range commands {
		entries = append(entries, hookEntry(command))
	}
	data, err := json.Marshal(map[string]any{"hooks": map[string]any{"PreToolUse": entries}})
	if err != nil {
		f.t.Fatalf("marshaling hooks: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		f.t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		f.t.Fatalf("WriteFile: %v", err)
	}
}

// stage starts a session in the folder: the pack's hooks go in, then the agent's own
// when there are any.
func (f *hookFolder) stage(pack, agent []string) {
	f.t.Helper()
	f.write(filepath.Join(f.pack, f.road.inLayer), pack)
	cfg := Config{
		WorkDir: f.work, ProviderName: f.road.provider, PackOverlayDirs: []string{f.pack},
		Env: map[string]string{"GC_CITY_PATH": stagingCity},
	}
	if agent != nil {
		f.write(filepath.Join(f.agent, f.road.inLayer), agent)
		cfg.OverlayDir = f.agent
	}
	if err := StageSessionWorkDirWithWarnings(cfg, &f.warnings); err != nil {
		f.t.Fatalf("StageSessionWorkDirWithWarnings: %v", err)
	}
}

// stands returns the commands of the folder's file in their order.
func (f *hookFolder) stands() []string {
	f.t.Helper()
	data, err := os.ReadFile(f.file())
	if err != nil {
		f.t.Fatalf("ReadFile: %v", err)
	}
	var doc struct {
		Hooks map[string][]struct {
			Matcher string
			Hooks   []struct {
				Command string
				Timeout int
			}
		}
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		f.t.Fatalf("parsing %s: %v", f.file(), err)
	}
	var found []string
	for _, entry := range doc.Hooks["PreToolUse"] {
		for _, hook := range entry.Hooks {
			text := hook.Command
			if strings.HasPrefix(text, "own") && hook.Timeout != 7 || entry.Matcher != hookMatcher(text) {
				text += fmt.Sprintf(" (matcher %q, timeout %d)", entry.Matcher, hook.Timeout)
			}
			found = append(found, text)
		}
	}
	return found
}

func (f *hookFolder) want(when string, want ...string) {
	f.t.Helper()
	if got := f.stands(); !slices.Equal(got, want) {
		f.t.Errorf("%s the folder has %q, want %q", when, got, want)
	}
}

// TestStagingKeepsAPersonsHooks holds that a hook gc did not stage itself stays in the
// work folder's file, whatever a pack or an agent's overlay has under its matcher. gc
// knows nothing of the file before the first staging.
func TestStagingKeepsAPersonsHooks(t *testing.T) {
	t.Parallel()
	for _, road := range hookRoads {
		for _, tc := range []struct {
			name        string
			file        []string
			pack, agent []string
			want        []string
		}{
			{name: "before an older entry, the pack has two", file: []string{"own", "old"}, pack: []string{"a", "b"}, want: []string{"own", "old", "a", "b"}},
			{name: "before the pack's two", file: []string{"own", "a", "b"}, pack: []string{"a", "b"}, want: []string{"own", "a", "b"}},
			{name: "last, the pack has two", file: []string{"old", "own"}, pack: []string{"a", "b"}, want: []string{"old", "own", "a", "b"}},
			{name: "alone, the pack has two", file: []string{"own"}, pack: []string{"a", "b"}, want: []string{"own", "a", "b"}},
			{name: "alone, the pack has one", file: []string{"own"}, pack: []string{"a"}, want: []string{"own", "a"}},
			{name: "before an older entry, the pack has one", file: []string{"own", "old"}, pack: []string{"a"}, want: []string{"own", "old", "a"}},
			{name: "alone, the pack has two and the agent one", file: []string{"own"}, pack: []string{"a", "b"}, agent: []string{"c"}, want: []string{"own", "c"}},
			{name: "alone, the pack has one and the agent two", file: []string{"own"}, pack: []string{"a"}, agent: []string{"b", "c"}, want: []string{"own", "b", "c"}},
		} {
			t.Run(road.name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				f := newHookFolder(t, road)
				f.write(f.file(), tc.file)
				for n := 1; n <= 3; n++ {
					f.stage(tc.pack, tc.agent)
					f.want(fmt.Sprintf("after %d stagings", n), tc.want...)
				}
				if f.warnings.Len() > 0 {
					t.Errorf("warnings = %q, want none", f.warnings.String())
				}
			})
		}
	}
}

// TestStagingFollowsThePack holds that what gc staged goes when a layer has something
// else under the matcher, however many entries come and went, and that a hook that stood
// there before is not taken for gc's: not a person's, and not one of the pack's either
// that a gc without a record has left, for nothing tells the two apart.
func TestStagingFollowsThePack(t *testing.T) {
	t.Parallel()
	type pass struct{ pack, agent []string }
	for _, road := range hookRoads {
		for _, tc := range []struct {
			name   string
			passes []pass
			want   []string
		}{
			{"two become another one", []pass{{pack: []string{"a", "b"}}, {pack: []string{"c"}}}, []string{"c"}},
			{"two become one of them", []pass{{pack: []string{"a", "b"}}, {pack: []string{"a"}}}, []string{"a"}},
			{"two become the other of them", []pass{{pack: []string{"a", "b"}}, {pack: []string{"b"}}}, []string{"b"}},
			{"one becomes two", []pass{{pack: []string{"a"}}, {pack: []string{"a", "b"}}}, []string{"a", "b"}},
			{"one becomes two others", []pass{{pack: []string{"c"}}, {pack: []string{"a", "b"}}}, []string{"a", "b"}},
			{"three become two", []pass{{pack: []string{"a", "b", "c"}}, {pack: []string{"d", "b"}}}, []string{"d", "b"}},
			{"the agent has one in place of the pack's two", []pass{{[]string{"a", "b"}, []string{"c"}}}, []string{"c"}},
			{"the agent has two in place of the pack's one", []pass{{[]string{"a"}, []string{"b", "c"}}}, []string{"b", "c"}},
			{"the agent's becomes another one", []pass{{[]string{"a", "b"}, []string{"c"}}, {[]string{"a", "b"}, []string{"d"}}}, []string{"d"}},
			{"the agent's goes and the pack's comes back", []pass{{[]string{"a", "b"}, []string{"c"}}, {pack: []string{"a", "b"}}}, []string{"a", "b"}},
		} {
			earlier := tc.passes[0].pack
			if tc.passes[0].agent != nil {
				earlier = tc.passes[0].agent
			}
			for _, before := range []struct {
				name string
				file []string
			}{
				{"no file before", nil},
				{"a person's hook before", []string{"own"}},
				{"a hook of unknown hand before", []string{"old"}},
				{"what an earlier gc left before", append([]string{"own"}, earlier...)}, // of unknown hand too
			} {
				t.Run(road.name+"/"+tc.name+"/"+before.name, func(t *testing.T) {
					t.Parallel()
					f := newHookFolder(t, road)
					if before.file != nil {
						f.write(f.file(), before.file)
					}
					for _, pass := range tc.passes {
						f.stage(pass.pack, pass.agent)
					}
					want := slices.Clone(before.file)
					for _, command := range tc.want {
						if !slices.Contains(before.file, command) {
							want = append(want, command)
						}
					}
					f.want("after the last change", want...)
					last := tc.passes[len(tc.passes)-1]
					f.stage(last.pack, last.agent)
					f.stage(last.pack, last.agent)
					f.want("two stagings later", want...)
				})
			}
		}
	}
}

// TestStagingKnowsTheHooksOfEveryLayer holds that a layer with another matcher leaves
// the ones before it known as gc's.
func TestStagingKnowsTheHooksOfEveryLayer(t *testing.T) {
	t.Parallel()
	f := newHookFolder(t, claudeRoad)
	f.write(f.file(), []string{"own"})
	f.stage([]string{"a"}, []string{"edit x"})
	f.want("after the first staging", "own", "a", "edit x")
	f.stage([]string{"c"}, []string{"edit y"})
	f.want("after both layers changed", "own", "c", "edit y")
}

// TestStagingClaimsNoHookThatStoodThere holds that a hook the folder's file had before a
// layer brought the same one is not gc's. It stands for the layer's, and stays when an
// agent's overlay or a later release of the pack has something else under the matcher.
func TestStagingClaimsNoHookThatStoodThere(t *testing.T) {
	t.Parallel()
	const (
		typed   = `gc own-tool --limit 3`
		call    = `handoff --auto --hook-format codex "context cycle"`
		earlier = `export PATH="$HOME/go/bin:$HOME/.local/bin:$PATH" && gc ` + call
		today   = `export PATH="$PATH:$HOME/go/bin:$HOME/.local/bin" && "${GC_BIN:-gc}" ` + call
	)
	type start struct{ pack, agent, want []string }
	for _, road := range hookRoads {
		for _, tc := range []struct {
			name   string
			file   []string
			starts []start
		}{
			{"before an older one, and the agent has another", []string{"a", "old"}, []start{
				{[]string{"a"}, []string{"c"}, []string{"a", "old", "c"}},
				{[]string{"a"}, []string{"c"}, []string{"a", "old", "c"}},
			}},
			{"before an older one, and the pack changes to another", []string{"a", "old"}, []start{
				{[]string{"a"}, nil, []string{"a", "old"}},
				{[]string{"c"}, nil, []string{"a", "old", "c"}},
				{[]string{"c"}, nil, []string{"a", "old", "c"}},
			}},
			{"a later release brings the same and the next gives it up", []string{"a", "old"}, []start{
				{[]string{"x"}, nil, []string{"a", "old", "x"}},
				{[]string{"x", "a"}, nil, []string{"a", "old", "x"}},
				{[]string{"c"}, nil, []string{"a", "old", "c"}},
			}},
			{"alone, and one of the pack's two", []string{"a"}, []start{
				{[]string{"a", "b"}, []string{"c"}, []string{"a", "c"}},
				{[]string{"a", "b"}, nil, []string{"a", "b"}},
			}},
			{"a call of gc that a person has typed", []string{typed, "old"}, []start{
				{[]string{typed}, []string{"c"}, []string{typed, "old", "c"}},
				{[]string{"c"}, nil, []string{typed, "old", "c"}},
			}},
			{"but a line that gc itself wrote in an earlier release", []string{earlier, "old"}, []start{
				{[]string{today}, nil, []string{today, "old"}},
				{[]string{"c"}, nil, []string{"c", "old"}},
			}},
		} {
			t.Run(road.name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				f := newHookFolder(t, road)
				f.write(f.file(), tc.file)
				for n, start := range tc.starts {
					f.stage(start.pack, start.agent)
					f.want(fmt.Sprintf("after start %d", n+1), start.want...)
				}
			})
		}

		t.Run(road.name+"/written beside the pack's", func(t *testing.T) {
			t.Parallel()
			f := newHookFolder(t, road)
			f.stage([]string{"a"}, nil)
			f.add("a")
			for n := 1; n <= 2; n++ {
				f.stage([]string{"c"}, nil)
				f.want(fmt.Sprintf("after %d starts with another pack", n), "c", "a")
			}
		})
	}
}

// TestStagingLeavesAPersonsEntryWhole holds the same for the entry around a hook and for
// one without a matcher: the hooks beside it, their order and a person's fields stay.
func TestStagingLeavesAPersonsEntryWhole(t *testing.T) {
	t.Parallel()
	const (
		a       = `{"type":"command","command":"a"}`
		b       = `{"type":"command","command":"b"}`
		c       = `{"type":"command","command":"c"}`
		limited = `{"type":"command","command":"a","timeout":7}`
		call    = `"export PATH=\"$PATH:$HOME/go/bin:$HOME/.local/bin\" && \"${GC_BIN:-gc}\" handoff --auto"`
		both    = `{"hooks":[{"type":"command","command":` + call + `},` + a + `]}`
	)
	bash := func(hooks string) string { return `{"matcher":"Bash","hooks":[` + hooks + `]}` }
	for _, tc := range []struct {
		name, provider, file string
		person               string
		pack, agent          string
		want                 string
	}{
		{"a hook of the pack in it", "claude", ".claude/settings.json", bash(a + "," + b), bash(a), bash(c), bash(a+","+b) + "," + bash(c)},
		{"bare, with a field", "codex", ".codex/hooks.json", limited, a, "", limited + "," + a},
		{"bare, the same", "codex", ".codex/hooks.json", a, a, "", a},
		{"bare, with a field and bash", "copilot", ".github/hooks/gascity.json", `{"bash":"a","timeoutSec":7}`, `{"bash":"a"}`, "", `{"bash":"a","timeoutSec":7},{"bash":"a"}`},
		{"bare, gc's call with a field", "cursor", ".cursor/hooks.json", `{"command":` + call + `,"timeout":7}`, `{"command":` + call + `}`, "", `{"command":` + call + `,"timeout":7}`},
		{"bare, gc's call with a field and bash", "copilot", ".github/hooks/gascity.json", `{"bash":` + call + `,"timeoutSec":7}`, `{"bash":` + call + `,"timeoutSec":30}`, "", `{"bash":` + call + `,"timeoutSec":7}`},
		{"no matcher, with a field", "claude", ".claude/settings.json", `{"note":"own","hooks":[` + a + `]}`, `{"hooks":[` + a + `]}`, "", `{"note":"own","hooks":[` + a + `]},{"hooks":[` + a + `]}`},
		{"no matcher, the same with gc's call in it", "claude", ".claude/settings.json", both, both, "", both},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			work, pack, agent := t.TempDir(), t.TempDir(), t.TempDir()
			write := func(path, entries string) {
				t.Helper()
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatalf("MkdirAll: %v", err)
				}
				if err := os.WriteFile(path, []byte(`{"hooks":{"PreToolUse":[`+entries+`]}}`), 0o644); err != nil {
					t.Fatalf("WriteFile: %v", err)
				}
			}
			layerFile := filepath.Join("per-provider", tc.provider, tc.file)
			write(filepath.Join(work, tc.file), tc.person)
			write(filepath.Join(pack, layerFile), tc.pack)
			cfg := Config{WorkDir: work, ProviderName: tc.provider, PackOverlayDirs: []string{pack}}
			if tc.agent != "" {
				write(filepath.Join(agent, layerFile), tc.agent)
				cfg.OverlayDir = agent
			}
			want := entriesOfPreToolUse(t, []byte(`{"hooks":{"PreToolUse":[`+tc.want+`]}}`))
			for n := 1; n <= 3; n++ {
				if err := StageSessionWorkDir(cfg); err != nil {
					t.Fatalf("StageSessionWorkDir: %v", err)
				}
				data, err := os.ReadFile(filepath.Join(work, tc.file))
				if err != nil {
					t.Fatalf("ReadFile: %v", err)
				}
				if !reflect.DeepEqual(entriesOfPreToolUse(t, data), want) {
					t.Errorf("after start %d the folder has\n%s\nwant the entries %s", n, data, tc.want)
				}
			}
		})
	}
}

func entriesOfPreToolUse(t *testing.T, settings []byte) []any {
	t.Helper()
	var doc struct{ Hooks map[string][]any }
	if err := json.Unmarshal(settings, &doc); err != nil {
		t.Fatalf("parsing hooks: %v", err)
	}
	return doc.Hooks["PreToolUse"]
}

// TestStagingTellsHooksApartByTheirPlace holds that a command of a person's under another
// event or matcher is not the pack's, though the pack has the same command elsewhere.
func TestStagingTellsHooksApartByTheirPlace(t *testing.T) {
	t.Parallel()
	entry := func(matcher, command string) string {
		return `{"matcher":"` + matcher + `","hooks":[{"type":"command","command":"` + command + `"}]}`
	}
	f := newHookFolder(t, claudeRoad)
	write := func(dir, settings string) {
		t.Helper()
		path := filepath.Join(dir, ".claude", "settings.json")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		if err := os.WriteFile(path, []byte(settings), 0o644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
	}
	write(f.work, `{"hooks":{"PreToolUse":[`+entry("Edit", "a")+`],"PostToolUse":[`+entry("Bash", "a")+`]}}`)
	for _, pack := range []string{
		`{"hooks":{"PreToolUse":[` + entry("Bash", "a") + `]}}`,
		`{"hooks":{"PreToolUse":[` + entry("Bash", "a") + `,` + entry("Edit", "b") + `],"PostToolUse":[` + entry("Bash", "c") + `]}}`,
	} {
		write(f.pack, pack)
		if err := StageSessionWorkDir(Config{WorkDir: f.work, ProviderName: "claude", PackOverlayDirs: []string{f.pack}}); err != nil {
			t.Fatalf("StageSessionWorkDir: %v", err)
		}
	}
	data, err := os.ReadFile(f.file())
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if got := strings.Count(string(data), `"command": "a"`); got != 3 {
		t.Errorf("the command stands %d times, want the pack's and both of the person's:\n%s", got, data)
	}
}

// add puts a person's hook at the end of the folder's file, as an editor would.
func (f *hookFolder) add(command string) {
	f.t.Helper()
	data, err := os.ReadFile(f.file())
	if err != nil {
		f.t.Fatalf("ReadFile: %v", err)
	}
	var doc map[string]map[string][]any
	if err := json.Unmarshal(data, &doc); err != nil {
		f.t.Fatalf("parsing %s: %v", f.file(), err)
	}
	doc["hooks"]["PreToolUse"] = append(doc["hooks"]["PreToolUse"], hookEntry(command))
	if data, err = json.Marshal(doc); err != nil {
		f.t.Fatalf("marshaling hooks: %v", err)
	}
	if err := os.WriteFile(f.file(), data, 0o644); err != nil {
		f.t.Fatalf("WriteFile: %v", err)
	}
}

// TestStagingKeepsWhatAPersonAddsAgain holds that a hook the pack has given up is a
// person's once they write it into the file themselves.
func TestStagingKeepsWhatAPersonAddsAgain(t *testing.T) {
	t.Parallel()
	f := newHookFolder(t, claudeRoad)
	f.stage([]string{"a"}, nil)
	f.stage([]string{"c"}, nil)
	f.add("a")
	for n := 1; n <= 3; n++ {
		f.stage([]string{"c"}, nil)
		f.want(fmt.Sprintf("after %d stagings", n), "c", "a")
	}
}

// TestStagingBringsAnEarlierGCsLineCurrent holds that a folder gc staged before it kept
// a record gets no second text of gc's own call, and that this takes nothing of a
// person's: a call with a field of its own, for another city or with more after it.
func TestStagingBringsAnEarlierGCsLineCurrent(t *testing.T) {
	t.Parallel()
	const (
		before = `export PATH="$HOME/go/bin:$HOME/.local/bin:$PATH" && gc `
		today  = `export PATH="$PATH:$HOME/go/bin:$HOME/.local/bin" && "${GC_BIN:-gc}" `
		call   = `handoff --auto --hook-format codex "context cycle"`
		nudge  = `nudge drain --inject --hook-format codex`
		limit  = `hook run --timeout 15s --timeout-exit-code 0 -- `
	)
	for _, tc := range []struct {
		name             string
		file, pack, want []string
	}{
		{"an earlier text", []string{"own", before + call}, []string{today + call}, []string{"own", today + call}},
		{"an earlier text without the time limit", []string{before + nudge, "own"}, []string{today + limit + nudge}, []string{today + limit + nudge, "own"}},
		{"an earlier text that an install bound to this city", []string{"own", before + "--city '" + stagingCity + "' " + call}, []string{today + call}, []string{"own", today + call}},
		{"a prompt line that an install bound to this city", []string{today + "--city '" + stagingCity + "' " + limit + nudge}, []string{today + limit + nudge}, []string{today + limit + nudge}},
		{"for another city", []string{before + "--city '/elsewhere' " + call}, []string{today + call}, []string{before + "--city '/elsewhere' " + call, today + call}},
		{"with a command after it", []string{before + call + " && own"}, []string{today + call}, []string{before + call + " && own", today + call}},
		{"in a wrapper", []string{"wrapper gc " + call}, []string{today + call}, []string{"wrapper gc " + call, today + call}},
		{"a call the pack does not make", []string{before + "mail check"}, []string{today + call}, []string{before + "mail check", today + call}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newHookFolder(t, hookRoads[2])
			f.write(f.file(), tc.file)
			for n := 1; n <= 2; n++ {
				f.stage(tc.pack, nil)
				f.want(fmt.Sprintf("after %d stagings", n), tc.want...)
			}
		})
	}
}

// TestStagingKeepsWhatAPersonPutsIntoGCsEntry holds that gc's hooks are gc's one by one:
// a person's hook beside them in the same entry stays, and does not keep them there. A
// field that a person puts on a call of gc's own makes it theirs, and it stands for the
// pack's.
func TestStagingKeepsWhatAPersonPutsIntoGCsEntry(t *testing.T) {
	t.Parallel()
	const today = `"${GC_BIN:-gc}" handoff --auto`
	entry := func(hooks ...string) string {
		return `{"hooks":{"PreToolUse":[{"matcher":"Bash","hooks":[` + strings.Join(hooks, ",") + `]}]}}`
	}
	const own = `{"type":"command","command":"own","timeout":7}`
	for _, tc := range []struct {
		name       string
		pack       []string
		file       string
		want       []string
		next, then []string
	}{
		{
			"beside a hook of the pack",
			[]string{"a"},
			entry(`{"type":"command","command":"a"}`, own),
			[]string{"own", "a"},
			[]string{"c"},
			[]string{"own", "c"},
		},
		{
			"beside gc's own call",
			[]string{today},
			entry(own, `{"type":"command","command":"gc handoff --auto"}`),
			[]string{"own", today},
			[]string{"gc handoff --auto"},
			[]string{"own", "gc handoff --auto"},
		},
		{
			"a timeout on gc's own call",
			[]string{today, "a"},
			entry(`{"type":"command","command":"gc handoff --auto","timeout":7}`),
			[]string{"gc handoff --auto", "a"},
			[]string{today},
			[]string{"gc handoff --auto"},
		},
		{
			"another kind of hook with the words of gc's call",
			[]string{today},
			entry(`{"type":"prompt","command":"gc handoff --auto","timeout":7}`),
			[]string{"gc handoff --auto", today},
			[]string{"a"},
			[]string{"gc handoff --auto", "a"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newHookFolder(t, hookRoads[2])
			f.stage(tc.pack, nil)
			if err := os.WriteFile(f.file(), []byte(tc.file), 0o644); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}
			for n := 1; n <= 3; n++ {
				f.stage(tc.pack, nil)
				f.want(fmt.Sprintf("after %d stagings", n), tc.want...)
			}
			f.stage(tc.next, nil)
			f.want("after the pack changed", tc.then...)
			if data, err := os.ReadFile(f.file()); err != nil || !strings.Contains(string(data), `"timeout": 7`) {
				t.Errorf("the timeout is gone: %v\n%s", err, data)
			}
		})
	}
}

// TestStagingWithoutAUsableRecord holds that a record nobody can read or write refuses
// no start and takes nothing out.
func TestStagingWithoutAUsableRecord(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		spoil func(t *testing.T, dir string)
		warns bool
	}{
		{"broken", func(t *testing.T, dir string) {
			for _, name := range stagedRecordFiles(t, dir) {
				if err := os.WriteFile(name, []byte("no sum\n\x00\n"), 0o644); err != nil {
					t.Fatalf("WriteFile: %v", err)
				}
			}
		}, false},
		{"gone", func(t *testing.T, dir string) {
			if err := os.RemoveAll(dir); err != nil {
				t.Fatalf("RemoveAll: %v", err)
			}
		}, false},
		{"a file in the place of its folder", func(t *testing.T, dir string) {
			if err := os.RemoveAll(dir); err != nil {
				t.Fatalf("RemoveAll: %v", err)
			}
			if err := os.WriteFile(dir, nil, 0o644); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newHookFolder(t, claudeRoad)
			f.write(f.file(), []string{"own"})
			f.stage([]string{"a", "b"}, nil)
			tc.spoil(t, filepath.Join(filepath.Dir(f.file()), ".gc-staged"))
			f.stage([]string{"a", "b"}, nil)
			f.want("after the same staging", "own", "a", "b")
			f.stage([]string{"c"}, nil)
			if got := f.stands(); !slices.Contains(got, "own") || !slices.Contains(got, "c") {
				t.Errorf("after another staging the folder has %q, want own and c in it", got)
			}
			if warned := f.warnings.String(); tc.warns != strings.Contains(warned, f.file()) {
				t.Errorf("warnings = %q, want the file named: %t", warned, tc.warns)
			}
		})
	}

	t.Run("in a folder of copy_files", func(t *testing.T) {
		t.Parallel()
		src, work := t.TempDir(), t.TempDir()
		f := &hookFolder{t: t, road: claudeRoad, work: work}
		f.write(filepath.Join(src, claudeRoad.inLayer), []string{"a"})
		f.write(f.file(), []string{"own"})
		if err := os.WriteFile(filepath.Join(work, ".claude", ".gc-staged"), nil, 0o644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		if err := StageWorkDir(work, src, []CopyEntry{{Src: src}}); err != nil {
			t.Fatalf("StageWorkDir: %v", err)
		}
		f.want("after the copy", "own", "a")
	})
}

func stagedRecordFiles(t *testing.T, dir string) []string {
	t.Helper()
	names, err := filepath.Glob(filepath.Join(dir, "*.sums"))
	if err != nil || len(names) == 0 {
		t.Fatalf("records in %s = %q, %v, want one", dir, names, err)
	}
	return names
}

// TestStagingRecordStaysBesideTheFile holds what a record shows, and to whom: no command,
// nobody but its owner, no change in the folder's Git, and nothing to a folder that is
// staged from this one: that has a record of its own.
func TestStagingRecordStaysBesideTheFile(t *testing.T) {
	t.Parallel()
	f := newHookFolder(t, claudeRoad)
	f.write(f.file(), []string{"own secret"})
	f.stage([]string{"packed secret"}, nil)

	dir := filepath.Join(f.work, ".claude", ".gc-staged")
	for _, name := range stagedRecordFiles(t, dir) {
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatalf("ReadFile: %v", err)
		}
		if strings.Contains(string(data), "secret") {
			t.Errorf("%s holds a command:\n%s", name, data)
		}
		if info, err := os.Stat(name); err != nil || info.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v, %v, want mode 0600", name, info.Mode(), err)
		}
	}
	if data, err := os.ReadFile(filepath.Join(dir, ".gitignore")); err != nil || string(data) != "*\n" {
		t.Errorf(".gitignore = %q, %v, want every file ignored", data, err)
	}

	next := newHookFolder(t, claudeRoad)
	next.stage([]string{"a"}, nil)
	next.pack = f.work
	next.stage([]string{"b"}, nil)
	next.want("staged from a folder with a record", "b")
}
