package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/fsys"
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

// twinPackWarning is one warning kind the config loader can draw from an
// imported pack. Both a standing pack already imported by the city and a twin
// pack added later produce it; the add must see the twin pack's warning as new
// rather than merging it into the standing copy.
type twinPackWarning struct {
	name string
	// setupCity optionally prepares city-side prerequisites (e.g., a city-local
	// agent for shadow conflicts).
	setupCity func(f *gateFixture)
	// makePack creates a pack named name that draws this warning and returns
	// its directory.
	makePack func(f *gateFixture, name string) string
	// fatal reports whether reloadcheck.SplitStrictWarnings treats the warning
	// as fatal (refuses with and without --no-new-warnings) vs non-fatal
	// (installs without the flag, refuses under --no-new-warnings).
	fatal bool
	// expectPackPathInStderr, when true, asserts that stderr on refusal names
	// the twin pack's pack.toml path.
	expectPackPathInStderr bool
}

func agentDefaultsImportPack(f *gateFixture, name, defaultsTOML string) string {
	f.t.Helper()
	sub := f.localPack(name+"-sub", map[string]string{
		"agents/w/agent.toml": "start_command = \"true\"\n",
	})
	return f.localPack(name, map[string]string{
		"pack.toml": fmt.Sprintf(
			"[pack]\nname = %q\nschema = 2\n\n[agent_defaults]\n%s\n\n[imports.sub]\nsource = %q\n",
			name, defaultsTOML, sub,
		),
	})
}

