package main

// The boot gate against this build's workspace refusal. The linked beads
// library migrates a workspace behind it at the open, and gc cannot read a
// workspace's schema before that open, so a city whose [storage] names an
// embedded (or local-server) beads workspace is refused at boot in one line.
// A city with no [storage] section never reaches the provider and boots
// exactly as before, even with a workspace directory lying in it.

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/storebinding/beadsworkspace"
)

// provisionEmbeddedWorkspaceConfig gives the binding's workspace the
// configuration an earlier gc served it from: embedded mode, the default. No
// library opens it here.
func provisionEmbeddedWorkspaceConfig(t *testing.T, cityPath string) string {
	t.Helper()
	root, err := beadsworkspace.WorkspaceRoot(cityPath, "infra")
	if err != nil {
		t.Fatalf("resolving the workspace root: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(root, ".beads"), 0o755); err != nil {
		t.Fatalf("creating %s: %v", root, err)
	}
	if err := os.WriteFile(filepath.Join(root, ".beads", "metadata.json"), []byte("{}\n"), 0o644); err != nil {
		t.Fatalf("writing the workspace configuration: %v", err)
	}
	return root
}

func TestStorageGateRefusesAnEmbeddedWorkspaceBindingInOneLine(t *testing.T) {
	cityPath := t.TempDir()
	stubInfraMigrationSource(t)
	// The city's bd is the linked library's own series, so the backend gate is
	// the refusal this workspace meets: a bd of another series, or one that
	// cannot report its version, is refused first.
	linkedBD := filepath.Join(t.TempDir(), "bin", "bd")
	writeFakeBdVersionScript(t, linkedBD, "bd version "+strings.TrimPrefix(beads.PinnedLibraryVersion, "v"))
	t.Setenv("PATH", filepath.Dir(linkedBD)+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("BD_BIN", "")
	root := provisionEmbeddedWorkspaceConfig(t, cityPath)

	var stderr bytes.Buffer
	routes, err := storageBootGate(cityPath, workspaceSplitConfig("infra"), "gc start", nil, &stderr)
	if err == nil {
		_ = routes.close()
		t.Fatal("a city served from an embedded workspace booted on a library that would migrate it")
	}
	if !errors.Is(err, beadsworkspace.ErrWorkspaceBackendRefused) {
		t.Fatalf("the gate refused with %v, want %v", err, beadsworkspace.ErrWorkspaceBackendRefused)
	}
	msg := err.Error()
	if strings.Contains(msg, "\n") {
		t.Fatalf("the refusal spans lines: %q", msg)
	}
	for _, want := range []string{`binding "infra"`, root, "embedded mode with no gateway credential", "keep running the previous gc"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("the refusal %q does not contain %q", msg, want)
		}
	}
	if _, present, noteErr := readBornSplitServedNote(cityPath); noteErr != nil {
		t.Fatalf("reading the served-binding note: %v", noteErr)
	} else if present {
		t.Errorf("a refused boot recorded a served binding at %s", bornSplitServedNotePath(cityPath))
	}
}

func TestStorageGateWithoutAStorageSectionNeverMeetsTheWorkspaceRefusal(t *testing.T) {
	registries := countStorageRegistryConstructions(t)
	refuseInfraMigrationSource(t)
	cityPath := t.TempDir()
	provisionEmbeddedWorkspaceConfig(t, cityPath) // a workspace lying in the city, named by no [storage]

	for _, cfg := range []*config.City{nil, {}, {Beads: config.BeadsConfig{Provider: "bd"}}} {
		var stderr bytes.Buffer
		routes, err := storageBootGate(cityPath, cfg, "gc start", nil, &stderr)
		if err != nil {
			t.Fatalf("a city with no [storage] was refused: %v", err)
		}
		if routes != nil {
			t.Fatalf("a city with no [storage] resolved routes %+v, want none", routes)
		}
		if stderr.Len() != 0 {
			t.Errorf("a city with no [storage] wrote to stderr: %q", stderr.String())
		}
	}
	if *registries != 0 {
		t.Errorf("the no-config path constructed %d provider registr(ies); it must never reach the workspace provider", *registries)
	}
}
