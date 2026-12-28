package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/convergence"
	"github.com/gastownhall/gascity/internal/coordclass"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/formula"
	"github.com/gastownhall/gascity/internal/graphv2"
	"github.com/gastownhall/gascity/internal/molecule"
)

// convergenceStoreAdapter bridges beads.Store to convergence.Store.
// It maintains an in-memory index of active convergence beads (bead ID →
// target agent) to avoid O(n) scans on every tick. The index is populated
// once at startup and maintained on state transitions via SetMetadata.
// No mutex is needed — single-writer event loop. indexReady is an atomic
// flag for safe cross-goroutine reads of the ready state (e.g. test pollers).
type convergenceStoreAdapter struct {
	store              beads.Store
	formulaSearchPaths []string          // search paths for formula compilation in PourWisp
	relocated          bool              // store is a class binding, not this scope's work ledger
	activeIndex        map[string]string // bead ID → target agent; nil until the first reconcile ends
	indexReady         atomic.Bool       // true once populateIndex has completed; until then activeIndex may lack loops
}

var _ convergence.Store = (*convergenceStoreAdapter)(nil)

func newConvergenceStoreAdapter(store beads.Store, formulaSearchPaths []string, relocated bool) *convergenceStoreAdapter {
	return &convergenceStoreAdapter{store: store, formulaSearchPaths: formulaSearchPaths, relocated: relocated}
}

// forChecks returns an adapter for the checks of a stopping city: the same scope
// and the same loops in the index, read through a convergenceCheckStore.
func (a *convergenceStoreAdapter) forChecks(reads checkReads) *convergenceStoreAdapter {
	checks := newConvergenceStoreAdapter(convergenceCheckStore{Store: a.store, reads: reads}, a.formulaSearchPaths, a.relocated)
	checks.activeIndex = a.activeIndex
	checks.indexReady.Store(a.indexReady.Load())
	return checks
}

// checkReads is how far a check of a stopping city may go with the store.
type checkReads int

const (
	// checkCacheOnly does not ask the store.
	checkCacheOnly checkReads = iota
	// checkStrictly asks it in bd's strict read-only mode, and not at all where a
	// bd store has no such mode: any other bd command may do upkeep on the store.
	checkStrictly
	// checkAnyhow does so too, and where there is no such mode it asks as ever.
	checkAnyhow
)

// errConvergenceUnchecked ends a check that only the store could answer, while
// the store may not be asked.
var errConvergenceUnchecked = errors.New("the store may not be asked")

// convergenceCheckStore is a scope's store as the checks of a stopping city read
// it. An open bead comes from gc's cache when that is up to date, and so do the
// loops that have not ended when it holds every open bead. Anything else is read
// from the backing store, as reads allows, and past the cache: a cached
// read refreshes the row and publishes the close it finds. One bead is read as a
// list of one id, because on a bd store a Get is bd show, which moves
// .beads/last-touched, the bead a later bd command without an id acts on.
type convergenceCheckStore struct {
	beads.Store
	reads checkReads
}

func (s convergenceCheckStore) Get(id string) (beads.Bead, error) {
	if !beads.IsBatchReadID(id) {
		// Such an id names no bead, and a bd store would read them all to say so.
		return beads.Bead{}, fmt.Errorf("getting bead %q: %w", id, beads.ErrNotFound)
	}
	if rows, _ := s.cachedList(beads.ListQuery{IDs: []string{id}}); len(rows) == 1 {
		return rows[0], nil
	}
	return beads.ReadExactID(s, id)
}

// cachedList answers query from gc's cache, for both tiers. It reports false when
// there is no cache, or none that can answer for the store.
func (s convergenceCheckStore) cachedList(query beads.ListQuery) ([]beads.Bead, bool) {
	cache, ok := storeLayer[*beads.CachingStore](s.Store)
	if !ok {
		return nil, false
	}
	query.TierMode = beads.TierBoth
	return cache.CachedList(query)
}

func (s convergenceCheckStore) List(query beads.ListQuery) ([]beads.Bead, error) {
	if query.Type == "convergence" {
		if loops, ok := s.cachedList(query); ok {
			return loops, nil
		}
	}
	if s.reads == checkCacheOnly {
		return nil, errConvergenceUnchecked
	}
	live := beads.HandlesFor(s.Store).Live
	query.StrictReadOnly = true
	rows, err := live.List(query)
	if !errors.Is(err, beads.ErrStrictReadOnlyUnsupported) {
		return rows, err
	}
	if s.reads == checkStrictly {
		return nil, errConvergenceUnchecked
	}
	query.StrictReadOnly = false
	return live.List(query)
}

