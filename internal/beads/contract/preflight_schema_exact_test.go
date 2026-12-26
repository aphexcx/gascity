package contract

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

// This build links the beads fork's 1.4 library (schema 78/34), whose open
// migrates a store behind it: the main lane under bd's consent, and the
// clone-local (ignored) lane with no consent whenever the main lane is
// current. These tests walk the sequences of the round-1 gate on PR 210 at
// the preflight: a native open is admitted only for a store exactly at the
// library's cursors, with a bd of the library's own release series.

const (
	forkLibraryVersion = "v1.4.0"
	forkLibraryMain    = 78
	forkLibraryIgnored = 34
	// forkBD13Version and forkBD14Version are what the fork's bd binaries
	// print for `bd version`.
	forkBD13Version = "bd version 1.3.1 (43ba1e2eb: 43ba1e2ebfb3)"
	forkBD14Version = "bd version 1.4.0 (4b7a02d01: 4b7a02d019de)"
)

// forkLibraryChecker is the preflight a gc of this build runs: the library is
// the beads fork, supplied by a go.mod replace, so version_compat cannot
// compare release strings and bd_series compares against the pinned version.
func forkLibraryChecker(bdVersionLine string, cursors func(string) (int, int, bool, error)) PreflightChecker {
	checker := schemaGateChecker(bdVersionLine, cursors)
	checker.BeadsLibraryVersion = "v0.59.1-0.20261219144507-4b7a02d019de"
	checker.BeadsLibraryReplaced = true
	checker.PinnedBeadsLibraryVersion = forkLibraryVersion
	checker.SchemaCeilingMain = forkLibraryMain
	checker.SchemaCeilingIgnored = forkLibraryIgnored
	return checker
}

// Gate finding 1: a bd 1.3.1 clone at 73/29 pulls the shared history of a
// clone migrated to 78, so its main lane reads 78 while its clone-local lane
// stays at 29. With bd 1.4 on PATH and no consent set, the library's consent
// gate sees nothing pending on the main lane and would apply ignored-lane
// migrations 30-34 at the open. Preflight must refuse that open.
func TestPreflightRefusesTheMixedLaneStoreOfGateFinding1(t *testing.T) {
	checker := forkLibraryChecker(forkBD14Version, cursorsAt(78, 29))
	result, err := checker.Check("/city")
	if err != nil {
		t.Fatalf("Check() error = %v", err)
	}
	assertCheckState(t, result, PreflightCheckBDSeries, PreflightCheckPass)
	assertCheckState(t, result, PreflightCheckSchemaCompat, PreflightCheckFail)
	assertPreflightVerdict(t, result, PreflightVerdictBlocked, false)
	summary := findPreflightCheck(t, result, PreflightCheckSchemaCompat).Summary
	for _, want := range []string{"ignored-lane schema is v29, behind the linked beads library's v34", "would migrate it one-way on open", "bd migrate schema"} {
		if !strings.Contains(summary, want) {
			t.Fatalf("schema_compat summary = %q, want it to contain %q", summary, want)
		}
	}
}

// Every store not exactly at the library's cursors is refused, on either
// lane and in either direction; a fresh database (no migrations table) is
// behind too, since the library would create the 1.4 schema in it.
func TestPreflightAdmitsOnlyAStoreExactlyAtTheLibrarysCursors(t *testing.T) {
	for _, tc := range []struct {
		name          string
		main, ignored int
		want          PreflightCheckState
		wantInSummary string
	}{
		{name: "at the library", main: 78, ignored: 34, want: PreflightCheckPass},
		{name: "bd 1.3.1 store", main: 73, ignored: 29, want: PreflightCheckFail, wantInSummary: "main-lane schema is v73, behind the linked beads library's v78"},
		{name: "upstream bd 1.4 store", main: 74, ignored: 31, want: PreflightCheckFail, wantInSummary: "main-lane schema is v74, behind"},
		{name: "main lane behind only", main: 73, ignored: 34, want: PreflightCheckFail, wantInSummary: "main-lane schema is v73, behind"},
		{name: "ignored lane behind only", main: 78, ignored: 29, want: PreflightCheckFail, wantInSummary: "ignored-lane schema is v29, behind"},
		{name: "fresh database", main: 0, ignored: 0, want: PreflightCheckFail, wantInSummary: "main-lane schema is v0, behind"},
		{name: "main lane ahead", main: 79, ignored: 34, want: PreflightCheckFail, wantInSummary: "main-lane schema is v79, ahead"},
		{name: "ignored lane ahead", main: 78, ignored: 35, want: PreflightCheckFail, wantInSummary: "ignored-lane schema is v35, ahead"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checker := forkLibraryChecker(forkBD14Version, cursorsAt(tc.main, tc.ignored))
			result, err := checker.Check("/city")
			if err != nil {
				t.Fatalf("Check() error = %v", err)
			}
			assertCheckState(t, result, PreflightCheckSchemaCompat, tc.want)
			if tc.wantInSummary != "" {
				if got := findPreflightCheck(t, result, PreflightCheckSchemaCompat).Summary; !strings.Contains(got, tc.wantInSummary) {
					t.Fatalf("schema_compat summary = %q, want it to contain %q", got, tc.wantInSummary)
				}
			}
			// The exported single check (the stand-down monitor's) agrees.
			if single := checker.CheckSchemaCompat("/city"); single.State != tc.want {
				t.Fatalf("CheckSchemaCompat = %s, want %s", single.State, tc.want)
			}
			if tc.want == PreflightCheckPass {
				assertPreflightVerdict(t, result, PreflightVerdictEligible, true)
			} else {
				assertPreflightVerdict(t, result, PreflightVerdictBlocked, false)
			}
		})
	}
}

