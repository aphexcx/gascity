package api

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/cacheexec"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/importsvc"
	"github.com/gastownhall/gascity/internal/packman"
)

const gateService = "[[service]]\nname = \"svc\"\nkind = \"proxy_process\"\n\n[service.process]\ncommand = [\"true\"]\n"

// packAddCity is a city on disk with GC_HOME under the test's temp folder and
// the source policy's resolver stubbed, for adds of staged remote packs.
type packAddCity struct {
	t      *testing.T
	gcHome string
	dir    string
	lock   map[string]packman.LockedPack
}

func newPackAddCity(t *testing.T) *packAddCity {
	t.Helper()
	restoreResolver := stubPackSourceResolver(t, map[string][]net.IP{
		"github.com": {net.ParseIP("140.82.112.3")},
	})
	t.Cleanup(restoreResolver)
	c := &packAddCity{t: t, gcHome: t.TempDir(), dir: t.TempDir(), lock: map[string]packman.LockedPack{}}
	t.Setenv("GC_HOME", c.gcHome)
	writeGateFile(t, filepath.Join(c.dir, "city.toml"), "[workspace]\n")
	writeGateFile(t, filepath.Join(c.dir, ".gc", "site.toml"), "workspace_name = \"test-city\"\n")
	writeGateFile(t, filepath.Join(c.dir, "pack.toml"), "[pack]\nname = \"test-city\"\nschema = 2\n")
	return c
}

// remote stages a git pack in the repo cache for source and returns its
// checkout and commit. The sync seam pins it; the city does not import it.
func (c *packAddCity) remote(source, packToml string) (string, string) {
	c.t.Helper()
	commit := stageCachedGitPack(c.t, c.gcHome, source, packToml)
	c.lock[source] = packman.LockedPack{Version: "1.0.0", Commit: commit}
	return filepath.Join(c.gcHome, "cache", "repos", config.RepoCacheKey(source, commit)), commit
}

// seams stubs the network for an add of source: it resolves to commit and the
// lock sync answers every staged remote's pin.
func (c *packAddCity) seams(commit string) {
	c.t.Helper()
	orig := packImportSeams
	packImportSeams = importsvc.Deps{
		ResolveVersion: func(_, _, _ string) (packman.ResolvedVersion, error) {
			return packman.ResolvedVersion{Version: "1.0.0", Commit: commit}, nil
		},
		DefaultConstraint: func(string) (string, error) { return "^1.0", nil },
		SyncLock: func(string, map[string]config.Import, packman.InstallMode) (*packman.Lockfile, error) {
			packs := make(map[string]packman.LockedPack, len(c.lock))
			for source, pin := range c.lock {
				packs[source] = pin
			}
			return &packman.Lockfile{Schema: packman.LockfileSchema, Packs: packs}, nil
		},
	}
	c.t.Cleanup(func() { packImportSeams = orig })
}

// files reads the files an add may write; nil means absent.
func (c *packAddCity) files() map[string][]byte {
	c.t.Helper()
	out := map[string][]byte{}
	for _, rel := range []string{"city.toml", "pack.toml", "packs.lock", filepath.Join(".gc", "site.toml")} {
		data, err := os.ReadFile(filepath.Join(c.dir, rel))
		if err != nil && !os.IsNotExist(err) {
			c.t.Fatal(err)
		}
		out[rel] = data
	}
	return out
}

func (c *packAddCity) assertFiles(before map[string][]byte) {
	c.t.Helper()
	after := c.files()
	for rel, data := range before {
		if string(data) != string(after[rel]) || (data == nil) != (after[rel] == nil) {
			c.t.Errorf("%s changed:\nbefore=%q\nafter=%q", rel, data, after[rel])
		}
	}
}

func postPackAdd(t *testing.T, state State, h http.Handler, source string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("POST", cityURL(state, "/packs"), strings.NewReader(fmt.Sprintf(`{"source":%q}`, source)))
	req.Header.Set("X-GC-Request", "true")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

// The add judges what the import changes over the API too: a fault the city
// already carries is not charged to a clean pack. One the running city
// tolerates lets the pack install (201); one its own reload refuses ends with
// the city's own answer (409), never does-not-load (422).
func TestHandlePackAddStandingCityFaults(t *testing.T) {
	tests := []struct {
		name  string
		plant func(c *packAddCity)
		want  int
	}{
		{
			name: "fatal-kind warning from an imported pack",
			plant: func(c *packAddCity) {
				bad := filepath.Join(t.TempDir(), "baddur")
				writeGateFile(t, filepath.Join(bad, "pack.toml"), "[pack]\nname = \"baddur\"\nschema = 2\n")
				writeGateFile(t, filepath.Join(bad, "agents", "w", "agent.toml"), "start_command = \"true\"\nidle_timeout = \"nonsense\"\n")
				writeGateFile(t, filepath.Join(c.dir, "pack.toml"), fmt.Sprintf("[pack]\nname = \"test-city\"\nschema = 2\n\n[imports.baddur]\nsource = %q\n", bad))
			},
			want: http.StatusCreated,
		},
		{
			name: "reload check the city's own files fail",
			plant: func(c *packAddCity) {
				a, b := filepath.Join(t.TempDir(), "svca"), filepath.Join(t.TempDir(), "svcb")
				writeGateFile(t, filepath.Join(a, "pack.toml"), "[pack]\nname = \"svca\"\nschema = 2\n\n"+gateService)
				writeGateFile(t, filepath.Join(b, "pack.toml"), "[pack]\nname = \"svcb\"\nschema = 2\n\n"+gateService)
				writeGateFile(t, filepath.Join(c.dir, "pack.toml"), fmt.Sprintf("[pack]\nname = \"test-city\"\nschema = 2\n\n[imports.svca]\nsource = %q\n\n[imports.svcb]\nsource = %q\n", a, b))
			},
			want: http.StatusConflict,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := newPackAddCity(t)
			tc.plant(c)
			const source = "https://github.com/example/clean.git"
			_, commit := c.remote(source, "[pack]\nname = \"clean\"\nschema = 2\n")
			c.seams(commit)
			state := &packCheckState{fakeMutatorState: newFakeMutatorState(t)}
			state.cityPath = c.dir
			h := newTestCityHandler(t, state)

			before := c.files()
			w := postPackAdd(t, state, h, source)
			if w.Code != tc.want {
				t.Fatalf("status = %d, want %d; body = %s", w.Code, tc.want, w.Body.String())
			}
			if tc.want != http.StatusCreated {
				c.assertFiles(before)
				return
			}
			if !strings.Contains(string(c.files()["pack.toml"]), "[imports.clean]") {
				t.Fatalf("pack.toml has no clean import:\n%s", c.files()["pack.toml"])
			}
		})
	}
}

