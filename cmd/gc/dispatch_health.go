package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/fsys"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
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
	QueueBoundSeconds int64                `json:"queue_bound_seconds,omitempty"`
	OverdueCount      int                  `json:"overdue_count"`
	QueuedCount       int                  `json:"queued_count"`
	InTurnCount       int                  `json:"in_turn_count"`
	SkippedScopes     []string             `json:"skipped_scopes,omitempty"`
	StoresNamed       bool                 `json:"stores_named"` // an item without a store is in the city's own; an older gc named none
	Items             []dispatchHealthItem `json:"items"`
}

// dispatchHealthItem records one overdue, queued, or in-turn ticket or mail
// without any user-authored prose fields.
type dispatchHealthItem struct {
	Kind         string `json:"kind"`
	ID           string `json:"id"`
	Store        string `json:"store,omitempty"` // "rig NAME" or "graph"; empty for the city's own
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
	Action       string `json:"action,omitempty"`
	// ReadAt is set on an overdue ticket whose store this check did not read: it is
	// what the check of that time found, and the counts leave it out.
	ReadAt string `json:"read_at,omitempty"`

	unread bool // see dispatchExplanation.Unread
}

// dispatchScanOptions carries read-only store handles and configuration for
// buildDispatchHealth, runDispatchStatus, and runDispatchTick.
type dispatchScanOptions struct {
	CityPath         string
	Cfg              *config.City
	Now              time.Time
	CityStore        beads.Store
	RigStores        map[string]beads.Store
	SkippedScopes    []string // rigs whose store did not open
	UnopenedScopes   []string // rigs whose store was not opened, being suspended
	SessionStore     beads.Store
	MailStore        beads.Store
	Events           events.Recorder
	SessionIdleProbe func(sessionpkg.Info) (idle bool, known bool)
	SessionRunning   func(sessionpkg.Info) (running bool, known bool)
	MailPasteFunc    dispatchMailPasteFunc
	MailTurnFunc     dispatchMailTurnFunc
	VisitWork        func(beads.Store, beads.Bead) // called for each open or in-progress row of the city's and the rigs' stores
}

func dispatchHealthPath(cityPath string) string {
	return filepath.Join(cityPath, ".gc", dispatchDirName, dispatchHealthFileName)
}

// buildDispatchHealth performs a read-only sweep of routed tickets (open and
// in_progress) and notified unacked mail, classifying tickets through
// explainDispatch so status and health can never disagree. An error comes with
// what was read before it: the skipped scopes and the tickets explained.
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
		QueueBoundSeconds: int64(queueBound.Seconds()),
		SkippedScopes:     normalizeDispatchSkippedScopes(opts.SkippedScopes),
		StoresNamed:       true,
		Items:             []dispatchHealthItem{},
	}

	mailStore := opts.MailStore
	if mailStore == nil && opts.CityStore != nil {
		mailStore = cliMailStore(opts.CityStore, opts.Cfg, opts.CityPath).Store
	}

	scan, err := readDispatchScan(opts)
	health.SkippedScopes = normalizeDispatchSkippedScopes(health.SkippedScopes, scan.skipped)
	if err != nil {
		return health, nil, err
	}

	unread := normalizeDispatchSkippedScopes(health.SkippedScopes, opts.UnopenedScopes)
	var explanations []dispatchExplanation
	for _, ticket := range scan.tickets() {
		exp := explainDispatch(dispatchExplainInput{
			Bead:           ticket.Bead,
			Now:            now,
			Cfg:            opts.Cfg,
			CityPath:       opts.CityPath,
			SessionStore:   opts.SessionStore,
			WorkStore:      ticket.leg.store,
			RigStores:      opts.RigStores,
			Scanned:        scan.sessions,
			Work:           scan.work,
			Unread:         unread,
			UnreadSessions: health.SkippedScopes,
			Running:        opts.SessionRunning,
		})
		if exp.Reason == dispatchReasonClaimed {
			continue
		}
		if ticket.ambiguous {
			exp.Line += " [" + ticket.leg.scope + "]"
		}
		explanations = append(explanations, exp)
		var itemStore string
		if ticket.leg.scope != dispatchCityScope {
			itemStore = ticket.leg.scope
		}

		age := time.Duration(exp.AgeSeconds) * time.Second
		if exp.Queued {
			itemState := dispatchItemStateQueued
			if age >= queueBound {
				itemState = dispatchItemStateOverdue
			}
			health.Items = append(health.Items, dispatchHealthItem{
				Kind:         "ticket",
				ID:           exp.BeadID,
				Store:        itemStore,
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
				Action:       exp.Action,
				unread:       exp.Unread,
			})
			continue
		}
		if age >= claimBound {
			health.Items = append(health.Items, dispatchHealthItem{
				Kind:         "ticket",
				ID:           exp.BeadID,
				Store:        itemStore,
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
				Action:       exp.Action,
				unread:       exp.Unread,
			})
		}
	}

	if mailStore != nil {
		if err := appendDispatchMailHealthItems(&health, mailStore, scan.readers(), opts, now, claimBound, queueBound); err != nil {
			return health, explanations, err
		}
	}

	health.count()
	return health, explanations, nil
}

