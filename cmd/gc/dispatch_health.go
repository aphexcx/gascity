package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/storeref"
)

const (
	dispatchDirName        = "dispatch"
	dispatchHealthFileName = "never-silent-health.json"
	dispatchHealthStaleAge = 90 * time.Second

	dispatchHealthStateOK       = "ok"
	dispatchHealthStateDegraded = "degraded"
	dispatchHealthStateOverdue  = "overdue"
)

type dispatchItemState string

const (
	dispatchItemStateOverdue dispatchItemState = "overdue"
	dispatchItemStateQueued  dispatchItemState = "queued"
	dispatchItemStateInTurn  dispatchItemState = "in_turn"
)

// dispatchHealth is the JSON structure written atomically to
// .gc/dispatch/never-silent-health.json by gc dispatch tick.
//
// Privacy invariant: this file carries identifiers, reason codes, states,
// counts, and timestamps only—never a bead title, description, mail subject,
// or mail body.
type dispatchHealth struct {
	State             string               `json:"state"`
	CheckedAt         string               `json:"checked_at"`
	BoundSeconds      int64                `json:"bound_seconds"`
	BoundMS           int64                `json:"bound_ms,omitempty"`
	QueueBoundSeconds int64                `json:"queue_bound_seconds,omitempty"`
	QueueBoundMS      int64                `json:"queue_bound_ms,omitempty"`
	OverdueCount      int                  `json:"overdue_count"`
	QueuedCount       int                  `json:"queued_count"`
	InTurnCount       int                  `json:"in_turn_count"`
	SkippedScopes     []string             `json:"skipped_scopes,omitempty"`
	Items             []dispatchHealthItem `json:"items"`
}

// dispatchHealthItem records one overdue, queued, or in-turn ticket or mail
// without any user-authored prose fields.
type dispatchHealthItem struct {
	Kind         string `json:"kind"`
	ID           string `json:"id"`
	Scope        string `json:"scope,omitempty"`
	Target       string `json:"target,omitempty"`
	State        string `json:"state"`
	Reason       string `json:"reason"`
	SessionID    string `json:"session_id,omitempty"`
	Incarnation  string `json:"incarnation,omitempty"`
	Behind       string `json:"behind,omitempty"`
	BehindSince  string `json:"behind_since,omitempty"`
	AgeSeconds   int64  `json:"age_seconds"`
	AgeApprox    bool   `json:"age_approx,omitempty"`
	BoundSeconds int64  `json:"bound_seconds"`
	BoundMS      int64  `json:"bound_ms,omitempty"`
	Action       string `json:"action,omitempty"`
}

// dispatchScanOptions carries read-only store handles and configuration for
// buildDispatchHealth, runDispatchStatus, and runDispatchTick.
type dispatchScanOptions struct {
	CityPath         string
	Cfg              *config.City
	Now              time.Time
	CityStore        beads.Store
	RigStores        map[string]beads.Store
	SkippedScopes    []string
	SessionStore     beads.Store
	MailStore        beads.Store
	Events           events.Recorder
	SessionIdleProbe func(sessionpkg.Info) (idle bool, known bool)
	SessionLiveProbe func(sessionpkg.Info) (live bool, known bool)
	MailPasteFunc    dispatchMailPasteFunc
}

func dispatchSubSecondMS(d time.Duration) int64 {
	if d > 0 && (d < time.Second || d%time.Second != 0) {
		return d.Milliseconds()
	}
	return 0
}

func dispatchExactAge(now, ref time.Time) time.Duration {
	if ref.IsZero() {
		return 0
	}
	age := now.Sub(ref)
	if age < 0 {
		return 0
	}
	return age
}

func dispatchHealthPath(cityPath string) string {
	return filepath.Join(cityPath, ".gc", dispatchDirName, dispatchHealthFileName)
}

