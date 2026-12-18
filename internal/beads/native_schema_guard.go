package beads

import (
	"errors"
	"fmt"

	"github.com/gastownhall/gascity/internal/beads/contract"
	beadslib "github.com/steveyegge/beads"
)

// The linked beads 1.4 library has no open that leaves a store's schema alone:
// every open of a store behind it migrates it, the main lane when bd's consent
// is given and the clone-local (ignored) lane with no consent at all whenever
// the main lane is current. gc never migrates a store, so it hands a store to
// the library only after reading both of the store's schema cursors over SQL
// and finding them exactly at the library's own. The preflight's schema_compat
// check makes that decision for a first open; CheckNativeSchemaCursors is the
// same decision for an open that runs without a preflight (the read-path
// reconnect), and the factory reads both refusals below as the expected bd CLI
// fallback they are.

// NativeSchemaMismatchError is the refusal of a native open whose store's
// schema cursors, read just before the open, are not the linked library's.
type NativeSchemaMismatchError struct {
	// Scope is the scope directory whose store was read.
	Scope string
	// Main and Ignored are the store's cursors.
	Main, Ignored int
	// LibraryMain and LibraryIgnored are the linked library's cursors.
	LibraryMain, LibraryIgnored int
}

// Ahead reports whether either of the store's lanes is ahead of the linked
// library's: the store has moved past what this library may write, which is
// the drift that matters most when one lane is ahead and the other behind.
func (e *NativeSchemaMismatchError) Ahead() bool {
	return e.Main > e.LibraryMain || e.Ignored > e.LibraryIgnored
}

// Direction is "ahead of" when Ahead, else "behind": how the store's schema
// stands to the library's, for a sentence that names it.
func (e *NativeSchemaMismatchError) Direction() string {
	if e.Ahead() {
		return "ahead of"
	}
	return "behind"
}

// Error names the store, both schemas and what gc does instead.
func (e *NativeSchemaMismatchError) Error() string {
	return fmt.Sprintf("beads store at %s is at schema v%d (ignored lane v%d), %s this gc's linked beads library (v%d, ignored lane v%d); gc does not open it with the library, which would migrate a store behind it one-way at the open, and serves it through the bd CLI",
		e.Scope, e.Main, e.Ignored, e.Direction(), e.LibraryMain, e.LibraryIgnored)
}

// CheckNativeSchemaCursors returns nil when a store's cursors are exactly the
// linked library's, and a *NativeSchemaMismatchError otherwise.
func CheckNativeSchemaCursors(scope string, main, ignored int) error {
	libraryMain, libraryIgnored := PinnedSchemaCursors()
	if main == libraryMain && ignored == libraryIgnored {
		return nil
	}
	return &NativeSchemaMismatchError{Scope: scope, Main: main, Ignored: ignored, LibraryMain: libraryMain, LibraryIgnored: libraryIgnored}
}

// IsNativeSchemaMismatch reports whether err (or anything it wraps) is a
// *NativeSchemaMismatchError.
func IsNativeSchemaMismatch(err error) bool {
	var mismatch *NativeSchemaMismatchError
	return errors.As(err, &mismatch)
}

// IsMigrateConsentError reports whether err (or anything it wraps) is the
// linked library's *MigrateConsentError: its open met a store behind it and
// refused, before any write, to migrate the main lane without bd's consent.
func IsMigrateConsentError(err error) bool {
	var consent *beadslib.MigrateConsentError
	return errors.As(err, &consent)
}

// nativeSchemaRefusal reports whether a native open's error is one of the two
// schema refusals above, either of which leaves the bd CLI as the store this
// release means to serve the scope with.
func nativeSchemaRefusal(err error) bool {
	return IsNativeSchemaMismatch(err) || IsMigrateConsentError(err)
}

// standDownOnSchemaRefusal latches the scope when a reconnect's open is
// refused for a store no longer at the library's schema, and fences this store
// as standDownOnSchemaSkew does. The factory's next open of the scope runs the
// preflight, whose schema_compat check keeps it on the bd CLI. The record
// keeps the drift's direction: a store ahead of the library is the
// schema_compat gate (ErrNativeSchemaSkew), and a store behind it, which the
// library's consent refusal always is, is BeadsGateSchemaBehind.
func (s *NativeDoltStore) standDownOnSchemaRefusal(cause error) error {
	gate := BeadsGateSchemaBehind
	var mismatch *NativeSchemaMismatchError
	if errors.As(cause, &mismatch) && mismatch.Ahead() {
		gate = string(contract.PreflightCheckSchemaCompat)
	}
	record, _ := standDownNativeScope(s.scopeRoot, gate, cause.Error(), cause)
	s.fence(record, cause)
	return s.fenceError()
}
