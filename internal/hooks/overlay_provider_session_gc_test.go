package hooks

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/shellquote"
)

// A session's start puts the file of the running gc into GC_BIN. The provider
// files below must call that gc. Without GC_BIN they call the gc on the
// session's PATH, and a folder a file adds to PATH stands behind it, so that
// no other gc on the machine answers in its place.
//
// The text of each file is held on every machine. The run needs the file's
// interpreter.

// sessionGCProvider is one provider file and the gc calls it makes.
type sessionGCProvider struct {
	name string
	// file is the installed file, relative to the session's work directory.
	file string
	// interpreters run the file. A file with none is a list of shell commands.
	interpreters []string
	// added are the folders the file adds behind PATH; ~ is the home folder.
	added string
	// text is what a script must hold exactly once.
	text []string
	// commands are the shell commands of a JSON file, sorted.
	commands []string
	// calls are the arguments of each gc call a run makes, in order.
	calls []string
}

const (
	jsGCBin = `const GC_BIN = process.env.GC_BIN || "gc";`
	jsAdded = "const PATH_SUFFIX =\n" +
		"  `/opt/homebrew/bin:/usr/local/bin:${process.env.HOME}/go/bin:${process.env.HOME}/.local/bin`;"
	jsPath = `PATH: [process.env.PATH, PATH_SUFFIX].filter(Boolean).join(":"),`

	homebrewFirst = "/opt/homebrew/bin:/usr/local/bin:~/go/bin:~/.local/bin"

	kiroPath = `export PATH="${PATH:+$PATH:}$HOME/go/bin:$HOME/.local/bin" && `
)

var sessionGCProviders = []sessionGCProvider{
	{
		name:  "kiro",
		file:  ".kiro/agents/gascity.json",
		added: "~/go/bin:~/.local/bin",
		commands: []string{
			kiroPath + `"${GC_BIN:-gc}" hook run --timeout 15s --timeout-exit-code 0 -- mail check --inject`,
			kiroPath + `"${GC_BIN:-gc}" hook run --timeout 15s --timeout-exit-code 0 -- nudge drain --inject`,
			kiroPath + `"${GC_BIN:-gc}" prime --hook`,
		},
		calls: []string{
			"hook run --timeout 15s --timeout-exit-code 0 -- mail check --inject",
			"hook run --timeout 15s --timeout-exit-code 0 -- nudge drain --inject",
			"prime --hook",
		},
	},
	{
		name: "gemini",
		file: ".gemini/settings.json",
		commands: []string{
			`"${GC_BIN:-gc}" hook run --timeout 15s --timeout-exit-code 0 -- mail check --inject --hook-format gemini`,
			`"${GC_BIN:-gc}" hook run --timeout 15s --timeout-exit-code 0 -- nudge drain --inject --hook-format gemini`,
			`"${GC_BIN:-gc}" prime --hook --hook-format gemini`,
			`"${GC_BIN:-gc}" prime --hook --hook-format gemini`,
		},
		calls: []string{
			"hook run --timeout 15s --timeout-exit-code 0 -- mail check --inject --hook-format gemini",
			"hook run --timeout 15s --timeout-exit-code 0 -- nudge drain --inject --hook-format gemini",
			"prime --hook --hook-format gemini",
			"prime --hook --hook-format gemini",
		},
	},
	{
		name:         "omp",
		file:         ".omp/hooks/gc-hook.ts",
		interpreters: []string{"bun", "node"},
		added:        homebrewFirst,
		text:         []string{jsGCBin, "execFileSync(GC_BIN, args, {", jsAdded, jsPath},
		calls: []string{
			"prime --hook",
			"prime --hook",
			"nudge drain --inject",
			"mail check --inject",
		},
	},
	{
		name:         "pi",
		file:         ".pi/extensions/gc-hooks.js",
		interpreters: []string{"node", "bun"},
		added:        homebrewFirst,
		text:         []string{jsGCBin, "execFileSync(GC_BIN, args, {", jsAdded, jsPath},
		calls: []string{
			"prime --hook",
			"prime --hook",
			"handoff --auto context cycle",
			"hook --inject",
			"nudge drain --inject",
			"mail check --inject",
		},
	},
	{
		name:         "kimi",
		file:         ".kimi/hooks/gascity-session-start.py",
		interpreters: []string{"python3"},
		added:        "~/go/bin:~/.local/bin:/opt/homebrew/bin:/usr/local/bin",
		text: []string{
			`added = f"{home}/go/bin:{home}/.local/bin:/opt/homebrew/bin:/usr/local/bin"`,
			`env["PATH"] = f"{path}:{added}" if path else added`,
			`subprocess.run([env.get("GC_BIN") or "gc", "prime", "--hook"], cwd=cwd, env=env)`,
		},
		calls: []string{"prime --hook"},
	},
	{
		name:         "opencode",
		file:         ".opencode/plugins/gascity.js",
		interpreters: []string{"bun", "node"},
		added:        homebrewFirst,
		text:         []string{jsGCBin, "execFileAsync(GC_BIN, args, {", jsAdded, jsPath},
		calls: []string{
			"prime --hook",
			"nudge drain --inject",
			"mail check --inject",
			"handoff --auto context cycle",
		},
	},
	{
		name:         "mimocode",
		file:         ".mimocode/plugin/gascity.js",
		interpreters: []string{"bun", "node"},
		added:        homebrewFirst,
		text:         []string{jsGCBin, "execFileAsync(GC_BIN, args, {", jsAdded, jsPath},
		calls: []string{
			"prime --hook",
			"nudge drain --inject",
			"mail check --inject",
			"handoff --auto context cycle",
		},
	},
}

