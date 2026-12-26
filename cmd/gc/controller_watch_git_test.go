package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/config"
)

// cityWatch is a city with the config watcher on the paths that the controller
// itself would watch.
type cityWatch struct {
	*gateFixture
	targets []config.WatchTarget
	dirty   atomic.Bool
	pokeCh  chan struct{}
	stderr  bytes.Buffer
}

// startWatch loads the city as it stands and starts its config watcher.
func startWatch(f *gateFixture) *cityWatch {
	f.t.Helper()
	old := debounceDelay
	debounceDelay = 5 * time.Millisecond
	f.t.Cleanup(func() { debounceDelay = old })

	cfg, prov, err := config.LoadWithIncludes(osFS{}, filepath.Join(f.city, "city.toml"))
	if err != nil {
		f.t.Fatalf("fixture: load city: %v", err)
	}
	w := &cityWatch{gateFixture: f, targets: config.WatchTargets(prov, cfg, f.city), pokeCh: make(chan struct{}, 1)}
	f.t.Cleanup(watchConfigTargets(w.targets, &w.dirty, w.pokeCh, &w.stderr))
	return w
}

// gitWatchFixture is a watched city that imports one remote pack.
type gitWatchFixture struct {
	*cityWatch
	pack string // the pack's checkout in the cache, the root of its repository
}

func newGitWatchFixture(t *testing.T) *gitWatchFixture {
	t.Helper()
	f := newGateFixture(t)
	source, commit := f.gitPack("tools", map[string]string{
		".gitignore":               "*.tmp\n",
		".github/workflows/ci.yml": "name: ci\n",
		"agents/w/agent.toml":      "start_command = \"true\"\n",
	})
	f.write(filepath.Join(f.city, "pack.toml"), fmt.Sprintf("[pack]\nname = \"gate\"\nschema = 2\n\n[imports.tools]\nsource = %q\nversion = \"^1.0\"\n", source))
	if r := f.importCmd("upgrade"); r.code != 0 {
		t.Fatalf("fixture: gc import upgrade: %s", r)
	}
	cacheRoot, err := config.GlobalRepoCacheRoot()
	if err != nil {
		t.Fatal(err)
	}
	pack := filepath.Join(cacheRoot, config.RepoCacheKey(source, commit))

	w := startWatch(f)
	watched := false
	for _, target := range w.targets {
		watched = watched || (target.Recursive && samePath(target.Path, pack))
	}
	if !watched {
		t.Fatalf("fixture: the pack's checkout %s is not watched recursively: %+v", pack, w.targets)
	}
	return &gitWatchFixture{cityWatch: w, pack: pack}
}

// requireNoReload fails when the watcher asks for a reload within the window.
func (f *cityWatch) requireNoReload(after string) {
	f.t.Helper()
	// Negative-assertion window: asserts no watcher poke arrives.
	select {
	case <-f.pokeCh:
		f.t.Fatalf("the watcher asked for a reload after %s; stderr=%q", after, f.stderr.String())
	case <-time.After(250 * time.Millisecond):
	}
	if f.dirty.Load() {
		f.t.Fatalf("the config is marked dirty after %s; stderr=%q", after, f.stderr.String())
	}
}

// requireReload adds a line to path and fails when the watcher asks for no
// reload.
func (f *cityWatch) requireReload(path string) {
	f.t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		f.t.Fatal(err)
	}
	f.requireReloadAfter("a change of "+path, func() { f.write(path, string(data)+"\n") })
}

// requireReloadAfter makes a change and fails when the watcher asks for no
// reload. One write is several file events, which a slow machine can spread
// over more than one debounce, so it then waits until the watcher is quiet: a
// late poke must not stand in for the next change's own.
func (f *cityWatch) requireReloadAfter(what string, change func()) {
	f.t.Helper()
	change()
	awaitClose(f.t, f.pokeCh, "watcher poke after "+what)
	if !f.dirty.Load() {
		f.t.Fatalf("the config is not marked dirty after %s; stderr=%q", what, f.stderr.String())
	}
	for quiet := false; !quiet; {
		select {
		case <-f.pokeCh:
		case <-time.After(250 * time.Millisecond):
			quiet = true
		}
	}
	f.dirty.Store(false)
}

// gc's own check of a cached pack writes a receipt below the checkout's .git
// folder. A pack that is the root of its repository is watched, so without the
// exclusion each check asks for a reload, whose check asks for the next one.
func TestConfigWatcherIgnoresGitFolderOfImportedPack(t *testing.T) {
	f := newGitWatchFixture(t)

	receipt := filepath.Join(f.pack, ".git", "gc-validation-v1.json")
	if err := os.Remove(receipt); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if err := config.ValidatePresentRemoteCaches(f.city); err != nil {
		t.Fatalf("ValidatePresentRemoteCaches: %v", err)
	}
	if _, err := os.Stat(receipt); err != nil {
		t.Fatalf("fixture: the check wrote no receipt: %v", err)
	}
	f.requireNoReload("gc's own check of the cached pack")

	mustGitImport(t, f.pack, "update-ref", "refs/heads/other", "HEAD")
	f.write(filepath.Join(f.pack, ".git", "new-folder", "file"), "x\n")
	f.requireNoReload("git's own writes in the cached pack")

	// The watcher is alive, and everything that is configuration still counts.
	for _, path := range []string{
		filepath.Join(f.pack, "pack.toml"),
		filepath.Join(f.pack, "agents", "w", "agent.toml"),
		filepath.Join(f.city, "city.toml"),
		filepath.Join(f.city, "pack.toml"),
		filepath.Join(f.city, "packs.lock"),
	} {
		f.requireReload(path)
	}
}

// Only the name .git itself is left out: a name that merely begins or ends
// with it is a pack's own file.
func TestConfigWatcherWatchesNamesThatOnlyResembleGit(t *testing.T) {
	f := newGitWatchFixture(t)
	f.requireReload(filepath.Join(f.pack, ".gitignore"))
	f.requireReload(filepath.Join(f.pack, ".github", "workflows", "ci.yml"))
}

func TestShouldIgnoreConfigWatchEvent(t *testing.T) {
	tests := []struct {
		path string
		want bool
	}{
		{"/packs/p/.git", true},
		{"/packs/p/.git/gc-validation-v1.json", true},
		{"/packs/p/.git/refs/heads/main", true},
		{"/packs/p/vendor/q/.git/index", true},
		{".git", true},
		{"/city/.gc", true},
		{"/city/.gc/runtime/trace.log", true},
		{"/city/.beads/beads.db", true},
		{"/packs/p/.gitignore", false},
		{"/packs/p/.gitattributes", false},
		{"/packs/p/.github", false},
		{"/packs/p/.github/workflows/ci.yml", false},
		{"/packs/p.git/pack.toml", false},
		{"/packs/p/git/pack.toml", false},
		{"/packs/p/pack.toml", false},
		{"/city/packs.lock", false},
		{"", false},
		{".", false},
	}
	for _, tc := range tests {
		if got := shouldIgnoreConfigWatchEvent(filepath.FromSlash(tc.path)); got != tc.want {
			t.Errorf("shouldIgnoreConfigWatchEvent(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
}
