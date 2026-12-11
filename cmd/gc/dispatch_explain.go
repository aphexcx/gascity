package main

import (
	"errors"
	"fmt"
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
)

type dispatchCachedClaim struct {
	owns    bool
	claimID string
}

type dispatchCachedProbe struct {
	val   bool
	known bool
}

// dispatchExplainInput holds the read-only inputs for explainDispatch.
// Callers scanning many tickets (gc dispatch status, gc dispatch tick,
// doctor pool-idle-routed-work) can preload Sessions and WorkByID to avoid
// redundant list queries.
type dispatchExplainInput struct {
	Bead          beads.Bead
	Now           time.Time
	Cfg           *config.City
	CityPath      string
	SessionStore  beads.Store
	SessionStores map[string]beads.Store
	WorkStore     beads.Store
	RigStores     map[string]beads.Store

	// Optional preloaded snapshots and per-scan caches.
	Sessions         []sessionpkg.Info
	WorkByID         map[string]beads.Bead
	ClaimCache       map[string]dispatchCachedClaim
	SessionLiveProbe func(sessionpkg.Info) (live bool, known bool)
	LiveCache        map[string]dispatchCachedProbe

	// StatusScan indicates the ticket is already routed and being classified
	// for `gc dispatch status` / `gc dispatch tick` (never "not slung:").
	StatusScan bool

	// Optional sling-call context.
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
	IdleInstances []string
}

// explainDispatch inspects a routed ticket and its target lane's session rows
// and returns one canonical reason, human-readable line, exit code, and
// structured metadata. It performs read-only lookups only.
func explainDispatch(in dispatchExplainInput) dispatchExplanation {
	now := in.Now.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}
	b := in.Bead
	target := strings.TrimSpace(in.TargetOverride)
	if target == "" {
		target = dispatchRoutedTarget(b)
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
		return explainInProgressTicket(in, base, sessions)
	}

	// Row 9: Already routed to the same target (sling re-dispatch).
	if in.AlreadyRouted {
		return explainAlreadyRouted(in, base, sessions, now)
	}

	// Row 7: Blocking dependency, deferral, hold label, or blocked status.
	if !in.Force {
		if reasonLine, blocked := dispatchNotReadyLine(in, b, target, now); blocked {
			base.Reason = dispatchReasonNotReady
			base.Line = reasonLine
			base.ExitCode = 2
			base.Action = "clear blocker"
			return base
		}
	}

	// Row 8: Open ticket already assigned to a holder.
	if !in.Reassign {
		if holder := strings.TrimSpace(b.Assignee); holder != "" {
			prefix := "not slung:"
			if in.StatusScan {
				if target != "" {
					prefix = fmt.Sprintf("routed to %s:", target)
				} else {
					prefix = "waiting:"
				}
			}
			base.Reason = dispatchReasonAssigned
			base.Line = fmt.Sprintf("%s %s is assigned to %s; pass --reassign", prefix, b.ID, holder)
			base.ExitCode = 2
			base.Action = "pass --reassign"
			return base
		}
	}

	// Row 12: Start failed (backoff or parked).
	if exp, ok := explainStartFailure(b, base, now); ok {
		return exp
	}

	// Inspect target lane sessions (Rows 11, 5, 4, 10, 3, 2).
	return explainTargetLaneSessions(in, base, sessions, now)
}

func dispatchRoutedTarget(b beads.Bead) string {
	if routed := strings.TrimSpace(b.Metadata[beadmeta.RoutedToMetadataKey]); routed != "" {
		return routed
	}
	if strings.TrimSpace(b.Metadata[beadmeta.WorkflowExpandedMetadataKey]) == "true" {
		return ""
	}
	return legacyWorkflowRunTarget(b)
}

