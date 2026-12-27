package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/fsys"
)

// Transcript-confirmed active-step hook injection (`[agent_defaults].hook_text = "new"`).
//
// When enabled for a Claude Code session, the held ticket's text travels through
// T1's shown-record machinery using its own per-session file (<hash>.step.json):
//   - Full step text once, ending with a fresh random trailing tag (so any
//     size-limit truncation drops the tag and prevents confirmation).
//   - Today's one-line pointer until that tag is found in a non-assistant,
//     non-sidechain row of the session's own JSONL transcript.
//   - Nothing once confirmed.
//   - Full step text again whenever the ticket ID, title, or description
//     changes, after any T1 Rule 5 loss of context, when the conversation goes
//     on from above the confirmed row, and when the step is active again after a
//     prompt that found none.
//
// All transcript reads and record loads and saves run BEFORE the nudge drain
// claims queued nudges. Between claim and write the drain only sizes its output
// (makeRoom) and, when the nudges need the full text's room, saves the record
// once more without it. It gives back the nudges that do not fit after it has
// written and acknowledged the rest.

const (
	// Claude Code shows a hook's text whole up to 10,000 characters. It saves a
	// longer one to a file and shows a preview, the first 2,000 characters up to
	// a line end. hook_text "new" compares both limits with bytes, of which a text
	// never has fewer than characters. Without it hookTextLen counts characters.
	hookTextWhole   = 10_000
	hookTextPreview = 2_000

	// injectShownBranchTail is how many rows below the confirmed one a record
	// keeps. New rows hang from one of the last few, not always the very last.
	injectShownBranchTail = 32
)

// hookTextShown reports whether the model is shown the first end characters of a
// hook output of total characters. Given bytes, it can say no too often, never yes.
func hookTextShown(end, total int) bool {
	return total <= hookTextWhole || end <= hookTextPreview
}

// hookTextLen returns the length of text in characters as Claude Code counts
// them, UTF-16 units.
func hookTextLen(text string) int {
	n := 0
	for _, r := range text {
		n += utf16.RuneLen(r)
	}
	return n
}

// injectShownEnabled reports whether hook_text "new" is on for the Claude Code
// session this hook runs in.
func injectShownEnabled(cityPath string) bool {
	_, enabled := resolveInjectShownSessionContext(cityPath, "")
	return enabled
}

// hookTextLimited reports whether hookTextShown holds for the session this hook
// runs in: for one of the Claude family, whatever hook_text says.
func hookTextLimited(cityPath string) bool {
	cityPath = injectShownCityPath(cityPath)
	cfg, _ := loadCityConfigWithoutBuiltinPackRefresh(cityPath, io.Discard)
	_, limited := resolveClaudeHookSession(cityPath, cfg, "")
	return limited
}

type injectShownStepPending struct {
	TagHash     string    `json:"tag_hash"`
	StepID      string    `json:"step_id"`
	ContentHash string    `json:"content_hash"`
	FromPrime   bool      `json:"from_prime,omitempty"`
	SentAt      time.Time `json:"sent_at"`
}

type injectShownStepRecord struct {
	Version              int                      `json:"version"`
	ConversationKey      string                   `json:"conversation_key"`
	ContextLostCount     int64                    `json:"context_lost_count"`
	TranscriptPath       string                   `json:"transcript_path,omitempty"`
	ReadOffset           int64                    `json:"read_offset"`
	LastContextSize      int                      `json:"last_context_size,omitempty"`
	ConfirmedStepID      string                   `json:"confirmed_step_id,omitempty"`
	ConfirmedContentHash string                   `json:"confirmed_content_hash,omitempty"`
	ConfirmedAt          time.Time                `json:"confirmed_at,omitempty"`
	BranchTail           []string                 `json:"branch_tail,omitempty"` // uuids of the last rows at or below the confirmed one
	Pending              []injectShownStepPending `json:"pending,omitempty"`
	UpdatedAt            time.Time                `json:"updated_at"`
}

// promptStepInjection is the active step's part of a prompt hook's output.
type promptStepInjection struct {
	text      string
	delivered func() // records text as written; nil when there is nothing to record
	// limited says that hook_text "new" is on for a Claude Code session: the
	// drain then acknowledges only the nudges the model is shown (makeRoom).
	limited bool
	// pointer stands in for text when the nudges need its room.
	pointer string
	// withhold takes back the record that text was sent, so that a later prompt
	// sends it; nil when there is no such record.
	withhold func()
}

