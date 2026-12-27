package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
)

// bdScope is how gc runs bd in one scope: with that scope's binary, environment
// and working directory.
type bdScope struct {
	cityPath string
	target   execStoreTarget
	bdPath   string
	env      []string
}

func newBdScope(cityPath string, target execStoreTarget, bdPath string, env []string) bdScope {
	env = withEnvValue(workQueryEnvForDir(env, target.ScopeRoot), "BD_JSON_ENVELOPE", "0")
	if filepath.IsAbs(bdPath) {
		env = withEnvValue(env, "BD_BIN", bdPath)
	}
	return bdScope{cityPath: cityPath, target: target, bdPath: bdPath, env: env}
}

// openBdScope is newBdScope for a scope no bd invocation was resolved for.
func openBdScope(cityPath string, cfg *config.City, target execStoreTarget) (bdScope, error) {
	opts := bdEnvOptions{cityConfig: cfg, recovery: bdRecoveryWithProvider}
	bdPath, err := opts.resolveBdBinaryForScope(cityPath, target.ScopeRoot)
	if err != nil {
		return bdScope{}, err
	}
	env, err := bdCommandEnvWithOptions(cityPath, cfg, target, opts)
	if err != nil {
		return bdScope{}, err
	}
	return newBdScope(cityPath, target, bdPath, env), nil
}

// runner runs bd for a store, with database selectors before every command.
func (s bdScope) runner(selectors ...string) beads.CommandRunner {
	env := hookClaimEnvMap(s.env, s.target.ScopeRoot, "")
	return func(dir, name string, args ...string) ([]byte, error) {
		ctx, cancel := context.WithTimeout(context.Background(), commentLedgerTimeout)
		defer cancel()
		return beads.ExecCommandRunnerWithExactEnvContext(ctx, env)(dir, name, slices.Concat(selectors, args)...)
	}
}

// watchRunner runs bd for a comparison of stores (bdSelectorsMatchScope).
func (s bdScope) watchRunner() *bdWatchRunner {
	return &bdWatchRunner{bdPath: s.bdPath, dir: s.target.ScopeRoot, env: s.env, cityPath: s.cityPath, scopeRoot: s.target.ScopeRoot, stderr: io.Discard}
}

// ask reads the answer of a bd diagnostic for the store that selectors name.
func (s bdScope) ask(answer any, selectors []string, args ...string) error {
	out, err := s.runner(selectors...)(s.target.ScopeRoot, "bd", append(args, "--json")...)
	if err == nil {
		err = json.Unmarshal(out, answer)
	}
	if err != nil {
		return fmt.Errorf("asking bd %s: %w", strings.Join(args, " "), err)
	}
	return nil
}

// bdBeadsDir is the .beads directory that a store is in.
type bdBeadsDir struct {
	path     string
	database bool // there is a database behind it
}

// behind is the scope with another .beads directory for its own. bd then follows a
// redirect in it, as it does for a route and does not for a directory named with
// --db. When the directory is no store, bd 1.4 says so, and bd 1.3 names the store
// of the scope it runs in.
func (s bdScope) behind(beadsDir string) bdScope {
	s.env = withEnvValue(s.env, "BEADS_DIR", beadsDir)
	return s
}

// beadsDir asks bd for the .beads directory of the store that selectors name, or
// else of the scope's own.
func (s bdScope) beadsDir(selectors ...string) (bdBeadsDir, error) {
	var where struct {
		Path         string `json:"path"`
		DatabasePath string `json:"database_path"`
	}
	if err := s.ask(&where, selectors, "where"); err != nil {
		return bdBeadsDir{}, err
	}
	if where.Path == "" {
		return bdBeadsDir{}, errors.New("bd where named no directory")
	}
	if !filepath.IsAbs(where.Path) { // bd repeats a path as --db gave it
		where.Path = filepath.Join(s.target.ScopeRoot, where.Path)
	}
	return bdBeadsDir{path: where.Path, database: where.DatabasePath != ""}, nil
}

