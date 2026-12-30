package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/gastownhall/gascity/internal/doltpool"
)

type managedDoltSQLHealthReport struct {
	QueryReady      bool
	ReadOnly        string
	ConnectionCount string
}

// managedDoltProbeDatabase is the legacy dedicated probe database name. The
// read-only probe no longer creates or writes to it: Dolt's autostats subsystem
// (statspro) randomly elects one server-wide database to host the on-disk
// stats backing store, and a tiny dedicated DB lost the lottery in production
// by accumulating stats noms it was never meant to hold. The probe now writes
// into a GC-owned table inside a discovered user database instead so it shares
// a backing store with real workload traffic. This constant remains so
// `gc dolt-state reset-probe` can still drop the legacy DB on demand and so
// `gc dolt-state init` can keep rejecting it as a user-supplied database name.
const managedDoltProbeDatabase = "__gc_probe"

const managedDoltProbeTable = "__gc_read_only_probe"

var errManagedDoltNoUserDatabase = errors.New("no user database available for managed Dolt read-only probe")

var (
	managedDoltQueryProbeDirectFn      = managedDoltQueryProbeDirect
	managedDoltReadOnlyStateDirectFn   = managedDoltReadOnlyStateDirect
	managedDoltConnectionCountDirectFn = managedDoltConnectionCountDirect
	managedDoltResetProbeDirectFn      = managedDoltResetProbeDirect
	managedDoltSQLCommandTimeout       = 5 * time.Second
)

// managedDoltSystemDatabases lists databases that the read-only probe must not
// pick as its write target. `__gc_probe` is included so existing legacy data
// is left in place while we migrate off of it.
var managedDoltSystemDatabases = map[string]struct{}{
	"information_schema":     {},
	"mysql":                  {},
	"dolt":                   {},
	"dolt_cluster":           {},
	"performance_schema":     {},
	"sys":                    {},
	managedDoltProbeDatabase: {},
}

// managedDoltReadOnlyProbeStatementsFor returns the read-only probe statements
// for db. Each invocation creates the persistent GC-owned probe table inside db
// (idempotent), rewrites a single row to test writability, and registers the
// table in dolt_ignore so history flattening can never first-commit it: a
// non-ignored table that lives only in the working set is committed by the
// compaction flatten's `DOLT_COMMIT -Am`, which drifts the database hash and
// quarantines GC for that database (hq June 2026, daa 2026-08-04). The
// registration is last so a read-only server still fails on the CREATE or
// REPLACE, which is what the read-only classification keys on, and it uses
// INSERT IGNORE so an operator's explicit `ignored = 0` override survives.
// The probe opens with USE because dolt_ignore is a session-root-backed system
// table: both probe paths (the dolt CLI over --host and the direct driver)
// connect with no default schema, and writing dolt_ignore through a qualified
// name on such a session fails with "no root value found in session" — USE is
// read-only, so the read-only classification still keys on the CREATE/REPLACE.
// db must be a real user database; the empty string returns nil so the caller
// can skip the probe entirely. The database identifier is backtick-quoted
// because Dolt derives DB names from repository directory names, which can start
// with a digit or contain other characters that need quoting.
func managedDoltReadOnlyProbeStatementsFor(db string) []string {
	db = strings.TrimSpace(db)
	if db == "" {
		return nil
	}
	quotedDB := managedDoltQuoteIdent(db)
	target := quotedDB + "." + managedDoltQuoteIdent(managedDoltProbeTable)
	return []string{
		"USE " + quotedDB,
		"CREATE TABLE IF NOT EXISTS " + target + " (k INT PRIMARY KEY)",
		"REPLACE INTO " + target + " VALUES (1)",
		"INSERT IGNORE INTO " + quotedDB + ".`dolt_ignore` (pattern, ignored) VALUES ('" + managedDoltProbeTable + "', 1)",
	}
}

// managedDoltQuoteIdent backtick-quotes a SQL identifier and escapes any
// embedded backticks by doubling them (MySQL convention).
func managedDoltQuoteIdent(name string) string {
	return "`" + strings.ReplaceAll(name, "`", "``") + "`"
}

