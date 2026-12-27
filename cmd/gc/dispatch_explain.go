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

// dispatchExplainInput holds the read-only inputs for explainDispatch.
// Callers scanning many tickets (gc dispatch status, gc dispatch tick,
// doctor pool-idle-routed-work) can preload Sessions and WorkByID to avoid
// redundant list queries.
type dispatchExplainInput struct {
	Bead         beads.Bead
	Now          time.Time
	Cfg          *config.City
	CityPath     string
	SessionStore beads.Store
	WorkStore    beads.Store
	RigStores    map[string]beads.Store

	// Optional preloaded snapshots.
	Sessions []sessionpkg.Info
	WorkByID map[string]beads.Bead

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

	// Row 7: Blocking dependency (and, when [dispatch] confirm = "on", deferral,
	// hold label, or blocked status).
	if confirmEnabled {
		if !in.Force {
			if reasonLine, blocked := dispatchNotReadyLine(in, b, now); blocked {
				base.Reason = dispatchReasonNotReady
				base.Line = reasonLine
				base.ExitCode = 2
				base.Action = "clear blocker"
				return base
			}
		}
	} else if blockerDesc, blocked := dispatchBlockingDependency(in, b); blocked {
		base.Reason = dispatchReasonNotReady
		base.Line = fmt.Sprintf("not slung: %s is blocked by %s", b.ID, blockerDesc)
		base.ExitCode = 2
		base.Action = "clear blocker"
		return base
	}

	// Row 8: Open ticket already assigned to a holder.
	if !confirmEnabled || !in.Reassign {
		if holder := strings.TrimSpace(b.Assignee); holder != "" {
			base.Reason = dispatchReasonAssigned
			base.Line = fmt.Sprintf("not slung: %s is assigned to %s; pass --reassign", b.ID, holder)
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

func explainInProgressTicket(in dispatchExplainInput, base dispatchExplanation, sessions []sessionpkg.Info) dispatchExplanation {
	confirmEnabled := dispatchExplainConfirmEnabled(in)
	b := in.Bead
	holderID := strings.TrimSpace(b.Metadata[beadmeta.SessionIDMetadataKey])
	assignee := strings.TrimSpace(b.Assignee)
	lookupKey := holderID
	if lookupKey == "" {
		lookupKey = assignee
	}
	holder, found := findDispatchSession(sessions, lookupKey)
	if !found && assignee != "" && assignee != lookupKey {
		holder, found = findDispatchSession(sessions, assignee)
	}
	if found && dispatchSessionIsLive(holder) && claimedWorkStillHeldBy(b, holder.ID) {
		owns, claimID := dispatchSessionLiveClaim(in, holder)
		claimed := !owns || claimID == "" || claimID == b.ID
		if confirmEnabled {
			claimed = owns && claimID == b.ID
		}
		if claimed {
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
			if !dispatchSessionIsLive(s) || !claimedWorkStillHeldBy(b, s.ID) {
				continue
			}
			if owns, claimID := dispatchSessionLiveClaim(in, s); owns && claimID == b.ID {
				base.Reason = dispatchReasonClaimed
				base.SessionID = s.ID
				base.Incarnation = strings.TrimSpace(s.ContinuationEpoch)
				base.ExitCode = 0
				base.Line = fmt.Sprintf("claimed: %s by %s after %s", b.ID, s.ID, formatDispatchAge(base.AgeSeconds, base.AgeApprox))
				return base
			}
		}
	}
	holderLabel := lookupKey
	if holderLabel == "" {
		holderLabel = "unknown"
	}
	base.Reason = dispatchReasonHolderGone
	base.SessionID = holderID
	base.ExitCode = 3
	base.Action = "reopen or reassign"
	base.Line = fmt.Sprintf("holder_gone: %s in progress under %s (not live) after %s",
		b.ID, holderLabel, formatDispatchAge(base.AgeSeconds, base.AgeApprox))
	return base
}

func explainAlreadyRouted(in dispatchExplainInput, base dispatchExplanation, sessions []sessionpkg.Info, now time.Time) dispatchExplanation {
	confirmEnabled := dispatchExplainConfirmEnabled(in)
	parts := []string{fmt.Sprintf("already routed: %s to %s", base.BeadID, base.Target)}
	if in.AssigneeCleared {
		parts = append(parts, "assignee cleared")
	}
	matched := matchingTargetSessions(sessions, base.Target)
	laneState := "lane asleep"
	for _, s := range matched {
		if dispatchSessionIsLive(s) {
			if busy, _ := dispatchSessionLiveClaim(in, s); busy {
				laneState = "lane busy"
			} else {
				laneState = "lane active"
			}
			break
		}
		if dispatchSessionIsHeld(s, now, confirmEnabled) {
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
	base.Line = fmt.Sprintf("not claimed: %s start failed %s: %s%s", b.ID, formatFailureCount(failures), msg, tail)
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
	confirmEnabled := dispatchExplainConfirmEnabled(in)
	matched := matchingTargetSessions(sessions, base.Target)
	sort.Slice(matched, func(i, j int) bool { return matched[i].ID < matched[j].ID })

	var liveIdle []sessionpkg.Info
	var liveBusy []dispatchBusySession
	var held []sessionpkg.Info
	var bound []dispatchBoundSession
	var asleep []sessionpkg.Info

	for _, s := range matched {
		if dispatchSessionIsLive(s) {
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
		if dispatchSessionIsHeld(s, now, confirmEnabled) {
			held = append(held, s)
			continue
		}
		asleep = append(asleep, s)
	}

	// Row 11: Live idle session exists and has not claimed the routed ticket.
	if len(liveIdle) > 0 {
		s := liveIdle[0]
		idleNames := doctorIdleInstancesForExplain(in.Cfg, base.Target, in.Bead, liveIdle)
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
	// If a multi-session pool still has unused capacity (len(liveBusy) < poolCap),
	// fall through so bound/held/asleep explains why a new slot has not claimed it.
	if len(liveBusy) > 0 {
		agentCfg := findDispatchAgentConfig(in.Cfg, base.Target)
		poolCap := dispatchPoolCapacity(agentCfg, len(liveBusy))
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
		if poolCap <= 1 {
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
		base.Line = fmt.Sprintf("not claimed after %s: %s (%s is asleep; %s)",
			formatDispatchAge(base.AgeSeconds, base.AgeApprox), base.BeadID, a.ID, wakeNote)
		return base
	}
	base.Line = fmt.Sprintf("not claimed after %s: %s (lane %s is asleep; no live session)",
		formatDispatchAge(base.AgeSeconds, base.AgeApprox), base.BeadID, base.Target)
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
	case "closed", "archived", "suspended", "failed-create", "quarantined":
		return false
	}
	return true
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

// dispatchSessionLiveClaim reuses sessionOwnsLiveClaim and
// claimedWorkStillHeldBy from session_ownership.go to determine whether a live
// session currently holds a work bead.
func dispatchSessionLiveClaim(in dispatchExplainInput, info sessionpkg.Info) (bool, string) {
	if in.SessionStore != nil && strings.TrimSpace(info.ID) != "" {
		owns, claimID, err := sessionOwnsLiveClaim(in.CityPath, in.Cfg, in.SessionStore, in.RigStores, info)
		if err == nil && owns && claimID != "" {
			return true, claimID
		}
		if claimID != "" {
			if work, ok := lookupDispatchWorkBead(in, claimID); ok {
				return claimedWorkStillHeldBy(work, info.ID), claimID
			}
		}
	}
	if trigID := strings.TrimSpace(info.TriggerBeadID); trigID != "" {
		if work, ok := lookupDispatchWorkBead(in, trigID); ok {
			return claimedWorkStillHeldBy(work, info.ID), trigID
		}
		return true, trigID
	}
	return false, ""
}

func dispatchLaneBusyClaim(in dispatchExplainInput, sessions []sessionpkg.Info, target string) (string, bool) {
	for _, s := range matchingTargetSessions(sessions, target) {
		if !dispatchSessionIsLive(s) {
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
	if in.SessionStore != nil && strings.TrimSpace(info.ID) != "" {
		if id, err := sessionFrontDoor(in.SessionStore).CurrentClaimBeadID(info.ID); err == nil && id != "" {
			oldID = id
		}
	}
	if oldID == "" {
		oldID = strings.TrimSpace(info.TriggerBeadID)
	}
	if oldID == "" || oldID == currentBeadID {
		return dispatchBoundSession{}, false
	}
	oldStatus := "closed"
	if oldWork, ok := lookupDispatchWorkBead(in, oldID); ok {
		if oldWork.Status != "closed" {
			return dispatchBoundSession{}, false
		}
		oldStatus = oldWork.Status
	}
	return dispatchBoundSession{
		info:      info,
		oldID:     oldID,
		oldStatus: oldStatus,
	}, true
}

func dispatchNotReadyLine(in dispatchExplainInput, b beads.Bead, now time.Time) (string, bool) {
	if blockerDesc, blocked := dispatchBlockingDependency(in, b); blocked {
		return fmt.Sprintf("not slung: %s is blocked by %s", b.ID, blockerDesc), true
	}
	for _, label := range b.Labels {
		for _, holdLabel := range beadmeta.DispatchHoldLabels {
			if strings.TrimSpace(label) == holdLabel {
				return fmt.Sprintf("not slung: %s is under hold label %s", b.ID, holdLabel), true
			}
		}
	}
	if b.Status == "deferred" || beads.IsDeferred(b, now) {
		if b.DeferUntil != nil && now.Before(*b.DeferUntil) {
			return fmt.Sprintf("not slung: %s is deferred until %s", b.ID, b.DeferUntil.UTC().Format(time.RFC3339)), true
		}
		return fmt.Sprintf("not slung: %s is deferred", b.ID), true
	}
	if until, ok := parseRFC3339Metadata(b.Metadata[beadmeta.BudgetDeferredUntilMetadataKey]); ok && now.Before(until) {
		return fmt.Sprintf("not slung: %s is deferred until %s", b.ID, until.UTC().Format(time.RFC3339)), true
	}
	if b.Status == "blocked" {
		return fmt.Sprintf("not slung: %s is blocked", b.ID), true
	}
	return "", false
}

func dispatchBlockingDependency(in dispatchExplainInput, b beads.Bead) (string, bool) {
	for _, dep := range b.Dependencies {
		switch strings.TrimSpace(dep.Type) {
		case "", "blocks", "waits-for", "conditional-blocks":
		default:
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
		if blocker.Status != "closed" {
			return fmt.Sprintf("%s (%s)", blocker.ID, blocker.Status), true
		}
		if strings.TrimSpace(blocker.Metadata[beadmeta.OutcomeMetadataKey]) == "fail" {
			return fmt.Sprintf("%s (closed, failed)", blocker.ID), true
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
	if key == "" {
		return sessionpkg.Info{}, false
	}
	for _, s := range sessions {
		if s.ID == key || strings.TrimSpace(s.SessionName) == key || strings.TrimSpace(s.Alias) == key {
			return s, true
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

func dispatchPoolCapacity(agentCfg *config.Agent, liveBusyCount int) int {
	if agentCfg != nil && agentCfg.MaxActiveSessions != nil && *agentCfg.MaxActiveSessions > 0 {
		return *agentCfg.MaxActiveSessions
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
