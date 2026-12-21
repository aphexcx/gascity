package beads

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	beadslib "github.com/steveyegge/beads"

	"github.com/gastownhall/gascity/internal/beads/contract"
)

// bd's two migration consent variables. The linked 1.4 library reads them from
// gc's own process environment at a native open and, with either one set,
// applies the pending migrations to a store behind it: a one-way move gc never
// makes on an operator's behalf.
var migrateConsentEnvNames = []string{"BD_ALLOW_MIGRATE", "BD_ALLOW_REMOTE_MIGRATE"}

func clearMigrateConsentEnv(t *testing.T) {
	t.Helper()
	for _, name := range migrateConsentEnvNames {
		t.Setenv(name, "")
	}
}

func TestMigrateConsentEnvSet(t *testing.T) {
	for _, name := range migrateConsentEnvNames {
		for _, value := range []string{"1", "true", "yes", " TRUE "} {
			t.Run(fmt.Sprintf("%s=%q", name, value), func(t *testing.T) {
				clearMigrateConsentEnv(t)
				t.Setenv(name, value)
				reason, set := MigrateConsentEnvSet()
				if !set {
					t.Fatal("set = false, want true")
				}
				if !strings.Contains(reason, name) {
					t.Fatalf("reason = %q, want it to name %s", reason, name)
				}
			})
		}
		for _, value := range []string{"", "0", "false", " FALSE "} {
			t.Run(fmt.Sprintf("%s=%q unset", name, value), func(t *testing.T) {
				clearMigrateConsentEnv(t)
				t.Setenv(name, value)
				if reason, set := MigrateConsentEnvSet(); set {
					t.Fatalf("set = true (%q), want false", reason)
				}
			})
		}
	}
}

// With a consent variable set the factory never reaches preflight or the
// native open: the scope runs on the bd CLI under a named gate.
func TestOpenStoreAtForCityMigrateConsentEnvRefusesNativeOpen(t *testing.T) {
	for _, name := range migrateConsentEnvNames {
		t.Run(name, func(t *testing.T) {
			t.Setenv(nativeForceFallbackEnv, "")
			t.Setenv(BDIgnoreSchemaSkewEnv, "")
			clearMigrateConsentEnv(t)
			t.Setenv(name, "1")
			bd := NewMemStore()
			checker := factoryPreflightChecker("/city", factoryPreflightDoltMetadata(), contract.PreflightBDContext{Backend: "dolt", DoltMode: "server"})
			checker.BDContext = func(string) (contract.PreflightBDContext, error) {
				t.Fatalf("preflight ran while %s is set", name)
				return contract.PreflightBDContext{}, nil
			}
			result, err := OpenStoreAtForCity(context.Background(), StoreOpenOptions{
				ScopeRoot:        "/city",
				Provider:         "bd",
				PreflightChecker: checker,
				OpenBdStore:      func() (Store, error) { return bd, nil },
				OpenNativeStore: func() (Store, error) {
					t.Fatalf("native open attempted while %s is set", name)
					return nil, nil
				},
			})
			if err != nil {
				t.Fatalf("OpenStoreAtForCity: %v", err)
			}
			if result.Store != Store(bd) || result.Diagnostic.Store != storeNameBdStore {
				t.Fatalf("store = %T / %q, want the bd store", result.Store, result.Diagnostic.Store)
			}
			if result.Diagnostic.PreflightGate != BeadsGateMigrateConsentEnv {
				t.Fatalf("gate = %q, want %q", result.Diagnostic.PreflightGate, BeadsGateMigrateConsentEnv)
			}
			if !strings.Contains(result.Diagnostic.PreflightReason, name) {
				t.Fatalf("reason = %q, want it to name %s", result.Diagnostic.PreflightReason, name)
			}
			if result.Diagnostic.ExpectedFallback {
				t.Fatal("ExpectedFallback = true; an operator-set consent variable is not an expected fallback")
			}
		})
	}
}

// Every native open, not only the factory's, refuses before the library sees
// the store: the binding engine and the stand-down reopen reach the library
// through the same two functions.
func TestNativeOpensRefuseUnderMigrateConsentEnv(t *testing.T) {
	old := nativeDoltOpenBestAvailable
	nativeDoltOpenBestAvailable = func(context.Context, string) (beadslib.Storage, error) {
		t.Fatal("the linked library was asked to open a store while a migration consent variable is set")
		return nil, nil
	}
	t.Cleanup(func() { nativeDoltOpenBestAvailable = old })
	for _, name := range migrateConsentEnvNames {
		t.Run(name, func(t *testing.T) {
			clearMigrateConsentEnv(t)
			t.Setenv(name, "1")
			for label, open := range map[string]func() error{
				"scoped": func() error {
					_, _, err := openNativeStorage(context.Background(), t.TempDir(), nil, false)
					return err
				},
				"without ambient env": func() error {
					_, _, err := openNativeStorageWithoutAmbientEnvWithCredentialCommand(context.Background(), t.TempDir(), "", false)
					return err
				},
			} {
				err := open()
				if !errors.Is(err, ErrNativeOpenMigrateConsent) {
					t.Fatalf("%s open error = %v, want ErrNativeOpenMigrateConsent", label, err)
				}
				if !strings.Contains(err.Error(), name) {
					t.Fatalf("%s open error = %q, want it to name %s", label, err, name)
				}
			}
		})
	}
}