// makeRoom splits claimed nudges into those the model is shown whole in one
// hook output and those that wait for the next prompt, and shortens the step's
// part of that output as they need.
//
// Nudges go first, because nothing says when the step's full text is out of the
// way: it is due again on every prompt while gc cannot keep or trust its record.
// Every output therefore hands over at least one nudge. A nudge too long for any
// output goes alone, shown only in part; held back, it would hold back every
// nudge behind it for good.
func (s *promptStepInjection) makeRoom(prefix string, items []queuedNudge) (fit, held []queuedNudge) {
	for _, try := range []struct {
		atLeast int
		texts   []string
	}{
		{len(items), []string{s.text, s.pointer, ""}},
		{1, []string{s.pointer, ""}},
	} {
		for _, text := range try.texts {
			for n := len(items); n >= try.atLeast; n-- {
				end := len(prefix) + len(formatNudgeInjectOutput(items[:n]))
				if hookTextShown(end, end+len(text)) {
					s.sayInstead(text)
					return items[:n], items[n:]
				}
			}
		}
	}
	s.sayInstead("")
	return items[:1], items[1:]
}

// sayInstead replaces the step's part of the output before it is written.
func (s *promptStepInjection) sayInstead(text string) {
	if text == s.text {
		return
	}
	s.text, s.delivered = text, nil
	if s.withhold != nil {
		s.withhold()
	}
}

func hookTranscriptPath(hookInput []byte) string {
	var in hookStdinInput
	if err := json.Unmarshal(hookInput, &in); err != nil {
		return ""
	}
	return strings.TrimSpace(in.TranscriptPath)
}

// injectStepContentHash hashes the step identity, trimmed title, and trimmed
// description so title or description edits force a fresh full injection
// without persisting any ticket text in .step.json.
func injectStepContentHash(b *beads.Bead) string {
	h := sha256.New()
	_, _ = h.Write([]byte(strings.TrimSpace(b.ID)))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(strings.TrimSpace(b.Title)))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(strings.TrimSpace(b.Description)))
	return hex.EncodeToString(h.Sum(nil))
}

func formatInjectStepBlock(b *beads.Bead, tag string) string {
	out := formatWispStepReminder(b)
	if tag == "" {
		return out
	}
	return out + tag + "\n"
}

func loadInjectShownStepRecord(cityPath, sessionKey string) (*injectShownStepRecord, bool, bool) {
	path := injectShownFilePath(cityPath, sessionKey, injectShownStepSuffix)
	if path == "" {
		return nil, false, false
	}
	data, err := os.ReadFile(path) //nolint:gosec // path is derived from the city runtime root and a hashed session key
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false, false
		}
		return nil, true, false
	}
	var rec injectShownStepRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		return nil, true, false
	}
	if rec.Version != injectShownRecordVersion || rec.ReadOffset < 0 || strings.TrimSpace(rec.ConversationKey) == "" {
		return nil, true, false
	}
	return &rec, true, true
}

func saveInjectShownStepRecord(cityPath, sessionKey string, rec *injectShownStepRecord) {
	if rec == nil {
		return
	}
	path := injectShownFilePath(cityPath, sessionKey, injectShownStepSuffix)
	if path == "" {
		return
	}
	rec.Version = injectShownRecordVersion
	rec.UpdatedAt = injectShownNow().UTC()
	if len(rec.Pending) > injectShownMaxPending {
		rec.Pending = rec.Pending[len(rec.Pending)-injectShownMaxPending:]
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return
	}
	if err := fsys.WriteFileAtomic(fsys.OSFS{}, path, data, injectShownFileMode); err != nil {
		return
	}
	pruneInjectShownRecords(filepath.Dir(path), path, injectShownNow())
}

// endInjectShownStepRecord forgets what was sent and confirmed about the last
// active step. The next active step, the same one included, starts afresh.
func endInjectShownStepRecord(cityPath, sessionKey string) {
	if path := injectShownFilePath(cityPath, sessionKey, injectShownStepSuffix); path != "" {
		_ = os.Remove(path)
	}
}