// bdDatabase is what bd dolt show says of a store's database.
type bdDatabase struct {
	Embedded bool   `json:"embedded"`
	Database string `json:"database"`
	Port     int    `json:"port"`
}

// ticketRoutes says whose the store is that answered for a ticket which the store
// a bd command opened does not have. bd then follows a prefix route of the opened
// store. A route can lead to a rig of this city as well as to another city, and
// nothing in the ticket's row tells the two apart: another store can have a copy of
// it. So the store the route leads to is compared with those the city's own
// configuration names. What cannot be found out is an error.
type ticketRoutes struct {
	cfg       *config.City
	asked     bdScope
	selectors []string
	dirs      map[string]bdBeadsDir   // by the BEADS_DIR and the selectors bd was given
	compared  map[string]storeOwnedBy // by .beads directory
}

// storeOwnedBy is the outcome of comparing one store with the city's own.
type storeOwnedBy struct {
	thisCity bool
	err      error
}

// leadHome reports whether the store that answered for a ticket is this city's.
func (r *ticketRoutes) leadHome(ticketID string) (bool, error) {
	home, err := r.whoseAnswered(ticketID)
	if err != nil {
		return false, fmt.Errorf("finding out which store bd found %s in: %w", ticketID, err)
	}
	return home, nil
}

func (r *ticketRoutes) whoseAnswered(ticketID string) (bool, error) {
	targets, err := r.targets(ticketID)
	if err != nil {
		return false, err
	}
	var answers []bool
	for _, target := range targets {
		dir, err := r.beadsDir(r.asked.behind(target))
		if err != nil {
			return false, err
		}
		if !dir.database {
			continue // bd follows no route there
		}
		// Read-only, as bd opens the store a route leads to: another command writes
		// down bd's version there, and makes a database that is missing.
		store := beads.NewBdStore(r.asked.target.ScopeRoot, r.asked.runner("--db", dir.path, "--readonly"))
		if _, has, err := rowOf(store, ticketID); err != nil {
			return false, err
		} else if !has {
			continue
		}
		home, err := r.isThisCitys(dir.path, ticketID)
		if err != nil {
			return false, err
		}
		answers = append(answers, home)
	}
	if len(answers) == 0 {
		return false, errors.New("no prefix route leads to a store that has it")
	}
	if slices.Contains(answers, !answers[0]) {
		return false, errors.New("prefix routes lead to it in more than one store")
	}
	return answers[0], nil
}

// beadsDir is the scope's, asked once for a command.
func (r *ticketRoutes) beadsDir(scope bdScope, selectors ...string) (bdBeadsDir, error) {
	key := fmt.Sprintf("%q %q", hookClaimEnvValue(scope.env, "BEADS_DIR"), selectors)
	if dir, ok := r.dirs[key]; ok {
		return dir, nil
	}
	dir, err := scope.beadsDir(selectors...)
	if err != nil {
		return bdBeadsDir{}, err
	}
	if r.dirs == nil {
		r.dirs = map[string]bdBeadsDir{}
	}
	r.dirs[key] = dir
	return dir, nil
}

// targets returns the .beads directories that the routes for a ticket lead to, as
// bd resolves them from routes.jsonl beside the store it opened (cmd/bd/routed.go
// there). bd 1.4 takes the longest prefix that ends in a dash, bd 1.3 the one up to
// the ID's first dash. When these are two routes, both are returned.
func (r *ticketRoutes) targets(ticketID string) ([]string, error) {
	from, err := r.beadsDir(r.asked, r.selectors...)
	if err != nil {
		return nil, err
	}
	file, err := os.Open(filepath.Join(from.path, "routes.jsonl"))
	if err != nil {
		return nil, fmt.Errorf("reading the prefix routes: %w", err)
	}
	defer func() { _ = file.Close() }()
	upToDash, _, _ := strings.Cut(ticketID, "-")
	var longest, first routeEntry
	lines := bufio.NewScanner(file)
	for lines.Scan() {
		var route routeEntry
		if json.Unmarshal(lines.Bytes(), &route) != nil || route.Path == "" || !strings.HasSuffix(route.Prefix, "-") || !strings.HasPrefix(ticketID, route.Prefix) {
			continue // bd skips a line it cannot read
		}
		if len(route.Prefix) > len(longest.Prefix) {
			longest = route
		}
		if first.Path == "" && route.Prefix == upToDash+"-" {
			first = route
		}
	}
	if err := lines.Err(); err != nil {
		return nil, fmt.Errorf("reading the prefix routes: %w", err)
	}
	var targets []string
	for _, path := range []string{longest.Path, first.Path} {
		target := filepath.Join(filepath.Dir(from.path), path, ".beads")
		if path != "" && path != "." && !slices.Contains(targets, target) {
			targets = append(targets, target)
		}
	}
	return targets, nil
}