func explainInProgressTicket(in dispatchExplainInput, base dispatchExplanation, sessions []sessionpkg.Info) dispatchExplanation {
	b := in.Bead
	holderID := strings.TrimSpace(b.Metadata[beadmeta.SessionIDMetadataKey])
	assignee := strings.TrimSpace(b.Assignee)
	lookupKey := holderID
	if lookupKey == "" {
		lookupKey = assignee
	}
	binding, _ := resolveBoundDispatchScope(dispatchScopeRequest{
		TargetCityPath:     in.CityPath,
		Cfg:                in.Cfg,
		SessionStore:       in.SessionStore,
		Sessions:           sessions,
		Ticket:             &b,
		ResolveHolder:      true,
		AllowNonLiveHolder: true,
	})
	holder, found := binding.HolderSession, binding.HasHolderSession

	classifyClaimed := func(claimer sessionpkg.Info) dispatchExplanation {
		if targetOverride := strings.TrimSpace(in.TargetOverride); targetOverride != "" && !sessionMatchesDispatchTarget(claimer, targetOverride) {
			claimerTarget := strings.TrimSpace(claimer.Template)
			if claimerTarget == "" {
				claimerTarget = strings.TrimSpace(claimer.Alias)
			}
			if claimerTarget == "" {
				claimerTarget = claimer.ID
			}
			base.Reason = dispatchReasonAssigned
			base.SessionID = claimer.ID
			base.Incarnation = strings.TrimSpace(claimer.ContinuationEpoch)
			base.ExitCode = 2
			base.Action = "pass --reassign"
			base.Line = fmt.Sprintf("not slung: %s is already claimed by %s on %s; pass --reassign", b.ID, claimer.ID, claimerTarget)
			return base
		}
		base.Reason = dispatchReasonClaimed
		base.SessionID = claimer.ID
		base.Incarnation = strings.TrimSpace(claimer.ContinuationEpoch)
		base.ExitCode = 0
		base.Line = fmt.Sprintf("claimed: %s by %s after %s", b.ID, claimer.ID, formatDispatchAge(base.AgeSeconds, base.AgeApprox))
		return base
	}

	holderLive := found && dispatchSessionIsLiveWith(in, holder)
	var holderOwns bool
	var holderClaimID string
	if holderLive {
		holderOwns, holderClaimID = dispatchSessionLiveClaim(in, holder)
		if claimedWorkStillHeldBy(b, holder.ID) && holderOwns && holderClaimID == b.ID {
			return classifyClaimed(holder)
		}
	}
	for _, s := range sessions {
		if sessionBelongsToForeignCity(s, in.CityPath, in.Cfg) || !dispatchSessionIsLiveWith(in, s) || !claimedWorkStillHeldBy(b, s.ID) {
			continue
		}
		if owns, claimID := dispatchSessionLiveClaim(in, s); owns && claimID == b.ID {
			return classifyClaimed(s)
		}
	}
	holderLabel := lookupKey
	if holderLabel == "" {
		holderLabel = "unknown"
	}
	holderDetail := "not live"
	if holderLive {
		if holderOwns && holderClaimID != "" && holderClaimID != b.ID {
			holderDetail = fmt.Sprintf("live, holds %s", holderClaimID)
		} else {
			holderDetail = "live, but its row names no claim"
		}
	}
	base.Reason = dispatchReasonHolderGone
	base.SessionID = holderID
	if base.SessionID == "" && found {
		base.SessionID = holder.ID
	}
	base.ExitCode = 3
	base.Action = "reopen or reassign"
	base.Line = fmt.Sprintf("holder_gone: %s in progress under %s (%s) after %s",
		b.ID, holderLabel, holderDetail, formatDispatchAge(base.AgeSeconds, base.AgeApprox))
	return base
}

