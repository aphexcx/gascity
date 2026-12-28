package tmux

import (
	"context"
	"encoding/base64"
	"fmt"
	"log"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gastownhall/gascity/internal/runtime"
	"github.com/gastownhall/gascity/internal/shellquote"
)

// The pane's marks name one paste of gc, the current one. A paste that the
// input line did not show in time makes way for the next (see
// holdForUnseenNudgePaste), and a client that shows them later shows both, side
// by side on one row. This file keeps the proof of the earlier ones, so that the
// row is known for gc's own and is submitted with one Enter.

// nudgeEarlierPastesOption lists the pastes gc made before the current one that
// the input line had not shown by then, oldest first: for each its shape and
// its retry owner, never its text. It is written before the next paste is
// staged and counts only beside the mark of that paste. Whatever voids the
// mark, an attachment, a discard or a withdrawal, voids the list with it.
const nudgeEarlierPastesOption = "@gc-nudge-draft-earlier"

// earlierPasteGrace is how long a line that shows the current paste without the
// earlier ones must stay as it is before those count as lost. A client draws
// what it reads piece by piece, and the piece it shows can be an earlier paste.
const earlierPasteGrace = 2 * time.Second

// shortPasteRows bounds the rows of a text that is told apart from another text
// right behind it: each more doubles the ways its rows can be read back. A line
// that shows a longer one with another text behind it is not known for gc's own.
const shortPasteRows = 6

// earlierPaste is one entry of nudgeEarlierPastesOption.
type earlierPaste struct{ shape, id string }

func (p earlierPaste) digest() string {
	digest, _, _ := strings.Cut(p.shape, ":")
	return digest
}

// earlierPasteOwners are the retry owners of pastes. A one-shot has none.
func earlierPasteOwners(pastes []earlierPaste) []string {
	var ids []string
	for _, p := range pastes {
		if p.id != "" {
			ids = append(ids, p.id)
		}
	}
	return ids
}

// formatEarlierPastes writes the list without a character that a tmux format, a
// tmux command or the list itself gives a meaning to: an owner's id is free text.
func formatEarlierPastes(pastes []earlierPaste) string {
	entries := make([]string, len(pastes))
	for i, p := range pastes {
		entries[i] = p.shape + ":" + base64.RawURLEncoding.EncodeToString([]byte(p.id))
	}
	return strings.Join(entries, ",")
}

// maxEarlierPastesBytes bounds the list as it is written: seven to nineteen
// pastes, by the length of their owners' ids. The input box of a window of 24
// rows shows about twenty at once. The commands that settle the list grow with
// it, and stay far below what one tmux command can carry.
const maxEarlierPastesBytes = 1024

// earlierPastesFull reports whether the list has no room for the current paste,
// of this digest and shape. Another paste over it would cost the proof of one.
func (t *Tmux) earlierPastesFull(target, digest, shape string) (bool, error) {
	if t.cfg.DisableOpaquePasteRecovery {
		return false, nil // no list is kept
	}
	earlier, err := t.earlierNudgePastes(context.Background(), target)
	if err != nil {
		return false, err
	}
	identity, err := t.run("show-options", "-p", "-qv", "-t", exactPaneTarget(target), nudgeDraftIdentityOption)
	if err != nil {
		return false, fmt.Errorf("reading the retry owner of an unshown paste: %w", err)
	}
	owner := strings.TrimPrefix(strings.TrimSpace(identity), digest+":")
	return len(formatEarlierPastes(append(earlier, earlierPaste{shape: shape, id: owner}))) > maxEarlierPastesBytes, nil
}

