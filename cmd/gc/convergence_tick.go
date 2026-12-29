package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/user"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/convergence"
)

// convergenceRequest is a command sent from the controller socket to the
// event loop for serialized processing.
type convergenceRequest struct {
	Command string            `json:"command"` // create, approve, iterate, stop, retry
	BeadID  string            `json:"bead_id"`
	User    string            `json:"user,omitempty"` // resolved client-side for audit attribution
	Params  map[string]string `json:"params"`         // command-specific parameters
	replyCh chan convergenceReply
}

// convergenceReply is the response from the event loop to a socket command.
type convergenceReply struct {
	Result json.RawMessage `json:"result,omitempty"`
	Error  string          `json:"error,omitempty"`
}

// convergenceScope binds a convergence handler to one bead store — the
// city/HQ store or a single rig's store. The controller maintains one
// scope per store so a convergence loop is created, ticked, and reconciled
// in whichever store the operator's --rig context selected. The empty rig
// name ("") denotes the city/HQ scope.
type convergenceScope struct {
	rig       string // "" for the city/HQ store
	storePath string // city root for HQ, rig root for rig scopes
	store     beads.Store
	adapter   *convergenceStoreAdapter
	handler   *convergence.Handler
	// needsStartupReconcile keeps a scope eligible for retry when startup
	// reconciliation failed but the controller kept running with an empty
	// active index.
	needsStartupReconcile bool
}

// reconcileAgain marks the scope for another reconcile after one that did not
// get to fill the active index. The index is left empty and not ready, so the
// city's start does not wait for it and no limit is counted from it.
func (s *convergenceScope) reconcileAgain() {
	s.needsStartupReconcile = true
	s.adapter.activeIndex = map[string]string{}
	s.adapter.indexReady.Store(false)
}

// logSuffix returns a human-readable scope qualifier for log lines: empty
// for the city/HQ scope, " (rig <name>)" for a rig scope. Keeping the
// city-scope suffix empty leaves city-scope log lines byte-identical to
// the pre-rig-scoping output.
func (s *convergenceScope) logSuffix() string {
	if s.rig == "" {
		return ""
	}
	return " (rig " + s.rig + ")"
}

func (s *convergenceScope) triggerName(prefix string) string {
	if s.rig == "" {
		return prefix
	}
	return prefix + "-rig-" + s.rig
}

// buildConvergenceScopes derives one convergence scope per available bead
// store from the current config: the city/HQ store plus every bound rig
// store. Returns nil when no city store is available yet, in which case
// callers leave the existing scopes untouched.
//
// The CITY scope takes the GRAPH-class store. A convergence root is graph class
// — coordclass.Classify has an explicit typeConvergence arm — and so are the
// wisps it pours. Minting them in the work store made the engine self-consistent
// but left `gc storage migrate` to copy every root into the graph binding while
// the engine kept reading and writing the retained work-store copies: two
// divergent convergence ledgers, and every root minted after cutover a strand
// the per-boot containment re-check names. That re-check is what made
// maintainer-city boot-fatal at ~42 strands/hour (#5127's bug class).
//
// RIG scopes keep their rig WORK store. This is the same city-only rule
// controlScopeTakesGraphClass (cmd_convoy_dispatch.go) already applies to
// control beads, which are ClassGraph too, and it is forced: class routing is
// city-keyed, so there is ONE graph binding per city. Routing rig scopes to it
// would merge every rig's convergence loops into a single ledger keyed by
// nothing, and the scopes would stop being scopes.
func (cr *CityRuntime) buildConvergenceScopes() map[string]*convergenceScope {
	cityStore := cr.cityBeadStore()
	if cityStore == nil {
		return nil
	}
	_, graphRelocated := graphClassBinding(cr.storageRoutes)
	scopes := map[string]*convergenceScope{
		"": cr.newConvergenceScope("", cr.graphBeadStore().Store, cr.cityPath, cr.cfg.FormulaLayers.City, graphRelocated),
	}
	rigStorePaths := cr.convergenceRigStorePaths()
	for rigName, store := range cr.rigBeadStores() {
		if store == nil {
			continue
		}
		// relocated=false: a rig scope's store IS that rig's work ledger, so a
		// work-class pour belongs there and must not be refused.
		scopes[rigName] = cr.newConvergenceScope(
			rigName, store, rigStorePaths[rigName], cr.cfg.FormulaLayers.SearchPaths(rigName), false)
	}
	return scopes
}

