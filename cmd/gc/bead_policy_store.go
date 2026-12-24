package main

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/coordclass"
	"github.com/gastownhall/gascity/internal/federation"
	"github.com/gastownhall/gascity/internal/session"
)

const (
	beadStorageHistory   = config.BeadStorageHistory
	beadStorageNoHistory = config.BeadStorageNoHistory
	beadStorageEphemeral = config.BeadStorageEphemeral

	beadPolicyWisp          = "wisp"
	beadPolicyWorkflow      = "workflow"
	beadPolicyOrderTracking = "order_tracking"
	beadPolicySession       = "session"
	beadPolicyWait          = "wait"
	beadPolicyNudge         = "nudge"
)

type beadPolicyStore struct {
	beads.Store
	cfg *config.City
}

type beadPolicyGraphStore struct {
	*beadPolicyStore
	applier beads.GraphApplyStore
}

var (
	_ beads.ConditionalAssignmentReleaser    = (*beadPolicyStore)(nil)
	_ beads.ConditionalWriterHandleProvider  = (*beadPolicyStore)(nil)
	_ beads.ConditionalWritesResolveTargeter = (*beadPolicyStore)(nil)
)

// ConditionalWritesResolveTarget declares the wrapped store as the
// conditional-writes resolution target. The policy layer shapes creation and
// reads; it does not intercept metadata writes (SetMetadata promotes from the
// embedded store), so fenced writes resolve against the inner store — without
// this declaration, interface embedding would hide the factory stamp and a
// require deployment would silently collapse to legacy writes through the
// wrapper. beadPolicyGraphStore inherits this via its embedded
// *beadPolicyStore.
func (s *beadPolicyStore) ConditionalWritesResolveTarget() beads.Store { return s.Store }

// ConditionalWriterHandle preserves the backing store's atomic-write capability
// for operations that require it independently of the optional rollout mode.
func (s *beadPolicyStore) ConditionalWriterHandle() (beads.ConditionalWriter, bool) {
	return beads.ConditionalWriterFor(s.Store)
}

var (
	_ beads.BatchDeleter      = (*beadPolicyStore)(nil)
	_ beads.BatchDeleter      = (*beadPolicyGraphStore)(nil)
	_ beads.DepMetadataReader = (*beadPolicyStore)(nil)
	_ beads.DepMetadataReader = (*beadPolicyGraphStore)(nil)
	_ beads.ReadOnlyGetter    = (*beadPolicyStore)(nil)
	_ beads.ReadOnlyGetter    = (*beadPolicyGraphStore)(nil)
	_ beads.ReadOnlyLister    = (*beadPolicyStore)(nil)
	_ beads.ReadOnlyLister    = (*beadPolicyGraphStore)(nil)
	_ beads.EphemeralLister   = (*beadPolicyStore)(nil)
	_ beads.EphemeralLister   = (*beadPolicyGraphStore)(nil)
)

func wrapStoreWithBeadPolicies(store beads.Store, cfg *config.City) beads.Store {
	if store == nil {
		return nil
	}
	policyStore := &beadPolicyStore{
		Store: store,
		cfg:   cfg,
	}
	if applier, ok := beads.GraphApplyFor(store); ok {
		return &beadPolicyGraphStore{
			beadPolicyStore: policyStore,
			applier:         applier,
		}
	}
	return policyStore
}

func unwrapBeadPolicyStore(store beads.Store) (beads.Store, *beadPolicyStore, bool) {
	switch s := store.(type) {
	case *beadPolicyGraphStore:
		return s.Store, s.beadPolicyStore, true
	case *beadPolicyStore:
		return s.Store, s, true
	default:
		return store, nil, false
	}
}

func (s *beadPolicyStore) Create(b beads.Bead) (beads.Bead, error) {
	labels, err := s.ownerLabelsForCreate(b)
	if err != nil {
		return beads.Bead{}, err
	}
	b.Labels = labels
	_, storage := s.policyForCreate(b)
	return createWithStoragePolicy(s.createTarget(coordclass.Classify(b)), b, storage)
}

