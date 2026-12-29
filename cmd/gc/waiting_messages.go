package main

import (
	"fmt"
	"time"

	"github.com/gastownhall/gascity/internal/nudgequeue"
	"github.com/gastownhall/gascity/internal/session"
)

// messageWaitReportedAfter is how long a message waits for a named session of which
// none runs before the city's log says so. Most starts take less, and of a slower one
// the entry is true as well.
const messageWaitReportedAfter = 5 * time.Minute

// messageWait is what the controller knows of a queued message for a named session
// of which none runs.
type messageWait struct {
	since    time.Time // the first pass that found none running
	reported bool
}

// reportWaitingMessages writes to the city's log the queued messages for a configured
// named session of which none has run for messageWaitReportedAfter: one entry for each
// message, and another only when a session of the name ran and stopped in between.
//
// The rooms of such a session stay open, and a line into one of them asks for the
// session's next start. When that start fails, or is not tried because the agent is
// suspended, the line waits for the start after it. Its sender was answered "pending"
// at once, and nothing starts an on-demand session again until somebody asks for it,
// so without this entry nobody learns that the line is still there. The queue's own
// word comes when the message expires, and not always in this log: another session's
// poller can be the one that expires it.
//
// configured is the set of qualified names of the city's configured named sessions,
// sessions the snapshot of the open ones.
func (cr *CityRuntime) reportWaitingMessages(configured map[string]bool, sessions *sessionBeadSnapshot, now time.Time) {
	if sessions == nil || sessions.LoadError() != nil {
		return // This pass does not know which sessions run.
	}
	queue, err := nudgequeue.LoadQueueOnly(cr.cityPath)
	if err != nil {
		fmt.Fprintf(cr.stderr, "%s: looking for waiting messages: %v\n", cr.logPrefix, err) //nolint:errcheck
		return
	}
	running := make(map[string]bool)
	for _, info := range sessions.OpenInfos() {
		if info.State == session.StateActive {
			running[namedSessionIdentityInfo(info)] = true
		}
	}
	waits := make(map[string]messageWait)
	for _, item := range queue.Pending {
		// A named session's messages are queued under its qualified name.
		if !configured[item.Agent] || running[item.Agent] || isReminder(item) {
			continue
		}
		wait, known := cr.messageWaits[item.ID]
		if !known {
			wait.since = now
		}
		if !wait.reported && now.Sub(wait.since) >= messageWaitReportedAfter {
			wait.reported = true
			fmt.Fprintf(cr.stderr, "session reconciler: message %s for %q waits since %s and no session of that name runs; it goes to the next one that starts before %s\n", //nolint:errcheck
				item.ID, item.Agent, item.CreatedAt.Format(time.RFC3339), item.ExpiresAt.Format(time.RFC3339))
		}
		waits[item.ID] = wait
	}
	cr.messageWaits = waits
}

// isReminder reports whether a queued message only points at something that has a
// record of its own: a mail, a wait or a ticket.
func isReminder(item nudgequeue.Item) bool {
	switch item.Source {
	case "mail", "wait", "sling":
		return true
	default:
		return false
	}
}
