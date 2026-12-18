package beads

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads/contract"
	beadslib "github.com/steveyegge/beads"
)

// The store-open sequences of the round-1 gate on PR 210, at the factory: a
// city or rig store gc meets after replacing only its own binary.

// forkScopeChecker is the preflight this build runs for a server-mode scope:
// the linked library is the beads fork (a go.mod replace, so bd_series
// compares against the pinned version) at the pinned cursors.
func forkScopeChecker(scope, bdLine string, main, ignored int) contract.PreflightChecker {
	checker := factoryPreflightChecker(scope, factoryPreflightDoltMetadata(), contract.PreflightBDContext{Backend: "dolt", DoltMode: "server", BDVersion: "1.4.0"})
	checker.BeadsLibraryVersion = "v0.59.1-0.20261216110308-1d8f5523dfdf"
	checker.BeadsLibraryReplaced = true
	checker.PinnedBeadsLibraryVersion = PinnedLibraryVersion
	checker.BDVersion = func() (string, error) { return bdLine, nil }
	checker.SchemaCeilingMain, checker.SchemaCeilingIgnored = PinnedSchemaCursors()
	checker.DatabaseSchemaCursors = func(string) (int, int, bool, error) { return main, ignored, true, nil }
	return checker
}

func noNativeOpen(t *testing.T) func() (Store, error) {
	return func() (Store, error) {
		t.Helper()
		t.Fatal("the linked library was handed a store that is not at its schema")
		return nil, nil
	}
}

// Gate finding 2, the box upgrade: gc replaced alone, bd 1.3.1 kept, the
// store at 73/29, no consent variable set. The store never reaches the
// library, the scope opens on the bd CLI, and the selection is the expected
// one (gc doctor reports it OK, not as a fault to repair: gate finding 7).
func TestOpenStoreKeepsABd13StoreOnTheBdCLIWhenOnlyGcIsReplaced(t *testing.T) {
	t.Setenv(nativeForceFallbackEnv, "")
	t.Setenv(BDIgnoreSchemaSkewEnv, "")
	t.Setenv("BD_ALLOW_MIGRATE", "")
	t.Setenv("BD_ALLOW_REMOTE_MIGRATE", "")
	scope := t.TempDir()
	bd := NewMemStore()
	result, err := OpenStoreAtForCity(context.Background(), StoreOpenOptions{
		ScopeRoot:        scope,
		Provider:         "bd",
		PreflightChecker: forkScopeChecker(scope, "bd version 1.3.1 (43ba1e2eb: 43ba1e2ebfb3)", 73, 29),
		OpenBdStore:      func() (Store, error) { return bd, nil },
		OpenNativeStore:  noNativeOpen(t),
	})
	if err != nil {
		t.Fatalf("OpenStoreAtForCity: %v", err)
	}
	if result.Store != Store(bd) {
		t.Fatalf("store = %T, want the bd CLI store", result.Store)
	}
	diag := result.Diagnostic
	if diag.PreflightGate != string(contract.PreflightCheckBDSeries) || !diag.ExpectedFallback {
		t.Fatalf("diagnostic = %+v, want the expected bd_series fallback", diag)
	}
	if !strings.Contains(diag.PreflightReason, "bd 1.3.x is an older release series") {
		t.Fatalf("reason = %q, want the older-series refusal", diag.PreflightReason)
	}
}