func twinPackWarnings() []twinPackWarning {
	return []twinPackWarning{
		{
			name: "agent_defaults provider unused by pack imports",
			makePack: func(f *gateFixture, name string) string {
				return agentDefaultsImportPack(f, name, `provider = "claude"`)
			},
			fatal:                  true,
			expectPackPathInStderr: true,
		},
		{
			name: "agent_defaults default_sling_formula unused by pack imports",
			makePack: func(f *gateFixture, name string) string {
				return agentDefaultsImportPack(f, name, `default_sling_formula = "mol-work"`)
			},
			fatal:                  true,
			expectPackPathInStderr: true,
		},
		{
			name: "agent_defaults append_fragments unused by pack imports",
			makePack: func(f *gateFixture, name string) string {
				return agentDefaultsImportPack(f, name, `append_fragments = ["style"]`)
			},
			fatal:                  true,
			expectPackPathInStderr: true,
		},
		{
			name: "pack specialized undecoded agent_defaults.scope",
			makePack: func(f *gateFixture, name string) string {
				return f.localPack(name, map[string]string{
					"pack.toml": fmt.Sprintf("[pack]\nname = %q\nschema = 2\n\n[agent_defaults]\nscope = \"city\"\n", name),
				})
			},
			fatal:                  true,
			expectPackPathInStderr: true,
		},
		{
			name: "pack specialized undecoded agent_defaults.install_agent_hooks",
			makePack: func(f *gateFixture, name string) string {
				return f.localPack(name, map[string]string{
					"pack.toml": fmt.Sprintf("[pack]\nname = %q\nschema = 2\n\n[agent_defaults]\ninstall_agent_hooks = [\"claude\"]\n", name),
				})
			},
			fatal:                  true,
			expectPackPathInStderr: true,
		},
		{
			name: "agent invalid duration",
			makePack: func(f *gateFixture, name string) string {
				return f.localPack(name, map[string]string{
					"agents/w/agent.toml": "start_command = \"true\"\nidle_timeout = \"nonsense\"\n",
				})
			},
			fatal: true,
		},
		{
			name: "agent invalid session transport",
			makePack: func(f *gateFixture, name string) string {
				return f.localPack(name, map[string]string{
					"agents/w/agent.toml": "start_command = \"true\"\nsession = \"bogus\"\n",
				})
			},
			fatal: true,
		},
		{
			name: "agent namepool on unlimited pool",
			makePack: func(f *gateFixture, name string) string {
				return f.localPack(name, map[string]string{
					"agents/w/agent.toml": "start_command = \"true\"\nnamepool = \"names.txt\"\nmax_active_sessions = -1\n",
				})
			},
			fatal: true,
		},
		{
			name: "disabled named session missing backing template",
			makePack: func(f *gateFixture, name string) string {
				return f.localPack(name, map[string]string{
					"pack.toml": fmt.Sprintf("[pack]\nname = %q\nschema = 2\n\n[[named_session]]\nname = \"ns\"\ntemplate = \"missing\"\n", name),
				})
			},
			fatal: true,
		},
		{
			name: "public webhook capped to tenant",
			makePack: func(f *gateFixture, name string) string {
				return f.localPack(name, map[string]string{
					"pack.toml": fmt.Sprintf(
						"[pack]\nname = %q\nschema = 2\n\n[[webhook]]\nname = \"hook-%s\"\n\n[webhook.publication]\nvisibility = \"public\"\nhostname = \"hooks\"\n\n[webhook.verify]\nscheme = \"github-hmac-sha256\"\nsecret_env = \"GC_WEBHOOK_SECRET\"\n\n[[webhook.rule]]\nevent = \"pull_request\"\norder = \"check\"\n",
						name, name,
					),
				})
			},
			fatal: true,
		},
		{
			name: "provider invalid prompt_mode",
			makePack: func(f *gateFixture, name string) string {
				return f.localPack(name, map[string]string{
					"pack.toml": fmt.Sprintf("[pack]\nname = %q\nschema = 2\n\n[providers.prov-%s]\ncommand = \"true\"\nprompt_mode = \"bogus\"\n", name, name),
				})
			},
			fatal: true,
		},
		{
			name: "provider legacy auto-inheritance",
			makePack: func(f *gateFixture, name string) string {
				return f.localPack(name, map[string]string{
					"pack.toml": fmt.Sprintf("[pack]\nname = %q\nschema = 2\n\n[providers.prov-%s]\ncommand = \"claude\"\n", name, name),
				})
			},
			fatal: true,
		},
		{
			name: "city agent shadows imported agent",
			setupCity: func(f *gateFixture) {
				f.write(filepath.Join(f.city, "agents", "w", "agent.toml"), "start_command = \"true\"\n")
			},
			makePack: func(f *gateFixture, name string) string {
				return f.localPack(name, map[string]string{
					"agents/w/agent.toml": "start_command = \"true\"\n",
				})
			},
			fatal: true,
		},
		{
			name: "non-fatal idle_timeout masks sleep_after_idle",
			makePack: func(f *gateFixture, name string) string {
				return f.localPack(name, map[string]string{
					"agents/w/agent.toml": "start_command = \"true\"\nidle_timeout = \"5m\"\nsleep_after_idle = \"10m\"\n",
				})
			},
			fatal: false,
		},
		{
			name: "non-fatal always named_session with fresh wake_mode",
			makePack: func(f *gateFixture, name string) string {
				return f.localPack(name, map[string]string{
					"pack.toml":           fmt.Sprintf("[pack]\nname = %q\nschema = 2\n\n[[named_session]]\nname = \"ns\"\ntemplate = \"w\"\nmode = \"always\"\n", name),
					"agents/w/agent.toml": "start_command = \"true\"\nwake_mode = \"fresh\"\n",
				})
			},
			fatal: false,
		},
	}
}

