package beadsworkspace

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"

	beadsschema "github.com/steveyegge/beads/schema"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/beads/beadstest"
	"github.com/gastownhall/gascity/internal/storebinding"
)

// The beads-workspace binding opens its workspace through the linked beads
// v1.3.2 library and has no bd-CLI engine to fall back to. When the workspace
// is (or may be) on the bd 1.4 schema, the only safe answer is a clear refusal
// that names the way out.

// Unit tests in this package must not depend on whichever bd the host has on
// PATH: a bd 1.4 test cell would otherwise refuse every workspace open the
// other tests exercise. The default reader reports what the real one does on a
// host with no bd, the one outcome that lets the open proceed; tests of the
// gate itself stub the reader explicitly.
func init() {
	workspaceBDVersion = func() (string, error) { return "", bdNotFound() }
}

// bdNotFound is the error the real reader returns when no bd is on PATH.
func bdNotFound() error { return &exec.Error{Name: "bd", Err: exec.ErrNotFound} }

// stubWorkspaceGate replaces the bd version reader and the library open for
// one test, recording whether the open was reached. The gates it exercises run
// only for a workspace this build admits at all, a hosted gateway binding
// (engine_backend_gate.go), so it stubs that binding's credential-bridge open
// and the running executable the bridge names.
func stubWorkspaceGate(t *testing.T, bdVersion func() (string, error), open func() error) *bool {
	t.Helper()
	opened := false
	origVersion, origHosted, origExecutable := workspaceBDVersion, workspaceOpenHostedStore, workspaceExecutable
	workspaceBDVersion = bdVersion
	workspaceOpenHostedStore = func(context.Context, string, string, ...beads.NativeDoltStoreOption) (*beads.NativeDoltStore, error) {
		opened = true
		return nil, open()
	}
	workspaceExecutable = func() (string, error) { return "/opt/gc/bin/gc", nil }
	t.Cleanup(func() {
		workspaceBDVersion, workspaceOpenHostedStore, workspaceExecutable = origVersion, origHosted, origExecutable
	})
	return &opened
}

// hostedGatewayMetadata is a hosted workspace's configuration: server mode and
// no fixed server user, so the library opens it as a gateway.
const hostedGatewayMetadata = `{"backend":"dolt","dolt_mode":"server","dolt_server_host":"beads.example","dolt_database":"infra"}`

// hostedCityWithProvider is cityWithProvider for a hosted binding: a URL and
// the credential provider, the one shape whose open carries a gateway
// credential.
func hostedCityWithProvider(t *testing.T) (string, storebinding.Provider, storebinding.BindingSpec) {
	t.Helper()
	city := t.TempDir()
	spec := storebinding.BindingSpec{
		Name: "infra", Provider: ProviderID, ConfigRef: testConfigRef, CityRoot: city,
		URL: "https://beads.example/workspaces/infra", Auth: storebinding.AuthCredentialProvider,
	}
	provider, err := ProviderFactory{}.New(spec)
	if err != nil {
		t.Fatalf("constructing the provider for config_ref %q: %v", testConfigRef, err)
	}
	return city, provider, spec
}

func provisionedWorkspace(t *testing.T) (storebinding.EngineOpener, storebinding.BindingSpec, storebinding.ClassSet) {
	t.Helper()
	city, provider, spec := hostedCityWithProvider(t)
	root, err := WorkspaceRoot(city, testConfigRef)
	if err != nil {
		t.Fatalf("resolving the workspace root: %v", err)
	}
	provisionWorkspaceConfig(t, root)
	if err := os.WriteFile(workspaceConfigPath(root), []byte(hostedGatewayMetadata), 0o644); err != nil {
		t.Fatalf("writing the hosted workspace configuration: %v", err)
	}
	classes, err := workspaceClasses()
	if err != nil {
		t.Fatalf("building the served class set: %v", err)
	}
	return engineOpener(t, provider), spec, classes
}

// provisionHostedWorkspace provisions the workspace of a hosted binding in
// city with the gateway configuration and returns its root.
func provisionHostedWorkspace(t *testing.T, city string) string {
	t.Helper()
	root, err := WorkspaceRoot(city, testConfigRef)
	if err != nil {
		t.Fatalf("resolving the workspace root: %v", err)
	}
	provisionWorkspaceConfig(t, root)
	if err := os.WriteFile(workspaceConfigPath(root), []byte(hostedGatewayMetadata), 0o644); err != nil {
		t.Fatalf("writing the hosted workspace configuration: %v", err)
	}
	return root
}