// startsProgram matches a call that starts a program, in either script language.
var startsProgram = regexp.MustCompile(`\b(?:exec|execSync|execFile|execFileSync|execFileAsync|spawn|spawnSync|fork|subprocess\.\w+|os\.(?:system|popen|exec\w+|spawn\w+))\(`)

// TestOverlayProviderHooksNameTheSessionsGC holds the text of each file, so a
// gc call added later in another form fails here.
func TestOverlayProviderHooksNameTheSessionsGC(t *testing.T) {
	for _, provider := range sessionGCProviders {
		t.Run(provider.name, func(t *testing.T) {
			data := readOverlayFile(t, "overlay/per-provider/"+provider.name+"/"+provider.file)
			if provider.interpreters == nil {
				if got := hookCommandStrings(t, data); !slices.Equal(got, provider.commands) {
					t.Errorf("hook commands\n got:  %s\n want: %s", strings.Join(got, "\n       "), strings.Join(provider.commands, "\n       "))
				}
				return
			}
			for _, want := range provider.text {
				if n := strings.Count(string(data), want); n != 1 {
					t.Errorf("the script holds this %d times, want once:\n%s", n, want)
				}
			}
			if starts := startsProgram.FindAllString(string(data), -1); len(starts) != 1 {
				t.Errorf("the script starts programs in %d places, want the one held above: %q", len(starts), starts)
			}
		})
	}
}

// hookCommandStrings returns the value of every "command" key of a JSON hook
// file, sorted.
func hookCommandStrings(t *testing.T, data []byte) []string {
	t.Helper()
	var doc any
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatalf("parsing hook file: %v", err)
	}
	var commands []string
	var walk func(any)
	walk = func(node any) {
		switch node := node.(type) {
		case map[string]any:
			for key, value := range node {
				if command, ok := value.(string); ok && key == "command" {
					commands = append(commands, command)
					continue
				}
				walk(value)
			}
		case []any:
			for _, value := range node {
				walk(value)
			}
		}
	}
	walk(doc)
	slices.Sort(commands)
	return commands
}

// noTypeScriptExit is the driver's exit code when its interpreter cannot read
// a TypeScript file.
const noTypeScriptExit = 3