// populateIndex performs a one-time scan of all beads to build the
// active index. Called after startup reconciliation completes.
func (a *convergenceStoreAdapter) populateIndex() error {
	all, err := a.store.List(beads.ListQuery{Type: "convergence"})
	if err != nil {
		return err
	}
	idx := make(map[string]string)
	for _, b := range all {
		if b.Metadata == nil {
			continue
		}
		state := b.Metadata[convergence.FieldState]
		if state == convergence.StateActive || state == convergence.StateWaitingManual || state == convergence.StateWaitingTrigger {
			idx[b.ID] = b.Metadata[convergence.FieldTarget]
		}
	}
	a.activeIndex = idx
	a.indexReady.Store(true)
	return nil
}

// activeBeadIDs returns the bead IDs currently in the active index.
func (a *convergenceStoreAdapter) activeBeadIDs() []string {
	if a.activeIndex == nil {
		return nil
	}
	ids := make([]string, 0, len(a.activeIndex))
	for id := range a.activeIndex {
		ids = append(ids, id)
	}
	return ids
}

func (a *convergenceStoreAdapter) GetBead(id string) (convergence.BeadInfo, error) {
	b, err := a.store.Get(id)
	if err != nil {
		return convergence.BeadInfo{}, err
	}
	return beadToInfo(b), nil
}

func (a *convergenceStoreAdapter) GetMetadata(id string) (map[string]string, error) {
	b, err := a.store.Get(id)
	if err != nil {
		return nil, err
	}
	if b.Metadata == nil {
		return map[string]string{}, nil
	}
	if b.Type == "convergence" {
		registerConvergenceConditionCaches(b.Metadata)
	}
	// Return a copy to prevent callers from mutating the store's internal state.
	cp := make(map[string]string, len(b.Metadata))
	for k, v := range b.Metadata {
		cp[k] = v
	}
	return cp, nil
}

func registerConvergenceConditionCaches(meta map[string]string) {
	// These paths are the immutable gate/trigger configuration persisted when
	// the loop was created, including imports no longer in today's lock.
	for _, key := range []string{convergence.FieldGateCondition, convergence.FieldTriggerCondition} {
		config.RegisterHistoricalRemoteCacheForPath(meta[key])
	}
}

func (a *convergenceStoreAdapter) SetMetadata(id, key, value string) error {
	if err := a.store.SetMetadata(id, key, value); err != nil {
		return err
	}
	// Maintain active index on state transitions.
	if a.activeIndex != nil && key == convergence.FieldState {
		switch value {
		case convergence.StateActive, convergence.StateWaitingManual, convergence.StateWaitingTrigger:
			// Add to index. Read target if not already indexed.
			if _, ok := a.activeIndex[id]; !ok {
				b, err := a.store.Get(id)
				if err != nil {
					return fmt.Errorf("reading bead %q for active index: %w", id, err)
				}
				if b.Metadata != nil {
					a.activeIndex[id] = b.Metadata[convergence.FieldTarget]
				}
			}
		case convergence.StateTerminated, convergence.StateCreating:
			delete(a.activeIndex, id)
		}
	}
	return nil
}

func (a *convergenceStoreAdapter) CloseBead(id, reason string) error {
	// Stamp close_reason before Close so validation.on-close=error sees
	// it on the close that follows. Best-effort: an error here is not
	// fatal — Close still proceeds and any pre-existing close_reason is
	// preserved.
	if reason != "" {
		_ = a.store.SetMetadata(id, "close_reason", reason)
	}
	if err := a.store.Close(id); err != nil {
		return err
	}
	if a.activeIndex != nil {
		delete(a.activeIndex, id)
	}
	return nil
}

func (a *convergenceStoreAdapter) DeleteBead(id string) error {
	if err := a.store.Delete(id); err != nil {
		return err
	}
	if a.activeIndex != nil {
		delete(a.activeIndex, id)
	}
	return nil
}