// initConvergenceHandler builds one convergence scope per available bead
// store: the city/HQ store plus every bound rig store. Called once during
// CityRuntime.run() initialization; convergenceStartupReconcile then
// reconciles and populates each scope's active index.
func (cr *CityRuntime) initConvergenceHandler() {
	scopes := cr.buildConvergenceScopes()
	if scopes == nil {
		return
	}
	cr.convScopesMu.Lock()
	cr.convScopes = scopes
	cr.convScopesMu.Unlock()
}

// rebuildConvergenceHandler re-derives all convergence scopes from the
// current config after a reload, replacing the in-memory scope map
// wholesale. Rigs added, removed, or rebound by the reload are honored
// live instead of divergence being detected and punted to a controller
// restart (the #2403 bug class). Each rebuilt scope is marked
// needsStartupReconcile so the existing tick machinery
// (convergenceTickScope) reconciles interrupted beads and repopulates its
// active index on the next tick.
func (cr *CityRuntime) rebuildConvergenceHandler() {
	scopes := cr.buildConvergenceScopes()
	if scopes == nil {
		return
	}
	for _, scope := range scopes {
		scope.needsStartupReconcile = true
	}
	cr.convScopesMu.Lock()
	cr.convScopes = scopes
	cr.convScopesMu.Unlock()
}

// newConvergenceScope wires a store adapter and convergence handler for a
// single bead store. Each rig scope resolves formulas through that rig's
// formula search paths so rig-local formulas are honored.
//
// storePath stays the scope's ROOT DIRECTORY (the city path, or the rig path)
// even when store is a relocated class store: it is what the handler hands to
// gate commands as their working directory, not a database locator. relocated
// says whether store is a class binding the scope directory's own `bd` cannot
// reach; the adapter needs it to refuse pouring work-class molecules into the
// infrastructure binding.
func (cr *CityRuntime) newConvergenceScope(rig string, store beads.Store, storePath string, formulaSearchPaths []string, relocated bool) *convergenceScope {
	adapter := newConvergenceStoreAdapter(store, formulaSearchPaths, relocated)
	return &convergenceScope{
		rig:       rig,
		storePath: storePath,
		store:     store,
		adapter:   adapter,
		handler: &convergence.Handler{
			Store:     adapter,
			StorePath: storePath,
			Emitter:   &convergenceEventEmitter{rec: cr.rec},
		},
	}
}

func (cr *CityRuntime) convergenceRigStorePaths() map[string]string {
	rigs := cr.convergenceRigSnapshot()
	if len(rigs) == 0 {
		return nil
	}
	paths := make(map[string]string, len(rigs))
	for _, rig := range rigs {
		if strings.TrimSpace(rig.Path) == "" {
			continue
		}
		paths[rig.Name] = resolveStoreScopeRoot(cr.cityPath, rig.Path)
	}
	return paths
}

func (cr *CityRuntime) convergenceRigSnapshot() []config.Rig {
	cr.serviceStateMu.RLock()
	defer cr.serviceStateMu.RUnlock()
	if cr.cfg == nil || len(cr.cfg.Rigs) == 0 {
		return nil
	}
	return append([]config.Rig(nil), cr.cfg.Rigs...)
}

func (cr *CityRuntime) convergenceMaxPerAgent() int {
	cr.serviceStateMu.RLock()
	defer cr.serviceStateMu.RUnlock()
	if cr.cfg == nil {
		return (config.ConvergenceConfig{}).MaxPerAgentOrDefault()
	}
	return cr.cfg.Convergence.MaxPerAgentOrDefault()
}

