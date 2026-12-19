package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/beads/contract"
)

// requireNativeSchemaAtLibraryWith is admitNativeSchemaWith for an open of the
// scope /city that is not a gateway's: cursors it cannot read are refused.
func requireNativeSchemaAtLibraryWith(ctx context.Context, read func(ctx context.Context, scope string) (main, ignored int, ok bool, err error)) error {
	_, err := admitNativeSchemaWith(ctx, read, func() bool { return false }, "/city")
	return err
}

// Every native open and reopen of a city or rig store reads both schema
// cursors first and hands the store to the linked library only when both are
// exactly the library's (gate finding 1: no open may migrate either lane).
func TestRequireNativeSchemaAtLibraryAdmitsOnlyTheLibrarysCursors(t *testing.T) {
	libMain, libIgnored := beads.PinnedSchemaCursors()
	at := func(main, ignored int) func(context.Context, string) (int, int, bool, error) {
		return func(context.Context, string) (int, int, bool, error) { return main, ignored, true, nil }
	}
	ctx := context.Background()
	if err := requireNativeSchemaAtLibraryWith(ctx, at(libMain, libIgnored)); err != nil {
		t.Fatalf("a store at the library's cursors was refused: %v", err)
	}
	for name, read := range map[string]func(context.Context, string) (int, int, bool, error){
		"bd 1.3.1 store":         at(73, 29),
		"mixed-lane store":       at(libMain, 29),
		"ignored lane ahead":     at(libMain, libIgnored+1),
		"fresh database":         at(0, 0),
		"main lane behind alone": at(libMain-1, libIgnored),
	} {
		if err := requireNativeSchemaAtLibraryWith(ctx, read); !beads.IsNativeSchemaMismatch(err) {
			t.Fatalf("%s: err = %v, want a NativeSchemaMismatchError", name, err)
		}
	}

	// A store gc cannot read is refused, never opened on faith.
	readErr := errors.New("dial tcp 127.0.0.1:3307: connection refused")
	err := requireNativeSchemaAtLibraryWith(ctx, func(context.Context, string) (int, int, bool, error) { return 0, 0, false, readErr })
	if !errors.Is(err, readErr) || !strings.Contains(err.Error(), "before the linked beads library opens it") {
		t.Fatalf("unreadable cursors: err = %v, want the read error, named", err)
	}
	err = requireNativeSchemaAtLibraryWith(ctx, func(context.Context, string) (int, int, bool, error) { return 0, 0, false, nil })
	if err == nil || !strings.Contains(err.Error(), "cannot be read over SQL") {
		t.Fatalf("cursors not readable: err = %v, want a refusal", err)
	}
}

// Round-2 finding 6 on PR 210: a reconnect's cursor read whose query blocks
// is bounded by the reconnect's own context, not by a fresh five-second
// background one, so it cannot outlast the caller's deadline.
func TestRequireNativeSchemaAtLibraryHonorsTheReconnectDeadline(t *testing.T) {
	db := sql.OpenDB(blockingCursorConnector{})
	t.Cleanup(func() { _ = db.Close() })
	read := preflightDatabaseSchemaCursorsReaderWith(
		func(string) (contract.DoltConnectionTarget, bool, error) {
			return contract.DoltConnectionTarget{Host: "127.0.0.1", Port: "3307", Database: "gascity", DoltMode: "server"}, true, nil
		},
		func(contract.DoltConnectionTarget) (*sql.DB, error) { return db, nil },
	)
	const deadline = 100 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), deadline)
	defer cancel()
	start := time.Now()
	err := requireNativeSchemaAtLibraryWith(ctx, read)
	elapsed := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want the reconnect's deadline", err)
	}
	if elapsed >= schemaCursorReadTimeout/2 {
		t.Fatalf("the blocked cursor read took %v under a %v reconnect deadline; it ran on its own %v budget", elapsed, deadline, schemaCursorReadTimeout)
	}
}

// blockingCursorConnector serves a connection whose every query blocks until
// its context ends: a Dolt server that accepted the connection and stalled.
type blockingCursorConnector struct{}

func (blockingCursorConnector) Connect(context.Context) (driver.Conn, error) {
	return blockingCursorConn{}, nil
}

func (blockingCursorConnector) Driver() driver.Driver { return blockingCursorDriver{} }

type blockingCursorDriver struct{}

func (blockingCursorDriver) Open(string) (driver.Conn, error) { return blockingCursorConn{}, nil }

type blockingCursorConn struct{}

func (blockingCursorConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("blockingCursorConn: Prepare is not supported")
}

func (blockingCursorConn) Close() error { return nil }

func (blockingCursorConn) Begin() (driver.Tx, error) {
	return nil, errors.New("blockingCursorConn: Begin is not supported")
}

//nolint:unparam // driver.QueryerContext's signature; a stalled query never yields rows
func (blockingCursorConn) QueryContext(ctx context.Context, _ string, _ []driver.NamedValue) (driver.Rows, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}