// Tx hands the caller a transaction whose Create stamps the owner label like
// the store's own Create does: session beads, idempotency records and the
// like are created transactionally, and "every bead this city creates" has
// no transactional exception.
func (s *beadPolicyStore) Tx(commitMsg string, fn func(tx beads.Tx) error) error {
	owner := s.ownerLabel()
	if owner == "" || fn == nil {
		return s.Store.Tx(commitMsg, fn)
	}
	return s.Store.Tx(commitMsg, func(tx beads.Tx) error {
		return fn(&ownerStampingTx{Tx: tx, store: s, created: make(map[string][]string)})
	})
}

// ownerStampingTx is the transaction the policy wrapper hands out on a
// federated city: every other verb is the inner transaction's. It remembers
// what it created, because a parent created earlier in the same transaction
// is not yet visible through the outer store and its children must still
// inherit its lane. What it remembers is its own copy: the bead handed back
// belongs to the caller, who may edit it in place, and an edit to that copy
// must not move the lane a later child inherits.
type ownerStampingTx struct {
	beads.Tx
	store   *beadPolicyStore
	created map[string][]string
}

func (tx *ownerStampingTx) Create(b beads.Bead) (beads.Bead, error) {
	parentLabels, seen := tx.created[strings.TrimSpace(b.ParentID)]
	if !seen {
		var err error
		parentLabels, err = tx.store.ownerParentLabels(b.ParentID)
		if err != nil {
			return beads.Bead{}, err
		}
	}
	b.Labels = tx.store.ownerLabelsForCreateUnder(b, parentLabels)
	created, err := tx.Tx.Create(b)
	if err == nil && created.ID != "" {
		labels := created.Labels
		if len(labels) == 0 {
			labels = b.Labels
		}
		tx.created[created.ID] = slices.Clone(labels)
	}
	return created, err
}

// ownerLabelsForCreate applies the owner rule to one create: an owner on the
// bead wins, else its parent's (read through the wrapped store), else this
// city's. Reads the parent only on a federated city; a parent that cannot be
// read is that read's error, never an unowned parent.
func (s *beadPolicyStore) ownerLabelsForCreate(b beads.Bead) ([]string, error) {
	if s.ownerLabel() == "" {
		return b.Labels, nil
	}
	parentLabels, err := s.ownerParentLabels(b.ParentID)
	if err != nil {
		return nil, err
	}
	return s.ownerLabelsForCreateUnder(b, parentLabels), nil
}

// ownerLabelsForCreateUnder is ownerLabelsForCreate with the parent's labels
// already in hand.
func (s *beadPolicyStore) ownerLabelsForCreateUnder(b beads.Bead, parentLabels []string) []string {
	owner := s.ownerLabel()
	if owner == "" {
		return b.Labels
	}
	return federation.OwnerLabelForChild(b.Labels, parentLabels, owner)
}

// ownerParentLabels returns the labels of the bead a create names as parent
// — nil, and no error, when it names none — or the error that kept the
// parent from being read. The two are told apart on purpose, as BdStore's
// own read does: a failed read used to come back as "no owner", the wrapper
// stamped the creating city's label, and the backing store — reading the
// foreign parent successfully a moment later — took that label for an
// explicit override and switched its inheritance off, so a child of another
// city's bead became claimable by this one (gf-4c9 round 2, finding 1d).
// An unread parent is not an unowned one; the create aborts instead.
//
// The read goes through the wrapped store's LIVE handle, never its plain Get:
// a caching store answers Get from its cache, and a parent another process
// had moved to another city's lane since the prime came back with its stale
// owner, so the child was stamped into the wrong lane with the same effect —
// the backing store read the stamp as an explicit override and a foreign
// city's child became claimable here (gf-jr0 round 3, finding 1f). A plain
// store's live handle is its own Get, so nothing changes for one.
func (s *beadPolicyStore) ownerParentLabels(parentID string) ([]string, error) {
	parentID = strings.TrimSpace(parentID)
	if parentID == "" {
		return nil, nil
	}
	parent, err := beads.HandlesFor(s.Store).Live.Get(parentID)
	if err != nil {
		return nil, fmt.Errorf("reading parent %q for the owner label: %w", parentID, err)
	}
	return parent.Labels, nil
}

