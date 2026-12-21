package beadsworkspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/beads/beadstest"
	"github.com/gastownhall/gascity/internal/storebinding"
)

// The round-1 gate on PR 210, on the workspace path. This build's linked
// beads library migrates a workspace behind it at the open, and gc cannot
// read a workspace's schema before that open, so the provider admits only a
// hosted binding the library opens as a gateway (which never migrates) and
// refuses every other workspace before the library sees it.

// forbidLibraryOpens fails the test if either library open is reached.
func forbidLibraryOpens(t *testing.T) {
	t.Helper()
	origPlain, origHosted := workspaceOpenNativeStore, workspaceOpenHostedStore
	workspaceOpenNativeStore = func(context.Context, string, ...beads.NativeDoltStoreOption) (*beads.NativeDoltStore, error) {
		t.Fatal("the linked library was handed a workspace it may migrate")
		return nil, nil
	}
	workspaceOpenHostedStore = func(context.Context, string, string, ...beads.NativeDoltStoreOption) (*beads.NativeDoltStore, error) {
		t.Fatal("the linked library was handed a hosted workspace it may migrate")
		return nil, nil
	}
	t.Cleanup(func() { workspaceOpenNativeStore, workspaceOpenHostedStore = origPlain, origHosted })
}

// workspaceWithConfig provisions the binding's workspace in city with the
// given configuration file contents and returns its root.
func workspaceWithConfig(t *testing.T, city, config string) string {
	t.Helper()
	root, err := WorkspaceRoot(city, testConfigRef)
	if err != nil {
		t.Fatalf("resolving the workspace root: %v", err)
	}
	provisionWorkspaceConfig(t, root)
	if err := os.WriteFile(workspaceConfigPath(root), []byte(config), 0o644); err != nil {
		t.Fatalf("writing the workspace configuration: %v", err)
	}
	return root
}

func assertBackendRefusal(t *testing.T, store beads.Store, closer interface{ Close() error }, err error, wantInMsg ...string) {
	t.Helper()
	if store != nil || closer != nil {
		t.Fatal("a refused workspace returned a store or closer")
	}
	if !errors.Is(err, ErrWorkspaceBackendRefused) {
		t.Fatalf("OpenEngine error = %v, want %v", err, ErrWorkspaceBackendRefused)
	}
	msg := err.Error()
	if strings.Contains(msg, "\n") {
		t.Fatalf("refusal spans lines: %q", msg)
	}
	for _, want := range append([]string{`storage binding "infra"`, workspaceRecoveryAdvice}, wantInMsg...) {
		if !strings.Contains(msg, want) {
			t.Fatalf("refusal %q does not contain %q", msg, want)
		}
	}
	assertNoUnavailableProviderAdvice(t, err)
}

// Gate finding 2 on the workspace path, and the ruling's refusal: a city
// served from an embedded workspace an earlier gc made (schema 73/29), gc
// replaced, no consent set. The library would refuse or migrate it, and a
// mixed-lane workspace it would migrate with no consent at all (gate finding
// 1), so the binding is refused before any open, in one line that names the
// binding, the workspace, the mode and the library's schema, and nothing in
// the workspace changes. The bd beside it is the library's own series: with
// the earlier bd 1.3.1 kept, the older-series refusal comes first
// (TestOpenEngineKeepsTheExistingRefusalsAheadOfTheBackendGate).
func TestOpenEngineRefusesAnEmbeddedWorkspaceBeforeTheLibraryOpensIt(t *testing.T) {
	forbidLibraryOpens(t)
	stubWorkspaceGate(t, func() (string, error) { return "bd version " + beadstest.LinkedSeriesBDVersion(), nil }, func() error { return nil })
	city, provider, spec := cityWithProvider(t)
	root := workspaceWithConfig(t, city, "{}\n")
	classes, err := workspaceClasses()
	if err != nil {
		t.Fatalf("building the served class set: %v", err)
	}
	before := treeContents(t, root)

	store, closer, err := engineOpener(t, provider).OpenEngine(spec, classes)
	assertBackendRefusal(t, store, closer, err,
		"its workspace at "+root+" is opened in embedded mode with no gateway credential",
		fmt.Sprintf("the linked beads library (schema v%d) migrates a workspace behind it at that open", beads.SchemaCursorMain))
	if after := treeContents(t, root); !slices.Equal(before, after) {
		t.Fatalf("the refused open changed the workspace:\nbefore %v\nafter  %v", before, after)
	}
}

// A workspace on a local Dolt server, with no gateway credential, is opened by
// the library as a plain server store, which it migrates if it is behind.
func TestOpenEngineRefusesALocalServerWorkspaceWithNoGatewayCredential(t *testing.T) {
	forbidLibraryOpens(t)
	city, provider, spec := cityWithProvider(t)
	root := workspaceWithConfig(t, city, `{"backend":"dolt","dolt_mode":"server","dolt_server_host":"127.0.0.1","dolt_server_port":3307}`)
	classes, err := workspaceClasses()
	if err != nil {
		t.Fatalf("building the served class set: %v", err)
	}
	store, closer, err := engineOpener(t, provider).OpenEngine(spec, classes)
	assertBackendRefusal(t, store, closer, err, "its workspace at "+root+" is opened in server mode with no gateway credential")
}

