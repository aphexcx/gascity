package main

// Full context windows: the controller writes the handoff the session cannot.
//
// A session whose context window is full refuses every turn. Its process runs and it
// answers each message at once, so nothing but its screen shows that no work will
// come of it (sessionStuck). This lane looks at every running session, with or without
// a claim, and hands such a one over as gc handoff would: one mail to the session and
// the request for a fresh restart, which the tick carries out. Killing the session
// would not do, because the start after a kill resumes the conversation that is full.
//
// The rounds run beside the tick on a timer of their own: they read the screen of
// every session, and a tick is long enough without that.

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/runtime"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/worker"
)

const (
	// fullWindowRoundEvery is how often the sessions are looked at. A window has to be
	// full at two looks in a row, so a session is handed over five to ten minutes
	// after it stopped working.
	fullWindowRoundEvery = 5 * time.Minute

	// fullWindowSubagentWait is how long a session's background agents may put its
	// handover off. They can still finish work of their own, but one that died with an
	// earlier process looks alive in the transcript for ever.
	fullWindowSubagentWait = 30 * time.Minute

	// fullWindowHandoffEvery is the least time between two handovers of one session. A
	// conversation that is full as soon as it starts is not cured by another one.
	fullWindowHandoffEvery = time.Hour
)

// fullWindowCity is the city as one round sees it.
type fullWindowCity struct {
	path     string
	cfg      *config.City
	sp       runtime.Provider
	sessions beads.Store
	mail     beads.Store
	drains   *drainTracker
	rec      events.Recorder
}

// fullWindowLane hands over the sessions of one city whose context window is full.
// The zero value is ready to use. Its rounds never overlap. Both maps are by session ID.
type fullWindowLane struct {
	full       map[string]*fullWindow // the windows that the last round saw full
	handedOver map[string]time.Time   // the handovers of the last fullWindowHandoffEvery
}

// fullWindow is one runtime whose window is full.
type fullWindow struct {
	instance string // the runtime's instance token
	since    time.Time
	mailed   bool   // the handoff mail is out, whatever became of the restart
	left     string // why it was last left alone, so that a standing reason is logged once
}

// fullWindowCity reads the city for one round. It is read afresh each time, because a
// config edit closes the stores and opens new ones.
func (cr *CityRuntime) fullWindowCity() fullWindowCity {
	cr.serviceStateMu.RLock()
	city := fullWindowCity{path: cr.cityPath, cfg: cr.cfg, sp: cr.sp, drains: cr.sessionDrains, rec: cr.rec}
	cr.serviceStateMu.RUnlock()
	store := cr.cityBeadStore()
	city.sessions = resolveSessionStore(cr.storageRoutes, store, city.cfg, city.path, city.rec)
	city.mail = resolveMailMessagesStore(cr.storageRoutes, store, city.cfg, city.path, city.rec)
	return city
}

// runFullWindowLoop has a round every fullWindowRoundEvery and wakes the tick when one
// has asked for a restart. It is among the loops a city stop waits for.
func (cr *CityRuntime) runFullWindowLoop(ctx context.Context) {
	logf := func(format string, args ...any) {
		fmt.Fprintf(cr.stderr, "%s: full windows: %s\n", cr.logPrefix, fmt.Sprintf(format, args...)) //nolint:errcheck // best-effort stderr
	}
	ticker := time.NewTicker(fullWindowRoundEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		cr.safeTick(func() {
			if !cr.fullWindows.round(ctx, cr.fullWindowCity(), clock.Real{}, logf) {
				return
			}
			select {
			case cr.pokeCh <- struct{}{}:
			default:
			}
		}, "full-windows")
	}
}

// round looks at every running session once and hands over those whose window the last
// round saw full too. It reports whether it asked for a restart.
func (l *fullWindowLane) round(ctx context.Context, city fullWindowCity, clk clock.Clock, logf func(string, ...any)) (asked bool) {
	sessions, err := loadOpenSessionInfos(city.sessions)
	if err != nil {
		logf("%v", err)
		return false
	}
	for id, at := range l.handedOver {
		if clk.Now().Sub(at) >= fullWindowHandoffEvery {
			delete(l.handedOver, id)
		}
	}
	full := make(map[string]*fullWindow)
	defer func() { l.full = full }()
	for _, info := range sessions {
		if ctx.Err() != nil {
			return asked
		}
		name := strings.TrimSpace(info.SessionNameMetadata)
		if name == "" || !takesFullWindowHandover(info, clk) || city.drains.get(info.ID) != nil || !city.sp.IsRunning(name) {
			continue
		}
		if reason, _ := sessionStuck(city.sp, info, claimLeaseQuietLimit(city.cfg), clk); reason != sessionStuckFullWindow {
			continue
		}
		window := l.full[info.ID]
		if window == nil || window.instance != info.InstanceToken {
			full[info.ID] = &fullWindow{instance: info.InstanceToken, since: clk.Now()}
			continue
		}
		full[info.ID] = window
		left, err := l.handOverSession(ctx, city, info, name, window, clk)
		if err != nil {
			left = err.Error()
		}
		switch {
		case left == "":
			asked = true
			logf("%s: %s, handoff mail sent and a fresh restart asked for", name, sessionStuckFullWindow)
		case left != window.left:
			logf("%s: %s, not handed over: %s", name, sessionStuckFullWindow, left)
		}
		window.left = left
	}
	return asked
}

