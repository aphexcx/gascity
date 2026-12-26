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
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/runtime/tmux"
	sessionpkg "github.com/gastownhall/gascity/internal/session"
)

// toolContextSweepInterval is short beside the time in which a person expects
// an answer. A sweep of a city without waiting messages reads one directory.
const toolContextSweepInterval = 5 * time.Second

// toolContextSweeper gives messages that no tool hook took to the nudge queue,
// which delivers to an idle session and keeps a message for one that is not
// there. idle holds the sessions that the last sweep saw idle: one look can fall
// between two tool calls, so a message leaves its hook only after two.
type toolContextSweeper struct {
	cityPath string
	cfg      *config.City
	sessions beads.Store
	nudges   beads.NudgesStore
	provider runtime.Provider
	idle     map[string]bool
}

// startToolContextSweep sweeps until ctx ends. It has a ticker of its own,
// because a controller pass can take minutes.
func (cs *controllerState) startToolContextSweep(ctx context.Context, stderr io.Writer) {
	go func() {
		ticker := time.NewTicker(toolContextSweepInterval)
		defer ticker.Stop()
		sweeper := toolContextSweeper{cityPath: cs.CityPath()}
		reported := ""
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				sweeper.cfg, sweeper.provider = cs.Config(), cs.SessionProvider()
				sweeper.sessions, sweeper.nudges = cs.SessionsBeadStore().Store, cs.NudgesBeadStore()
				problem := ""
				if err := sweeper.sweep(now); err != nil {
					problem = err.Error()
				}
				if problem != "" && problem != reported {
					fmt.Fprintf(stderr, "tool-context sweep: %s\n", problem) //nolint:errcheck // best-effort stderr
				}
				reported = problem
			}
		}
	}()
}

func (s *toolContextSweeper) sweep(now time.Time) error {
	ids, errs := tmux.StrandedToolContext(s.cityPath, now)
	seen := s.idle
	s.idle = map[string]bool{}
	if len(ids) == 0 {
		return errs
	}
	if s.sessions == nil || s.nudges.Store == nil || s.provider == nil {
		return errors.Join(errs, errors.New("messages wait for a session, but the session store, the nudge store or the session provider is missing"))
	}
	for _, id := range ids {
		if err := s.settle(id, now, seen[id]); err != nil {
			errs = errors.Join(errs, fmt.Errorf("session %s: %w", id, err))
		}
	}
	return errs
}

// settle leaves a session at work to its next hook, and queues the messages of
// every other one. It starts no session: whoever stopped one had a reason, and
// the queue keeps the messages until it runs.
func (s *toolContextSweeper) settle(id string, now time.Time, seenIdle bool) error {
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
	if looker, ok := s.provider.(runtime.IdleSnapshotProvider); ok && running {
		idle, err := looker.SnapshotIdle(target.sessionName)
		if err != nil || !idle && !quiet {
			return err
		}
		if !seenIdle {
			s.idle[id] = true
			return nil
		}
	}
	owner := target.agentKey()
	if info.Closed && info.Alias == "" && len(info.AliasHistory) > 0 {
		owner = info.AliasHistory[0] // its last one, freed for the session's successor
	}
	queued := false
	err = tmux.ReturnToolContext(s.cityPath, id, func(name string, msg tmux.ToolContextMessage) error {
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
		if msg.Source != "mail" {
			// A hold of the session knows a room line by these.
			item.HoldKey = msg.Key
			if !msg.CreatedAt.IsZero() {
				item.CreatedAt = msg.CreatedAt.UTC()
			}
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