// Gate findings 3 and 4: a workspace whose configuration selects
// proxied-server mode. An earlier gc's library served it from
// .beads/embeddeddolt; this library would serve it from the proxy's database
// (silently switching databases), through a store with no checked updates or
// closes (session metadata writes fail). Refused, hosted or not, before any
// open.
func TestOpenEngineRefusesAProxiedServerWorkspace(t *testing.T) {
	for _, hosted := range []bool{false, true} {
		t.Run(fmt.Sprintf("hosted=%v", hosted), func(t *testing.T) {
			forbidLibraryOpens(t)
			city, provider, spec := cityWithProvider(t)
			if hosted {
				city, provider, spec = hostedCityWithProvider(t)
			}
			workspaceWithConfig(t, city, `{"backend":"dolt","dolt_mode":"proxied-server"}`)
			classes, err := workspaceClasses()
			if err != nil {
				t.Fatalf("building the served class set: %v", err)
			}
			store, closer, err := engineOpener(t, provider).OpenEngine(spec, classes)
			assertBackendRefusal(t, store, closer, err, "selects proxied-server mode", "checked updates and closes", "rather than the .beads/embeddeddolt one")
		})
	}
}

// A backend other than dolt would be dispatched by the library to an
// extension this build has never served a binding from.
func TestOpenEngineRefusesAWorkspaceOnAnotherBackend(t *testing.T) {
	forbidLibraryOpens(t)
	city, provider, spec := hostedCityWithProvider(t)
	workspaceWithConfig(t, city, `{"backend":"selector-test","dolt_mode":"server"}`)
	classes, err := workspaceClasses()
	if err != nil {
		t.Fatalf("building the served class set: %v", err)
	}
	store, closer, err := engineOpener(t, provider).OpenEngine(spec, classes)
	assertBackendRefusal(t, store, closer, err, `names the "selector-test" backend`)
}

// A hosted binding is admitted only when the library would open it as a
// gateway, which is whenever it opens it in server mode: a configuration it
// opens in embedded mode is refused.
func TestOpenEngineRefusesAHostedBindingTheLibraryWouldNotOpenAsAGateway(t *testing.T) {
	for _, tc := range []struct {
		name, config, want string
	}{
		{name: "embedded", config: "{}\n", want: "it is a hosted binding, but its configuration"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			forbidLibraryOpens(t)
			city, provider, spec := hostedCityWithProvider(t)
			workspaceWithConfig(t, city, tc.config)
			classes, err := workspaceClasses()
			if err != nil {
				t.Fatalf("building the served class set: %v", err)
			}
			store, closer, err := engineOpener(t, provider).OpenEngine(spec, classes)
			assertBackendRefusal(t, store, closer, err, tc.want)
		})
	}
}

// The hosted gateway binding is the one workspace this build still serves.
func TestOpenEngineAdmitsAHostedGatewayWorkspace(t *testing.T) {
	city, provider, spec := hostedCityWithProvider(t)
	provisionHostedWorkspace(t, city)
	classes, err := workspaceClasses()
	if err != nil {
		t.Fatalf("building the served class set: %v", err)
	}
	reached := errors.New("the credential-bridge open was reached")
	opened := stubWorkspaceGate(t, func() (string, error) { return "bd version " + beadstest.LinkedSeriesBDVersion(), nil }, func() error { return reached })
	_, _, err = engineOpener(t, provider).OpenEngine(spec, classes)
	if !*opened || !errors.Is(err, reached) {
		t.Fatalf("hosted gateway workspace: opened=%v err=%v, want the credential-bridge open reached", *opened, err)
	}
}

// Gate finding 5 on the workspace path: a bd of an older release series on
// PATH refuses a store at this library's schema, so the binding refuses to
// open beside it, as it refuses a newer series.
func TestOpenEngineRefusesWhenBdIsAnOlderSeries(t *testing.T) {
	older := beadstest.OlderSeriesBDVersion()
	opened := stubWorkspaceGate(t, func() (string, error) { return "bd version " + older, nil }, func() error { return nil })
	opener, spec, classes := provisionedWorkspace(t)
	store, closer, err := opener.OpenEngine(spec, classes)
	if store != nil || closer != nil {
		t.Fatal("a refused workspace returned a store or closer")
	}
	assertWorkspaceSchemaRefusal(t, err, "bd on PATH is bd "+strings.TrimSuffix(older, ".0")+".x, an older release series")
	if *opened {
		t.Fatal("the library was opened beside an older-series bd")
	}
}

var _ storebinding.EngineOpener = (*workspaceProvider)(nil)