// stubHostedOpen serves a hosted binding's credential-bridge open from build,
// with a bd of the library's own series on PATH, and returns where the opened
// store is recorded.
func stubHostedOpen(t *testing.T, build func(scope string, opts ...beads.NativeDoltStoreOption) *beads.NativeDoltStore) **beads.NativeDoltStore {
	t.Helper()
	var opened *beads.NativeDoltStore
	stubWorkspaceGate(t, func() (string, error) { return "bd version " + beadstest.LinkedSeriesBDVersion(), nil }, func() error { return nil })
	workspaceOpenHostedStore = func(_ context.Context, scope, _ string, opts ...beads.NativeDoltStoreOption) (*beads.NativeDoltStore, error) {
		opened = build(scope, opts...)
		return opened, nil
	}
	return &opened
}

func assertWorkspaceSchemaRefusal(t *testing.T, err error, wantInMsg ...string) {
	t.Helper()
	if !errors.Is(err, ErrWorkspaceSchemaUnsupported) {
		t.Fatalf("OpenEngine error = %v, want %v", err, ErrWorkspaceSchemaUnsupported)
	}
	// The refusal names the schema of the beads library this build links,
	// which is the pinned main-lane cursor and not a number to repeat here.
	libraryMain, _ := beads.PinnedSchemaCursors()
	library := fmt.Sprintf(`storage binding "infra" uses the linked beads library (schema v%d)`, libraryMain)
	for _, want := range append([]string{library, workspaceRecoveryAdvice}, wantInMsg...) {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("refusal %q does not contain %q", err.Error(), want)
		}
	}
	assertNoUnavailableProviderAdvice(t, err)
}

func TestOpenEngineRefusesWhenBDIgnoreSchemaSkewIsSet(t *testing.T) {
	t.Setenv(beads.BDIgnoreSchemaSkewEnv, "1")
	opened := stubWorkspaceGate(t, func() (string, error) { return "bd version " + beadstest.LinkedSeriesBDVersion(), nil }, func() error { return nil })
	opener, spec, classes := provisionedWorkspace(t)
	store, closer, err := opener.OpenEngine(spec, classes)
	if store != nil || closer != nil {
		t.Fatal("a refused open returned a store or a closer")
	}
	assertWorkspaceSchemaRefusal(t, err, "BD_IGNORE_SCHEMA_SKEW")
	if *opened {
		t.Fatal("the library open ran with the forward-drift guard disabled")
	}
}

func TestOpenEngineRefusesWhenBdIsANewerSeries(t *testing.T) {
	t.Setenv(beads.BDIgnoreSchemaSkewEnv, "")
	newer := beadstest.NewerSeriesBDVersion()
	opened := stubWorkspaceGate(t, func() (string, error) { return "bd version " + newer + " (Homebrew)", nil }, func() error { return nil })
	opener, spec, classes := provisionedWorkspace(t)
	_, _, err := opener.OpenEngine(spec, classes)
	assertWorkspaceSchemaRefusal(t, err, "bd "+beadstest.NewerSeriesBDSeries()+".x")
	if *opened {
		t.Fatalf("the library open ran with bd %s on PATH", newer)
	}
}

// A bd that runs but reports a version this build cannot place in a release
// series leaves the series unconfirmed, and an unconfirmed series is never
// compatible. A Homebrew --HEAD build is stamped HEAD-<sha> and tracks beads
// main, the 1.4+ series, so admitting it would open a v66 workspace natively
// beside a newer bd: refuse before the library open, as the factory keeps such
// a scope off the native store.
func TestOpenEngineRefusesWhenBdVersionIsUnrecognized(t *testing.T) {
	for _, line := range []string{"bd version HEAD-f925f3f (Homebrew)", "bd version dev"} {
		t.Run(line, func(t *testing.T) {
			t.Setenv(beads.BDIgnoreSchemaSkewEnv, "")
			opened := stubWorkspaceGate(t, func() (string, error) { return line, nil }, func() error { return nil })
			opener, spec, classes := provisionedWorkspace(t)
			store, closer, err := opener.OpenEngine(spec, classes)
			if store != nil || closer != nil {
				t.Fatal("a refused open returned a store or a closer")
			}
			assertWorkspaceSchemaRefusal(t, err, line)
			if *opened {
				t.Fatalf("the library open ran with an unconfirmed bd series (%q) on PATH", line)
			}
		})
	}
}

func TestOpenEngineRefusesASchemaSkewedWorkspaceClearly(t *testing.T) {
	t.Setenv(beads.BDIgnoreSchemaSkewEnv, "")
	stubWorkspaceGate(t, func() (string, error) { return "bd version " + beadstest.LinkedSeriesBDVersion(), nil }, func() error {
		return fmt.Errorf("open: %w", &beadsschema.SchemaSkewError{DBVersion: 74, BinaryVersion: 66})
	})
	opener, spec, classes := provisionedWorkspace(t)
	_, _, err := opener.OpenEngine(spec, classes)
	assertWorkspaceSchemaRefusal(t, err, "at v74")
}