// managedDoltReadOnlyProbeSQLFor joins managedDoltReadOnlyProbeStatementsFor
// into a single semicolon-terminated SQL string suitable for passing to
// `dolt sql -q`.
func managedDoltReadOnlyProbeSQLFor(db string) string {
	stmts := managedDoltReadOnlyProbeStatementsFor(db)
	if len(stmts) == 0 {
		return ""
	}
	return strings.Join(stmts, "; ") + ";"
}

// managedDoltClientErrnos are the failures of a dial that speak of the dialing
// process or its host, never of the server.
var managedDoltClientErrnos = []syscall.Errno{
	syscall.EADDRNOTAVAIL,          // no local address or port
	syscall.EMFILE, syscall.ENFILE, // no file handle
	syscall.ENOBUFS, syscall.ENOMEM, syscall.EAGAIN, // no buffer, memory or process
	syscall.EPERM, syscall.EACCES, // not allowed to connect
	syscall.ENETDOWN, syscall.ENETUNREACH, syscall.EHOSTUNREACH, // no network
}

// managedDoltClientFault reports whether err says that this client could not
// ask or could not read the answer: it cannot dial, start the dolt program,
// open a file or parse what the program wrote. That says nothing about the
// server.
func managedDoltClientFault(err error) bool {
	var noProgram *exec.Error
	var noFile *fs.PathError
	var noAnswer *csv.ParseError
	if errors.As(err, &noProgram) || errors.As(err, &noFile) || errors.As(err, &noAnswer) {
		return true
	}
	var errno syscall.Errno
	return errors.As(err, &errno) && slices.Contains(managedDoltClientErrnos, errno)
}

// managedDoltWriteError is a write check's error at the write itself. Any other
// error of the check came before it, from the connection or from the search for
// a database, and says nothing about whether the server takes writes.
type managedDoltWriteError struct{ err error }

func (e managedDoltWriteError) Error() string { return e.err.Error() }
func (e managedDoltWriteError) Unwrap() error { return e.err }

func isManagedDoltWriteError(err error) bool {
	var write managedDoltWriteError
	return errors.As(err, &write)
}

func managedDoltQueryProbe(host, port, user string) error {
	return managedDoltQueryProbeWithin(host, port, user, managedDoltSQLCommandTimeout)
}

// managedDoltQueryProbeWithin asks the server the plain query and waits for the
// answer no longer than limit.
func managedDoltQueryProbeWithin(host, port, user string, limit time.Duration) error {
	if managedDoltPassword() != "" {
		return managedDoltQueryProbeDirectFn(host, port, user, limit)
	}
	_, err := runManagedDoltSQLWithin(context.Background(), limit, host, port, user, "-r", "csv", "-q", "SELECT COUNT(*) AS cnt FROM information_schema.SCHEMATA")
	if err == nil {
		return nil
	}
	if strings.TrimSpace(err.Error()) == "" {
		return fmt.Errorf("query probe failed")
	}
	return err
}

func managedDoltReadOnlyState(host, port, user string) (string, error) {
	if managedDoltPassword() != "" {
		return managedDoltReadOnlyStateDirectFn(host, port, user)
	}
	db, err := managedDoltSelectUserDatabase(host, port, user)
	if err != nil {
		return "unknown", err
	}
	if db == "" {
		return "unknown", errManagedDoltNoUserDatabase
	}
	_, err = runManagedDoltSQL(host, port, user, "-q", managedDoltReadOnlyProbeSQLFor(db))
	if err == nil {
		return "false", nil
	}
	if managedDoltSaysReadOnly(err) {
		return "true", nil
	}
	return "unknown", managedDoltWriteError{err}
}

// managedDoltClientLogLine is a line of the dolt program's own log. It speaks
// of the client's side and can name any folder there.
var managedDoltClientLogLine = regexp.MustCompile(`time="[^"]*" level=.*`)

// managedDoltSaysReadOnly reports whether the error of a failed write holds the
// server's word that it is read-only.
func managedDoltSaysReadOnly(err error) bool {
	msg := strings.ToLower(managedDoltClientLogLine.ReplaceAllString(err.Error(), ""))
	return strings.Contains(msg, "read only") || strings.Contains(msg, "read-only")
}

