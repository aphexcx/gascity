package beadsworkspace

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/storebinding"
)

// Which workspaces this build's linked beads library may open.
//
// The library this build links (the beads fork's 1.4) migrates a store behind
// it at the open itself: the main lane under bd's consent, and the
// clone-local (ignored) lane with no consent whenever the main lane is
// current. It has no open that leaves a store's schema alone, and gc cannot
// read a workspace's schema cursors before that open (an embedded engine has
// no SQL handle until the library opens it). gc never migrates a store, so it
// admits only the one workspace the library opens without migrating: a hosted
// binding the library reaches as a gateway, whose server owns the schema
// (beads internal/storage/dolt/store.go: schema init runs only when
// !cfg.ReadOnly && !cfg.Gateway; gateway_credential.go sets cfg.Gateway when
// the open carries a credential command and no fixed server user).
//
// Every other workspace is refused before the library sees it, with one line
// that names the binding and why:
//
//   - embedded mode, and a server-mode workspace with no gateway credential:
//     the library would migrate the workspace if it is behind;
//   - proxied-server mode: the library serves it through a bd proxy whose
//     store implements none of the checked updates and closes that session
//     metadata writes need, and it reads the proxy's database rather than the
//     .beads/embeddeddolt one an earlier gc served the same binding from;
//   - a backend other than dolt, which the library would dispatch to an
//     extension this build has never exercised.
//
// The refusal lifts when the library exports an open that does not migrate
// (or a read of a store's schema that needs no open), so the embedded and
// local-server paths below it are kept as they are.

// workspaceMetadata is the part of the workspace configuration that decides
// how the linked library opens it.
type workspaceMetadata struct {
	Backend        string `json:"backend"`
	DoltMode       string `json:"dolt_mode"`
	DoltServerUser string `json:"dolt_server_user"`
}

// readWorkspaceMetadata reads the configuration file workspaceProvisioned
// found, in the current spelling or the legacy one.
func readWorkspaceMetadata(root string) (workspaceMetadata, string, error) {
	for _, path := range []string{workspaceConfigPath(root), workspaceLegacyConfigPath(root)} {
		data, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return workspaceMetadata{}, path, err
		}
		var meta workspaceMetadata
		if err := json.Unmarshal(data, &meta); err != nil {
			return workspaceMetadata{}, path, fmt.Errorf("parsing %s: %w", path, err)
		}
		meta.Backend = strings.ToLower(strings.TrimSpace(meta.Backend))
		meta.DoltMode = strings.ToLower(strings.TrimSpace(meta.DoltMode))
		meta.DoltServerUser = strings.TrimSpace(meta.DoltServerUser)
		return meta, path, nil
	}
	return workspaceMetadata{}, workspaceConfigPath(root), os.ErrNotExist
}

// hostedGatewayBinding reports whether spec selects the credential bridge:
// the one binding shape whose open carries a gateway credential command.
func hostedGatewayBinding(spec storebinding.BindingSpec) bool {
	return spec.Provider == ProviderID && strings.TrimSpace(spec.URL) != "" && spec.Auth == storebinding.AuthCredentialProvider
}

// refuseMigratingBackend refuses, before the library opens it, every workspace
// the library could migrate or that this build has not proven it can serve.
func (p *workspaceProvider) refuseMigratingBackend(spec storebinding.BindingSpec) error {
	meta, path, err := readWorkspaceMetadata(p.root)
	if err != nil {
		return fmt.Errorf("reading the workspace configuration of binding %q at %s: %w", p.spec.Name, path, err)
	}
	if meta.Backend != "" && meta.Backend != "dolt" {
		return p.backendRefusal(fmt.Sprintf("its configuration %s names the %q backend, which this build has never served a binding from", path, meta.Backend))
	}
	mode := meta.DoltMode
	if mode == "" {
		mode = "embedded"
	}
	switch {
	case mode == "proxied-server":
		return p.backendRefusal(fmt.Sprintf("its configuration %s selects proxied-server mode; the linked beads library serves that through a bd proxy whose store cannot make the checked updates and closes session metadata needs, and from the proxy's database rather than the .beads/embeddeddolt one an earlier gc served this binding from", path))
	case !hostedGatewayBinding(spec):
		return p.backendRefusal(fmt.Sprintf("its workspace at %s is opened in %s mode with no gateway credential, and the linked beads library (schema v%d) migrates a workspace behind it at that open, one-way, before gc can read the workspace's schema", p.root, mode, beads.SchemaCursorMain))
	case mode != "server":
		return p.backendRefusal(fmt.Sprintf("it is a hosted binding, but its configuration %s selects %s mode, so the library would not open it as a gateway (which never migrates) and would migrate it if it is behind; set dolt_mode to \"server\"", path, mode))
	case meta.DoltServerUser != "":
		return p.backendRefusal(fmt.Sprintf("it is a hosted binding, but its configuration %s fixes dolt_server_user %q, so the library would connect as that user rather than as a gateway (which never migrates) and would migrate the store if it is behind", path, meta.DoltServerUser))
	}
	return nil
}

// ErrWorkspaceBackendRefused reports a workspace this build's linked beads
// library is not allowed to open: one it would migrate at the open, or one
// whose backend this build has not proven it can serve.
var ErrWorkspaceBackendRefused = errors.New("beads workspace binding refused: this build's linked beads library may not open it")

func (p *workspaceProvider) backendRefusal(cause string) error {
	return fmt.Errorf("%w: storage binding %q: %s. Move the binding to the bd provider, or keep running the previous gc until the beads library can open a workspace without migrating it",
		ErrWorkspaceBackendRefused, p.spec.Name, cause)
}
