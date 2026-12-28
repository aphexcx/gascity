package main

import (
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/gastownhall/gascity/internal/nudgequeue"
	"github.com/gastownhall/gascity/internal/runtime/tmux"
)

// toolContextLockWait bounds the wait for the queue's lock in one tool hook. The
// client waits for the hook, and drops its output when the hook's time runs out.
const toolContextLockWait = 2 * time.Second

var (
	errToolHookHeld     = errors.New("the session is held")
	errToolHookReleased = errors.New("the session is held no more")
)

// toolContextHook gives the model the messages that wait for its session. A hold
// of the session owns its room lines, those too that came before it: the model
// gets them at the release. Mail and direct messages are given during a hold as
// they are typed into a held session.
type toolContextHook struct {
	city, id string
	write    func(text string) error // gives the text to the model
	stderr   io.Writer
	lockBy   time.Time
}

func (h *toolContextHook) run(now time.Time) error {
	h.lockBy = now.Add(toolContextLockWait)
	held, err := nudgequeue.SessionHeld(h.city, h.id)
	if err == nil && !held {
		err = tmux.ConsumeToolContext(h.city, h.id, h.give)
		if errors.Is(err, errToolHookHeld) {
			err = nil // the hold began meanwhile
		} else if !errors.Is(err, nudgequeue.ErrLockTimeout) {
			return err
		}
	}
	// An error here means that nobody knows whether the session is held: then its
	// room lines wait, and only the others are given.
	if err == nil {
		err = h.holdRoomLines()
	}
	if errors.Is(err, errToolHookReleased) {
		err = nil // the next hook gives them
	}
	return errors.Join(err, tmux.ConsumeToolContextIf(h.city, h.id, func(m tmux.ToolContextMessage) bool { return !isRoomLine(m) }, h.give))
}

// holdRoomLines moves the room lines that wait into the session's hold. The error is
// errToolHookReleased when there is none any more.
func (h *toolContextHook) holdRoomLines() error {
	for moved := true; moved; {
		moved = false
		err := tmux.ConsumeToolContextIf(h.city, h.id, isRoomLine, func(_ string, given []tmux.ToolContextMessage) error {
			held, err := nudgequeue.HoldWaiting(h.city, h.id, h.deliveries(given), time.Until(h.lockBy))
			if err == nil && !held {
				return errToolHookReleased
			}
			moved = held
			return err
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// give writes text under the queue's lock when it holds room lines, so that no
// hold begins between the look for one, the output and the record. A hold that
// begins later queues the lines again that the session never answered, and finds
// them by that record.
func (h *toolContextHook) give(text string, given []tmux.ToolContextMessage) error {
	lines := h.deliveries(given)
	if len(lines) == 0 {
		return h.write(text)
	}
	written := false
	var writeErr error
	// Not withNudgeQueueState: the upkeep that follows there has no such bound.
	err := nudgequeue.WithStateWait(h.city, time.Until(h.lockBy), func(state *nudgeQueueState) error {
		if state.SessionHolds[h.id] != nil {
			return errToolHookHeld
		}
		if writeErr = h.write(text); writeErr != nil {
			return writeErr
		}
		written = true
		for _, line := range lines {
			line.DeliveredAt, line.Outcome = time.Now().UTC(), "accepted_for_injection"
			state.RecordDelivery(line)
		}
		return nil
	})
	if writeErr != nil || errors.Is(err, errToolHookHeld) || errors.Is(err, nudgequeue.ErrLockTimeout) {
		return err
	}
	if err != nil && !written {
		// The queue's own file cannot be read. The holds can, and the session has
		// none, so this does not keep the lines from it.
		if err := h.write(text); err != nil {
			return err
		}
	}
	if err != nil {
		fmt.Fprintf(h.stderr, "gc nudge drain: the messages were given to the session, but not recorded: %v\n", err) //nolint:errcheck // best-effort stderr
	}
	return nil
}

// deliveries are the room lines among given, as the queue keeps them.
func (h *toolContextHook) deliveries(given []tmux.ToolContextMessage) []nudgequeue.HeldDelivery {
	var lines []nudgequeue.HeldDelivery
	for _, m := range given {
		if isRoomLine(m) {
			lines = append(lines, nudgequeue.HeldDelivery{SessionID: h.id, Source: m.Source, Key: m.Key, Message: m.Message, CreatedAt: m.CreatedAt})
		}
	}
	return lines
}

// isRoomLine tells a line of a conversation from a mail's reminder and a direct
// message, which nobody keeps for a session that is held.
func isRoomLine(m tmux.ToolContextMessage) bool {
	return m.Source != "" && m.Source != "mail"
}
