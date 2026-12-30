package tmux

import (
	"context"
	"crypto/rand"
	"errors"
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
	"github.com/mattn/go-runewidth"
	"golang.org/x/text/unicode/norm"
)

// nudgeDraftPayloadOption belongs to the pane, so paste provenance survives a
// transport restart but does not follow a replacement pane. It contains only
// a payload digest, never the message text.
const nudgeDraftPayloadOption = "@gc-nudge-draft-payload"

// nudgeDraftGenerationOption distinguishes renewed pastes even when both their
// payload and retry owner are unchanged. Cleanup compares it atomically.
const nudgeDraftGenerationOption = "@gc-nudge-draft-generation"

// nudgeDraftSubmitOption marks a paste whose submit key went out: it holds the
// paste's digest. The tmux command that sends the key writes it after the key,
// and staging a fresh paste removes it. Without a retry receipt, an emptied
// input line is read as a paste's submit only beside this mark
// (recordLateNudgeSubmit): a paste that never got its Enter left the line some
// other way. It is taken back when gc may have emptied a line it could not
// read (forgetNudgeSubmit).
const nudgeDraftSubmitOption = "@gc-nudge-draft-submit"

// errNudgeDraftHookNotFirst reports an attachment hook that can no longer
// invalidate provenance before a client's first key.
var errNudgeDraftHookNotFirst = errors.New("draft ownership hook is not first")

// nudgeDraftOwnershipHook invalidates provenance when a client attaches or switches sessions.
// Invalidation runs before user hooks, which may block. Checking that ordering
// on retry also detects another caller replacing or moving the clear.
func (t *Tmux) nudgeDraftOwnershipHook(session, target string, install bool) (string, error) {
	pane, err := t.run("display-message", "-p", "-t", exactPaneTarget(target), "#{pane_id}")
	if err != nil {
		return "", err
	}
	pane = strings.TrimSpace(pane)
	if _, err := strconv.ParseUint(strings.TrimPrefix(pane, "%"), 10, 64); err != nil || !strings.HasPrefix(pane, "%") {
		return "", fmt.Errorf("invalid pane identity %q", pane)
	}
	hook := fmt.Sprintf("set-option -p -t %q %s ''", pane, nudgeDraftPayloadOption)
	for _, event := range []string{"client-attached", "client-session-changed"} {
		hooks, err := t.run("show-hooks", "-t", exactPaneTarget(session), event)
		if err != nil {
			return "", err
		}
		firstLine, _, _ := strings.Cut(strings.TrimSpace(hooks), "\n")
		_, firstCommand, _ := strings.Cut(firstLine, " ")
		if firstCommand == hook || strings.HasPrefix(firstCommand, hook+" ; ") {
			continue
		}
		if !install {
			return "", fmt.Errorf("%w: %q", errNudgeDraftHookNotFirst, event)
		}
		if strings.TrimSpace(hooks) == "" {
			// A local array masks the inherited global array. Preserve its
			// current commands after our non-blocking invalidation command.
			hooks, err = t.run("show-hooks", "-g", event)
			if err != nil {
				return "", err
			}
		}
		commands := []string{hook}
		for _, line := range strings.Split(strings.TrimSpace(hooks), "\n") {
			if line == "" || line == event {
				continue
			}
			_, command, ok := strings.Cut(line, " ")
			if !ok {
				return "", fmt.Errorf("cannot read attachment hook %q", event)
			}
			if command != hook {
				commands = append(commands, command)
			}
		}
		if _, err := t.run("set-hook", "-t", exactPaneTarget(session), event, strings.Join(commands, " ; ")); err != nil {
			return "", err
		}
	}
	return pane, nil
}

// stageNudgeDraftProvenance marks a detached fresh paste as pending. An attached
// stage gets a marker usable only by this call, never by resume or recovery.
// A later attachment clears the marker even if it occurs during the paste.
func (t *Tmux) stageNudgeDraftProvenance(pane, message string, deliveryID ...string) error {
	id := ""
	if len(deliveryID) > 0 {
		id = deliveryID[0]
	}
	if _, err := t.run("set-option", "-p", "-u", "-t", exactPaneTarget(pane), nudgeDraftSubmitOption, ";",
		"set-option", "-p", "-t", exactPaneTarget(pane), nudgeDraftGenerationOption, rand.Text()); err != nil {
		return err
	}
	if _, err := t.run("set-option", "-p", "-t", exactPaneTarget(pane), nudgeDraftIdentityOption,
		runtime.NudgePayloadDigest(message)+":"+id); err != nil {
		return err
	}
	// Shape contains no payload text. It is useful only beside the matching,
	// confirmed digest, which the attachment hooks invalidate atomically. Its
	// count is the one a late collapsed placeholder shows (claudePastedLineCount).
	if _, err := t.run("set-option", "-p", "-t", exactPaneTarget(pane), nudgeDraftShapeOption,
		fmt.Sprintf("%s:%d:%d:%s:", runtime.NudgePayloadDigest(message), time.Now().UnixMilli(), claudePastedLineCount(message), normalizedNudgeDigest(message))); err != nil {
		return err
	}
	digest := runtime.NudgePayloadDigest(message)
	_, err := t.run("if-shell", "-F", "-t", exactPaneTarget(pane), "#{==:#{session_attached},0}",
		shellquote.Join([]string{"set-option", "-p", "-t", exactPaneTarget(pane), nudgeDraftPayloadOption, "pending:" + digest}),
		shellquote.Join([]string{"set-option", "-p", "-t", exactPaneTarget(pane), nudgeDraftPayloadOption, "attached:" + digest}))
	return err
}

