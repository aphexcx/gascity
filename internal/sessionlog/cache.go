package sessionlog

import (
	"bufio"
	"bytes"
	"container/list"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// maxParseLineBytes matches parseFileDetailed's historical 50 MiB limit for
	// oversized tool-result JSONL entries.
	maxParseLineBytes = 50 * 1024 * 1024

	// transcriptCacheMaxEntries bounds the number of cached JSONL transcripts
	// held in memory simultaneously.
	transcriptCacheMaxEntries = 16

	// Budget for estimated retained heap across all cached transcripts.
	transcriptCacheMaxBytes = 192 * 1024 * 1024

	// sampleBytes is the byte length sampled at offset 0 and at resumeOffset to
	// detect in-place rewrites even on coarse-mtime filesystems.
	sampleBytes = 64
)

type fileSample struct {
	n   int
	buf [sampleBytes]byte
}

func (s fileSample) equal(other fileSample) bool {
	return s.n == other.n && bytes.Equal(s.buf[:s.n], other.buf[:other.n])
}

func readSampleAt(f *os.File, offset int64, length int) (fileSample, error) {
	if length <= 0 {
		return fileSample{}, nil
	}
	if length > sampleBytes {
		length = sampleBytes
	}
	var out fileSample
	n, err := f.ReadAt(out.buf[:length], offset)
	if err != nil && !errors.Is(err, io.EOF) {
		return fileSample{}, err
	}
	out.n = n
	return out, nil
}

// cachedTranscript holds parsed JSONL entries and incrementally maintained DAG
// state for a single transcript file. All fields are guarded by its owning
// cacheSlot.mu.
type cachedTranscript struct {
	id          fileIdentity
	size        int64
	modTimeNano int64

	// headSample is the first <=64 bytes of the file.
	// tailSample is the <=64 bytes ending at resumeOffset.
	// endSample is the <=64 bytes ending at size (for exact unchanged hits).
	headSample fileSample
	tailSample fileSample
	endSample  fileSample

	// resumeOffset is the byte offset right after the last '\n'-terminated line.
	// Any trailing unterminated line at EOF is included in entries/diagnostics,
	// while resumeOffset stays before it so a later flush cleanly re-parses it.
	resumeOffset         int64
	stableEntryCount     int
	stableMalformedCount int
	stableLastMalformed  bool

	entries     []*Entry
	diagnostics SessionDiagnostics

	// Cached DAG state built from entries.
	dagBuilt       bool
	activeBranch   []*Entry
	displayBranch  []*Entry
	orphaned       map[string]bool
	hasBranches    bool
	knownIDs       map[string]bool // both present nodes and referenced parents
	allToolResults map[string]bool
	tipUUID        string
	tipTimestamp   time.Time
}

type cacheSlot struct {
	mu   sync.RWMutex
	path string
	cur  *cachedTranscript
	elem *list.Element
	// accountedSize is the byte size currently reflected in transcriptCache.totalBytes.
	// Guarded by transcriptCache.mu.
	accountedSize int64
}

type transcriptCache struct {
	mu         sync.Mutex
	slots      map[string]*cacheSlot
	loading    map[string]*cacheSlot // concurrent first reads share a scan outside the LRU
	lru        *list.List
	totalBytes int64

	// Counters for test observability (atomic so reads require no locks).
	hits             atomic.Int64
	incrementalReads atomic.Int64
	fullReads        atomic.Int64
	bytesRead        atomic.Int64
}

func newTranscriptCache() *transcriptCache {
	return &transcriptCache{
		slots:   make(map[string]*cacheSlot),
		loading: make(map[string]*cacheSlot),
		lru:     list.New(),
	}
}

var defaultTranscriptCache = newTranscriptCache()

type transcriptCacheStats struct {
	Hits             int64
	IncrementalReads int64
	FullReads        int64
	BytesRead        int64
}

func resetTranscriptCacheForTest() {
	defaultTranscriptCache.reset()
}

