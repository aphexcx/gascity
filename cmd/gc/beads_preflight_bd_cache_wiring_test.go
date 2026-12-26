package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads/beadstest"
	"github.com/gastownhall/gascity/internal/beads/contract"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/fsys"
)

// A long-lived gc process opens a scope's store again and again, building a
// fresh production preflight checker each time, while the bd binary, the city
// config and the scope's files move under it. Whatever the checker keeps
// between opens, each open must answer as an uncached run would: bd context
// is read again after any move, and the verdict and the bd-derived details
// match a checker that reads bd fresh.
//
// The scope is a rig with an endpoint of its own: its store runner execs the
// city's [workspace.env] BD_BIN while the ambient PATH holds a different bd,
// which is the pairing where a key read off the wrong binary misses a move.
func TestPreflightCheckAnswersAsUncachedAcrossRunnerInputMoves(t *testing.T) {
	for _, tc := range []struct {
		name string
		move func(t *testing.T, w *preflightWiringCity)
	}{
		{name: "pinned BD_BIN upgraded in place", move: func(t *testing.T, w *preflightWiringCity) {
			w.writeBD(t, w.pinned, "1.3.0", "embedded")
		}},
		{name: "city.toml repoints BD_BIN", move: func(t *testing.T, w *preflightWiringCity) {
			other := filepath.Join(t.TempDir(), "bd")
			w.writeBD(t, other, "1.3.0", "embedded")
			w.writeCityTOML(t, other, "dolt")
		}},
		{name: "city [beads].backend flips to doltlite", move: func(t *testing.T, w *preflightWiringCity) {
			w.writeCityTOML(t, w.pinned, "doltlite")
		}},
		{name: "city scope-ownership journal changes", move: func(t *testing.T, w *preflightWiringCity) {
			w.writeFile(t, filepath.Join(w.city, ".gc", scopeOwnershipFile),
				fmt.Sprintf(`{"version":1,"scopes":{%q:{"scope_path":%q,"lifecycle_owner":"provider","state":"ready"}}}`, "path:"+w.rig, w.rig))
			if _, ok, err := loadProviderScopeOwnershipJournal(w.city); err != nil || !ok {
				t.Fatalf("load ownership journal: found %t, err %v", ok, err)
			}
		}},
		{name: "rig proxied_server_client_info.json appears", move: func(t *testing.T, w *preflightWiringCity) {
			w.writeFile(t, filepath.Join(w.rig, ".beads", "proxied_server_client_info.json"), `{"proxy_port":4711}`)
		}},
		{name: "rig metadata.json changes", move: func(t *testing.T, w *preflightWiringCity) {
			w.writeFile(t, filepath.Join(w.rig, ".beads", "metadata.json"), `{"backend":"dolt","dolt_mode":"embedded"}`)
		}},
		{name: "rig config.yaml changes", move: func(t *testing.T, w *preflightWiringCity) {
			w.writeFile(t, filepath.Join(w.rig, ".beads", "config.yaml"),
				"gc.endpoint_origin: explicit\ngc.endpoint_status: verified\ndolt.host: db2.example.test\ndolt.port: 3309\ndolt.auto-start: false\n")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newPreflightWiringCity(t)
			provider := rawBeadsProviderForScope(w.rig, w.city)

			if _, err := newBeadsPreflightChecker(w.city, provider).Check(w.rig); err != nil {
				t.Fatalf("Check before the move: %v", err)
			}
			tc.move(t, w)

			before := w.contextRuns(t)
			got, err := newBeadsPreflightChecker(w.city, rawBeadsProviderForScope(w.rig, w.city)).Check(w.rig)
			if err != nil {
				t.Fatalf("Check after the move: %v", err)
			}
			if after := w.contextRuns(t); after <= before {
				t.Errorf("the open after the move ran bd context %d times, want it read again", after-before)
			}
			want := uncachedPreflightCheck(t, w.city, rawBeadsProviderForScope(w.rig, w.city), w.rig)
			if diff := preflightBDAnswerDiff(got, want); diff != "" {
				t.Errorf("after the move the open answered differently from an uncached run:\n%s", diff)
			}
		})
	}
}

