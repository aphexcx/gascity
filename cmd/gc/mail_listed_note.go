package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/mail"
	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/session"
)

// Every sender of a mail asks for a turn of its own. When two mails come at the
// same moment, the first reminder's prompt lists both, and the second reminder
// would start another turn that has nothing new to say. So a prompt hook notes
// which mails it has listed, and a reminder whose mail is noted is dropped.
//
// A reminder dropped by mistake leaves a mail unseen; one too many costs a short
// turn. The note is therefore written only by a hook that knows its output was
// shown to the session's own conversation, and believed only by a reader that
// finds the session still in that conversation. In every doubt, reading errors
// included, the reminder goes out.
//
// The note of a session is one small file beside the other records of what hooks
// have shown (inject_shown.go). It takes no lock: only the session's own hooks
// write it, and a lost write costs a reminder too many. It waits under a name of
// its own until gc hook run has handed the hook's output to the client.

const (
	mailListedSuffix = ".mail-listed.json"

	// mailAlreadyListed is why a queued reminder of a listed mail is withdrawn.
	mailAlreadyListed = "mail-already-listed"

	// mailListedGrace is how much later than the list a reminder can be asked for
	// and still be answered by it: a sender stores its mail first and asks for the
	// turn when it has found the session. A later request is a new one.
	mailListedGrace = time.Minute

	// mailListedLookLimit bounds the question that is asked while the pane is held
	// for the reminder. A busy store can take longer to give the session's record.
	mailListedLookLimit = 2 * time.Second
)

// errMailAlreadyListed ends the live delivery of a listed mail's reminder.
var errMailAlreadyListed = errors.New("a prompt hook has already listed the mail")

// mailListedNote is what the prompt hooks of one conversation have listed.
type mailListedNote struct {
	SessionID         string `json:"session_id"`
	ContinuationEpoch string `json:"continuation_epoch,omitempty"`
	// Conversation is the provider's own id of the conversation.
	Conversation string `json:"conversation"`
	// Listed holds, by mail id, when the mail was last listed.
	Listed map[string]time.Time `json:"listed"`
}

// of reports whether the note is about the conversation info is in. Only Claude
// Code tells gc of a cleared context at once. Another program can keep silent until
// its next prompt, so there is no note about its sessions.
func (n mailListedNote) of(info session.Info) bool {
	return sessionProviderFamily(info) == "claude" &&
		n.Conversation != "" && n.Conversation == strings.TrimSpace(info.SessionKey) &&
		n.SessionID == info.ID && n.ContinuationEpoch == strings.TrimSpace(info.ContinuationEpoch)
}

func readMailListedNote(cityPath, sessionID string) (mailListedNote, error) {
	var note mailListedNote
	data, err := os.ReadFile(injectShownFilePath(cityPath, sessionID, mailListedSuffix))
	if err != nil {
		return note, err
	}
	return note, json.Unmarshal(data, &note)
}

// waitingMailNotePath is where the hook of one gc hook run leaves its note. The
// run's one-time end text (hookOutputEndEnv) names it.
func waitingMailNotePath(cityPath, sessionID, outputEnd string) string {
	return injectShownFilePath(cityPath, sessionID, "."+strings.TrimSpace(outputEnd)+mailListedSuffix)
}

// settleListedMail makes the note that a hook has left, if any, the session's note
// when the client was shown the hook's output, and drops it otherwise.
func settleListedMail(outputEnd string, shown bool, stderr io.Writer) {
	sessionID := strings.TrimSpace(os.Getenv("GC_SESSION_ID"))
	if sessionID == "" {
		return
	}
	cityPath := injectShownCityPath("")
	waiting := waitingMailNotePath(cityPath, sessionID, outputEnd)
	var err error
	if shown {
		err = os.Rename(waiting, injectShownFilePath(cityPath, sessionID, mailListedSuffix))
	} else {
		err = os.Remove(waiting)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		fmt.Fprintf(stderr, "gc hook run: settling the note of listed mail: %v\n", err) //nolint:errcheck // best-effort stderr
	}
}