// managedDoltSelectUserDatabase returns the first database from SHOW DATABASES
// that is not a system database. It returns "" when the server has no user database.
func managedDoltSelectUserDatabase(host, port, user string) (string, error) {
	dbs, err := managedDoltSelectUserDatabases(host, port, user)
	if err != nil || len(dbs) == 0 {
		return "", err
	}
	return dbs[0], nil
}

func managedDoltSelectUserDatabases(host, port, user string) ([]string, error) {
	out, err := runManagedDoltSQL(host, port, user, "-r", "csv", "-q", "SHOW DATABASES")
	if err != nil {
		return nil, err
	}
	return managedDoltUserDatabasesFromCSV(out)
}

// managedDoltFirstUserDatabaseFromCSV parses csv-format `SHOW DATABASES`
// output and returns the first non-system database, or "" when none exist.
func managedDoltFirstUserDatabaseFromCSV(out string) (string, error) {
	dbs, err := managedDoltUserDatabasesFromCSV(out)
	if err != nil || len(dbs) == 0 {
		return "", err
	}
	return dbs[0], nil
}

func managedDoltUserDatabasesFromCSV(out string) ([]string, error) {
	reader := csv.NewReader(strings.NewReader(out))
	reader.FieldsPerRecord = 1
	dbs := []string{}
	for {
		record, err := reader.Read()
		if err == io.EOF {
			return dbs, nil
		}
		if err != nil {
			return nil, fmt.Errorf("parse SHOW DATABASES csv: %w", err)
		}
		dbs = append(dbs, managedDoltUserDatabases(record)...)
	}
}

// managedDoltFirstUserDatabase scans database names and returns the first non-system
// database, or "" when none exist.
func managedDoltFirstUserDatabase(lines []string) string {
	dbs := managedDoltUserDatabases(lines)
	if len(dbs) == 0 {
		return ""
	}
	return dbs[0]
}

func managedDoltUserDatabases(lines []string) []string {
	dbs := []string{}
	for _, line := range lines {
		name := strings.TrimSpace(line)
		if name == "" {
			continue
		}
		if strings.EqualFold(name, "Database") {
			continue
		}
		if _, system := managedDoltSystemDatabases[strings.ToLower(name)]; system {
			continue
		}
		dbs = append(dbs, name)
	}
	return dbs
}

func managedDoltConnectionCount(host, port, user string) (string, error) {
	if managedDoltPassword() != "" {
		return managedDoltConnectionCountDirectFn(host, port, user)
	}
	out, err := runManagedDoltSQL(host, port, user, "-r", "csv", "-q", "SELECT COUNT(*) AS cnt FROM information_schema.PROCESSLIST")
	if err != nil {
		return "", err
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		_, parseErr := strconv.Atoi(line)
		if parseErr == nil {
			return line, nil
		}
		return "", fmt.Errorf("parse connection count %q: %w", line, parseErr)
	}
	return "", fmt.Errorf("parse connection count from %q", strings.TrimSpace(out))
}

// managedDoltHealthCheck asks the server a query and, with checkReadOnly,
// whether it takes writes. An error beside a query-ready report is the write
// check's, any other the query's. The connection count is optional: one that
// fails is left blank.
func managedDoltHealthCheck(host, port, user string, checkReadOnly bool) (managedDoltSQLHealthReport, error) {
	if err := managedDoltQueryProbe(host, port, user); err != nil {
		return managedDoltSQLHealthReport{}, err
	}
	report := managedDoltSQLHealthReport{
		QueryReady: true,
		ReadOnly:   "false",
	}
	if checkReadOnly {
		var err error
		if report, err = managedDoltWriteCheck(host, port, user); err != nil {
			return report, err
		}
	}
	if count, err := managedDoltConnectionCount(host, port, user); err == nil {
		report.ConnectionCount = count
	}
	return report, nil
}

