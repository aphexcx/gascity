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
// files below must call that gc. A session can outlive that file, so a GC_BIN
// that cannot be run is dropped. Without GC_BIN they call the gc on the
// session's PATH, and a folder a file adds to PATH stands behind it, so that
// no other gc on the machine answers in its place.
//
// The text of each file is held on every machine, and a list of shell commands
// is run on every machine too. A script needs its interpreter, so it is run with
// the integration tests.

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
	// resolvesEnv says that the provider puts the values of variables into the
	// commands of its settings before a shell reads them.
	resolvesEnv bool
	// calls are the arguments of each gc call a run makes, in order.
	calls []string
	// noGC is in the output of a run that finds no gc anywhere.
	noGC string
}

const (
	// jsGuard stands in the function that makes the environment of one call, so
	// that a GC_BIN that goes away after the file was loaded is dropped too.
	jsGuard = `  try {
    accessSync(env.GC_BIN || "", constants.X_OK);
  } catch {
    delete env.GC_BIN;
  }
  return env;`
	jsAdded = "const PATH_SUFFIX =\n" +
		"  `/opt/homebrew/bin:/usr/local/bin:${process.env.HOME}/go/bin:${process.env.HOME}/.local/bin`;"
	jsPath = `PATH: [process.env.PATH, PATH_SUFFIX].filter(Boolean).join(":"),`

	homebrewFirst = "/opt/homebrew/bin:/usr/local/bin:~/go/bin:~/.local/bin"

	shGuard  = `{ [ -x "${GC_BIN:-}" ] || unset GC_BIN; } && `
	kiroLine = `export PATH="${PATH:+$PATH:}$HOME/go/bin:$HOME/.local/bin" && ` + shGuard + `"${GC_BIN:-gc}" `
	// Gemini CLI puts the value of ${GC_BIN:-gc} into its settings when it loads
	// them, ahead of the guard. It leaves ${GC_BIN-gc} to the shell, and behind
	// the guard the two mean the same.
	geminiLine = shGuard + `"${GC_BIN-gc}" `
)