func (cr *CityRuntime) convergenceScopes() []*convergenceScope {
	if len(cr.convScopes) == 0 {
		return nil
	}
	keys := make([]string, 0, len(cr.convScopes))
	for key := range cr.convScopes {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	scopes := make([]*convergenceScope, 0, len(keys))
	for _, key := range keys {
		if scope := cr.convScopes[key]; scope != nil {
			scopes = append(scopes, scope)
		}
	}
	return scopes
}

var errNoConvergence = errors.New("convergence not available (no bead store)")

func unknownConvergenceCommandError(command string) error {
	return fmt.Errorf("unknown convergence command: %q", command)
}

func unboundRigConvergenceError(rig string) error {
	return fmt.Errorf("rig %q is registered but has no bead store; "+
		"convergence loops require a bound rig", rig)
}

// convergenceScopeForRig returns the convergence scope for a rig name. An
// empty rig selects the city/HQ scope. Config reloads rebuild convScopes
// (rebuildConvergenceHandler), so a bound rig always has a live scope. An
// unknown or unbound rig is an error so a mistyped or unbound --rig fails
// loudly instead of silently writing the bead to HQ (the defect tracked in
// issue #2357).
func (cr *CityRuntime) convergenceScopeForRig(rig string) (*convergenceScope, error) {
	if cr.convScopes == nil {
		return nil, errNoConvergence
	}
	if scope, ok := cr.convScopes[rig]; ok {
		return scope, nil
	}
	// No scope for this rig: distinguish an unbound rig (#2357: fail loud
	// instead of silently writing to HQ) from a misspelled or unregistered
	// one.
	for _, candidate := range cr.convergenceRigSnapshot() {
		if candidate.Name == rig {
			if strings.TrimSpace(candidate.Path) == "" {
				return nil, unboundRigConvergenceError(rig)
			}
			return nil, fmt.Errorf("rig %q is registered but has no convergence scope", rig)
		}
	}
	return nil, fmt.Errorf("rig %q is not registered in this city", rig)
}

// convergenceTick processes active convergence loops in every scope — the
// city/HQ store and each bound rig store. Called from tick().
func (cr *CityRuntime) convergenceTick(ctx context.Context) {
	if cr.convScopes == nil || cr.convergenceReqCh == nil {
		return
	}
	for _, scope := range cr.convergenceScopes() {
		scope := scope
		cr.safeTick(func() {
			cr.convergenceTickScope(ctx, scope)
		}, scope.triggerName("convergence-tick"))
	}
}

// convergenceTickScope processes active convergence loops in a single
// scope by checking indexed beads for closed wisps and calling
// HandleWispClosed. Uses the scope's in-memory active index (O(active)
// instead of O(all beads)).
func (cr *CityRuntime) convergenceTickScope(ctx context.Context, scope *convergenceScope) {
	if scope == nil || scope.adapter == nil {
		return
	}
	if scope.needsStartupReconcile {
		cr.convergenceStartupReconcileScope(ctx, scope)
		if scope.needsStartupReconcile {
			return
		}
	}
	if scope.adapter.activeIndex == nil {
		return
	}

	for _, beadID := range scope.adapter.activeBeadIDs() {
		// A condition cannot run once ctx has ended; see tick.
		if ctx.Err() != nil {
			return
		}
		meta, err := scope.adapter.GetMetadata(beadID)
		if err != nil {
			continue
		}
		// Trigger-gated loops are advanced by evaluating the trigger
		// condition; they have no active wisp to poll.
		if meta[convergence.FieldState] == convergence.StateWaitingTrigger {
			result, hErr := scope.handler.HandleTrigger(ctx, beadID)
			if hErr != nil {
				fmt.Fprintf(cr.stderr, "%s: convergence%s: HandleTrigger(%s): %v\n", //nolint:errcheck
					cr.logPrefix, scope.logSuffix(), beadID, hErr)
				continue
			}
			if result.Action != convergence.ActionSkipped {
				fmt.Fprintf(cr.stdout, "Convergence %s: %s (iteration %d)\n", //nolint:errcheck
					beadID, result.Action, result.Iteration)
			}
			continue
		}
		// Only process active beads; skip others like waiting_manual
		// that are indexed for CountActiveConvergenceLoops but not for tick.
		if meta[convergence.FieldState] != convergence.StateActive {
			continue
		}
		activeWisp := meta[convergence.FieldActiveWisp]
		if activeWisp == "" {
			continue
		}
		// Check if the active wisp is closed.
		wispInfo, wErr := scope.adapter.GetBead(activeWisp)
		if wErr != nil {
			if !errors.Is(wErr, beads.ErrNotFound) {
				continue
			}
			reconciler := &convergence.Reconciler{Handler: scope.handler}
			report, rErr := reconciler.ReconcileBeads(ctx, []string{beadID})
			if rErr != nil {
				fmt.Fprintf(cr.stderr, "%s: convergence%s: reconcile(%s): %v\n", //nolint:errcheck
					cr.logPrefix, scope.logSuffix(), beadID, rErr)
				continue
			}
			if len(report.Details) > 0 && report.Details[0].Error != nil {
				fmt.Fprintf(cr.stderr, "%s: convergence%s: reconcile(%s): %v\n", //nolint:errcheck
					cr.logPrefix, scope.logSuffix(), beadID, report.Details[0].Error)
			}
			continue
		}
		if wispInfo.Status != "closed" {
			continue
		}
		// Process the closed wisp.
		result, hErr := scope.handler.HandleWispClosed(ctx, beadID, activeWisp)
		if hErr != nil {
			fmt.Fprintf(cr.stderr, "%s: convergence%s: HandleWispClosed(%s, %s): %v\n", //nolint:errcheck
				cr.logPrefix, scope.logSuffix(), beadID, activeWisp, hErr)
			continue
		}
		if result.Action != convergence.ActionSkipped {
			fmt.Fprintf(cr.stdout, "Convergence %s: %s (iteration %d)\n", //nolint:errcheck
				beadID, result.Action, result.Iteration)
		}
	}
}

// processConvergenceRequests drains the convergence request channel and
// processes each command serially. Called from the event loop to serialize
// CLI commands with tick-based processing. Commands still queued when ctx ends
// are left to settleConvergenceRequests.
func (cr *CityRuntime) processConvergenceRequests(ctx context.Context) {
	if cr.convScopes == nil || cr.convergenceReqCh == nil {
		return
	}
	for ctx.Err() == nil {
		select {
		case req := <-cr.convergenceReqCh:
			reply := cr.safeHandleConvergenceRequest(ctx, req)
			req.replyCh <- reply
		default:
			return
		}
	}
}

// convergenceSettleBudget is how long a stopping city waits for the checks of
// the commands still queued, all of them together.
var convergenceSettleBudget = time.Second

// convergenceStoppingReply answers a command that the city did not carry out
// before it stopped, and that it found no fault with.
const convergenceStoppingReply = "the city is stopping and did not carry out this command; send it again when the city is running"

// convergenceUncheckedReply answers one that the city could not check either.
const convergenceUncheckedReply = "the city is stopping and did not carry out this command, nor check whether it can; send it again when the city is running"

// convergenceSettling is the checks settleConvergenceRequests makes, each on a
// goroutine of its own. They read the city's stores, so shutdown() ends them
// before it closes the storage binding.
type convergenceSettling struct {
	mu     sync.Mutex
	ended  bool
	checks sync.WaitGroup
}

// begin starts check, or reports false when shutdown() has ended the checks.
func (s *convergenceSettling) begin(check func()) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended {
		return false
	}
	s.checks.Go(check)
	return true
}