// jsHookDriver loads an installed script the way its provider does and raises
// every event that makes it call gc. Its first argument is the script, its
// second the environment of the case: setting it here keeps the interpreter
// itself startable when the case leaves PATH empty.
const jsHookDriver = `import { pathToFileURL } from "node:url";

const [file, env] = process.argv.slice(2);
if (file.endsWith(".ts") && !process.versions.bun && !process.features.typescript) {
  process.exit(3);
}
Object.assign(process.env, JSON.parse(env));
const directory = process.cwd();
const handlers = {};
const { default: load } = await import(pathToFileURL(file).href);
const hooks = await load({ directory, on: (name, handler) => { handlers[name] = handler; } });
for (const name of ["session_start", "session_compact", "before_agent_start"]) {
  await handlers[name]?.({ systemPrompt: [] }, { cwd: directory });
}
await hooks?.event({ event: { type: "session.created", properties: {} } });
await hooks?.["chat.message"]({}, { message: {} });
await hooks?.["experimental.session.compacting"]({}, { context: [] });
`

// pyHookDriver is jsHookDriver for a Python script, which runs once per event.
const pyHookDriver = `import json, os, runpy, sys
os.environ.update(json.loads(sys.argv[2]))
runpy.run_path(sys.argv[1], run_name="__main__")
`

// TestOverlayProviderHooksRunTheSessionsGC runs each installed file with a
// stand-in for gc in every place it could look: the file GC_BIN names, the
// session's PATH, both home folders and the current folder. A stand-in only
// writes down its place, the PATH it was given and its arguments.
func TestOverlayProviderHooksRunTheSessionsGC(t *testing.T) {
	cases := []struct {
		name          string
		gcBin, onPath bool
		want          string
	}{
		{name: "GC_BIN is set", gcBin: true, onPath: true, want: "session"},
		{name: "GC_BIN is not set", onPath: true, want: "path"},
		{name: "PATH is empty", want: "home"},
	}
	for _, provider := range sessionGCProviders {
		interpreters := provider.interpreters
		if interpreters == nil {
			interpreters = []string{"sh"}
		}
		for _, interpreter := range interpreters {
			for _, tc := range cases {
				if !tc.onPath && provider.added == "" {
					continue // the file adds no folder, so an empty PATH holds no gc
				}
				t.Run(provider.name+"/"+interpreter+"/"+tc.name, func(t *testing.T) {
					program, err := exec.LookPath(interpreter)
					if err != nil {
						t.Skipf("no %s on this machine; the text test holds the form", interpreter)
					}
					for folder := range strings.SplitSeq(provider.added, ":") {
						if !filepath.IsAbs(folder) {
							continue // a folder below the test's own home
						}
						if _, err := os.Lstat(filepath.Join(folder, "gc")); !errors.Is(err, os.ErrNotExist) {
							t.Skipf("%s may hold a gc, which this test must never start; the text test holds the form", folder)
						}
					}
					root := t.TempDir()
					workDir, home := filepath.Join(root, "work"), filepath.Join(root, "home")
					if err := Install(fsys.OSFS{}, filepath.Join(root, "city"), workDir, []string{provider.name}); err != nil {
						t.Fatalf("Install: %v", err)
					}
					record := filepath.Join(root, "calls")
					sessionGC := writeGCStandIn(t, filepath.Join(root, "session gc"), record, "session")
					pathGC := writeGCStandIn(t, filepath.Join(root, "on path"), record, "path")
					writeGCStandIn(t, filepath.Join(home, "go", "bin"), record, "home")
					writeGCStandIn(t, filepath.Join(home, ".local", "bin"), record, "home")
					writeGCStandIn(t, workDir, record, "current folder")

					env := map[string]string{"HOME": home, "PATH": ""}
					wantPath := strings.ReplaceAll(provider.added, "~", home)
					if tc.gcBin {
						env["GC_BIN"] = sessionGC
					}
					if tc.onPath {
						env["PATH"] = filepath.Dir(pathGC)
						wantPath = strings.TrimSuffix(env["PATH"]+":"+wantPath, ":")
					}
					for _, argv := range hookRuns(t, provider, workDir, program, env) {
						cmd := exec.Command(argv[0], argv[1:]...)
						cmd.Dir = workDir
						// Some versions of Node warn on stderr when they load TypeScript.
						cmd.Env = []string{"HOME=" + home, "PATH=" + os.Getenv("PATH"), "NODE_NO_WARNINGS=1"}
						if provider.interpreters == nil {
							cmd.Env = nil
							for name, value := range env {
								cmd.Env = append(cmd.Env, name+"="+value)
							}
						}
						cmd.Stdin = strings.NewReader("{}")
						out, err := cmd.CombinedOutput()
						if strings.HasSuffix(provider.file, ".ts") && cmd.ProcessState != nil && cmd.ProcessState.ExitCode() == noTypeScriptExit {
							t.Skipf("this %s reads no TypeScript; the text test holds the form", interpreter)
						}
						if err != nil {
							t.Errorf("%q: %v", argv, err)
						}
						if len(out) > 0 {
							t.Errorf("%q printed:\n%s", argv, out)
						}
					}

					var want []string
					for _, call := range provider.calls {
						want = append(want, tc.want+"|"+wantPath+"|"+call)
					}
					recorded, err := os.ReadFile(record)
					if err != nil && !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("reading the recorded calls: %v", err)
					}
					if got := strings.Split(strings.TrimSpace(string(recorded)), "\n"); !slices.Equal(got, want) {
						t.Errorf("gc calls (who answered|PATH|arguments)\n got:  %s\n want: %s", strings.Join(got, "\n       "), strings.Join(want, "\n       "))
					}
				})
			}
		}
	}
}

