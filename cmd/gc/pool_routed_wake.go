package main

import (
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/mail"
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
	holder       string
	retryToken   string
	stalls       int
	starts       atomic.Int32
	alerted      bool
	loggedNoMail bool
}

// The serial demand builder owns the map and collision state. An async
// reconciler only increments the start counter on the entry it received.
// Removing a claimed, withdrawn or rerouted ticket detaches any late result
// from a future route, while a live interlude preserves the count.
type poolSlotHistory map[poolRoute]*poolSlotRetry

type poolSlotAlert struct {
	route poolRoute
	retry *poolSlotRetry
}

// An explicit retry replaces the start counter, even after a sweep. In-flight
// starts keep the old counter. The route's collision and delivery history stay.
func (h poolSlotHistory) rearm(route poolRoute, token string) {
	old := h[route]
	if token == "" || (old != nil && old.retryToken == token) {
		return
	}
	next := &poolSlotRetry{retryToken: token}
	if old != nil {
		next.holder, next.stalls = old.holder, old.stalls
		next.alerted, next.loggedNoMail = old.alerted, old.loggedNoMail
	}
	h[route] = next
}

func (bp *agentBuildParams) indexPoolRoutes(work []beads.Bead, refs []string, partial bool) {
	// A targeted dispatcher tick or one-shot build cannot enforce a start
	// bound. Leave routed sleeper selection to the stateful controller.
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
	if !a.UsesCanonicalSingletonPoolIdentity() || a.Suspended || req.Tier != "new" || req.SessionBeadID != "" || req.WorkBeadID == "" {
		return poolRoute{}, false
	}
	key := storeScopedBeadKey{StoreRef: normalizeDemandStoreRef(req.WorkStoreRef), ID: req.WorkBeadID}
	route := poolRoute{a.QualifiedName(), key}
	return route, bp.poolRoutes[route]
}

// observePoolSlot tracks consecutive obstructions. Selection clears the
// streak, but only a cold start reported by the worker spends a retry.
func (bp *agentBuildParams) observePoolSlot(route poolRoute, holder string, stalled bool) {
	retry := bp.poolHistory[route]
	if retry == nil {
		retry = &poolSlotRetry{}
		bp.poolHistory[route] = retry
	}
	retry.holder = holder
	if !stalled {
		retry.stalls = 0
		return
	}
	retry.stalls++
	if !retry.alerted && (retry.stalls >= poolSlotRetryLimit || retry.starts.Load() >= poolSlotRetryLimit) {
		bp.poolSlotAlerts = append(bp.poolSlotAlerts, poolSlotAlert{route, retry})
	}
}

func (r DesiredStateResult) sendPoolSlotAlerts(provider mail.Provider, to string, stderr io.Writer) {
	for _, alert := range r.poolSlotAlerts {
		route, retry := alert.route, alert.retry
		if retry.alerted {
			continue
		}
		subject := fmt.Sprintf("Pool %s stalled on %s", route.template, route.work.ID)
		body := fmt.Sprintf("Pool %s cannot serve ticket %s (%s). Last session %s. Check the session hold, drain and claim diagnostics. "+
			"After repair, set %s to a new non-empty value on this ticket to retry without restarting the controller.",
			route.template, route.work.ID, route.work.StoreRef, retry.holder, beadmeta.PoolRetryMetadataKey)
		if provider == nil || strings.TrimSpace(to) == "" {
			if !retry.loggedNoMail {
				fmt.Fprintf(stderr, "%s: %s (no mail provider or [session] park_alert_to)\n", subject, body) //nolint:errcheck
				retry.loggedNoMail = true
			}
			continue
		}
		if _, err := provider.Send(workStartMailSender, to, subject, body); err != nil {
			fmt.Fprintf(stderr, "%s: alert to %s failed: %v\n", subject, to, err) //nolint:errcheck
			continue
		}
		retry.alerted = true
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