// A library-only workspace need not have bd installed at all: when no bd
// executable is found (exec.ErrNotFound, however it is wrapped) no bd answers
// this workspace, so the gate decides nothing and the library's own
// forward-drift guard still runs.
func TestOpenEngineProceedsWhenBdIsAbsent(t *testing.T) {
	t.Setenv(beads.BDIgnoreSchemaSkewEnv, "")
	sentinel := errors.New("reached the library open")
	opened := stubWorkspaceGate(t, func() (string, error) { return "", fmt.Errorf("running bd version: %w", bdNotFound()) }, func() error { return sentinel })
	opener, spec, classes := provisionedWorkspace(t)
	_, _, err := opener.OpenEngine(spec, classes)
	if !*opened || !errors.Is(err, sentinel) {
		t.Fatalf("OpenEngine = %v (opened=%v), want the library open reached", err, *opened)
	}
	if errors.Is(err, ErrWorkspaceSchemaUnsupported) {
		t.Fatalf("an unrelated open error was reported as a schema refusal: %v", err)
	}
}

// A bd that is on PATH but cannot report its version is installed, and it may
// be a newer series that other processes run against this workspace: an asdf
// or mise shim with no version selected exits 126 in the controller's
// directory while resolving bd 1.4 in a project, a bd under load outlives the
// reader's deadline, and a bd whose interpreter is gone cannot be executed. Its
// series is unconfirmed, so the gate refuses, as the factory keeps such a scope
// off the native store. The binding has no bd fallback, so the refusal carries
// the error and names the way out.
func TestOpenEngineRefusesWhenBdVersionCannotBeRead(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"non-zero exit", errors.New("exit status 126")},
		{"timeout", fmt.Errorf("bd version: %w", context.DeadlineExceeded)},
		{"cannot execute", &os.PathError{Op: "fork/exec", Path: "/usr/local/bin/bd", Err: syscall.ENOENT}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(beads.BDIgnoreSchemaSkewEnv, "")
			opened := stubWorkspaceGate(t, func() (string, error) { return "", tc.err }, func() error { return nil })
			opener, spec, classes := provisionedWorkspace(t)
			store, closer, err := opener.OpenEngine(spec, classes)
			if store != nil || closer != nil {
				t.Fatal("a refused open returned a store or a closer")
			}
			assertWorkspaceSchemaRefusal(t, err, tc.err.Error(), "bd on PATH could not report its version", "fix that bd or remove it")
			if *opened {
				t.Fatalf("the library open ran with a bd on PATH that could not report its version (%v)", tc.err)
			}
		})
	}
}

// unreachableWorkspaceStorage is a native storage handle no operation may
// reach: any call other than Close panics through the nil embedded interface.
type unreachableWorkspaceStorage struct{ beads.NativeStorage }

func (unreachableWorkspaceStorage) Close() error { return nil }

// The binding has no bd CLI engine to fall back to. When the running
// controller stands its scope down mid-run (bd upgraded to a newer series, or
// the store migrated ahead of the library), every operation on the engine
// fails with the binding's own unsupported-schema refusal, which names the
// way out, and nothing reaches the native handle.
func TestOpenedEngineRefusesWithTheSchemaRefusalOnceItsScopeStandsDown(t *testing.T) {
	t.Setenv(beads.BDIgnoreSchemaSkewEnv, "")
	city, provider, spec := hostedCityWithProvider(t)
	root := provisionHostedWorkspace(t, city)
	classes, err := workspaceClasses()
	if err != nil {
		t.Fatalf("building the served class set: %v", err)
	}
	stubHostedOpen(t, func(scope string, opts ...beads.NativeDoltStoreOption) *beads.NativeDoltStore {
		return beads.NewNativeDoltStoreForScopeForTest(scope, unreachableWorkspaceStorage{}, opts...)
	})
	p, ok := provider.(*workspaceProvider)
	if !ok {
		t.Fatalf("provider is %T, want *workspaceProvider", provider)
	}
	engine, err := p.openWorkspace(spec, classes)
	if err != nil {
		t.Fatalf("openWorkspace: %v", err)
	}
	t.Cleanup(func() { _ = engine.CloseStore() })

	beads.StandDownNativeScope(root, "bd_series", "bd 1.4.x is a newer release series than this gc's linked beads library v1.3.2")

	_, err = engine.Create(beads.Bead{Title: "x", Type: "task"})
	if !errors.Is(err, beads.ErrNativeStoodDown) {
		t.Fatalf("Create after the stand-down = %v, want ErrNativeStoodDown", err)
	}
	assertWorkspaceSchemaRefusal(t, err, "stood its native handle down mid-run (bd_series check)")
	if strings.Contains(err.Error(), "bd CLI") {
		t.Fatalf("refusal %q names a bd CLI fallback the binding does not have", err.Error())
	}
	if _, err := engine.Get("gc-1"); !errors.Is(err, ErrWorkspaceSchemaUnsupported) {
		t.Fatalf("Get after the stand-down = %v, want the schema refusal", err)
	}
}

