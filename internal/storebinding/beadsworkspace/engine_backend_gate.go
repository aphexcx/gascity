package beadsworkspace

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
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
// the open is in server mode and carries a credential command, before any
// configured server user is consulted).
//
// Every other workspace is refused before the library sees it, with one line
// that names the binding and why:
//
//   - a workspace the library opens in embedded mode, and one it opens in
//     server mode with no gateway credential: the library would migrate the
//     workspace if it is behind;
//   - proxied-server mode: the library serves it through a bd proxy whose
//     store implements none of the checked updates and closes that session
//     metadata writes need, and it reads the proxy's database rather than the
//     .beads/embeddeddolt one an earlier gc served the same binding from;
//   - a backend other than dolt, which the library would dispatch to an
//     extension this build has never exercised.
//
// Which mode the library opens a workspace in is the library's decision, so
// librarySelection below restates the library's own rule for the fields a
// workspace configuration carries, value for value: the exact dolt_mode
// spelling it compares (lower-cased, never trimmed), and its inference of
// server mode from a dolt_server_host that is not this machine when no mode is
// set. A configuration the two could read differently is resolved toward the
// refusal, never toward an open the library could migrate.
//
// The refusal lifts when the library exports an open that does not migrate
// (or a read of a store's schema that needs no open), so the embedded and
// local-server paths below it are kept as they are.

// workspaceMetadata is the part of the workspace configuration that decides
// how the linked library opens it. The values are kept exactly as the file
// spells them: the library does not normalize them, so neither does gc.
type workspaceMetadata struct {
	Backend        string `json:"backend"`
	DoltMode       string `json:"dolt_mode"`
	DoltServerHost string `json:"dolt_server_host"`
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
		return meta, path, nil
	}
	return workspaceMetadata{}, workspaceConfigPath(root), os.ErrNotExist
}

// librarySelection is the engine the linked library's open selects for a
// workspace configuration.
type librarySelection string

const (
	selectsEmbedded      librarySelection = "embedded"
	selectsServer        librarySelection = "server"
	selectsProxiedServer librarySelection = "proxied-server"
)

// selection restates the linked library's backend choice for this
// configuration (beads.go openBestAvailable: routesThroughProxy, then
// configfile.Config.IsDoltServerMode, else embedded), with the BEADS_
// environment withheld as every workspace open withholds it:
//
//   - dolt_mode, when set, decides alone, compared lower-cased and untrimmed:
//     "proxied-server" is the proxy, "server" is server mode, and any other
//     spelling, "server " included, is embedded;
//   - with no dolt_mode, a dolt_server_host that is not this machine infers
//     server mode (configfile.Config.HostImpliesServerMode), and anything else
//     is embedded.
//
// The library also consults a config.yaml dolt.mode and dolt.host when the
// configuration names neither; gc reads those as embedded, which can only
// refuse a workspace the library would have opened as a gateway, never admit
// one it would open otherwise.
func (m workspaceMetadata) selection() librarySelection {
	mode := strings.ToLower(m.DoltMode)
	switch {
	case mode == string(selectsProxiedServer):
		return selectsProxiedServer
	case m.DoltMode != "":
		if mode == string(selectsServer) {
			return selectsServer
		}
		return selectsEmbedded
	case m.DoltServerHost != "" && !libraryLocalHost(m.DoltServerHost):
		return selectsServer
	}
	return selectsEmbedded
}

// libraryLocalHost is the linked library's configfile.IsLocalHostString: the
// hosts it reads as this machine, from which it infers no server mode. Those
// are an empty host, "localhost", 127.0.0.1, the unspecified addresses and the
// IPv6 loopback in any spelling. Every other address, another IPv4 loopback
// such as 127.0.0.2 included, and every other name, is a host elsewhere.
func libraryLocalHost(host string) bool {
	h := strings.TrimSpace(host)
	if strings.HasPrefix(h, "[") && strings.HasSuffix(h, "]") {
		h = h[1 : len(h)-1]
	}
	h = strings.ToLower(h)
	if h == "" || h == "localhost" {
		return true
	}
	addr, err := netip.ParseAddr(h)
	if err != nil || addr.Zone() != "" {
		return false
	}
	addr = addr.Unmap()
	switch {
	case addr.Is4():
		return addr == netip.AddrFrom4([4]byte{127, 0, 0, 1}) || addr.IsUnspecified()
	case addr.Is6():
		return addr.IsLoopback() || addr.IsUnspecified()
	}
	return false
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
	// The library opens only "" and "dolt" as Dolt (configfile.IsSupportedBackend
	// compares exactly); any other spelling is an extension or a refusal.
	if meta.Backend != "" && meta.Backend != "dolt" {
		return p.backendRefusal(fmt.Sprintf("its configuration %s names the %q backend, which this build has never served a binding from", path, meta.Backend))
	}
	selected := meta.selection()
	switch {
	case selected == selectsProxiedServer:
		return p.backendRefusal(fmt.Sprintf("its configuration %s selects proxied-server mode; the linked beads library serves that through a bd proxy whose store cannot make the checked updates and closes session metadata needs, and from the proxy's database rather than the .beads/embeddeddolt one an earlier gc served this binding from", path))
	case !hostedGatewayBinding(spec):
		return p.backendRefusal(fmt.Sprintf("its workspace at %s is opened in %s mode with no gateway credential, and the linked beads library (schema v%d) migrates a workspace behind it at that open, one-way, before gc can read the workspace's schema", p.root, selected, beads.SchemaCursorMain))
	case selected != selectsServer:
		return p.backendRefusal(fmt.Sprintf("it is a hosted binding, but its configuration %s (dolt_mode %q, dolt_server_host %q) selects embedded mode, so the library would not open it as a gateway (which never migrates) and would migrate it if it is behind; set dolt_mode to exactly \"server\"", path, meta.DoltMode, meta.DoltServerHost))
	}
	return nil
}

// ErrWorkspaceBackendRefused reports a workspace this build's linked beads
// library is not allowed to open: one it would migrate at the open, or one
// whose backend this build has not proven it can serve.
var ErrWorkspaceBackendRefused = errors.New("beads workspace binding refused: this build's linked beads library may not open it")

func (p *workspaceProvider) backendRefusal(cause string) error {
	return fmt.Errorf("%w: storage binding %q: %s. %s", ErrWorkspaceBackendRefused, p.spec.Name, cause, workspaceRecoveryAdvice)
}

// workspaceRecoveryAdvice is the way out every refusal of a beads-workspace
// binding names. This build has no other engine for such a binding (its
// compiled storage providers are sqlite-beads and beads-workspace, and neither
// reads a workspace's beads), and the served-binding note holds any re-pointing
// of classes a binding has served, so the advice is the one route that loses
// nothing.
const workspaceRecoveryAdvice = "To serve this binding, keep running the previous gc until the linked beads library can open the workspace without migrating it. A binding that has never served this city's classes can instead be replaced by a sqlite-beads binding in [storage]; once it has served them, the city's served-binding note holds every other target until the workspace's contents are recovered (docs/runbooks/split-storage-classes.md)"