func parseEarlierPastes(value string) ([]earlierPaste, error) {
	if value == "" {
		return nil, nil
	}
	var pastes []earlierPaste
	for _, entry := range strings.Split(value, ",") {
		cut := strings.LastIndexByte(entry, ':')
		if cut < 0 || strings.Count(entry[:cut], ":") != 4 {
			return nil, fmt.Errorf("unreadable list of earlier pastes %q", value)
		}
		id, err := base64.RawURLEncoding.DecodeString(entry[cut+1:])
		if err != nil {
			return nil, fmt.Errorf("unreadable owner in the list of earlier pastes %q: %w", value, err)
		}
		pastes = append(pastes, earlierPaste{shape: entry[:cut], id: string(id)})
	}
	return pastes, nil
}

// earlierNudgePastes reads the list. It counts only beside the mark of the
// current paste, which the caller checks.
func (t *Tmux) earlierNudgePastes(ctx context.Context, target string) ([]earlierPaste, error) {
	value, err := t.runCtx(ctx, "show-options", "-p", "-qv", "-t", exactPaneTarget(target), nudgeEarlierPastesOption)
	if err != nil {
		return nil, fmt.Errorf("reading earlier pastes: %w", err)
	}
	return parseEarlierPastes(strings.TrimSpace(value))
}

// standsInOwnRow reports whether the line shows the current paste, whose
// rendering is on record, together with earlier pastes of gc: a line that shows
// it alone has emptied the list (saveNudgeDraftShape).
func (t *Tmux) standsInOwnRow(target string) bool {
	earlier, err := t.earlierNudgePastes(context.Background(), target)
	if err != nil {
		log.Printf("tmux nudge: target=%q: %v", target, err)
	}
	return len(earlier) > 0
}

// unshownPasteMarks are the marks of a paste that the next one is staged over.
type unshownPasteMarks struct{ payload, shape, identity, earlier, held string }

// keepUnshownPaste writes the list for the paste about to be staged under the
// retry identity id. It is empty unless the mark of a full paste still stands:
// one past its limit (holdForUnseenNudgePaste), or one of a gc process that does
// not share the nudge lock. That paste joins the list, but not when its mark
// changes meanwhile or a client is attached, who may have typed. It returns the
// marks it found, so that restoreUnshownPaste can bring them back.
//
// Older copies of the message that is pasted again under id leave the list. A
// row that shows one of them beside the new one is then not submitted: the
// message would run twice.
func (t *Tmux) keepUnshownPaste(pane, id string) (unshownPasteMarks, error) {
	var found unshownPasteMarks
	set := func(option, value string) string {
		return shellquote.Join([]string{"set-option", "-p", "-t", exactPaneTarget(pane), option, value})
	}
	for _, mark := range []struct {
		value  *string
		option string
	}{
		{&found.payload, nudgeDraftPayloadOption},
		{&found.shape, nudgeDraftShapeOption},
		{&found.identity, nudgeDraftIdentityOption},
		{&found.earlier, nudgeEarlierPastesOption},
		{&found.held, nudgeHeldOption},
	} {
		value, err := t.run("show-options", "-p", "-qv", "-t", exactPaneTarget(pane), mark.option)
		if err != nil {
			return unshownPasteMarks{}, fmt.Errorf("reading the marks of an unshown paste: %w", err)
		}
		*mark.value = strings.TrimSpace(value)
		if len(found.payload) != len(runtime.NudgePayloadDigest("")) {
			break // no full paste is outstanding
		}
	}
	owner, owned := strings.CutPrefix(found.identity, found.payload+":")
	if !owned || !strings.HasPrefix(found.shape, found.payload+":") || strings.Count(found.shape, ":") != 4 {
		if _, err := t.run("set-option", "-p", "-t", exactPaneTarget(pane), nudgeEarlierPastesOption, ""); err != nil {
			return unshownPasteMarks{}, fmt.Errorf("clearing the list of earlier pastes: %w", err)
		}
		return unshownPasteMarks{}, nil
	}
	pastes, err := parseEarlierPastes(found.earlier)
	if err != nil {
		return unshownPasteMarks{}, err
	}
	pastes = slices.DeleteFunc(append(pastes, earlierPaste{shape: found.shape, id: owner}), func(p earlierPaste) bool { return id != "" && p.id == id })
	// The hold's record is of the paste that makes way.
	keep := set(nudgeHeldOption, "") + " ; " + set(nudgeEarlierPastesOption, formatEarlierPastes(pastes))
	if _, err := t.run("if-shell", "-F", "-t", exactPaneTarget(pane),
		fmt.Sprintf("#{&&:#{==:#{%s},%s},#{==:#{session_attached},0}}", nudgeDraftPayloadOption, found.payload),
		keep, set(nudgeEarlierPastesOption, "")); err != nil {
		return unshownPasteMarks{}, fmt.Errorf("keeping the marks of an unshown paste: %w", err)
	}
	return found, nil
}

