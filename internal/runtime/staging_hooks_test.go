package runtime

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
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

	// The same when a person has taken gc's out before the pack gave it up.
	f = newHookFolder(t, claudeRoad)
	f.stage([]string{"a"}, nil)
	f.write(f.file(), nil)
	f.stage([]string{"edit x"}, nil)
	f.add("a")
	f.stage([]string{"c"}, nil)
	f.want("after the pack came back under the matcher", "edit x", "a", "c")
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

// TestStagingLeavesAPersonsHookThatALayerHasToo holds that a hook which stood in the file
// before a layer brought the same one is not gc's: it stands for the layer's and stays
// when that one goes, by a higher layer or a later release.
func TestStagingLeavesAPersonsHookThatALayerHasToo(t *testing.T) {
	t.Parallel()
	type pass struct{ pack, agent, want []string }
	for _, road := range hookRoads {
		for _, tc := range []struct {
			name   string
			file   []string
			passes []pass
		}{
			{"before an older entry, and the agent has another", []string{"a", "old"}, []pass{
				{[]string{"a"}, []string{"c"}, []string{"a", "old", "c"}},
				{[]string{"a"}, []string{"c"}, []string{"a", "old", "c"}},
			}},
			{"before an older entry, and the pack gives it up", []string{"a", "old"}, []pass{
				{[]string{"a"}, nil, []string{"a", "old"}},
				{[]string{"c"}, nil, []string{"a", "old", "c"}},
				{[]string{"c"}, nil, []string{"a", "old", "c"}},
			}},
			{"the pack takes it up later and gives it up again", []string{"a", "old"}, []pass{
				{[]string{"x"}, nil, []string{"a", "old", "x"}},
				{[]string{"a"}, nil, []string{"a", "old"}},
				{[]string{"c"}, nil, []string{"a", "old", "c"}},
			}},
			{"alone, and the agent has another", []string{"a"}, []pass{
				{[]string{"a"}, []string{"c"}, []string{"a", "c"}},
			}},
			{"a call of gc that gc does not ship, before an older entry", []string{"gc own-tool", "old"}, []pass{
				{[]string{"gc own-tool"}, nil, []string{"gc own-tool", "old"}},
				{[]string{"c"}, nil, []string{"gc own-tool", "old", "c"}},
			}},
			{"one of the pack's two", []string{"a"}, []pass{
				{[]string{"a", "b"}, nil, []string{"a", "b"}},
				{[]string{"c"}, nil, []string{"a", "c"}},
			}},
		} {
			t.Run(road.name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				f := newHookFolder(t, road)
				f.write(f.file(), tc.file)
				for n, pass := range tc.passes {
					f.stage(pass.pack, pass.agent)
					f.want(fmt.Sprintf("after staging %d", n+1), pass.want...)
				}
			})
		}
	}

	t.Run("written beside gc's own", func(t *testing.T) {
		t.Parallel()
		f := newHookFolder(t, claudeRoad)
		f.stage([]string{"a"}, nil)
		f.add("a")
		f.stage([]string{"c"}, nil)
		f.want("after the pack gave it up", "c", "a")
		f.stage([]string{"c"}, nil)
		f.want("one staging later", "c", "a")
	})
}

// TestStagingLeavesTheOrderOfAnUnchangedPack holds that staging the same layers again moves
// no entry, neither theirs nor a person's.
func TestStagingLeavesTheOrderOfAnUnchangedPack(t *testing.T) {
	t.Parallel()
	for _, road := range hookRoads {
		for _, tc := range []struct {
			name              string
			pack, agent, want []string
		}{
			{"one layer", []string{"a1", "a2", "edit b", "a3"}, nil, []string{"a1", "a2", "edit b", "a3"}},
			{"the agent has more than the pack", []string{"a"}, []string{"b", "c", "edit d"}, []string{"b", "c", "edit d"}},
			{"the agent has less than the pack", []string{"a1", "edit x", "a2"}, []string{"b"}, []string{"b", "edit x"}},
		} {
			for _, person := range []string{"", "own"} {
				t.Run(fmt.Sprintf("%s/%s/a person's entry %t", road.name, tc.name, person != ""), func(t *testing.T) {
					t.Parallel()
					f := newHookFolder(t, road)
					f.stage(tc.pack, tc.agent)
					want := slices.Clone(tc.want)
					if person != "" {
						f.add(person)
						want = append(want, person)
					}
					for n := 2; n <= 4; n++ {
						f.stage(tc.pack, tc.agent)
						f.want(fmt.Sprintf("after staging %d", n), want...)
					}
				})
			}
		}
	}
}

