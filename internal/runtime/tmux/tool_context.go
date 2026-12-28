package tmux

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/citylayout"
	"github.com/gastownhall/gascity/internal/promptsafe"
	"github.com/gastownhall/gascity/internal/runtime"
)

// Tool context is the road between tool calls: a message for a session at work
// waits as one file until the client's next tool hook gives it to the model. A
// rename decides who has it, so a hook, a sender that finds the session idle
// and the sweep of what no hook took never hand over the same message.
const (
	toolContextReady   = ".ready"
	toolContextClaimed = ".claimed"
	// toolContextUnreadable ends the name of a file that holds no message. It is
	// kept for a person to look at, out of the way of the messages behind it.
	toolContextUnreadable = ".unreadable"
	// toolContextOpen is the file that stands beside the messages while the city's
	// controller looks after them. Nobody leaves a message without it.
	toolContextOpen = "open"

	// toolContextWholeBytes is how much of a hook's text Claude Code shows the
	// model whole. Of a longer one it shows the first 2,000 characters. It
	// counts characters, of which a text never has more than bytes.
	toolContextWholeBytes = 10_000

	// toolContextStrandedAfter is how long a message waits before it can count
	// as one that no hook will take, and toolContextClaimLimit how long a hook
	// may hold its claim. The client ends the hook after 15 seconds.
	toolContextStrandedAfter = 10 * time.Second
	toolContextClaimLimit    = 2 * time.Minute

	reminderOpenTag  = "<system-reminder>"
	reminderCloseTag = "</system-reminder>"
)

// ToolContextMessage is what one file holds: the message as its sender wrote it,
// and what it is.
type ToolContextMessage struct {
	Message string `json:"message"`
	runtime.ToolBoundary
}

// toolContextHead opens what a hook gives the model. It counts the reminders
// that follow, so that a reader of the transcript can tell gc's hand-over from
// a text that quotes one.
func toolContextHead(n int) string {
	if n == 1 {
		return "While you were working, a message arrived. Read it now. If it wants an answer from you, answer before you go on with this turn.\n\n"
	}
	return fmt.Sprintf("While you were working, %d messages arrived. Read them now. Where one wants an answer from you, answer before you go on with this turn.\n\n", n)
}

// toolContextBlocks gives text as whole reminders and counts them. A text that
// is none yet becomes one, without the tags a sender may have put into it.
func toolContextBlocks(text string) (string, int) {
	text = strings.TrimSpace(text)
	parts := strings.Split(text, reminderCloseTag)
	whole := len(parts) > 1 && parts[len(parts)-1] == ""
	for _, part := range parts[:len(parts)-1] {
		part = strings.TrimSpace(part)
		whole = whole && strings.HasPrefix(part, reminderOpenTag+"\n") && strings.Count(part, reminderOpenTag) == 1
	}
	if whole {
		return text + "\n", len(parts) - 1
	}
	return reminderOpenTag + "\n" + promptsafe.SanitizeForSystemReminder(text) + "\n" + reminderCloseTag + "\n", 1
}

// OpenToolContext lets senders leave messages: the caller looks from now on for
// those that no hook takes ([StrandedToolContext]).
func OpenToolContext(city string) error {
	dir, err := toolContextDir(city)
	if err != nil {
		return err
	}
	path := filepath.Join(dir, toolContextOpen)
	if _, err := os.Stat(path); err == nil {
		return nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("creating tool context directory: %w", err)
	}
	return os.WriteFile(path, nil, 0o600)
}

