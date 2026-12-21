//go:build integration

package beadsworkspace

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/shellquote"
)

// Round-2 finding 2, through the real credential bridge: for each metadata
// variant of the record's sequence, the linked library's own open is run with
// the credential command a hosted binding carries, against an endpoint that
// answers nothing, and what it did is compared with what the gate decided.
// The library took the gateway path when it ran the credential command (or
// refused at the credential step, which only that path reaches); it took the
// embedded path otherwise. The gate must admit exactly the workspaces the
// library opens as a gateway.
func TestGateSelectionAgreesWithTheLinkedLibrarysOpen(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the credential command fixture is a POSIX executable")
	}
	for _, tc := range []struct {
		name   string
		config string
	}{
		{name: "server mode with a fixed dolt_server_user", config: `{"backend":"dolt","database":"dolt","dolt_mode":"server","dolt_server_user":"root","dolt_server_host":"127.0.0.1","dolt_server_port":1,"dolt_database":"infra"}`},
		{name: "server mode", config: `{"backend":"dolt","database":"dolt","dolt_mode":"server","dolt_server_host":"127.0.0.1","dolt_server_port":1,"dolt_database":"infra"}`},
		{name: "no dolt_mode and a host elsewhere", config: `{"backend":"dolt","database":"dolt","dolt_server_host":"beads.example","dolt_server_port":1,"dolt_database":"infra"}`},
		{name: "dolt_mode with a trailing space", config: `{"backend":"dolt","database":"dolt","dolt_mode":"server ","dolt_server_host":"127.0.0.1","dolt_server_port":1,"dolt_database":"infra"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			city, provider, _ := hostedCityWithProvider(t)
			root := workspaceWithConfig(t, city, tc.config)
			p, ok := provider.(*workspaceProvider)
			if !ok {
				t.Fatalf("provider is %T, want *workspaceProvider", provider)
			}
			meta, _, err := readWorkspaceMetadata(p.root)
			if err != nil {
				t.Fatalf("reading the workspace configuration: %v", err)
			}
			gateAdmits := meta.selection() == selectsServer

			marker := filepath.Join(t.TempDir(), "credential-command-ran")
			helper := filepath.Join(t.TempDir(), "gc")
			script := "#!/bin/sh\n: > " + shellquote.Quote(marker) + "\nprintf '%s\\n' opaque-test\n"
			if err := os.WriteFile(helper, []byte(script), 0o700); err != nil {
				t.Fatalf("writing the credential helper: %v", err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			store, openErr := beads.OpenNativeDoltStoreAtWithoutAmbientEnvWithCredentialCommand(ctx, root, shellquote.Quote(helper)+" internal beads-credential")
			if store != nil {
				_ = store.CloseStore()
			}
			_, statErr := os.Stat(marker)
			gatewayPath := statErr == nil || (openErr != nil && strings.Contains(openErr.Error(), "resolving dolt credential command"))
			if gatewayPath != gateAdmits {
				t.Fatalf("the library took the gateway path = %v (open error: %v), but the gate admits = %v", gatewayPath, openErr, gateAdmits)
			}
		})
	}
}
