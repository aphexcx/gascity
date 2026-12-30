package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/citylayout"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/extmsg"
	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/mail"
)

// Transcript-confirmed unread-mail hook injection (`[agent_defaults].hook_text = "new"`).
//
// When enabled for a Claude Code session, prompt hooks emit unread-mail previews
// only when the block carries something new, and treat a preview as shown only
// after finding that block's random trailing tag in the model-shown text of a
// non-assistant, non-sidechain, non-compact-summary row of the session's own
// JSONL transcript after the last loss of context. When unread mail exists but
// none of it is new, the prompt hook writes one short unread-count line instead.
//
// Failure mode is strictly fail-open to repeating the full unread-mail block:
// any missing, corrupt, shorter, over-budget, stale, or mismatched state drops
// the shown record and sends the whole block again.
//
// Files per session under <city>/.gc/inject/shown/:
//   - <hash>.mail.json          (owned by the mail hook / SessionStart prime)
//   - <hash>.step.json          (reserved for the nudge/step hook)
//   - <hash>.mail-listed.json   (whatever hook_text says, see mail_listed_note.go)
//   - <hash>.context-lost.json  (monotonically increasing counter, never cleared or pruned)

const (
	injectShownRecordVersion   = 1
	injectShownMaxReadBytes    = 4 << 20
	injectShownMaxReadDuration = 200 * time.Millisecond
	injectShownConfirmTTL      = 2 * time.Hour
	injectShownStateTTL        = 48 * time.Hour
	injectShownMaxPending      = 16

	injectShownTagPrefix  = "[gc-hook-tag:"
	injectShownTagHexLen  = 32 // 16 random bytes (128 bits)
	injectShownTagByteLen = 16

	injectShownMailSuffix        = ".mail.json"
	injectShownStepSuffix        = ".step.json"
	injectShownContextLostSuffix = ".context-lost.json"

	// injectShownFileMode is the mode of every file written under
	// <city>/.gc/inject/shown/: the records are the session owner's alone.
	injectShownFileMode os.FileMode = 0o600
)

// Test seams for deterministic clock, entropy, and stdin reads.
var (
	injectShownNow           = time.Now
	injectShownRandRead      = rand.Read
	injectShownReadHookStdin = readHookStdin
)

type injectShownPending struct {
	TagHash    string    `json:"tag_hash"`
	PreviewIDs []string  `json:"preview_ids,omitempty"`
	UnreadIDs  []string  `json:"unread_ids,omitempty"`
	IsInitial  bool      `json:"is_initial,omitempty"`
	SentAt     time.Time `json:"sent_at"`
}

type injectShownMailRecord struct {
	Version          int                  `json:"version"`
	ConversationKey  string               `json:"conversation_key"`
	ContextLostCount int64                `json:"context_lost_count"`
	TranscriptPath   string               `json:"transcript_path,omitempty"`
	ReadOffset       int64                `json:"read_offset"`
	LastContextSize  int                  `json:"last_context_size,omitempty"`
	HasConfirmed     bool                 `json:"has_confirmed,omitempty"`
	ConfirmedAt      time.Time            `json:"confirmed_at,omitempty"`
	Shown            map[string]time.Time `json:"shown,omitempty"`
	BaselineIDs      map[string]bool      `json:"baseline_ids,omitempty"`
	Pending          []injectShownPending `json:"pending,omitempty"`
	UpdatedAt        time.Time            `json:"updated_at"`
}

type injectContextLostRecord struct {
	Count int64 `json:"count"`
}

type injectShownSessionContext struct {
	cityPath          string
	cfg               *config.City
	sessionKey        string
	continuationEpoch string
	provider          string
}

type injectTranscriptScan struct {
	dropped         bool
	sawLoss         bool
	nextOffset      int64
	lastContextSize int
	confirmedHashes map[string]bool
	// taggedRows holds the uuids of the rows that showed each confirmed tag, and
	// links every row's place in the conversation tree, in file order. Only the
	// step record reads them.
	taggedRows map[string][]string
	links      []injectTranscriptLink
}

// injectTranscriptLink is a transcript row's place in the conversation tree.
type injectTranscriptLink struct {
	uuid   string
	parent string
}

type injectTranscriptAttachment struct {
	Content json.RawMessage `json:"content"`
}

type injectTranscriptRow struct {
	UUID             string          `json:"uuid"`
	ParentUUID       string          `json:"parentUuid"`
	Type             string          `json:"type"`
	Subtype          string          `json:"subtype"`
	IsSidechain      bool            `json:"isSidechain"`
	IsCompactSummary bool            `json:"isCompactSummary"`
	IsMeta           bool            `json:"isMeta"`
	Content          json.RawMessage `json:"content"`
	Attachment       json.RawMessage `json:"attachment"`
	Message          struct {
		Content json.RawMessage  `json:"content"`
		Usage   *transcriptUsage `json:"usage"`
	} `json:"message"`
}

// injectShownSessionKey returns the stable per-session filename key shared
// across gc mail check, gc nudge drain, gc prime and gc handoff --auto. The
// hook environment decides it, because gc handoff --auto raises the context-lost
// count before it opens a store and knows nothing else. fallback, what a command
// found out about its session by itself, counts only when the environment names
// none.
func injectShownSessionKey(fallback string, getenv func(string) string) string {
	for _, candidate := range []string{
		getenv("GC_SESSION_ID"),
		getenv("GC_ALIAS"),
		getenv("GC_AGENT"),
		fallback,
	} {
		if key := strings.TrimSpace(candidate); key != "" {
			return key
		}
	}
	return ""
}