// settingsFolder is a work folder whose hook file, pack and agent's overlay a test writes
// as text.
type settingsFolder struct {
	t                 *testing.T
	road              hookFileRoad
	work, pack, agent string
}

func newSettingsFolder(t *testing.T, provider, file string) *settingsFolder {
	t.Helper()
	road := hookFileRoad{provider, provider, "per-provider/" + provider + "/" + file, file}
	return &settingsFolder{t: t, road: road, work: t.TempDir(), pack: t.TempDir(), agent: t.TempDir()}
}

func (f *settingsFolder) file() string { return filepath.Join(f.work, f.road.inFolder) }

func (f *settingsFolder) write(path, settings string) {
	f.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		f.t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(path, []byte(settings), 0o644); err != nil {
		f.t.Fatalf("WriteFile: %v", err)
	}
}

// stage starts a session with this pack, and with this overlay of the agent unless it is "".
func (f *settingsFolder) stage(pack, agent string) {
	f.t.Helper()
	f.write(filepath.Join(f.pack, f.road.inLayer), pack)
	cfg := Config{
		WorkDir: f.work, ProviderName: f.road.provider, PackOverlayDirs: []string{f.pack},
		Env: map[string]string{"GC_CITY_PATH": stagingCity},
	}
	if agent != "" {
		f.write(filepath.Join(f.agent, f.road.inLayer), agent)
		cfg.OverlayDir = f.agent
	}
	if err := StageSessionWorkDir(cfg); err != nil {
		f.t.Fatalf("StageSessionWorkDir: %v", err)
	}
}

// want compares the event's entries in the folder's file with these, as JSON.
func (f *settingsFolder) want(when, event string, entries ...string) {
	f.t.Helper()
	data, err := os.ReadFile(f.file())
	if err != nil {
		f.t.Fatalf("ReadFile: %v", err)
	}
	var doc struct{ Hooks map[string][]any }
	if err := json.Unmarshal(data, &doc); err != nil {
		f.t.Fatalf("parsing %s: %v", f.file(), err)
	}
	var want []any
	if err := json.Unmarshal([]byte("["+strings.Join(entries, ",")+"]"), &want); err != nil {
		f.t.Fatalf("parsing the wanted entries: %v", err)
	}
	if got := doc.Hooks[event]; len(got) != len(want) || len(want) > 0 && !reflect.DeepEqual(got, want) {
		text, _ := json.MarshalIndent(got, "", " ")
		f.t.Errorf("%s: under %s stands\n%s\nwant\n%s", when, event, text, strings.Join(entries, "\n"))
	}
}

func hooksUnder(event string, entries ...string) string {
	return `{"hooks":{"` + event + `":[` + strings.Join(entries, ",") + `]}}`
}

func commandHook(command, more string) string {
	return `{"type":"command","command":` + strconv.Quote(command) + more + `}`
}

// everyTime wraps hooks under the matcher that leaves nothing out.
func everyTime(hooks ...string) string {
	return `{"matcher":"","hooks":[` + strings.Join(hooks, ",") + `]}`
}

