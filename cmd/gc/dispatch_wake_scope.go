package main

import (
	"sort"
	"strings"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
)

// workflowWakeScope tells the --follow loop which bead events can change the
// queue its ready read sees. A control dispatcher reads its own scope's ledger
// and, when the city relocated its graph class, the graph binding. A bead
// event whose id belongs to any other ledger (another rig, the city store's
// mail and sessions, another class store) cannot change that queue, so it does
// not wake the loop. Anything such a bead can unblock in this scope (a
// cross-rig dependency) is found by the loop's periodic sweep, which runs
// whether or not an event woke it.
//
// The zero value scopes nothing: every bead event wakes the loop.
type workflowWakeScope struct {
	// owners maps each lower-cased id prefix the city can place to whether its
	// ledger is one this dispatcher reads.
	owners map[string]bool
}

// workflowWakeRig keeps rigForDir's redirect handling, but a parent listed
// first must not claim a nested rig's store. Prefer the deepest matching root.
func workflowWakeRig(cfg *config.City, cityPath, scopeRoot string) (config.Rig, bool) {
	rig, ok := rigForDir(cfg, cityPath, scopeRoot)
	if !ok {
		return rig, false
	}
	root := resolveStoreScopeRoot(cityPath, rig.Path)
	if root == scopeRoot {
		return rig, true
	}
	for _, candidate := range cfg.Rigs {
		if strings.TrimSpace(candidate.Path) == "" {
			continue
		}
		path := resolveStoreScopeRoot(cityPath, candidate.Path)
		if len(path) > len(root) && pathWithinScope(scopeRoot, path) {
			rig, root = candidate, path
		}
	}
	return rig, true
}

// newWorkflowWakeScope builds the wake scope of a dispatcher whose work query
// is workQuery and whose ledger is the store at storePath.
//
// It scopes only the built-in control-ready query, the one query whose ledgers
// are known: a custom work_query may read any store, so it keeps waking on
// every bead event. It also scopes nothing when it cannot name the
// dispatcher's own prefix. An id whose prefix the city cannot place at all
// still wakes the loop, so only an event that provably belongs to a ledger the
// dispatcher does not read is dropped.
func newWorkflowWakeScope(cityPath, storePath, workQuery string, cfg *config.City) workflowWakeScope {
	if cfg == nil {
		return workflowWakeScope{}
	}
	if _, ok := parseControlReadyQuery(workQuery); !ok {
		return workflowWakeScope{}
	}
	scopeRoot := resolveStoreScopeRoot(cityPath, storePath)
	var own []string
	// A rig rooted at or above the city directory takes precedence over the
	// city branch when choosing the configured prefix.
	if rig, ok := workflowWakeRig(cfg, cityPath, scopeRoot); ok {
		scopeRoot = resolveStoreScopeRoot(cityPath, rig.Path)
		own = append(own, rig.EffectivePrefix())
	} else if samePath(scopeRoot, cityPath) {
		own = append(own, config.EffectiveHQPrefix(cfg))
	}
	own = append(own, issuePrefixForScope(scopeRoot, cityPath, cfg))

	owners := make(map[string]bool)
	mark := func(prefix string, isOwn bool) {
		prefix = strings.ToLower(strings.TrimSpace(prefix))
		if prefix == "" {
			return
		}
		owners[prefix] = owners[prefix] || isOwn
	}
	for _, prefix := range own {
		mark(prefix, true)
	}
	if len(owners) == 0 {
		return workflowWakeScope{}
	}
	mark(config.EffectiveHQPrefix(cfg), false)
	for i := range cfg.Rigs {
		mark(cfg.Rigs[i].EffectivePrefix(), false)
	}
	for _, prefix := range beadmeta.AllReservedClassPrefixes() { // residency:allow classifies event ids for a wake filter; opens, reads and chooses no store
		mark(prefix, false)
	}
	// The graph binding mints under its reserved prefix. Where the class was
	// never relocated no such id exists, so waking on it costs nothing.
	for _, prefix := range beadmeta.ReservedClassPrefixesFor(beadmeta.ClassNameGraph) { // residency:allow classifies event ids for a wake filter; opens, reads and chooses no store
		mark(prefix, true)
	}
	return workflowWakeScope{owners: owners}
}

// workflowServeWakeScope builds the follow loop's wake scope from the city's
// config, the same config the drains read (workflowServeCityConfig), so the
// loop's first drain reuses this load. A config that cannot be read scopes
// nothing, so the loop wakes on every bead event exactly as an unscoped loop
// does; the trace says which of the two the loop is running, and the load error
// itself is traced by workflowServeCityConfig.
func workflowServeWakeScope(cityPath, storePath, workQuery string) workflowWakeScope {
	cfg := workflowServeCityConfig(cityPath)
	if cfg == nil {
		workflowTracef("serve wake-scope unscoped (no config loaded)")
		return workflowWakeScope{}
	}
	scope := newWorkflowWakeScope(cityPath, storePath, workQuery, cfg)
	workflowTracef("serve wake-scope %s", scope)
	return scope
}

// excludes reports whether evt is a bead event whose id belongs to a ledger
// this scope does not read. The longest matching prefix decides, so a rig
// whose prefix extends another's ("fe-ops" and "fe") is told apart.
func (s workflowWakeScope) excludes(evt events.Event) bool {
	if len(s.owners) == 0 || !workflowEventRelevant(evt) {
		return false
	}
	id := strings.ToLower(strings.TrimSpace(evt.Subject))
	match, own := "", true
	for prefix, isOwn := range s.owners {
		if len(prefix) > len(match) && strings.HasPrefix(id, prefix+"-") {
			match, own = prefix, isOwn
		}
	}
	return match != "" && !own
}

// String names the prefixes the scope wakes for, for the trace.
func (s workflowWakeScope) String() string {
	if len(s.owners) == 0 {
		return "unscoped"
	}
	var own []string
	for prefix, isOwn := range s.owners {
		if isOwn {
			own = append(own, prefix)
		}
	}
	sort.Strings(own)
	return "own=" + strings.Join(own, ",")
}
