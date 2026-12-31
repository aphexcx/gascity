package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// frontScopeFixture is two cities that carry the same pack command and one rig
// each. Every command prints the city whose copy ran, the scope its
// environment names, and its arguments.
type frontScopeFixture struct {
	cityA, cityB       string
	rigARoot, rigBRoot string
}

func newFrontScopeFixture(t *testing.T) frontScopeFixture {
	t.Helper()
	gcHome := t.TempDir()
	t.Setenv("GC_HOME", gcHome)
	for _, key := range []string{"GC_CITY", "GC_CITY_PATH", "GC_CITY_ROOT", "GC_DIR", "GC_RIG", "GC_RIG_ROOT"} {
		t.Setenv(key, "")
	}

	city := func(label string) (string, string) {
		// gc spells a path one way in a child's environment; use that spelling.
		cityPath := normalizePathForCompare(setupPackExitCity(t))
		script := "#!/bin/sh\nprintf 'ran=" + label +
			" city=<%s> path=<%s> rig=<%s> root=<%s> args:' \"$GC_CITY\" \"$GC_CITY_PATH\" \"$GC_RIG\" \"$GC_RIG_ROOT\"\n" +
			"for arg in \"$@\"; do printf '<%s>' \"$arg\"; done\nprintf '\\n'\n"
		for _, command := range [][]string{{"hello"}, {"repo", "sync"}} {
			dir := filepath.Join(append([]string{cityPath, "commands"}, command...)...)
			if err := os.WriteFile(filepath.Join(dir, "run.sh"), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "help.md"), []byte("help-of-"+label+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		rigRoot := filepath.Join(normalizePathForCompare(t.TempDir()), "rig-"+label)
		if err := os.MkdirAll(rigRoot, 0o755); err != nil {
			t.Fatal(err)
		}
		registerRigBindingForResolution(t, gcHome, cityPath, "city-"+label, "rig-"+label, rigRoot)
		if err := os.WriteFile(filepath.Join(cityPath, "pack.toml"), []byte("[pack]\nname = \"backstage\"\nschema = 2\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return cityPath, rigRoot
	}

	var f frontScopeFixture
	f.cityA, f.rigARoot = city("a")
	f.cityB, f.rigBRoot = city("b")
	return f
}

// enterCityA makes city A the city of the calling shell.
func (f frontScopeFixture) enterCityA(t *testing.T) {
	t.Helper()
	t.Setenv("GC_CITY_PATH", f.cityA)
	t.Chdir(f.cityA)
}

// line is what the command of the city labeled label prints.
func (f frontScopeFixture) line(label, rig, rigRoot, args string) string {
	cityPath := f.cityA
	if label == "b" {
		cityPath = f.cityB
	}
	return "ran=" + label + " city=<" + cityPath + "> path=<" + cityPath + "> rig=<" + rig + "> root=<" + rigRoot + "> args:" + args + "\n"
}

// eachPackDispatch runs one command line through both ways gc finds a pack
// command: the tree built up front and the tree built when it is missing.
func eachPackDispatch(t *testing.T, args []string, check func(t *testing.T, code int, stdout, stderr string)) {
	t.Helper()
	for _, scenario := range []string{"eager", "lazy"} {
		t.Run(scenario, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := runPackCommandScenario(t, scenario, args, &stdout, &stderr)
			check(t, code, stdout.String(), stderr.String())
		})
	}
}

func expectPackRun(want string) func(*testing.T, int, string, string) {
	return func(t *testing.T, code int, stdout, stderr string) {
		t.Helper()
		if code != 0 || stdout != want || stderr != "" {
			t.Fatalf("code=%d\nstdout=%q\n  want=%q\nstderr=%q", code, stdout, want, stderr)
		}
	}
}

// TestPackCommandFrontScopeSelectsAndIsConsumed pins what a --city or --rig in
// front of a pack command does: it picks the city or the rig, the script reads
// the choice from its environment, and its arguments hold neither flag.
func TestPackCommandFrontScopeSelectsAndIsConsumed(t *testing.T) {
	f := newFrontScopeFixture(t)
	f.enterCityA(t)

	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"city separate", []string{"--city", f.cityB, "backstage", "hello", "x"}, f.line("b", "", "", "<x>")},
		{"city equals", []string{"--city=" + f.cityB, "backstage", "hello", "x"}, f.line("b", "", "", "<x>")},
		{"rig separate", []string{"--rig", "rig-b", "backstage", "hello", "x"}, f.line("b", "rig-b", f.rigBRoot, "<x>")},
		{"rig equals", []string{"--rig=rig-b", "backstage", "hello", "x"}, f.line("b", "rig-b", f.rigBRoot, "<x>")},
		{"rig of the own city", []string{"--rig", "rig-a", "backstage", "hello", "x"}, f.line("a", "rig-a", f.rigARoot, "<x>")},
		{"rig by its folder", []string{"--rig", f.rigBRoot, "backstage", "hello", "x"}, f.line("b", "rig-b", f.rigBRoot, "<x>")},
		{"city and rig", []string{"--city", f.cityB, "--rig", "rig-b", "backstage", "hello", "x"}, f.line("b", "rig-b", f.rigBRoot, "<x>")},
		{"rig and city, equals", []string{"--rig=rig-b", "--city=" + f.cityB, "backstage", "hello", "x"}, f.line("b", "rig-b", f.rigBRoot, "<x>")},
		{"city and rig by its folder", []string{"--city", f.cityB, "--rig", f.rigBRoot, "backstage", "hello"}, f.line("b", "rig-b", f.rigBRoot, "")},
		{"last city wins", []string{"--city", f.cityA, "--city=" + f.cityB, "backstage", "hello", "x"}, f.line("b", "", "", "<x>")},
		{"nested command", []string{"--city", f.cityB, "--rig", "rig-b", "backstage", "repo", "sync", "x"}, f.line("b", "rig-b", f.rigBRoot, "<x>")},
		{"between the pack's name and the command", []string{"backstage", "--city", f.cityB, "repo", "--rig=rig-b", "sync", "x"}, f.line("b", "rig-b", f.rigBRoot, "<x>")},
		{"beside a false help flag", []string{"--help=false", "--city", f.cityB, "--rig", "rig-b", "backstage", "hello", "x"}, f.line("b", "rig-b", f.rigBRoot, "<x>")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eachPackDispatch(t, tc.args, expectPackRun(tc.want))
		})
	}
}