// end lets no further check begin and waits for the one in flight.
func (s *convergenceSettling) end() {
	s.mu.Lock()
	s.ended = true
	s.mu.Unlock()
	s.checks.Wait()
}

// settleConvergenceRequests answers the commands the event loop did not carry
// out before it ended: taken, which it had received, and those in the queue. A
// command it would have refused gets a refusal, one it could not check
// convergenceUncheckedReply, any other convergenceStoppingReply. None is carried
// out: a gate condition cannot run once the city's context has ended, and its
// failure would be stored as its answer.
//
// Every command is first checked against what gc knows without its store, and
// only one which that leaves open against the store too. The checks against the
// store are waited for convergenceSettleBudget at most, and none is made in a
// forced stop, after which the supervisor takes the store away. A refusal that is
// known by then stands, whatever the store was still to tell. So a store that
// does not answer cannot hold up the sessions' stop; the check in flight then
// holds up only the end of shutdown(), as the delta lanes' store calls do.
func (cr *CityRuntime) settleConvergenceRequests(taken ...convergenceRequest) {
	budget, cancel := context.WithTimeout(context.Background(), convergenceSettleBudget)
	defer cancel()
	settle := func(req convergenceRequest) {
		var uncounted uncountedRefusal
		err := cr.checkConvergenceRequest(req, checkCacheOnly, nil)
		if errors.Is(err, errConvergenceUnchecked) && budget.Err() == nil && !cr.forceStopRequested() {
			reads := checkAnyhow
			if errors.As(err, &uncounted) {
				reads = checkStrictly // it is refused already
			}
			var known atomic.Pointer[error]
			known.Store(&err)
			checked := make(chan struct{})
			if cr.convergenceSettling.begin(func() {
				defer close(checked)
				refused := func(refusal error) { known.Store(&refusal) }
				if err := cr.checkConvergenceRequest(req, reads, refused); !errors.Is(err, errConvergenceUnchecked) {
					known.Store(&err)
				}
			}) {
				select {
				case <-checked:
				case <-budget.Done():
				}
			}
			err = *known.Load()
		}
		reply := convergenceReply{Error: convergenceStoppingReply}
		if errors.Is(err, errConvergenceUnchecked) && !errors.As(err, &uncounted) {
			reply.Error = convergenceUncheckedReply
		} else if err != nil {
			reply.Error = err.Error()
		}
		fmt.Fprintf(cr.stderr, "%s: convergence: %s %s: %s\n", //nolint:errcheck
			cr.logPrefix, req.Command, req.BeadID, reply.Error)
		req.replyCh <- reply
	}
	for _, req := range taken {
		settle(req)
	}
	for {
		select {
		case req := <-cr.convergenceReqCh:
			settle(req)
		default:
			return
		}
	}
}