// ownerLabel is the owner:<identity> label a federated city stamps on every
// bead it creates (internal/federation), or "" when the city is not
// federated. Every store gc opens is wrapped here, so this is the one
// in-process door whatever backend serves the create.
func (s *beadPolicyStore) ownerLabel() string {
	if s.cfg == nil {
		return ""
	}
	label, _ := s.cfg.Federation.OwnerLabel()
	return label
}

// stampGraphPlanOwner returns plan with the owner label on every node that
// names no owner of its own. A graph apply is a bulk create — molecule roots,
// steps, control beads — so each node is stamped as a single create would be,
// under every parent relationship bd's graph apply accepts
// (beads.GraphPlanParents: parent_key, parent_id and an edge of type
// parent-child); a node whose parents sit in different lanes refuses the
// create. It works on a copy: the caller's plan stays theirs.
func (s *beadPolicyStore) stampGraphPlanOwner(plan *beads.GraphApplyPlan) (*beads.GraphApplyPlan, error) {
	owner := s.ownerLabel()
	if owner == "" || plan == nil {
		return plan, nil
	}
	authored := make([][]string, len(plan.Nodes))
	names := make([]string, len(plan.Nodes))
	for i, node := range plan.Nodes {
		authored[i], names[i] = node.Labels, node.Key
	}
	labels, _, err := beads.GraphPlanOwnerLabels(authored, beads.GraphPlanParents(plan), names, owner, s.ownerParentLabels)
	if err != nil {
		return nil, err
	}
	stamped := *plan
	stamped.Nodes = make([]beads.GraphApplyNode, len(plan.Nodes))
	for i, node := range plan.Nodes {
		node.Labels = labels[i]
		stamped.Nodes[i] = node
	}
	return &stamped, nil
}

func (s *beadPolicyStore) List(query beads.ListQuery) ([]beads.Bead, error) {
	query = expandPolicyReadTier(query)
	return s.Store.List(query)
}

// GetReadOnly forwards strict read-only single-bead lookup to backing stores
// that implement beads.ReadOnlyGetter.
func (s *beadPolicyStore) GetReadOnly(id string) (beads.Bead, error) {
	ro, ok := s.Store.(beads.ReadOnlyGetter)
	if !ok {
		return beads.Bead{}, beads.ErrReadOnlyUnsupported
	}
	return ro.GetReadOnly(id)
}

// ListReadOnly forwards strict read-only list queries after policy tier
// expansion to backing stores that implement beads.ReadOnlyLister.
func (s *beadPolicyStore) ListReadOnly(query beads.ListQuery) ([]beads.Bead, error) {
	ro, ok := s.Store.(beads.ReadOnlyLister)
	if !ok {
		return nil, beads.ErrReadOnlyUnsupported
	}
	return ro.ListReadOnly(expandPolicyReadTier(query))
}

// ListEphemeral forwards ephemeral-only list queries to backing stores that
// implement beads.EphemeralLister without expanding back into TierBoth.
func (s *beadPolicyStore) ListEphemeral(query beads.ListQuery) ([]beads.Bead, error) {
	lister, ok := s.Store.(beads.EphemeralLister)
	if !ok {
		return nil, beads.ErrEphemeralListUnsupported
	}
	return lister.ListEphemeral(query)
}

