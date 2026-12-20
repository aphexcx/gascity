package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/beads/contract"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/doltauth"
	"github.com/gastownhall/gascity/internal/execenv"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/shellquote"
)

// This file cuts the gc->bd read-storm documented on ga-ak6rt1: the
// control-dispatcher's per-tick readiness scan (workflowServeControlReadyQueryForBeads,
// dispatch_runtime.go) builds a shell script that fork-execs up to ~9
// bd/jq processes per agent per tick. Wire that same readiness evaluation to
// answer from an in-process CachingStore snapshot first, falling back to
// exactly one batched `bd ready --json` call when the snapshot can't answer,
// instead of the shell script's N separate `bd` invocations. On a scope whose
// own ledger is read through the bd CLI, a listing that finds its snapshot
// expired takes that one batched call too, instead of priming a new snapshot
// (controlReadyExpiredSnapshotTakesBatchedReady).
//
// Why this hooks into nextWorkflowServeBeads (the default workflowServeList
// implementation) rather than drainWorkflowServeWork: workflowServeList is a
// package var every existing serve-loop test overrides wholesale to fake the
// ready queue, so changing drainWorkflowServeWork's call site to bypass it
// for control-dispatcher agents would silently stop exercising ~25 existing
// tests' fakes. nextWorkflowServeBeads is never called directly by any
// existing test (they all replace workflowServeList outright), so extending
// its body here is additive: the exact query-string shape from
// workflowServeControlReadyQueryForBeads is unchanged (still asserted upon by
// TestWorkflowServeControlReadyQuery* tests), and any non-control-ready query
// -- or any failure standing up the cache -- falls straight through to the
// original shell exec, unchanged.

// controlReadyQueryMarkerPrefix identifies a workQuery produced by
// workflowServeControlReadyQueryForBeads. That function always writes this
// exact literal prefix (BD_EXPORT_AUTO=false plus a non-empty
// GC_CONTROL_TARGET, dispatch_runtime.go:788); no other work_query shape
// produces it.
const controlReadyQueryMarkerPrefix = "BD_EXPORT_AUTO=false GC_CONTROL_TARGET="

// controlReadyExcludeType mirrors the shell script's --exclude-type=epic.
const controlReadyExcludeType = "epic"

// controlReadyFallbackLimit bounds the single batched bd ready call issued
// when the cache can't answer. It must be generous enough that per-candidate/
// per-route filtering in Go (each capped at workflowServeScanLimit) is never
// starved by an earlier truncation at the bd layer -- unlike the shell script
// this replaces (which ran each candidate/route's own independently-capped bd
// call), this single batched call's cap is shared across every candidate and
// route, so it must hold a whole city's ready set even during the write
// bursts that make the cache dirty in the first place. It costs one bd call
// regardless of value, so err on the generous side; controlReadyFallbackReady
// also logs if a response ever comes back exactly at this limit, so silent
// truncation is at least observable.
const controlReadyFallbackLimit = 5000

// controlReadyCacheTTL bounds how long a primed control-ready snapshot answers
// a drain's listing before the next listing reads the ledgers again: by
// priming a new snapshot, or on a scope read through the bd CLI by the batched
// ready (controlReadyExpiredSnapshotTakesBatchedReady).
//
// A snapshot is dropped sooner when it is known to be stale: when the drain has
// just processed a control bead (its own writes changed the ledger), and when a
// bead event from a ledger the dispatcher reads woke the --follow loop
// (invalidateControlReadyCache). The TTL bounds how late the loop sees a change
// that publishes no event, such as a raw bd write closing a step bead.
//
// It stays shorter than the --follow loop's backoff cap
// (workflowServeMaxIdleSleep): every sweep at the cap reads the ledgers again,
// so a change that publishes no event is dispatched by the next capped sweep.
const controlReadyCacheTTL = 3 * time.Second

// parsedControlReadyQuery holds the values workflowServeControlReadyQueryForBeads
// bakes into its generated shell command as env-var prefix assignments.
type parsedControlReadyQuery struct {
	target             string
	controlSessionName string
	legacyTarget       string
	bareTarget         string
	includeEphemeral   bool
}