// TestPackCommandFrontScopeOutsideAnyCity covers a shell that stands in no
// city: the flag in front is the only thing that names one.
func TestPackCommandFrontScopeOutsideAnyCity(t *testing.T) {
	f := newFrontScopeFixture(t)
	t.Chdir(t.TempDir())
	eachPackDispatch(t, []string{"--city", f.cityB, "backstage", "hello", "--city", f.cityA, "x"},
		expectPackRun(f.line("b", "", "", "<--city><"+f.cityA+"><x>")))
	eachPackDispatch(t, []string{"--rig=rig-b", "backstage", "hello", "x"},
		expectPackRun(f.line("b", "rig-b", f.rigBRoot, "<x>")))
}

// TestPackCommandFrontScopeAndCallersRig pins what becomes of the rig the
// calling session stands in. It stays with its own city and never reaches a
// script that runs for another one.
func TestPackCommandFrontScopeAndCallersRig(t *testing.T) {
	f := newFrontScopeFixture(t)
	t.Setenv("GC_CITY", f.cityA)
	t.Setenv("GC_CITY_PATH", f.cityA)
	t.Setenv("GC_RIG", "rig-a")
	t.Setenv("GC_RIG_ROOT", f.rigARoot)
	t.Chdir(f.cityA)

	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"no flag", []string{"backstage", "hello"}, f.line("a", "rig-a", f.rigARoot, "")},
		{"own city", []string{"--city", f.cityA, "backstage", "hello"}, f.line("a", "rig-a", f.rigARoot, "")},
		{"other city", []string{"--city", f.cityB, "backstage", "hello"}, f.line("b", "", "", "")},
		{"rig of another city", []string{"--rig", "rig-b", "backstage", "hello"}, f.line("b", "rig-b", f.rigBRoot, "")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eachPackDispatch(t, tc.args, expectPackRun(tc.want))
		})
	}
}

