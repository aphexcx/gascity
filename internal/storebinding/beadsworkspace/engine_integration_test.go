//go:build integration

package beadsworkspace

// The serving arm against a real workspace.
//
// It is tagged and skips the same way every other proof in this tree that
// needs the linked beads library to actually open something: the library
// chooses the backend from the workspace's own configuration, and the only
// honest fixture is a workspace it opened itself. A substitute would prove
// the code compiles against an interface, which the untagged tests next door
// already prove, and would say nothing about whether a bead written through
// this binding lands in the workspace the binding names.

import (
	"context"
	"errors"
	"io"
	"os"
	"slices"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/beads/beadstest"
	"github.com/gastownhall/gascity/internal/coordclass"
	"github.com/gastownhall/gascity/internal/storebinding"
)

// makeWorkspace creates the workspace a binding names and configures the id
// prefix it mints under, through the same library the provider opens it with.
// A library that cannot open a workspace here skips the test rather than
// failing it, exactly as the other real-workspace proofs in this tree do.
func makeWorkspace(t *testing.T, root, prefix string) {
	t.Helper()
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatalf("creating %s: %v", root, err)
	}
	// The configuration file first, because that is what provisioning means
	// here: the library reads it to learn which backend serves the workspace,
	// and a provider that finds no such file refuses rather than letting the
	// library build one from defaults. An empty object keeps every default,
	// which is the embedded backend this fixture wants.
	provisionWorkspaceConfig(t, root)
	ctx := context.Background()
	storage, err := beads.OpenNativeStorage(ctx, root, nil)
	if err != nil {
		t.Skipf("the linked beads library cannot open a workspace here: %v", err)
	}
	// issue_prefix is the workspace's own configuration key: the prefix the
	// library mints ids under, and the one this provider requires.
	if err := storage.SetConfig(ctx, "issue_prefix", prefix); err != nil {
		t.Fatalf("configuring the workspace id prefix: %v", err)
	}
	// The library validates a bead's type against its own closed set plus the
	// workspace's declared custom types, and a city's coordination beads carry
	// types that set does not name. Declaring them is part of provisioning a
	// workspace a city serves from, which is why the fixture does it here
	// rather than the provider doing it at open: the workspace's configuration
	// belongs to whoever created it.
	if err := storage.SetConfig(ctx, "types.custom", `["session","convoy","wisp","wait"]`); err != nil {
		t.Fatalf("configuring the workspace bead types: %v", err)
	}
	if err := storage.Close(); err != nil {
		t.Fatalf("closing the workspace fixture: %v", err)
	}
}

// TestOpenEngineRefusesARealEmbeddedWorkspaceUntouched is the serving claim as
// this build makes it. The linked beads library migrates a workspace behind it
// at the open, and gc cannot read a workspace's schema before that open, so a
// workspace the library would open in embedded mode is refused before the
// library sees it, and the real workspace is byte-for-byte what it was.
func TestOpenEngineRefusesARealEmbeddedWorkspaceUntouched(t *testing.T) {
	city, provider, spec := cityWithProvider(t)
	root, err := WorkspaceRoot(city, testConfigRef)
	if err != nil {
		t.Fatalf("resolving the workspace root: %v", err)
	}
	makeWorkspace(t, root, "gcg")
	classes, err := workspaceClasses()
	if err != nil {
		t.Fatalf("building the served class set: %v", err)
	}
	before := treeContents(t, root)

	store, closer, err := engineOpener(t, provider).OpenEngine(spec, classes)
	if closer != nil {
		_ = closer.Close()
	}
	if store != nil || !errors.Is(err, ErrWorkspaceBackendRefused) {
		t.Fatalf("OpenEngine on a real embedded workspace = %v, want %v and no store", err, ErrWorkspaceBackendRefused)
	}
	if after := treeContents(t, root); !slices.Equal(before, after) {
		t.Fatalf("the refused open changed the workspace:\nbefore %v\nafter  %v", before, after)
	}
}

// openRealWorkspaceAsHostedGateway makes a real workspace through the linked
// library and serves the binding through the one path this build admits, a
// hosted gateway binding. Its configuration reads as the gateway's while
// OpenEngine admits it; the stubbed credential-bridge open then puts the
// workspace's own (embedded) configuration back and opens it with the real
// library open and exactly the options OpenEngine passed, so what the rows
// below prove is the wiring from OpenEngine to a real engine: the fence and
// the prefix check.
func openRealWorkspaceAsHostedGateway(t *testing.T, prefix string, assigned storebinding.ClassSet) (beads.Store, io.Closer, error) {
	t.Helper()
	city, provider, spec := hostedCityWithProvider(t)
	root, err := WorkspaceRoot(city, testConfigRef)
	if err != nil {
		t.Fatalf("resolving the workspace root: %v", err)
	}
	makeWorkspace(t, root, prefix)
	embedded, err := os.ReadFile(workspaceConfigPath(root))
	if err != nil {
		t.Fatalf("reading the workspace configuration: %v", err)
	}
	if err := os.WriteFile(workspaceConfigPath(root), []byte(hostedGatewayMetadata), 0o644); err != nil {
		t.Fatalf("writing the hosted workspace configuration: %v", err)
	}
	stubWorkspaceGate(t, func() (string, error) { return "bd version " + beadstest.LinkedSeriesBDVersion(), nil }, func() error { return nil })
	workspaceOpenHostedStore = func(ctx context.Context, scope, _ string, opts ...beads.NativeDoltStoreOption) (*beads.NativeDoltStore, error) {
		if err := os.WriteFile(workspaceConfigPath(scope), embedded, 0o644); err != nil {
			return nil, err
		}
		return beads.OpenNativeDoltStoreAtWithoutAmbientEnv(ctx, scope, opts...)
	}
	return engineOpener(t, provider).OpenEngine(spec, assigned)
}