func injectShownCityPath(explicit string) string {
	if p := strings.TrimSpace(explicit); p != "" {
		return p
	}
	if p := strings.TrimSpace(os.Getenv("GC_CITY")); p != "" {
		return p
	}
	if p, err := resolveCity(); err == nil {
		return strings.TrimSpace(p)
	}
	return ""
}

func injectShownFilePath(cityPath, sessionKey, suffix string) string {
	cityPath = strings.TrimSpace(cityPath)
	sessionKey = strings.TrimSpace(sessionKey)
	if cityPath == "" || sessionKey == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(sessionKey))
	return citylayout.RuntimePath(cityPath, "inject", "shown", hex.EncodeToString(sum[:12])+suffix)
}

// readInjectContextLostCount returns the monotonically increasing context-lost
// counter for sessionKey. A missing file returns (0, true). An unreadable or
// corrupt existing file returns (0, false) so callers fail safe and drop state.
func readInjectContextLostCount(cityPath, sessionKey string) (int64, bool) {
	path := injectShownFilePath(cityPath, sessionKey, injectShownContextLostSuffix)
	if path == "" {
		return 0, false
	}
	data, err := os.ReadFile(path) //nolint:gosec // path is derived from the city runtime root and a hashed session key
	if err != nil {
		if os.IsNotExist(err) {
			return 0, true
		}
		return 0, false
	}
	var rec injectContextLostRecord
	if err := json.Unmarshal(data, &rec); err != nil || rec.Count < 0 {
		return 0, false
	}
	return rec.Count, true
}

// recordInjectAutoHandoffContextLost raises the context-lost counter for the
// current session during `gc handoff --auto` when hook_text="new" is active,
// without touching any bead store.
func recordInjectAutoHandoffContextLost(cityPath, fallback string, cfg *config.City) {
	if cfg == nil {
		return
	}
	if !config.HookTextEnabled(cfg.AgentDefaults.HookText, os.Getenv(config.HookTextEnvVar)) {
		return
	}
	bumpInjectContextLostCount(cityPath, injectShownSessionKey(fallback, os.Getenv))
}

// bumpInjectContextLostCount increments the session's context-lost counter
// atomically without opening or waiting on any bead store. The counter file is
// never cleared and never pruned.
func bumpInjectContextLostCount(cityPath, sessionKey string) {
	path := injectShownFilePath(cityPath, sessionKey, injectShownContextLostSuffix)
	if path == "" {
		return
	}
	var next int64 = 1
	data, err := os.ReadFile(path) //nolint:gosec // path is derived from the city runtime root and a hashed session key
	if err == nil {
		var rec injectContextLostRecord
		if uerr := json.Unmarshal(data, &rec); uerr == nil && rec.Count >= 0 {
			next = rec.Count + 1
		} else {
			// Corrupt counter file: jump to a distinct positive timestamp value
			// so no previously saved record can accidentally match it.
			next = injectShownNow().UnixNano()
			if next <= 0 {
				next = 1
			}
		}
	} else if !os.IsNotExist(err) {
		return
	}
	encoded, err := json.Marshal(injectContextLostRecord{Count: next})
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return
	}
	_ = fsys.WriteFileAtomic(fsys.OSFS{}, path, encoded, injectShownFileMode)
}

func loadInjectShownMailRecord(cityPath, sessionKey string) (*injectShownMailRecord, bool, bool) {
	path := injectShownFilePath(cityPath, sessionKey, injectShownMailSuffix)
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
	var rec injectShownMailRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		return nil, true, false
	}
	if rec.Version != injectShownRecordVersion || rec.ReadOffset < 0 || strings.TrimSpace(rec.ConversationKey) == "" {
		return nil, true, false
	}
	return &rec, true, true
}

func saveInjectShownMailRecord(cityPath, sessionKey string, rec *injectShownMailRecord) {
	if rec == nil {
		return
	}
	path := injectShownFilePath(cityPath, sessionKey, injectShownMailSuffix)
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

// pruneInjectShownRecords opportunistically removes stale .mail.json, .step.json
// and .mail-listed.json files older than injectShownStateTTL. It never removes
// .context-lost.json files or the just-written keep file.
func pruneInjectShownRecords(dir, keep string, now time.Time) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	keepBase := filepath.Base(keep)
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if name == keepBase || !isPrunableInjectShownFile(name) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		if now.Sub(info.ModTime()) > injectShownStateTTL {
			_ = os.Remove(filepath.Join(dir, name))
		}
	}
}

func isPrunableInjectShownFile(name string) bool {
	if strings.HasSuffix(name, injectShownContextLostSuffix) {
		return false
	}
	return strings.HasSuffix(name, injectShownMailSuffix) || strings.HasSuffix(name, injectShownStepSuffix) || strings.HasSuffix(name, mailListedSuffix)
}

func newInjectHookTag() (tag, tagHash string, ok bool) {
	var raw [injectShownTagByteLen]byte
	if _, err := io.ReadFull(randReaderFunc(injectShownRandRead), raw[:]); err != nil {
		return "", "", false
	}
	tag = injectShownTagPrefix + hex.EncodeToString(raw[:]) + "]"
	return tag, hashInjectHookTag(tag), true
}

type randReaderFunc func([]byte) (int, error)

