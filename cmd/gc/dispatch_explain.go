package main

import (
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/beadmeta"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
)

const (
	// dispatchAtMetadataKey is the RFC3339 timestamp recorded when a ticket is
	// dispatched under [dispatch] confirm = "on". Tickets slung before T2 omit
	// it; explainDispatch falls back to UpdatedAt/CreatedAt and marks the age
	// approximate ("about").
	dispatchAtMetadataKey = beadmeta.DispatchAtMetadataKey
)

type dispatchReason string

const (
	dispatchReasonClaimed               dispatchReason = "claimed"
	dispatchReasonLaneAsleep            dispatchReason = "lane_asleep"
	dispatchReasonLaneHeld              dispatchReason = "lane_held"
	dispatchReasonLaneBusy              dispatchReason = "lane_busy"
	dispatchReasonPoolFull              dispatchReason = "pool_full"
	dispatchReasonGroupPicked           dispatchReason = "group_picked"
	dispatchReasonNotReady              dispatchReason = "not_ready"
	dispatchReasonAssigned              dispatchReason = "assigned"
	dispatchReasonAlreadyRouted         dispatchReason = "already_routed"
	dispatchReasonWorkspaceBound        dispatchReason = "workspace_bound"
	dispatchReasonSessionStartedNoClaim dispatchReason = "session_started_no_claim"
	dispatchReasonStartFailed           dispatchReason = "start_failed"
	dispatchReasonControllerUnreachable dispatchReason = "controller_unreachable"
	dispatchReasonHolderGone            dispatchReason = "holder_gone"
	dispatchReasonHolderStarting        dispatchReason = "holder_starting"
	dispatchReasonHolderUnsettled       dispatchReason = "holder_unsettled"
)

// dispatchExplainInput holds the read-only inputs for explainDispatch.
// Callers scanning many tickets (gc dispatch status, gc dispatch tick, a lane
// group's pick) preload what they read to avoid redundant list queries.
type dispatchExplainInput struct {
	Bead         beads.Bead
	Now          time.Time
	Cfg          *config.City
	CityPath     string
	SessionStore beads.Store
	WorkStore    beads.Store
	RigStores    map[string]beads.Store

	// Optional preloaded snapshots.
	Sessions []sessionpkg.Info // SessionStore's own
	Scanned  []dispatchSession // in place of Sessions: the open sessions of every store the check read (explainDispatch fills it)
	WorkByID map[string]beads.Bead
	Work     []dispatchWorkLeg // every store of tickets the check read, WorkStore's among them
	Unread   []string          // the scopes whose store the check did not read

	UnreadSessions []string // those of them that failed, so a session may be missing for it

	// Running asks the runtime whether a session is running, and whether that is
	// known. The sling has nothing to ask with and leaves it nil.
	Running func(sessionpkg.Info) (running, known bool)

	// Optional sling-call context.
	BeforeRoute     bool // the sling asks before it writes the route
	TargetOverride  string
	Force           bool
	Reassign        bool
	PokeErr         error
	AlreadyRouted   bool
	AssigneeCleared bool
	WakeRequested   bool
	GroupName       string
	GroupMembers    []string
}

// dispatchExplanation is the single shared explanation returned by
// explainDispatch for sling (T2), gc dispatch status, gc dispatch tick, and
// gc doctor's pool-idle-routed-work check.
type dispatchExplanation struct {
	BeadID        string
	Target        string
	Reason        dispatchReason
	Line          string
	ExitCode      int
	Action        string
	SessionID     string
	Incarnation   string
	Behind        string
	BehindSince   string
	AgeSeconds    int64
	AgeApprox     bool
	DispatchedAt  time.Time
	Queued        bool
	Unread        bool // it rests on something a store that could not be read may know better
	IdleInstances []string
}

func dispatchExplainConfirmEnabled(in dispatchExplainInput) bool {
	return in.Cfg != nil && in.Cfg.Dispatch.ConfirmEnabled()
}

// explainDispatch inspects a routed ticket and its target lane's session rows
// and returns one canonical reason, human-readable line, exit code, and
// structured metadata. It performs read-only lookups only.
func explainDispatch(in dispatchExplainInput) dispatchExplanation {
	confirmEnabled := dispatchExplainConfirmEnabled(in)
	now := in.Now.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}
	b := in.Bead
	target := dispatchRouteOf(b)
	if confirmEnabled {
		if override := strings.TrimSpace(in.TargetOverride); override != "" {
			target = override
		}
	}
	dispatchedAt, ageApprox := dispatchReferenceTime(b)
	ageSeconds := dispatchAgeSeconds(now, dispatchedAt)

	base := dispatchExplanation{
		BeadID:       b.ID,
		Target:       target,
		AgeSeconds:   ageSeconds,
		AgeApprox:    ageApprox,
		DispatchedAt: dispatchedAt,
	}

	// Row 13: Controller did not answer the poke.
	if in.PokeErr != nil {
		base.Reason = dispatchReasonControllerUnreachable
		base.Line = fmt.Sprintf("routed; the controller did not answer the poke: %v", in.PokeErr)
		base.ExitCode = 3
		base.Action = "check controller"
		return base
	}

	sessions := loadDispatchSessions(in)
	in.Scanned = sessions

	// Row 6: Slung to a group; pick the first member lane with no live claim.
	if in.GroupName != "" && len(in.GroupMembers) > 0 {
		var picked string
		var busyParts []string
		for _, member := range in.GroupMembers {
			if heldID, busy := dispatchLaneBusyClaim(in, sessions, member); busy {
				busyParts = append(busyParts, fmt.Sprintf("%s holds %s", member, heldID))
				continue
			}
			if picked == "" {
				picked = member
			}
		}
		if picked != "" {
			base.Reason = dispatchReasonGroupPicked
			base.Target = picked
			base.ExitCode = 0
			if len(busyParts) > 0 {
				base.Line = fmt.Sprintf("picked: lane %s of %s (%s)", picked, in.GroupName, strings.Join(busyParts, ", "))
			} else {
				base.Line = fmt.Sprintf("picked: lane %s of %s", picked, in.GroupName)
			}
			return base
		}
	}

	// Row 1 & Rule 7: Ticket is in progress -> verify live holder ownership.
	if b.Status == "in_progress" {
		return explainInProgressTicket(in, base, sessions, now)
	}

	// Row 9: Already routed to the same target (sling re-dispatch).
	if in.AlreadyRouted {
		return explainAlreadyRouted(in, base, sessions, now)
	}

	// Row 7: Blocking dependency (and, when [dispatch] confirm = "on", deferral,
	// hold label, or blocked status).
	var unreadNote string
	if !confirmEnabled || !in.Force {
		cause, err := dispatchNotReadyCause(in, b, now)
		if err != nil {
			unreadNote = fmt.Sprintf("; whether it is blocked could not be read: %s", terminalSafe(err.Error()))
		}
		if cause != "" {
			base.Reason = dispatchReasonNotReady
			base.Line = dispatchTicketLine(in, base, cause)
			base.ExitCode = 2
			base.Action = "clear blocker"
			return base
		}
	}
	exp := explainReadyTicket(in, base, sessions, now)
	exp.Line += unreadNote
	return exp
}