func (a *convergenceStoreAdapter) Children(parentID string) ([]convergence.BeadInfo, error) {
	return a.listInfo(beads.ListQuery{ParentID: parentID, IncludeClosed: true, Sort: beads.SortCreatedAsc})
}

func (a *convergenceStoreAdapter) ChildrenInAnyTier(parentID string) ([]convergence.BeadInfo, error) {
	return a.listInfo(childrenInAnyTier(parentID))
}

// childrenInAnyTier asks for all that lies directly below a bead, closed ones and
// ephemeral ones too. The Children of some stores knows no tiers.
func childrenInAnyTier(parentID string) beads.ListQuery {
	return beads.ListQuery{ParentID: parentID, IncludeClosed: true, Sort: beads.SortCreatedAsc, TierMode: beads.TierBoth}
}

func (a *convergenceStoreAdapter) ChildrenToDelete(parentID string) ([]convergence.BeadInfo, error) {
	return a.listInfo(beads.ListQuery{ParentID: parentID, Sort: beads.SortCreatedAsc})
}

func (a *convergenceStoreAdapter) listInfo(query beads.ListQuery) ([]convergence.BeadInfo, error) {
	children, err := a.store.List(query)
	if err != nil {
		return nil, err
	}
	result := make([]convergence.BeadInfo, len(children))
	for i, b := range children {
		result[i] = beadToInfo(b)
	}
	return result, nil
}

func (a *convergenceStoreAdapter) PourWisp(parentID, formula, idempotencyKey string, vars map[string]string, evaluatePrompt string) (string, error) {
	return a.pourWisp(parentID, formula, idempotencyKey, vars, evaluatePrompt, false)
}

func (a *convergenceStoreAdapter) PourSpeculativeWisp(parentID, formula, idempotencyKey string, vars map[string]string, evaluatePrompt string) (string, error) {
	return a.pourWisp(parentID, formula, idempotencyKey, vars, evaluatePrompt, true)
}

func (a *convergenceStoreAdapter) pourWisp(parentID, formulaName, idempotencyKey string, vars map[string]string, evaluatePrompt string, deferAssignees bool) (string, error) {
	// Idempotency: check if a wisp with this key already exists (crash-retry safety).
	// Fail closed on lookup errors to prevent duplicate wisps.
	existing, found, err := a.FindByIdempotencyKey(idempotencyKey)
	if err != nil {
		return "", fmt.Errorf("idempotency check for %q: %w", idempotencyKey, err)
	}
	if found {
		return existing, nil
	}

	recipe, cookVars, err := a.wispRecipe(formulaName, vars, evaluatePrompt)
	if err != nil {
		return "", err
	}
	result, err := molecule.Instantiate(context.Background(), a.store, recipe, molecule.Options{
		Vars:           cookVars,
		ParentID:       parentID,
		IdempotencyKey: idempotencyKey,
		DeferAssignees: deferAssignees,
	})
	if err != nil {
		return "", err
	}
	return result.RootID, nil
}

func (a *convergenceStoreAdapter) CheckPour(formula string, vars map[string]string, evaluatePrompt string) error {
	_, _, err := a.wispRecipe(formula, vars, evaluatePrompt)
	return err
}