// uncountedRefusal is what is wrong with a command that asks for a new loop,
// while the loops of its agent are not counted, because the store may not be
// asked or has not answered yet. It is an errConvergenceUnchecked: the store can
// still show that the agent is at its limit, which goes before it. Where nobody
// asks, or no answer comes in time, it stands.
type uncountedRefusal struct{ error }

func (uncountedRefusal) Is(target error) bool { return target == errConvergenceUnchecked }

// checkConvergenceRequest returns an error handleConvergenceRequest refuses req
// with, or nil for a command it would carry out. It changes nothing, and it
// reads as convergenceCheckStore does. It returns an errConvergenceUnchecked
// where only the store can tell and reads does not allow to ask it. refused, if
// not nil, is given what is wrong with a new loop before the store counts those
// of its agent.
func (cr *CityRuntime) checkConvergenceRequest(req convergenceRequest, reads checkReads, refused func(error)) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("internal error (panic): %v", r)
		}
	}()
	if cr.convScopes == nil {
		if cr.cityBeadStore() != nil {
			return errConvergenceUnchecked // stopped before convergence was set up
		}
		return errNoConvergence
	}
	scope, err := cr.convergenceScopeForRig(req.Params["rig"])
	if err != nil {
		return err
	}
	if scope.adapter.indexReady.Load() {
		refused = nil // gc counts the loops itself, so nothing waits for the store
	}
	handler := &convergence.Handler{Store: scope.adapter.forChecks(reads)}
	switch req.Command {
	case "create":
		return cr.checkConvergenceCreate(handler, cr.convergenceCreateParams(req), refused)
	case "approve":
		return handler.CheckApprove(req.BeadID)
	case "iterate":
		return handler.CheckIterate(req.BeadID)
	case "stop":
		return handler.CheckStop(req.BeadID)
	case "retry":
		_, err := cr.checkConvergenceRetry(handler, req, refused)
		return err
	default:
		return unknownConvergenceCommandError(req.Command)
	}
}