// explainReadyTicket explains an open ticket that nothing blocks.
func explainReadyTicket(in dispatchExplainInput, base dispatchExplanation, sessions []dispatchSession, now time.Time) dispatchExplanation {
	b := in.Bead
	// Row 8: Open ticket already assigned to a holder.
	if !dispatchExplainConfirmEnabled(in) || !in.Reassign {
		if holder := strings.TrimSpace(b.Assignee); holder != "" {
			base.Reason = dispatchReasonAssigned
			base.Line = dispatchTicketLine(in, base, fmt.Sprintf("is assigned to %s; gc sling --reassign releases it", holder))
			if in.BeforeRoute {
				base.Line = fmt.Sprintf("not slung: %s is assigned to %s; pass --reassign", b.ID, holder)
			}
			base.ExitCode = 2
			base.Action = "pass --reassign"
			return base
		}
	}

	// Row 12: Start failed (backoff or parked).
	if exp, ok := explainStartFailure(b, base, now, "not claimed: "+b.ID); ok {
		return exp
	}

	// Inspect target lane sessions (Rows 11, 5, 4, 10, 3, 2).
	return explainTargetLaneSessions(in, base, sessions, now)
}

// dispatchTicketLine says what keeps an open ticket from being claimed: the
// sling's refusal before the route is written, and the state of a routed ticket
// after it.
func dispatchTicketLine(in dispatchExplainInput, exp dispatchExplanation, cause string) string {
	if in.BeforeRoute {
		return fmt.Sprintf("not slung: %s %s", exp.BeadID, cause)
	}
	return fmt.Sprintf("not claimed after %s: %s (it %s)", formatDispatchAge(exp.AgeSeconds, exp.AgeApprox), exp.BeadID, cause)
}

func explainInProgressTicket(in dispatchExplainInput, base dispatchExplanation, sessions []dispatchSession, now time.Time) dispatchExplanation {
	confirmEnabled := dispatchExplainConfirmEnabled(in)
	b := in.Bead
	holderID := strings.TrimSpace(b.Metadata[beadmeta.SessionIDMetadataKey])
	assignee := strings.TrimSpace(b.Assignee)
	lookupKey := dispatchHolderKey(b)
	holder, claim, found := in.findHolder(sessions, func(s dispatchSession) bool { return claimedWorkStillHeldBy(b, s.ID) && in.names(b, s) })
	if !found && assignee != "" && assignee != lookupKey {
		holder, claim, found = in.findHolder(sessions, func(s dispatchSession) bool { return dispatchSessionAnswersTo(s.Info, assignee) })
	}
	liveness := in.sessionLiveness(holder.Info)
	if found && liveness.live() && claimedWorkStillHeldBy(b, holder.ID) {
		if claim.holds(in) || !confirmEnabled && claim.state != dispatchClaimHeld && claim.state != dispatchClaimUnsettled && !in.holderUnsettled(sessions) {
			if liveness == dispatchSessionStarting && in.Running != nil {
				base.Reason = dispatchReasonHolderStarting
				base.SessionID = holder.ID
				base.Incarnation = strings.TrimSpace(holder.ContinuationEpoch)
				base.ExitCode = 3
				base.Action = "wait or inspect session"
				base.Line = fmt.Sprintf("holder_starting: %s in progress under %s (still starting) after %s",
					b.ID, holder.ID, formatDispatchAge(base.AgeSeconds, base.AgeApprox))
				return base
			}
			base.Reason = dispatchReasonClaimed
			base.SessionID = holder.ID
			base.Incarnation = strings.TrimSpace(holder.ContinuationEpoch)
			base.ExitCode = 0
			base.Line = fmt.Sprintf("claimed: %s by %s after %s", b.ID, holder.ID, formatDispatchAge(base.AgeSeconds, base.AgeApprox))
			return base
		}
	}
	if confirmEnabled {
		for _, s := range sessions {
			if in.claimOnTicket(s).holds(in) {
				base.Reason = dispatchReasonClaimed
				base.SessionID = s.ID
				base.Incarnation = strings.TrimSpace(s.ContinuationEpoch)
				base.ExitCode = 0
				base.Line = fmt.Sprintf("claimed: %s by %s after %s", b.ID, s.ID, formatDispatchAge(base.AgeSeconds, base.AgeApprox))
				return base
			}
		}
	}
	// A holder whose last start was refused sleeps until the controller tries again.
	if found && claimedWorkStillHeldBy(b, holder.ID) && strings.TrimSpace(b.Metadata[beadmeta.ParkedAtMetadataKey]) == "" &&
		strings.TrimSpace(holder.MetadataState) == string(sessionpkg.StateAsleep) && holder.StateReason == unlaunchedStartReason(holder.Generation) {
		if exp, ok := explainStartFailure(b, base, now, fmt.Sprintf("in progress: %s under %s (asleep);", b.ID, holder.ID)); ok {
			exp.SessionID = holder.ID
			exp.Incarnation = strings.TrimSpace(holder.ContinuationEpoch)
			return exp
		}
	}
	holderLabel := lookupKey
	if holderLabel == "" {
		holderLabel = "unknown"
	}
	base.SessionID = holderID
	base.ExitCode = 3
	if in.holderUnsettled(sessions) {
		base.Reason = dispatchReasonHolderUnsettled
		base.Unread = true
		base.Action = "compare the session records"
		base.Line = fmt.Sprintf("holder_unsettled: %s in progress under %s (more than one store has a session or a ticket of that id, and their records do not say which is meant) after %s",
			b.ID, holderLabel, formatDispatchAge(base.AgeSeconds, base.AgeApprox))
		return base
	}
	base.Reason = dispatchReasonHolderGone
	base.Unread = !found && in.holderMayBeUnread(holderID)
	base.Action = "reopen or reassign"
	base.Line = fmt.Sprintf("holder_gone: %s in progress under %s (%s) after %s",
		b.ID, holderLabel, describeGoneHolder(in, holder.Info, found, liveness, claim), formatDispatchAge(base.AgeSeconds, base.AgeApprox))
	return base
}

