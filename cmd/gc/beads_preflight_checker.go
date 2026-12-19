package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/beads/contract"
	"github.com/gastownhall/gascity/internal/beads/proxyendpoint"
	"github.com/gastownhall/gascity/internal/fsys"
)

// schemaCursorReadTimeout bounds one read of a scope's two schema cursors.
const schemaCursorReadTimeout = 5 * time.Second

func newBeadsPreflightChecker(cityPath, provider string) contract.PreflightChecker {
	ceilingMain, ceilingIgnored := beads.PinnedSchemaCursors()
	return contract.PreflightChecker{
		FS:                        fsys.OSFS{},
		Provider:                  provider,
		BDContext:                 preflightBDContextReader(cityPath),
		DatabaseProjectID:         preflightDatabaseProjectIDReader(cityPath),
		DeferIdentityToNativeOpen: preflightIdentityDeferredReader(cityPath),
		// An external endpoint gc cannot read is opened natively only through
		// a gateway, which never migrates; its opener verifies the cursors
		// over the gateway connection (openNativeDoltStoreAtLibrarySchema).
		NativeOpenIsGateway: preflightNativeOpenIsGatewayReader(cityPath),
		// The bridge native schema gate (bd_series, schema_compat): never open
		// a store with the linked library when bd is a newer release series or
		// the store is ahead of the library.
		BDVersion:                 preflightBDVersionReader(cityPath),
		PinnedBeadsLibraryVersion: beads.PinnedLibraryVersion,
		DatabaseSchemaCursors:     preflightDatabaseSchemaCursorsReader(cityPath),
		SchemaCeilingMain:         ceilingMain,
		SchemaCeilingIgnored:      ceilingIgnored,
	}
}

// preflightBDVersionReader reads `bd version` through the same city runner,
// environment and PATH the scope's BdStore uses, so the series gate judges
// the bd that would actually serve the scope. bd version opens no store.
//
// Every store open builds a fresh checker, so the answer is kept process-wide
// in preflightBDVersions, keyed on the binary's identity: a process that opens
// stores again and again runs bd version once per bd binary.
func preflightBDVersionReader(cityPath string) func() (string, error) {
	return preflightBDVersionReaderCached(
		bdCommandRunnerForCity(cityPath),
		cityPath,
		func() (string, error) { return resolveBdBinaryForScope(cityPath, cityPath) },
		preflightBDVersions,
	)
}

// preflightBDVersionReaderCached is preflightBDVersionReader with the runner,
// the bd resolver and the cache injected. binary resolves the bd the runner
// would exec; its identity (resolved path, size, mtime) keys the answer, and a
// bd that cannot be stat'ed is read without being kept.
func preflightBDVersionReaderCached(run beads.CommandRunner, cityPath string, binary func() (string, error), cache *bdProbeCache) func() (string, error) {
	read := preflightBDVersionReaderWith(run, cityPath)
	return func() (string, error) {
		// A bd that does not exist for the city is told apart from one that
		// failed to answer: only the first may take the G1 exception.
		path, err := binary()
		if errors.Is(err, errBdNotOnPath) {
			return "", fmt.Errorf("%w: %w", contract.ErrBDNotFound, err)
		}
		return cache.read(cityPath, bdProbeBinaryKey(path, err), read)
	}
}

// workspaceBindingBDVersion is preflightBDVersionReader for a beads-workspace
// binding's city: the bd its series check judges is the bd the city's native
// schema gate and stand-down monitor judge.
func workspaceBindingBDVersion(cityRoot string) (string, error) {
	return preflightBDVersionReader(cityRoot)()
}

func preflightBDVersionReaderWith(run beads.CommandRunner, dir string) func() (string, error) {
	return func() (string, error) {
		out, err := run(dir, "bd", "version")
		if err != nil {
			if errors.Is(err, errBdNotOnPath) || errors.Is(err, exec.ErrNotFound) {
				return "", fmt.Errorf("%w: %w", contract.ErrBDNotFound, err)
			}
			return "", err
		}
		return strings.SplitN(strings.TrimSpace(string(out)), "\n", 2)[0], nil
	}
}

// preflightDatabaseSchemaCursorsReader reads a direct/server scope's schema
// cursors over the same canonical target and pooled handle as the project-id
// reader. It never dials a proxied scope (bd owns that data port) and reports
// ok=false for a scope whose config is not gc's to resolve.
func preflightDatabaseSchemaCursorsReader(cityPath string) func(scope string) (int, int, bool, error) {
	read := preflightDatabaseSchemaCursorsContextReader(cityPath)
	return func(scope string) (int, int, bool, error) {
		return read(context.Background(), scope)
	}
}

// preflightDatabaseSchemaCursorsContextReader is
// preflightDatabaseSchemaCursorsReader under a caller's context: each read is
// bounded by schemaCursorReadTimeout and by ctx, whichever ends first.
func preflightDatabaseSchemaCursorsContextReader(cityPath string) func(ctx context.Context, scope string) (int, int, bool, error) {
	return preflightDatabaseSchemaCursorsReaderWith(
		func(scope string) (contract.DoltConnectionTarget, bool, error) {
			return canonicalScopeDoltTarget(cityPath, scope)
		},
		preflightOpenDoltTarget,
	)
}

