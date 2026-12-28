package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// bdOwnerLabelDirectoryMatchesScope compares the configured store with the
// directory-selected store using bd's project, data path, backend, and (for Dolt)
// SQL database name.
// A data path alone can contain several Dolt server databases. The runner must
// use the create's binary, projected environment, and configured scope cwd.
// env also supplies that same environment to Git-root discovery.
// Explicit database overrides are handled before this probe. An unavailable or
// invalid answer cannot authorize a parent read from the configured store.
func bdOwnerLabelDirectoryMatchesScope(ctx context.Context, run bdWatchRunFunc, scopeRoot, directory string, env []string) (bool, error) {
	return bdSelectorsMatchScope(ctx, run, scopeRoot, []string{"--directory", directory}, false, env)
}

// bdSelectorsMatchScope is that comparison for any of bd's database selectors.
// database says that one of them is a database flag (--db, --database or
// --global). bd where and bd dolt show follow a path given with --db, but open
// no store: for a database given by its name they answer with the configured
// one, whatever the name. So the database itself is asked too, with bd sql,
// which opens what a data command opens. An embedded store has no bd sql, and
// there bd takes no database by name either.
func bdSelectorsMatchScope(ctx context.Context, run bdWatchRunFunc, scopeRoot string, selectors []string, database bool, env []string) (bool, error) {
	return bdStoreMatchesScope(ctx, run, run, scopeRoot, selectors, database, env)
}