// describeGoneHolder says why the session a ticket names does not hold it.
func describeGoneHolder(in dispatchExplainInput, holder sessionpkg.Info, found bool, liveness dispatchSessionLiveness, claim dispatchClaim) string {
	switch {
	// A ticket whose claim names a session is not held by the one its lane runs now.
	case (!found || !claimedWorkStillHeldBy(in.Bead, holder.ID)) && len(in.UnreadSessions) > 0:
		return "not found; not every session could be read: " + strings.Join(in.UnreadSessions, ", ")
	case !found || !claimedWorkStillHeldBy(in.Bead, holder.ID) || liveness == dispatchSessionDown:
		return "not live"
	case liveness == dispatchSessionRuntimeGone:
		return "not live: its record says it is, but its runtime is not running"
	case claim.state == dispatchClaimHeld && claim.id == in.Bead.ID:
		return fmt.Sprintf("live, but it holds %s [%s] now", claim.id, claim.lookup.home)
	case claim.state == dispatchClaimHeld:
		return fmt.Sprintf("live, but it holds %s now", claim.id)
	case claim.state == dispatchClaimUnsettled:
		return fmt.Sprintf("live, but its record names %s, which more than one store has", claim.id)
	case claim.state == dispatchClaimLost:
		return fmt.Sprintf("live, but its record names %s (%s)", claim.id, claim.lookup.absence())
	case claim.state == dispatchClaimGivenUp:
		return fmt.Sprintf("live, but its record names %s, which it gave up", claim.id)
	default:
		return "live, but its record names no claim"
	}
}

// holderUnsettled reports whether a session that runs can hold the ticket, and the
// records do not say if it does.
func (in dispatchExplainInput) holderUnsettled(sessions []dispatchSession) bool {
	return slices.ContainsFunc(sessions, func(s dispatchSession) bool {
		if !in.names(in.Bead, s) || in.namesOther(in.Bead, s) {
			return false
		}
		claim := in.claimOnTicket(s)
		return claim.state == dispatchClaimUnsettled && claim.id == in.Bead.ID
	})
}

// findHolder finds the session a ticket names, of those that are meant, with the claim on
// its record. An id means the session of the ticket's own store. A session of another
// store is the holder only when its record names this ticket, with one exception: gc
// keeps the sessions it starts for a rig in the city's store, so one of those is taken
// for the holder of a rig's ticket when the rig's store has no session of that id and
// had none. Of two sessions of one id the ticket means the one whose name it records.
func (in dispatchExplainInput) findHolder(sessions []dispatchSession, meant func(dispatchSession) bool) (dispatchSession, dispatchClaim, bool) {
	home := in.home()
	var own, others []dispatchSession
	for _, s := range sessions {
		if !meant(s) || in.namesOther(in.Bead, s) {
			continue
		}
		if s.scope == "" || dispatchHome(s.scope) == home {
			own = append(own, s)
		} else {
			others = append(others, s)
		}
	}
	var ownClaim dispatchClaim
	if len(own) > 0 {
		if ownClaim = in.claimOnTicket(own[0]); ownClaim.holds(in) || len(others) == 0 {
			return own[0], ownClaim, true
		}
	}
	claims := make([]dispatchClaim, len(others))
	for i, s := range others {
		if claims[i] = in.claimOnTicket(s); claims[i].holds(in) {
			return s, claims[i], true
		}
	}
	if len(own) > 0 {
		return own[0], ownClaim, true
	}
	i := slices.IndexFunc(others, func(s dispatchSession) bool { return dispatchHome(s.scope) == dispatchCityScope })
	if i < 0 {
		return dispatchSession{}, dispatchClaim{}, false
	}
	if in.rival(dispatchLookup{work: in.Bead, home: home}, others[i]) != dispatchRivalNone { // that one has ended
		return dispatchSession{}, dispatchClaim{}, false
	}
	return others[i], claims[i], true
}