// buildDispatchHealth performs a read-only sweep of routed tickets (open and
// in_progress) and notified unacked mail, classifying tickets through
// explainDispatch so status and health can never disagree.
func buildDispatchHealth(opts dispatchScanOptions) (dispatchHealth, []dispatchExplanation, error) {
	now := opts.Now.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}
	claimBound := config.DefaultDispatchClaimBound
	queueBound := config.DefaultDispatchQueueBound
	if opts.Cfg != nil {
		claimBound = opts.Cfg.Dispatch.ClaimBoundDuration()
		queueBound = opts.Cfg.Dispatch.QueueBoundDuration()
	}

	health := dispatchHealth{
		State:             dispatchHealthStateOK,
		CheckedAt:         now.Format(time.RFC3339),
		BoundSeconds:      int64(claimBound.Seconds()),
		BoundMS:           dispatchSubSecondMS(claimBound),
		QueueBoundSeconds: int64(queueBound.Seconds()),
		QueueBoundMS:      dispatchSubSecondMS(queueBound),
		SkippedScopes:     normalizeDispatchSkippedScopes(opts.SkippedScopes),
		Items:             []dispatchHealthItem{},
	}

	sessStore := opts.SessionStore
	if sessStore == nil && opts.CityStore != nil {
		sessStore = cliSessionStore(opts.CityStore, opts.Cfg, opts.CityPath)
	}
	mailStore := opts.MailStore
	if mailStore == nil && opts.CityStore != nil {
		mailStore = cliMailStore(opts.CityStore, opts.Cfg, opts.CityPath).Store
	}

	sessions, sessionStores, sessSkipped, err := collectDispatchSessions(sessStore, opts.RigStores)
	if err != nil {
		return dispatchHealth{}, nil, err
	}
	if len(sessSkipped) > 0 {
		health.SkippedScopes = normalizeDispatchSkippedScopes(health.SkippedScopes, sessSkipped)
	}

	workLegs := collectDispatchWorkLegs(opts)

	type storeBeadKey struct {
		store beads.Store
		id    string
	}
	type routedEntry struct {
		bead       beads.Bead
		store      beads.Store
		legIndex   int
		scopeLabel string
	}
	workByStore := make(map[beads.Store]map[string]beads.Bead)
	routedByKey := make(map[storeBeadKey]routedEntry)

	for legIdx, leg := range workLegs {
		ws := leg.store
		if ws == nil {
			continue
		}
		storeWork := workByStore[ws]
		if storeWork == nil {
			storeWork = make(map[string]beads.Bead)
			workByStore[ws] = storeWork
		}
		legFailed := false
		for _, status := range []string{"open", "in_progress"} {
			items, err := beads.HandlesFor(ws).Live.List(beads.ListQuery{
				Status:   status,
				TierMode: beads.FederatedReadTier,
			})
			if err != nil {
				if leg.onError == storeref.PolicyPartialDegrade {
					health.SkippedScopes = normalizeDispatchSkippedScopes(health.SkippedScopes, []string{leg.label})
					legFailed = true
					break
				}
				return dispatchHealth{}, nil, fmt.Errorf("listing %s work: %w", status, err)
			}
			for _, b := range items {
				if _, exists := storeWork[b.ID]; !exists {
					storeWork[b.ID] = b
				}
				if b.Type == "session" || b.Type == "message" {
					continue
				}
				if dispatchRoutedTarget(b) == "" {
					continue
				}
				key := storeBeadKey{store: ws, id: b.ID}
				if _, exists := routedByKey[key]; !exists {
					routedByKey[key] = routedEntry{bead: b, store: ws, legIndex: legIdx, scopeLabel: leg.label}
				}
			}
		}
		if legFailed {
			continue
		}
	}

	entries := make([]routedEntry, 0, len(routedByKey))
	for _, entry := range routedByKey {
		entries = append(entries, entry)
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].bead.ID != entries[j].bead.ID {
			return entries[i].bead.ID < entries[j].bead.ID
		}
		return entries[i].legIndex < entries[j].legIndex
	})

	claimCache := make(map[string]dispatchCachedClaim)
	liveCache := make(map[string]dispatchCachedProbe)
	var explanations []dispatchExplanation
	for _, entry := range entries {
		exp := explainDispatch(dispatchExplainInput{
			Bead:             entry.bead,
			Now:              now,
			Cfg:              opts.Cfg,
			CityPath:         opts.CityPath,
			SessionStore:     sessStore,
			SessionStores:    sessionStores,
			WorkStore:        entry.store,
			RigStores:        opts.RigStores,
			Sessions:         sessions,
			WorkByID:         workByStore[entry.store],
			StatusScan:       true,
			ClaimCache:       claimCache,
			SessionLiveProbe: opts.SessionLiveProbe,
			LiveCache:        liveCache,
		})
		if exp.Reason == dispatchReasonClaimed {
			continue
		}
		explanations = append(explanations, exp)

		age := dispatchExactAge(now, exp.DispatchedAt)
		if exp.Queued {
			itemState := dispatchItemStateQueued
			if age >= queueBound {
				itemState = dispatchItemStateOverdue
				health.OverdueCount++
			} else {
				health.QueuedCount++
			}
			health.Items = append(health.Items, dispatchHealthItem{
				Kind:         "ticket",
				ID:           exp.BeadID,
				Scope:        entry.scopeLabel,
				Target:       exp.Target,
				State:        string(itemState),
				Reason:       string(exp.Reason),
				SessionID:    exp.SessionID,
				Incarnation:  exp.Incarnation,
				Behind:       exp.Behind,
				BehindSince:  exp.BehindSince,
				AgeSeconds:   exp.AgeSeconds,
				AgeApprox:    exp.AgeApprox,
				BoundSeconds: int64(queueBound.Seconds()),
				BoundMS:      dispatchSubSecondMS(queueBound),
				Action:       exp.Action,
			})
			continue
		}
		if age >= claimBound {
			health.OverdueCount++
			health.Items = append(health.Items, dispatchHealthItem{
				Kind:         "ticket",
				ID:           exp.BeadID,
				Scope:        entry.scopeLabel,
				Target:       exp.Target,
				State:        string(dispatchItemStateOverdue),
				Reason:       string(exp.Reason),
				SessionID:    exp.SessionID,
				Incarnation:  exp.Incarnation,
				Behind:       exp.Behind,
				BehindSince:  exp.BehindSince,
				AgeSeconds:   exp.AgeSeconds,
				AgeApprox:    exp.AgeApprox,
				BoundSeconds: int64(claimBound.Seconds()),
				BoundMS:      dispatchSubSecondMS(claimBound),
				Action:       exp.Action,
			})
		}
	}

	if mailStore != nil {
		if err := appendDispatchMailHealthItems(&health, mailStore, sessions, opts, now, claimBound, queueBound, liveCache); err != nil {
			return dispatchHealth{}, nil, err
		}
	}

	switch {
	case health.OverdueCount > 0:
		health.State = dispatchHealthStateOverdue
	case len(health.SkippedScopes) > 0:
		health.State = dispatchHealthStateDegraded
	}
	return health, explanations, nil
}

