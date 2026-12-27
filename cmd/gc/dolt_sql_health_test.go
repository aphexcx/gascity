package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestManagedDoltReadOnlyProbeStatementsForReturnsNothingForEmptyDB(t *testing.T) {
	for _, db := range []string{"", " ", "\t"} {
		if got := managedDoltReadOnlyProbeStatementsFor(db); got != nil {
			t.Fatalf("managedDoltReadOnlyProbeStatementsFor(%q) = %v, want nil", db, got)
		}
		if got := managedDoltReadOnlyProbeSQLFor(db); got != "" {
			t.Fatalf("managedDoltReadOnlyProbeSQLFor(%q) = %q, want \"\"", db, got)
		}
	}
}

func TestManagedDoltReadOnlyProbeNeverTargetsLegacyDatabase(t *testing.T) {
	for _, db := range []string{"gascity", "gm", "be", "user_db", "003", "name-with-hyphen"} {
		stmts := managedDoltReadOnlyProbeStatementsFor(db)
		joined := managedDoltReadOnlyProbeSQLFor(db)
		for _, q := range append(append([]string{}, stmts...), joined) {
			assertNoManagedDoltProbeLegacyTarget(t, "probe stmts for "+db, q)
			assertNoManagedDoltProbeDrop(t, "probe stmts for "+db, q)
		}
		wantTable := "`" + db + "`.`" + managedDoltProbeTable + "`"
		wantIgnoreTable := "`" + db + "`.`dolt_ignore`"
		wantUse := "USE `" + db + "`"
		for _, q := range stmts {
			if !strings.Contains(q, wantTable) && !strings.Contains(q, wantIgnoreTable) && q != wantUse {
				t.Fatalf("probe stmt for %s missing %q: %s", db, wantTable, q)
			}
			if strings.Contains(q, "`.`__probe`") {
				t.Fatalf("probe stmt for %s uses generic probe table: %s", db, q)
			}
		}
		if !strings.Contains(joined, "REPLACE INTO "+wantTable+" VALUES (1)") {
			t.Fatalf("probe SQL for %s must write to %s: %s", db, wantTable, joined)
		}
	}
}

// TestManagedDoltReadOnlyProbeRegistersIgnoreRuleLast pins the fix for the daa
// 2026-08-04 incident class: an unregistered probe table gets first-committed by
// the compaction flatten's `DOLT_COMMIT -Am`, which drifts the database hash and
// quarantines GC for the database. The rule registration must stay LAST so a
// read-only server still fails on CREATE/REPLACE, which is what the read-only
// classification keys on.
func TestManagedDoltReadOnlyProbeRegistersIgnoreRuleLast(t *testing.T) {
	for _, db := range []string{"gascity", "003", "name-with-hyphen", "with`backtick"} {
		stmts := managedDoltReadOnlyProbeStatementsFor(db)
		if len(stmts) != 4 {
			t.Fatalf("probe stmts for %s = %v, want 4 statements", db, stmts)
		}
		wantIgnore := "INSERT IGNORE INTO " + managedDoltQuoteIdent(db) + ".`dolt_ignore` (pattern, ignored) VALUES ('" + managedDoltProbeTable + "', 1)"
		if stmts[3] != wantIgnore {
			t.Fatalf("probe stmts for %s last statement = %q, want %q", db, stmts[3], wantIgnore)
		}
		// dolt_ignore is a session-root-backed system table: without a current
		// database on the session, a qualified write to it fails with "no root
		// value found in session" on both probe paths (dolt CLI over --host and
		// the direct driver connect with no default schema). USE must come first
		// and must be the only statement before the CREATE — it is read-only, so
		// a read-only server still fails first on the CREATE/REPLACE the
		// classification keys on.
		if stmts[0] != "USE "+managedDoltQuoteIdent(db) {
			t.Fatalf("probe stmts for %s must select the database first: %q", db, stmts[0])
		}
		// Prefix pins alone would accept a CREATE/REPLACE aimed at dolt_ignore,
		// which the relaxed legacy-target loop above also lets through; pin the
		// quoted probe-table target the same way the ignore rule is pinned.
		wantTarget := managedDoltQuoteIdent(db) + "." + managedDoltQuoteIdent(managedDoltProbeTable)
		if !strings.HasPrefix(stmts[1], "CREATE TABLE IF NOT EXISTS ") || !strings.Contains(stmts[1], wantTarget) {
			t.Fatalf("probe stmts for %s must create %s after USE: %q", db, wantTarget, stmts[1])
		}
		if !strings.HasPrefix(stmts[2], "REPLACE INTO ") || !strings.Contains(stmts[2], wantTarget) {
			t.Fatalf("probe stmts for %s must write the probe row into %s third: %q", db, wantTarget, stmts[2])
		}
		if strings.Contains(stmts[3], "REPLACE INTO") {
			t.Fatalf("probe stmts for %s must not REPLACE the ignore rule (an operator ignored=0 override has to survive): %q", db, stmts[3])
		}
		joined := managedDoltReadOnlyProbeSQLFor(db)
		if !strings.HasSuffix(joined, wantIgnore+";") {
			t.Fatalf("probe SQL for %s = %q, want it to end with %q", db, joined, wantIgnore+";")
		}
	}
}

