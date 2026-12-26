package main

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"

	"github.com/gastownhall/gascity/internal/config"
)

// A bd-owned proxied scope publishes no endpoint for gc to project: bd starts
// the proxy on its next command and the child Dolt server listens on a port
// only bd's own client discovers. So the projection is the same map on every
// call — the backend markers and the proxy selector — and rebuilding it per bd
// invocation bought nothing while costing a full city-config load and pack
// expansion each time.
//
// Two things are memoised here, both keyed by (city, scope):
//
//   - the projection itself, so `gc doctor`'s hundreds of bd calls parse
//     city.toml once instead of once per fork;
//   - nothing about liveness. Readiness belongs to bd on this path (D3/R2):
//     it auto-starts the proxy, and a command that cannot reach it reports its
//     own error. gc must not answer that question by running a city-wide
//     health fan-out from inside an environment builder.
//
// The cache is invalidated by a stamp over the files that decide both the
// classification and the projection, so a rewritten city.toml or a migrated
// binding is still picked up inside a long-lived supervisor process.
var (
	proxiedScopeRuntimeEnvCache sync.Map // proxiedScopeRuntimeEnvKey → *proxiedScopeRuntimeEnvEntry
	// proxiedScopeRuntimeEnvBuilds counts cache misses so a test can prove the
	// projection is built once rather than per call.
	proxiedScopeRuntimeEnvBuilds atomic.Int64
)

type proxiedScopeRuntimeEnvKey struct {
	city  string
	scope string
}

type proxiedScopeRuntimeEnvEntry struct {
	stamp string
	env   map[string]string
	pin   proxiedBDPin
}

// Retain only the two workspace values that select bd. Expand them again on
// hits so a reference such as $HOME/bin follows the process environment.
type proxiedBDPin struct {
	workspace map[string]string
	expanded  map[string]string
	ambient   string
	snapshot  bool
	selection bdSelection
	files     []bdPinFile
}

type bdPinFile struct {
	path string
	key  string
}

// Stat follows links, so the same key detects a replacement of the link's
// target as well as a rewrite in place. A failed stat stays current only
// while it fails for the same reason. Unknown identities force a refresh.
func bdPinFileKey(path string) string {
	info, err := os.Stat(path)
	if os.IsNotExist(err) {
		return "missing"
	}
	if err != nil {
		var errno syscall.Errno
		if errors.As(err, &errno) {
			return fmt.Sprintf("errno:%d", errno)
		}
		return ""
	}
	return bdProbeFileKey(path, info)
}

func (p *proxiedBDPin) resolve(cfg *config.City, snapshot bool, env map[string]string) error {
	p.snapshot = snapshot
	if cfg == nil {
		env["BD_BIN"] = ""
		return nil
	}
	p.workspace = map[string]string{"BD_BIN": cfg.Workspace.Env["BD_BIN"]}
	if path, ok := cfg.Workspace.Env["PATH"]; ok {
		p.workspace["PATH"] = path
	}
	return p.refresh(env)
}

func (p *proxiedBDPin) refresh(env map[string]string) error {
	p.expanded = expandEnvMap(p.workspace)
	p.ambient = os.Getenv("BD_BIN")
	// Never append into the cached slice shared with concurrent readers.
	p.files = nil
	seen := make(map[string]bool)
	watch := func(path string) {
		if !seen[path] {
			seen[path] = true
			p.files = append(p.files, bdPinFile{path, bdPinFileKey(path)})
		}
	}
	selection, err := selectWorkspaceBD(p.expanded, p.ambient, func(path string) (string, error) {
		// An invalid ambient pin can become executable without an env change.
		watch(path)
		return lookPathForBD(path)
	})
	if err != nil {
		return err
	}
	p.selection = selection
	for _, dir := range filepath.SplitList(selection.workspacePath) {
		if dir = strings.TrimSpace(dir); filepath.IsAbs(dir) {
			// Match the cleaned directory used by bdOnWorkspacePath's Join.
			watch(filepath.Clean(dir))
		}
	}
	// A directory stamp catches new entries, but not chmod on a rejected
	// file or creation of a dangling link's target. Watch before LookPath.
	env["BD_BIN"] = selection.pinWithLookup(func(path string) (string, error) {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			watch(path)
		}
		return lookPathForBD(path)
	})
	return nil
}

func (p *proxiedBDPin) current() bool {
	if p.workspace == nil {
		return true
	}
	if p.ambient != os.Getenv("BD_BIN") {
		return false
	}
	if (strings.Contains(p.workspace["PATH"], "$") || strings.Contains(p.workspace["BD_BIN"], "$")) &&
		!maps.Equal(p.expanded, expandEnvMap(p.workspace)) {
		return false
	}
	for _, file := range p.files {
		if file.key == "" || file.key != bdPinFileKey(file.path) {
			return false
		}
	}
	return true
}

// proxiedScopeRuntimeEnvInputs lists the files whose content decides whether a
// scope is proxied and what its projection contains. config.yaml is on the
// list because scopeUsesProxiedDoltMode falls back to it for a scope whose
// metadata predates dolt_mode, so a canonical config rewrite can flip the
// classification on its own.
func proxiedScopeRuntimeEnvInputs(cityPath, scopeRoot string) []string {
	return []string{
		filepath.Join(cityPath, "city.toml"),
		filepath.Join(cityPath, ".gc", scopeOwnershipFile),
		filepath.Join(scopeRoot, ".beads", "metadata.json"),
		filepath.Join(scopeRoot, ".beads", "config.yaml"),
		filepath.Join(scopeRoot, ".beads", "proxied_server_client_info.json"),
	}
}