func appendDispatchMailHealthItems(
	health *dispatchHealth,
	mailStore beads.Store,
	sessions []sessionpkg.Info,
	opts dispatchScanOptions,
	now time.Time,
	claimBound, queueBound time.Duration,
	liveCache map[string]dispatchCachedProbe,
) error {
	msgs, err := beads.HandlesFor(mailStore).Live.List(beads.ListQuery{
		Type:     "message",
		Status:   "open",
		TierMode: beads.FederatedReadTier,
	})
	if err != nil {
		return fmt.Errorf("listing notified mail: %w", err)
	}
	sort.Slice(msgs, func(i, j int) bool { return msgs[i].ID < msgs[j].ID })

	idleCache := make(map[string]dispatchCachedProbe)
	liveIn := dispatchExplainInput{
		SessionLiveProbe: opts.SessionLiveProbe,
		LiveCache:        liveCache,
	}

	for _, m := range msgs {
		if strings.TrimSpace(m.Metadata["mail.notify"]) != "true" {
			continue
		}
		if strings.TrimSpace(m.Metadata["mail.returned_at"]) != "" {
			continue
		}
		readerKey := strings.TrimSpace(m.Metadata["mail.reader_session"])
		if readerKey == "" {
			readerKey = strings.TrimSpace(m.Assignee)
		}
		sess, found := findDispatchMailReaderSession(sessions, m)
		if mailIsCurrentlyAcked(m, sess, found) {
			continue
		}
		sentAt := mailSentTime(m)
		ageSeconds := dispatchAgeSeconds(now, sentAt)
		age := dispatchExactAge(now, sentAt)

		sessID := readerKey
		var incarnation string
		if found {
			sessID = sess.ID
			incarnation = strings.TrimSpace(sess.ContinuationEpoch)
		}

		sessLive := found && dispatchSessionIsLiveWith(liveIn, sess)

		// Rule 4: Only a live Claude session observed in turn gets the
		// queue_bound (30m) grace. Codex, Gemini, and other providers cannot have
		// turn busyness observed by gc, so their mail uses claim_bound (3m).
		if sessLive && dispatchSessionIsClaude(sess, opts.Cfg) && opts.SessionIdleProbe != nil {
			cached, ok := idleCache[sess.ID]
			if !ok {
				idle, known := opts.SessionIdleProbe(sess)
				cached = dispatchCachedProbe{val: idle, known: known}
				idleCache[sess.ID] = cached
			}
			if cached.known && !cached.val {
				if age >= queueBound {
					health.OverdueCount++
					health.Items = append(health.Items, dispatchHealthItem{
						Kind:         "mail",
						ID:           m.ID,
						Scope:        "city",
						Target:       strings.TrimSpace(sess.Template),
						State:        string(dispatchItemStateOverdue),
						Reason:       "mail_in_turn_overdue",
						SessionID:    sessID,
						Incarnation:  incarnation,
						AgeSeconds:   ageSeconds,
						BoundSeconds: int64(queueBound.Seconds()),
						BoundMS:      dispatchSubSecondMS(queueBound),
						Action:       "inspect busy session",
					})
				} else {
					health.InTurnCount++
					health.Items = append(health.Items, dispatchHealthItem{
						Kind:         "mail",
						ID:           m.ID,
						Scope:        "city",
						Target:       strings.TrimSpace(sess.Template),
						State:        string(dispatchItemStateInTurn),
						Reason:       "in_turn",
						SessionID:    sessID,
						Incarnation:  incarnation,
						AgeSeconds:   ageSeconds,
						BoundSeconds: int64(queueBound.Seconds()),
						BoundMS:      dispatchSubSecondMS(queueBound),
						Action:       "wait",
					})
				}
				continue
			}
		}

		if age >= claimBound {
			reason := "mail_unacked"
			action := "check reader session"
			switch {
			case !sessLive:
				reason = string(dispatchReasonHolderGone)
			case strings.EqualFold(strings.TrimSpace(sess.Transport), config.SessionTransportACP):
				reason = "acp_no_paste"
			case !dispatchSessionEligibleForMailPaste(sess, opts.Cfg):
				reason = "no_pane_probe"
			case mailHasAttemptForIncarnation(m.Metadata, sess.ID, incarnation, "paste"):
				reason = "idle_unacked"
				action = "pasted"
			}
			health.OverdueCount++
			health.Items = append(health.Items, dispatchHealthItem{
				Kind:         "mail",
				ID:           m.ID,
				Scope:        "city",
				Target:       strings.TrimSpace(sess.Template),
				State:        string(dispatchItemStateOverdue),
				Reason:       reason,
				SessionID:    sessID,
				Incarnation:  incarnation,
				AgeSeconds:   ageSeconds,
				BoundSeconds: int64(claimBound.Seconds()),
				BoundMS:      dispatchSubSecondMS(claimBound),
				Action:       action,
			})
		}
	}
	return nil
}

