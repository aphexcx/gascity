package doctor

import (
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
)

// Gate finding 6 on PR 210: on a live store at the library's schema with a bd
// of the library's series, the bd-version-range row and the
// beads-schema-migration row must not disagree about which store serves the
// city. Neither claims the bd CLI there; the beads-store row reports the
// actual selection. A bd of another series is where the bd CLI is certain,
// and the version-range row says so from the same decision bd_series makes.
func TestDoctorRowsAgreeOnTheBackendForTheLibrarysOwnSeries(t *testing.T) {
	linked := strings.TrimPrefix(beads.PinnedLibraryVersion, "v")
	rangeRow := NewBDVersionRangeCheck(func() (BDVersionRangeReport, error) {
		return BDVersionRangeReport{Version: linked, Parsed: true, Supported: true, Series: "1.4"}, nil
	}).Run(&CheckContext{})
	if rangeRow.Status != StatusOK || rangeRow.Message != "bd "+linked+" (supported)" {
		t.Fatalf("bd-version-range = %d %q, want OK with no backend claim", rangeRow.Status, rangeRow.Message)
	}
	migrationRow := NewBeadsSchemaMigrationCheck(func() (BeadsSchemaMigrationReport, error) {
		return BeadsSchemaMigrationReport{
			BDVersion: linked,
			Probed:    true,
			Scopes:    []BeadsSchemaScope{{Label: "city", State: "current"}},
		}, nil
	}).Run(&CheckContext{})
	if migrationRow.Status != StatusOK || strings.Contains(migrationRow.Message, "bd CLI") {
		t.Fatalf("beads-schema-migration = %d %q, want OK with no claim about which store serves the city", migrationRow.Status, migrationRow.Message)
	}
}

// Gate finding 7 on PR 210: the bd CLI is the store this build means to serve
// a scope with when bd is an older series than the library, when the store is
// behind the library, and when the library refuses to migrate it without
// consent. Each is the factory's expected fallback, which gc doctor shows as
// healthy rather than as a gate to repair.
func TestBeadsStoreCheck_ThisBuildsSchemaFallbacksAreOK(t *testing.T) {
	for _, tc := range []struct {
		gate   string
		reason string
	}{
		{gate: "bd_series", reason: "bd 1.3.x is an older release series than this gc's linked beads library v1.4.0: it refuses a store at the library's schema, so gc uses the bd CLI for this scope"},
		{gate: "schema_compat", reason: "database main-lane schema is v73, behind the linked beads library's v78: the library would migrate it one-way on open, so gc uses the bd CLI (to serve it natively, back it up and migrate it with `bd migrate schema` from a bd of the library's release series)"},
		{gate: "schema_compat", reason: "failed to initialize schema: schema migration: database schema is at v74; this bd requires v78 (4 pending migration(s)), and bd no longer migrates a database without explicit consent"},
	} {
		t.Run(tc.gate, func(t *testing.T) {
			dir := setupCity(t, "[workspace]\nname = \"test\"\n\n[beads]\nprovider = \"file\"\n")
			spy := &spyPingStore{pingFunc: func() error { return nil }}
			c := NewBeadsStoreCheck(dir, func(_ string) (beads.StoreOpenResult, error) {
				return beads.StoreOpenResult{
					Store: spy,
					Diagnostic: beads.BeadsDiagnostic{
						Store:            beads.BeadsStoreNameBdStore,
						PreflightGate:    tc.gate,
						PreflightReason:  tc.reason,
						ExpectedFallback: true,
					},
				}, nil
			})
			r := c.Run(&CheckContext{})
			if r.Status != StatusOK || r.FixHint != "" {
				t.Fatalf("beads-store = %d %q (fix %q), want OK with no repair hint", r.Status, r.Message, r.FixHint)
			}
			if want := "beads store on the bd CLI (expected: " + tc.reason + ")"; r.Message != want {
				t.Fatalf("message = %q, want %q", r.Message, want)
			}
		})
	}
}

// Round-2 finding 10 on PR 210: on a city with bd 1.3.1 for its work store and
// its infrastructure classes relocated to SQLite, the version-range row speaks
// only for the stores bd admission decides, never for every store.
func TestBDVersionRangeNoteSpeaksOnlyForStoresUnderBdAdmission(t *testing.T) {
	row := NewBDVersionRangeCheck(func() (BDVersionRangeReport, error) {
		return BDVersionRangeReport{Version: "1.3.1", Parsed: true, Supported: true, Series: "1.3"}, nil
	}).Run(&CheckContext{})
	if row.Status != StatusOK {
		t.Fatalf("bd-version-range = %d %q, want OK", row.Status, row.Message)
	}
	if strings.Contains(row.Message, "every store") {
		t.Fatalf("message %q claims every store; a sqlite-beads binding never runs bd", row.Message)
	}
	for _, want := range []string{"bd-provider city and rig stores through the bd CLI", "refuses a beads-workspace binding"} {
		if !strings.Contains(row.Message, want) {
			t.Fatalf("message %q does not contain %q", row.Message, want)
		}
	}
}

// Round-2 finding 9 on PR 210: an external endpoint gc can neither read nor
// open as a gateway runs on the bd CLI by design; the factory marks it the
// expected fallback, and the beads-store row shows it healthy with no repair
// hint.
func TestBeadsStoreCheck_TheDeliberateExternalFallbackIsOK(t *testing.T) {
	dir := setupCity(t, "[workspace]\nname = \"test\"\n\n[beads]\nprovider = \"file\"\n")
	spy := &spyPingStore{pingFunc: func() error { return nil }}
	reason := "database schema could not be read on this external endpoint, and the linked beads library would migrate a store behind it on open, so gc does not open it natively; gc uses the bd CLI"
	c := NewBeadsStoreCheck(dir, func(_ string) (beads.StoreOpenResult, error) {
		return beads.StoreOpenResult{
			Store: spy,
			Diagnostic: beads.BeadsDiagnostic{
				Store:            beads.BeadsStoreNameBdStore,
				PreflightGate:    "schema_compat",
				PreflightReason:  reason,
				ExpectedFallback: true,
			},
		}, nil
	})
	r := c.Run(&CheckContext{})
	if r.Status != StatusOK || r.FixHint != "" {
		t.Fatalf("beads-store = %d %q (fix %q), want OK with no repair hint", r.Status, r.Message, r.FixHint)
	}
}