// restoreUnshownPaste brings back the marks that a staged paste replaced, when
// that paste was never sent. It reports false, with nothing written, when there
// were none, or when the staged mark changed or a client is attached.
func (t *Tmux) restoreUnshownPaste(pane, message string, marks unshownPasteMarks) (bool, error) {
	if marks.payload == "" {
		return false, nil
	}
	var restore []string
	for _, mark := range [][2]string{
		{nudgeDraftShapeOption, marks.shape},
		{nudgeDraftIdentityOption, marks.identity},
		{nudgeEarlierPastesOption, marks.earlier},
		{nudgeHeldOption, marks.held},
		{nudgeDraftPayloadOption, marks.payload},
	} {
		restore = append(restore, shellquote.Join([]string{"set-option", "-p", "-t", exactPaneTarget(pane), mark[0], mark[1]}))
	}
	out, err := t.run("if-shell", "-F", "-t", exactPaneTarget(pane), nudgeDraftDigestCondition(runtime.NudgePayloadDigest(message), true),
		strings.Join(restore, " ; "), "display-message -p draft-ownership-changed")
	if err != nil {
		return false, fmt.Errorf("restoring the marks of an unshown paste: %w", err)
	}
	return strings.TrimSpace(out) == "", nil
}

// claudePlaceholder finds a collapsed paste in an input line. The rows of a
// narrow line break inside one as well.
var claudePlaceholder = regexp.MustCompile(`\[Pasted[ \n]text[ \n]#([1-9][0-9]*)(?:[ \n]\+[1-9][0-9]*[ \n]lines)?\]`)

// showsCollapsedPaste reports whether an input line shows a placeholder, or
// text that looks like the start of one.
func showsCollapsedPaste(draft string) bool {
	return strings.Contains(draft, "[Pasted text #") || claudePlaceholder.MatchString(draft)
}

