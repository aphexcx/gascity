package main

// Full context windows: the controller writes the handoff the session cannot.
//
// A session whose context window is full refuses every turn. Its process runs and it
// answers each message at once, so nothing but its screen shows that no work will
// come of it (sessionStuck). A lane beside the tick looks at every running session,
// with or without a claim, and asks for a fresh restart of such a one. The tick
// carries that out as gc handoff would: one mail to the session, the stop, and a new
// conversation. Killing the session would not do, because the start after a kill
// resumes the conversation that is full.
//
// Nobody has asked for this restart, and it ends a conversation. So it needs more than
// the screen, which can show the same words for another reason: the provider's own
// record of the conversation has to end on the refusal too (worker.ConversationEnd).
// It is not done over a person, a draft or work that still runs, and what cannot be
// read counts as a reason against it (whyLeft). And the tick may come to it much later,
// so the request names the runtime it goes for, and everything is looked at once more
// right before the stop.
//
// The rounds run on a timer of their own: they read the screen of every session, and a
// tick is long enough without that.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/clock"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/mail"
	"github.com/gastownhall/gascity/internal/runtime"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/worker"
)

const (
	// fullWindowRoundEvery is how often the sessions are looked at. A window has to be
	// full at two looks in a row, so a session is handed over five to ten minutes
	// after it stopped working.
	fullWindowRoundEvery = 5 * time.Minute

	// fullWindowAlertAfter is how long a full session is left alone before somebody is
	// told. gc does not end the wait by itself, however long the reason stands.
	fullWindowAlertAfter = 30 * time.Minute

	// fullWindowHandoffEvery is the least time between two handovers of one session. A
	// conversation that is full as soon as it starts is not cured by another one.
	fullWindowHandoffEvery = time.Hour
)

// fullWindowCity is the city as one look at it sees it.
type fullWindowCity struct {
	path     string
	cfg      *config.City
	sp       runtime.Provider
	sessions beads.Store
	mail     beads.Store
	alerts   mail.Provider // nil when the city has none
	drains   *drainTracker
	rec      events.Recorder
}

// fullWindowLane hands over the sessions of one city whose context window is full.
// The zero value is ready to use. Both maps are by session ID, and each belongs to one
// goroutine: full to the lane, whose rounds never overlap, and mailed to the tick.
type fullWindowLane struct {
	full   map[string]*fullWindow // the windows that the last round saw full
	mailed map[string]string      // the instance token of a runtime that has its handoff mail, whether or not its stop came
}

// fullWindow is one runtime whose window is full.
type fullWindow struct {
	instance string // the runtime's instance token
	since    time.Time
	left     string // why it was last left alone, so that a standing reason is logged once
	alerted  bool
}

