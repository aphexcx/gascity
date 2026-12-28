package main

import (
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/agentutil"
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/sling"
)

// laneSeat is one session a target can run: the names its failed creates are
// recorded under, and the open session records it has now.
type laneSeat struct {
	identity string
	names    []laneEpisodeName
	sessions []session.Info
	// assigned is set for the seat of one session that has the ticket assigned to
	// it, a named one included. That session starts for it, also when an operator
	// opened it by hand.
	assigned bool
}

// counts reports whether the session's own starts say anything about the seat. No
// routed ticket starts an operator's session, so its hold is not the lane's.
func (s laneSeat) counts(info session.Info, template *config.Agent) bool {
	return s.assigned || !isManualSessionInfoForAgent(info, template)
}

// laneEpisodeName is a startup-health episode name. serves is false for a name that
// belongs to the lane but does not start for work routed to it: beside pool slots an
// on-demand named session is created for work assigned to it, and routed work goes to
// a slot.
type laneEpisodeName struct {
	name   string
	serves bool
}

// laneStartRun is a run of failed starts with no good start after it.
type laneStartRun struct {
	identity string
	count    int
	last     time.Time
	until    time.Time // the reconciler holds the session until then
	serves   bool
}

func (r laneStartRun) held(now time.Time) bool { return now.Before(r.until) }

func (r laneStartRun) describe(now time.Time) string {
	line := fmt.Sprintf("%d failed starts in a row, the last at %s", r.count, formatStartupHealthDetailTime(r.last.UTC()))
	if r.held(now) {
		line += ", held until " + formatStartupHealthDetailTime(r.until.UTC())
	}
	return line
}

// blocks reports whether the run keeps the seat from any routed ticket. A ticket
// can fail every start it causes and is parked after perTicket of them, so a short
// run may be the ticket's fault and not the lane's. The lane is out while the
// reconciler holds it, and after two tickets' worth of failures. perTicket 0 never
// parks, so only the hold counts.
func (r laneStartRun) blocks(perTicket int, now time.Time) bool {
	return r.serves && (r.held(now) || (perTicket > 0 && r.count >= 2*perTicket))
}

// runs returns the seat's runs at or past the quarantine threshold, the ones gc
// doctor reports, each judged on its own: an old run that a later start ended must
// not hide a new one under another name.
func (s laneSeat) runs(template *config.Agent, episodes map[string]session.StartupHealthEpisode, now time.Time) []laneStartRun {
	var runs []laneStartRun
	for _, name := range s.names {
		ep := episodes[name.name]
		run := laneStartRun{identity: s.identity, count: ep.ConsecutiveCount, last: ep.LastFailureAt, until: ep.QuarantinedUntil, serves: name.serves}
		// A good start ends the run once the hold is over. Until then the reconciler
		// still holds back the next start, also of the session that made the good one.
		ended := s.startedAfter(template, run.last) && !run.held(now)
		if run.count >= defaultMaxWakeAttempts && !ended {
			runs = append(runs, run)
		}
	}
	for _, info := range s.sessions {
		if !s.counts(info, template) {
			continue
		}
		// A session that exists and will not wake counts on its own record, which
		// the reconciler resets when the hold ends.
		until, ok := parseRFC3339Metadata(info.QuarantinedUntil)
		if ok && info.WakeAttempts >= defaultMaxWakeAttempts && now.Before(until) {
			runs = append(runs, laneStartRun{identity: s.identity, count: info.WakeAttempts, last: until.Add(-defaultQuarantineDuration), until: until, serves: true})
		}
	}
	return runs
}

// live reports whether a session of the seat runs now, and whether the runtime could
// say so.
func (s laneSeat) live(probe *dispatchRuntimeProbe) (live, known bool) {
	known = true
	for _, info := range s.sessions {
		alive, answered := probe.alive(info)
		if alive {
			return true, true
		}
		known = known && answered
	}
	return false, known
}