// BoundsListPages preserves the backing capability after policy tier expansion.
func (s *beadPolicyStore) BoundsListPages(query beads.ListQuery) bool {
	return beads.ReaderBoundsListPages(s.Store, expandPolicyReadTier(query))
}

// ListWithQueueContext preserves cancellation of queued backing reads.
func (s *beadPolicyStore) ListWithQueueContext(ctx context.Context, query beads.ListQuery) ([]beads.Bead, error) {
	return beads.ListWithQueueContext(ctx, s.Store, expandPolicyReadTier(query))
}

// ReadMetadataPathPage preserves bounded ownership reads and the policy's
// both-tier visibility through the production store wrapper.
func (s *beadPolicyStore) ReadMetadataPathPage(ctx context.Context, query beads.MetadataPathQuery) (beads.MetadataPathPage, error) {
	reader, ok := s.Store.(beads.MetadataPathPageReader)
	if !ok {
		return beads.MetadataPathPage{}, beads.ErrMetadataPathPagingUnsupported
	}
	query.IncludeEphemeral = true
	return reader.ReadMetadataPathPage(ctx, query)
}

func (s *beadPolicyStore) Ready(query ...beads.ReadyQuery) ([]beads.Bead, error) {
	return s.Store.Ready(expandPolicyReadyQuery(query...))
}

// ReadyContext preserves the policy-expanded read tier for deadline-sensitive
// Ready projections. Optional capabilities are hidden by the embedded Store
// interface, so forward explicitly just like Count.
func (s *beadPolicyStore) ReadyContext(ctx context.Context, query ...beads.ReadyQuery) ([]beads.Bead, error) {
	reader, ok := s.Store.(beads.ContextReadyReader)
	if !ok {
		return nil, fmt.Errorf("reading ready beads through policy store: %w", beads.ErrReadyContextUnsupported)
	}
	return reader.ReadyContext(ctx, expandPolicyReadyQuery(query...))
}

// DepMetadata forwards the inner store's edge-payload read. The policy layer
// shapes creation and reads by tier; it has nothing to say about what an edge
// carries, so the answer passes through untouched.
//
// Forwarded explicitly for the same reason as Count and ReadyContext — the
// embedded Store interface strips optional capabilities — but the stakes here
// are higher than a fallback: a caller that refuses on uncertainty, as the
// infra-class migration does, would read the wrapper as UNABLE TO ANSWER and
// refuse a city whose leaf store answers fine. An inner store without the read
// gets an error rather than ("", false, nil), because "cannot be asked" and
// "carries nothing" are different answers and collapsing them is what let the
// migration drop edge payloads silently.
func (s *beadPolicyStore) DepMetadata(issueID, dependsOnID string) (string, bool, error) {
	reader, ok := s.Store.(beads.DepMetadataReader)
	if !ok {
		return "", false, fmt.Errorf("reading dependency metadata %s -> %s: policy-wrapped store %T exposes no edge-payload read", issueID, dependsOnID, s.Store)
	}
	return reader.DepMetadata(issueID, dependsOnID)
}

// Count implements beads.Counter with the same read-tier expansion as List.
// The embedded Store interface does not promote optional capabilities, so
// the delegation must be explicit. Inner stores without a Counter report
// ErrCountUnsupported, signaling callers to fall back to List.
func (s *beadPolicyStore) Count(ctx context.Context, query beads.ListQuery, excludeTypes ...string) (int, error) {
	counter, ok := s.Store.(beads.Counter)
	if !ok {
		return 0, fmt.Errorf("counting beads: policy-wrapped store: %w", beads.ErrCountUnsupported)
	}
	return counter.Count(ctx, expandPolicyReadTier(query), excludeTypes...)
}