func dispatchSessionIsClaude(info sessionpkg.Info, cfg *config.City) bool {
	var fallback string
	if agentCfg := sessionAgentConfigInfo(cfg, info); agentCfg != nil {
		fallback = agentCfg.Provider
	}
	return strings.EqualFold(strings.TrimSpace(sessionpkg.ProviderFamilyFromInfo(info, fallback)), "claude")
}

// collectDispatchWorkLegs assembles the work-store legs for dispatch scans via
// the canonical RoutedWork residency plan when cityPath is available (so split
// cities include their relocated graph binding), falling back to deduplicated
// city+rig stores for in-memory unit tests without a city directory.
//
// residency:allow — delegates to readyFederationLegs (Plan(RoutedWork)) when a
// city path is present; the CityPath=="" fallback only iterates caller-supplied
// test stores with no residency resolution.
func collectDispatchWorkLegs(opts dispatchScanOptions) []readyLeg {
	if opts.CityPath != "" && opts.Cfg != nil && opts.CityStore != nil {
		legs, err := readyFederationLegs(opts.CityPath, loadedCityName(opts.Cfg, opts.CityPath), opts.Cfg, opts.CityStore, opts.RigStores)
		if err == nil {
			seen := make(map[beads.Store]bool, len(legs))
			deduped := make([]readyLeg, 0, len(legs))
			for _, leg := range legs {
				if leg.store == nil || seen[leg.store] {
					continue
				}
				seen[leg.store] = true
				deduped = append(deduped, leg)
			}
			return deduped
		}
	}
	var legs []readyLeg
	seen := make(map[beads.Store]bool)
	if opts.CityStore != nil {
		legs = append(legs, readyLeg{label: "city", store: opts.CityStore, onError: storeref.PolicyFatal})
		seen[opts.CityStore] = true
	}
	if len(opts.RigStores) > 0 {
		names := make([]string, 0, len(opts.RigStores))
		for name := range opts.RigStores {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			rs := opts.RigStores[name]
			if rs == nil || seen[rs] {
				continue
			}
			legs = append(legs, readyLeg{label: "rig " + name, store: rs, onError: storeref.PolicyPartialDegrade})
			seen[rs] = true
		}
	}
	return legs
}