func snapshotTranscriptCacheStatsForTest() transcriptCacheStats {
	return transcriptCacheStats{
		Hits:             defaultTranscriptCache.hits.Load(),
		IncrementalReads: defaultTranscriptCache.incrementalReads.Load(),
		FullReads:        defaultTranscriptCache.fullReads.Load(),
		BytesRead:        defaultTranscriptCache.bytesRead.Load(),
	}
}

func (c *transcriptCache) reset() {
	c.mu.Lock()
	c.slots = make(map[string]*cacheSlot)
	c.loading = make(map[string]*cacheSlot)
	c.lru = list.New()
	c.totalBytes = 0
	c.mu.Unlock()
	c.hits.Store(0)
	c.incrementalReads.Store(0)
	c.fullReads.Store(0)
	c.bytesRead.Store(0)
}

func (c *transcriptCache) getOrCreateSlot(cleanPath string) *cacheSlot {
	c.mu.Lock()
	defer c.mu.Unlock()
	if slot, ok := c.slots[cleanPath]; ok {
		if slot.elem != nil {
			c.lru.MoveToFront(slot.elem)
		}
		return slot
	}
	if slot := c.loading[cleanPath]; slot != nil {
		return slot
	}
	slot := &cacheSlot{path: cleanPath}
	c.loading[cleanPath] = slot
	return slot
}

// finishRefresh runs with slot.mu held. Only a successful, in-budget scan
// can displace another transcript. Transient errors preserve the old view.
func (c *transcriptCache) finishRefresh(slot *cacheSlot, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	loading := c.loading[slot.path] == slot
	if loading {
		delete(c.loading, slot.path)
	} else if c.slots[slot.path] != slot {
		return // evicted or reset during the scan
	}
	if err != nil {
		// The old snapshot cannot serve a file with an overlong line.
		if !loading && errors.Is(err, bufio.ErrTooLong) {
			c.removeLocked(slot)
		}
		return
	}
	newSize := slot.cur.estimatedHeap()
	if newSize > transcriptCacheMaxBytes {
		if !loading {
			c.removeLocked(slot)
		}
		return
	}
	if loading {
		slot.elem = c.lru.PushFront(slot)
		c.slots[slot.path] = slot
	}
	c.totalBytes += newSize - slot.accountedSize
	slot.accountedSize = newSize
	if slot.elem != nil {
		c.lru.MoveToFront(slot.elem)
	}
	c.evictLocked()
}

// evictPath drops both pending and admitted snapshots when a read bypasses finishRefresh.
func (c *transcriptCache) evictPath(cleanPath string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.loading, cleanPath)
	if slot := c.slots[cleanPath]; slot != nil {
		c.removeLocked(slot)
	}
}

func (c *transcriptCache) removeLocked(slot *cacheSlot) {
	c.lru.Remove(slot.elem)
	slot.elem = nil
	delete(c.slots, slot.path)
	c.totalBytes -= slot.accountedSize
	slot.accountedSize = 0
}

func (c *transcriptCache) evictLocked() {
	for len(c.slots) > transcriptCacheMaxEntries || c.totalBytes > transcriptCacheMaxBytes {
		c.removeLocked(c.lru.Back().Value.(*cacheSlot))
	}
}

func (ct *cachedTranscript) estimatedHeap() int64 {
	// Raw and Message hold most bytes twice. A 20 MiB transcript with
	// 2 KiB turns retained 2.32x its size. Round up and also account for
	// the entries and branch indexes of transcripts with many short lines.
	return max(3*ct.size, 2*ct.size+int64(len(ct.entries))*768)
}

func cacheableTranscript(info os.FileInfo) bool {
	return info.Mode().IsRegular() && info.Size() <= transcriptCacheMaxBytes/3
}

func (c *transcriptCache) readSession(path string, raw bool, tailCompactions int, beforeMessageID, afterMessageID string) (*Session, error) {
	sess, err := c.readView(path, raw, tailCompactions, beforeMessageID, afterMessageID)
	if err != nil {
		return nil, err
	}
	sess.Messages = cloneEntries(sess.Messages)
	return sess, nil
}