func explainAlreadyRouted(in dispatchExplainInput, base dispatchExplanation, sessions []sessionpkg.Info, now time.Time) dispatchExplanation {
	parts := []string{fmt.Sprintf("already routed: %s to %s", base.BeadID, base.Target)}
	if in.AssigneeCleared {
		parts = append(parts, "assignee cleared")
	}
	matched := matchingTargetSessions(sessions, base.Target)
	laneState := "lane asleep"
	for _, s := range matched {
		if dispatchSessionIsLiveWith(in, s) {
			if busy, _ := dispatchSessionLiveClaim(in, s); busy {
				laneState = "lane busy"
			} else {
				laneState = "lane active"
			}
			break
		}
		if dispatchSessionIsHeld(s, now) {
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

func explainStartFailure(b beads.Bead, base dispatchExplanation, now time.Time) (dispatchExplanation, bool) {
	deferReason, until, deferred := workStartDeferral(b, now)
	failures, _ := strconv.Atoi(strings.TrimSpace(b.Metadata[beadmeta.StartFailuresMetadataKey]))
	if failures <= 0 {
		failures, _ = strconv.Atoi(strings.TrimSpace(b.Metadata[beadmeta.ParkFailuresMetadataKey]))
	}
	errText := strings.TrimSpace(b.Metadata[beadmeta.StartFailureMetadataKey])
	if errText == "" {
		errText = strings.TrimSpace(b.Metadata[beadmeta.ParkReasonMetadataKey])
	}
	if !deferred && failures <= 0 {
		return dispatchExplanation{}, false
	}
	countWord := formatFailureCount(failures)
	msg := errText
	if msg == "" {
		msg = "unknown error"
	}
	base.Reason = dispatchReasonStartFailed
	base.ExitCode = 3
	base.Action = "inspect start error"
	switch {
	case deferReason == TraceReasonParked:
		base.Line = fmt.Sprintf("not claimed: %s start failed %s: %s; parked", b.ID, countWord, msg)
	case !until.IsZero():
		base.Line = fmt.Sprintf("not claimed: %s start failed %s: %s; next try %s", b.ID, countWord, msg, until.UTC().Format(time.RFC3339))
	default:
		base.Line = fmt.Sprintf("not claimed: %s start failed %s: %s", b.ID, countWord, msg)
	}
	return base, true
}

type dispatchBusySession struct {
	info    sessionpkg.Info
	claimID string
	work    beads.Bead
	hasWork bool
}

type dispatchBoundSession struct {
	info      sessionpkg.Info
	oldID     string
	oldStatus string
}

func explainTargetLaneSessions(in dispatchExplainInput, base dispatchExplanation, sessions []sessionpkg.Info, now time.Time) dispatchExplanation {
	matched := matchingTargetSessions(sessions, base.Target)
	sort.Slice(matched, func(i, j int) bool { return matched[i].ID < matched[j].ID })

	var liveIdle []sessionpkg.Info
	var liveBusy []dispatchBusySession
	var held []sessionpkg.Info
	var bound []dispatchBoundSession
	var asleep []sessionpkg.Info

	for _, s := range matched {
		if dispatchSessionIsLiveWith(in, s) {
			owns, claimID := dispatchSessionLiveClaim(in, s)
			if owns && claimID != "" {
				w, hasW := lookupDispatchWorkBead(in, claimID)
				liveBusy = append(liveBusy, dispatchBusySession{
					info:    s,
					claimID: claimID,
					work:    w,
					hasWork: hasW,
				})
			} else {
				liveIdle = append(liveIdle, s)
			}
			continue
		}
		if wb, ok := detectWorkspaceBoundSession(in, s, base.BeadID); ok {
			bound = append(bound, wb)
			continue
		}
		if dispatchSessionIsHeld(s, now) {
			held = append(held, s)
			continue
		}
		asleep = append(asleep, s)
	}

	// Row 11: Live idle session exists and has not claimed the routed ticket.
	// This is explain's wider live-idle classification (covering both pools and
	// fixed lanes), separate from doctor's pool-idle-routed-work check.
	if len(liveIdle) > 0 {
		s := liveIdle[0]
		idleNames := make([]string, 0, len(liveIdle))
		for _, idle := range liveIdle {
			name := strings.TrimSpace(idle.SessionName)
			if name == "" {
				name = idle.ID
			}
			idleNames = append(idleNames, name)
		}
		sort.Strings(idleNames)
		startedAt := sessionAwakeStartTime(s)
		base.Reason = dispatchReasonSessionStartedNoClaim
		base.SessionID = s.ID
		base.Incarnation = strings.TrimSpace(s.ContinuationEpoch)
		base.ExitCode = 3
		base.Action = "nudge or inspect session"
		base.IdleInstances = idleNames
		if !startedAt.IsZero() {
			startedAgo := dispatchAgeSeconds(now, startedAt)
			base.Line = fmt.Sprintf("not claimed after %s: %s (%s started %d s ago and has not run its claim)",
				formatDispatchAge(base.AgeSeconds, base.AgeApprox), base.BeadID, s.ID, startedAgo)
		} else {
			base.Line = fmt.Sprintf("not claimed after %s: %s (%s is active and has not run its claim)",
				formatDispatchAge(base.AgeSeconds, base.AgeApprox), base.BeadID, s.ID)
		}
		return base
	}

	// Rows 5 & 4: All capacity on the target lane holds other tickets.
	// When a pool is unlimited (poolCap == 0) or still has unused capacity
	// (len(liveBusy) < poolCap), fall through so an asleep/held/bound slot or
	// spare-capacity message explains why a new session has not claimed it.
	agentCfg := findDispatchAgentConfig(in.Cfg, base.Target)
	poolCap := dispatchPoolCapacity(in.Cfg, agentCfg, len(liveBusy))
	if len(liveBusy) > 0 {
		if poolCap > 1 && len(liveBusy) >= poolCap {
			heldIDs := make([]string, 0, len(liveBusy))
			for _, bs := range liveBusy {
				heldIDs = append(heldIDs, bs.claimID)
			}
			sort.Strings(heldIDs)
			base.Reason = dispatchReasonPoolFull
			base.Queued = true
			base.ExitCode = 3
			base.Behind = strings.Join(heldIDs, ",")
			base.Action = "wait"
			base.Line = fmt.Sprintf("queued: %s in %s (%d of %d sessions hold tickets: %s)",
				base.BeadID, base.Target, len(liveBusy), poolCap, strings.Join(heldIDs, ", "))
			return base
		}
		if poolCap == 1 {
			bs := liveBusy[0]
			sinceTime := workClaimedTime(bs.work, bs.hasWork)
			sinceDesc := "in progress"
			if !sinceTime.IsZero() {
				sinceDesc = fmt.Sprintf("in progress since %s", sinceTime.UTC().Format("15:04Z"))
				base.BehindSince = sinceTime.UTC().Format(time.RFC3339)
			}
			base.Reason = dispatchReasonLaneBusy
			base.Queued = true
			base.ExitCode = 3
			base.SessionID = bs.info.ID
			base.Incarnation = strings.TrimSpace(bs.info.ContinuationEpoch)
			base.Behind = bs.claimID
			base.Action = "wait"
			base.Line = fmt.Sprintf("queued: %s behind %s (%s) on %s", base.BeadID, bs.claimID, sinceDesc, bs.info.ID)
			return base
		}
	}

	// Row 2 (eligible asleep slot): In a multi-session pool, an available asleep
	// slot must not be suppressed behind a held or workspace-bound sibling slot.
	if len(asleep) > 0 {
		a := asleep[0]
		base.Reason = dispatchReasonLaneAsleep
		base.ExitCode = 3
		base.Action = "wake lane"
		base.SessionID = a.ID
		base.Incarnation = strings.TrimSpace(a.ContinuationEpoch)
		wakeNote := "no wake requested"
		if strings.TrimSpace(a.WakeRequest) != "" || in.WakeRequested {
			wakeNote = "wake requested"
		}
		base.Line = fmt.Sprintf("not claimed after %s: %s (%s is asleep; %s)",
			formatDispatchAge(base.AgeSeconds, base.AgeApprox), base.BeadID, a.ID, wakeNote)
		return base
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
		base.Line = fmt.Sprintf("not claimed: %s (%s is bound to %s (%s) and drains at each wake)",
			base.BeadID, wb.info.ID, wb.oldID, wb.oldStatus)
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
		if reasonStr == "" {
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

	// Row 2: No existing asleep slot — either pool has spare capacity beside live
	// busy sessions, or lane has no live session yet.
	base.Reason = dispatchReasonLaneAsleep
	base.ExitCode = 3
	base.Action = "wake lane"
	if len(liveBusy) > 0 {
		if poolCap > 0 {
			base.Line = fmt.Sprintf("not claimed after %s: %s (%d of %d sessions busy on %s; waiting for another session)",
				formatDispatchAge(base.AgeSeconds, base.AgeApprox), base.BeadID, len(liveBusy), poolCap, base.Target)
		} else {
			base.Line = fmt.Sprintf("not claimed after %s: %s (%d active session(s) on %s; waiting for another session)",
				formatDispatchAge(base.AgeSeconds, base.AgeApprox), base.BeadID, len(liveBusy), base.Target)
		}
		return base
	}
	base.Line = fmt.Sprintf("not claimed after %s: %s (lane %s is asleep; no live session)",
		formatDispatchAge(base.AgeSeconds, base.AgeApprox), base.BeadID, base.Target)
	return base
}

func loadDispatchSessions(in dispatchExplainInput) []sessionpkg.Info {
	if in.Sessions != nil {
		return in.Sessions
	}
	sessStore := in.SessionStore
	if sessStore == nil {
		return nil
	}
	infos, err := sessionFrontDoor(sessStore).List("", "")
	if err != nil {
		return nil
	}
	return infos
}

func dispatchSessionIsLive(info sessionpkg.Info) bool {
	if info.Closed {
		return false
	}
	if !poolSessionIsLiveInfo(info) {
		return false
	}
	switch strings.TrimSpace(info.MetadataState) {
	case "closed", "archived", "suspended", "failed-create", "quarantined", "creating", "start-pending":
		return false
	}
	return true
}

func dispatchSessionIsLiveWith(in dispatchExplainInput, info sessionpkg.Info) bool {
	if !dispatchSessionIsLive(info) {
		return false
	}
	if in.SessionLiveProbe == nil {
		return true
	}
	if in.LiveCache != nil && info.ID != "" {
		if cached, ok := in.LiveCache[info.ID]; ok {
			if cached.known {
				return cached.val
			}
			return true
		}
	}
	live, known := in.SessionLiveProbe(info)
	if in.LiveCache != nil && info.ID != "" {
		in.LiveCache[info.ID] = dispatchCachedProbe{val: live, known: known}
	}
	if known {
		return live
	}
	return true
}

func dispatchSessionIsHeld(info sessionpkg.Info, now time.Time) bool {
	if until, ok := parseRFC3339Metadata(info.HeldUntil); ok && now.Before(until) {
		return true
	}
	if until, ok := parseRFC3339Metadata(info.QuarantinedUntil); ok && now.Before(until) {
		return true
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

func resolveDispatchSessionStore(in dispatchExplainInput, sessionID string) beads.Store {
	if in.SessionStores != nil {
		if s := in.SessionStores[sessionID]; s != nil {
			return s
		}
	}
	return in.SessionStore
}

// dispatchSessionLiveClaim reuses sessionOwnsLiveClaim and
// claimedWorkStillHeldBy from session_ownership.go to determine whether a live
// session currently holds a work bead. Only an authoritative
// current_claim_bead_id (never a trigger-only spawn hint) proves a live claim.
func dispatchSessionLiveClaim(in dispatchExplainInput, info sessionpkg.Info) (bool, string) {
	sid := strings.TrimSpace(info.ID)
	if sid == "" {
		return false, ""
	}
	if in.ClaimCache != nil {
		if cached, ok := in.ClaimCache[sid]; ok {
			return cached.owns, cached.claimID
		}
	}
	store := resolveDispatchSessionStore(in, sid)
	var owns bool
	var claimID string
	if store != nil {
		var err error
		owns, claimID, err = sessionOwnsLiveClaim(in.CityPath, in.Cfg, store, in.RigStores, info)
		if err != nil && errors.Is(err, beads.ErrNotFound) && len(in.RigStores) > 0 {
			for _, rs := range in.RigStores {
				if rs == nil || rs == store {
					continue
				}
				o2, c2, e2 := sessionOwnsLiveClaim(in.CityPath, in.Cfg, rs, in.RigStores, info)
				if e2 == nil {
					owns, claimID, err = o2, c2, nil
					break
				}
			}
		}
		if err == nil && owns && claimID != "" {
			if in.ClaimCache != nil {
				in.ClaimCache[sid] = dispatchCachedClaim{owns: true, claimID: claimID}
			}
			return true, claimID
		}
		if claimID != "" {
			if work, ok := lookupDispatchWorkBead(in, claimID); ok {
				held := claimedWorkStillHeldBy(work, sid)
				if in.ClaimCache != nil {
					in.ClaimCache[sid] = dispatchCachedClaim{owns: held, claimID: claimID}
				}
				return held, claimID
			}
		}
	}
	if in.ClaimCache != nil {
		in.ClaimCache[sid] = dispatchCachedClaim{owns: false, claimID: ""}
	}
	return false, ""
}

func dispatchLaneBusyClaim(in dispatchExplainInput, sessions []sessionpkg.Info, target string) (string, bool) {
	for _, s := range matchingTargetSessions(sessions, target) {
		if !dispatchSessionIsLiveWith(in, s) {
			continue
		}
		if owns, claimID := dispatchSessionLiveClaim(in, s); owns && claimID != "" {
			return claimID, true
		}
	}
	return "", false
}

func detectWorkspaceBoundSession(in dispatchExplainInput, info sessionpkg.Info, currentBeadID string) (dispatchBoundSession, bool) {
	if !isDrainedSessionInfo(info) {
		return dispatchBoundSession{}, false
	}
	var oldID string
	if store := resolveDispatchSessionStore(in, strings.TrimSpace(info.ID)); store != nil && strings.TrimSpace(info.ID) != "" {
		if id, err := sessionFrontDoor(store).CurrentClaimBeadID(info.ID); err == nil && id != "" {
			oldID = id
		}
	}
	if oldID == "" {
		oldID = strings.TrimSpace(info.TriggerBeadID)
	}
	if oldID == "" || oldID == currentBeadID {
		return dispatchBoundSession{}, false
	}
	oldWork, ok := lookupDispatchWorkBead(in, oldID)
	if !ok || oldWork.Status != "closed" {
		return dispatchBoundSession{}, false
	}
	return dispatchBoundSession{
		info:      info,
		oldID:     oldID,
		oldStatus: oldWork.Status,
	}, true
}

func dispatchNotReadyLine(in dispatchExplainInput, b beads.Bead, target string, now time.Time) (string, bool) {
	prefix := "not slung:"
	if in.StatusScan {
		if target != "" {
			prefix = fmt.Sprintf("routed to %s:", target)
		} else {
			prefix = "waiting:"
		}
	}
	if blockerDesc, blocked := dispatchBlockingDependency(in, b); blocked {
		return fmt.Sprintf("%s %s is blocked by %s", prefix, b.ID, blockerDesc), true
	}
	if b.IsBlocked != nil && *b.IsBlocked {
		return fmt.Sprintf("%s %s is blocked", prefix, b.ID), true
	}
	for _, label := range b.Labels {
		for _, holdLabel := range beadmeta.DispatchHoldLabels {
			if strings.TrimSpace(label) == holdLabel {
				return fmt.Sprintf("%s %s is under hold label %s", prefix, b.ID, holdLabel), true
			}
		}
	}
	if b.IndefinitelyDeferred || b.Status == "deferred" || beads.IsDeferred(b, now) {
		if b.DeferUntil != nil && now.Before(*b.DeferUntil) {
			return fmt.Sprintf("%s %s is deferred until %s", prefix, b.ID, b.DeferUntil.UTC().Format(time.RFC3339)), true
		}
		return fmt.Sprintf("%s %s is deferred", prefix, b.ID), true
	}
	if until, ok := parseRFC3339Metadata(b.Metadata[beadmeta.BudgetDeferredUntilMetadataKey]); ok && now.Before(until) {
		return fmt.Sprintf("%s %s is deferred until %s", prefix, b.ID, until.UTC().Format(time.RFC3339)), true
	}
	if b.Status == "blocked" {
		return fmt.Sprintf("%s %s is blocked", prefix, b.ID), true
	}
	return "", false
}

func dispatchBlockingDependency(in dispatchExplainInput, b beads.Bead) (string, bool) {
	deps := make([]beads.Dep, 0, len(b.Dependencies))
	type depKey struct {
		typ string
		id  string
	}
	seen := make(map[depKey]bool, len(b.Dependencies))
	for _, dep := range b.Dependencies {
		k := depKey{typ: strings.TrimSpace(dep.Type), id: strings.TrimSpace(dep.DependsOnID)}
		if k.id == "" || seen[k] {
			continue
		}
		seen[k] = true
		deps = append(deps, dep)
	}
	if in.WorkStore != nil && strings.TrimSpace(b.ID) != "" {
		if storeDeps, err := in.WorkStore.DepList(b.ID, "down"); err == nil {
			for _, dep := range storeDeps {
				k := depKey{typ: strings.TrimSpace(dep.Type), id: strings.TrimSpace(dep.DependsOnID)}
				if k.id == "" || seen[k] {
					continue
				}
				seen[k] = true
				deps = append(deps, dep)
			}
		}
	}

	for _, dep := range deps {
		depType := strings.TrimSpace(dep.Type)
		switch depType {
		case "", "blocks", "waits-for", "conditional-blocks":
		default:
			continue
		}
		// When the backing store already computed readiness and reported
		// IsBlocked == false, a waits-for gate is satisfied even while its
		// spawner bead remains open.
		if depType == "waits-for" && b.IsBlocked != nil && !*b.IsBlocked {
			continue
		}
		depID := strings.TrimSpace(dep.DependsOnID)
		if depID == "" {
			continue
		}
		blocker, ok := lookupDispatchWorkBead(in, depID)
		if !ok {
			return fmt.Sprintf("%s (unresolved)", depID), true
		}
		if blocker.Status == "pinned" {
			continue
		}
		if blocker.Status != "closed" {
			return fmt.Sprintf("%s (%s)", blocker.ID, blocker.Status), true
		}
		if strings.TrimSpace(blocker.Metadata[beadmeta.OutcomeMetadataKey]) == "fail" {
			return fmt.Sprintf("%s (closed, failed)", blocker.ID), true
		}
		if strings.TrimSpace(blocker.Metadata[beadmeta.WorkOutcomeMetadataKey]) == "blocked" {
			return fmt.Sprintf("%s (closed, blocked)", blocker.ID), true
		}
	}
	return "", false
}

func lookupDispatchWorkBead(in dispatchExplainInput, id string) (beads.Bead, bool) {
	id = strings.TrimSpace(id)
	if id == "" {
		return beads.Bead{}, false
	}
	if in.WorkByID != nil {
		if b, ok := in.WorkByID[id]; ok {
			return b, true
		}
	}
	if in.WorkStore != nil {
		if b, err := liveBeadRead(in.WorkStore, id); err == nil {
			return b, true
		}
	}
	for _, rs := range in.RigStores {
		if rs == nil || rs == in.WorkStore {
			continue
		}
		if b, err := liveBeadRead(rs, id); err == nil {
			return b, true
		} else if !errors.Is(err, beads.ErrNotFound) {
			continue
		}
	}
	return beads.Bead{}, false
}

func sessionMatchesDispatchTarget(s sessionpkg.Info, target string) bool {
	target = strings.TrimSpace(target)
	if target == "" {
		return false
	}
	if strings.TrimSpace(s.Template) == target ||
		strings.TrimSpace(s.Alias) == target ||
		strings.TrimSpace(s.AgentName) == target ||
		strings.TrimSpace(s.ID) == target {
		return true
	}
	for _, id := range sessionpkg.AssigneeIdentities(s) {
		if id == target {
			return true
		}
	}
	return false
}

func matchingTargetSessions(sessions []sessionpkg.Info, target string) []sessionpkg.Info {
	target = strings.TrimSpace(target)
	if target == "" {
		return nil
	}
	var out []sessionpkg.Info
	for _, s := range sessions {
		if s.Closed {
			continue
		}
		if sessionMatchesDispatchTarget(s, target) {
			out = append(out, s)
		}
	}
	return out
}

func findDispatchSession(sessions []sessionpkg.Info, key string) (sessionpkg.Info, bool) {
	key = strings.TrimSpace(key)
	if key == "" {
		return sessionpkg.Info{}, false
	}
	for _, s := range sessions {
		if s.ID == key || strings.TrimSpace(s.SessionName) == key || strings.TrimSpace(s.Alias) == key {
			return s, true
		}
		for _, ident := range sessionpkg.AssigneeIdentities(s) {
			if ident == key {
				return s, true
			}
		}
	}
	return sessionpkg.Info{}, false
}

func findDispatchAgentConfig(cfg *config.City, target string) *config.Agent {
	if cfg == nil || target == "" {
		return nil
	}
	for i := range cfg.Agents {
		if cfg.Agents[i].QualifiedName() == target || cfg.Agents[i].Name == target {
			return &cfg.Agents[i]
		}
	}
	return nil
}

// dispatchPoolCapacity resolves the target lane's effective active-session cap
// via Agent.ResolvedMaxActiveSessions. A return value of 0 means unlimited.
func dispatchPoolCapacity(cfg *config.City, agentCfg *config.Agent, liveBusyCount int) int {
	if agentCfg != nil {
		capPtr := agentCfg.ResolvedMaxActiveSessions(cfg)
		if capPtr == nil || *capPtr < 0 {
			return 0
		}
		return *capPtr
	}
	if liveBusyCount > 1 {
		return liveBusyCount
	}
	return 1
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

func workClaimedTime(work beads.Bead, ok bool) time.Time {
	if !ok {
		return time.Time{}
	}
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