// bdStoreMatchesScope is bdSelectorsMatchScope with a runner of its own for each
// side: own runs bd as the scope's configuration has it, with env, and selected as
// the command does whose store is compared. An environment that chooses a store can
// then not choose it for both.
func bdStoreMatchesScope(ctx context.Context, own, selected bdWatchRunFunc, scopeRoot string, selectors []string, database bool, env []string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	query := func(run bdWatchRunFunc, args []string, result any) error {
		var out, errOut bytes.Buffer
		if code := run(ctx, args, &out, &errOut); code != 0 {
			return &bdExitError{verb: args[0], code: code, stderr: strings.TrimSpace(errOut.String())}
		}
		if err := json.Unmarshal(out.Bytes(), result); err != nil {
			return fmt.Errorf("reading bd %s answer: %w", args[0], err)
		}
		return nil
	}
	type identity struct {
		project, dataPath, backend, database string
	}
	probe := func(run bdWatchRunFunc, selector []string) (store identity, embedded bool, err error) {
		var location struct {
			Path         string `json:"path"`
			DatabasePath string `json:"database_path"`
		}
		if err := query(run, append([]string{"where", "--json"}, selector...), &location); err != nil {
			return identity{}, false, err
		}
		if database {
			// bd repeats a path as --db gave it. A relative one starts at the
			// directory bd runs in, whatever -C names.
			for _, path := range []*string{&location.Path, &location.DatabasePath} {
				if *path != "" && !filepath.IsAbs(*path) {
					*path = filepath.Join(scopeRoot, *path)
				}
			}
		}
		if !filepath.IsAbs(location.Path) || (location.DatabasePath != "" && !filepath.IsAbs(location.DatabasePath)) {
			return identity{}, false, fmt.Errorf("bd where returned no absolute path/database_path: %q / %q", location.Path, location.DatabasePath)
		}
		// Proxied stores can keep their data outside the workspace, in which
		// case bd where omits database_path. The canonical project still
		// identifies the binding; compare its backend and database below.
		dataPath := location.DatabasePath
		if dataPath != "" {
			dataPath = normalizePathForCompare(dataPath)
		}
		var config struct {
			Backend  string `json:"backend"`
			Database string `json:"database"`
			Embedded bool   `json:"embedded"`
		}
		if err := query(run, append([]string{"dolt", "show", "--json"}, selector...), &config); err != nil {
			return identity{}, false, err
		}
		if strings.TrimSpace(config.Backend) == "" {
			return identity{}, false, fmt.Errorf("bd dolt show returned no backend")
		}
		// bd reports only the backend for non-Dolt storage bindings. Their
		// identity comes from the project and data path, without a SQL name.
		if config.Backend == "dolt" && strings.TrimSpace(config.Database) == "" {
			return identity{}, false, fmt.Errorf("bd dolt show returned no database name")
		}
		return identity{
			project:  normalizePathForCompare(location.Path),
			dataPath: dataPath,
			backend:  config.Backend,
			database: config.Database,
		}, config.Embedded, nil
	}
	selectedBy := "directory"
	if database {
		selectedBy = "database"
	}
	configured, _, err := probe(own, nil)
	if err != nil {
		return false, fmt.Errorf("configured store: %w", err)
	}
	chosen, embedded, err := probe(selected, selectors)
	if err != nil {
		return false, fmt.Errorf("%s-selected store: %w", selectedBy, err)
	}
	// bd's data commands preserve a configured redirect source's raw database
	// name. Its no-store diagnostics resolve the target before reading that name.
	// Recover this one field from the known scope, leaving discovery to bd.
	if configured.backend == "dolt" && configured.project != normalizePathForCompare(filepath.Join(scopeRoot, ".beads")) {
		sourceRoot := scopeRoot
		sharedSource := false
		gitRoot, inRepo, err := bdOwnerLabelGitRoot(ctx, scopeRoot, env)
		if err != nil {
			return false, fmt.Errorf("resolving configured scope Git root: %w", err)
		}
		if inRepo {
			gitBeads := filepath.Join(gitRoot, ".beads")
			if _, err := os.Stat(filepath.Join(gitBeads, "redirect")); err == nil {
				gitStore, _, err := probe(own, []string{"--directory", gitRoot})
				if err != nil {
					return false, fmt.Errorf("git-root redirect: %w", err)
				}
				if gitStore.project != normalizePathForCompare(gitBeads) {
					// GetRedirectInfo checks the subprocess's Git root before
					// BEADS_DIR. -C selects a project without changing that cwd,
					// so this source database applies to both data commands.
					sourceRoot, sharedSource = gitRoot, true
				}
			} else if !errors.Is(err, os.ErrNotExist) {
				return false, fmt.Errorf("checking Git-root redirect: %w", err)
			}
		}
		data, err := os.ReadFile(filepath.Join(sourceRoot, ".beads", "metadata.json"))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, fmt.Errorf("reading configured redirect metadata: %w", err)
		}
		if err == nil {
			var source struct {
				Database string `json:"dolt_database"`
			}
			if err := json.Unmarshal(data, &source); err != nil {
				return false, fmt.Errorf("reading configured redirect database: %w", err)
			}
			if source.Database != "" {
				configured.database = source.Database
				// A path given with --db is opened under its own database name.
				if sharedSource && chosen.backend == "dolt" && !database {
					chosen.database = source.Database
				}
			}
		}
	}
	if database && chosen.project == configured.project && chosen.backend == "dolt" && !embedded {
		var rows []struct {
			Name string `json:"name"`
		}
		if err := query(selected, append([]string{"sql", "--json", "SELECT DATABASE() AS name"}, selectors...), &rows); err != nil {
			return false, fmt.Errorf("%s-selected store: %w", selectedBy, err)
		}
		if len(rows) != 1 || strings.TrimSpace(rows[0].Name) == "" {
			return false, fmt.Errorf("%s-selected store: bd sql returned no database name", selectedBy)
		}
		chosen.database = rows[0].Name
		if strings.EqualFold(chosen.database, configured.database) {
			chosen.database = configured.database // Dolt's database names have no case
		}
	}
	return configured == chosen, nil
}

// bdExitError is a bd call of gc's own that bd ended with an exit code.
type bdExitError struct {
	verb   string
	code   int
	stderr string
}

func (e *bdExitError) Error() string {
	return fmt.Sprintf("bd %s exited %d: %s", e.verb, e.code, e.stderr)
}

// bdOwnerLabelGitRoot retains Git-locating variables because bd inherits them
// too. A repository probe that sanitizes them can identify a different redirect.
func bdOwnerLabelGitRoot(ctx context.Context, scopeRoot string, env []string) (string, bool, error) {
	cmd := exec.CommandContext(ctx, "git", "rev-parse", "--show-toplevel")
	cmd.Dir = scopeRoot
	cmd.Env = env
	out, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return "", false, ctx.Err()
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 128 {
			return "", false, nil
		}
		return "", false, err
	}
	root := strings.TrimSpace(string(out))
	if !filepath.IsAbs(root) {
		return "", false, fmt.Errorf("git returned no absolute root: %q", root)
	}
	return root, true, nil
}