// followTranscriptBranch carries tail, the rows known to hang at or below a
// confirmed row, over the rows read since. left is true when the last of them
// does not hang below it: the conversation went on from a row above, on a branch
// where the confirmed text was never shown. A branch shows only once a row of it
// is in the file, which may be after the prompt that starts it. Rows without a
// uuid have no place in the tree and decide nothing.
func followTranscriptBranch(tail []string, links []injectTranscriptLink) (next []string, left bool) {
	if len(tail) == 0 || len(links) == 0 {
		return tail, false
	}
	below := make(map[string]bool, len(tail)+len(links))
	for _, uuid := range tail {
		below[uuid] = true
	}
	for _, link := range links {
		if below[link.parent] && !below[link.uuid] {
			below[link.uuid] = true
			tail = append(tail, link.uuid)
		}
	}
	if !below[links[len(links)-1].uuid] {
		return nil, true
	}
	if extra := len(tail) - injectShownBranchTail; extra > 0 {
		tail = tail[extra:]
	}
	return tail, false
}

func resolveInjectShownStepProvider(target nudgeTarget, cfg *config.City) string {
	if p := strings.TrimSpace(os.Getenv("GC_PROVIDER")); p != "" {
		return p
	}
	if target.resolved != nil {
		if p := strings.TrimSpace(target.resolved.BuiltinAncestor); p != "" {
			return p
		}
		if p := strings.TrimSpace(target.resolved.Name); p != "" {
			return p
		}
	}
	if p := strings.TrimSpace(target.agent.Provider); p != "" {
		return p
	}
	return resolveInjectShownProvider(cfg, "", target.agent.QualifiedName())
}

func injectShownStepRecordExpired(rec *injectShownStepRecord, now time.Time) bool {
	if rec == nil {
		return true
	}
	if rec.ConfirmedStepID != "" && (rec.ConfirmedAt.IsZero() || now.Sub(rec.ConfirmedAt) > injectShownConfirmTTL) {
		return true
	}
	return false
}

func filterFreshStepPending(pending []injectShownStepPending, now time.Time) []injectShownStepPending {
	if len(pending) == 0 {
		return nil
	}
	kept := make([]injectShownStepPending, 0, len(pending))
	for _, p := range pending {
		if p.TagHash == "" || p.StepID == "" || p.ContentHash == "" {
			continue
		}
		if p.SentAt.IsZero() || now.Sub(p.SentAt) > injectShownConfirmTTL {
			continue
		}
		kept = append(kept, p)
	}
	return kept
}

func filterMatchingStepPending(pending []injectShownStepPending, stepID, contentHash string) []injectShownStepPending {
	if len(pending) == 0 {
		return nil
	}
	kept := make([]injectShownStepPending, 0, len(pending))
	for _, p := range pending {
		if p.StepID == stepID && p.ContentHash == contentHash {
			kept = append(kept, p)
		}
	}
	return kept
}

func hasPromptSentStepPending(pending []injectShownStepPending, stepID, contentHash string) bool {
	for _, p := range pending {
		if !p.FromPrime && p.StepID == stepID && p.ContentHash == contentHash {
			return true
		}
	}
	return false
}

func applyConfirmedPendingStepBlocks(rec *injectShownStepRecord, scan injectTranscriptScan, now time.Time) {
	if rec == nil || len(scan.confirmedHashes) == 0 || len(rec.Pending) == 0 {
		return
	}
	lastConfirmedIdx := -1
	for i, p := range rec.Pending {
		if !scan.confirmedHashes[p.TagHash] {
			continue
		}
		lastConfirmedIdx = i
		rec.ConfirmedStepID = p.StepID
		rec.ConfirmedContentHash = p.ContentHash
		rec.ConfirmedAt = now.UTC()
		rec.BranchTail = scan.taggedRows[p.TagHash]
	}
	if lastConfirmedIdx >= 0 {
		// Drop all pending entries up through the confirmed one, plus any
		// trailing duplicates for the exact same confirmed (StepID, ContentHash).
		var remaining []injectShownStepPending
		for _, p := range rec.Pending[lastConfirmedIdx+1:] {
			if p.StepID == rec.ConfirmedStepID && p.ContentHash == rec.ConfirmedContentHash {
				continue
			}
			remaining = append(remaining, p)
		}
		rec.Pending = remaining
	}
}