// managedDoltWriteCheck is the health check of a server that has just answered
// the plain query: it asks only whether the server takes writes. A caller with a
// deadline has no time to hear the same answer twice.
func managedDoltWriteCheck(host, port, user string) (managedDoltSQLHealthReport, error) {
	state, err := managedDoltReadOnlyState(host, port, user)
	if err != nil && !errors.Is(err, errManagedDoltNoUserDatabase) {
		return managedDoltSQLHealthReport{QueryReady: true, ReadOnly: "unknown"}, err
	}
	return managedDoltSQLHealthReport{QueryReady: true, ReadOnly: state}, nil
}

func managedDoltHealthCheckFields(report managedDoltSQLHealthReport) []string {
	if !report.QueryReady {
		return []string{"query_ready\tfalse"}
	}
	return []string{
		"query_ready\ttrue",
		"read_only\t" + report.ReadOnly,
		"connection_count\t" + report.ConnectionCount,
	}
}

func managedDoltPassword() string {
	return strings.TrimSpace(os.Getenv("GC_DOLT_PASSWORD"))
}

// managedDoltOpenDB returns the shared pooled server-level *sql.DB (no
// database selected) for a managed Dolt endpoint. The handle is owned by
// internal/doltpool — callers must NOT Close it.
func managedDoltOpenDB(host, port, user string) (*sql.DB, error) {
	host = managedDoltConnectHost(host)
	port = strings.TrimSpace(port)
	if port == "" {
		return nil, fmt.Errorf("missing port")
	}
	user = strings.TrimSpace(user)
	if user == "" {
		user = "root"
	}
	return doltpool.Open(host, port, user, managedDoltPassword(), "")
}

func managedDoltQueryProbeDirect(host, port, user string, limit time.Duration) error {
	db, err := managedDoltOpenDB(host, port, user)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		return err
	}
	var cnt int64
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) AS cnt FROM information_schema.SCHEMATA").Scan(&cnt); err != nil {
		return err
	}
	return nil
}

func managedDoltReadOnlyStateDirect(host, port, user string) (string, error) {
	db, err := managedDoltOpenDB(host, port, user)
	if err != nil {
		return "unknown", err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		return "unknown", err
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return "unknown", err
	}
	defer conn.Close() //nolint:errcheck
	return managedDoltReadOnlyStateFromConn(ctx, conn)
}

func managedDoltReadOnlyStateFromConn(ctx context.Context, conn *sql.Conn) (string, error) {
	userDB, err := managedDoltSelectUserDatabaseFromConn(ctx, conn)
	if err != nil {
		return "unknown", err
	}
	if userDB == "" {
		return "unknown", errManagedDoltNoUserDatabase
	}
	for i, query := range managedDoltReadOnlyProbeStatementsFor(userDB) {
		if _, err := conn.ExecContext(ctx, query); err != nil {
			if managedDoltSaysReadOnly(err) {
				return "true", nil
			}
			if i == 0 { // USE, the one statement that writes nothing
				return "unknown", err
			}
			return "unknown", managedDoltWriteError{err}
		}
	}
	return "false", nil
}

func managedDoltSelectUserDatabaseFromConn(ctx context.Context, conn *sql.Conn) (string, error) {
	dbs, err := managedDoltSelectUserDatabasesFromConn(ctx, conn)
	if err != nil || len(dbs) == 0 {
		return "", err
	}
	return dbs[0], nil
}

func managedDoltSelectUserDatabasesFromConn(ctx context.Context, conn *sql.Conn) ([]string, error) {
	rows, err := conn.QueryContext(ctx, "SHOW DATABASES")
	if err != nil {
		return nil, err
	}
	defer rows.Close() //nolint:errcheck
	names := []string{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return managedDoltUserDatabases(names), nil
}

func managedDoltConnectionCountDirect(host, port, user string) (string, error) {
	db, err := managedDoltOpenDB(host, port, user)
	if err != nil {
		return "", err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		return "", err
	}
	var count int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) AS cnt FROM information_schema.PROCESSLIST").Scan(&count); err != nil {
		return "", err
	}
	return strconv.Itoa(count), nil
}

