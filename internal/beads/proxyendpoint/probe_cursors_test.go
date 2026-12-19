package proxyendpoint

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/go-sql-driver/mysql"
)

// The probe's session reads both cursors without an information_schema
// existence probe. Dolt answers information_schema.tables by materializing the
// whole catalog, so on a server holding many databases each probe paid that
// scan twice; the session's connection is private and closed before the probe
// returns, so nothing is left for a failed read to poison.
func TestProbeSessionSendsNoInformationSchemaStatement(t *testing.T) {
	fake := &fakeProbeConnector{
		both:    []int64{66, 26},
		cursors: map[string]int64{mainCursorQuery: 66, ignoredCursorQuery: 26},
	}
	cursors, err := readCursorsOver(context.Background(), fake)
	if err != nil {
		t.Fatalf("readCursorsOver: %v", err)
	}
	if cursors != (Cursors{Main: 66, Ignored: 26}) {
		t.Fatalf("cursors = %v, want main=66 ignored=26", cursors)
	}
	for _, statement := range fake.asked() {
		if strings.Contains(strings.ToLower(statement), "information_schema") {
			t.Fatalf("the probe session sent %q; statements = %q", statement, fake.asked())
		}
	}
	if asked := fake.asked(); !reflect.DeepEqual(asked, []string{bothCursorsQuery}) {
		t.Fatalf("statements = %q, want only the one-round-trip read", asked)
	}
}

// openFakeConn hands out one connection of a fake probe connector.
func openFakeConn(t *testing.T, fake *fakeProbeConnector) *sql.Conn {
	t.Helper()
	db := sql.OpenDB(fake)
	t.Cleanup(func() { _ = db.Close() })
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatalf("db.Conn: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// ReadCursorsDirect is the reader behind schema_compat at every native open and
// every controller stand-down tick (cmd/gc's preflight cursor reader, and the
// reader over a binding engine's own handle). With both lanes present it reads
// them in one round trip, with no existence probe.
func TestReadCursorsDirectReadsBothLanesInOneRoundTrip(t *testing.T) {
	fake := &fakeProbeConnector{both: []int64{74, 31}}
	cursors, err := ReadCursorsDirect(context.Background(), openFakeConn(t, fake))
	if err != nil {
		t.Fatalf("ReadCursorsDirect: %v", err)
	}
	if cursors != (Cursors{Main: 74, Ignored: 31}) {
		t.Fatalf("cursors = %v, want main=74 ignored=31", cursors)
	}
	if asked := fake.asked(); !reflect.DeepEqual(asked, []string{bothCursorsQuery}) {
		t.Fatalf("statements = %q, want only the one-round-trip read", asked)
	}
}

// A database that predates the ignored lane has no ignored-lane table: that
// lane reads as v0, whether the server reports the missing table as MySQL's
// ER_NO_SUCH_TABLE or in Dolt's own words.
func TestReadCursorsDirectReadsAMissingIgnoredLaneAsZero(t *testing.T) {
	for name, missing := range map[string]error{
		"mysql 1146": &mysql.MySQLError{Number: 1146, Message: "Table 'gascity.ignored_schema_migrations' doesn't exist"},
		"dolt":       errors.New("table not found: ignored_schema_migrations"),
	} {
		t.Run(name, func(t *testing.T) {
			fake := &fakeProbeConnector{
				cursors:   map[string]int64{mainCursorQuery: 66},
				queryErrs: map[string]error{bothCursorsQuery: missing, ignoredCursorQuery: missing},
			}
			cursors, err := ReadCursorsDirect(context.Background(), openFakeConn(t, fake))
			if err != nil {
				t.Fatalf("ReadCursorsDirect: %v", err)
			}
			if cursors != (Cursors{Main: 66, Ignored: 0}) {
				t.Fatalf("cursors = %v, want main=66 ignored=0", cursors)
			}
		})
	}
}

// Any other failure is an error, never a cursor of 0: a cursor misread as 0
// would read a store ahead of the library as one behind it.
func TestReadCursorsDirectReturnsOtherErrorsRatherThanZero(t *testing.T) {
	missing := &mysql.MySQLError{Number: 1146, Message: "Table 'gascity.ignored_schema_migrations' doesn't exist"}
	for name, fake := range map[string]*fakeProbeConnector{
		"the combined read": {queryErrs: map[string]error{bothCursorsQuery: &mysql.MySQLError{Number: 1105, Message: "connection reset"}}},
		"a per-lane read": {
			cursors:   map[string]int64{ignoredCursorQuery: 31},
			queryErrs: map[string]error{bothCursorsQuery: missing, mainCursorQuery: errors.New("i/o timeout")},
		},
	} {
		t.Run(name, func(t *testing.T) {
			cursors, err := ReadCursorsDirect(context.Background(), openFakeConn(t, fake))
			if err == nil || !strings.Contains(err.Error(), "schema") {
				t.Fatalf("ReadCursorsDirect = %v, %v; want the read error", cursors, err)
			}
			if cursors != (Cursors{}) {
				t.Fatalf("cursors = %v alongside an error, want none", cursors)
			}
		})
	}
}