// DeleteBatch implements beads.BatchDeleter by forwarding to the wrapped store
// when it supports batched deletion. Like Count, this delegation must be
// explicit: the embedded Store interface does not promote optional
// capabilities, so a policy-wrapped caching/bd store would otherwise hide
// BatchDeleter and force the wisp-GC closure teardown back onto the per-bead
// subprocess path. Inner stores without BatchDeleter report
// ErrBatchDeleteUnsupported, signaling callers to fall back to per-bead delete.
// beadPolicyGraphStore embeds *beadPolicyStore, so it forwards through this too.
func (s *beadPolicyStore) DeleteBatch(ids []string) error {
	deleter, ok := s.Store.(beads.BatchDeleter)
	if !ok {
		return beads.ErrBatchDeleteUnsupported
	}
	return deleter.DeleteBatch(ids)
}

// GetExactBatch forwards the exact batch read to the wrapped store. The policy
// layer shapes creation and listing, not exact reads by id.
func (s *beadPolicyStore) GetExactBatch(ids []string) (map[string]beads.Bead, []string, error) {
	getter, ok := s.Store.(beads.ExactBatchGetter)
	if !ok {
		return nil, nil, beads.ErrExactBatchGetUnsupported
	}
	return getter.GetExactBatch(ids)
}

var (
	_ beads.ExactBatchGetter = (*beadPolicyStore)(nil)
	_ beads.ExactBatchGetter = (*beadPolicyGraphStore)(nil)
)

var (
	_ beads.RowWitness = (*beadPolicyStore)(nil)
	_ beads.RowWitness = (*beadPolicyGraphStore)(nil)
)

// SawRows implements beads.RowWitness by forwarding to the wrapped store. Like
// Count and DeleteBatch, the delegation must be explicit, and here the cost of
// omitting it is silent rather than loud: an absent optional capability reads
// to a caller as "this store cannot witness itself", which is a supported
// state. The store-health row count would keep certifying a zero it has the
// evidence to refuse, on every controller-opened city, because both the store
// opener and wrapWithCachingStore hand the API server its city store through
// this wrapper. Inner stores that cannot witness themselves report no
// evidence, which leaves the caller on its prior behavior rather than
// refusing a count. beadPolicyGraphStore embeds *beadPolicyStore, so it
// forwards through this too.
func (s *beadPolicyStore) SawRows() bool {
	witness, ok := s.Store.(beads.RowWitness)
	return ok && witness.SawRows()
}

func (s *beadPolicyStore) Handles() beads.StoreHandles {
	handles := beads.HandlesFor(s.Store)
	handles.Cached = beadPolicyCachedReader{CachedReader: handles.Cached}
	handles.Live = beadPolicyLiveReader{LiveReader: handles.Live}
	handles.Writer = s
	return handles
}

type beadPolicyCachedReader struct {
	beads.CachedReader
}

func (r beadPolicyCachedReader) List(query beads.ListQuery) ([]beads.Bead, error) {
	return r.CachedReader.List(expandPolicyReadTier(query))
}

func (r beadPolicyCachedReader) Ready(query ...beads.ReadyQuery) ([]beads.Bead, error) {
	return r.CachedReader.Ready(expandPolicyReadyQuery(query...))
}

type beadPolicyLiveReader struct {
	beads.LiveReader
}

func (r beadPolicyLiveReader) List(query beads.ListQuery) ([]beads.Bead, error) {
	return r.LiveReader.List(expandPolicyReadTier(query))
}

// BoundsListPages preserves exact pages through the policy-aware live reader.
func (r beadPolicyLiveReader) BoundsListPages(query beads.ListQuery) bool {
	return beads.ReaderBoundsListPages(r.LiveReader, expandPolicyReadTier(query))
}

// ListWithQueueContext preserves queue cancellation and policy tier expansion.
func (r beadPolicyLiveReader) ListWithQueueContext(ctx context.Context, query beads.ListQuery) ([]beads.Bead, error) {
	return beads.ListWithQueueContext(ctx, r.LiveReader, expandPolicyReadTier(query))
}