// showsOwnPastes reports whether draft is exactly the pastes gc has on record,
// each once and in the order they were made: every earlier one, then the
// current one with its payload mark and shape. A placeholder must have its
// paste's line count and follow the placeholder before it by number, which
// counts the pastes into the client. Text must read back as its paste's text. A
// row break between two pastes must be a newline that a text beside it has at
// that end: the renderer breaks a row at a space, and none stands between two
// pastes. It returns when the current paste was made.
//
// One byte more or a paste too few leaves the line somebody else's.
func showsOwnPastes(draft, payload, shape string, earlier []earlierPaste) (time.Time, bool) {
	if len(earlier) == 0 {
		return time.Time{}, false
	}
	var since time.Time
	// owned also returns how many newlines the paste has at the ends of its text.
	owned := func(i int, text string) (outer int, ok bool) {
		stored, recorded := payload, shape
		if i < len(earlier) {
			stored, recorded = earlier[i].digest(), earlier[i].shape
		}
		at, ok := ownedPasteShape(stored, recorded, text)
		since = at // the current paste is looked at last
		if parts := strings.Split(recorded, ":"); ok && !showsCollapsedPaste(text) {
			if lines, err := strconv.Atoi(parts[2]); err == nil {
				outer, _ = lateInlineRenderingIs(text, lines, parts[3])
			}
		}
		return outer, ok
	}
	// match reads rest as paste i and the ones after it. spare is how many
	// newlines the paste before it can still have at its end.
	var match func(rest string, i, number, spare int) bool
	match = func(rest string, i, number, spare int) bool {
		if i > len(earlier) {
			return rest == ""
		}
		broken := false
		if i > 0 {
			rest, broken = strings.CutPrefix(rest, "\n")
		}
		end := len(rest)
		if at := claudePlaceholder.FindStringSubmatchIndex(rest); at != nil && at[0] == 0 {
			next, err := strconv.Atoi(rest[at[2]:at[3]])
			if err != nil || (number != 0 && next != number+1) || (broken && spare == 0) {
				return false
			}
			_, ok := owned(i, strings.ReplaceAll(rest[:at[1]], "\n", " "))
			return ok && match(rest[at[1]:], i+1, next, 0)
		} else if at != nil {
			end = at[0]
		}
		// text reports whether rest[:cut] is paste i's text, with the ones after
		// it behind.
		text := func(cut int) bool {
			outer, ok := owned(i, rest[:cut])
			if broken && spare == 0 {
				outer-- // the break in front of it is its own
			}
			return ok && outer >= 0 && match(rest[cut:], i+1, number, outer)
		}
		if i == len(earlier) {
			return end == len(rest) && text(end)
		}
		for cut := end; cut > 0; cut-- {
			if cut < end && (!utf8.RuneStart(rest[cut]) || strings.Count(rest[:cut], "\n") >= shortPasteRows) {
				continue
			}
			if text(cut) {
				return true
			}
		}
		return false
	}
	ok := match(draft, 0, 0, 0)
	return since, ok
}

// settleEarlierPastes writes the completed receipts of the earlier pastes that
// were submitted together with the current one, before the mark of that paste is
// cleared: their owners' retries are then told that the messages arrived. The
// list holds them only while the recorded rendering shows them
// (saveNudgeDraftShape). The caller has established the submit, which a client
// that attaches afterwards does not revoke.
func (t *Tmux) settleEarlierPastes(target string) error {
	earlier, err := t.earlierNudgePastes(context.Background(), target)
	if err != nil || len(earlier) == 0 {
		return err
	}
	if _, err := t.run("if-shell", "-F", "-t", exactPaneTarget(target), "1", strings.Join(earlierPasteReceipts(target, earlier), " ; ")); err != nil {
		return fmt.Errorf("recording the submit of earlier pastes: %w", err)
	}
	return nil
}

// earlierPasteReceipts are the tmux commands that settle the listed pastes.
func earlierPasteReceipts(target string, earlier []earlierPaste) []string {
	var commands []string
	for _, p := range earlier {
		if p.id != "" {
			commands = append(commands, shellquote.Join([]string{"set-option", "-p", "-t", exactPaneTarget(target), recoveredNudgeOption(p.id), p.digest()}))
		}
	}
	return append(commands, shellquote.Join([]string{"set-option", "-p", "-t", exactPaneTarget(target), nudgeEarlierPastesOption, ""}))
}

const (
	// clientDrawWait is how long a client gets to draw after its window changed
	// size.
	clientDrawWait = 3 * time.Second
	// clientLookPause is how long the window stays one row lower. A program that
	// finds its old height when it comes to look draws nothing: Node, for one,
	// passes no change on then.
	clientLookPause = 500 * time.Millisecond
	// clientLookBackstop is when tmux raises the window again if gc has not, in
	// seconds as tmux reads them.
	clientLookBackstop = "2"
)

// clientLook is what lookAtClient learned about the program in a pane.
type clientLook int

const (
	// clientUnclear says that tmux could not tell.
	clientUnclear clientLook = iota
	// clientDrew says that the program drew when its window changed size.
	clientDrew
	// clientStill says that it drew nothing then. A paste it has not shown can
	// still wait unread in the terminal, where another one would only join it.
	clientStill
)

