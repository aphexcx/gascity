package main

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/gastownhall/gascity/internal/beads"
)

// admitNativeSchemaWith is the check every native open and reopen of a city or
// rig store runs before it hands the store to the linked beads library. The
// library has no open that leaves a store's schema alone, so a store behind it
// would be migrated at the open; the read-path reconnect reopens without a
// preflight, and this is what keeps it from doing so.
//
// It reads the store's two schema cursors over SQL, through the same reader as
// the preflight's schema_compat check, under ctx (bounded further by
// schemaCursorReadTimeout, so a reconnect's own deadline bounds it), and
// refuses unless both are exactly the library's own. Cursors it cannot read
// are refused too, except on an open that authenticates as a gateway (gateway
// reports it): the library opens that without its schema init, so the open
// itself migrates neither lane, and the caller verifies both cursors over the
// open's own connection before the store serves (verifyAfterOpen).
func admitNativeSchemaWith(ctx context.Context, read func(ctx context.Context, scope string) (main, ignored int, ok bool, err error), gateway func() bool, scopeRoot string) (verifyAfterOpen bool, err error) {
	main, ignored, ok, readErr := read(ctx, scopeRoot)
	if readErr == nil && ok {
		return false, beads.CheckNativeSchemaCursors(scopeRoot, main, ignored)
	}
	if gateway() {
		return true, nil
	}
	if readErr != nil {
		return false, fmt.Errorf("native open of the beads store at %s: reading its schema cursors before the linked beads library opens it: %w", scopeRoot, readErr)
	}
	return false, fmt.Errorf("native open of the beads store at %s: its schema cursors cannot be read over SQL, and the linked beads library would migrate a store behind it at the open", scopeRoot)
}

// nativeOpenIsGateway reports whether a native open of scopeRoot with env
// authenticates as a gateway: an external, non-proxied endpoint (server
// mode) whose open carries a credential command. The linked library applies a
// configured credential command before it consults any server user, and a
// non-empty command either yields an identity or fails the open, so such an
// open always sets the library's Gateway config, under which its schema init
// never runs (beads internal/storage/dolt/gateway_credential.go, store.go).
// That holds only for the command the open hands the library, which is why
// both opens below pass nativeOpenCredentialCommand(env) explicitly.
func nativeOpenIsGateway(cityPath, scopeRoot string, env map[string]string) bool {
	if nativeOpenCredentialCommand(env) == "" {
		return false
	}
	target, ok, err := canonicalScopeDoltTarget(cityPath, scopeRoot)
	return err == nil && ok && target.External && !strings.EqualFold(strings.TrimSpace(target.DoltMode), "proxied-server")
}

// nativeOpenCredentialCommand is the credential command the projected env
// selected for a native open (GC_DOLT_CRED_CMD first; bd_env.go). Admission
// decides on this value and the open projects this same value for the linked
// library, under the native open's env lock: the scoped projection leaves the
// key alone, so the library would otherwise run an ambient command or none.
func nativeOpenCredentialCommand(env map[string]string) string {
	return strings.TrimSpace(env["BEADS_DOLT_CREDENTIAL_COMMAND"])
}

// preflightNativeOpenIsGatewayReader is the preflight's NativeOpenIsGateway
// for the city: it projects the env a native open of the scope would carry.
// It is asked only for an external endpoint whose cursors gc could not read.
func preflightNativeOpenIsGatewayReader(cityPath string) func(scope string) bool {
	return func(scope string) bool {
		env, err := nativeDoltOpenEnvForScope(cityPath, nil, scope)
		if err != nil {
			return false
		}
		return nativeOpenIsGateway(cityPath, scope, env)
	}
}

// openNativeDoltStoreAtLibrarySchema is the native open of a city or rig
// store: the store is handed to the linked library only at its exact schema,
// proven before the open, or, for a gateway open of an endpoint gc cannot
// read, over the open's own connection before it is returned. A store found
// off the library's schema there is closed and refused with the
// *beads.NativeSchemaMismatchError the factory reads as its expected bd CLI
// fallback.
func openNativeDoltStoreAtLibrarySchema(ctx context.Context, cityPath, scopeRoot string, env map[string]string, opts ...beads.NativeDoltStoreOption) (*beads.NativeDoltStore, error) {
	verify, err := admitNativeSchemaWith(ctx, preflightDatabaseSchemaCursorsContextReader(cityPath),
		func() bool { return nativeOpenIsGateway(cityPath, scopeRoot, env) }, scopeRoot)
	if err != nil {
		return nil, err
	}
	store, err := beads.OpenNativeDoltStoreAtWithCredentialCommand(ctx, scopeRoot, env, nativeOpenCredentialCommand(env), opts...)
	if err != nil || !verify {
		return store, err
	}
	readCtx, cancel := context.WithTimeout(ctx, schemaCursorReadTimeout)
	defer cancel()
	main, ignored, err := beads.ReadNativeDoltStoreSchemaCursors(readCtx, store)
	if err := verifiedGatewaySchema(scopeRoot, main, ignored, err); err != nil {
		if closeErr := store.CloseStore(); closeErr != nil {
			return nil, errors.Join(err, fmt.Errorf("closing the refused native store at %s: %w", scopeRoot, closeErr))
		}
		return nil, err
	}
	return store, nil
}

// openNativeStorageAtLibrarySchema is openNativeDoltStoreAtLibrarySchema for
// the read-path reconnect's reopen, which hands back bare storage.
func openNativeStorageAtLibrarySchema(ctx context.Context, cityPath, scopeRoot string, env map[string]string) (beads.NativeStorage, error) {
	verify, err := admitNativeSchemaWith(ctx, preflightDatabaseSchemaCursorsContextReader(cityPath),
		func() bool { return nativeOpenIsGateway(cityPath, scopeRoot, env) }, scopeRoot)
	if err != nil {
		return nil, err
	}
	storage, err := beads.OpenNativeStorageWithCredentialCommand(ctx, scopeRoot, env, nativeOpenCredentialCommand(env))
	if err != nil || !verify {
		return storage, err
	}
	readCtx, cancel := context.WithTimeout(ctx, schemaCursorReadTimeout)
	defer cancel()
	main, ignored, err := beads.ReadNativeStorageSchemaCursors(readCtx, storage)
	if err := verifiedGatewaySchema(scopeRoot, main, ignored, err); err != nil {
		if closeErr := storage.Close(); closeErr != nil {
			return nil, errors.Join(err, fmt.Errorf("closing the refused native storage at %s: %w", scopeRoot, closeErr))
		}
		return nil, err
	}
	return storage, nil
}

// verifiedGatewaySchema is the after-open half of a gateway open's admission.
func verifiedGatewaySchema(scopeRoot string, main, ignored int, readErr error) error {
	if readErr != nil {
		return fmt.Errorf("native open of the beads store at %s: reading its schema cursors over its own gateway connection: %w", scopeRoot, readErr)
	}
	return beads.CheckNativeSchemaCursors(scopeRoot, main, ignored)
}