// holderMayBeUnread reports whether the session a ticket names can live in a store
// that failed a read: that store may hold its id, and no store that was read has the
// record of a session that had it.
func (in dispatchExplainInput) holderMayBeUnread(id string) bool {
	if id == "" || !slices.ContainsFunc(in.UnreadSessions, func(scope string) bool { return dispatchScopeMayHold(in.Cfg, scope, id) }) {
		return false
	}
	return !slices.ContainsFunc(in.Work, func(leg dispatchWorkLeg) bool { return dispatchStoreHasSession(leg.store, id) })
}

// claimOnTicket reads the claim of a session that can hold the ticket: it is live,
// and the ticket names no other.
func (in dispatchExplainInput) claimOnTicket(s dispatchSession) dispatchClaim {
	if !claimedWorkStillHeldBy(in.Bead, s.ID) || !in.sessionLiveness(s.Info).live() {
		return dispatchClaim{}
	}
	return dispatchSessionLiveClaim(in, s)
}

func explainAlreadyRouted(in dispatchExplainInput, base dispatchExplanation, sessions []dispatchSession, now time.Time) dispatchExplanation {
	confirmEnabled := dispatchExplainConfirmEnabled(in)
	parts := []string{fmt.Sprintf("already routed: %s to %s", base.BeadID, base.Target)}
	if in.AssigneeCleared {
		parts = append(parts, "assignee cleared")
	}
	laneState := "lane asleep"
	for _, s := range in.lane(sessions, base.Target).sessions {
		if dispatchSessionIsLive(s.Info) {
			if in.keepsBusy(s.Info, dispatchSessionLiveClaim(in, s)) {
				laneState = "lane busy"
			} else {
				laneState = "lane active"
			}
			break
		}
		if dispatchSessionIsHeld(s.Info, now, confirmEnabled) {
			laneState = "lane held"
		}
	}
	parts = append(parts, laneState)
	if in.WakeRequested {
		parts = append(parts, "wake requested")
	}
	base.Reason = dispatchReasonAlreadyRouted
	base.Line = strings.Join(parts, "; ")
	base.ExitCode = 3
	base.Action = "wait or inspect lane"
	return base
}

// explainStartFailure explains a ticket whose session did not start; lead names the
// ticket and what became of it.
func explainStartFailure(b beads.Bead, base dispatchExplanation, now time.Time, lead string) (dispatchExplanation, bool) {
	deferReason, until, deferred := workStartDeferral(b, now)
	failures, _ := strconv.Atoi(strings.TrimSpace(b.Metadata[beadmeta.StartFailuresMetadataKey]))
	if !deferred && failures <= 0 {
		return dispatchExplanation{}, false
	}
	msg := strings.TrimSpace(b.Metadata[beadmeta.StartFailureMetadataKey])
	var tail string
	switch {
	case deferReason == TraceReasonParked:
		// Parking moves the count into its own key. Its reason begins with the last
		// failure and names the one before it when that said something else.
		if parked, err := strconv.Atoi(strings.TrimSpace(b.Metadata[beadmeta.ParkFailuresMetadataKey])); err == nil && failures <= 0 {
			failures = parked
		}
		if why := strings.TrimSpace(b.Metadata[beadmeta.ParkReasonMetadataKey]); why != "" {
			msg = why
		}
		tail = "; parked"
	case !until.IsZero():
		tail = "; next try " + until.UTC().Format(time.RFC3339)
	}
	if msg == "" {
		msg = "unknown error"
	}
	base.Reason = dispatchReasonStartFailed
	base.ExitCode = 3
	base.Action = "inspect start error"
	base.Line = fmt.Sprintf("%s start failed %s: %s%s", lead, formatFailureCount(failures), msg, tail)
	return base, true
}

type dispatchBusySession struct {
	info  sessionpkg.Info
	claim dispatchClaim
}

type dispatchBoundSession struct {
	info  sessionpkg.Info
	oldID string
	old   dispatchLookup
}