func (r beadPolicyLiveReader) Ready(query ...beads.ReadyQuery) ([]beads.Bead, error) {
	return r.LiveReader.Ready(expandPolicyReadyQuery(query...))
}

func (s *beadPolicyStore) Children(parentID string, opts ...beads.QueryOpt) ([]beads.Bead, error) {
	return s.List(beads.ListQuery{
		ParentID:      parentID,
		IncludeClosed: beads.HasOpt(opts, beads.IncludeClosed),
		Sort:          beads.SortCreatedAsc,
		TierMode:      policyTierFromOpts(opts),
	})
}

func (s *beadPolicyStore) ListByLabel(label string, limit int, opts ...beads.QueryOpt) ([]beads.Bead, error) {
	return s.List(beads.ListQuery{
		Label:         label,
		Limit:         limit,
		IncludeClosed: beads.HasOpt(opts, beads.IncludeClosed),
		TierMode:      policyTierFromOpts(opts),
	})
}

func (s *beadPolicyStore) ListByAssignee(assignee, status string, limit int) ([]beads.Bead, error) {
	return s.List(beads.ListQuery{
		Assignee: assignee,
		Status:   status,
		Limit:    limit,
		TierMode: beads.TierBoth,
	})
}

func (s *beadPolicyStore) ListByMetadata(filters map[string]string, limit int, opts ...beads.QueryOpt) ([]beads.Bead, error) {
	return s.List(beads.ListQuery{
		Metadata:      filters,
		Limit:         limit,
		IncludeClosed: beads.HasOpt(opts, beads.IncludeClosed),
		TierMode:      policyTierFromOpts(opts),
	})
}

func (s *beadPolicyStore) ListOpen(status ...string) ([]beads.Bead, error) {
	wantStatus := "open"
	if len(status) > 0 && strings.TrimSpace(status[0]) != "" {
		wantStatus = status[0]
	}
	return s.List(beads.ListQuery{
		Status:    wantStatus,
		AllowScan: true,
		TierMode:  beads.TierBoth,
	})
}

func (s *beadPolicyStore) ReleaseIfCurrent(id, expectedAssignee string) (bool, error) {
	releaser, ok := s.Store.(beads.ConditionalAssignmentReleaser)
	if !ok {
		return false, beads.ErrConditionalReleaseUnsupported
	}
	return releaser.ReleaseIfCurrent(id, expectedAssignee)
}

func (s *beadPolicyStore) policyForCreate(b beads.Bead) (string, string) {
	if rootID := strings.TrimSpace(b.Metadata[beadmeta.RootBeadIDMetadataKey]); rootID != "" {
		root, err := s.createTarget(coordclass.ClassGraph).Get(rootID)
		if err == nil && policyNameForBead(root) == beadPolicyWisp {
			return beadPolicyWisp, storageFromPersistedWispRoot(root)
		}
	}
	policyName := policyNameForBead(b)
	if policyName == "" {
		return "", ""
	}
	return policyName, effectiveBeadStorage(s.cfg, policyName)
}

func storageFromPersistedWispRoot(root beads.Bead) string {
	switch {
	case root.Ephemeral:
		return beadStorageEphemeral
	case root.NoHistory:
		return beadStorageNoHistory
	default:
		return beadStorageHistory
	}
}

func (s *beadPolicyGraphStore) ApplyGraphPlan(ctx context.Context, plan *beads.GraphApplyPlan) (*beads.GraphApplyResult, error) {
	plan, err := s.stampGraphPlanOwner(plan)
	if err != nil {
		return nil, err
	}
	if plan == nil {
		return s.graphApplierFor(coordclass.ClassWork).ApplyGraphPlan(ctx, plan)
	}
	applier := s.graphApplierFor(coordclass.ClassifyGraphPlan(plan))
	policyName := policyNameForGraphPlan(plan)
	if policyName == "" {
		return applier.ApplyGraphPlan(ctx, plan)
	}
	storage := effectiveBeadStorage(s.cfg, policyName)
	if storageApplier, ok := applier.(beads.StorageGraphApplyStore); ok {
		return storageApplier.ApplyGraphPlanWithStorage(ctx, plan, beadStorageClass(storage))
	}
	return applier.ApplyGraphPlan(ctx, plan)
}

