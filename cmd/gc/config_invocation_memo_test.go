package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/fsys"
)

// keepInvocationConfigs makes the number of times a command composes its config
// independent of the speed of the machine.
func keepInvocationConfigs(t *testing.T) {
	t.Helper()
	most := invocationConfigMaxAge
	invocationConfigMaxAge = time.Hour
	t.Cleanup(func() { invocationConfigMaxAge = most })
}

// ageInvocationConfigs makes every config the open memo keeps too old to use.
func ageInvocationConfigs() {
	memo := activeInvocationConfigMemo.Load()
	for key, kept := range memo.entries {
		kept.readAt = kept.readAt.Add(-invocationConfigMaxAge)
		memo.entries[key] = kept
	}
}

// oneShotCity is promptHookCity with a rig, seen by a session that stands in
// the rig's folder.
func oneShotCity(t *testing.T) (cityPath, rigPath string) {
	t.Helper()
	cityPath, _ = promptHookCity(t)
	rigPath = filepath.Join(cityPath, "rigs", "r")
	if err := os.MkdirAll(rigPath, 0o755); err != nil {
		t.Fatal(err)
	}
	toml, err := os.ReadFile(filepath.Join(cityPath, "city.toml"))
	if err != nil {
		t.Fatal(err)
	}
	toml = append(toml, "\n[[rigs]]\nname = \"r\"\npath = \"rigs/r\"\n"...)
	if err := os.WriteFile(filepath.Join(cityPath, "city.toml"), toml, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GC_DIR", rigPath)
	t.Chdir(rigPath)
	return cityPath, rigPath
}

// confirmDispatch turns [dispatch] confirm on in the city. Without it gc dispatch
// tick ends right after it has read the config.
func confirmDispatch(t *testing.T, cityPath string) {
	t.Helper()
	tomlPath := filepath.Join(cityPath, "city.toml")
	toml, err := os.ReadFile(tomlPath)
	if err != nil {
		t.Fatal(err)
	}
	toml = append(toml, "\n[dispatch]\nconfirm = \"on\"\n"...)
	if err := os.WriteFile(tomlPath, toml, 0o644); err != nil {
		t.Fatal(err)
	}
}

// requireDispatchChecked fails when gc dispatch tick ended before its check. It
// does so with confirm off, with the same exit code and after the same one read.
func requireDispatchChecked(t *testing.T, cityPath string) {
	t.Helper()
	if _, err := os.Stat(dispatchHealthPath(cityPath)); err != nil {
		t.Errorf("gc dispatch tick wrote no health file, so it ended before its check: %v", err)
	}
}

// Composing the config opens every file of every pack the city imports. A
// command that ends within seconds does it once, however many of its parts ask.
//
// Not parallel: cityConfigReads is process-wide.
func TestOneShotCommandsComposeTheConfigOnce(t *testing.T) {
	for _, tc := range []struct {
		args string
		most int64
		exit int // as without a shared config: a command that breaks off early measures nothing
	}{
		{"version", 0, 0},
		{"mail count", 1, 0},
		{"mail inbox", 1, 0},
		{"mail check", 1, 0},
		{"mail peek gcm-1", 1, 1},
		{"mail sent", 1, 0},
		{"mail status gcm-1", 1, 1},
		{"dispatch status", 1, 0},
		{"dispatch tick", 1, 0},
		{"hook", 1, 1},
		{"hook --claim --json", 1, 1},
		{"ready", 1, 0},
		{"rig list", 1, 0},
		{"session list", 1, 0},
		{"nudge status", 1, 0},
	} {
		t.Run(tc.args, func(t *testing.T) {
			cityPath, _ := oneShotCity(t)
			if tc.args == "dispatch tick" {
				confirmDispatch(t, cityPath)
			}
			before := cityConfigReads.Load()
			var stdout, stderr bytes.Buffer
			code := run(strings.Fields(tc.args), &stdout, &stderr)
			reads := cityConfigReads.Load() - before
			if tc.args == "dispatch tick" {
				requireDispatchChecked(t, cityPath)
			}
			if code != tc.exit {
				t.Errorf("gc %s: exit %d, want %d\nstderr: %.300s", tc.args, code, tc.exit, stderr.String())
			}
			if reads > tc.most {
				t.Errorf("gc %s composed the city's config %d times, want at most %d\nstderr: %.300s", tc.args, reads, tc.most, stderr.String())
			}
			if tc.most > 0 && reads == 0 {
				t.Errorf("gc %s composed no config at all: this case measures nothing\nstderr: %.300s", tc.args, stderr.String())
			}
		})
	}
}

// Whoever asks only for the city has no use for the name of the rig it stands
// in, and must not compose the config for it. The city is the same one.
//
// Not parallel: cityConfigReads is process-wide.
func TestResolvingOnlyTheCityComposesNoConfig(t *testing.T) {
	for _, from := range []string{"GC_CITY", "GC_CITY and the rig as GC_DIR", "GC_DIR in the city"} {
		t.Run(from, func(t *testing.T) {
			cityPath, rigPath := oneShotCity(t)
			switch from {
			case "GC_CITY":
				t.Setenv("GC_DIR", "")
			case "GC_DIR in the city":
				t.Setenv("GC_CITY", "")
				t.Setenv("GC_CITY_PATH", "")
				t.Setenv("GC_DIR", cityPath)
			}
			full, err := resolveContext()
			if err != nil {
				t.Fatal(err)
			}
			if from != "GC_DIR in the city" && full.RigName != "r" {
				t.Fatalf("the full resolution names rig %q from %s, want r: this case measures nothing", full.RigName, rigPath)
			}
			before := cityConfigReads.Load()
			city, err := resolveCity()
			if err != nil {
				t.Fatal(err)
			}
			if reads := cityConfigReads.Load() - before; reads != 0 {
				t.Errorf("resolveCity composed the city's config %d times, want none", reads)
			}
			if city != full.CityPath {
				t.Errorf("resolveCity = %q, the full resolution says %q", city, full.CityPath)
			}
		})
	}
}

// The parts of a command share one config, so none of them may write through it:
// after the command it is still what a full load of the same files composes.
//
// Not parallel: the memo is process-wide.
func TestACommandLeavesTheSharedConfigAsAFullLoadComposesIt(t *testing.T) {
	stubSlingPoke(t, func(string) error { return nil })
	poke := drainAckPokeController
	drainAckPokeController = func(string) error { return nil }
	t.Cleanup(func() { drainAckPokeController = poke })
	for _, args := range []string{
		"bd list", "dispatch status", "dispatch tick", "hook --claim --json", "mail count", "mail send worker hello", "mail sent",
		"mail status gcm-1", "nudge drain", "nudge status", "prime worker", "ready",
		"rig list", "rig status r", "runtime drain-ack", "runtime drain-check", "runtime heartbeat", "session list", "session peek worker",
		"sling worker gcm-1", "status",
	} {
		t.Run(args, func(t *testing.T) {
			cityPath, _ := oneShotCity(t)
			if args == "dispatch tick" {
				confirmDispatch(t, cityPath)
			}
			end := beginInvocationConfigMemo()
			defer end()
			memo := activeInvocationConfigMemo.Load()
			run(strings.Fields(args), io.Discard, io.Discard)
			if args == "dispatch tick" {
				requireDispatchChecked(t, cityPath)
			}
			if len(memo.entries) == 0 {
				t.Fatal("the command composed no config: this case measures nothing")
			}
			for key, kept := range memo.entries {
				full, _, err := config.LoadWithIncludesOptions(fsys.OSFS{}, filepath.Join(cityPath, "city.toml"), key.opts)
				if err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(kept.cfg, full) {
					t.Errorf("after gc %s the shared config differs from a full load:\nshared %+v\nfull   %+v", args, kept.cfg, full)
				}
			}
		})
	}
}

// Two commands share nothing: the second sees what was edited after the first.
//
// Not parallel: cityConfigReads is process-wide.
func TestTheNextCommandReadsTheConfigAgain(t *testing.T) {
	cityPath, _ := oneShotCity(t)
	list := func() string {
		var stdout, stderr bytes.Buffer
		if code := run([]string{"rig", "list"}, &stdout, &stderr); code != 0 {
			t.Fatalf("exit %d; stderr=%s", code, stderr.String())
		}
		return stdout.String()
	}
	if out := list(); strings.Contains(out, "second") {
		t.Fatalf("rig list names a rig that is not there yet:\n%s", out)
	}
	path := filepath.Join(cityPath, "city.toml")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	toml, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	toml = append(toml, "\n[[rigs]]\nname = \"second\"\npath = \"rigs/second\"\n"...)
	if err := os.WriteFile(path, toml, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if out := list(); !strings.Contains(out, "second") {
		t.Errorf("the next rig list does not name the rig added since:\n%s", out)
	}
	if activeInvocationConfigMemo.Load() != nil {
		t.Error("a command left its memo open")
	}
}

// No command that writes the config or lives on shares one, and every name on the
// list is a command.
func TestNoWritingOrLongLivedCommandSharesOneConfig(t *testing.T) {
	root := newRootCmd(io.Discard, io.Discard)
	for _, path := range commandsSharingOneConfig {
		if cmd := subcommand(root, path); cmd == nil || cmd.RunE == nil {
			t.Errorf("%q is not a command that can run", path)
		}
	}
	for _, path := range []string{"start", "supervisor run", "nudge poll", "session attach", "session logs", "session wait", "runtime request-restart", "events", "hook run", "rig add", "rig remove", "rig set-endpoint", "import install", "reload"} {
		if subcommand(root, path) == nil {
			t.Errorf("%q is no command: this case guards nothing", path)
		}
		if slices.Contains(commandsSharingOneConfig, path) {
			t.Errorf("%q lives on or writes the config, and must read it anew", path)
		}
	}
}

// What a command keeps is composed from the built-in packs as they were. It
// falls with every write to one, also with a write outside its own refresh (a
// store that is opened with a config repairs the packs too) and with one by a
// refresh that failed.
//
// Not parallel: the memo and builtinPackWrites are process-wide.
func TestAKeptConfigFallsWithEveryWriteToABuiltinPack(t *testing.T) {
	for _, tc := range []struct {
		name    string
		between func(t *testing.T, path string)
		refresh func() error
	}{
		{"a write outside a refresh, then a refresh that finds nothing to do", func(*testing.T, string) { builtinPackWrites.Add(1) }, func() error { return nil }},
		{"a write outside a refresh, then a plain read", func(*testing.T, string) { builtinPackWrites.Add(1) }, nil},
		{"a refresh that writes and fails, then a plain read", func(t *testing.T, path string) {
			if _, _, err := readCityConfig(fsys.OSFS{}, path, skipRevisionSnapshot, func() error { builtinPackWrites.Add(1); return io.ErrUnexpectedEOF }); err == nil {
				t.Error("the failure of a refresh is lost")
			}
		}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearGCEnv(t)
			keepInvocationConfigs(t)
			path := filepath.Join(t.TempDir(), "city.toml")
			if err := os.WriteFile(path, []byte("[workspace]\nname = \"demo\"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			defer beginInvocationConfigMemo()()
			if _, _, err := readCityConfig(fsys.OSFS{}, path, skipRevisionSnapshot, nil); err != nil {
				t.Fatal(err)
			}
			tc.between(t, path)
			before := cityConfigReads.Load()
			if _, _, err := readCityConfig(fsys.OSFS{}, path, skipRevisionSnapshot, tc.refresh); err != nil {
				t.Fatal(err)
			}
			if reads := cityConfigReads.Load() - before; reads != 1 {
				t.Errorf("composed the config %d times after the write, want 1", reads)
			}
		})
	}
}

// These commands run scripts out of the pack cache and open no store. They
// repair a damaged built-in pack before they use the cache.
//
// Not parallel: run changes process-wide flags.
func TestCommandsThatRunCachedScriptsRepairABuiltinPack(t *testing.T) {
	for _, name := range []string{"agent-script", "runtime check"} {
		t.Run(name, func(t *testing.T) {
			clearGCEnv(t)
			city := t.TempDir()
			materializeBuiltinPacksForTest(t, city)
			if err := os.WriteFile(filepath.Join(city, "city.toml"), []byte("[workspace]\nname = \"demo\"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			t.Setenv("GC_CITY", city)
			t.Chdir(city)
			script := bundledGcBeadsBdScriptForTest(t)
			if err := os.WriteFile(script, []byte("#!/bin/sh\nexit 9\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			args := []string{"runtime", "check", filepath.Join(filepath.Dir(script), "no-such-script")}
			if name == "agent-script" {
				yaml := filepath.Join(city, "script.yaml")
				if err := os.WriteFile(yaml, []byte("schema_version: v1\nsetup:\n  - exit: 5\nturns:\n  - when: {hook: empty}\n    do: [{exit: 1}]\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				args = []string{"agent-script", "--script", yaml}
			}
			var stdout, stderr bytes.Buffer
			run(args, &stdout, &stderr)
			got, err := os.ReadFile(script)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != readBundledPackFileForTest(t, "bd", "assets/scripts/gc-beads-bd.sh") {
				t.Errorf("gc %s left the damaged built-in pack as it was\nstdout: %.300s\nstderr: %.300s", name, stdout.String(), stderr.String())
			}
		})
	}
}

// Two caches recognize the config's files by their size and time. Asked right
// after an edit, a command still works with the config it keeps. That answer must
// not be stored as the edited files' own.
//
// Not parallel: the memo and the caches are process-wide.
func TestAnAnswerFromAKeptConfigIsNotStoredForEditedFiles(t *testing.T) {
	for name, setup := range map[string]func(t *testing.T) (ask func() string, edit func()){
		"hosted credential probe": func(t *testing.T) (func() string, func()) {
			resetHostedCredentialProbeCache()
			t.Cleanup(resetHostedCredentialProbeCache)
			city := t.TempDir()
			stamp := time.Date(2026, 9, 23, 0, 0, 0, 0, time.UTC)
			writeHostedProbeCity(t, city, false, stamp)
			return func() string {
				hosted, err := citySelectsHostedBeadsCredentialProvider(city)
				if err != nil {
					t.Fatal(err)
				}
				if hosted {
					return "after"
				}
				return "before"
			}, func() { writeHostedProbeCity(t, city, true, stamp.Add(time.Second)) }
		},
		"environment of a proxied scope": func(t *testing.T) (func() string, func()) {
			city, _ := proxiedEnvTestCity(t)
			t.Cleanup(func() { forgetProxiedScopeRuntimeEnv(city) })
			original, err := os.ReadFile(filepath.Join(city, "city.toml"))
			if err != nil {
				t.Fatal(err)
			}
			bins := t.TempDir()
			pin := func(name string) {
				bin := filepath.Join(bins, name)
				if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(city, "city.toml"), original, 0o644); err != nil {
					t.Fatal(err)
				}
				setProxiedWorkspaceEnv(t, city, "BD_BIN = "+strconv.Quote(bin))
			}
			pin("before")
			return func() string {
				env, err := bdRuntimeEnvWithError(city)
				if err != nil {
					t.Fatal(err)
				}
				return filepath.Base(env["BD_BIN"])
			}, func() { pin("after") }
		},
	} {
		t.Run(name, func(t *testing.T) {
			clearGCEnv(t)
			keepInvocationConfigs(t)
			ask, edit := setup(t)
			defer beginInvocationConfigMemo()()
			if got := ask(); got != "before" {
				t.Fatalf("answer = %q before the edit", got)
			}
			edit()
			if got := ask(); got != "before" {
				t.Fatalf("answer = %q right after the edit, want the kept config's: this case measures nothing", got)
			}
			ageInvocationConfigs()
			if got := ask(); got != "after" {
				t.Errorf("answer = %q once the kept config is too old, want the edited one", got)
			}
		})
	}
}

// A command can go on for minutes: gc sling waits for a claim, a nudge for an
// idle session. What it does after invocationConfigMaxAge follows an edit made
// while it waited.
//
// Not parallel: the memo is process-wide.
func TestACommandThatGoesOnReadsAnEditedConfig(t *testing.T) {
	if invocationConfigMaxAge > 10*time.Second {
		t.Errorf("a command may go on for %s with an old config, want seconds", invocationConfigMaxAge)
	}
	clearGCEnv(t)
	keepInvocationConfigs(t)
	path := filepath.Join(t.TempDir(), "city.toml")
	write := func(rig string) {
		t.Helper()
		if err := os.WriteFile(path, []byte("[workspace]\nname = \"demo\"\n\n[[rigs]]\nname = \""+rig+"\"\npath = \"rigs/r\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	rig := func(refresh func() error) string {
		t.Helper()
		cfg, _, err := readCityConfig(fsys.OSFS{}, path, skipRevisionSnapshot, refresh)
		if err != nil {
			t.Fatal(err)
		}
		return cfg.Rigs[0].Name
	}
	refreshes := 0
	refresh := func() error { refreshes++; return nil }
	defer beginInvocationConfigMemo()()
	write("before")
	if got := rig(refresh); got != "before" {
		t.Fatalf("rig = %q, want before", got)
	}
	write("after")
	if got := rig(refresh); got != "before" {
		t.Fatalf("rig = %q at once, want the kept config: this case measures nothing", got)
	}
	ageInvocationConfigs()
	if got := rig(refresh); got != "after" {
		t.Errorf("rig = %q once the kept config is too old, want the edited one", got)
	}
	if refreshes != 2 {
		t.Errorf("%d refreshes, want one before each read", refreshes)
	}
}