// Gate finding 5: a store at the library's schema, served natively, while the
// workspace's bd moves back to 1.3.1. That bd refuses schema 78, so the
// library would keep writing a store the agents' bd cannot read. bd_series
// refuses an older series as it refuses a newer one, both at admission and in
// the exported check the stand-down monitor re-runs when bd changes.
func TestBDSeriesRefusesABdOlderThanTheLibrarysSeries(t *testing.T) {
	checker := forkLibraryChecker(forkBD13Version, cursorsAt(78, 34))
	result, err := checker.Check("/city")
	if err != nil {
		t.Fatalf("Check() error = %v", err)
	}
	assertCheckState(t, result, PreflightCheckSchemaCompat, PreflightCheckPass)
	assertCheckState(t, result, PreflightCheckBDSeries, PreflightCheckFail)
	assertPreflightVerdict(t, result, PreflightVerdictBlocked, false)
	want := "bd 1.3.x is an older release series than this gc's linked beads library v1.4.0: it refuses a store at the library's schema, so gc uses the bd CLI for this scope"
	if got := findPreflightCheck(t, result, PreflightCheckBDSeries).Summary; got != want {
		t.Fatalf("bd_series summary = %q, want %q", got, want)
	}
	if result.FallbackReason != want {
		t.Fatalf("FallbackReason = %q, want the bd_series summary", result.FallbackReason)
	}
	if got := checker.CheckBDSeries(); got.State != PreflightCheckFail || got.Summary != want {
		t.Fatalf("CheckBDSeries() = %s %q, want FAIL %q", got.State, got.Summary, want)
	}

	// The library's own series still passes.
	checker = forkLibraryChecker(forkBD14Version, cursorsAt(78, 34))
	if got := checker.CheckBDSeries(); got.State != PreflightCheckPass {
		t.Fatalf("CheckBDSeries() for bd 1.4.0 = %s %q, want PASS", got.State, got.Summary)
	}
}

// Gate finding 2 at the preflight: gc replaced alone, bd 1.3.1 kept, the store
// at 73/29, no consent set. The scope is refused native on the bd series (the
// first FAIL, so the one the factory names), and the store's own lag is
// recorded too; neither lets the library see the store.
func TestPreflightKeepsABd13StoreOnTheBdCLIWhenOnlyGcIsReplaced(t *testing.T) {
	checker := forkLibraryChecker(forkBD13Version, cursorsAt(73, 29))
	result, err := checker.Check("/city")
	if err != nil {
		t.Fatalf("Check() error = %v", err)
	}
	assertPreflightVerdict(t, result, PreflightVerdictBlocked, false)
	assertCheckState(t, result, PreflightCheckBDSeries, PreflightCheckFail)
	assertCheckState(t, result, PreflightCheckSchemaCompat, PreflightCheckFail)
	if !strings.Contains(result.FallbackReason, "bd 1.3.x is an older release series") {
		t.Fatalf("FallbackReason = %q, want the bd_series refusal", result.FallbackReason)
	}
}