// safeHandleConvergenceRequest wraps handleConvergenceRequest with panic
// recovery so a panicking handler doesn't leave replyCh unwritten and hang
// the socket handler goroutine.
func (cr *CityRuntime) safeHandleConvergenceRequest(ctx context.Context, req convergenceRequest) (reply convergenceReply) {
	defer func() {
		if r := recover(); r != nil {
			reply = convergenceReply{Error: fmt.Sprintf("internal error (panic): %v", r)}
			fmt.Fprintf(cr.stderr, "%s: convergence: panic handling %q for %s: %v\n", //nolint:errcheck
				cr.logPrefix, req.Command, req.BeadID, r)
		}
	}()
	reply = cr.handleConvergenceRequest(ctx, req)
	if reply.Error != "" {
		fmt.Fprintf(cr.stderr, "%s: convergence: %s %s: %s\n", //nolint:errcheck
			cr.logPrefix, req.Command, req.BeadID, reply.Error)
	}
	return reply
}

// handleConvergenceRequest dispatches a single convergence command to the
// scope selected by the request's "rig" parameter.
func (cr *CityRuntime) handleConvergenceRequest(ctx context.Context, req convergenceRequest) convergenceReply {
	if cr.convScopes == nil {
		return convergenceReply{Error: errNoConvergence.Error()}
	}

	// Use client-supplied username for audit attribution; fall back to
	// daemon user only if the client didn't provide one.
	username := req.User
	if username == "" {
		username = currentUsername()
	}

	switch req.Command {
	case "create":
		return cr.handleConvergenceCreate(ctx, req)
	case "approve", "iterate", "stop":
		scope, err := cr.convergenceScopeForRig(req.Params["rig"])
		if err != nil {
			return convergenceReply{Error: err.Error()}
		}
		return cr.handleConvergenceLifecycle(ctx, scope, req.Command, req.BeadID, username)
	case "retry":
		return cr.handleConvergenceRetry(ctx, req)
	default:
		return convergenceReply{Error: unknownConvergenceCommandError(req.Command).Error()}
	}
}

// handleConvergenceLifecycle dispatches approve/iterate/stop to the
// convergence handler bound to the resolved scope's bead store.
func (cr *CityRuntime) handleConvergenceLifecycle(ctx context.Context, scope *convergenceScope, command, beadID, username string) convergenceReply {
	var (
		result convergence.HandlerResult
		err    error
	)
	switch command {
	case "approve":
		result, err = scope.handler.ApproveHandler(ctx, beadID, username, "")
	case "iterate":
		result, err = scope.handler.IterateHandler(ctx, beadID, username, "")
	case "stop":
		result, err = scope.handler.StopHandler(ctx, beadID, username, "")
	default:
		return convergenceReply{Error: unknownConvergenceCommandError(command).Error()}
	}
	if err != nil {
		return convergenceReply{Error: err.Error()}
	}
	return marshalReply(result)
}

// handleConvergenceCreate processes a create command. The "rig" parameter
// selects the bead store: empty creates the loop in the city/HQ store, a
// rig name creates it in that rig's store.
func (cr *CityRuntime) handleConvergenceCreate(ctx context.Context, req convergenceRequest) convergenceReply {
	scope, err := cr.convergenceScopeForRig(req.Params["rig"])
	if err != nil {
		return convergenceReply{Error: err.Error()}
	}
	params := cr.convergenceCreateParams(req)
	if err := cr.checkConvergenceCreate(scope.handler, params, nil); err != nil {
		return convergenceReply{Error: err.Error()}
	}
	result, err := scope.handler.CreateHandler(ctx, params)
	if err != nil {
		return convergenceReply{Error: err.Error()}
	}
	return marshalReply(result)
}

