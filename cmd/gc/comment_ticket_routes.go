package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/beads/contract"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/fsys"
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
	if !answer.Embedded && answer.Socket == "" {
		// bd before 1.4 goes by a socket and does not say so.
		answer.Socket = strings.TrimSpace(hookClaimEnvValue(s.env, "BEADS_DOLT_SERVER_SOCKET"))
	}
	return answer, nil
}

// serverBinding is the server that the metadata.json of a .beads directory names.
func serverBinding(dir string) (contract.ConfigState, error) {
	binding, _, err := contract.ReadPersistedServerBinding(fsys.OSFS{}, filepath.Join(dir, "metadata.json"))
	if err != nil {
		return contract.ConfigState{}, fmt.Errorf("reading the server of the store in %s: %w", dir, err)
	}
	return binding, nil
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

// storeOwnedBy is the outcome of comparing one store with the city's own.
type storeOwnedBy struct {
	thisCity bool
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
		owned.thisCity, owned.err = r.compare(route, beadPrefix(r.cfg, ticketID))
		if r.compared == nil {
			r.compared = map[bdRoute]storeOwnedBy{}
		}
		r.compared[route] = owned
	}
	if owned.err != nil {
		return false, fmt.Errorf("finding out which store bd found %s in: %w", ticketID, owned.err)
	}
	return owned.thisCity, nil
}

// route asks bd for the route by which it finds a ticket. Which of several prefixes
// bd takes, and where a redirect at the end leads, differ between its versions and
// from what its own diagnostics resolve, so nothing of that is worked out here: with
// BD_DEBUG_ROUTING bd says what it did, in the same words since 1.3.
func (r *ticketRoutes) route(ticketID string) (bdRoute, error) {
	ctx, cancel := context.WithTimeout(context.Background(), commentLedgerTimeout)
	defer cancel()
	asked := r.asked
	asked.env = withEnvValue(asked.env, "BD_DEBUG_ROUTING", "1")
	var out, said bytes.Buffer
	if code := asked.watchRunner().run(ctx, slices.Concat(r.selectors, []string{"show", "--json", ticketID}), &out, &said); code != 0 {
		return bdRoute{}, &bdExitError{verb: "show", code: code, stderr: strings.TrimSpace(said.String())}
	}
	found, redirects := bdRoutesIn(said.String(), ticketID)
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
	dir := normalizePathForCompare(filepath.Join(filepath.Dir(r.from), found[0].dir, ".beads"))
	for from, to := range redirects {
		if normalizePathForCompare(r.asked.abs(from)) == dir {
			return bdRoute{dir: normalizePathForCompare(r.asked.abs(to)), database: found[0].database}, nil
		}
	}
	return bdRoute{dir: dir, database: found[0].database}, nil
}

// bdRoutesIn reads what bd says with BD_DEBUG_ROUTING: the routes by which it found a
// ticket, each with the path that routes.jsonl has for it, and where each redirect it
// followed leads.
func bdRoutesIn(said, ticketID string) (routes []bdRoute, redirects map[string]string) {
	redirects = map[string]string{}
	for line := range strings.Lines(said) {
		line = strings.TrimRight(line, "\r\n")
		if followed, ok := strings.CutPrefix(line, "[routing] Followed redirect from "); ok {
			if from, to, ok := strings.Cut(followed, " -> "); ok {
				redirects[from] = to
			}
			continue
		}
		route, ok := strings.CutPrefix(line, "[routing] Resolved "+ticketID+" via prefix route to ")
		at := strings.LastIndex(route, " (database: ")
		if !ok || at < 0 {
			continue
		}
		found := bdRoute{dir: route[:at], database: strings.TrimSuffix(route[at+len(" (database: "):], ")")}
		if !slices.Contains(routes, found) {
			routes = append(routes, found)
		}
	}
	return routes, redirects
}

// compare reports whether the store at the end of a route is one that the city's
// configuration names. bd opened that store from the scope it was asked in, with that
// scope's environment, so on the server which that environment names.
func (r *ticketRoutes) compare(route bdRoute, prefix string) (bool, error) {
	answered, err := r.asked.on(route.database).database("--db", route.dir)
	if err == nil && !answered.Embedded && answered.Socket == "" {
		err = r.serverIsKnown(route.dir)
	}
	if err != nil {
		return false, err
	}
	var unread error
	for _, target := range cityScopes(r.asked.cityPath, r.cfg, prefix) {
		same, err := r.isStoreOf(target, route, answered)
		if same {
			return true, nil
		}
		if err != nil {
			unread = errors.Join(unread, fmt.Errorf("comparing it with the %s store: %w", scopeLabel(target), err))
		}
	}
	return false, unread
}

// serverIsKnown returns an error when bd can have found a ticket on another server than
// its dolt show names for the store at the end of the route. Named with --db, that store
// is asked with its own config.yaml, and by a route it is opened with the config.yaml of
// the store the route starts from. That decides nothing where the environment names the
// server, which comes first for both, or where the store's metadata.json names the same.
func (r *ticketRoutes) serverIsKnown(dir string) error {
	binding, err := serverBinding(dir)
	if err != nil {
		return err
	}
	for _, from := range []string{r.from, dir} {
		file := filepath.Join(from, "config.yaml")
		settings, _, err := contract.ReadConfigState(fsys.OSFS{}, file)
		if err != nil {
			return fmt.Errorf("reading the server in %s: %w", file, err)
		}
		decides := func(setting, bound, variable string) bool {
			return setting != "" && setting != bound && hookClaimEnvValue(r.asked.env, variable) == ""
		}
		if decides(settings.DoltHost, binding.DoltHost, "BEADS_DOLT_SERVER_HOST") || decides(settings.DoltPort, binding.DoltPort, "BEADS_DOLT_SERVER_PORT") {
			return fmt.Errorf("%s names a server, and bd does not say whether it went there", file)
		}
	}
	return nil
}

// isStoreOf compares the store at the end of a route, whose database is answered,
// with a scope's own.
func (r *ticketRoutes) isStoreOf(target execStoreTarget, route bdRoute, answered bdDatabase) (bool, error) {
	scope, err := openBdScope(r.asked.cityPath, r.cfg, target)
	if err != nil {
		return false, err
	}
	scope = scope.configured()
	dir, err := scope.beadsDir()
	if err != nil {
		return false, err
	}
	sameDir := normalizePathForCompare(dir) == route.dir
	if answered.Embedded && !sameDir {
		return false, nil // an embedded database is in its own directory, a server has those of many
	}
	own, err := scope.database()
	if err != nil {
		return false, err
	}
	if !own.Embedded && own.Socket == "" {
		// bd before 1.4 takes a socket from metadata.json for the scope's own store, does
		// not say so, and does not take it for a store at the end of a route.
		binding, err := serverBinding(dir)
		if err != nil {
			return false, err
		}
		own.Socket = binding.DoltSocket
	}
	if !sameDir {
		if !own.Embedded && strings.EqualFold(own.Database, answered.Database) && own.mayBeServer(answered.bdEndpoint) {
			return false, fmt.Errorf("both use a database %q on %s", answered.Database, answered)
		}
		return false, nil
	}
	if own.bdEndpoint != answered.bdEndpoint {
		return false, fmt.Errorf("bd was sent to %s for it, and its own is at %s", answered, own)
	}
	return bdStoreMatchesScope(context.Background(), scope.watchRunner().run, r.asked.on(route.database).watchRunner().run,
		target.ScopeRoot, []string{"--db", route.dir}, true, scope.env)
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