// policyNameForGraphPlan returns the storage-tier policy name for a graph-apply
// plan: wisp if any node looks like a wisp, then workflow if any node looks like
// a workflow, else "" (default work, no storage policy). This is the fine-grained
// tier classifier, kept local to cmd/gc and distinct from coordclass.Classify,
// which decides only store routing. It is the verbatim pre-lift classifier.
func policyNameForGraphPlan(plan *beads.GraphApplyPlan) string {
	for _, node := range plan.Nodes {
		if isWispPolicyMetadata(node.Metadata) || hasBeadLabel(node.Labels, "gc:wisp") || hasBeadLabel(node.Labels, "wisp") {
			return beadPolicyWisp
		}
	}
	for _, node := range plan.Nodes {
		if isWorkflowPolicyMetadata(node.Metadata) || isWorkflowPolicyMetadata(node.MetadataRefs) {
			return beadPolicyWorkflow
		}
	}
	return ""
}

// policyNameForBead returns the storage-tier policy name for a bead, in the same
// precedence the pre-lift classifier used (wisp -> order_tracking -> session ->
// wait -> nudge -> workflow -> ""). This is the fine-grained tier classifier,
// kept local to cmd/gc and distinct from coordclass.Classify, which decides only
// store routing: the tier mapping (effectiveBeadStorage / defaultBeadStorage) is
// keyed on these names, not on the coordination class.
func policyNameForBead(b beads.Bead) string {
	switch {
	case isWispPolicyMetadata(b.Metadata) || b.Type == "wisp" || hasBeadLabel(b.Labels, "gc:wisp") || hasBeadLabel(b.Labels, "wisp"):
		return beadPolicyWisp
	case hasBeadLabel(b.Labels, labelOrderTracking):
		return beadPolicyOrderTracking
	case hasBeadLabel(b.Labels, session.LabelSession) || b.Type == session.BeadType:
		return beadPolicySession
	case hasBeadLabel(b.Labels, session.WaitBeadLabel):
		return beadPolicyWait
	case hasBeadLabel(b.Labels, nudgeBeadLabel):
		return beadPolicyNudge
	case isWorkflowPolicyMetadata(b.Metadata):
		return beadPolicyWorkflow
	default:
		return ""
	}
}

func isWispPolicyMetadata(metadata map[string]string) bool {
	return metadata[beadmeta.KindMetadataKey] == beadmeta.KindWisp
}

func isWorkflowPolicyMetadata(metadata map[string]string) bool {
	if metadata == nil {
		return false
	}
	return metadata[beadmeta.KindMetadataKey] == beadmeta.KindWorkflow ||
		metadata[beadmeta.FormulaContractMetadataKey] == beadmeta.FormulaContractGraphV2 ||
		strings.TrimSpace(metadata[beadmeta.RootBeadIDMetadataKey]) != ""
}

func hasBeadLabel(labels []string, label string) bool {
	for _, l := range labels {
		if l == label {
			return true
		}
	}
	return false
}

func effectiveBeadStorage(cfg *config.City, policyName string) string {
	if cfg != nil {
		if policy, ok := cfg.Beads.Policies[policyName]; ok {
			if storage := normalizeBeadStorage(policy.Storage); storage != "" {
				if config.ValidBeadPolicyStorage(storage) && compatibleBeadPolicyStorage(cfg.Beads, policyName, storage) {
					return storage
				}
				return defaultBeadStorage(cfg.Beads, policyName)
			}
		}
		return defaultBeadStorage(cfg.Beads, policyName)
	}
	return defaultBeadStorage(config.BeadsConfig{}, policyName)
}

