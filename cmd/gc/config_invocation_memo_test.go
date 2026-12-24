package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/fsys"
)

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

// Composing the config opens every file of every pack the city imports. A
// command that ends within seconds does it once, however many of its parts ask.
//
// Not parallel: cityConfigReads is process-wide.
func TestOneShotCommandsComposeTheConfigOnce(t *testing.T) {
	for _, tc := range []struct {
		args string
		most int64
	}{
		{"version", 0},
		{"mail count", 1},
		{"mail inbox", 1},
		{"mail check", 1},
		{"mail peek gcm-1", 1},
		{"hook", 1},
		{"hook --claim --json", 1},
		{"ready", 1},
		{"rig list", 1},
		{"session list", 1},
		{"nudge status", 1},
	} {
		t.Run(tc.args, func(t *testing.T) {
			oneShotCity(t)
			before := cityConfigReads.Load()
			var stdout, stderr bytes.Buffer
			code := run(strings.Fields(tc.args), &stdout, &stderr)
			reads := cityConfigReads.Load() - before
			t.Logf("exit %d, %d reads", code, reads)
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
	for _, args := range []string{"mail count", "mail send worker hello", "hook --claim --json", "ready", "rig list", "session list", "nudge status", "status", "prime worker"} {
		t.Run(args, func(t *testing.T) {
			cityPath, _ := oneShotCity(t)
			end := beginInvocationConfigMemo()
			defer end()
			memo := activeInvocationConfigMemo.Load()
			run(strings.Fields(args), io.Discard, io.Discard)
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

// Only commands that end by themselves share a config, and every name on the
// list is a command.
func TestCommandsSharingOneConfigAreShortLived(t *testing.T) {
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
