package api

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
)

// The workflow snapshot's fast path reads which tables and dependency columns
// a store has without information_schema: Dolt answers information_schema by
// materializing the column catalog of every database on the server, and this
// path runs on every dashboard refresh of a workflow. One SHOW TABLES reads the
// store's own table list for the whole snapshot, and one SHOW COLUMNS reads the
// one dependency table whose columns the query needs.
func TestWorkflowSQLSchemaReadsSendNoInformationSchemaStatement(t *testing.T) {
	fake := newWorkflowSchemaFake(
		[]string{"issues", "labels", "dependencies", "wisps"},
		map[string][]string{"dependencies": {"issue_id", "depends_on_id", "type", "created_at"}},
	)
	db := sql.OpenDB(fake)
	t.Cleanup(func() { _ = db.Close() })

	tableSets, err := workflowSQLAvailableTableSets(db)
	if err != nil {
		t.Fatalf("workflowSQLAvailableTableSets: %v", err)
	}
	var names []string
	for _, tables := range tableSets {
		names = append(names, tables.beads)
	}
	if strings.Join(names, ",") != "issues,wisps" {
		t.Fatalf("table sets = %q, want issues,wisps", names)
	}
	if _, err := workflowSQLQueryWorkflowDeps(db, tableSets, "ga-root"); err != nil {
		t.Fatalf("workflowSQLQueryWorkflowDeps: %v", err)
	}
	if err := workflowSQLHydrateWorkflowLabels(db, tableSets, "ga-root", nil, map[string]beads.Bead{}); err != nil {
		t.Fatalf("workflowSQLHydrateWorkflowLabels: %v", err)
	}

	asked := fake.asked()
	for _, statement := range asked {
		if strings.Contains(strings.ToLower(statement), "information_schema") {
			t.Fatalf("the workflow snapshot sent %q; statements = %q", oneLine(statement), oneLines(asked))
		}
	}
	if got := countStatements(asked, "SHOW TABLES"); got != 1 {
		t.Fatalf("SHOW TABLES sent %d times, want once for the whole snapshot; statements = %q", got, oneLines(asked))
	}
	// The wisp set has neither a dependency nor a label table here, so nothing
	// may read either.
	for _, statement := range asked {
		if strings.Contains(statement, "wisp_dependencies") || strings.Contains(statement, "wisp_labels") {
			t.Fatalf("a statement read a table the store does not have: %q", oneLine(statement))
		}
	}
}

// The dependency target column is chosen from the columns the table really
// has, and a table with none of the candidates is an error rather than a guess.
func TestWorkflowSQLDependsOnExprReadsTheTablesOwnColumns(t *testing.T) {
	for name, tc := range map[string]struct {
		columns []string
		want    string
		wantErr bool
	}{
		"legacy single target": {
			columns: []string{"issue_id", "depends_on_id", "type"},
			want:    "COALESCE(NULLIF(d.depends_on_id, ''), '')",
		},
		"split targets": {
			columns: []string{"issue_id", "depends_on_issue_id", "depends_on_wisp_id", "type"},
			want:    "COALESCE(NULLIF(d.depends_on_issue_id, ''), NULLIF(d.depends_on_wisp_id, ''), '')",
		},
		"no candidate": {columns: []string{"issue_id", "type"}, wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			fake := newWorkflowSchemaFake([]string{"dependencies"}, map[string][]string{"dependencies": tc.columns})
			db := sql.OpenDB(fake)
			t.Cleanup(func() { _ = db.Close() })
			got, err := workflowSQLDependsOnExpr(db, "dependencies", "d")
			if tc.wantErr {
				if err == nil {
					t.Fatalf("workflowSQLDependsOnExpr = %q, want an error", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("workflowSQLDependsOnExpr: %v", err)
			}
			if got != tc.want {
				t.Fatalf("workflowSQLDependsOnExpr = %q, want %q", got, tc.want)
			}
			for _, statement := range fake.asked() {
				if strings.Contains(strings.ToLower(statement), "information_schema") {
					t.Fatalf("workflowSQLDependsOnExpr sent %q", oneLine(statement))
				}
			}
		})
	}
}

func countStatements(statements []string, prefix string) int {
	n := 0
	for _, statement := range statements {
		if strings.HasPrefix(strings.TrimSpace(statement), prefix) {
			n++
		}
	}
	return n
}

func oneLine(statement string) string { return strings.Join(strings.Fields(statement), " ") }

func oneLines(statements []string) []string {
	out := make([]string, len(statements))
	for i, statement := range statements {
		out[i] = oneLine(statement)
	}
	return out
}

// workflowSchemaFake is a database/sql connector for one store whose tables and
// columns are fixed. It answers the schema reads (both the information_schema
// form and the SHOW form, so the same fixture serves either implementation),
// answers every other SELECT with no rows, and records every statement.
type workflowSchemaFake struct {
	tables  []string
	columns map[string][]string
	mu      sync.Mutex
	queries []string
}

func newWorkflowSchemaFake(tables []string, columns map[string][]string) *workflowSchemaFake {
	return &workflowSchemaFake{tables: tables, columns: columns}
}

func (f *workflowSchemaFake) Connect(context.Context) (driver.Conn, error) {
	return &workflowSchemaFakeConn{fake: f}, nil
}

func (f *workflowSchemaFake) Driver() driver.Driver { return workflowSchemaFakeDriver{} }

func (f *workflowSchemaFake) asked() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.queries...)
}