// residency:allow — the dispatch scan deduplicates the city store and
// non-suspended rig stores already opened by the caller; it resolves no owner.
func collectDispatchWorkStores(cityStore beads.Store, rigStores map[string]beads.Store) []beads.Store {
	var stores []beads.Store
	seen := make(map[beads.Store]bool)
	if cityStore != nil {
		stores = append(stores, cityStore)
		seen[cityStore] = true
	}
	if len(rigStores) > 0 {
		names := make([]string, 0, len(rigStores))
		for name := range rigStores {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			rs := rigStores[name]
			if rs == nil || seen[rs] {
				continue
			}
			stores = append(stores, rs)
			seen[rs] = true
		}
	}
	return stores
}

// collectDispatchSessions loads sessions from the primary session store and any
// distinct rig-local stores holding legacy rig-resident session beads, keeping
// track of each session's owning store for live claim reads.
//
// residency:allow — primary session store is resolved by cliSessionStore before
// calling here; distinct rig stores are scanned only as a legacy fallback for
// rig-resident holders.
func collectDispatchSessions(
	sessStore beads.Store,
	rigStores map[string]beads.Store,
) ([]sessionpkg.Info, map[string]beads.Store, []string, error) {
	var sessions []sessionpkg.Info
	owners := make(map[string]beads.Store)
	seenStores := make(map[beads.Store]bool)
	var skipped []string

	if sessStore != nil {
		seenStores[sessStore] = true
		list, err := sessionFrontDoor(sessStore).List("", "")
		if err != nil {
			return nil, nil, nil, fmt.Errorf("listing sessions: %w", err)
		}
		for _, info := range list {
			if _, exists := owners[info.ID]; exists {
				continue
			}
			owners[info.ID] = sessStore
			sessions = append(sessions, info)
		}
	}

	if len(rigStores) > 0 {
		names := make([]string, 0, len(rigStores))
		for name := range rigStores {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			rs := rigStores[name]
			if rs == nil || seenStores[rs] {
				continue
			}
			seenStores[rs] = true
			list, err := sessionFrontDoor(rs).List("", "")
			if err != nil {
				skipped = append(skipped, "rig "+name)
				continue
			}
			for _, info := range list {
				if _, exists := owners[info.ID]; exists {
					continue
				}
				owners[info.ID] = rs
				sessions = append(sessions, info)
			}
		}
	}
	return sessions, owners, skipped, nil
}