// TestStagingKeepsAPersonsFields holds that an entry without a matcher is as safe as one
// with: a field that a person has given it stays, a pack's hook with the same command
// beside it. On a call of gc's own it stands for the pack's, and only the guard comes in.
func TestStagingKeepsAPersonsFields(t *testing.T) {
	t.Parallel()
	const (
		guard  = `{ [ -x "${GC_BIN:-}" ] || unset GC_BIN; } && `
		path   = `export PATH="$PATH:$HOME/go/bin:$HOME/.local/bin"`
		bdPath = path + `; if [ -n "${BD_BIN:-}" ]; then export PATH="${BD_BIN%/*}:$PATH"; fi; `
		call   = `"${GC_BIN:-gc}" handoff --auto "context cycle"`
	)
	bare := func(field, command, more string) string {
		return `{"` + field + `":` + strconv.Quote(command) + more + `}`
	}
	for _, tc := range []struct {
		name, provider, file string
		folder, pack         string
		want                 []string
	}{
		{
			"Cursor, a command", "cursor", ".cursor/hooks.json",
			bare("command", "x", `,"timeout":7`), bare("command", "x", ""),
			[]string{bare("command", "x", `,"timeout":7`), bare("command", "x", "")},
		},
		{
			"Codex, a wrapper", "codex", ".codex/hooks.json",
			`{"note":"mine","hooks":[` + commandHook("x", "") + `]}`, `{"hooks":[` + commandHook("x", "") + `]}`,
			[]string{`{"note":"mine","hooks":[` + commandHook("x", "") + `]}`, `{"hooks":[` + commandHook("x", "") + `]}`},
		},
		{
			"Gemini, the group of gc's line", "gemini", ".gemini/settings.json",
			`{"matcher":"","sequential":true,"hooks":[` + commandHook(call, "") + `]}`, everyTime(commandHook(guard+call, "")),
			[]string{`{"matcher":"","sequential":true,"hooks":[` + commandHook(call, "") + `]}`},
		},
		{
			"Gemini, a group of their own with gc's line in it", "gemini", ".gemini/settings.json",
			`{"matcher":"","sequential":true,"hooks":[` + commandHook("own", "") + `,` + commandHook(call, "") + `]}`, everyTime(commandHook(guard+call, "")),
			[]string{`{"matcher":"","sequential":true,"hooks":[` + commandHook("own", "") + `,` + commandHook(call, "") + `]}`},
		},
		{
			"Copilot, gc's line without its guard", "copilot", ".github/hooks/gascity.json",
			bare("bash", path+" && "+call, `,"type":"command","timeoutSec":99`), bare("bash", path+" && "+guard+call, `,"type":"command","timeoutSec":30`),
			[]string{bare("bash", path+" && "+guard+call, `,"type":"command","timeoutSec":99`)},
		},
		{
			"Cursor, gc's line without its guard", "cursor", ".cursor/hooks.json",
			bare("command", bdPath+call, `,"timeout":7`), bare("command", bdPath+guard+call, ""),
			[]string{bare("command", bdPath+guard+call, `,"timeout":7`)},
		},
		{
			"Cursor, gc's line with more after it", "cursor", ".cursor/hooks.json",
			bare("command", bdPath+call+" && own", ""), bare("command", bdPath+guard+call, ""),
			[]string{bare("command", bdPath+call+" && own", ""), bare("command", bdPath+guard+call, "")},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newSettingsFolder(t, tc.provider, tc.file)
			f.write(f.file(), hooksUnder("preCompact", tc.folder))
			for n := 1; n <= 3; n++ {
				f.stage(hooksUnder("preCompact", tc.pack), "")
				f.want(fmt.Sprintf("after staging %d", n), "preCompact", tc.want...)
			}
		})
	}
}

// TestStagingFollowsThePackToABareHook holds that a bare Claude hook takes the place its
// wrapped form gets: under the empty matcher, from the hooks gc staged there before.
func TestStagingFollowsThePackToABareHook(t *testing.T) {
	t.Parallel()
	hook := func(command string) string { return commandHook(command, "") }
	wrapped := func(command string) string { return everyTime(hook(command)) }
	for _, tc := range []struct {
		name        string
		first, next string
		agent       string
		want        []string
	}{
		{"one of the pack's two is left", hooksUnder("PreToolUse", wrapped("a"), wrapped("b")), hooksUnder("PreToolUse", hook("a")), "", []string{"a"}},
		{"another one in their place", hooksUnder("PreToolUse", wrapped("a"), wrapped("b")), hooksUnder("PreToolUse", hook("c")), "", []string{"c"}},
		{"two bare ones in their place", hooksUnder("PreToolUse", wrapped("a")), hooksUnder("PreToolUse", hook("b"), hook("c")), "", []string{"b", "c"}},
		{"the agent has it", hooksUnder("PreToolUse", wrapped("a"), wrapped("b")), hooksUnder("PreToolUse", wrapped("a"), wrapped("b")), hooksUnder("PreToolUse", hook("c")), []string{"c"}},
	} {
		for _, person := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/a person's hook before %t", tc.name, person), func(t *testing.T) {
				t.Parallel()
				f := newSettingsFolder(t, "claude", ".claude/settings.json")
				var want []string
				if person {
					f.write(f.file(), hooksUnder("PreToolUse", hook("own")))
					want = append(want, wrapped("own"))
				}
				for _, command := range tc.want {
					want = append(want, wrapped(command))
				}
				f.stage(tc.first, tc.agent)
				for n := 1; n <= 3; n++ {
					f.stage(tc.next, tc.agent)
					f.want(fmt.Sprintf("after %d stagings of the change", n), "PreToolUse", want...)
				}
			})
		}
	}
}

