package main

import (
	"bytes"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/importsvc"
	"github.com/gastownhall/gascity/internal/reloadcheck"
)

// naiveFS reads and writes the real disk but is not the OS file system type,
// as a plain overlay would be if the loader treated it as a test fake.
type naiveFS struct{ fsys.OSFS }

func agentNames(cfg *config.City) []string {
	var names []string
	for _, a := range cfg.Agents {
		names = append(names, a.QualifiedName())
	}
	return names
}

// TESTS 2: on an unchanged city the add's in-memory load composes the same
// configuration, with the same warnings, as the running city's reload.
func TestImportAddLoadMatchesTheReloadOnAnUnchangedCity(t *testing.T) {
	f := newGateFixture(t)
	writeBuiltinImportsFixture(t, f.city, "core")
	remote, _ := f.gitPack("remote", map[string]string{"agents/r/agent.toml": "start_command = \"true\"\n"})
	requireGateExit(t, f.add(remote, "--version", "^1.0"), gateExitInstalled)
	local := f.localPack("local", map[string]string{
		"agents/w/agent.toml": "start_command = \"true\"\nidle_timeout = \"5m\"\nsleep_after_idle = \"10m\"\n",
	})
	requireGateExit(t, f.add(local), gateExitInstalled)

	reloaded, err := tryReloadConfig(filepath.Join(f.city, "city.toml"), "gate", f.city)
	if err != nil {
		t.Fatalf("tryReloadConfig: %v", err)
	}
	cfg, warnings, err := importAddLoadCity(fsys.NewOverlay(fsys.OSFS{}), f.city)
	if err != nil {
		t.Fatalf("importAddLoadCity: %v", err)
	}
	if !reflect.DeepEqual(warnings, reloaded.Warnings) {
		t.Fatalf("warnings differ:\nadd:    %q\nreload: %q", warnings, reloaded.Warnings)
	}
	if !reflect.DeepEqual(cfg, reloaded.Cfg) {
		t.Fatalf("configurations differ:\nadd agents:    %v\nreload agents: %v", agentNames(cfg), agentNames(reloaded.Cfg))
	}

	// The comparison has teeth: a loader that treats the overlay as a test fake
	// skips the bundled core import and composes a different city.
	naive, _, err := importAddLoadCity(fsys.NewOverlay(naiveFS{}), f.city)
	if err == nil && reflect.DeepEqual(naive, reloaded.Cfg) {
		t.Fatal("a non-OS overlay composed the same city; the test cannot tell the two apart")
	}
}

// TESTS 11 (workspace name): one fixture through the reload and through the
// check the add runs, refused by both with the same words.
func TestImportAddCheckAndReloadRefuseTheSameWorkspaceNameChange(t *testing.T) {
	f := newGateFixture(t)
	_, reloadErr := tryReloadConfig(filepath.Join(f.city, "city.toml"), "other", f.city)
	if reloadErr == nil {
		t.Fatal("tryReloadConfig accepted a workspace.name change")
	}
	cfg, warnings, err := importAddLoadCity(fsys.NewOverlay(fsys.OSFS{}), f.city)
	if err != nil {
		t.Fatalf("importAddLoadCity: %v", err)
	}
	checkErr := reloadcheck.Validate(cfg, warnings, reloadcheck.Options{
		Strict:              true,
		LockedWorkspaceName: "other",
		CityPath:            f.city,
		PackRuntimes:        validatePackRuntimeRegistrations,
	})
	if checkErr == nil || !strings.Contains(reloadErr.Error(), checkErr.Error()) {
		t.Fatalf("add check = %v, reload = %v; want the same refusal", checkErr, reloadErr)
	}
}

// TESTS 9 (busy): a second add that finds the city held waits, then ends busy
// with its own exit code and envelope.
func TestImportAddGateBusyWhileAnotherAddHoldsTheCity(t *testing.T) {
	f := newGateFixture(t)
	alpha, _ := f.gitPack("alpha", nil)
	beta, _ := f.gitPack("beta", nil)
	prevWait := importLockWait
	importLockWait = 100 * time.Millisecond
	t.Cleanup(func() { importLockWait = prevWait })

	held := newHoldingFS(filepath.Join(f.city, "pack.toml"))
	var wg sync.WaitGroup
	var firstCode int
	var firstErr bytes.Buffer
	wg.Add(1)
	go func() {
		defer wg.Done()
		firstCode = doImportAdd(held, f.city, alpha, "", "^1.0", &bytes.Buffer{}, &firstErr)
	}()
	<-held.reached

	r := f.add(beta, "--version", "^1.0", "--json")
	close(held.release)
	wg.Wait()

	requireGateExit(t, r, gateExitBusy)
	out := parseGateJSON(t, r)
	if out.OK || out.Error == nil || out.Error.Code != "busy" || out.Error.ExitCode != gateExitBusy {
		t.Fatalf("busy line = %+v", out)
	}
	if firstCode != gateExitInstalled {
		t.Fatalf("holding add exit = %d, stderr=%s", firstCode, firstErr.String())
	}
	if _, ok := f.readImports()["beta"]; ok {
		t.Fatal("the busy add wrote its import")
	}
}

// The words and exit codes are one table: every result has its own code, and
// only installed is 0.
func TestImportAddResultExitCodesAreDistinct(t *testing.T) {
	seen := map[int]string{}
	for _, word := range importsvc.AddOutcomes() {
		code := importAddExitCode(word)
		if other, dup := seen[code]; dup {
			t.Fatalf("results %q and %q share exit code %d", word, other, code)
		}
		seen[code] = string(word)
		if (code == 0) != (word == "installed") {
			t.Fatalf("result %q exit code %d; only installed is 0", word, code)
		}
	}
	if len(seen) != 8 {
		t.Fatalf("%d results, want 8: %v", len(seen), seen)
	}
}