func defaultBeadStorage(beadsCfg config.BeadsConfig, policyName string) string {
	if beadsCfg.UsesBD105ReadySemantics() {
		switch policyName {
		case beadPolicyWisp:
			return beadStorageEphemeral
		case beadPolicyWorkflow:
			return beadStorageNoHistory
		case beadPolicySession, beadPolicyWait, beadPolicyNudge, beadPolicyOrderTracking:
			return beadStorageNoHistory
		default:
			return ""
		}
	}
	switch policyName {
	case beadPolicySession, beadPolicyWait, beadPolicyNudge, beadPolicyOrderTracking:
		return beadStorageNoHistory
	case beadPolicyWisp, beadPolicyWorkflow:
		return beadStorageHistory
	default:
		return ""
	}
}

func compatibleBeadPolicyStorage(beadsCfg config.BeadsConfig, policyName, storage string) bool {
	if beadsCfg.UsesBD105ReadySemantics() {
		switch policyName {
		case beadPolicyWisp:
			return storage == beadStorageEphemeral || storage == beadStorageNoHistory || storage == beadStorageHistory
		case beadPolicyWorkflow:
			return storage == beadStorageNoHistory || storage == beadStorageHistory
		case beadPolicySession, beadPolicyWait, beadPolicyNudge, beadPolicyOrderTracking:
			return storage == beadStorageNoHistory || storage == beadStorageHistory
		default:
			return true
		}
	}
	switch policyName {
	case beadPolicyWisp, beadPolicyWorkflow:
		return storage == beadStorageHistory
	case beadPolicySession, beadPolicyWait, beadPolicyNudge, beadPolicyOrderTracking:
		return storage == beadStorageNoHistory || storage == beadStorageHistory
	default:
		return true
	}
}

func normalizeBeadStorage(storage string) string {
	return config.NormalizeBeadPolicyStorage(storage)
}

func createWithStoragePolicy(store beads.Store, b beads.Bead, storage string) (beads.Bead, error) {
	if storage == "" {
		return store.Create(b)
	}
	if storageStore, ok := store.(beads.StorageCreateStore); ok {
		return storageStore.CreateWithStorage(b, beadStorageClass(storage))
	}
	return store.Create(applyBeadStorage(b, storage))
}

func beadStorageClass(storage string) beads.StorageClass {
	switch normalizeBeadStorage(storage) {
	case beadStorageEphemeral:
		return beads.StorageEphemeral
	case beadStorageNoHistory:
		return beads.StorageNoHistory
	case beadStorageHistory:
		return beads.StorageHistory
	default:
		return beads.StorageDefault
	}
}

func applyBeadStorage(b beads.Bead, storage string) beads.Bead {
	switch beadStorageClass(storage) {
	case beads.StorageEphemeral:
		b.Ephemeral = true
		b.NoHistory = false
	case beads.StorageNoHistory:
		b.Ephemeral = false
		b.NoHistory = true
	case beads.StorageHistory:
		b.Ephemeral = false
		b.NoHistory = false
	}
	return b
}

func expandPolicyReadTier(query beads.ListQuery) beads.ListQuery {
	if query.TierMode == beads.TierIssues {
		query.TierMode = beads.TierBoth
	}
	return query
}

func expandPolicyReadyQuery(query ...beads.ReadyQuery) beads.ReadyQuery {
	q := beads.ReadyQuery{}
	if len(query) > 0 {
		q = query[0]
	}
	if q.TierMode == beads.TierIssues {
		q.TierMode = beads.TierBoth
	}
	return q
}

func policyTierFromOpts(opts []beads.QueryOpt) beads.TierMode {
	tier := beads.TierModeFromOpts(opts)
	if tier == beads.TierIssues {
		return beads.TierBoth
	}
	return tier
}