func explainTargetLaneSessions(in dispatchExplainInput, base dispatchExplanation, sessions []dispatchSession, now time.Time) dispatchExplanation {
	confirmEnabled := dispatchExplainConfirmEnabled(in)
	lane := in.lane(sessions, base.Target)
	sort.Slice(lane.sessions, func(i, j int) bool { return lane.sessions[i].ID < lane.sessions[j].ID })

	var liveIdle []sessionpkg.Info
	var liveBusy []dispatchBusySession
	var held []sessionpkg.Info
	var bound []dispatchBoundSession
	var asleep []sessionpkg.Info
	idleClaims := make(map[string]dispatchClaim)

	for _, s := range lane.sessions {
		if in.sessionLiveness(s.Info).live() {
			claim := dispatchSessionLiveClaim(in, s)
			if in.keepsBusy(s.Info, claim) {
				liveBusy = append(liveBusy, dispatchBusySession{info: s.Info, claim: claim})
			} else {
				liveIdle = append(liveIdle, s.Info)
				idleClaims[s.ID] = claim
			}
			continue
		}
		if wb, ok := detectWorkspaceBoundSession(in, s, base.BeadID); ok {
			bound = append(bound, wb)
			continue
		}
		if dispatchSessionIsHeld(s.Info, now, confirmEnabled) {
			held = append(held, s.Info)
			continue
		}
		asleep = append(asleep, s.Info)
	}

	// Row 11: Live idle session exists and has not claimed the routed ticket.
	if len(liveIdle) > 0 {
		s := liveIdle[0]
		if i := slices.IndexFunc(liveIdle, func(s sessionpkg.Info) bool { return in.sessionLiveness(s) == dispatchSessionUp }); i > 0 {
			s = liveIdle[i]
		}
		idleNames := doctorIdleInstancesForExplain(in.Cfg, base.Target, in.Bead, liveIdle)
		startedAt := sessionAwakeStartTime(s)
		base.Reason = dispatchReasonSessionStartedNoClaim
		base.SessionID = s.ID
		base.Incarnation = strings.TrimSpace(s.ContinuationEpoch)
		base.ExitCode = 3
		base.Action = "nudge or inspect session"
		base.IdleInstances = idleNames
		state := "is active and has not run its claim"
		switch {
		case in.sessionLiveness(s) == dispatchSessionStarting:
			state = "is still starting"
		case !startedAt.IsZero():
			state = fmt.Sprintf("started %d s ago and has not run its claim", dispatchAgeSeconds(now, startedAt))
		}
		if claim := idleClaims[s.ID]; claim.state == dispatchClaimLost && !claim.unread() {
			state += fmt.Sprintf("; its own ticket %s was not found", claim.id)
		}
		base.Line = fmt.Sprintf("not claimed after %s: %s (%s %s)", formatDispatchAge(base.AgeSeconds, base.AgeApprox), base.BeadID, s.ID, state)
		return base
	}

	// Rows 5 & 4: Every session the pool may run holds another ticket.
	poolCap, limited := lane.capacity(len(liveBusy))
	if len(liveBusy) > 0 && limited && len(liveBusy) >= poolCap {
		base.Unread = slices.ContainsFunc(liveBusy, func(bs dispatchBusySession) bool { return bs.claim.unread() })
		if poolCap > 1 {
			heldIDs := make([]string, 0, len(liveBusy))
			names := make([]string, 0, len(liveBusy))
			for _, bs := range liveBusy {
				heldIDs = append(heldIDs, bs.claim.id)
				name := bs.claim.id
				if doubt := bs.claim.doubt(); doubt != "" {
					name += " (" + doubt + ")"
				}
				names = append(names, name)
			}
			sort.Strings(heldIDs)
			sort.Strings(names)
			base.Reason = dispatchReasonPoolFull
			base.Queued = true
			base.ExitCode = 3
			base.Behind = strings.Join(heldIDs, ",")
			base.Action = "wait"
			base.Line = fmt.Sprintf("queued: %s in %s (%d of %d sessions hold tickets: %s)",
				base.BeadID, base.Target, len(liveBusy), poolCap, strings.Join(names, ", "))
			return base
		}
		bs := liveBusy[0]
		sinceDesc := "in progress"
		if doubt := bs.claim.doubt(); doubt != "" {
			sinceDesc = doubt
		} else if bs.claim.lookup.found {
			if since := workClaimedTime(bs.claim.lookup.work); !since.IsZero() {
				sinceDesc = fmt.Sprintf("in progress since %s", since.UTC().Format("15:04Z"))
				base.BehindSince = since.UTC().Format(time.RFC3339)
			}
		}
		base.Reason = dispatchReasonLaneBusy
		base.Queued = true
		base.ExitCode = 3
		base.SessionID = bs.info.ID
		base.Incarnation = strings.TrimSpace(bs.info.ContinuationEpoch)
		base.Behind = bs.claim.id
		base.Action = "wait"
		base.Line = fmt.Sprintf("queued: %s behind %s (%s) on %s", base.BeadID, bs.claim.id, sinceDesc, bs.info.ID)
		return base
	}

	// A held or a bound session keeps its slot from the ticket. It speaks for the
	// lane only when no other session can claim: none sleeps and no slot is free.
	if len(asleep) > 0 || !limited || len(liveBusy)+len(bound)+len(held) < poolCap {
		bound, held = nil, nil
	}

	// Row 10: Drained/asleep session still bound to an old closed ticket.
	if len(bound) > 0 {
		wb := bound[0]
		base.Reason = dispatchReasonWorkspaceBound
		base.SessionID = wb.info.ID
		base.Incarnation = strings.TrimSpace(wb.info.ContinuationEpoch)
		base.Behind = wb.oldID
		base.ExitCode = 3
		base.Action = "release stale session binding"
		switch {
		case wb.old.found:
			base.Line = fmt.Sprintf("not claimed: %s (%s is bound to %s (%s) and drains at each wake)", base.BeadID, wb.info.ID, wb.oldID, wb.old.work.Status)
		case wb.old.isUnread():
			base.Action = "inspect session"
			base.Line = fmt.Sprintf("not claimed: %s (%s is drained and names %s, which %s)", base.BeadID, wb.info.ID, wb.oldID, wb.old.absence())
		default:
			base.Line = fmt.Sprintf("not claimed: %s (%s is bound to %s (not found) and drains at each wake)", base.BeadID, wb.info.ID, wb.oldID)
		}
		return base
	}

	// Row 3: Lane is held until a future deadline or wait-hold.
	if len(held) > 0 {
		h := held[0]
		untilStr := strings.TrimSpace(h.HeldUntil)
		if untilStr == "" {
			untilStr = strings.TrimSpace(h.QuarantinedUntil)
		}
		reasonStr := strings.TrimSpace(h.SleepReason)
		if confirmEnabled && reasonStr == "" {
			switch {
			case strings.TrimSpace(h.MetadataState) == "suspended":
				reasonStr = "suspended"
			case strings.TrimSpace(h.MetadataState) == "quarantined":
				reasonStr = "quarantined"
			case strings.TrimSpace(h.WaitHold) != "" && !strings.EqualFold(strings.TrimSpace(h.WaitHold), "false"):
				reasonStr = "wait-hold"
			}
		}
		var detail string
		switch {
		case untilStr != "" && reasonStr != "":
			detail = fmt.Sprintf("held until %s (%s)", untilStr, reasonStr)
		case untilStr != "":
			detail = fmt.Sprintf("held until %s", untilStr)
		case reasonStr != "":
			detail = fmt.Sprintf("held (%s)", reasonStr)
		default:
			detail = "held"
		}
		base.Reason = dispatchReasonLaneHeld
		base.Queued = true
		base.SessionID = h.ID
		base.Incarnation = strings.TrimSpace(h.ContinuationEpoch)
		base.ExitCode = 3
		base.Action = "wait or unhold"
		base.Line = fmt.Sprintf("queued: %s on %s (%s is %s)", base.BeadID, base.Target, h.ID, detail)
		return base
	}

	// Row 2: Lane is asleep (or has no live session yet).
	base.Reason = dispatchReasonLaneAsleep
	base.ExitCode = 3
	base.Action = "wake lane"
	if len(asleep) > 0 {
		a := asleep[0]
		base.SessionID = a.ID
		base.Incarnation = strings.TrimSpace(a.ContinuationEpoch)
		wakeNote := "no wake requested"
		if strings.TrimSpace(a.WakeRequest) != "" || in.WakeRequested {
			wakeNote = "wake requested"
		}
		state := "is asleep"
		if in.sessionLiveness(a) == dispatchSessionRuntimeGone {
			state = "is live by its record, but its runtime is not running"
		}
		base.Line = fmt.Sprintf("not claimed after %s: %s (%s %s; %s)",
			formatDispatchAge(base.AgeSeconds, base.AgeApprox), base.BeadID, a.ID, state, wakeNote)
		return base
	}
	state := fmt.Sprintf("lane %s is asleep; no live session", base.Target)
	if n := len(liveBusy); n > 0 {
		sessionWord := "sessions"
		if n == 1 {
			sessionWord = "session"
		}
		state = fmt.Sprintf("%s has %d busy %s and room for more; no other has started", base.Target, n, sessionWord)
	}
	base.Line = fmt.Sprintf("not claimed after %s: %s (%s)", formatDispatchAge(base.AgeSeconds, base.AgeApprox), base.BeadID, state)
	return base
}