// startedAfter reports whether one of the seat's own sessions started after t. A
// good start clears only the episode of its own name, so this is what ends a run
// left under the lane's other name. A session an operator opened by hand prepares
// no ticket's workspace and proves nothing.
func (s laneSeat) startedAfter(template *config.Agent, t time.Time) bool {
	for _, info := range s.sessions {
		if !s.counts(info, template) {
			continue
		}
		for _, started := range []string{info.CreationCompleteAt, info.AwakeStartedAt} {
			if at, ok := parseRFC3339Metadata(started); ok && at.After(t) {
				return true
			}
		}
	}
	return false
}

// laneShape says which sessions serve the work routed to a template.
type laneShape struct {
	route   string   // the full name of the template
	counted bool     // its seats can be counted: false for a pool without a session cap
	named   []string // the identities of the named sessions that take the route, one seat each
	slots   int      // the pool slots beside them
	only    bool     // the ticket is assigned to that one named session

	always, onDemand []string // every named session of the template, whether it takes the route or not
}

// laneShapeOf judges the lane of template by the configuration and by own, its open
// sessions. assignedTo is the identity of the template's named session that a
// ticket is assigned to, and empty for work routed to the template.
func laneShapeOf(cfg *config.City, template config.Agent, assignedTo string, own []session.Info) laneShape {
	qualified := template.QualifiedName()
	shape := laneShape{route: qualified}
	for i := range cfg.NamedSessions {
		named := &cfg.NamedSessions[i]
		if named.TemplateQualifiedName() != qualified {
			continue
		}
		identity := named.QualifiedName()
		if identity == assignedTo {
			return laneShape{route: qualified, counted: true, named: []string{identity}, only: true}
		}
		if named.ModeOrDefault() == "always" {
			shape.always = append(shape.always, identity)
		} else {
			shape.onDemand = append(shape.onDemand, identity)
		}
	}
	// An always-on named session replaces the default pool demand; a scale check or
	// a minimum of the template's own still starts pool slots beside it. An on-demand
	// session of the route's own name takes the route itself (the work query's
	// self-route rule), and then it is not for those of other names.
	if len(shape.always) > 0 && strings.TrimSpace(template.ScaleCheck) == "" && template.EffectiveMinActiveSessions() == 0 {
		shape.counted, shape.named = true, shape.always
		if slices.Contains(shape.onDemand, qualified) {
			shape.named = []string{qualified}
		}
		return shape
	}
	// Beside pool slots, a named session takes routed work only where the route
	// carries its own name (the work query's self-route rule).
	if slices.Contains(shape.always, qualified) {
		shape.named = []string{qualified}
	}
	limit := template.ResolvedMaxActiveSessions(cfg)
	if limit == nil || *limit < 1 {
		return shape
	}
	shape.counted, shape.slots = true, *limit
	// Its session holds the one place of a one-session lane, so no pool slot starts
	// there.
	if _, held := canonicalSingletonAliasHeldTemplates(cfg, own)[qualified]; held && len(shape.named) > 0 &&
		slices.ContainsFunc(own, func(info session.Info) bool { return namedSessionIdentityInfo(info) == qualified }) {
		shape.slots = 0
	}
	return shape
}

// ownNameAlone reports whether the route is a named session's own name, and that
// session is the lane's one seat.
func (s laneShape) ownNameAlone() bool {
	return s.counted && s.slots == 0 && len(s.named) == 1 && s.named[0] == s.route
}

// serves reports whether an open session of the template takes the work of the
// lane or holds a place of it. An always-on named session that is no seat does
// neither. An on-demand one takes only what is routed to its own name; but in a
// one-session lane its session holds the one place. Where the session of the route's
// own name is the only seat, a record under another name or none is no seat: nothing
// starts one for the route.
func (s laneShape) serves(info session.Info) bool {
	identity := namedSessionIdentityInfo(info)
	switch {
	case s.ownNameAlone() && !s.only:
		return identity == s.route || strings.TrimSpace(info.Alias) == s.route
	case s.only || slices.Contains(s.named, identity):
		return slices.Contains(s.named, identity)
	case slices.Contains(s.always, identity):
		return false
	case slices.Contains(s.onDemand, identity):
		return len(s.named) == 0 && (identity == s.route || s.slots == 1)
	default:
		return true
	}
}

