package tmux

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/citylayout"
	"github.com/gastownhall/gascity/internal/runtime"
)

// TestProductionStartOpsCarryRuntimeDir is the behavioral half of the
// dr-6siig HIGH 2 regression: the start-ops a Provider hands to its session
// entry points must carry the Provider's own runtime dir, because that field
// is the only thing that makes the start-crash and startup-nudge-unconfirmed
// diagnostics reachable.
func TestProductionStartOpsCarryRuntimeDir(t *testing.T) {
	dir := t.TempDir()
	p := NewProviderWithConfig(Config{RuntimeDir: dir})

	ops := p.startOps(runtime.Config{}, true)
	if ops.runtimeDir != dir {
		t.Fatalf("startOps runtimeDir = %q, want %q; diagnostic capture is disabled on this path", ops.runtimeDir, dir)
	}

	// And the dir it composes has to be the one gc doctor scans. Asserting
	// the field alone would still pass if the writers joined their own
	// literal, which is exactly what HIGH 1 was.
	got := citylayout.SessionDiagnosticsDirForRuntimeDir(ops.runtimeDir)
	if want := filepath.Join(dir, "sessions"); got != want {
		t.Fatalf("session diagnostics dir = %q, want %q", got, want)
	}
}

// TestNewTmuxStartOpsHasOneProductionCallSite is the structural half. The
// defect was not a wrong value, it was three hand-written argument lists where
// two omitted the runtime dir and nothing noticed: Relaunch and RunLive passed
// "" and so suppressed an unconfirmed startup nudge and then recorded it
// nowhere. A test that only checks behavior on the paths it happens to know
// about cannot catch a FOURTH call site added later with the same omission.
// This one can: it enumerates the package's non-test sources from the AST and
// requires that (*Provider).startOps is the sole production constructor.
func TestNewTmuxStartOpsHasOneProductionCallSite(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("reading package dir: %v", err)
	}

	fset := token.NewFileSet()
	type site struct{ file, fn string }
	var sites []site
	scanned := 0

	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parsing %s: %v", name, err)
		}
		scanned++

		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok {
				continue
			}
			ast.Inspect(fn, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				id, ok := call.Fun.(*ast.Ident)
				if !ok || id.Name != "newTmuxStartOps" {
					return true
				}
				sites = append(sites, site{file: name, fn: fn.Name.Name})
				return true
			})
		}
	}

	// A zero-file scan would report a clean result for the wrong reason.
	if scanned == 0 {
		t.Fatal("scanned no non-test Go files; the guard measured nothing")
	}
	if len(sites) != 1 {
		t.Fatalf("newTmuxStartOps has %d production call site(s), want exactly 1 (in startOps): %+v\n"+
			"Every production start-ops must come from (*Provider).startOps so the runtime dir cannot be omitted; "+
			"see dr-6siig HIGH 2, where two of three hand-written call sites passed \"\".", len(sites), sites)
	}
	if sites[0].fn != "startOps" {
		t.Fatalf("newTmuxStartOps is called from %s (%s), want startOps", sites[0].fn, sites[0].file)
	}
}

func TestDefaultConfigSetupTimeout(t *testing.T) {
	if got := DefaultConfig().SetupTimeout; got != 35*time.Second {
		t.Fatalf("DefaultConfig().SetupTimeout = %v, want 35s", got)
	}
	p := NewProviderWithConfig(Config{})
	ops := p.startOps(runtime.Config{}, true)
	if ops.setupTimeout != 35*time.Second {
		t.Fatalf("zero-config startOps.setupTimeout = %v, want 35s", ops.setupTimeout)
	}
	if ops.setupTimeoutSetting != citySetupTimeoutSetting {
		t.Fatalf("zero-config startOps.setupTimeoutSetting = %q, want %q", ops.setupTimeoutSetting, citySetupTimeoutSetting)
	}
}

func TestProviderSetSetupTimeoutsAppliesToFutureStartOps(t *testing.T) {
	sp := NewSeamBackedWithConfig(Config{SetupTimeout: 12 * time.Second})
	updater, ok := sp.(interface {
		SetSetupTimeouts(setupTimeout, setupMaxTimeout time.Duration)
	})
	if !ok {
		t.Fatalf("%T does not implement SetSetupTimeouts", sp)
	}
	sbp, ok := sp.(*seamBackedProvider)
	if !ok {
		t.Fatalf("unexpected seam provider type %T", sp)
	}

	before := sbp.startOps(runtime.Config{}, true)
	if before.setupTimeout != 12*time.Second || before.setupMaxTimeout != 0 {
		t.Fatalf("before update: timeout=%v max=%v, want 12s/0", before.setupTimeout, before.setupMaxTimeout)
	}

	updater.SetSetupTimeouts(45*time.Second, 5*time.Minute)

	// City-wide update reaches future starts without altering earlier snapshots.
	if before.setupTimeout != 12*time.Second {
		t.Fatalf("earlier startOps snapshot mutated to %v", before.setupTimeout)
	}
	afterCity := sbp.startOps(runtime.Config{}, true)
	if afterCity.setupTimeout != 45*time.Second || afterCity.setupMaxTimeout != 5*time.Minute {
		t.Fatalf("after city update: timeout=%v max=%v, want 45s/5m", afterCity.setupTimeout, afterCity.setupMaxTimeout)
	}
	if afterCity.setupTimeoutSetting != citySetupTimeoutSetting {
		t.Fatalf("after city update setting = %q, want %q", afterCity.setupTimeoutSetting, citySetupTimeoutSetting)
	}

	// Per-agent override takes precedence over city setting and names [[agent]] setup_timeout.
	afterAgent := sbp.startOps(runtime.Config{SetupTimeout: 25 * time.Second}, true)
	if afterAgent.setupTimeout != 25*time.Second || afterAgent.setupMaxTimeout != 5*time.Minute {
		t.Fatalf("after agent override: timeout=%v max=%v, want 25s/5m", afterAgent.setupTimeout, afterAgent.setupMaxTimeout)
	}
	if afterAgent.setupTimeoutSetting != agentSetupTimeoutSetting {
		t.Fatalf("after agent override setting = %q, want %q", afterAgent.setupTimeoutSetting, agentSetupTimeoutSetting)
	}

	// Non-positive city timeout falls back to the 35s default.
	updater.SetSetupTimeouts(0, -time.Second)
	reset := sbp.startOps(runtime.Config{}, true)
	if reset.setupTimeout != DefaultConfig().SetupTimeout || reset.setupMaxTimeout != 0 {
		t.Fatalf("after non-positive update: timeout=%v max=%v, want %v/0", reset.setupTimeout, reset.setupMaxTimeout, DefaultConfig().SetupTimeout)
	}

	// Concurrent updates and startOps reads must be race-free.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 1; i <= 50; i++ {
			updater.SetSetupTimeouts(time.Duration(i)*time.Second, time.Duration(i)*time.Minute)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			got := sbp.startOps(runtime.Config{}, true)
			if got.setupTimeout <= 0 {
				t.Errorf("observed non-positive setupTimeout %v", got.setupTimeout)
			}
		}
	}()
	wg.Wait()
}
