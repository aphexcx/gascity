package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/nudgequeue"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/runtime/tmux"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
)

// toolContextSweepInterval is short beside the time in which a person expects
// an answer. A sweep without waiting messages reads one directory.
const toolContextSweepInterval = 5 * time.Second

// toolContextSweeper gives messages that no tool hook took to the nudge queue,
// which delivers to an idle session and keeps a message for one that is not
// there. idle holds the messages that the last sweep saw beside an idle session: one
// look can fall between two tool calls, so a message leaves its hook only after two.
type toolContextSweeper struct {
	cityPath string
	cfg      *config.City
	sessions beads.Store
	nudges   beads.NudgesStore
	provider runtime.Provider
	idle     map[string]bool
}

// startToolContextSweep looks after the city's waiting messages until ctx ends. It
// looks once when it starts and once at each new configuration. It has a ticker
// only while the configuration has the setting on somewhere, or while messages
// wait that were left before the setting was taken away.
//
// The ticker is its own, because a controller pass can take minutes.
func (cs *controllerState) startToolContextSweep(ctx context.Context, stderr io.Writer) {
	go func() {
		var ticker *time.Ticker
		var ticks <-chan time.Time
		stop := func() {
			if ticker != nil {
				ticker.Stop()
			}
			ticker, ticks = nil, nil
		}
		defer stop()
		sweeper := toolContextSweeper{cityPath: cs.CityPath()}
		reported := ""
		report := func(err error) {
			problem := ""
			if err != nil {
				problem = err.Error()
			}
			if problem != "" && problem != reported {
				fmt.Fprintf(stderr, "tool-context sweep: %s\n", problem) //nolint:errcheck // best-effort stderr
			}
			reported = problem
		}
		var swept error
		for {
			needed, err := sweeper.needed(cs.Config().ToolContextOn())
			report(errors.Join(err, swept))
			if !needed {
				stop()
			} else if ticker == nil {
				ticker = time.NewTicker(toolContextSweepInterval)
				ticks = ticker.C
			}
			select {
			case <-ctx.Done():
				if needed {
					// Nobody looks from now on. What waits is found at the next start.
					_, err := tmux.CloseToolContext(sweeper.cityPath)
					report(err)
				}
				return
			case <-cs.toolContextConfig:
			case now := <-ticks:
				sweeper.cfg, sweeper.provider = cs.Config(), cs.SessionProvider()
				sweeper.sessions, sweeper.nudges = cs.SessionsBeadStore().Store, cs.NudgesBeadStore()
				swept = sweeper.sweep(now)
			}
		}
	}()
}

// wakeToolContextSweep says that there is a new configuration.
func (cs *controllerState) wakeToolContextSweep() {
	select {
	case cs.toolContextConfig <- struct{}{}:
	default: // it has yet to see an earlier one, and reads the newest then
	}
}

// needed reports whether the messages have to be looked after from now on. While
// the setting is on senders may leave some. Once it is off nobody may, and only
// what they left before counts.
func (s *toolContextSweeper) needed(on bool) (bool, error) {
	if on {
		return true, tmux.OpenToolContext(s.cityPath)
	}
	return tmux.CloseToolContext(s.cityPath)
}

func (s *toolContextSweeper) sweep(now time.Time) error {
	ids, errs := tmux.StrandedToolContext(s.cityPath, now)
	before := s.idle
	s.idle = map[string]bool{}
	if len(ids) == 0 {
		return errs
	}
	if s.sessions == nil || s.nudges.Store == nil || s.provider == nil {
		return errors.Join(errs, errors.New("messages wait for a session, but the session store, the nudge store or the session provider is missing"))
	}
	for _, id := range ids {
		if err := s.settle(id, now, before); err != nil {
			errs = errors.Join(errs, fmt.Errorf("session %s: %w", id, err))
		}
	}
	return errs
}

// asks reports whether a permission dialog is open in the session. The runtime
// tells one from a text on the screen that quotes it.
func (s *toolContextSweeper) asks(sessionName string) (bool, error) {
	dialogs, ok := s.provider.(runtime.InteractionProvider)
	if !ok {
		return false, nil
	}
	pending, err := dialogs.Pending(sessionName)
	if errors.Is(err, runtime.ErrInteractionUnsupported) {
		return false, nil
	}
	return pending != nil, err
}