func (f randReaderFunc) Read(p []byte) (int, error) { return f(p) }

func hashInjectHookTag(tag string) string {
	sum := sha256.Sum256([]byte(tag))
	return hex.EncodeToString(sum[:])
}

func isLowerHexByte(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f')
}

// persistedOutputPreviewPrefix opens Claude Code's preview wrapper for a hook
// output too large to show whole.
const persistedOutputPreviewPrefix = "<persisted-output>\nOutput too large"

// isPersistedOutputPreview reports whether a shown text is Claude Code's
// <persisted-output> preview of a hook output. A preview omits part or most of
// the output, so even a start-and-end preview whose tail includes a trailing
// tag must never confirm delivery. Only the shown string itself counts: a mail
// body inside a whole block that quotes the marker is ordinary text.
func isPersistedOutputPreview(shown string) bool {
	return strings.HasPrefix(strings.TrimSpace(shown), persistedOutputPreviewPrefix)
}

// extractShownContentJSON decodes a JSON content field that holds text shown to
// the model: a JSON string, a JSON array of strings (hook_additional_context),
// or a JSON array of text content blocks. Tool-result blocks and raw fields are
// ignored.
func extractShownContentJSON(raw json.RawMessage) []string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	switch trimmed[0] {
	case '"':
		var s string
		if err := json.Unmarshal(trimmed, &s); err == nil && s != "" {
			return []string{s}
		}
	case '[':
		var elems []json.RawMessage
		if err := json.Unmarshal(trimmed, &elems); err != nil {
			return nil
		}
		out := make([]string, 0, len(elems))
		for _, elem := range elems {
			e := bytes.TrimSpace(elem)
			if len(e) == 0 {
				continue
			}
			switch e[0] {
			case '"':
				var s string
				if err := json.Unmarshal(e, &s); err == nil && s != "" {
					out = append(out, s)
				}
			case '{':
				var block struct {
					Type string `json:"type"`
					Text string `json:"text"`
				}
				if err := json.Unmarshal(e, &block); err == nil && (block.Type == "" || block.Type == "text") && block.Text != "" {
					out = append(out, block.Text)
				}
			}
		}
		return out
	}
	return nil
}

// extractShownTextsForConfirm returns only the text shown to the model on a
// non-assistant, non-sidechain, non-compact-summary transcript row. Raw fields
// such as attachment.stdout are never returned.
func extractShownTextsForConfirm(row *injectTranscriptRow) []string {
	if row == nil || row.IsSidechain || row.IsCompactSummary {
		return nil
	}
	switch row.Type {
	case "attachment":
		trimmedAtt := bytes.TrimSpace(row.Attachment)
		if len(trimmedAtt) > 0 && !bytes.Equal(trimmedAtt, []byte("null")) {
			var att injectTranscriptAttachment
			if err := json.Unmarshal(trimmedAtt, &att); err != nil {
				return nil
			}
			return extractShownContentJSON(att.Content)
		}
		return extractShownContentJSON(row.Content)
	case "user":
		if !row.IsMeta {
			return nil
		}
		trimmedMsgContent := bytes.TrimSpace(row.Message.Content)
		if len(trimmedMsgContent) > 0 && !bytes.Equal(trimmedMsgContent, []byte("null")) {
			return extractShownContentJSON(trimmedMsgContent)
		}
		return extractShownContentJSON(row.Content)
	default:
		return nil
	}
}

// collectHookTagHashesInRow scans only the un-truncated shown text of a
// transcript row for complete [gc-hook-tag:<32-hex>] tokens whose SHA-256 hash
// is present in pendingHashes.
func collectHookTagHashesInRow(row *injectTranscriptRow, pendingHashes map[string]bool, matched map[string]bool) {
	if len(pendingHashes) == 0 {
		return
	}
	for _, shown := range extractShownTextsForConfirm(row) {
		if isPersistedOutputPreview(shown) {
			continue
		}
		collectHookTagHashesInText([]byte(shown), pendingHashes, matched)
	}
}

// collectHookTagHashesInText scans model-shown text for complete
// [gc-hook-tag:<32-hex>] tokens and records any whose SHA-256 hash is present
// in pendingHashes.
func collectHookTagHashesInText(text []byte, pendingHashes map[string]bool, matched map[string]bool) {
	if len(pendingHashes) == 0 || !bytes.Contains(text, []byte(injectShownTagPrefix)) {
		return
	}
	prefix := []byte(injectShownTagPrefix)
	totalLen := len(prefix) + injectShownTagHexLen + 1
	search := text
	for len(search) >= totalLen {
		idx := bytes.Index(search, prefix)
		if idx < 0 {
			return
		}
		search = search[idx:]
		if len(search) < totalLen {
			return
		}
		candidate := search[:totalLen]
		valid := candidate[totalLen-1] == ']'
		if valid {
			for i := len(prefix); i < totalLen-1; i++ {
				if !isLowerHexByte(candidate[i]) {
					valid = false
					break
				}
			}
		}
		if valid {
			h := hashInjectHookTag(string(candidate))
			if pendingHashes[h] {
				matched[h] = true
			}
			search = search[totalLen:]
		} else {
			search = search[len(prefix):]
		}
	}
}

func usageContextTokens(u *transcriptUsage) int {
	if u == nil {
		return 0
	}
	return u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens
}

