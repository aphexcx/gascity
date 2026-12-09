package api

import (
	"bytes"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/importsvc"
	"github.com/gastownhall/gascity/internal/packman"
)

// packCheckState is a mutator state that composes the city the way the
// running city's reload does (here: the plain config loader), as the
// controller's own state does through CityLoadChecker.
type packCheckState struct {
	*fakeMutatorState
}

func (s *packCheckState) LoadCityForCheck(fs fsys.FS, cityPath string) (*config.City, []string, error) {
	cfg, prov, err := config.LoadWithIncludes(fs, filepath.Join(cityPath, "city.toml"))
	if err != nil {
		return nil, nil, err
	}
	return cfg, prov.Warnings, nil
}

func (s *packCheckState) ValidatePackRuntimes(*config.City) error { return nil }

func writeGateFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// gitHeadCommit reads the commit HEAD names from a fresh repository's files.
func gitHeadCommit(t *testing.T, repo string) string {
	t.Helper()
	head, err := os.ReadFile(filepath.Join(repo, ".git", "HEAD"))
	if err != nil {
		t.Fatal(err)
	}
	ref := strings.TrimPrefix(strings.TrimSpace(string(head)), "ref: ")
	commit, err := os.ReadFile(filepath.Join(repo, ".git", filepath.FromSlash(ref)))
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(commit))
}

// stageCachedGitPack commits packToml into a repository and moves it to the
// repo cache path the loader resolves for source at that commit, so the city
// loads the "fetched" pack with no network.
func stageCachedGitPack(t *testing.T, gcHome, source, packToml string) string {
	t.Helper()
	work := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	runResolverGit(t, work, "init", "--quiet")
	writeGateFile(t, filepath.Join(work, "pack.toml"), packToml)
	runResolverGit(t, work, "add", "-A")
	runResolverGit(t, work, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--quiet", "-m", "initial")
	commit := gitHeadCommit(t, work)
	cacheDir := filepath.Join(gcHome, "cache", "repos", config.RepoCacheKey(source, commit))
	if err := os.MkdirAll(filepath.Dir(cacheDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(work, cacheDir); err != nil {
		t.Fatal(err)
	}
	return commit
}

// TESTS 10: the API's add takes the same load-first path as the CLI. A pack
// whose service name collides with one the city already runs is refused and
// nothing is written.
func TestHandlePackAddRefusesAPackTheCityCannotLoad(t *testing.T) {
	restoreResolver := stubPackSourceResolver(t, map[string][]net.IP{
		"github.com": {net.ParseIP("140.82.112.3")},
	})
	defer restoreResolver()
	gcHome := t.TempDir()
	t.Setenv("GC_HOME", gcHome)

	city := t.TempDir()
	local := filepath.Join(t.TempDir(), "svca")
	service := "[[service]]\nname = \"svc\"\nkind = \"proxy_process\"\n\n[service.process]\ncommand = [\"true\"]\n"
	writeGateFile(t, filepath.Join(local, "pack.toml"), "[pack]\nname = \"svca\"\nschema = 2\n\n"+service)
	writeGateFile(t, filepath.Join(city, "city.toml"), "[workspace]\n")
	writeGateFile(t, filepath.Join(city, ".gc", "site.toml"), "workspace_name = \"test-city\"\n")
	writeGateFile(t, filepath.Join(city, "pack.toml"), fmt.Sprintf("[pack]\nname = \"test-city\"\nschema = 2\n\n[imports.svca]\nsource = %q\n", local))

	const source = "https://github.com/example/svcb.git"
	commit := stageCachedGitPack(t, gcHome, source, "[pack]\nname = \"svcb\"\nschema = 2\n\n"+service)

	orig := packImportSeams
	packImportSeams = importsvc.Deps{
		ResolveVersion: func(_, _, _ string) (packman.ResolvedVersion, error) {
			return packman.ResolvedVersion{Version: "1.0.0", Commit: commit}, nil
		},
		DefaultConstraint: func(string) (string, error) { return "^1.0", nil },
		SyncLock: func(string, map[string]config.Import, packman.InstallMode) (*packman.Lockfile, error) {
			return &packman.Lockfile{Schema: packman.LockfileSchema, Packs: map[string]packman.LockedPack{
				source: {Version: "1.0.0", Commit: commit},
			}}, nil
		},
	}
	defer func() { packImportSeams = orig }()

	state := &packCheckState{fakeMutatorState: newFakeMutatorState(t)}
	state.cityPath = city
	h := newTestCityHandler(t, state)

	files := []string{"city.toml", "pack.toml", "packs.lock", filepath.Join(".gc", "site.toml")}
	read := func() map[string][]byte {
		out := map[string][]byte{}
		for _, rel := range files {
			data, err := os.ReadFile(filepath.Join(city, rel))
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			out[rel] = data
		}
		return out
	}
	before := read()

	req := httptest.NewRequest("POST", cityURL(state, "/packs"), strings.NewReader(fmt.Sprintf(`{"source":%q}`, source)))
	req.Header.Set("X-GC-Request", "true")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)

	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want %d; body = %s", w.Code, http.StatusUnprocessableEntity, w.Body.String())
	}
	after := read()
	for _, rel := range files {
		if !bytes.Equal(before[rel], after[rel]) || (before[rel] == nil) != (after[rel] == nil) {
			t.Errorf("%s changed:\nbefore=%q\nafter=%q", rel, before[rel], after[rel])
		}
	}
}
