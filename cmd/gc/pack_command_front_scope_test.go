package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/config"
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
	missing := filepath.Join(normalizePathForCompare(t.TempDir()), "missing-city")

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
		{"behind the command, unknown city", []string{"--city", missing, "backstage", "hello", "--help"}, "Usage:"},
		{"in front, unknown city", []string{"--help", "--city", missing, "backstage", "hello"}, "Usage:"},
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

// bindRigs gives city B the rigs it lists, in that order. Each keeps a prefix of
// its own, since names that differ in case alone would share one.
func (f frontScopeFixture) bindRigs(t *testing.T, rigs ...config.Rig) {
	t.Helper()
	toml := "[workspace]\nname = \"city-b\"\n\n[[agent]]\nname = \"mayor\"\n"
	for i, rig := range rigs {
		if err := os.MkdirAll(rig.Path, 0o755); err != nil {
			t.Fatal(err)
		}
		toml += fmt.Sprintf("\n[[rigs]]\nname = %q\npath = %q\nprefix = \"r%d\"\n", rig.Name, rig.Path, i)
	}
	writeRigAnywhereCityToml(t, f.cityB, toml)
	if err := os.WriteFile(filepath.Join(f.cityB, "pack.toml"), []byte("[pack]\nname = \"backstage\"\nschema = 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// expectPackRefusal wants exit 1, no script, and every one of the words on
// stderr. Nothing may call the command unknown or complain of the script's flags.
func expectPackRefusal(words ...string) func(*testing.T, int, string, string) {
	return func(t *testing.T, code int, stdout, stderr string) {
		t.Helper()
		if code != 1 || strings.Contains(stdout, "ran=") {
			t.Fatalf("code=%d stdout=%q stderr=%q, want exit 1 and no script", code, stdout, stderr)
		}
		for _, word := range words {
			if !strings.Contains(stderr, word) {
				t.Fatalf("stderr=%q, want it to name %q", stderr, word)
			}
		}
		for _, wrong := range []string{"unknown", "was not found"} {
			if strings.Contains(stdout+stderr, wrong) {
				t.Fatalf("stdout=%q stderr=%q, want no %q", stdout, stderr, wrong)
			}
		}
	}
}

// TestPackCommandFrontRigIsTheOneNamed pins that the script gets the rig the
// caller named, in whatever order the city lists its rigs.
func TestPackCommandFrontRigIsTheOneNamed(t *testing.T) {
	f := newFrontScopeFixture(t)
	f.enterCityA(t)
	outer := config.Rig{Name: "outer", Path: filepath.Join(f.rigBRoot, "outer")}
	inner := config.Rig{Name: "inner", Path: filepath.Join(outer.Path, "sub", "inner")}
	upper := config.Rig{Name: "Service", Path: filepath.Join(f.rigBRoot, "upper")}
	lower := config.Rig{Name: "service", Path: filepath.Join(f.rigBRoot, "lower")}
	below := filepath.Join(inner.Path, "src", "deep")

	for _, order := range []struct {
		name string
		rigs []config.Rig
	}{
		{"outer and upper case first", []config.Rig{outer, inner, upper, lower}},
		{"inner and lower case first", []config.Rig{lower, upper, inner, outer}},
	} {
		t.Run(order.name, func(t *testing.T) {
			f.bindRigs(t, order.rigs...)
			if err := os.MkdirAll(below, 0o755); err != nil {
				t.Fatal(err)
			}
			for _, tc := range []struct {
				name  string
				value string
				want  config.Rig
			}{
				{"inner folder", inner.Path, inner},
				{"folder below the inner one", below, inner},
				{"outer folder", outer.Path, outer},
				{"folder between the two", filepath.Dir(inner.Path), outer},
				{"exact name, upper case", "Service", upper},
				{"exact name, lower case", "service", lower},
			} {
				t.Run(tc.name, func(t *testing.T) {
					want := expectPackRun(f.line("b", tc.want.Name, tc.want.Path, "<x>"))
					t.Run("rig alone", func(t *testing.T) {
						eachPackDispatch(t, []string{"--rig", tc.value, "backstage", "hello", "x"}, want)
					})
					t.Run("with its city", func(t *testing.T) {
						eachPackDispatch(t, []string{"--city", f.cityB, "--rig", tc.value, "backstage", "hello", "x"}, want)
					})
				})
			}
			t.Run("a name in a third case fits both", func(t *testing.T) {
				eachPackDispatch(t, []string{"--city", f.cityB, "--rig", "SERVICE", "backstage", "hello"},
					expectPackRefusal(`"SERVICE"`, `"Service"`, `"service"`))
			})
		})
	}

	t.Run("one name in another case", func(t *testing.T) {
		f.bindRigs(t, upper)
		eachPackDispatch(t, []string{"--city", f.cityB, "--rig", "service", "backstage", "hello"},
			expectPackRun(f.line("b", upper.Name, upper.Path, "")))
	})

	t.Run("two rigs in one folder", func(t *testing.T) {
		twin := config.Rig{Name: "twin", Path: inner.Path}
		f.bindRigs(t, outer, inner, twin)
		refused := expectPackRefusal(inner.Path, `"inner"`, `"twin"`)
		t.Run("rig alone", func(t *testing.T) {
			eachPackDispatch(t, []string{"--rig", inner.Path, "backstage", "hello"}, refused)
		})
		t.Run("with its city", func(t *testing.T) {
			eachPackDispatch(t, []string{"--city", f.cityB, "--rig", inner.Path, "backstage", "hello"}, refused)
		})
		t.Run("by its name", func(t *testing.T) {
			eachPackDispatch(t, []string{"--city", f.cityB, "--rig", "twin", "backstage", "hello"},
				expectPackRun(f.line("b", twin.Name, twin.Path, "")))
		})
	})
}

// TestPackCommandFrontScopeIsNamed pins GC_FRONT_SCOPE, by which a script tells a
// city or a rig that was named in front from the one it merely stands in.
func TestPackCommandFrontScopeIsNamed(t *testing.T) {
	f := newFrontScopeFixture(t)
	f.enterCityA(t)
	for _, city := range []string{f.cityA, f.cityB} {
		if err := os.WriteFile(filepath.Join(city, "commands", "hello", "run.sh"),
			[]byte("#!/bin/sh\nprintf 'front=<%s>\\n' \"$GC_FRONT_SCOPE\"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	for _, inherited := range []string{"", "city", "rig", "city,rig"} {
		t.Run("called from a script with "+strconv.Quote(inherited), func(t *testing.T) {
			for _, tc := range []struct {
				name string
				args []string
				want string
			}{
				{"none", []string{"backstage", "hello"}, ""},
				{"behind the command", []string{"backstage", "hello", "--city", f.cityB, "--rig=rig-b"}, ""},
				{"city", []string{"--city", f.cityB, "backstage", "hello"}, "city"},
				{"the caller's own city", []string{"--city=" + f.cityA, "backstage", "hello"}, "city"},
				{"rig", []string{"--rig", "rig-b", "backstage", "hello"}, "rig"},
				{"city and rig", []string{"--city", f.cityB, "--rig", "rig-b", "backstage", "hello"}, "city,rig"},
				{"rig and city", []string{"--rig=rig-b", "--city=" + f.cityB, "backstage", "hello"}, "city,rig"},
				{"between the pack's name and the command", []string{"backstage", "--city", f.cityB, "hello"}, "city"},
				{"city in front, rig behind", []string{"--city", f.cityB, "backstage", "hello", "--rig=rig-b"}, "city"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					t.Setenv("GC_FRONT_SCOPE", inherited)
					eachPackDispatch(t, tc.args, expectPackRun("front=<"+tc.want+">\n"))
				})
			}
		})
	}

	// What gc starts beside a pack command, an order's script for one, takes its
	// environment from gc itself.
	t.Run("a built-in command does not pass it on", func(t *testing.T) {
		t.Setenv("GC_FRONT_SCOPE", "city")
		var stdout, stderr bytes.Buffer
		if code := run([]string{"version"}, &stdout, &stderr); code != 0 {
			t.Fatalf("code=%d stderr=%q", code, stderr.String())
		}
		if got := os.Getenv("GC_FRONT_SCOPE"); got != "" {
			t.Fatalf("GC_FRONT_SCOPE=%q for the children of a call without a scope, want none", got)
		}
	})
}

// TestPackCommandFrontCityKeepsOnlyItsOwnRig pins that the caller's rig stays
// with --city alone only where it is shown to be a rig of that city.
func TestPackCommandFrontCityKeepsOnlyItsOwnRig(t *testing.T) {
	f := newFrontScopeFixture(t)
	t.Chdir(t.TempDir())

	for _, tc := range []struct {
		name                  string
		callerCity, rig, root string
		frontCity, label      string
		wantRig, wantRoot     string
	}{
		{"city unknown, other city", "", "rig-a", f.rigARoot, f.cityB, "b", "", ""},
		{"city unknown, the rig's own city", "", "rig-a", f.rigARoot, f.cityA, "a", "rig-a", f.rigARoot},
		{"city unknown, same name in another folder", "", "rig-b", f.rigARoot, f.cityB, "b", "", ""},
		{"city unknown, same folder under another name", "", "rig-a", f.rigBRoot, f.cityB, "b", "", ""},
		{"city unknown, name alone", "", "rig-b", "", f.cityB, "b", "", ""},
		{"city no longer there", filepath.Join(f.cityA, "gone"), "rig-a", f.rigARoot, f.cityB, "b", "", ""},
		{"own city, name alone", f.cityA, "rig-a", "", f.cityA, "a", "rig-a", ""},
		{"own city, a rig it does not have", f.cityB, "rig-a", f.rigARoot, f.cityB, "b", "", ""},
		{"other city, that has the rig too", f.cityA, "rig-b", f.rigBRoot, f.cityB, "b", "", ""},
		{"no rig", "", "", "", f.cityB, "b", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GC_CITY", tc.callerCity)
			t.Setenv("GC_RIG", tc.rig)
			t.Setenv("GC_RIG_ROOT", tc.root)
			eachPackDispatch(t, []string{"--city", tc.frontCity, "backstage", "hello"},
				expectPackRun(f.line(tc.label, tc.wantRig, tc.wantRoot, "")))
		})
	}
}

// TestPackCommandUnknownFrontScopeWithTheScriptsFlags pins that an unknown city
// or rig in front is named whatever flags the script gets behind its command.
func TestPackCommandUnknownFrontScopeWithTheScriptsFlags(t *testing.T) {
	f := newFrontScopeFixture(t)
	missing := filepath.Join(normalizePathForCompare(t.TempDir()), "missing-city")

	for _, where := range []struct {
		name  string
		enter func(*testing.T)
	}{
		{"from city A", f.enterCityA},
		{"from no city", func(t *testing.T) { t.Chdir(t.TempDir()) }},
		{"from a rig's folder", func(t *testing.T) { t.Chdir(f.rigARoot) }},
		// The last place, since it takes the pack out of city A for good.
		{"from a rig's folder of a city without the pack", func(t *testing.T) {
			t.Chdir(f.rigARoot)
			if err := os.RemoveAll(filepath.Join(f.cityA, "commands")); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(where.name, func(t *testing.T) {
			where.enter(t)
			for _, scope := range []struct {
				name string
				args []string
				want string
			}{
				{"city", []string{"--city", missing, "backstage", "hello"}, missing},
				{"rig", []string{"--rig=missing-rig", "backstage", "hello"}, `rig "missing-rig"`},
				{"rig of a known city", []string{"--city", f.cityB, "--rig", "missing-rig", "backstage", "hello"}, `rig "missing-rig"`},
				{"nested command", []string{"--city=" + missing, "backstage", "repo", "sync"}, missing},
				{"between the pack's name and the command", []string{"backstage", "--city", missing, "hello"}, missing},
			} {
				for _, tail := range []struct {
					name string
					args []string
				}{
					{"flag with a value", []string{"--out", "dir"}},
					{"flag with its value joined", []string{"--out=dir", "x"}},
					{"short flag", []string{"-x"}},
					{"json", []string{"--json"}},
					{"json and a flag", []string{"--out", "dir", "--json"}},
					{"a known city", []string{"--city", f.cityB}},
					{"a known rig", []string{"--rig", "rig-b", "--out", "dir"}},
					{"a flag of gc without its value", []string{"--city"}},
					{"a remote city", []string{"--context", "elsewhere"}},
				} {
					t.Run(scope.name+"/"+tail.name, func(t *testing.T) {
						args := append(append([]string(nil), scope.args...), tail.args...)
						eachPackDispatch(t, args, expectPackRefusal(scope.want))
					})
				}
			}
		})
	}
}

// TestPackCommandJSONFailureNamesWhatIsWrong pins the JSON failure on stdout: an
// unknown city or rig in front is named, and a word that is no pack's name is
// still the fault when only the flags behind it name an unknown scope.
func TestPackCommandJSONFailureNamesWhatIsWrong(t *testing.T) {
	f := newFrontScopeFixture(t)
	f.enterCityA(t)
	missing := filepath.Join(normalizePathForCompare(t.TempDir()), "missing-city")

	for _, tc := range []struct {
		name string
		args []string
		code string
		word string
	}{
		{"unknown city", []string{"--city", missing, "backstage", "hello", "--json"}, "json_scope_not_found", missing},
		{"unknown rig", []string{"--rig", "missing-rig", "backstage", "hello", "--json"}, "json_scope_not_found", "missing-rig"},
		{"unknown city, schema", []string{"--city", missing, "backstage", "hello", "--json-schema"}, "json_scope_not_found", missing},
		{"unknown city between", []string{"backstage", "--city", missing, "hello", "--json"}, "json_scope_not_found", missing},
		{"unknown city behind a mistyped name", []string{"backstag", "--city", missing, "hello", "--json"}, "json_scope_not_found", missing},
		{"mistyped name", []string{"backstag", "hello", "--rig", "child", "--json"}, "json_command_not_found", "backstag hello"},
		{"mistyped name in a known city", []string{"--city", f.cityB, "backstag", "hello", "--city", "child", "--json"}, "json_command_not_found", "backstag hello"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eachPackDispatch(t, tc.args, func(t *testing.T, code int, stdout, stderr string) {
				var failure jsonSchemaErrorPayload
				if err := json.Unmarshal([]byte(stdout), &failure); err != nil {
					t.Fatalf("stdout=%q stderr=%q: %v", stdout, stderr, err)
				}
				if code != 1 || failure.Error.Code != tc.code || !strings.Contains(failure.Error.Message, tc.word) {
					t.Fatalf("code=%d stdout=%q, want exit 1 and %s with %q", code, stdout, tc.code, tc.word)
				}
			})
		})
	}
}