func preflightDatabaseSchemaCursorsReaderWith(
	resolve func(scope string) (contract.DoltConnectionTarget, bool, error),
	open func(contract.DoltConnectionTarget) (*sql.DB, error),
) func(ctx context.Context, scope string) (int, int, bool, error) {
	return func(parent context.Context, scope string) (int, int, bool, error) {
		target, ok, err := resolve(scope)
		if err != nil || !ok {
			return 0, 0, false, err
		}
		if target.DoltMode == "proxied-server" {
			return 0, 0, false, nil
		}
		// Pooled handle owned by internal/doltpool; do not Close it. The pinned
		// connection is ours and goes back to the pool.
		db, err := open(target)
		if err != nil {
			return 0, 0, false, err
		}
		ctx, cancel := context.WithTimeout(parent, schemaCursorReadTimeout)
		defer cancel()
		conn, err := db.Conn(ctx)
		if err != nil {
			return 0, 0, false, err
		}
		defer conn.Close() //nolint:errcheck // returns the pinned connection to the pool
		cursors, err := proxyendpoint.ReadCursorsDirect(ctx, conn)
		if err != nil {
			return 0, 0, false, err
		}
		return cursors.Main, cursors.Ignored, true, nil
	}
}

// preflightOpenDoltTarget opens the pooled handle for a canonical target, by
// socket when one is published and by host/port otherwise.
func preflightOpenDoltTarget(target contract.DoltConnectionTarget) (*sql.DB, error) {
	if target.Socket != "" {
		return managedDoltOpenDatabaseSocket(target.Socket, target.User, target.Database)
	}
	return managedDoltOpenDatabase(target.Host, target.Port, target.User, target.Database)
}

// preflightBDContextReader reads `bd context --json` for a scope through the
// city runner, on every call.
//
// Unlike bd version, its answer is not kept between opens. It depends on
// everything the city runner projects into bd's environment for the scope:
// the bd the runner execs, the city's config and ownership journal, and the
// city's and the scope's .beads files. A key that left one of them out would
// serve a stale answer in a long-lived process, and the projection grows with
// the runner.
func preflightBDContextReader(cityPath string) func(scope string) (contract.PreflightBDContext, error) {
	return func(scope string) (contract.PreflightBDContext, error) {
		out, err := bdCommandRunnerForCity(cityPath)(scope, "bd", "context", "--json")
		if err != nil {
			return contract.PreflightBDContext{}, err
		}
		return parsePreflightBDContext(out)
	}
}

func parsePreflightBDContext(out []byte) (contract.PreflightBDContext, error) {
	var raw struct {
		Backend       string `json:"backend"`
		DoltMode      string `json:"dolt_mode"`
		BDVersion     string `json:"bd_version"`
		SchemaVersion int    `json:"schema_version"`
	}
	if err := json.Unmarshal(out, &raw); err != nil {
		return contract.PreflightBDContext{}, fmt.Errorf("parse bd context --json: %w", err)
	}
	return contract.PreflightBDContext{
		Backend:       raw.Backend,
		DoltMode:      raw.DoltMode,
		BDVersion:     raw.BDVersion,
		SchemaVersion: raw.SchemaVersion,
	}, nil
}

// preflightIdentityDeferredReader reports whether a scope resolves to an
// external Dolt endpoint (e.g. a hosted beads-gateway). The direct root/plaintext
// project_id probe cannot authenticate such endpoints, so when it comes back
// unconfirmed the identity check defers to beadslib's native-open verification
// (which authenticates via the credential command and refuses to connect on a
// _project_id mismatch) instead of degrading the scope off the native store.
func preflightIdentityDeferredReader(cityPath string) func(scope string) bool {
	return func(scope string) bool {
		target, ok, err := canonicalScopeDoltTarget(cityPath, scope)
		if err != nil || !ok {
			return false
		}
		return target.External || target.DoltMode == "proxied-server"
	}
}

func preflightDatabaseProjectIDReader(cityPath string) func(scope string) (string, bool, error) {
	return func(scope string) (string, bool, error) {
		target, ok, err := canonicalScopeDoltTarget(cityPath, scope)
		if err != nil || !ok {
			return "", false, err
		}
		if target.DoltMode == "proxied-server" {
			// Identity is verified by the provider-owned proxied connection;
			// there is no direct SQL endpoint to probe here.
			return "", false, nil
		}
		// Pooled handle owned by internal/doltpool; do not Close.
		var db *sql.DB
		if target.Socket != "" {
			db, err = managedDoltOpenDatabaseSocket(target.Socket, target.User, target.Database)
		} else {
			db, err = managedDoltOpenDatabase(target.Host, target.Port, target.User, target.Database)
		}
		if err != nil {
			return "", false, err
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := db.PingContext(ctx); err != nil {
			return "", false, err
		}
		return readDatabaseProjectID(ctx, db)
	}
}