// writeDispatchHealth atomically writes the health JSON file via a sibling
// temp file and os.Rename so readers never observe a partial write.
func writeDispatchHealth(cityPath string, health dispatchHealth) error {
	path := dispatchHealthPath(cityPath)
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("creating dispatch state directory: %w", err)
	}
	if health.Items == nil {
		health.Items = []dispatchHealthItem{}
	}
	data, err := json.MarshalIndent(health, "", "  ")
	if err != nil {
		return fmt.Errorf("marshaling dispatch health: %w", err)
	}
	data = append(data, '\n')

	tmp, err := os.CreateTemp(dir, ".never-silent-health-*.tmp")
	if err != nil {
		return fmt.Errorf("creating dispatch health temp file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpPath) }

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("writing dispatch health temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return fmt.Errorf("closing dispatch health temp file: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		cleanup()
		return fmt.Errorf("renaming dispatch health file: %w", err)
	}
	return nil
}

// readDispatchHealth reads .gc/dispatch/never-silent-health.json if present.
func readDispatchHealth(cityPath string) (dispatchHealth, bool, error) {
	raw, err := os.ReadFile(dispatchHealthPath(cityPath))
	if err != nil {
		if os.IsNotExist(err) {
			return dispatchHealth{}, false, nil
		}
		return dispatchHealth{}, false, err
	}
	var health dispatchHealth
	if err := json.Unmarshal(raw, &health); err != nil {
		return dispatchHealth{}, true, err
	}
	return health, true, nil
}

// dispatchHealthStatusLine formats the mandatory first line of `gc dispatch status`.
// When the health file is missing, unreadable, or older than 90 seconds, it
// reports that the check is not running, and it carries any skipped rig scopes
// from either the health file or the live scan.
func dispatchHealthStatusLine(cityPath string, now time.Time, liveSkipped []string) string {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	liveNorm := normalizeDispatchSkippedScopes(liveSkipped)
	skippedSuffix := func(scopes []string) string {
		if len(scopes) == 0 {
			return ""
		}
		return fmt.Sprintf("; skipped=%s", strings.Join(scopes, ", "))
	}

	health, exists, err := readDispatchHealth(cityPath)
	if err != nil {
		return fmt.Sprintf("the check is not running (health file unreadable: %v%s)", err, skippedSuffix(liveNorm))
	}
	if !exists {
		return fmt.Sprintf("the check is not running (health file missing%s)", skippedSuffix(liveNorm))
	}
	checkedAt, ok := parseRFC3339Metadata(health.CheckedAt)
	if !ok {
		return fmt.Sprintf("the check is not running (health file missing checked_at timestamp%s)", skippedSuffix(liveNorm))
	}
	age := now.Sub(checkedAt)
	if age > dispatchHealthStaleAge {
		return fmt.Sprintf("the check is not running (last check %d s ago, at %s%s)",
			int64(age.Seconds()), health.CheckedAt, skippedSuffix(liveNorm))
	}
	skipped := normalizeDispatchSkippedScopes(health.SkippedScopes, liveNorm)
	state := health.State
	if state == dispatchHealthStateOK && len(skipped) > 0 {
		state = dispatchHealthStateDegraded
	}
	return fmt.Sprintf("dispatch check %s (checked %s; overdue=%d queued=%d in_turn=%d%s)",
		state, health.CheckedAt, health.OverdueCount, health.QueuedCount, health.InTurnCount, skippedSuffix(skipped))
}

func normalizeDispatchSkippedScopes(lists ...[]string) []string {
	seen := make(map[string]bool)
	var out []string
	for _, list := range lists {
		for _, raw := range list {
			scope := strings.TrimSpace(raw)
			if scope == "" || seen[scope] {
				continue
			}
			seen[scope] = true
			out = append(out, scope)
		}
	}
	sort.Strings(out)
	return out
}