// scanInjectShownTranscript reads transcript lines appended at or after
// startOffset within the 4 MiB and 200 ms budgets, checking for compaction
// rows, context-size halving, and pending block tag confirmations.
//
// When allowConfirmAfterLoss is false (normal prompt-to-prompt scan), any
// compaction or context-size halving in the new lines marks dropped=true so
// the caller discards the entire record. When allowConfirmAfterLoss is true
// (first scan adopting a SessionStart prime record from offset 0), tags found
// AFTER the last compaction/halving still confirm the prime block.
func scanInjectShownTranscript(path string, startOffset int64, prevContextSize int, pendingHashes map[string]bool, allowConfirmAfterLoss bool) injectTranscriptScan {
	startTime := injectShownNow()
	if strings.TrimSpace(path) == "" || startOffset < 0 {
		return injectTranscriptScan{dropped: true}
	}
	f, err := os.Open(path) //nolint:gosec // path comes from the Claude Code hook stdin payload
	if err != nil {
		return injectTranscriptScan{dropped: true}
	}
	defer f.Close() //nolint:errcheck // read-only

	st, err := f.Stat()
	if err != nil {
		return injectTranscriptScan{dropped: true}
	}
	fileSize := st.Size()
	if fileSize < startOffset {
		return injectTranscriptScan{dropped: true}
	}
	if fileSize-startOffset > injectShownMaxReadBytes {
		return injectTranscriptScan{dropped: true}
	}
	if startOffset > 0 {
		if _, err := f.Seek(startOffset, io.SeekStart); err != nil {
			return injectTranscriptScan{dropped: true}
		}
	}

	var buf bytes.Buffer
	chunk := make([]byte, 64*1024)
	var totalRead int64
	for {
		if injectShownNow().Sub(startTime) > injectShownMaxReadDuration {
			return injectTranscriptScan{dropped: true}
		}
		n, rerr := f.Read(chunk)
		if n > 0 {
			totalRead += int64(n)
			if totalRead > injectShownMaxReadBytes {
				return injectTranscriptScan{dropped: true}
			}
			buf.Write(chunk[:n])
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return injectTranscriptScan{dropped: true}
		}
	}
	if injectShownNow().Sub(startTime) > injectShownMaxReadDuration {
		return injectTranscriptScan{dropped: true}
	}

	confirmed := make(map[string]bool)
	taggedRows := make(map[string][]string)
	var links []injectTranscriptLink
	peakContext := prevContextSize
	lastContext := prevContextSize
	sawLoss := false

	data := buf.Bytes()
	consumed := 0
	rem := data
	for {
		nl := bytes.IndexByte(rem, '\n')
		if nl < 0 {
			break
		}
		if injectShownNow().Sub(startTime) > injectShownMaxReadDuration {
			return injectTranscriptScan{dropped: true}
		}
		line := bytes.TrimRight(rem[:nl], "\r")
		consumed += nl + 1
		rem = rem[nl+1:]
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var row injectTranscriptRow
		if err := json.Unmarshal(line, &row); err != nil {
			continue
		}
		if row.UUID != "" && !row.IsSidechain {
			links = append(links, injectTranscriptLink{uuid: row.UUID, parent: row.ParentUUID})
		}
		if row.Type == "system" && row.Subtype == "compact_boundary" {
			sawLoss = true
			clear(confirmed)
			peakContext = 0
			lastContext = 0
			if !allowConfirmAfterLoss {
				return injectTranscriptScan{dropped: true, sawLoss: true}
			}
			continue
		}
		if row.IsSidechain {
			continue
		}
		if row.IsCompactSummary {
			if !allowConfirmAfterLoss {
				return injectTranscriptScan{dropped: true, sawLoss: true}
			}
			continue
		}
		if tok := usageContextTokens(row.Message.Usage); tok > 0 {
			if peakContext > 0 && tok*2 <= peakContext {
				sawLoss = true
				clear(confirmed)
				peakContext = tok
				lastContext = tok
				if !allowConfirmAfterLoss {
					return injectTranscriptScan{dropped: true, sawLoss: true}
				}
			} else {
				lastContext = tok
				if tok > peakContext {
					peakContext = tok
				}
			}
		}
		if row.Type != "assistant" && len(pendingHashes) > 0 && bytes.Contains(line, []byte(injectShownTagPrefix)) {
			inRow := make(map[string]bool)
			collectHookTagHashesInRow(&row, pendingHashes, inRow)
			for hash := range inRow {
				if !confirmed[hash] {
					// The first sighting, or the first since a loss of context.
					confirmed[hash] = true
					taggedRows[hash] = nil
				}
				if row.UUID != "" {
					taggedRows[hash] = append(taggedRows[hash], row.UUID)
				}
			}
		}
	}

	if injectShownNow().Sub(startTime) > injectShownMaxReadDuration {
		return injectTranscriptScan{dropped: true}
	}
	return injectTranscriptScan{
		dropped:         false,
		sawLoss:         sawLoss,
		nextOffset:      startOffset + int64(consumed),
		lastContextSize: lastContext,
		confirmedHashes: confirmed,
		taggedRows:      taggedRows,
		links:           links,
	}
}