// count sums up the items this check has read.
func (h *dispatchHealth) count() {
	h.OverdueCount, h.QueuedCount, h.InTurnCount = 0, 0, 0
	for _, item := range h.Items {
		switch {
		case item.ReadAt != "":
		case item.State == string(dispatchItemStateOverdue):
			h.OverdueCount++
		case item.State == string(dispatchItemStateQueued):
			h.QueuedCount++
		case item.State == string(dispatchItemStateInTurn):
			h.InTurnCount++
		}
	}
	switch {
	case h.OverdueCount > 0:
		h.State = dispatchHealthStateOverdue
	case len(h.SkippedScopes) > 0:
		h.State = dispatchHealthStateDegraded
	default:
		h.State = dispatchHealthStateOK
	}
}

// keepUnread takes what prev, the check before, knew of the tickets this one could
// not judge, so that a store that was not read neither clears a ticket nor makes
// it overdue. An overdue ticket whose own store is among the unread scopes is kept
// as it was. One that seems to wait its turn only because a session's ticket could
// not be read stays overdue. A ticket whose holder may live in an unread store is
// not overdue until that store is read, and neither is one whose holder the records do
// not settle until they do.
func (h *dispatchHealth) keepUnread(prev dispatchHealth, unread []string) {
	was := make(map[dispatchOverdueKey]bool)
	for _, item := range prev.Items {
		if item.State != string(dispatchItemStateOverdue) {
			continue
		}
		was[dispatchOverdueKeyOf(item)] = true
		if slices.Contains(unread, item.Store) {
			if item.ReadAt == "" {
				item.ReadAt = prev.CheckedAt
			}
			h.Items = append(h.Items, item)
		}
	}
	for i := range h.Items {
		item := &h.Items[i]
		switch wasOverdue := was[dispatchOverdueKeyOf(*item)]; {
		case !item.unread:
		case wasOverdue:
			item.State = string(dispatchItemStateOverdue)
		case item.Reason == string(dispatchReasonHolderGone), item.Reason == string(dispatchReasonHolderUnsettled):
			item.State = string(dispatchItemStateQueued)
		}
	}
	h.count()
}

// withStoresNamed returns a health file of an older gc, which named no store, with
// the stores of its tickets: the one curr finds a ticket in, the city's before a
// rig's, or else an unread one that may hold it.
func (h dispatchHealth) withStoresNamed(cfg *config.City, curr dispatchHealth, unread []string) dispatchHealth {
	if h.StoresNamed || slices.ContainsFunc(h.Items, func(item dispatchHealthItem) bool { return item.Store != "" }) {
		return h
	}
	h.Items = slices.Clone(h.Items)
	for i := range h.Items {
		item := &h.Items[i]
		if item.Kind != "ticket" {
			continue
		}
		var stores []string
		for _, now := range curr.Items {
			if now.Kind == item.Kind && now.ID == item.ID {
				stores = append(stores, now.Store)
			}
		}
		if len(stores) == 0 {
			stores = slices.DeleteFunc(slices.Clone(unread), func(scope string) bool { return !dispatchScopeMayHold(cfg, scope, item.ID) })
		}
		if len(stores) > 0 && !slices.Contains(stores, "") {
			item.Store = stores[0]
		}
	}
	return h
}