// readView snapshots the branch under the slot lock. Entries are immutable
// in the cache and must be copied before they leave this package.
func (c *transcriptCache) readView(path string, raw bool, tailCompactions int, beforeMessageID, afterMessageID string) (*Session, error) {
	cleanPath := filepath.Clean(path)

	f, err := os.Open(cleanPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			c.evictPath(cleanPath)
		}
		return nil, fmt.Errorf("opening session file: %w", err)
	}
	defer f.Close() //nolint:errcheck // read-only file

	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat session file: %w", err)
	}
	id := fileIdentityFromInfo(info)
	size := info.Size()
	modNano := info.ModTime().UnixNano()
	if !cacheableTranscript(info) {
		c.evictPath(cleanPath)
		cur, err := c.parseTranscript(f, id, size, modNano, true)
		if err != nil {
			return nil, err
		}
		return buildSessionView(cleanPath, cur, raw, tailCompactions, beforeMessageID, afterMessageID), nil
	}
	slot := c.getOrCreateSlot(cleanPath)

	// Fast path: unchanged file under read lock.
	slot.mu.RLock()
	if cur := slot.cur; cur != nil && cur.dagBuilt && matchesUnchanged(f, cur, id, size, modNano) {
		c.hits.Add(1)
		sess := buildSessionView(cleanPath, cur, raw, tailCompactions, beforeMessageID, afterMessageID)
		slot.mu.RUnlock()
		return sess, nil
	}
	slot.mu.RUnlock()

	// Slow path: acquire exclusive slot lock and re-check.
	slot.mu.Lock()
	if cur := slot.cur; cur != nil && matchesUnchanged(f, cur, id, size, modNano) {
		if !cur.dagBuilt {
			cur.rebuildDAG()
		}
		c.hits.Add(1)
		sess := buildSessionView(cleanPath, cur, raw, tailCompactions, beforeMessageID, afterMessageID)
		slot.mu.Unlock()
		return sess, nil
	}

	err = c.refreshSlotLocked(slot, f, id, size, modNano, true)
	c.finishRefresh(slot, err)
	if err != nil {
		slot.mu.Unlock()
		return nil, err
	}
	sess := buildSessionView(cleanPath, slot.cur, raw, tailCompactions, beforeMessageID, afterMessageID)
	slot.mu.Unlock()

	return sess, nil
}

// readEntries returns the raw parsed Entry slice and diagnostics for path using
// the same incremental offset cache.
func (c *transcriptCache) readEntries(path string) ([]*Entry, SessionDiagnostics, error) {
	cleanPath := filepath.Clean(path)

	f, err := os.Open(cleanPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			c.evictPath(cleanPath)
		}
		return nil, SessionDiagnostics{}, fmt.Errorf("opening session file: %w", err)
	}
	defer f.Close() //nolint:errcheck // read-only file

	info, err := f.Stat()
	if err != nil {
		return nil, SessionDiagnostics{}, fmt.Errorf("stat session file: %w", err)
	}
	id := fileIdentityFromInfo(info)
	size := info.Size()
	modNano := info.ModTime().UnixNano()
	if !cacheableTranscript(info) {
		c.evictPath(cleanPath)
		cur, err := c.parseTranscript(f, id, size, modNano, false)
		if err != nil {
			return nil, SessionDiagnostics{}, err
		}
		return cur.entries, cur.diagnostics, nil
	}
	slot := c.getOrCreateSlot(cleanPath)

	slot.mu.RLock()
	if cur := slot.cur; cur != nil && matchesUnchanged(f, cur, id, size, modNano) {
		c.hits.Add(1)
		entries := cloneEntries(cur.entries)
		diag := cur.diagnostics
		slot.mu.RUnlock()
		return entries, diag, nil
	}
	slot.mu.RUnlock()

	slot.mu.Lock()
	if cur := slot.cur; cur != nil && matchesUnchanged(f, cur, id, size, modNano) {
		c.hits.Add(1)
		entries := cloneEntries(cur.entries)
		diag := cur.diagnostics
		slot.mu.Unlock()
		return entries, diag, nil
	}

	err = c.refreshSlotLocked(slot, f, id, size, modNano, false)
	c.finishRefresh(slot, err)
	if err != nil {
		slot.mu.Unlock()
		return nil, SessionDiagnostics{}, err
	}
	entries := cloneEntries(slot.cur.entries)
	diag := slot.cur.diagnostics
	slot.mu.Unlock()

	return entries, diag, nil
}