// parseControlReadyQuery recognizes a workQuery built by
// workflowServeControlReadyQueryForBeads and recovers the values it encoded
// as shell-quoted env-var prefix assignments, using shellquote.Split (the
// same package the query was built with) rather than hand-rolled parsing.
func parseControlReadyQuery(workQuery string) (parsedControlReadyQuery, bool) {
	if !strings.HasPrefix(workQuery, controlReadyQueryMarkerPrefix) {
		return parsedControlReadyQuery{}, false
	}
	parsed := parsedControlReadyQuery{
		includeEphemeral: strings.Contains(workQuery, "--include-ephemeral"),
	}
	for _, tok := range shellquote.Split(workQuery) {
		if tok == "sh" {
			break
		}
		switch {
		case strings.HasPrefix(tok, "GC_CONTROL_TARGET="):
			parsed.target = strings.TrimPrefix(tok, "GC_CONTROL_TARGET=")
		case strings.HasPrefix(tok, "GC_CONTROL_SESSION_NAME="):
			parsed.controlSessionName = strings.TrimPrefix(tok, "GC_CONTROL_SESSION_NAME=")
		case strings.HasPrefix(tok, "GC_CONTROL_LEGACY_TARGET="):
			parsed.legacyTarget = strings.TrimPrefix(tok, "GC_CONTROL_LEGACY_TARGET=")
		case strings.HasPrefix(tok, "GC_CONTROL_BARE_TARGET="):
			parsed.bareTarget = strings.TrimPrefix(tok, "GC_CONTROL_BARE_TARGET=")
		}
	}
	return parsed, parsed.target != ""
}

// envListValue looks up key in a KEY=VALUE environment list such as the one
// mergeRuntimeEnv produces, preferring the last match (matching os/exec's own
// last-wins semantics for duplicate keys).
func envListValue(environ []string, key string) string {
	prefix := key + "="
	for i := len(environ) - 1; i >= 0; i-- {
		if v, ok := strings.CutPrefix(environ[i], prefix); ok {
			return v
		}
	}
	return ""
}

// candidateLegacyVariant mirrors the shell loop's per-candidate legacy
// expansion: `case "$id" in *control-dispatcher) legacy="${id%control-dispatcher}workflow-control";; esac`.
// This is a plain suffix rewrite of whatever raw session/alias/id string is
// being checked, distinct from workflowServeLegacyControlRoute (which only
// matches a qualified-name-shaped target).
func candidateLegacyVariant(id string) string {
	const suffix = "control-dispatcher"
	if !strings.HasSuffix(id, suffix) {
		return ""
	}
	return strings.TrimSuffix(id, suffix) + "workflow-control"
}

// controlReadyCandidates returns the deduped, precedence-ordered assignee
// candidates the shell script would have checked: GC_CONTROL_SESSION_NAME,
// GC_SESSION_NAME, GC_ALIAS, GC_CONTROL_TARGET, GC_SESSION_ID, each paired
// with its control-dispatcher -> workflow-control legacy variant.
func controlReadyCandidates(parsed parsedControlReadyQuery, envList []string) []string {
	sources := []string{
		parsed.controlSessionName,
		envListValue(envList, "GC_SESSION_NAME"),
		envListValue(envList, "GC_ALIAS"),
		parsed.target,
		envListValue(envList, "GC_SESSION_ID"),
	}

	seen := make(map[string]struct{}, len(sources)*2)
	var candidates []string
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" {
			return
		}
		if _, ok := seen[id]; ok {
			return
		}
		seen[id] = struct{}{}
		candidates = append(candidates, id)
	}
	for _, id := range sources {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		add(id)
		add(candidateLegacyVariant(id))
	}
	return candidates
}

// controlReadyRoutes returns the routes routed_ready would have checked, in
// order: the target itself, its legacy alias, its bare alias.
func controlReadyRoutes(parsed parsedControlReadyQuery) []string {
	var routes []string
	for _, route := range []string{parsed.target, parsed.legacyTarget, parsed.bareTarget} {
		route = strings.TrimSpace(route)
		if route != "" {
			routes = append(routes, route)
		}
	}
	return routes
}

