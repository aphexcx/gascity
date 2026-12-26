package main

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/mail"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/session"
)

type poolRoute struct {
	template string
	work     storeScopedBeadKey
}

// Alert on the third consecutive name collision or when refusing another
// cold start after three unclaimed starts, even across replacement holders.
// Selecting a holder that cannot start this tick costs nothing.
const poolSlotRetryLimit = 3

type poolSlotRetry struct {
	holder     string
	retryToken string
	stalls     int
	starts     atomic.Int32
	// A late start ends the stall even if its budget has been rearmed.
	// Share this signal across budgets for the lifetime of the route.
	started  *atomic.Bool
	delivery poolSlotDelivery
}

// One stall lasts until an accepted start. A changed token alone cannot
// distinguish a repaired lane from a holder that is still blocked.
type poolSlotDelivery struct {
	key          string
	delivered    bool
	loggedNoMail bool
}

// The serial demand builder owns the map and collision state. An async
// reconciler signals a start and charges the budget it received.
// Removing a claimed, withdrawn or rerouted ticket detaches any late result
// from a future route, while a live interlude preserves the count.
type poolSlotHistory map[poolRoute]*poolSlotRetry

type poolSlotAlert struct {
	route poolRoute
	retry *poolSlotRetry
}

// An explicit retry replaces the start counter, even after a sweep. In-flight
// starts keep the old counter. Clearing the token leaves the last value in
// force. Each different non-empty value grants a full budget, even mid-retry.
func (h poolSlotHistory) rearm(route poolRoute, token string) {
	old := h[route]
	if token == "" || (old != nil && old.retryToken == token) {
		return
	}
	if old == nil {
		h[route] = &poolSlotRetry{retryToken: token, started: new(atomic.Bool)}
		return
	}
	h[route] = &poolSlotRetry{
		retryToken: token, holder: old.holder, stalls: old.stalls,
		started: old.started, delivery: old.delivery,
	}
}

func (bp *agentBuildParams) indexPoolRoutes(work []beads.Bead, refs []string, partial bool) {
	// One-shot builds cannot enforce a start bound. Leave routed sleeper
	// selection to the stateful controller.
	if bp.poolHistory == nil {
		return
	}
	bp.poolRoutes = make(map[poolRoute]bool)
	for i, b := range work {
		template := strings.TrimSpace(b.Metadata[beadmeta.RoutedToMetadataKey])
		if b.Status != "open" || b.Assignee != "" || template == "" || i >= len(refs) {
			continue
		}
		key := storeScopedBeadKey{StoreRef: normalizeDemandStoreRef(refs[i]), ID: b.ID}
		route := poolRoute{template, key}
		bp.poolRoutes[route] = true
		bp.poolHistory.rearm(route, strings.TrimSpace(b.Metadata[beadmeta.PoolRetryMetadataKey]))
	}
	if !partial {
		for route := range bp.poolHistory {
			if !bp.poolRoutes[route] {
				delete(bp.poolHistory, route)
			}
		}
	}
}

func (bp *agentBuildParams) canonicalPoolRoute(a *config.Agent, req SessionRequest) (poolRoute, bool) {
	if !a.UsesCanonicalSingletonPoolIdentity() || a.Suspended || req.Tier != "new" || req.WorkBeadID == "" {
		return poolRoute{}, false
	}
	key := storeScopedBeadKey{StoreRef: normalizeDemandStoreRef(req.WorkStoreRef), ID: req.WorkBeadID}
	route := poolRoute{a.QualifiedName(), key}
	if req.SessionBeadID != "" {
		// The allocator can rebind a deferred create when its ticket leaves
		// demand. The request already carries the new ticket and store,
		// while the session snapshot can still name the previous trigger.
		info, ok := bp.sessionBeads.FindInfoByID(req.SessionBeadID)
		// A drain removes demand, but cannot exempt an already allocated
		// create that still carries its claim from the start limit.
		drainedClaim := isDrainedSessionInfo(info) && info.PendingCreateClaim
		if !ok || (!poolSessionConsumesNewDemandInfo(info) && !drainedClaim) {
			return poolRoute{}, false
		}
	}
	return route, bp.poolRoutes[route]
}