// settle leaves a session at work to its next hook, and queues the messages of
// every other one. It starts no session: whoever stopped one had a reason, and
// the queue keeps the messages until it runs. before holds the messages that the
// last sweep saw beside their idle session.
func (s *toolContextSweeper) settle(id string, now time.Time, before map[string]bool) error {
	target := nudgeTarget{cityPath: s.cityPath, cfg: s.cfg, sessionID: id}
	info, err := sessionFrontDoor(s.sessions).Get(id)
	switch {
	case err == nil:
		target = resolveNudgeTargetFromSessionInfo(s.cityPath, s.cfg, info)
	case !errors.Is(err, sessionpkg.ErrSessionNotFound) && !errors.Is(err, beads.ErrNotFound):
		return err
	}
	running, quiet := false, false
	if err == nil && !info.Closed {
		obs, err := workerObserveNudgeTarget(target, s.sessions, s.provider)
		if err != nil {
			return err
		}
		running = obs.Running
		// A session at work redraws its timer all the time. One that draws and
		// writes nothing is at rest, even when its screen quotes what a session at
		// work shows.
		quiet = obs.LastActivity != nil && !obs.LastActivity.IsZero() && now.Sub(*obs.LastActivity) >= defaultNudgePollQuiescence
	}
	take := tmux.ReturnToolContext
	if looker, ok := s.provider.(runtime.IdleSnapshotProvider); ok && running {
		idle, err := looker.SnapshotIdle(target.sessionName)
		if err != nil {
			return err
		}
		if !idle {
			if !quiet {
				return nil
			}
			// A turn that waits for an answer to its dialog stands still and is not
			// over: the next hook comes after the answer.
			if asks, err := s.asks(target.sessionName); err != nil || asks {
				return err
			}
		}
		take = func(city, id string, give func(string, tmux.ToolContextMessage) error) error {
			return tmux.ReturnStrandedToolContext(city, id, now, func(name string) bool {
				s.idle[name] = true
				return before[name]
			}, give)
		}
	}
	// The messages belong to the session they were sent to. When it is gone only the
	// next session of the same configured name may have them. An alias proves
	// nothing: it can be cleared and given to another session.
	seat := sessionpkg.NamedSessionIdentityInfo(info)
	owner := id
	if seat != "" && (target.matchesQueueAgent(seat) || !sessionHoldsNudgeFence(info)) {
		owner = seat
	}
	queued := false
	err = take(s.cityPath, id, func(name string, msg tmux.ToolContextMessage) error {
		if isRoomLine(msg) && sessionHoldsNudgeFence(info) {
			// The hold gives it before the lines that came later. The queue would give
			// it after all of them.
			line := nudgequeue.HeldDelivery{SessionID: id, Source: msg.Source, Key: msg.Key, Message: msg.Message, CreatedAt: msg.CreatedAt}
			if held, err := nudgequeue.HoldWaiting(s.cityPath, id, []nudgequeue.HeldDelivery{line}, nudgequeue.DefaultLockWait); held || err != nil {
				return err
			}
		}
		opts, text := queuedNudgeOptionsFromTarget(target), msg.Message
		if msg.Source == "mail" {
			// The queue names the source itself, and drops the reminder of a mail
			// that was read meanwhile.
			text = strings.TrimPrefix(text, "[mail] ")
			if msg.Key != "" {
				opts.Reference = &nudgeReference{Kind: "mail", ID: msg.Key}
			}
		}
		item := newQueuedNudgeWithOptions(owner, text, firstNonEmpty(msg.Source, "session"), now, opts)
		item.Seat = seat
		// The queue gives its items in the order in which they were sent. How long
		// one may wait there counts from now.
		item.CreatedAt, item.QueuedAt = msg.CreatedAt.UTC(), now.UTC()
		if msg.Source != "mail" {
			// A hold of the session knows a room line by this and its time.
			item.HoldKey = msg.Key
		}
		// One message keeps one id, so a try that was cut off after the queue
		// had it does not queue it twice.
		item.ID, item.ReservationID = "tool-"+name, "tool-"+name
		if err := enqueueQueuedNudgeWithStore(s.cityPath, s.nudges, item); err != nil {
			return err
		}
		queued = true
		return nil
	})
	if queued && running {
		maybeStartNudgePoller(target)
	}
	return err
}