// isThisCitys reports whether the store behind a .beads directory is one that the
// city's configuration names. A command compares a store once.
func (r *ticketRoutes) isThisCitys(dir, ticketID string) (bool, error) {
	dir = normalizePathForCompare(dir)
	owned, ok := r.compared[dir]
	if !ok {
		owned.thisCity, owned.err = r.compare(dir, beadPrefix(r.cfg, ticketID))
		if r.compared == nil {
			r.compared = map[string]storeOwnedBy{}
		}
		r.compared[dir] = owned
	}
	return owned.thisCity, owned.err
}

func (r *ticketRoutes) compare(dir, prefix string) (bool, error) {
	var answered bdDatabase
	if err := r.asked.ask(&answered, []string{"--db", dir}, "dolt", "show"); err != nil {
		return false, err
	}
	var unread error
	for _, target := range cityScopes(r.asked.cityPath, r.cfg, prefix) {
		same, err := r.isStoreOf(target, dir, answered)
		if same {
			return true, nil
		}
		if err != nil {
			unread = errors.Join(unread, fmt.Errorf("comparing it with the %s store: %w", scopeLabel(target), err))
		}
	}
	return false, unread
}

// isStoreOf compares the store behind a .beads directory, whose database is
// answered, with a scope's own.
func (r *ticketRoutes) isStoreOf(target execStoreTarget, dir string, answered bdDatabase) (bool, error) {
	scope, err := openBdScope(r.asked.cityPath, r.cfg, target)
	if err != nil {
		return false, err
	}
	own, err := scope.beadsDir()
	if err != nil {
		return false, err
	}
	sameDir := normalizePathForCompare(own.path) == dir
	if !answered.Embedded { // an embedded database is in its own directory, a server has those of many
		var configured bdDatabase
		if err := scope.ask(&configured, nil, "dolt", "show"); err != nil {
			return false, err
		}
		samePort := configured.Port == answered.Port
		if !sameDir && !configured.Embedded && samePort && strings.EqualFold(configured.Database, answered.Database) {
			return false, fmt.Errorf("both use a database %q on port %d", answered.Database, answered.Port)
		}
		if sameDir && !samePort {
			return false, fmt.Errorf("bd was sent to port %d for it, and its own is %d", answered.Port, configured.Port)
		}
	}
	if !sameDir {
		return false, nil
	}
	return bdSelectorsMatchScope(context.Background(), scope.watchRunner().run, target.ScopeRoot, []string{"--db", dir}, true, scope.env)
}

// cityScopes returns the scopes whose stores are the city's own, as its
// configuration names them, those with the given prefix first.
func cityScopes(cityPath string, cfg *config.City, prefix string) []execStoreTarget {
	if cfg == nil || cityPath == "" {
		return nil
	}
	resolveRigPaths(cityPath, cfg.Rigs)
	scopes := []execStoreTarget{bdCityScopeTarget(cityPath, cfg)}
	for _, rig := range cfg.Rigs {
		if strings.TrimSpace(rig.Path) == "" {
			continue
		}
		scope := bdRigScopeTarget(cityPath, rig)
		if strings.EqualFold(scope.Prefix, prefix) {
			scopes = slices.Insert(scopes, 0, scope)
		} else {
			scopes = append(scopes, scope)
		}
	}
	return scopes
}