// Gate finding 2, the store with no bd: gc replaced, no bd installed, the
// store at 73/29. The library would migrate it and no bd can serve it, so the
// open refuses with one line that names the store, its schema and the steps:
// never an aborted start with no way forward.
func TestOpenStoreNamesStoreSchemaAndStepWhenNoBdCanServeABd13Store(t *testing.T) {
	t.Setenv(nativeForceFallbackEnv, "")
	t.Setenv(BDIgnoreSchemaSkewEnv, "")
	scope := t.TempDir()
	checker := forkScopeChecker(scope, "", 73, 29)
	missing := &exec.Error{Name: "bd", Err: exec.ErrNotFound}
	checker.BDVersion = func() (string, error) { return "", missing }
	checker.BDContext = func(string) (contract.PreflightBDContext, error) { return contract.PreflightBDContext{}, missing }
	_, err := OpenStoreAtForCity(context.Background(), StoreOpenOptions{
		ScopeRoot:        scope,
		Provider:         "bd",
		PreflightChecker: checker,
		OpenBdStore: func() (Store, error) {
			return nil, errors.New("bd not found in PATH (install beads or set GC_BEADS=file)")
		},
		OpenNativeStore: noNativeOpen(t),
	})
	if err == nil {
		t.Fatal("a store no bd can serve and the library would migrate opened")
	}
	if !strings.Contains(err.Error(), "bd not found in PATH") {
		t.Fatalf("refusal %q does not keep bd's own error", err.Error())
	}
	msg := err.Error()
	if strings.Contains(msg, "\n") {
		t.Fatalf("refusal spans lines: %q", msg)
	}
	for _, want := range []string{
		"beads store at " + scope,
		"main-lane schema is v73, behind the linked beads library's v78",
		"bd migrate schema",
		"install beads",
	} {
		if !strings.Contains(msg, want) {
			t.Fatalf("refusal %q does not contain %q", msg, want)
		}
	}
}

// Gate finding 7: the library's own refusal to migrate without consent, and
// gc's pre-open cursor refusal, are the expected bd CLI fallback for a store
// not at the library's schema, not an unexpected native_open fault.
func TestOpenStoreReadsTheLibrarysSchemaRefusalsAsTheExpectedFallback(t *testing.T) {
	t.Setenv(nativeForceFallbackEnv, "")
	t.Setenv(BDIgnoreSchemaSkewEnv, "")
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "library consent refusal", err: fmt.Errorf("failed to initialize schema: schema migration: %w", &beadslib.MigrateConsentError{CurrentVersion: 73, LatestVersion: 78, Pending: 12})},
		{name: "gc's pre-open cursor read", err: CheckNativeSchemaCursors("/city", 78, 29)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scope := t.TempDir()
			bd := NewMemStore()
			result, err := OpenStoreAtForCity(context.Background(), StoreOpenOptions{
				ScopeRoot:        scope,
				Provider:         "bd",
				PreflightChecker: forkScopeChecker(scope, "bd version 1.4.0 (1d8f5523d: 1d8f5523dfdf)", 78, 34),
				OpenBdStore:      func() (Store, error) { return bd, nil },
				OpenNativeStore:  func() (Store, error) { return nil, tc.err },
			})
			if err != nil {
				t.Fatalf("OpenStoreAtForCity: %v", err)
			}
			diag := result.Diagnostic
			if result.Store != Store(bd) || diag.PreflightGate != string(contract.PreflightCheckSchemaCompat) || !diag.ExpectedFallback {
				t.Fatalf("store=%T diagnostic=%+v, want the bd store as the expected schema_compat fallback", result.Store, diag)
			}
			if diag.PreflightReason != tc.err.Error() {
				t.Fatalf("reason = %q, want the refusal %q", diag.PreflightReason, tc.err.Error())
			}
		})
	}
}

func TestCheckNativeSchemaCursorsAdmitsOnlyTheLibrarysOwnCursors(t *testing.T) {
	main, ignored := PinnedSchemaCursors()
	if err := CheckNativeSchemaCursors("/city", main, ignored); err != nil {
		t.Fatalf("at the library's cursors: %v", err)
	}
	for _, tc := range []struct {
		main, ignored int
		direction     string
	}{
		{main, ignored - 5, "behind"},
		{main - 5, ignored - 5, "behind"},
		{0, 0, "behind"},
		{main + 1, ignored, "ahead of"},
		{main, ignored + 1, "ahead of"},
	} {
		err := CheckNativeSchemaCursors("/city", tc.main, tc.ignored)
		if !IsNativeSchemaMismatch(err) {
			t.Fatalf("cursors %d/%d: err = %v, want a NativeSchemaMismatchError", tc.main, tc.ignored, err)
		}
		want := fmt.Sprintf("beads store at /city is at schema v%d (ignored lane v%d), %s this gc's linked beads library (v%d, ignored lane v%d)", tc.main, tc.ignored, tc.direction, main, ignored)
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("cursors %d/%d: %q does not contain %q", tc.main, tc.ignored, err.Error(), want)
		}
	}
}