// Class test for R2-1: for each warning the loader can draw from a pack, a
// city that already carries that warning from one imported pack still refuses
// a twin pack that brings it again (fatal-kind always; non-fatal under
// --no-new-warnings). De-duplicated pack warnings must name their pack's file
// path so the loader never merges a new pack's warning into a standing copy.
func TestImportAddGateTwinPackWarningsAreNotMaskedByStandingOnes(t *testing.T) {
	for _, tc := range twinPackWarnings() {
		for _, flags := range [][]string{nil, {"--no-new-warnings"}} {
			t.Run(fmt.Sprintf("%s/flags=%v", tc.name, flags), func(t *testing.T) {
				f := newGateFixture(t)
				if tc.setupCity != nil {
					tc.setupCity(f)
				}
				first := tc.makePack(f, "firstdef")
				f.write(filepath.Join(f.city, "pack.toml"), fmt.Sprintf("[pack]\nname = \"gate\"\nschema = 2\n\n[imports.firstdef]\nsource = %q\n", first))
				_, prov, err := config.LoadWithIncludes(fsys.OSFS{}, filepath.Join(f.city, "city.toml"))
				if err != nil {
					t.Fatalf("fixture: city with firstdef failed to load: %v", err)
				}
				if len(prov.Warnings) == 0 {
					t.Fatalf("fixture: city with firstdef emitted no warning; case does not exercise warning masking")
				}

				second := tc.makePack(f, "seconddef")
				before := f.snapshot()
				r := f.add(append([]string{second}, flags...)...)

				wantRefuse := tc.fatal || len(flags) > 0
				if !wantRefuse {
					requireGateExit(t, r, gateExitInstalled)
					if _, ok := f.readImports()["seconddef"]; !ok {
						t.Fatalf("imports = %#v, want seconddef\n%s", f.readImports(), r)
					}
					return
				}
				requireGateExit(t, r, gateExitDoesNotLoad)
				f.assertUnchanged(before)
				if tc.expectPackPathInStderr {
					wantPath := filepath.Join(second, "pack.toml")
					if !strings.Contains(r.stderr, wantPath) {
						t.Fatalf("stderr does not name twin pack path %q:\n%s", wantPath, r)
					}
				}
			})
		}
	}
}

// Rig-scoped variant of R2-1: a twin pack carrying an unused [agent_defaults]
// warning added to a rig is still refused when the city already carries the
// same warning from another pack.
func TestImportAddGateRigScopedTwinPackAgentDefaultsRefuses(t *testing.T) {
	for _, flags := range [][]string{nil, {"--no-new-warnings"}} {
		t.Run(fmt.Sprintf("flags=%v", flags), func(t *testing.T) {
			f := newGateFixture(t)
			f.write(filepath.Join(f.city, "city.toml"), "[workspace]\n\n[[rigs]]\nname = \"r\"\n")
			f.write(filepath.Join(f.city, ".gc", "site.toml"), "workspace_name = \"gate\"\n\n[[rig]]\nname = \"r\"\npath = \"./r\"\n")
			if err := os.MkdirAll(filepath.Join(f.city, "r"), 0o755); err != nil {
				t.Fatal(err)
			}
			first := agentDefaultsImportPack(f, "firstdef", `provider = "claude"`)
			f.write(filepath.Join(f.city, "pack.toml"), fmt.Sprintf("[pack]\nname = \"gate\"\nschema = 2\n\n[imports.firstdef]\nsource = %q\n", first))
			second := agentDefaultsImportPack(f, "seconddef", `provider = "claude"`)

			before := f.snapshot()
			prevRig, prevCity := rigFlag, cityFlag
			t.Cleanup(func() { rigFlag, cityFlag = prevRig, prevCity })
			cityFlag, rigFlag = f.city, "r"
			var stdout, stderr bytes.Buffer
			cmd := newImportCmd(&stdout, &stderr)
			cmd.SilenceUsage, cmd.SilenceErrors = true, true
			cmd.SetArgs(append([]string{"add", second}, flags...))
			err := cmd.Execute()
			r := gateRun{code: commandExitCode(err), stdout: stdout.String(), stderr: stderr.String()}
			requireGateExit(t, r, gateExitDoesNotLoad)
			f.assertUnchanged(before)
			wantPath := filepath.Join(second, "pack.toml")
			if !strings.Contains(r.stderr, wantPath) {
				t.Fatalf("stderr does not name twin pack path %q:\n%s", wantPath, r)
			}
		})
	}
}