// filterReadyByAssignee mirrors `bd ready --assignee=$cand --exclude-type=epic --limit=N`.
// ready is expected to already be in canonical ready order (CachedReady/
// SortBeadsReadyOrder), matching bd's own default (no --sort) ready order.
func filterReadyByAssignee(ready []beads.Bead, assignee string, limit int) []beads.Bead {
	var out []beads.Bead
	for _, b := range ready {
		if b.Assignee != assignee || b.Type == controlReadyExcludeType {
			continue
		}
		out = append(out, b)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out
}

// filterReadyByRoute mirrors `bd ready --metadata-field $metadataKey=$route --unassigned --exclude-type=epic --exclude-label "hold:mayor" --exclude-label "hold:external" --sort oldest --limit=N`.
// This is a route-scoped, unassigned tier (Tier 3 pool-demand/control-dispatcher
// routing), so held beads must be excluded (ga-5736js): filterReadyByAssignee
// (Tier 1/2, assignee-scoped) stays hold-transparent by design and must not
// gain this filter.
func filterReadyByRoute(ready []beads.Bead, metadataKey, route string) []beads.Bead {
	var matched []beads.Bead
	for _, b := range ready {
		if b.Assignee != "" || b.Type == controlReadyExcludeType {
			continue
		}
		if b.Metadata[metadataKey] != route {
			continue
		}
		held := false
		for _, label := range beadmeta.DispatchHoldLabels {
			if beadLabelsContain(b.Labels, label) {
				held = true
				break
			}
		}
		if held {
			continue
		}
		matched = append(matched, b)
	}
	beads.SortBeads(matched, beads.SortCreatedAsc)
	if len(matched) > workflowServeScanLimit {
		matched = matched[:workflowServeScanLimit]
	}
	return matched
}

// mergeControlReadyGroups flattens the per-candidate/per-route result groups
// in the order they were checked, dropping beads still mid-instantiation and
// deduping by ID on first occurrence -- mirroring the shell script's closing
// `jq -s 'reduce add[] as $item (...)'` filter exactly, including its
// specific quirk: an instantiating-tagged occurrence of an ID is skipped
// WITHOUT being marked seen, so a later non-instantiating occurrence of the
// same ID still gets admitted.
func mergeControlReadyGroups(groups ...[]beads.Bead) []beads.Bead {
	seen := make(map[string]struct{})
	var merged []beads.Bead
	for _, group := range groups {
		for _, b := range group {
			if _, ok := seen[b.ID]; ok {
				continue
			}
			if strings.TrimSpace(b.Metadata[beadmeta.InstantiatingMetadataKey]) != "" {
				continue
			}
			seen[b.ID] = struct{}{}
			merged = append(merged, b)
		}
	}
	return merged
}

// evaluateControlReady answers a control-dispatcher readiness scan against an
// already-fetched ready set (from CachedReady or the single batched
// fallback), applying the exact candidate precedence, legacy/bare route
// aliasing, and instantiating-metadata dedup that
// workflowServeControlReadyQueryForBeads encodes as shell.
func evaluateControlReady(ready []beads.Bead, parsed parsedControlReadyQuery, envList []string) []beads.Bead {
	var groups [][]beads.Bead
	for _, cand := range controlReadyCandidates(parsed, envList) {
		groups = append(groups, filterReadyByAssignee(ready, cand, workflowServeScanLimit))
	}
	for _, route := range controlReadyRoutes(parsed) {
		groups = append(groups, filterReadyByRoute(ready, beadmeta.RunTargetMetadataKey, route))
		groups = append(groups, filterReadyByRoute(ready, beadmeta.RoutedToMetadataKey, route))
	}
	return mergeControlReadyGroups(groups...)
}

func beadsToHookBeads(items []beads.Bead) []hookBead {
	out := make([]hookBead, 0, len(items))
	for _, b := range items {
		out = append(out, hookBead{ID: b.ID, Metadata: hookBeadMetadata(b.Metadata)})
	}
	return out
}

// controlReadyFallbackReady answers the batched ready scan the in-process cache
// could not: dirty, still priming, or a bd compatibility mode that requires
// --include-ephemeral (a tier CachedReady can't serve). It also answers a
// listing that finds the snapshot of a scope read through the bd CLI expired
// (controlReadyExpiredSnapshotTakesBatchedReady).
//
// It reads whichever ledger(s) the control dispatcher will actually dispatch
// against, which controlGraphBinding and controlGraphExtraLeg answer between
// them:
//
//   - A CITY scope whose graph class relocated reads the binding INSTEAD of its
//     own store. `bd` in dir speaks to the work store, and the control beads
//     there are the copies the migration retained, which no longer receive the
//     workflow's mutations. Enumerating those would hand the drain loop a queue
//     of ids the dispatch then no-ops on forever.
//   - A RIG scope on that same city reads its own store AND the binding. Its
//     queue is split across both — its own workflows minted control beads
//     locally, and city-scoped molecules minted theirs in the city-keyed binding
//     and routed them here by name — so a scope-only scan answers `[]` for a
//     queue that is not empty.
//
// Every leg fails LOUD, matching `gc ready`: a work query has nowhere to say
// "this answer is short", so a leg that errors must not degrade to a partial
// array that reads as "no work".
func controlReadyFallbackReady(dir, cityPath string, env map[string]string, includeEphemeral bool) ([]beads.Bead, error) {
	if binding, relocated := controlGraphBinding(cityPath, dir); relocated {
		return controlReadyBindingReady(dir, binding, includeEphemeral)
	}
	scoped, err := controlReadyScopeBdReady(dir, env, includeEphemeral)
	if err != nil {
		return nil, err
	}
	binding, federated := controlGraphExtraLeg(cityPath, dir)
	if !federated {
		return scoped, nil
	}
	graphRows, err := controlReadyBindingReady(dir, binding, includeEphemeral)
	if err != nil {
		return nil, err
	}
	return mergeControlReadyLegs(scoped, graphRows), nil
}

// mergeControlReadyLegs unions the legs in order, first leg winning on a
// duplicate id, then restores canonical ready order over the whole set.
//
// The global re-sort is a deliberate divergence from `gc ready`'s federation,
// which preserves per-leg order. evaluateControlReady's inputs are documented as
// canonical (see filterReadyByAssignee), and its assignee tiers cap at
// workflowServeScanLimit by truncating the head of that order — so leaving the
// graph leg's rows appended after the scope leg's would let leg membership, not
// readiness, decide which beads survive the cap.
func mergeControlReadyLegs(legs ...[]beads.Bead) []beads.Bead {
	var merged []beads.Bead
	seen := make(map[string]struct{})
	for _, leg := range legs {
		for _, b := range leg {
			if _, ok := seen[b.ID]; ok {
				continue
			}
			seen[b.ID] = struct{}{}
			merged = append(merged, b)
		}
	}
	beads.SortBeadsReadyOrder(merged)
	return merged
}

// controlReadyScopeBdReady is the scope leg: the batched ready scan, one
// `bd ready` in the scope directory with the work query's environment.
//
// It runs bd through the bd store's own runner, as a prime's reads run
// (beads.ExecCommandRunnerWithExactEnvContext): no shell, bd's own executable
// guarded (cacheexec.GuardCachedExecCommand), the process tree killed on
// cancel, in exactly the work query's environment (hookClaimEnvMap) with
// product metrics off, bounded by the work query's timeout. Run instead as a
// configured shell work query with no city, it logged "cache validation
// without a city" each time, and an idle dispatcher takes it at every capped
// sweep once its snapshot has expired. Its error names the work query as the
// shell runner's did, so a timeout or a killed bd stays a transient failure
// to the serve loop (dispatch.IsTransientControllerError).
func controlReadyScopeBdReady(dir string, env map[string]string, includeEphemeral bool) ([]beads.Bead, error) {
	args := []string{"--readonly", "--sandbox", "ready", "--json", "--exclude-type=" + controlReadyExcludeType, fmt.Sprintf("--limit=%d", controlReadyFallbackLimit)}
	if includeEphemeral {
		args = append(args, "--include-ephemeral")
	}
	ctx, cancel := context.WithTimeout(context.Background(), hookWorkQueryTimeout)
	defer cancel()
	envList := execenv.WithUsageMetricsDisabled(mergeRuntimeEnv(os.Environ(), env))
	out, err := beads.ExecCommandRunnerWithExactEnvContext(ctx, hookClaimEnvMap(envList, dir, ""))(dir, "bd", args...)
	if err != nil {
		return nil, fmt.Errorf("running work query %q: %w", "bd "+strings.Join(args, " "), err)
	}
	output := string(out)
	trimmed := strings.TrimSpace(output)
	if !workQueryHasReadyWork(trimmed) {
		return nil, nil
	}
	var result []beads.Bead
	if err := json.Unmarshal([]byte(trimmed), &result); err != nil {
		return nil, fmt.Errorf("control-ready fallback: unexpected bd ready output: %s", trimmed)
	}
	if len(result) == controlReadyFallbackLimit {
		log.Printf("control-ready fallback: bd ready for %s returned exactly the %d-item limit -- city-wide ready set may be truncated, some candidates/routes could see fewer beads than are actually ready", dir, controlReadyFallbackLimit)
	}
	beads.SortBeadsReadyOrder(result)
	return result, nil
}

// controlReadyBindingReady is the relocated-graph arm of the fallback: the same
// batched ready scan, taken in-process against the binding instead of by
// shelling `bd` in a directory that no longer holds the class.
//
// It reproduces the shell arm's three filters rather than approximating them:
// --include-ephemeral is the TierBoth/TierIssues split BdStore.Ready itself
// applies, --exclude-type is applied in Go because ReadyQuery carries no type
// selector, and the limit is taken after that exclusion so the batched cap means
// the same thing on both arms.
func controlReadyBindingReady(dir string, binding beads.Store, includeEphemeral bool) ([]beads.Bead, error) {
	tier := beads.TierIssues
	if includeEphemeral {
		tier = beads.TierBoth
	}
	ready, err := binding.Ready(beads.ReadyQuery{TierMode: tier})
	if err != nil {
		return nil, fmt.Errorf("control-ready fallback: reading the graph binding for %s: %w", dir, err)
	}
	result := make([]beads.Bead, 0, len(ready))
	for _, bead := range ready {
		if bead.Type == controlReadyExcludeType {
			continue
		}
		result = append(result, bead)
		if len(result) == controlReadyFallbackLimit {
			log.Printf("control-ready fallback: the graph binding for %s returned at least the %d-item limit -- city-wide ready set may be truncated, some candidates/routes could see fewer beads than are actually ready", dir, controlReadyFallbackLimit)
			break
		}
	}
	beads.SortBeadsReadyOrder(result)
	return result, nil
}

var controlReadyCacheRegistry = struct {
	mu    sync.Mutex
	byDir map[string]*controlReadyCacheEntry
	// drops counts, per dir, the snapshots invalidateControlReadyCache has
	// dropped. A prime stores its snapshot only if the count has not moved
	// since the prime began.
	drops map[string]uint64
}{byDir: make(map[string]*controlReadyCacheEntry), drops: make(map[string]uint64)}

// invalidateControlReadyCache drops the primed snapshot for dir, so the next
// listing for dir reads its ledgers again instead of answering from a snapshot
// taken before a change the caller knows about. A prime of dir already under
// way read the ledgers before that change too, so it does not store its
// snapshot either.
func invalidateControlReadyCache(dir string) {
	controlReadyCacheRegistry.mu.Lock()
	delete(controlReadyCacheRegistry.byDir, dir)
	controlReadyCacheRegistry.drops[dir]++
	controlReadyCacheRegistry.mu.Unlock()
}

// controlReadyCacheEntry holds a primed snapshot per leg for one scope dir.
// Its backing stores are closed when controlReadyCachesFor returns, once every
// leg has primed, so an entry is a set of CLOSED-backing snapshots: it
// may only be read through CachingStore.CachedReady, which answers entirely from
// the in-memory snapshot. Any read that would need to touch the backing must
// decline to controlReadyFallbackReady instead of consulting a closed handle.
type controlReadyCacheEntry struct {
	caches   []*beads.CachingStore
	primedAt time.Time

	envMu   sync.Mutex
	inputs  workflowServeConfigEntry
	env     map[string]string
	retryAt time.Time
}

func readyEnvFiles(cityPath, root string) []string {
	files := []string{managedDoltStatePath(cityPath), providerManagedDoltStatePath(cityPath), providerScopeOwnershipPath(cityPath)}
	credentials := strings.TrimSpace(os.Getenv("BEADS_CREDENTIALS_FILE"))
	if credentials == "" {
		credentials = doltauth.DefaultCredentialsPath()
	}
	if credentials != "" {
		files = append(files, credentials)
	}
	scopes := []string{cityPath}
	if !samePath(cityPath, root) {
		scopes = append(scopes, root)
	}
	for _, scope := range scopes {
		for _, name := range []string{"config.yaml", "metadata.json", "proxied_server_client_info.json", ".env", "dolt-server.pid", "dolt-server.port"} {
			files = append(files, filepath.Join(scope, ".beads", name))
		}
	}
	return files
}

func resolveReadyEnv(cityPath, root string, cfg *config.City) (map[string]string, error) {
	opts := bdEnvOptions{cityConfig: cfg, recovery: bdRecoveryForReady}
	if samePath(root, cityPath) {
		return opts.cityEnv(context.Background(), cityPath)
	}
	// rigEnv builds the city projection first, which can probe a managed
	// server. Reject an interrupted direct rig edit before doing that work.
	if _, err := contract.ResolveScopeConfigState(fsys.OSFS{}, cityPath, root, ""); err != nil {
		fallback, fallbackErr := contract.AllowsInvalidInheritedCityFallback(fsys.OSFS{}, cityPath, root)
		if (fallbackErr != nil || !fallback) && !scopeUsesProxiedDoltMode(cityPath, root) &&
			!scopeBackendIsDoltlite(cityPath, root) && !scopeBackendIsDoltlite(cityPath, cityPath) {
			return nil, err
		}
	}
	return opts.rigEnv(context.Background(), cityPath, cfg, root)
}

// A recoverable managed outage clears both host and port. A legacy external
// host can use the default port, and socket, proxy and storage bindings
// legitimately replace a TCP port.
func readyEnvMissingPort(cityPath, root string, env map[string]string, direct bool) (bool, error) {
	if env["GC_DOLT_HOST"] != "" || env["GC_DOLT_PORT"] != "" ||
		env["BEADS_DOLT_SERVER_SOCKET"] != "" || env["BEADS_DOLT_PROXIED_SERVER"] != "" ||
		env["GC_BEADS_BACKEND"] == "doltlite" {
		return false, nil
	}
	bound, err := scopeStoreIsExternallyBound(cityPath, root)
	if err != nil || bound || !direct {
		return !bound, err
	}
	// A minimal bd config leaves endpoint selection to bd. Validate its
	// published server on refresh, but keep the projection portless so bd
	// retains that authority. A failed dial still needs the usual retry.
	scope, err := contract.ResolveScopeConfigState(fsys.OSFS{}, cityPath, root, "")
	if err != nil || scope.Kind != contract.ScopeConfigLegacyMinimal {
		return true, err
	}
	_, live := contract.ReadProviderOwnedServerPort(fsys.OSFS{}, root)
	return !live, nil
}

// A bd-owned server publishes both files in its own scope. A port alone
// can be a managed compatibility mirror. Only the resolver validates it.
func readyEnvPublishedEndpoints(cityPath, root string, before map[string]*configFileStamp) (managed, direct bool) {
	present := func(path string) bool {
		stamp := before[path]
		return stamp != nil && stamp.info != nil
	}
	managed = present(managedDoltStatePath(cityPath)) || present(providerManagedDoltStatePath(cityPath))
	direct = present(filepath.Join(root, ".beads", "dolt-server.pid")) &&
		present(filepath.Join(root, ".beads", "dolt-server.port"))
	return managed, direct
}

// readyEnv keeps the scope's last good projection for the lifetime of this
// snapshot. The serve config memo covers city.toml and site bindings. A
// managed restart or an endpoint edit can also move Dolt without changing
// that config, so watch the runtime and scope files with the same stamp rules.
// Never hold the registry lock while resolving a scope.
func (e *controlReadyCacheEntry) readyEnv(cityPath, dir string, cfg *config.City) map[string]string {
	e.envMu.Lock()
	defer e.envMu.Unlock()
	if e.inputs.cfg != cfg {
		root := resolveStoreScopeRoot(cityPath, dir)
		e.inputs.cfg, e.inputs.files = cfg, readyEnvFiles(cityPath, root)
		e.inputs.stamps, e.inputs.trusted = nil, false
		e.retryAt = time.Time{}
	}
	start := workflowServeConfigNow()
	// A settled failure can suppress another attempt on identical files.
	// Only the stamp comparison gets to trust it, never the projection.
	check := e.inputs
	if !check.trusted && check.stamps != nil {
		check.trusted = e.retryAt.IsZero() || start.Before(e.retryAt)
	}
	keep, before := check.restat(cityPath)
	if keep {
		return e.env
	}
	if check.trusted {
		// A different stamp gets a fresh retry even during backoff.
		e.retryAt = time.Time{}
	}
	root := resolveStoreScopeRoot(cityPath, dir)
	current, err := resolveReadyEnv(cityPath, root, cfg)
	managed, direct := readyEnvPublishedEndpoints(cityPath, root, before)
	var missingPort bool
	if err == nil {
		missingPort, err = readyEnvMissingPort(cityPath, root, current, direct)
	}
	stamps, statErr := settleServeConfigLoad(e.inputs.files, 0, before, start)
	e.inputs.stamps, e.inputs.trusted = stamps, false
	if statErr == nil {
		e.inputs.lastStatErr = ""
	} else if msg := statErr.Error(); msg != e.inputs.lastStatErr {
		e.inputs.lastStatErr = msg
		workflowTracef("serve scope-env-stat-error dir=%s err=%v", dir, statErr)
	}
	if err != nil {
		e.retryAt = time.Time{}
		if msg := err.Error(); msg != e.inputs.lastErr {
			e.inputs.lastErr = msg
			workflowTracef("serve scope-env-error dir=%s err=%v", dir, err)
		}
		return e.env
	}
	e.inputs.lastErr = ""
	// A published endpoint can recover without a write. Try the next
	// sweep, then space out probes during a prolonged outage. Otherwise
	// wait for a watched input to change.
	if missingPort {
		switch {
		case !managed && !direct:
			e.retryAt = time.Time{}
		case e.retryAt.IsZero():
			e.retryAt = start
		default:
			e.retryAt = start.Add(30 * time.Second)
		}
		return e.env
	}
	e.env, e.inputs.trusted, e.retryAt = current, stamps != nil, time.Time{}
	return e.env
}

// controlReadyCachesFor returns a short-lived, best-effort in-process ready
// snapshot per leg for dir, reusing a set primed within controlReadyCacheTTL
// instead of re-priming on every drain-loop tick. Returns nil whenever the
// caches cannot be built or trusted; callers must treat nil as "fall back to a
// live bd query", not as an error -- an unopenable store here is possible in
// scopes this readiness scan does not normally run against (e.g. test fixtures
// with no rig configured) and the sibling control-bead-processing path
// (runControlDispatcherInStore) would already be failing loudly if it were a
// real production gap. The second result supplies current connection
// settings for a live query against an expired bd snapshot, when available.
//
// The snapshots are taken over the SAME ledgers
// runControlDispatcherWithStoreAndConfig dispatches against —
// controlReadyCacheSources applies the routing rule controlBeadLedger resolves
// against — so the queue and the mutation are the same set. They must not
// diverge. A queue drawn from the work store while the dispatch closes the
// binding's copy re-offers the same id every tick -- ProcessControl no-ops on
// the already-closed copy, and drainWorkflowServeWork counts a no-op as progress
// -- so the drain loop never returns; and the beads the dispatch CREATES (fanout
// fragments, retry attempts, drain units) would land in a ledger the scan never
// reads, stalling the workflow at its first hop.
//
// A leg that fails to prime discards the whole set. A partial set would be a
// short queue that reads as a complete one, which is the same silent-underread
// shape as scanning the wrong ledger entirely.
//
// Known limitation (low-impact, not fixed here): concurrent callers racing a
// stale/missing entry for the same dir each independently open+prime their
// own stores rather than coalescing behind one in-flight prime -- last writer
// into controlReadyCacheRegistry wins. Same class of gap already accepted
// for CachingStore.List/Ready cache-miss reads; worth revisiting with a
// singleflight if overlapping invocations against the same city/dir become
// common (e.g. a restart handoff window), but the control-dispatcher serve
// loop's typical call pattern is sequential-per-tick per dir. A drop is not
// part of that gap: a prime that invalidateControlReadyCache overtakes answers
// its own call but does not store its snapshot (drops). Note the entries
// are keyed by scope dir, so on a split city every rig dispatcher primes the
// shared city binding independently (ga-n6gnr). That race stays safe under the
// per-prime close below: each caller closes only the scoped backing IT opened,
// and the registry loser's CachingStores are pure in-memory snapshots
// (CachedReady never touches a backing), so an overwritten entry is never a
// use-after-close.
func controlReadyCachesFor(dir, cityPath string, cfg *config.City) (caches []*beads.CachingStore, expiredEnv map[string]string) {
	controlReadyCacheRegistry.mu.Lock()
	entry, ok := controlReadyCacheRegistry.byDir[dir]
	fresh := ok && time.Since(entry.primedAt) < controlReadyCacheTTL
	dropsAtStart := controlReadyCacheRegistry.drops[dir]
	controlReadyCacheRegistry.mu.Unlock()
	if fresh {
		return entry.caches, nil
	}
	if ok && controlReadyExpiredSnapshotTakesBatchedReady(dir, cityPath) {
		// The expired entry stays: every later listing finds it expired too
		// and takes the batched ready, until a drop deletes it and the
		// listing after the drop primes a new one.
		if cfg == nil {
			return nil, nil
		}
		return nil, entry.readyEnv(cityPath, dir, cfg)
	}

	sources, owned, err := controlReadyCacheSourcesFn(dir, cityPath, cfg)
	if err != nil {
		return nil, nil
	}
	// Release the scoped backing handles the instant the snapshot is fully in
	// memory. NewCachingStore is passive here (nil onChange, StartReconciler is
	// never called) and CachedReady serves entirely from the primed in-memory
	// snapshot without touching the backing, so the backing only has to be open
	// for the PrimeActive scan itself. Closing it per prime keeps each prime's
	// read mark on the shared graph binding's WAL short-lived instead of held by
	// a leaked handle until *sql.DB GC-finalize -- the leak that let the WAL grow
	// unbounded because a passive checkpoint can never truncate past a live read
	// mark. This defer fires on BOTH the prime-failure early return and the
	// success path, so a prime that fails partway still closes whatever it
	// opened. Only owned legs are closed; the graph binding is process-shared
	// (see controlReadyCacheSources).
	defer func() {
		for _, s := range owned {
			if err := closeBeadStoreHandle(s); err != nil {
				log.Printf("control-ready cache: closing primed scope store for %s: %v", dir, err)
			}
		}
	}()
	caches = make([]*beads.CachingStore, 0, len(sources))
	for _, source := range sources {
		cs := beads.NewCachingStore(source, nil)
		if err := cs.PrimeActive(); err != nil {
			log.Printf("control-ready cache: pre-prime failed for %s: %v (falling back to a live bd query)", dir, err)
			return nil, nil
		}
		caches = append(caches, cs)
	}

	// Warm the projection here so even the first unchanged expired sweep
	// needs only the batched ready.
	entry = &controlReadyCacheEntry{caches: caches, primedAt: time.Now()}
	if cfg != nil && controlReadyExpiredSnapshotTakesBatchedReady(dir, cityPath) {
		entry.readyEnv(cityPath, dir, cfg)
	}

	// A drop since this prime began means the ledgers changed after it read
	// them. The snapshot still answers this call, which began before that
	// change, but it is not kept for the next one.
	controlReadyCacheRegistry.mu.Lock()
	if controlReadyCacheRegistry.drops[dir] == dropsAtStart {
		controlReadyCacheRegistry.byDir[dir] = entry
	}
	controlReadyCacheRegistry.mu.Unlock()
	return caches, nil
}

// controlReadyExpiredSnapshotTakesBatchedReady reports whether a listing that
// finds dir's snapshot expired answers with the batched ready
// (controlReadyFallbackReady) instead of priming a new snapshot.
//
// It does when dir's own ledger is read through the bd CLI. There every read is
// a bd process. A prime takes one per status and tier it lists (four), plus the
// ready projection's when the scope holds work (six to seven on a live
// dispatcher). The batched ready reads the same ready set, live, in one. The
// snapshot's life is shorter than the follow loop's capped sleep
// (controlReadyCacheTTL), so an idle dispatcher finds it expired at every
// capped sweep, and each of those sweeps paid a whole prime for one listing.
// A drop (invalidateControlReadyCache) still deletes the snapshot, and the
// listing after a drop primes a new one, as before.
//
// A file or exec scope, and a city scope whose graph class relocated to the
// binding, prime again as before. The batched bd ready cannot read a file or
// exec ledger, and a relocated scope reads the binding in-process either way.
func controlReadyExpiredSnapshotTakesBatchedReady(dir, cityPath string) bool {
	if controlGraphRelocated(cityPath, dir) {
		return false
	}
	return controlStoreIsBdCLI(rawBeadsProviderForScope(resolveStoreScopeRoot(cityPath, dir), cityPath))
}

// controlReadyCacheSources returns the ordered ledgers to snapshot, applying the
// same routing rule as controlReadyFallbackReady so the cached answer and the
// fallback answer cannot disagree about which stores hold this scope's queue.
//
// owned is the subset of sources this call constructed and is therefore
// responsible for closing once the snapshot has been primed into memory. It is
// deliberately NOT every source. The graph-class binding legs
// (controlGraphBinding / controlGraphExtraLeg) resolve through the per-city
// cliStorageRoutes memo, so the binding store is process-shared and closed only
// by closeCLIStorageRoutes at process exit; CloseStore is a one-way latch, so
// closing a binding leg here would poison every later graph-class read and write
// in the process with ErrStoreClosed. Only the scoped leg
// (openControlStoreAtForCity) is freshly constructed per call, so only it is
// returned as owned.
//
// An error return must not hand back opened stores. controlReadyCachesFor
// registers its closing defer only after this call succeeds, so a store opened
// before an error return would have nothing to close it. Today the sole error
// return IS the failed open, so nothing is open on that path; an arm added
// later that can fail after a successful open must close what it opened before
// returning. The same obligation binds any controlReadyCacheSourcesFn seam.
func controlReadyCacheSources(dir, cityPath string, cfg *config.City) (sources, owned []beads.Store, err error) {
	// A relocated CITY scope does not open its scope store at all — that would
	// be a bd process this scan never reads. The binding is process-shared, so
	// nothing here owns it.
	if binding, relocated := controlGraphBinding(cityPath, dir); relocated {
		return []beads.Store{binding}, nil, nil
	}
	scoped, err := openControlStoreAtForCity(dir, cityPath, cfg)
	if err != nil {
		return nil, nil, err
	}
	if binding, federated := controlGraphExtraLeg(cityPath, dir); federated {
		return []beads.Store{scoped, binding}, []beads.Store{scoped}, nil
	}
	return []beads.Store{scoped}, []beads.Store{scoped}, nil
}

// controlReadyCacheSourcesFn is the test seam for controlReadyCacheSources,
// following the package's own var-seam idiom (cf. controlDispatcherServe,
// dispatch_runtime.go). Production always uses controlReadyCacheSources.
var controlReadyCacheSourcesFn = controlReadyCacheSources

// cachedControlReadyUnion merges the cached ready sets, requiring EVERY leg to
// answer from cache. A leg that is dirty or still priming sends the whole scan
// to the fallback rather than to a short answer assembled from the legs that
// happened to be warm.
func cachedControlReadyUnion(caches []*beads.CachingStore) ([]beads.Bead, bool) {
	if len(caches) == 0 {
		return nil, false
	}
	if len(caches) == 1 {
		return caches[0].CachedReady()
	}
	legs := make([][]beads.Bead, 0, len(caches))
	for _, cache := range caches {
		ready, ok := cache.CachedReady()
		if !ok {
			return nil, false
		}
		legs = append(legs, ready)
	}
	return mergeControlReadyLegs(legs...), true
}

// tryControlReadyFromCacheOrFallback answers a control-dispatcher readiness
// scan in-process instead of running workflowServeControlReadyQueryForBeads's
// shell script. handled reports whether workQuery was even recognized as a
// control-ready query; when handled is false the caller must run workQuery
// as a shell command exactly as before. This changes the DATA SOURCE for
// control-dispatcher readiness, not the decision logic (ga-ak6rt1): candidate
// precedence, legacy/bare route aliasing, and the instantiating-metadata
// dedup filter are reproduced exactly by evaluateControlReady.
//
// cityPath is the city the caller loaded; the scan reads that city's config
// and storage routes for dir. A caller with no city passes "", and the city is
// inferred from dir (cityForStoreDir), which for a rig rooted outside the city
// finds no city unless GC_CITY names it.
func tryControlReadyFromCacheOrFallback(cityPath, workQuery, dir string, env map[string]string) (queue []hookBead, handled bool, err error) {
	parsed, ok := parseControlReadyQuery(workQuery)
	if !ok {
		return nil, false, nil
	}

	if cityPath == "" {
		cityPath = cityForStoreDir(dir)
	}
	envList := mergeRuntimeEnv(os.Environ(), env)

	if !parsed.includeEphemeral {
		cfg := workflowServeCityConfig(cityPath)
		caches, current := controlReadyCachesFor(dir, cityPath, cfg)
		if len(caches) > 0 {
			if ready, ok := cachedControlReadyUnion(caches); ok {
				return beadsToHookBeads(evaluateControlReady(ready, parsed, envList)), true, nil
			}
		}
		if current != nil {
			env = maps.Clone(env)
			clearProjectedDoltEnv(env)
			env = mergeEnv(env, current)
		}
	}

	ready, err := controlReadyFallbackReady(dir, cityPath, env, parsed.includeEphemeral)
	if err != nil {
		return nil, true, err
	}
	return beadsToHookBeads(evaluateControlReady(ready, parsed, envList)), true, nil
}