func TestManagedDoltQuoteIdentEscapesBackticks(t *testing.T) {
	cases := map[string]string{
		"gascity":          "`gascity`",
		"003":              "`003`",
		"with`backtick":    "`with``backtick`",
		"name with spaces": "`name with spaces`",
		"":                 "``",
	}
	for in, want := range cases {
		if got := managedDoltQuoteIdent(in); got != want {
			t.Fatalf("managedDoltQuoteIdent(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestManagedDoltFirstUserDatabaseSkipsSystemDatabases(t *testing.T) {
	cases := []struct {
		name  string
		lines []string
		want  string
	}{
		{"all system", []string{"Database", "information_schema", "mysql", "dolt", "dolt_cluster", "performance_schema", "sys", "__gc_probe"}, ""},
		{"first user wins", []string{"Database", "__gc_probe", "dolt_cluster", "performance_schema", "sys", "gascity", "be"}, "gascity"},
		{"case-insensitive system match", []string{"Database", "Information_Schema", "MySQL", "DOLT_CLUSTER", "PERFORMANCE_SCHEMA", "SYS", "__GC_PROBE", "gm"}, "gm"},
		{"empty", []string{}, ""},
		{"only header", []string{"Database"}, ""},
		{"whitespace + blanks ignored", []string{"Database", "", "  ", "gascity"}, "gascity"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := managedDoltFirstUserDatabase(tc.lines); got != tc.want {
				t.Fatalf("managedDoltFirstUserDatabase(%v) = %q, want %q", tc.lines, got, tc.want)
			}
		})
	}
}

func TestManagedDoltFirstUserDatabaseFromCSVHandlesEscapedNames(t *testing.T) {
	got, err := managedDoltFirstUserDatabaseFromCSV("Database\ninformation_schema\n\"tenant,one\"\n")
	if err != nil {
		t.Fatalf("managedDoltFirstUserDatabaseFromCSV() error = %v", err)
	}
	if got != "tenant,one" {
		t.Fatalf("managedDoltFirstUserDatabaseFromCSV() = %q, want tenant,one", got)
	}

	got, err = managedDoltFirstUserDatabaseFromCSV("Database\n\"tenant\"\"two\"\n")
	if err != nil {
		t.Fatalf("managedDoltFirstUserDatabaseFromCSV() quote error = %v", err)
	}
	if got != "tenant\"two" {
		t.Fatalf("managedDoltFirstUserDatabaseFromCSV() = %q, want tenant\"two", got)
	}
}

func TestManagedDoltReadOnlyStateNoUserDatabaseIsUnknown(t *testing.T) {
	binDir := t.TempDir()
	invocationFile := filepath.Join(t.TempDir(), "dolt-invocation.txt")
	writeFakeDoltSQLBinary(t, binDir, invocationFile, `#!/bin/sh
set -eu
printf '%s\n' "$*" >> "$INVOCATION_FILE"
case "$*" in
  *"sql -r csv -q SHOW DATABASES"*)
    printf 'Database\ninformation_schema\nmysql\ndolt\ndolt_cluster\nperformance_schema\nsys\n__gc_probe\n'
    exit 0
    ;;
  *"CREATE TABLE IF NOT EXISTS"*"__gc_read_only_probe"*)
    echo "unexpected write probe without a user database" >&2
    exit 2
    ;;
  *)
    echo "unexpected command: $*" >&2
    exit 2
    ;;
esac
`)
	t.Setenv("INVOCATION_FILE", invocationFile)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	state, err := managedDoltReadOnlyState("127.0.0.1", "3311", "root")
	if err == nil {
		t.Fatal("managedDoltReadOnlyState() error = nil, want no-user-database diagnostic")
	}
	if state != "unknown" {
		t.Fatalf("managedDoltReadOnlyState() state = %q, want unknown", state)
	}
	if !strings.Contains(err.Error(), "no user database") {
		t.Fatalf("managedDoltReadOnlyState() error = %v, want no user database", err)
	}
	invocation, err := os.ReadFile(invocationFile)
	if err != nil {
		t.Fatalf("ReadFile(invocation): %v", err)
	}
	if strings.Contains(string(invocation), "CREATE TABLE IF NOT EXISTS") {
		t.Fatalf("managedDoltReadOnlyState() ran write probe without user database:\n%s", invocation)
	}
}

func TestManagedDoltHealthCheckNoUserDatabaseIsUnknown(t *testing.T) {
	binDir := t.TempDir()
	invocationFile := filepath.Join(t.TempDir(), "dolt-invocation.txt")
	writeFakeDoltSQLBinary(t, binDir, invocationFile, `#!/bin/sh
set -eu
printf '%s\n' "$*" >> "$INVOCATION_FILE"
case "$*" in
  *"sql -r csv -q SELECT COUNT(*) AS cnt FROM information_schema.SCHEMATA"*)
    exit 0
    ;;
  *"sql -r csv -q SHOW DATABASES"*)
    printf 'Database\ninformation_schema\nmysql\ndolt\ndolt_cluster\nperformance_schema\nsys\n__gc_probe\n'
    exit 0
    ;;
  *"sql -r csv -q SELECT COUNT(*) AS cnt FROM information_schema.PROCESSLIST"*)
    printf 'cnt\n0\n'
    exit 0
    ;;
  *"CREATE TABLE IF NOT EXISTS"*)
    echo "unexpected write probe without a user database" >&2
    exit 2
    ;;
  *)
    echo "unexpected command: $*" >&2
    exit 2
    ;;
esac
`)
	t.Setenv("INVOCATION_FILE", invocationFile)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	report, err := managedDoltHealthCheck("127.0.0.1", "3311", "root", true)
	if err != nil {
		t.Fatalf("managedDoltHealthCheck() error = %v", err)
	}
	if !report.QueryReady || report.ReadOnly != "unknown" || report.ConnectionCount != "0" {
		t.Fatalf("managedDoltHealthCheck() = %+v, want query-ready unknown with connection count", report)
	}
	invocation, err := os.ReadFile(invocationFile)
	if err != nil {
		t.Fatalf("ReadFile(invocation): %v", err)
	}
	if strings.Contains(string(invocation), "CREATE TABLE IF NOT EXISTS") {
		t.Fatalf("managedDoltHealthCheck() ran write probe without user database:\n%s", invocation)
	}
}

func TestManagedDoltResetProbeDropsUserProbeTables(t *testing.T) {
	binDir := t.TempDir()
	invocationFile := filepath.Join(t.TempDir(), "dolt-invocation.txt")
	writeFakeDoltSQLBinary(t, binDir, invocationFile, `#!/bin/sh
set -eu
printf '%s\n' "$*" >> "$INVOCATION_FILE"
case "$*" in
  *"sql -r csv -q SHOW DATABASES"*)
    printf 'Database\ngascity\ninformation_schema\nwith-hyphen\n__gc_probe\n'
    exit 0
    ;;
  *"DROP DATABASE IF EXISTS __gc_probe"*)
    exit 0
    ;;
  *"DROP TABLE IF EXISTS"*"__gc_read_only_probe"*)
    exit 0
    ;;
  *)
    echo "unexpected command: $*" >&2
    exit 2
    ;;
esac
`)
	t.Setenv("INVOCATION_FILE", invocationFile)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	if err := managedDoltResetProbe("127.0.0.1", "3311", "root"); err != nil {
		t.Fatalf("managedDoltResetProbe() error = %v", err)
	}
	invocation, err := os.ReadFile(invocationFile)
	if err != nil {
		t.Fatalf("ReadFile(invocation): %v", err)
	}
	text := string(invocation)
	for _, want := range []string{
		"DROP DATABASE IF EXISTS __gc_probe",
		"DROP TABLE IF EXISTS `gascity`.`" + managedDoltProbeTable + "`",
		"DROP TABLE IF EXISTS `with-hyphen`.`" + managedDoltProbeTable + "`",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("managedDoltResetProbe() invocation = %s, want %q", text, want)
		}
	}
	if strings.Contains(text, "information_schema`.`"+managedDoltProbeTable) || strings.Contains(text, "__gc_probe`.`"+managedDoltProbeTable) {
		t.Fatalf("managedDoltResetProbe() dropped probe table in system database:\n%s", text)
	}
}

func TestManagedDoltSystemDatabasesIncludesManagedAndDoltSystemDatabases(t *testing.T) {
	for _, name := range []string{
		"information_schema",
		"mysql",
		"dolt",
		"dolt_cluster",
		"performance_schema",
		"sys",
		managedDoltProbeDatabase,
	} {
		if _, ok := managedDoltSystemDatabases[name]; !ok {
			t.Fatalf("managedDoltSystemDatabases missing %q", name)
		}
	}
}

func assertNoManagedDoltProbeDrop(t *testing.T, label, text string) {
	t.Helper()
	dropProbeDatabase := regexp.MustCompile("(?i)\\bDROP\\s+DATABASE\\s+(IF\\s+EXISTS\\s+)?`?__gc_probe`?")
	dropGenericProbeTable := regexp.MustCompile("(?i)\\bDROP\\s+TABLE\\s+(IF\\s+EXISTS\\s+)?(`?__gc_probe`?\\.)?`?__probe`?")
	dropManagedProbeTable := regexp.MustCompile("(?i)\\bDROP\\s+TABLE\\s+(IF\\s+EXISTS\\s+)?(`?__gc_probe`?\\.)?`?" + regexp.QuoteMeta(managedDoltProbeTable) + "`?")
	if dropProbeDatabase.MatchString(text) {
		t.Fatalf("%s must not drop __gc_probe: %s", label, text)
	}
	if dropGenericProbeTable.MatchString(text) {
		t.Fatalf("%s must not drop generic __probe tables: %s", label, text)
	}
	if dropManagedProbeTable.MatchString(text) {
		t.Fatalf("%s must not drop %s from normal probe paths: %s", label, managedDoltProbeTable, text)
	}
}

// assertNoManagedDoltProbeLegacyTarget enforces that gc CLI probe SQL never
// CREATEs or writes to the legacy `__gc_probe` database — that's what made
// it dolt's stats backing store and accumulated 596k buckets in production.
func assertNoManagedDoltProbeLegacyTarget(t *testing.T, label, text string) {
	t.Helper()
	createLegacy := regexp.MustCompile("(?i)\\bCREATE\\s+(DATABASE|TABLE)\\s+(IF\\s+NOT\\s+EXISTS\\s+)?`?__gc_probe`?")
	writeLegacy := regexp.MustCompile("(?i)\\b(REPLACE|INSERT)\\s+INTO\\s+`?__gc_probe`?")
	if createLegacy.MatchString(text) {
		t.Fatalf("%s must not create __gc_probe: %s", label, text)
	}
	if writeLegacy.MatchString(text) {
		t.Fatalf("%s must not write to __gc_probe: %s", label, text)
	}
}

func TestManagedDoltHealthCheckWithPasswordUsesDirectHelpers(t *testing.T) {
	binDir := t.TempDir()
	invocationFile := filepath.Join(t.TempDir(), "dolt-invocation.txt")
	fakeDolt := filepath.Join(binDir, "dolt")
	if err := os.WriteFile(fakeDolt, []byte("#!/bin/sh\nset -eu\nprintf '%s\\n' \"$*\" >> \"$INVOCATION_FILE\"\nexit 9\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("INVOCATION_FILE", invocationFile)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GC_DOLT_PASSWORD", "secret")

	oldQuery := managedDoltQueryProbeDirectFn
	oldReadOnly := managedDoltReadOnlyStateDirectFn
	oldConnCount := managedDoltConnectionCountDirectFn
	defer func() {
		managedDoltQueryProbeDirectFn = oldQuery
		managedDoltReadOnlyStateDirectFn = oldReadOnly
		managedDoltConnectionCountDirectFn = oldConnCount
	}()

	calledQuery := false
	calledReadOnly := false
	calledConnCount := false
	managedDoltQueryProbeDirectFn = func(host, port, user string, _ time.Duration) error {
		calledQuery = true
		if host != "0.0.0.0" || port != "3311" || user != "root" {
			t.Fatalf("query direct args = %q %q %q", host, port, user)
		}
		return nil
	}
	managedDoltReadOnlyStateDirectFn = func(_, _, _ string) (string, error) {
		calledReadOnly = true
		return "false", nil
	}
	managedDoltConnectionCountDirectFn = func(_, _, _ string) (string, error) {
		calledConnCount = true
		return "7", nil
	}

	report, err := managedDoltHealthCheck("0.0.0.0", "3311", "root", true)
	if err != nil {
		t.Fatalf("managedDoltHealthCheck() error = %v", err)
	}
	if !calledQuery || !calledReadOnly || !calledConnCount {
		t.Fatalf("direct helper calls = query:%v readOnly:%v connCount:%v", calledQuery, calledReadOnly, calledConnCount)
	}
	if !report.QueryReady || report.ReadOnly != "false" || report.ConnectionCount != "7" {
		t.Fatalf("managedDoltHealthCheck() = %+v", report)
	}
	if invocation, err := os.ReadFile(invocationFile); err == nil && strings.TrimSpace(string(invocation)) != "" {
		t.Fatalf("dolt argv should not be used when GC_DOLT_PASSWORD is set: %s", string(invocation))
	}
}

func TestManagedDoltHealthCheckWithPasswordPropagatesReadOnlyProbeErrors(t *testing.T) {
	t.Setenv("GC_DOLT_PASSWORD", "secret")

	oldQuery := managedDoltQueryProbeDirectFn
	oldReadOnly := managedDoltReadOnlyStateDirectFn
	oldConnCount := managedDoltConnectionCountDirectFn
	defer func() {
		managedDoltQueryProbeDirectFn = oldQuery
		managedDoltReadOnlyStateDirectFn = oldReadOnly
		managedDoltConnectionCountDirectFn = oldConnCount
	}()

	managedDoltQueryProbeDirectFn = func(_, _, _ string, _ time.Duration) error {
		return nil
	}
	managedDoltReadOnlyStateDirectFn = func(_, _, _ string) (string, error) {
		return "unknown", errors.New("read-only probe failed")
	}
	managedDoltConnectionCountDirectFn = func(_, _, _ string) (string, error) {
		t.Fatal("connection count should not run after read-only probe failure")
		return "", nil
	}

	report, err := managedDoltHealthCheck("127.0.0.1", "3311", "root", true)
	if err == nil {
		t.Fatal("managedDoltHealthCheck() error = nil, want read-only probe failure")
	}
	if !strings.Contains(err.Error(), "read-only probe failed") {
		t.Fatalf("managedDoltHealthCheck() error = %v, want read-only probe failure", err)
	}
	if !report.QueryReady || report.ReadOnly != "unknown" {
		t.Fatalf("managedDoltHealthCheck() = %+v, want the answered query beside the failed probe", report)
	}

	queryErr := errors.New("query probe failed")
	managedDoltQueryProbeDirectFn = func(_, _, _ string, _ time.Duration) error { return queryErr }
	if report, err := managedDoltHealthCheck("127.0.0.1", "3311", "root", true); !errors.Is(err, queryErr) || report.QueryReady {
		t.Fatalf("managedDoltHealthCheck() = %+v, %v, want the failed query and no answered one", report, err)
	}
}

func TestRunManagedDoltSQLTimesOut(t *testing.T) {
	binDir := t.TempDir()
	fakeDolt := filepath.Join(binDir, "dolt")
	if err := os.WriteFile(fakeDolt, []byte("#!/bin/sh\nsleep 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	oldTimeout := managedDoltSQLCommandTimeout
	managedDoltSQLCommandTimeout = 50 * time.Millisecond
	defer func() { managedDoltSQLCommandTimeout = oldTimeout }()

	_, err := runManagedDoltSQL("127.0.0.1", "3311", "root", "-q", "SELECT 1")
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "timed out after") {
		t.Fatalf("runManagedDoltSQL() error = %v, want timeout", err)
	}
}

func TestRunManagedDoltSQLIncludesConfiguredPasswordFlag(t *testing.T) {
	binDir := t.TempDir()
	argsFile := filepath.Join(t.TempDir(), "args.txt")
	fakeDolt := filepath.Join(binDir, "dolt")
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$@\" > %q\n", argsFile)
	if err := os.WriteFile(fakeDolt, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GC_DOLT_PASSWORD", "secret")

	if _, err := runManagedDoltSQL("127.0.0.1", "3311", "root", "-q", "SELECT 1"); err != nil {
		t.Fatalf("runManagedDoltSQL() error = %v", err)
	}
	data, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "--password\nsecret\n") {
		t.Fatalf("dolt args missing configured password flag:\n%s", data)
	}
}

// The dolt program hands a failed dial over as text. The errno must survive,
// because recover may not hold a client's own fault against the server.
func TestRunManagedDoltSQLKeepsTheClientErrno(t *testing.T) {
	const prefix = "failed to connect to the dolt sql-server at 127.0.0.1:3307: "
	for _, tc := range []struct {
		name, output string
		want         syscall.Errno
	}{
		{"no local port", prefix + "dial tcp 127.0.0.1:3307: connect: " + syscall.EADDRNOTAVAIL.Error(), syscall.EADDRNOTAVAIL},
		{"no file handle", prefix + "dial tcp 127.0.0.1:3307: socket: " + syscall.EMFILE.Error(), syscall.EMFILE},
		{"not permitted", prefix + "dial tcp 127.0.0.1:3307: connect: " + syscall.EPERM.Error() + "\nmore output", syscall.EPERM},
		{"refused", prefix + "dial tcp 127.0.0.1:3307: connect: " + syscall.ECONNREFUSED.Error(), 0},
		{"the server's own handles", "Error 1105: open noms/LOCK: " + syscall.EMFILE.Error(), 0},
		{"the server's own dial", "Error 1105: dial tcp 192.0.2.1:443: connect: " + syscall.EADDRNOTAVAIL.Error(), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			outputFile := filepath.Join(t.TempDir(), "output")
			if err := os.WriteFile(outputFile, []byte(tc.output+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			binDir := t.TempDir()
			writeFakeDoltSQLBinary(t, binDir, "", "#!/bin/sh\ncat '"+outputFile+"'\nexit 1\n")
			t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
			_, err := runManagedDoltSQL("127.0.0.1", "3307", "root", "-q", "SELECT 1")
			if err == nil || err.Error() != tc.output {
				t.Fatalf("err = %v, want the program's own words %q", err, tc.output)
			}
			var got syscall.Errno
			if errors.As(err, &got); got != tc.want {
				t.Fatalf("errno = %v, want %v", got, tc.want)
			}
		})
	}
}

// Go tries both addresses of "localhost" and returns the first one's error, so
// a refusal by ::1, where the store never listens, would hide the client's own
// failure on 127.0.0.1.
func TestManagedDoltConnectHostIsOneAddress(t *testing.T) {
	for host, want := range map[string]string{
		"": "127.0.0.1", "0.0.0.0": "127.0.0.1", "localhost": "127.0.0.1",
		"127.0.0.1": "127.0.0.1", "::1": "::1", "192.0.2.1": "192.0.2.1",
	} {
		if got := managedDoltConnectHost(host); got != want {
			t.Errorf("managedDoltConnectHost(%q) = %q, want %q", host, got, want)
		}
	}
}

// A write check that fails says whether it got to the write. Only then does its
// error say anything about the server's writes. Both roads to the server tell
// the two apart: the dolt program, and the connection used with a password.
func TestManagedDoltWriteCheckSaysWhetherTheWriteFailed(t *testing.T) {
	const lost = "invalid connection"
	for _, tc := range []struct {
		name        string
		failing     string // the start of the statement that fails
		wantAtWrite bool
	}{
		{"search for a database", "SHOW DATABASES", false},
		{"selection of the database", "USE ", false},
		{"create", "CREATE TABLE", true},
		{"write", "REPLACE INTO", true},
	} {
		check := func(t *testing.T, state string, err error, wantAtWrite bool) {
			t.Helper()
			if state != "unknown" || err == nil || !strings.Contains(err.Error(), lost) || isManagedDoltWriteError(err) != wantAtWrite {
				t.Errorf("write check = %q, %v (at the write: %t), want unknown, the server's words and %t", state, err, isManagedDoltWriteError(err), wantAtWrite)
			}
		}
		t.Run(tc.name+", with a password", func(t *testing.T) {
			db := sql.OpenDB(failingStatementConnector{failing: tc.failing, err: errors.New(lost)})
			defer db.Close() //nolint:errcheck // in-memory
			conn, err := db.Conn(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close() //nolint:errcheck // in-memory
			state, err := managedDoltReadOnlyStateFromConn(t.Context(), conn)
			check(t, state, err, tc.wantAtWrite)
		})
		if tc.failing == "USE " {
			continue // the dolt program gets the selection and the write as one text
		}
		t.Run(tc.name+", with the dolt program", func(t *testing.T) {
			binDir := t.TempDir()
			script := fmt.Sprintf(`#!/bin/sh
case "$*" in
  *%q*) echo %q >&2; exit 1 ;;
  *"SHOW DATABASES"*) printf 'Database\nhq\n' ;;
esac
`, tc.failing, lost)
			if err := os.WriteFile(filepath.Join(binDir, "dolt"), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("GC_DOLT_PASSWORD", "")
			state, err := managedDoltReadOnlyState("127.0.0.1", "3311", "root")
			check(t, state, err, tc.wantAtWrite)
		})
	}
}

// failingStatementConnector connects to a server with one user database, hq,
// where the statements that begin with failing fail with err.
type failingStatementConnector struct {
	failing string
	err     error
}

func (c failingStatementConnector) Connect(context.Context) (driver.Conn, error) {
	return failingStatementConn{c}, nil
}
func (c failingStatementConnector) Driver() driver.Driver { return nil }

type failingStatementConn struct{ failingStatementConnector }

func (failingStatementConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("prepare unsupported")
}
func (failingStatementConn) Close() error { return nil }
func (failingStatementConn) Begin() (driver.Tx, error) {
	return nil, errors.New("transactions unsupported")
}

func (c failingStatementConn) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	if strings.HasPrefix(query, c.failing) {
		return nil, c.err
	}
	return driver.ResultNoRows, nil
}

func (c failingStatementConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	if strings.HasPrefix(query, c.failing) {
		return nil, c.err
	}
	return &oneDatabaseRows{}, nil
}

// oneDatabaseRows is the answer to SHOW DATABASES.
type oneDatabaseRows struct{ read bool }

func (*oneDatabaseRows) Columns() []string { return []string{"Database"} }
func (*oneDatabaseRows) Close() error      { return nil }
func (r *oneDatabaseRows) Next(dest []driver.Value) error {
	if r.read {
		return io.EOF
	}
	r.read = true
	dest[0] = "hq"
	return nil
}

// The last probe of a recovery waits longer for a slow server. The time limit
// it asks for has to reach the dolt program.
func TestManagedDoltQueryProbeWithinKeepsItsLimit(t *testing.T) {
	binDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(binDir, "dolt"), []byte("#!/bin/sh\nexec sleep 60\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GC_DOLT_PASSWORD", "")
	err := managedDoltQueryProbeWithin("127.0.0.1", "3311", "root", 50*time.Millisecond)
	if !recoveryProbeTimedOut(err) || !strings.Contains(err.Error(), "timed out after 50ms") {
		t.Fatalf("query probe = %v, want its own limit of 50ms", err)
	}
}

// closedFolderWarning is what the dolt client writes to standard error for each
// folder below its working directory that it may not read. The answer on
// standard output is right all the same, and the exit code is 0.
func closedFolderWarning(folder string) string {
	return `time="2026-01-02T03:04:05Z" level=warning msg="failed to load database configuration at ` + folder +
		` with error: loading local config \".dolt/config.json\": open ` + folder + `/.dolt/config.json: permission denied"`
}

// putWarningDoltOnPath puts a dolt program first on PATH that runs body, a
// shell script in which warn writes the client's warning about folder.
func putWarningDoltOnPath(t *testing.T, folder, body string) {
	t.Helper()
	warning := filepath.Join(t.TempDir(), "warning")
	if err := os.WriteFile(warning, []byte(closedFolderWarning(folder)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	binDir := t.TempDir()
	writeFakeDoltSQLBinary(t, binDir, "", "#!/bin/sh\nwarn() { cat '"+warning+"' >&2; }\n"+body)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GC_DOLT_PASSWORD", "")
}

// gc may be started anywhere, so also in a home with a folder it may not read.
func TestManagedDoltHealthCheckBesideAClosedFolder(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("no folder is closed to root")
	}
	_, port, _, cleanup := startRealDoltServer(t, filepath.Join(t.TempDir(), "hq"), "")
	defer cleanup()
	for _, tc := range []struct {
		name string
		mode os.FileMode
	}{
		{"open folder", 0o755},
		{"closed folder", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			folder := filepath.Join(home, "folder")
			if err := os.Mkdir(folder, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(folder, tc.mode); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(folder, 0o755) })
			t.Chdir(home)

			report, err := managedDoltHealthCheck("127.0.0.1", strconv.Itoa(port), "root", true)
			if err != nil || !report.QueryReady || report.ReadOnly != "false" || report.ConnectionCount == "" {
				t.Errorf("health check = %+v, %v, want a writable server and its connection count", report, err)
			}
			if db, err := managedDoltSelectUserDatabase("127.0.0.1", strconv.Itoa(port), "root"); err != nil || db != "hq" {
				t.Errorf("first user database = %q, %v, want hq", db, err)
			}
		})
	}
}

// A warning can come before the answer or after it. It is no part of it.
func TestManagedDoltAnswerIsStandardOutputAlone(t *testing.T) {
	for _, tc := range []struct {
		name, answer, want string
		read               func() (string, error)
	}{
		{"databases", "Database\nhq\ninformation_schema\nmysql\n", "hq", func() (string, error) {
			return managedDoltSelectUserDatabase("127.0.0.1", "3307", "root")
		}},
		{"connection count", "cnt\n7\n", "7", func() (string, error) {
			return managedDoltConnectionCount("127.0.0.1", "3307", "root")
		}},
		{"data directory", "@@datadir\n/srv/dolt\n", "/srv/dolt", func() (string, error) {
			return managedDoltServingDataDir(t.Context(), "3307")
		}},
		{"dirty tables", "cnt\n3\n", "3", func() (string, error) {
			n, err := managedDoltDirtyTableCount("127.0.0.1", "3307", "root", "hq")
			return strconv.Itoa(n), err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			answer := filepath.Join(t.TempDir(), "answer")
			if err := os.WriteFile(answer, []byte(tc.answer), 0o600); err != nil {
				t.Fatal(err)
			}
			putWarningDoltOnPath(t, "/home/alice/closed", "warn\ncat '"+answer+"'\nwarn\n")
			if got, err := tc.read(); err != nil || got != tc.want {
				t.Fatalf("read %q, %v, want %q", got, err, tc.want)
			}
		})
	}
}

// A client that failed is quoted with all it wrote.
func TestManagedDoltErrorHoldsBothOutputs(t *testing.T) {
	const refused = "dial tcp 127.0.0.1:3307: connect: connection refused"
	for _, tc := range []struct {
		name, body string
		wantTime   bool
		wantErrno  syscall.Errno
	}{
		{"exit code", "exit 1\n", false, 0},
		{"time limit", "exec sleep 60\n", true, 0},
		// The warning's own "permission denied" is about a folder, not the dial.
		{"refused", "echo '" + refused + "' >&2\nexit 1\n", false, 0},
		{"client cannot dial", "echo \"dial tcp 127.0.0.1:3307: connect: " + syscall.EADDRNOTAVAIL.Error() + "\" >&2\nexit 1\n", false, syscall.EADDRNOTAVAIL},
	} {
		t.Run(tc.name, func(t *testing.T) {
			putWarningDoltOnPath(t, "/home/alice/closed", "warn\necho 'half an answer'\n"+tc.body)
			out, err := runManagedDoltSQLWithin(t.Context(), 2*time.Second, "127.0.0.1", "3307", "root", "-q", "SELECT 1")
			if out != "" || err == nil || !strings.Contains(err.Error(), "half an answer") || !strings.Contains(err.Error(), closedFolderWarning("/home/alice/closed")) {
				t.Fatalf("got %q, %v, want an error with the words of both outputs", out, err)
			}
			if errors.Is(err, context.DeadlineExceeded) != tc.wantTime {
				t.Errorf("err = %v, want a time-out: %t", err, tc.wantTime)
			}
			var got syscall.Errno
			if errors.As(err, &got); got != tc.wantErrno {
				t.Errorf("errno = %v, want %v", got, tc.wantErrno)
			}
		})
	}
}

// Recover stops a read-only server at once. The name of a folder of the
// caller's must not say that about it.
func TestManagedDoltReadOnlyStateIsTheServersWord(t *testing.T) {
	for _, tc := range []struct {
		name, write, want string
	}{
		{"failed write", "echo 'Error 1105: cannot update manifest' >&2; exit 1", "unknown"},
		{"slow write", "exec sleep 60", "unknown"},
		{"read-only", "echo 'Error 1105: database hq is read only' >&2; exit 1", "true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			putWarningDoltOnPath(t, "/home/alice/read-only", `warn
case "$*" in
*"SHOW DATABASES"*) printf 'Database\nhq\n' ;;
*) `+tc.write+` ;;
esac
`)
			oldLimit := managedDoltSQLCommandTimeout
			managedDoltSQLCommandTimeout = 2 * time.Second
			t.Cleanup(func() { managedDoltSQLCommandTimeout = oldLimit })
			state, err := managedDoltReadOnlyState("127.0.0.1", "3307", "root")
			if state != tc.want || isManagedDoltWriteError(err) != (tc.want == "unknown") {
				t.Fatalf("read-only state = %q, %v, want %q", state, err, tc.want)
			}
		})
	}
}