// Claude Code appends to transcripts. Sampling cannot detect an interior
// rewrite outside the samples if the writer restores size and mtime, or
// if it appends before the next read and the resume samples still match.
func matchesUnchanged(f *os.File, cur *cachedTranscript, id fileIdentity, size, modNano int64) bool {
	if !cur.id.hasID || !id.hasID || cur.id.dev != id.dev || cur.id.ino != id.ino {
		return false
	}
	if cur.size != size || cur.modTimeNano != modNano {
		return false
	}
	if size == 0 {
		return true
	}
	headLen := min(int(size), sampleBytes)
	head, err := readSampleAt(f, 0, headLen)
	if err != nil || !head.equal(cur.headSample) {
		return false
	}
	endLen := min(int(size), sampleBytes)
	end, err := readSampleAt(f, size-int64(endLen), endLen)
	if err != nil || !end.equal(cur.endSample) {
		return false
	}
	return true
}

func canIncrementalAppend(f *os.File, cur *cachedTranscript, id fileIdentity, size int64) bool {
	if cur == nil || !cur.id.hasID || !id.hasID || cur.id.dev != id.dev || cur.id.ino != id.ino {
		return false
	}
	if cur.resumeOffset <= 0 || size <= cur.size {
		return false
	}
	headLen := min(int(cur.resumeOffset), sampleBytes)
	if cur.headSample.n < headLen {
		return false
	}
	head, err := readSampleAt(f, 0, headLen)
	if err != nil || head.n != headLen || !bytes.Equal(head.buf[:headLen], cur.headSample.buf[:headLen]) {
		return false
	}
	tailLen := min(int(cur.resumeOffset), sampleBytes)
	tail, err := readSampleAt(f, cur.resumeOffset-int64(tailLen), tailLen)
	if err != nil || !tail.equal(cur.tailSample) {
		return false
	}
	return true
}

func (c *transcriptCache) refreshSlotLocked(slot *cacheSlot, f *os.File, id fileIdentity, statSize, modNano int64, needDAG bool) error {
	cur := slot.cur
	if canIncrementalAppend(f, cur, id, statSize) {
		delta, err := parseJSONLFromOffset(f, cur.resumeOffset, statSize-cur.resumeOffset)
		if err != nil {
			return err
		}
		c.incrementalReads.Add(1)
		c.bytesRead.Add(delta.bytesConsumed)

		finalSize := cur.resumeOffset + delta.bytesConsumed
		hadUnterminatedTail := cur.stableEntryCount != len(cur.entries)
		cur.entries = append(cur.entries[:cur.stableEntryCount], delta.entries...)

		newStableCount := cur.stableEntryCount + delta.completeEntryCount
		newResumeOffset := cur.resumeOffset + delta.completeOffset
		newStableMalformed := cur.stableMalformedCount + delta.completeMalformedCount
		newStableLastMalformed := cur.stableLastMalformed
		if delta.completeSawNonEmpty {
			newStableLastMalformed = delta.completeLastMalformed
		}

		totalMalformed := cur.stableMalformedCount + delta.totalMalformedCount
		lastMalformed := cur.stableLastMalformed
		if delta.sawNonEmpty {
			lastMalformed = delta.lastNonEmptyMalformed
		}
		cur.diagnostics = SessionDiagnostics{
			MalformedLineCount: totalMalformed,
			MalformedTail:      lastMalformed,
		}
		cur.size = finalSize
		cur.modTimeNano = modNano
		if postInfo, err := f.Stat(); err == nil {
			cur.modTimeNano = postInfo.ModTime().UnixNano()
		}
		cur.resumeOffset = newResumeOffset
		cur.stableEntryCount = newStableCount
		cur.stableMalformedCount = newStableMalformed
		cur.stableLastMalformed = newStableLastMalformed
		if cur.headSample.n < sampleBytes {
			if headLen := min(int(cur.size), sampleBytes); headLen > 0 {
				if hs, err := readSampleAt(f, 0, headLen); err == nil {
					cur.headSample = hs
				}
			}
		}
		if tailLen := min(int(cur.resumeOffset), sampleBytes); tailLen > 0 {
			if ts, err := readSampleAt(f, cur.resumeOffset-int64(tailLen), tailLen); err == nil {
				cur.tailSample = ts
			}
		}
		if endLen := min(int(cur.size), sampleBytes); endLen > 0 {
			if es, err := readSampleAt(f, cur.size-int64(endLen), endLen); err == nil {
				cur.endSample = es
			}
		}

		if needDAG {
			if !cur.dagBuilt || hadUnterminatedTail || !cur.tryIncrementalDAG(delta.entries) {
				cur.rebuildDAG()
			}
		} else {
			cur.dagBuilt = false
		}
		return nil
	}

	next, err := c.parseTranscript(f, id, statSize, modNano, needDAG)
	if err == nil {
		slot.cur = next
	}
	return err
}