// laneAssignedSession returns the open session of template that assignee names by
// its session ID, its alias or its runtime name. That session alone serves the
// ticket. The template's own name is an alias too, and names the lane.
func laneAssignedSession(cfg *config.City, template config.Agent, assignee string, sessions []session.Info) (session.Info, bool) {
	assignee = strings.TrimSpace(assignee)
	qualified := template.QualifiedName()
	if assignee == "" || assignee == qualified {
		return session.Info{}, false
	}
	for _, info := range sessions {
		named := assignee == info.ID || assignee == strings.TrimSpace(info.Alias) || assignee == strings.TrimSpace(info.SessionNameMetadata)
		if named && !info.Closed && normalizedSessionTemplateInfo(info, cfg) == qualified {
			return info, true
		}
	}
	return session.Info{}, false
}

// laneSeats returns the seats that serve work routed to template: its pool slots,
// its always-on named sessions where those take the place of pool demand, or both, and
// in their place the on-demand session whose own name the route is (laneShapeOf).
// For a ticket assigned to one of template's named sessions, assignedTo is that
// session's identity and its seat is the only one. A template with no session cap
// always has another slot to start, so it has no seats to judge.
func laneSeats(cfg *config.City, cityName, cityPath string, template config.Agent, assignedTo string, sessions []session.Info) ([]laneSeat, error) {
	qualified := template.QualifiedName()
	var own []session.Info
	for _, info := range sessions {
		if !info.Closed && normalizedSessionTemplateInfo(info, cfg) == qualified {
			own = append(own, info)
		}
	}
	shape := laneShapeOf(cfg, template, assignedTo, own)
	if !shape.counted {
		return nil, nil
	}
	runtimeName := func(identity string) string {
		return config.NamedSessionRuntimeName(cityName, cfg.Workspace, identity)
	}
	seats := make([]laneSeat, 0, len(shape.named)+shape.slots)
	for _, identity := range shape.named {
		seat := laneSeat{identity: identity, names: []laneEpisodeName{{name: runtimeName(identity), serves: true}}}
		for _, info := range own {
			if namedSessionIdentityInfo(info) == identity {
				seat.sessions = append(seat.sessions, info)
			}
		}
		seat.assigned = shape.only
		seats = append(seats, seat)
	}
	if shape.slots == 0 {
		return seats, nil
	}

	params := &agentBuildParams{city: cfg, cityName: cityName, cityPath: cityPath, rigs: cfg.Rigs}
	alias, err := params.resolveTmuxAliasForAgent(&template)
	if err != nil {
		return nil, err
	}
	for slot := 1; slot <= shape.slots; slot++ {
		_, identity, poolSlot := poolDesiredRequestIdentity(&template, slot)
		seat := laneSeat{identity: identity, names: []laneEpisodeName{{name: poolStartupHealthEpisodeKey(identity, qualified), serves: true}}}
		if alias != "" {
			identifiers, err := derivePoolSessionIdentifiers(cfg, qualified, poolSessionCreateIdentity{
				AgentName: identity, Slot: poolSlot, TransientSlot: usesTransientPoolSlotIdentity(&template),
			}, alias)
			if err != nil {
				return nil, err
			}
			seat.names = append(seat.names, laneEpisodeName{name: identifiers.sessionName, serves: true})
		}
		if shape.slots == 1 {
			for _, identity := range shape.onDemand {
				seat.names = append(seat.names, laneEpisodeName{name: runtimeName(identity)})
			}
			for _, info := range own {
				if !slices.Contains(shape.always, namedSessionIdentityInfo(info)) {
					seat.sessions = append(seat.sessions, info)
				}
			}
		} else {
			for _, info := range own {
				if strings.TrimSpace(info.AgentName) == identity {
					seat.sessions = append(seat.sessions, info)
				}
			}
		}
		seats = append(seats, seat)
	}
	return seats, nil
}