// workspaceCursorStorage is native storage with a SQL handle, as the linked
// library's server-mode store has, whose every query answers one row of the
// two schema cursors.
type workspaceCursorStorage struct {
	beads.NativeStorage
	db *sql.DB
}

func (s workspaceCursorStorage) DB() *sql.DB { return s.db }

func (workspaceCursorStorage) Close() error { return nil }

func newWorkspaceCursorStorage(t *testing.T, main, ignored int64) workspaceCursorStorage {
	t.Helper()
	db := sql.OpenDB(workspaceCursorConnector{main: main, ignored: ignored})
	t.Cleanup(func() { _ = db.Close() })
	return workspaceCursorStorage{db: db}
}

type workspaceCursorConnector struct{ main, ignored int64 }

func (c workspaceCursorConnector) Connect(context.Context) (driver.Conn, error) {
	return workspaceCursorConn(c), nil
}

func (workspaceCursorConnector) Driver() driver.Driver { return workspaceCursorDriver{} }

type workspaceCursorDriver struct{}

func (workspaceCursorDriver) Open(string) (driver.Conn, error) {
	return nil, errors.New("cursor fixture: no DSN driver")
}

type workspaceCursorConn workspaceCursorConnector

func (workspaceCursorConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("cursor fixture: queries are answered directly")
}

func (workspaceCursorConn) Close() error { return nil }

func (workspaceCursorConn) Begin() (driver.Tx, error) {
	return nil, errors.New("cursor fixture: read-only")
}

func (c workspaceCursorConn) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	return &workspaceCursorRows{values: []driver.Value{c.main, c.ignored}}, nil
}

type workspaceCursorRows struct {
	values []driver.Value
	done   bool
}

func (*workspaceCursorRows) Columns() []string { return []string{"main", "ignored"} }

func (*workspaceCursorRows) Close() error { return nil }

func (r *workspaceCursorRows) Next(dest []driver.Value) error {
	if r.done {
		return io.EOF
	}
	r.done = true
	copy(dest, r.values)
	return nil
}

// The library's own forward-drift guard reads only the main lane, so a
// workspace whose ignored lane a bd 1.4 migrated on its own (v66/v31) opens
// cleanly through it. The open-time gate reads both lanes over the new engine:
// a store ahead on either is refused, and the engine it would have served is
// closed. A store at the library's schema is admitted.
func TestOpenWorkspaceRefusesAStoreAheadOnEitherLaneAndClosesTheEngine(t *testing.T) {
	t.Setenv(beads.BDIgnoreSchemaSkewEnv, "")
	city, provider, spec := hostedCityWithProvider(t)
	provisionHostedWorkspace(t, city)
	classes, err := workspaceClasses()
	if err != nil {
		t.Fatalf("building the served class set: %v", err)
	}
	p, ok := provider.(*workspaceProvider)
	if !ok {
		t.Fatalf("provider is %T, want *workspaceProvider", provider)
	}

	libraryMain, libraryIgnored := beads.PinnedSchemaCursors()
	aheadMain, aheadIgnored := beadstest.AheadSchemaCursors()
	for _, tc := range []struct {
		name          string
		main, ignored int64
		refused       bool
	}{
		{name: "ignored lane ahead", main: int64(libraryMain), ignored: int64(aheadIgnored), refused: true},
		{name: "main lane ahead", main: int64(aheadMain), ignored: int64(libraryIgnored), refused: true},
		{name: "at the library's schema", main: int64(libraryMain), ignored: int64(libraryIgnored)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opened := stubHostedOpen(t, func(scope string, opts ...beads.NativeDoltStoreOption) *beads.NativeDoltStore {
				return beads.NewNativeDoltStoreForScopeForTest(scope, newWorkspaceCursorStorage(t, tc.main, tc.ignored), opts...)
			})
			engine, err := p.openWorkspace(spec, classes)
			if !tc.refused {
				if err != nil {
					t.Fatalf("openWorkspace at the library's schema: %v", err)
				}
				_ = engine.CloseStore()
				return
			}
			if engine != nil {
				t.Fatal("a refused open returned an engine")
			}
			assertWorkspaceSchemaRefusal(t, err, fmt.Sprintf("its schema cursors read main v%d, ignored v%d", tc.main, tc.ignored))
			if _, err := (*opened).Get("gc-1"); !errors.Is(err, beads.ErrStoreClosed) {
				t.Fatalf("Get on the refused engine = %v, want it closed", err)
			}
		})
	}
}