// prepareStepInjectionForPrompt computes the active-step block for the
// UserPromptSubmit nudge drain hook. When hook_text="new" is disabled, the
// provider is non-Claude, or hookFormat is non-empty, it delegates directly to
// wispStepInjectionForPrompt. When stdin carries no transcript_path, it decides
// as that function does, by its marker.
//
// Otherwise it reads the transcript and loads and saves .step.json before it
// returns, so before the drain claims its nudges. Only withhold saves later.
func prepareStepInjectionForPrompt(target nudgeTarget, targetID, hookFormat string, contextHookInput []byte, conversationID string) promptStepInjection {
	convKey := wispStepConversationKey(target.continuationEpoch, conversationID)
	fallback := func() promptStepInjection {
		text, delivered := wispStepInjectionForPrompt(
			target.cityPath,
			firstNonEmpty(target.sessionID, targetID),
			convKey,
		)
		return promptStepInjection{text: text, delivered: delivered}
	}

	// Claude Code UserPromptSubmit hooks use plain text (empty hookFormat).
	if strings.TrimSpace(hookFormat) != "" {
		return fallback()
	}

	cityPath := injectShownCityPath(target.cityPath)
	if cityPath == "" {
		return fallback()
	}
	cfg := target.cfg
	if cfg == nil {
		cfg, _ = loadCityConfigWithoutBuiltinPackRefresh(cityPath, io.Discard)
	}
	if cfg == nil || !config.HookTextEnabled(cfg.AgentDefaults.HookText, os.Getenv(config.HookTextEnvVar)) {
		return fallback()
	}
	provider := resolveInjectShownStepProvider(target, cfg)
	if config.BuiltinFamily(provider, cfg.Providers) != "claude" {
		return fallback()
	}

	// Without a transcript path (e.g. manual invocation), gc cannot confirm
	// delivery; keep the fork's present marker and pointer behavior.
	transcriptPath := hookTranscriptPath(contextHookInput)
	if transcriptPath == "" {
		b := resolveWispStepForInjection(target.cityPath)
		if b == nil {
			return promptStepInjection{limited: true}
		}
		text, delivered := wispStepPromptInjection(
			wispStepStateCityPath(target.cityPath),
			firstNonEmpty(target.sessionID, targetID),
			convKey, b,
		)
		return promptStepInjection{text: text, delivered: delivered, limited: true, pointer: formatWispStepPointer(b)}
	}

	sessionKey := injectShownSessionKey(firstNonEmpty(target.sessionID, targetID), os.Getenv)
	b, known := lookupWispStepForInjection(target.cityPath)
	if b == nil {
		if known {
			endInjectShownStepRecord(cityPath, sessionKey)
		}
		return promptStepInjection{limited: true}
	}
	pointer := formatWispStepPointer(b)
	if sessionKey == "" || convKey == "" {
		return promptStepInjection{text: formatWispStepReminder(b), limited: true, pointer: pointer}
	}

	contextLostCount, contextLostOK := readInjectContextLostCount(cityPath, sessionKey)
	rec, _, recordValid := loadInjectShownStepRecord(cityPath, sessionKey)
	now := injectShownNow()

	dropped := !recordValid ||
		!contextLostOK ||
		rec.ConversationKey != convKey ||
		rec.ContextLostCount != contextLostCount ||
		(rec.TranscriptPath != "" && rec.TranscriptPath != transcriptPath) ||
		injectShownStepRecordExpired(rec, now)

	if !dropped {
		rec.Pending = filterFreshStepPending(rec.Pending, now)
		pendingHashes := make(map[string]bool, len(rec.Pending))
		for _, p := range rec.Pending {
			if p.TagHash != "" {
				pendingHashes[p.TagHash] = true
			}
		}
		// Prime SessionStart seeds TranscriptPath="" at offset 0.
		allowAfterLoss := rec.TranscriptPath == "" && rec.ConfirmedStepID == ""
		scan := scanInjectShownTranscript(transcriptPath, rec.ReadOffset, rec.LastContextSize, pendingHashes, allowAfterLoss)
		if scan.dropped {
			dropped = true
		} else {
			rec.TranscriptPath = transcriptPath
			rec.ReadOffset = scan.nextOffset
			if scan.lastContextSize > 0 || scan.sawLoss {
				rec.LastContextSize = scan.lastContextSize
			}
			applyConfirmedPendingStepBlocks(rec, scan, now)
			if rec.ConfirmedStepID != "" {
				rec.BranchTail, dropped = followTranscriptBranch(rec.BranchTail, scan.links)
			}
		}
	}

	if dropped {
		offset, contextSize := seedInjectTranscriptBaseline(transcriptPath)
		rec = &injectShownStepRecord{
			Version:          injectShownRecordVersion,
			ConversationKey:  convKey,
			ContextLostCount: contextLostCount,
			TranscriptPath:   transcriptPath,
			ReadOffset:       offset,
			LastContextSize:  contextSize,
		}
	}

	contentHash := injectStepContentHash(b)

	// Confirmed for this exact ticket ID, title, and description -> emit nothing.
	if rec.ConfirmedStepID == b.ID && rec.ConfirmedContentHash == contentHash {
		if contextLostOK {
			saveInjectShownStepRecord(cityPath, sessionKey, rec)
		}
		return promptStepInjection{limited: true}
	}

	// Ticket ID, title, or description changed: drop previous step confirmation
	// and pending tags from earlier versions so stale tags cannot confirm it.
	if rec.ConfirmedStepID != "" && (rec.ConfirmedStepID != b.ID || rec.ConfirmedContentHash != contentHash) {
		rec.ConfirmedStepID = ""
		rec.ConfirmedContentHash = ""
		rec.ConfirmedAt = time.Time{}
		rec.BranchTail = nil
	}
	rec.Pending = filterMatchingStepPending(rec.Pending, b.ID, contentHash)

	// Full text was already sent on a prompt for this exact version and is
	// still unconfirmed in the transcript -> emit today's pointer, no tag.
	if hasPromptSentStepPending(rec.Pending, b.ID, contentHash) {
		if contextLostOK {
			saveInjectShownStepRecord(cityPath, sessionKey, rec)
		}
		return promptStepInjection{text: pointer, limited: true, pointer: pointer}
	}

	// Emit full step text with a fresh trailing tag and persist .step.json
	// before the nudge claim runs.
	tag, tagHash, ok := newInjectHookTag()
	if !ok {
		return promptStepInjection{text: formatWispStepReminder(b), limited: true, pointer: pointer}
	}
	step := promptStepInjection{text: formatInjectStepBlock(b, tag), limited: true, pointer: pointer}
	if contextLostOK {
		rec.Pending = append(rec.Pending, injectShownStepPending{
			TagHash:     tagHash,
			StepID:      b.ID,
			ContentHash: contentHash,
			FromPrime:   false,
			SentAt:      injectShownNow().UTC(),
		})
		saveInjectShownStepRecord(cityPath, sessionKey, rec)
		step.withhold = func() {
			rec.Pending = rec.Pending[:len(rec.Pending)-1]
			saveInjectShownStepRecord(cityPath, sessionKey, rec)
		}
	}
	return step
}