// The add's trial loads run inside the process that serves the city. A
// refused add leaves that process's cache guard as it was: the city's active
// scope (which guarded runs validate) and the checkouts registered for
// execution. Here the running city's scope is published by hand, empty, so any
// publish by the add's loads shows; and no load has registered the checkouts.
func TestHandlePackAddRefusalLeavesTheCacheGuardAsItWas(t *testing.T) {
	c := newPackAddCity(t)
	const (
		imported = "https://github.com/example/svca.git"
		refused  = "https://github.com/example/svcb.git"
	)
	importedDir, importedCommit := c.remote(imported, "[pack]\nname = \"svca\"\nschema = 2\n\n"+gateService)
	refusedDir, refusedCommit := c.remote(refused, "[pack]\nname = \"svcb\"\nschema = 2\n\n"+gateService)
	writeGateFile(t, filepath.Join(c.dir, "pack.toml"), fmt.Sprintf("[pack]\nname = \"test-city\"\nschema = 2\n\n[imports.svca]\nsource = %q\nversion = \"sha:%s\"\n", imported, importedCommit))
	writeGateFile(t, filepath.Join(c.dir, "packs.lock"), fmt.Sprintf("schema = 1\n\n[packs.%q]\nversion = \"1.0.0\"\ncommit = %q\n", imported, importedCommit))
	c.seams(refusedCommit)
	cacheexec.PublishScope(c.dir, nil)
	registered := map[string]bool{importedDir: cacheexec.HasOwner(importedDir), refusedDir: cacheexec.HasOwner(refusedDir)}
	for dir, was := range registered {
		if was {
			t.Fatalf("fixture: checkout %s is registered before the add", filepath.Base(dir))
		}
	}

	state := &packCheckState{fakeMutatorState: newFakeMutatorState(t)}
	state.cityPath = c.dir
	h := newTestCityHandler(t, state)
	w := postPackAdd(t, state, h, refused)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want %d; body = %s", w.Code, http.StatusUnprocessableEntity, w.Body.String())
	}

	for dir, was := range registered {
		if got := cacheexec.HasOwner(dir); got != was {
			t.Errorf("checkout %s registered = %v after the refused add, want %v as before", filepath.Base(dir), got, was)
		}
	}
	// A prune of checkouts no lock names (and any repair of the city's own)
	// must not break the city's guarded runs: its scope is still empty.
	for _, dir := range []string{importedDir, refusedDir} {
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
	}
	ctx := cacheexec.WithCity(t.Context(), c.dir)
	if err := cacheexec.ValidateConfiguredShellCommand(ctx, "true", c.dir, []string{}); err != nil {
		t.Fatalf("a guarded run of the city fails after the refused add: %v", err)
	}
}

// recordingCheckState counts the calls the add makes to the state's own load
// check, so a test sees the API hand the controller's loader to the add.
type recordingCheckState struct {
	*packCheckState
	loads, runtimeChecks int
}

func (s *recordingCheckState) LoadCityForCheck(fs fsys.FS, cityPath string) (*config.City, []string, error) {
	s.loads++
	return s.packCheckState.LoadCityForCheck(fs, cityPath)
}

func (s *recordingCheckState) ValidatePackRuntimes(cfg *config.City) error {
	s.runtimeChecks++
	return s.packCheckState.ValidatePackRuntimes(cfg)
}

func TestHandlePackAddChecksWithTheStatesOwnLoader(t *testing.T) {
	c := newPackAddCity(t)
	const source = "https://github.com/example/clean.git"
	_, commit := c.remote(source, "[pack]\nname = \"clean\"\nschema = 2\n")
	c.seams(commit)
	state := &recordingCheckState{packCheckState: &packCheckState{fakeMutatorState: newFakeMutatorState(t)}}
	state.cityPath = c.dir
	h := newTestCityHandler(t, state)

	w := postPackAdd(t, state, h, source)
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, want %d; body = %s", w.Code, http.StatusCreated, w.Body.String())
	}
	// Three loads: the city as it is, as it would be, and between the two writes.
	if state.loads != 3 {
		t.Errorf("state loads = %d, want 3: the add must check with the state's own loader", state.loads)
	}
	if state.runtimeChecks == 0 {
		t.Error("the add never asked the state to vet pack runtimes")
	}
}