// doctorIdleInstancesForExplain reuses poolIdleRoutedWorkCheck's base classifier
// over an in-memory snapshot of the already-resolved live idle sessions so
// Row 11 delegates to the doctor check without altering doctor's behavior or
// issuing additional store reads.
func doctorIdleInstancesForExplain(cfg *config.City, target string, bead beads.Bead, liveIdle []sessionpkg.Info) []string {
	fallback := func() []string {
		names := make([]string, 0, len(liveIdle))
		for _, idle := range liveIdle {
			name := strings.TrimSpace(idle.SessionName)
			if name == "" {
				name = idle.ID
			}
			names = append(names, name)
		}
		sort.Strings(names)
		return names
	}
	if len(liveIdle) == 0 {
		return nil
	}
	var agent config.Agent
	if matched := findDispatchAgentConfig(cfg, target); matched != nil {
		agent = *matched
	} else if dir, name, ok := strings.Cut(target, "/"); ok {
		agent = config.Agent{Name: name, Dir: dir}
	} else {
		agent = config.Agent{Name: target}
	}
	if agent.Suspended || !agent.SupportsGenericEphemeralSessions() || agent.QualifiedName() == "" {
		return fallback()
	}
	beadID := bead.ID
	if beadID == "" {
		beadID = "routed"
	}
	rows := make([]beads.Bead, 0, len(liveIdle)+1)
	rows = append(rows, beads.Bead{
		ID:     beadID,
		Title:  bead.Title,
		Type:   "task",
		Status: "open",
		Metadata: map[string]string{
			beadmeta.RoutedToMetadataKey: target,
		},
	})
	for _, s := range liveIdle {
		meta := map[string]string{
			"template": target,
			"state":    s.MetadataState,
		}
		if name := strings.TrimSpace(s.SessionName); name != "" {
			meta["session_name"] = name
		}
		rows = append(rows, beads.Bead{
			ID:       s.ID,
			Status:   "open",
			Type:     "session",
			Labels:   []string{"gc:session"},
			Metadata: meta,
		})
	}
	checkCfg := &config.City{Agents: []config.Agent{agent}}
	snapshot := beads.NewMemStoreFrom(0, rows, nil)
	findings, err := newPoolIdleRoutedWorkCheck(checkCfg, "", nil).collectStoreFindings(snapshot, "city")
	if err != nil || len(findings) == 0 || len(findings[0].idleInstances) == 0 {
		return fallback()
	}
	return findings[0].idleInstances
}

func loadDispatchSessions(in dispatchExplainInput) []dispatchSession {
	if in.Scanned != nil {
		return in.Scanned
	}
	infos := in.Sessions
	if infos == nil && in.SessionStore != nil {
		var err error
		if infos, err = sessionFrontDoor(in.SessionStore).List("", ""); err != nil {
			return nil
		}
	}
	return dispatchSessionsIn(in.SessionStore, infos)
}

// dispatchSessionsIn are the sessions a caller read from one store alone.
func dispatchSessionsIn(store beads.Store, infos []sessionpkg.Info) []dispatchSession {
	sessions := make([]dispatchSession, 0, len(infos))
	for _, info := range infos {
		sessions = append(sessions, dispatchSession{Info: info, store: store})
	}
	return sessions
}