// seedInjectTranscriptBaseline captures the current transcript EOF offset and
// latest post-compaction non-sidechain context size for a freshly created or
// reset shown record. Bounded by injectShownMaxReadBytes and
// injectShownMaxReadDuration; fails open to offset=st.Size() (or 0) and
// contextSize=0.
func seedInjectTranscriptBaseline(path string) (offset int64, contextSize int) {
	if strings.TrimSpace(path) == "" {
		return 0, 0
	}
	startTime := injectShownNow()
	f, err := os.Open(path) //nolint:gosec // path comes from the Claude Code hook stdin payload
	if err != nil {
		return 0, 0
	}
	defer f.Close() //nolint:errcheck // read-only

	st, err := f.Stat()
	if err != nil {
		return 0, 0
	}
	fileSize := st.Size()
	if fileSize <= 0 {
		return 0, 0
	}

	readStart := int64(0)
	skipFirstPartial := false
	if fileSize > injectShownMaxReadBytes {
		readStart = fileSize - injectShownMaxReadBytes
		skipFirstPartial = true
		if _, err := f.Seek(readStart, io.SeekStart); err != nil {
			return fileSize, 0
		}
	}

	var buf bytes.Buffer
	chunk := make([]byte, 64*1024)
	var totalRead int64
	for {
		if injectShownNow().Sub(startTime) > injectShownMaxReadDuration {
			return fileSize, 0
		}
		n, rerr := f.Read(chunk)
		if n > 0 {
			if totalRead+int64(n) > injectShownMaxReadBytes {
				return fileSize, 0
			}
			totalRead += int64(n)
			buf.Write(chunk[:n])
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return fileSize, 0
		}
	}

	rem := buf.Bytes()
	consumed := 0
	if skipFirstPartial {
		nl := bytes.IndexByte(rem, '\n')
		if nl < 0 {
			return fileSize, 0
		}
		consumed += nl + 1
		rem = rem[nl+1:]
	}

	lastContext := 0
	for {
		nl := bytes.IndexByte(rem, '\n')
		if nl < 0 {
			break
		}
		if injectShownNow().Sub(startTime) > injectShownMaxReadDuration {
			return readStart + int64(consumed), 0
		}
		line := bytes.TrimRight(rem[:nl], "\r")
		consumed += nl + 1
		rem = rem[nl+1:]
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var row injectTranscriptRow
		if err := json.Unmarshal(line, &row); err != nil {
			continue
		}
		if row.Type == "system" && row.Subtype == "compact_boundary" {
			lastContext = 0
			continue
		}
		if row.IsSidechain {
			continue
		}
		if tok := usageContextTokens(row.Message.Usage); tok > 0 {
			lastContext = tok
		}
	}
	return readStart + int64(consumed), lastContext
}

// resolveInjectShownSessionContext checks whether hook_text="new" is active for
// the current Claude Code session. When disabled, non-Claude, or on any config
// resolution error, ok is false and callers emit today's default output.
func resolveInjectShownSessionContext(explicitCityPath, fallbackSessionKey string) (injectShownSessionContext, bool) {
	cityPath := injectShownCityPath(explicitCityPath)
	if cityPath == "" {
		return injectShownSessionContext{}, false
	}
	cfg, err := loadCityConfigWithoutBuiltinPackRefresh(cityPath, io.Discard)
	if err != nil || cfg == nil {
		return injectShownSessionContext{}, false
	}
	if !config.HookTextEnabled(cfg.AgentDefaults.HookText, os.Getenv(config.HookTextEnvVar)) {
		return injectShownSessionContext{}, false
	}
	return resolveClaudeHookSession(cityPath, cfg, fallbackSessionKey)
}

// resolveClaudeHookSession describes the session this hook runs in, whatever
// hook_text says. ok is false when its provider is not of the Claude family.
// cfg may be nil, and the provider is then judged by its name alone.
func resolveClaudeHookSession(cityPath string, cfg *config.City, fallbackSessionKey string) (injectShownSessionContext, bool) {
	ctx := injectShownSessionContext{
		cityPath:   cityPath,
		cfg:        cfg,
		sessionKey: injectShownSessionKey(fallbackSessionKey, os.Getenv),
	}

	var beadProvider, beadTemplate string
	if seat, err := readOwnSeat(cityPath); err == nil {
		defer seat.release()
		ctx.continuationEpoch = strings.TrimSpace(seat.info.ContinuationEpoch)
		beadProvider = strings.TrimSpace(seat.info.Provider)
		beadTemplate = strings.TrimSpace(seat.info.Template)
	}

	var providers map[string]config.ProviderSpec
	if cfg != nil {
		providers = cfg.Providers
	}
	ctx.provider = resolveInjectShownProvider(cfg, beadProvider, beadTemplate)
	if config.BuiltinFamily(ctx.provider, providers) != "claude" {
		return injectShownSessionContext{}, false
	}
	return ctx, true
}

func resolveInjectShownProvider(cfg *config.City, beadProvider, beadTemplate string) string {
	if p := strings.TrimSpace(os.Getenv("GC_PROVIDER")); p != "" {
		return p
	}
	if beadProvider != "" {
		return beadProvider
	}
	if cfg != nil {
		for _, candidate := range []string{beadTemplate, os.Getenv("GC_TEMPLATE"), os.Getenv("GC_AGENT"), os.Getenv("GC_ALIAS")} {
			candidate = strings.TrimSpace(candidate)
			if candidate == "" {
				continue
			}
			for _, a := range cfg.Agents {
				if a.QualifiedName() == candidate || a.Name == candidate {
					if p := strings.TrimSpace(a.Provider); p != "" {
						return p
					}
				}
			}
		}
		if p := strings.TrimSpace(cfg.AgentDefaults.Provider); p != "" {
			return p
		}
		if p := strings.TrimSpace(cfg.Workspace.Provider); p != "" {
			return p
		}
	}
	return ""
}