// convergenceCreateParams returns the parameters of the loop a create command
// asks for.
func (cr *CityRuntime) convergenceCreateParams(req convergenceRequest) convergence.CreateParams {
	maxIter := convergence.DefaultMaxIterations
	if v, ok := convergence.DecodeInt(req.Params["max_iterations"]); ok && v > 0 {
		maxIter = v
	}

	gateMode := req.Params["gate_mode"]
	if gateMode == "" {
		gateMode = convergence.GateModeManual
	}

	// Build vars from params with "var." prefix.
	vars := make(map[string]string)
	for k, v := range req.Params {
		if len(k) > 4 && k[:4] == "var." {
			vars[k[4:]] = v
		}
	}

	return convergence.CreateParams{
		Formula:           req.Params["formula"],
		Target:            req.Params["target"],
		MaxIterations:     maxIter,
		GateMode:          gateMode,
		GateCondition:     req.Params["gate_condition"],
		GateTimeout:       req.Params["gate_timeout"],
		GateTimeoutAction: req.Params["gate_timeout_action"],
		Title:             req.Params["title"],
		Vars:              vars,
		CityPath:          cr.cityPath,
		EvaluatePrompt:    req.Params["evaluate_prompt"],
		Trigger:           req.Params["trigger"],
		TriggerCondition:  req.Params["trigger_condition"],
		Rig:               req.Params["rig"],
	}
}

// checkConvergenceCreate returns the error that keeps gc from creating the loop
// params describe in the scope handler works on. refused is as for
// checkNewConvergenceLoop.
func (cr *CityRuntime) checkConvergenceCreate(handler *convergence.Handler, params convergence.CreateParams, refused func(error)) error {
	return cr.checkNewConvergenceLoop(handler.Store, params.Target, func() error { return handler.CheckCreate(params) }, refused)
}

// checkNewConvergenceLoop returns the error that keeps gc from making one more
// loop for target in store, or nil. An agent that is at its limit comes first,
// then what checkCommand finds wrong with the command itself. That needs no
// count, so it is also the answer when the agent's loops cannot be counted. The
// limits are the scope's own: each bead store accounts for its own active
// convergence loops independently.
//
// The count can take longer than the caller waits. With refused, checkCommand is
// called before it, and refused is given what it finds, as an uncountedRefusal.
func (cr *CityRuntime) checkNewConvergenceLoop(store convergence.Store, target string, checkCommand func() error, refused func(error)) error {
	checkCommand = sync.OnceValue(checkCommand)
	if refused != nil {
		if err := checkCommand(); err != nil {
			refused(uncountedRefusal{err})
		}
	}
	limitErr := convergence.CheckConcurrencyLimits(store, target, cr.convergenceMaxPerAgent())
	if errors.Is(limitErr, convergence.ErrAgentLimit) {
		return limitErr
	}
	if err := checkCommand(); err != nil {
		if errors.Is(limitErr, errConvergenceUnchecked) {
			return uncountedRefusal{err}
		}
		return err
	}
	if limitErr != nil {
		return limitErr
	}
	return convergence.CheckNestedConvergence(store, "", target)
}

// handleConvergenceRetry processes a retry command. The retry loop is
// created in the same scope as the source loop, selected by the request's
// "rig" parameter.
func (cr *CityRuntime) handleConvergenceRetry(ctx context.Context, req convergenceRequest) convergenceReply {
	scope, err := cr.convergenceScopeForRig(req.Params["rig"])
	if err != nil {
		return convergenceReply{Error: err.Error()}
	}
	maxIter, err := cr.checkConvergenceRetry(scope.handler, req, nil)
	if err != nil {
		return convergenceReply{Error: err.Error()}
	}

	username := req.User
	if username == "" {
		username = currentUsername()
	}

	result, err := scope.handler.RetryHandler(ctx, req.BeadID, username, maxIter)
	if err != nil {
		return convergenceReply{Error: err.Error()}
	}
	return marshalReply(result)
}

// checkConvergenceRetry returns the iteration limit of the loop that the retry
// req asks for would get, or the error that keeps gc from creating that loop in
// the scope handler works on. refused is as for checkNewConvergenceLoop.
func (cr *CityRuntime) checkConvergenceRetry(handler *convergence.Handler, req convergenceRequest, refused func(error)) (int, error) {
	maxIter := 0 // the source's own limit
	if v, ok := convergence.DecodeInt(req.Params["max_iterations"]); ok && v > 0 {
		maxIter = v
	}
	params, sourceErr := handler.RetryParams(req.BeadID, maxIter)
	if sourceErr != nil && params.RetrySource == "" {
		return 0, sourceErr // not read, so its agent is not known
	}
	return params.MaxIterations, cr.checkNewConvergenceLoop(handler.Store, params.Target, func() error {
		if sourceErr != nil {
			return sourceErr
		}
		return handler.CheckCreate(params)
	}, refused)
}

