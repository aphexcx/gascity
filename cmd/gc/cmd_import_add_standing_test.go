package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The add judges what the import changes, not the whole city. A fault the
// city already carries is the city's: it is never charged to a clean pack as
// does-not-load or changes-other-packs. A fault a running city tolerates (a
// supervisor's reload is not strict) lets the clean pack install; a fault the
// city's own reload refuses ends with the city's own result, failed.

// standingFault is one fault a city carries before the add.
type standingFault struct {
	name string
	// plant writes the fault into the fixture city.
	plant func(f *gateFixture)
	// want is the add's exit code for a clean pack on that city.
	want int
}

func standingFaults() []standingFault {
	return []standingFault{
		{
			name: "fatal-kind warning from an imported pack",
			plant: func(f *gateFixture) {
				bad := f.localPack("baddur", map[string]string{
					"agents/w/agent.toml": "start_command = \"true\"\nidle_timeout = \"nonsense\"\n",
				})
				f.write(filepath.Join(f.city, "pack.toml"), fmt.Sprintf("[pack]\nname = \"gate\"\nschema = 2\n\n[imports.baddur]\nsource = %q\n", bad))
			},
			want: gateExitInstalled,
		},
		{
			name: "rig declared with no path binding",
			plant: func(f *gateFixture) {
				f.write(filepath.Join(f.city, "city.toml"), "[workspace]\n\n[[rigs]]\nname = \"r\"\n")
			},
			want: gateExitInstalled,
		},
		{
			name: "reload check the city's own files fail",
			plant: func(f *gateFixture) {
				a := f.localPack("svca", map[string]string{"pack.toml": "[pack]\nname = \"svca\"\nschema = 2\n\n" + serviceTOML()})
				b := f.localPack("svcb", map[string]string{"pack.toml": "[pack]\nname = \"svcb\"\nschema = 2\n\n" + serviceTOML()})
				f.write(filepath.Join(f.city, "pack.toml"), fmt.Sprintf("[pack]\nname = \"gate\"\nschema = 2\n\n[imports.svca]\nsource = %q\n\n[imports.svcb]\nsource = %q\n", a, b))
			},
			want: gateExitFailed,
		},
		{
			name: "bundled import with no packs.lock entry",
			plant: func(f *gateFixture) {
				f.write(filepath.Join(f.city, "pack.toml"), "[pack]\nname = \"gate\"\nschema = 2\n"+builtinImportsTOML("core", "bd"))
			},
			want: gateExitInstalled,
		},
	}
}

func TestImportAddGateStandingCityFaultsAreNotChargedToThePack(t *testing.T) {
	for _, fault := range standingFaults() {
		for _, flags := range [][]string{nil, {"--no-new-warnings"}} {
			t.Run(fmt.Sprintf("%s/flags=%v", fault.name, flags), func(t *testing.T) {
				f := newGateFixture(t)
				fault.plant(f)
				clean := f.localPack("clean", nil)

				before := f.snapshot()
				r := f.add(append([]string{clean}, flags...)...)
				if r.code == gateExitDoesNotLoad || r.code == gateExitChangesOtherPacks {
					t.Fatalf("a fault the city already carries was charged to the pack:\n%s", r)
				}
				requireGateExit(t, r, fault.want)
				if fault.want != gateExitInstalled {
					f.assertUnchanged(before)
					return
				}
				if _, ok := f.readImports()["clean"]; !ok {
					t.Fatalf("imports = %#v, want clean\n%s", f.readImports(), r)
				}
			})
		}
	}
}

// A fatal-kind warning the pack brings still refuses, with or without the
// flag, on a city that already carries one of the same kind.
func TestImportAddGateFatalWarningFromThePackRefusesBesideAStandingOne(t *testing.T) {
	agent := map[string]string{"agents/w/agent.toml": "start_command = \"true\"\nidle_timeout = \"nonsense\"\n"}
	for _, flags := range [][]string{nil, {"--no-new-warnings"}} {
		t.Run(fmt.Sprintf("flags=%v", flags), func(t *testing.T) {
			f := newGateFixture(t)
			first := f.localPack("first", agent)
			f.write(filepath.Join(f.city, "pack.toml"), fmt.Sprintf("[pack]\nname = \"gate\"\nschema = 2\n\n[imports.first]\nsource = %q\n", first))
			second := f.localPack("second", agent)

			before := f.snapshot()
			r := f.add(append([]string{second}, flags...)...)
			requireGateExit(t, r, gateExitDoesNotLoad)
			f.assertUnchanged(before)
		})
	}
}

// A rig-scoped add on a rig with no site binding at all (no .gc folder) stages
// the binding writer's removal of an absent site.toml, which it forgives, and
// installs as it did before the add loaded first. The unbound rig's warning is
// the city's, not the pack's.
func TestImportAddGateRigScopedAddOnARigWithNoSiteBindingInstalls(t *testing.T) {
	f := newGateFixture(t)
	f.write(filepath.Join(f.city, "city.toml"), "[workspace]\nname = \"gate\"\n\n[[rigs]]\nname = \"r\"\n")
	if err := os.RemoveAll(filepath.Join(f.city, ".gc")); err != nil {
		t.Fatal(err)
	}
	clean := f.localPack("clean", nil)

	prevRig := rigFlag
	t.Cleanup(func() { rigFlag = prevRig })
	prevCity := cityFlag
	cityFlag, rigFlag = f.city, "r"
	var stdout, stderr bytes.Buffer
	cmd := newImportCmd(&stdout, &stderr)
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	cmd.SetArgs([]string{"add", clean})
	err := cmd.Execute()
	cityFlag = prevCity
	r := gateRun{code: commandExitCode(err), stdout: stdout.String(), stderr: stderr.String()}
	requireGateExit(t, r, gateExitInstalled)
	data, readErr := os.ReadFile(filepath.Join(f.city, "city.toml"))
	if readErr != nil {
		t.Fatal(readErr)
	}
	if !strings.Contains(string(data), "clean") {
		t.Fatalf("city.toml has no rig import of clean:\n%s", data)
	}
}
