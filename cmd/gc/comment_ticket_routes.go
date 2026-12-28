package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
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

// newBdScope returns the scope of a resolved bd invocation. bd's data commands go by
// BEADS_DIR and never look at an inherited BEADS_DB or BD_DB beside it. Its where and
// dolt show rank those two first, and so would answer for another store than the
// command opens: they are left out.
func newBdScope(cityPath string, target execStoreTarget, bdPath string, env []string) bdScope {
	env = withEnvValue(workQueryEnvForDir(env, target.ScopeRoot), "BD_JSON_ENVELOPE", "0")
	if filepath.IsAbs(bdPath) {
		env = withEnvValue(env, "BD_BIN", bdPath)
	}
	if hookClaimEnvValue(env, "BEADS_DIR") != "" {
		env = removeEnvKey(removeEnvKey(env, "BEADS_DB"), "BD_DB")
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

// configured is the scope as the city's configuration alone names it, without a
// database that the caller's environment chose.
func (s bdScope) configured() bdScope {
	for _, name := range bdDatabaseSelectorEnv {
		s.env = removeEnvKey(s.env, name)
	}
	return s
}

// on is the scope with a database chosen by name, as bd chooses it for a route.
func (s bdScope) on(database string) bdScope {
	s.env = withEnvValue(s.env, bdServerDatabaseEnv, database)
	return s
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

// watchRunner runs bd for a comparison of stores (bdStoreMatchesScope), and where
// what it says on stderr is asked for.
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

// abs is a path as bd, which runs in the scope's directory, gave it.
func (s bdScope) abs(path string) string {
	if filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(s.target.ScopeRoot, path)
}

// beadsDir asks bd for the .beads directory of the store that selectors name, or
// else of the scope's own.
func (s bdScope) beadsDir(selectors ...string) (string, error) {
	var where struct {
		Path string `json:"path"`
	}
	if err := s.ask(&where, selectors, "where"); err != nil {
		return "", err
	}
	if where.Path == "" {
		return "", errors.New("bd where named no directory")
	}
	return s.abs(where.Path), nil
}

// ownBeadsDir returns the .beads directory of the scope's own store, and whether a
// redirect leads to it. bd is asked only then: bd 1.3 rewrites the settings of an older
// workspace that it is asked about.
func (s bdScope) ownBeadsDir() (dir string, redirected bool, err error) {
	dir = hookClaimEnvValue(s.env, "BEADS_DIR")
	if dir != "" && !hasRedirect(dir) {
		return normalizePathForCompare(s.abs(dir)), false, nil
	}
	if dir, err = s.beadsDir(); err != nil {
		return "", true, err
	}
	return normalizePathForCompare(dir), true, nil
}

// hasRedirect reports whether a .beads directory can name another in its place.
func hasRedirect(dir string) bool {
	_, err := os.Lstat(filepath.Join(dir, "redirect"))
	return !errors.Is(err, os.ErrNotExist)
}

// bdEndpoint is what holds a store's databases, as a client of the store reaches it:
// bd itself for an embedded store, else a server.
type bdEndpoint struct {
	Backend  string `json:"backend"`
	Embedded bool   `json:"embedded"`
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Socket   string `json:"socket"`
}

func (e bdEndpoint) String() string {
	switch {
	case e.Embedded:
		return "an embedded database"
	case e.Socket != "":
		return "socket " + e.Socket
	default:
		return fmt.Sprintf("port %d of %s", e.Port, e.Host)
	}
}

// mayBeServer reports whether two servers can be one. One server has one port and can
// have several names, and a socket says nothing of either.
func (e bdEndpoint) mayBeServer(other bdEndpoint) bool {
	return e.Socket != "" || other.Socket != "" || e.Port == other.Port
}

// bdDatabase is what bd dolt show says of a store's database.
type bdDatabase struct {
	bdEndpoint
	Database string `json:"database"`
}

// database asks bd for the database of the store that selectors name, or else of the
// scope's own.
func (s bdScope) database(selectors ...string) (bdDatabase, error) {
	var answer bdDatabase
	if err := s.ask(&answer, selectors, "dolt", "show"); err != nil {
		return bdDatabase{}, err
	}
	if !answer.Embedded {
		answer.Host = serverHost(answer.Host)
	}
	if !answer.Embedded && answer.Socket == "" {
		// bd before 1.4 goes by a socket and does not say so.
		answer.Socket = strings.TrimSpace(hookClaimEnvValue(s.env, "BEADS_DOLT_SERVER_SOCKET"))
	}
	return answer, nil
}

// ticketRoutes says whose the store is that answered for a ticket which the store
// a bd command opened does not have. bd then follows a prefix route of the opened
// store. A route can lead to a rig of this city as well as to another city, and
// nothing in the ticket's row tells the two apart: another store can have a copy of
// it. So bd is asked which store it was, and that store is compared with those the
// city's own configuration names. What cannot be found out is an error.
type ticketRoutes struct {
	cfg       *config.City
	asked     bdScope
	selectors []string
	from      string                   // the .beads directory of the opened store
	compared  map[bdRoute]storeOwnedBy // each store is compared once for a command
}

// bdRoute is where a prefix route of bd's leads: a .beads directory, and the database
// that bd opens for it.
type bdRoute struct{ dir, database string }

// openedStore is a store that a command of the asked scope opened.
type openedStore struct {
	dir string // its .beads directory
	bdDatabase
	proxied bool // bd reaches its server through a proxy of that directory's own
	byName  bool // the command chose the database by name, on the server of that directory
}

// storeOwnedBy is the outcome of comparing one store with the city's own.
type storeOwnedBy struct {
	scope    *bdScope // the scope of this city whose own store it is, nil for none
	onServer bool
	err      error
}

// leadHome reports whether the store that answered for a ticket is this city's.
func (r *ticketRoutes) leadHome(ticketID string) (bool, error) {
	route, err := r.route(ticketID)
	if err != nil {
		return false, fmt.Errorf("finding out which store bd found %s in: %w", ticketID, err)
	}
	owned, ok := r.compared[route]
	if !ok {
		owned = r.compare(route, beadPrefix(r.cfg, ticketID))
		if r.compared == nil {
			r.compared = map[bdRoute]storeOwnedBy{}
		}
		r.compared[route] = owned
	}
	err = owned.err
	if err == nil && owned.scope != nil && owned.onServer {
		err = owned.scope.has(ticketID)
	}
	if err != nil {
		return false, fmt.Errorf("finding out which store bd found %s in: %w", ticketID, err)
	}
	return owned.scope != nil, nil
}

// has returns an error for a ticket that the scope's own store does not have itself.
func (s bdScope) has(ticketID string) error {
	_, found, err := rowOf(beads.NewBdStore(s.target.ScopeRoot, s.runner()), ticketID)
	if err == nil && !found {
		err = fmt.Errorf("the %s store itself does not have it", scopeLabel(s.target))
	}
	return err
}

// route asks bd for the route by which it finds a ticket. Which of several prefixes
// bd takes, and where a redirect at the end leads, differ between its versions and
// from what its own diagnostics resolve, so nothing of that is worked out here: with
// BD_DEBUG_ROUTING bd says what it did, in the same words since 1.3. It is asked for the
// ticket's comments, because it writes nothing for those. A show makes the ticket the one
// that an update or a close without an ID is for, in bd 1.3 with --readonly too.
func (r *ticketRoutes) route(ticketID string) (bdRoute, error) {
	ctx, cancel := context.WithTimeout(context.Background(), commentLedgerTimeout)
	defer cancel()
	asked := r.asked
	asked.env = withEnvValue(asked.env, "BD_DEBUG_ROUTING", "1")
	var out, said bytes.Buffer
	if code := asked.watchRunner().run(ctx, slices.Concat(r.selectors, []string{"--readonly", "comments", "--json", ticketID}), &out, &said); code != 0 {
		return bdRoute{}, &bdExitError{verb: "comments", code: code, stderr: strings.TrimSpace(said.String())}
	}
	found := bdRoutesIn(said.String(), ticketID)
	if len(found) != 1 {
		return bdRoute{}, fmt.Errorf("bd named %d prefix routes to it", len(found))
	}
	if r.from == "" {
		from, err := r.asked.beadsDir(r.selectors...)
		if err != nil {
			return bdRoute{}, err
		}
		r.from = from
	}
	path, err := routePath(filepath.Join(r.from, "routes.jsonl"), found[0].dir)
	if err != nil {
		return bdRoute{}, err
	}
	dir, err := r.redirected(said.String(), normalizePathForCompare(filepath.Join(filepath.Dir(r.from), path, ".beads")))
	if err != nil {
		return bdRoute{}, err
	}
	return bdRoute{dir: dir, database: found[0].database}, nil
}

// bdRoutesIn reads what bd says with BD_DEBUG_ROUTING of the routes by which it found a
// ticket. The directory of each is its path as bd prints it.
func bdRoutesIn(said, ticketID string) (routes []bdRoute) {
	const beforeDatabase = " (database: "
	for line := range strings.Lines(said) {
		route, ok := strings.CutPrefix(strings.TrimSuffix(line, "\n"), "[routing] Resolved "+ticketID+" via prefix route to ")
		route, whole := strings.CutSuffix(route, ")")
		at := strings.LastIndex(route, beforeDatabase)
		if !ok || !whole || at < 1 {
			continue
		}
		found := bdRoute{dir: route[:at], database: route[at+len(beforeDatabase):]}
		if found.database != "" && !slices.Contains(routes, found) {
			routes = append(routes, found)
		}
	}
	return routes
}

// routePath returns the one path in a routes.jsonl that bd printed. bd 1.4 quotes a path
// with a character in it that a terminal would act on. bd 1.3 prints that as it is.
func routePath(file, printed string) (string, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return "", fmt.Errorf("reading the prefix routes: %w", err)
	}
	spelled := []string{printed}
	if strings.HasPrefix(printed, `"`) {
		if path, err := strconv.Unquote(printed); err == nil {
			spelled = append(spelled, path)
		}
	}
	var paths []string
	for line := range strings.Lines(string(data)) {
		var route struct {
			Path string `json:"path"`
		}
		if json.Unmarshal([]byte(line), &route) != nil {
			continue // bd skips a line it cannot read
		}
		if slices.Contains(spelled, route.Path) && !slices.Contains(paths, route.Path) {
			paths = append(paths, route.Path)
		}
	}
	if len(paths) != 1 {
		return "", fmt.Errorf("bd named a prefix route to %q, and %s has %d such paths", printed, file, len(paths))
	}
	return paths[0], nil
}

// redirected returns where bd went from a .beads directory: to the end of the redirect in
// it, or nowhere else. bd prints both ends of a redirect as they are, with an arrow
// between them that can be a part of either, so its line is read from the end that is
// known.
func (r *ticketRoutes) redirected(said, dir string) (string, error) {
	const arrow = " -> "
	var ends []string
	for line := range strings.Lines(said) {
		followed, ok := strings.CutPrefix(strings.TrimSuffix(line, "\n"), "[routing] Followed redirect from ")
		for at := 0; ok && at < len(followed); at++ {
			to, isArrow := strings.CutPrefix(followed[at:], arrow)
			if !isArrow || normalizePathForCompare(r.asked.abs(followed[:at])) != dir {
				continue
			}
			if info, err := os.Stat(to); !filepath.IsAbs(to) || err != nil || !info.IsDir() {
				continue // a line break has cut the name off
			}
			if to = normalizePathForCompare(to); !slices.Contains(ends, to) {
				ends = append(ends, to)
			}
		}
	}
	if len(ends) == 0 && !hasRedirect(dir) {
		return dir, nil
	}
	if len(ends) != 1 {
		return "", fmt.Errorf("bd named %d ends of the redirect in %s", len(ends), dir)
	}
	return ends[0], nil
}

// compare compares the store at the end of a route with those that the city's
// configuration names. bd opened that store from the scope it was asked in, with that
// scope's environment, so on the server which that environment names.
func (r *ticketRoutes) compare(route bdRoute, prefix string) storeOwnedBy {
	shown, err := r.asked.on(route.database).database("--db", route.dir)
	if err != nil {
		return storeOwnedBy{err: err}
	}
	named, _, err := storeSettings(route.dir)
	if err != nil {
		return storeOwnedBy{err: err}
	}
	opened := routedOpen{asked: r.asked, selectors: r.selectors, from: r.from, dir: route.dir, named: named, shown: shown}
	if err := opened.isAsShown(); err != nil {
		return storeOwnedBy{err: err}
	}
	return r.ownerOf(openedStore{dir: route.dir, bdDatabase: shown}, cityScopes(r.asked.cityPath, r.cfg, prefix))
}

// ownerOf looks among scopes for the one whose own store an opened store is.
func (r *ticketRoutes) ownerOf(store openedStore, scopes []execStoreTarget) storeOwnedBy {
	var unread error
	for _, target := range scopes {
		scope, err := openBdScope(r.asked.cityPath, r.cfg, target)
		same := false
		if err == nil {
			scope = scope.configured()
			same, err = r.isStoreOf(scope, store)
		}
		if same {
			return storeOwnedBy{scope: &scope, onServer: !store.Embedded}
		}
		if err != nil {
			unread = errors.Join(unread, fmt.Errorf("comparing it with the %s store: %w", scopeLabel(target), err))
		}
	}
	return storeOwnedBy{err: unread}
}

// isStoreOf compares an opened store with a scope's own.
func (r *ticketRoutes) isStoreOf(scope bdScope, store openedStore) (bool, error) {
	dir, redirected, err := scope.ownBeadsDir()
	if err != nil {
		return false, err
	}
	sameDir := dir == store.dir
	if !sameDir && store.Embedded {
		return false, nil // an embedded database is in its own directory, a server has those of many
	}
	if !sameDir && !redirected {
		if may, err := mayHaveDatabase(dir, store.Database); err != nil || !may {
			return false, err
		}
	}
	own, err := scope.database()
	if err != nil {
		return false, err
	}
	settings, _, err := storeSettings(dir)
	if err != nil {
		return false, err
	}
	if !own.Embedded && own.Socket == "" {
		// bd before 1.4 takes a socket from metadata.json for the scope's own store, does
		// not say so, and does not take it for a store at the end of a route.
		own.Socket = settings.Socket
	}
	if !sameDir {
		if own.Embedded || !strings.EqualFold(own.Database, store.Database) || !own.mayBeServer(store.bdEndpoint) {
			return false, nil
		}
		proxied := store.proxied || settings.proxied()
		if proxied && !store.byName {
			return false, nil // one store's proxy leads to no other's, and bd names no port of its own for it
		}
		if !proxied && store.byName && own.bdEndpoint == store.bdEndpoint {
			return true, nil
		}
		return false, fmt.Errorf("both use a database %q on %s", store.Database, store)
	}
	if own.bdEndpoint != store.bdEndpoint {
		return false, fmt.Errorf("bd was sent to %s for it, and its own is at %s", store, own)
	}
	return bdStoreMatchesScope(context.Background(), scope.watchRunner().run, r.asked.on(store.Database).watchRunner().run,
		scope.target.ScopeRoot, []string{"--db", store.dir}, true, scope.env)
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