// lookAtClient makes target's window one row lower for a moment and looks whether
// the program in the pane draws. With each change of the height goes the setting
// that sizes the window, which tmux turns to manual: back to the window's own
// value, or to none where that was inherited. Neither change is made to a window
// that a client is attached to by then, or that has another height than this look
// has read or given it.
//
// tmux gets the change back together with the first one, for a gc that dies in
// between. gc makes it itself all the same: tmux runs a delayed command in some
// client of the server, where an open prompt holds it up. The one that comes
// second finds the height restored and does nothing.
//
// tmux tells the time of the last output to the second. With proof, clientDrew
// means output from after the change alone, for up to a second more of waiting;
// without it, output from the same second counts too. In a window of several panes
// nothing is clear: tmux counts the output of them all.
func (t *Tmux) lookAtClient(target string, proof bool) clientLook {
	pane := exactPaneTarget(target)
	window := func() (height, drew int64, ok bool) {
		out, err := t.run("display-message", "-p", "-t", pane, "#{window_height} #{window_activity} #{window_panes}")
		fields := strings.Fields(out)
		if err != nil || len(fields) != 3 || fields[2] != "1" {
			return 0, 0, false
		}
		height, heightErr := strconv.ParseInt(fields[0], 10, 64)
		drew, drewErr := strconv.ParseInt(fields[1], 10, 64)
		return height, drew, heightErr == nil && drewErr == nil
	}
	height, drew, ok := window()
	if !ok || height < 2 {
		return clientUnclear
	}
	sizing, err := t.run("show-options", "-w", "-qv", "-t", pane, "window-size")
	if err != nil {
		log.Printf("tmux nudge: target=%q: reading how the window is sized: %v", target, err)
		return clientUnclear
	}
	restore := []string{"set-option", "-w", "-u", "-t", pane, "window-size"}
	if sizing = strings.TrimSpace(sizing); sizing != "" {
		restore = []string{"set-option", "-w", "-t", pane, "window-size", sizing}
	}
	unwatched := func(rows int64) string {
		return fmt.Sprintf("#{&&:#{==:#{window_height},%d},#{==:#{session_attached},0}}", rows)
	}
	resize := func(rows int64) string {
		return shellquote.Join([]string{"resize-window", "-t", pane, "-y", strconv.FormatInt(rows, 10)}) + " ; " + shellquote.Join(restore)
	}
	back := []string{"if-shell", "-F", "-t", pane, unwatched(height - 1), resize(height)}
	// tmux expands the formats of a delayed command when it takes it, before the
	// delay. Doubled, they are read when it runs.
	lower := resize(height-1) + " ; " + shellquote.Join([]string{"run-shell", "-b", "-d", clientLookBackstop, "-t", pane, "-C", strings.ReplaceAll(shellquote.Join(back), "#", "##")})
	if now := time.Now(); proof && drew >= now.Unix() {
		time.Sleep(time.Unix(now.Unix()+1, 0).Sub(now))
	}
	asked := time.Now()
	out, err := t.run("if-shell", "-F", "-t", pane, unwatched(height), lower, "display-message -p window-changed")
	if err != nil {
		log.Printf("tmux nudge: target=%q: looking whether the client draws: %v", target, err)
	}
	if err != nil || strings.TrimSpace(out) != "" {
		return clientUnclear
	}
	time.Sleep(clientLookPause)
	if _, err := t.run(back...); err != nil {
		log.Printf("tmux nudge: target=%q: raising the window again after a look: %v", target, err)
	}
	for end := time.Now().Add(clientDrawWait); time.Now().Before(end); {
		time.Sleep(submitProofPollInterval)
		now, drew, ok := window()
		if !ok {
			return clientUnclear
		}
		if now != height-1 && drew >= asked.Unix() {
			return clientDrew // with the change back behind it
		}
	}
	return clientStill
}
