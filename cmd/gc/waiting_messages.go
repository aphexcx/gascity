package main

import (
	"fmt"
	"os"
	"time"

	"github.com/gastownhall/gascity/internal/nudgequeue"
	"github.com/gastownhall/gascity/internal/session"
)

const (
	// messageWaitReportedAfter is how long a message is queued for a named session, and
	// no active record of one is seen, before the city's log names the message.
	messageWaitReportedAfter = 5 * time.Minute

	// messageLookEvery and messageLookBytes bound what the looks for waiting messages
	// read of the queue: one look in messageLookEvery at most, and no more than
	// messageLookBytes in that time on average, for a longer queue is read less often.
	messageLookEvery = time.Minute
	messageLookBytes = 1 << 20
)

// lookForWaitingMessages is one controller tick of reportWaitingMessages: the queue is
// read when the next look is due, and the sessions are looked at in any case.
func (cr *CityRuntime) lookForWaitingMessages(configured map[string]bool, sessions *sessionBeadSnapshot, now time.Time) {
	if now.Before(cr.messageLookDue) {
		cr.noteInactiveNames(configured, sessions, now)
		return
	}
	cr.reportWaitingMessages(configured, sessions, now)
}

// noteInactiveNames notes since when no active record of a session is seen for each
// configured name. It returns false when there is no such name, or the sessions could
// not be read.
func (cr *CityRuntime) noteInactiveNames(configured map[string]bool, sessions *sessionBeadSnapshot, now time.Time) bool {
	if len(configured) == 0 {
		cr.inactiveNames, cr.messageWaits = nil, nil
		return false
	}
	if sessions == nil || sessions.LoadError() != nil {
		return false
	}
	active := make(map[string]bool)
	for _, info := range sessions.OpenInfos() {
		if info.State == session.StateActive {
			active[namedSessionIdentityInfo(info)] = true
		}
	}
	inactive := make(map[string]time.Time)
	for name := range configured {
		if active[name] {
			continue
		}
		since, known := cr.inactiveNames[name]
		if !known {
			since = now
		}
		inactive[name] = since
	}
	cr.inactiveNames = inactive
	return true
}

// reportWaitingMessages reads the queue and writes one line to the city's log for each
// message that has been queued for a configured named session for
// messageWaitReportedAfter, when no active record of a session of that name was seen in
// that time. A message gets another line only when one was seen in between. All this is
// kept in memory, so a controller that starts again also names a message again.
//
// The line says what was seen. It gives no cause, for a message can be queued on
// purpose for a session that sleeps, and it says nothing of a delivery: that is decided
// elsewhere, and a message can expire while its session is busy.
//
// configured is the set of qualified names of the city's configured named sessions,
// sessions the snapshot of the open ones.
func (cr *CityRuntime) reportWaitingMessages(configured map[string]bool, sessions *sessionBeadSnapshot, now time.Time) {
	if !cr.noteInactiveNames(configured, sessions, now) {
		return
	}
	cr.messageLookDue = now.Add(messageLookPause(cr.cityPath))
	queue, err := nudgequeue.LoadQueueOnly(cr.cityPath)
	if err != nil {
		if text := err.Error(); text != cr.messageLookError && cr.logWaitingMessages("looking for waiting messages: "+text) {
			cr.messageLookError = text
		}
		return
	}
	cr.messageLookError = ""

	waits := make(map[string]time.Time)
	for _, item := range queue.Pending {
		// A named session's messages are queued under its qualified name.
		inactive, waiting := cr.inactiveNames[item.Agent]
		if !waiting || isReminder(item) {
			continue
		}
		logged := cr.messageWaits[item.ID]
		if !logged.Equal(inactive) && now.Sub(inactive) >= messageWaitReportedAfter && now.Sub(item.CreatedAt) >= messageWaitReportedAfter &&
			cr.logWaitingMessages(waitingMessageLine(item, inactive, now)) {
			logged = inactive
		}
		waits[item.ID] = logged
	}
	for _, item := range queue.InFlight {
		// A claim that fails gives the message back, and it is still the same wait.
		if logged, known := cr.messageWaits[item.ID]; known {
			waits[item.ID] = logged
		}
	}
	cr.messageWaits = waits
}

// messageLookPause returns how long the look that reads the queue now puts off the next
// one: messageLookEvery for each messageLookBytes of the queue's file that it begins.
func messageLookPause(cityPath string) time.Duration {
	begun := int64(1)
	// A file that cannot be examined cannot be read either, and the read says so.
	if file, err := os.Stat(nudgequeue.StatePath(cityPath)); err == nil {
		begun = max(begun, (file.Size()+messageLookBytes-1)/messageLookBytes)
	}
	return time.Duration(begun) * messageLookEvery
}

// logWaitingMessages writes a line to the city's log, which cities of one supervisor
// share, and reports whether it was written.
func (cr *CityRuntime) logWaitingMessages(line string) bool {
	_, err := fmt.Fprintf(cr.stderr, "%s: city '%s': %s\n", cr.logPrefix, cr.cityName, line)
	return err == nil
}

// waitingMessageLine says what was seen of a message by now, and of the session it is
// queued for since inactive. It never shows the text.
func waitingMessageLine(item nudgequeue.Item, inactive, now time.Time) string {
	expiry := "nominal expiry"
	if !item.ExpiresAt.IsZero() && !item.ExpiresAt.After(now) {
		expiry = "past its nominal expiry"
	}
	return fmt.Sprintf("message %s for %q is queued since %s, %s %s; no active record of a session of that name was seen since %s",
		item.ID, item.Agent, item.CreatedAt.Format(time.RFC3339), expiry, item.ExpiresAt.Format(time.RFC3339), inactive.UTC().Format(time.RFC3339))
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