func (c *transcriptCache) parseTranscript(f *os.File, id fileIdentity, statSize, modNano int64, needDAG bool) (*cachedTranscript, error) {
	parsed, err := parseJSONLFromOffset(f, 0, statSize)
	if err != nil {
		return nil, err
	}
	c.fullReads.Add(1)
	c.bytesRead.Add(parsed.bytesConsumed)

	finalSize := parsed.bytesConsumed
	finalModNano := modNano
	if postInfo, err := f.Stat(); err == nil {
		finalModNano = postInfo.ModTime().UnixNano()
	}

	next := &cachedTranscript{
		id:                   id,
		size:                 finalSize,
		modTimeNano:          finalModNano,
		resumeOffset:         parsed.completeOffset,
		stableEntryCount:     parsed.completeEntryCount,
		stableMalformedCount: parsed.completeMalformedCount,
		stableLastMalformed:  parsed.completeLastMalformed,
		entries:              parsed.entries,
		diagnostics: SessionDiagnostics{
			MalformedLineCount: parsed.totalMalformedCount,
			MalformedTail:      parsed.lastNonEmptyMalformed,
		},
	}
	if headLen := min(int(finalSize), sampleBytes); headLen > 0 {
		if hs, err := readSampleAt(f, 0, headLen); err == nil {
			next.headSample = hs
		}
	}
	if tailLen := min(int(next.resumeOffset), sampleBytes); tailLen > 0 {
		if ts, err := readSampleAt(f, next.resumeOffset-int64(tailLen), tailLen); err == nil {
			next.tailSample = ts
		}
	}
	if endLen := min(int(finalSize), sampleBytes); endLen > 0 {
		if es, err := readSampleAt(f, finalSize-int64(endLen), endLen); err == nil {
			next.endSample = es
		}
	}
	if needDAG {
		next.rebuildDAG()
	}
	return next, nil
}

type jsonlParseChunk struct {
	entries                []*Entry
	bytesConsumed          int64
	completeOffset         int64
	completeEntryCount     int
	completeMalformedCount int
	completeLastMalformed  bool
	completeSawNonEmpty    bool
	totalMalformedCount    int
	lastNonEmptyMalformed  bool
	sawNonEmpty            bool
}