// TestPackCommandScopeBehindReachesTheScript pins that everything behind the
// pack's command belongs to the script, with and without a scope in front.
func TestPackCommandScopeBehindReachesTheScript(t *testing.T) {
	f := newFrontScopeFixture(t)
	f.enterCityA(t)

	for _, tc := range []struct {
		name string
		tail []string
		want string
	}{
		{"city separate", []string{"--city", f.cityA, "x"}, "<--city><" + f.cityA + "><x>"},
		{"city equals", []string{"--city=" + f.cityA}, "<--city=" + f.cityA + ">"},
		{"rig separate", []string{"--rig", "child", "x"}, "<--rig><child><x>"},
		{"rig equals", []string{"--rig=child"}, "<--rig=child>"},
		{"behind a terminator", []string{"--", "--city", f.cityA, "--rig=child", "--help"}, "<--><--city><" + f.cityA + "><--rig=child><--help>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Run("alone", func(t *testing.T) {
				eachPackDispatch(t, append([]string{"backstage", "hello"}, tc.tail...), expectPackRun(f.line("a", "", "", tc.want)))
			})
			t.Run("with a scope in front", func(t *testing.T) {
				args := append([]string{"--city", f.cityB, "--rig=rig-b", "backstage", "hello"}, tc.tail...)
				eachPackDispatch(t, args, expectPackRun(f.line("b", "rig-b", f.rigBRoot, tc.want)))
			})
		})
	}
}

// TestPackCommandUnknownFrontScopeIsOnePlainError pins that a city or a rig gc
// cannot find is named in one line, and that no script runs.
func TestPackCommandUnknownFrontScopeIsOnePlainError(t *testing.T) {
	f := newFrontScopeFixture(t)
	f.enterCityA(t)
	missing := filepath.Join(normalizePathForCompare(t.TempDir()), "missing-city")

	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"city", []string{"--city", missing, "backstage", "hello"}, missing},
		{"city equals", []string{"--city=" + missing, "backstage", "repo", "sync"}, missing},
		{"rig", []string{"--rig", "missing-rig", "backstage", "hello"}, `rig "missing-rig"`},
		{"rig equals", []string{"--rig=missing-rig", "backstage", "repo", "sync"}, `rig "missing-rig"`},
		{"rig beside a known city", []string{"--city", f.cityB, "--rig", "missing-rig", "backstage", "hello"}, `rig "missing-rig"`},
		{"rig of the other city", []string{"--city", f.cityB, "--rig=rig-a", "backstage", "hello"}, `rig "rig-a"`},
		{"unknown city beside a known rig", []string{"--city", missing, "--rig", "rig-b", "backstage", "hello"}, missing},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eachPackDispatch(t, tc.args, func(t *testing.T, code int, stdout, stderr string) {
				if code != 1 || stdout != "" {
					t.Fatalf("code=%d stdout=%q stderr=%q, want exit 1 and no output", code, stdout, stderr)
				}
				if !strings.HasPrefix(stderr, "gc: ") || !strings.Contains(stderr, tc.want) ||
					strings.Contains(stderr, "unknown command") || strings.Count(stderr, "\n") != 1 {
					t.Fatalf("stderr=%q, want one line that names %q", stderr, tc.want)
				}
			})
		})
	}

	// From inside a rig's folder a mistyped name must not pass for a path
	// below it.
	t.Run("rig typed inside a rig folder", func(t *testing.T) {
		t.Chdir(f.rigBRoot)
		eachPackDispatch(t, []string{"--city", f.cityB, "--rig", "missing-rig", "backstage", "hello"}, func(t *testing.T, code int, stdout, stderr string) {
			if code != 1 || stdout != "" || !strings.Contains(stderr, `rig "missing-rig"`) {
				t.Fatalf("code=%d stdout=%q stderr=%q, want the rig refused", code, stdout, stderr)
			}
		})
	})
}

// TestPackCommandHelpWithFrontScope pins that help stays help, in front of and
// behind the pack's name, and that a rig gc cannot find does not spoil it.
func TestPackCommandHelpWithFrontScope(t *testing.T) {
	f := newFrontScopeFixture(t)
	f.enterCityA(t)

	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"behind the command", []string{"--city", f.cityB, "backstage", "hello", "--help"}, "help-of-b"},
		{"behind the command, short", []string{"--rig", "rig-b", "backstage", "hello", "-h"}, "help-of-b"},
		{"behind the pack's name", []string{"--city", f.cityB, "backstage", "--help"}, "Commands from the backstage import"},
		{"in front of the pack's name", []string{"--help", "--city", f.cityB, "backstage", "hello"}, ""},
		{"behind the command, unknown rig", []string{"--city", f.cityB, "--rig", "missing-rig", "backstage", "hello", "--help"}, "help-of-b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eachPackDispatch(t, tc.args, func(t *testing.T, code int, stdout, stderr string) {
				if code != 0 || stdout == "" || strings.Contains(stdout, "ran=") || !strings.Contains(stdout, tc.want) || stderr != "" {
					t.Fatalf("code=%d stdout=%q stderr=%q, want help with %q", code, stdout, stderr, tc.want)
				}
			})
		})
	}
}
