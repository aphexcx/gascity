package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
)

// Round-2 finding 5 on PR 210, at the opener: an external endpoint whose
// root/plaintext SQL probe is denied. A gateway open of it is admitted to be
// verified after the open (the open itself migrates nothing); any other open
// is refused before the linked library sees the store.
func TestAdmitNativeSchemaVerifiesAGatewayOpenAfterIt(t *testing.T) {
	denied := errors.New("Error 1045 (28000): Access denied for user 'root'")
	deniedRead := func(context.Context, string) (int, int, bool, error) { return 0, 0, false, denied }
	verify, err := admitNativeSchemaWith(context.Background(), deniedRead, func() bool { return true }, "/city")
	if err != nil || !verify {
		t.Fatalf("gateway open of an unreadable endpoint = (verify %v, %v), want admitted for verification after the open", verify, err)
	}
	verify, err = admitNativeSchemaWith(context.Background(), deniedRead, func() bool { return false }, "/city")
	if verify || !errors.Is(err, denied) {
		t.Fatalf("non-gateway open of an unreadable endpoint = (verify %v, %v), want refused with the probe's error", verify, err)
	}

	// Cursors gc can read decide before the open, gateway or not.
	libraryMain, libraryIgnored := beads.PinnedSchemaCursors()
	behind := func(context.Context, string) (int, int, bool, error) {
		return libraryMain, libraryIgnored - 5, true, nil
	}
	if verify, err := admitNativeSchemaWith(context.Background(), behind, func() bool { return true }, "/city"); verify || !beads.IsNativeSchemaMismatch(err) {
		t.Fatalf("readable store behind the library = (verify %v, %v), want refused before the open", verify, err)
	}
}

// The after-open half: the cursors read over the gateway connection decide,
// and an unreadable one refuses.
func TestVerifiedGatewaySchemaAdmitsOnlyTheLibrarysCursors(t *testing.T) {
	libraryMain, libraryIgnored := beads.PinnedSchemaCursors()
	if err := verifiedGatewaySchema("/city", libraryMain, libraryIgnored, nil); err != nil {
		t.Fatalf("at the library's cursors: %v", err)
	}
	if err := verifiedGatewaySchema("/city", libraryMain, libraryIgnored-5, nil); !beads.IsNativeSchemaMismatch(err) {
		t.Fatalf("behind the library: %v, want a NativeSchemaMismatchError", err)
	}
	readErr := errors.New("i/o timeout")
	if err := verifiedGatewaySchema("/city", 0, 0, readErr); !errors.Is(err, readErr) || !strings.Contains(err.Error(), "over its own gateway connection") {
		t.Fatalf("unreadable over the gateway: %v, want the read error named", err)
	}
}

// writeExternalCityScope writes a city whose own store is a direct external
// Dolt endpoint (server mode, not proxied).
func writeExternalCityScope(t *testing.T) string {
	t.Helper()
	t.Setenv("GC_BEADS", "bd")
	t.Setenv("GC_DOLT", "skip")
	cityPath := t.TempDir()
	if err := os.MkdirAll(filepath.Join(cityPath, ".beads"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cityPath, "city.toml"), []byte("[workspace]\nname = \"gateway\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cityPath, ".beads", "config.yaml"), []byte(`issue_prefix: demo
gc.endpoint_origin: city_canonical
gc.endpoint_status: verified
dolt.host: gateway.example.com
dolt.port: 3307
dolt.auto-start: false
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cityPath, ".beads", "metadata.json"), []byte(`{"backend":"dolt","dolt_mode":"server","dolt_database":"demo"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	return cityPath
}

// A native open authenticates as a gateway exactly when its env carries a
// credential command and the scope is an external, non-proxied endpoint.
func TestNativeOpenIsGatewayNeedsAnExternalEndpointAndACredentialCommand(t *testing.T) {
	city := writeExternalCityScope(t)
	target, ok, err := canonicalScopeDoltTarget(city, city)
	if err != nil || !ok || !target.External {
		t.Fatalf("fixture target = %+v ok=%v err=%v, want an external endpoint", target, ok, err)
	}
	if !nativeOpenIsGateway(city, city, map[string]string{"BEADS_DOLT_CREDENTIAL_COMMAND": "/opt/gc/bin/gc internal beads-credential"}) {
		t.Fatal("an external endpoint opened with a credential command was not read as a gateway open")
	}
	if nativeOpenIsGateway(city, city, map[string]string{"BEADS_DOLT_CREDENTIAL_COMMAND": "  "}) {
		t.Fatal("an open with no credential command was read as a gateway open")
	}
	managed := t.TempDir()
	if nativeOpenIsGateway(managed, managed, map[string]string{"BEADS_DOLT_CREDENTIAL_COMMAND": "/opt/gc/bin/gc internal beads-credential"}) {
		t.Fatal("a scope that is not an external endpoint was read as a gateway open")
	}
}