// wispRecipe compiles the formula a wisp is poured from and returns it with the
// variables it is poured with, or the error the pour is refused with when no
// wisp of this scope can be made from them. It reads the formula files only.
func (a *convergenceStoreAdapter) wispRecipe(formulaName string, vars map[string]string, evaluatePrompt string) (*formula.Recipe, map[string]string, error) {
	// Build vars map with evaluate_prompt if set.
	cookVars := make(map[string]string)
	for k, v := range vars {
		cookVars[k] = v
	}
	if evaluatePrompt != "" {
		cookVars["evaluate_prompt"] = evaluatePrompt
	}
	isGraphV2, _, err := graphv2.IsGraphV2Formula(formulaName, a.formulaSearchPaths)
	if err != nil {
		return nil, nil, fmt.Errorf("checking formulas v2 contract for convergence wisp %q: %w", formulaName, err)
	}
	if isGraphV2 {
		return nil, nil, fmt.Errorf("convergence wisps do not support v2 formula %q; use a v1 formula until convergence has an explicit input convoy target", formulaName)
	}
	// molecule.Cook's body, inlined only so the compiled recipe can be classified
	// before anything is written — the same reason gc formula cook inlines it.
	// "Convergence pours a wisp" is the name of the operation, not a guarantee
	// about what the formula compiles to: a v1 POURED formula compiles to a
	// molecule whose every bead is ClassWork.
	recipe, err := formula.CompileWithoutRuntimeVarValidation(context.Background(), formulaName, a.formulaSearchPaths, cookVars)
	if err != nil {
		return nil, nil, fmt.Errorf("compiling formula %q: %w", formulaName, err)
	}
	if err := molecule.ValidateRecipeRuntimeVars(recipe, molecule.Options{Vars: cookVars}); err != nil {
		return nil, nil, err
	}
	if a.relocated && recipeCoordClass(recipe) != coordclass.ClassGraph {
		// Refuse rather than split the molecule off its parent. The convergence
		// root is graph class and lives in a.store; a work-class molecule poured
		// there is a strand the per-boot containment re-check will make fatal,
		// and poured anywhere else is a child orphaned from its parent across a
		// store boundary. Neither is recoverable by the loop itself, so this is
		// the one place that can still say no.
		return nil, nil, fmt.Errorf("convergence formula %q compiles to work-class beads, which cannot be poured into the relocated graph binding this convergence scope is served from; make the formula root-only (phase = \"vapor\") so it compiles to a graph-class wisp, or move the loop to a rig scope", formulaName)
	}
	return recipe, cookVars, nil
}

// beadStatusDeferred is bd's status for work that is put off until somebody says
// otherwise. No store offers such work as ready or lets a worker claim it.
const beadStatusDeferred = "deferred"

func (a *convergenceStoreAdapter) HoldWisp(id string) error {
	if err := beads.UpdateAsStored(a.store, id, holdUpdate); err != nil {
		return fmt.Errorf("deferring bead %q: %w", id, err)
	}
	// A closed bead may have open ones below it.
	children, err := a.store.List(childrenInAnyTier(id))
	if err != nil {
		return fmt.Errorf("listing children to hold %q: %w", id, err)
	}
	for _, child := range children {
		if err := a.HoldWisp(child.ID); err != nil {
			return err
		}
	}
	return nil
}

// holdUpdate returns what puts a bead on hold, or nothing for one that is left as
// it is. A worker can claim an open bead, and on some stores one in progress that
// nobody has. Any other status is what somebody made of the bead, and so is a pin,
// which the hold would take off for good. A bead that wakes on a date is left alone
// as well: once it is deferred, it loses both the hold and the date when that comes.
//
// bd lets a worker claim some of those all the same: one in a custom status of the
// category active, and an open one with a pin or a date.
func holdUpdate(row beads.StoredRow) beads.UpdateOpts {
	claimable := row.StoredStatus == "open" || (row.StoredStatus == "in_progress" && row.Assignee == "")
	if !claimable || row.Pinned || row.Wakes {
		return beads.UpdateOpts{}
	}
	status := beadStatusDeferred
	return beads.UpdateOpts{
		Status:   &status,
		Metadata: map[string]string{convergence.FieldHeldStatus: row.StoredStatus},
	}
}

func (a *convergenceStoreAdapter) ActivateWisp(id string) error {
	return a.activate(id, false)
}

func (a *convergenceStoreAdapter) ActivateKeptWisp(id string) error {
	return a.activate(id, true)
}

// activate activates a bead and all that lies below it. kept says that it belongs to a
// wisp that was on hold, even if the hold left the bead itself alone.
func (a *convergenceStoreAdapter) activate(id string, kept bool) error {
	b, err := a.store.Get(id)
	if err != nil {
		return err
	}
	// A recovery that takes up a wisp does not know that it was kept, but the wisp does:
	// by its mark, or by the copy where an activation was cut short.
	kept = kept || b.Metadata[convergence.FieldHeldStatus] != "" || b.Metadata[convergence.FieldBeforeActivation] != ""
	// Only gc withholds and holds, so its cache knows whether it did. What has
	// become of the bead since, only the store knows.
	if slices.ContainsFunc(activationKeys, func(key string) bool { return b.Metadata[key] != "" }) {
		update := func(row beads.StoredRow) beads.UpdateOpts { return activationUpdate(row, kept) }
		if err := beads.UpdateAsStored(a.store, id, update); err != nil {
			return fmt.Errorf("assigning deferred bead %q: %w", id, err)
		}
	}

	children, err := a.store.List(childrenInAnyTier(id))
	if err != nil {
		return fmt.Errorf("listing children for activation %q: %w", id, err)
	}
	for _, child := range children {
		if err := a.activate(child.ID, kept); err != nil {
			return err
		}
	}
	return nil
}

