//go:build integration

package main

// The beads workspace provider, end to end from a city's configuration to a
// real workspace on disk. In this build the provider refuses a workspace the
// linked beads library would open in embedded mode (it migrates a workspace
// behind it at the open), so the end-to-end claim is that refusal over a
// workspace the library made itself.
//
// It is tagged because the only honest fixture is a workspace the linked beads
// library opened itself. The untagged proofs next door cover every arm that
// stops before the workspace is opened.

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/storebinding/beadsworkspace"
)

// provisionWorkspace creates the workspace a city's binding names and gives it
// the configuration a serving workspace needs: the reserved id prefix this
// build's bindings mint under, and the coordination bead types the library's
// own closed set does not carry.
func provisionWorkspace(t *testing.T, root string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(root, ".beads"), 0o755); err != nil {
		t.Fatalf("creating %s: %v", root, err)
	}
	// The workspace's own configuration file is what makes the directory a
	// provisioned workspace; without it the library would build one from
	// defaults and this provider refuses before it can.
	if err := os.WriteFile(filepath.Join(root, ".beads", "metadata.json"), []byte("{}\n"), 0o644); err != nil {
		t.Fatalf("writing the workspace configuration: %v", err)
	}
	ctx := context.Background()
	storage, err := beads.OpenNativeStorage(ctx, root, nil)
	if err != nil {
		t.Skipf("the linked beads library cannot open a workspace here: %v", err)
	}
	if err := storage.SetConfig(ctx, "issue_prefix", "gcg"); err != nil {
		t.Fatalf("configuring the workspace id prefix: %v", err)
	}
	if err := storage.SetConfig(ctx, "types.custom", `["session","convoy","wisp","wait"]`); err != nil {
		t.Fatalf("configuring the workspace bead types: %v", err)
	}
	if err := storage.Close(); err != nil {
		t.Fatalf("closing the workspace fixture: %v", err)
	}
}

// useLinkedSeriesBD puts first on PATH a bd that reports the linked beads
// library's own release series: the bd of a host that serves a city from a
// workspace. The binding reads `bd version` before it opens a workspace and
// refuses a bd that cannot report one, and the bd that testscript.Main puts
// first on this package's PATH answers no `version`.
func useLinkedSeriesBD(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	version := strings.TrimPrefix(beads.PinnedLibraryVersion, "v")
	script := "#!/bin/sh\n" +
		`[ "$1" = version ] || { echo "stand-in bd answers only version, got: $*" >&2; exit 1; }` + "\n" +
		"echo 'bd version " + version + " (gascity integration test)'\n"
	if err := os.WriteFile(filepath.Join(dir, "bd"), []byte(script), 0o755); err != nil {
		t.Fatalf("writing the stand-in bd: %v", err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// TestStorageGateRefusesACityServedFromARealEmbeddedWorkspace is the claim
// this provider makes in this build. The linked beads library migrates a
// workspace behind it at the open, and gc cannot read a workspace's schema
// before that open, so a city whose [storage] names an embedded workspace the
// library itself made is refused at boot, in one line, the workspace is
// byte-for-byte what it was, and no served binding is recorded.
func TestStorageGateRefusesACityServedFromARealEmbeddedWorkspace(t *testing.T) {
	// Deliberately not standing in the city: the gate must resolve the binding
	// from the city it was handed, which is what a supervisor hosting many
	// cities from one process depends on.
	t.Chdir(t.TempDir())
	cityPath := t.TempDir()
	stubInfraMigrationSource(t)
	root, err := beadsworkspace.WorkspaceRoot(cityPath, "infra")
	if err != nil {
		t.Fatalf("resolving the workspace root: %v", err)
	}
	provisionWorkspace(t, root)
	useLinkedSeriesBD(t)
	before := workspaceFileSnapshot(t, root)

	var stderr bytes.Buffer
	routes, err := storageBootGate(cityPath, workspaceSplitConfig("infra"), "gc start", nil, &stderr)
	if err == nil {
		_ = routes.close()
		t.Fatal("a city served from an embedded workspace booted on a library that would migrate it")
	}
	if !errors.Is(err, beadsworkspace.ErrWorkspaceBackendRefused) {
		t.Fatalf("the gate refused with %v, want %v", err, beadsworkspace.ErrWorkspaceBackendRefused)
	}
	if strings.Contains(err.Error(), "\n") || !strings.Contains(err.Error(), `binding "infra"`) {
		t.Fatalf("the refusal is not one line naming the binding: %q", err.Error())
	}
	if after := workspaceFileSnapshot(t, root); !maps.Equal(before, after) {
		t.Fatalf("the refused boot changed the workspace at %s", root)
	}
	if _, present, noteErr := readBornSplitServedNote(cityPath); noteErr != nil {
		t.Fatalf("reading the served-binding note: %v", noteErr)
	} else if present {
		t.Errorf("a refused boot recorded a served binding at %s", bornSplitServedNotePath(cityPath))
	}
}

// workspaceFileSnapshot maps every file under root to its contents.
func workspaceFileSnapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		files[path] = string(data)
		return nil
	})
	if err != nil {
		t.Fatalf("reading the workspace at %s: %v", root, err)
	}
	return files
}