// writeGCStandIn writes an executable gc into dir that appends one line to
// record per call, and returns its path.
func writeGCStandIn(t *testing.T, dir, record, place string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("creating %s: %v", dir, err)
	}
	file := filepath.Join(dir, "gc")
	script := "#!/bin/sh\nprintf '%s|%s|%s\\n' " + shellquote.Quote(place) + ` "$PATH" "$*" >> ` + shellquote.Quote(record) + "\n"
	if err := os.WriteFile(file, []byte(script), 0o755); err != nil {
		t.Fatalf("writing %s: %v", file, err)
	}
	return file
}

// hookRuns returns the argument lists that make the installed file run every
// one of its gc calls.
func hookRuns(t *testing.T, provider sessionGCProvider, workDir, program string, env map[string]string) [][]string {
	t.Helper()
	installed := filepath.Join(workDir, filepath.FromSlash(provider.file))
	if provider.interpreters == nil {
		data, err := os.ReadFile(installed)
		if err != nil {
			t.Fatalf("reading the installed file: %v", err)
		}
		var runs [][]string
		for _, command := range hookCommandStrings(t, data) {
			runs = append(runs, []string{program, "-c", command})
		}
		return runs
	}
	caseEnv, err := json.Marshal(env)
	if err != nil {
		t.Fatalf("encoding the case's environment: %v", err)
	}
	if strings.HasSuffix(provider.file, ".py") {
		return [][]string{{program, "-c", pyHookDriver, installed, string(caseEnv)}}
	}
	// Pi loads its file as CommonJS, the others are ES modules.
	kind := "module"
	if provider.name == "pi" {
		kind = "commonjs"
	}
	driver := filepath.Join(workDir, "driver.mjs")
	for file, content := range map[string]string{
		driver: jsHookDriver,
		filepath.Join(filepath.Dir(installed), "package.json"): `{"type":"` + kind + `"}`,
	} {
		if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
			t.Fatalf("writing %s: %v", file, err)
		}
	}
	return [][]string{{program, driver, installed, string(caseEnv)}}
}