func dispatchSessionIsLive(info sessionpkg.Info) bool {
	if info.Closed {
		return false
	}
	if !poolSessionIsLiveInfo(info) {
		return false
	}
	switch strings.TrimSpace(info.MetadataState) {
	case "closed", "archived", "suspended", "failed-create", "quarantined":
		return false
	}
	return true
}

// dispatchSessionLiveness is what is known of a session: its record's word, and
// the runtime's where the check can ask it.
type dispatchSessionLiveness int

const (
	dispatchSessionDown        dispatchSessionLiveness = iota // its record says it is not live
	dispatchSessionUp                                         // live, for all that could be asked
	dispatchSessionStarting                                   // its record says a start is pending or under way
	dispatchSessionRuntimeGone                                // its record says it is live, and its runtime is not running
)

func (l dispatchSessionLiveness) live() bool {
	return l == dispatchSessionUp || l == dispatchSessionStarting
}

// sessionLiveness asks the runtime about a session its record calls live. A
// runtime that cannot answer proves nothing, and the record's word stands.
func (in dispatchExplainInput) sessionLiveness(info sessionpkg.Info) dispatchSessionLiveness {
	if !dispatchSessionIsLive(info) {
		return dispatchSessionDown
	}
	var running, known bool
	if in.Running != nil {
		running, known = in.Running(info)
	}
	switch state := sessionpkg.State(strings.TrimSpace(info.MetadataState)); {
	case running && known:
		return dispatchSessionUp
	case state == sessionpkg.StateCreating || state == sessionpkg.StateStartPending:
		return dispatchSessionStarting
	case known:
		return dispatchSessionRuntimeGone
	default:
		return dispatchSessionUp
	}
}

func dispatchSessionIsHeld(info sessionpkg.Info, now time.Time, confirmEnabled bool) bool {
	if until, ok := parseRFC3339Metadata(info.HeldUntil); ok && now.Before(until) {
		return true
	}
	if until, ok := parseRFC3339Metadata(info.QuarantinedUntil); ok && now.Before(until) {
		return true
	}
	if !confirmEnabled {
		return strings.TrimSpace(info.WaitHold) == "true"
	}
	if wh := strings.TrimSpace(info.WaitHold); wh != "" && !strings.EqualFold(wh, "false") {
		return true
	}
	switch strings.TrimSpace(info.MetadataState) {
	case "suspended", "quarantined":
		return true
	}
	return false
}

func dispatchLaneBusyClaim(in dispatchExplainInput, sessions []dispatchSession, target string) (string, bool) {
	for _, s := range in.lane(sessions, target).sessions {
		if !dispatchSessionIsLive(s.Info) {
			continue
		}
		if claim := dispatchSessionLiveClaim(in, s); in.keepsBusy(s.Info, claim) {
			return claim.id, true
		}
	}
	return "", false
}

func detectWorkspaceBoundSession(in dispatchExplainInput, s dispatchSession, currentBeadID string) (dispatchBoundSession, bool) {
	if !isDrainedSessionInfo(s.Info) {
		return dispatchBoundSession{}, false
	}
	trigger := strings.TrimSpace(s.TriggerBeadID)
	oldID, judge := in.stampedClaim(s), in.notedClaim
	if oldID == "" {
		oldID, judge = trigger, in.startedClaim
	}
	var home string
	if oldID == trigger {
		home = dispatchHomeOfRef(s.TriggerBeadStoreRef)
	}
	if oldID == "" || oldID == currentBeadID && (home == "" || home == in.home()) {
		return dispatchBoundSession{}, false
	}
	old := judge(s, oldID, home)
	if old.state == dispatchClaimUnsettled || old.lookup.found && old.lookup.work.Status != "closed" {
		return dispatchBoundSession{}, false
	}
	return dispatchBoundSession{info: s.Info, oldID: oldID, old: old.lookup}, true
}

// dispatchNotReadyCause says why an open ticket is not ready, empty when it is.
// A hold label, a deferral and a blocked status are named with [dispatch]
// confirm = "on" only.
func dispatchNotReadyCause(in dispatchExplainInput, b beads.Bead, now time.Time) (string, error) {
	reader := in.readyReader()
	if in.BeforeRoute {
		if cause := slingRefusedByEdge(in, reader, b); cause != "" {
			return cause, nil
		}
	} else if blocker, err := dispatchBlockedBy(in, reader, b, now); err != nil {
		return "", err
	} else if blocker != "" {
		return "is blocked by " + blocker, nil
	}
	if !dispatchExplainConfirmEnabled(in) {
		return "", nil
	}
	for _, label := range b.Labels {
		for _, holdLabel := range beadmeta.DispatchHoldLabels {
			if strings.TrimSpace(label) == holdLabel {
				return "is under hold label " + holdLabel, nil
			}
		}
	}
	if b.Status == "deferred" || beads.IsDeferred(b, now) {
		if b.DeferUntil != nil && now.Before(*b.DeferUntil) {
			return "is deferred until " + b.DeferUntil.UTC().Format(time.RFC3339), nil
		}
		return "is deferred", nil
	}
	if until, ok := parseRFC3339Metadata(b.Metadata[beadmeta.BudgetDeferredUntilMetadataKey]); ok && now.Before(until) {
		return "is deferred until " + until.UTC().Format(time.RFC3339), nil
	}
	if b.Status == "blocked" {
		return "is blocked", nil
	}
	return "", nil
}

func matchingTargetSessions(sessions []dispatchSession, target string) []dispatchSession {
	target = strings.TrimSpace(target)
	if target == "" {
		return nil
	}
	var out []dispatchSession
	for _, s := range sessions {
		if s.Closed {
			continue
		}
		if strings.TrimSpace(s.Template) == target ||
			strings.TrimSpace(s.Alias) == target ||
			strings.TrimSpace(s.AgentName) == target ||
			strings.TrimSpace(s.ID) == target {
			out = append(out, s)
		}
	}
	return out
}