var sessionGCProviders = []sessionGCProvider{
	{
		name:  "kiro",
		file:  ".kiro/agents/gascity.json",
		added: "~/go/bin:~/.local/bin",
		commands: []string{
			kiroLine + `hook run --timeout 15s --timeout-exit-code 0 -- mail check --inject`,
			kiroLine + `hook run --timeout 15s --timeout-exit-code 0 -- nudge drain --inject`,
			kiroLine + `prime --hook`,
		},
		calls: []string{
			"hook run --timeout 15s --timeout-exit-code 0 -- mail check --inject",
			"hook run --timeout 15s --timeout-exit-code 0 -- nudge drain --inject",
			"prime --hook",
		},
		noGC: "gc: ",
	},
	{
		name:        "gemini",
		file:        ".gemini/settings.json",
		resolvesEnv: true,
		commands: []string{
			geminiLine + `hook run --timeout 15s --timeout-exit-code 0 -- mail check --inject --hook-format gemini`,
			geminiLine + `hook run --timeout 15s --timeout-exit-code 0 -- nudge drain --inject --hook-format gemini`,
			geminiLine + `prime --hook --hook-format gemini`,
			geminiLine + `prime --hook --hook-format gemini`,
		},
		calls: []string{
			"hook run --timeout 15s --timeout-exit-code 0 -- mail check --inject --hook-format gemini",
			"hook run --timeout 15s --timeout-exit-code 0 -- nudge drain --inject --hook-format gemini",
			"prime --hook --hook-format gemini",
			"prime --hook --hook-format gemini",
		},
		noGC: "gc: ",
	},
	{
		name:         "omp",
		file:         ".omp/hooks/gc-hook.ts",
		interpreters: []string{"bun", "node"},
		added:        homebrewFirst,
		text:         []string{jsGuard, `execFileSync(env.GC_BIN || "gc", args, {`, jsAdded, jsPath},
		calls: []string{
			"prime --hook",
			"prime --hook",
			"nudge drain --inject",
			"mail check --inject",
		},
		noGC: "failed: ENOENT",
	},
	{
		name:         "pi",
		file:         ".pi/extensions/gc-hooks.js",
		interpreters: []string{"node", "bun"},
		added:        homebrewFirst,
		text:         []string{strings.NewReplacer("accessSync", "fs.accessSync", "constants", "fs.constants").Replace(jsGuard), `execFileSync(env.GC_BIN || "gc", args, {`, jsAdded, jsPath},
		calls: []string{
			"prime --hook",
			"prime --hook",
			"handoff --auto context cycle",
			"hook --inject",
			"nudge drain --inject",
			"mail check --inject",
		},
		noGC: "failed: ENOENT",
	},
	{
		name:         "kimi",
		file:         ".kimi/hooks/gascity-session-start.py",
		interpreters: []string{"python3"},
		added:        "~/go/bin:~/.local/bin:/opt/homebrew/bin:/usr/local/bin",
		text: []string{
			`added = f"{home}/go/bin:{home}/.local/bin:/opt/homebrew/bin:/usr/local/bin"`,
			`env["PATH"] = f"{path}:{added}" if path else added`,
			`    if not os.access(env.get("GC_BIN", ""), os.X_OK):
        env.pop("GC_BIN", None)
`,
			`subprocess.run([env.get("GC_BIN") or "gc", "prime", "--hook"], cwd=cwd, env=env)`,
		},
		calls: []string{"prime --hook"},
		noGC:  "No such file or directory: 'gc'",
	},
	{
		name:         "opencode",
		file:         ".opencode/plugins/gascity.js",
		interpreters: []string{"bun", "node"},
		added:        homebrewFirst,
		text:         []string{jsGuard, "execFileAsync(gc, args, {", `const gc = env.GC_BIN || "gc";`, jsAdded, jsPath},
		calls: []string{
			"prime --hook",
			"nudge drain --inject",
			"mail check --inject",
			"handoff --auto context cycle",
		},
		noGC: "failed: ENOENT",
	},
	{
		name:         "mimocode",
		file:         ".mimocode/plugin/gascity.js",
		interpreters: []string{"bun", "node"},
		added:        homebrewFirst,
		text:         []string{jsGuard, "execFileAsync(gc, args, {", `const gc = env.GC_BIN || "gc";`, jsAdded, jsPath},
		calls: []string{
			"prime --hook",
			"nudge drain --inject",
			"mail check --inject",
			"handoff --auto context cycle",
		},
		noGC: "failed: ENOENT",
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
// itself startable when the case leaves PATH empty. A third argument is a file
// to remove once the script is loaded.
const jsHookDriver = `import { rmSync } from "node:fs";
import { pathToFileURL } from "node:url";

const [file, env, leaves] = process.argv.slice(2);
if (file.endsWith(".ts") && !process.versions.bun && !process.features.typescript) {
  process.exit(3);
}
Object.assign(process.env, JSON.parse(env));
const directory = process.cwd();
const handlers = {};
const { default: load } = await import(pathToFileURL(file).href);
const hooks = await load({ directory, on: (name, handler) => { handlers[name] = handler; } });
if (leaves) rmSync(leaves);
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

// geminiVariable matches what Gemini CLI resolves in a settings string when it
// loads the file: $NAME, ${NAME} and ${NAME:-default}.
var geminiVariable = regexp.MustCompile(`\$(?:(\w+)|\{([^}]+?)(?::-([^}]*))?\})`)

// resolveLikeGemini returns the command as Gemini CLI hands it to the shell. A
// variable that is not set and has no default stays as it is written.
func resolveLikeGemini(command string, env map[string]string) string {
	return geminiVariable.ReplaceAllStringFunc(command, func(text string) string {
		match := geminiVariable.FindStringSubmatch(text)
		value, set := env[match[1]+match[2]]
		hasDefault := strings.Contains(text, ":-")
		switch {
		case set && (value != "" || !hasDefault):
			return value
		case hasDefault:
			return match[3]
		}
		return text
	})
}

// resolvedRunner runs the commands with sh as the provider resolved them.
const (
	resolvedSuffix = " with the settings resolved"
	resolvedRunner = "sh" + resolvedSuffix
)

// The states of the file GC_BIN names in testOverlayProviderHooksRunTheSessionsGC.
const (
	gcBinRuns        = "runs"
	gcBinGone        = "gone"
	gcBinNotRunnable = "not runnable"
	gcBinLeaves      = "leaves after the script is loaded"
	gcBinEmpty       = "GC_BIN is empty"
	gcBinUnset       = "GC_BIN is not set"
)

// TestOverlayProviderHooksRunTheSessionsGC asks
// testOverlayProviderHooksRunTheSessionsGC of the shell interpreter in this test
// binary, for the files that are a list of shell commands.
func TestOverlayProviderHooksRunTheSessionsGC(t *testing.T) {
	shellLines := slices.DeleteFunc(slices.Clone(sessionGCProviders), func(provider sessionGCProvider) bool {
		return provider.interpreters != nil
	})
	if len(shellLines) == 0 {
		t.Fatal("no provider file is a list of shell commands")
	}
	testOverlayProviderHooksRunTheSessionsGC(t, runInProcess, shellLines)
}

// testOverlayProviderHooksRunTheSessionsGC runs each installed file with a
// stand-in for gc in every place it could look: the file GC_BIN names, the
// session's PATH, both home folders and the current folder. A stand-in only
// writes down its place, the PATH and the GC_BIN it was given and its arguments.
func testOverlayProviderHooksRunTheSessionsGC(t *testing.T, run hookRunner, providers []sessionGCProvider) {
	t.Helper()
	cases := []struct {
		name   string
		gcBin  string
		onPath bool
		want   string // the place of the gc that answers; "" when there is none
	}{
		{name: "GC_BIN is set", gcBin: gcBinRuns, onPath: true, want: "session"},
		{name: "GC_BIN is gone", gcBin: gcBinGone, onPath: true, want: "path"},
		{name: "GC_BIN cannot be run", gcBin: gcBinNotRunnable, onPath: true, want: "path"},
		{name: "GC_BIN goes away later", gcBin: gcBinLeaves, onPath: true, want: "path"},
		{name: "GC_BIN is empty", gcBin: gcBinEmpty, onPath: true, want: "path"},
		{name: "GC_BIN is not set", gcBin: gcBinUnset, onPath: true, want: "path"},
		{name: "PATH is empty", gcBin: gcBinUnset, want: "home"},
		{name: "no gc and GC_BIN is not set", gcBin: gcBinUnset, onPath: true},
		{name: "no gc and GC_BIN is gone", gcBin: gcBinGone, onPath: true},
	}
	for _, provider := range providers {
		runners := provider.interpreters
		if runners == nil {
			runners = []string{"sh"}
		}
		if provider.resolvesEnv {
			runners = append(runners, resolvedRunner)
		}
		for _, runner := range runners {
			for _, tc := range cases {
				if !tc.onPath && provider.added == "" {
					continue // the file adds no folder, so an empty PATH holds no gc
				}
				loadedOnce := runner == "node" || runner == "bun"
				if tc.gcBin == gcBinLeaves && !loadedOnce {
					continue // the file is read anew for every event
				}
				t.Run(provider.name+"/"+runner+"/"+tc.name, func(t *testing.T) {
					interpreter := strings.TrimSuffix(runner, resolvedSuffix)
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
					if tc.want == "" {
						for _, dir := range []string{filepath.Dir(pathGC), filepath.Join(home, "go"), filepath.Join(home, ".local")} {
							if err := os.RemoveAll(dir); err != nil {
								t.Fatalf("removing the stand-ins: %v", err)
							}
						}
					}

					env := map[string]string{"HOME": home, "PATH": "", "GC_BIN": sessionGC}
					leaves, wantGCBin := "", ""
					switch tc.gcBin {
					case gcBinRuns:
						wantGCBin = sessionGC
					case gcBinGone:
						err = os.Remove(sessionGC)
					case gcBinNotRunnable:
						err = os.Chmod(sessionGC, 0o644)
					case gcBinLeaves:
						leaves = sessionGC
					case gcBinEmpty:
						env["GC_BIN"] = ""
					case gcBinUnset:
						delete(env, "GC_BIN")
					}
					if err != nil {
						t.Fatalf("making GC_BIN %s: %v", tc.gcBin, err)
					}
					wantPath := strings.ReplaceAll(provider.added, "~", home)
					if tc.onPath {
						env["PATH"] = filepath.Dir(pathGC)
						wantPath = strings.TrimSuffix(env["PATH"]+":"+wantPath, ":")
					}
					for _, argv := range hookRuns(t, provider, workDir, program, env, leaves, runner == resolvedRunner) {
						// Some versions of Node warn on stderr when they load TypeScript.
						runEnv := []string{"HOME=" + home, "PATH=" + os.Getenv("PATH"), "NODE_NO_WARNINGS=1"}
						if provider.interpreters == nil {
							runEnv = nil
							for name, value := range env {
								runEnv = append(runEnv, name+"="+value)
							}
						}
						out, exitCode := run(t, hookRun{argv: argv, dir: workDir, env: runEnv, stdin: "{}"})
						if strings.HasSuffix(provider.file, ".ts") && exitCode == noTypeScriptExit {
							t.Skipf("this %s reads no TypeScript; the text test holds the form", interpreter)
						}
						if tc.want == "" {
							// A script inside a running session reports the failure and
							// goes on. Every other hook ends with an exit code of its own.
							if (exitCode != 0) == loadedOnce {
								t.Errorf("%q ended with exit %d", argv, exitCode)
							}
							if !strings.Contains(out, provider.noGC) {
								t.Errorf("%q printed %q, want %q in it", argv, out, provider.noGC)
							}
							continue
						}
						if exitCode != 0 {
							t.Errorf("%q ended with exit %d", argv, exitCode)
						}
						if out != "" {
							t.Errorf("%q printed:\n%s", argv, out)
						}
					}

					var got, want []string
					if tc.want != "" {
						for _, call := range provider.calls {
							want = append(want, strings.Join([]string{tc.want, wantPath, wantGCBin, call}, "|"))
						}
					}
					recorded, err := os.ReadFile(record)
					if err != nil && !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("reading the recorded calls: %v", err)
					}
					if lines := strings.TrimSpace(string(recorded)); lines != "" {
						got = strings.Split(lines, "\n")
					}
					if !slices.Equal(got, want) {
						t.Errorf("gc calls (who answered|PATH|GC_BIN|arguments)\n got:  %s\n want: %s", strings.Join(got, "\n       "), strings.Join(want, "\n       "))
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
	script := standInHead + "printf '%s|%s|%s|%s\\n' " + shellquote.Quote(place) + ` "$PATH" "${GC_BIN:-}" "$*" >> ` + shellquote.Quote(record) + "\n"
	if err := os.WriteFile(file, []byte(script), 0o755); err != nil {
		t.Fatalf("writing %s: %v", file, err)
	}
	return file
}

// hookRuns returns the argument lists that make the installed file run every
// one of its gc calls. A script driver removes the file leaves, when there is
// one, after it has loaded the script.
func hookRuns(t *testing.T, provider sessionGCProvider, workDir, program string, env map[string]string, leaves string, resolved bool) [][]string {
	t.Helper()
	installed := filepath.Join(workDir, filepath.FromSlash(provider.file))
	if provider.interpreters == nil {
		data, err := os.ReadFile(installed)
		if err != nil {
			t.Fatalf("reading the installed file: %v", err)
		}
		var runs [][]string
		for _, command := range hookCommandStrings(t, data) {
			if resolved {
				command = resolveLikeGemini(command, env)
			}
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
	return [][]string{{program, driver, installed, string(caseEnv), leaves}}
}