// firstMailPreviews returns the messages a plain unread block previews.
func firstMailPreviews(ordered []mail.Message) []mail.Message {
	return ordered[:min(len(ordered), mailInjectMaxMessages)]
}

// prepareMailCheckInjection computes the stdout text, the exact previewed
// messages to hand to archiveInjectedAutoHandoffMessages, and an optional
// post-write callback for `gc mail check --inject`.
func prepareMailCheckInjection(target resolvedMailTarget, hookFormat string, messages []mail.Message) (string, []mail.Message, func()) {
	sorted := orderMailForPrompt(messages)
	defaultReturn := func() (string, []mail.Message, func()) {
		if len(sorted) == 0 {
			return "", nil, nil
		}
		// The block formatInjectOutput writes, over the order chosen above.
		previews := firstMailPreviews(sorted)
		return formatInjectMailBlock(len(sorted), previews, true, ""), previews, nil
	}

	// Claude Code UserPromptSubmit hooks use plain text (empty hookFormat).
	if strings.TrimSpace(hookFormat) != "" {
		return defaultReturn()
	}

	sctx, enabled := resolveInjectShownSessionContext("", target.display)
	if !enabled {
		return defaultReturn()
	}

	// If inbox is empty and there is no existing mail record to prune/update,
	// return immediately without touching stdin or disk.
	rec, recordExisted, recordValid := loadInjectShownMailRecord(sctx.cityPath, sctx.sessionKey)
	if len(messages) == 0 && !recordExisted {
		return "", nil, nil
	}

	var stdinIn hookStdinInput
	if raw := hookInput(); len(raw) > 0 {
		_ = json.Unmarshal(raw, &stdinIn)
	}
	hookSessionID := strings.TrimSpace(stdinIn.SessionID)
	transcriptPath := strings.TrimSpace(stdinIn.TranscriptPath)
	convKey := wispStepConversationKey(sctx.continuationEpoch, hookSessionID)
	contextLostCount, contextLostOK := readInjectContextLostCount(sctx.cityPath, sctx.sessionKey)
	now := injectShownNow()

	unreadSet := make(map[string]bool, len(sorted))
	unreadIDs := make([]string, 0, len(sorted))
	for _, m := range sorted {
		unreadSet[m.ID] = true
		unreadIDs = append(unreadIDs, m.ID)
	}

	dropped := !recordValid ||
		convKey == "" ||
		!contextLostOK ||
		transcriptPath == "" ||
		rec.ConversationKey != convKey ||
		rec.ContextLostCount != contextLostCount ||
		(rec.TranscriptPath != "" && rec.TranscriptPath != transcriptPath) ||
		injectShownRecordExpired(rec, now)

	if !dropped {
		// Drop any stale pending entries older than the confirmation TTL.
		rec.Pending = filterFreshPending(rec.Pending, now)
		pendingHashes := make(map[string]bool, len(rec.Pending))
		for _, p := range rec.Pending {
			if p.TagHash != "" {
				pendingHashes[p.TagHash] = true
			}
		}
		// Prime SessionStart seeds TranscriptPath="" at offset 0.
		allowAfterLoss := rec.TranscriptPath == "" && !rec.HasConfirmed
		scan := scanInjectShownTranscript(transcriptPath, rec.ReadOffset, rec.LastContextSize, pendingHashes, allowAfterLoss)
		if scan.dropped {
			dropped = true
		} else {
			rec.TranscriptPath = transcriptPath
			rec.ReadOffset = scan.nextOffset
			if scan.lastContextSize > 0 || scan.sawLoss {
				rec.LastContextSize = scan.lastContextSize
			}
			applyConfirmedPendingBlocks(rec, scan.confirmedHashes, now)
		}
	}

	if dropped {
		offset, contextSize := seedInjectTranscriptBaseline(transcriptPath)
		rec = &injectShownMailRecord{
			Version:          injectShownRecordVersion,
			ConversationKey:  convKey,
			ContextLostCount: contextLostCount,
			TranscriptPath:   transcriptPath,
			ReadOffset:       offset,
			LastContextSize:  contextSize,
		}
	}

	// Rule: drop any mail that is no longer unread from the shown and baseline sets.
	pruneReadMailsFromRecord(rec, unreadSet)

	if len(sorted) == 0 {
		if convKey != "" && contextLostOK && sctx.sessionKey != "" {
			saveInjectShownMailRecord(sctx.cityPath, sctx.sessionKey, rec)
		}
		return "", nil, nil
	}

	previews, isFullPrefix := selectMailInjectPreviews(sorted, rec)
	if len(previews) == 0 {
		if convKey != "" && contextLostOK && sctx.sessionKey != "" {
			saveInjectShownMailRecord(sctx.cityPath, sctx.sessionKey, rec)
		}
		// Every unread mail is already shown or in the baseline: keep the
		// count in view without repeating any preview. The line carries no
		// tag, so it adds no pending entry and archives nothing.
		return formatInjectMailCountLine(len(sorted)), nil, nil
	}

	tag, tagHash, ok := newInjectHookTag()
	if !ok {
		// Entropy failure: degrade safely to untagged default block.
		return defaultReturn()
	}
	out := formatInjectMailBlock(len(sorted), previews, isFullPrefix, tag)

	previewIDs := make([]string, 0, len(previews))
	for _, m := range previews {
		previewIDs = append(previewIDs, m.ID)
	}
	isInitial := !rec.HasConfirmed
	var afterWrite func()
	if convKey != "" && contextLostOK && sctx.sessionKey != "" {
		recToSave := rec
		cityPath := sctx.cityPath
		sessionKey := sctx.sessionKey
		afterWrite = func() {
			recToSave.Pending = append(recToSave.Pending, injectShownPending{
				TagHash:    tagHash,
				PreviewIDs: previewIDs,
				UnreadIDs:  unreadIDs,
				IsInitial:  isInitial,
				SentAt:     injectShownNow().UTC(),
			})
			saveInjectShownMailRecord(cityPath, sessionKey, recToSave)
		}
	}
	return out, previews, afterWrite
}