func (f *workflowSchemaFake) hasTable(name string) bool {
	for _, table := range f.tables {
		if table == name {
			return true
		}
	}
	return false
}

type workflowSchemaFakeDriver struct{}

func (workflowSchemaFakeDriver) Open(string) (driver.Conn, error) {
	return nil, errors.New("api: the workflow schema fixture has no DSN driver")
}

type workflowSchemaFakeConn struct{ fake *workflowSchemaFake }

func (c *workflowSchemaFakeConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("api: the workflow schema fixture answers queries directly")
}

func (c *workflowSchemaFakeConn) Close() error { return nil }

func (c *workflowSchemaFakeConn) Begin() (driver.Tx, error) {
	return nil, errors.New("api: the workflow schema fixture is read-only")
}

func (c *workflowSchemaFakeConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	f := c.fake
	f.mu.Lock()
	f.queries = append(f.queries, query)
	f.mu.Unlock()
	normalized := strings.ToLower(oneLine(query))
	switch {
	case normalized == "show tables":
		rows := &workflowSchemaFakeRows{columns: []string{"Tables_in_store"}}
		for _, table := range f.tables {
			rows.values = append(rows.values, []driver.Value{[]byte(table)})
		}
		return rows, nil
	case strings.HasPrefix(normalized, "show columns from "):
		table := strings.Trim(strings.TrimPrefix(normalized, "show columns from "), "`")
		if !f.hasTable(table) {
			return nil, errors.New("table not found: " + table)
		}
		rows := &workflowSchemaFakeRows{columns: []string{"Field", "Type", "Null", "Key", "Default", "Extra"}}
		for _, column := range f.columns[table] {
			rows.values = append(rows.values, []driver.Value{[]byte(column), []byte("varchar(255)"), []byte("YES"), []byte(""), nil, []byte("")})
		}
		return rows, nil
	case strings.Contains(normalized, "from information_schema.tables"):
		var count int64
		if len(args) > 0 {
			if name, ok := args[0].Value.(string); ok && f.hasTable(name) {
				count = 1
			}
		}
		return &workflowSchemaFakeRows{columns: []string{"count"}, values: [][]driver.Value{{count}}}, nil
	case strings.Contains(normalized, "from information_schema.columns"):
		rows := &workflowSchemaFakeRows{columns: []string{"column_name"}}
		if len(args) == 0 {
			return rows, nil
		}
		table, _ := args[0].Value.(string)
		wanted := map[string]bool{}
		for _, arg := range args[1:] {
			if name, ok := arg.Value.(string); ok {
				wanted[name] = true
			}
		}
		for _, column := range f.columns[table] {
			if wanted[column] {
				rows.values = append(rows.values, []driver.Value{[]byte(column)})
			}
		}
		return rows, nil
	case strings.HasPrefix(normalized, "select"):
		return &workflowSchemaFakeRows{columns: []string{"a", "b", "c"}}, nil
	default:
		return nil, errors.New("api: the workflow schema fixture has no answer for " + oneLine(query))
	}
}

type workflowSchemaFakeRows struct {
	columns []string
	values  [][]driver.Value
	next    int
}

func (r *workflowSchemaFakeRows) Columns() []string { return r.columns }

func (r *workflowSchemaFakeRows) Close() error { return nil }

func (r *workflowSchemaFakeRows) Next(dest []driver.Value) error {
	if r.next >= len(r.values) {
		return io.EOF
	}
	copy(dest, r.values[r.next])
	r.next++
	return nil
}