// A pending state alone says nothing about whether the holder can still
// finish claiming. Only the same running holder may use a spent route.
func (bp *agentBuildParams) checkSpentPoolRoute(a *config.Agent, route poolRoute, retry *poolSlotRetry, preferred *session.Info) error {
	holder, ok := bp.sessionBeads.FindInfoByID(retry.holder)
	if ok && poolSessionIsLiveInfo(holder) && (preferred == nil || preferred.ID == holder.ID) {
		running, err := poolSessionBeadRuntimeRunningInfo(holder, bp.sp, config.AgentProcessNames(bp.city, *a, bp.lookPath))
		if err != nil && !errors.Is(err, runtime.ErrSessionNotFound) {
			return fmt.Errorf("checking runtime of pool %q session %s: %w", route.template, holder.ID, err)
		}
		if err == nil && running {
			return nil
		}
	}
	bp.observePoolSlot(route, retry.holder, true)
	if preferred != nil && preferred.PendingCreateClaim && pendingCreateQueuedOrCreatingState(preferred.MetadataState) &&
		strings.TrimSpace(preferred.LastWokeAt) == "" && !bp.poolScaleCheckPartialTemplates[route.template] &&
		!sessionBeadHasAssignedWorkByAnyIdentityInfo(bp.assignedWorkBeads, *preferred) {
		if bp.refusedPoolCreates == nil {
			bp.refusedPoolCreates = make(refusedPoolCreates)
		}
		bp.refusedPoolCreates[preferred.ID] = poolCreateFromInfo(*preferred)
	}
	return fmt.Errorf("pool %q session %s failed to claim %s after %d cold runtime starts", route.template, retry.holder, route.work.ID, retry.starts.Load())
}

// Refresh can rebind a queued session or begin a new create episode
// without changing the runtime generation. Refuse only the observed one.
type refusedPoolCreates map[string]poolCreate

type poolCreate struct {
	lease     session.PendingCreateLease
	startedAt string
	trigger   storeScopedBeadKey
}

func poolCreateFromInfo(info session.Info) poolCreate {
	return poolCreate{
		lease:     session.LeaseFromInfo(info),
		startedAt: info.PendingCreateStartedAt,
		trigger:   storeScopedBeadKey{StoreRef: info.TriggerBeadStoreRef, ID: info.TriggerBeadID},
	}
}

func (r refusedPoolCreates) matches(info session.Info) bool {
	create, ok := r[info.ID]
	return ok && create == poolCreateFromInfo(info) && strings.TrimSpace(info.LastWokeAt) == ""
}

func withRefusedPoolCreates(refused refusedPoolCreates) startExecutionOption {
	return func(opts *startExecutionOptions) {
		opts.refusedPoolCreates = refused
	}
}

// A concrete resume reserves the only seat even when the assignment is
// blocked. Report the waiting route separately from a runtime name collision.
func (bp *agentBuildParams) reportRoutedPoolWait(a *config.Agent, state PoolDesiredState, demand scaleCheckDemand, stderr io.Writer) {
	if !a.UsesCanonicalSingletonPoolIdentity() || len(demand.WorkBeadIDs) == 0 {
		return
	}
	for _, req := range state.Requests {
		if req.Tier != "resume" || req.WorkBeadID == "" {
			continue
		}
		info, ok := bp.sessionBeads.FindInfoByID(req.SessionBeadID)
		if !ok || !isPoolManagedSessionInfo(info) || !routedPoolSleepFreeable(info) {
			continue
		}
		for _, id := range demand.WorkBeadIDs {
			key := storeScopedBeadKey{StoreRef: normalizeDemandStoreRef(demand.StoreRefs[id]), ID: id}
			if bp.poolRoutes[poolRoute{state.Template, key}] {
				fmt.Fprintf(stderr, "pool %q: ticket %s waiting, sleeping session %s still owns %s\n", state.Template, id, info.ID, req.WorkBeadID) //nolint:errcheck
				return
			}
		}
	}
}