// CloseToolContext lets no sender leave a message any more, and reports whether
// some still wait. Once it says no, none can come: a sender looks for the open
// file after it has put its message down, and takes the message back without it.
func CloseToolContext(city string) (waiting bool, err error) {
	dir, err := toolContextDir(city)
	if err != nil {
		return false, err
	}
	if err := os.Remove(filepath.Join(dir, toolContextOpen)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return true, err
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err != nil || slices.ContainsFunc(entries, func(entry os.DirEntry) bool {
		return strings.HasSuffix(entry.Name(), toolContextReady) || strings.HasSuffix(entry.Name(), toolContextClaimed)
	}), err
}

// toolContextIsOpen reports whether [OpenToolContext] holds for dir.
func toolContextIsOpen(dir string) (bool, error) {
	_, err := os.Stat(filepath.Join(dir, toolContextOpen))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func toolContextDir(city string) (string, error) {
	if !filepath.IsAbs(city) {
		return "", fmt.Errorf("tool context needs an absolute city path, not %q", city)
	}
	return citylayout.RuntimePath(city, "tool-context"), nil
}

// toolContextPrefix begins the file names of a session's messages. A session id
// can hold a dot but no "@".
func toolContextPrefix(id string) (string, error) {
	if id == "" || id == "." || id == ".." || strings.ContainsAny(id, "@/\\") {
		return "", fmt.Errorf("invalid session %q for tool context", id)
	}
	return id + "@", nil
}

// waitingToolContext lists the files of a session's waiting messages, oldest
// first.
func waitingToolContext(city, id string) ([]string, error) {
	dir, err := toolContextDir(city)
	if err != nil {
		return nil, err
	}
	prefix, err := toolContextPrefix(id)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir) // sorted by name, which begins with the time
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, entry := range entries {
		if entry.Type().IsRegular() && strings.HasPrefix(entry.Name(), prefix) && strings.HasSuffix(entry.Name(), toolContextReady) {
			paths = append(paths, filepath.Join(dir, entry.Name()))
		}
	}
	return paths, nil
}

// claimToolContext takes a waiting message from everybody else. False means
// that somebody took it first. The time of the claim is set before the claim,
// so that a claim never looks older than it is.
func claimToolContext(path string) (bool, error) {
	now := time.Now()
	err := os.Chtimes(path, now, now)
	if err == nil {
		err = os.Rename(path, path+toolContextClaimed)
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// OfferToolContext leaves one message to the running session's next tool hook.
// It is there before the look at the session, so that a hook at the turn's end
// cannot miss it. False means that the caller still owns the ordinary delivery:
// the session is idle, the message is empty or too long to be shown whole by a hook, or
// nobody would look after a message that no hook takes ([OpenToolContext]).
func OfferToolContext(city, id string, msg ToolContextMessage, idle func() (bool, error)) (bool, error) {
	if blocks, n := toolContextBlocks(msg.Message); msg.Message == "" || len(toolContextHead(n))+len(blocks) > toolContextWholeBytes {
		return false, nil
	}
	if msg.CreatedAt.IsZero() {
		msg.CreatedAt = time.Now()
	}
	data, err := json.Marshal(msg)
	if err != nil {
		return false, err
	}
	dir, err := toolContextDir(city)
	if err != nil {
		return false, err
	}
	prefix, err := toolContextPrefix(id)
	if err != nil {
		return false, err
	}
	if open, err := toolContextIsOpen(dir); err != nil || !open {
		return false, err
	}
	f, err := os.CreateTemp(dir, fmt.Sprintf("%s%019d-", prefix, time.Now().UnixNano()))
	if err != nil {
		return false, err
	}
	_, writeErr := f.Write(data)
	if err := errors.Join(writeErr, f.Close()); err != nil {
		return false, errors.Join(err, os.Remove(f.Name()))
	}
	path := f.Name() + toolContextReady
	if err := os.Rename(f.Name(), path); err != nil {
		return false, errors.Join(err, os.Remove(f.Name()))
	}
	open, probeErr := toolContextIsOpen(dir)
	if open {
		var ready bool
		if ready, probeErr = idle(); !ready && probeErr == nil {
			return true, nil
		}
	}
	// Never deliver after a hook's claim, even if the session has since gone
	// idle or a look failed.
	if err := os.Remove(path); errors.Is(err, os.ErrNotExist) {
		return true, nil
	} else if err != nil {
		return true, errors.Join(probeErr, err)
	}
	return false, probeErr
}

// errNoToolContextMessage is in the error for a file that was read and holds no
// message. It never will, so nothing is lost when nobody reads it again.
var errNoToolContextMessage = errors.New("the file holds no message")

// readToolContext reads one waiting message. False means that somebody took it
// or, with an error, that there is none to be had: errNoToolContextMessage, or a
// read that failed and can succeed the next time.
func readToolContext(path string) (msg ToolContextMessage, there bool, err error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return msg, false, nil
	}
	if err == nil && (json.Unmarshal(data, &msg) != nil || msg.Message == "") {
		err = errNoToolContextMessage
	}
	if err != nil {
		return msg, false, fmt.Errorf("reading waiting message %s: %w", filepath.Base(path), err)
	}
	if msg.CreatedAt.IsZero() {
		msg.CreatedAt = toolContextNameTime(path)
	}
	return msg, true, nil
}

// toolContextNameTime is when the message of a file was left there, for a file that
// does not say when it was sent: the first release of the tool hooks wrote no time
// for a direct message and for the line of a peer. The name has it, in nanoseconds in
// nineteen digits behind the "@".
//
// A name without it says nothing about the message's age. The message then counts as
// sent now, when it is read. That is later than it was, so it comes behind the
// messages whose time is known, and never before one that is older.
func toolContextNameTime(path string) time.Time {
	_, name, _ := strings.Cut(filepath.Base(path), "@")
	digits, _, _ := strings.Cut(name, "-")
	if ns, err := strconv.ParseUint(digits, 10, 63); err == nil && len(digits) == 19 {
		return time.Unix(0, int64(ns))
	}
	return time.Now()
}

// ConsumeToolContext is a tool hook: it hands emit the session's waiting
// messages in one text, as many as the model is shown whole. The rest wait for
// the next hook. A message is removed only after emit returned nil, so one whose
// hook was ended before that is given again. A file without a message is left to
// ReturnToolContext.
func ConsumeToolContext(city, id string, emit func(text string, given []ToolContextMessage) error) error {
	return ConsumeToolContextIf(city, id, func(ToolContextMessage) bool { return true }, emit)
}

// ConsumeToolContextIf is [ConsumeToolContext] for the messages that pick chooses.
// The others stay where they are.
func ConsumeToolContextIf(city, id string, pick func(ToolContextMessage) bool, emit func(text string, given []ToolContextMessage) error) (err error) {
	paths, err := waitingToolContext(city, id)
	if err != nil {
		return err
	}
	var claimed []string
	var given []ToolContextMessage
	defer func() {
		delivered := err == nil
		for _, path := range claimed {
			if delivered {
				err = errors.Join(err, os.Remove(path+toolContextClaimed))
			} else {
				err = errors.Join(err, os.Rename(path+toolContextClaimed, path))
			}
		}
	}()
	var body strings.Builder
	count := 0
	for _, path := range paths {
		msg, there, _ := readToolContext(path)
		if !there || !pick(msg) {
			continue
		}
		blocks, n := toolContextBlocks(msg.Message)
		if count > 0 && len(toolContextHead(count+n))+body.Len()+len(blocks) > toolContextWholeBytes {
			break
		}
		if ok, err := claimToolContext(path); err != nil {
			return err
		} else if !ok {
			continue
		}
		claimed = append(claimed, path)
		given = append(given, msg)
		body.WriteString(blocks)
		count += n
	}
	if count == 0 {
		return nil
	}
	return emit(toolContextHead(count)+body.String(), given)
}

// StrandedToolContext names the sessions with a message that no hook took in
// time. No hook runs when a turn is interrupted or ends in an API error, and
// one at the turn's end can have looked just before the message came. A
// session still at work can be among them: its next hook comes. The claim of a
// hook that ended without its output runs out here.
func StrandedToolContext(city string, now time.Time) ([]string, error) {
	dir, err := toolContextDir(city)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var ids []string
	var errs error
	for _, entry := range entries {
		id, _, ok := strings.Cut(entry.Name(), "@")
		held := strings.HasSuffix(entry.Name(), toolContextClaimed)
		if !ok || !held && !strings.HasSuffix(entry.Name(), toolContextReady) {
			continue
		}
		info, err := entry.Info()
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			errs = errors.Join(errs, err)
			continue
		}
		limit := toolContextStrandedAfter
		if held {
			limit = toolContextClaimLimit
		}
		if now.Sub(info.ModTime()) < limit {
			continue
		}
		if held {
			path := filepath.Join(dir, entry.Name())
			if err := os.Rename(path, strings.TrimSuffix(path, toolContextClaimed)); err != nil {
				if !errors.Is(err, os.ErrNotExist) {
					errs = errors.Join(errs, err)
				}
				continue
			}
		}
		if !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids, errs
}

// ReturnToolContext takes a session's waiting messages back from its hooks,
// oldest first. give owns a message once it returns nil; name is the same for
// every try of one message. A file without a message is put aside and reported. One
// that could not be read waits for the next try. Neither holds back the messages
// behind it.
func ReturnToolContext(city, id string, give func(name string, msg ToolContextMessage) error) error {
	return returnToolContext(city, id, func(string, time.Time) bool { return true }, give)
}

// ReturnStrandedToolContext is [ReturnToolContext] for a session whose next hook may
// still come: it takes only messages that have waited as long as
// [StrandedToolContext] asks, and of those the ones that pick chooses.
func ReturnStrandedToolContext(city, id string, now time.Time, pick func(name string) bool, give func(name string, msg ToolContextMessage) error) error {
	return returnToolContext(city, id, func(name string, since time.Time) bool {
		return now.Sub(since) >= toolContextStrandedAfter && pick(name)
	}, give)
}

func returnToolContext(city, id string, pick func(name string, since time.Time) bool, give func(name string, msg ToolContextMessage) error) error {
	paths, err := waitingToolContext(city, id)
	if err != nil {
		return err
	}
	var errs error
	for _, path := range paths {
		info, err := os.Stat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return errors.Join(errs, err)
		}
		name := strings.TrimSuffix(filepath.Base(path), toolContextReady)
		if !pick(name, info.ModTime()) {
			continue
		}
		if ok, err := claimToolContext(path); err != nil {
			return errors.Join(errs, err)
		} else if !ok {
			continue
		}
		// The message waits on as long as it did, and does not count as a new one.
		waitOn := func() error {
			return errors.Join(os.Rename(path+toolContextClaimed, path), os.Chtimes(path, info.ModTime(), info.ModTime()))
		}
		msg, there, err := readToolContext(path + toolContextClaimed)
		if errors.Is(err, errNoToolContextMessage) {
			errs = errors.Join(errs, err, os.Rename(path+toolContextClaimed, path+toolContextUnreadable))
			continue
		}
		if err != nil {
			errs = errors.Join(errs, err, waitOn())
			continue
		}
		if !there {
			continue
		}
		if err := give(name, msg); err != nil {
			return errors.Join(errs, err, waitOn())
		}
		if err := os.Remove(path + toolContextClaimed); err != nil {
			return errors.Join(errs, err)
		}
	}
	return errs
}