// takesFullWindowHandover reports a session that is in service: nobody has asked to
// restart it yet, and nothing wants it down, such as a suspend, a wait or a
// quarantine, which would also keep its successor from starting.
func takesFullWindowHandover(info sessionpkg.Info, clk clock.Clock) bool {
	if info.Closed || strings.TrimSpace(info.RestartRequested) == "true" ||
		strings.TrimSpace(info.SleepIntent) != "" || strings.TrimSpace(info.WaitHold) != "" || sessionIsQuarantinedInfo(info, clk) {
		return false
	}
	switch sessionpkg.State(strings.TrimSpace(info.MetadataState)) {
	case "", sessionpkg.StateActive, sessionpkg.StateAwake:
		return true
	}
	return false
}

// handOverSession sends the session its handoff mail and asks for its fresh restart,
// or returns why it is left alone for now.
func (l *fullWindowLane) handOverSession(ctx context.Context, city fullWindowCity, info sessionpkg.Info, name string, window *fullWindow, clk clock.Clock) (left string, err error) {
	now := clk.Now()
	if at, ok := l.handedOver[info.ID]; ok {
		return fmt.Sprintf("last handed over at %s, and at most once in %s", at.UTC().Format(time.RFC3339), fullWindowHandoffEvery), nil
	}
	if other := runtimeOfAnother(city.sp, name, city.path, info.ID); other != "" {
		return "its runtime belongs to " + other, nil
	}
	attached, err := sessionAttachedForConfigDrift(info.ID, city.sp, city.path, city.sessions, city.cfg, name)
	if err != nil {
		return "", fmt.Errorf("checking attachment: %w", err)
	}
	if attached {
		return "a person has it open", nil
	}
	handle, err := workerHandleForSessionTargetWithConfig(city.path, city.sessions, city.sp, city.cfg, info.ID)
	if err != nil {
		return "", err
	}
	// As in refuseKillForLiveSubagents, a transcript that cannot be read holds nothing up.
	agents, _ := liveSubagentsForKill(ctx, handle)
	if len(agents) > 0 && now.Sub(window.since) < fullWindowSubagentWait {
		return "its background agents still run: " + subagentNames(agents), nil
	}
	// The listing may be a cache's, and a round over many sessions takes a while.
	current, err := sessionFrontDoor(city.sessions).GetByExactID(info.ID)
	if err != nil {
		return "", err
	}
	if !takesFullWindowHandover(current, clk) || current.InstanceToken != window.instance {
		return "it is being restarted or stopped", nil
	}
	address := sessionpkg.MailboxAddressFromInfo(current)
	if !window.mailed {
		var failure bytes.Buffer
		if _, ok := createHandoffMail(city.mail, city.sessions, city.rec, controllerMailIdentity, address,
			[]string{"HANDOFF: the context window was full", fullWindowHandoffBody(current, agents)}, "", []string{"priority:1"}, &failure); !ok {
			return "", fmt.Errorf("%s", strings.TrimSpace(failure.String()))
		}
		window.mailed = true
	}
	// The hold of a gc runtime heartbeat covers a long command of the conversation that
	// ends here. Left standing, it would keep the successor from starting.
	if current.HeldUntil != "" {
		if err := sessionFrontDoor(city.sessions).ApplyPatch(info.ID, sessionpkg.MetadataPatch{"held_until": ""}); err != nil {
			return "", fmt.Errorf("lifting its hold: %w", err)
		}
	}
	if err := handle.Reset(ctx); err != nil {
		return "", fmt.Errorf("asking for a fresh restart: %w", err)
	}
	if l.handedOver == nil {
		l.handedOver = make(map[string]time.Time)
	}
	l.handedOver[info.ID] = now
	city.rec.Record(events.Event{Type: events.SessionDraining, Actor: controllerMailIdentity, Subject: address, Message: "handoff"})
	return "", nil
}

// fullWindowHandoffBody tells the new conversation what gc knows of the old one.
func fullWindowHandoffBody(info sessionpkg.Info, agents []worker.InFlightSubagent) string {
	body := "The conversation before this one filled its context window and could take no more turns. " +
		"gc ended it and started this one; it could not write a handoff of its own.\n\n" +
		"Its tickets are still assigned to this session unless somebody took one over meanwhile, so look before you go on. " +
		"Messages that came in at the end may have had no answer."
	if len(agents) > 0 {
		body += "\n\nThese background agents may have ended with it, before they were done: " + subagentNames(agents)
	}
	if key := strings.TrimSpace(info.SessionKey); key != "" {
		body += "\n\nThe old conversation's transcript is kept under the id " + key + "."
	}
	return body
}

func subagentNames(agents []worker.InFlightSubagent) string {
	names := make([]string, 0, len(agents))
	for _, agent := range agents {
		names = append(names, firstNonEmpty(strings.TrimSpace(agent.Description), agent.AgentID))
	}
	return strings.Join(names, "; ")
}