// withheldType is the type that a bead has while its own is withheld.
const withheldType = "gate"

// activationKeys are the metadata keys that activationUpdate goes by.
var activationKeys = []string{
	molecule.DeferredAssigneeMetadataKey,
	molecule.DeferredRoutedToMetadataKey,
	molecule.DeferredExecutionRoutedToMetadataKey,
	molecule.DeferredTypeMetadataKey,
	convergence.FieldHeldStatus,
}

// activationUpdate returns what gives a bead the assignee, the routes and the type
// that were withheld from it, and takes it off hold. A field that no longer is as
// gc left it has been given a value by somebody since, and keeps that. So does the
// status, and a route that somebody has emptied: gc leaves none at all. A bead that
// somebody has routed elsewhere gets no withheld assignee: that worker would have it
// in place of the ones it is now routed to.
//
// Somebody can also have given a field just the value that gc left it with. The field
// does not tell, so a bead of a kept wisp gets a copy of what is written over.
func activationUpdate(row beads.StoredRow, kept bool) beads.UpdateOpts {
	update := beads.UpdateOpts{}
	metadata := map[string]string{}
	route, routed := row.Metadata[beadmeta.RoutedToMetadataKey]
	withheldRoute := row.Metadata[molecule.DeferredRoutedToMetadataKey]
	_, executionRouted := row.Metadata[beadmeta.ExecutionRoutedToMetadataKey]
	routedElsewhere := route != "" && route != withheldRoute
	if assignee := row.Metadata[molecule.DeferredAssigneeMetadataKey]; assignee != "" && row.Assignee == "" && !routedElsewhere {
		update.Assignee = &assignee
	}
	if withheldRoute != "" && !routed {
		metadata[beadmeta.RoutedToMetadataKey] = withheldRoute
	}
	if route := row.Metadata[molecule.DeferredExecutionRoutedToMetadataKey]; route != "" && !executionRouted && !routedElsewhere {
		metadata[beadmeta.ExecutionRoutedToMetadataKey] = route
	}
	if typ := row.Metadata[molecule.DeferredTypeMetadataKey]; typ != "" && row.Type == withheldType {
		update.Type = &typ
	}
	if held := row.Metadata[convergence.FieldHeldStatus]; held != "" {
		metadata[convergence.FieldHeldStatus] = ""
		if row.StoredStatus == beadStatusDeferred && !row.Pinned && !row.Wakes {
			update.Status = &held
		}
	}
	if kept && (update.Assignee != nil || update.Type != nil || len(metadata) > 0) {
		metadata[convergence.FieldBeforeActivation] = beforeUpdate(row, update, metadata)
	}
	if len(metadata) > 0 {
		update.Metadata = metadata
	}
	return update
}

// beforeUpdate returns the convergence.FieldBeforeActivation of a bead that update and
// metadata are written to: what the bead has now in the fields of both, beside what an
// earlier activation has kept there of others.
func beforeUpdate(row beads.StoredRow, update beads.UpdateOpts, metadata map[string]string) string {
	before := map[string]*string{}
	if had := row.Metadata[convergence.FieldBeforeActivation]; had != "" {
		if err := json.Unmarshal([]byte(had), &before); err != nil || before == nil {
			before = map[string]*string{convergence.FieldBeforeActivation: &had} // not gc's
		}
	}
	if update.Status != nil {
		before["status"] = &row.StoredStatus
	}
	if update.Assignee != nil {
		before["assignee"] = &row.Assignee
	}
	if update.Type != nil {
		before["issue_type"] = &row.Type
	}
	for key := range metadata {
		before[key] = nil
		if value, ok := row.Metadata[key]; ok {
			before[key] = &value
		}
	}
	text, _ := json.Marshal(before) // strings and nulls can always be marshaled
	return string(text)
}