// fullWindowCity reads the city for one look. It is read afresh each time, because a
// config edit closes the stores and opens new ones.
func (cr *CityRuntime) fullWindowCity() fullWindowCity {
	cr.serviceStateMu.RLock()
	city := fullWindowCity{path: cr.cityPath, cfg: cr.cfg, sp: cr.sp, drains: cr.sessionDrains, rec: cr.rec}
	cr.serviceStateMu.RUnlock()
	store := cr.cityBeadStore()
	city.sessions = resolveSessionStore(cr.storageRoutes, store, city.cfg, city.path, city.rec)
	city.mail = resolveMailMessagesStore(cr.storageRoutes, store, city.cfg, city.path, city.rec)
	if cr.cs != nil {
		city.alerts = cr.cs.MailProvider("")
	}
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

// round looks at every running session once and asks for a fresh restart of those whose
// window the last round saw full too. It reports whether it asked for one.
func (l *fullWindowLane) round(ctx context.Context, city fullWindowCity, clk clock.Clock, logf func(string, ...any)) (asked bool) {
	sessions, err := loadOpenSessionInfos(city.sessions)
	if err != nil {
		logf("%v", err)
		return false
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
		left, err := askForFullWindowRestart(ctx, city, info.ID, window, clk)
		if err != nil {
			left = err.Error()
		}
		switch {
		case left == "":
			asked = true
			logf("%s: %s, a fresh restart asked for", name, sessionStuckFullWindow)
		case left != window.left:
			logf("%s: %s, not handed over: %s", name, sessionStuckFullWindow, left)
		}
		window.left = left
		if left != "" && !window.alerted && clk.Now().Sub(window.since) >= fullWindowAlertAfter {
			err := alertFullWindow(city, info, window)
			window.alerted = err == nil || errors.Is(err, errNobodyToAlert)
			if err != nil {
				logf("%s: telling somebody about it: %v", name, err)
			}
		}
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

// askForFullWindowRestart puts the request for a fresh restart on the session's record,
// or returns why the session is left alone for now.
func askForFullWindowRestart(ctx context.Context, city fullWindowCity, id string, window *fullWindow, clk clock.Clock) (left string, err error) {
	// The listing may be a cache's, and a round over many sessions takes a while.
	sessions := sessionFrontDoor(city.sessions)
	current, err := sessions.GetLive(id)
	switch {
	case err != nil:
		return "", err
	case current.InstanceToken != window.instance:
		return "it has been started anew", nil
	case current.FullWindowRestart != "" && current.FullWindowRestart == current.InstanceToken:
		return "its restart is asked for and still to come", nil
	}
	if _, left, err := city.whyLeft(ctx, current, clk); left != "" || err != nil {
		return left, err
	}
	written, err := sessions.ApplyPatchIfLifecycleUnchanged(current, sessionpkg.MetadataPatch{"full_window_restart": current.InstanceToken})
	switch {
	case err != nil:
		return "", fmt.Errorf("asking for a fresh restart: %w", err)
	case !written:
		return "its record has just changed", nil
	}
	return "", nil
}

// whyLeft looks at a session whose window was found full and says why it must not be
// ended now, or "" when nothing speaks against it. An error does speak against it. What
// changes quickest is looked at last. conversation is the ID of the one that is full.
func (city fullWindowCity) whyLeft(ctx context.Context, info sessionpkg.Info, clk clock.Clock) (conversation, why string, err error) {
	name, now := strings.TrimSpace(info.SessionNameMetadata), clk.Now()
	if !takesFullWindowHandover(info, clk) || city.drains.get(info.ID) != nil {
		return "", "it is being restarted or stopped", nil
	}
	if last := parseRFC3339OrZero(info.FullWindowRestartedAt); now.Sub(last) < fullWindowHandoffEvery {
		return "", fmt.Sprintf("last handed over at %s, and at most once in %s", info.FullWindowRestartedAt, fullWindowHandoffEvery), nil
	}
	if parseRFC3339OrZero(info.HeldUntil).After(now) {
		return "", "a long command that it announced may run until " + info.HeldUntil, nil
	}
	if err := city.checkRuntimeIsItsOwn(info, name); err != nil {
		return "", "", err
	}
	handle, err := workerHandleForSessionTargetWithConfig(city.path, city.sessions, city.sp, city.cfg, info.ID)
	if err != nil {
		return "", "", err
	}
	transcript, err := handle.TranscriptPath(ctx)
	if err != nil {
		return "", "", fmt.Errorf("finding its transcript: %w", err)
	}
	// Without a file of that name gc falls back on the newest one of the session's folder.
	key := strings.TrimSpace(info.SessionKey)
	if key != "" && strings.TrimSuffix(filepath.Base(transcript), filepath.Ext(transcript)) != key {
		return "", "", errors.New("its own transcript is not there")
	}
	end, err := worker.ReadConversationEnd(transcript)
	switch {
	case err != nil:
		return "", "", fmt.Errorf("reading its transcript: %w", err)
	case !end.WindowFull && key != "" && end.ID != key:
		return "", "the conversation that a /clear has begun in its folder since, " + end.ID + ", does not end on the provider's refusal", nil
	case !end.WindowFull:
		return "", "its transcript does not end on the provider's refusal", nil
	}
	if reason, _ := sessionStuck(city.sp, info, claimLeaseQuietLimit(city.cfg), clk); reason != sessionStuckFullWindow {
		return "", "its screen has changed", nil
	}
	terminal, left, err := city.lookForAPerson(name)
	switch {
	case left != "" || err != nil:
		return "", left, err
	case key == "" && end.At.Before(terminal.CreatedAt):
		return "", "the newest transcript of its folder is of an earlier conversation", nil
	}
	// What was started before the terminal was made died with an earlier process, and
	// the transcript will never show its end. An agent that was started anew in the same
	// terminal is not told apart, and then the alert has to do.
	running := slices.DeleteFunc(end.Running, func(task worker.InFlightSubagent) bool {
		return !task.StartedAt.IsZero() && task.StartedAt.Before(terminal.CreatedAt)
	})
	if len(running) > 0 {
		return "", "its background work still runs: " + backgroundTaskNames(running), nil
	}
	return end.ID, "", nil
}

// lookForAPerson says why a session must be left to a person at this moment, or "".
func (city fullWindowCity) lookForAPerson(name string) (terminal runtime.TerminalObservation, left string, err error) {
	looker, ok := city.sp.(runtime.InputRestProvider)
	if !ok {
		return terminal, "", fmt.Errorf("checking its input box: %w", runtime.ErrInteractionUnsupported)
	}
	input, err := looker.InputState(name)
	switch {
	case err != nil:
		return terminal, "", fmt.Errorf("checking its input box: %w", err)
	case input != runtime.InputAtRest:
		return terminal, "its input box is not empty, or not to be seen", nil
	}
	terminal, err = runtime.ObserveTerminal(city.sp, name)
	switch {
	case err != nil:
		return terminal, "", fmt.Errorf("checking whether a person has it open: %w", err)
	case terminal.Attached:
		return terminal, "a person has it open", nil
	}
	return terminal, "", nil
}

// checkRuntimeIsItsOwn returns an error unless the runtime under the session's name says
// that it is this session's, and the one that the session's record speaks of. A name can
// be taken by another session, and a restart ends whatever runs under it.
func (city fullWindowCity) checkRuntimeIsItsOwn(info sessionpkg.Info, name string) error {
	ownerCity, ownerID, err := stopSessionOwnership(city.sp, name)
	if err != nil {
		return fmt.Errorf("reading whose its runtime is: %w", err)
	}
	if ownerID != info.ID || !samePath(ownerCity, city.path) {
		return fmt.Errorf("its runtime belongs to session %q of the city at %q", ownerID, ownerCity)
	}
	token, err := city.sp.GetMeta(name, "GC_INSTANCE_TOKEN")
	if err != nil {
		return fmt.Errorf("reading which runtime it has: %w", err)
	}
	if token == "" || token != info.InstanceToken {
		return errors.New("its runtime is not the one on its record")
	}
	return nil
}

var errNobodyToAlert = errors.New("[session] park_alert_to unset or no mail provider")

// alertFullWindow tells the city's recipient of alerts about a session that stays full.
// When it is that session itself, which can read nothing, a person is told.
func alertFullWindow(city fullWindowCity, info sessionpkg.Info, window *fullWindow) error {
	to := strings.TrimSpace(city.cfg.Session.ParkAlertTo)
	if to == "" || city.alerts == nil {
		return errNobodyToAlert
	}
	if slices.Contains([]string{sessionpkg.MailboxAddressFromInfo(info), info.ConfiguredNamedIdentity, info.SessionNameMetadata, info.ID}, to) {
		to = personMailAddress
	}
	body := fmt.Sprintf("The context window of session %s (%s) is full, since %s or longer. It answers every message with a refusal.\n\n"+
		"gc has not restarted it: %s.\n\n"+
		"gc goes on looking and hands the session over once nothing speaks against it. It will not force it. To do so yourself: gc session reset %s\n",
		info.SessionNameMetadata, info.ID, window.since.UTC().Format(time.RFC3339), window.left, info.ID)
	_, err := city.alerts.Send(controllerMailIdentity, to, "FULL WINDOW: "+info.SessionNameMetadata+" does no work and is not handed over", body)
	return err
}

// mayStopFullWindow is asked by the tick right before it stops a session on the lane's
// request. "" means that the session has its handoff mail and may be stopped.
func (cr *CityRuntime) mayStopFullWindow(ctx context.Context, id string) (left string) {
	left, err := cr.fullWindows.mayStop(ctx, cr.fullWindowCity(), id, clock.Real{})
	if err != nil {
		return err.Error()
	}
	return left
}

func (l *fullWindowLane) mayStop(ctx context.Context, city fullWindowCity, id string, clk clock.Clock) (left string, err error) {
	// The pass may have read its rows long ago.
	current, err := sessionFrontDoor(city.sessions).GetLive(id)
	if err != nil {
		return "", err
	}
	if current.InstanceToken == "" || current.FullWindowRestart != current.InstanceToken {
		return "the request goes for another runtime of the session", nil
	}
	conversation, left, err := city.whyLeft(ctx, current, clk)
	if left != "" || err != nil {
		return left, err
	}
	address := sessionpkg.MailboxAddressFromInfo(current)
	if l.mailed[id] != current.InstanceToken {
		var failure bytes.Buffer
		if _, ok := createHandoffMail(city.mail, city.sessions, city.rec, controllerMailIdentity, address,
			[]string{"HANDOFF: the context window was full", fullWindowHandoffBody(conversation)}, "", []string{"priority:1"}, &failure); !ok {
			return "", errors.New(strings.TrimSpace(failure.String()))
		}
		if l.mailed == nil {
			l.mailed = make(map[string]string)
		}
		l.mailed[id] = current.InstanceToken
		// A mail can take seconds to store, long enough for a person to come.
		if _, left, err := city.lookForAPerson(strings.TrimSpace(current.SessionNameMetadata)); left != "" || err != nil {
			return left, err
		}
	}
	city.rec.Record(events.Event{Type: events.SessionDraining, Actor: controllerMailIdentity, Subject: address, Message: "handoff"})
	return "", nil
}

// fullWindowHandoffBody tells the new conversation what gc knows of the old one.
func fullWindowHandoffBody(conversation string) string {
	return "The conversation before this one filled its context window and could take no more turns. " +
		"gc ended it and started this one; it could not write a handoff of its own.\n\n" +
		"Its tickets are still assigned to this session unless somebody took one over meanwhile, so look before you go on. " +
		"Messages that came in at the end may have had no answer.\n\n" +
		"The old conversation's transcript is kept under the id " + conversation + "."
}

func backgroundTaskNames(tasks []worker.InFlightSubagent) string {
	names := make([]string, 0, len(tasks))
	for _, task := range tasks {
		names = append(names, firstNonEmpty(strings.TrimSpace(task.Description), task.AgentID))
	}
	return strings.Join(names, "; ")
}
