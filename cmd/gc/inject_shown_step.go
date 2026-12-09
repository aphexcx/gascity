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
//     changes, or after any T1 Rule 5 loss of context.
//
// All new work (transcript read, record load, record save) runs BEFORE the
// nudge drain claims queued nudges, and returns a nil post-write callback so
// nothing new runs between claim and ack.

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
	Pending              []injectShownStepPending `json:"pending,omitempty"`
	UpdatedAt            time.Time                `json:"updated_at"`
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
	if err := fsys.WriteFileAtomic(fsys.OSFS{}, path, data, 0o644); err != nil {
		return
	}
	pruneInjectShownRecords(filepath.Dir(path), path, injectShownNow())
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

func applyConfirmedPendingStepBlocks(rec *injectShownStepRecord, confirmedHashes map[string]bool, now time.Time) {
	if rec == nil || len(confirmedHashes) == 0 || len(rec.Pending) == 0 {
		return
	}
	lastConfirmedIdx := -1
	for i, p := range rec.Pending {
		if !confirmedHashes[p.TagHash] {
			continue
		}
		lastConfirmedIdx = i
		rec.ConfirmedStepID = p.StepID
		rec.ConfirmedContentHash = p.ContentHash
		rec.ConfirmedAt = now.UTC()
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
// provider is non-Claude, hookFormat is non-empty, or stdin carries no
// transcript_path, it delegates directly to wispStepInjectionForPrompt.
//
// When active, all transcript reading and .step.json loading/saving happens
// before returning (before claimDueQueuedNudgesForTarget) and the returned
// callback is nil so nothing new runs between the nudge claim and ack.
func prepareStepInjectionForPrompt(target nudgeTarget, targetID, hookFormat string, contextHookInput []byte, conversationID string) (string, func()) {
	convKey := wispStepConversationKey(target.continuationEpoch, conversationID)
	fallback := func() (string, func()) {
		return wispStepInjectionForPrompt(
			target.cityPath,
			firstNonEmpty(target.sessionID, targetID),
			convKey,
		)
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
		return fallback()
	}

	b := resolveWispStepForInjection(target.cityPath)
	if b == nil {
		return "", nil
	}

	sessionKey := firstNonEmpty(target.sessionID, injectShownSessionKey(targetID, os.Getenv))
	if sessionKey == "" || convKey == "" {
		return formatWispStepReminder(b), nil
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
			applyConfirmedPendingStepBlocks(rec, scan.confirmedHashes, now)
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
		return "", nil
	}

	// Ticket ID, title, or description changed: drop previous step confirmation
	// and pending tags from earlier versions so stale tags cannot confirm it.
	if rec.ConfirmedStepID != "" && (rec.ConfirmedStepID != b.ID || rec.ConfirmedContentHash != contentHash) {
		rec.ConfirmedStepID = ""
		rec.ConfirmedContentHash = ""
		rec.ConfirmedAt = time.Time{}
	}
	rec.Pending = filterMatchingStepPending(rec.Pending, b.ID, contentHash)

	// Full text was already sent on a prompt for this exact version and is
	// still unconfirmed in the transcript -> emit today's pointer, no tag.
	if hasPromptSentStepPending(rec.Pending, b.ID, contentHash) {
		if contextLostOK {
			saveInjectShownStepRecord(cityPath, sessionKey, rec)
		}
		return formatWispStepPointer(b), nil
	}

	// Emit full step text with a fresh trailing tag and persist .step.json
	// before the nudge claim runs.
	tag, tagHash, ok := newInjectHookTag()
	if !ok {
		return formatWispStepReminder(b), nil
	}
	if contextLostOK {
		rec.Pending = append(rec.Pending, injectShownStepPending{
			TagHash:     tagHash,
			StepID:      b.ID,
			ContentHash: contentHash,
			FromPrime:   false,
			SentAt:      injectShownNow().UTC(),
		})
		saveInjectShownStepRecord(cityPath, sessionKey, rec)
	}
	return formatInjectStepBlock(b, tag), nil
}

// preparePrimeStepInjection formats the active-step block for SessionStart
// (`gc prime --hook`). When hook_text="new" is active on a Claude Code
// SessionStart, it appends a fresh trailing tag and (when recordPending is
// true) returns an afterDelivery callback that seeds .step.json so the first
// UserPromptSubmit can confirm the SessionStart copy and skip repeating it.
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