// slingRouteTemplate is the configured agent whose sessions serve a route to
// target. A route to one slot of a pool is written to the pool, so any slot can
// take it.
func slingRouteTemplate(cfg *config.City, target config.Agent) config.Agent {
	route := agentutil.NormalizePoolRouteTarget(cfg, agentutil.RoutedToIdentity(&target))
	if route != target.QualifiedName() {
		if template, ok := findAgentByQualified(cfg, route); ok {
			return template
		}
	}
	return target
}

// slingStartRecordsTimeout bounds the start-record read. The route is already
// written, so an unavailable store must not hold the command open.
var slingStartRecordsTimeout = 10 * time.Second

// readSlingStartRecords reads the start records from the city's session store,
// where the reconciler writes them even for work that lives in a rig's store.
func readSlingStartRecords(deps slingDeps) (sling.StartRecords, error) {
	store := deps.Store
	if strings.HasPrefix(deps.StoreRef, "rig:") {
		cityStore, err := slingOpenCityStore(deps.CityPath)
		if err != nil {
			return sling.StartRecords{}, fmt.Errorf("opening city session store: %w", err)
		}
		defer closeBeadStoreHandle(cityStore) //nolint:errcheck // read-only handle
		store = cityStore
	}
	front := cliSessionFrontDoor(store, deps.Cfg, deps.CityPath)
	episodes, err := front.ListStartupHealthEpisodes()
	if err != nil {
		return sling.StartRecords{}, err
	}
	sessions, err := front.ListLabeledSessionInfosUnfiltered()
	if err != nil {
		return sling.StartRecords{}, fmt.Errorf("listing sessions: %w", err)
	}
	return sling.StartRecords{Episodes: episodes, Sessions: sessions}, nil
}

// startRecordsWithin is read bounded by limit. Store.List has no cancellation
// contract, so a read that outlives the limit is abandoned, not interrupted.
func startRecordsWithin(limit time.Duration, read func() (sling.StartRecords, error)) (sling.StartRecords, error) {
	type answer struct {
		records sling.StartRecords
		err     error
	}
	done := make(chan answer, 1)
	go func() {
		records, err := read()
		done <- answer{records, err}
	}()
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case a := <-done:
		return a.records, a.err
	case <-timer.C:
		return sling.StartRecords{}, fmt.Errorf("no answer within %s", limit)
	}
}

// slingRuntimeAnswerBound leaves tmux time for one whole refresh of what it knows,
// which can take three seconds on a loaded machine.
const slingRuntimeAnswerBound = 4 * time.Second

// slingRuntimeProbe asks the sling's runtime about template's sessions as the
// reconciler does: a session whose agent process has ended is not alive.
func slingRuntimeProbe(deps slingDeps, template config.Agent) *dispatchRuntimeProbe {
	probe := dispatchRuntimeProbeForCity(deps.Cfg, deps.CityPath, func(sessionProviderContext) (runtime.Provider, error) { return deps.SP, nil })
	probe.bound = slingRuntimeAnswerBound
	// The names do not depend on what this shell finds on its PATH.
	probe.processNames = config.AgentProcessNames(deps.Cfg, template, func(name string) (string, error) { return name, nil })
	return probe
}