func appendDispatchMailHealthItems(
	health *dispatchHealth,
	mailStore beads.Store,
	sessions []sessionpkg.Info,
	opts dispatchScanOptions,
	now time.Time,
	claimBound, queueBound time.Duration,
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

	for _, m := range msgs {
		if !mailTracksTurn(m) {
			continue
		}
		if strings.TrimSpace(m.Metadata["mail.returned_at"]) != "" {
			continue
		}
		readerKey := strings.TrimSpace(m.Metadata["mail.reader_session"])
		if readerKey == "" {
			readerKey = strings.TrimSpace(m.Assignee)
		}
		sess, found := findDispatchSession(sessions, readerKey)
		if mailIsCurrentlyAcked(m, sess, found) {
			continue
		}
		sentAt := mailSentTime(m)
		ageSeconds := dispatchAgeSeconds(now, sentAt)
		age := time.Duration(ageSeconds) * time.Second

		sessID := readerKey
		var incarnation string
		if found {
			sessID = sess.ID
			incarnation = strings.TrimSpace(sess.ContinuationEpoch)
		}

		// Rule 4: Only a live Claude session observed in turn gets the
		// queue_bound (30m) grace. Codex, Gemini, and other providers cannot have
		// turn busyness observed by gc, so their mail uses claim_bound (3m).
		if found && dispatchSessionIsLive(sess) && dispatchSessionIsClaude(sess, opts.Cfg) && opts.SessionIdleProbe != nil {
			if idle, known := opts.SessionIdleProbe(sess); known && !idle {
				if age >= queueBound {
					health.Items = append(health.Items, dispatchHealthItem{
						Kind:         "mail",
						ID:           m.ID,
						Target:       strings.TrimSpace(sess.Template),
						State:        string(dispatchItemStateOverdue),
						Reason:       "mail_in_turn_overdue",
						SessionID:    sessID,
						Incarnation:  incarnation,
						AgeSeconds:   ageSeconds,
						BoundSeconds: int64(queueBound.Seconds()),
						Action:       "inspect busy session",
					})
				} else {
					health.Items = append(health.Items, dispatchHealthItem{
						Kind:         "mail",
						ID:           m.ID,
						Target:       strings.TrimSpace(sess.Template),
						State:        string(dispatchItemStateInTurn),
						Reason:       "in_turn",
						SessionID:    sessID,
						Incarnation:  incarnation,
						AgeSeconds:   ageSeconds,
						BoundSeconds: int64(queueBound.Seconds()),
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
			case !found || !dispatchSessionIsLive(sess):
				reason = string(dispatchReasonHolderGone)
			case strings.EqualFold(strings.TrimSpace(sess.Transport), config.SessionTransportACP):
				reason = "acp_no_paste"
			case !dispatchSessionEligibleForMailPaste(sess, opts.Cfg):
				reason = "no_pane_probe"
			case mailHasAttemptForIncarnation(m.Metadata, sess.ID, incarnation, "paste"):
				reason = "idle_unacked"
				action = "pasted"
			}
			health.Items = append(health.Items, dispatchHealthItem{
				Kind:         "mail",
				ID:           m.ID,
				Target:       strings.TrimSpace(sess.Template),
				State:        string(dispatchItemStateOverdue),
				Reason:       reason,
				SessionID:    sessID,
				Incarnation:  incarnation,
				AgeSeconds:   ageSeconds,
				BoundSeconds: int64(claimBound.Seconds()),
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

// residency:allow — the lookup of a mail's ticket reads the city store and the
// rig stores its caller has open, each once, behind the class bindings; the
// dispatch scan plans its own stores (dispatchWorkStoreCandidates).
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

// writeDispatchHealth atomically writes the health JSON file via a sibling
// temp file and os.Rename so readers never observe a partial write. When the
// on-disk bytes already match, the temp file and rename are skipped.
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
	if err := fsys.WriteFileIfContentOrModeChangedAtomic(fsys.OSFS{}, path, data, 0o600); err != nil {
		return fmt.Errorf("writing dispatch health file: %w", err)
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
	if !exists {
		return fmt.Sprintf("the check is not running (health file missing%s)", skippedSuffix(liveNorm))
	}
	if err != nil {
		return fmt.Sprintf("the check is not running (health file unreadable: %v%s)", err, skippedSuffix(liveNorm))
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