func workspacePathTOML(path string) string {
	return "[workspace]\nname = \"wiring\"\n[workspace.env]\nPATH = " + strconv.Quote(path) + "\n[beads]\nprovider = \"bd\"\n"
}

// A proxied rig has a separate cached projection, but inherits the city's bd.
func TestProxiedRigRuntimeEnvRefreshesBDPin(t *testing.T) {
	w := newPreflightWiringCity(t)
	t.Cleanup(func() { forgetProxiedScopeRuntimeEnv(w.city) })
	first := t.TempDir()
	// Installing bd must advance the directory mtime even on a coarse clock.
	past := time.Unix(1700000000, 0)
	if err := os.Chtimes(first, past, past); err != nil {
		t.Fatal(err)
	}
	path := first + string(os.PathListSeparator) + filepath.Dir(w.pinned)
	w.writeFile(t, filepath.Join(w.city, "city.toml"), workspacePathTOML(path))
	stamp := proxiedScopeRuntimeEnvStamp(w.city, w.rig)
	cfg, err := (bdEnvOptions{}).pinConfig(w.city)
	if err != nil {
		t.Fatal(err)
	}
	var pin proxiedBDPin
	seed := map[string]string{}
	if err := pin.resolve(cfg, false, seed); err != nil {
		t.Fatal(err)
	}
	if got := seed["BD_BIN"]; got != w.pinned {
		t.Fatalf("initial rig BD_BIN = %q, want %q", got, w.pinned)
	}
	pin.remember(w.city, w.rig, stamp, seed)
	next := filepath.Join(first, "bd")
	w.writeBD(t, next, beadstest.NewerSeriesBDVersion(), "proxied-server")
	env, err := bdRuntimeEnvForRigWithError(w.city, nil, w.rig)
	if err != nil {
		t.Fatal(err)
	}
	if got := env["BD_BIN"]; got != next {
		t.Fatalf("cached rig BD_BIN = %q, want %q", got, next)
	}
}

// A proxied city's environment may outlive the executable selected by PATH.
// A later config refresh must never uncover a stale version under the new key.
func TestPreflightCheckFollowsProxiedBDUpgrade(t *testing.T) {
	linked, newer := beadstest.LinkedSeriesBDVersion(), beadstest.NewerSeriesBDVersion()
	for _, tc := range []struct {
		name             string
		ambient, inPlace bool
	}{
		{name: "earlier PATH directory"},
		{name: "initially empty workspace PATH", ambient: true},
		{name: "same size and mtime", inPlace: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newPreflightWiringCity(t)
			t.Cleanup(func() { forgetProxiedScopeRuntimeEnv(w.city) })
			w.writeFile(t, filepath.Join(w.city, ".beads", "metadata.json"),
				`{"database":"dolt","backend":"dolt","dolt_mode":"proxied-server","dolt_database":"hq","project_id":"wiring"}`)
			state := desiredCityDoltConfigState(w.city, config.DoltConfig{}, "hq")
			if err := ensureCanonicalScopeConfigState(fsys.OSFS{}, w.city, state); err != nil {
				t.Fatal(err)
			}
			first := t.TempDir()
			next := filepath.Join(first, "bd")
			path, old := first, w.ambient
			if tc.inPlace {
				old = next
			} else if !tc.ambient {
				path += string(os.PathListSeparator) + filepath.Dir(w.pinned)
				old = w.pinned
			}
			w.writeBD(t, old, linked, "proxied-server")
			info, err := os.Stat(old)
			if err != nil {
				t.Fatal(err)
			}
			body := workspacePathTOML(path)
			cityTOML := filepath.Join(w.city, "city.toml")
			w.writeFile(t, cityTOML, body)
			check := func() contract.PreflightResult {
				t.Helper()
				result, err := newBeadsPreflightChecker(w.city, "bd").Check(w.city)
				if err != nil {
					t.Fatal(err)
				}
				return result
			}
			// Proxied schema admission can degrade the overall verdict even
			// when the version gate passes. Use the uncached verdict as baseline.
			before := check()
			baseline := uncachedPreflightCheck(t, w.city, "bd", w.city)
			requireBDSeries(t, before, baseline.Verdict, contract.PreflightCheckPass, linked)
			w.writeBD(t, next, newer, "proxied-server")
			if tc.inPlace {
				if err := os.Chtimes(next, info.ModTime(), info.ModTime()); err != nil {
					t.Fatal(err)
				}
				updated, err := os.Stat(next)
				if err != nil {
					t.Fatal(err)
				}
				if updated.Size() != info.Size() || !updated.ModTime().Equal(info.ModTime()) {
					t.Fatal("in-place upgrade did not preserve size and mtime")
				}
			}
			afterInstall := check()
			w.writeFile(t, cityTOML, body+"\n# refresh\n")
			got := check()
			want := uncachedPreflightCheck(t, w.city, "bd", w.city)
			requireBDSeries(t, want, contract.PreflightVerdictBlocked, contract.PreflightCheckFail, newer)
			if diff := preflightBDAnswerDiff(got, want); diff != "" {
				t.Errorf("after config refresh:\n%s", diff)
			}
			requireBDSeries(t, afterInstall, contract.PreflightVerdictBlocked, contract.PreflightCheckFail, newer)
		})
	}
}