// slingCannotStartLine returns the NOT CLAIMABLE line for a ticket routed to
// template when none of the sessions that can serve it can start: the lane's, or
// the one named session assignedTo when the ticket is assigned to it. Failures that
// leave the ticket a chance, on one slot of several or within what a single ticket
// can cause, are a warning on stderr. The one session a ticket is assigned to needs
// no start while it runs, and a pool session gets none for a parked ticket. The
// recorded error text is never printed: provider errors can carry credentials (see
// startupHealthEpisodesCheck.Run).
func slingCannotStartLine(template config.Agent, assignedTo string, deps slingDeps, ticket beads.Bead, stderr io.Writer) (string, bool) {
	if deps.StartRecords == nil || deps.Cfg == nil {
		return "", false
	}
	records, err := startRecordsWithin(slingStartRecordsTimeout, deps.StartRecords)
	var seats []laneSeat
	perTicket := template.EffectiveMaxStartFailures()
	parked := false
	if err == nil && assignedTo == "" {
		// Before the lane's seats are chosen: they leave out a named session that
		// takes no routed work, and an operator's.
		if info, ok := laneAssignedSession(deps.Cfg, template, ticket.Assignee, records.Sessions); ok {
			assignedTo = slingAssignedNamedSession(deps, template, namedSessionIdentityInfo(info))
			if assignedTo == "" {
				assignedTo = ticket.Assignee
				// The reconciler holds the session back by this same episode.
				episode := laneEpisodeName{name: startupHealthEpisodeKey(info, info.SessionNameMetadata), serves: true}
				seats = []laneSeat{{identity: assignedTo, names: []laneEpisodeName{episode}, sessions: []session.Info{info}, assigned: true}}
				// It tries this session again after each hold, so an old run blocks nothing.
				perTicket = 0
				// But a pool session gets no start for a parked ticket, however old the run.
				// One opened by hand is started again without any ticket, unless an idle
				// policy or a drain keeps it down.
				reason, _, _ := workStartDeferral(ticket, time.Now())
				parked = reason == TraceReasonParked && !isManualSessionInfoForAgent(info, &template)
			}
		}
	}
	if err == nil && seats == nil {
		seats, err = laneSeats(deps.Cfg, deps.CityName, deps.CityPath, template, assignedTo, records.Sessions)
	}
	if err != nil {
		fmt.Fprintf(stderr, "gc sling: routed %s but could not read whether %s can start: %v\n", ticket.ID, template.QualifiedName(), err) //nolint:errcheck // best-effort stderr
		return "", false
	}
	episodes := make(map[string]session.StartupHealthEpisode, len(records.Episodes))
	for _, ep := range records.Episodes {
		if ep.SessionName != "" {
			episodes[ep.SessionName] = ep
		}
	}
	now := time.Now()
	var runs []laneStartRun
	var blocking *laneStartRun
	blocked := 0
	for _, seat := range seats {
		seatRuns := seat.runs(&template, episodes, now)
		runs = append(runs, seatRuns...)
		for i := range seatRuns {
			if seatRuns[i].blocks(perTicket, now) {
				blocked++
				if blocking == nil {
					blocking = &seatRuns[i]
				}
				break
			}
		}
	}
	if assignedTo != "" && (parked || len(runs) > 0) {
		live, known := seats[0].live(slingRuntimeProbe(deps, template))
		if live {
			return "", false
		}
		if !known {
			fmt.Fprintf(stderr, "gc sling: routed %s but could not read whether %s is running\n", ticket.ID, assignedTo) //nolint:errcheck // best-effort stderr
			blocking = nil
		}
		if parked && blocking == nil {
			redispatch, inPlace := parkReleaseCommands(template.QualifiedName(), ticket.ID)
			cause := fmt.Sprintf("%s is parked after failed starts, so %q is not started for it; to re-dispatch: %s; to release it in place: %s",
				ticket.ID, ticket.Assignee, redispatch, inPlace)
			if known {
				return "NOT CLAIMABLE: " + cause, true
			}
			fmt.Fprintf(stderr, "warning: %s\n", cause) //nolint:errcheck // best-effort stderr
			return "", false
		}
	}
	if blocking != nil && blocked == len(seats) && assignedTo != "" {
		return fmt.Sprintf("NOT CLAIMABLE: %s is assigned to %q, which cannot start: %s; repair it, or re-sling with --reassign to release the ticket",
			ticket.ID, ticket.Assignee, blocking.describe(now)), true
	}
	if blocking != nil && blocked == len(seats) {
		return fmt.Sprintf("NOT CLAIMABLE: lane %s cannot start: %s; repair the lane, or sling %s to another one",
			template.QualifiedName(), blocking.describe(now), ticket.ID), true
	}
	for _, run := range runs {
		fmt.Fprintf(stderr, "warning: %s has %s; %s waits if its next start fails too\n", run.identity, run.describe(now), ticket.ID) //nolint:errcheck // best-effort stderr
	}
	return "", false
}