func parseJSONLFromOffset(f *os.File, startOffset, expectedBytes int64) (jsonlParseChunk, error) {
	if _, err := f.Seek(startOffset, io.SeekStart); err != nil {
		return jsonlParseChunk{}, fmt.Errorf("seeking session file: %w", err)
	}
	bufSize := 64 * 1024
	if expectedBytes > 0 && expectedBytes < 64*1024 {
		bufSize = 4096
	}
	reader := bufio.NewReaderSize(f, bufSize)

	var out jsonlParseChunk
	var offset int64
	for {
		rawLine, err := readBoundedLine(reader, maxParseLineBytes)
		if err != nil && !errors.Is(err, io.EOF) {
			return jsonlParseChunk{}, fmt.Errorf("scanning session file: %w", err)
		}
		if len(rawLine) == 0 && errors.Is(err, io.EOF) {
			break
		}
		offset += int64(len(rawLine))
		hasNewline := len(rawLine) > 0 && rawLine[len(rawLine)-1] == '\n'

		line := rawLine
		if hasNewline {
			line = line[:len(line)-1]
		}
		line = bytes.TrimSuffix(line, []byte{'\r'})

		if len(line) > 0 {
			out.sawNonEmpty = true
			var e Entry
			if jsonErr := json.Unmarshal(line, &e); jsonErr != nil {
				out.totalMalformedCount++
				out.lastNonEmptyMalformed = true
			} else {
				out.lastNonEmptyMalformed = false
				raw := make([]byte, len(line))
				copy(raw, line)
				e.Raw = raw
				out.entries = append(out.entries, &e)
			}
		}

		if hasNewline {
			out.completeOffset = offset
			out.completeEntryCount = len(out.entries)
			out.completeMalformedCount = out.totalMalformedCount
			if out.sawNonEmpty {
				out.completeSawNonEmpty = true
				out.completeLastMalformed = out.lastNonEmptyMalformed
			}
		}

		if errors.Is(err, io.EOF) {
			break
		}
	}
	out.bytesConsumed = offset
	return out, nil
}

// readBoundedLine reads up to and including the next '\n' byte (or EOF),
// returning bufio.ErrTooLong if the line exceeds maxBytes without a newline.
func readBoundedLine(r *bufio.Reader, maxBytes int) ([]byte, error) {
	var full []byte
	for {
		frag, err := r.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			if len(full)+len(frag) > maxBytes {
				return nil, bufio.ErrTooLong
			}
			full = append(full, frag...)
			continue
		}
		if len(full) == 0 {
			if len(frag) > maxBytes {
				return nil, bufio.ErrTooLong
			}
			return frag, err
		}
		if len(full)+len(frag) > maxBytes {
			return nil, bufio.ErrTooLong
		}
		full = append(full, frag...)
		return full, err
	}
}

func (ct *cachedTranscript) rebuildDAG() {
	dag := BuildDag(ct.entries)
	ct.activeBranch = dag.ActiveBranch
	ct.orphaned = dag.OrphanedToolUseIDs
	ct.hasBranches = dag.HasBranches

	display := make([]*Entry, 0, len(dag.ActiveBranch))
	for _, e := range dag.ActiveBranch {
		if displayTypes[e.Type] {
			display = append(display, e)
		}
	}
	ct.displayBranch = display

	// Populate incremental state for future O(delta) linear appends.
	ct.knownIDs = make(map[string]bool, len(ct.entries))
	for _, e := range ct.entries {
		ct.indexIDs(e)
	}
	ct.allToolResults = collectAllToolResultIDs(ct.entries)
	if len(dag.ActiveBranch) > 0 {
		tip := dag.ActiveBranch[len(dag.ActiveBranch)-1]
		ct.tipUUID = tip.UUID
		ct.tipTimestamp = tip.Timestamp
	} else {
		ct.tipUUID = ""
		ct.tipTimestamp = time.Time{}
	}
	ct.dagBuilt = true
}

func (ct *cachedTranscript) indexIDs(e *Entry) {
	ct.knownIDs[e.UUID] = true
	ct.knownIDs[e.ParentUUID] = true
	ct.knownIDs[e.LogicalParentUUID] = true
}