// openFencedEngine opens the binding for exactly the given classes and returns
// the store, closed on cleanup. The classes are a caller-chosen SUBSET of what
// the provider serves, because the fence is derived from the assignment and the
// full served set — which includes work — is deliberately unfenced.
func openFencedEngine(t *testing.T, classes ...coordclass.Class) beads.Store {
	t.Helper()
	assigned, err := storebinding.NewClassSet(classes...)
	if err != nil {
		t.Fatalf("NewClassSet(%v): %v", classes, err)
	}
	store, closer, err := openRealWorkspaceAsHostedGateway(t, "gcg", assigned)
	if err != nil {
		t.Fatalf("opening the workspace binding for %v: %v", classes, err)
	}
	t.Cleanup(func() {
		if err := closer.Close(); err != nil {
			t.Errorf("closing the workspace binding: %v", err)
		}
	})
	return store
}

// TestOpenEngineFencesAnInfrastructureBindingToEveryNamespaceItHolds is the
// wiring half of invariant 16 for this provider.
//
// The rows over in storebinding pin what EngineReservedPrefixes returns, and
// the conformance suite in internal/beads pins that a fenced NativeDoltStore
// enforces it. Neither can see whether the computed set ever reaches the store:
// drop the option from OpenEngine and both stay green while this binding
// accepts any pinned id at all. Only an id pinned through an opened engine
// answers that, which is why this row is here and tagged.
func TestOpenEngineFencesAnInfrastructureBindingToEveryNamespaceItHolds(t *testing.T) {
	store := openFencedEngine(t, coordclass.ClassGraph, coordclass.ClassNudges)

	if _, err := store.Create(beads.Bead{ID: "ga-1", Title: "a work id pinned into an infrastructure binding", Type: "task"}); !errors.Is(err, beads.ErrPinnedIDOutsideNamespace) {
		t.Errorf("Create(%q) = %v, want ErrPinnedIDOutsideNamespace; the computed namespace set never reached the store, and this binding's id claim is decorative", "ga-1", err)
	}

	// The second half of the wiring, and the reason this is not one assertion:
	// a binding holds more than the class it mints under. Passing only the
	// first computed prefix — or only the graph one this workspace mints with —
	// would refuse the nudge records the binding exists to hold.
	for _, id := range []string{"gcg-pinned", "gcn-pinned", "gcnq-pinned"} {
		if _, err := store.Create(beads.Bead{ID: id, Title: "held by this binding", Type: "task"}); err != nil {
			t.Errorf("Create(%q) was refused: %v; the store was fenced to less than the binding holds", id, err)
		}
	}
}

// TestOpenEngineLeavesAWorkServingBindingUnfenced is the must-be-silent
// counterpart. A binding that serves work is unfenceable — work beads carry the
// operator's configured rig or HQ prefix — so OpenEngine must pass that through
// as an unfenced store rather than as an empty-but-present namespace set, which
// would refuse everything.
func TestOpenEngineLeavesAWorkServingBindingUnfenced(t *testing.T) {
	store := openFencedEngine(t, coordclass.ClassWork, coordclass.ClassGraph)
	if _, err := store.Create(beads.Bead{ID: "someRig-1", Title: "a work bead under an operator-configured prefix", Type: "task"}); err != nil {
		t.Errorf("Create(%q) was refused: %v; a binding serving work claims no namespace and must hold whatever the operator configured", "someRig-1", err)
	}
}

// TestOpenEngineRefusesAWorkspaceOnAnotherIDPrefix proves the prefix
// requirement against a real workspace, not just against the comparison: a
// workspace that mints under the work store's namespace is refused before its
// store escapes.
func TestOpenEngineRefusesAWorkspaceOnAnotherIDPrefix(t *testing.T) {
	classes, err := workspaceClasses()
	if err != nil {
		t.Fatalf("building the served class set: %v", err)
	}

	store, closer, err := openRealWorkspaceAsHostedGateway(t, "gc", classes)
	if !errors.Is(err, ErrInvalidWorkspaceBinding) {
		if closer != nil {
			_ = closer.Close()
		}
		t.Fatalf("OpenEngine on a foreign-prefix workspace = %v, want %v", err, ErrInvalidWorkspaceBinding)
	}
	if store != nil || closer != nil {
		t.Fatal("a refused open returned a store or a closer")
	}
}