// noteListedMail records that the running prompt hook has listed messages in
// output. The hook calls it when its output is complete, and settleListedMail
// decides about the record.
//
// Only gc hook run shows the output of a hook that is stopped later, and hands it
// the provider's whole input. The conversation named there must be the one gc
// knows the session by, and not a nested agent's: a client that the session starts
// in its own shell runs the same hooks under the same GC_SESSION_ID, and lists the
// mail to itself.
func noteListedMail(output string, messages []mail.Message, stderr io.Writer) {
	scope := activePromptHook.Load()
	size := hookTextLen(output)
	if scope == nil || len(messages) == 0 || os.Getenv(hookOutputEndEnv) == "" || !hookTextShown(size, size) {
		return
	}
	var client hookStdinInput
	seat := scope.readSeat()
	if seat == nil || json.Unmarshal(hookInput(), &client) != nil || client.AgentID != "" {
		return
	}
	current := mailListedNote{
		SessionID:         seat.info.ID,
		ContinuationEpoch: strings.TrimSpace(seat.info.ContinuationEpoch),
		Conversation:      strings.TrimSpace(client.SessionID),
		Listed:            make(map[string]time.Time),
	}
	if !current.of(seat.info) {
		return
	}
	now := time.Now().UTC()
	if earlier, err := readMailListedNote(seat.cityPath, seat.info.ID); err == nil && earlier.of(seat.info) {
		for id, at := range earlier.Listed {
			// No reminder that this could answer is still queued after that.
			if now.Sub(at) <= defaultQueuedNudgeTTL+mailListedGrace {
				current.Listed[id] = at
			}
		}
	}
	for _, m := range messages {
		current.Listed[m.ID] = now
	}
	if err := current.write(seat.cityPath, os.Getenv(hookOutputEndEnv), now); err != nil {
		fmt.Fprintf(stderr, "gc mail check: noting the listed mail: %v\n", err) //nolint:errcheck // best-effort stderr
	}
}

func (n mailListedNote) write(cityPath, outputEnd string, now time.Time) error {
	data, err := json.Marshal(n)
	if err != nil {
		return err
	}
	path := waitingMailNotePath(cityPath, n.SessionID, outputEnd)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := fsys.WriteFileAtomic(fsys.OSFS{}, path, data, injectShownFileMode); err != nil {
		return err
	}
	pruneInjectShownRecords(filepath.Dir(path), path, now)
	return nil
}

// forgetListedMail drops the note of the session a hook runs in. A provider's
// SessionStart hooks call it: the context they announce is new, cleared or
// compacted, and no longer holds what was listed before.
func forgetListedMail(stderr io.Writer) {
	sessionID := strings.TrimSpace(os.Getenv("GC_SESSION_ID"))
	if sessionID == "" {
		return
	}
	path := injectShownFilePath(injectShownCityPath(""), sessionID, mailListedSuffix)
	if path == "" {
		return
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		fmt.Fprintf(stderr, "gc: dropping the note of listed mail: %v\n", err) //nolint:errcheck // best-effort stderr
	}
}

// mailReminderAnswered reports whether item announces a mail that target's
// session has been shown by a prompt hook in its present conversation. The session
// is read again, past any cache, and only for a mail that is noted: target can be
// older than the note, and another process may just have reset the conversation.
//
// A reminder whose delivery was tried before is never answered. Its text can stand
// in the input line, and only its own next delivery sends it from there. The first
// claim of an item stamps both times alike (nudgequeue.ClaimDueBatch).
func mailReminderAnswered(target nudgeTarget, sessFront *session.Store, item queuedNudge) bool {
	if !item.LastAttemptAt.IsZero() && item.LastAttemptAt.Before(item.ClaimedAt) {
		return false
	}
	if item.Source != "mail" || item.Reference == nil || item.Reference.Kind != "mail" || target.sessionID == "" || !sessFront.Backed() {
		return false
	}
	note, err := readMailListedNote(target.cityPath, target.sessionID)
	if errors.Is(err, os.ErrNotExist) {
		return false
	}
	var info session.Info
	if err == nil {
		at, listed := note.Listed[item.Reference.ID]
		if !listed || item.CreatedAt.After(at.Add(mailListedGrace)) {
			return false
		}
		info, err = sessFront.GetLive(target.sessionID)
	}
	if err != nil {
		if nudgeWarningWriter != nil {
			fmt.Fprintf(nudgeWarningWriter, "gc nudge: warning: cannot tell whether %s was shown mail %s, so its reminder goes out: %v\n", target.sessionID, item.Reference.ID, err) //nolint:errcheck
		}
		return false
	}
	return note.of(info)
}

// withListedMailCheck adds mailReminderAnswered to what is asked right before the
// reminder item is typed. Without an answer in mailListedLookLimit it goes out.
func withListedMailCheck(ctx context.Context, target nudgeTarget, sessStore beads.Store, item queuedNudge) context.Context {
	if sessStore == nil {
		return ctx
	}
	return runtime.WithNudgeStillDue(ctx, func() error {
		answer := make(chan bool, 1)
		go func() { answer <- mailReminderAnswered(target, sessionFrontDoor(sessStore), item) }()
		select {
		case answered := <-answer:
			if answered {
				log.Printf("mail reminder: target=%q mail=%s reason=%s; nothing typed", target.sessionName, item.Reference.ID, mailAlreadyListed)
				return errMailAlreadyListed
			}
		case <-time.After(mailListedLookLimit):
			log.Printf("mail reminder: target=%q: not known after %s whether its mail was listed, so it goes out", target.sessionName, mailListedLookLimit)
		}
		return nil
	})
}