// observePoolSlot tracks consecutive obstructions. Selection clears the
// streak, but only a cold start reported by the worker spends a retry.
func (bp *agentBuildParams) observePoolSlot(route poolRoute, holder string, stalled bool) {
	retry := bp.poolHistory[route]
	if retry == nil {
		retry = &poolSlotRetry{started: new(atomic.Bool)}
		bp.poolHistory[route] = retry
	}
	retry.holder = holder
	// The worker signals before incrementing. Read in reverse order so
	// a start counted here cannot reset this alert on the next build.
	starts := retry.starts.Load()
	if retry.started.Swap(false) {
		retry.stalls = 0
		retry.delivery = poolSlotDelivery{}
	}
	if !stalled {
		retry.stalls = 0
		return
	}
	retry.stalls++
	if retry.stalls < poolSlotRetryLimit && starts < poolSlotRetryLimit {
		return
	}
	if !retry.delivery.delivered {
		bp.poolSlotAlerts = append(bp.poolSlotAlerts, poolSlotAlert{route, retry})
	}
}

func (r DesiredStateResult) sendPoolSlotAlerts(provider mail.Provider, to string, stderr io.Writer) {
	for _, alert := range r.poolSlotAlerts {
		route, retry := alert.route, alert.retry
		delivery := &retry.delivery
		if delivery.delivered {
			continue
		}
		subject := fmt.Sprintf("Pool %s stalled on %s", route.template, route.work.ID)
		body := fmt.Sprintf("Pool %s cannot serve ticket %s (%s). Last session %s. Check the session hold, drain and claim diagnostics. "+
			"After repair, set %s on this ticket. Each different non-empty value allows three more starts, even before the limit. "+
			"Use a different value each time. Simply clearing the field does not reset it, and editing a later ticket does not release this one.",
			route.template, route.work.ID, route.work.StoreRef, retry.holder, beadmeta.PoolRetryMetadataKey)
		if provider == nil || strings.TrimSpace(to) == "" {
			if !delivery.loggedNoMail {
				fmt.Fprintf(stderr, "%s: %s (no mail provider or [session] park_alert_to)\n", subject, body) //nolint:errcheck
				delivery.loggedNoMail = true
			}
			continue
		}
		var err error
		if sender, ok := provider.(mail.DedupSender); ok {
			// Keep this key through ambiguous send failures, including a
			// store commit whose acknowledgement never reached the caller.
			if delivery.key == "" {
				delivery.key = "pool-stall:" + rand.Text()
			}
			_, _, err = sender.SendDedupedIncludingArchived(workStartMailSender, to, subject, body, delivery.key)
		} else {
			_, err = provider.Send(workStartMailSender, to, subject, body)
		}
		if err != nil {
			fmt.Fprintf(stderr, "%s: alert to %s failed: %v\n", subject, to, err) //nolint:errcheck
			continue
		}
		delivery.delivered = true
	}
}

// A terminal drain can retain an older sleep reason. A deliberate hold
// on that row still wins, just as it does on the asleep projection.
func routedPoolSleepFreeable(info session.Info) bool {
	if info.MetadataState == string(session.StateDrained) && strings.TrimSpace(info.SleepReason) != "" {
		info.MetadataState = string(session.StateAsleep)
	}
	return isPoolSessionSlotFreeableInfo(info)
}

// Only reclaim the pool's own stopped holder. Never adopt a foreign store's
// occupant, choose between competing holders, or bypass normal ownership gates.
func (bp *agentBuildParams) routedPoolSleeper(a *config.Agent, now time.Time, used map[string]bool) (session.Info, bool) {
	template := a.QualifiedName()
	var holder session.Info
	for _, info := range freshPoolOccupancyInfos(bp) {
		if isFailedCreateSessionInfo(info) || !infoIdentifiesAsCanonical(info, template) {
			continue
		}
		if holder.ID != "" {
			return session.Info{}, false
		}
		holder = info
	}
	if holder.ID == "" {
		return session.Info{}, false
	}
	info, ok := bp.sessionBeads.FindInfoByID(holder.ID)
	// Check the original row before sync projects the selected template's
	// identity and dependency flags onto it.
	if !ok || !isPoolManagedSessionInfo(info) || !routedPoolSleepFreeable(info) ||
		info.DependencyOnly || strings.TrimSpace(info.ConfiguredNamedIdentity) != "" ||
		strings.TrimSpace(info.SessionNameMetadata) == "" || info.SleepIntent != "" ||
		info.WaitHold != "" || metadataTimeInFuture(info.HeldUntil, now) || metadataTimeInFuture(info.QuarantinedUntil, now) ||
		staleNonExpandingPoolSessionBeadInfo(a, info) || !poolSessionReusable(bp, a, template, info, used, true) {
		return session.Info{}, false
	}
	return info, true
}