// tryIncrementalDAG extends the cached DAG in O(len(delta)) when every new
// UUID-bearing entry strictly extends the active tip linearly with non-decreasing
// timestamp. Any fork, duplicate UUID, empty-parent compact boundary, or
// out-of-order timestamp returns false so rebuildDAG runs the full resolver.
func (ct *cachedTranscript) tryIncrementalDAG(delta []*Entry) bool {
	if len(delta) == 0 {
		return true
	}
	if ct.tipUUID == "" || ct.knownIDs == nil {
		return false
	}

	// Resolving a forward reference can change an old tip. Index as we
	// go so this also covers references within the delta. On failure the
	// caller rebuilds all indexes from the complete file.
	simTipUUID := ct.tipUUID
	simTipTS := ct.tipTimestamp
	for _, e := range delta {
		if e.UUID != "" && ct.knownIDs[e.UUID] {
			return false
		}
		ct.indexIDs(e)
		if e.UUID == "" {
			continue
		}
		if e.ParentUUID == "" || e.ParentUUID != simTipUUID {
			return false
		}
		if e.Timestamp.Before(simTipTS) {
			return false
		}
		simTipUUID = e.UUID
		simTipTS = e.Timestamp
	}

	if ct.allToolResults == nil {
		ct.allToolResults = make(map[string]bool)
	}
	for _, e := range delta {
		// Record any tool_result IDs from this entry and clear them from orphaned.
		if e.ToolUseID != "" && (e.Type == "result" || e.Type == "tool_result") {
			ct.allToolResults[e.ToolUseID] = true
			delete(ct.orphaned, e.ToolUseID)
		}
		blocks := e.ContentBlocks()
		for _, b := range blocks {
			if b.Type == "tool_result" && b.ToolUseID != "" {
				ct.allToolResults[b.ToolUseID] = true
				delete(ct.orphaned, b.ToolUseID)
			}
		}
		if e.UUID == "" {
			continue
		}
		ct.activeBranch = append(ct.activeBranch, e)
		if displayTypes[e.Type] {
			ct.displayBranch = append(ct.displayBranch, e)
		}
		for _, b := range blocks {
			if b.Type == "tool_use" && b.ID != "" && !ct.allToolResults[b.ID] {
				if ct.orphaned == nil {
					ct.orphaned = make(map[string]bool)
				}
				ct.orphaned[b.ID] = true
			}
		}
		ct.tipUUID = e.UUID
		ct.tipTimestamp = e.Timestamp
	}
	if len(ct.orphaned) == 0 {
		ct.orphaned = nil
	}
	return true
}

func cloneEntries(src []*Entry) []*Entry {
	out := slices.Clone(src)
	for i, e := range src {
		entry := *e
		entry.Raw = bytes.Clone(e.Raw)
		entry.Message = bytes.Clone(e.Message)
		if e.SystemEvent != nil {
			event := *e.SystemEvent
			entry.SystemEvent = &event
		}
		if e.CompactMetadata != nil {
			meta := *e.CompactMetadata
			entry.CompactMetadata = &meta
		}
		out[i] = &entry
	}
	return out
}

func buildSessionView(path string, ct *cachedTranscript, raw bool, tailCompactions int, beforeMessageID, afterMessageID string) *Session {
	base := filepath.Base(path)
	sessionID := strings.TrimSuffix(base, filepath.Ext(base))

	src := ct.displayBranch
	if raw {
		src = ct.activeBranch
	}

	var orphaned map[string]bool
	if len(ct.orphaned) > 0 {
		orphaned = maps.Clone(ct.orphaned)
	}

	sess := &Session{
		ID:                 sessionID,
		OrphanedToolUseIDs: orphaned,
		HasBranches:        ct.hasBranches,
		Diagnostics:        ct.diagnostics,
	}

	if beforeMessageID == "" && afterMessageID == "" && tailCompactions > 0 {
		src, sess.Pagination = sliceAtCompactBoundaries(src, tailCompactions, "", "")
	}
	sess.Messages = slices.Clone(src)
	return sess
}