func proxiedScopeRuntimeEnvStamp(cityPath, scopeRoot string) string {
	var stamp strings.Builder
	for _, path := range proxiedScopeRuntimeEnvInputs(cityPath, scopeRoot) {
		info, err := os.Stat(path)
		if err != nil {
			stamp.WriteString("-|")
			continue
		}
		fmt.Fprintf(&stamp, "%d.%d|", info.Size(), info.ModTime().UnixNano())
	}
	return stamp.String()
}

func proxiedScopeRuntimeEnvCacheKey(cityPath, scopeRoot string) proxiedScopeRuntimeEnvKey {
	return proxiedScopeRuntimeEnvKey{
		city:  normalizePathForCompare(cityPath),
		scope: normalizePathForCompare(scopeRoot),
	}
}

// cachedProxiedScopeRuntimeEnv returns a private copy of a still-current
// projection. Callers mutate what they get back.
//
// On a miss it also returns the stamp it just read, which the caller must hand
// back to remember. That stamp has to be the PRE-build
// one: the builder reads city.toml, the ownership journal, metadata.json and
// the sidecar as it goes, and a rewrite landing between those reads and the
// Store would otherwise be recorded as already-observed — the projection would
// hold the old content under the new file identity and serve it until the next
// unrelated rewrite. Stamping first makes a torn read store an already-stale
// stamp, so the very next call rebuilds.
func (opts bdEnvOptions) cachedProxiedScopeRuntimeEnv(cityPath, scopeRoot string, pin *proxiedBDPin) (map[string]string, string, error) {
	stamp := proxiedScopeRuntimeEnvStamp(cityPath, scopeRoot)
	key := proxiedScopeRuntimeEnvCacheKey(cityPath, scopeRoot)
	value, ok := proxiedScopeRuntimeEnvCache.Load(key)
	if !ok {
		return nil, stamp, nil
	}
	entry, ok := value.(*proxiedScopeRuntimeEnvEntry)
	if !ok || entry.stamp != stamp || entry.pin.snapshot != (opts.cityConfig != nil) {
		return nil, stamp, nil
	}
	*pin = entry.pin
	env := maps.Clone(entry.env)
	if cfg := opts.cityConfig; cfg != nil && !pin.matches(cfg.Workspace.Env) {
		if err := pin.resolve(cfg, true, env); err != nil {
			return env, stamp, err
		}
	} else if pin.current() {
		if !pin.selection.pathConfigured {
			env["BD_BIN"] = pin.selection.pinned
		}
		return env, stamp, nil
	} else if err := pin.refresh(env); err != nil {
		return env, stamp, err
	}
	// Do not reinstate a projection evicted or rebuilt during the lookup.
	proxiedScopeRuntimeEnvCache.CompareAndSwap(key, entry, &proxiedScopeRuntimeEnvEntry{
		stamp: stamp, env: maps.Clone(env), pin: *pin,
	})
	return env, stamp, nil
}

func (p *proxiedBDPin) matches(env map[string]string) bool {
	path, ok := env["PATH"]
	prev, had := p.workspace["PATH"]
	return ok == had && path == prev && env["BD_BIN"] == p.workspace["BD_BIN"]
}

// remember stores a projection under the stamp read before it was built, and
// returns it. One built from a config that can be older than that stamp is not
// stored. A snapshot is the caller's own config and is matched on every hit.
func (p *proxiedBDPin) remember(cityPath, scopeRoot, stamp string, env map[string]string) map[string]string {
	proxiedScopeRuntimeEnvBuilds.Add(1)
	if !p.snapshot && invocationConfigOpen() {
		return env
	}
	proxiedScopeRuntimeEnvCache.Store(proxiedScopeRuntimeEnvCacheKey(cityPath, scopeRoot), &proxiedScopeRuntimeEnvEntry{
		stamp: stamp,
		env:   maps.Clone(env),
		pin:   *p,
	})
	return env
}

// forgetProxiedScopeRuntimeEnv drops every scope projection cached for a city.
// The stamp covers ordinary rewrites; this is for the in-process callers that
// change a city's topology themselves and must not read their own stale
// answer afterwards — `gc beads city migrate-proxied`, which flips a scope
// from managed-direct to bd-owned proxied and then pings it through the same
// env builder, and finalizeCanonicalBdScopeInit, which is where `gc init` and
// `gc rig add` commit a scope's canonical binding.
func forgetProxiedScopeRuntimeEnv(cityPath string) {
	city := normalizePathForCompare(cityPath)
	proxiedScopeRuntimeEnvCache.Range(func(key, _ any) bool {
		if k, ok := key.(proxiedScopeRuntimeEnvKey); ok && k.city == city {
			proxiedScopeRuntimeEnvCache.Delete(key)
		}
		return true
	})
}

// applyProxiedScopeRuntimeEnvFn is the last projection step before the cache
// Store, injected by the test that proves a rewrite landing DURING a build is
// not swallowed by the stamp. Production always runs the real function.
var applyProxiedScopeRuntimeEnvFn = applyProxiedScopeRuntimeEnv

// applyProxiedScopeRuntimeEnv completes the projection for a bd-owned proxied
// scope: the proxy selector plus, for an external upstream, the endpoint bd's
// sidecar recorded. It deliberately resolves no host or port for a local
// upstream — bd's proxy owns that listener.
func applyProxiedScopeRuntimeEnv(env map[string]string, scopeRoot string) error {
	applyProxiedDoltEnv(env)
	external, err := proxiedScopeHasExternalUpstream(scopeRoot)
	if err != nil {
		return err
	}
	if !external {
		return nil
	}
	overrides, err := inheritedProviderExternalEndpointEnv(scopeRoot, providerScopeIntent{Transport: "proxied", Target: "external"})
	if err != nil {
		return err
	}
	maps.Copy(env, overrides)
	return nil
}