// preparePrimeStepInjection formats the active-step block for SessionStart
// (`gc prime --hook`). When hook_text="new" is active on a Claude Code
// SessionStart, it appends a fresh trailing tag and (when recordPending is
// true) returns an afterDelivery callback that seeds .step.json so the first
// UserPromptSubmit can confirm the SessionStart copy and skip repeating it.
// Otherwise a Claude Code SessionStart gets the step's pointer as short too, for
// the startup mail to go behind.
func preparePrimeStepInjection(cityPath string, hookContext primeHookContext, recordPending bool) primeHookContextInjection {
	b := resolveWispStepForInjection(cityPath)
	if b == nil {
		return primeHookContextInjection{}
	}
	defaultOut := primeHookContextInjection{text: formatWispStepReminder(b)}
	if strings.TrimSpace(cityPath) == "" || !primeHookSessionStart(hookContext) {
		return defaultOut
	}
	sctx, enabled := resolveInjectShownSessionContext(cityPath, "")
	if !enabled {
		if hookTextLimited(cityPath) {
			defaultOut.short = formatWispStepPointer(b)
		}
		return defaultOut
	}
	tag, tagHash, ok := newInjectHookTag()
	if !ok {
		return defaultOut
	}
	text := formatInjectStepBlock(b, tag)
	convKey := wispStepConversationKey(sctx.continuationEpoch, hookContext.ProviderSessionID)
	contextLostCount, contextLostOK := readInjectContextLostCount(sctx.cityPath, sctx.sessionKey)
	if !recordPending || convKey == "" || !contextLostOK || sctx.sessionKey == "" {
		return primeHookContextInjection{text: text}
	}
	rec := &injectShownStepRecord{
		Version:          injectShownRecordVersion,
		ConversationKey:  convKey,
		ContextLostCount: contextLostCount,
		TranscriptPath:   "",
		ReadOffset:       0,
		Pending: []injectShownStepPending{
			{
				TagHash:     tagHash,
				StepID:      b.ID,
				ContentHash: injectStepContentHash(b),
				FromPrime:   true,
				SentAt:      injectShownNow().UTC(),
			},
		},
	}
	saveCity := sctx.cityPath
	saveKey := sctx.sessionKey
	return primeHookContextInjection{
		text: text,
		afterDelivery: func() {
			saveInjectShownStepRecord(saveCity, saveKey, rec)
		},
	}
}