func requireBDSeries(t *testing.T, result contract.PreflightResult, verdict contract.PreflightVerdict, state contract.PreflightCheckState, version string) {
	t.Helper()
	for _, check := range result.Checks {
		if check.ID != contract.PreflightCheckBDSeries {
			continue
		}
		if result.Verdict != verdict || check.State != state || check.Details.BDVersion != version {
			t.Fatalf("got %s, bd_series %s, version %q; want %s, %s, %q", result.Verdict, check.State, check.Details.BDVersion, verdict, state, version)
		}
		return
	}
	t.Fatal("missing bd_series check")
}

// preflightWiringCity is a city pinning its own bd through [workspace.env]
// BD_BIN, with a different bd on the ambient PATH, and one rig with an
// endpoint of its own. Every fake bd appends its arguments to one log.
type preflightWiringCity struct {
	city, rig       string
	pinned, ambient string
	log             string
}

func newPreflightWiringCity(t *testing.T) *preflightWiringCity {
	t.Helper()
	w := &preflightWiringCity{
		city:    t.TempDir(),
		pinned:  filepath.Join(t.TempDir(), "bd"),
		ambient: filepath.Join(t.TempDir(), "bd"),
		log:     filepath.Join(t.TempDir(), "bd-calls.log"),
	}
	w.writeBD(t, w.pinned, "1.3.2", "server")
	w.writeBD(t, w.ambient, "1.3.2", "server")
	t.Setenv("PATH", filepath.Dir(w.ambient)+string(os.PathListSeparator)+os.Getenv("PATH"))
	w.writeCityTOML(t, w.pinned, "dolt")
	w.writeFile(t, filepath.Join(w.city, ".beads", "metadata.json"), `{"backend":"dolt"}`)
	w.writeFile(t, filepath.Join(w.city, ".gc", scopeOwnershipFile), `{"version":1,"scopes":{}}`)

	w.rig = filepath.Join(w.city, "rigs", "ext")
	if err := os.MkdirAll(filepath.Join(w.rig, ".beads"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := ensureCanonicalScopeMetadata(fsys.OSFS{}, w.rig, "ext", "server", false); err != nil {
		t.Fatal(err)
	}
	if err := normalizeScopeDoltConfig(w.rig, contract.ConfigState{
		IssuePrefix:    "ext",
		EndpointOrigin: contract.EndpointOriginExplicit,
		EndpointStatus: contract.EndpointStatusVerified,
		DoltMode:       "server",
		DoltHost:       "db.example.test",
		DoltPort:       "3308",
	}); err != nil {
		t.Fatal(err)
	}
	return w
}

// writeBD writes a fake bd at path answering version and context with the
// given version and dolt mode. Its context answer echoes the backend and the
// proxied switch gc projects into its environment, so a projection change
// shows in the answer.
func (w *preflightWiringCity) writeBD(t *testing.T, path, version, mode string) {
	t.Helper()
	// Keep script size fixed across release numbers of different lengths.
	script := "#!/bin/sh\n" +
		fmt.Sprintf("version=%-32q\n", version) +
		"printf '%s\\n' \"$*\" >> " + strconv.Quote(w.log) + "\n" +
		"case \"$1\" in\n" +
		"version) echo \"bd version $version (fake)\" ;;\n" +
		"context)\n" +
		"  backend=\"${BEADS_BACKEND:-dolt}\"\n" +
		"  mode=\"" + mode + "\"\n" +
		"  if [ \"${BEADS_DOLT_PROXIED_SERVER:-}\" = \"1\" ]; then mode=\"proxied-server\"; fi\n" +
		"  printf '{\"backend\":\"%s\",\"dolt_mode\":\"%s\",\"bd_version\":\"%s\",\"schema_version\":1}\\n' \"$backend\" \"$mode\" \"$version\" ;;\n" +
		"*) exit 0 ;;\n" +
		"esac\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake bd: %v", err)
	}
}