// preparePrimeUnreadMailInjection formats the ordinary unread-mail block for
// SessionStart (`gc prime --hook`). When hook_text="new" is active on a Claude
// Code session, it appends a fresh trailing tag and (when recordPending is
// true) returns an afterDelivery callback that seeds .mail.json so the first
// UserPromptSubmit can confirm it from the transcript and suppress a repeat.
func preparePrimeUnreadMailInjection(cityPath string, hookContext primeHookContext, messages []mail.Message, recordPending bool) primeHookContextInjection {
	if len(messages) == 0 {
		return primeHookContextInjection{}
	}
	sctx, enabled := resolveInjectShownSessionContext(cityPath, "")
	if !enabled {
		return primeHookContextInjection{text: formatInjectOutput(messages)}
	}

	sorted := sortMailByPriority(messages)
	previews := firstMailPreviews(sorted)

	tag, tagHash, ok := newInjectHookTag()
	if !ok {
		return primeHookContextInjection{text: formatInjectOutput(messages)}
	}
	text := formatInjectMailBlock(len(sorted), previews, true, tag)

	convKey := wispStepConversationKey(sctx.continuationEpoch, hookContext.ProviderSessionID)
	contextLostCount, contextLostOK := readInjectContextLostCount(sctx.cityPath, sctx.sessionKey)
	if !recordPending || convKey == "" || !contextLostOK || sctx.sessionKey == "" {
		return primeHookContextInjection{text: text}
	}

	previewIDs := make([]string, 0, len(previews))
	for _, m := range previews {
		previewIDs = append(previewIDs, m.ID)
	}
	unreadIDs := make([]string, 0, len(sorted))
	for _, m := range sorted {
		unreadIDs = append(unreadIDs, m.ID)
	}
	rec := &injectShownMailRecord{
		Version:          injectShownRecordVersion,
		ConversationKey:  convKey,
		ContextLostCount: contextLostCount,
		TranscriptPath:   "",
		ReadOffset:       0,
		Pending: []injectShownPending{
			{
				TagHash:    tagHash,
				PreviewIDs: previewIDs,
				UnreadIDs:  unreadIDs,
				IsInitial:  true,
				SentAt:     injectShownNow().UTC(),
			},
		},
	}
	saveCity := sctx.cityPath
	saveKey := sctx.sessionKey
	return primeHookContextInjection{
		text: text,
		afterDelivery: func() {
			saveInjectShownMailRecord(saveCity, saveKey, rec)
		},
	}
}

func chainHookAfterDelivery(first, second func()) func() {
	if first == nil {
		return second
	}
	if second == nil {
		return first
	}
	return func() {
		first()
		second()
	}
}

func injectShownRecordExpired(rec *injectShownMailRecord, now time.Time) bool {
	if rec == nil {
		return true
	}
	if !rec.ConfirmedAt.IsZero() && now.Sub(rec.ConfirmedAt) > injectShownConfirmTTL {
		return true
	}
	for _, ts := range rec.Shown {
		if ts.IsZero() || now.Sub(ts) > injectShownConfirmTTL {
			return true
		}
	}
	return false
}

func filterFreshPending(pending []injectShownPending, now time.Time) []injectShownPending {
	if len(pending) == 0 {
		return nil
	}
	kept := make([]injectShownPending, 0, len(pending))
	for _, p := range pending {
		if p.TagHash == "" {
			continue
		}
		if !p.SentAt.IsZero() && now.Sub(p.SentAt) > injectShownConfirmTTL {
			continue
		}
		kept = append(kept, p)
	}
	return kept
}

func applyConfirmedPendingBlocks(rec *injectShownMailRecord, confirmedHashes map[string]bool, now time.Time) {
	if rec == nil || len(confirmedHashes) == 0 || len(rec.Pending) == 0 {
		return
	}
	lastConfirmedIdx := -1
	for i, p := range rec.Pending {
		if !confirmedHashes[p.TagHash] {
			continue
		}
		lastConfirmedIdx = i
		if rec.Shown == nil {
			rec.Shown = make(map[string]time.Time)
		}
		if rec.BaselineIDs == nil {
			rec.BaselineIDs = make(map[string]bool)
		}
		for _, id := range p.PreviewIDs {
			rec.Shown[id] = now.UTC()
		}
		if !rec.HasConfirmed {
			// First confirmed block after session start or context loss: record
			// the entire unread set as baseline so counted-only backlog items
			// do not flood subsequent prompts as "new arrivals", while still
			// remaining absent from Shown so promoting into top 3 shows them.
			for _, id := range p.UnreadIDs {
				rec.BaselineIDs[id] = true
			}
			rec.HasConfirmed = true
		} else {
			// Subsequent delta blocks advance baseline only for previews
			// actually shown; overflow new arrivals (e.g. 4th new mail) stay
			// outside BaselineIDs so the next prompt surfaces them.
			for _, id := range p.PreviewIDs {
				rec.BaselineIDs[id] = true
			}
		}
		rec.ConfirmedAt = now.UTC()
	}
	if lastConfirmedIdx >= 0 {
		if lastConfirmedIdx+1 < len(rec.Pending) {
			rec.Pending = append([]injectShownPending(nil), rec.Pending[lastConfirmedIdx+1:]...)
		} else {
			rec.Pending = nil
		}
	}
}