// convergenceStartupReconcile runs convergence bead reconciliation on
// startup for every scope and then populates each scope's in-memory
// active index.
func (cr *CityRuntime) convergenceStartupReconcile(ctx context.Context) {
	if cr.convScopes == nil || cr.convergenceReqCh == nil {
		return
	}
	for _, scope := range cr.convergenceScopes() {
		scope := scope
		run := func() {
			cr.convergenceStartupReconcileScope(ctx, scope)
		}
		trigger := scope.triggerName("convergence-startup-reconcile")
		if cr.safeTick(run, trigger) && scope.adapter.activeIndex == nil {
			cr.safeTick(run, trigger+"-retry")
		}
		if scope.adapter.activeIndex == nil {
			scope.reconcileAgain()
		}
	}
}

// convergenceStartupReconcileScope reconciles interrupted convergence
// beads in one scope's store and then populates that scope's active index.
func (cr *CityRuntime) convergenceStartupReconcileScope(ctx context.Context, scope *convergenceScope) {
	if scope == nil {
		return
	}
	// List() waits for CachingStore prime if not yet live, then serves
	// from memory. No subprocess stampede.
	all, err := scope.store.List(beads.ListQuery{Type: "convergence"})
	if err != nil {
		fmt.Fprintf(cr.stderr, "%s: convergence reconcile%s: listing beads: %v\n", //nolint:errcheck
			cr.logPrefix, scope.logSuffix(), err)
		scope.reconcileAgain()
		return
	}

	var beadIDs []string
	for _, b := range all {
		beadIDs = append(beadIDs, b.ID)
	}

	if len(beadIDs) > 0 {
		reconciler := &convergence.Reconciler{Handler: scope.handler}
		report, err := reconciler.ReconcileBeads(ctx, beadIDs)
		if err != nil {
			fmt.Fprintf(cr.stderr, "%s: convergence reconciliation%s: %v\n", //nolint:errcheck
				cr.logPrefix, scope.logSuffix(), err)
			scope.reconcileAgain()
			return
		}
		if report.Recovered > 0 || report.Errors > 0 {
			fmt.Fprintf(cr.stdout, "Convergence recovery%s: %d scanned, %d recovered, %d errors\n", //nolint:errcheck
				scope.logSuffix(), report.Scanned, report.Recovered, report.Errors)
		}
	}

	// Populate the active index after reconciliation so it reflects
	// post-recovery state.
	if err := scope.adapter.populateIndex(); err != nil {
		fmt.Fprintf(cr.stderr, "%s: convergence: populating active index%s: %v\n", //nolint:errcheck
			cr.logPrefix, scope.logSuffix(), err)
		scope.reconcileAgain()
		return
	}
	scope.needsStartupReconcile = false
}

// sendConvergenceRequest sends a request through the controller socket and
// waits for a reply. Used by CLI commands.
func sendConvergenceRequest(cityPath string, req convergenceRequest) (convergenceReply, error) {
	data, err := json.Marshal(req)
	if err != nil {
		return convergenceReply{}, fmt.Errorf("marshaling request: %w", err)
	}
	respBytes, err := sendControllerCommand(cityPath, "converge:"+string(data))
	if err != nil {
		return convergenceReply{}, err
	}
	var reply convergenceReply
	if err := json.Unmarshal(respBytes, &reply); err != nil {
		return convergenceReply{}, fmt.Errorf("parsing response: %w", err)
	}
	return reply, nil
}

func marshalReply(v any) convergenceReply {
	data, err := json.Marshal(v)
	if err != nil {
		return convergenceReply{Error: fmt.Sprintf("marshaling result: %v", err)}
	}
	return convergenceReply{Result: data}
}

var currentUsername = func() string {
	u, err := user.Current()
	if err != nil {
		return "unknown"
	}
	return u.Username
}