func managedDoltResetProbe(host, port, user string) error {
	if managedDoltPassword() != "" {
		return managedDoltResetProbeDirectFn(host, port, user)
	}
	if _, err := runManagedDoltSQL(host, port, user, "-q", "DROP DATABASE IF EXISTS "+managedDoltProbeDatabase); err != nil {
		return err
	}
	dbs, err := managedDoltSelectUserDatabases(host, port, user)
	if err != nil {
		return err
	}
	for _, db := range dbs {
		if _, err := runManagedDoltSQL(host, port, user, "-q", managedDoltDropProbeTableSQLFor(db)); err != nil {
			return err
		}
	}
	return nil
}

func managedDoltResetProbeDirect(host, port, user string) error {
	db, err := managedDoltOpenDB(host, port, user)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, "DROP DATABASE IF EXISTS "+managedDoltProbeDatabase); err != nil {
		return err
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close() //nolint:errcheck
	dbs, err := managedDoltSelectUserDatabasesFromConn(ctx, conn)
	if err != nil {
		return err
	}
	for _, userDB := range dbs {
		if _, err := conn.ExecContext(ctx, managedDoltDropProbeTableSQLFor(userDB)); err != nil {
			return err
		}
	}
	return nil
}

func managedDoltDropProbeTableSQLFor(db string) string {
	return "DROP TABLE IF EXISTS " + managedDoltQuoteIdent(db) + "." + managedDoltQuoteIdent(managedDoltProbeTable)
}

func runManagedDoltSQL(host, port, user string, args ...string) (string, error) {
	return runManagedDoltSQLContext(context.Background(), host, port, user, args...)
}

// runManagedDoltSQLContext is the context-aware form of runManagedDoltSQL: the
// command is bounded by both managedDoltSQLCommandTimeout and the caller's ctx,
// so a hung server cannot outlive a canceled reconcile tick.
func runManagedDoltSQLContext(parent context.Context, host, port, user string, args ...string) (string, error) {
	return runManagedDoltSQLWithin(parent, managedDoltSQLCommandTimeout, host, port, user, args...)
}

// runManagedDoltSQLWithin is runManagedDoltSQLContext with a time limit of the
// caller's own. The answer is the program's standard output alone: beside a
// right answer the program can write warnings to standard error, for one about
// each folder below its working directory that it may not read. An error holds
// the words of both.
func runManagedDoltSQLWithin(parent context.Context, limit time.Duration, host, port, user string, args ...string) (string, error) {
	host = managedDoltConnectHost(host)
	port = strings.TrimSpace(port)
	if port == "" {
		return "", fmt.Errorf("missing port")
	}
	user = strings.TrimSpace(user)
	if user == "" {
		user = "root"
	}
	baseArgs := []string{
		"--host", host,
		"--port", port,
		"--user", user,
		"--password", managedDoltPassword(),
		"--no-tls",
		"sql",
	}
	ctx, cancel := context.WithTimeout(parent, limit)
	defer cancel()
	cmd := exec.CommandContext(ctx, "dolt", append(baseArgs, args...)...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	msg := strings.TrimSpace(stderr.String() + "\n" + stdout.String())
	if ctx.Err() == context.DeadlineExceeded {
		if msg != "" {
			return "", fmt.Errorf("timed out after %s: %w: %s", limit, ctx.Err(), msg)
		}
		return "", fmt.Errorf("timed out after %s: %w", limit, ctx.Err())
	}
	if err == nil {
		return stdout.String(), nil
	}
	if msg == "" {
		return "", err
	}
	return "", managedDoltProgramError(net.JoinHostPort(host, port), msg)
}

// managedDoltProgramError is an error in the dolt program's own words. The
// program reports a failed dial as text only, so the errno of a client's fault
// is read back from it. Only a dial of addr counts: a server can relay the
// same words about a file or a remote of its own.
func managedDoltProgramError(addr, output string) error {
	if _, dial, ok := strings.Cut(output, "dial tcp "+addr+": "); ok {
		dial, _, _ = strings.Cut(dial, "\n")
		for _, errno := range managedDoltClientErrnos {
			if strings.HasSuffix(dial, ": "+errno.Error()) {
				before, after, _ := strings.Cut(output, errno.Error())
				return fmt.Errorf("%s%w%s", before, errno, after)
			}
		}
	}
	return errors.New(output)
}