// TestStagingTakesOneCallInTwoSpellingsForOne holds that a person's own spelling of a
// call that a layer makes stands for it: other quotes, other blanks, the session's city
// named in another way. What a shell might read as something else is no spelling of it.
func TestStagingTakesOneCallInTwoSpellingsForOne(t *testing.T) {
	t.Parallel()
	const (
		today = `export PATH="$PATH:$HOME/go/bin:$HOME/.local/bin" && { [ -x "${GC_BIN:-}" ] || unset GC_BIN; } && "${GC_BIN:-gc}" handoff --auto --hook-format codex "context cycle"`
		city  = "/a-city"
	)
	for _, tc := range []struct {
		name, person string
		stands       bool // for the pack's
	}{
		{"single quotes", `gc handoff --auto --hook-format codex 'context cycle'`, true},
		{"other blanks", `gc  handoff --auto   --hook-format codex "context cycle"`, true},
		{"quotes around every word", `gc 'handoff' "--auto" --hook-format 'codex' context" "cycle`, true},
		{"this city without quotes", `gc --city ` + city + ` handoff --auto --hook-format codex "context cycle"`, true},
		{"this city in double quotes", `gc --city "` + city + `" handoff --auto --hook-format codex "context cycle"`, true},
		{"this city after an equals sign", `gc --city=` + city + ` handoff --auto --hook-format codex "context cycle"`, true},
		{"this city behind the verb", `gc handoff --auto --city ` + city + ` --hook-format codex "context cycle"`, true},
		{"another city behind the verb", `gc handoff --auto --city /elsewhere --hook-format codex "context cycle"`, false},
		{"another city after an equals sign", `gc --city=/elsewhere handoff --auto --hook-format codex "context cycle"`, false},
		{"a variable", `gc handoff --auto --hook-format codex "context $CYCLE"`, false},
		{"a pattern", `gc handoff --auto --hook-format code? "context cycle"`, false},
		{"another output", `gc handoff --auto --hook-format codex "context cycle" 2>/dev/null`, false},
		{"in the background", `gc handoff --auto --hook-format codex "context cycle" &`, false},
		{"in the time limit of the prompt hooks", `gc hook run --timeout 15s --timeout-exit-code 0 -- handoff --auto --hook-format codex "context cycle"`, false},
		{"for another event", `GC_MANAGED_SESSION_HOOK=1 GC_HOOK_EVENT_NAME=SessionStart gc handoff --auto --hook-format codex "context cycle"`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newSettingsFolder(t, "codex", ".codex/hooks.json")
			person := everyTime(commandHook(tc.person, ""))
			want := []string{person}
			if !tc.stands {
				want = append(want, everyTime(commandHook(today, "")))
			}
			f.write(f.file(), hooksUnder("PreCompact", person))
			f.write(filepath.Join(f.pack, f.road.inLayer), hooksUnder("PreCompact", everyTime(commandHook(today, ""))))
			for n := 1; n <= 3; n++ {
				if err := StageSessionWorkDir(Config{
					WorkDir: f.work, ProviderName: "codex", PackOverlayDirs: []string{f.pack}, Env: map[string]string{"GC_CITY_PATH": city},
				}); err != nil {
					t.Fatalf("StageSessionWorkDir: %v", err)
				}
				f.want(fmt.Sprintf("after staging %d", n), "PreCompact", want...)
			}
		})
	}
}

// TestStagingKeepsGCsPrimeBesideAPersons holds that no line of a person's stands for the
// prime of a start, whatever they have changed in it, and that theirs stays.
func TestStagingKeepsGCsPrimeBesideAPersons(t *testing.T) {
	t.Parallel()
	for _, provider := range []struct{ name, file, format string }{
		{"claude", ".claude/settings.json", "codex"},
		{"codex", ".codex/hooks.json", "codex"},
		{"gemini", ".gemini/settings.json", "gemini"},
	} {
		today := everyTime(commandHook(`{ [ -x "${GC_BIN:-}" ] || unset GC_BIN; } && "${GC_BIN:-gc}" prime --hook --hook-format `+provider.format, ""))
		for _, person := range []struct{ name, hook string }{
			{"a time limit", commandHook(`{ [ -x "${GC_BIN:-}" ] || unset GC_BIN; } && "${GC_BIN:-gc}" prime --hook --hook-format `+provider.format, `,"timeout":30`)},
			{"other quotes", commandHook(`gc prime --hook --hook-format '`+provider.format+`'`, "")},
			{"a marker for another event", commandHook(`GC_MANAGED_SESSION_HOOK=1 GC_HOOK_EVENT_NAME=PreCompact gc prime --hook --hook-format `+provider.format, "")},
		} {
			t.Run(provider.name+"/"+person.name, func(t *testing.T) {
				t.Parallel()
				f := newSettingsFolder(t, provider.name, provider.file)
				f.stage(hooksUnder("SessionStart", today), "")
				f.write(f.file(), hooksUnder("SessionStart", everyTime(person.hook)))
				for n := 2; n <= 4; n++ {
					f.stage(hooksUnder("SessionStart", today), "")
					f.want(fmt.Sprintf("after staging %d", n), "SessionStart", everyTime(person.hook), today)
				}
				other := everyTime(commandHook("c", ""))
				f.stage(hooksUnder("SessionStart", other), "")
				f.want("after the pack gave its prime up", "SessionStart", everyTime(person.hook), other)
			})
		}
	}
}