func (w *preflightWiringCity) writeCityTOML(t *testing.T, bdBin, backend string) {
	t.Helper()
	body := "[workspace]\nname = \"wiring\"\n\n[workspace.env]\nBD_BIN = " + strconv.Quote(bdBin) +
		"\n\n[beads]\nprovider = \"bd\"\nbackend = " + strconv.Quote(backend) + "\n"
	w.writeFile(t, filepath.Join(w.city, "city.toml"), body)
}

func (w *preflightWiringCity) writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// contextRuns counts the bd context invocations any fake bd has logged.
func (w *preflightWiringCity) contextRuns(t *testing.T) int {
	t.Helper()
	data, err := os.ReadFile(w.log)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "context") {
			n++
		}
	}
	return n
}

// uncachedPreflightCheck runs the production checker with both bd readers
// replaced by direct runs through the same city runner, keeping nothing.
func uncachedPreflightCheck(t *testing.T, cityPath, provider, scope string) contract.PreflightResult {
	t.Helper()
	checker := newBeadsPreflightChecker(cityPath, provider)
	checker.BDVersion = preflightBDVersionReaderWith(bdCommandRunnerForCity(cityPath), cityPath)
	checker.BDContext = func(scope string) (contract.PreflightBDContext, error) {
		out, err := bdCommandRunnerForCity(cityPath)(scope, "bd", "context", "--json")
		if err != nil {
			return contract.PreflightBDContext{}, err
		}
		return parsePreflightBDContext(out)
	}
	result, err := checker.Check(scope)
	if err != nil {
		t.Fatalf("uncached Check: %v", err)
	}
	return result
}

// preflightBDAnswerDiff compares the verdict and, per check, the state and
// the bd-derived details. Summaries are left out: some carry dial errors.
func preflightBDAnswerDiff(got, want contract.PreflightResult) string {
	var diff strings.Builder
	if got.Verdict != want.Verdict {
		fmt.Fprintf(&diff, "verdict: got %s, want %s\n", got.Verdict, want.Verdict)
	}
	wantByID := map[contract.PreflightCheckID]contract.PreflightCheckResult{}
	for _, check := range want.Checks {
		wantByID[check.ID] = check
	}
	for _, check := range got.Checks {
		w := wantByID[check.ID]
		if check.State != w.State ||
			check.Details.BDVersion != w.Details.BDVersion ||
			check.Details.BDContextBackend != w.Details.BDContextBackend ||
			check.Details.BDContextDoltMode != w.Details.BDContextDoltMode {
			fmt.Fprintf(&diff, "%s: got (%s, version %q, backend %q, mode %q), want (%s, version %q, backend %q, mode %q)\n",
				check.ID, check.State, check.Details.BDVersion, check.Details.BDContextBackend, check.Details.BDContextDoltMode,
				w.State, w.Details.BDVersion, w.Details.BDContextBackend, w.Details.BDContextDoltMode)
		}
	}
	return diff.String()
}
