package api

import (
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/gastownhall/gascity/internal/events"
	"github.com/gastownhall/gascity/internal/extmsg"
	"github.com/gastownhall/gascity/internal/nudgequeue"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/session"
	"github.com/gastownhall/gascity/internal/worker"
)

// A person's line that meets a session which takes no input at that moment
// waits in its place of the conversation's queue for that session.
// inboundLineWait counts from the line's arrival. The pause between two tries
// doubles up to its longest, because each try runs a dozen tmux commands.
const (
	inboundLineWait     = 2 * time.Minute
	inboundFirstPause   = 500 * time.Millisecond
	inboundLongestPause = 5 * time.Second
)

// refusedForNow reports that a try typed nothing because of what the session
// does at this moment: a prompt's hooks run, a permission prompt is up, or
// `gc session kill` is stopping it. The same try can succeed a little later. A
// composer that holds somebody's draft is not among them: that has a verdict of
// its own, which the adapter surfaces ([extmsg.InboundDeliveryHeld]).
func refusedForNow(result worker.NudgeResult, err error) bool {
	return !result.Landed() &&
		(errors.Is(err, runtime.ErrNudgePromptHookPhase) || errors.Is(err, runtime.ErrPendingInteraction) ||
			errors.Is(err, session.ErrSessionKillPending))
}

// typeWhenFree calls try in the line's turn with the session, until the session
// takes the line, turns it away for good, or two minutes have passed since it
// arrived. It returns the last try's outcome. No try begins after the two
// minutes, but for a line that comes to its turn later than that: it has one.
//
// Between two tries the receipt says that nothing was typed, so the line
// survives the end of this process. Without a turn there is no receipt that
// would recognize a second post, and no wait: try is called once.
func typeWhenFree(turn *extmsg.InboundTurn, sessionID string, try func() (worker.NudgeResult, error)) (worker.NudgeResult, error) {
	if turn == nil {
		return try()
	}
	defer turn.Leave(sessionID)
	until := turn.QueuedAt().Add(inboundLineWait)
	for pause := inboundFirstPause; ; pause = min(2*pause, inboundLongestPause) {
		if err := turn.Enter(sessionID); err != nil {
			return worker.NudgeResult{}, fmt.Errorf("record inbound targets: %w", err)
		}
		result, err := try()
		left := time.Until(until)
		if left <= 0 || !refusedForNow(result, err) {
			return result, err
		}
		if err := turn.Refused(sessionID); err != nil {
			// The receipt still says that the line may have been typed. Only
			// a post after a restart would notice: it is refused.
			log.Printf("extmsg: recording that a line waits for session %s: %v", sessionID, err)
		}
		time.Sleep(min(pause, left))
		if time.Until(until) <= 0 {
			return result, err
		}
	}
}

// inboundRefusal is the fixed phrase for why a member got nothing of a line.
func inboundRefusal(err error) nudgequeue.Refusal {
	switch {
	case err == nil:
		return nudgequeue.RefusedNoReason
	case errors.Is(err, session.ErrSessionNotFound), errors.Is(err, session.ErrSessionClosed), errors.Is(err, session.ErrSessionKillPending):
		return nudgequeue.RefusedSessionGone
	default:
		return nudgequeue.RefusalOf(err)
	}
}

// announceUndelivered records that gc gave up a person's line for one member,
// or, when m names no session, before it knew the members.
func (s *Server) announceUndelivered(conv extmsg.ConversationRef, messageID string, arrived time.Time, m extmsg.InboundDeliveryMember) {
	s.extmsgEmitEvent()(events.ExtMsgInboundUndelivered, m.SessionID, extmsg.InboundUndeliveredEventPayload{
		Provider:          conv.Provider,
		ConversationID:    conv.ConversationID,
		ProviderMessageID: messageID,
		TargetSession:     m.SessionID,
		Selector:          m.Selector,
		Refusal:           m.Refusal,
		WaitedMS:          max(0, time.Since(arrived).Milliseconds()),
	})
}