func (a *convergenceStoreAdapter) FindByIdempotencyKey(key string) (string, bool, error) {
	// Extract parent bead ID from key format "converge:<bead-id>:iter:<N>".
	parentID := extractParentIDFromKey(key)
	if parentID == "" {
		// Fall back to scanning all beads.
		return a.findByKeyScan(key)
	}
	children, err := a.store.List(beads.ListQuery{
		ParentID: parentID,
		Sort:     beads.SortCreatedAsc,
	})
	if err != nil {
		// Children returns empty list (not error) when parent has no children,
		// so any error here is a real store failure — propagate it.
		return "", false, fmt.Errorf("listing children of %s: %w", parentID, err)
	}
	for _, b := range children {
		if b.Metadata != nil && b.Metadata["idempotency_key"] == key {
			return b.ID, true, nil
		}
	}
	return "", false, nil
}

func (a *convergenceStoreAdapter) findByKeyScan(key string) (string, bool, error) {
	all, err := a.store.List(beads.ListQuery{
		Metadata: map[string]string{"idempotency_key": key},
	})
	if err != nil {
		return "", false, err
	}
	for _, b := range all {
		if b.Metadata != nil && b.Metadata["idempotency_key"] == key {
			return b.ID, true, nil
		}
	}
	return "", false, nil
}

func (a *convergenceStoreAdapter) CountActiveConvergenceLoops(targetAgent string) (int, error) {
	// Use the in-memory index if populated.
	if a.indexReady.Load() {
		count := 0
		for _, target := range a.activeIndex {
			if target == targetAgent {
				count++
			}
		}
		return count, nil
	}
	// Fallback: full scan (before the index is populated, at startup or after a
	// reconcile that was cut short).
	all, err := a.store.List(beads.ListQuery{Type: "convergence"})
	if err != nil {
		return 0, err
	}
	count := 0
	for _, b := range all {
		if b.Metadata == nil {
			continue
		}
		state := b.Metadata[convergence.FieldState]
		target := b.Metadata[convergence.FieldTarget]
		if (state == convergence.StateActive || state == convergence.StateWaitingManual || state == convergence.StateWaitingTrigger) && target == targetAgent {
			count++
		}
	}
	return count, nil
}

func (a *convergenceStoreAdapter) CreateConvergenceBead(title string) (string, error) {
	b, err := a.store.Create(beads.Bead{
		Title:  title,
		Type:   "convergence",
		Status: "in_progress",
	})
	if err != nil {
		return "", err
	}
	return b.ID, nil
}

// beadToInfo converts a beads.Bead to convergence.BeadInfo.
func beadToInfo(b beads.Bead) convergence.BeadInfo {
	info := convergence.BeadInfo{
		ID:        b.ID,
		Status:    b.Status,
		ParentID:  b.ParentID,
		CreatedAt: b.CreatedAt,
	}
	if b.Metadata != nil {
		info.IdempotencyKey = b.Metadata["idempotency_key"]
		// Parse closed_at from metadata if present.
		if ca, ok := b.Metadata["closed_at"]; ok && ca != "" {
			if t, err := time.Parse(time.RFC3339Nano, ca); err == nil {
				info.ClosedAt = t
			}
		}
	}
	// If status is closed but no closed_at metadata, use CreatedAt as fallback
	// (duration will be zero, which is acceptable for v0).
	if b.Status == "closed" && info.ClosedAt.IsZero() {
		info.ClosedAt = b.CreatedAt
	}
	return info
}

// extractParentIDFromKey extracts the bead ID from an idempotency key
// of the form "converge:<bead-id>:iter:<N>".
func extractParentIDFromKey(key string) string {
	if !strings.HasPrefix(key, "converge:") {
		return ""
	}
	rest := key[len("converge:"):]
	idx := strings.Index(rest, ":iter:")
	if idx < 0 {
		return ""
	}
	return rest[:idx]
}

// convergenceEventEmitter wraps events.Recorder to implement convergence.EventEmitter.
type convergenceEventEmitter struct {
	rec events.Recorder
}

var _ convergence.EventEmitter = (*convergenceEventEmitter)(nil)

func (e *convergenceEventEmitter) Emit(eventType, eventID, beadID string, payload json.RawMessage, _ bool) {
	e.rec.Record(events.Event{
		Type:    eventType,
		Actor:   "convergence",
		Subject: beadID,
		Message: string(payload),
	})
	_ = eventID // used for deduplication by consumers, not the recorder
}