// An external endpoint whose cursors gc cannot read keeps its deferred PASS
// for a live handle's re-check, but Check never admits a native open on it:
// the library would migrate a store behind it at that open. No promotion
// (bd context unreachable, bd absent) overrides the refusal.
func TestPreflightNeverAdmitsANativeOpenOnADeferredSchema(t *testing.T) {
	denied := errors.New("Error 1045: Access denied for user 'root'")
	checker := forkLibraryChecker(forkBD14Version, func(string) (int, int, bool, error) { return 0, 0, false, denied })
	checker.DeferIdentityToNativeOpen = func(string) bool { return true }

	if single := checker.CheckSchemaCompat("/city"); !SchemaCheckDeferred(single) {
		t.Fatalf("CheckSchemaCompat = %s %q, want the deferred PASS for a live handle's re-check", single.State, single.Summary)
	}
	result, err := checker.Check("/city")
	if err != nil {
		t.Fatalf("Check() error = %v", err)
	}
	assertCheckState(t, result, PreflightCheckSchemaCompat, PreflightCheckWarn)
	if got := findPreflightCheck(t, result, PreflightCheckSchemaCompat).Summary; got != schemaDeferredAdmissionSummary {
		t.Fatalf("schema_compat summary = %q, want %q", got, schemaDeferredAdmissionSummary)
	}
	if result.NativeStoreEligible {
		t.Fatalf("a native open was admitted on a deferred schema (verdict %s)", result.Verdict)
	}

	checker.BDContext = func(string) (PreflightBDContext, error) {
		return PreflightBDContext{}, errors.New("bd context unavailable: not a git repository")
	}
	result, err = checker.Check("/city")
	if err != nil {
		t.Fatalf("Check() error = %v", err)
	}
	if result.NativeStoreEligible || result.NativeEligibleViaIdentityFallback {
		t.Fatalf("the unreachable-context promotion admitted a deferred schema (verdict %s)", result.Verdict)
	}
}

// Round-2 finding 7 at the preflight: a schema_compat FAIL says which way the
// store is off, so the stand-down that records it can keep the direction.
func TestSchemaCheckBehindNamesOnlyAStoreBehindTheLibrary(t *testing.T) {
	for _, tc := range []struct {
		name          string
		main, ignored int
		behind        bool
	}{
		{name: "pulled main (ignored lane behind)", main: forkLibraryMain, ignored: 29, behind: true},
		{name: "bd 1.3.1 store", main: 73, ignored: 29, behind: true},
		{name: "ignored lane ahead", main: forkLibraryMain, ignored: forkLibraryIgnored + 1},
		{name: "main ahead, ignored behind", main: forkLibraryMain + 1, ignored: 29},
		{name: "at the library's schema", main: forkLibraryMain, ignored: forkLibraryIgnored},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := forkLibraryChecker(forkBD14Version, cursorsAt(tc.main, tc.ignored)).CheckSchemaCompat("/city")
			if got := SchemaCheckBehind(result); got != tc.behind {
				t.Fatalf("SchemaCheckBehind(%+v) = %v, want %v", result, got, tc.behind)
			}
		})
	}
}

// Round-2 finding 5 at the preflight: an external endpoint whose root probe
// is denied, so neither identity nor cursors can be read. A gateway open of
// it is admitted (it migrates nothing; its opener verifies the cursors over
// the gateway connection), and the admission is a deferral, never an outright
// proof: it cannot restore a stood-down scope or carry the G1 exception. Any
// other open stays on the bd CLI as the deliberate fallback it is.
func TestPreflightAdmitsOnlyAGatewayOpenOfAnUnreadableExternalEndpoint(t *testing.T) {
	denied := errors.New("Error 1045 (28000): Access denied for user 'root'")
	for _, gateway := range []bool{true, false} {
		t.Run(fmt.Sprintf("gateway=%v", gateway), func(t *testing.T) {
			checker := forkLibraryChecker(forkBD14Version, func(string) (int, int, bool, error) { return 0, 0, false, denied })
			checker.DatabaseProjectID = func(string) (string, bool, error) { return "", false, denied }
			checker.DeferIdentityToNativeOpen = func(string) bool { return true }
			checker.NativeOpenIsGateway = func(string) bool { return gateway }
			result, err := checker.Check("/city")
			if err != nil {
				t.Fatalf("Check() error = %v", err)
			}
			schema := findPreflightCheck(t, result, PreflightCheckSchemaCompat)
			if gateway {
				assertCheckState(t, result, PreflightCheckSchemaCompat, PreflightCheckPass)
				assertPreflightVerdict(t, result, PreflightVerdictEligible, true)
				if !SchemaCheckDeferred(schema) || SchemaCheckDeferredToBdCLI(schema) {
					t.Fatalf("gateway admission %+v must be a deferral, not a proof and not the bd CLI fallback", schema)
				}
				return
			}
			assertCheckState(t, result, PreflightCheckSchemaCompat, PreflightCheckWarn)
			if result.NativeStoreEligible || !SchemaCheckDeferredToBdCLI(schema) {
				t.Fatalf("non-gateway result %+v, want the deliberate bd CLI fallback", result)
			}
		})
	}
}