func findDispatchSession(sessions []sessionpkg.Info, key string) (sessionpkg.Info, bool) {
	key = strings.TrimSpace(key)
	for _, s := range sessions {
		if dispatchSessionAnswersTo(s, key) {
			return s, true
		}
	}
	return sessionpkg.Info{}, false
}

func dispatchSessionAnswersTo(s sessionpkg.Info, key string) bool {
	return key != "" && (s.ID == key || strings.TrimSpace(s.SessionName) == key || strings.TrimSpace(s.Alias) == key)
}

// dispatchSessionHasName reports whether work is assigned to a session under key now, by
// its configured identity too.
func dispatchSessionHasName(s sessionpkg.Info, key string) bool {
	return dispatchSessionAnswersTo(s, key) || key != "" && strings.TrimSpace(s.ConfiguredNamedIdentity) == key
}

// findDispatchAgentConfig finds the agent of a full name, or else the only one of
// that bare name.
func findDispatchAgentConfig(cfg *config.City, target string) *config.Agent {
	if cfg == nil || target == "" {
		return nil
	}
	var bare []*config.Agent
	for i := range cfg.Agents {
		if cfg.Agents[i].QualifiedName() == target {
			return &cfg.Agents[i]
		}
		if cfg.Agents[i].Name == target {
			bare = append(bare, &cfg.Agents[i])
		}
	}
	if len(bare) != 1 {
		return nil
	}
	return bare[0]
}

// dispatchLane is what serves the work of one route.
type dispatchLane struct {
	sessions []dispatchSession // the open sessions that take it
	agent    bool              // the route names a configured agent
	shape    laneShape         // the seats of that agent
	limit    *int              // the session cap of its pool, nil when nothing caps it
}

// lane finds what serves the work routed to target, by the judgment of the start
// check of gc sling (laneSeats). A ticket assigned to one of the target's named
// sessions is for that session alone.
func (in dispatchExplainInput) lane(sessions []dispatchSession, target string) dispatchLane {
	lane := dispatchLane{sessions: matchingTargetSessions(sessions, target)}
	template := findDispatchAgentConfig(in.Cfg, target)
	if template == nil {
		return lane
	}
	var assignedTo string
	if !in.BeforeRoute { // a sling that goes on takes the ticket from its assignee
		deps := slingDeps{Cfg: in.Cfg, CityName: loadedCityName(in.Cfg, in.CityPath)}
		assignedTo = slingAssignedNamedSession(deps, *template, strings.TrimSpace(in.Bead.Assignee))
	}
	infos := make([]sessionpkg.Info, 0, len(lane.sessions))
	for _, s := range lane.sessions {
		infos = append(infos, s.Info)
	}
	lane.agent, lane.limit = true, template.ResolvedMaxActiveSessions(in.Cfg)
	lane.shape = laneShapeOf(in.Cfg, *template, assignedTo, infos)
	lane.sessions = slices.DeleteFunc(lane.sessions, func(s dispatchSession) bool { return !lane.shape.serves(s.Info) })
	return lane
}

// capacity returns how many sessions the lane may run at once, and false when
// nothing limits them. A route that names no configured agent is one session, or
// as many as are busy, and so is an agent whose cap is zero.
func (l dispatchLane) capacity(busy int) (seats int, limited bool) {
	switch {
	case l.shape.counted:
		return len(l.shape.named) + l.shape.slots, true
	case l.agent && (l.limit == nil || *l.limit < 0):
		return 0, false
	default:
		return max(busy, 1), true
	}
}

func dispatchReferenceTime(b beads.Bead) (time.Time, bool) {
	if t, ok := parseRFC3339Metadata(b.Metadata[dispatchAtMetadataKey]); ok {
		return t, false
	}
	if !b.UpdatedAt.IsZero() {
		return b.UpdatedAt.UTC(), true
	}
	if !b.CreatedAt.IsZero() {
		return b.CreatedAt.UTC(), true
	}
	return time.Time{}, true
}

func dispatchAgeSeconds(now, ref time.Time) int64 {
	if ref.IsZero() {
		return 0
	}
	sec := int64(now.Sub(ref).Seconds())
	if sec < 0 {
		return 0
	}
	return sec
}

func formatDispatchAge(ageSeconds int64, approx bool) string {
	if approx {
		return fmt.Sprintf("about %d s", ageSeconds)
	}
	return fmt.Sprintf("%d s", ageSeconds)
}

func formatFailureCount(n int) string {
	switch n {
	case 1:
		return "once"
	case 2:
		return "twice"
	default:
		if n > 2 {
			return fmt.Sprintf("%d times", n)
		}
		return "repeatedly"
	}
}

func sessionAwakeStartTime(info sessionpkg.Info) time.Time {
	if t, ok := parseRFC3339Metadata(info.AwakeStartedAt); ok {
		return t
	}
	if t, ok := parseRFC3339Metadata(info.LastWokeAt); ok {
		return t
	}
	if !info.CreatedAt.IsZero() {
		return info.CreatedAt.UTC()
	}
	return time.Time{}
}

func workClaimedTime(work beads.Bead) time.Time {
	if t, parsed := parseRFC3339Metadata(work.Metadata[beadmeta.ClaimedAtMetadataKey]); parsed {
		return t
	}
	if !work.UpdatedAt.IsZero() {
		return work.UpdatedAt.UTC()
	}
	if !work.CreatedAt.IsZero() {
		return work.CreatedAt.UTC()
	}
	return time.Time{}
}