// confirmNudgeDraftProvenance promotes a full paste only if no attachment
// invalidated its pending marker. Attached-stage markers are never promoted to
// retry provenance. The comparison and update run in tmux.
func (t *Tmux) confirmNudgeDraftProvenance(pane, message string) error {
	return t.confirmNudgeDraftDigest(pane, runtime.NudgePayloadDigest(message))
}

func (t *Tmux) confirmNudgeDraftDigest(pane, digest string) error {
	_, err := t.run("if-shell", "-F", "-t", exactPaneTarget(pane),
		fmt.Sprintf("#{==:#{%s},pending:%s}", nudgeDraftPayloadOption, digest),
		fmt.Sprintf("set-option -p -t %q %s %s", pane, nudgeDraftPayloadOption, digest))
	return err
}

func normalizedNudgeDigest(message string) string {
	// The composer trims outer padding. Interior spaces, tabs and explicit
	// newlines can change a command's meaning and remain part of its identity.
	return runtime.NudgePayloadDigest(strings.TrimSpace(message))
}

type nudgeRendering struct {
	draft   string
	clipped bool
	// hookPhase says the capture that saw this rendering also showed a
	// prompt's UserPromptSubmit hooks running (Claude Code only).
	hookPhase bool
}

// waitForNudgeDraftRendering leaves a third of the remaining lock budget for
// confirmation and I/O after observing a Claude paste. lineReadEmpty says the
// input line was read as empty just before this paste.
//
// A turn can end and the next one open between the paste and the Enter, so a
// rendering seen while the pane shows a prompt's hook phase is held until the
// phase ends. When the budget runs out first, the seen rendering comes back
// with ErrNudgePromptHookPhase and no submit is sent.
func (t *Tmux) waitForNudgeDraftRendering(target, message, prefix string, lineReadEmpty bool, lockDeadline time.Time) (nudgeRendering, error) {
	ctx, cancel := context.WithDeadline(context.Background(), lockDeadline)
	defer cancel()
	remaining := time.Until(lockDeadline)
	budget := min(20*time.Second, remaining/3*2)
	if budget <= 0 {
		recorded, err := t.observeNudgeDraftRendering(ctx, target, message, prefix, true, lineReadEmpty)
		if err == nil && recorded.draft != "" && recorded.hookPhase {
			return recorded, errNudgeSubmitHeldForHookPhase
		}
		return recorded, err
	}
	ctx, stop := context.WithTimeout(ctx, budget)
	defer stop()
	var unrecognizedSince time.Time
	var held nudgeRendering
	for {
		recorded, err := t.observeNudgeDraftRendering(ctx, target, message, prefix, true, lineReadEmpty)
		if (recorded.draft != "" && !recorded.hookPhase) || errors.Is(err, ErrNudgeDraftDeferred) {
			return recorded, err
		}
		if recorded.draft != "" {
			held = recorded
		}
		switch {
		case !errors.Is(err, errNudgeRenderingUnrecognized):
			unrecognizedSince = time.Time{}
		case unrecognizedSince.IsZero():
			unrecognizedSince = time.Now()
		case time.Since(unrecognizedSince) >= nudgeUnrecognizedRenderingGrace:
			return nudgeRendering{}, err
		}
		select {
		case <-ctx.Done():
			if held.draft != "" {
				return held, errNudgeSubmitHeldForHookPhase
			}
			return nudgeRendering{}, err
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// errNudgeSubmitHeldForHookPhase is the render wait's report that it saw the
// paste but held its submit, the hook phase outlasting the wait's budget.
var errNudgeSubmitHeldForHookPhase = fmt.Errorf("%w: the paste is in the input line and its submit is held", ErrNudgePromptHookPhase)

// observeNudgeDraftRendering binds recovery to what the completed paste actually
// displayed. An opaque placeholder needs its counter as well as its line count.
//
// The line count is Claude Code's own, and the nudge's model of it can be
// wrong (it was for carriage returns). So a lone placeholder is taken as this
// nudge's paste whatever its count when nothing else can have put it there:
// the line was read as empty before the paste (lineReadEmpty), the paste's
// ownership mark is intact, and no client is attached. The last two are
// checked again, with the recording, in one tmux command below. Where any of
// the three does not hold, the count must match as before.
func (t *Tmux) observeNudgeDraftRendering(ctx context.Context, target, message, prefix string, claude, lineReadEmpty bool) (nudgeRendering, error) {
	shape, err := t.runCtx(ctx, "show-options", "-p", "-qv", "-t", exactPaneTarget(target), nudgeDraftShapeOption)
	if err != nil {
		return nudgeRendering{}, err
	}
	parts := strings.Split(strings.TrimSpace(shape), ":")
	digest := runtime.NudgePayloadDigest(message)
	if len(parts) != 5 || parts[0] != digest {
		return nudgeRendering{}, fmt.Errorf("%w: paste shape changed before rendering observation", ErrNudgeDraftDeferred)
	}
	if !claude && parts[4] != "" {
		return nudgeRendering{draft: parts[4]}, nil
	}
	payload, err := t.runCtx(ctx, "show-options", "-p", "-qv", "-t", exactPaneTarget(target), nudgeDraftPayloadOption)
	if err != nil {
		return nudgeRendering{}, err
	}
	payload = strings.TrimSpace(payload)
	attachedStage := claude && payload == "attached:"+digest
	if !attachedStage && payload != digest && payload != "pending:"+digest {
		return nudgeRendering{}, fmt.Errorf("%w: paste ownership changed before rendering observation", ErrNudgeDraftDeferred)
	}
	content, err := t.runCtx(ctx, "capture-pane", "-p", "-e", "-J", "-t", exactPaneTarget(target), "-S", fmt.Sprintf("-%d", promptObservationLines))
	if err != nil {
		return nudgeRendering{}, err
	}
	// With the cursor, as the look before the paste: a hint the TUI has not
	// replaced yet is an empty line, not a rendering that does not match.
	reading := t.readPaneComposer(target, content, prefix, claude)
	draft, observed := reading.draft, reading.observed
	if !observed || draft == "" {
		return nudgeRendering{}, nil
	}
	var earlier []earlierPaste
	if claude && !attachedStage {
		if earlier, err = t.earlierNudgePastes(ctx, target); err != nil {
			return nudgeRendering{}, err
		}
	}
	_, together := showsOwnPastes(draft, payload, strings.TrimSpace(shape), earlier)
	// A row that an earlier look of this wait has recorded.
	together = together || (len(earlier) > 0 && parts[4] == runtime.NudgePayloadDigest(draft))
	alone := len(earlier) > 0 && !together
	if alone {
		// An earlier paste shows before this one. Only a line that stays as it
		// is can show this paste, and says then that the earlier ones are lost.
		time.Sleep(earlierPasteGrace)
		if content, err = t.runCtx(ctx, "capture-pane", "-p", "-e", "-J", "-t", exactPaneTarget(target), "-S", fmt.Sprintf("-%d", promptObservationLines)); err != nil {
			return nudgeRendering{}, err
		}
		if reading = readNudgeComposer(content, prefix, claude); !reading.observed || reading.draft != draft {
			return nudgeRendering{}, nil
		}
		lineReadEmpty = false // an earlier paste of gc can have put it there
	}
	collapsed := together || collapsedNudgeDraftMatches(draft, message) ||
		(claude && lineReadEmpty && !attachedStage && claudeCollapsedPaste.MatchString(draft))
	var clipped bool
	if !collapsed {
		clipped, err = t.matchPastedComposer(ctx, target, reading, message, prefix, claude && lineReadEmpty && payload == digest)
		if err != nil {
			return nudgeRendering{}, err
		}
	}
	hookPhase := claude && paneShowsPromptHookPhase(strings.Split(runtime.RenderPeek(content).Output, "\n"))
	if attachedStage {
		// Only this fresh call may use this observation. An attached pane
		// must never acquire a reusable rendering mark.
		return nudgeRendering{draft: draft, clipped: clipped, hookPhase: hookPhase}, nil
	}
	if err := t.saveNudgeDraftShape(ctx, target, strings.TrimSpace(shape), payload, observedNudgeShape(parts, draft, !together && collapsed && showsCollapsedPaste(draft)), alone); err != nil {
		return nudgeRendering{}, err
	}
	return nudgeRendering{draft: draft, clipped: clipped, hookPhase: hookPhase}, nil
}

// observedNudgeShape fills a staged shape's rendering slots from the draft the
// composer showed. Inline recovery compares the normalized slot to the
// rendering, including its observed row breaks, rather than to the payload.
//
// collapsed says that the draft is the placeholder of this paste alone, whose
// text can still come to show in its place. A row of several pastes is not: both
// slots hold the whole row then, and no part of it matches them.
func observedNudgeShape(staged []string, draft string, collapsed bool) string {
	parts := slices.Clone(staged)
	if !collapsed {
		parts[3] = normalizedNudgeDigest(draft)
	}
	parts[4] = runtime.NudgePayloadDigest(draft)
	return strings.Join(parts, ":")
}

// maxLateInlineReadings bounds the texts tried for one unrecorded inline
// rendering. A rendering with more row breaks than the bound admits is not
// bound to the paste; its delivery is held as a draft.
const maxLateInlineReadings = 1 << 12

// lateInlineRenderingIs reports whether an inline draft shows the paste whose
// trimmed text digests to want, before any rendering of that paste was
// recorded. Only the digest is on record, so the rows are read back each way
// their breaks allow: a break is one of the paste's own newlines, at most
// newlines of them, or one the renderer made inside a line, which stands for
// a space or for nothing and falls only between two nonempty rows.
//
// outer is how many of the paste's newlines the draft leaves out: those stand at
// the ends of its text.
func lateInlineRenderingIs(draft string, newlines int, want string) (outer int, ok bool) {
	rows := strings.Split(draft, "\n")
	readings := 0
	var reads func(row, left int, text string) bool
	reads = func(row, left int, text string) bool {
		if row == len(rows) {
			readings++
			outer = left
			return runtime.NudgePayloadDigest(text) == want
		}
		for _, joint := range [...]string{"\n", " ", ""} {
			if readings >= maxLateInlineReadings {
				return false
			}
			next := left
			switch {
			case joint == "\n" && left == 0:
				continue
			case joint == "\n":
				next--
			case rows[row-1] == "" || rows[row] == "":
				continue
			}
			if reads(row+1, next, text+joint+rows[row]) {
				return true
			}
		}
		return false
	}
	if !reads(1, newlines, rows[0]) {
		return 0, false
	}
	return outer, true
}

// saveNudgeDraftShape records the observed rendering of the current paste. alone
// says that the line showed this paste and none of the earlier ones on record:
// those are lost, and their list goes in the same command, so that no submit of
// this rendering counts for them.
func (t *Tmux) saveNudgeDraftShape(ctx context.Context, target, shape, payload, updated string, alone bool) error {
	save := shellquote.Join([]string{"set-option", "-p", "-t", exactPaneTarget(target), nudgeDraftShapeOption, updated})
	if alone {
		save = shellquote.Join([]string{"set-option", "-p", "-t", exactPaneTarget(target), nudgeEarlierPastesOption, ""}) + " ; " + save
	}
	out, err := t.runCtx(ctx, "if-shell", "-F", "-t", exactPaneTarget(target),
		fmt.Sprintf("#{&&:#{==:#{%s},%s},#{&&:#{==:#{%s},%s},#{==:#{session_attached},0}}}", nudgeDraftShapeOption, shape, nudgeDraftPayloadOption, payload),
		save, "display-message -p draft-ownership-changed")
	if err != nil {
		return err
	}
	if strings.TrimSpace(out) != "" {
		return fmt.Errorf("%w: paste ownership changed during rendering observation", ErrNudgeDraftDeferred)
	}
	return nil
}

// A retry can be the first caller to see the paste render. Bind that proof to
// its original shape so another delivery can recover it if this Enter is lost.
func (t *Tmux) recordResumedNudgeRendering(target, digest, draft string, clipped bool) error {
	shape, err := t.run("show-options", "-p", "-qv", "-t", exactPaneTarget(target), nudgeDraftShapeOption)
	if err != nil {
		return fmt.Errorf("%w: reading retry paste shape: %w", ErrNudgeDraftDeferred, err)
	}
	parts := strings.Split(strings.TrimSpace(shape), ":")
	if len(parts) != 5 || parts[0] != digest {
		// A legacy mark can resume a fully visible paste without a shape.
		if clipped {
			return fmt.Errorf("%w: clipped retry has no matching paste shape", ErrNudgeDraftDeferred)
		}
		return nil
	}
	if parts[4] == runtime.NudgePayloadDigest(draft) {
		return nil
	}
	if err := t.saveNudgeDraftShape(context.Background(), target, strings.TrimSpace(shape), digest, observedNudgeShape(parts, draft, false), false); err != nil {
		return fmt.Errorf("%w: recording retry rendering: %w", ErrNudgeDraftDeferred, err)
	}
	return nil
}

func (t *Tmux) clearNudgeDraftProvenance(target, digest string) error {
	_, err := t.run("if-shell", "-F", "-t", exactPaneTarget(target),
		nudgeDraftDigestCondition(digest, false),
		shellquote.Join([]string{"set-option", "-p", "-t", exactPaneTarget(target), nudgeDraftPayloadOption, ""}))
	return err
}

// sendNudgeDraftSubmitSequence checks ownership in the same tmux command that
// sends each key, so an attachment during the debounce cannot reuse an old read.
//
// look, when set, is the delivery's look for a pending permission prompt
// (#2892), taken immediately before each key (see
// sendOwnedNudgeDraftSubmitSequence).
func (t *Tmux) sendNudgeDraftSubmitSequence(target, message string, keys []string, requireDetached bool, look func() error) (bool, error) {
	return t.sendOwnedNudgeDraftSubmitSequence(target, runtime.NudgePayloadDigest(message), keys, requireDetached, look)
}

// sendOwnedNudgeDraftSubmitSequence sends the submit keys for the paste of
// digest, each in one tmux command with its ownership check. It reports
// whether any key went out.
//
// look, when set, is taken immediately before each of those commands, the
// later keys of a multi-key sequence included: a permission prompt can come up
// during the settle pause between two keys, and Enter on one picks its
// highlighted option. A refused look is returned as it is, with no further key
// sent.
//
// A leading Escape is left out while a turn runs (see submitKeysNow).
func (t *Tmux) sendOwnedNudgeDraftSubmitSequence(target, digest string, keys []string, requireDetached bool, look func() error) (bool, error) {
	condition := nudgeDraftDigestCondition(digest, requireDetached)
	sent := false
	keys = t.submitKeysNow(target, keys)
	for i, key := range keys {
		if i > 0 {
			time.Sleep(nudgeSubmitKeySettle)
		}
		if look != nil {
			if err := look(); err != nil {
				return sent, err
			}
		}
		send := shellquote.Join([]string{"send-keys", "-t", exactPaneTarget(target), key})
		if i == len(keys)-1 {
			// The last key submits. Its mark follows it in the same tmux
			// command, so gc cannot die between the two, and a key that the
			// check or tmux refuses leaves no mark.
			send += " ; " + shellquote.Join([]string{"set-option", "-p", "-t", exactPaneTarget(target), nudgeDraftSubmitOption, digest})
		}
		out, err := t.run("if-shell", "-F", "-t", exactPaneTarget(target), condition, send, "display-message -p draft-ownership-changed")
		if err != nil {
			return sent, err
		}
		if strings.TrimSpace(out) != "" {
			return sent, fmt.Errorf("%w: draft ownership changed before submit to %q", ErrNudgeDraftDeferred, target)
		}
		sent = true
	}
	return sent, nil
}

func nudgeDraftDigestCondition(digest string, requireDetached bool) string {
	condition := fmt.Sprintf("#{||:#{==:#{%s},%s},#{==:#{%s},pending:%s}}", nudgeDraftPayloadOption, digest, nudgeDraftPayloadOption, digest)
	// A fresh paste can be delivered while a client is already attached.
	// Resuming or recovering an earlier paste still requires a detached pane.
	if requireDetached {
		condition = fmt.Sprintf("#{&&:%s,#{==:#{session_attached},0}}", condition)
	} else {
		condition = fmt.Sprintf("#{||:%s,#{==:#{%s},attached:%s}}", condition, nudgeDraftPayloadOption, digest)
	}
	return condition
}

// captureNudgeDraftSubmit observes acceptance only while the draft still belongs
// to this payload. Ownership and capture share a tmux command so a later attach
// cannot invalidate the snapshot that already established confirmation.
func (t *Tmux) captureNudgeDraftSubmit(target, message string, requireDetached bool) ([]string, error) {
	lines, err := t.captureOwnedNudgeDraftInput(target, runtime.NudgePayloadDigest(message), requireDetached)
	if err != nil {
		return nil, err
	}
	input, _, err := t.composerInput(target, strings.Join(lines, "\n"))
	return input, err
}

func (t *Tmux) captureOwnedNudgeDraftInput(target, digest string, requireDetached bool) ([]string, error) {
	out, err := t.run("if-shell", "-F", "-t", exactPaneTarget(target), nudgeDraftDigestCondition(digest, requireDetached),
		shellquote.Join([]string{"capture-pane", "-p", "-e", "-t", exactPaneTarget(target), "-S", fmt.Sprintf("-%d", promptObservationLines)}),
		"display-message -p draft-ownership-changed")
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(out) == "draft-ownership-changed" {
		return nil, fmt.Errorf("%w: draft ownership changed before observation of %q", ErrNudgeDraftDeferred, target)
	}
	return strings.Split(out, "\n"), nil
}

// capturedPromptRemainder preserves Claude's literal input and its screen
// column, including the space or nonbreaking space after the prompt glyph.
func capturedPromptRemainder(line, prefix string, claude bool) (string, int, bool) {
	if !claude {
		remainder, ok := lastComposerRemainder([]string{line}, prefix)
		return remainder, -1, ok
	}
	fullWidth := runewidth.StringWidth(line)
	line = stripLeadingBoxBorder(strings.TrimLeft(line, " \t\u00a0"))
	prefix = strings.ReplaceAll(prefix, "\u00a0", " ")
	if strings.TrimSpace(line) == strings.TrimSpace(prefix) {
		return "", fullWidth, true
	}
	for _, want := range prefix {
		got, size := utf8.DecodeRuneInString(line)
		if got == '\u00a0' {
			got = ' '
		}
		if size == 0 || got != want {
			return "", 0, false
		}
		line = line[size:]
	}
	// show-environment trims the configured prefix. Account for the
	// separator that the terminal still paints after the prompt glyph.
	if strings.TrimRight(prefix, " \u00a0") == prefix {
		if rest, found := strings.CutPrefix(line, " "); found {
			line = rest
		} else {
			line = strings.TrimPrefix(line, "\u00a0")
		}
	}
	return line, fullWidth - runewidth.StringWidth(line), true
}

func nudgeComposer(content, prefix string) (string, bool) {
	reading := readNudgeComposer(content, prefix, false)
	return reading.draft, reading.observed
}

type composerReading struct {
	draft, literal string
	// Physical rows of the framed Claude input, including empty rows.
	// draft and literal trim the outside whitespace for whole-paste matching.
	rows        []string
	inputColumn int
	observed    bool
}

// claudePastedTab is how Claude Code shows each pasted tab: its prompt input
// replaces every tab with four spaces, whatever the column.
const claudePastedTab = "    "

// claudePastedLineBreaks rewrites message the way it reaches Claude Code's
// input: tmux turns every line feed of a paste into a carriage return, and
// Claude Code breaks the line at each carriage return it reads. A carriage
// return of the payload's own is therefore one more line, and CRLF is two.
var claudePastedLineBreaks = strings.NewReplacer("\r\n", "\n\n", "\r", "\n")

// claudePastedLineCount is the number of line breaks Claude Code reads in a
// paste of message, the count its collapsed placeholder shows. Every count
// compared with a collapsed placeholder is this one, on the direct path and as
// staged for the held path.
func claudePastedLineCount(message string) int {
	return strings.Count(claudePastedLineBreaks.Replace(message), "\n")
}

// matches reports whether the composer shows message. A Claude reading also
// accepts each carriage return shown as a line break and each tab shown as
// Claude Code's four spaces, wherever those spaces typed would match.
func (r composerReading) matches(message string, width int) bool {
	if r.shows(message, width) {
		return true
	}
	if r.inputColumn < 0 {
		return false
	}
	shown := claudePastedLineBreaks.Replace(message)
	if shown != message && r.shows(shown, width) {
		return true
	}
	if strings.Contains(shown, "\t") {
		shown = strings.ReplaceAll(shown, "\t", claudePastedTab)
		if r.shows(shown, width) {
			return true
		}
	}
	// Claude's renderer normalizes the text before wrapping it, including
	// when a resize makes a previously clipped paste fully visible.
	normalized := norm.NFC.String(shown)
	return normalized != shown && r.shows(normalized, width)
}

// shows compares the trimmed rows and, for a Claude reading, the literal rows
// with their terminal tab stops and end-of-row padding.
func (r composerReading) shows(message string, width int) bool {
	if r.inputColumn < 0 {
		return nudgeDraftMatches(r.draft, message, width)
	}
	return matchNudgeRows(r.draft, message, width, r.inputColumn) ||
		(r.literal != r.draft && matchNudgeRows(r.literal, message, width, r.inputColumn))
}

// composerInput checks a possible hint against the physical screen. -J can
// hide a wrapped row and -S includes history, so neither the line number nor
// the shape of the joined capture alone establishes the cursor position.
func (t *Tmux) composerInput(target, content string) ([]string, int, error) {
	text, row := runtime.ComposerHintCandidate(content)
	if text == "" && content != "" {
		return nil, -1, fmt.Errorf("unreadable composer capture for %q", target)
	}
	lines := strings.Split(text, "\n")
	if row < 0 {
		return lines, -1, nil
	}
	// Keep the cursor and screen in one tmux command queue. The header
	// preserves leading blank rows when the executor trims its output.
	pane := exactPaneTarget(target)
	out, err := t.run("display-message", "-p", "-t", pane, "#{cursor_x} #{cursor_y}", ";",
		"capture-pane", "-p", "-e", "-t", pane)
	if err != nil {
		return nil, -1, fmt.Errorf("checking composer cursor for %q: %w", target, err)
	}
	cursor, screen, ok := strings.Cut(out, "\n")
	physical, y := runtime.ComposerHintCandidate(screen)
	rows := strings.Split(physical, "\n")
	if !ok || cursor == "" || y < 0 ||
		strings.TrimRight(lines[row], " ") != strings.TrimRight(rows[y], " ") {
		return nil, -1, fmt.Errorf("composer changed or unreadable during cursor check for %q", target)
	}
	// Codex can park the terminal cursor below its footer. Accept that
	// position only for the known faint label and matching footer layout
	// in both captures. Other hints need the caret on the first input cell.
	parked := cursor == "0 "+strconv.Itoa(y+3) && codexPlaceholderFooter(rows, y) &&
		codexPlaceholderFooter(lines, row) && strings.TrimRight(rows[y+2], " ") == strings.TrimRight(lines[row+2], " ")
	if !parked && cursor != "2 "+strconv.Itoa(y) {
		return lines, -1, nil
	}
	// A draft drawn exactly like a hint with the caret back at the first
	// input cell is indistinguishable from that hint in both captures.
	lines[row] = string([]rune(lines[row])[:2])
	return lines, row, nil
}

func codexPlaceholderFooter(lines []string, row int) bool {
	return row+2 < len(lines) && strings.TrimRight(lines[row], " ") == "› Explain this codebase" &&
		strings.TrimSpace(lines[row+1]) == "" && codexComposerFooter(lines[row+2]) &&
		strings.TrimSpace(strings.Join(lines[row+3:], "\n")) == ""
}

func (t *Tmux) readPaneComposer(target, content, prefix string, claude bool) composerReading {
	lines, hint, err := t.composerInput(target, content)
	if err != nil {
		log.Printf("tmux nudge: %v", err)
		return composerReading{}
	}
	return readComposerLines(lines, prefix, claude, hint)
}

// A capture without cursor evidence must retain even faint or grey drafts.
func readNudgeComposer(content, prefix string, claude bool) composerReading {
	lines := strings.Split(runtime.ComposerInputText(content), "\n")
	return readComposerLines(lines, prefix, claude, -1)
}

// readComposerLines keeps the observed input column and literal row padding
// when matching Claude pastes. Other providers retain their existing reader.
func readComposerLines(lines []string, prefix string, claude bool, hint int) composerReading {
	start := -1
	frame, promptIndent := -1, 0
	inputColumn := -1
	var draft string
	for i, line := range lines {
		if composerFrameBoundary(line) {
			frame = i
			continue
		}
		remainder, column, ok := capturedPromptRemainder(line, prefix, claude)
		if ok {
			candidate := line
			if trimmed := strings.TrimLeft(line, " \t"); strings.HasPrefix(trimmed, "│") || strings.HasPrefix(trimmed, "┃") {
				// Only a vertical border in the frame column is structural.
				// An indented box is continuation text, even if it contains ❯.
				if trimmed != line {
					continue
				}
				candidate = strings.TrimPrefix(strings.TrimPrefix(line, "│"), "┃")
			}
			indent := len(candidate) - len(strings.TrimLeft(candidate, " \t"))
			if start < 0 || start < frame || indent <= promptIndent {
				inputColumn = column
				start, draft, promptIndent = i, remainder, indent
			}
		}
	}
	if start < 0 {
		return composerReading{}
	}
	border := "│"
	if strings.HasPrefix(lines[start], "┃") {
		border = "┃"
	}
	boxed := strings.HasPrefix(lines[start], border)
	if boxed && !claude {
		draft = strings.TrimSuffix(strings.TrimSpace(draft), border)
	} else if boxed {
		draft = strings.TrimSuffix(strings.TrimSuffix(strings.TrimRight(draft, " "), border), " ")
	}
	if !claude {
		draft = strings.TrimSpace(draft)
	}
	parts := []string{draft}
	framed := false
	for _, line := range lines[start+1:] {
		if composerFrameBoundary(line) {
			framed = true
			break
		}
	}
	if boxed && !framed {
		return composerReading{}
	}
	// Codex's original reader recognizes a single footer after a blank row.
	footer := false
	if !claude && !framed && !boxed && strings.TrimSpace(prefix) == "›" {
		end := len(lines)
		for end > start+1 && strings.TrimSpace(lines[end-1]) == "" {
			end--
		}
		if end > start+2 && strings.TrimSpace(lines[end-2]) == "" && codexComposerFooter(lines[end-1]) {
			lines = lines[:end-2]
			footer, framed = true, true
		}
	}
	// Without a frame or a confirmed placeholder a blank row cannot
	// distinguish a footer from more input.
	emptySuggestion := start == hint
	for i, line := range lines[start+1:] {
		trimmed := strings.TrimSpace(line)
		if composerFrameBoundary(line) {
			break
		}
		if boxed {
			if !strings.HasPrefix(trimmed, border) {
				return composerReading{}
			}
			if !claude {
				parts = append(parts, strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(trimmed, border), border)))
				continue
			}
			row := strings.TrimSuffix(strings.TrimSuffix(strings.TrimPrefix(trimmed, border), border), " ")
			// The TUI aligns continuation text with the first input column.
			// Any additional indentation belongs to the paste.
			gutter := inputColumn - runewidth.StringWidth(border)
			padding := min(gutter, len(row)-len(strings.TrimLeft(row, " ")))
			parts = append(parts, row[padding:])
			continue
		}
		if footer && trimmed != "" && !strings.HasPrefix(line, "  ") {
			return composerReading{}
		}
		if !framed {
			if trimmed == "" {
				if strings.TrimSpace(strings.Join(lines[start+1+i:], "\n")) == "" {
					break
				}
				return composerReading{observed: emptySuggestion && strings.TrimSpace(strings.Join(parts, "\n")) == ""}
			}
			if !strings.HasPrefix(line, "  ") {
				return composerReading{}
			}
		}
		parts = append(parts, strings.TrimPrefix(line, "  "))
	}
	literal := strings.TrimSpace(strings.Join(parts, "\n"))
	for i := range parts {
		parts[i] = strings.TrimRight(parts[i], " ")
	}
	reading := composerReading{draft: strings.TrimSpace(strings.Join(parts, "\n")), literal: literal, inputColumn: inputColumn, observed: true}
	if claude && framed && !boxed && start > 0 && composerFrameBoundary(lines[start-1]) && inputColumn == 2 {
		reading.rows = parts
	}
	return reading
}

// nudgeDraftMatches checks rendering compatibility, not payload identity.
// Callers need full-paste provenance before relying on a normalized match.
// A positive width permits renderer-inserted row boundaries standing for a
// space or nothing. Provenance establishes identity; the renderer's word-wrap
// and cursor margins need not be reconstructed. Explicit newlines and interior
// whitespace remain significant. A nonpositive width requires an exact match.
func nudgeDraftMatches(draft, message string, wrapWidth int) bool {
	return matchNudgeRows(draft, message, wrapWidth, -1)
}

func matchNudgeRows(draft, message string, wrapWidth, inputColumn int) bool {
	message = strings.TrimSpace(message)
	if draft == message {
		return true
	}
	if wrapWidth <= 0 {
		return false
	}
	rows := strings.Split(draft, "\n")
	positions := map[int]bool{0: true}
	for i, row := range rows {
		if runewidth.StringWidth(row) > wrapWidth {
			return false
		}
		next := make(map[int]bool)
		match := func(pos int) {
			if strings.HasPrefix(message[pos:], row) {
				next[pos+len(row)] = true
			}
			if inputColumn >= 0 {
				if n, ok := renderedNudgeRow(row, message[pos:], inputColumn); ok {
					next[pos+n] = true
				}
			}
		}
		for pos := range positions {
			switch {
			case i == 0:
				match(pos)
			case pos < len(message) && message[pos] == '\n':
				match(pos + 1)
			case row != "" && rows[i-1] != "":
				match(pos)
				if pos < len(message) && message[pos] == ' ' {
					match(pos + 1)
					// Claude can drop the separator run, including part of
					// one split across the margin. Keep interior spaces exact.
					if inputColumn >= 0 {
						run := len(message[pos:]) - len(strings.TrimLeft(message[pos:], " "))
						leading := len(row) - len(strings.TrimLeft(row, " "))
						for skip := max(2, run-leading); skip <= run; skip++ {
							match(pos + skip)
						}
					}
				}
			}
		}
		positions = next
	}
	return positions[len(message)]
}

// renderedNudgeRow accounts for terminal tab stops and end-of-row padding.
// A painted row must still contain every space the payload explicitly sent.
func renderedNudgeRow(row, message string, column int) (int, bool) {
	consumed := 0
	for row != "" {
		source := message[consumed:]
		if source == "" || source[0] == '\n' {
			return consumed, strings.Trim(row, " ") == ""
		}
		ch, size := utf8.DecodeRuneInString(source)
		painted := source[:size]
		if ch == '\t' {
			painted = strings.Repeat(" ", 8-column%8)
		}
		var ok bool
		if row, ok = strings.CutPrefix(row, painted); !ok {
			return 0, false
		}
		column += runewidth.StringWidth(painted)
		consumed += size
	}
	return consumed, true
}

var claudeCollapsedPaste = regexp.MustCompile(`^\[Pasted text #[1-9][0-9]*(?: \+([1-9][0-9]*) lines)?\]$`)

// collapsedNudgeDraftMatches checks the renderer's line-count evidence only;
// callers still need full-paste provenance and uninterrupted detached ownership.
// The count is of line breaks as Claude Code reads them (claudePastedLineBreaks).
func collapsedNudgeDraftMatches(draft, message string) bool {
	return collapsedPasteHasLines(draft, claudePastedLineCount(message))
}

func collapsedPasteHasLines(draft string, want int) bool {
	match := claudeCollapsedPaste.FindStringSubmatch(draft)
	if match == nil {
		return false
	}
	lines := 0
	if match[1] != "" {
		var err error
		lines, err = strconv.Atoi(match[1])
		if err != nil {
			return false
		}
	}
	return lines == want
}

func codexComposerFooter(line string) bool {
	if !strings.HasPrefix(line, "  ") || strings.HasPrefix(line, "   ") {
		return false
	}
	modelEffort, cwd, ok := strings.Cut(strings.TrimSpace(line), " · ")
	fields := strings.Fields(modelEffort)
	if !ok || len(fields) != 2 || (cwd != "~" && !strings.HasPrefix(cwd, "~/") && !strings.HasPrefix(cwd, "/")) {
		return false
	}
	switch fields[1] {
	case "default", "none", "minimal", "low", "medium", "high", "xhigh":
		return true
	default:
		return false
	}
}

func composerFrameBoundary(line string) bool {
	// Continuation text is indented, even when it contains a box drawing.
	// Only a border in the composer's frame column can end the input.
	if strings.TrimLeft(line, " \t") != line {
		return false
	}
	trimmed := strings.TrimSpace(line)
	return strings.HasPrefix(trimmed, "╭") || strings.HasPrefix(trimmed, "╰") ||
		(trimmed != "" && strings.Trim(trimmed, "─") == "")
}