// TestStagingKeepsTheOrderOfLayersWithoutARecord holds that a higher layer takes over from
// a lower one of the same start although the record cannot be written.
func TestStagingKeepsTheOrderOfLayersWithoutARecord(t *testing.T) {
	t.Parallel()
	for _, road := range hookRoads {
		t.Run(road.name, func(t *testing.T) {
			t.Parallel()
			f := newHookFolder(t, road)
			f.write(f.file(), []string{"old"})
			if err := os.WriteFile(filepath.Join(filepath.Dir(f.file()), ".gc-staged"), nil, 0o644); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}
			for n := 1; n <= 3; n++ {
				f.stage([]string{"a", "b"}, []string{"c"})
				f.want(fmt.Sprintf("after staging %d", n), "old", "c")
			}
			if !strings.Contains(f.warnings.String(), f.file()) {
				t.Errorf("warnings = %q, want the file named", f.warnings.String())
			}
		})
	}
}

// TestStagingBringsUnguardedLinesCurrent holds that the files gc wrote before it guarded
// GC_BIN get each of today's lines once, in a folder without a record, and that the lines
// are known as gc's from then on.
func TestStagingBringsUnguardedLinesCurrent(t *testing.T) {
	t.Parallel()
	const guard = `{ [ -x "${GC_BIN:-}" ] || unset GC_BIN; } && `
	const bdPath = `export PATH="$PATH:$HOME/go/bin:$HOME/.local/bin"; if [ -n "${BD_BIN:-}" ]; then export PATH="${BD_BIN%/*}:$PATH"; fi; `
	for _, tc := range []struct {
		name, provider, file, event string
		before, today               string
		next, then                  string // a later layer without the line and what it leaves, if there is such a rule
	}{
		{
			"Gemini", "gemini", ".gemini/settings.json", "SessionStart",
			everyTime(commandHook(`"${GC_BIN:-gc}" prime --hook --hook-format gemini`, "")),
			everyTime(commandHook(guard+`"${GC_BIN-gc}" prime --hook --hook-format gemini`, "")),
			everyTime(commandHook("c", "")), everyTime(commandHook("c", "")),
		},
		{
			"Gemini, marked as a managed start", "gemini", ".gemini/settings.json", "SessionStart",
			everyTime(commandHook(`GC_MANAGED_SESSION_HOOK=1 GC_HOOK_EVENT_NAME=SessionStart gc prime --hook --hook-format gemini`, "")),
			everyTime(commandHook(guard+`"${GC_BIN-gc}" prime --hook --hook-format gemini`, "")),
			everyTime(commandHook("c", "")), everyTime(commandHook("c", "")),
		},
		{
			"Codex, a start line that an install has bound to the city", "codex", ".codex/hooks.json", "SessionStart",
			everyTime(commandHook(`export PATH="$PATH:$HOME/go/bin:$HOME/.local/bin" && GC_MANAGED_SESSION_HOOK=1 GC_HOOK_EVENT_NAME=SessionStart "${GC_BIN:-gc}" --city '`+stagingCity+`' prime --hook --hook-format codex`, "")),
			everyTime(commandHook(`export PATH="$PATH:$HOME/go/bin:$HOME/.local/bin" && `+guard+`GC_MANAGED_SESSION_HOOK=1 GC_HOOK_EVENT_NAME=SessionStart "${GC_BIN:-gc}" prime --hook --hook-format codex`, "")),
			everyTime(commandHook("c", "")), everyTime(commandHook("c", "")),
		},
		{
			"Cursor", "cursor", ".cursor/hooks.json", "sessionStart",
			`{"command":` + strconv.Quote(bdPath+`"${GC_BIN:-gc}" prime --hook`) + `}`,
			`{"command":` + strconv.Quote(bdPath+guard+`"${GC_BIN:-gc}" prime --hook`) + `}`, "", "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newSettingsFolder(t, tc.provider, tc.file)
			f.write(f.file(), hooksUnder(tc.event, tc.before))
			for n := 1; n <= 2; n++ {
				f.stage(hooksUnder(tc.event, tc.today), "")
				f.want(fmt.Sprintf("after staging %d", n), tc.event, tc.today)
			}
			if tc.next != "" {
				f.stage(hooksUnder(tc.event, tc.next), "")
				f.want("after the layer changed", tc.event, tc.then)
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