// Gate finding 1 on the reconnect path: the read-path reconnect reopens the
// store without a preflight, so its reopen hook reads the cursors first and
// refuses a store not at the library's schema. That refusal is terminal like
// the library's own skew error: one reopen, the scope latched under
// schema_compat, and no write reaches the old handle.
func TestNativeReconnectRefusedByTheCursorReadStandsTheScopeDown(t *testing.T) {
	scope := filepath.Join(t.TempDir(), "city")
	var creates atomic.Int32
	dead := deadSearchStorage(errors.New("begin read tx: dial tcp 127.0.0.1:58216: connection refused"))
	dead.createIssue = func(context.Context, *beadslib.Issue, string) error { creates.Add(1); return nil }
	store := nativeStoreAtScopeForTest(t, scope, dead)
	store.readRetryBudgetOverride = 5 * time.Second
	var reopens atomic.Int32
	store.reopen = func(context.Context) (beadslib.Storage, error) {
		reopens.Add(1)
		return nil, CheckNativeSchemaCursors(scope, 78, 29)
	}

	start := time.Now()
	_, err := store.Get("gc-1")
	if !IsNativeSchemaMismatch(err) {
		t.Fatalf("Get = %v, want the cursor read's NativeSchemaMismatchError", err)
	}
	if n := reopens.Load(); n != 1 {
		t.Fatalf("reopens = %d, want exactly 1 (the refusal is terminal, never retried)", n)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Get took %v; a terminal refusal must not spin the retry budget", elapsed)
	}
	rec, ok := NativeStandDownFor(scope)
	if !ok || rec.Gate != string(contract.PreflightCheckSchemaCompat) {
		t.Fatalf("latch = %+v, %v; want gate %q", rec, ok, contract.PreflightCheckSchemaCompat)
	}
	if _, err := store.Create(Bead{Title: "x", Type: "task"}); !errors.Is(err, ErrNativeStoodDown) {
		t.Fatalf("Create after the refusal = %v, want ErrNativeStoodDown", err)
	}
	if creates.Load() != 0 {
		t.Fatal("a write reached the native handle after the reopen was refused")
	}
}

// A store whose cursors gc cannot read (its server is down) and that no bd can
// serve still gets a refusal naming the store and why the library did not
// serve it, around bd's own error and its remediation.
func TestOpenStoreNamesTheStoreWhenNoBdCanServeAnUnreadStore(t *testing.T) {
	t.Setenv(nativeForceFallbackEnv, "")
	t.Setenv(BDIgnoreSchemaSkewEnv, "")
	scope := t.TempDir()
	checker := forkScopeChecker(scope, "", 0, 0)
	missing := &exec.Error{Name: "bd", Err: exec.ErrNotFound}
	checker.BDVersion = func() (string, error) { return "", missing }
	checker.BDContext = func(string) (contract.PreflightBDContext, error) { return contract.PreflightBDContext{}, missing }
	checker.DatabaseSchemaCursors = func(string) (int, int, bool, error) { return 0, 0, false, errors.New("dial tcp: connection refused") }
	_, err := OpenStoreAtForCity(context.Background(), StoreOpenOptions{
		ScopeRoot:        scope,
		Provider:         "bd",
		PreflightChecker: checker,
		OpenBdStore: func() (Store, error) {
			return nil, errors.New("bd not found in PATH (install beads or set GC_BEADS=file)")
		},
		OpenNativeStore: noNativeOpen(t),
	})
	if err == nil {
		t.Fatal("a store no bd can serve opened")
	}
	for _, want := range []string{"beads store at " + scope, "gc does not serve it with the linked beads library", "install beads"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("refusal %q does not contain %q", err.Error(), want)
		}
	}
}