func pruneReadMailsFromRecord(rec *injectShownMailRecord, unreadSet map[string]bool) {
	if rec == nil {
		return
	}
	for id := range rec.Shown {
		if !unreadSet[id] {
			delete(rec.Shown, id)
		}
	}
	for id := range rec.BaselineIDs {
		if !unreadSet[id] {
			delete(rec.BaselineIDs, id)
		}
	}
}

// selectMailInjectPreviews implements Rules 2 and 3:
// today's top 3 previews, plus up to 3 mails that arrived since the last
// confirmed block, minus any mail already confirmed shown.
func selectMailInjectPreviews(sorted []mail.Message, rec *injectShownMailRecord) ([]mail.Message, bool) {
	if len(sorted) == 0 {
		return nil, false
	}
	todayLimit := len(sorted)
	if todayLimit > mailInjectMaxMessages {
		todayLimit = mailInjectMaxMessages
	}

	selected := make(map[string]bool, mailInjectMaxMessages*2)
	for i := 0; i < todayLimit; i++ {
		selected[sorted[i].ID] = true
	}

	if rec != nil && rec.HasConfirmed {
		arrivals := 0
		for _, m := range sorted {
			if rec.BaselineIDs[m.ID] || isInjectMailShown(rec, m.ID) {
				continue
			}
			selected[m.ID] = true
			arrivals++
			if arrivals >= mailInjectMaxMessages {
				break
			}
		}
	}

	previews := make([]mail.Message, 0, len(selected))
	for _, m := range sorted {
		if !selected[m.ID] || isInjectMailShown(rec, m.ID) {
			continue
		}
		previews = append(previews, m)
	}
	if len(previews) == 0 {
		return nil, false
	}

	isFullPrefix := len(previews) == todayLimit
	if isFullPrefix {
		for i := 0; i < todayLimit; i++ {
			if previews[i].ID != sorted[i].ID {
				isFullPrefix = false
				break
			}
		}
	}
	return previews, isFullPrefix
}

func isInjectMailShown(rec *injectShownMailRecord, id string) bool {
	if rec == nil || len(rec.Shown) == 0 {
		return false
	}
	_, ok := rec.Shown[id]
	return ok
}

// formatInjectMailCountLine is the short reminder a hook_text="new" prompt
// writes when unread mail exists but none of it is new since the last
// confirmed block.
func formatInjectMailCountLine(totalUnread int) string {
	return fmt.Sprintf("<system-reminder>\nYou have %d unread message(s), none new since the last reminder; run 'gc mail inbox' to list them.\n</system-reminder>\n", totalUnread)
}

func formatInjectMailBlock(totalUnread int, previews []mail.Message, isFullPrefix bool, tag string) string {
	var sb strings.Builder
	sb.WriteString("<system-reminder>\n")
	fmt.Fprintf(&sb, "You have %d unread message(s).\n\n", totalUnread)
	if len(previews) < totalUnread {
		if isFullPrefix {
			fmt.Fprintf(&sb, "Showing the first %d message(s) here; run 'gc mail inbox' for the full list.\n\n", len(previews))
		} else {
			fmt.Fprintf(&sb, "Showing %d new unread message(s) here; run 'gc mail inbox' for the full list.\n\n", len(previews))
		}
	}
	for _, m := range previews {
		writeInjectMailPreviewLine(&sb, m)
	}
	sb.WriteString("\nRun 'gc mail read <id>' for full details, or 'gc mail inbox' to see all.\n")
	sb.WriteString("</system-reminder>\n")
	if tag != "" {
		sb.WriteString(tag)
		sb.WriteByte('\n')
	}
	return sb.String()
}

func writeInjectMailPreviewLine(sb *strings.Builder, m mail.Message) {
	from := extmsg.SanitizeForSystemReminder(m.From)
	rawSubject, subjectTruncated := mailInjectSubjectPreview(m.Subject)
	subject := extmsg.SanitizeForSystemReminder(rawSubject)
	rawBody, bodyTruncated := mailInjectBodyPreview(m.Body)
	body := extmsg.SanitizeForSystemReminder(rawBody)
	if body == "" {
		body, bodyTruncated = subject, subjectTruncated
	}
	if subject != "" && subject != body {
		fmt.Fprintf(sb, "- %s from %s [%s", m.ID, from, subject)
		if subjectTruncated {
			sb.WriteString(" ... [subject truncated]")
		}
		fmt.Fprintf(sb, "]: %s", body)
	} else {
		fmt.Fprintf(sb, "- %s from %s: %s", m.ID, from, body)
	}
	if bodyTruncated {
		sb.WriteString(" ... [preview truncated]")
	}
	sb.WriteByte('\n')
}
