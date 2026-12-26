package beads

import (
	"errors"
	"os"
	"strings"
)

// bd's migration consent variables in gc's own environment.
//
// The linked beads 1.4 library reads BD_ALLOW_MIGRATE and its alias
// BD_ALLOW_REMOTE_MIGRATE from the process environment when it opens a store
// whose schema is behind it, and with either one set it applies the pending
// migrations there and then: a one-way move after which a bd 1.3.x refuses the
// store. A native open withholds the BEADS_ namespace but not these, so an
// operator's exported variable would make gc itself migrate every store it
// opens. gc never migrates a store (no_auto_migrate_test.go), so with either
// one set gc does not open stores with the library at all: they run on the bd
// CLI, where the variable is the operator's consent to bd. The names are
// spelled only as os.Getenv arguments, the one form that guard admits.

// BeadsGateMigrateConsentEnv is the gate recorded when a scope is kept off the
// native store because BD_ALLOW_MIGRATE or BD_ALLOW_REMOTE_MIGRATE is set in
// gc's environment. It is not an expected fallback: the operator should unset
// the variable.
const BeadsGateMigrateConsentEnv = "migrate_consent_env"

// ErrNativeOpenMigrateConsent is returned by every native open while a bd
// migration consent variable is set in gc's environment, before the linked
// library sees the store.
var ErrNativeOpenMigrateConsent = errors.New("native beads open refused: a bd migration consent variable is set in gc's environment, and the linked beads library would migrate the store one-way on open")

// MigrateConsentEnvSet reports whether BD_ALLOW_MIGRATE or
// BD_ALLOW_REMOTE_MIGRATE is set in gc's environment to anything other than
// empty, "0" or "false", and names the one it found. gc refuses more broadly
// than the library parses, as BDIgnoreSchemaSkewSet does, so a near-miss
// spelling cannot slip through a library that widens its own parsing.
func MigrateConsentEnvSet() (string, bool) {
	if consentValueSet(os.Getenv("BD_ALLOW_MIGRATE")) {
		return "BD_ALLOW_MIGRATE is set in gc's environment", true
	}
	if consentValueSet(os.Getenv("BD_ALLOW_REMOTE_MIGRATE")) {
		return "BD_ALLOW_REMOTE_MIGRATE is set in gc's environment", true
	}
	return "", false
}

func consentValueSet(value string) bool {
	value = strings.ToLower(strings.TrimSpace(value))
	return value != "" && value != "0" && value != "false"
}

// RefuseNativeOpenUnderMigrateConsent is the check both native open paths run
// before they hand a store to the linked library: ErrNativeOpenMigrateConsent,
// naming the variable, while either consent variable is set. It is exported
// for an opener with checks of its own to run it first (the beads workspace
// binding), so the consent refusal is not hidden behind them.
func RefuseNativeOpenUnderMigrateConsent() error {
	if reason, set := MigrateConsentEnvSet(); set {
		return errors.Join(ErrNativeOpenMigrateConsent, errors.New(reason))
	}
	return nil
}
