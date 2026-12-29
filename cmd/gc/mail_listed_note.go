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
// write it, and a lost write costs a reminder too many.

const (
	mailListedSuffix = ".mail-listed.json"

	// mailAlreadyListed is why a queued reminder of a listed mail is withdrawn.
	mailAlreadyListed = "mail-already-listed"

	// mailListedGrace is how much later than the list a reminder can be asked for
	// and still be answered by it: a sender stores its mail first and asks for the
	// turn when it has found the session. A later request is a new one.
	mailListedGrace = time.Minute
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

// of reports whether the note is about the conversation info is in.
func (n mailListedNote) of(info session.Info) bool {
	return n.Conversation != "" && n.Conversation == strings.TrimSpace(info.SessionKey) &&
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

// noteListedMail records that the running prompt hook has listed messages in
// output. The hook calls it when its output is complete.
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
	if err := current.write(seat.cityPath, now); err != nil {
		fmt.Fprintf(stderr, "gc mail check: noting the listed mail: %v\n", err) //nolint:errcheck // best-effort stderr
	}
}

func (n mailListedNote) write(cityPath string, now time.Time) error {
	data, err := json.Marshal(n)
	if err != nil {
		return err
	}
	path := injectShownFilePath(cityPath, n.SessionID, mailListedSuffix)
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
func mailReminderAnswered(target nudgeTarget, sessFront *session.Store, item queuedNudge) bool {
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
// reminder item is typed.
func withListedMailCheck(ctx context.Context, target nudgeTarget, sessStore beads.Store, item queuedNudge) context.Context {
	if sessStore == nil {
		return ctx
	}
	return runtime.WithNudgeStillDue(ctx, func() error {
		if mailReminderAnswered(target, sessionFrontDoor(sessStore), item) {
			log.Printf("mail reminder: target=%q mail=%s reason=%s; nothing typed", target.sessionName, item.Reference.ID, mailAlreadyListed)
			return errMailAlreadyListed
		}
		return nil
	})
}
